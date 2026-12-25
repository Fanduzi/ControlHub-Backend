//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestV1220_Migration00074_GuardUpDownUpAndScoringPolicyCRUD(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1220_mig_it")
	adminID := insertAuthzTestUser(t, db, "v1220-mig-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v1220-mig-editor@example.com", "editor")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	res, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1220-mig-db", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}

	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	diagSvc := service.NewDBDiagnosticsService(diagRepo, nil, nil, config.DBDiagnosticsConfig{}, nil).
		WithHealthProfileRepo(diagRepo)

	admin := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	editor := service.AuthenticatedUser{ID: editorID, Role: "editor", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	// 1. Non-admin forbidden on scoring policy CRUD.
	if _, err := diagSvc.ListHealthScoringPolicies(ctx, editor); err == nil {
		t.Fatal("expected non-admin ListHealthScoringPolicies to fail")
	}

	// 2. Admin create -> version 1, stale expectedVersion -> conflict, valid expectedVersion -> version 2.
	w1 := model.DBHealthScoringWeights{SchemaDesign: 25, IndexHygiene: 25, StorageBloat: 20, CapacityRunway: 15, RuntimeStability: 15}
	t1 := model.DefaultDBHealthScoringThresholds()
	created, err := diagSvc.UpsertHealthScoringPolicy(ctx, admin, model.DBHealthPolicyScopeEngineMySQL, model.DBHealthScoringPolicyUpsertRequest{
		Weights: w1, Thresholds: t1,
	})
	if err != nil || created.Version != 1 {
		t.Fatalf("create policy: got %+v err=%v", created, err)
	}

	staleVer := uint64(99)
	if _, err := diagSvc.UpsertHealthScoringPolicy(ctx, admin, model.DBHealthPolicyScopeEngineMySQL, model.DBHealthScoringPolicyUpsertRequest{
		Weights: w1, Thresholds: t1, ExpectedVersion: &staleVer,
	}); err == nil {
		t.Fatal("expected stale expectedVersion conflict")
	}

	ver1 := uint64(1)
	w2 := model.DBHealthScoringWeights{SchemaDesign: 30, IndexHygiene: 20, StorageBloat: 20, CapacityRunway: 15, RuntimeStability: 15}
	updated, err := diagSvc.UpsertHealthScoringPolicy(ctx, admin, model.DBHealthPolicyScopeEngineMySQL, model.DBHealthScoringPolicyUpsertRequest{
		Weights: w2, Thresholds: t1, ExpectedVersion: &ver1,
	})
	if err != nil || updated.Version != 2 || updated.Weights.SchemaDesign != 30 {
		t.Fatalf("update policy: got %+v err=%v", updated, err)
	}

	// Verify audit event recorded.
	var auditCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = ?`, model.AuditEventDBHealthPolicyUpdated).Scan(&auditCnt); err != nil || auditCnt < 2 {
		t.Fatalf("expected >= 2 updated audit events, got %d (err=%v)", auditCnt, err)
	}

	// Deleting uncustomized default returns validation error.
	if err := diagSvc.DeleteHealthScoringPolicy(ctx, admin, model.DBHealthPolicyScopeDefault); err == nil {
		t.Fatal("expected deleting uncustomized default policy to fail")
	}

	// 3. Guarded Down 74 -> 73 MUST fail while db_health_scoring_policies has rows.
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	if err := goose.DownTo(db, ".", 73); err == nil || !strings.Contains(err.Error(), "db_health_scoring_policies") {
		t.Fatalf("expected guard_v122_down refusal on db_health_scoring_policies, got %v", err)
	}

	// Delete policy -> guarded Down still refuses if any of the other 3 tables has a row.
	if err := diagSvc.DeleteHealthScoringPolicy(ctx, admin, model.DBHealthPolicyScopeEngineMySQL); err != nil {
		t.Fatalf("delete custom policy: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO db_table_schema_snapshots (
			resource_id, target_generation, engine, database_name, table_name,
			version_number, canonical_ddl_sha256, canonical_ddl, captured_at
		) VALUES (?, 1, 'mysql', 'shop', 'orders', 1, ?, 'CREATE TABLE orders (id INT)', UTC_TIMESTAMP(6))
	`, res.ID, strings.Repeat("a", 64)); err != nil {
		t.Fatalf("insert schema snapshot: %v", err)
	}
	if err := goose.DownTo(db, ".", 73); err == nil || !strings.Contains(err.Error(), "db_table_schema_snapshots") {
		t.Fatalf("expected guard_v122_down refusal on db_table_schema_snapshots, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM db_table_schema_snapshots`); err != nil {
		t.Fatalf("cleanup schema snapshots: %v", err)
	}

	// Clean Down 74 -> 73 -> Up 74 succeeds.
	if err := goose.DownTo(db, ".", 73); err != nil {
		t.Fatalf("clean down 74 -> 73: %v", err)
	}
	for _, tbl := range []string{"db_health_scoring_policies", "db_health_profile_snapshots", "db_table_size_snapshots", "db_table_schema_snapshots"} {
		if tableExists(t, db, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(73)", tbl)
		}
	}
	if err := goose.UpTo(db, ".", 74); err != nil {
		t.Fatalf("re-up 73 -> 74: %v", err)
	}
	for _, tbl := range []string{"db_health_scoring_policies", "db_health_profile_snapshots", "db_table_size_snapshots", "db_table_schema_snapshots"} {
		if !tableExists(t, db, tbl) {
			t.Fatalf("table %s must exist after re-up to 74", tbl)
		}
	}
}

