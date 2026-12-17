package model

import (
	"math"
	"testing"
	"time"
)

func TestQuotePGIdentifier(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{"simple", "orders", `"orders"`, true},
		{"double quote escaped", `weird"table`, `"weird""table"`, true},
		{"sql injection payload safely quoted", `a"; DROP TABLE users; --`, `"a""; DROP TABLE users; --"`, true},
		{"empty rejected", "", "", false},
		{"nul rejected", "bad\x00tbl", "", false},
		{"newline rejected", "bad\ntbl", "", false},
		{"cr rejected", "bad\rtbl", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := QuotePGIdentifier(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("QuotePGIdentifier(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestFormatPGMaintenanceSQL(t *testing.T) {
	if got := FormatPGVacuumAnalyzeSQL("public", "orders"); got != `VACUUM (ANALYZE) "public"."orders";` {
		t.Fatalf("FormatPGVacuumAnalyzeSQL = %q", got)
	}
	if got := FormatPGVacuumAnalyzeSQL(`my"schema`, `ord"ers`); got != `VACUUM (ANALYZE) "my""schema"."ord""ers";` {
		t.Fatalf("FormatPGVacuumAnalyzeSQL escaped = %q", got)
	}
	if got := FormatPGVacuumAnalyzeSQL("public", "bad\x00tbl"); got != "" {
		t.Fatalf("expected empty SQL on NUL identifier, got %q", got)
	}
	if got := FormatPGDropIndexConcurrentlySQL("public", "idx_orders_legacy"); got != `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_orders_legacy";` {
		t.Fatalf("FormatPGDropIndexConcurrentlySQL = %q", got)
	}
	if got := FormatPGDropIndexConcurrentlySQL("public", `idx_"weird`); got != `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_""weird";` {
		t.Fatalf("FormatPGDropIndexConcurrentlySQL escaped = %q", got)
	}
	if got := FormatPGDropIndexConcurrentlySQL("pub\x00lic", "idx_a"); got != "" {
		t.Fatalf("expected empty DROP INDEX SQL on NUL schema, got %q", got)
	}
}

func TestClassifyPGTableMaintenance(t *testing.T) {
	ts := time.Date(2026, 12, 17, 7, 0, 0, 0, time.UTC)

	t.Run("critical high ratio >= 20% and dead >= 10k", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "orders", 30000, 10000, 10, 100, &ts, &ts, &ts)
		if pct != 25.0 || sev != PGAdvisorSeverityCritical || act != PGAdvisorActionVacuumAnalyze || sql != `VACUUM (ANALYZE) "public"."orders";` {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("critical massive dead >= 100k and ratio >= 10%", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "events", 800000, 100000, 5, 500, &ts, &ts, &ts)
		if pct != 11.11 || sev != PGAdvisorSeverityCritical || act != PGAdvisorActionVacuumAnalyze || sql == "" {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("warning dead >= 1k and ratio >= 10%", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "sessions", 8000, 1000, 10, 100, &ts, &ts, &ts)
		if pct != 11.11 || sev != PGAdvisorSeverityWarning || act != PGAdvisorActionVacuumAnalyze || sql != `VACUUM (ANALYZE) "public"."sessions";` {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("warning dead >= 10k and ratio >= 5%", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "ledger", 180000, 10000, 10, 100, &ts, &ts, &ts)
		if pct != 5.26 || sev != PGAdvisorSeverityWarning || act != PGAdvisorActionVacuumAnalyze || sql == "" {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("warning never analyzed or vacuumed large table", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "cold_import", 15000, 0, 5, 50, nil, nil, nil)
		if pct != 0 || sev != PGAdvisorSeverityWarning || act != PGAdvisorActionVacuumAnalyze || sql != `VACUUM (ANALYZE) "public"."cold_import";` {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("warning seq scan hotspot with healthy bloat", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "audit_logs", 50000, 100, 500, 20, &ts, &ts, &ts)
		if pct != 0.2 || sev != PGAdvisorSeverityWarning || act != PGAdvisorActionReviewIndex || sql != "" {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("healthy table", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "users", 50000, 200, 20, 5000, &ts, &ts, &ts)
		if pct != 0.4 || sev != PGAdvisorSeverityHealthy || act != PGAdvisorActionNone || sql != "" {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("zero tuples safe division", func(t *testing.T) {
		pct, sev, act, sql := ClassifyPGTableMaintenance("public", "empty_tbl", 0, 0, 0, 0, nil, nil, nil)
		if pct != 0 || sev != PGAdvisorSeverityHealthy || act != PGAdvisorActionNone || sql != "" {
			t.Fatalf("got pct=%.2f sev=%q act=%q sql=%q", pct, sev, act, sql)
		}
	})

	t.Run("overflow safe seq scan check", func(t *testing.T) {
		if IsPGSeqScanHotspot(20000, math.MaxUint64, math.MaxUint64/2) {
			t.Fatal("expected false when idxScan*3 would overflow uint64")
		}
	})
}
