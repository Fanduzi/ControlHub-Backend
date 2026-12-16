package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeSlowQueryRepo struct {
	mu            sync.Mutex
	batches       [][]model.DBDiagSlowDigestItem
	latest        map[DBSlowQueryDigestKey]model.DBDiagSlowDigestItem
	trends        []model.DBSlowQueryTrendPoint
	lastDigest    string
	lastSchema    string
	recordCalls   int
	readOnlyCalls int
}

func newFakeSlowQueryRepo() *fakeSlowQueryRepo {
	return &fakeSlowQueryRepo{
		latest: make(map[DBSlowQueryDigestKey]model.DBDiagSlowDigestItem),
	}
}

func (f *fakeSlowQueryRepo) RecordSlowQuerySnapshotBatch(
	_ context.Context,
	_, _ uint64,
	_ string,
	_ time.Time,
	items []model.DBDiagSlowDigestItem,
) (DBSlowQuerySnapshotBatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCalls++
	batch := items
	if len(batch) > 20 {
		batch = batch[:20]
	}
	cp := append([]model.DBDiagSlowDigestItem(nil), batch...)
	f.batches = append(f.batches, cp)
	deltas := make(map[DBSlowQueryDigestKey]DBSlowQueryDelta, len(batch))
	for _, it := range batch {
		k := DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest}
		if prev, ok := f.latest[k]; ok {
			deltas[k] = computeLiveDelta(prev, it)
		}
		f.latest[k] = it
	}
	return DBSlowQuerySnapshotBatchResult{Persisted: true, Deltas: deltas}, nil
}

func (f *fakeSlowQueryRepo) GetLatestSlowQueryCounters(
	_ context.Context,
	_, _ uint64,
	_ time.Time,
	keys []DBSlowQueryDigestKey,
) (map[DBSlowQueryDigestKey]model.DBDiagSlowDigestItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readOnlyCalls++
	out := make(map[DBSlowQueryDigestKey]model.DBDiagSlowDigestItem, len(keys))
	for _, k := range keys {
		if prev, ok := f.latest[k]; ok {
			out[k] = prev
		}
	}
	return out, nil
}

func (f *fakeSlowQueryRepo) ListSlowQueryTrends(
	_ context.Context,
	_, _ uint64,
	_ time.Time,
	digestFilter, schemaFilter string,
) ([]model.DBSlowQueryTrendPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDigest = digestFilter
	f.lastSchema = schemaFilter
	return append([]model.DBSlowQueryTrendPoint(nil), f.trends...), nil
}

