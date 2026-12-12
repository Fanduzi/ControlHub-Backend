package config

import (
	"testing"
	"time"
)

func TestParseSchedulerConfig(t *testing.T) {
	t.Run("safe defaults", func(t *testing.T) {
		cfg, err := ParseSchedulerConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("ParseSchedulerConfig default: %v", err)
		}
		if !cfg.Enabled {
			t.Fatal("expected Enabled=true by default")
		}
		if cfg.PollInterval != DefaultSchedulerPollInterval {
			t.Fatalf("PollInterval = %v, want %v", cfg.PollInterval, DefaultSchedulerPollInterval)
		}
		if cfg.LeaseDuration != DefaultSchedulerLeaseDuration {
			t.Fatalf("LeaseDuration = %v, want %v", cfg.LeaseDuration, DefaultSchedulerLeaseDuration)
		}
		if cfg.Concurrency != DefaultSchedulerConcurrency {
			t.Fatalf("Concurrency = %d, want %d", cfg.Concurrency, DefaultSchedulerConcurrency)
		}
		if cfg.ProbeAllowPrivate {
			t.Fatal("expected ProbeAllowPrivate=false by default (fail-closed)")
		}
		if len(cfg.ProbeAllowCIDRs) != 0 {
			t.Fatalf("expected empty ProbeAllowCIDRs, got %v", cfg.ProbeAllowCIDRs)
		}
	})

	t.Run("valid overrides", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_BUILTIN_SCHEDULER":             "off",
			"CONTROLHUB_SCHEDULER_POLL_INTERVAL":       "15s",
			"CONTROLHUB_SCHEDULER_LEASE_DURATION":      "120s",
			"CONTROLHUB_SCHEDULER_CONCURRENCY":         "4",
			"CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE": "on",
			"CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS":   "10.10.0.0/16,172.16.0.0/12",
		}
		cfg, err := ParseSchedulerConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("ParseSchedulerConfig overrides: %v", err)
		}
		if cfg.Enabled || cfg.PollInterval != 15*time.Second || cfg.LeaseDuration != 120*time.Second ||
			cfg.Concurrency != 4 || !cfg.ProbeAllowPrivate || len(cfg.ProbeAllowCIDRs) != 2 {
			t.Fatalf("unexpected parsed config: %+v", cfg)
		}
	})

	invalidCases := []struct {
		name string
		env  map[string]string
	}{
		{"invalid scheduler bool true", map[string]string{"CONTROLHUB_BUILTIN_SCHEDULER": "true"}},
		{"invalid scheduler bool ON", map[string]string{"CONTROLHUB_BUILTIN_SCHEDULER": "ON"}},
		{"invalid scheduler bool padded", map[string]string{"CONTROLHUB_BUILTIN_SCHEDULER": " off"}},
		{"invalid allow private 1", map[string]string{"CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE": "1"}},
		{"poll too fast", map[string]string{"CONTROLHUB_SCHEDULER_POLL_INTERVAL": "1s"}},
		{"poll too slow", map[string]string{"CONTROLHUB_SCHEDULER_POLL_INTERVAL": "5m"}},
		{"lease too short", map[string]string{"CONTROLHUB_SCHEDULER_LEASE_DURATION": "10s"}},
		{"concurrency zero", map[string]string{"CONTROLHUB_SCHEDULER_CONCURRENCY": "0"}},
		{"concurrency above replica cap 8", map[string]string{"CONTROLHUB_SCHEDULER_CONCURRENCY": "9"}},
		{"concurrency too high", map[string]string{"CONTROLHUB_SCHEDULER_CONCURRENCY": "32"}},
		{"invalid cidr", map[string]string{"CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS": "not-a-cidr"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSchedulerConfig(func(k string) string { return tc.env[k] }); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
