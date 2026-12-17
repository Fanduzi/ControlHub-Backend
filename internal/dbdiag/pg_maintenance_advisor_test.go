package dbdiag

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestEvaluatePGMaintenanceAdvisor_ClassificationSortingFilteringAndCaps(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Hour)

	rawTables := []RawPGTableMaintenance{
		{SchemaName: "pg_catalog", TableName: "pg_class", LiveTuples: 50000, DeadTuples: 20000}, // excluded system schema
		{SchemaName: "public", TableName: "users", LiveTuples: 50000, DeadTuples: 200, TableSizeBytes: 8192000, SeqScan: 5, IdxScan: 5000, LastVacuumAt: &ts, LastAnalyzeAt: &ts},
		{SchemaName: "public", TableName: "audit_logs", LiveTuples: 25000, DeadTuples: 50, TableSizeBytes: 4096000, SeqScan: 450, IdxScan: 10, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts},
		{SchemaName: "public", TableName: "cold_table", LiveTuples: 20000, DeadTuples: 0, TableSizeBytes: 2048000, SeqScan: 10, IdxScan: 10}, // never analyzed/vacuumed -> warning
		{SchemaName: "public", TableName: `orders"2026`, LiveTuples: 30000, DeadTuples: 15000, TableSizeBytes: 64000000, SeqScan: 20, IdxScan: 900, LastAutovacuumAt: &ts, LastAnalyzeAt: &ts},
		{SchemaName: "public", TableName: "bad\x00tbl", LiveTuples: 10000, DeadTuples: 15000, TableSizeBytes: 1024, LastAnalyzeAt: &ts},
	}

	rawUnused := []RawPGUnusedIndex{
		{SchemaName: "public", TableName: "orders", IndexName: "orders_pkey", IndexSizeBytes: 99999999, IdxScan: 0, IsPrimary: true},
		{SchemaName: "public", TableName: "orders", IndexName: "orders_code_uk", IndexSizeBytes: 88888888, IdxScan: 0, IsUnique: true},
		{SchemaName: "public", TableName: "orders", IndexName: "idx_orders_used", IndexSizeBytes: 77777777, IdxScan: 5},
		{SchemaName: "pg_toast", TableName: "pg_toast_1", IndexName: "pg_toast_1_idx", IndexSizeBytes: 66666666, IdxScan: 0},
		{SchemaName: "public", TableName: "orders", IndexName: "idx_small", IndexSizeBytes: 1048576, IdxScan: 0},
		{SchemaName: "public", TableName: "orders", IndexName: `idx_"legacy`, IndexSizeBytes: 52428800, IdxScan: 0},
	}

	resp := EvaluatePGMaintenanceAdvisor(12, "orders_pg", PGMaintenanceAdvisorResult{
		CollectedAt:   now,
		Tables:        rawTables,
		UnusedIndexes: rawUnused,
	})

	if resp.DatabaseID != 12 || resp.DatabaseName != "orders_pg" || resp.Engine != model.DBDiagEnginePostgreSQL {
		t.Fatalf("unexpected header: %+v", resp)
	}
	if resp.Summary.TablesAnalyzed != 5 {
		t.Fatalf("TablesAnalyzed = %d, want 5", resp.Summary.TablesAnalyzed)
	}
	if resp.Summary.BloatCriticalCount != 2 {
		t.Fatalf("BloatCriticalCount = %d, want 2", resp.Summary.BloatCriticalCount)
	}
	if resp.Summary.BloatWarningCount != 1 {
		t.Fatalf("BloatWarningCount = %d, want 1 (cold_table only; audit_logs is review_index)", resp.Summary.BloatWarningCount)
	}
	if resp.Summary.UnusedIndexCount != 2 {
		t.Fatalf("UnusedIndexCount = %d, want 2", resp.Summary.UnusedIndexCount)
	}
	if resp.Summary.UnusedIndexReclaimableBytes != 52428800+1048576 {
		t.Fatalf("UnusedIndexReclaimableBytes = %d, want %d", resp.Summary.UnusedIndexReclaimableBytes, 52428800+1048576)
	}
	if resp.Summary.SeqScanHotspotCount != 1 {
		t.Fatalf("SeqScanHotspotCount = %d, want 1", resp.Summary.SeqScanHotspotCount)
	}

	// Critical tables sorted first, with NUL identifier producing empty SQL and quote escaped cleanly.
	var foundQuoted, foundNUL bool
	for _, tbl := range resp.Tables[:2] {
		if tbl.Severity != model.PGAdvisorSeverityCritical || tbl.RecommendedAction != model.PGAdvisorActionVacuumAnalyze {
			t.Fatalf("expected top 2 tables to be critical vacuum_analyze, got %+v", tbl)
		}
		if tbl.TableName == `orders"2026` {
			foundQuoted = true
			wantSQL := `VACUUM (ANALYZE) "public"."orders""2026";`
			if tbl.SuggestedSQL != wantSQL {
				t.Fatalf("quoted suggestedSql = %q, want %q", tbl.SuggestedSQL, wantSQL)
			}
		}
		if tbl.TableName == "bad\x00tbl" {
			foundNUL = true
			if tbl.SuggestedSQL != "" {
				t.Fatalf("expected empty suggestedSql for NUL table name, got %q", tbl.SuggestedSQL)
			}
		}
	}
	if !foundQuoted || !foundNUL {
		t.Fatalf("missing expected critical tables in %+v", resp.Tables[:2])
	}

	// Unused indexes sorted by IndexSizeBytes DESC with proper quoting.
	if resp.UnusedIndexes[0].IndexName != `idx_"legacy` {
		t.Fatalf("expected largest unused index first, got %+v", resp.UnusedIndexes[0])
	}
	if want := `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_""legacy";`; resp.UnusedIndexes[0].SuggestedSQL != want {
		t.Fatalf("unused index suggestedSql = %q, want %q", resp.UnusedIndexes[0].SuggestedSQL, want)
	}

	// Seq-scan hotspot derived and computed accurately.
	if len(resp.SeqScanHotspots) != 1 || resp.SeqScanHotspots[0].TableName != "audit_logs" {
		t.Fatalf("unexpected seqScanHotspots: %+v", resp.SeqScanHotspots)
	}
	if resp.SeqScanHotspots[0].SeqScanPct != 97.83 {
		t.Fatalf("SeqScanPct = %.2f, want 97.83", resp.SeqScanHotspots[0].SeqScanPct)
	}
	if resp.SeqScanHotspots[0].Guidance == "" {
		t.Fatal("expected non-empty seq-scan guidance")
	}
}

