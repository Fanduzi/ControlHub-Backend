package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DBDiagEngineMySQL      = "mysql"
	DBDiagEngineTiDB       = "tidb"
	DBDiagEnginePostgreSQL = "postgresql"

	DBDiagCredKindDiagnosticRO    = "diagnostic_ro"
	DBDiagCredKindRemediationKill = "remediation_kill"

	DBDiagFlavorMySQL57    = "mysql_57"
	DBDiagFlavorMySQL80    = "mysql_80"
	DBDiagFlavorMySQL84    = "mysql_84"
	DBDiagFlavorPercona57  = "percona_57"
	DBDiagFlavorPercona80  = "percona_80"
	DBDiagFlavorPercona84  = "percona_84"
	DBDiagFlavorMariaDB    = "mariadb"
	DBDiagFlavorTiDB       = "tidb"
	DBDiagFlavorPostgreSQL = "postgresql"
	DBDiagFlavorUnknown    = "unknown"

	DBDiagCapAvailable   = "available"
	DBDiagCapDenied      = "denied"
	DBDiagCapUnsupported = "unsupported"
	DBDiagCapDisabled    = "disabled"
	DBDiagCapUnknown     = "unknown"

	DBDiagStatusHealthy     = "healthy"
	DBDiagStatusWarning     = "warning"
	DBDiagStatusCritical    = "critical"
	DBDiagStatusUnreachable = "unreachable"

	DBDiagRoleStandalone       = "standalone"
	DBDiagRolePrimary          = "primary"
	DBDiagRoleStandby          = "standby"
	DBDiagRoleReplica          = "replica"
	DBDiagRoleGroupReplication = "group_replication"
	DBDiagRoleGalera           = "galera"
	DBDiagRoleCluster          = "cluster"
	DBDiagRoleUnknown          = "unknown"

	MaxDBDiagCredentialNameLen = 128
	MaxDBDiagDSNLen            = 4096
	MaxDBDiagReplicaIDs        = 32
	MaxDBDiagConfigJSONBytes   = 8192
)

// DBDiagCapabilities reports honest per-panel least-privilege readiness.
type DBDiagCapabilities struct {
	Sessions     string `json:"sessions"`
	Locks        string `json:"locks"`
	Replication  string `json:"replication"`
	Deadlocks    string `json:"deadlocks"`
	SlowDigests  string `json:"slowDigests"`
	Galera       string `json:"galera"`
	Slots        string `json:"slots,omitempty"`
	Bloat        string `json:"bloat,omitempty"`
	DDLJobs      string `json:"ddlJobs,omitempty"`
	TiCDC        string `json:"ticdc,omitempty"`
	BinlogBackup string `json:"binlogBackup,omitempty"`
	GlobalKill   *bool  `json:"globalKill,omitempty"`
}

// UnknownDBDiagCapabilities returns an initialized capability map where every
// panel is marked unknown until verified.
func UnknownDBDiagCapabilities() DBDiagCapabilities {
	return DBDiagCapabilities{
		Sessions:    DBDiagCapUnknown,
		Locks:       DBDiagCapUnknown,
		Replication: DBDiagCapUnknown,
		Deadlocks:   DBDiagCapUnknown,
		SlowDigests: DBDiagCapUnknown,
		Galera:      DBDiagCapUnknown,
	}
}

// DBDiagCredential is the non-secret public metadata for a Vault-sealed
// database diagnostic or remediation credential. It NEVER carries DSN bytes,
// ciphertext, or secret_ref.
type DBDiagCredential struct {
	ID               uint64              `json:"id"`
	Name             string              `json:"name"`
	Engine           string              `json:"engine"`
	CredentialKind   string              `json:"credentialKind"`
	KeyID            string              `json:"keyId"`
	LastTestedAt     *time.Time          `json:"lastTestedAt"`
	LastTestFlavor   *string             `json:"lastTestFlavor"`
	LastTestVersion  *string             `json:"lastTestVersion"`
	LastCapabilities *DBDiagCapabilities `json:"lastCapabilities"`
	Version          uint64              `json:"version"`
	CreatedByUserID  uint64              `json:"createdByUserId"`
	UpdatedByUserID  *uint64             `json:"updatedByUserId"`
	RotatedAt        time.Time           `json:"rotatedAt"`
	CreatedAt        time.Time           `json:"createdAt"`
	UpdatedAt        time.Time           `json:"updatedAt"`
}

