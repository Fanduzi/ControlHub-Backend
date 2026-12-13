package sqlexec

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

// ValidateExecutionDSN validates a write-capable execution DSN against strict
// syntax, safety flags, SSRF policy, production TLS requirements, and mandatory
// CMDB host/port pinning without returning or logging any secret bytes.
func ValidateExecutionDSN(engine, rawDSN string, policy DSNPolicy, pin *TargetPin) error {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		_, _, _, err := ParseAndHardenMySQLDSN(rawDSN, "", policy, pin)
		return err
	case model.DBExecEnginePostgreSQL:
		_, _, _, err := ParseAndHardenPGDSN(rawDSN, "", policy, pin, defaultDriverTimeout)
		return err
	default:
		return ErrUnsupportedEngine
	}
}

// ParseAndHardenMySQLDSN parses a MySQL/TiDB execution DSN, rejects dangerous
// flags (multiStatements, allowAllFiles, cleartext/old passwords, interpolateParams),
// enforces SSRF and production TLS verification, verifies CMDB host/port pin,
// forces targetDB when non-empty, and installs a dial-time SSRF DialFunc.
func ParseAndHardenMySQLDSN(rawDSN, targetDB string, policy DSNPolicy, pin *TargetPin) (*mysqldriver.Config, string, int, error) {
	if err := validateRawDSNEnvelope(rawDSN); err != nil {
		return nil, "", 0, err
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
			return nil, "", 0, fmt.Errorf("%w: pinned execution credentials require tcp host and port", ErrDSNHostPortMismatch)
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

	connectTimeout := clampDuration(policy.ConnectTimeout, defaultDriverTimeout)
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.InterpolateParams = false
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = clampDuration(cfg.Timeout, connectTimeout)
	if targetDB != "" {
		cfg.DBName = targetDB
	}
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["time_zone"] = "'+00:00'"

	if netName != "unix" {
		dialer := policy.SSRF.NewDialer(cfg.Timeout)
		cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}
	return cfg, host, port, nil
}

// ParseAndHardenPGDSN validates a PostgreSQL execution DSN via pgx.ParseConfig,
// forbids multi-host/fallback DSNs, enforces explicit TCP host+port + CMDB pin +
// SSRF + TLS 1.2+ verify-full in production, and binds targetDB when non-empty.
func ParseAndHardenPGDSN(rawDSN, targetDB string, policy DSNPolicy, pin *TargetPin, stmtTimeout time.Duration) (*pgx.ConnConfig, string, int, error) {
	if err := validateRawDSNEnvelope(rawDSN); err != nil {
		return nil, "", 0, err
	}
	if hasPGMultiHostSyntax(rawDSN) {
		return nil, "", 0, fmt.Errorf("%w: multi-host postgresql dsn is not allowed", ErrDSNInvalid)
	}
	pgCfg, err := pgx.ParseConfig(rawDSN)
	if err != nil {
		return nil, "", 0, fmt.Errorf("%w: malformed postgresql dsn", ErrDSNInvalid)
	}
	if len(pgCfg.Fallbacks) > 0 {
		return nil, "", 0, fmt.Errorf("%w: multi-host or fallback postgresql dsn is not allowed", ErrDSNInvalid)
	}
	if strings.TrimSpace(pgCfg.User) == "" {
		return nil, "", 0, fmt.Errorf("%w: postgresql dsn user is required", ErrDSNInvalid)
	}

	host := strings.TrimSpace(pgCfg.Host)
	isUnix := host == "" || strings.HasPrefix(host, "/")
	if isUnix {
		if policy.IsProduction || !policy.AllowUnixSocket {
			return nil, "", 0, fmt.Errorf("%w: unix socket postgresql dsn is not allowed", ErrDSNInvalid)
		}
		if pin != nil {
			return nil, "", 0, fmt.Errorf("%w: pinned execution credentials require tcp host and port", ErrDSNHostPortMismatch)
		}
	} else {
		if !hasExplicitPGHostAndPort(rawDSN) || pgCfg.Port == 0 {
			return nil, "", 0, fmt.Errorf("%w: postgresql dsn requires explicit TCP host and port", ErrDSNInvalid)
		}
		if strings.Contains(host, ",") {
			return nil, "", 0, fmt.Errorf("%w: multi-host postgresql dsn is not allowed", ErrDSNInvalid)
		}
		if err := policy.SSRF.ValidateHostname(host); err != nil {
			return nil, "", 0, fmt.Errorf("%w: host rejected by SSRF policy", ErrDSNTargetBlocked)
		}
		if pin != nil {
			if !strings.EqualFold(host, strings.TrimSpace(pin.Host)) || int(pgCfg.Port) != pin.Port {
				return nil, "", 0, ErrDSNHostPortMismatch
			}
		}
	}

	if policy.IsProduction {
		if pgCfg.TLSConfig == nil || pgCfg.TLSConfig.InsecureSkipVerify || strings.TrimSpace(pgCfg.TLSConfig.ServerName) == "" {
			return nil, "", 0, ErrDSNTLSRequired
		}
		if pgCfg.TLSConfig.MinVersion < tls.VersionTLS12 {
			pgCfg.TLSConfig.MinVersion = tls.VersionTLS12
		}
	} else if pgCfg.TLSConfig != nil && pgCfg.TLSConfig.MinVersion < tls.VersionTLS12 {
		pgCfg.TLSConfig.MinVersion = tls.VersionTLS12
	}

	if targetDB != "" {
		pgCfg.Database = targetDB
	}
	connectTimeout := clampDuration(policy.ConnectTimeout, defaultDriverTimeout)
	pgCfg.ConnectTimeout = clampDuration(pgCfg.ConnectTimeout, connectTimeout)

	if pgCfg.RuntimeParams == nil {
		pgCfg.RuntimeParams = make(map[string]string)
	}
	pgCfg.RuntimeParams["application_name"] = "controlhub-sqlexec"
	if stmtTimeout > 0 {
		pgCfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(stmtTimeout.Milliseconds(), 10)
	}

	if !isUnix {
		dialer := policy.SSRF.NewDialer(pgCfg.ConnectTimeout)
		pgCfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}
	return pgCfg, host, int(pgCfg.Port), nil
}

func openDedicatedMySQLDB(ctx context.Context, rawDSN, targetDB string, policy DSNPolicy, pin *TargetPin, rwTimeout time.Duration) (*sql.DB, error) {
	cfg, _, _, err := ParseAndHardenMySQLDSN(rawDSN, targetDB, policy, pin)
	if err != nil {
		return nil, err
	}
	if rwTimeout > 0 {
		cfg.ReadTimeout = rwTimeout
		cfg.WriteTimeout = rwTimeout
	}
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to initialize mysql connector", ErrTargetUnreachable)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	db.SetConnMaxLifetime(time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	return db, nil
}

func openDedicatedPGConn(ctx context.Context, rawDSN, targetDB string, policy DSNPolicy, pin *TargetPin, stmtTimeout time.Duration) (*pgx.Conn, error) {
	pgCfg, _, _, err := ParseAndHardenPGDSN(rawDSN, targetDB, policy, pin, stmtTimeout)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, pgCfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	return conn, nil
}

func validateRawDSNEnvelope(rawDSN string) error {
	if rawDSN == "" || len(rawDSN) > model.MaxDBExecDSNLen {
		return fmt.Errorf("%w: dsn must be between 1 and %d bytes", ErrDSNInvalid, model.MaxDBExecDSNLen)
	}
	if strings.TrimSpace(rawDSN) != rawDSN {
		return fmt.Errorf("%w: dsn must not have leading or trailing whitespace", ErrDSNInvalid)
	}
	for _, r := range rawDSN {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: dsn must not contain control characters", ErrDSNInvalid)
		}
	}
	return nil
}

