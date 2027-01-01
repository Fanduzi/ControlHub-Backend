package sqlexec

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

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

func int64Ptr(v int64) *int64 { return &v }

func TestP001_CompileArchivePlanEmitsStrictInsert(t *testing.T) {
	for _, tc := range []struct {
		engine string
		schema string
		isPG   bool
	}{
		{model.DBExecEngineMySQL, "", false},
		{model.DBExecEngineTiDB, "", false},
		{model.DBExecEnginePostgreSQL, "public", true},
	} {
		val := ArchiveValidationResult{
			Estimate: model.DBArchiveEstimateResponse{
				Engine:             tc.engine,
				DatabaseName:       "shop",
				SchemaName:         tc.schema,
				TableName:          "orders",
				ArchiveAction:      model.ArchiveActionCopyThenDelete,
				ArchiveTargetTable: "orders_archive",
				Safe:               true,
			},
			SourceMeta: TableSafetyMetadata{
				Engine:             tc.engine,
				DatabaseName:       "shop",
				SchemaName:         tc.schema,
				TableName:          "orders",
				StorageEngine:      "InnoDB",
				PrimaryKeyColumns:  []string{"id"},
				PrimaryKeyDataType: "int64",
			},
			RenderedWhere: "created_at < '2024-06-01'",
			CopyColumns:   []string{"id", "created_at", "note"},
		}
		steps, err := CompileArchivePlan(val)
		if err != nil || len(steps) != 1 {
			t.Fatalf("%s CompileArchivePlan = (%+v, %v)", tc.engine, steps, err)
		}
		tmpl := steps[0].CopySQLTemplate
		upper := strings.ToUpper(tmpl)
		if strings.Contains(upper, "INSERT IGNORE") || strings.Contains(upper, "ON CONFLICT") {
			t.Fatalf("%s CopySQLTemplate must be strict INSERT without conflict skipping, got %q", tc.engine, tmpl)
		}
		cols, ok := extractArchiveCopyColumnsFromTemplate(tmpl, tc.isPG)
		if !ok || len(cols) != 3 || cols[0] != "id" || cols[1] != "created_at" || cols[2] != "note" {
			t.Fatalf("%s extractArchiveCopyColumnsFromTemplate = (%v, %v)", tc.engine, cols, ok)
		}
		// Legacy non-strict templates must be rejected.
		if _, ok := extractArchiveCopyColumnsFromTemplate("INSERT IGNORE INTO `shop`.`orders_archive` (`id`) SELECT `id` FROM `shop`.`orders` WHERE `id` IN ({{LOCKED_PK_LIST}})", false); ok {
			t.Fatal("INSERT IGNORE template must be rejected")
		}
		if _, ok := extractArchiveCopyColumnsFromTemplate(`INSERT INTO "public"."orders_archive" ("id") SELECT "id" FROM "public"."orders" WHERE "id" IN ({{LOCKED_PK_LIST}}) ON CONFLICT ("id") DO NOTHING`, true); ok {
			t.Fatal("ON CONFLICT DO NOTHING template must be rejected")
		}
	}
}

