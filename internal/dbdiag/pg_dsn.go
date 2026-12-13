package dbdiag

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

// ParseAndHardenPGDSN validates a PostgreSQL DSN via pgx/v5.ParseConfig,
// rejects multi-host DSNs, enforces explicit single TCP host & port (forbidding
// unix sockets unless explicitly allowed in nonproduction without a CMDB pin),
// verifies exact CMDB (host, port) pinning, requires sslmode=verify-full (or
// verified CA+hostname pinning) in production, binds dial-time SSRF controls,
// and clamps connect/statement timeouts to <= 5s.
func ParseAndHardenPGDSN(rawDSN string, policy DSNPolicy, pin *TargetPin, readOnly bool) (*pgx.ConnConfig, string, int, error) {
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
			return nil, "", 0, fmt.Errorf("%w: pinned diagnostic targets require tcp host and port", ErrDSNHostPortMismatch)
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
		// In production, require full verified TLS (CA + hostname pinning, i.e. sslmode=verify-full).
		// pgx sets InsecureSkipVerify=true for require and verify-ca; only verify-full
		// leaves InsecureSkipVerify=false with a non-empty ServerName.
		if pgCfg.TLSConfig == nil || pgCfg.TLSConfig.InsecureSkipVerify || strings.TrimSpace(pgCfg.TLSConfig.ServerName) == "" {
			return nil, "", 0, ErrDSNTLSRequired
		}
		if pgCfg.TLSConfig.MinVersion < tls.VersionTLS12 {
			pgCfg.TLSConfig.MinVersion = tls.VersionTLS12
		}
	} else if pgCfg.TLSConfig != nil && pgCfg.TLSConfig.MinVersion < tls.VersionTLS12 {
		pgCfg.TLSConfig.MinVersion = tls.VersionTLS12
	}

	maxTimeout := policy.MaxTimeout
	if maxTimeout <= 0 || maxTimeout > defaultDriverTimeout {
		maxTimeout = defaultDriverTimeout
	}
	pgCfg.ConnectTimeout = clampDuration(pgCfg.ConnectTimeout, maxTimeout)

	if pgCfg.RuntimeParams == nil {
		pgCfg.RuntimeParams = make(map[string]string)
	}
	pgCfg.RuntimeParams["application_name"] = "controlhub-dbdiag"
	stmtTimeoutMs := int(maxTimeout.Milliseconds())
	if stmtTimeoutMs <= 0 || stmtTimeoutMs > 5000 {
		stmtTimeoutMs = 5000
	}
	pgCfg.RuntimeParams["statement_timeout"] = strconv.Itoa(stmtTimeoutMs)
	if readOnly {
		pgCfg.RuntimeParams["default_transaction_read_only"] = "on"
	}

	if !isUnix {
		dialer := policy.SSRF.NewDialer(pgCfg.ConnectTimeout)
		pgCfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	return pgCfg, host, int(pgCfg.Port), nil
}

func openHardenedPGConn(ctx context.Context, rawDSN string, policy DSNPolicy, pin *TargetPin, readOnly bool) (*pgx.Conn, error) {
	pgCfg, _, _, err := ParseAndHardenPGDSN(rawDSN, policy, pin, readOnly)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, pgCfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTargetUnreachable, sanitizePGDriverError(err))
	}
	return conn, nil
}

func hasPGMultiHostSyntax(rawDSN string) bool {
	lower := strings.ToLower(rawDSN)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		u, err := url.Parse(rawDSN)
		if err != nil {
			return false
		}
		if strings.Contains(u.Host, ",") {
			return true
		}
		if strings.Contains(u.Query().Get("host"), ",") || strings.Contains(u.Query().Get("port"), ",") {
			return true
		}
		return false
	}
	kv := parsePGKeywordPairs(rawDSN)
	if strings.Contains(kv["host"], ",") || strings.Contains(kv["port"], ",") {
		return true
	}
	return false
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
	i := 0
	n := len(raw)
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

func isPGPermissionDenied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func isPGUndefinedObject(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "42P01", "42703", "42883", "42704":
		return true
	default:
		return false
	}
}

func isPGPrerequisiteState(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55000"
}

func isPGTransportOrTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// 57014 = query_canceled (e.g. statement_timeout), 08xxx = connection exception
		return pgErr.Code == "57014" || strings.HasPrefix(pgErr.Code, "08")
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unexpected eof") ||
		strings.Contains(lower, "conn closed") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "failed to receive message")
}

func sanitizePGDriverError(err error) string {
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
		case pgErr.Code == "53300":
			return "too many connections"
		case pgErr.Code == "57014":
			return "statement timed out"
		default:
			return "postgresql error"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "connection timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "request canceled"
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
		return "connection failed"
	}
}
