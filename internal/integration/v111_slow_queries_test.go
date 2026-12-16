//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestV111SlowQueries_Migration00065AndGenerationIsolation(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v111_sq_repo_it")
	adminID := insertAuthzTestUser(t, db, "v111-repo-admin@example.com", "admin")

	var env1ID, env2ID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&env1ID); err != nil {
		t.Fatalf("select env1: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE id <> ? ORDER BY id ASC LIMIT 1`, env1ID).Scan(&env2ID); err != nil {
		t.Fatalf("select env2: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	r1, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v111-sq-db-1", ResourceType: "database_instance", EnvironmentID: env1ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 1: %v", err)
	}
	r2, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v111-sq-db-2", ResourceType: "database_instance", EnvironmentID: env2ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 2: %v", err)
	}

	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v111-ro', 'mysql', 'diagnostic_ro', 'abcdef0123456789abcdef0123456789', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("seed diag cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	for _, resID := range []uint64{r1.ID, r2.ID} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_targets (
				resource_id, target_generation, engine, bound_host, bound_port,
				diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
				created_by_user_id, created_at, updated_at
			) VALUES (?, 1, 'mysql', '10.0.0.10', 3306, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
		`, resID, credID, adminID); err != nil {
			t.Fatalf("seed diag target %d: %v", resID, err)
		}
	}

	repo := mysql.NewDBDiagnosticsRepository(db)
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	t1 := t0.Add(5 * time.Minute)
	t2 := t1.Add(5 * time.Minute)
	txt := "SELECT * FROM orders WHERE customer_id = ?"

	// 1. First snapshot on r1 gen 1 -> baseline (nil delta).
	b1, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t0, []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", DigestText: &txt, CountStar: 100, TotalLatencyMs: 500, AvgLatencyMs: 5, MaxLatencyMs: 20, RowsExamined: 10000, RowsSent: 100, FullScanCount: 10},
	})
	if err != nil || !b1.Persisted {
		t.Fatalf("batch 1: persisted=%v err=%v", b1.Persisted, err)
	}
	d1 := b1.Deltas[service.DBSlowQueryDigestKey{SchemaName: "orders", Digest: "dig1"}]
	if d1.DeltaCountStar != nil || d1.CounterResetDetected {
		t.Fatalf("baseline should have nil delta & reset=false, got %+v", d1)
	}

	// 2. Second snapshot on r1 gen 1 -> non-negative delta.
	b2, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t1, []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", DigestText: &txt, CountStar: 160, TotalLatencyMs: 850, AvgLatencyMs: 5.31, MaxLatencyMs: 30, RowsExamined: 16000, RowsSent: 160, FullScanCount: 14},
	})
	if err != nil || !b2.Persisted {
		t.Fatalf("batch 2: persisted=%v err=%v", b2.Persisted, err)
	}
	d2 := b2.Deltas[service.DBSlowQueryDigestKey{SchemaName: "orders", Digest: "dig1"}]
	if d2.DeltaCountStar == nil || *d2.DeltaCountStar != 60 || d2.DeltaTotalLatencyMs == nil || *d2.DeltaTotalLatencyMs != 350 || d2.DeltaFullScanCount == nil || *d2.DeltaFullScanCount != 4 {
		t.Fatalf("unexpected delta on batch 2: %+v", d2)
	}

	// 3. Third snapshot simulates stats reset (counter decreases) -> CounterResetDetected=true, NULL deltas.
	b3, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t2, []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", DigestText: &txt, CountStar: 12, TotalLatencyMs: 40, AvgLatencyMs: 3.33, MaxLatencyMs: 10, RowsExamined: 500, RowsSent: 12, FullScanCount: 1},
	})
	if err != nil || !b3.Persisted {
		t.Fatalf("batch 3: persisted=%v err=%v", b3.Persisted, err)
	}
	d3 := b3.Deltas[service.DBSlowQueryDigestKey{SchemaName: "orders", Digest: "dig1"}]
	if !d3.CounterResetDetected || d3.DeltaCountStar != nil {
		t.Fatalf("expected reset detection on batch 3, got %+v", d3)
	}

	// 3b. Out-of-order and equal-microsecond timestamps must be skipped without corrupting deltas.
	outOfOrder, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t1, []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", DigestText: &txt, CountStar: 150, TotalLatencyMs: 800},
	})
	if err != nil || outOfOrder.Persisted {
		t.Fatalf("out-of-order timestamp write must be skipped, got persisted=%v err=%v", outOfOrder.Persisted, err)
	}
	equalTs, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t2, []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", DigestText: &txt, CountStar: 20, TotalLatencyMs: 50},
	})
	if err != nil || equalTs.Persisted {
		t.Fatalf("equal-microsecond timestamp write must be skipped, got persisted=%v err=%v", equalTs.Persisted, err)
	}

	// 3c. Binary collation keeps case-distinct schema names (Orders vs orders) isolated in baselines and trends.
	t3 := t2.Add(5 * time.Minute)
	bCase, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t3, []model.DBDiagSlowDigestItem{
		{SchemaName: "Orders", Digest: "dig1", DigestText: &txt, CountStar: 5, TotalLatencyMs: 15},
	})
	if err != nil || !bCase.Persisted {
		t.Fatalf("case-distinct schema batch: persisted=%v err=%v", bCase.Persisted, err)
	}
	dCase := bCase.Deltas[service.DBSlowQueryDigestKey{SchemaName: "Orders", Digest: "dig1"}]
	if dCase.DeltaCountStar != nil || dCase.CounterResetDetected {
		t.Fatalf("case-distinct schema 'Orders' must start its own clean baseline, got %+v", dCase)
	}

	// 4. Trends query returns 3 chronological points strictly for lowercase 'orders' gen 1.
	pts, err := repo.ListSlowQueryTrends(context.Background(), r1.ID, 1, t0.Add(-time.Minute), "dig1", "orders")
	if err != nil {
		t.Fatalf("ListSlowQueryTrends: %v", err)
	}
	if len(pts) != 3 {
		t.Fatalf("trend points len = %d, want 3 (excluding 'Orders')", len(pts))
	}
	if pts[0].DeltaCountStar != nil || pts[1].DeltaCountStar == nil || *pts[1].DeltaCountStar != 60 || !pts[2].CounterResetDetected {
		t.Fatalf("unexpected trend points: %+v", pts)
	}

	// 5. Rebinding target bumps generation -> stale gen 1 write rejected, gen 2 starts clean without comparing to gen 1.
	if _, err := db.Exec(`UPDATE db_diagnostic_targets SET target_generation = 2 WHERE resource_id = ?`, r1.ID); err != nil {
		t.Fatalf("bump target_generation: %v", err)
	}
	staleRes, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r1.ID, 1, "mysql", t2.Add(time.Minute), []model.DBDiagSlowDigestItem{
		{SchemaName: "orders", Digest: "dig1", CountStar: 999, TotalLatencyMs: 9999},
	})
	if err != nil || staleRes.Persisted {
		t.Fatalf("stale generation write must be skipped, got persisted=%v err=%v", staleRes.Persisted, err)
	}
	gen2Pts, err := repo.ListSlowQueryTrends(context.Background(), r1.ID, 2, t0.Add(-time.Minute), "", "")
	if err != nil || len(gen2Pts) != 0 {
		t.Fatalf("gen 2 must start empty, got len=%d err=%v", len(gen2Pts), err)
	}

	// 6. Scoped PruneOldSlowQuerySnapshots deletes only in-scope rows (r1 in env1, leaving r2 in env2 intact).
	oldTime := time.Now().UTC().Add(-40 * 24 * time.Hour).Truncate(time.Microsecond)
	if _, err := repo.RecordSlowQuerySnapshotBatch(context.Background(), r2.ID, 1, "mysql", oldTime, []model.DBDiagSlowDigestItem{
		{SchemaName: "billing", Digest: "dig2", CountStar: 50, TotalLatencyMs: 100},
	}); err != nil {
		t.Fatalf("seed old r2 snapshot: %v", err)
	}
	if _, err := db.Exec(`UPDATE db_slow_query_snapshots SET captured_at = ? WHERE resource_id = ?`, oldTime, r1.ID); err != nil {
		t.Fatalf("age r1 snapshots: %v", err)
	}
	scopedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{
		{EnvironmentID: &env1ID},
	}))
	deleted, err := repo.PruneOldSlowQuerySnapshots(scopedCtx, time.Now().UTC().Add(-30*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("scoped PruneOldSlowQuerySnapshots: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("scoped pruned count = %d, want 4 (only r1)", deleted)
	}
	var r2Remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_slow_query_snapshots WHERE resource_id = ?`, r2.ID).Scan(&r2Remaining); err != nil {
		t.Fatalf("count r2 remaining: %v", err)
	}
	if r2Remaining != 1 {
		t.Fatalf("out-of-scope r2 snapshots = %d, want 1", r2Remaining)
	}

	// 7. Migration 00065 Down guard refuses when r2 row exists, succeeds once cleared, and re-ups cleanly.
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(db, ".", 64); err == nil || !strings.Contains(err.Error(), "db_slow_query_snapshots") {
		t.Fatalf("expected guard_v111_down refusal, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM db_slow_query_snapshots`); err != nil {
		t.Fatalf("clear snapshots: %v", err)
	}
	if err := goose.DownTo(db, ".", 64); err != nil {
		t.Fatalf("clean DownTo(64): %v", err)
	}
	if err := goose.UpTo(db, ".", 65); err != nil {
		t.Fatalf("re-up UpTo(65): %v", err)
	}
}