// DBDiagCredentialRecord is the internal persistence aggregate including
// Vault-sealed ciphertext and AAD secret reference (never serialized to JSON).
type DBDiagCredentialRecord struct {
	DBDiagCredential
	SecretRef     string `json:"-"`
	DSNCiphertext string `json:"-"`
}

// DBDiagCredentialCreateRequest creates one Vault-sealed diagnostic credential.
type DBDiagCredentialCreateRequest struct {
	Name           string `json:"name"`
	Engine         string `json:"engine"`
	CredentialKind string `json:"credentialKind"`
	DSN            string `json:"dsn"`
}

// DBDiagCredentialUpdateRequest updates metadata and/or rotates the DSN of an
// existing diagnostic credential.
type DBDiagCredentialUpdateRequest struct {
	Name            *string `json:"name,omitempty"`
	DSN             *string `json:"dsn,omitempty"`
	ExpectedVersion *uint64 `json:"expectedVersion,omitempty"`
}

// DBDiagCredentialListResponse is returned by GET /admin/db-diagnostic-credentials.
type DBDiagCredentialListResponse struct {
	Items []DBDiagCredential `json:"items"`
}

// DBDiagCredentialTestResult reports the sanitized outcome of an explicit
// administrator-triggered connection and capability probe.
type DBDiagCredentialTestResult struct {
	CredentialID   uint64             `json:"credentialId"`
	Reachable      bool               `json:"reachable"`
	Flavor         string             `json:"flavor"`
	Version        string             `json:"version"`
	GaleraActive   bool               `json:"galeraActive"`
	Capabilities   DBDiagCapabilities `json:"capabilities"`
	Overprivileged bool               `json:"overprivileged"`
	Warnings       []string           `json:"warnings"`
	TestedAt       time.Time          `json:"testedAt"`
	ErrorCode      *string            `json:"errorCode"`
	ErrorSummary   *string            `json:"errorSummary"`
}

// DBDiagThresholds holds warning and critical threshold bounds for diagnostics
// status evaluation.
type DBDiagThresholds struct {
	LockWaitWarningMs        uint64 `json:"lockWaitWarningMs"`
	LockWaitCriticalMs       uint64 `json:"lockWaitCriticalMs"`
	TrxAgeWarningSec         uint64 `json:"trxAgeWarningSec"`
	TrxAgeCriticalSec        uint64 `json:"trxAgeCriticalSec"`
	ReplicationLagWarningMs  int64  `json:"replicationLagWarningMs"`
	ReplicationLagCriticalMs int64  `json:"replicationLagCriticalMs"`
	BlockedSessionsWarning   uint64 `json:"blockedSessionsWarning"`
	BlockedSessionsCritical  uint64 `json:"blockedSessionsCritical"`
	DeadlockDeltaWarning     uint64 `json:"deadlockDeltaWarning"`
	DeadlockDeltaCritical    uint64 `json:"deadlockDeltaCritical"`
}

// DefaultDBDiagThresholds returns conservative production-safe default thresholds.
func DefaultDBDiagThresholds() DBDiagThresholds {
	return DBDiagThresholds{
		LockWaitWarningMs:        5000,
		LockWaitCriticalMs:       30000,
		TrxAgeWarningSec:         60,
		TrxAgeCriticalSec:        300,
		ReplicationLagWarningMs:  5000,
		ReplicationLagCriticalMs: 30000,
		BlockedSessionsWarning:   1,
		BlockedSessionsCritical:  5,
		DeadlockDeltaWarning:     1,
		DeadlockDeltaCritical:    10,
	}
}

