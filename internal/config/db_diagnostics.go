package config

import (
	"errors"
	"net/netip"
	"strings"

	"github.com/fan/controlhub/internal/netprobe"
)

// DBDiagnosticsConfig controls SSRF, TLS, privilege-enforcement, remediation,
// and optional read-only HTTP integration policies for database diagnostics.
type DBDiagnosticsConfig struct {
	// IsProduction is true unless CONTROLHUB_ENVIRONMENT == "nonproduction".
	// In production, TLS verification is mandatory and overprivileged
	// diagnostic_ro credentials are rejected fail-closed.
	IsProduction bool
	// AllowPrivate permits RFC1918/ULA private database addresses (default true
	// so enterprise VPC databases are reachable unless explicitly restricted via
	// CONTROLHUB_DB_DIAG_ALLOW_PRIVATE=off or AllowCIDRs).
	AllowPrivate bool
	// AllowCIDRs optionally restricts reachable database IP addresses to an
	// explicit set of CIDR prefixes.
	AllowCIDRs []netip.Prefix
	// AllowLoopback permits loopback database addresses strictly when
	// CONTROLHUB_ENVIRONMENT=nonproduction.
	AllowLoopback bool
	// AllowUnixSocket permits unix socket DSNs strictly when
	// CONTROLHUB_ENVIRONMENT=nonproduction.
	AllowUnixSocket bool
	// AllowHardTerminate gates admin-only hard connection termination actions
	// (mysql_kill_connection, tidb_kill_connection, pg_terminate_backend).
	// Default false (fail-closed) unless CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE=on.
	AllowHardTerminate bool
	// BinlogServerAuthToken is an optional server-side secret read strictly from
	// CONTROLHUB_BINLOG_SERVER_AUTH_TOKEN (never stored in target JSON config).
	BinlogServerAuthToken string
	// BinlogServerAuthHeader specifies the HTTP header for BinlogServer auth
	// (default Authorization with Bearer scheme; e.g. X-API-Key sends raw token).
	BinlogServerAuthHeader string
	// TiCDCBearerToken is an optional server-side bearer token read strictly
	// from CONTROLHUB_TICDC_BEARER_TOKEN (never stored in target JSON config).
	TiCDCBearerToken string
}

// SSRFPolicy builds the dial-time netprobe.SSRFPolicy matching this config.
func (c DBDiagnosticsConfig) SSRFPolicy() netprobe.SSRFPolicy {
	return netprobe.SSRFPolicy{
		AllowPrivate:          c.AllowPrivate,
		AllowCIDRs:            c.AllowCIDRs,
		AllowLoopbackForTests: !c.IsProduction && c.AllowLoopback,
	}
}

// ParseDBDiagnosticsConfig parses and validates database diagnostics network
// and security policy environment variables.
func ParseDBDiagnosticsConfig(getenv func(string) string) (DBDiagnosticsConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"

	allowPrivateRaw := getenv("CONTROLHUB_DB_DIAG_ALLOW_PRIVATE")
	if allowPrivateRaw != "" && allowPrivateRaw != "on" && allowPrivateRaw != "off" {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_PRIVATE must be on or off")
	}
	allowPrivate := allowPrivateRaw != "off"

	allowLoopbackRaw := getenv("CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK")
	if allowLoopbackRaw != "" && allowLoopbackRaw != "on" && allowLoopbackRaw != "off" {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK must be on or off")
	}
	if allowLoopbackRaw == "on" && isProduction {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}

	allowUnixRaw := getenv("CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET")
	if allowUnixRaw != "" && allowUnixRaw != "on" && allowUnixRaw != "off" {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET must be on or off")
	}
	if allowUnixRaw == "on" && isProduction {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}

	allowHardTermRaw := getenv("CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE")
	if allowHardTermRaw != "" && allowHardTermRaw != "on" && allowHardTermRaw != "off" {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE must be on or off")
	}

	binlogAuthHeader := strings.TrimSpace(getenv("CONTROLHUB_BINLOG_SERVER_AUTH_HEADER"))
	if binlogAuthHeader != "" && !isValidHTTPHeaderName(binlogAuthHeader) {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_BINLOG_SERVER_AUTH_HEADER contains an invalid HTTP header name")
	}

	allowCIDRs, err := netprobe.ParseAllowCIDRs(getenv("CONTROLHUB_DB_DIAG_ALLOW_CIDRS"))
	if err != nil {
		return DBDiagnosticsConfig{}, errors.New("CONTROLHUB_DB_DIAG_ALLOW_CIDRS contains an invalid CIDR entry")
	}

	return DBDiagnosticsConfig{
		IsProduction:           isProduction,
		AllowPrivate:           allowPrivate,
		AllowCIDRs:             allowCIDRs,
		AllowLoopback:          allowLoopbackRaw == "on",
		AllowUnixSocket:        allowUnixRaw == "on",
		AllowHardTerminate:     allowHardTermRaw == "on",
		BinlogServerAuthToken:  strings.TrimSpace(getenv("CONTROLHUB_BINLOG_SERVER_AUTH_TOKEN")),
		BinlogServerAuthHeader: binlogAuthHeader,
		TiCDCBearerToken:       strings.TrimSpace(getenv("CONTROLHUB_TICDC_BEARER_TOKEN")),
	}, nil
}

func isValidHTTPHeaderName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}
