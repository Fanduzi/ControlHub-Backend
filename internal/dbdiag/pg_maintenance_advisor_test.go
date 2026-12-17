package dbdiag

import (
	"fmt"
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