// DBDiagTarget represents one CMDB database_instance CI bound to isolated
// diagnostic credentials with pinned host/port and monotonic targetGeneration.
type DBDiagTarget struct {
	ID                          uint64           `json:"id"`
	ResourceID                  uint64           `json:"resourceId"`
	ResourceName                string           `json:"resourceName"`
	EnvironmentID               uint64           `json:"environmentId"`
	EnvironmentName             string           `json:"environmentName"`
	EnvironmentTier             string           `json:"environmentTier"`
	TargetGeneration            uint64           `json:"targetGeneration"`
	Engine                      string           `json:"engine"`
	BoundHost                   string           `json:"boundHost"`
	BoundPort                   int              `json:"boundPort"`
	DiagCredentialID            uint64           `json:"diagCredentialId"`
	DiagCredentialName          string           `json:"diagCredentialName"`
	RemediationCredentialID     *uint64          `json:"remediationCredentialId"`
	RemediationCredentialName   *string          `json:"remediationCredentialName"`
	MonitoredReplicaResourceIDs []uint64         `json:"monitoredReplicaResourceIds"`
	TiCDCConfig                 json.RawMessage  `json:"ticdcConfig,omitempty"`
	BinlogServerConfig          json.RawMessage  `json:"binlogServerConfig,omitempty"`
	Thresholds                  DBDiagThresholds `json:"thresholds"`
	AutoIncidentEnabled         bool             `json:"autoIncidentEnabled"`
	Enabled                     bool             `json:"enabled"`
	Version                     uint64           `json:"version"`
	CreatedByUserID             uint64           `json:"createdByUserId"`
	UpdatedByUserID             *uint64          `json:"updatedByUserId"`
	CreatedAt                   time.Time        `json:"createdAt"`
	UpdatedAt                   time.Time        `json:"updatedAt"`
}

// DBDiagTargetListResponse is returned by GET /admin/db-diagnostic-targets.
type DBDiagTargetListResponse struct {
	Items []DBDiagTarget `json:"items"`
}

// DBDiagThresholdsInput decodes a caller-supplied thresholds object with
// pointer fields so partial objects missing any of the 10 required OpenAPI
// keys are rejected instead of silently zeroing/disabling unrelated checks.
type DBDiagThresholdsInput struct {
	LockWaitWarningMs        *uint64 `json:"lockWaitWarningMs"`
	LockWaitCriticalMs       *uint64 `json:"lockWaitCriticalMs"`
	TrxAgeWarningSec         *uint64 `json:"trxAgeWarningSec"`
	TrxAgeCriticalSec        *uint64 `json:"trxAgeCriticalSec"`
	ReplicationLagWarningMs  *int64  `json:"replicationLagWarningMs"`
	ReplicationLagCriticalMs *int64  `json:"replicationLagCriticalMs"`
	BlockedSessionsWarning   *uint64 `json:"blockedSessionsWarning"`
	BlockedSessionsCritical  *uint64 `json:"blockedSessionsCritical"`
	DeadlockDeltaWarning     *uint64 `json:"deadlockDeltaWarning"`
	DeadlockDeltaCritical    *uint64 `json:"deadlockDeltaCritical"`
}

// ToThresholds verifies that all 10 required threshold fields are present and
// validates their ordering while preserving explicit zero values.
func (in DBDiagThresholdsInput) ToThresholds() (DBDiagThresholds, error) {
	switch {
	case in.LockWaitWarningMs == nil:
		return DBDiagThresholds{}, errors.New("thresholds.lockWaitWarningMs is required")
	case in.LockWaitCriticalMs == nil:
		return DBDiagThresholds{}, errors.New("thresholds.lockWaitCriticalMs is required")
	case in.TrxAgeWarningSec == nil:
		return DBDiagThresholds{}, errors.New("thresholds.trxAgeWarningSec is required")
	case in.TrxAgeCriticalSec == nil:
		return DBDiagThresholds{}, errors.New("thresholds.trxAgeCriticalSec is required")
	case in.ReplicationLagWarningMs == nil:
		return DBDiagThresholds{}, errors.New("thresholds.replicationLagWarningMs is required")
	case in.ReplicationLagCriticalMs == nil:
		return DBDiagThresholds{}, errors.New("thresholds.replicationLagCriticalMs is required")
	case in.BlockedSessionsWarning == nil:
		return DBDiagThresholds{}, errors.New("thresholds.blockedSessionsWarning is required")
	case in.BlockedSessionsCritical == nil:
		return DBDiagThresholds{}, errors.New("thresholds.blockedSessionsCritical is required")
	case in.DeadlockDeltaWarning == nil:
		return DBDiagThresholds{}, errors.New("thresholds.deadlockDeltaWarning is required")
	case in.DeadlockDeltaCritical == nil:
		return DBDiagThresholds{}, errors.New("thresholds.deadlockDeltaCritical is required")
	}
	t := DBDiagThresholds{
		LockWaitWarningMs:        *in.LockWaitWarningMs,
		LockWaitCriticalMs:       *in.LockWaitCriticalMs,
		TrxAgeWarningSec:         *in.TrxAgeWarningSec,
		TrxAgeCriticalSec:        *in.TrxAgeCriticalSec,
		ReplicationLagWarningMs:  *in.ReplicationLagWarningMs,
		ReplicationLagCriticalMs: *in.ReplicationLagCriticalMs,
		BlockedSessionsWarning:   *in.BlockedSessionsWarning,
		BlockedSessionsCritical:  *in.BlockedSessionsCritical,
		DeadlockDeltaWarning:     *in.DeadlockDeltaWarning,
		DeadlockDeltaCritical:    *in.DeadlockDeltaCritical,
	}
	if err := ValidateDBDiagThresholds(t); err != nil {
		return DBDiagThresholds{}, err
	}
	return t, nil
}

