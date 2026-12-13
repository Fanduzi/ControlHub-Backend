package config

import (
	"testing"
	"time"
)

func TestParseSQLExecConfig(t *testing.T) {
	// Defaults in production.
	cfg, err := ParseSQLExecConfig(func(string) string { return "" })
	if err != nil {
		t.Fatalf("ParseSQLExecConfig defaults: %v", err)
	}
	if !cfg.IsProduction || !cfg.AllowPrivate || cfg.AllowLoopback || cfg.AllowUnixSocket || !cfg.WorkerEnabled ||
		cfg.DeltaScopeBaseURL != "" || cfg.DeltaScopePreset != DefaultDeltaScopePreset || cfg.DeltaScopeTimeout != DefaultDeltaScopeTimeout {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	// Production rejects HTTP DeltaScope URL and loopback.
	if _, err := ParseSQLExecConfig(func(k string) string {
		if k == "CONTROLHUB_DELTASCOPE_BASE_URL" {
			return "http://deltascope.internal:8090"
		}
		return ""
	}); err == nil {
		t.Fatal("expected HTTP DeltaScope URL rejected in production")
	}
	if _, err := ParseSQLExecConfig(func(k string) string {
		if k == "CONTROLHUB_SQL_EXEC_ALLOW_LOOPBACK" {
			return "on"
		}
		return ""
	}); err == nil {
		t.Fatal("expected loopback rejected in production")
	}

	// Token without base URL rejected.
	if _, err := ParseSQLExecConfig(func(k string) string {
		if k == "CONTROLHUB_DELTASCOPE_API_TOKEN" {
			return "ds-secret"
		}
		return ""
	}); err == nil {
		t.Fatal("expected token without base URL rejected")
	}

	// Timeout > 5s rejected.
	if _, err := ParseSQLExecConfig(func(k string) string {
		if k == "CONTROLHUB_DELTASCOPE_TIMEOUT" {
			return "6s"
		}
		return ""
	}); err == nil {
		t.Fatal("expected timeout > 5s rejected")
	}

	// Nonproduction with explicit HTTP DeltaScope + preset + timeout + token.
	env := map[string]string{
		"CONTROLHUB_ENVIRONMENT":             "nonproduction",
		"CONTROLHUB_SQL_EXEC_ALLOW_LOOPBACK": "on",
		"CONTROLHUB_DELTASCOPE_BASE_URL":     "http://127.0.0.1:8090/",
		"CONTROLHUB_DELTASCOPE_PRESET":       "strict",
		"CONTROLHUB_DELTASCOPE_TIMEOUT":      "2500ms",
		"CONTROLHUB_DELTASCOPE_API_TOKEN":    "ds-key-1",
	}
	cfg2, err := ParseSQLExecConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ParseSQLExecConfig nonprod: %v", err)
	}
	if cfg2.IsProduction || !cfg2.AllowLoopback || cfg2.DeltaScopeBaseURL != "http://127.0.0.1:8090" ||
		cfg2.DeltaScopePreset != "strict" || cfg2.DeltaScopeTimeout != 2500*time.Millisecond || cfg2.DeltaScopeAPIToken != "ds-key-1" {
		t.Fatalf("unexpected nonprod config: %+v", cfg2)
	}
}