func TestEvaluatePGMaintenanceAdvisor_TopNCapsAndNonNilEmptySlices(t *testing.T) {
	empty := EvaluatePGMaintenanceAdvisor(1, "empty_pg", PGMaintenanceAdvisorResult{CollectedAt: time.Now().UTC()})
	if empty.Tables == nil || empty.UnusedIndexes == nil || empty.SeqScanHotspots == nil {
		t.Fatalf("empty slices must be non-nil: %+v", empty)
	}

	tables := make([]RawPGTableMaintenance, 0, 45)
	unused := make([]RawPGUnusedIndex, 0, 45)
	hotspots := make([]RawPGSeqScanHotspot, 0, 35)
	for i := 0; i < 45; i++ {
		tables = append(tables, RawPGTableMaintenance{
			SchemaName: "public",
			TableName:  fmt.Sprintf("tbl_%02d", i),
			LiveTuples: 20000,
			DeadTuples: uint64(i * 100),
		})
		unused = append(unused, RawPGUnusedIndex{
			SchemaName:     "public",
			TableName:      fmt.Sprintf("tbl_%02d", i),
			IndexName:      fmt.Sprintf("idx_%02d", i),
			IndexSizeBytes: uint64((i + 1) * 8192),
		})
		if i < 35 {
			hotspots = append(hotspots, RawPGSeqScanHotspot{
				SchemaName:     "public",
				TableName:      fmt.Sprintf("hot_%02d", i),
				LiveTuples:     20000,
				SeqScan:        uint64(200 + i),
				IdxScan:        1,
				TableSizeBytes: 8192,
			})
		}
	}

	resp := EvaluatePGMaintenanceAdvisor(2, "big_pg", PGMaintenanceAdvisorResult{
		CollectedAt:     time.Now().UTC(),
		Tables:          tables,
		UnusedIndexes:   unused,
		SeqScanHotspots: hotspots,
	})
	if len(resp.Tables) != model.PGAdvisorMaxTables {
		t.Fatalf("len(Tables) = %d, want %d", len(resp.Tables), model.PGAdvisorMaxTables)
	}
	if len(resp.UnusedIndexes) != model.PGAdvisorMaxUnusedIndexes {
		t.Fatalf("len(UnusedIndexes) = %d, want %d", len(resp.UnusedIndexes), model.PGAdvisorMaxUnusedIndexes)
	}
	if len(resp.SeqScanHotspots) != model.PGAdvisorMaxSeqScanHotspots {
		t.Fatalf("len(SeqScanHotspots) = %d, want %d", len(resp.SeqScanHotspots), model.PGAdvisorMaxSeqScanHotspots)
	}
}