// DBDiagTargetCreateRequest binds an active database_instance CI to diagnostic
// credentials.
type DBDiagTargetCreateRequest struct {
	ResourceID                  uint64                 `json:"resourceId"`
	Engine                      string                 `json:"engine"`
	DiagCredentialID            uint64                 `json:"diagCredentialId"`
	RemediationCredentialID     *uint64                `json:"remediationCredentialId,omitempty"`
	MonitoredReplicaResourceIDs []uint64               `json:"monitoredReplicaResourceIds,omitempty"`
	TiCDCConfig                 json.RawMessage        `json:"ticdcConfig,omitempty"`
	BinlogServerConfig          json.RawMessage        `json:"binlogServerConfig,omitempty"`
	Thresholds                  *DBDiagThresholdsInput `json:"thresholds,omitempty"`
	ThresholdsSet               bool                   `json:"-"`
	AutoIncidentEnabled         bool                   `json:"autoIncidentEnabled"`
	Enabled                     *bool                  `json:"enabled,omitempty"`
}

// DBDiagTargetUpdateRequest updates an existing diagnostic target binding.
type DBDiagTargetUpdateRequest struct {
	DiagCredentialID               *uint64                `json:"diagCredentialId,omitempty"`
	RemediationCredentialID        *uint64                `json:"remediationCredentialId,omitempty"`
	ClearRemediationCredential     bool                   `json:"clearRemediationCredential,omitempty"`
	MonitoredReplicaResourceIDs    []uint64               `json:"monitoredReplicaResourceIds,omitempty"`
	MonitoredReplicaResourceIDsSet bool                   `json:"-"`
	TiCDCConfig                    json.RawMessage        `json:"ticdcConfig,omitempty"`
	TiCDCConfigSet                 bool                   `json:"-"`
	BinlogServerConfig             json.RawMessage        `json:"binlogServerConfig,omitempty"`
	BinlogServerConfigSet          bool                   `json:"-"`
	Thresholds                     *DBDiagThresholdsInput `json:"thresholds,omitempty"`
	ThresholdsSet                  bool                   `json:"-"`
	AutoIncidentEnabled            *bool                  `json:"autoIncidentEnabled,omitempty"`
	Enabled                        *bool                  `json:"enabled,omitempty"`
	RebindEndpoint                 bool                   `json:"rebindEndpoint,omitempty"`
	ExpectedVersion                *uint64                `json:"expectedVersion,omitempty"`
}

