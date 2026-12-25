package sqlexec

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestValidateArchiveWhereAST_MySQLAndPGRejectsUnsafeAndTautologies(t *testing.T) {
	tautologyCases := []struct {
		name      string
		predicate string
	}{
		{"1=1", "1 = 1"},
		{"true", "TRUE"},
		{"not false", "NOT FALSE"},
		{"string eq string", "'a' = 'a'"},
		{"0<1", "0 < 1"},
		{"col=col", "status = status"},
		{"is null or is not null", "status IS NULL OR status IS NOT NULL"},
		{"predicate or 1=1", "created_at < '2025-01-01' OR 1 = 1"},
		{"predicate or true", "created_at < '2025-01-01' OR TRUE"},
		{"predicate and 1=1", "created_at < '2025-01-01' AND 1 = 1"},
		{"const between", "1 BETWEEN 0 AND 2"},
		{"const in", "1 IN (1, 2)"},
	}

	for _, engine := range []string{model.DBExecEngineMySQL, model.DBExecEnginePostgreSQL} {
		// Empty WHERE
		resEmpty := ValidateArchiveWhereAST(engine, "shop_demo", "public", "orders", "   ")
		if resEmpty.rejectCode != model.ArchiveRejectEmptyWhere {
			t.Fatalf("%s empty WHERE rejectCode = %q, want %q", engine, resEmpty.rejectCode, model.ArchiveRejectEmptyWhere)
		}

		// Tautologies
		for _, tc := range tautologyCases {
			t.Run(engine+"/tautology/"+tc.name, func(t *testing.T) {
				res := ValidateArchiveWhereAST(engine, "shop_demo", "public", "orders", tc.predicate)
				if res.rejectCode != model.ArchiveRejectTautologyWhere {
					t.Fatalf("%s predicate %q rejectCode = %q, want %q", engine, tc.predicate, res.rejectCode, model.ArchiveRejectTautologyWhere)
				}
			})
		}

		// Unsafe syntax: multi-statement, comments, subqueries, LIMIT, FOR UPDATE
		unsafeCases := []string{
			"created_at < '2025-01-01'; DROP TABLE orders",
			"created_at < '2025-01-01' /*! OR 1=1 */",
			"created_at < '2025-01-01' /*+ NO_RANGE_OPTIMIZATION(orders) */",
			"id IN (SELECT id FROM other_table)",
			"created_at < '2025-01-01' LIMIT 10",
			"created_at < '2025-01-01' FOR UPDATE",
			"created_at < '2025-01-01' ORDER BY id",
		}
		for _, pred := range unsafeCases {
			t.Run(engine+"/unsafe/"+pred, func(t *testing.T) {
				res := ValidateArchiveWhereAST(engine, "shop_demo", "public", "orders", pred)
				if res.rejectCode == "" {
					t.Fatalf("%s unsafe predicate %q unexpectedly passed AST validation", engine, pred)
				}
			})
		}

		// Valid selective predicates
		validCases := []string{
			"created_at < '2025-01-01 00:00:00'",
			"created_at < '2025-01-01' AND status = 'completed'",
			"status IN ('completed', 'cancelled') AND id < 50000",
			"archived_at IS NOT NULL AND created_at BETWEEN '2024-01-01' AND '2024-12-31'",
		}
		for _, pred := range validCases {
			t.Run(engine+"/valid/"+pred, func(t *testing.T) {
				res := ValidateArchiveWhereAST(engine, "shop_demo", "public", "orders", pred)
				if res.rejectCode != "" {
					t.Fatalf("%s valid predicate %q rejected with %q", engine, pred, res.rejectCode)
				}
				if res.renderedWhere == "" || len(res.refCols) == 0 {
					t.Fatalf("%s valid predicate %q produced empty renderedWhere/refCols: %+v", engine, pred, res)
				}
			})
		}
	}
}