func TestP002_DefaultGeneratedSeparationAndLosslessSchemaCompatibility(t *testing.T) {
	// 1. DEFAULT_GENERATED is NEVER classified as a generated column.
	if isMySQLTrueGeneratedColumn("DEFAULT_GENERATED", "") {
		t.Fatal("DEFAULT_GENERATED must not be classified as generated")
	}
	if isMySQLTrueGeneratedColumn("DEFAULT_GENERATED on update CURRENT_TIMESTAMP", "") {
		t.Fatal("DEFAULT_GENERATED on update CURRENT_TIMESTAMP must not be classified as generated")
	}
	if !isMySQLTrueGeneratedColumn("VIRTUAL GENERATED", "") {
		t.Fatal("VIRTUAL GENERATED must be classified as generated")
	}
	if !isMySQLTrueGeneratedColumn("STORED GENERATED", "") {
		t.Fatal("STORED GENERATED must be classified as generated")
	}
	if !isMySQLTrueGeneratedColumn("", "(`a` + `b`)") {
		t.Fatal("non-empty GENERATION_EXPRESSION must be classified as generated")
	}

	makeMeta := func(cols ...ColumnMeta) TableSafetyMetadata {
		m := TableSafetyMetadata{
			PrimaryKeyColumns: []string{"id"},
			Columns:           make(map[string]ColumnMeta, len(cols)+1),
			ColumnOrder:       []string{"id"},
		}
		m.Columns["id"] = ColumnMeta{Name: "id", DataType: "bigint", ColumnType: "bigint"}
		for _, c := range cols {
			m.Columns[c.Name] = c
			m.ColumnOrder = append(m.ColumnOrder, c.Name)
		}
		return m
	}

	// 2. Source column with DEFAULT_GENERATED (Generated=false, HasDefault=true) MUST be included in copyCols;
	//    true VIRTUAL GENERATED column MUST be skipped on source.
	srcDefaultGen := makeMeta(
		ColumnMeta{Name: "created_at", DataType: "timestamp", ColumnType: "timestamp", HasDefault: true, DatetimePrecision: int64Ptr(0)},
		ColumnMeta{Name: "computed", DataType: "int", ColumnType: "int", Generated: true, GenerationExpr: "(`id` + 1)"},
	)
	dstDefaultGen := makeMeta(
		ColumnMeta{Name: "created_at", DataType: "timestamp", ColumnType: "timestamp", HasDefault: true, DatetimePrecision: int64Ptr(0)},
		ColumnMeta{Name: "computed", DataType: "int", ColumnType: "int", Generated: true, GenerationExpr: "(`id` + 1)"},
	)
	cols, ok := checkArchiveTargetSchemaCompatible(srcDefaultGen, dstDefaultGen, true)
	if !ok || len(cols) != 2 || cols[0] != "id" || cols[1] != "created_at" {
		t.Fatalf("expected [id created_at] copied (preserving DEFAULT_GENERATED, skipping VIRTUAL GENERATED), got (%v, %v)", cols, ok)
	}

	// 3. Lossless type/dimension matrix.
	cases := []struct {
		name    string
		src     ColumnMeta
		dst     ColumnMeta
		isMySQL bool
		wantOK  bool
	}{
		{
			name:    "varchar_narrower_rejected",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), CharacterSetName: "utf8mb4"},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(32), CharacterSetName: "utf8mb4"},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "varchar_wider_accepted",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), CharacterSetName: "utf8mb4"},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(128), CharacterSetName: "utf8mb4"},
			isMySQL: true, wantOK: true,
		},
		{
			name:    "varchar_to_char_rejected",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64)},
			dst:     ColumnMeta{Name: "note", DataType: "char", CharMaxLength: int64Ptr(64)},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "charset_narrowing_utf8mb4_to_latin1_rejected",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), CharacterSetName: "utf8mb4"},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), CharacterSetName: "latin1"},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "decimal_smaller_scale_rejected",
			src:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(4)},
			dst:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(2)},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "decimal_smaller_integer_digits_rejected",
			src:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(2)},
			dst:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(4)},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "decimal_wider_precision_and_scale_accepted",
			src:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(2)},
			dst:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(12), NumericScale: int64Ptr(4)},
			isMySQL: true, wantOK: true,
		},
		{
			name:    "decimal_to_double_rejected",
			src:     ColumnMeta{Name: "amt", DataType: "decimal", NumericPrecision: int64Ptr(10), NumericScale: int64Ptr(2)},
			dst:     ColumnMeta{Name: "amt", DataType: "double"},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "signed_int_to_unsigned_int_rejected",
			src:     ColumnMeta{Name: "cnt", DataType: "int", Unsigned: false},
			dst:     ColumnMeta{Name: "cnt", DataType: "int", Unsigned: true},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "unsigned_int_to_signed_int_rejected",
			src:     ColumnMeta{Name: "cnt", DataType: "int", Unsigned: true},
			dst:     ColumnMeta{Name: "cnt", DataType: "int", Unsigned: false},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "unsigned_int_to_signed_bigint_accepted",
			src:     ColumnMeta{Name: "cnt", DataType: "int", Unsigned: true},
			dst:     ColumnMeta{Name: "cnt", DataType: "bigint", Unsigned: false},
			isMySQL: true, wantOK: true,
		},
		{
			name:    "nullable_to_not_null_rejected",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), Nullable: true},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), Nullable: false},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "datetime_to_timestamp_rejected",
			src:     ColumnMeta{Name: "ts", DataType: "datetime", DatetimePrecision: int64Ptr(0)},
			dst:     ColumnMeta{Name: "ts", DataType: "timestamp", DatetimePrecision: int64Ptr(0)},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "datetime_precision_narrowed_rejected",
			src:     ColumnMeta{Name: "ts", DataType: "datetime", DatetimePrecision: int64Ptr(6)},
			dst:     ColumnMeta{Name: "ts", DataType: "datetime", DatetimePrecision: int64Ptr(0)},
			isMySQL: true, wantOK: false,
		},
		{
			name:    "pg_text_to_bounded_varchar_rejected",
			src:     ColumnMeta{Name: "note", DataType: "text"},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(255)},
			isMySQL: false, wantOK: false,
		},
		{
			name:    "pg_bounded_varchar_to_text_accepted",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64)},
			dst:     ColumnMeta{Name: "note", DataType: "text"},
			isMySQL: false, wantOK: true,
		},
		{
			name:    "generated_destination_rejected",
			src:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64)},
			dst:     ColumnMeta{Name: "note", DataType: "varchar", CharMaxLength: int64Ptr(64), Generated: true},
			isMySQL: true, wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := checkArchiveTargetSchemaCompatible(makeMeta(tc.src), makeMeta(tc.dst), tc.isMySQL)
			if got != tc.wantOK {
				t.Fatalf("checkArchiveTargetSchemaCompatible(%s) = %v, want %v", tc.name, got, tc.wantOK)
			}
		})
	}
}