// DBDiagSessionItem is one sanitized session/transaction row. It strictly
// omits raw SQL text, statement samples, and InnoDB LOCK_DATA values.
type DBDiagSessionItem struct {
	SessionID         string     `json:"sessionId"`
	ThreadID          *uint64    `json:"threadId"`
	DBUser            string     `json:"dbUser"`
	Host              string     `json:"host"`
	DBName            string     `json:"dbName"`
	Command           string     `json:"command"`
	State             string     `json:"state"`
	TimeSec           uint64     `json:"timeSec"`
	TrxID             *string    `json:"trxId"`
	TrxAgeSec         *uint64    `json:"trxAgeSec"`
	RowsLocked        *uint64    `json:"rowsLocked"`
	RowsModified      *uint64    `json:"rowsModified"`
	LockType          *string    `json:"lockType"`
	LockMode          *string    `json:"lockMode"`
	LockStatus        *string    `json:"lockStatus"`
	ObjectSchema      *string    `json:"objectSchema"`
	ObjectName        *string    `json:"objectName"`
	IndexName         *string    `json:"indexName"`
	BlockingSessionID *string    `json:"blockingSessionId"`
	BlockingInstance  *string    `json:"blockingInstance,omitempty"`
	IsRootBlocker     bool       `json:"isRootBlocker"`
	BlockedCount      int        `json:"blockedCount"`
	WaitAgeMs         *uint64    `json:"waitAgeMs"`
	Actionable        bool       `json:"actionable"`
	ObservationHandle *string    `json:"observationHandle,omitempty"`
	DatID             *uint32    `json:"datid,omitempty"`
	UseSysID          *uint32    `json:"usesysid,omitempty"`
	ApplicationName   *string    `json:"applicationName,omitempty"`
	WaitEventType     *string    `json:"waitEventType,omitempty"`
	WaitEvent         *string    `json:"waitEvent,omitempty"`
	BackendType       *string    `json:"backendType,omitempty"`
	BackendStart      *time.Time `json:"backendStart,omitempty"`
	XactStart         *time.Time `json:"xactStart,omitempty"`
	QueryStart        *time.Time `json:"queryStart,omitempty"`
	BlockingPids      []string   `json:"blockingPids,omitempty"`
	Instance          *string    `json:"instance,omitempty"`
	// Internal non-serialized live fingerprint aids sealed inside ObservationHandle.
	EventID  *uint64 `json:"-"`
	TxnStart string  `json:"-"`
}

// DBDiagLockWaitEdge represents one waiter -> blocker edge in the blocking tree.
type DBDiagLockWaitEdge struct {
	WaiterSessionID  string  `json:"waiterSessionId"`
	BlockerSessionID string  `json:"blockerSessionId"`
	WaiterInstance   *string `json:"waiterInstance,omitempty"`
	BlockerInstance  *string `json:"blockerInstance,omitempty"`
	LockType         *string `json:"lockType"`
	LockMode         *string `json:"lockMode"`
	ObjectSchema     *string `json:"objectSchema"`
	ObjectName       *string `json:"objectName"`
	IndexName        *string `json:"indexName"`
	WaitAgeMs        *uint64 `json:"waitAgeMs"`
}

// DBDiagMetadataLockItem represents one waiting/blocking metadata lock entry.
type DBDiagMetadataLockItem struct {
	SessionID    string `json:"sessionId"`
	ObjectType   string `json:"objectType"`
	ObjectSchema string `json:"objectSchema"`
	ObjectName   string `json:"objectName"`
	LockType     string `json:"lockType"`
	LockDuration string `json:"lockDuration"`
	LockStatus   string `json:"lockStatus"`
}

// DBDiagLockSummary aggregates active sessions, InnoDB lock waits, and MDL waits.
type DBDiagLockSummary struct {
	Status            string                   `json:"status"`
	ActiveSessions    *uint64                  `json:"activeSessions"`
	BlockedSessions   *uint64                  `json:"blockedSessions"`
	RootBlockerCount  *uint64                  `json:"rootBlockerCount"`
	MaxLockWaitMs     *uint64                  `json:"maxLockWaitMs"`
	MaxTrxAgeSec      *uint64                  `json:"maxTrxAgeSec"`
	PartialTree       bool                     `json:"partialTree"`
	Sessions          []DBDiagSessionItem      `json:"sessions"`
	BlockingWaits     []DBDiagLockWaitEdge     `json:"blockingWaits"`
	MetadataLockWaits []DBDiagMetadataLockItem `json:"metadataLockWaits"`
	PGIdleInTx        *PGIdleInTxSummary       `json:"pgIdleInTx,omitempty"`
}

