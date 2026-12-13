package config

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

const (
	DefaultDeltaScopePreset  = "safety"
	DefaultDeltaScopeTimeout = 3 * time.Second
	MaxDeltaScopeTimeout     = 5 * time.Second
)

// SQLExecConfig controls network/SSRF/TLS policy for managed SQL change
// execution credentials, optional DeltaScope Server HTTP audit integration,
// and the background HA execution worker.
type SQLExecConfig struct {
	IsProduction    bool
	AllowPrivate    bool
	AllowCIDRs      []netip.Prefix
	AllowLoopback   bool
	AllowUnixSocket bool
	WorkerEnabled   bool

	// Optional DeltaScope Server HTTP audit integration (POST /v1/audit).
	DeltaScopeBaseURL  string
	DeltaScopePreset   string
	DeltaScopeTimeout  time.Duration
	DeltaScopeAPIToken string
}

// SSRFPolicy returns the dial-time SSRF policy for managed SQL target DBs and
// the optional DeltaScope Server HTTP client.
func (c SQLExecConfig) SSRFPolicy() netprobe.SSRFPolicy {
	return netprobe.SSRFPolicy{
		AllowPrivate:          c.AllowPrivate,
		AllowCIDRs:            c.AllowCIDRs,
		AllowLoopbackForTests: !c.IsProduction && c.AllowLoopback,
	}
}

// ParseSQLExecConfig parses and validates managed SQL execution and optional
// DeltaScope Server environment variables.
func ParseSQLExecConfig(getenv func(string) string) (SQLExecConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"

	allowPrivateRaw := getenv("CONTROLHUB_SQL_EXEC_ALLOW_PRIVATE")
	if allowPrivateRaw != "" && allowPrivateRaw != "on" && allowPrivateRaw != "off" {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_PRIVATE must be on or off")
	}
	allowPrivate := allowPrivateRaw != "off"

	allowLoopbackRaw := getenv("CONTROLHUB_SQL_EXEC_ALLOW_LOOPBACK")
	if allowLoopbackRaw != "" && allowLoopbackRaw != "on" && allowLoopbackRaw != "off" {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_LOOPBACK must be on or off")
	}
	if allowLoopbackRaw == "on" && isProduction {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_LOOPBACK=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}

	allowUnixRaw := getenv("CONTROLHUB_SQL_EXEC_ALLOW_UNIX_SOCKET")
	if allowUnixRaw != "" && allowUnixRaw != "on" && allowUnixRaw != "off" {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_UNIX_SOCKET must be on or off")
	}
	if allowUnixRaw == "on" && isProduction {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_UNIX_SOCKET=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}

	allowCIDRs, err := netprobe.ParseAllowCIDRs(getenv("CONTROLHUB_SQL_EXEC_ALLOW_CIDRS"))
	if err != nil {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_ALLOW_CIDRS contains an invalid CIDR entry")
	}

	workerRaw := getenv("CONTROLHUB_SQL_EXEC_WORKER")
	if workerRaw != "" && workerRaw != "on" && workerRaw != "off" {
		return SQLExecConfig{}, errors.New("CONTROLHUB_SQL_EXEC_WORKER must be on or off")
	}
	workerEnabled := workerRaw != "off"

	dsBaseURL := strings.TrimSpace(getenv("CONTROLHUB_DELTASCOPE_BASE_URL"))
	if dsBaseURL != "" {
		parsed, pErr := url.Parse(dsBaseURL)
		if pErr != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			strings.TrimSpace(parsed.Hostname()) == "" || parsed.User != nil ||
			parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return SQLExecConfig{}, errors.New("CONTROLHUB_DELTASCOPE_BASE_URL must be a valid http(s) URL without credentials, query, or fragment")
		}
		if isProduction && parsed.Scheme != "https" {
			return SQLExecConfig{}, errors.New("CONTROLHUB_DELTASCOPE_BASE_URL requires https in production")
		}
		dsBaseURL = strings.TrimRight(parsed.String(), "/")
	}

	dsPreset := strings.ToLower(strings.TrimSpace(getenv("CONTROLHUB_DELTASCOPE_PRESET")))
	if dsPreset == "" {
		dsPreset = DefaultDeltaScopePreset
	}
	switch dsPreset {
	case "safety", "standard", "strict":
	default:
		return SQLExecConfig{}, errors.New("CONTROLHUB_DELTASCOPE_PRESET must be one of safety, standard, strict")
	}

	dsTimeout := DefaultDeltaScopeTimeout
	if rawTimeout := strings.TrimSpace(getenv("CONTROLHUB_DELTASCOPE_TIMEOUT")); rawTimeout != "" {
		d, dErr := time.ParseDuration(rawTimeout)
		if dErr != nil || d < 100*time.Millisecond || d > MaxDeltaScopeTimeout {
			return SQLExecConfig{}, errors.New("CONTROLHUB_DELTASCOPE_TIMEOUT must be a valid duration between 100ms and 5s")
		}
		dsTimeout = d
	}

	dsToken := strings.TrimSpace(getenv("CONTROLHUB_DELTASCOPE_API_TOKEN"))
	if dsToken != "" && dsBaseURL == "" {
		return SQLExecConfig{}, errors.New("CONTROLHUB_DELTASCOPE_API_TOKEN requires CONTROLHUB_DELTASCOPE_BASE_URL")
	}

	return SQLExecConfig{
		IsProduction:       isProduction,
		AllowPrivate:       allowPrivate,
		AllowCIDRs:         allowCIDRs,
		AllowLoopback:      allowLoopbackRaw == "on",
		AllowUnixSocket:    allowUnixRaw == "on",
		WorkerEnabled:      workerEnabled,
		DeltaScopeBaseURL:  dsBaseURL,
		DeltaScopePreset:   dsPreset,
		DeltaScopeTimeout:  dsTimeout,
		DeltaScopeAPIToken: dsToken,
	}, nil
}