func TestP102_VerifyArchiveAndGhostPrecheckSQLBinding(t *testing.T) {
	// MySQL archive predicate matching
	mysqlAST := ValidateArchiveWhereAST(model.DBExecEngineMySQL, "shop", "", "orders", "created_at < '2024-06-01 00:00:00'")
	if mysqlAST.rejectCode != "" {
		t.Fatalf("unexpected rejectCode: %q", mysqlAST.rejectCode)
	}
	if err := VerifyArchiveDeleteSQLMatches(model.DBExecEngineMySQL, "shop", "", "orders", mysqlAST.renderedWhere, "DELETE FROM `shop`.`orders` WHERE created_at < '2024-06-01 00:00:00'"); err != nil {
		t.Fatalf("matching MySQL DELETE should pass: %v", err)
	}
	if err := VerifyArchiveDeleteSQLMatches(model.DBExecEngineMySQL, "shop", "", "orders", mysqlAST.renderedWhere, "DELETE FROM `shop`.`orders` WHERE created_at < '2025-12-31 00:00:00'"); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("same-table different WHERE predicate must be rejected, got %v", err)
	}
	if err := VerifyArchiveDeleteSQLMatches(model.DBExecEngineMySQL, "shop", "", "orders", mysqlAST.renderedWhere, "DELETE FROM `other_db`.`orders` WHERE created_at < '2024-06-01 00:00:00'"); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("different DB qualifier must be rejected, got %v", err)
	}

	// PG archive predicate matching
	pgAST := ValidateArchiveWhereAST(model.DBExecEnginePostgreSQL, "archpg", "public", "events", "created_at < '2024-06-01T00:00:00Z'")
	if err := VerifyArchiveDeleteSQLMatches(model.DBExecEnginePostgreSQL, "archpg", "public", "events", pgAST.renderedWhere, `DELETE FROM "public"."events" WHERE created_at < '2024-06-01T00:00:00Z'`); err != nil {
		t.Fatalf("matching PG DELETE should pass: %v", err)
	}
	if err := VerifyArchiveDeleteSQLMatches(model.DBExecEnginePostgreSQL, "archpg", "public", "events", pgAST.renderedWhere, `DELETE FROM "public"."events" WHERE created_at < '2026-01-01T00:00:00Z'`); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("PG same-table different WHERE must be rejected, got %v", err)
	}

	// Ghost cleanup precheck table set matching
	steps := []model.SQLExecPlanStep{
		{Ordinal: 1, DatabaseName: "shop", TableName: "_orders_gho"},
		{Ordinal: 2, DatabaseName: "shop", TableName: "_orders_del"},
	}
	if err := VerifyGhostCleanupPrecheckSQLMatches(steps, "shop", "DROP TABLE IF EXISTS `shop`.`_orders_gho`;\nDROP TABLE IF EXISTS `shop`.`_orders_del`;"); err != nil {
		t.Fatalf("matching ghost cleanup SQL should pass: %v", err)
	}
	if err := VerifyGhostCleanupPrecheckSQLMatches(steps, "shop", "DROP TABLE IF EXISTS `shop`.`_orders_gho`;"); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("subset ghost cleanup SQL must be rejected, got %v", err)
	}
	if err := VerifyGhostCleanupPrecheckSQLMatches(steps, "shop", "DROP TABLE IF EXISTS `shop`.`_payments_gho`;\nDROP TABLE IF EXISTS `shop`.`_orders_del`;"); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("mismatched ghost cleanup table set must be rejected, got %v", err)
	}
}