func TestArchiveAIMDAdaptationAndThrottleSnapshot(t *testing.T) {
	bounds := model.SQLExecPlanBounds{
		BatchSize: 500,
		SleepMs:   100,
		MaxLagMs:  1000,
		ArchiveOptions: &model.SQLExecArchiveBounds{
			ArchiveAction:        model.ArchiveActionCopyThenDelete,
			ArchiveTargetTable:   "orders_archive",
			TableName:            "orders",
			PKColumn:             "id",
			EstimatedRows:        10000,
			IndexUsed:            "idx_created_at",
			MinBatchSize:         100,
			MaxBatchSize:         1000,
			TargetBatchLatencyMs: 250,
			MaxThreadsRunning:    40,
		},
	}
	step := model.SQLExecPlanStep{
		Kind:          model.SQLExecModeThrottledArchive,
		ArchiveAction: model.ArchiveActionCopyThenDelete,
		EstimatedRows: 10000,
	}
	st := newArchiveAIMDState(bounds, step, BatchedExecResumeState{})

	// 1. Replica lag >= 80% of maxLagMs -> multiplicative decrease.
	lag := int64(850)
	st.observedLagMs = &lag
	throttled, reason := st.adaptAIMD(80, nil)
	if !throttled || reason != model.ThrottleReasonReplicaLag || st.lastAIMDAction != model.AIMDActionDecrease {
		t.Fatalf("lag overload = (%v,%q,%q), want (true,replica_lag,decrease)", throttled, reason, st.lastAIMDAction)
	}
	if st.curBatchSize != 250 || st.curSleepMs != 200 {
		t.Fatalf("after lag decrease batch=%d sleep=%d, want 250/200", st.curBatchSize, st.curSleepMs)
	}

	// 2. Threads_running >= maxThreadsRunning -> multiplicative decrease.
	lag = 50
	threads := int64(45)
	throttled, reason = st.adaptAIMD(80, &threads)
	if !throttled || reason != model.ThrottleReasonThreadsRunning || st.curBatchSize != 125 || st.curSleepMs != 400 {
		t.Fatalf("threads overload = (%v,%q) batch=%d sleep=%d", throttled, reason, st.curBatchSize, st.curSleepMs)
	}

	// 3. Batch latency > targetLatencyMs -> multiplicative decrease clamped to minBatchSize.
	threads = 10
	throttled, reason = st.adaptAIMD(600, &threads)
	if !throttled || reason != model.ThrottleReasonBatchLatency || st.curBatchSize != 100 || st.curSleepMs != 800 {
		t.Fatalf("latency overload = (%v,%q) batch=%d sleep=%d", throttled, reason, st.curBatchSize, st.curSleepMs)
	}

	// 4. Healthy fast batch -> additive increase & sleep decay.
	throttled, reason = st.adaptAIMD(40, &threads)
	if throttled || reason != model.ThrottleReasonHealthyRecovery || st.lastAIMDAction != model.AIMDActionIncrease {
		t.Fatalf("healthy recovery = (%v,%q,%q), want (false,healthy_recovery,increase)", throttled, reason, st.lastAIMDAction)
	}
	if st.curBatchSize != 150 || st.curSleepMs != 400 {
		t.Fatalf("after healthy recovery batch=%d sleep=%d, want 150/400", st.curBatchSize, st.curSleepMs)
	}

	// 5. Verify throttle snapshot carries all extended AIMD fields cleanly.
	st.rowsArchived = 2000
	st.rowsDeleted = 2000
	st.totalAffected = 2000
	st.startedAt = time.Now().Add(-2 * time.Second)
	snap := st.throttleSnapshot(false, reason)
	if snap.BatchDurationMs == nil || *snap.BatchDurationMs != 40 ||
		snap.ThreadsRunning == nil || *snap.ThreadsRunning != 10 ||
		snap.MaxThreadsRunning == nil || *snap.MaxThreadsRunning != 40 ||
		snap.AIMDAction != model.AIMDActionIncrease ||
		snap.RowsArchived == nil || *snap.RowsArchived != 2000 ||
		snap.RowsDeleted == nil || *snap.RowsDeleted != 2000 ||
		snap.EstimatedTotalRows == nil || *snap.EstimatedTotalRows != 10000 ||
		snap.ETASeconds == nil || *snap.ETASeconds <= 0 {
		t.Fatalf("unexpected throttleSnapshot: %+v", snap)
	}
}