func extractRawMySQLNetAddr(dsn, netName string) (string, bool) {
	prefix := netName + "("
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

func hasPGMultiHostSyntax(rawDSN string) bool {
	lower := strings.ToLower(rawDSN)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(rawDSN)
		if err != nil {
			return false
		}
		return strings.Contains(u.Host, ",") || strings.Contains(u.Query().Get("host"), ",") || strings.Contains(u.Query().Get("port"), ",")
	}
	kv := parsePGKeywordPairs(rawDSN)
	return strings.Contains(kv["host"], ",") || strings.Contains(kv["port"], ",")
}

func hasExplicitPGHostAndPort(rawDSN string) bool {
	lower := strings.ToLower(rawDSN)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(rawDSN)
		if err != nil {
			return false
		}
		h := strings.TrimSpace(u.Hostname())
		p := strings.TrimSpace(u.Port())
		if h == "" {
			h = strings.TrimSpace(u.Query().Get("host"))
		}
		if p == "" {
			p = strings.TrimSpace(u.Query().Get("port"))
		}
		return h != "" && p != ""
	}
	kv := parsePGKeywordPairs(rawDSN)
	return strings.TrimSpace(kv["host"]) != "" && strings.TrimSpace(kv["port"]) != ""
}

func parsePGKeywordPairs(raw string) map[string]string {
	out := make(map[string]string)
	i, n := 0, len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		kStart := i
		for i < n && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(raw[kStart:i]))
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n || raw[i] != '=' {
			break
		}
		i++
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		var val strings.Builder
		if raw[i] == '\'' {
			i++
			for i < n {
				if raw[i] == '\\' && i+1 < n {
					val.WriteByte(raw[i+1])
					i += 2
					continue
				}
				if raw[i] == '\'' {
					i++
					break
				}
				val.WriteByte(raw[i])
				i++
			}
		} else {
			for i < n && raw[i] != ' ' && raw[i] != '\t' {
				val.WriteByte(raw[i])
				i++
			}
		}
		if key != "" {
			out[key] = val.String()
		}
	}
	return out
}