func TestP104_CaseSensitiveGhostOrphanIdentityAndAmbiguity(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	live := []model.DBGhostOrphanItem{
		{
			DatabaseName: "shop", TableName: "_orders_gho", BaseTableName: "orders",
			Suffix: model.GhostOrphanSuffixGHO, EstimatedRows: 10, SizeBytes: 4096,
			CreatedAt: &oldTime, UpdatedAt: &oldTime, CooldownSatisfied: true, EligibleForCleanup: true,
		},
		{
			DatabaseName: "shop", TableName: "_Orders_gho", BaseTableName: "Orders",
			Suffix: model.GhostOrphanSuffixGHO, EstimatedRows: 20, SizeBytes: 8192,
			CreatedAt: &oldTime, UpdatedAt: &oldTime, CooldownSatisfied: true, EligibleForCleanup: true,
		},
	}

	// Exact selection picks ONLY _Orders_gho (does NOT get overwritten by _orders_gho!).
	steps, _, err := CompileGhostOrphanCleanupPlan(
		[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "shop", TableName: "_Orders_gho"}},
		[]string{"shop"},
		live, 24, true, 1000, 0,
	)
	if err != nil || len(steps) != 1 || steps[0].TableName != "_Orders_gho" || steps[0].SizeBytes != 8192 {
		t.Fatalf("exact case match failed: steps=%+v err=%v", steps, err)
	}

	// Ambiguous case-variant selection (_ORDERS_gho) MUST be rejected!
	if _, _, err := CompileGhostOrphanCleanupPlan(
		[]model.SQLExecGhostOrphanTableRef{{DatabaseName: "shop", TableName: "_ORDERS_gho"}},
		[]string{"shop"},
		live, 24, true, 1000, 0,
	); !errors.Is(err, ErrPlanRejected) || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous ErrPlanRejected, got %v", err)
	}

	// Live re-scan identity resolution: selects exact _Orders_gho even when _orders_gho appears first!
	matched, err := resolveLiveGhostOrphanExact(live, "shop", "_Orders_gho")
	if err != nil || matched == nil || matched.TableName != "_Orders_gho" {
		t.Fatalf("resolveLiveGhostOrphanExact = (%+v, %v), want _Orders_gho", matched, err)
	}
	// If _Orders_gho vanished and only _orders_gho remains, refuse live identity change!
	onlyLower := live[:1]
	if _, err := resolveLiveGhostOrphanExact(onlyLower, "shop", "_Orders_gho"); err == nil {
		t.Fatal("expected error refusing live case-only identity change from _Orders_gho to _orders_gho")
	}
}