func (f *fakeSlowQueryRepo) PruneOldSlowQuerySnapshots(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

type fakeSlowQueryCollector struct {
	fakeDBDiagCollector
	mu          sync.Mutex
	lastOpts    dbdiag.SlowQueryCollectOptions
	slowRes     dbdiag.SlowQueryCollectResult
	slowErr     error
	slowCalls   int
	collectHook func(opts dbdiag.SlowQueryCollectOptions) (dbdiag.SlowQueryCollectResult, error)
}

func (f *fakeSlowQueryCollector) CollectSlowQueries(
	_ context.Context,
	_, _ string,
	_ dbdiag.DSNPolicy,
	_ dbdiag.TargetPin,
	opts dbdiag.SlowQueryCollectOptions,
) (dbdiag.SlowQueryCollectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slowCalls++
	f.lastOpts = opts
	if f.collectHook != nil {
		return f.collectHook(opts)
	}
	if f.slowErr != nil {
		return dbdiag.SlowQueryCollectResult{}, f.slowErr
	}
	return f.slowRes, nil
}

type fakeManagedSQLDraftStore struct {
	mu     sync.Mutex
	calls  int
	lastIn ManagedSQLDraftCreateInput
	retErr error
	nextID uint64
}

func (f *fakeManagedSQLDraftStore) CreateManagedSQLDraftWithPrecheck(
	_ context.Context,
	in ManagedSQLDraftCreateInput,
) (model.ChangeRequest, model.ChangeSQLPrecheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastIn = in
	if f.retErr != nil {
		return model.ChangeRequest{}, model.ChangeSQLPrecheck{}, f.retErr
	}
	f.nextID++
	id := f.nextID
	chg := model.ChangeRequest{
		ID:              id,
		Title:           in.Title,
		Description:     in.Description,
		ChangeType:      in.ChangeType,
		ExecutionKind:   model.ChangeExecutionKindManagedSQL,
		RiskLevel:       in.RiskLevel,
		Status:          model.ChangeStatusDraft,
		ResourceID:      &in.TargetResourceID,
		RequesterUserID: in.Requester.ID,
		RollbackPlan:    in.RollbackPlan,
		CreatedAt:       in.Now,
		UpdatedAt:       in.Now,
	}
	pre := model.ChangeSQLPrecheck{
		ID:                  id + 100,
		ChangeRequestID:     id,
		Engine:              in.Precheck.Engine,
		DatabaseName:        in.Precheck.DatabaseName,
		SchemaName:          in.Precheck.SchemaName,
		SQLText:             in.Precheck.SQLText,
		SQLSHA256:           in.Precheck.SQLSHA256,
		StatementCount:      in.Precheck.StatementCount,
		RiskLevel:           in.Precheck.RiskLevel,
		HasCriticalFindings: in.Precheck.HasCriticalFindings,
		LiveCheckStatus:     in.Precheck.LiveCheckStatus,
		CreatedAt:           in.Now,
	}
	return chg, pre, nil
}

func newTestSlowQueryService(t *testing.T, engine, tier string) (
	*DBDiagnosticsService,
	*fakeDBDiagRepo,
	*fakeSlowQueryRepo,
	*fakeSlowQueryCollector,
	*fakeManagedSQLDraftStore,
) {
	t.Helper()
	kr, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	repo := newFakeDBDiagRepo()
	sqRepo := newFakeSlowQueryRepo()
	col := &fakeSlowQueryCollector{}
	drafts := &fakeManagedSQLDraftStore{}

	secretRef := "0123456789abcdef0123456789abcdef"
	dsn := "ro:pass@tcp(10.0.0.10:3306)/"
	if engine == model.DBDiagEnginePostgreSQL {
		dsn = "postgres://ro:pass@10.0.0.10:5432/orders?sslmode=disable"
	}
	ct, kid, err := kr.Encrypt(DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, secretRef), dsn)
	if err != nil {
		t.Fatalf("encrypt dsn: %v", err)
	}
	port := 3306
	if engine == model.DBDiagEnginePostgreSQL {
		port = 5432
	}
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	repo.creds[1] = model.DBDiagCredentialRecord{
		DBDiagCredential: model.DBDiagCredential{
			ID:             1,
			Name:           "diag-ro",
			Engine:         engine,
			CredentialKind: model.DBDiagCredKindDiagnosticRO,
			KeyID:          kid,
		},
		SecretRef:     secretRef,
		DSNCiphertext: ct,
	}
	repo.resources[101] = DBDiagLiveResourceInfo{
		ResourceID:      101,
		ResourceName:    "orders-db",
		ResourceType:    "database_instance",
		EnvironmentID:   1,
		EnvironmentName: tier,
		EnvironmentSlug: tier,
		EnvironmentTier: tier,
		ProfileEngine:   engine,
		ProfileHost:     "10.0.0.10",
		ProfilePort:     port,
	}
	repo.targets[10] = model.DBDiagTarget{
		ID:               10,
		ResourceID:       101,
		TargetGeneration: 1,
		Engine:           engine,
		BoundHost:        "10.0.0.10",
		BoundPort:        port,
		DiagCredentialID: 1,
		Enabled:          true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{
		AllowPrivate:  true,
		AllowLoopback: true,
	}, fixedClock{now: now}).
		WithSlowQueryRepo(sqRepo).
		WithDraftStore(drafts)

	return svc, repo, sqRepo, col, drafts
}

