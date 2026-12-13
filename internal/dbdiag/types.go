// Package dbdiag implements pure-Go, safe-by-construction database diagnostics
// collectors, DSN SSRF/TLS/host-pinning guards, least-privilege capability
// probes, optional BinlogServer/TiCDC HTTP integrations, and governed session
// remediation executors for MySQL/Percona, MariaDB, PostgreSQL 14-17, and TiDB.
package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

const (
	defaultDriverTimeout    = 5 * time.Second
	maxSessionRows          = 200
	maxLockWaitRows         = 200
	maxMetadataLockRows     = 100
	maxSlowDigestRows       = 20
	maxDigestTextLen        = 512
	maxVersionStringLen     = 128
	maxSanitizedFieldLength = 128
)

// Controlled sentinel errors returned by dbdiag (fixed safe messages, never
// echoing raw DSNs, credentials, or query literals).
var (
	ErrDSNInvalid               = errors.New("diagnostic dsn is invalid")
	ErrDSNTargetBlocked         = errors.New("diagnostic dsn host is blocked by SSRF policy")
	ErrDSNHostPortMismatch      = errors.New("diagnostic dsn host or port does not match pinned CMDB database target")
	ErrDSNTLSRequired           = errors.New("verified TLS is required for diagnostic credentials in production")
	ErrCredentialOverprivileged = errors.New("diagnostic credential exceeds least-privilege policy")
	ErrTargetUnreachable        = errors.New("diagnostic database target is unreachable")
	ErrUnsupportedEngine        = errors.New("diagnostic engine is not supported by this collector")
)

// DSNPolicy governs dial-time SSRF, TLS, unix-socket, and timeout enforcement.
type DSNPolicy struct {
	IsProduction    bool
	SSRF            netprobe.SSRFPolicy
	AllowUnixSocket bool
	MaxTimeout      time.Duration
}

// TargetPin pins a diagnostic connection to the live CMDB database_instance
// typed-profile endpoint before opening any network socket.
type TargetPin struct {
	Host string
	Port int
}

// ServerInfo captures read-only detected flavor and version metadata.
type ServerInfo struct {
	Flavor         string
	Version        string
	VersionComment string
	Major          int
	Minor          int
	Patch          int
	GaleraActive   bool
	GlobalKill     *bool
}

// ProbeResult carries the sanitized outcome of an explicit credential probe.
type ProbeResult struct {
	Server         ServerInfo
	Capabilities   model.DBDiagCapabilities
	Overprivileged bool
	Indeterminate  bool
	Warnings       []string
}

// CollectOptions supplies optional non-secret target integration configs and
// server-side HTTP credentials (never persisted in target JSON).
type CollectOptions struct {
	TiCDCConfig            []byte
	BinlogServerConfig     []byte
	TiCDCBearerToken       string
	BinlogServerAuthToken  string
	BinlogServerAuthHeader string
}

// OverviewResult carries the full read-only diagnostics snapshot collected from
// one live MySQL/Percona/MariaDB, PostgreSQL, or TiDB target.
type OverviewResult struct {
	Server        ServerInfo
	Status        string
	CapturedAt    time.Time
	Capabilities  model.DBDiagCapabilities
	Locks         model.DBDiagLockSummary
	Replication   model.DBDiagReplicationSummary
	Deadlocks     model.DBDiagDeadlocksSummary
	SlowDigests   model.DBDiagSlowDigestsSummary
	PGBloatAndXID *model.DBDiagPGBloatXIDSummary
	TiDBDDLJobs   *model.DBDiagTiDBDDLJobs
	BinlogBackup  *model.DBDiagBinlogBackup
	ErrorCode     *string
	ErrorSummary  *string
}

// MySQLCollector collects safe-by-construction diagnostics from MySQL, Percona
// Server, and MariaDB targets.
type MySQLCollector struct {
	openDB func(ctx context.Context, rawDSN string, policy DSNPolicy, pin *TargetPin) (*sql.DB, error)
	now    func() time.Time
}

// NewMySQLCollector constructs a MySQLCollector using hardened go-sql-driver
// connectors with dial-time SSRF enforcement.
func NewMySQLCollector() *MySQLCollector {
	return &MySQLCollector{
		openDB: openHardenedMySQLDB,
		now:    time.Now,
	}
}