func TestP103_FailHonestGhostActivityProbes_SQLMock(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	t.Run("session_probe_error_marks_activity_probe_failed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 10, 4096, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnError(errors.New("PROCESS privilege denied"))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(
			sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}),
		)

		items, summary, scanErr := ScanMySQLGhostOrphansDetailedOnConn(context.Background(), conn, GhostOrphanScanOptions{
			MinCooldownHours: 24,
			Now:              now,
		})
		if scanErr != nil {
			t.Fatalf("unexpected fatal scanErr: %v", scanErr)
		}
		if summary.SessionProbeErr == nil {
			t.Fatal("expected SessionProbeErr != nil")
		}
		if len(items) != 1 || items[0].EligibleForCleanup || items[0].IneligibleReason == nil || *items[0].IneligibleReason != model.GhostReasonActivityProbeFailed {
			t.Fatalf("expected activity_probe_failed item, got %+v", items)
		}
	})

	t.Run("mdl_midstream_row_error_marks_activity_probe_failed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 10, 4096, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(
			sqlmock.NewRows([]string{"DB", "STATE", "INFO"}),
		)
		mdlRows := sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}).
			AddRow("shop", "_other_gho").
			RowError(0, errors.New("mid-stream network reset"))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(mdlRows)

		items, summary, scanErr := ScanMySQLGhostOrphansDetailedOnConn(context.Background(), conn, GhostOrphanScanOptions{
			MinCooldownHours: 24,
			Now:              now,
		})
		if scanErr != nil {
			t.Fatalf("unexpected fatal scanErr: %v", scanErr)
		}
		if summary.MDLProbeErr == nil {
			t.Fatal("expected MDLProbeErr != nil on mid-stream row error")
		}
		if len(items) != 1 || items[0].EligibleForCleanup || items[0].IneligibleReason == nil || *items[0].IneligibleReason != model.GhostReasonActivityProbeFailed {
			t.Fatalf("expected activity_probe_failed item, got %+v", items)
		}
	})

	t.Run("ghc_heartbeat_read_error_marks_all_siblings_activity_probe_failed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 10, 4096, oldTime, oldTime).
				AddRow("shop", "_orders_ghc", 10, 4096, oldTime, oldTime).
				AddRow("shop", "_orders_del", 10, 4096, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(
			sqlmock.NewRows([]string{"DB", "STATE", "INFO"}),
		)
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(
			sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}),
		)
		mock.ExpectQuery(`FROM information_schema\.COLUMNS`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME"}).
				AddRow("shop", "_orders_ghc", "last_update"),
		)
		mock.ExpectQuery(`SELECT MAX\(last_update\) FROM`).WillReturnError(errors.New("SELECT denied on _orders_ghc"))

		items, summary, scanErr := ScanMySQLGhostOrphansDetailedOnConn(context.Background(), conn, GhostOrphanScanOptions{
			MinCooldownHours: 24,
			Now:              now,
		})
		if scanErr != nil {
			t.Fatalf("unexpected fatal scanErr: %v", scanErr)
		}
		if len(summary.GHCProbeErrs) != 1 {
			t.Fatalf("expected 1 GHCProbeErr, got %+v", summary.GHCProbeErrs)
		}
		if len(items) != 3 {
			t.Fatalf("expected 3 items, got %d", len(items))
		}
		for _, it := range items {
			if it.EligibleForCleanup || it.IneligibleReason == nil || *it.IneligibleReason != model.GhostReasonActivityProbeFailed {
				t.Fatalf("sibling %s must be ineligible(activity_probe_failed), got %+v", it.TableName, it)
			}
		}
	})
}

