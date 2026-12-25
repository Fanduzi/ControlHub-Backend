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
	"os/exec"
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
	"github.com/fan/controlhub/internal/netprobe"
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
		"${PG_ORDERS_DATA_BYTES}":     "34471936",
		"${PG_ORDERS_INDEX_BYTES}":    "8364032",
		"${PG_ORDERS_LIVE_ROWS}":      "120000",
		"${PG_ORDERS_DEAD_ROWS}":      "110000",
		"${PG_TOTAL_DATA_BYTES}":      "34471936",
		"${PG_TOTAL_INDEX_BYTES}":     "8364032",
	}
	for k, v := range replacements {
		sqlBlock = strings.ReplaceAll(sqlBlock, k, v)
	}
	// Mirror bash unquoted heredoc expansion of \` -> `
	sqlBlock = strings.ReplaceAll(sqlBlock, "\\`", "`")

	// P2 #3 static check: seed.sh must NOT contain silent oversized 158 MiB PG fallbacks.
	if strings.Contains(seedText, "104857600") || strings.Contains(seedText, "58720256") {
		t.Fatalf("P2 #3: %s must not contain hardcoded oversized PG byte fallbacks (104857600 / 58720256)", seedPath)
	}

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
	// P2 #4: No finding in the seeded MySQL profile may report totalBytes > capacityForecast.totalStorageBytes!
	assertNoFindingExceedsInstanceTotal(t, "seeded-mysql", &hp)
	for _, f := range hp.Findings {
		if f.ID == "missing_primary_key:shop_demo.audit_scratch" {
			if _, hasTB := f.Metrics["totalBytes"]; hasTB {
				t.Fatalf("P2 #4: unmeasured synthetic audit_scratch finding must not emit fabricated totalBytes: %+v", f.Metrics)
			}
		}
	}

	pgHP, err := diagSvc.GetHealthProfile(ctx, &admin, pgRes.ID, false)
	if err != nil {
		t.Fatalf("GetHealthProfile on seeded PG: %v", err)
	}
	if pgHP.CapacityForecast.EstimatedDailyGrowthBytes == nil || *pgHP.CapacityForecast.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("expected positive seeded PG daily growth, got %v", pgHP.CapacityForecast.EstimatedDailyGrowthBytes)
	}
	if pgHP.CapacityForecast.DaysUntilThreshold == nil || *pgHP.CapacityForecast.DaysUntilThreshold == 0 {
		t.Fatalf("expected positive seeded PG runway days, got %v", pgHP.CapacityForecast.DaysUntilThreshold)
	}
	assertNoFindingExceedsInstanceTotal(t, "seeded-pg", &pgHP)

	var seededRunway uint32
	if err := db.QueryRow(`SELECT days_until_capacity_threshold FROM db_health_profile_snapshots WHERE resource_id = ? ORDER BY captured_at DESC LIMIT 1`, mysqlRes.ID).Scan(&seededRunway); err != nil || seededRunway == 0 {
		t.Fatalf("expected positive persisted days_until_capacity_threshold, got %d (err=%v)", seededRunway, err)
	}
	// Verify appending 100% live MySQL & PG storage keeps OLS daily growth strictly positive (no cliff drop!).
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

	pgSeries, err := diagRepo.ListTargetStorageSeries(ctx, pgRes.ID, 1, time.Now().UTC().Add(-30*24*time.Hour), 120)
	if err != nil || len(pgSeries) != 5 {
		t.Fatalf("expected 5 seeded PG target storage points, got len=%d err=%v", len(pgSeries), err)
	}
	pgSeriesWithLive := append(pgSeries, model.DBHealthCapacityPoint{
		CapturedAt: time.Now().UTC(),
		TotalBytes: 34471936 + 8364032,
		DataBytes:  34471936,
		IndexBytes: 8364032,
	})
	pgLiveForecast := service.ComputeLinearRegressionCapacityForecast(pgSeriesWithLive, 100)
	if pgLiveForecast.EstimatedDailyGrowthBytes == nil || *pgLiveForecast.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("appending 100%% live PG storage must not cliff-drop daily growth: %+v", pgLiveForecast)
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

	pgLC, err := diagSvc.GetTableLifecycle(ctx, &admin, pgRes.ID, model.DBTableLifecycleQuery{Database: "public", Table: "orders", Days: 30})
	if err != nil {
		t.Fatalf("GetTableLifecycle on seeded PG: %v", err)
	}
	if len(pgLC.SchemaVersions) != 2 || len(pgLC.StorageSummary.Series) != 5 || pgLC.StorageSummary.EstimatedDailyGrowthBytes == nil || *pgLC.StorageSummary.EstimatedDailyGrowthBytes <= 0 {
		t.Fatalf("unexpected seeded PG lifecycle: vers=%d series=%d growth=%v", len(pgLC.SchemaVersions), len(pgLC.StorageSummary.Series), pgLC.StorageSummary.EstimatedDailyGrowthBytes)
	}

	digestSvc := service.NewDBHealthDigestService(mysql.NewDBHealthDigestRepository(db), nil)
	dig, err := digestSvc.Preview(ctx, admin, 24)
	if err != nil {
		t.Fatalf("DBHealthDigestService.Preview: %v", err)
	}
	if dig.HealthProfileSummary.ScoredTargets != 2 || len(dig.TopScoreDrops) < 2 || len(dig.TopCapacityRisks) < 1 {
		t.Fatalf("unexpected seeded digest profile sections: summary=%+v drops=%+v risks=%+v", dig.HealthProfileSummary, dig.TopScoreDrops, dig.TopCapacityRisks)
	}

	// P2 #2: Exercise the actual shipped deploy/demo/seed.sh verification helpers on:
	//   (a) newly inserted fixture series (seeded=1),
	//   (b) immediate repeat run (seeded=0),
	//   (c) preserved flat history after 120 constant live sweeps displace the 5 seeded points (seeded=0 passes, seeded=1 fails),
	//   (d) preserved declining history & invalid inconsistent payloads.
	verifyHelpers := extractSeedSection(t, seedText, "# BEGIN v1.22.1 Health Lifecycle Verification Helpers", "# END v1.22.1 Health Lifecycle Verification Helpers")
	runVerifyHelper := func(fnName, label, seededFlag string, payload []byte) (string, error) {
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", verifyHelpers+"\n"+fmt.Sprintf("%s %q %q", fnName, label, seededFlag))
		cmd.Stdin = bytes.NewReader(payload)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	mysqlHPJSON, _ := json.Marshal(hp)
	pgHPJSON, _ := json.Marshal(pgHP)
	mysqlLCJSON, _ := json.Marshal(lc)
	pgLCJSON, _ := json.Marshal(pgLC)

	for _, tc := range []struct {
		fn      string
		label   string
		seeded  string
		payload []byte
	}{
		{"verify_health_profile_payload", "shop-demo-mysql", "1", mysqlHPJSON},
		{"verify_health_profile_payload", "analytics-demo-pg16", "1", pgHPJSON},
		{"verify_table_lifecycle_payload", "shop-demo-mysql(orders)", "1", mysqlLCJSON},
		{"verify_table_lifecycle_payload", "analytics-demo-pg16(orders)", "1", pgLCJSON},
		{"verify_health_profile_payload", "shop-demo-mysql-repeat", "0", mysqlHPJSON},
		{"verify_health_profile_payload", "analytics-demo-pg16-repeat", "0", pgHPJSON},
		{"verify_table_lifecycle_payload", "shop-demo-mysql-repeat", "0", mysqlLCJSON},
		{"verify_table_lifecycle_payload", "analytics-demo-pg16-repeat", "0", pgLCJSON},
	} {
		if out, err := runVerifyHelper(tc.fn, tc.label, tc.seeded, tc.payload); err != nil {
			t.Fatalf("P2 #2: %s(%s, seeded=%s) unexpectedly failed: %v\n%s", tc.fn, tc.label, tc.seeded, err, out)
		}
	}

	// Simulate an idle demo 4 days after initial seed running 15-minute live sweeps:
	// age the initial seeded rows back by 96h, then record 120 prior constant live target
	// snapshots (displacing the 120-point lookback window) and 301 constant live table size
	// snapshots (displacing the 300-point table window) chronologically after the seed.
	if _, err := db.Exec(`UPDATE db_health_profile_snapshots SET captured_at = captured_at - INTERVAL 96 HOUR WHERE resource_id = ?`, mysqlRes.ID); err != nil {
		t.Fatalf("age seeded health profile snapshots: %v", err)
	}
	if _, err := db.Exec(`UPDATE db_table_size_snapshots SET captured_at = captured_at - INTERVAL 96 HOUR WHERE resource_id = ?`, mysqlRes.ID); err != nil {
		t.Fatalf("age seeded table size snapshots: %v", err)
	}
	const flatTargetBytes = uint64(65536 + 114688)
	const flatOrdersData = uint64(16384)
	const flatOrdersIdx = uint64(49152)
	nowUTC := time.Now().UTC().Truncate(time.Second)
	for i := 120; i >= 1; i-- {
		ts := nowUTC.Add(-time.Duration(i) * 15 * time.Minute)
		tb := flatTargetBytes
		if _, err := diagRepo.RecordHealthProfileSnapshot(ctx, mysqlRes.ID, 1, model.DBHealthProfileSnapshotRow{
			ResourceID:        mysqlRes.ID,
			TargetGeneration:  1,
			Engine:            model.DBDiagEngineMySQL,
			CapturedAt:        ts,
			CapabilityStatus:  model.DBHealthCapAvailable,
			OverallScore:      hp.OverallScore,
			Grade:             hp.Grade,
			PolicyScopeKey:    model.DBHealthPolicyScopeDefault,
			PolicyVersion:     1,
			TotalStorageBytes: &tb,
			Profile: model.DBHealthProfileStoredPayload{
				Dimensions:       hp.Dimensions,
				Checks:           hp.Checks,
				Findings:         []model.DBHealthFinding{},
				CapacityForecast: hp.CapacityForecast,
				WorkloadProfile:  hp.WorkloadProfile,
			},
		}); err != nil {
			t.Fatalf("seed constant live target snapshot %d: %v", i, err)
		}
	}
	flatSeries, err := diagRepo.ListTargetStorageSeries(ctx, mysqlRes.ID, 1, nowUTC.Add(-30*24*time.Hour), 120)
	if err != nil || len(flatSeries) != 120 {
		t.Fatalf("expected 120 constant live target storage points, got len=%d err=%v", len(flatSeries), err)
	}
	flatSeries = append(flatSeries, model.DBHealthCapacityPoint{
		CapturedAt: nowUTC,
		TotalBytes: flatTargetBytes,
		DataBytes:  65536,
		IndexBytes: 114688,
	})
	flatForecast := service.ComputeLinearRegressionCapacityForecast(flatSeries, 100)
	if flatForecast.EstimatedDailyGrowthBytes == nil || *flatForecast.EstimatedDailyGrowthBytes != 0 || flatForecast.DaysUntilThreshold != nil {
		t.Fatalf("expected 0 growth and nil runway on 121 constant live sweeps, got %+v", flatForecast)
	}
	tbNow := flatTargetBytes
	if _, err := diagRepo.RecordHealthProfileSnapshot(ctx, mysqlRes.ID, 1, model.DBHealthProfileSnapshotRow{
		ResourceID:                 mysqlRes.ID,
		TargetGeneration:           1,
		Engine:                     model.DBDiagEngineMySQL,
		CapturedAt:                 nowUTC,
		CapabilityStatus:           model.DBHealthCapAvailable,
		OverallScore:               hp.OverallScore,
		Grade:                      hp.Grade,
		PolicyScopeKey:             model.DBHealthPolicyScopeDefault,
		PolicyVersion:              1,
		TotalStorageBytes:          &tbNow,
		EstimatedDailyGrowthBytes:  flatForecast.EstimatedDailyGrowthBytes,
		DaysUntilCapacityThreshold: flatForecast.DaysUntilThreshold,
		Profile: model.DBHealthProfileStoredPayload{
			Dimensions:       hp.Dimensions,
			Checks:           hp.Checks,
			Findings:         []model.DBHealthFinding{},
			CapacityForecast: flatForecast,
			WorkloadProfile:  hp.WorkloadProfile,
		},
	}); err != nil {
		t.Fatalf("persist latest flat health profile: %v", err)
	}
	for i := 300; i >= 0; i-- {
		ts := nowUTC.Add(-time.Duration(i) * 15 * time.Minute)
		if _, err := diagRepo.RecordTableSizeSnapshotBatch(ctx, mysqlRes.ID, 1, model.DBDiagEngineMySQL, ts, []dbdiag.RawTableSizeSample{
			{DatabaseName: "shop_demo", TableName: "orders", DataBytes: flatOrdersData, IndexBytes: flatOrdersIdx, EstimatedRows: 4},
		}); err != nil {
			t.Fatalf("seed constant live table size %d: %v", i, err)
		}
	}

	// Re-run seed SQL idempotently over the displaced flat history — rows must be preserved cleanly.
	if _, err := multiDB.ExecContext(ctx, sqlBlock); err != nil {
		t.Fatalf("repeat seed SQL over flat live history failed: %v", err)
	}
	flatHPResp, err := diagSvc.GetHealthProfile(ctx, &admin, mysqlRes.ID, false)
	if err != nil {
		t.Fatalf("GetHealthProfile on displaced flat history: %v", err)
	}
	if flatHPResp.CapacityForecast.EstimatedDailyGrowthBytes == nil || *flatHPResp.CapacityForecast.EstimatedDailyGrowthBytes != 0 || flatHPResp.CapacityForecast.DaysUntilThreshold != nil {
		t.Fatalf("expected flat health profile growth=0 runway=nil, got %+v", flatHPResp.CapacityForecast)
	}
	flatLCResp, err := diagSvc.GetTableLifecycle(ctx, &admin, mysqlRes.ID, model.DBTableLifecycleQuery{Database: "shop_demo", Table: "orders", Days: 30})
	if err != nil {
		t.Fatalf("GetTableLifecycle on displaced flat history: %v", err)
	}
	if flatLCResp.StorageSummary.EstimatedDailyGrowthBytes == nil || *flatLCResp.StorageSummary.EstimatedDailyGrowthBytes != 0 {
		t.Fatalf("expected flat table lifecycle growth=0, got %+v", flatLCResp.StorageSummary)
	}

	flatHPJSON, _ := json.Marshal(flatHPResp)
	flatLCJSON, _ := json.Marshal(flatLCResp)
	if out, err := runVerifyHelper("verify_health_profile_payload", "flat-mysql", "0", flatHPJSON); err != nil {
		t.Fatalf("P2 #2: repeat-run verify_health_profile_payload must accept valid flat history: %v\n%s", err, out)
	}
	if _, err := runVerifyHelper("verify_health_profile_payload", "flat-mysql", "1", flatHPJSON); err == nil {
		t.Fatal("P2 #2: fresh-run verify_health_profile_payload must reject flat (zero-growth) history")
	}
	if out, err := runVerifyHelper("verify_table_lifecycle_payload", "flat-mysql-orders", "0", flatLCJSON); err != nil {
		t.Fatalf("P2 #2: repeat-run verify_table_lifecycle_payload must accept valid flat history: %v\n%s", err, out)
	}
	if _, err := runVerifyHelper("verify_table_lifecycle_payload", "flat-mysql-orders", "1", flatLCJSON); err == nil {
		t.Fatal("P2 #2: fresh-run verify_table_lifecycle_payload must reject flat (zero-growth) table history")
	}

	// Verify repeat-run helper accepts valid negative growth with nil runway, and rejects inconsistent non-null runway when growth <= 0.
	decliningHP := flatHPResp
	negGrowth := int64(-2980071)
	decliningHP.CapacityForecast.EstimatedDailyGrowthBytes = &negGrowth
	decliningHP.CapacityForecast.DaysUntilThreshold = nil
	decliningJSON, _ := json.Marshal(&decliningHP)
	if out, err := runVerifyHelper("verify_health_profile_payload", "declining-pg", "0", decliningJSON); err != nil {
		t.Fatalf("P2 #2: repeat-run verify_health_profile_payload must accept declining growth with null runway: %v\n%s", err, out)
	}
	badRunway := uint32(42)
	inconsistentHP := flatHPResp
	inconsistentHP.CapacityForecast.DaysUntilThreshold = &badRunway
	inconsistentJSON, _ := json.Marshal(&inconsistentHP)
	if _, err := runVerifyHelper("verify_health_profile_payload", "bad-flat", "0", inconsistentJSON); err == nil {
		t.Fatal("P2 #2: repeat-run verify_health_profile_payload must reject non-null daysUntilThreshold when growth <= 0")
	}
	oversizedHP := hp
	oversizedHP.Findings = []model.DBHealthFinding{
		{ID: "oversized:test", Code: model.DBHealthFindingMissingPrimaryKey, Metrics: map[string]any{"totalBytes": uint64(134217728)}},
	}
	oversizedJSON, _ := json.Marshal(&oversizedHP)
	if _, err := runVerifyHelper("verify_health_profile_payload", "oversized-finding", "1", oversizedJSON); err == nil {
		t.Fatal("P2 #4: verify_health_profile_payload must reject finding totalBytes > capacityForecast.totalStorageBytes")
	}

	// P2 #3: Exercise the actual shipped deploy/demo/seed.sh live storage measurement helpers
	// across retry-then-succeed, persistent failure, zero/invalid bytes, and conservative target fallback!
	measureHelpers := extractSeedSection(t, seedText, "# BEGIN v1.22.1 Live Storage Measurement Helpers", "# END v1.22.1 Live Storage Measurement Helpers")
	runMeasureBash := func(script string) (string, error) {
		prelude := "warn() { printf '[warn] %s\\n' \"$*\" >&2; }\nexport DEMO_MEASURE_RETRIES=3 DEMO_MEASURE_RETRY_SLEEP=0\n"
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", prelude+measureHelpers+"\n"+script)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// (a) Retry recovers from 2 transient failures (non-zero exit + zero bytes) and returns parsed ints on attempt 3.
	stateFile := filepath.Join(t.TempDir(), "attempt_cnt")
	out, err := runMeasureBash(fmt.Sprintf(`
flaky() {
  local c=0
  if [ -f %q ]; then c="$(cat %q)"; fi
  c=$((c + 1))
  printf '%%s' "$c" > %q
  if [ "$c" -eq 1 ]; then return 1; fi
  if [ "$c" -eq 2 ]; then printf '0\t0\t0\t0\n'; return 0; fi
  printf '34471936 8364032 120000 110000\r\n'
}
measure_table_storage_with_retry "analytics-demo-pg16" "public.orders" flaky
`, stateFile, stateFile, stateFile))
	if err != nil || strings.TrimSpace(out) != "34471936 8364032 120000 110000" {
		t.Fatalf("P2 #3: transient retry must succeed on attempt 3 with exact parsed values, got out=%q err=%v", out, err)
	}

	// (b) Persistent command failure fails loudly naming the affected target (never falls back to 104857600).
	for _, target := range []string{"shop-demo-mysql", "analytics-demo-pg16"} {
		out, err = runMeasureBash(fmt.Sprintf(`fail_cmd() { return 1; }; measure_table_storage_with_retry %q "orders" fail_cmd`, target))
		if err == nil || !strings.Contains(out, target) {
			t.Fatalf("P2 #3: persistent command failure must exit non-zero naming %q, got out=%q err=%v", target, out, err)
		}
		out, err = runMeasureBash(fmt.Sprintf(`zero_cmd() { printf '0\t0\t0\t0\n'; }; measure_table_storage_with_retry %q "orders" zero_cmd`, target))
		if err == nil || !strings.Contains(out, target) {
			t.Fatalf("P2 #3: persistent zero bytes must exit non-zero naming %q, got out=%q err=%v", target, out, err)
		}
		out, err = runMeasureBash(fmt.Sprintf(`bad_cmd() { printf 'ERROR 1142 denied\n'; }; measure_table_storage_with_retry %q "orders" bad_cmd`, target))
		if err == nil || !strings.Contains(out, target) {
			t.Fatalf("P2 #3: invalid output must exit non-zero naming %q, got out=%q err=%v", target, out, err)
		}
	}

	// (c) Target aggregate query fails while table measurement succeeded -> uses verified positive table bytes as conservative lower bound!
	out, err = runMeasureBash(`fail_tot() { return 1; }; res="$(measure_target_storage_with_retry "analytics-demo-pg16" "34471936" "8364032" fail_tot 2>/dev/null)"; printf '%s' "$res"`)
	if err != nil || strings.TrimSpace(out) != "34471936 8364032" {
		t.Fatalf("P2 #3: target total failure must fall back conservatively to verified table bytes, got out=%q err=%v", out, err)
	}
	out, err = runMeasureBash(`small_tot() { printf '0 0\n'; }; res="$(measure_target_storage_with_retry "shop-demo-mysql" "16384" "49152" small_tot 2>/dev/null)"; printf '%s' "$res"`)
	if err != nil || strings.TrimSpace(out) != "16384 49152" {
		t.Fatalf("P2 #3: target total below table bytes must fall back conservatively to verified table bytes, got out=%q err=%v", out, err)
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

func extractSeedSection(t *testing.T, seedText, beginMarker, endMarker string) string {
	t.Helper()
	bi := strings.Index(seedText, beginMarker)
	ei := strings.Index(seedText, endMarker)
	if bi < 0 || ei <= bi {
		t.Fatalf("could not locate seed.sh markers %q .. %q", beginMarker, endMarker)
	}
	return seedText[bi : ei+len(endMarker)]
}

func assertNoFindingExceedsInstanceTotal(t *testing.T, label string, hp *model.DBHealthProfileResponse) {
	t.Helper()
	if hp == nil || hp.CapacityForecast.TotalStorageBytes == nil || *hp.CapacityForecast.TotalStorageBytes == 0 {
		t.Fatalf("%s: expected non-zero capacityForecast.totalStorageBytes, got %+v", label, hp)
	}
	instTotal := *hp.CapacityForecast.TotalStorageBytes
	for _, f := range hp.Findings {
		raw, ok := f.Metrics["totalBytes"]
		if !ok || raw == nil {
			continue
		}
		var tb uint64
		switch v := raw.(type) {
		case float64:
			if v < 0 {
				t.Fatalf("%s: finding %s reported negative totalBytes=%v", label, f.ID, v)
			}
			tb = uint64(v)
		case uint64:
			tb = v
		case int64:
			if v < 0 {
				t.Fatalf("%s: finding %s reported negative totalBytes=%v", label, f.ID, v)
			}
			tb = uint64(v)
		case int:
			if v < 0 {
				t.Fatalf("%s: finding %s reported negative totalBytes=%v", label, f.ID, v)
			}
			tb = uint64(v)
		default:
			t.Fatalf("%s: finding %s unexpected totalBytes type %T (%v)", label, f.ID, raw, raw)
		}
		if tb > instTotal {
			t.Fatalf("%s: finding %s totalBytes (%d) exceeds capacityForecast.totalStorageBytes (%d)", label, f.ID, tb, instTotal)
		}
	}
}

// TestV1220_ShippedChDiagRO_LeastPrivilege_AnchorMatchAndPositiveLiveSweep verifies P1 #1
// end-to-end against real Docker MySQL 8.0 and PostgreSQL 16 using the exact shipped
// least-privilege ch_diag_ro grants from deploy/demo/seed.sh:
//   - Row SELECT on shop_demo.orders, shop_demo_staging.orders, and public.orders is strictly denied.
//   - CollectHealthProfile measures exact non-zero total & orders bytes matching the ch_diag_ro seed anchor.
//   - Appending a real live sweep point after running the extracted seed.sh SQL produces strictly
//     positive daily growth and runway on both MySQL and PostgreSQL without cliff-dropping to zero.
func TestV1220_ShippedChDiagRO_LeastPrivilege_AnchorMatchAndPositiveLiveSweep(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1221_ch_diag_ro_it")

	seedPath := filepath.Join("..", "..", "deploy", "demo", "seed.sh")
	seedRaw, err := os.ReadFile(seedPath)
	if err != nil {
		t.Fatalf("read seed.sh: %v", err)
	}
	seedText := string(seedRaw)

	// Static guard ensuring deploy/demo/seed.sh ships both SHOW VIEW grants and measures via ch_diag_ro.
	for _, needle := range []string{
		"GRANT SHOW VIEW ON shop_demo.* TO 'ch_diag_ro'@'%'",
		"GRANT SHOW VIEW ON shop_demo_staging.* TO 'ch_diag_ro'@'%'",
		"-uch_diag_ro",
		"-U ch_diag_ro",
	} {
		if !strings.Contains(seedText, needle) {
			t.Fatalf("P1 #1: expected %q in %s", needle, seedPath)
		}
	}

	// 1. Provision exact shipped demo MySQL schemas (shop_demo + shop_demo_staging) and exact ch_diag_ro grants.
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

	const roUser = "ch_diag_ro_v1221_shipped"
	const roPass = "ch_diag_ro_v1221_pass"
	mustExec(t, adminDB, `
		DROP DATABASE IF EXISTS shop_demo;
		DROP DATABASE IF EXISTS shop_demo_staging;
		CREATE DATABASE shop_demo CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
		CREATE DATABASE shop_demo_staging CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
	`)
	t.Cleanup(func() {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS shop_demo")
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS shop_demo_staging")
		_, _ = adminDB.Exec(fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%'", roUser))
	})

	mustExec(t, adminDB, fmt.Sprintf(`
		DROP USER IF EXISTS '%s'@'%%';
		CREATE USER '%s'@'%%' IDENTIFIED BY '%s';
		GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%';
		GRANT SELECT ON performance_schema.* TO '%s'@'%%';
		GRANT SHOW VIEW ON shop_demo.* TO '%s'@'%%';
		GRANT SHOW VIEW ON shop_demo_staging.* TO '%s'@'%%';
		FLUSH PRIVILEGES;

		USE shop_demo;
		CREATE TABLE customers (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_code VARCHAR(32) NOT NULL UNIQUE,
			full_name VARCHAR(120) NOT NULL,
			email VARCHAR(191) NOT NULL,
			phone VARCHAR(32) NOT NULL,
			id_card_no VARCHAR(32) NOT NULL DEFAULT '',
			ext_contact_1 VARCHAR(64) NOT NULL DEFAULT '',
			tier ENUM('free','pro','enterprise') NOT NULL DEFAULT 'free',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		) ENGINE=InnoDB;
		CREATE TABLE orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			order_no VARCHAR(32) NOT NULL UNIQUE,
			customer_id BIGINT UNSIGNED NOT NULL,
			status ENUM('pending','paid','shipped','refunded') NOT NULL DEFAULT 'pending',
			total_cents BIGINT NOT NULL,
			discount_cents BIGINT NOT NULL DEFAULT 0,
			currency CHAR(3) NOT NULL DEFAULT 'USD',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			KEY idx_orders_customer (customer_id),
			KEY idx_orders_status_created (status, created_at),
			CONSTRAINT fk_orders_customer FOREIGN KEY (customer_id) REFERENCES customers(id)
		) ENGINE=InnoDB;
		INSERT INTO customers (id, customer_code, full_name, email, phone, id_card_no, ext_contact_1, tier) VALUES
			(1, 'CUST-1001', 'Alice Chen', 'alice.chen@acme.test', '+1-415-555-0101', '310101199001011234', '13800138001', 'enterprise'),
			(2, 'CUST-1002', 'Bob Martinez', 'bob.martinez@acme.test', '+1-415-555-0102', '310101198805125678', '13800138002', 'pro'),
			(3, 'CUST-1003', 'Carol Sato', 'carol.sato@acme.test', '+1-415-555-0103', '310101199311229012', '13800138003', 'free');
		INSERT INTO orders (id, order_no, customer_id, status, total_cents, discount_cents, currency) VALUES
			(101, 'ORD-2026-0001', 1, 'paid', 14900, 1500, 'USD'),
			(102, 'ORD-2026-0002', 2, 'shipped', 8900, 0, 'USD'),
			(103, 'ORD-2026-0003', 1, 'pending', 25900, 2000, 'USD'),
			(104, 'ORD-2026-0004', 3, 'refunded', 4200, 500, 'USD');

		USE shop_demo_staging;
		CREATE TABLE customers (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_code VARCHAR(32) NOT NULL UNIQUE,
			full_name VARCHAR(120) NOT NULL,
			email VARCHAR(191) NOT NULL,
			phone VARCHAR(32) NOT NULL,
			tier ENUM('free','pro','enterprise') NOT NULL DEFAULT 'free',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		) ENGINE=InnoDB;
		CREATE TABLE orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			order_no VARCHAR(32) NOT NULL UNIQUE,
			customer_id BIGINT UNSIGNED NOT NULL,
			status ENUM('pending','paid','shipped','refunded') NOT NULL DEFAULT 'pending',
			total_cents BIGINT NOT NULL,
			legacy_coupon_code VARCHAR(32) NULL,
			currency CHAR(3) NOT NULL DEFAULT 'USD',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			KEY idx_orders_customer (customer_id),
			CONSTRAINT fk_stg_orders_customer FOREIGN KEY (customer_id) REFERENCES customers(id)
		) ENGINE=InnoDB;
		INSERT INTO customers (id, customer_code, full_name, email, phone, tier) VALUES
			(1, 'CUST-1001', 'Alice Chen', 'alice.chen@staging.test', '+1-415-555-0199', 'enterprise');
		INSERT INTO orders (id, order_no, customer_id, status, total_cents, legacy_coupon_code, currency) VALUES
			(101, 'ORD-STG-0001', 1, 'paid', 14900, 'LEGACY10', 'USD');

		ANALYZE TABLE shop_demo.customers, shop_demo.orders, shop_demo_staging.customers, shop_demo_staging.orders;
	`, roUser, roUser, roPass, roUser, roUser, roUser, roUser))

	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split mysql addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)
	roCfg := *dsnCfg
	roCfg.User = roUser
	roCfg.Passwd = roPass
	roCfg.DBName = "performance_schema"
	roCfg.MultiStatements = false
	mysqlRODSN := roCfg.FormatDSN()

	roMySQLDB, err := sql.Open("mysql", mysqlRODSN)
	if err != nil {
		t.Fatalf("open mysql ch_diag_ro: %v", err)
	}
	defer roMySQLDB.Close()

	// Least-privilege check: row SELECT on shop_demo.orders and shop_demo_staging.orders MUST be strictly denied!
	for _, tbl := range []string{"shop_demo.orders", "shop_demo_staging.orders"} {
		var dummy int
		selErr := roMySQLDB.QueryRowContext(ctx, "SELECT id FROM "+tbl+" LIMIT 1").Scan(&dummy)
		if selErr == nil {
			t.Fatalf("P1 #1 least-privilege violation: ch_diag_ro must NOT be able to SELECT rows from %s", tbl)
		}
		if !strings.Contains(strings.ToLower(selErr.Error()), "select command denied") {
			t.Fatalf("expected MySQL SELECT command denied on %s, got: %v", tbl, selErr)
		}
	}

	// Run the exact deploy/demo/seed.sh anchor measurement queries via ch_diag_ro.
	var mysqlOrdData, mysqlOrdIdx, mysqlOrdFree, mysqlOrdRows uint64
	if err := roMySQLDB.QueryRowContext(ctx, `
		SELECT COALESCE(DATA_LENGTH,0), COALESCE(INDEX_LENGTH,0), COALESCE(DATA_FREE,0), COALESCE(TABLE_ROWS,0)
		FROM information_schema.TABLES
		WHERE TABLE_TYPE='BASE TABLE' AND TABLE_SCHEMA='shop_demo' AND TABLE_NAME='orders'
		LIMIT 1
	`).Scan(&mysqlOrdData, &mysqlOrdIdx, &mysqlOrdFree, &mysqlOrdRows); err != nil {
		t.Fatalf("ch_diag_ro orders anchor query failed: %v", err)
	}
	var mysqlTotData, mysqlTotIdx uint64
	if err := roMySQLDB.QueryRowContext(ctx, `
		SELECT CAST(COALESCE(SUM(COALESCE(DATA_LENGTH,0)),0) AS UNSIGNED),
		       CAST(COALESCE(SUM(COALESCE(INDEX_LENGTH,0)),0) AS UNSIGNED)
		FROM information_schema.TABLES
		WHERE TABLE_TYPE='BASE TABLE'
		  AND TABLE_SCHEMA NOT IN ('mysql','information_schema','performance_schema','sys','metrics_schema')
	`).Scan(&mysqlTotData, &mysqlTotIdx); err != nil {
		t.Fatalf("ch_diag_ro total anchor query failed: %v", err)
	}
	if mysqlOrdData+mysqlOrdIdx < 1024 || mysqlTotData+mysqlTotIdx < mysqlOrdData+mysqlOrdIdx {
		t.Fatalf("invalid MySQL ch_diag_ro anchor bytes: orders=%d+%d total=%d+%d", mysqlOrdData, mysqlOrdIdx, mysqlTotData, mysqlTotIdx)
	}

	// Verify MySQLCollector.CollectHealthProfile using the exact shipped ch_diag_ro grants matches the anchor!
	dsnPolicy := dbdiag.DSNPolicy{
		IsProduction: false,
		SSRF: netprobe.SSRFPolicy{
			AllowPrivate:          true,
			AllowLoopbackForTests: true,
		},
	}
	mysqlRaw, err := dbdiag.NewMySQLCollector().CollectHealthProfile(ctx, mysqlRODSN, dsnPolicy, dbdiag.TargetPin{Host: dsnHost, Port: dsnPort})
	if err != nil {
		t.Fatalf("MySQLCollector.CollectHealthProfile as ch_diag_ro failed: %v", err)
	}
	if mysqlRaw.TotalUserStorage == nil ||
		mysqlRaw.TotalUserStorage.DataBytes != mysqlTotData ||
		mysqlRaw.TotalUserStorage.IndexBytes != mysqlTotIdx ||
		mysqlRaw.TotalUserStorage.TotalBytes != mysqlTotData+mysqlTotIdx {
		t.Fatalf("P1 #1: CollectHealthProfile TotalUserStorage (%+v) != ch_diag_ro anchor (%d + %d)", mysqlRaw.TotalUserStorage, mysqlTotData, mysqlTotIdx)
	}
	foundMySQLOrders := false
	for _, ts := range mysqlRaw.TableSizes {
		if ts.DatabaseName == "shop_demo" && ts.TableName == "orders" {
			foundMySQLOrders = true
			if ts.DataBytes != mysqlOrdData || ts.IndexBytes != mysqlOrdIdx {
				t.Fatalf("P1 #1: CollectHealthProfile shop_demo.orders (%d+%d) != ch_diag_ro anchor (%d+%d)", ts.DataBytes, ts.IndexBytes, mysqlOrdData, mysqlOrdIdx)
			}
		}
	}
	if !foundMySQLOrders {
		t.Fatalf("P1 #1: CollectHealthProfile as ch_diag_ro missed shop_demo.orders: %+v", mysqlRaw.TableSizes)
	}
	foundMySQLDDL := false
	for _, sc := range mysqlRaw.SchemaCaptures {
		if sc.DatabaseName == "shop_demo" && sc.TableName == "orders" && strings.Contains(sc.RawDDL, "CREATE TABLE") {
			foundMySQLDDL = true
		}
	}
	if !foundMySQLDDL {
		t.Fatalf("P1 #1: SHOW VIEW grant should allow SHOW CREATE TABLE capture for shop_demo.orders, got %+v", mysqlRaw.SchemaCaptures)
	}

	// 2. Boot real PostgreSQL 16 Testcontainer with exact shipped ch_diag_ro grants (NO row SELECT on public.orders!).
	pgStartCtx, pgStartCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer pgStartCancel()
	pgContainer, err := pgc.Run(pgStartCtx, "postgres:16-alpine",
		pgc.WithDatabase("analytics_demo"),
		pgc.WithUsername("postgres"),
		pgc.WithPassword("pg_v1221_super"),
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
	pgAdminDSN := fmt.Sprintf("postgres://postgres:pg_v1221_super@%s:%d/analytics_demo?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgAdminConn.Close(context.Background()) }()

	for _, stmt := range []string{
		`CREATE ROLE ch_diag_ro LOGIN PASSWORD 'ch_diag_ro_v1221' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT CONNECT ON DATABASE analytics_demo TO ch_diag_ro`,
		`GRANT USAGE ON SCHEMA public TO ch_diag_ro`,
		`GRANT pg_monitor TO ch_diag_ro`,
		`CREATE TABLE public.orders (
			id BIGSERIAL PRIMARY KEY,
			order_no TEXT NOT NULL,
			region TEXT NOT NULL,
			status TEXT NOT NULL,
			amount_cents BIGINT NOT NULL,
			promo_code TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`ALTER TABLE public.orders SET (autovacuum_enabled = false)`,
		`CREATE INDEX idx_orders_region_status ON public.orders (region, status)`,
		`CREATE INDEX idx_orders_unused_promo ON public.orders (promo_code)`,
		`INSERT INTO public.orders (order_no, region, status, amount_cents, promo_code)
		 SELECT 'PG-ORD-' || g::text, (ARRAY['us-east','eu-west','ap-sg'])[1 + (g % 3)], 'paid', 1000 + g, 'PROMO-' || (g % 25)
		 FROM generate_series(1, 20000) AS g`,
		`UPDATE public.orders SET status = 'settled', amount_cents = amount_cents + 100 WHERE id <= 18000`,
		`ANALYZE public.orders`,
	} {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	pgRODSN := fmt.Sprintf("postgres://ch_diag_ro:ch_diag_ro_v1221@%s:%d/analytics_demo?sslmode=disable", pgHost, pgPort)
	pgROConn, err := pgx.Connect(ctx, pgRODSN)
	if err != nil {
		t.Fatalf("connect pg ch_diag_ro: %v", err)
	}
	defer func() { _ = pgROConn.Close(context.Background()) }()

	var pgDummy int64
	if selErr := pgROConn.QueryRow(ctx, `SELECT id FROM public.orders LIMIT 1`).Scan(&pgDummy); selErr == nil {
		t.Fatal("least-privilege violation: PG ch_diag_ro must NOT be able to SELECT rows from public.orders")
	}

	var pgOrdData, pgOrdIdx, pgOrdLive, pgOrdDead uint64
	if err := pgROConn.QueryRow(ctx, `
		SELECT GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid),0),0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid),0),0)::bigint,
		       GREATEST(COALESCE(s.n_live_tup,0),0)::bigint,
		       GREATEST(COALESCE(s.n_dead_tup,0),0)::bigint
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_stat_user_tables s ON s.relid = c.oid
		WHERE c.relkind IN ('r','p') AND n.nspname = 'public' AND c.relname = 'orders'
		LIMIT 1
	`).Scan(&pgOrdData, &pgOrdIdx, &pgOrdLive, &pgOrdDead); err != nil {
		t.Fatalf("pg ch_diag_ro orders anchor query failed: %v", err)
	}
	var pgTotData, pgTotIdx uint64
	if err := pgROConn.QueryRow(ctx, `
		SELECT GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid),0),0)),0),0)::bigint,
		       GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid),0),0)),0),0)::bigint
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','m')
		  AND n.nspname NOT IN ('pg_catalog','information_schema')
		  AND NOT pg_catalog.starts_with(n.nspname,'pg_toast')
		  AND NOT pg_catalog.starts_with(n.nspname,'pg_temp')
	`).Scan(&pgTotData, &pgTotIdx); err != nil {
		t.Fatalf("pg ch_diag_ro total anchor query failed: %v", err)
	}

	pgRaw, err := dbdiag.NewPGCollector().CollectHealthProfile(ctx, pgRODSN, dsnPolicy, dbdiag.TargetPin{Host: pgHost, Port: pgPort})
	if err != nil {
		t.Fatalf("PGCollector.CollectHealthProfile as ch_diag_ro failed: %v", err)
	}
	if pgRaw.TotalUserStorage == nil ||
		pgRaw.TotalUserStorage.DataBytes != pgTotData ||
		pgRaw.TotalUserStorage.IndexBytes != pgTotIdx ||
		pgRaw.TotalUserStorage.TotalBytes != pgTotData+pgTotIdx {
		t.Fatalf("PG CollectHealthProfile TotalUserStorage (%+v) != ch_diag_ro anchor (%d + %d)", pgRaw.TotalUserStorage, pgTotData, pgTotIdx)
	}

	// 3. Boot ControlHub API router, bind both live targets via ch_diag_ro, run the exact seed.sh SQL
	// with the measured ch_diag_ro anchors, and execute live refresh sweeps!
	adminEmail := "v1221-shipped-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")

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
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "analytics-demo-pg16", DisplayName: "Analytics Demo PG 16", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg res: %v", err)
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

	createCredAndBind := func(name, engine, dsn string, resID uint64) {
		t.Helper()
		credRaw, _ := json.Marshal(map[string]any{"name": name, "engine": engine, "credentialKind": "diagnostic_ro", "dsn": dsn})
		cReq := httptest.NewRequest(http.MethodPost, "/admin/db-diagnostic-credentials", bytes.NewReader(credRaw))
		cReq.Header.Set("Authorization", "Bearer "+adminToken)
		cReq.Header.Set("Content-Type", "application/json")
		cRec := httptest.NewRecorder()
		router.ServeHTTP(cRec, cReq)
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create cred %s => %d %s", name, cRec.Code, cRec.Body.String())
		}
		var cred model.DBDiagCredential
		_ = json.Unmarshal(cRec.Body.Bytes(), &cred)

		tRaw, _ := json.Marshal(map[string]any{"resourceId": resID, "engine": engine, "diagCredentialId": cred.ID, "enabled": true})
		tReq := httptest.NewRequest(http.MethodPost, "/admin/db-diagnostic-targets", bytes.NewReader(tRaw))
		tReq.Header.Set("Authorization", "Bearer "+adminToken)
		tReq.Header.Set("Content-Type", "application/json")
		tRec := httptest.NewRecorder()
		router.ServeHTTP(tRec, tReq)
		if tRec.Code != http.StatusCreated {
			t.Fatalf("bind target %d => %d %s", resID, tRec.Code, tRec.Body.String())
		}
	}
	createCredAndBind("demo-mysql-diag-ro", "mysql", mysqlRODSN, mysqlRes.ID)
	createCredAndBind("demo-pg-diag-ro", "postgresql", pgRODSN, pgRes.ID)

	// Extract and run the exact deploy/demo/seed.sh v1.22.0/v1.22.1 SQL with our measured ch_diag_ro values.
	section := extractSeedSection(t, seedText, "# BEGIN v1.22.0 Health Profile & Table Lifecycle SQL", "# END v1.22.0 Health Profile & Table Lifecycle SQL")
	sqlStart := strings.Index(section, "<<SQL\n")
	sqlEnd := strings.LastIndex(section, "\nSQL")
	if sqlStart < 0 || sqlEnd <= sqlStart {
		t.Fatalf("could not extract <<SQL heredoc from %s", seedPath)
	}
	sqlBlock := section[sqlStart+len("<<SQL\n") : sqlEnd]
	for k, v := range map[string]string{
		"${RES_MYSQL_SHOP}":           strconv.FormatUint(mysqlRes.ID, 10),
		"${RES_PG_ANALYTICS}":         strconv.FormatUint(pgRes.ID, 10),
		"${MYSQL_ORDERS_DATA_BYTES}":  strconv.FormatUint(mysqlOrdData, 10),
		"${MYSQL_ORDERS_INDEX_BYTES}": strconv.FormatUint(mysqlOrdIdx, 10),
		"${MYSQL_ORDERS_FREE_BYTES}":  strconv.FormatUint(mysqlOrdFree, 10),
		"${MYSQL_ORDERS_ROWS}":        strconv.FormatUint(mysqlOrdRows, 10),
		"${MYSQL_TOTAL_DATA_BYTES}":   strconv.FormatUint(mysqlTotData, 10),
		"${MYSQL_TOTAL_INDEX_BYTES}":  strconv.FormatUint(mysqlTotIdx, 10),
		"${PG_ORDERS_DATA_BYTES}":     strconv.FormatUint(pgOrdData, 10),
		"${PG_ORDERS_INDEX_BYTES}":    strconv.FormatUint(pgOrdIdx, 10),
		"${PG_ORDERS_LIVE_ROWS}":      strconv.FormatUint(pgOrdLive, 10),
		"${PG_ORDERS_DEAD_ROWS}":      strconv.FormatUint(pgOrdDead, 10),
		"${PG_TOTAL_DATA_BYTES}":      strconv.FormatUint(pgTotData, 10),
		"${PG_TOTAL_INDEX_BYTES}":     strconv.FormatUint(pgTotIdx, 10),
	} {
		sqlBlock = strings.ReplaceAll(sqlBlock, k, v)
	}
	sqlBlock = strings.ReplaceAll(sqlBlock, "\\`", "`")

	multiCfg := *dsnCfg
	multiCfg.DBName = "ch_v1221_ch_diag_ro_it"
	multiCfg.MultiStatements = true
	multiDB, err := sql.Open("mysql", multiCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open multiStatements db: %v", err)
	}
	defer multiDB.Close()
	if _, err := multiDB.ExecContext(ctx, sqlBlock); err != nil {
		t.Fatalf("seed.sh SQL with live ch_diag_ro anchors failed: %v", err)
	}

	// Trigger real live health-profile refresh sweeps using ch_diag_ro on BOTH MySQL & PG!
	for _, tc := range []struct {
		label         string
		resID         uint64
		database      string
		table         string
		expectedTotal uint64
	}{
		{"shop-demo-mysql", mysqlRes.ID, "shop_demo", "orders", mysqlTotData + mysqlTotIdx},
		{"analytics-demo-pg16", pgRes.ID, "public", "orders", pgTotData + pgTotIdx},
	} {
		hpReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/health-profile?refresh=true", tc.resID), nil)
		hpReq.Header.Set("Authorization", "Bearer "+adminToken)
		hpRec := httptest.NewRecorder()
		router.ServeHTTP(hpRec, hpReq)
		if hpRec.Code != http.StatusOK {
			t.Fatalf("%s live refresh GET health-profile => %d %s", tc.label, hpRec.Code, hpRec.Body.String())
		}
		var liveHP model.DBHealthProfileResponse
		if err := json.Unmarshal(hpRec.Body.Bytes(), &liveHP); err != nil {
			t.Fatalf("%s decode live health profile: %v", tc.label, err)
		}
		if liveHP.CapacityForecast.TotalStorageBytes == nil || *liveHP.CapacityForecast.TotalStorageBytes != tc.expectedTotal {
			t.Fatalf("P1 #1 (%s): post-sweep totalStorageBytes=%v, expected live ch_diag_ro total=%d (never 0!)", tc.label, liveHP.CapacityForecast.TotalStorageBytes, tc.expectedTotal)
		}
		if liveHP.CapacityForecast.EstimatedDailyGrowthBytes == nil || *liveHP.CapacityForecast.EstimatedDailyGrowthBytes <= 0 {
			t.Fatalf("P1 #1 (%s): post-sweep daily growth must stay strictly positive, got %+v", tc.label, liveHP.CapacityForecast)
		}
		if liveHP.CapacityForecast.DaysUntilThreshold == nil || *liveHP.CapacityForecast.DaysUntilThreshold == 0 {
			t.Fatalf("P1 #1 (%s): post-sweep daysUntilThreshold must stay strictly positive, got %+v", tc.label, liveHP.CapacityForecast)
		}
		assertNoFindingExceedsInstanceTotal(t, tc.label+"-live-sweep", &liveHP)

		lcReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=%s&table=%s&days=30", tc.resID, tc.database, tc.table), nil)
		lcReq.Header.Set("Authorization", "Bearer "+adminToken)
		lcRec := httptest.NewRecorder()
		router.ServeHTTP(lcRec, lcReq)
		if lcRec.Code != http.StatusOK {
			t.Fatalf("%s post-sweep GET lifecycle => %d %s", tc.label, lcRec.Code, lcRec.Body.String())
		}
		var liveLC model.DBTableLifecycleResponse
		if err := json.Unmarshal(lcRec.Body.Bytes(), &liveLC); err != nil {
			t.Fatalf("%s decode live lifecycle: %v", tc.label, err)
		}
		if len(liveLC.StorageSummary.Series) != 6 {
			t.Fatalf("P1 #1 (%s): expected 6 table size points (5 seeded + 1 live ch_diag_ro sweep), got %d", tc.label, len(liveLC.StorageSummary.Series))
		}
		if liveLC.StorageSummary.EstimatedDailyGrowthBytes == nil || *liveLC.StorageSummary.EstimatedDailyGrowthBytes <= 0 {
			t.Fatalf("P1 #1 (%s): post-sweep table daily growth must stay strictly positive, got %+v", tc.label, liveLC.StorageSummary)
		}
	}
}