func TestGhostOrphanEvaluation3LayersSiblingPropagationAndRegexGuard(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-4 * time.Hour)
	veryRecentHB := now.Add(-10 * time.Minute)

	raw := []rawGhostOrphanRow{
		// Group 1: active ControlHub mysql_ghost execution -> excluded!
		{databaseName: "shop_demo", tableName: "_payments_gho", baseTableName: "payments", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 500, sizeBytes: 16384, createdAt: &oldTime, updatedAt: &oldTime},
		// Group 2: active MySQL MDL on _users_gho -> propagates paired_table_active to _users_del!
		{databaseName: "shop_demo", tableName: "_users_gho", baseTableName: "users", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 1000, sizeBytes: 32768, createdAt: &oldTime, updatedAt: &oldTime},
		{databaseName: "shop_demo", tableName: "_users_del", baseTableName: "users", suffix: model.GhostOrphanSuffixDEL, estimatedRows: 1000, sizeBytes: 32768, createdAt: &oldTime, updatedAt: &oldTime},
		// Group 3: recent _orders_ghc heartbeat -> marks _orders_ghc recent_ghc_heartbeat AND propagates paired_table_active to _orders_gho!
		{databaseName: "shop_demo", tableName: "_orders_gho", baseTableName: "orders", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 150000, sizeBytes: 200 * 1024 * 1024, createdAt: &oldTime, updatedAt: &oldTime},
		{databaseName: "shop_demo", tableName: "_orders_ghc", baseTableName: "orders", suffix: model.GhostOrphanSuffixGHC, estimatedRows: 100, sizeBytes: 16384, createdAt: &oldTime, updatedAt: &oldTime},
		// Group 4: cooldown not elapsed (<24h)
		{databaseName: "shop_demo", tableName: "_invoices_gho", baseTableName: "invoices", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 10, sizeBytes: 16384, createdAt: &recentTime, updatedAt: &recentTime},
		// Group 5: unknown update/create time
		{databaseName: "shop_demo", tableName: "_mystery_gho", baseTableName: "mystery", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 10, sizeBytes: 16384},
		// Group 6: cooled down large orphan -> eligibleForCleanup=true, requiresPreDrain=true
		{databaseName: "shop_demo", tableName: "_legacy_events_gho", baseTableName: "legacy_events", suffix: model.GhostOrphanSuffixGHO, estimatedRows: 120000, sizeBytes: 150 * 1024 * 1024, createdAt: &oldTime, updatedAt: &oldTime},
	}

	items := EvaluateGhostOrphanItems(
		raw,
		nil,
		map[string]struct{}{ghostTableMapKey("shop_demo", "_users_gho"): {}},
		map[string]time.Time{ghostTableMapKey("shop_demo", "_orders_ghc"): veryRecentHB},
		[]ActiveGhostExecution{{ExecutionKey: "SQLEXEC-000099", DatabaseName: "shop_demo", TableName: "payments"}},
		24,
		now,
	)

	byName := make(map[string]model.DBGhostOrphanItem, len(items))
	for _, it := range items {
		byName[it.TableName] = it
	}

	assertIneligible := func(tbl, wantReason string) {
		t.Helper()
		it, ok := byName[tbl]
		if !ok {
			t.Fatalf("missing item %s", tbl)
		}
		if it.EligibleForCleanup {
			t.Fatalf("%s unexpectedly eligible for cleanup", tbl)
		}
		if it.IneligibleReason == nil || *it.IneligibleReason != wantReason {
			t.Fatalf("%s ineligibleReason = %v, want %q", tbl, it.IneligibleReason, wantReason)
		}
	}

	assertIneligible("_payments_gho", model.GhostReasonActiveControlHubExec)
	assertIneligible("_users_gho", model.GhostReasonActiveDBSessionOrMDL)
	assertIneligible("_users_del", model.GhostReasonPairedTableActive)
	assertIneligible("_orders_ghc", model.GhostReasonRecentGHCHeartbeat)
	assertIneligible("_orders_gho", model.GhostReasonPairedTableActive)
	assertIneligible("_invoices_gho", model.GhostReasonCooldownNotElapsed)
	assertIneligible("_mystery_gho", model.GhostReasonUnknownUpdateTime)

	eligible := byName["_legacy_events_gho"]
	if !eligible.EligibleForCleanup || !eligible.RequiresPreDrain || !eligible.CooldownSatisfied || eligible.IneligibleReason != nil {
		t.Fatalf("_legacy_events_gho unexpected evaluation: %+v", eligible)
	}

	// Verify ParseGhostOrphanTableName and CompileGhostOrphanCleanupPlan strictly refuse normal business tables!
	for _, bad := range []string{"orders", "orders_gho", "_gho", "_orders_bak", "_orders_gho_extra"} {
		if _, _, ok := model.ParseGhostOrphanTableName(bad); ok {
			t.Fatalf("ParseGhostOrphanTableName(%q) unexpectedly matched", bad)
		}
		_, _, err := CompileGhostOrphanCleanupPlan(
			[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "shop_demo", TableName: bad}},
			[]string{"shop_demo"},
			items,
			24,
			true,
			2000,
			100,
		)
		if !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("CompileGhostOrphanCleanupPlan(%q) err = %v, want ErrPlanRejected", bad, err)
		}
	}

	// Out-of-allowlist database rejected.
	if _, _, err := CompileGhostOrphanCleanupPlan(
		[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "other_db", TableName: "_legacy_events_gho"}},
		[]string{"shop_demo"},
		items,
		24,
		true,
		2000,
		100,
	); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("out-of-allowlist database err = %v, want ErrPlanRejected", err)
	}

	// Cooldown < 24h rejected.
	if _, _, err := CompileGhostOrphanCleanupPlan(
		[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "shop_demo", TableName: "_legacy_events_gho"}},
		[]string{"shop_demo"},
		items,
		12,
		true,
		2000,
		100,
	); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("cooldown < 24 err = %v, want ErrPlanRejected", err)
	}

	// Valid cooled-down orphan compiles cleanly.
	steps, bounds, err := CompileGhostOrphanCleanupPlan(
		[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "shop_demo", TableName: "_legacy_events_gho"}},
		[]string{"shop_demo"},
		items,
		24,
		true,
		2000,
		100,
	)
	if err != nil {
		t.Fatalf("CompileGhostOrphanCleanupPlan valid: %v", err)
	}
	if len(steps) != 1 || steps[0].BaseTableName != "legacy_events" || !strings.Contains(steps[0].RenderedSQL, "DROP TABLE IF EXISTS `shop_demo`.`_legacy_events_gho`") {
		t.Fatalf("unexpected compiled steps: %+v", steps)
	}
	if bounds.TotalReclaimableBytes != 150*1024*1024 || !bounds.DrainLargeTables || len(bounds.Tables) != 1 || !bounds.Tables[0].RequiresPreDrain {
		t.Fatalf("unexpected compiled bounds: %+v", bounds)
	}
}