func TestV1220_LiveMySQL8AndPG16_HealthProfile_DDLNoiseFilter_LifecycleAndDigest(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1220_live_it")

	// 1. Prepare real MySQL 8.0 target schema with missing-PK table, redundant index, and protected UNIQUE index.
	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	adminCfg := *dsnCfg
	adminCfg.DBName = ""
	adminCfg.MultiStatements = true
	adminDB, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open admin mysql: %v", err)
	}
	defer adminDB.Close()

	const targetSchema = "v1220_shop"
	mustExec(t, adminDB, "DROP DATABASE IF EXISTS "+targetSchema)
	mustExec(t, adminDB, "CREATE DATABASE "+targetSchema+" CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci")
	t.Cleanup(func() { _, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id INT UNSIGNED NOT NULL AUTO_INCREMENT,
			customer_id BIGINT UNSIGNED NOT NULL,
			order_no VARCHAR(64) NOT NULL,
			status VARCHAR(32) NOT NULL DEFAULT 'pending',
			created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
			PRIMARY KEY (id),
			UNIQUE KEY uq_order_no (order_no),
			KEY idx_order_no_status (order_no, status),
			KEY idx_cust (customer_id),
			KEY idx_cust_created (customer_id, created_at)
		) ENGINE=InnoDB;
		CREATE TABLE %s.audit_scratch (
			payload_tag VARCHAR(64) NOT NULL,
			created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
		) ENGINE=InnoDB;
		INSERT INTO %s.orders (customer_id, order_no, status) VALUES (1, 'ORD-1', 'paid'), (2, 'ORD-2', 'pending');
		INSERT INTO %s.audit_scratch (payload_tag) VALUES ('seed-1');
	`, targetSchema, targetSchema, targetSchema, targetSchema))

	roUser := "ch_diag_v1220"
	roPass := "ch_diag_v1220_secret"
	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, SHOW VIEW ON %s.* TO '%s'@'%%'`, targetSchema, roUser))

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

	// 2. Boot real PostgreSQL 16 Testcontainer.
	pgStartCtx, pgStartCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer pgStartCancel()
	pgContainer, err := pgc.Run(pgStartCtx, "postgres:16-alpine",
		pgc.WithDatabase("healthpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_v1220_secret"),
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
	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_v1220_secret@%s:%d/healthpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgAdminConn.Close(context.Background()) }()

	for _, stmt := range []string{
		`CREATE ROLE ch_diag_ro LOGIN PASSWORD 'ch_diag_ro_v1220' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_monitor TO ch_diag_ro`,
		`CREATE TABLE public.orders (id BIGSERIAL PRIMARY KEY, customer_id BIGINT NOT NULL, status TEXT NOT NULL, priority INT NOT NULL DEFAULT 1, calc_total BIGINT GENERATED ALWAYS AS (customer_id * 10) STORED, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`CREATE INDEX idx_pg_cust ON public.orders (customer_id)`,
		`CREATE INDEX idx_pg_cust_created ON public.orders (customer_id, created_at)`,
		`CREATE TABLE public.quoted_case_items (id BIGSERIAL PRIMARY KEY, "code" TEXT NOT NULL, "Code" TEXT NOT NULL)`,
		`CREATE UNIQUE INDEX a_lower ON public.quoted_case_items ("code")`,
		`CREATE UNIQUE INDEX z_upper ON public.quoted_case_items ("Code")`,
		`CREATE TABLE public.no_pk_log (msg TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`INSERT INTO public.orders (customer_id, status) SELECT g, 'paid' FROM generate_series(1, 50) g`,
		`INSERT INTO public.quoted_case_items ("code", "Code") VALUES ('a', 'A')`,
		`INSERT INTO public.no_pk_log (msg) VALUES ('log-1')`,
		`ANALYZE public.orders`,
		`ANALYZE public.quoted_case_items`,
		`ANALYZE public.no_pk_log`,
	} {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}
	pgRODSN := fmt.Sprintf("postgres://ch_diag_ro:ch_diag_ro_v1220@%s:%d/healthpg?sslmode=disable", pgHost, pgPort)

	// 3. Boot ControlHub API router via serverboot.Build.
	adminEmail := "v1220-live-admin@example.com"
	editorEmail := "v1220-live-scoped-editor@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	scopedEditorID := insertAuthzTestUser(t, db, editorEmail, "editor")

	var stagingEnvID, otherEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE id <> ? ORDER BY id ASC LIMIT 1`, stagingEnvID).Scan(&otherEnvID); err != nil {
		t.Fatalf("find other env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedEditorID); err != nil {
		t.Fatalf("set scoped editor: %v", err)
	}
	teamExec, err := db.Exec(`INSERT INTO teams (slug, name, description, owner_id, created_at, updated_at) VALUES ('v1220-core', 'Core Commerce', '', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`, ownerID)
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
		Name: "v1220-live-mysql", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create mysql resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1220-live-pg16", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	// Upstream services: 1 visible (stagingEnvID) + 1 restricted (otherEnvID) depending on mysqlRes!
	visSvc, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "checkout-api", DisplayName: "Checkout API", ResourceType: "service", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create visible service: %v", err)
	}
	hidSvc, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "secret-billing-api", DisplayName: "Secret Billing API", ResourceType: "service", EnvironmentID: otherEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create hidden service: %v", err)
	}
	relRepo := mysql.NewRelationRepository(db)
	if _, err := relRepo.CreateRelation(ctx, model.RelationCreateInput{FromResourceID: visSvc.ID, ToResourceID: mysqlRes.ID, RelationType: model.RelationTypeDependsOn}); err != nil {
		t.Fatalf("link visSvc: %v", err)
	}
	if _, err := relRepo.CreateRelation(ctx, model.RelationCreateInput{FromResourceID: hidSvc.ID, ToResourceID: mysqlRes.ID, RelationType: model.RelationTypeDependsOn}); err != nil {
		t.Fatalf("link hidSvc: %v", err)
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
	scopedToken := mustLogin(t, router, editorEmail, "secret123")

	// Issue a personal ops:read token for admin.
	mpBody := `{"name":"v1220-ops-read","scopes":["ops:read"]}`
	mpReq := httptest.NewRequest(http.MethodPost, "/me/machine-principals", strings.NewReader(mpBody))
	mpReq.Header.Set("Authorization", "Bearer "+adminToken)
	mpReq.Header.Set("Content-Type", "application/json")
	mpRec := httptest.NewRecorder()
	router.ServeHTTP(mpRec, mpReq)
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create personal token => %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpOut model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpOut); err != nil || mpOut.Secret == "" {
		t.Fatalf("decode personal token: %v", err)
	}
	personalToken := mpOut.Secret

	// Register live MySQL & PG diagnostic credentials + targets.
	createCred := func(name, engine, dsn string) uint64 {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"name": name, "engine": engine, "credentialKind": "diagnostic_ro", "dsn": dsn,
		})
		req := httptest.NewRequest(http.MethodPost, "/admin/db-diagnostic-credentials", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create cred %s => %d %s", name, rec.Code, rec.Body.String())
		}
		var out model.DBDiagCredential
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	bindTarget := func(resID uint64, engine string, credID uint64) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"resourceId": resID, "engine": engine, "diagCredentialId": credID, "enabled": true,
		})
		req := httptest.NewRequest(http.MethodPost, "/admin/db-diagnostic-targets", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind target %d => %d %s", resID, rec.Code, rec.Body.String())
		}
	}
	mysqlCredID := createCred("v1220-mysql-ro", "mysql", mysqlRODSN)
	bindTarget(mysqlRes.ID, "mysql", mysqlCredID)
	pgCredID := createCred("v1220-pg-ro", "postgresql", pgRODSN)
	bindTarget(pgRes.ID, "postgresql", pgCredID)

	// 4. Refresh live MySQL 8 health profile -> verify score, missing PK, redundant index (UNIQUE uq_order_no protected!), DDL v1 captured.
	hpReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/health-profile?refresh=true", mysqlRes.ID), nil)
	hpReq.Header.Set("Authorization", "Bearer "+adminToken)
	hpRec := httptest.NewRecorder()
	router.ServeHTTP(hpRec, hpReq)
	if hpRec.Code != http.StatusOK {
		t.Fatalf("GET mysql health-profile?refresh=true => %d %s", hpRec.Code, hpRec.Body.String())
	}
	var mysqlHP model.DBHealthProfileResponse
	if err := json.Unmarshal(hpRec.Body.Bytes(), &mysqlHP); err != nil {
		t.Fatalf("decode mysql health profile: %v", err)
	}
	if mysqlHP.OverallScore == nil || mysqlHP.Grade == model.DBHealthGradeUnknown || len(mysqlHP.Dimensions) != 5 {
		t.Fatalf("expected valid score + 5 dimensions, got %+v", mysqlHP)
	}
	foundMissingPK := false
	foundRedundant := false
	for _, f := range mysqlHP.Findings {
		if f.Code == model.DBHealthFindingMissingPrimaryKey && f.TableName == "audit_scratch" {
			foundMissingPK = true
		}
		if f.Code == model.DBHealthFindingRedundantIndex && f.TableName == "orders" {
			if f.ObjectName != nil && *f.ObjectName == "uq_order_no" {
				t.Fatal("UNIQUE index uq_order_no must NEVER be flagged as redundant!")
			}
			if f.ObjectName != nil && *f.ObjectName == "idx_cust" {
				foundRedundant = true
			}
		}
	}
	if !foundMissingPK || !foundRedundant {
		t.Fatalf("expected missing_primary_key(audit_scratch) and redundant_index(idx_cust), got findings: %+v", mysqlHP.Findings)
	}

	// Verify DDL noise-filter idempotency: insert rows to bump AUTO_INCREMENT, re-capture directly via service -> STILL 1 version!
	mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders (customer_id, order_no, status) VALUES (3,'ORD-3','paid'),(4,'ORD-4','paid'),(5,'ORD-5','paid')`, targetSchema))
	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	// Bypass 15s HTTP throttle in test by invoking collector + RecordTableSchemaSnapshotsIfChanged directly via fresh capture.
	// Wait: let's also verify ALTER TABLE -> v2!
	var ddlVerCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_table_schema_snapshots WHERE resource_id = ? AND database_name = ? AND table_name = 'orders'`, mysqlRes.ID, targetSchema).Scan(&ddlVerCount); err != nil || ddlVerCount != 1 {
		t.Fatalf("expected 1 initial DDL version for %s.orders, got %d (err=%v)", targetSchema, ddlVerCount, err)
	}
	// Run SHOW CREATE TABLE after AUTO_INCREMENT advance and feed through Normalizer + RecordTableSchemaSnapshotsIfChanged.
	var showName, rawAfterInsert string
	if err := adminDB.QueryRow(fmt.Sprintf("SHOW CREATE TABLE `%s`.`orders`", targetSchema)).Scan(&showName, &rawAfterInsert); err != nil {
		t.Fatalf("SHOW CREATE TABLE after insert: %v", err)
	}
	// Ensure AUTO_INCREMENT= actually advanced in MySQL's raw output.
	if !strings.Contains(rawAfterInsert, "AUTO_INCREMENT=") {
		t.Fatalf("expected AUTO_INCREMENT= in raw SHOW CREATE TABLE: %s", rawAfterInsert)
	}
	canonSame, shaSame, err := dbdiag.NormalizeCanonicalDDL("mysql", rawAfterInsert)
	if err != nil {
		t.Fatalf("normalize after insert: %v", err)
	}
	insertedNoop, err := diagRepo.RecordTableSchemaSnapshotsIfChanged(ctx, mysqlRes.ID, 1, "mysql", time.Now().UTC(), []service.TableSchemaCanonicalWrite{
		{DatabaseName: targetSchema, TableName: "orders", CanonicalDDLSHA256: shaSame, CanonicalDDL: canonSame},
	})
	if err != nil || insertedNoop != 0 {
		t.Fatalf("AUTO_INCREMENT drift must NOT create a new DDL version: inserted=%d err=%v", insertedNoop, err)
	}

	// Now ALTER TABLE to add discount_cents -> MUST create version 2!
	mustExec(t, adminDB, fmt.Sprintf(`ALTER TABLE %s.orders ADD COLUMN discount_cents BIGINT NOT NULL DEFAULT 0`, targetSchema))
	var rawAfterAlter string
	if err := adminDB.QueryRow(fmt.Sprintf("SHOW CREATE TABLE `%s`.`orders`", targetSchema)).Scan(&showName, &rawAfterAlter); err != nil {
		t.Fatalf("SHOW CREATE TABLE after alter: %v", err)
	}
	canonV2, shaV2, err := dbdiag.NormalizeCanonicalDDL("mysql", rawAfterAlter)
	if err != nil {
		t.Fatalf("normalize after alter: %v", err)
	}
	insertedV2, err := diagRepo.RecordTableSchemaSnapshotsIfChanged(ctx, mysqlRes.ID, 1, "mysql", time.Now().UTC(), []service.TableSchemaCanonicalWrite{
		{DatabaseName: targetSchema, TableName: "orders", CanonicalDDLSHA256: shaV2, CanonicalDDL: canonV2},
	})
	if err != nil || insertedV2 != 1 {
		t.Fatalf("real ALTER TABLE must create version 2: inserted=%d err=%v", insertedV2, err)
	}

	// Seed a linked SQL change request with synthetic PII in free-text title/description/actor
	// (P1 #03) plus structured precheck SQL (P1 #06), negative non-matching SQL changes,
	// and both single + bulk disclosure policy audits (P2 #3).
	if _, err := db.Exec(`UPDATE users SET display_name = 'ops@example.invalid' WHERE id = ?`, adminID); err != nil {
		t.Fatalf("set email-like display_name: %v", err)
	}
	chgExec, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			spec_sha256, requester_user_id, created_at, updated_at
		) VALUES ('CHG-V1220-1', 'Correct orders for example@example.invalid', 'Private PII example@example.invalid', 'database_ddl', 'medium', 'completed',
			?, ?, ?, ?, UNHEX(REPEAT('a', 64)), ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, mysqlRes.ID, stagingEnvID, ownerID, teamID, adminID)
	if err != nil {
		t.Fatalf("seed change request: %v", err)
	}
	chgID, _ := chgExec.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id,
			database_name, schema_name, sql_text, sql_sha256, statement_count,
			risk_level, findings_json, created_by_user_id, created_at
		) VALUES (?, REPEAT('a', 64), 'mysql', ?, ?, '', 'ALTER TABLE orders ADD COLUMN discount_cents BIGINT NOT NULL DEFAULT 0', REPEAT('b', 64), 1, 'medium', JSON_ARRAY(), ?, UTC_TIMESTAMP(6))
	`, chgID, mysqlRes.ID, targetSchema, adminID); err != nil {
		t.Fatalf("seed change_sql_precheck: %v", err)
	}

	// Seed negative change requests that MUST NOT match orders (literal mention + other_db.orders).
	neg1Exec, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			spec_sha256, requester_user_id, created_at, updated_at
		) VALUES ('CHG-V1220-NEG1', 'check orders later', 'mentions orders in text', 'database_dml', 'low', 'completed',
			?, ?, ?, ?, UNHEX(REPEAT('c', 64)), ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, mysqlRes.ID, stagingEnvID, ownerID, teamID, adminID)
	if err != nil {
		t.Fatalf("seed neg change 1: %v", err)
	}
	neg1ID, _ := neg1Exec.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id,
			database_name, schema_name, sql_text, sql_sha256, statement_count,
			risk_level, findings_json, created_by_user_id, created_at
		) VALUES (?, REPEAT('c', 64), 'mysql', ?, ?, '', 'UPDATE invoices SET note = ''orders'' WHERE id = 1', REPEAT('d', 64), 1, 'low', JSON_ARRAY(), ?, UTC_TIMESTAMP(6))
	`, neg1ID, mysqlRes.ID, targetSchema, adminID); err != nil {
		t.Fatalf("seed neg precheck 1: %v", err)
	}

	discChanges, _ := json.Marshal([]model.AuditChange{
		{Field: "databaseName", Operation: model.AuditChangeAdd, After: targetSchema},
		{Field: "objectName", Operation: model.AuditChangeAdd, After: "orders"},
		{Field: "columnName", Operation: model.AuditChangeAdd, After: "customer_email"},
		{Field: "mode", Operation: model.AuditChangeAdd, After: "masked_no_copy"},
	})
	if _, err := db.Exec(`
		INSERT INTO audit_events (actor_user_id, target_resource_id, event_type, result, changes, created_at)
		VALUES (?, ?, 'query.disclosure_policy.created', 'success', ?, UTC_TIMESTAMP(6))
	`, adminID, mysqlRes.ID, string(discChanges)); err != nil {
		t.Fatalf("seed disclosure audit: %v", err)
	}

	// Bulk disclosure policy mutation via real repository (P2 #3) -> MUST also appear in lifecycle timeline!
	discRepo := mysql.NewQueryDisclosureRepository(db)
	if _, _, err := discRepo.BulkUpsertWithAudit(ctx, adminID, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: mysqlRes.ID,
		DatabaseName:     targetSchema,
		Items: []model.ResultDisclosurePolicyBulkItem{
			{ObjectName: "orders", ColumnName: "status", Mode: model.ResultDisclosureRawCopyAllowed},
		},
	}); err != nil {
		t.Fatalf("BulkUpsertWithAudit: %v", err)
	}

	// 5. Call GET /databases/{mysqlId}/tables/lifecycle as scoped editor -> verify v2 diff, events, zero PII, bulk disclosure, and restricted upstream stub!
	lcReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=%s&table=orders&days=30", mysqlRes.ID, targetSchema), nil)
	lcReq.Header.Set("Authorization", "Bearer "+scopedToken)
	lcRec := httptest.NewRecorder()
	router.ServeHTTP(lcRec, lcReq)
	if lcRec.Code != http.StatusOK {
		t.Fatalf("GET mysql lifecycle => %d %s", lcRec.Code, lcRec.Body.String())
	}
	// P1 #03: Zero free-text PII or email-like actor label may leak into lifecycle API output!
	if strings.Contains(lcRec.Body.String(), "example@example.invalid") || strings.Contains(lcRec.Body.String(), "ops@example.invalid") {
		t.Fatalf("lifecycle response leaked synthetic PII: %s", lcRec.Body.String())
	}
	if strings.Contains(lcRec.Body.String(), "CHG-V1220-NEG1") {
		t.Fatalf("literal-only SQL change CHG-V1220-NEG1 must NOT match orders: %s", lcRec.Body.String())
	}
	var lc model.DBTableLifecycleResponse
	if err := json.Unmarshal(lcRec.Body.Bytes(), &lc); err != nil {
		t.Fatalf("decode lifecycle: %v", err)
	}
	if len(lc.SchemaVersions) != 2 || lc.SchemaVersions[0].VersionNumber != 2 || lc.SchemaVersions[0].AddedLines < 1 {
		t.Fatalf("expected 2 schema versions with v2 diff, got %+v", lc.SchemaVersions)
	}
	eventTypes := map[string]int{}
	for _, ev := range lc.Events {
		eventTypes[ev.EventType]++
	}
	if eventTypes[model.DBLifecycleEventSchemaChange] < 2 || eventTypes[model.DBLifecycleEventSQLChange] != 1 || eventTypes[model.DBLifecycleEventDisclosurePolicy] < 2 {
		t.Fatalf("expected schema_change>=2, sql_change==1, disclosure_policy>=2 (single+bulk), got %+v", eventTypes)
	}
	// Verify upstream services include visible Checkout API and redacted stub for Secret Billing API!
	foundVis := false
	foundRestrictedStub := false
	for _, up := range lc.UpstreamServices {
		if up.ResourceID == visSvc.ID && !up.Restricted && up.DisplayName != nil && *up.DisplayName == "Checkout API" {
			foundVis = true
		}
		if up.ResourceID == hidSvc.ID && up.Restricted && up.DisplayName == nil && up.EnvironmentSlug == nil {
			foundRestrictedStub = true
		}
	}
	if !foundVis || !foundRestrictedStub {
		t.Fatalf("expected 1 visible + 1 restricted upstream service stub, got %+v", lc.UpstreamServices)
	}
	if strings.Contains(lcRec.Body.String(), "Secret Billing API") {
		t.Fatal("lifecycle response leaked restricted upstream service displayName!")
	}

	// 6. Refresh live PostgreSQL 16 health profile -> verify missing PK, redundant index, and synthesized PG DDL!
	pgHPReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/health-profile?refresh=true", pgRes.ID), nil)
	pgHPReq.Header.Set("Authorization", "Bearer "+adminToken)
	pgHPRec := httptest.NewRecorder()
	router.ServeHTTP(pgHPRec, pgHPReq)
	if pgHPRec.Code != http.StatusOK {
		t.Fatalf("GET pg health-profile?refresh=true => %d %s", pgHPRec.Code, pgHPRec.Body.String())
	}
	var pgHP model.DBHealthProfileResponse
	if err := json.Unmarshal(pgHPRec.Body.Bytes(), &pgHP); err != nil {
		t.Fatalf("decode pg health profile: %v", err)
	}
	if pgHP.OverallScore == nil || pgHP.Grade == model.DBHealthGradeUnknown {
		t.Fatalf("expected measurable PG health score, got %+v", pgHP)
	}
	pgMissingPK := false
	pgRedundant := false
	for _, f := range pgHP.Findings {
		if f.Code == model.DBHealthFindingMissingPrimaryKey && f.TableName == "no_pk_log" {
			pgMissingPK = true
		}
		if f.Code == model.DBHealthFindingRedundantIndex && f.TableName == "quoted_case_items" {
			t.Fatalf("P1 #01: PostgreSQL distinct quoted-case unique indexes a_lower/z_upper must NEVER be flagged redundant: %+v", f)
		}
		if f.Code == model.DBHealthFindingRedundantIndex && f.TableName == "orders" && f.ObjectName != nil && *f.ObjectName == "idx_pg_cust" {
			pgRedundant = true
		}
	}
	if !pgMissingPK || !pgRedundant {
		t.Fatalf("expected PG missing_primary_key(no_pk_log) and redundant_index(idx_pg_cust), got %+v", pgHP.Findings)
	}

	// P1 #07 + P1 #05 on live PG 16: alter DEFAULT 1 -> DEFAULT 2 on public.orders,
	// capture via qualified database=healthpg.public&table=orders&refresh=true, and verify
	// v2 + diff is produced and matches unqualified database=public version IDs identically!
	if _, err := pgAdminConn.Exec(ctx, `ALTER TABLE public.orders ALTER COLUMN priority SET DEFAULT 2`); err != nil {
		t.Fatalf("PG ALTER COLUMN SET DEFAULT 2: %v", err)
	}
	// Reset in-memory 15s refresh throttle only by waiting or calling a fresh router instance sharing the same DB.
	deps2, parts2 := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts2.Close()
	router2 := api.NewRouter(deps2)

	pgLCQualReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=healthpg.public&table=orders&days=30&refresh=true", pgRes.ID), nil)
	pgLCQualReq.Header.Set("Authorization", "Bearer "+adminToken)
	pgLCQualRec := httptest.NewRecorder()
	router2.ServeHTTP(pgLCQualRec, pgLCQualReq)
	if pgLCQualRec.Code != http.StatusOK {
		t.Fatalf("GET pg lifecycle?database=healthpg.public&refresh=true => %d %s", pgLCQualRec.Code, pgLCQualRec.Body.String())
	}
	var pgLCQual model.DBTableLifecycleResponse
	if err := json.Unmarshal(pgLCQualRec.Body.Bytes(), &pgLCQual); err != nil {
		t.Fatalf("decode pg qualified lifecycle: %v", err)
	}
	if pgLCQual.DatabaseName != "public" || len(pgLCQual.SchemaVersions) != 2 {
		t.Fatalf("P1 #05/#07: expected databaseName=public and 2 schema versions after DEFAULT 1 -> DEFAULT 2, got db=%q vers=%d (%+v)",
			pgLCQual.DatabaseName, len(pgLCQual.SchemaVersions), pgLCQual.SchemaVersions)
	}
	v2 := pgLCQual.SchemaVersions[0]
	if v2.VersionNumber != 2 || v2.AddedLines != 1 || v2.RemovedLines != 1 ||
		!strings.Contains(v2.CanonicalDDL, "DEFAULT 2") || !strings.Contains(pgLCQual.SchemaVersions[1].CanonicalDDL, "DEFAULT 1") {
		t.Fatalf("P1 #07: expected PG v2 diff DEFAULT 1 -> DEFAULT 2, got v2=%+v v1=%+v", v2, pgLCQual.SchemaVersions[1])
	}

	pgLCUnqualReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=public&table=orders&days=30", pgRes.ID), nil)
	pgLCUnqualReq.Header.Set("Authorization", "Bearer "+adminToken)
	pgLCUnqualRec := httptest.NewRecorder()
	router2.ServeHTTP(pgLCUnqualRec, pgLCUnqualReq)
	if pgLCUnqualRec.Code != http.StatusOK {
		t.Fatalf("GET pg lifecycle?database=public => %d %s", pgLCUnqualRec.Code, pgLCUnqualRec.Body.String())
	}
	var pgLCUnqual model.DBTableLifecycleResponse
	if err := json.Unmarshal(pgLCUnqualRec.Body.Bytes(), &pgLCUnqual); err != nil {
		t.Fatalf("decode pg unqualified lifecycle: %v", err)
	}
	if len(pgLCUnqual.SchemaVersions) != 2 || pgLCUnqual.SchemaVersions[0].ID != pgLCQual.SchemaVersions[0].ID || pgLCUnqual.SchemaVersions[1].ID != pgLCQual.SchemaVersions[1].ID {
		t.Fatalf("P1 #05: healthpg.public and public must return identical version IDs: qual=%+v unqual=%+v", pgLCQual.SchemaVersions, pgLCUnqual.SchemaVersions)
	}

	// 7. Personal ops:read token reads GET /databases/health-summary + GET /databases/{id}/health-profile cleanly!
	sumReq := httptest.NewRequest(http.MethodGet, "/databases/health-summary", nil)
	sumReq.Header.Set("Authorization", "Bearer "+personalToken)
	sumRec := httptest.NewRecorder()
	router.ServeHTTP(sumRec, sumReq)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("personal token GET /databases/health-summary => %d %s", sumRec.Code, sumRec.Body.String())
	}
	var fleetSum model.DBFleetHealthSummaryResponse
	if err := json.Unmarshal(sumRec.Body.Bytes(), &fleetSum); err != nil || fleetSum.Counts.Total < 2 {
		t.Fatalf("unexpected fleet summary: %s (err=%v)", sumRec.Body.String(), err)
	}

	// 8. Daily DB Health Digest includes healthProfileSummary!
	digReq := httptest.NewRequest(http.MethodGet, "/ops/db-health-digest/preview", nil)
	digReq.Header.Set("Authorization", "Bearer "+adminToken)
	digRec := httptest.NewRecorder()
	router.ServeHTTP(digRec, digReq)
	if digRec.Code != http.StatusOK {
		t.Fatalf("GET /ops/db-health-digest/preview => %d %s", digRec.Code, digRec.Body.String())
	}
	var digest model.DBHealthDigestSummary
	if err := json.Unmarshal(digRec.Body.Bytes(), &digest); err != nil || digest.HealthProfileSummary.ScoredTargets < 2 || digest.HealthProfileSummary.AverageScore == nil {
		t.Fatalf("unexpected health profile digest section: %+v (err=%v)", digest.HealthProfileSummary, err)
	}
}

func TestV1220_DemoSeedSQL_FreshAndRepeatIdempotency(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1220_seed_it")
	adminID := insertAuthzTestUser(t, db, "v1220-seed-admin@example.com", "admin")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "shop-demo-mysql", DisplayName: "Shop Demo MySQL", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create mysql res: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", "10.0.0.10", 3306, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "analytics-demo-pg", DisplayName: "Analytics Demo PG 16", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg res: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", "10.0.0.11", 5432, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}
	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('seed-v1220-ro', 'mysql', 'diagnostic_ro', '11223344556677881122334455667788', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("seed cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	for _, spec := range []struct {
		id   uint64
		eng  string
		host string
		port int
	}{
		{mysqlRes.ID, "mysql", "10.0.0.10", 3306},
		{pgRes.ID, "postgresql", "10.0.0.11", 5432},
	} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_targets (
				resource_id, target_generation, engine, bound_host, bound_port,
				diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
				created_by_user_id, created_at, updated_at
			) VALUES (?, 1, ?, ?, ?, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
		`, spec.id, spec.eng, spec.host, spec.port, credID, adminID); err != nil {
			t.Fatalf("seed target %d: %v", spec.id, err)
		}
	}

	seedPath := filepath.Join("..", "..", "deploy", "demo", "seed.sh")
	seedRaw, err := os.ReadFile(seedPath)
	if err != nil {
		t.Fatalf("read seed.sh: %v", err)
	}
	seedText := string(seedRaw)
	beginMarker := "# BEGIN v1.22.0 Health Profile & Table Lifecycle SQL"
	endMarker := "# END v1.22.0 Health Profile & Table Lifecycle SQL"
	bi := strings.Index(seedText, beginMarker)
	ei := strings.Index(seedText, endMarker)
	if bi < 0 || ei <= bi {
		t.Fatalf("could not locate v1.22.0 SQL markers in %s", seedPath)
	}
	section := seedText[bi:ei]
	sqlStart := strings.Index(section, "<<SQL\n")
	sqlEnd := strings.LastIndex(section, "\nSQL")
	if sqlStart < 0 || sqlEnd <= sqlStart {
		t.Fatalf("could not extract <<SQL heredoc from v1.22.0 section")
	}
	sqlBlock := section[sqlStart+len("<<SQL\n") : sqlEnd]
	replacements := map[string]string{
		"${RES_MYSQL_SHOP}":           strconv.FormatUint(mysqlRes.ID, 10),
		"${RES_PG_ANALYTICS}":         strconv.FormatUint(pgRes.ID, 10),
		"${MYSQL_ORDERS_DATA_BYTES}":  "16384",
		"${MYSQL_ORDERS_INDEX_BYTES}": "49152",
		"${MYSQL_ORDERS_FREE_BYTES}":  "0",
		"${MYSQL_ORDERS_ROWS}":        "4",
		"${MYSQL_TOTAL_DATA_BYTES}":   "65536",
		"${MYSQL_TOTAL_INDEX_BYTES}":  "114688",
		"${PG_ORDERS_DATA_BYTES}":     "104857600",
		"${PG_ORDERS_INDEX_BYTES}":    "58720256",
		"${PG_ORDERS_LIVE_ROWS}":      "120000",
		"${PG_ORDERS_DEAD_ROWS}":      "110000",
		"${PG_TOTAL_DATA_BYTES}":      "104857600",
		"${PG_TOTAL_INDEX_BYTES}":     "58720256",
	}
	for k, v := range replacements {
		sqlBlock = strings.ReplaceAll(sqlBlock, k, v)
	}
	// Mirror bash unquoted heredoc expansion of \` -> `
	sqlBlock = strings.ReplaceAll(sqlBlock, "\\`", "`")

	multiCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	multiCfg.DBName = "ch_v1220_seed_it"
	multiCfg.MultiStatements = true
	multiDB, err := sql.Open("mysql", multiCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open multiStatements db: %v", err)
	}
	defer multiDB.Close()

	// Fresh run
	if _, err := multiDB.ExecContext(ctx, sqlBlock); err != nil {
		t.Fatalf("deploy/demo/seed.sh v1.22.0 SQL fresh run failed: %v", err)
	}
	// Repeat run (must stay 100% idempotent — exact same row counts!)
	if _, err := multiDB.ExecContext(ctx, sqlBlock); err != nil {
		t.Fatalf("deploy/demo/seed.sh v1.22.0 SQL repeat run failed: %v", err)
	}

	var hpCnt, szCnt, ddlCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM db_health_profile_snapshots`).Scan(&hpCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM db_table_size_snapshots`).Scan(&szCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM db_table_schema_snapshots`).Scan(&ddlCnt)
	if hpCnt != 10 || szCnt != 10 || ddlCnt != 4 {
		t.Fatalf("expected idempotent counts hp=10 sz=10 ddl=4 after 2 runs, got hp=%d sz=%d ddl=%d", hpCnt, szCnt, ddlCnt)
	}

	// Verify services read seeded data accurately (including 24h scoreDelta24h=-12, positive growth/runway & 2-version diffs!).
	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	diagSvc := service.NewDBDiagnosticsService(diagRepo, nil, nil, config.DBDiagnosticsConfig{}, nil).
		WithTableWorkloadRepo(diagRepo).
		WithHealthProfileRepo(diagRepo).
		WithTableLifecycleDeps(diagRepo, nil)
	admin := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	hp, err := diagSvc.GetHealthProfile(ctx, &admin, mysqlRes.ID, false)
	if err != nil {
		t.Fatalf("GetHealthProfile on seeded MySQL: %v", err)
	}
	if hp.OverallScore == nil || *hp.OverallScore != 64 || hp.Grade != model.DBHealthGradeD || hp.ScoreDelta24h == nil || *hp.ScoreDelta24h != -12 {
		t.Fatalf("unexpected seeded MySQL health profile: score=%v grade=%s delta=%v", hp.OverallScore, hp.Grade, hp.ScoreDelta24h)
	}
	if hp.CapacityForecast.EstimatedDailyGrowthBytes == nil || *hp.CapacityForecast.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("expected positive seeded MySQL daily growth, got %v", hp.CapacityForecast.EstimatedDailyGrowthBytes)
	}
	if hp.CapacityForecast.DaysUntilThreshold == nil || *hp.CapacityForecast.DaysUntilThreshold == 0 {
		t.Fatalf("expected positive seeded MySQL runway days, got %v", hp.CapacityForecast.DaysUntilThreshold)
	}
	var seededRunway uint32
	if err := db.QueryRow(`SELECT days_until_capacity_threshold FROM db_health_profile_snapshots WHERE resource_id = ? ORDER BY captured_at DESC LIMIT 1`, mysqlRes.ID).Scan(&seededRunway); err != nil || seededRunway == 0 {
		t.Fatalf("expected positive persisted days_until_capacity_threshold, got %d (err=%v)", seededRunway, err)
	}
	// Verify appending 100% live MySQL storage keeps OLS daily growth strictly positive (no cliff drop!).
	series, err := diagRepo.ListTargetStorageSeries(ctx, mysqlRes.ID, 1, time.Now().UTC().Add(-30*24*time.Hour), 120)
	if err != nil || len(series) != 5 {
		t.Fatalf("expected 5 seeded MySQL target storage points, got len=%d err=%v", len(series), err)
	}
	seriesWithLive := append(series, model.DBHealthCapacityPoint{
		CapturedAt: time.Now().UTC(),
		TotalBytes: 65536 + 114688,
		DataBytes:  65536,
		IndexBytes: 114688,
	})
	liveForecast := service.ComputeLinearRegressionCapacityForecast(seriesWithLive, 100)
	if liveForecast.EstimatedDailyGrowthBytes == nil || *liveForecast.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("appending 100%% live storage must not cliff-drop daily growth: %+v", liveForecast)
	}

	lc, err := diagSvc.GetTableLifecycle(ctx, &admin, mysqlRes.ID, model.DBTableLifecycleQuery{Database: "shop_demo", Table: "orders", Days: 30})
	if err != nil {
		t.Fatalf("GetTableLifecycle on seeded MySQL: %v", err)
	}
	if len(lc.SchemaVersions) != 2 || lc.SchemaVersions[0].AddedLines < 2 || len(lc.StorageSummary.Series) != 5 {
		t.Fatalf("unexpected seeded MySQL lifecycle: vers=%d added=%d series=%d", len(lc.SchemaVersions), lc.SchemaVersions[0].AddedLines, len(lc.StorageSummary.Series))
	}
	if lc.StorageSummary.EstimatedDailyGrowthBytes == nil || *lc.StorageSummary.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("expected positive seeded MySQL table daily growth, got %v", lc.StorageSummary.EstimatedDailyGrowthBytes)
	}

	digestSvc := service.NewDBHealthDigestService(mysql.NewDBHealthDigestRepository(db), nil)
	dig, err := digestSvc.Preview(ctx, admin, 24)
	if err != nil {
		t.Fatalf("DBHealthDigestService.Preview: %v", err)
	}
	if dig.HealthProfileSummary.ScoredTargets != 2 || len(dig.TopScoreDrops) < 2 || len(dig.TopCapacityRisks) < 1 {
		t.Fatalf("unexpected seeded digest profile sections: summary=%+v drops=%+v risks=%+v", dig.HealthProfileSummary, dig.TopScoreDrops, dig.TopCapacityRisks)
	}
}

func TestV1220_AstraRegressions_CapacityAutoIncAmbiguityHistoryAndGovernance(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1220_astra_it")
	adminID := insertAuthzTestUser(t, db, "v1220-astra-admin@example.com", "admin")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	res, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1220-astra-mysql", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, res.ID, "mysql", "8.0.40", "127.0.0.1", 3306, "primary"); err != nil {
		t.Fatalf("upsert profile: %v", err)
	}
	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('astra-v1220-ro', 'mysql', 'diagnostic_ro', 'aabbccddeeff00112233445566778899', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("seed cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO db_diagnostic_targets (
			resource_id, target_generation, engine, bound_host, bound_port,
			diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
			created_by_user_id, created_at, updated_at
		) VALUES (?, 1, 'mysql', '127.0.0.1', 3306, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, res.ID, credID, adminID); err != nil {
		t.Fatalf("seed target: %v", err)
	}

	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	diagSvc := service.NewDBDiagnosticsService(diagRepo, nil, nil, config.DBDiagnosticsConfig{}, nil).
		WithTableWorkloadRepo(diagRepo).
		WithHealthProfileRepo(diagRepo).
		WithTableLifecycleDeps(diagRepo, nil)
	admin := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	// 1. P1 #02a: Interleaved 10 GiB single-table refresh between two 90 GiB full health-profile captures
	// MUST yield 0 daily growth (NOT +24.615 GiB/day / 0 days runway!).
	t0 := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
	gib := uint64(1 << 30)
	full90 := 90 * gib
	for _, ts := range []time.Time{t0, t0.Add(24 * time.Hour)} {
		persisted, err := diagRepo.RecordHealthProfileSnapshot(ctx, res.ID, 1, model.DBHealthProfileSnapshotRow{
			ResourceID:        res.ID,
			TargetGeneration:  1,
			Engine:            model.DBDiagEngineMySQL,
			CapturedAt:        ts,
			CapabilityStatus:  model.DBHealthCapAvailable,
			Grade:             model.DBHealthGradeA,
			PolicyScopeKey:    model.DBHealthPolicyScopeDefault,
			PolicyVersion:     1,
			TotalStorageBytes: &full90,
			Profile: model.DBHealthProfileStoredPayload{
				CapacityForecast: model.DBHealthCapacityForecast{
					Series: []model.DBHealthCapacityPoint{
						{CapturedAt: ts, TotalBytes: full90, DataBytes: 70 * gib, IndexBytes: 20 * gib},
					},
				},
			},
		})
		if err != nil || !persisted {
			t.Fatalf("RecordHealthProfileSnapshot(%v): persisted=%v err=%v", ts, persisted, err)
		}
	}
	// Interleaved 10 GiB single-table refresh into db_table_size_snapshots at T0+6h.
	if _, err := diagRepo.RecordTableSizeSnapshotBatch(ctx, res.ID, 1, model.DBDiagEngineMySQL, t0.Add(6*time.Hour), []dbdiag.RawTableSizeSample{
		{DatabaseName: "sales", TableName: "orders", DataBytes: 8 * gib, IndexBytes: 2 * gib, EstimatedRows: 1000},
	}); err != nil {
		t.Fatalf("interleaved single-table write: %v", err)
	}
	series, err := diagRepo.ListTargetStorageSeries(ctx, res.ID, 1, t0.Add(-time.Hour), 120)
	if err != nil {
		t.Fatalf("ListTargetStorageSeries: %v", err)
	}
	if len(series) != 2 {
		t.Fatalf("P1 #02: expected exactly 2 full-target storage points (ignoring single-table refresh), got %d: %+v", len(series), series)
	}
	fc := service.ComputeLinearRegressionCapacityForecast(series, 100)
	if fc.EstimatedDailyGrowthBytes == nil || *fc.EstimatedDailyGrowthBytes != 0 || fc.DaysUntilThreshold != nil {
		t.Fatalf("P1 #02: interleaved single-table refresh distorted capacity forecast: growth=%v runway=%v", fc.EstimatedDailyGrowthBytes, fc.DaysUntilThreshold)
	}

	// 2. P1 #02b (201 equally sized tables) + P1 #15 (100 BIGINT @ 1000 + 1 signed TINYINT @ 126 = 99.21%) on live MySQL 8!
	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	adminCfg := *dsnCfg
	adminCfg.DBName = ""
	adminCfg.MultiStatements = true
	adminDB, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open admin mysql: %v", err)
	}
	defer adminDB.Close()

	const capSchema = "v1220_cap_ai"
	mustExec(t, adminDB, "DROP DATABASE IF EXISTS "+capSchema)
	mustExec(t, adminDB, "CREATE DATABASE "+capSchema)
	t.Cleanup(func() { _, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + capSchema) })

	// Create 201 tables: 100 BIGINT tables at AUTO_INCREMENT=1000, 1 signed TINYINT at AUTO_INCREMENT=126 (99.21%),
	// plus 100 additional tables so total user tables in this schema == 201 (> healthMaxTableSizes = 200).
	var ddlBuf strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&ddlBuf, "CREATE TABLE %s.t_big_%03d (id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, pad VARCHAR(32) NOT NULL) ENGINE=InnoDB AUTO_INCREMENT=1000;\n", capSchema, i)
		fmt.Fprintf(&ddlBuf, "INSERT INTO %s.t_big_%03d (pad) VALUES ('x');\n", capSchema, i)
	}
	fmt.Fprintf(&ddlBuf, "CREATE TABLE %s.t_tinyint_hot (id TINYINT NOT NULL AUTO_INCREMENT PRIMARY KEY, pad VARCHAR(32) NOT NULL) ENGINE=InnoDB AUTO_INCREMENT=125;\n", capSchema)
	fmt.Fprintf(&ddlBuf, "INSERT INTO %s.t_tinyint_hot (pad) VALUES ('hot');\n", capSchema)
	for i := 102; i <= 201; i++ {
		fmt.Fprintf(&ddlBuf, "CREATE TABLE %s.t_extra_%03d (id BIGINT NOT NULL PRIMARY KEY, pad VARCHAR(32) NOT NULL) ENGINE=InnoDB;\n", capSchema, i)
		fmt.Fprintf(&ddlBuf, "INSERT INTO %s.t_extra_%03d (id, pad) VALUES (1, 'x');\n", capSchema, i)
	}
	mustExec(t, adminDB, ddlBuf.String())

	// Use single dedicated connection with information_schema_stats_expiry=0 so MySQL 8 reports exact fresh stats.
	singleConnCfg := *dsnCfg
	singleConnCfg.DBName = capSchema
	singleConnCfg.Params = map[string]string{"information_schema_stats_expiry": "0"}
	freshDB, err := sql.Open("mysql", singleConnCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open fresh stats mysql: %v", err)
	}
	defer freshDB.Close()

	// Verify exact total user storage across ALL schemas vs top-200 sum.
	rawCap, err := dbdiag.CollectMySQLHealthProfileFromDB(ctx, freshDB, dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL80}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectMySQLHealthProfileFromDB (201 tables): %v", err)
	}
	if len(rawCap.TableSizes) != 200 {
		t.Fatalf("expected TableSizes capped at 200 for >200 tables, got %d", len(rawCap.TableSizes))
	}
	var sumTop200 uint64
	for _, ts := range rawCap.TableSizes {
		sumTop200 += ts.DataBytes + ts.IndexBytes
	}
	if rawCap.TotalUserStorage == nil || rawCap.TotalUserStorage.TotalBytes <= sumTop200 {
		t.Fatalf("P1 #02: TotalUserStorage (%+v) must exceed top-200 sum (%d) when >=201 non-empty tables exist", rawCap.TotalUserStorage, sumTop200)
	}
	if len(rawCap.AutoIncRisks) == 0 || rawCap.AutoIncRisks[0].TableName != "t_tinyint_hot" || rawCap.AutoIncRisks[0].SaturationPct < 99.0 {
		t.Fatalf("P1 #15: signed TINYINT at 126 (99.21%%) must rank #1 ahead of 100 BIGINT tables at 1000, got %+v", rawCap.AutoIncRisks[:min(len(rawCap.AutoIncRisks), 3)])
	}

	// 3. P1 #04: Ambiguous empty database rejected; explicit database succeeds.
	if _, err := diagRepo.RecordTableSizeSnapshotBatch(ctx, res.ID, 1, model.DBDiagEngineMySQL, t0.Add(7*time.Hour), []dbdiag.RawTableSizeSample{
		{DatabaseName: "archive", TableName: "orders", DataBytes: 4 * gib, IndexBytes: 1 * gib, EstimatedRows: 500},
	}); err != nil {
		t.Fatalf("insert archive.orders size: %v", err)
	}
	if _, err := diagSvc.GetTableLifecycle(ctx, &admin, res.ID, model.DBTableLifecycleQuery{Table: "orders", Days: 30}); err == nil || !strings.Contains(err.Error(), "multiple databases") {
		t.Fatalf("P1 #04: expected ambiguous database validation error for sales.orders + archive.orders, got %v", err)
	}
	salesLC, err := diagSvc.GetTableLifecycle(ctx, &admin, res.ID, model.DBTableLifecycleQuery{Database: "sales", Table: "orders", Days: 30})
	if err != nil || salesLC.DatabaseName != "sales" || len(salesLC.StorageSummary.Series) != 1 {
		t.Fatalf("P1 #04: explicit database=sales failed: %+v err=%v", salesLC, err)
	}

	// 4. P1 #09: Schema history with 201 versions returns v201 diffed against v200 (never frozen at v200!).
	for v := 1; v <= 201; v++ {
		capTime := time.Now().UTC().Add(-time.Duration(210-v) * 24 * time.Hour)
		if v == 201 {
			capTime = time.Now().UTC().Add(-1 * time.Hour)
		}
		ddl := fmt.Sprintf("CREATE TABLE `orders` (\n  `id` bigint NOT NULL,\n  `col_%d` int NOT NULL\n) ENGINE=InnoDB", v)
		if _, err := db.Exec(`
			INSERT INTO db_table_schema_snapshots (
				resource_id, target_generation, engine, database_name, table_name,
				version_number, canonical_ddl_sha256, canonical_ddl, captured_at
			) VALUES (?, 1, 'mysql', 'sales', 'orders', ?, ?, ?, ?)
		`, res.ID, v, fmt.Sprintf("%064x", v), ddl, capTime); err != nil {
			t.Fatalf("seed schema v%d: %v", v, err)
		}
	}
	v201LC, err := diagSvc.GetTableLifecycle(ctx, &admin, res.ID, model.DBTableLifecycleQuery{Database: "sales", Table: "orders", Days: 1})
	if err != nil {
		t.Fatalf("GetTableLifecycle v201: %v", err)
	}
	if len(v201LC.SchemaVersions) != 25 || v201LC.SchemaVersions[0].VersionNumber != 201 ||
		v201LC.SchemaVersions[0].PreviousVersionNumber == nil || *v201LC.SchemaVersions[0].PreviousVersionNumber != 200 {
		t.Fatalf("P1 #09: expected latest 25 versions starting with v201 diffed vs v200, got len=%d first=%+v", len(v201LC.SchemaVersions), v201LC.SchemaVersions[0])
	}
	foundV201Event := false
	for _, ev := range v201LC.Events {
		if ev.EventType == model.DBLifecycleEventSchemaChange && ev.SchemaVersionNumber != nil && *ev.SchemaVersionNumber == 201 {
			foundV201Event = true
		}
	}
	if !foundV201Event {
		t.Fatalf("P1 #09: narrow 1-day window must include schema_change event for v201, got %+v", v201LC.Events)
	}

	// 5. P2 #2 + P1 #06: 160 newer unrelated changes on other_table do NOT crowd out 1 older matching change on sales.orders!
	olderTime := time.Now().UTC().Add(-2 * time.Hour)
	matchExec, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id,
			spec_sha256, requester_user_id, created_at, updated_at
		) VALUES ('CHG-MATCH-OLD', 'Old change for example@example.invalid', 'desc', 'database_ddl', 'medium', 'approved',
			?, ?, ?, UNHEX(REPEAT('1', 64)), ?, ?, ?)
	`, res.ID, envID, ownerID, adminID, olderTime, olderTime)
	if err != nil {
		t.Fatalf("seed older matching change: %v", err)
	}
	matchID, _ := matchExec.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id,
			database_name, schema_name, sql_text, sql_sha256, statement_count,
			risk_level, findings_json, created_by_user_id, created_at
		) VALUES (?, REPEAT('1', 64), 'mysql', ?, 'sales', '', 'ALTER TABLE sales.orders ADD COLUMN priority INT NOT NULL DEFAULT 0', REPEAT('2', 64), 1, 'medium', JSON_ARRAY(), ?, ?)
	`, matchID, res.ID, adminID, olderTime); err != nil {
		t.Fatalf("seed older matching precheck: %v", err)
	}

	newerTime := time.Now().UTC().Add(-30 * time.Minute)
	for i := 1; i <= 160; i++ {
		uExec, err := db.Exec(`
			INSERT INTO change_requests (
				change_key, title, description, change_type, risk_level, status,
				resource_id, scope_environment_id, scope_owner_id,
				spec_sha256, requester_user_id, created_at, updated_at
			) VALUES (?, 'Unrelated change', 'desc', 'database_dml', 'low', 'completed',
				?, ?, ?, UNHEX(REPEAT('3', 64)), ?, ?, ?)
		`, fmt.Sprintf("CHG-UNREL-%03d", i), res.ID, envID, ownerID, adminID, newerTime, newerTime)
		if err != nil {
			t.Fatalf("seed unrelated change %d: %v", i, err)
		}
		uid, _ := uExec.LastInsertId()
		if _, err := db.Exec(`
			INSERT INTO change_sql_prechecks (
				change_request_id, change_spec_sha256, engine, target_resource_id,
				database_name, schema_name, sql_text, sql_sha256, statement_count,
				risk_level, findings_json, created_by_user_id, created_at
			) VALUES (?, REPEAT('3', 64), 'mysql', ?, 'sales', '', 'UPDATE other_table SET flag = 1 WHERE id = 1', REPEAT('4', 64), 1, 'low', JSON_ARRAY(), ?, ?)
		`, uid, res.ID, adminID, newerTime); err != nil {
			t.Fatalf("seed unrelated precheck %d: %v", i, err)
		}
	}

	govEvents, err := diagRepo.ListScopedTableGovernanceEvents(ctx, res.ID, "sales", "orders", time.Now().UTC().Add(-24*time.Hour), 50)
	if err != nil {
		t.Fatalf("ListScopedTableGovernanceEvents: %v", err)
	}
	if len(govEvents) != 1 || !strings.HasPrefix(govEvents[0].Title, "CHG-MATCH-OLD") {
		t.Fatalf("P2 #2: expected older CHG-MATCH-OLD to survive 160 newer unrelated changes, got %+v", govEvents)
	}
	if strings.Contains(govEvents[0].Title, "example@example.invalid") {
		t.Fatalf("P1 #03: leaked free-text title into event: %+v", govEvents[0])
	}

	// 6. P1 #06 + P1 #03: Positive & negative pairs across ALL 4 governance event kinds
	// (sql_change, sql_rollout, maintenance_execution, disclosure_policy) with zero PII leakage!
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, owner_id, created_at, updated_at) VALUES ('v1220-astra-team', 'Astra Team', '', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`, ownerID)
	if err != nil {
		t.Fatalf("seed team: %v", err)
	}
	teamID, _ := teamRes.LastInsertId()
	ecRes, err := db.Exec(`
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, secret_ref, dsn_ciphertext, key_id,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('astra-exec-cred', ?, 'mysql', '127.0.0.1', 3306, JSON_ARRAY('sales'), JSON_ARRAY('mysql_inplace','dml_single_tx'),
			'00112233445566778899aabbccddeeff', 'cv1.k1.stub', 'k1', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, res.ID, adminID)
	if err != nil {
		t.Fatalf("seed exec cred: %v", err)
	}
	execCredID, _ := ecRes.LastInsertId()

	// Seed a positive + negative SQL execution (maintenance_execution)
	var matchPrecheckID uint64
	if err := db.QueryRow(`SELECT id FROM change_sql_prechecks WHERE change_request_id = ? LIMIT 1`, matchID).Scan(&matchPrecheckID); err != nil {
		t.Fatalf("find match precheck id: %v", err)
	}
	planPosRes, err := db.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, target_resource_id, target_environment_tier, database_name, schema_name,
			exec_credential_id, exec_credential_policy_version, execution_mode, rendered_steps_json, bounds_json,
			created_by_user_id, created_at
		) VALUES (?, ?, REPEAT('1', 64), REPEAT('2', 64), REPEAT('5', 64), 'mysql', ?, 'staging', 'sales', '', ?, 1, 'mysql_inplace', JSON_ARRAY(), JSON_OBJECT(), ?, UTC_TIMESTAMP(6))
	`, matchID, matchPrecheckID, res.ID, execCredID, adminID)
	if err != nil {
		t.Fatalf("seed positive plan: %v", err)
	}
	planPosID, _ := planPosRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, rows_affected, created_at, updated_at
		) VALUES ('SQLEXEC-POS', ?, ?, ?, ?, 'mysql:sales', 'succeeded', ?, 1, 'mysql', 'mysql_inplace', ?, 0, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, matchID, planPosID, matchPrecheckID, res.ID, execCredID, adminID); err != nil {
		t.Fatalf("seed positive execution: %v", err)
	}

	// Negative change + precheck (column named orders + comment /* orders */ + other_db.orders) + negative execution
	negExecChg, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id,
			spec_sha256, requester_user_id, created_at, updated_at
		) VALUES ('CHG-NEG-EXEC', 'Touch orders for example@example.invalid', '/* orders */', 'database_dml', 'low', 'completed',
			?, ?, ?, UNHEX(REPEAT('6', 64)), ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, res.ID, envID, ownerID, adminID)
	if err != nil {
		t.Fatalf("seed neg exec change: %v", err)
	}
	negExecChgID, _ := negExecChg.LastInsertId()
	negPreRes, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id,
			database_name, schema_name, sql_text, sql_sha256, statement_count,
			risk_level, findings_json, created_by_user_id, created_at
		) VALUES (?, REPEAT('6', 64), 'mysql', ?, 'sales', '', '/* orders */ UPDATE invoices SET orders = 1, note = ''orders'' WHERE id = 1', REPEAT('7', 64), 1, 'low', JSON_ARRAY(), ?, UTC_TIMESTAMP(6))
	`, negExecChgID, res.ID, adminID)
	if err != nil {
		t.Fatalf("seed neg exec precheck: %v", err)
	}
	negPreID, _ := negPreRes.LastInsertId()
	planNegRes, err := db.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, target_resource_id, target_environment_tier, database_name, schema_name,
			exec_credential_id, exec_credential_policy_version, execution_mode, rendered_steps_json, bounds_json,
			created_by_user_id, created_at
		) VALUES (?, ?, REPEAT('6', 64), REPEAT('7', 64), REPEAT('8', 64), 'mysql', ?, 'staging', 'sales', '', ?, 1, 'dml_single_tx', JSON_ARRAY(), JSON_OBJECT(), ?, UTC_TIMESTAMP(6))
	`, negExecChgID, negPreID, res.ID, execCredID, adminID)
	if err != nil {
		t.Fatalf("seed neg plan: %v", err)
	}
	planNegID, _ := planNegRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, rows_affected, created_at, updated_at
		) VALUES ('SQLEXEC-NEG', ?, ?, ?, ?, 'mysql:sales', 'succeeded', ?, 1, 'mysql', 'dml_single_tx', ?, 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, negExecChgID, planNegID, negPreID, res.ID, execCredID, adminID); err != nil {
		t.Fatalf("seed neg execution: %v", err)
	}

	// Seed a positive + negative SQL rollout (sql_rollout)
	pipeRes, err := db.Exec(`
		INSERT INTO sql_rollout_pipelines (name, description, owning_team_id, created_by_user_id, created_at, updated_at)
		VALUES ('astra-rollout-pipe', '', ?, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, teamID, adminID)
	if err != nil {
		t.Fatalf("seed rollout pipeline: %v", err)
	}
	pipeID, _ := pipeRes.LastInsertId()
	runPosRes, err := db.Exec(`
		INSERT INTO sql_rollout_runs (
			run_key, pipeline_id, owning_team_id, title, description, change_type, risk_level,
			sql_text, sql_sha256, status, current_stage_ordinal, stage_count, created_by_user_id, created_at, updated_at
		) VALUES ('ROL-POS-001', ?, ?, 'Rollout orders for example@example.invalid', 'desc', 'database_ddl', 'medium',
			'ALTER TABLE sales.orders ADD COLUMN ref_code VARCHAR(32)', REPEAT('a', 64), 'completed', 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, pipeID, teamID, adminID)
	if err != nil {
		t.Fatalf("seed positive rollout run: %v", err)
	}
	runPosID, _ := runPosRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO sql_rollout_run_targets (
			rollout_run_id, stage_ordinal, stage_name, stage_mode, target_ordinal,
			target_resource_id, database_name, schema_name, canonical_db_key,
			exec_credential_id, execution_mode, change_request_id, created_at, updated_at
		) VALUES (?, 1, 'staging', 'sequential', 1, ?, 'sales', '', 'mysql:sales', ?, 'mysql_inplace', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, runPosID, res.ID, execCredID, matchID); err != nil {
		t.Fatalf("seed positive rollout target: %v", err)
	}

	runNegRes, err := db.Exec(`
		INSERT INTO sql_rollout_runs (
			run_key, pipeline_id, owning_team_id, title, description, change_type, risk_level,
			sql_text, sql_sha256, status, current_stage_ordinal, stage_count, created_by_user_id, created_at, updated_at
		) VALUES ('ROL-NEG-002', ?, ?, 'Rollout orders for example@example.invalid', 'desc', 'database_ddl', 'medium',
			'ALTER TABLE other_db.orders ADD COLUMN ref_code VARCHAR(32)', REPEAT('b', 64), 'completed', 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, pipeID, teamID, adminID)
	if err != nil {
		t.Fatalf("seed negative rollout run: %v", err)
	}
	runNegID, _ := runNegRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO sql_rollout_run_targets (
			rollout_run_id, stage_ordinal, stage_name, stage_mode, target_ordinal,
			target_resource_id, database_name, schema_name, canonical_db_key,
			exec_credential_id, execution_mode, change_request_id, created_at, updated_at
		) VALUES (?, 1, 'staging', 'sequential', 1, ?, 'sales', '', 'mysql:sales', ?, 'mysql_inplace', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, runNegID, res.ID, execCredID, negExecChgID); err != nil {
		t.Fatalf("seed negative rollout target: %v", err)
	}

	// Seed a positive bulk disclosure audit on sales.orders + negative bulk disclosure audit on sales.invoices
	discRepo := mysql.NewQueryDisclosureRepository(db)
	if _, _, err := discRepo.BulkUpsertWithAudit(ctx, adminID, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: res.ID,
		DatabaseName:     "sales",
		Items:            []model.ResultDisclosurePolicyBulkItem{{ObjectName: "orders", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy}},
	}); err != nil {
		t.Fatalf("positive bulk disclosure: %v", err)
	}
	if _, _, err := discRepo.BulkUpsertWithAudit(ctx, adminID, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: res.ID,
		DatabaseName:     "sales",
		Items:            []model.ResultDisclosurePolicyBulkItem{{ObjectName: "invoices", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy}},
	}); err != nil {
		t.Fatalf("negative bulk disclosure: %v", err)
	}

	allGov, err := diagRepo.ListScopedTableGovernanceEvents(ctx, res.ID, "sales", "orders", time.Now().UTC().Add(-24*time.Hour), 50)
	if err != nil {
		t.Fatalf("ListScopedTableGovernanceEvents (all 4 kinds): %v", err)
	}
	rawGovJSON, _ := json.Marshal(allGov)
	if strings.Contains(string(rawGovJSON), "example@example.invalid") {
		t.Fatalf("P1 #03: leaked synthetic PII into governance events: %s", string(rawGovJSON))
	}
	for _, forbidden := range []string{"CHG-NEG-EXEC", "SQLEXEC-NEG", "ROL-NEG-002"} {
		if strings.Contains(string(rawGovJSON), forbidden) {
			t.Fatalf("P1 #06: negative governance event %s falsely matched sales.orders: %s", forbidden, string(rawGovJSON))
		}
	}
	kindCounts := map[string]int{}
	for _, ev := range allGov {
		kindCounts[ev.EventType]++
	}
	if kindCounts[model.DBLifecycleEventSQLChange] != 1 ||
		kindCounts[model.DBLifecycleEventSQLRollout] != 1 ||
		kindCounts[model.DBLifecycleEventMaintenanceExecution] != 1 ||
		kindCounts[model.DBLifecycleEventDisclosurePolicy] != 1 {
		t.Fatalf("P1 #06: expected exactly 1 positive event per kind (zero negatives), got %+v (events=%s)", kindCounts, string(rawGovJSON))
	}
}
