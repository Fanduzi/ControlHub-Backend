//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestV1210_Migration00073_GuardUpDownUpAndRepoDeltas(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1210_mig_it")
	adminID := insertAuthzTestUser(t, db, "v1210-mig-admin@example.com", "admin")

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
		Name: "v1210-wl-db-1", ResourceType: "database_instance", EnvironmentID: env1ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 1: %v", err)
	}
	r2, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v1210-wl-db-2", ResourceType: "database_instance", EnvironmentID: env2ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 2: %v", err)
	}

	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1210-mig-ro', 'mysql', 'diagnostic_ro', 'fedcba9876543210fedcba9876543210', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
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
			) VALUES (?, 1, 'mysql', '10.0.0.21', 3306, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
		`, resID, credID, adminID); err != nil {
			t.Fatalf("seed diag target %d: %v", resID, err)
		}
	}

	wlRepo := mysql.NewDBDiagnosticsRepository(db)
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	t1 := t0.Add(5 * time.Minute)
	t2 := t1.Add(5 * time.Minute)

	// 1. Baseline snapshot -> NULL deltas, CounterResetDetected=false.
	p1, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t0, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     100,
			CumUpdateRows:     500,
			CumDeleteRows:     10,
			CumSelectRows:     2000,
			CumStmtCount:      300,
			CumLatencyMs:      420.5,
			CumRowsExamined:   9000,
		},
	})
	if err != nil || !p1 {
		t.Fatalf("batch 1: persisted=%v err=%v", p1, err)
	}

	// 2. Second snapshot -> non-negative deltas.
	p2, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t1, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     160,
			CumUpdateRows:     1700,
			CumDeleteRows:     25,
			CumSelectRows:     3500,
			CumStmtCount:      900,
			CumLatencyMs:      1320.75,
			CumRowsExamined:   19000,
		},
	})
	if err != nil || !p2 {
		t.Fatalf("batch 2: persisted=%v err=%v", p2, err)
	}

	// 3. Third snapshot simulates server restart / counter reset -> NULL deltas & CounterResetDetected=true.
	p3, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t2, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     10,
			CumUpdateRows:     20,
			CumDeleteRows:     0,
			CumSelectRows:     50,
			CumStmtCount:      12,
			CumLatencyMs:      18.0,
			CumRowsExamined:   200,
		},
	})
	if err != nil || !p3 {
		t.Fatalf("batch 3: persisted=%v err=%v", p3, err)
	}

	// 4. Out-of-order and equal timestamps are rejected cleanly.
	pOld, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t1, []model.DBTableWorkloadSample{
		{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 9999},
	})
	if err != nil || pOld {
		t.Fatalf("out-of-order batch must be skipped, persisted=%v err=%v", pOld, err)
	}

	rows, err := wlRepo.ListTableWorkloadSnapshots(context.Background(), r1.ID, 1, t0.Add(-time.Minute), t2.Add(time.Minute), "")
	if err != nil {
		t.Fatalf("ListTableWorkloadSnapshots: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 snapshots, got %d", len(rows))
	}
	if rows[0].DeltaUpdateRows != nil || rows[0].CounterResetDetected {
		t.Fatalf("baseline row should have nil delta & reset=false, got %+v", rows[0])
	}
	if rows[1].DeltaUpdateRows == nil || *rows[1].DeltaUpdateRows != 1200 || rows[1].DeltaInsertRows == nil || *rows[1].DeltaInsertRows != 60 || rows[1].IntervalSec == nil || *rows[1].IntervalSec != 300 {
		t.Fatalf("unexpected delta row: %+v", rows[1])
	}
	if !rows[2].CounterResetDetected || rows[2].DeltaUpdateRows != nil {
		t.Fatalf("expected counter reset on row 3, got %+v", rows[2])
	}

	// 5. Scoped pruning deletes only in-scope old rows (r1 in env1, leaving r2 in env2 intact).
	oldTime := time.Now().UTC().Add(-40 * 24 * time.Hour).Truncate(time.Microsecond)
	if _, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r2.ID, 1, model.DBDiagEngineMySQL, oldTime, []model.DBTableWorkloadSample{
		{DatabaseName: "billing", TableName: "invoices", AttributionSource: model.DBWorkloadSourceTableIO, CumInsertRows: 50},
	}); err != nil {
		t.Fatalf("seed old r2 workload: %v", err)
	}
	if _, err := db.Exec(`UPDATE db_table_workload_snapshots SET captured_at = ? WHERE resource_id = ?`, oldTime, r1.ID); err != nil {
		t.Fatalf("age r1 workload rows: %v", err)
	}
	scopedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{
		{EnvironmentID: &env1ID},
	}))
	pruned, err := wlRepo.PruneOldTableWorkloadSnapshots(scopedCtx, time.Now().UTC().Add(-30*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("scoped PruneOldTableWorkloadSnapshots: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("pruned = %d, want 3 (only r1)", pruned)
	}

	// 6. Seed an incident + forensics snapshot and verify cooldown lookup + guard_v121_down refusal & clean Up/Down/Up.
	now := time.Now().UTC().Truncate(time.Microsecond)
	incExec, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, summary, severity, status, source, resource_id, scope_environment_id, triggered_at, created_at, updated_at)
		VALUES ('INC-V1210-001', 'Migration 00073 guard test', '', 'p2', 'triggered', 'manual', ?, ?, ?, ?, ?)
	`, r2.ID, env2ID, now, now, now)
	if err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	incIDInt, _ := incExec.LastInsertId()
	incID := uint64(incIDInt)

	forensicsRepo := mysql.NewIncidentForensicsRepository(db)
	gen1 := uint64(1)
	bucketKey := fmt.Sprintf("res:%d:gen:%d", r2.ID, gen1)
	code := model.ForensicsRCATableWriteStorm
	savedSnap, err := forensicsRepo.PersistForensicsSnapshotAndTimeline(context.Background(), service.ForensicsSnapshotWrite{
		IncidentID:           incID,
		ResourceID:           &r2.ID,
		TargetGeneration:     &gen1,
		Engine:               model.DBDiagEngineMySQL,
		TriggerSource:        model.ForensicsTriggerManual,
		CaptureStatus:        model.ForensicsStatusSucceeded,
		CapturedAt:           now,
		CaptureDurationMs:    210,
		CooldownBucketKey:    bucketKey,
		SummaryHeadline:      "Write storm detected on billing.invoices",
		PrimaryRootCauseCode: &code,
		PrimaryConfidence:    82,
		RCAConclusions: []model.ForensicsRCAConclusion{{
			Code:       code,
			Severity:   model.ForensicsRCASeverityWarning,
			Confidence: 82,
			Title:      "Table write storm",
			Summary:    "billing.invoices write spike",
			Evidence:   []model.ForensicsRCAEvidence{{Label: "table", Value: "billing.invoices"}},
		}},
		Snapshot: model.ForensicsSnapshotPayload{
			OverviewStatus: "warning",
		},
	})
	if err != nil || savedSnap.ID == 0 {
		t.Fatalf("PersistForensicsSnapshotAndTimeline: id=%d err=%v", savedSnap.ID, err)
	}
	reused, err := forensicsRepo.FindRecentReusableSnapshot(context.Background(), r2.ID, now.Add(-90*time.Second))
	if err != nil || reused == nil || reused.ID != savedSnap.ID {
		t.Fatalf("FindRecentReusableSnapshot: reused=%+v err=%v", reused, err)
	}

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err == nil || !strings.Contains(err.Error(), "incident_forensics_snapshots") {
		t.Fatalf("expected guard_v121_down refusal on incident_forensics_snapshots, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM incident_forensics_snapshots`); err != nil {
		t.Fatalf("delete forensics snapshots: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err == nil || !strings.Contains(err.Error(), "db_table_workload_snapshots") {
		t.Fatalf("expected guard_v121_down refusal on db_table_workload_snapshots, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM db_table_workload_snapshots`); err != nil {
		t.Fatalf("delete workload snapshots: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err != nil {
		t.Fatalf("clean DownTo(72): %v", err)
	}
	if err := goose.UpTo(db, ".", 73); err != nil {
		t.Fatalf("clean re-up UpTo(73): %v", err)
	}
}

func TestV1210_LiveMySQLAndPGWorkloadAndForensicsE2E(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1210_live_it")
	adminDB := setupTestDB(t)

	// 1. Provision real MySQL 8.0 target schema with UPDATE ... JOIN workload and least-privilege ro user.
	const (
		targetSchema    = "ch_v1210_wl_target"
		roUser          = "ch_v1210_diag_ro"
		roPass          = "diag-ro-secret-v1210"
		sentinelLiteral = "SUPER_SECRET_PII_CUSTOMER_99123@example.com"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.customers (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			email VARCHAR(191) NOT NULL,
			tier VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_id BIGINT UNSIGNED NOT NULL,
			status VARCHAR(32) NOT NULL,
			amount_cents BIGINT NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.customers (id, email, tier) VALUES (1, '%s', 'enterprise'), (2, 'bob@example.com', 'pro')
	`, targetSchema, sentinelLiteral))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (customer_id, status, amount_cents) VALUES (1, 'pending', 1000), (1, 'pending', 2000), (2, 'pending', 3000)
	`, targetSchema))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse mysql test dsn: %v", err)
	}
	workloadCfg := *dsnCfg
	workloadCfg.DBName = targetSchema
	workloadDB, err := sql.Open("mysql", workloadCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open workload db: %v", err)
	}
	t.Cleanup(func() { _ = workloadDB.Close() })

	mustExec(t, adminDB, `TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)
	for i := range 6 {
		if _, err := workloadDB.Exec(fmt.Sprintf(
			`UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = 'paid', o.amount_cents = o.amount_cents + %d WHERE c.email = '%s'`,
			i+1, sentinelLiteral,
		)); err != nil {
			t.Fatalf("run mysql UPDATE JOIN workload: %v", err)
		}
	}

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split mysql addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)
	roCfg := *dsnCfg
	roCfg.User = roUser
	roCfg.Passwd = roPass
	roCfg.DBName = ""
	roCfg.MultiStatements = false
	mysqlRODSN := roCfg.FormatDSN()

	// 2. Spin up real disposable PostgreSQL 16 Testcontainer (with pg_stat_statements) for live PG table workload + forensics.
	pgStartCtx, pgStartCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer pgStartCancel()
	pgContainer, err := pgc.Run(pgStartCtx, "postgres:16-alpine",
		pgc.WithDatabase("workloadpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_v1210_secret"),
		testcontainers.WithCmd("postgres", "-c", "shared_preload_libraries=pg_stat_statements"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer stopCancel()
		_ = pgContainer.Terminate(stopCtx)
	})
	pgHost, err := pgContainer.Host(pgStartCtx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	pgMappedPort, err := pgContainer.MappedPort(pgStartCtx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMappedPort.Port())
	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_v1210_secret@%s:%d/workloadpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}

	for _, stmt := range []string{
		`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`,
		`CREATE ROLE ch_diag_ro LOGIN PASSWORD 'ch_diag_ro_v1210' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_monitor TO ch_diag_ro`,
		`CREATE TABLE public.pg_customers (id BIGSERIAL PRIMARY KEY, tier TEXT NOT NULL)`,
		`CREATE TABLE public.pg_orders (id BIGSERIAL PRIMARY KEY, customer_id BIGINT NOT NULL, status TEXT NOT NULL, amount INT NOT NULL)`,
		`INSERT INTO public.pg_customers (tier) VALUES ('enterprise'), ('pro')`,
		`INSERT INTO public.pg_orders (customer_id, status, amount) SELECT 1 + (g % 2), 'pending', g FROM generate_series(1, 200) AS g`,
		`UPDATE public.pg_orders o SET status = 'paid' FROM public.pg_customers c WHERE o.customer_id = c.id AND c.tier = 'enterprise'`,
		`DELETE FROM public.pg_orders WHERE id > 180`,
		`ANALYZE public.pg_orders`,
		`SELECT pg_stat_force_next_flush()`,
	} {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}
	_ = pgAdminConn.Close(ctx)
	pgRODSN := fmt.Sprintf("postgres://ch_diag_ro:ch_diag_ro_v1210@%s:%d/workloadpg?sslmode=disable", pgHost, pgPort)

	// 3. Boot ControlHub API router via serverboot.Build (real workers + real MySQL metadata DB).
	adminEmail := "v1210-live-admin@example.com"
	editorEmail := "v1210-live-scoped-editor@example.com"
	viewerEmail := "v1210-live-viewer@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	scopedEditorID := insertAuthzTestUser(t, db, editorEmail, "editor")
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}
	// Put scoped editor in a team scoped ONLY to stagingEnvID so wholeInstanceRedacted triggers.
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedEditorID); err != nil {
		t.Fatalf("set scoped editor: %v", err)
	}
	teamExec, err := db.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v1210-scoped', 'V1210 Scoped', '', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("create team: %v", err)
	}
	teamID, _ := teamExec.LastInsertId()
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', UTC_TIMESTAMP(6))`, teamID, scopedEditorID); err != nil {
		t.Fatalf("add team member: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, stagingEnvID); err != nil {
		t.Fatalf("add team scope: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1210-live-mysql", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create mysql resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1210-live-pg16", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	scopedEditorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// Mint personal ops:read machine token for admin.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", adminToken, map[string]any{
		"name": "v1210-personal-ops", "scopes": []string{"ops:read"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create personal ops:read token = %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpIssue model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpIssue); err != nil || mpIssue.Secret == "" {
		t.Fatalf("decode personal token: %v", err)
	}
	personalOpsToken := mpIssue.Secret

	// Register MySQL + PG diagnostic_ro credentials and targets.
	bindTarget := func(name, engine, dsn string, resID uint64) {
		t.Helper()
		credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
			"name": name, "engine": engine, "credentialKind": "diagnostic_ro", "dsn": dsn,
		})
		if credRec.Code != http.StatusCreated {
			t.Fatalf("create %s diag cred = %d %s", engine, credRec.Code, credRec.Body.String())
		}
		var cred model.DBDiagCredential
		_ = json.Unmarshal(credRec.Body.Bytes(), &cred)
		bindRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
			"resourceId": resID, "engine": engine, "diagCredentialId": cred.ID, "enabled": true,
		})
		if bindRec.Code != http.StatusCreated {
			t.Fatalf("bind %s diag target = %d %s", engine, bindRec.Code, bindRec.Body.String())
		}
	}
	bindTarget("v1210-mysql-ro", "mysql", mysqlRODSN, mysqlRes.ID)
	bindTarget("v1210-pg-ro", "postgresql", pgRODSN, pgRes.ID)

	// 4. Live MySQL Table Workload collection via refresh=true (baseline), then verify AST write-target attribution,
	// zero literal leakage, table filter, personal ops:read persisted-only read, and scoped redaction.
	wl1Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true&limit=50", mysqlRes.ID), adminToken, nil)
	if wl1Rec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload #1 = %d %s", wl1Rec.Code, wl1Rec.Body.String())
	}
	if strings.Contains(wl1Rec.Body.String(), sentinelLiteral) {
		t.Fatal("GET /databases/{id}/workload leaked raw SQL literal!")
	}
	var wl1 model.DBWorkloadAttributionResponse
	if err := json.Unmarshal(wl1Rec.Body.Bytes(), &wl1); err != nil {
		t.Fatalf("decode mysql workload #1: %v", err)
	}
	if wl1.CapabilityStatus != model.DBWorkloadCapAvailable || wl1.SampleCount < 1 {
		t.Fatalf("unexpected mysql workload #1: cap=%q samples=%d", wl1.CapabilityStatus, wl1.SampleCount)
	}
	// Verify AST write-target attribution on orders and zero write-digest leakage onto joined table customers.
	// Query with table filter to isolate targetSchema cleanly from shared-container metadata tables.
	ordersRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&table=%s.orders", mysqlRes.ID, targetSchema), adminToken, nil)
	if ordersRec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload table=orders = %d %s", ordersRec.Code, ordersRec.Body.String())
	}
	var ordersResp model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(ordersRec.Body.Bytes(), &ordersResp)
	var foundOrders, foundCustomers bool
	for _, tbl := range ordersResp.Tables {
		if tbl.DatabaseName == targetSchema && tbl.TableName == "orders" {
			foundOrders = true
			if len(tbl.TopDigests) == 0 {
				t.Fatalf("expected AST-attributed write digest on %s.orders, got 0", targetSchema)
			}
			var sawConfirmedJoin bool
			for _, d := range tbl.TopDigests {
				if d.WriteTargetConfirmed && d.OpType == model.DBWorkloadOpUpdate {
					for _, ro := range d.ReadOnlyJoinedTables {
						if ro == targetSchema+".customers" {
							sawConfirmedJoin = true
						}
					}
				}
			}
			if !sawConfirmedJoin {
				t.Fatalf("expected UPDATE digest on orders with readOnlyJoinedTables=[%s.customers], got %+v", targetSchema, tbl.TopDigests)
			}
		}
	}
	custRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&table=%s.customers", mysqlRes.ID, targetSchema), adminToken, nil)
	if custRec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload table=customers = %d %s", custRec.Code, custRec.Body.String())
	}
	var custResp model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(custRec.Body.Bytes(), &custResp)
	for _, tbl := range custResp.Tables {
		if tbl.DatabaseName == targetSchema && tbl.TableName == "customers" {
			foundCustomers = true
			for _, d := range tbl.TopDigests {
				if d.OpType == model.DBWorkloadOpUpdate {
					t.Fatalf("read-only joined table customers must not receive UPDATE digest: %+v", d)
				}
			}
		}
	}
	if !foundOrders || !foundCustomers {
		t.Fatalf("expected both %s.orders and %s.customers in live MySQL workload response (foundOrders=%v foundCustomers=%v)", targetSchema, targetSchema, foundOrders, foundCustomers)
	}
	// Verify zero literal leakage in persisted db_table_workload_snapshots.
	var wlLeak int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_table_workload_snapshots WHERE CAST(top_digests_json AS CHAR) LIKE ?`, "%"+sentinelLiteral+"%").Scan(&wlLeak); err != nil {
		t.Fatalf("check workload literal leak: %v", err)
	}
	if wlLeak != 0 {
		t.Fatalf("found %d persisted workload rows containing raw literal!", wlLeak)
	}

	// Personal ops:read token reads persisted workload (ignores refresh=true cleanly).
	pReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true", mysqlRes.ID), nil)
	pReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	pRec := httptest.NewRecorder()
	router.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("personal ops:read workload status = %d %s", pRec.Code, pRec.Body.String())
	}

	// Scoped editor sees wholeInstanceRedacted=true with empty topDigests.
	scWlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h", mysqlRes.ID), scopedEditorToken, nil)
	if scWlRec.Code != http.StatusOK {
		t.Fatalf("scoped editor workload = %d %s", scWlRec.Code, scWlRec.Body.String())
	}
	var scWl model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(scWlRec.Body.Bytes(), &scWl)
	if !scWl.WholeInstanceRedacted {
		t.Fatalf("expected wholeInstanceRedacted=true for scoped editor")
	}
	for _, tbl := range scWl.Tables {
		if len(tbl.TopDigests) != 0 {
			t.Fatalf("scoped editor must not see topDigests on %s: %+v", tbl.TableKey, tbl.TopDigests)
		}
	}

	// 5. Live PostgreSQL Table Workload collection via refresh=true.
	pgWlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true", pgRes.ID), adminToken, nil)
	if pgWlRec.Code != http.StatusOK {
		t.Fatalf("GET pg workload = %d %s", pgWlRec.Code, pgWlRec.Body.String())
	}
	var pgWl model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(pgWlRec.Body.Bytes(), &pgWl)
	if pgWl.Engine != model.DBDiagEnginePostgreSQL || pgWl.SampleCount < 1 {
		t.Fatalf("unexpected pg workload response: engine=%q cap=%q samples=%d", pgWl.Engine, pgWl.CapabilityStatus, pgWl.SampleCount)
	}
	var sawPGOrders bool
	for _, tbl := range pgWl.Tables {
		if tbl.DatabaseName == "public" && tbl.TableName == "pg_orders" {
			sawPGOrders = true
		}
	}
	if !sawPGOrders {
		t.Fatalf("expected public.pg_orders in live PG workload tables, got %+v", pgWl.Tables)
	}

	// 6. Alert Auto-Forensics E2E: create AlertIntegration -> ingest alert correlated to mysqlRes -> wait for async capture -> inspect GET + cooldown POST capture.
	aiRec := doWave2JSON(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, map[string]any{
		"name":                 "v1210-auto-forensics-hook",
		"provider":             "alertmanager",
		"hmacEnabled":          true,
		"isActive":             true,
		"defaultEnvironmentId": stagingEnvID,
	})
	if aiRec.Code != http.StatusCreated {
		t.Fatalf("create alert integration = %d %s", aiRec.Code, aiRec.Body.String())
	}
	var aiCreated model.AlertIntegrationWithSecret
	_ = json.Unmarshal(aiRec.Body.Bytes(), &aiCreated)

	alertPayload, _ := json.Marshal(map[string]any{
		"alerts": []map[string]any{{
			"status":      "firing",
			"fingerprint": "v1210-mysql-write-storm-fp-1",
			"labels": map[string]string{
				"alertname": "MySQLWriteStorm",
				"severity":  "critical",
				"resource":  mysqlRes.Name,
			},
			"annotations": map[string]string{
				"summary": "Write surge detected on v1210-live-mysql",
			},
		}},
	})
	ts, sig := signAlertBody(aiCreated.Secret, time.Now().Unix(), alertPayload)
	ingRec := doAlertWebhookPost(t, router, aiCreated.Integration.IntakePath, aiCreated.Secret, ts, sig, "", "10.0.0.9:4321", alertPayload)
	if ingRec.Code != http.StatusOK {
		t.Fatalf("alert ingest = %d %s", ingRec.Code, ingRec.Body.String())
	}

	// Resolve created incident ID and wait up to 8s for async post-TX auto-forensics snapshot to land.
	var mysqlIncID uint64
	if err := db.QueryRow(`SELECT id FROM incidents WHERE resource_id = ? ORDER BY id DESC LIMIT 1`, mysqlRes.ID).Scan(&mysqlIncID); err != nil {
		t.Fatalf("find auto-created incident for mysqlRes: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	var autoSnapCount int
	for time.Now().Before(deadline) {
		_ = db.QueryRow(`SELECT COUNT(*) FROM incident_forensics_snapshots WHERE incident_id = ?`, mysqlIncID).Scan(&autoSnapCount)
		if autoSnapCount > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if autoSnapCount == 0 {
		t.Fatalf("timed out waiting for async post-TX auto-forensics snapshot on incident %d", mysqlIncID)
	}

	// Confirm forensics_captured timeline event was appended.
	var tlCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE incident_id = ? AND event_type = 'forensics_captured'`, mysqlIncID).Scan(&tlCount); err != nil {
		t.Fatalf("query forensics_captured timeline: %v", err)
	}
	if tlCount == 0 {
		t.Fatalf("expected forensics_captured timeline event on incident %d", mysqlIncID)
	}

	// Admin GET /incidents/{id}/forensics -> full snapshot, canManualCapture=true, wholeInstanceRedacted=false.
	fAdminRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), adminToken, nil)
	if fAdminRec.Code != http.StatusOK {
		t.Fatalf("admin GET forensics = %d %s", fAdminRec.Code, fAdminRec.Body.String())
	}
	var fAdmin model.IncidentForensicsResponse
	_ = json.Unmarshal(fAdminRec.Body.Bytes(), &fAdmin)
	if fAdmin.Latest == nil || fAdmin.Latest.TriggerSource != model.ForensicsTriggerAlertCreated || fAdmin.WholeInstanceRedacted || !fAdmin.CanManualCapture {
		t.Fatalf("unexpected admin forensics response: %+v", fAdmin)
	}

	// Personal ops:read token GET /incidents/{id}/forensics -> 200 OK with canManualCapture=false.
	fpReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), nil)
	fpReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	fpRec := httptest.NewRecorder()
	router.ServeHTTP(fpRec, fpReq)
	if fpRec.Code != http.StatusOK {
		t.Fatalf("personal ops:read forensics = %d %s", fpRec.Code, fpRec.Body.String())
	}
	var fPersonal model.IncidentForensicsResponse
	_ = json.Unmarshal(fpRec.Body.Bytes(), &fPersonal)
	if fPersonal.CanManualCapture || fPersonal.Latest == nil {
		t.Fatalf("unexpected personal ops:read forensics response: %+v", fPersonal)
	}

	// Scoped editor GET /incidents/{id}/forensics -> wholeInstanceRedacted=true with redacted session/blocker arrays.
	fScopedRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), scopedEditorToken, nil)
	if fScopedRec.Code != http.StatusOK {
		t.Fatalf("scoped editor GET forensics = %d %s", fScopedRec.Code, fScopedRec.Body.String())
	}
	var fScoped model.IncidentForensicsResponse
	_ = json.Unmarshal(fScopedRec.Body.Bytes(), &fScoped)
	if !fScoped.WholeInstanceRedacted || fScoped.Latest == nil || len(fScoped.Latest.Snapshot.SessionStates) != 0 || len(fScoped.Latest.Snapshot.RootBlockers) != 0 {
		t.Fatalf("scoped editor must receive wholeInstanceRedacted=true with redacted session/blocker details, got %+v", fScoped)
	}

	// POST /incidents/{id}/forensics/capture auth boundaries + 90s cooldown reuse (200).
	viewerCapRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), viewerToken, map[string]any{})
	if viewerCapRec.Code != http.StatusForbidden {
		t.Fatalf("viewer manual capture = %d, want 403", viewerCapRec.Code)
	}
	mpCapReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), strings.NewReader("{}"))
	mpCapReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	mpCapReq.Header.Set("Content-Type", "application/json")
	mpCapRec := httptest.NewRecorder()
	router.ServeHTTP(mpCapRec, mpCapReq)
	if mpCapRec.Code != http.StatusForbidden || !strings.Contains(mpCapRec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("machine token manual capture = %d %s, want 403 machine_scope_denied", mpCapRec.Code, mpCapRec.Body.String())
	}
	cooldownCapRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), adminToken, map[string]any{})
	if cooldownCapRec.Code != http.StatusOK {
		t.Fatalf("manual capture during 90s cooldown = %d %s, want 200", cooldownCapRec.Code, cooldownCapRec.Body.String())
	}
	var cooldownCap model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(cooldownCapRec.Body.Bytes(), &cooldownCap)
	if !cooldownCap.ReusedExisting || cooldownCap.CooldownRemainingSec <= 0 {
		t.Fatalf("expected reusedExisting=true & cooldownRemainingSec>0, got %+v", cooldownCap)
	}

	// 7. Manual forensics capture on a fresh PostgreSQL incident: first capture 201 Created, immediate repeat 200 OK (cooldown reused).
	pgIncRec := doWave2JSON(t, router, http.MethodPost, "/incidents", adminToken, map[string]any{
		"title":         "PG16 manual forensics verification",
		"summary":       "Verify live PG forensics capture & cooldown",
		"severity":      "p2",
		"resourceId":    pgRes.ID,
		"environmentId": stagingEnvID,
	})
	if pgIncRec.Code != http.StatusCreated {
		t.Fatalf("create pg incident = %d %s", pgIncRec.Code, pgIncRec.Body.String())
	}
	var pgInc struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(pgIncRec.Body.Bytes(), &pgInc)

	pgCap1Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", pgInc.ID), adminToken, map[string]any{})
	if pgCap1Rec.Code != http.StatusCreated {
		t.Fatalf("pg manual capture #1 = %d %s, want 201", pgCap1Rec.Code, pgCap1Rec.Body.String())
	}
	var pgCap1 model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(pgCap1Rec.Body.Bytes(), &pgCap1)
	if pgCap1.ReusedExisting || pgCap1.Snapshot.Engine != model.DBDiagEnginePostgreSQL ||
		(pgCap1.Snapshot.CaptureStatus != model.ForensicsStatusSucceeded && pgCap1.Snapshot.CaptureStatus != model.ForensicsStatusPartial) {
		t.Fatalf("unexpected pg manual capture #1: %+v", pgCap1)
	}

	pgCap2Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", pgInc.ID), adminToken, map[string]any{})
	if pgCap2Rec.Code != http.StatusOK {
		t.Fatalf("pg manual capture #2 (cooldown) = %d %s, want 200", pgCap2Rec.Code, pgCap2Rec.Body.String())
	}
	var pgCap2 model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(pgCap2Rec.Body.Bytes(), &pgCap2)
	if !pgCap2.ReusedExisting {
		t.Fatalf("expected pg manual capture #2 reusedExisting=true, got %+v", pgCap2)
	}
}