// DBDiagReplicaChannel summarizes one MySQL/MariaDB replication channel.
type DBDiagReplicaChannel struct {
	ChannelName  string `json:"channelName"`
	SourceHost   string `json:"sourceHost"`
	SourcePort   *int   `json:"sourcePort"`
	IORunning    string `json:"ioRunning"`
	SQLRunning   string `json:"sqlRunning"`
	LagMs        *int64 `json:"lagMs"`
	LastIOErrno  int    `json:"lastIoErrno"`
	LastSQLErrno int    `json:"lastSqlErrno"`
	State        string `json:"state"`
}

// DBDiagGroupReplicationMember summarizes one MySQL Group Replication member.
type DBDiagGroupReplicationMember struct {
	MemberHost      string  `json:"memberHost"`
	MemberPort      int     `json:"memberPort"`
	MemberRole      string  `json:"memberRole"`
	MemberState     string  `json:"memberState"`
	TxInQueue       *uint64 `json:"txInQueue"`
	TxRemoteApplied *uint64 `json:"txRemoteApplied"`
}

// DBDiagGaleraStatus captures PXC / MariaDB Galera wsrep status variables.
type DBDiagGaleraStatus struct {
	Active            bool     `json:"active"`
	ClusterSize       *uint64  `json:"clusterSize"`
	LocalStateComment string   `json:"localStateComment"`
	FlowControlPaused *float64 `json:"flowControlPaused"`
	LocalRecvQueue    *uint64  `json:"localRecvQueue"`
	LocalSendQueue    *uint64  `json:"localSendQueue"`
}

// DBDiagReplicationSummary aggregates replication channels, GR, Galera, PG
// streaming/slot replication, and optional TiCDC changefeed lag.
type DBDiagReplicationSummary struct {
	Status                      string                         `json:"status"`
	Role                        string                         `json:"role"`
	MaxLagMs                    *int64                         `json:"maxLagMs"`
	Channels                    []DBDiagReplicaChannel         `json:"channels"`
	GroupMembers                []DBDiagGroupReplicationMember `json:"groupMembers"`
	Galera                      *DBDiagGaleraStatus            `json:"galera"`
	PGReplicas                  []DBDiagPGReplicaItem          `json:"pgReplicas,omitempty"`
	PGWalReceiver               *DBDiagPGWalReceiver           `json:"pgWalReceiver,omitempty"`
	PGSlots                     []DBDiagPGSlotItem             `json:"pgSlots,omitempty"`
	PGInactiveSlotCount         *uint64                        `json:"pgInactiveSlotCount,omitempty"`
	PGCriticalInactiveSlotCount *uint64                        `json:"pgCriticalInactiveSlotCount,omitempty"`
	PGMaxSlotRetainedBytes      *uint64                        `json:"pgMaxSlotRetainedBytes,omitempty"`
	TiCDC                       *DBDiagTiCDCSummary            `json:"ticdc,omitempty"`
}

// DBDiagDeadlocksSummary reports InnoDB/PG deadlock counter evidence or TiDB
// bounded observed deadlock events.
type DBDiagDeadlocksSummary struct {
	Status          string                `json:"status"`
	TotalCount      *uint64               `json:"totalCount"`
	Delta           *uint64               `json:"delta"`
	MetricEnabled   bool                  `json:"metricEnabled"`
	ObservationMode string                `json:"observationMode,omitempty"`
	StatsResetAt    *time.Time            `json:"statsResetAt,omitempty"`
	ObservedEvents  []DBDiagDeadlockEvent `json:"observedEvents,omitempty"`
	// MeasuredAt records the target server's UTC microsecond timestamp captured
	// in the same SELECT as TotalCount so concurrent observations order strictly
	// by target measurement time rather than pre-connect request start time.
	MeasuredAt *time.Time `json:"-"`
}