func TestV111SlowQueries_LiveMySQLTopTrendsAndIndexDraftE2E(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v111_sq_live_it")
	adminDB := setupTestDB(t)

	const (
		targetSchema    = "ch_v111_sq_target"
		roUser          = "ch_v111_sq_ro"
		roPass          = "diag-ro-secret-pass-v111"
		sentinelLiteral = "SENSITIVE_CUSTOMER_EMAIL_DO_NOT_LEAK_9911"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders_slow_demo (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_ref VARCHAR(128) NOT NULL,
			amount_cents INT NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders_slow_demo (customer_ref, amount_cents) VALUES ('%s', 4200), ('cust-2', 1500)
	`, targetSchema, sentinelLiteral))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	// Run workload queries on a connection pinned to targetSchema so MySQL
	// performance_schema.events_statements_summary_by_digest records SCHEMA_NAME=targetSchema,
	// keeping schema-filtered Top SQL deterministic even when a shared MySQL container has
	// hundreds of digests from earlier tests in the full integration suite.
	workloadCfg := *dsnCfg
	workloadCfg.DBName = targetSchema
	workloadDB, err := sql.Open("mysql", workloadCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open workload db: %v", err)
	}
	t.Cleanup(func() { _ = workloadDB.Close() })

	// Reset MySQL's fixed-size performance_schema digest table (default 10,000
	// slots) before running the workload: in a full integration suite running
	// dozens of unique per-test schemas against one shared MySQL container,
	// earlier tests exhaust performance_schema_digests_size and MySQL folds all
	// subsequent digests into the NULL overflow bucket.
	mustExec(t, adminDB, `TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)

	var cnt int
	if err := workloadDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders_slow_demo WHERE customer_ref = '%s'`, sentinelLiteral)).Scan(&cnt); err != nil {
		t.Fatalf("run workload query: %v", err)
	}

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split dsn addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)

	roCfg := *dsnCfg
	roCfg.User = roUser
	roCfg.Passwd = roPass
	roCfg.DBName = ""
	roCfg.MultiStatements = false
	roDSN := roCfg.FormatDSN()

	adminEmail := "v111-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	editorEmail := "v111-editor@example.com"
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")
	viewerEmail := "v111-viewer@example.com"
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	createdRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v111-live-mysql", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), createdRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// Create diagnostic_ro credential & bind target.
	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v111-live-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": roDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create ro cred = %d %s", credRec.Code, credRec.Body.String())
	}
	var roCred model.DBDiagCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &roCred)

	bindRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId":       createdRes.ID,
		"engine":           "mysql",
		"diagCredentialId": roCred.ID,
		"enabled":          true,
	})
	if bindRec.Code != http.StatusCreated {
		t.Fatalf("bind diag target = %d %s", bindRec.Code, bindRec.Body.String())
	}

	// 1. Live GET /databases/{id}/slow-queries/top -> persists baseline snapshot & never leaks raw literal.
	for range 5 {
		if err := workloadDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders_slow_demo WHERE customer_ref = '%s'`, sentinelLiteral)).Scan(&cnt); err != nil {
			t.Fatalf("warm workload query: %v", err)
		}
	}
	top1Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/slow-queries/top?sortBy=total_latency&limit=20", createdRes.ID), adminToken, nil)
	if top1Rec.Code != http.StatusOK {
		t.Fatalf("GET slow-queries/top #1 = %d %s", top1Rec.Code, top1Rec.Body.String())
	}
	if strings.Contains(top1Rec.Body.String(), sentinelLiteral) {
		t.Fatal("Top SQL response leaked raw SQL literal!")
	}
	var top1 model.DBSlowQueryTopResponse
	if err := json.Unmarshal(top1Rec.Body.Bytes(), &top1); err != nil {
		t.Fatalf("decode top1: %v", err)
	}
	if top1.CapabilityStatus != model.DBDiagCapAvailable || len(top1.Items) == 0 || !top1.SnapshotPersisted {
		t.Fatalf("unexpected top1 response: status=%q items=%d persisted=%v", top1.CapabilityStatus, len(top1.Items), top1.SnapshotPersisted)
	}
	findWorkloadItem := func(items []model.DBSlowQueryTopItem) *model.DBSlowQueryTopItem {
		for i := range items {
			if items[i].DigestText != nil && strings.Contains(strings.ToLower(*items[i].DigestText), "orders_slow_demo") {
				return &items[i]
			}
		}
		return nil
	}
	// Re-run workload query then poll again to verify non-negative deltas & trend series.
	for range 3 {
		if err := workloadDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders_slow_demo WHERE customer_ref = '%s'`, sentinelLiteral)).Scan(&cnt); err != nil {
			t.Fatalf("rerun workload query: %v", err)
		}
	}
	time.Sleep(15 * time.Millisecond)

	top2Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/slow-queries/top?sortBy=total_latency&limit=50", createdRes.ID), adminToken, nil)
	if top2Rec.Code != http.StatusOK {
		t.Fatalf("GET slow-queries/top #2 = %d %s", top2Rec.Code, top2Rec.Body.String())
	}
	var top2 model.DBSlowQueryTopResponse
	_ = json.Unmarshal(top2Rec.Body.Bytes(), &top2)
	if !top2.SnapshotPersisted {
		t.Fatalf("expected second default poll to persist snapshot")
	}
	// Query filtered by targetSchema so orders_slow_demo is positively verified even when
	// earlier tests in the shared MySQL container accumulated >50 global digests.
	schemaRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/slow-queries/top?sortBy=total_latency&limit=20&schema=%s", createdRes.ID, targetSchema), adminToken, nil)
	if schemaRec.Code != http.StatusOK {
		t.Fatalf("GET slow-queries/top schema-filtered = %d %s", schemaRec.Code, schemaRec.Body.String())
	}
	if strings.Contains(schemaRec.Body.String(), sentinelLiteral) {
		t.Fatal("schema-filtered Top SQL response leaked raw SQL literal!")
	}
	var schemaResp model.DBSlowQueryTopResponse
	_ = json.Unmarshal(schemaRec.Body.Bytes(), &schemaResp)
	wl := findWorkloadItem(schemaResp.Items)
	if wl == nil {
		t.Fatalf("expected orders_slow_demo normalized digest to appear in schema=%s Top SQL results (got %d items)", targetSchema, len(schemaResp.Items))
	}
	if wl.CountStar < 9 {
		t.Fatalf("expected orders_slow_demo count_star >= 9, got %d", wl.CountStar)
	}
	workloadDigest := wl.Digest

	// Confirm zero literal leakage in persisted db_slow_query_snapshots rows.
	var leakCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_slow_query_snapshots WHERE digest_text LIKE ?`, "%"+sentinelLiteral+"%").Scan(&leakCount); err != nil {
		t.Fatalf("check snapshot leakage: %v", err)
	}
	if leakCount != 0 {
		t.Fatalf("found %d persisted snapshot rows containing raw SQL literal!", leakCount)
	}

	// 2. GET /databases/{id}/slow-queries/trends returns >= 2 chronological buckets.
	trendsRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/slow-queries/trends?hours=24", createdRes.ID), adminToken, nil)
	if trendsRec.Code != http.StatusOK {
		t.Fatalf("GET slow-queries/trends = %d %s", trendsRec.Code, trendsRec.Body.String())
	}
	var trends model.DBSlowQueryTrendsResponse
	_ = json.Unmarshal(trendsRec.Body.Bytes(), &trends)
	if len(trends.Points) < 2 {
		t.Fatalf("expected >= 2 trend points after 2 probes, got %d", len(trends.Points))
	}

	// 3. POST /databases/{id}/slow-queries/draft-index-change: viewer 403, non-index DDL 400, valid ADD INDEX 201 draft!
	viewerDraftRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/slow-queries/draft-index-change", createdRes.ID), viewerToken, map[string]any{
		"databaseName": targetSchema,
		"sql":          "ALTER TABLE orders_slow_demo ADD INDEX idx_customer_ref (customer_ref)",
	})
	if viewerDraftRec.Code != http.StatusForbidden {
		t.Fatalf("viewer draft status = %d, want 403", viewerDraftRec.Code)
	}

	badDraftRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/slow-queries/draft-index-change", createdRes.ID), editorToken, map[string]any{
		"databaseName": targetSchema,
		"sql":          "DROP TABLE orders_slow_demo",
	})
	if badDraftRec.Code != http.StatusBadRequest {
		t.Fatalf("non-index DDL draft status = %d, want 400 (%s)", badDraftRec.Code, badDraftRec.Body.String())
	}

	okDraftRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/databases/%d/slow-queries/draft-index-change", createdRes.ID), editorToken, map[string]any{
		"databaseName": targetSchema,
		"digest":       workloadDigest,
		"sql":          "ALTER TABLE orders_slow_demo ADD INDEX idx_orders_slow_customer (customer_ref)",
		"rollbackPlan": "ALTER TABLE orders_slow_demo DROP INDEX idx_orders_slow_customer",
	})
	if okDraftRec.Code != http.StatusCreated {
		t.Fatalf("valid index draft status = %d, want 201 (%s)", okDraftRec.Code, okDraftRec.Body.String())
	}
	var draftResp model.DBSlowQueryDraftIndexResponse
	if err := json.Unmarshal(okDraftRec.Body.Bytes(), &draftResp); err != nil {
		t.Fatalf("decode draftResp: %v", err)
	}
	if draftResp.Change.ID == 0 ||
		draftResp.Change.Status != model.ChangeStatusDraft ||
		draftResp.Change.ChangeType != model.ChangeTypeDatabaseDDL ||
		draftResp.Change.ExecutionKind != model.ChangeExecutionKindManagedSQL ||
		draftResp.Precheck.ID == 0 ||
		draftResp.SuggestedExecutionMode != model.SQLExecModeMySQLInplace ||
		draftResp.ReviewPath != fmt.Sprintf("/changes/%d", draftResp.Change.ID) {
		t.Fatalf("unexpected draftResp: %+v", draftResp)
	}
}