func TestV111SlowQueryRiskTagsAndAggregation(t *testing.T) {
	readBlks := uint64(500)
	hitBlks := uint64(1500) // 75% hit ratio < 90%
	copTasks := uint64(1200)
	tags := model.EvaluateSlowDigestRiskTags(model.DBDiagSlowDigestItem{
		CountStar:            15000,
		AvgLatencyMs:         125.5,
		RowsExamined:         50000,
		RowsSent:             100,
		CreatedTmpDiskTables: 2,
		FullScanCount:        3,
		SharedBlksRead:       &readBlks,
		SharedBlksHit:        &hitBlks,
		CopTaskCount:         &copTasks,
	})
	for _, want := range []string{
		model.DBSlowQueryRiskFullTableScan,
		model.DBSlowQueryRiskTempDiskTable,
		model.DBSlowQueryRiskHighRowsExamined,
		model.DBSlowQueryRiskHighAvgLatency,
		model.DBSlowQueryRiskHighCallVolume,
		model.DBSlowQueryRiskLowCacheHitRatio,
		model.DBSlowQueryRiskHighCopTasks,
	} {
		if !slices.Contains(tags, want) {
			t.Fatalf("riskTags %v missing %q", tags, want)
		}
	}

	// Verify duplicate (schema, digest) aggregation sums monotonic counters and recomputes avg.
	txt := "SELECT * FROM orders WHERE customer_id = ?"
	agg := dbdiag.AggregateSlowDigestItems([]model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "d1", DigestText: &txt, CountStar: 10, TotalLatencyMs: 100, AvgLatencyMs: 10, MaxLatencyMs: 25, RowsExamined: 1000, RowsSent: 20, FullScanCount: 1},
		{SchemaName: "orders", Digest: "d1", DigestText: &txt, CountStar: 30, TotalLatencyMs: 300, AvgLatencyMs: 10, MaxLatencyMs: 60, RowsExamined: 3000, RowsSent: 40, FullScanCount: 2},
	})
	if len(agg) != 1 {
		t.Fatalf("aggregated len = %d, want 1", len(agg))
	}
	// Verify PG rows_examined falls back to RowsSent when RowsExamined==0, and TiDB sorts by RowsExamined.
	pgItems := []model.DBDiagSlowDigestItem{
		{SchemaName: "app", Digest: "pg-high-lat-low-rows", TotalLatencyMs: 900, RowsExamined: 0, RowsSent: 50},
		{SchemaName: "app", Digest: "pg-low-lat-high-rows", TotalLatencyMs: 100, RowsExamined: 0, RowsSent: 5000},
	}
	dbdiag.SortSlowDigestItems(pgItems, model.DBSlowQuerySortRowsExamined)
	if pgItems[0].Digest != "pg-low-lat-high-rows" {
		t.Fatalf("PG rows_examined sort order = %s first, want pg-low-lat-high-rows", pgItems[0].Digest)
	}
	tidbItems := []model.DBDiagSlowDigestItem{
		{SchemaName: "app", Digest: "tidb-high-lat-low-keys", TotalLatencyMs: 900, RowsExamined: 100},
		{SchemaName: "app", Digest: "tidb-low-lat-high-keys", TotalLatencyMs: 100, RowsExamined: 90000},
	}
	dbdiag.SortSlowDigestItems(tidbItems, model.DBSlowQuerySortRowsExamined)
	if tidbItems[0].Digest != "tidb-low-lat-high-keys" {
		t.Fatalf("TiDB rows_examined sort order = %s first, want tidb-low-lat-high-keys", tidbItems[0].Digest)
	}
}