// DBDiagSlowDigestItem reports one top-latency statement digest without raw SQL
// samples or unnormalized literals.
type DBDiagSlowDigestItem struct {
	SchemaName           string   `json:"schemaName"`
	Digest               string   `json:"digest"`
	DigestText           *string  `json:"digestText"`
	TextUnavailable      bool     `json:"textUnavailable"`
	CountStar            uint64   `json:"countStar"`
	TotalLatencyMs       float64  `json:"totalLatencyMs"`
	AvgLatencyMs         float64  `json:"avgLatencyMs"`
	MaxLatencyMs         float64  `json:"maxLatencyMs"`
	RowsExamined         uint64   `json:"rowsExamined"`
	RowsSent             uint64   `json:"rowsSent"`
	CreatedTmpDiskTables uint64   `json:"createdTmpDiskTables"`
	FullScanCount        uint64   `json:"fullScanCount"`
	SharedBlksRead       *uint64  `json:"sharedBlksRead,omitempty"`
	SharedBlksHit        *uint64  `json:"sharedBlksHit,omitempty"`
	CopTaskCount         *uint64  `json:"copTaskCount,omitempty"`
	AvgProcessedKeys     *float64 `json:"avgProcessedKeys,omitempty"`
	Scope                string   `json:"scope,omitempty"`
}

// DBDiagSlowDigestsSummary aggregates top-N statement digests.
type DBDiagSlowDigestsSummary struct {
	Status string                 `json:"status"`
	Items  []DBDiagSlowDigestItem `json:"items"`
}

// DBDiagOverviewResponse is returned by GET /databases/{id}/diagnostics/overview.
type DBDiagOverviewResponse struct {
	ResourceID                uint64                   `json:"resourceId"`
	ResourceName              string                   `json:"resourceName"`
	TargetGeneration          uint64                   `json:"targetGeneration"`
	Engine                    string                   `json:"engine"`
	ServerFlavor              string                   `json:"serverFlavor"`
	ServerVersion             string                   `json:"serverVersion"`
	Status                    string                   `json:"status"`
	CapturedAt                time.Time                `json:"capturedAt"`
	DetailRedactedByScope     bool                     `json:"detailRedactedByScope"`
	Capabilities              DBDiagCapabilities       `json:"capabilities"`
	Locks                     DBDiagLockSummary        `json:"locks"`
	Replication               DBDiagReplicationSummary `json:"replication"`
	Deadlocks                 DBDiagDeadlocksSummary   `json:"deadlocks"`
	SlowDigests               DBDiagSlowDigestsSummary `json:"slowDigests"`
	PGBloatAndXID             *DBDiagPGBloatXIDSummary `json:"pgBloatAndXid,omitempty"`
	TiDBDDLJobs               *DBDiagTiDBDDLJobs       `json:"tidbDdlJobs,omitempty"`
	BinlogBackup              *DBDiagBinlogBackup      `json:"binlogBackup,omitempty"`
	RemediationAvailable      bool                     `json:"remediationAvailable"`
	RemediationHandlesPartial bool                     `json:"remediationHandlesPartial,omitempty"`
	ErrorCode                 *string                  `json:"errorCode"`
	ErrorSummary              *string                  `json:"errorSummary"`
}

// DBDiagSnapshotRecord is one persisted time-series snapshot row.
type DBDiagSnapshotRecord struct {
	ID                  uint64          `json:"id"`
	ResourceID          uint64          `json:"resourceId"`
	TargetGeneration    uint64          `json:"targetGeneration"`
	Engine              string          `json:"engine"`
	ServerFlavor        string          `json:"serverFlavor"`
	CapturedAt          time.Time       `json:"capturedAt"`
	Status              string          `json:"status"`
	ActiveSessions      *uint64         `json:"activeSessions"`
	BlockedSessions     *uint64         `json:"blockedSessions"`
	MaxLockWaitMs       *uint64         `json:"maxLockWaitMs"`
	MaxTrxAgeSec        *uint64         `json:"maxTrxAgeSec"`
	ReplicationLagMs    *int64          `json:"replicationLagMs"`
	DeadlockDelta       *uint64         `json:"deadlockDelta"`
	PGXIDFreezeRatioPct *float64        `json:"pgXidFreezeRatioPct"`
	PGInactiveSlotCount *uint64         `json:"pgInactiveSlotCount"`
	SummaryJSON         json.RawMessage `json:"summaryJson"`
	ErrorCode           *string         `json:"errorCode"`
}

// DBDiagHistoryResponse is returned by GET /databases/{id}/diagnostics/history.
type DBDiagHistoryResponse struct {
	ResourceID       uint64                 `json:"resourceId"`
	TargetGeneration uint64                 `json:"targetGeneration"`
	Items            []DBDiagSnapshotRecord `json:"items"`
	PageInfo         PageInfo               `json:"pageInfo"`
}