func TestEvaluatePGMaintenanceAdvisor_TrackCountsDisabledWithholdsRecommendations(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-15 * time.Minute)
	base := PGMaintenanceAdvisorResult{
		CollectedAt: now,
		Tables: []RawPGTableMaintenance{
			{
				SchemaName:     "public",
				TableName:      "orders",
				LiveTuples:     20000,
				DeadTuples:     12000,
				TableSizeBytes: 32000000,
				SeqScan:        500,
				IdxScan:        0,
				LastAnalyzeAt:  &ts,
			},
		},
		UnusedIndexes: []RawPGUnusedIndex{
			{
				SchemaName:     "public",
				TableName:      "orders",
				IndexName:      "idx_orders_status",
				IndexSizeBytes: 245760,
				IdxScan:        0,
			},
		},
		SeqScanHotspots: []RawPGSeqScanHotspot{
			{
				SchemaName:     "public",
				TableName:      "orders",
				LiveTuples:     20000,
				SeqScan:        500,
				IdxScan:        0,
				TableSizeBytes: 32000000,
			},
		},
	}

	enabled := EvaluatePGMaintenanceAdvisor(1, "orders_pg", base)
	if enabled.Summary.UnusedIndexCount != 1 || enabled.Summary.UnusedIndexReclaimableBytes != 245760 ||
		enabled.Summary.SeqScanHotspotCount != 1 || enabled.Summary.BloatCriticalCount != 1 {
		t.Fatalf("track_counts=on unexpected summary: %+v", enabled.Summary)
	}

	disabledRes := base
	disabledRes.TrackCountsDisabled = true
	disabled := EvaluatePGMaintenanceAdvisor(1, "orders_pg", disabledRes)
	if disabled.UnusedIndexes == nil || len(disabled.UnusedIndexes) != 0 {
		t.Fatalf("track_counts=off must withhold unusedIndexes, got %+v", disabled.UnusedIndexes)
	}
	if disabled.SeqScanHotspots == nil || len(disabled.SeqScanHotspots) != 0 {
		t.Fatalf("track_counts=off must withhold seqScanHotspots, got %+v", disabled.SeqScanHotspots)
	}
	if disabled.Summary.UnusedIndexCount != 0 || disabled.Summary.UnusedIndexReclaimableBytes != 0 ||
		disabled.Summary.SeqScanHotspotCount != 0 || disabled.Summary.BloatCriticalCount != 0 ||
		disabled.Summary.BloatWarningCount != 0 {
		t.Fatalf("track_counts=off must zero recommendation counts and reclaimable bytes, got %+v", disabled.Summary)
	}
	if disabled.Summary.TablesAnalyzed != 1 || len(disabled.Tables) != 1 {
		t.Fatalf("track_counts=off should still list table metadata, got %+v", disabled.Tables)
	}
	if disabled.Tables[0].Severity != model.PGAdvisorSeverityHealthy ||
		disabled.Tables[0].RecommendedAction != model.PGAdvisorActionNone ||
		disabled.Tables[0].SuggestedSQL != "" {
		t.Fatalf("track_counts=off must suppress stale maintenance recommendations, got %+v", disabled.Tables[0])
	}
}

