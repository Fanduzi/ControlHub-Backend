package config

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/netprobe"
)

const (
	DefaultSchedulerPollInterval  = 10 * time.Second
	MinSchedulerPollInterval      = 5 * time.Second
	MaxSchedulerPollInterval      = 60 * time.Second
	DefaultSchedulerLeaseDuration = 90 * time.Second
	MinSchedulerLeaseDuration     = 30 * time.Second
	MaxSchedulerLeaseDuration     = 300 * time.Second
	DefaultSchedulerConcurrency   = 8
	MinSchedulerConcurrency       = 1
	MaxSchedulerConcurrency       = 8
)

// SchedulerConfig governs the built-in multi-replica HA scheduler and its
// in-process netprobe SSRF guard (ADR-1, ADR-3, W1-P0-6).
type SchedulerConfig struct {
	Enabled           bool
	PollInterval      time.Duration
	LeaseDuration     time.Duration
	Concurrency       int
	ProbeAllowPrivate bool
	ProbeAllowCIDRs   []netip.Prefix
}

// ParseSchedulerConfig parses and validates built-in scheduler environment
// variables fail-closed.
//
// CONTROLHUB_BUILTIN_SCHEDULER defaults to "on" (exact "", "on", or "off").
// CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE defaults to "off" (exact "", "on", or "off").
func ParseSchedulerConfig(getenv func(string) string) (SchedulerConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	enabledRaw := getenv("CONTROLHUB_BUILTIN_SCHEDULER")
	enabled := true
	switch enabledRaw {
	case "", "on":
		enabled = true
	case "off":
		enabled = false
	default:
		return SchedulerConfig{}, errors.New("CONTROLHUB_BUILTIN_SCHEDULER must be unset, empty, \"on\", or \"off\" (exact match)")
	}

	pollInterval := DefaultSchedulerPollInterval
	if raw := strings.TrimSpace(getenv("CONTROLHUB_SCHEDULER_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < MinSchedulerPollInterval || d > MaxSchedulerPollInterval {
			return SchedulerConfig{}, errors.New("CONTROLHUB_SCHEDULER_POLL_INTERVAL must be a duration between 5s and 60s")
		}
		pollInterval = d
	}

	leaseDuration := DefaultSchedulerLeaseDuration
	if raw := strings.TrimSpace(getenv("CONTROLHUB_SCHEDULER_LEASE_DURATION")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < MinSchedulerLeaseDuration || d > MaxSchedulerLeaseDuration {
			return SchedulerConfig{}, errors.New("CONTROLHUB_SCHEDULER_LEASE_DURATION must be a duration between 30s and 300s")
		}
		leaseDuration = d
	}

	concurrency := DefaultSchedulerConcurrency
	if raw := strings.TrimSpace(getenv("CONTROLHUB_SCHEDULER_CONCURRENCY")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < MinSchedulerConcurrency || n > MaxSchedulerConcurrency {
			return SchedulerConfig{}, errors.New("CONTROLHUB_SCHEDULER_CONCURRENCY must be an integer between 1 and 8")
		}
		concurrency = n
	}

	allowPrivateRaw := getenv("CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE")
	allowPrivate := false
	switch allowPrivateRaw {
	case "", "off":
		allowPrivate = false
	case "on":
		allowPrivate = true
	default:
		return SchedulerConfig{}, errors.New("CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE must be unset, empty, \"on\", or \"off\" (exact match)")
	}

	allowCIDRs, err := netprobe.ParseAllowCIDRs(getenv("CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS"))
	if err != nil {
		return SchedulerConfig{}, errors.New("CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS contains an invalid CIDR entry")
	}

	return SchedulerConfig{
		Enabled:           enabled,
		PollInterval:      pollInterval,
		LeaseDuration:     leaseDuration,
		Concurrency:       concurrency,
		ProbeAllowPrivate: allowPrivate,
		ProbeAllowCIDRs:   allowCIDRs,
	}, nil
}

// ProbeSSRFPolicy builds the fail-closed in-process netprobe SSRFPolicy from
// the validated scheduler config (AllowLoopbackForTests is always false).
func (c SchedulerConfig) ProbeSSRFPolicy() netprobe.SSRFPolicy {
	return netprobe.SSRFPolicy{
		AllowPrivate: c.ProbeAllowPrivate,
		AllowCIDRs:   c.ProbeAllowCIDRs,
	}
}

// NormalizeControlPlaneDSN parses a MySQL control-plane DSN and normalizes
// driver time handling to UTC (Loc=time.UTC, ParseTime=true) with a default
// session time_zone='+00:00' when unset so Go time conversion and MySQL
// session/UTC clocks agree across scheduler, outbox, and escalation workers
// (Astra #9).
func NormalizeControlPlaneDSN(rawDSN string) (string, error) {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return "", errors.New("DATABASE_DSN is not set")
	}
	cfg, err := gomysql.ParseDSN(trimmed)
	if err != nil {
		return "", errors.New("DATABASE_DSN is not a valid MySQL DSN")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	if strings.TrimSpace(cfg.Params["time_zone"]) == "" {
		cfg.Params["time_zone"] = "'+00:00'"
	}
	return cfg.FormatDSN(), nil
}
