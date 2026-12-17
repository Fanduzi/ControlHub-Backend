package dbdiag

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

func TestEvaluatePGMXIDStatusAndOverviewBreaches(t *testing.T) {
	if got := EvaluatePGMXIDStatus(nil); got != model.DBDiagStatusHealthy {
		t.Fatalf("EvaluatePGMXIDStatus(nil) = %q, want healthy", got)
	}
	cases := []struct {
		pct  float64
		want string
	}{
		{0.0, model.DBDiagStatusHealthy},
		{49.99, model.DBDiagStatusHealthy},
		{50.0, model.DBDiagStatusWarning},
		{74.99, model.DBDiagStatusWarning},
		{75.0, model.DBDiagStatusCritical},
		{99.5, model.DBDiagStatusCritical},
	}
	for _, tc := range cases {
		p := tc.pct
		if got := EvaluatePGMXIDStatus(&p); got != tc.want {
			t.Fatalf("EvaluatePGMXIDStatus(%.2f) = %q, want %q", tc.pct, got, tc.want)
		}
	}

	// Overview breach generation: warn promotes status without critical breach; >=75 emits pg_mxid_wraparound breach.
	warnPct := 55.0
	st, breaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{},
		model.DBDiagReplicationSummary{},
		model.DBDiagDeadlocksSummary{},
		&model.DBDiagPGBloatXIDSummary{
			Status:            model.DBDiagCapAvailable,
			MXIDWraparoundPct: &warnPct,
		},
		nil,
		model.DefaultDBDiagThresholds(),
	)
	if st != model.DBDiagStatusWarning || len(breaches) != 0 {
		t.Fatalf("warn mxid overview = (%q, %+v), want (warning, empty breaches)", st, breaches)
	}

	critPct := 76.25
	st, breaches = EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{},
		model.DBDiagReplicationSummary{},
		model.DBDiagDeadlocksSummary{},
		&model.DBDiagPGBloatXIDSummary{
			Status:            model.DBDiagCapAvailable,
			MXIDWraparoundPct: &critPct,
		},
		nil,
		model.DefaultDBDiagThresholds(),
	)
	if st != model.DBDiagStatusCritical {
		t.Fatalf("crit mxid status = %q, want critical", st)
	}
	if !slices.ContainsFunc(breaches, func(b CriticalBreach) bool { return b.Category == "pg_mxid_wraparound" }) {
		t.Fatalf("expected pg_mxid_wraparound breach, got %+v", breaches)
	}
}

