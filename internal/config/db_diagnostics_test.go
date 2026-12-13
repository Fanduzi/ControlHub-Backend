package config

import "testing"

func TestParseDBDiagnosticsConfig(t *testing.T) {
	t.Run("production defaults", func(t *testing.T) {
		cfg, err := ParseDBDiagnosticsConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("ParseDBDiagnosticsConfig: %v", err)
		}
		if !cfg.IsProduction || !cfg.AllowPrivate || cfg.AllowLoopback || cfg.AllowUnixSocket || cfg.AllowHardTerminate || len(cfg.AllowCIDRs) != 0 {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
		if cfg.SSRFPolicy().AllowLoopbackForTests {
			t.Fatal("loopback must stay disabled in production")
		}
	})

	t.Run("loopback and unix socket rejected in production", func(t *testing.T) {
		if _, err := ParseDBDiagnosticsConfig(func(k string) string {
			if k == "CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK" {
				return "on"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error enabling loopback in production")
		}
		if _, err := ParseDBDiagnosticsConfig(func(k string) string {
			if k == "CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET" {
				return "on"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error enabling unix socket in production")
		}
	})

	t.Run("nonproduction loopback, CIDRs, and allowPrivate off", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":               "nonproduction",
			"CONTROLHUB_DB_DIAG_ALLOW_PRIVATE":     "off",
			"CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK":    "on",
			"CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET": "on",
			"CONTROLHUB_DB_DIAG_ALLOW_CIDRS":       "10.10.0.0/16,192.168.1.0/24",
		}
		cfg, err := ParseDBDiagnosticsConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("ParseDBDiagnosticsConfig nonprod: %v", err)
		}
		if cfg.IsProduction || cfg.AllowPrivate || !cfg.AllowLoopback || !cfg.AllowUnixSocket || len(cfg.AllowCIDRs) != 2 {
			t.Fatalf("unexpected nonprod cfg: %+v", cfg)
		}
		if !cfg.SSRFPolicy().AllowLoopbackForTests {
			t.Fatal("expected AllowLoopbackForTests=true in nonproduction with CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK=on")
		}
	})

	t.Run("invalid values fail closed", func(t *testing.T) {
		for _, bad := range []map[string]string{
			{"CONTROLHUB_DB_DIAG_ALLOW_PRIVATE": "true"},
			{"CONTROLHUB_DB_DIAG_ALLOW_LOOPBACK": "yes"},
			{"CONTROLHUB_DB_DIAG_ALLOW_UNIX_SOCKET": "1"},
			{"CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE": "true"},
			{"CONTROLHUB_BINLOG_SERVER_AUTH_HEADER": "Bad Header\r\n"},
			{"CONTROLHUB_DB_DIAG_ALLOW_CIDRS": "not-a-cidr"},
		} {
			if _, err := ParseDBDiagnosticsConfig(func(k string) string { return bad[k] }); err == nil {
				t.Fatalf("expected error for %v", bad)
			}
		}
	})

	t.Run("hard terminate and optional HTTP auth env vars", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE": "on",
			"CONTROLHUB_BINLOG_SERVER_AUTH_TOKEN":     "bs-tok",
			"CONTROLHUB_BINLOG_SERVER_AUTH_HEADER":    "X-API-Key",
			"CONTROLHUB_TICDC_BEARER_TOKEN":           "cdc-tok",
		}
		cfg, err := ParseDBDiagnosticsConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("ParseDBDiagnosticsConfig: %v", err)
		}
		if !cfg.AllowHardTerminate || cfg.BinlogServerAuthToken != "bs-tok" || cfg.BinlogServerAuthHeader != "X-API-Key" || cfg.TiCDCBearerToken != "cdc-tok" {
			t.Fatalf("unexpected wave 2 cfg: %+v", cfg)
		}
	})
}