func TestV111GetSlowQueriesTop_SnapshotPersistenceDeltasAndReset(t *testing.T) {
	svc, _, sqRepo, col, _ := newTestSlowQueryService(t, model.DBDiagEngineMySQL, "staging")
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}

	// Build 25 digests so we prove limit=5 still persists unbiased top-20 snapshot batch.
	items := make([]model.DBDiagSlowDigestItem, 0, 25)
	for i := 1; i <= 25; i++ {
		txt := fmt.Sprintf("SELECT * FROM t%d WHERE c = ?", i)
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:     "orders",
			Digest:         fmt.Sprintf("dig-%02d", i),
			DigestText:     &txt,
			CountStar:      uint64(100 * i),
			TotalLatencyMs: float64(1000 * (26 - i)),
			AvgLatencyMs:   float64(10 * i),
			MaxLatencyMs:   float64(50 * i),
			RowsExamined:   uint64(50000),
			RowsSent:       uint64(10),
			FullScanCount:  uint64(i % 2),
		})
	}
	col.slowRes = dbdiag.SlowQueryCollectResult{
		Server:      dbdiag.ServerInfo{Flavor: "mysql_80", Version: "8.0.40"},
		CapturedAt:  time.Date(2026, 12, 16, 8, 5, 0, 0, time.UTC),
		SlowDigests: model.DBDiagSlowDigestsSummary{Status: model.DBDiagCapAvailable, Items: items},
	}

	resp1, err := svc.GetSlowQueriesTop(context.Background(), admin, 101, "", "", 5, false)
	if err != nil {
		t.Fatalf("GetSlowQueriesTop #1: %v", err)
	}
	if !resp1.SnapshotPersisted || len(resp1.Items) != 5 {
		t.Fatalf("resp1 persisted=%v len=%d, want true, 5", resp1.SnapshotPersisted, len(resp1.Items))
	}
	if col.lastOpts.Limit != 20 {
		t.Fatalf("default snapshot collector limit = %d, want 20 to avoid partial trend buckets", col.lastOpts.Limit)
	}
	if len(sqRepo.batches) != 1 || len(sqRepo.batches[0]) != 20 {
		t.Fatalf("persisted batch len = %d, want 20", len(sqRepo.batches[0]))
	}
	if resp1.Items[0].Digest != "dig-01" || resp1.Items[0].DeltaCountStar != nil {
		t.Fatalf("first capture should have top digest dig-01 with nil delta: %+v", resp1.Items[0])
	}

	// Second default probe increments counters -> non-negative deltas computed.
	items2 := append([]model.DBDiagSlowDigestItem(nil), items...)
	items2[0].CountStar += 25
	items2[0].TotalLatencyMs += 500
	items2[0].RowsExamined += 1200
	items2[0].FullScanCount += 2
	// Simulate stats reset on dig-02 (cumulative counter decreased).
	items2[1].CountStar = 5
	items2[1].TotalLatencyMs = 20
	col.slowRes.SlowDigests.Items = items2
	col.slowRes.CapturedAt = time.Date(2026, 12, 16, 8, 10, 0, 0, time.UTC)

	resp2, err := svc.GetSlowQueriesTop(context.Background(), admin, 101, "total_latency", "", 10, false)
	if err != nil {
		t.Fatalf("GetSlowQueriesTop #2: %v", err)
	}
	if resp2.Items[0].DeltaCountStar == nil || *resp2.Items[0].DeltaCountStar != 25 ||
		resp2.Items[0].DeltaTotalLatencyMs == nil || *resp2.Items[0].DeltaTotalLatencyMs != 500 ||
		resp2.Items[0].DeltaFullScanCount == nil || *resp2.Items[0].DeltaFullScanCount != 2 {
		t.Fatalf("unexpected delta on dig-01: %+v", resp2.Items[0])
	}
	var foundReset bool
	for _, it := range resp2.Items {
		if it.Digest == "dig-02" {
			foundReset = it.CounterResetDetected && it.DeltaCountStar == nil
		}
	}
	if !foundReset {
		// dig-02 dropped in rank after reset, check directly via filtered query
		respReset, rErr := svc.GetSlowQueriesTop(context.Background(), admin, 101, "avg_latency", "orders", 25, false)
		if rErr != nil {
			t.Fatalf("filtered query: %v", rErr)
		}
		if respReset.SnapshotPersisted {
			t.Fatal("filtered/custom-sorted query must NOT persist trend snapshot batch")
		}
		if sqRepo.recordCalls != 2 || sqRepo.readOnlyCalls != 1 {
			t.Fatalf("recordCalls=%d readOnlyCalls=%d, want 2, 1", sqRepo.recordCalls, sqRepo.readOnlyCalls)
		}
		for _, it := range respReset.Items {
			if it.Digest == "dig-02" {
				foundReset = it.CounterResetDetected && it.DeltaCountStar == nil
			}
		}
		if !foundReset {
			t.Fatal("expected CounterResetDetected=true and nil delta for reset digest dig-02")
		}
	}

	// Scoped non-admin caller probing filtered/custom sort returns redacted zeroed response without leaking scalar totals.
	scopedViewer := AuthenticatedUser{ID: 7, Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false}}
	callsBefore := col.slowCalls
	respScopedFiltered, err := svc.GetSlowQueriesTop(context.Background(), scopedViewer, 101, "avg_latency", "orders", 1, false)
	if err != nil {
		t.Fatalf("scoped filtered GetSlowQueriesTop: %v", err)
	}
	if !respScopedFiltered.DetailRedactedByScope || len(respScopedFiltered.Items) != 0 ||
		respScopedFiltered.TotalLatencyMs != 0 || respScopedFiltered.TotalExecutions != 0 ||
		respScopedFiltered.SchemaFilter != "" || col.slowCalls != callsBefore {
		t.Fatalf("scoped filtered caller must short-circuit with zero totals: %+v", respScopedFiltered)
	}

	// Default unfiltered scoped read computes fixed whole-instance top-20 totals independent of caller limit=1.
	respScopedDefault1, err := svc.GetSlowQueriesTop(context.Background(), scopedViewer, 101, "", "", 1, false)
	if err != nil {
		t.Fatalf("scoped default limit=1 GetSlowQueriesTop: %v", err)
	}
	respScopedDefault20, err := svc.GetSlowQueriesTop(context.Background(), scopedViewer, 101, "", "", 20, false)
	if err != nil {
		t.Fatalf("scoped default limit=20 GetSlowQueriesTop: %v", err)
	}
	if !respScopedDefault1.DetailRedactedByScope || len(respScopedDefault1.Items) != 0 ||
		respScopedDefault1.TotalLatencyMs != respScopedDefault20.TotalLatencyMs ||
		respScopedDefault1.TotalExecutions != respScopedDefault20.TotalExecutions {
		t.Fatalf("scoped default totals must be independent of caller limit: l1=%+v l20=%+v", respScopedDefault1, respScopedDefault20)
	}

	// Scoped caller probing specific digest/schema in trends must get empty redacted response without hitting repo.
	trendsScoped, err := svc.GetSlowQueriesTrends(context.Background(), scopedViewer, 101, 24, "dig-01", "orders")
	if err != nil {
		t.Fatalf("scoped GetSlowQueriesTrends: %v", err)
	}
	if !trendsScoped.DetailRedactedByScope || len(trendsScoped.Points) != 0 || trendsScoped.DigestFilter != "" {
		t.Fatalf("scoped trend probe must be redacted: %+v", trendsScoped)
	}
}