func TestEvaluatePGMaintenanceAdvisor_PartitionIndexExcluded(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	resp := EvaluatePGMaintenanceAdvisor(1, "part_pg", PGMaintenanceAdvisorResult{
		CollectedAt: now,
		UnusedIndexes: []RawPGUnusedIndex{
			{
				SchemaName:     "public",
				TableName:      "orders_2026",
				IndexName:      "orders_2026_id_idx",
				IndexSizeBytes: 8388608,
				IdxScan:        0,
				IsPartition:    true,
			},
			{
				SchemaName:     "public",
				TableName:      "orders_2026",
				IndexName:      "idx_orders_2026_local_tag",
				IndexSizeBytes: 1048576,
				IdxScan:        0,
				IsPartition:    false,
			},
		},
	})
	if len(resp.UnusedIndexes) != 1 || resp.UnusedIndexes[0].IndexName != "idx_orders_2026_local_tag" {
		t.Fatalf("attached partition leaf index must be excluded, got %+v", resp.UnusedIndexes)
	}
	if resp.Summary.UnusedIndexCount != 1 || resp.Summary.UnusedIndexReclaimableBytes != 1048576 {
		t.Fatalf("summary must only count independent local index bytes, got %+v", resp.Summary)
	}
}

func TestEvaluatePGMaintenanceAdvisor_RatioFirstTop30CutoffBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute)

	t.Run("83.33% with 10000 dead tuples beats 30 tables with 10001 dead tuples at 20.41%", func(t *testing.T) {
		raw := make([]RawPGTableMaintenance, 0, 31)
		for i := 0; i < 30; i++ {
			raw = append(raw, RawPGTableMaintenance{
				SchemaName:     "public",
				TableName:      fmt.Sprintf("bulk_%02d", i),
				LiveTuples:     39000,
				DeadTuples:     10001,
				TableSizeBytes: 1000000,
				LastAnalyzeAt:  &ts,
			})
		}
		raw = append(raw, RawPGTableMaintenance{
			SchemaName:     "public",
			TableName:      "extreme_ratio",
			LiveTuples:     2000,
			DeadTuples:     10000,
			TableSizeBytes: 500000,
			LastAnalyzeAt:  &ts,
		})

		resp := EvaluatePGMaintenanceAdvisor(1, "ratio_pg", PGMaintenanceAdvisorResult{
			CollectedAt: now,
			Tables:      raw,
		})
		if len(resp.Tables) != model.PGAdvisorMaxTables {
			t.Fatalf("len(Tables) = %d, want %d", len(resp.Tables), model.PGAdvisorMaxTables)
		}
		if resp.Tables[0].TableName != "extreme_ratio" || resp.Tables[0].DeadTupleRatioPct != 83.33 {
			t.Fatalf("expected extreme_ratio (83.33%%) at index 0, got %+v", resp.Tables[0])
		}
		if resp.Tables[1].DeadTupleRatioPct != 20.41 {
			t.Fatalf("expected second table ratio 20.41%%, got %+v", resp.Tables[1])
		}
	})

	t.Run("19.9996% rounding to 20.00% critical beats 30 warning tables at 5.00%", func(t *testing.T) {
		raw := make([]RawPGTableMaintenance, 0, 31)
		for i := 0; i < 30; i++ {
			raw = append(raw, RawPGTableMaintenance{
				SchemaName:     "public",
				TableName:      fmt.Sprintf("warn_%02d", i),
				LiveTuples:     190019,
				DeadTuples:     10001,
				TableSizeBytes: 2000000,
				LastAnalyzeAt:  &ts,
			})
		}
		raw = append(raw, RawPGTableMaintenance{
			SchemaName:     "public",
			TableName:      "rounded_critical",
			LiveTuples:     40001,
			DeadTuples:     10000,
			TableSizeBytes: 1000000,
			LastAnalyzeAt:  &ts,
		})

		resp := EvaluatePGMaintenanceAdvisor(1, "round_pg", PGMaintenanceAdvisorResult{
			CollectedAt: now,
			Tables:      raw,
		})
		if len(resp.Tables) != model.PGAdvisorMaxTables {
			t.Fatalf("len(Tables) = %d, want %d", len(resp.Tables), model.PGAdvisorMaxTables)
		}
		if resp.Tables[0].TableName != "rounded_critical" ||
			resp.Tables[0].DeadTupleRatioPct != 20.0 ||
			resp.Tables[0].Severity != model.PGAdvisorSeverityCritical {
			t.Fatalf("expected rounded_critical (20.00%% critical) at index 0, got %+v", resp.Tables[0])
		}
		if resp.Summary.BloatCriticalCount != 1 {
			t.Fatalf("BloatCriticalCount = %d, want 1", resp.Summary.BloatCriticalCount)
		}
	})

	t.Run("tie breaks on rounded ratio match SQL order: dead_tuples DESC, table_size_bytes DESC, schema ASC, table ASC", func(t *testing.T) {
		raw := []RawPGTableMaintenance{
			// All three round to 20.00%:
			// 10000 / 50001 = 19.9996% -> 20.00%, dead=10000, size=100
			{SchemaName: "public", TableName: "b_tbl", LiveTuples: 40001, DeadTuples: 10000, TableSizeBytes: 100, LastAnalyzeAt: &ts},
			// 10000 / 50001 = 19.9996% -> 20.00%, dead=10000, size=500 (larger table wins)
			{SchemaName: "public", TableName: "c_tbl", LiveTuples: 40001, DeadTuples: 10000, TableSizeBytes: 500, LastAnalyzeAt: &ts},
			// 20000 / 100005 = 19.9990% -> 20.00%, dead=20000 (more dead tuples wins even with smaller raw ratio)
			{SchemaName: "public", TableName: "d_tbl", LiveTuples: 80005, DeadTuples: 20000, TableSizeBytes: 50, LastAnalyzeAt: &ts},
			// Same ratio, dead, size as b_tbl, earlier table name wins
			{SchemaName: "public", TableName: "a_tbl", LiveTuples: 40001, DeadTuples: 10000, TableSizeBytes: 100, LastAnalyzeAt: &ts},
		}
		resp := EvaluatePGMaintenanceAdvisor(1, "tie_pg", PGMaintenanceAdvisorResult{
			CollectedAt: now,
			Tables:      raw,
		})
		got := []string{resp.Tables[0].TableName, resp.Tables[1].TableName, resp.Tables[2].TableName, resp.Tables[3].TableName}
		want := []string{"d_tbl", "c_tbl", "a_tbl", "b_tbl"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("tie-break order = %v, want %v", got, want)
			}
		}
	})
}

