package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// ValidateDiagnosticDSN validates a write-only diagnostic DSN against strict
// syntax, safety flags, SSRF rules, production TLS policy, and optional CMDB
// host/port pinning without returning or logging any secret bytes.
func ValidateDiagnosticDSN(engine, rawDSN string, policy DSNPolicy, pin *TargetPin) error {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL, model.DBDiagEngineTiDB:
		_, _, _, err := ParseAndHardenMySQLDSN(rawDSN, policy, pin)
		return err
	case model.DBDiagEnginePostgreSQL:
		return validatePostgreSQLDiagnosticDSN(rawDSN, policy, pin)
	default:
		return ErrUnsupportedEngine
	}
}

// ParseAndHardenMySQLDSN parses a MySQL-protocol DSN, rejects dangerous flags,
// enforces SSRF and production TLS rules, verifies optional CMDB host/port
// pinning, caps timeouts to <= 5s, and installs a dial-time SSRF DialFunc.
func ParseAndHardenMySQLDSN(rawDSN string, policy DSNPolicy, pin *TargetPin) (*mysqldriver.Config, string, int, error) {
	if rawDSN == "" || len(rawDSN) > model.MaxDBDiagDSNLen {
		return nil, "", 0, fmt.Errorf("%w: dsn must be between 1 and %d bytes", ErrDSNInvalid, model.MaxDBDiagDSNLen)
	}
	if strings.TrimSpace(rawDSN) != rawDSN {
		return nil, "", 0, fmt.Errorf("%w: dsn must not have leading or trailing whitespace", ErrDSNInvalid)
	}
	for _, r := range rawDSN {
		if r < 0x20 || r == 0x7f {
			return nil, "", 0, fmt.Errorf("%w: dsn must not contain control characters", ErrDSNInvalid)
		}
	}

	cfg, err := mysqldriver.ParseDSN(rawDSN)
	if err != nil {
		return nil, "", 0, fmt.Errorf("%w: malformed mysql dsn", ErrDSNInvalid)
	}
	if strings.TrimSpace(cfg.User) == "" {
		return nil, "", 0, fmt.Errorf("%w: dsn user is required", ErrDSNInvalid)
	}
	if cfg.MultiStatements {
		return nil, "", 0, fmt.Errorf("%w: multiStatements must be disabled", ErrDSNInvalid)
	}
	if cfg.AllowAllFiles {
		return nil, "", 0, fmt.Errorf("%w: allowAllFiles must be disabled", ErrDSNInvalid)
	}
	if cfg.AllowCleartextPasswords {
		return nil, "", 0, fmt.Errorf("%w: allowCleartextPasswords is not allowed", ErrDSNInvalid)
	}
	if cfg.AllowOldPasswords {
		return nil, "", 0, fmt.Errorf("%w: allowOldPasswords is not allowed", ErrDSNInvalid)
	}
	if cfg.InterpolateParams {
		return nil, "", 0, fmt.Errorf("%w: interpolateParams must be disabled", ErrDSNInvalid)
	}

	// Enforce verified TLS in production.
	if policy.IsProduction {
		tlsMode := strings.ToLower(strings.TrimSpace(cfg.TLSConfig))
		if tlsMode == "" || tlsMode == "false" || tlsMode == "skip-verify" || tlsMode == "preferred" {
			return nil, "", 0, ErrDSNTLSRequired
		}
	}

	netName := strings.ToLower(strings.TrimSpace(cfg.Net))
	if netName == "" {
		netName = "tcp"
	}

	var host string
	var port int
	switch netName {
	case "unix":
		if policy.IsProduction || !policy.AllowUnixSocket {
			return nil, "", 0, fmt.Errorf("%w: unix socket dsn is not allowed", ErrDSNInvalid)
		}
		if pin != nil {
			return nil, "", 0, fmt.Errorf("%w: pinned diagnostic targets require tcp host and port", ErrDSNHostPortMismatch)
		}
		if strings.TrimSpace(cfg.Addr) == "" {
			return nil, "", 0, fmt.Errorf("%w: unix socket path is required", ErrDSNInvalid)
		}
	case "tcp", "tcp4", "tcp6":
		rawAddr, ok := extractRawMySQLNetAddr(rawDSN, cfg.Net)
		if !ok {
			return nil, "", 0, fmt.Errorf("%w: tcp dsn must include explicit tcp(host:port)", ErrDSNInvalid)
		}
		rawHost, rawPort, splitErr := net.SplitHostPort(rawAddr)
		if splitErr != nil || strings.TrimSpace(rawHost) == "" || strings.TrimSpace(rawPort) == "" {
			return nil, "", 0, fmt.Errorf("%w: tcp dsn must include explicit host and port", ErrDSNInvalid)
		}
		parsedPort, pErr := strconv.Atoi(rawPort)
		if pErr != nil || parsedPort < 1 || parsedPort > 65535 {
			return nil, "", 0, fmt.Errorf("%w: tcp dsn port must be between 1 and 65535", ErrDSNInvalid)
		}
		host = strings.TrimSpace(rawHost)
		port = parsedPort
		if err := policy.SSRF.ValidateHostname(host); err != nil {
			return nil, "", 0, fmt.Errorf("%w: host rejected by SSRF policy", ErrDSNTargetBlocked)
		}
		if pin != nil {
			if !strings.EqualFold(host, strings.TrimSpace(pin.Host)) || port != pin.Port {
				return nil, "", 0, ErrDSNHostPortMismatch
			}
		}
	default:
		return nil, "", 0, fmt.Errorf("%w: unsupported mysql network type", ErrDSNInvalid)
	}

	maxTimeout := policy.MaxTimeout
	if maxTimeout <= 0 || maxTimeout > defaultDriverTimeout {
		maxTimeout = defaultDriverTimeout
	}
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.InterpolateParams = false
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	// Pin session time_zone to 'SYSTEM' so NOW()/NOW(6) shares InnoDB's host
	// SYSTEM time basis when computing trx_started/trx_wait_started ages,
	// even if @@global.time_zone or caller DSN params specify another offset.
	cfg.Params["time_zone"] = "'SYSTEM'"
	cfg.Timeout = clampDuration(cfg.Timeout, maxTimeout)
	cfg.ReadTimeout = clampDuration(cfg.ReadTimeout, maxTimeout)
	cfg.WriteTimeout = clampDuration(cfg.WriteTimeout, maxTimeout)

	if netName != "unix" {
		dialer := policy.SSRF.NewDialer(cfg.Timeout)
		cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	return cfg, host, port, nil
}

func validatePostgreSQLDiagnosticDSN(rawDSN string, policy DSNPolicy, pin *TargetPin) error {
	if rawDSN == "" || len(rawDSN) > model.MaxDBDiagDSNLen {
		return fmt.Errorf("%w: dsn must be between 1 and %d bytes", ErrDSNInvalid, model.MaxDBDiagDSNLen)
	}
	if strings.TrimSpace(rawDSN) != rawDSN {
		return fmt.Errorf("%w: dsn must not have leading or trailing whitespace", ErrDSNInvalid)
	}
	for _, r := range rawDSN {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: dsn must not contain control characters", ErrDSNInvalid)
		}
	}
	pgCfg, err := pgx.ParseConfig(rawDSN)
	if err != nil {
		return fmt.Errorf("%w: malformed postgresql dsn", ErrDSNInvalid)
	}
	if len(pgCfg.Fallbacks) > 0 {
		return fmt.Errorf("%w: multi-host postgresql dsn is not allowed", ErrDSNInvalid)
	}
	host := strings.TrimSpace(pgCfg.Host)
	if host == "" || strings.HasPrefix(host, "/") {
		if policy.IsProduction || !policy.AllowUnixSocket || pin != nil {
			return fmt.Errorf("%w: postgresql dsn requires explicit TCP host", ErrDSNInvalid)
		}
		return nil
	}
	if pgCfg.Port == 0 {
		return fmt.Errorf("%w: postgresql dsn requires explicit port", ErrDSNInvalid)
	}
	if err := policy.SSRF.ValidateHostname(host); err != nil {
		return fmt.Errorf("%w: host rejected by SSRF policy", ErrDSNTargetBlocked)
	}
	if policy.IsProduction && pgCfg.TLSConfig == nil {
		return ErrDSNTLSRequired
	}
	if pin != nil {
		if !strings.EqualFold(host, strings.TrimSpace(pin.Host)) || int(pgCfg.Port) != pin.Port {
			return ErrDSNHostPortMismatch
		}
	}
	return nil
}

func openHardenedMySQLDB(ctx context.Context, rawDSN string, policy DSNPolicy, pin *TargetPin) (*sql.DB, error) {
	cfg, _, _, err := ParseAndHardenMySQLDSN(rawDSN, policy, pin)
	if err != nil {
		return nil, err
	}
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to initialize mysql connector", ErrTargetUnreachable)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(30 * time.Second)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%w: %v", ErrTargetUnreachable, sanitizeMySQLDriverError(err))
	}
	return db, nil
}

func extractRawMySQLNetAddr(dsn, netName string) (string, bool) {
	prefix := netName + "("
	// Search after the last '@' so passwords containing "tcp(" cannot confuse parsing.
	searchStart := 0
	if at := strings.LastIndexByte(dsn, '@'); at >= 0 {
		searchStart = at + 1
	}
	sub := dsn[searchStart:]
	idx := strings.Index(sub, prefix)
	if idx < 0 {
		return "", false
	}
	rest := sub[idx+len(prefix):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

func clampDuration(cur, max time.Duration) time.Duration {
	if cur <= 0 || cur > max {
		return max
	}
	return cur
}
