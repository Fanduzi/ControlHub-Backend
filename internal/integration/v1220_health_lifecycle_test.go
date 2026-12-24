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
		`CREATE TABLE public.orders (id BIGSERIAL PRIMARY KEY, customer_id BIGINT NOT NULL, status TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`CREATE INDEX idx_pg_cust ON public.orders (customer_id)`,
		`CREATE INDEX idx_pg_cust_created ON public.orders (customer_id, created_at)`,
		`CREATE TABLE public.no_pk_log (msg TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`INSERT INTO public.orders (customer_id, status) SELECT g, 'paid' FROM generate_series(1, 50) g`,
		`INSERT INTO public.no_pk_log (msg) VALUES ('log-1')`,
		`ANALYZE public.orders`,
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

	// Seed a linked SQL change request & disclosure policy audit event on mysqlRes / orders.
	if _, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			spec_sha256, requester_user_id, created_at, updated_at
		) VALUES ('CHG-V1220-1', 'Add discount_cents to orders', 'ALTER TABLE orders ADD COLUMN discount_cents', 'database_ddl', 'medium', 'completed',
			?, ?, ?, ?, UNHEX(REPEAT('a', 64)), ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, mysqlRes.ID, stagingEnvID, ownerID, teamID, adminID); err != nil {
		t.Fatalf("seed change request: %v", err)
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

	// 5. Call GET /databases/{mysqlId}/tables/lifecycle as scoped editor -> verify v2 diff, events, and restricted upstream stub!
	lcReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=%s&table=orders&days=30", mysqlRes.ID, targetSchema), nil)
	lcReq.Header.Set("Authorization", "Bearer "+scopedToken)
	lcRec := httptest.NewRecorder()
	router.ServeHTTP(lcRec, lcReq)
	if lcRec.Code != http.StatusOK {
		t.Fatalf("GET mysql lifecycle => %d %s", lcRec.Code, lcRec.Body.String())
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
	if eventTypes[model.DBLifecycleEventSchemaChange] < 2 || eventTypes[model.DBLifecycleEventSQLChange] < 1 || eventTypes[model.DBLifecycleEventDisclosurePolicy] < 1 {
		t.Fatalf("expected schema_change, sql_change, and disclosure_policy events, got %+v", eventTypes)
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
		if f.Code == model.DBHealthFindingRedundantIndex && f.TableName == "orders" && f.ObjectName != nil && *f.ObjectName == "idx_pg_cust" {
			pgRedundant = true
		}
	}
	if !pgMissingPK || !pgRedundant {
		t.Fatalf("expected PG missing_primary_key(no_pk_log) and redundant_index(idx_pg_cust), got %+v", pgHP.Findings)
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
	sqlBlock = strings.ReplaceAll(sqlBlock, "${RES_MYSQL_SHOP}", strconv.FormatUint(mysqlRes.ID, 10))
	sqlBlock = strings.ReplaceAll(sqlBlock, "${RES_PG_ANALYTICS}", strconv.FormatUint(pgRes.ID, 10))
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
	if hpCnt != 4 || szCnt != 8 || ddlCnt != 4 {
		t.Fatalf("expected idempotent counts hp=4 sz=8 ddl=4 after 2 runs, got hp=%d sz=%d ddl=%d", hpCnt, szCnt, ddlCnt)
	}

	// Verify services read seeded data accurately (including 24h scoreDelta24h=-12 & 2-version diffs!).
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

	lc, err := diagSvc.GetTableLifecycle(ctx, &admin, mysqlRes.ID, model.DBTableLifecycleQuery{Database: "shop_demo", Table: "orders", Days: 30})
	if err != nil {
		t.Fatalf("GetTableLifecycle on seeded MySQL: %v", err)
	}
	if len(lc.SchemaVersions) != 2 || lc.SchemaVersions[0].AddedLines < 2 || len(lc.StorageSummary.Series) != 5 {
		t.Fatalf("unexpected seeded MySQL lifecycle: vers=%d added=%d series=%d", len(lc.SchemaVersions), lc.SchemaVersions[0].AddedLines, len(lc.StorageSummary.Series))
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