func TestPGMaintenanceAdvisor_ExactSystemSchemaFilteringAndSQLContracts(t *testing.T) {
	systemSchemas := []string{"pg_catalog", "information_schema", "pg_temp", "pg_temp_3", "pg_toast", "pg_toast_temp_1"}
	for _, s := range systemSchemas {
		if !isPGSystemSchemaName(s) {
			t.Fatalf("isPGSystemSchemaName(%q) = false, want true", s)
		}
	}

	userSchemas := []string{"public", "pgxtempest", "pgxtoast", "PG_CATALOG", "INFORMATION_SCHEMA", "PG_TEMP_1", " pg_temp", "app_pg_temp"}
	for _, s := range userSchemas {
		if isPGSystemSchemaName(s) {
			t.Fatalf("isPGSystemSchemaName(%q) = true, want false", s)
		}
	}

	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute)
	resp := EvaluatePGMaintenanceAdvisor(1, "schema_pg", PGMaintenanceAdvisorResult{
		CollectedAt: now,
		Tables: []RawPGTableMaintenance{
			{SchemaName: "pg_temp_7", TableName: "scratch", LiveTuples: 20000, DeadTuples: 15000, LastAnalyzeAt: &ts},
			{SchemaName: "pgxtempest", TableName: "sales", LiveTuples: 20000, DeadTuples: 15000, SeqScan: 200, IdxScan: 0, LastAnalyzeAt: &ts},
			{SchemaName: "PG_CATALOG", TableName: "custom_app", LiveTuples: 1000, DeadTuples: 0, LastAnalyzeAt: &ts},
		},
		UnusedIndexes: []RawPGUnusedIndex{
			{SchemaName: "pg_temp_7", TableName: "scratch", IndexName: "idx_tmp", IndexSizeBytes: 8192},
			{SchemaName: "pgxtempest", TableName: "sales", IndexName: "idx_sales_unused", IndexSizeBytes: 65536},
		},
	})
	if len(resp.Tables) != 2 || resp.Tables[0].SchemaName != "pgxtempest" || resp.Tables[1].SchemaName != "PG_CATALOG" {
		t.Fatalf("pgxtempest and quoted uppercase PG_CATALOG must be preserved while pg_temp_7 excluded: %+v", resp.Tables)
	}
	if len(resp.UnusedIndexes) != 1 || resp.UnusedIndexes[0].SchemaName != "pgxtempest" {
		t.Fatalf("pgxtempest unused index must be preserved while pg_temp_7 excluded: %+v", resp.UnusedIndexes)
	}
	if len(resp.SeqScanHotspots) != 1 || resp.SeqScanHotspots[0].SchemaName != "pgxtempest" {
		t.Fatalf("pgxtempest seq-scan hotspot must be preserved: %+v", resp.SeqScanHotspots)
	}

	// Verify SQL query invariants against regressions.
	for name, q := range map[string]string{
		"pgTableMaintenanceQuery": pgTableMaintenanceQuery,
		"pgUnusedIndexesQuery":    pgUnusedIndexesQuery,
		"pgSeqScanHotspotsQuery":  pgSeqScanHotspotsQuery,
	} {
		if strings.Contains(q, "LIKE 'pg_temp") || strings.Contains(q, "LIKE 'pg_toast") {
			t.Fatalf("%s must not use LIKE with unescaped underscore wildcard", name)
		}
		if !strings.Contains(q, "pg_catalog.starts_with(") {
			t.Fatalf("%s must use pg_catalog.starts_with for literal prefix filtering", name)
		}
	}
	if !strings.Contains(pgUnusedIndexesQuery, "JOIN pg_catalog.pg_class ic ON ic.oid = s.indexrelid") ||
		!strings.Contains(pgUnusedIndexesQuery, "NOT COALESCE(ic.relispartition, false)") {
		t.Fatalf("pgUnusedIndexesQuery must join pg_class and exclude attached partition leaf indexes")
	}
	if !strings.Contains(pgTableMaintenanceQuery, "pg_catalog.round(") ||
		strings.Contains(pgTableMaintenanceQuery, "THEN 3") {
		t.Fatalf("pgTableMaintenanceQuery must rank by 2-decimal rounded ratio without redundant severity CASE")
	}
}