func clampDuration(cur, max time.Duration) time.Duration {
	if cur <= 0 || cur > max {
		return max
	}
	return cur
}

// classifyCommitError fails closed on ANY uncertain tx.Commit() error:
// once COMMIT has been sent, every non-nil error (including MySQL ErrPktSync,
// EOF, network reset, timeout, context canceled, PG 40003, or unknown driver
// errors) MUST default to ExecOutcomeUnknown so the target DB lock stays held
// and the execution is NEVER auto-replayed. Only an explicit server-returned
// SQL error proving rollback returns ExecOutcomeFailed.
func classifyCommitError(err error) ExecOutcome {
	if err == nil {
		return ExecOutcomeSucceeded
	}
	if isProvenServerRollbackError(err) {
		return ExecOutcomeFailed
	}
	return ExecOutcomeUnknown
}

// isProvenServerRollbackError reports whether err is an explicit server-returned
// SQL error proving the transaction was rolled back and NOT committed.
func isProvenServerRollbackError(err error) bool {
	if err == nil || errors.Is(err, ErrCommitAmbiguous) {
		return false
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1048, 1062, 1205, 1206, 1213, 1264, 1290, 1292,
			1317, 1406, 1412, 1451, 1452, 1690, 1792, 1836,
			3024, 3100, 3101, 3102, 3572, 3819,
			8028, 9007: // TiDB schema-changed / write-conflict rollback codes
			return true
		default:
			return false
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		code := pgErr.Code
		// 40003 is statement_completion_unknown — NEVER proven rolled back!
		if code == "40003" {
			return false
		}
		if strings.HasPrefix(code, "22") ||
			strings.HasPrefix(code, "23") ||
			code == "25P02" ||
			code == "25006" ||
			code == "40000" ||
			code == "40001" ||
			code == "40002" ||
			code == "40P01" ||
			code == "55P03" {
			return true
		}
		return false
	}
	return false
}

func sanitizeDriverError(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "28P01" || pgErr.Code == "28000":
			return "authentication failed"
		case pgErr.Code == "42501":
			return "privilege denied"
		case pgErr.Code == "57014":
			return "statement timed out"
		case strings.HasPrefix(pgErr.Code, "23"):
			return "integrity constraint violation"
		case pgErr.Code == "40001" || pgErr.Code == "40P01":
			return "serialization or deadlock failure"
		default:
			return "postgresql execution error (" + pgErr.Code + ")"
		}
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1045, 1044:
			return "authentication or privilege denied"
		case 1205:
			return "innodb lock wait timeout exceeded"
		case 1213:
			return "innodb deadlock detected"
		case 1062, 1451, 1452:
			return "integrity constraint violation"
		default:
			return fmt.Sprintf("mysql execution error (%d)", me.Number)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "database operation timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "database operation canceled"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "ssrf"):
		return "target blocked by SSRF policy"
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate"):
		return "TLS verification failed"
	case strings.Contains(lower, "refused"):
		return "connection refused"
	case strings.Contains(lower, "timeout"):
		return "connection timed out"
	default:
		return "database operation failed"
	}
}