func TestEvaluatePGIdleInTxStatusAndOverviewBreaches(t *testing.T) {
	if got := EvaluatePGIdleInTxStatus(nil); got != model.DBDiagStatusHealthy {
		t.Fatalf("nil summary = %q, want healthy", got)
	}

	cases := []struct {
		name string
		in   model.PGIdleInTxSummary
		want string
	}{
		{
			name: "healthy below thresholds",
			in:   model.PGIdleInTxSummary{IdleInTxCount: 9, MaxIdleInTxSec: 299},
			want: model.DBDiagStatusHealthy,
		},
		{
			name: "warning by count >= 10",
			in:   model.PGIdleInTxSummary{IdleInTxCount: 10, MaxIdleInTxSec: 15},
			want: model.DBDiagStatusWarning,
		},
		{
			name: "warning by duration >= 300s",
			in:   model.PGIdleInTxSummary{IdleInTxCount: 1, MaxIdleInTxSec: 300},
			want: model.DBDiagStatusWarning,
		},
		{
			name: "warning at 600s when NOT holding backend_xmin",
			in: model.PGIdleInTxSummary{
				IdleInTxCount:  1,
				MaxIdleInTxSec: 600,
				Sessions:       []model.PGIdleInTxSessionItem{{PID: 10, IdleDurationSec: 600, HoldingBackendXmin: false}},
			},
			want: model.DBDiagStatusWarning,
		},
		{
			name: "critical at 600s when holding backend_xmin via flag",
			in: model.PGIdleInTxSummary{
				IdleInTxCount:         1,
				MaxIdleInTxSec:        600,
				HasHoldingBackendXmin: true,
				MaxIdleHoldingXminSec: 600,
			},
			want: model.DBDiagStatusCritical,
		},
		{
			name: "critical at 600s when holding backend_xmin via session list",
			in: model.PGIdleInTxSummary{
				IdleInTxCount:  1,
				MaxIdleInTxSec: 605,
				Sessions:       []model.PGIdleInTxSessionItem{{PID: 20, IdleDurationSec: 605, HoldingBackendXmin: true}},
			},
			want: model.DBDiagStatusCritical,
		},
		{
			name: "critical at 1800s even without backend_xmin",
			in:   model.PGIdleInTxSummary{IdleInTxCount: 1, MaxIdleInTxSec: 1800},
			want: model.DBDiagStatusCritical,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluatePGIdleInTxStatus(&tc.in); got != tc.want {
				t.Fatalf("EvaluatePGIdleInTxStatus(%+v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Overview breach emitted on critical idle-in-tx.
	st, breaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{
			PGIdleInTx: &model.PGIdleInTxSummary{
				IdleInTxCount:         2,
				MaxIdleInTxSec:        900,
				OldestXminAgeSec:      950,
				HasHoldingBackendXmin: true,
				MaxIdleHoldingXminSec: 900,
			},
		},
		model.DBDiagReplicationSummary{},
		model.DBDiagDeadlocksSummary{},
		nil, nil, model.DefaultDBDiagThresholds(),
	)
	if st != model.DBDiagStatusCritical {
		t.Fatalf("overview status = %q, want critical", st)
	}
	if !slices.ContainsFunc(breaches, func(b CriticalBreach) bool { return b.Category == "pg_idle_in_tx" }) {
		t.Fatalf("expected pg_idle_in_tx breach, got %+v", breaches)
	}
}

func TestRedactPGQueryPreview(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantSub   []string
		forbidSub []string
		wantExact string
	}{
		{
			name:      "insufficient privilege collapses to empty",
			in:        "<insufficient privilege>",
			wantExact: "",
		},
		{
			name:      "single-quoted strings with escaped quotes and numbers redacted while preserving identifiers",
			in:        "UPDATE public.orders_v2 SET email = 'o''connor@corp.com', amount = 12345.67, retry = -4 WHERE id = 9991",
			wantSub:   []string{"UPDATE public.orders_v2 SET email = '?'", "amount = ?", "WHERE id = ?"},
			forbidSub: []string{"o''connor", "corp.com", "12345", "9991"},
		},
		{
			name:      "dollar-quoted strings redacted",
			in:        "SELECT $tag$super secret token 999$tag$, $$another secret$$ FROM tbl_2",
			wantSub:   []string{"SELECT '?', '?' FROM tbl_2"},
			forbidSub: []string{"super secret", "another secret", "999"},
		},
		{
			name:      "whitespace collapsed and capped at 160 runes",
			in:        "SELECT   " + strings.Repeat("col_a, ", 40) + "id FROM public.orders WHERE secret = 'leak_me'",
			forbidSub: []string{"leak_me"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactPGQueryPreview(tc.in)
			if tc.wantExact != "" || tc.in == "<insufficient privilege>" {
				if got != tc.wantExact {
					t.Fatalf("RedactPGQueryPreview(%q) = %q, want %q", tc.in, got, tc.wantExact)
				}
				return
			}
			if utf8.RuneCountInString(got) > 160 {
				t.Fatalf("rune count %d exceeds 160: %q", utf8.RuneCountInString(got), got)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Fatalf("expected %q to contain %q", got, sub)
				}
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Fatalf("expected %q NOT to contain secret/literal %q", got, bad)
				}
			}
		})
	}
}