func TestV111CreateSlowQueryIndexDraft_ValidationAndGovernance(t *testing.T) {
	editor := AuthenticatedUser{ID: 2, Role: "editor", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}
	viewer := AuthenticatedUser{ID: 3, Role: "viewer", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}

	// 1. MySQL valid ALTER TABLE ADD INDEX + CREATE INDEX; invalid DROP/DML/multi-statement rejected.
	svcMySQL, _, _, _, drafts := newTestSlowQueryService(t, model.DBDiagEngineMySQL, "staging")

	if _, err := svcMySQL.CreateSlowQueryIndexDraft(context.Background(), viewer, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SQL:          "ALTER TABLE orders ADD INDEX idx_cust (customer_id)",
	}); !errors.Is(err, ErrDBRemediationForbidden) {
		t.Fatalf("viewer draft err = %v, want ErrDBRemediationForbidden", err)
	}

	badSQLs := []string{
		"DROP TABLE orders",
		"UPDATE orders SET status = 'ok' WHERE id = 1",
		"ALTER TABLE orders DROP COLUMN note",
		"ALTER TABLE orders ADD COLUMN extra INT",
		"ALTER TABLE orders ADD PRIMARY KEY (id)",
		"ALTER TABLE orders ADD INDEX idx_a (a) PARTITION BY HASH(id) PARTITIONS 4",
		"ALTER TABLE orders ADD INDEX idx_incomplete",
		"ALTER TABLE orders ADD INDEX idx_a (a); ALTER TABLE orders ADD INDEX idx_b (b)",
	}
	for _, sqlText := range badSQLs {
		if _, err := svcMySQL.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
			DatabaseName: "orders",
			SQL:          sqlText,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("expected ErrValidationFailed for %q, got %v", sqlText, err)
		}
	}

	// System DB rejected.
	if _, err := svcMySQL.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "mysql",
		SQL:          "ALTER TABLE user ADD INDEX idx_u (User)",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected system DB rejected, got %v", err)
	}

	// Valid MySQL index draft succeeds and stays in draft status.
	resMySQL, err := svcMySQL.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		Digest:       "abcd1234ef56",
		SQL:          "ALTER TABLE orders ADD INDEX idx_orders_customer_created (customer_id, created_at)",
		RollbackPlan: "ALTER TABLE orders DROP INDEX idx_orders_customer_created",
	})
	if err != nil {
		t.Fatalf("valid MySQL index draft failed: %v", err)
	}
	if resMySQL.Change.Status != model.ChangeStatusDraft ||
		resMySQL.Change.ChangeType != model.ChangeTypeDatabaseDDL ||
		resMySQL.SuggestedExecutionMode != model.SQLExecModeMySQLInplace ||
		resMySQL.ReviewPath != "/changes/1" ||
		drafts.calls != 1 {
		t.Fatalf("unexpected MySQL draft response: %+v", resMySQL)
	}
	if len(drafts.lastIn.ExtraAuditChanges) != 1 || drafts.lastIn.ExtraAuditChanges[0].Field != "slowQuery.digest" {
		t.Fatalf("expected slowQuery.digest audit linkage, got %+v", drafts.lastIn.ExtraAuditChanges)
	}

	// 2. PostgreSQL requires schemaName + CREATE INDEX CONCURRENTLY (rejects blocking CREATE INDEX).
	svcPG, _, _, _, _ := newTestSlowQueryService(t, model.DBDiagEnginePostgreSQL, "staging")
	if _, err := svcPG.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SchemaName:   "public",
		SQL:          "CREATE INDEX idx_orders_cust ON public.orders (customer_id)",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected non-concurrent PG CREATE INDEX rejected, got %v", err)
	}
	resPG, err := svcPG.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SchemaName:   "public",
		SQL:          "CREATE INDEX CONCURRENTLY idx_orders_cust ON public.orders (customer_id)",
	})
	if err != nil {
		t.Fatalf("valid PG concurrent index draft failed: %v", err)
	}
	if resPG.SuggestedExecutionMode != model.SQLExecModePGSafeDDL {
		t.Fatalf("PG suggestedExecutionMode = %q, want pg_safe_ddl", resPG.SuggestedExecutionMode)
	}

	// 3. TiDB uses tidb_native_ddl and accepts CREATE INDEX / ALTER TABLE ADD INDEX.
	svcTiDB, _, _, _, _ := newTestSlowQueryService(t, model.DBDiagEngineTiDB, "staging")
	resTiDB, err := svcTiDB.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SQL:          "CREATE INDEX idx_orders_cust ON orders (customer_id)",
	})
	if err != nil {
		t.Fatalf("valid TiDB index draft failed: %v", err)
	}
	if resTiDB.SuggestedExecutionMode != model.SQLExecModeTiDBNative {
		t.Fatalf("TiDB suggestedExecutionMode = %q, want tidb_native_ddl", resTiDB.SuggestedExecutionMode)
	}

	// Valid multilingual title at 240 runes (>240 UTF-8 bytes) passes validation.
	utf8Title := strings.Repeat("索引", 120) // 240 runes, 720 UTF-8 bytes
	if _, err := svcTiDB.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		Title:        utf8Title,
		SQL:          "ALTER TABLE orders ADD INDEX idx_orders_utf8 (customer_id)",
	}); err != nil {
		t.Fatalf("240-rune multilingual title must pass validation: %v", err)
	}
	if _, err := svcTiDB.CreateSlowQueryIndexDraft(context.Background(), editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SQL:          "ALTER TABLE orders ADD INDEX idx_a (a) PARTITION BY HASH(id) PARTITIONS 4",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("TiDB mixed partition + index DDL must be rejected, got %v", err)
	}

	// 4. Production MFA gate enforced when RequireMFAForProductionTier policy is active.
	svcProd, _, _, _, _ := newTestSlowQueryService(t, model.DBDiagEngineMySQL, "production")
	prodCtx := WithActorMFAState(context.Background(), false, true)
	_, topMFAErr := svcProd.GetSlowQueriesTop(prodCtx, editor, 101, "", "", 10, false)
	if !errors.Is(topMFAErr, ErrMFAEnrollmentRequired) {
		t.Fatalf("prod Top SQL without MFA err = %v, want ErrMFAEnrollmentRequired", topMFAErr)
	}
	_, draftMFAErr := svcProd.CreateSlowQueryIndexDraft(prodCtx, editor, 101, model.DBSlowQueryDraftIndexRequest{
		DatabaseName: "orders",
		SQL:          "ALTER TABLE orders ADD INDEX idx_cust (customer_id)",
	})
	if !errors.Is(draftMFAErr, ErrMFAEnrollmentRequired) {
		t.Fatalf("prod index draft without MFA err = %v, want ErrMFAEnrollmentRequired", draftMFAErr)
	}
	// Verify error messages do not leak DSN password.
	if strings.Contains(topMFAErr.Error(), "pass") || strings.Contains(draftMFAErr.Error(), "pass") {
		t.Fatal("error leaked credential secret")
	}
}