// ValidateDBDiagEngine validates a closed diagnostics engine identifier.
func ValidateDBDiagEngine(engine string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(engine))
	switch v {
	case DBDiagEngineMySQL, DBDiagEngineTiDB, DBDiagEnginePostgreSQL:
		return v, nil
	default:
		return "", errors.New("engine must be one of mysql, tidb, postgresql")
	}
}

// ValidateDBDiagCredentialKind validates a closed diagnostic credential kind.
func ValidateDBDiagCredentialKind(kind string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(kind))
	switch v {
	case DBDiagCredKindDiagnosticRO, DBDiagCredKindRemediationKill:
		return v, nil
	default:
		return "", errors.New("credentialKind must be diagnostic_ro or remediation_kill")
	}
}

// ValidateDBDiagCredentialName validates a credential display name.
func ValidateDBDiagCredentialName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > MaxDBDiagCredentialNameLen {
		return "", fmt.Errorf("name must be between 1 and %d characters", MaxDBDiagCredentialNameLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("name must not contain control characters")
		}
	}
	return trimmed, nil
}

// ValidateDBDiagThresholds validates threshold ordering and bounds.
func ValidateDBDiagThresholds(t DBDiagThresholds) error {
	if t.LockWaitWarningMs > t.LockWaitCriticalMs && t.LockWaitCriticalMs > 0 {
		return errors.New("lockWaitWarningMs must not exceed lockWaitCriticalMs")
	}
	if t.TrxAgeWarningSec > t.TrxAgeCriticalSec && t.TrxAgeCriticalSec > 0 {
		return errors.New("trxAgeWarningSec must not exceed trxAgeCriticalSec")
	}
	if t.ReplicationLagWarningMs < 0 || t.ReplicationLagCriticalMs < 0 {
		return errors.New("replication lag thresholds must be non-negative")
	}
	if t.ReplicationLagWarningMs > t.ReplicationLagCriticalMs && t.ReplicationLagCriticalMs > 0 {
		return errors.New("replicationLagWarningMs must not exceed replicationLagCriticalMs")
	}
	if t.BlockedSessionsWarning > t.BlockedSessionsCritical && t.BlockedSessionsCritical > 0 {
		return errors.New("blockedSessionsWarning must not exceed blockedSessionsCritical")
	}
	if t.DeadlockDeltaWarning > t.DeadlockDeltaCritical && t.DeadlockDeltaCritical > 0 {
		return errors.New("deadlockDeltaWarning must not exceed deadlockDeltaCritical")
	}
	return nil
}

// ValidateNonSecretOptionalJSON validates optional non-secret config JSON
// objects (e.g. TiCDC or BinlogServer configs), rejecting embedded secrets.
func ValidateNonSecretOptionalJSON(field string, raw json.RawMessage) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if len(trimmed) > MaxDBDiagConfigJSONBytes {
		return nil, fmt.Errorf("%s exceeds maximum size of %d bytes", field, MaxDBDiagConfigJSONBytes)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a JSON object", field)
	}
	if err := rejectEmbeddedSecrets(field, obj); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", field, err)
	}
	return json.RawMessage(canonical), nil
}

func rejectEmbeddedSecrets(path string, v any) error {
	switch cur := v.(type) {
	case map[string]any:
		for k, elem := range cur {
			lower := strings.ToLower(k)
			for _, bad := range []string{"password", "passwd", "secret", "token", "dsn", "privatekey", "private_key", "apikey", "api_key"} {
				if strings.Contains(lower, bad) {
					return fmt.Errorf("%s must not contain secret field %q", path, k)
				}
			}
			if err := rejectEmbeddedSecrets(path+"."+k, elem); err != nil {
				return err
			}
		}
	case []any:
		for _, elem := range cur {
			if err := rejectEmbeddedSecrets(path, elem); err != nil {
				return err
			}
		}
	case string:
		lower := strings.ToLower(cur)
		if strings.Contains(lower, "-----begin ") || strings.Contains(lower, "@tcp(") || strings.Contains(lower, "mysql://") || strings.Contains(lower, "postgres://") {
			return fmt.Errorf("%s must not embed credentials or private keys", path)
		}
	}
	return nil
}