func TestP106_GhostPreDrainExplicitTx_AmbiguousCommitVsProvenRollback(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	steps := []model.SQLExecPlanStep{{
		Ordinal:          1,
		Kind:             model.SQLExecModeGhostOrphanCleanup,
		DatabaseName:     "shop",
		TableName:        "_orders_gho",
		BaseTableName:    "orders",
		OrphanSuffix:     model.GhostOrphanSuffixGHO,
		RequiresPreDrain: true,
		RenderedSQL:      "DROP TABLE IF EXISTS `shop`.`_orders_gho`",
	}}
	bounds := model.SQLExecPlanBounds{
		LagCheckMode: model.SQLExecLagCheckOff,
		GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
			MinCooldownHours: 24,
			DrainLargeTables: true,
			DrainBatchSize:   100,
			DrainSleepMs:     0,
		},
	}

	setupPreScan := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT VERSION\(\)`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
		mock.ExpectQuery(`SHOW CREATE TABLE`).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("_orders_gho", "CREATE TABLE _orders_gho (id BIGINT PRIMARY KEY)"))
		mock.ExpectQuery(`SELECT @@global\.binlog_format, @@global\.binlog_row_image`).WillReturnRows(sqlmock.NewRows([]string{"bf", "bri"}).AddRow("ROW", "FULL"))
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("uuid:1"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).AddRow("bin.000001", "120", "", "", "uuid:1"))
		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 200, 1024*1024, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(sqlmock.NewRows([]string{"DB", "STATE", "INFO"}))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}))
	}

	t.Run("lost_commit_ack_classifies_unknown", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		setupPreScan(mock)
		mock.ExpectBegin()
		mock.ExpectExec("DELETE FROM `shop`.`_orders_gho` LIMIT 100").WillReturnResult(sqlmock.NewResult(0, 100))
		mock.ExpectCommit().WillReturnError(io.EOF)
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnError(errors.New("closed"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnError(errors.New("closed"))
		mock.ExpectQuery(`SHOW BINARY LOG STATUS`).WillReturnError(errors.New("closed"))

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous || !strings.Contains(res.ErrorSummary, "pre-drain commit outcome uncertain") {
			t.Fatalf("lost commit ack = (outcome=%q, code=%q, summary=%q), want (unknown, sql_exec_commit_ambiguous)", res.Outcome, res.ErrorCode, res.ErrorSummary)
		}
		if len(res.StepResults) != 1 || res.StepResults[0].Status != model.SQLExecStepUnknown {
			t.Fatalf("expected step status unknown, got %+v", res.StepResults)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("proven_pre_commit_rollback_classifies_failed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		setupPreScan(mock)
		mock.ExpectBegin()
		mock.ExpectExec("DELETE FROM `shop`.`_orders_gho` LIMIT 100").WillReturnError(errors.New("Error 1213: Deadlock found when trying to get lock"))
		mock.ExpectRollback()
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("uuid:1"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).AddRow("bin.000001", "120", "", "", "uuid:1"))

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrTargetError || !strings.Contains(res.ErrorSummary, "pre-drain failed") {
			t.Fatalf("proven rollback = (outcome=%q, code=%q, summary=%q), want (failed, sql_exec_target_error)", res.Outcome, res.ErrorCode, res.ErrorSummary)
		}
		if len(res.StepResults) != 1 || res.StepResults[0].Status != model.SQLExecStepFailed {
			t.Fatalf("expected step status failed, got %+v", res.StepResults)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})
}

func TestGhostOrphanCleanup_DropTableAmbiguousOutcomeRecordsStepAndCoords(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	steps := []model.SQLExecPlanStep{
		{
			Ordinal:          1,
			Kind:             model.SQLExecModeGhostOrphanCleanup,
			DatabaseName:     "shop",
			TableName:        "_orders_del",
			BaseTableName:    "orders",
			OrphanSuffix:     model.GhostOrphanSuffixDEL,
			RequiresPreDrain: false,
			RenderedSQL:      "DROP TABLE IF EXISTS `shop`.`_orders_del`",
		},
		{
			Ordinal:          2,
			Kind:             model.SQLExecModeGhostOrphanCleanup,
			DatabaseName:     "shop",
			TableName:        "_orders_gho",
			BaseTableName:    "orders",
			OrphanSuffix:     model.GhostOrphanSuffixGHO,
			RequiresPreDrain: false,
			RenderedSQL:      "DROP TABLE IF EXISTS `shop`.`_orders_gho`",
		},
	}
	bounds := model.SQLExecPlanBounds{
		LagCheckMode: model.SQLExecLagCheckOff,
		GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
			MinCooldownHours: 24,
			DrainLargeTables: false,
		},
	}

	setupStep1AndStep2PreDrop := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT VERSION\(\)`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
		mock.ExpectQuery(`SHOW CREATE TABLE`).WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).AddRow("_orders_del", "CREATE TABLE _orders_del (id BIGINT PRIMARY KEY)"))
		mock.ExpectQuery(`SELECT @@global\.binlog_format, @@global\.binlog_row_image`).WillReturnRows(sqlmock.NewRows([]string{"bf", "bri"}).AddRow("ROW", "FULL"))
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("uuid:1"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).AddRow("bin.000001", "120", "", "", "uuid:1"))

		// Step 1: scan and successfully drop _orders_del.
		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_del", 10, 16384, oldTime, oldTime).
				AddRow("shop", "_orders_gho", 10, 16384, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(sqlmock.NewRows([]string{"DB", "STATE", "INFO"}))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}))
		mock.ExpectExec(`SET SESSION lock_wait_timeout = 10`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("DROP TABLE IF EXISTS `shop`\\.`_orders_del`").WillReturnResult(sqlmock.NewResult(0, 0))

		// Step 2: scan and prepare to drop _orders_gho.
		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 10, 16384, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(sqlmock.NewRows([]string{"DB", "STATE", "INFO"}))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}))
		mock.ExpectExec(`SET SESSION lock_wait_timeout = 10`).WillReturnResult(sqlmock.NewResult(0, 0))
	}

	t.Run("drop_table_eof_records_unknown_step_and_coords", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		setupStep1AndStep2PreDrop(mock)
		mock.ExpectExec("DROP TABLE IF EXISTS `shop`\\.`_orders_gho`").WillReturnError(io.EOF)
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnError(errors.New("closed"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnError(errors.New("closed"))
		mock.ExpectQuery(`SHOW BINARY LOG STATUS`).WillReturnError(errors.New("closed"))

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous {
			t.Fatalf("drop EOF = (outcome=%q, code=%q, summary=%q), want (unknown, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, model.SQLExecErrCommitAmbiguous)
		}
		if len(res.StepResults) != 2 {
			t.Fatalf("expected 2 step results, got %d: %+v", len(res.StepResults), res.StepResults)
		}
		if res.StepResults[0].StepOrdinal != 1 || res.StepResults[0].Status != model.SQLExecStepSucceeded {
			t.Fatalf("unexpected step 1 result: %+v", res.StepResults[0])
		}
		if res.StepResults[1].StepOrdinal != 2 ||
			res.StepResults[1].Status != model.SQLExecStepUnknown ||
			res.StepResults[1].ErrorCode != model.SQLExecErrCommitAmbiguous ||
			!strings.Contains(res.StepResults[1].ErrorSummary, "drop table outcome uncertain") {
			t.Fatalf("unexpected step 2 result: %+v", res.StepResults[1])
		}
		if res.RecoveryCoords == nil {
			t.Fatal("expected non-nil RecoveryCoords after DROP TABLE EOF")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("before_commit_eof_records_unknown_step_and_coords", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		setupStep1AndStep2PreDrop(mock)
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("uuid:1-2"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).AddRow("bin.000001", "240", "", "", "uuid:1-2"))

		exec := NewExecutor()
		exec.BeforeCommit = func(_ context.Context, _ string, table string) error {
			if table == "_orders_gho" {
				return io.EOF
			}
			return nil
		}
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous {
			t.Fatalf("BeforeCommit EOF = (outcome=%q, code=%q, summary=%q), want (unknown, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, model.SQLExecErrCommitAmbiguous)
		}
		if len(res.StepResults) != 2 {
			t.Fatalf("expected 2 step results, got %d: %+v", len(res.StepResults), res.StepResults)
		}
		if res.StepResults[0].StepOrdinal != 1 || res.StepResults[0].Status != model.SQLExecStepSucceeded {
			t.Fatalf("unexpected step 1 result: %+v", res.StepResults[0])
		}
		if res.StepResults[1].StepOrdinal != 2 ||
			res.StepResults[1].Status != model.SQLExecStepUnknown ||
			res.StepResults[1].ErrorCode != model.SQLExecErrCommitAmbiguous ||
			!strings.Contains(res.StepResults[1].ErrorSummary, "drop table outcome uncertain") {
			t.Fatalf("unexpected step 2 result: %+v", res.StepResults[1])
		}
		if res.RecoveryCoords == nil || res.RecoveryCoords.MySQLGTID != "uuid:1-2" || res.RecoveryCoords.BinlogPos != 240 {
			t.Fatalf("expected post-exec RecoveryCoords (gtid=uuid:1-2, pos=240), got %+v", res.RecoveryCoords)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("before_commit_non_unknown_error_records_failed_step_and_coords", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		setupStep1AndStep2PreDrop(mock)
		mock.ExpectQuery(`SELECT @@global\.gtid_executed`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("uuid:1-2"))
		mock.ExpectQuery(`SHOW MASTER STATUS`).WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).AddRow("bin.000001", "240", "", "", "uuid:1-2"))

		exec := NewExecutor()
		exec.BeforeCommit = func(_ context.Context, _ string, table string) error {
			if table == "_orders_gho" {
				return &mysqldriver.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded; try restarting transaction"}
			}
			return nil
		}
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrTargetError {
			t.Fatalf("BeforeCommit error = (outcome=%q, code=%q, summary=%q), want (failed, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, model.SQLExecErrTargetError)
		}
		if len(res.StepResults) != 2 {
			t.Fatalf("expected 2 step results, got %d: %+v", len(res.StepResults), res.StepResults)
		}
		if res.StepResults[0].StepOrdinal != 1 || res.StepResults[0].Status != model.SQLExecStepSucceeded {
			t.Fatalf("unexpected step 1 result: %+v", res.StepResults[0])
		}
		if res.StepResults[1].StepOrdinal != 2 ||
			res.StepResults[1].Status != model.SQLExecStepFailed ||
			res.StepResults[1].ErrorCode != model.SQLExecErrTargetError ||
			!strings.Contains(res.StepResults[1].ErrorSummary, "lock wait timeout exceeded") {
			t.Fatalf("unexpected step 2 result: %+v", res.StepResults[1])
		}
		if res.RecoveryCoords == nil || res.RecoveryCoords.MySQLGTID != "uuid:1-2" || res.RecoveryCoords.BinlogPos != 240 {
			t.Fatalf("expected post-exec RecoveryCoords (gtid=uuid:1-2, pos=240), got %+v", res.RecoveryCoords)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})
}