func TestEvaluatePGMaintenanceAdvisor_V1190RepackEligibilityXIDAndIdleInTx(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute)

	const sixtyFourMB = 64 * 1024 * 1024
	tables := []RawPGTableMaintenance{
		// Eligible via >=30% dead ratio AND >=64MB with PK.
		{
			SchemaName: "public", TableName: `orders"2026`,
			LiveTuples: 70000, DeadTuples: 30000, TableSizeBytes: sixtyFourMB,
			HasPrimaryOrUniqueKey: true, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts,
		},
		// Eligible via >=100,000 dead tuples AND >=25% dead ratio even if <64MB.
		{
			SchemaName: "app", TableName: "events",
			LiveTuples: 280000, DeadTuples: 100000, TableSizeBytes: 32 * 1024 * 1024,
			HasPrimaryOrUniqueKey: true, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts,
		},
		// NOT eligible: meets bloat thresholds but lacks PK/NOT NULL UNIQUE key.
		{
			SchemaName: "public", TableName: "heap_only",
			LiveTuples: 100000, DeadTuples: 120000, TableSizeBytes: 128 * 1024 * 1024,
			HasPrimaryOrUniqueKey: false, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts,
		},
		// NOT eligible: <64MB and <100k dead tuples even with high dead ratio.
		{
			SchemaName: "public", TableName: "small_bloated",
			LiveTuples: 10000, DeadTuples: 10000, TableSizeBytes: 16 * 1024 * 1024,
			HasPrimaryOrUniqueKey: true, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts,
		},
	}

	freezeTables := make([]model.DBDiagPGFreezeAgeTableItem, 0, 14)
	for i := 0; i < 14; i++ {
		sqlTxt := model.FormatPGVacuumFreezeAnalyzeSQL("public", fmt.Sprintf("tbl_%02d", i))
		freezeTables = append(freezeTables, model.DBDiagPGFreezeAgeTableItem{
			SchemaName:     "public",
			TableName:      fmt.Sprintf("tbl_%02d", i),
			XIDAge:         uint64(100_000_000 - i*1000),
			MXIDAge:        uint64(50_000_000 - i*500),
			TableSizeBytes: 1024 * 1024,
			SuggestedSQL:   sqlTxt,
		})
	}
	// Inject a system schema entry to confirm filtering.
	freezeTables = append(freezeTables, model.DBDiagPGFreezeAgeTableItem{
		SchemaName: "pg_catalog", TableName: "pg_class", XIDAge: 999_999_999,
	})

	sessions := make([]model.PGIdleInTxSessionItem, 0, 20)
	for i := 0; i < 20; i++ {
		sessions = append(sessions, model.PGIdleInTxSessionItem{
			PID:                int32(1000 + i),
			BackendStart:       now.Add(-time.Hour).Format(time.RFC3339Nano),
			Usename:            "app_rw",
			ApplicationName:    "checkout-api",
			State:              "idle in transaction",
			XactDurationSec:    uint64(700 - i),
			IdleDurationSec:    uint64(650 - i),
			HoldingBackendXmin: i == 0,
			QueryPreview:       "UPDATE public.orders SET status = ?",
		})
	}

	resp := EvaluatePGMaintenanceAdvisor(42, "orders_pg", PGMaintenanceAdvisorResult{
		CollectedAt: now,
		Tables:      tables,
		XIDHealth: &RawPGXIDHealth{
			XIDAge:             100_000_000,
			XIDFreezeMaxAge:    200_000_000,
			MXIDAge:            1_200_000_000,
			MXIDFreezeMaxAge:   400_000_000,
			TopFreezeAgeTables: freezeTables,
		},
		IdleInTx: &model.PGIdleInTxSummary{
			IdleInTxCount:         20,
			MaxIdleInTxSec:        650,
			OldestXminAgeSec:      700,
			HasHoldingBackendXmin: true,
			MaxIdleHoldingXminSec: 650,
			Sessions:              sessions,
		},
	})

	byName := make(map[string]model.PGTableMaintenanceItem, len(resp.Tables))
	for _, item := range resp.Tables {
		byName[item.TableName] = item
	}

	ordersItem := byName[`orders"2026`]
	if !ordersItem.HasPrimaryOrUniqueKey || !ordersItem.RepackEligible || ordersItem.RepackTarget != `"public"."orders""2026"` {
		t.Fatalf("orders\"2026 repack fields = %+v, want eligible with quoted target", ordersItem)
	}
	eventsItem := byName["events"]
	if !eventsItem.HasPrimaryOrUniqueKey || !eventsItem.RepackEligible || eventsItem.RepackTarget != `"app"."events"` {
		t.Fatalf("events repack fields = %+v, want eligible with quoted target", eventsItem)
	}
	heapItem := byName["heap_only"]
	if heapItem.HasPrimaryOrUniqueKey || heapItem.RepackEligible || heapItem.RepackTarget != "" {
		t.Fatalf("heap_only must NOT be repackEligible: %+v", heapItem)
	}
	smallItem := byName["small_bloated"]
	if !smallItem.HasPrimaryOrUniqueKey || smallItem.RepackEligible || smallItem.RepackTarget != "" {
		t.Fatalf("small_bloated must NOT be repackEligible: %+v", smallItem)
	}

	if resp.XIDHealth == nil {
		t.Fatal("expected non-nil XIDHealth")
	}
	if resp.XIDHealth.Status != model.DBDiagStatusWarning {
		t.Fatalf("XIDHealth.Status = %q, want warning", resp.XIDHealth.Status)
	}
	if len(resp.XIDHealth.TopFreezeAgeTables) != model.PGAdvisorMaxFreezeAgeTables {
		t.Fatalf("len(TopFreezeAgeTables) = %d, want %d", len(resp.XIDHealth.TopFreezeAgeTables), model.PGAdvisorMaxFreezeAgeTables)
	}
	for _, ft := range resp.XIDHealth.TopFreezeAgeTables {
		if ft.SchemaName == "pg_catalog" {
			t.Fatalf("system schema pg_catalog leaked into TopFreezeAgeTables: %+v", ft)
		}
		if !strings.HasPrefix(ft.SuggestedSQL, "VACUUM (FREEZE, ANALYZE) ") {
			t.Fatalf("unexpected freeze suggestedSql: %q", ft.SuggestedSQL)
		}
	}

	if resp.IdleInTxSummary == nil {
		t.Fatal("expected non-nil IdleInTxSummary")
	}
	if resp.IdleInTxSummary.Status != model.DBDiagStatusCritical {
		t.Fatalf("IdleInTxSummary.Status = %q, want critical", resp.IdleInTxSummary.Status)
	}
	if len(resp.IdleInTxSummary.Sessions) != model.PGAdvisorMaxIdleInTxSessions {
		t.Fatalf("len(IdleInTxSummary.Sessions) = %d, want %d", len(resp.IdleInTxSummary.Sessions), model.PGAdvisorMaxIdleInTxSessions)
	}

	// TrackCountsDisabled must suppress repackEligible/repackTarget too.
	suppressed := EvaluatePGMaintenanceAdvisor(42, "orders_pg", PGMaintenanceAdvisorResult{
		CollectedAt:         now,
		TrackCountsDisabled: true,
		Tables:              tables,
	})
	for _, item := range suppressed.Tables {
		if item.RepackEligible || item.RepackTarget != "" {
			t.Fatalf("TrackCountsDisabled must suppress repack recommendation: %+v", item)
		}
	}
}