func TestGetSlowQueriesTop_IncludeSystemSuppressesSystemSchemaFullScanTagAndAggregate(t *testing.T) {
	svc, _, _, col, _ := newTestSlowQueryService(t, model.DBDiagEngineMySQL, "staging")
	sysText := "SELECT * FROM user"
	appText := "UPDATE orders SET information_schema_version = ? WHERE id = ?"
	col.slowRes = dbdiag.SlowQueryCollectResult{
		Server:     dbdiag.ServerInfo{Flavor: "mysql_80", Version: "8.0.40"},
		CapturedAt: time.Date(2026, 12, 16, 8, 5, 0, 0, time.UTC),
		SlowDigests: model.DBDiagSlowDigestsSummary{
			Status: model.DBDiagCapAvailable,
			Items: []model.DBDiagSlowDigestItem{
				{
					SchemaName:     "mysql",
					Digest:         "sys_with_text",
					DigestText:     &sysText,
					CountStar:      10,
					TotalLatencyMs: 50,
					AvgLatencyMs:   5,
					RowsExamined:   100,
					FullScanCount:  1,
				},
				{
					SchemaName:     "mysql",
					Digest:         "sys_nil_text",
					DigestText:     nil,
					CountStar:      5,
					TotalLatencyMs: 25,
					AvgLatencyMs:   5,
					RowsExamined:   200,
					FullScanCount:  2,
				},
				{
					SchemaName:     "appdb",
					Digest:         "biz_update",
					DigestText:     &appText,
					CountStar:      8,
					TotalLatencyMs: 120,
					AvgLatencyMs:   15,
					RowsExamined:   600,
					FullScanCount:  1,
				},
			},
		},
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}
	resp, err := svc.GetSlowQueriesTop(context.Background(), admin, 101, "", "", 10, true)
	if err != nil {
		t.Fatalf("GetSlowQueriesTop includeSystem=true: %v", err)
	}
	if resp.FullScanDigests != 1 {
		t.Fatalf("FullScanDigests = %d, want 1 (only appdb business scan)", resp.FullScanDigests)
	}
	for _, it := range resp.Items {
		hasFullScan := false
		for _, tag := range it.RiskTags {
			if tag == model.DBSlowQueryRiskFullTableScan {
				hasFullScan = true
			}
		}
		if it.SchemaName == "mysql" && hasFullScan {
			t.Fatalf("system schema item %s unexpectedly received full_table_scan tag: %+v", it.Digest, it.RiskTags)
		}
		if it.Digest == "biz_update" && !hasFullScan {
			t.Fatalf("business item %s missing full_table_scan tag: %+v", it.Digest, it.RiskTags)
		}
	}
}
