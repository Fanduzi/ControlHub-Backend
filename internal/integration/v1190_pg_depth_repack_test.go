//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/migrations"
)

func TestV1190_Migration00072RollbackGuard(t *testing.T) {
	const guardSchema = "ch_v1190_migration_72_guard"
	admin := setupTestDB(t)
	dropDatabase(t, admin, guardSchema)
	createDatabase(t, admin, guardSchema)
	t.Cleanup(func() { dropDatabase(t, admin, guardSchema) })

	guardDB := openNamedTestDB(t, guardSchema)
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	// Pin strictly to 72 so future migrations 00073+ cannot interfere.
	if err := goose.UpTo(guardDB, ".", 72); err != nil {
		t.Fatalf("goose.UpTo(72): %v", err)
	}
	assertUpgradeSchemaVersion(t, guardDB, 72)

	assertPGRepackCheckPresent := func(wantPresent bool) {
		t.Helper()
		for _, chk := range []struct{ tbl, name string }{
			{"change_sql_execution_plans", "chk_csep_mode"},
			{"change_sql_executions", "chk_cse_mode"},
			{"sql_rollout_pipeline_stage_targets", "chk_srpst_exec_mode"},
			{"sql_rollout_run_targets", "chk_srrt_exec_mode"},
		} {
			var clause string
			if err := guardDB.QueryRow(`
				SELECT cc.CHECK_CLAUSE
				FROM information_schema.CHECK_CONSTRAINTS cc
				JOIN information_schema.TABLE_CONSTRAINTS tc
				  ON tc.CONSTRAINT_SCHEMA = cc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = cc.CONSTRAINT_NAME
				WHERE tc.TABLE_SCHEMA = DATABASE() AND tc.TABLE_NAME = ? AND tc.CONSTRAINT_NAME = ?
			`, chk.tbl, chk.name).Scan(&clause); err != nil {
				t.Fatalf("lookup check %s.%s: %v", chk.tbl, chk.name, err)
			}
			got := strings.Contains(clause, "pg_repack")
			if got != wantPresent {
				t.Fatalf("%s.%s has pg_repack=%v (clause=%q), want %v", chk.tbl, chk.name, got, clause, wantPresent)
			}
		}
	}
	assertPGRepackCheckPresent(true)

	// Seed baseline entities for all 6 guard branches.
	now := time.Now().UTC().Truncate(time.Millisecond)
	adminID := insertAuthzTestUser(t, guardDB, "v1190-guard-admin@example.com", "admin")

	var envID, ownerID uint64
	if err := guardDB.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("lookup env: %v", err)
	}
	if err := guardDB.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(guardDB)
	pgRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
		Name: "v1190-guard-pg", DisplayName: "v1190 Guard PG", EnvironmentID: envID, OwnerID: ownerID,
		LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}

	resTeam, err := guardDB.Exec(`INSERT INTO teams (name, slug, description, created_at, updated_at) VALUES ('v1190-guard-team', 'v1190-guard-team', '', ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID, _ := resTeam.LastInsertId()

	// 1. Execution credential authorizing pg_repack.
	resCred, err := guardDB.Exec(`
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1190-pg-cred', ?, 'postgresql', '10.0.0.10', 5432,
		          '["orders_pg"]', '["pg_repack"]', 1000,
		          ?, 'sealed', 'k1', 1, 1, 1, ?, ?, ?, ?)
	`, pgRes.ID, strings.Repeat("1", 32), adminID, now, now, now)
	if err != nil {
		t.Fatalf("insert exec cred: %v", err)
	}
	credID, _ := resCred.LastInsertId()

	// 2. DDL runner authorizing pg_repack.
	if _, err := guardDB.Exec(`
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			pinned_image_digest, status, version, created_by_user_id, created_at, updated_at
		) VALUES ('v1190-pg-runner', 'rk_v1190_test', ?, '[]', '["pg_repack"]', '', 'active', 1, ?, ?, ?)
	`, strings.Repeat("2", 64), adminID, now, now); err != nil {
		t.Fatalf("insert ddl runner: %v", err)
	}

	// 3. Rollout pipeline + stage + stage target with pg_repack.
	resPipe, err := guardDB.Exec(`
		INSERT INTO sql_rollout_pipelines (name, description, owning_team_id, enabled, version, created_by_user_id, created_at, updated_at)
		VALUES ('v1190-pipe', '', ?, 1, 1, ?, ?, ?)
	`, teamID, adminID, now, now)
	if err != nil {
		t.Fatalf("insert pipeline: %v", err)
	}
	pipeID, _ := resPipe.LastInsertId()
	resStage, err := guardDB.Exec(`
		INSERT INTO sql_rollout_pipeline_stages (pipeline_id, stage_ordinal, name, stage_mode, require_stage_approval, created_at)
		VALUES (?, 1, 'stg', 'sequential', 1, ?)
	`, pipeID, now)
	if err != nil {
		t.Fatalf("insert stage: %v", err)
	}
	stageID, _ := resStage.LastInsertId()
	if _, err := guardDB.Exec(`
		INSERT INTO sql_rollout_pipeline_stage_targets (
			stage_id, target_ordinal, target_resource_id, database_name, schema_name,
			canonical_db_key, exec_credential_id, execution_mode, created_at
		) VALUES (?, 1, ?, 'orders_pg', 'public', 'orders_pg', ?, 'pg_repack', ?)
	`, stageID, pgRes.ID, credID, now); err != nil {
		t.Fatalf("insert stage target: %v", err)
	}

	// 4. Change request + precheck + plan + execution + rollout run target with pg_repack.
	resCR, err := guardDB.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			scope_environment_id, requester_user_id, spec_sha256, version, created_at, updated_at
		) VALUES ('CHG-V1190-1', 'Repack orders', 'Online repack', 'database_ddl', 'managed_sql', 'medium', 'approved',
		          ?, ?, UNHEX(?), 1, ?, ?)
	`, envID, adminID, strings.Repeat("a", 64), now, now)
	if err != nil {
		t.Fatalf("insert change_request: %v", err)
	}
	crID, _ := resCR.LastInsertId()

	resPre, err := guardDB.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings, findings_truncated,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, ?, 'postgresql', ?, 'staging', 'orders_pg', 'public',
		          'pg_repack --table "public"."orders"', ?, 1, 'medium', 0, 0,
		          '[]', 'not_requested', ?, ?)
	`, crID, strings.Repeat("a", 64), pgRes.ID, strings.Repeat("b", 64), adminID, now)
	if err != nil {
		t.Fatalf("insert precheck: %v", err)
	}
	preID, _ := resPre.LastInsertId()

	resPlan, err := guardDB.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version,
			execution_mode, rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, ?, ?, ?,
		          'postgresql', 'postgresql', '16.4', ?, 'staging',
		          'orders_pg', 'public', ?, 1,
		          'pg_repack', '[]', '{}', ?, ?)
	`, crID, preID, strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), pgRes.ID, credID, adminID, now)
	if err != nil {
		t.Fatalf("insert plan: %v", err)
	}
	planID, _ := resPlan.LastInsertId()

	if _, err := guardDB.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, created_at, updated_at
		) VALUES ('SQLEXEC-V1190-1', ?, ?, ?, ?,
		          'orders_pg', 'queued', ?, 1,
		          'postgresql', 'pg_repack', ?, ?, ?)
	`, crID, planID, preID, pgRes.ID, credID, adminID, now, now); err != nil {
		t.Fatalf("insert execution: %v", err)
	}

	resRun, err := guardDB.Exec(`
		INSERT INTO sql_rollout_runs (
			run_key, pipeline_id, owning_team_id, title, description, change_type, risk_level,
			sql_text, sql_sha256, source_kind, status, current_stage_ordinal, stage_count,
			created_by_user_id, version, created_at, updated_at
		) VALUES ('ROL-V1190-1', ?, ?, 'Repack rollout', '', 'database_ddl', 'medium',
		          'pg_repack --table "public"."orders"', ?, 'manual', 'draft', 1, 1,
		          ?, 1, ?, ?)
	`, pipeID, teamID, strings.Repeat("b", 64), adminID, now, now)
	if err != nil {
		t.Fatalf("insert rollout run: %v", err)
	}
	runID, _ := resRun.LastInsertId()

	if _, err := guardDB.Exec(`
		INSERT INTO sql_rollout_run_targets (
			rollout_run_id, stage_ordinal, stage_name, stage_mode, target_ordinal,
			target_resource_id, database_name, schema_name, canonical_db_key,
			exec_credential_id, execution_mode, change_request_id, created_at, updated_at
		) VALUES (?, 1, 'stg', 'sequential', 1,
		          ?, 'orders_pg', 'public', 'orders_pg',
		          ?, 'pg_repack', ?, ?, ?)
	`, runID, pgRes.ID, credID, crID, now, now); err != nil {
		t.Fatalf("insert rollout run target: %v", err)
	}

	// Verify guard_v119_down() blocks DownTo(71) for each of the 6 guarded tables one by one.
	guardSteps := []struct {
		name     string
		wantText string
		clearSQL string
	}{
		{"change_sql_executions", "change_sql_executions", `DELETE FROM change_sql_executions WHERE execution_mode = 'pg_repack'`},
		{"change_sql_execution_plans", "change_sql_execution_plans", `DELETE FROM change_sql_execution_plans WHERE execution_mode = 'pg_repack'`},
		{"sql_rollout_run_targets", "sql_rollout_run_targets", `DELETE FROM sql_rollout_run_targets WHERE execution_mode = 'pg_repack'`},
		{"sql_rollout_pipeline_stage_targets", "sql_rollout_pipeline_stage_targets", `DELETE FROM sql_rollout_pipeline_stage_targets WHERE execution_mode = 'pg_repack'`},
		{"db_ddl_runners", "db_ddl_runners", `DELETE FROM db_ddl_runners WHERE runner_key = 'rk_v1190_test'`},
		{"db_execution_credentials", "db_execution_credentials", `UPDATE db_execution_credentials SET allowed_modes_json = '["pg_safe_ddl"]' WHERE id = ` + strconv.FormatInt(credID, 10)},
	}
	for _, step := range guardSteps {
		err := goose.DownTo(guardDB, ".", 71)
		if err == nil || !strings.Contains(err.Error(), step.wantText) {
			t.Fatalf("guard step %s: expected DownTo(71) refusal mentioning %q, got: %v", step.name, step.wantText, err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 72)
		if _, err := guardDB.Exec(step.clearSQL); err != nil {
			t.Fatalf("clear step %s: %v", step.name, err)
		}
	}

	// Now that all pg_repack references are cleared (legacy pg_safe_ddl credential remains), 72 -> 71 -> 72 succeeds!
	if err := goose.DownTo(guardDB, ".", 71); err != nil {
		t.Fatalf("clean goose.DownTo(71): %v", err)
	}
	assertUpgradeSchemaVersion(t, guardDB, 71)
	assertPGRepackCheckPresent(false)

	if err := goose.UpTo(guardDB, ".", 72); err != nil {
		t.Fatalf("goose.UpTo(72) re-up: %v", err)
	}
	assertUpgradeSchemaVersion(t, guardDB, 72)
	assertPGRepackCheckPresent(true)
}

func TestV1190_PostgreSQL16_DepthDiagnosticsAdvisorAndRepackPrecheck(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("depthpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_v1190_secret"),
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
		_ = container.Terminate(stopCtx)
	})

	pgHost, err := container.Host(startCtx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	pgMapped, err := container.MappedPort(startCtx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMapped.Port())

	adminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_v1190_secret@%s:%d/depthpg?sslmode=disable", pgHost, pgPort)
	adminConn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = adminConn.Close(ctx) }()

	setupSQL := []string{
		`CREATE ROLE diag_ro LOGIN PASSWORD 'diag_ro_v1190_pw' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_read_all_stats TO diag_ro`,
		`CREATE ROLE diag_no_stats LOGIN PASSWORD 'diag_no_stats_v1190_pw' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`CREATE TABLE public.orders_pk (
			id BIGINT PRIMARY KEY,
			payload TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.orders_pk (id, payload)
		 SELECT g, repeat('x', 80) FROM generate_series(1, 20000) AS g`,
		`ANALYZE public.orders_pk`,
		`DELETE FROM public.orders_pk WHERE id > 10000`,
		`REVOKE ALL ON public.orders_pk FROM PUBLIC`,

		`CREATE TABLE public.orders_uk (
			order_code TEXT NOT NULL,
			payload TEXT NOT NULL,
			CONSTRAINT uk_orders_code UNIQUE (order_code)
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.orders_uk (order_code, payload)
		 SELECT 'ORD-' || g, 'v' FROM generate_series(1, 500) AS g`,
		`ANALYZE public.orders_uk`,
		`REVOKE ALL ON public.orders_uk FROM PUBLIC`,

		`CREATE TABLE public.orders_heap (
			note TEXT
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.orders_heap (note)
		 SELECT 'h-' || g FROM generate_series(1, 500) AS g`,
		`ANALYZE public.orders_heap`,
		`REVOKE ALL ON public.orders_heap FROM PUBLIC`,

		`CREATE TABLE public."orders" (
			id BIGINT PRIMARY KEY
		)`,
		`CREATE TABLE public."orders " (
			note TEXT
		)`,
	}
	for _, stmt := range setupSQL {
		if _, err := adminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	// Generate real MultiXact activity via concurrent FOR KEY SHARE locks on the same row.
	mxConn1, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect mx1: %v", err)
	}
	defer func() { _ = mxConn1.Close(ctx) }()
	mxConn2, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect mx2: %v", err)
	}
	defer func() { _ = mxConn2.Close(ctx) }()
	_, _ = mxConn1.Exec(ctx, `BEGIN`)
	_, _ = mxConn2.Exec(ctx, `BEGIN`)
	var tmpID int64
	if err := mxConn1.QueryRow(ctx, `SELECT id FROM public.orders_pk WHERE id = 1 FOR KEY SHARE`).Scan(&tmpID); err != nil {
		t.Fatalf("mx1 lock: %v", err)
	}
	if err := mxConn2.QueryRow(ctx, `SELECT id FROM public.orders_pk WHERE id = 1 FOR KEY SHARE`).Scan(&tmpID); err != nil {
		t.Fatalf("mx2 lock: %v", err)
	}
	_, _ = mxConn1.Exec(ctx, `COMMIT`)
	_, _ = mxConn2.Exec(ctx, `COMMIT`)

	// Open a live idle-in-transaction session holding backend_xmin with sensitive literal SQL.
	idleConn, err := pgx.Connect(ctx, adminDSN+"&application_name=v1190-idle-blocker")
	if err != nil {
		t.Fatalf("connect idle blocker: %v", err)
	}
	defer func() {
		_, _ = idleConn.Exec(ctx, `ROLLBACK`)
		_ = idleConn.Close(ctx)
	}()
	if _, err := idleConn.Exec(ctx, `BEGIN ISOLATION LEVEL REPEATABLE READ`); err != nil {
		t.Fatalf("idle BEGIN: %v", err)
	}
	var cnt int64
	if err := idleConn.QueryRow(ctx, `SELECT count(*) FROM public.orders_pk WHERE payload = 'secret-customer@corp.com' AND id > 42`).Scan(&cnt); err != nil {
		t.Fatalf("idle SELECT: %v", err)
	}
	// Let idle duration advance >= 1s and flush PG16 stats deterministically.
	time.Sleep(1200 * time.Millisecond)
	if _, err := adminConn.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatalf("pg_stat_force_next_flush: %v", err)
	}

	diagDSN := fmt.Sprintf("postgres://diag_ro:diag_ro_v1190_pw@%s:%d/depthpg?sslmode=disable", pgHost, pgPort)
	policy := dbdiag.DSNPolicy{
		IsProduction: false,
		MaxTimeout:   10 * time.Second,
		SSRF: netprobe.SSRFPolicy{
			AllowPrivate:          true,
			AllowLoopbackForTests: true,
		},
	}
	pin := dbdiag.TargetPin{Host: pgHost, Port: pgPort}

	// 1. Live PGCollector.CollectOverview: MultiXact, topFreezeAgeTables, and idle-in-tx governance.
	collector := dbdiag.NewPGCollector()
	ov, err := collector.CollectOverview(ctx, diagDSN, policy, pin, model.DefaultDBDiagThresholds())
	if err != nil {
		t.Fatalf("PGCollector.CollectOverview failed: %v", err)
	}
	if ov.PGBloatAndXID == nil || ov.PGBloatAndXID.Status != model.DBDiagCapAvailable {
		t.Fatalf("expected PGBloatAndXID available, got %+v", ov.PGBloatAndXID)
	}
	if ov.PGBloatAndXID.MXIDAge == nil || ov.PGBloatAndXID.MXIDWraparoundPct == nil || ov.PGBloatAndXID.MXIDFreezeMaxAge == nil || *ov.PGBloatAndXID.MXIDFreezeMaxAge == 0 {
		t.Fatalf("expected MultiXact wraparound fields populated, got %+v", ov.PGBloatAndXID)
	}
	if ov.PGBloatAndXID.MXIDStatus != model.DBDiagStatusHealthy {
		t.Fatalf("fresh container MXIDStatus = %q, want healthy", ov.PGBloatAndXID.MXIDStatus)
	}
	var foundOrdersPKFreeze bool
	for _, ft := range ov.PGBloatAndXID.TopFreezeAgeTables {
		if ft.SchemaName == "public" && ft.TableName == "orders_pk" {
			foundOrdersPKFreeze = true
			if ft.SuggestedSQL != `VACUUM (FREEZE, ANALYZE) "public"."orders_pk";` {
				t.Fatalf("unexpected freeze suggestedSql: %q", ft.SuggestedSQL)
			}
		}
	}
	if !foundOrdersPKFreeze {
		t.Fatalf("expected public.orders_pk in TopFreezeAgeTables, got %+v", ov.PGBloatAndXID.TopFreezeAgeTables)
	}
	if ov.Locks.PGIdleInTx == nil || ov.Locks.PGIdleInTx.IdleInTxCount < 1 {
		t.Fatalf("expected live PGIdleInTx session detected, got %+v", ov.Locks.PGIdleInTx)
	}
	var foundBlocker bool
	for _, sess := range ov.Locks.PGIdleInTx.Sessions {
		if sess.ApplicationName == "v1190-idle-blocker" {
			foundBlocker = true
			if !sess.HoldingBackendXmin || sess.IdleDurationSec < 1 {
				t.Fatalf("expected v1190-idle-blocker holdingBackendXmin=true & idleDurationSec>=1, got %+v", sess)
			}
			if strings.Contains(sess.QueryPreview, "secret-customer@corp.com") || strings.Contains(sess.QueryPreview, "42") {
				t.Fatalf("sensitive literal leaked into QueryPreview: %q", sess.QueryPreview)
			}
			if sess.QueryPreview == "" {
				t.Fatalf("expected redacted QueryPreview for pg_read_all_stats diag_ro, got empty")
			}
		}
	}
	if !foundBlocker {
		t.Fatalf("did not find v1190-idle-blocker in PGIdleInTx.Sessions: %+v", ov.Locks.PGIdleInTx.Sessions)
	}

	// 2. Live PG Maintenance Advisor + DBDiagnosticsService scope redaction.
	mysqlDB := setupIsolatedV160DB(t, "ch_v1190_pg_advisor")
	var envID, ownerID uint64
	_ = mysqlDB.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = mysqlDB.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)
	resRepo := mysql.NewResourceRepository(mysqlDB)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
		Name: "live-pg16-depth", DisplayName: "Live PG16 Depth", EnvironmentID: envID, OwnerID: ownerID,
		LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	kr, err := credvault.NewDerivedKeyring("v1190-integration-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	diagRepo := mysql.NewDBDiagnosticsRepository(mysqlDB)
	diagSvc := service.NewDBDiagnosticsService(diagRepo, kr, dbdiag.NewMultiEngineCollector(), config.DBDiagnosticsConfig{
		IsProduction:  false,
		AllowPrivate:  true,
		AllowLoopback: true,
	}, nil).WithPGMaintenanceAdvisorCollector(collector)

	adminUser := service.AuthenticatedUser{ID: insertAuthzTestUser(t, mysqlDB, "v1190-diag-admin@example.com", "admin"), Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	cred, err := diagSvc.CreateCredential(ctx, adminUser, model.DBDiagCredentialCreateRequest{
		Name:           "v1190-pg16-ro",
		Engine:         model.DBDiagEnginePostgreSQL,
		CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN:            diagDSN,
	})
	if err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	enabledTrue := true
	if _, err := diagSvc.CreateTarget(ctx, adminUser, model.DBDiagTargetCreateRequest{
		ResourceID:       pgRes.ID,
		Engine:           model.DBDiagEnginePostgreSQL,
		DiagCredentialID: cred.ID,
		Enabled:          &enabledTrue,
	}); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}

	advResp, err := diagSvc.GetPGMaintenanceAdvisor(ctx, adminUser, pgRes.ID)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(admin): %v", err)
	}
	if advResp.DetailRedactedByScope {
		t.Fatal("admin advisor response must not be scope-redacted")
	}
	if advResp.DatabaseName != "live-pg16-depth" || advResp.CatalogDatabase != "depthpg" {
		t.Fatalf("expected DatabaseName=live-pg16-depth and CatalogDatabase=depthpg, got (%q, %q)", advResp.DatabaseName, advResp.CatalogDatabase)
	}
	keyFlags := map[string]bool{}
	for _, tbl := range advResp.Tables {
		keyFlags[tbl.TableName] = tbl.HasPrimaryOrUniqueKey
	}
	if !keyFlags["orders_pk"] || !keyFlags["orders_uk"] || keyFlags["orders_heap"] {
		t.Fatalf("unexpected HasPrimaryOrUniqueKey flags from live PG16: %+v (want pk=true, uk=true, heap=false)", keyFlags)
	}
	if advResp.XIDHealth == nil || len(advResp.XIDHealth.TopFreezeAgeTables) == 0 {
		t.Fatalf("expected live XIDHealth with TopFreezeAgeTables, got %+v", advResp.XIDHealth)
	}
	if advResp.IdleInTxSummary == nil || advResp.IdleInTxSummary.IdleInTxCount < 1 || len(advResp.IdleInTxSummary.Sessions) == 0 {
		t.Fatalf("expected live IdleInTxSummary with sessions, got %+v", advResp.IdleInTxSummary)
	}
	var foundAdvisorBlockerDB bool
	for _, s := range advResp.IdleInTxSummary.Sessions {
		if s.ApplicationName == "v1190-idle-blocker" && s.DBName == "depthpg" {
			foundAdvisorBlockerDB = true
		}
	}
	if !foundAdvisorBlockerDB {
		t.Fatalf("expected v1190-idle-blocker with DBName=depthpg in advisor sessions, got %+v", advResp.IdleInTxSummary.Sessions)
	}

	// Restricted role without pg_read_all_stats / pg_monitor MUST omit idle-in-tx
	// summary (nil) instead of reporting healthy zeroes while a real idle blocker runs!
	noStatsDSN := fmt.Sprintf("postgres://diag_no_stats:diag_no_stats_v1190_pw@%s:%d/depthpg?sslmode=disable", pgHost, pgPort)
	noStatsAdv, err := collector.CollectPGMaintenanceAdvisor(ctx, noStatsDSN, policy, pin)
	if err != nil {
		t.Fatalf("CollectPGMaintenanceAdvisor(diag_no_stats) failed: %v", err)
	}
	if noStatsAdv.IdleInTx != nil {
		t.Fatalf("restricted role without stats visibility MUST omit IdleInTx, got %+v", noStatsAdv.IdleInTx)
	}
	evalNoStats := dbdiag.EvaluatePGMaintenanceAdvisor(pgRes.ID, pgRes.Name, noStatsAdv)
	if evalNoStats.IdleInTxSummary != nil {
		t.Fatalf("EvaluatePGMaintenanceAdvisor(noStats) MUST return nil IdleInTxSummary, got %+v", evalNoStats.IdleInTxSummary)
	}
	noStatsOv, err := collector.CollectOverview(ctx, noStatsDSN, policy, pin, model.DefaultDBDiagThresholds())
	if err != nil {
		t.Fatalf("CollectOverview(diag_no_stats) failed: %v", err)
	}
	if noStatsOv.Locks.PGIdleInTx != nil {
		t.Fatalf("CollectOverview(diag_no_stats) MUST omit Locks.PGIdleInTx, got %+v", noStatsOv.Locks.PGIdleInTx)
	}

	// Scoped non-admin caller must receive redacted detail arrays while preserving aggregates.
	scopedViewer := service.AuthenticatedUser{ID: insertAuthzTestUser(t, mysqlDB, "v1190-scoped@example.com", "viewer"), Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false}}
	scopedAdv, err := diagSvc.GetPGMaintenanceAdvisor(ctx, scopedViewer, pgRes.ID)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(scoped): %v", err)
	}
	if !scopedAdv.DetailRedactedByScope {
		t.Fatal("scoped viewer must receive detailRedactedByScope=true")
	}
	if scopedAdv.XIDHealth == nil || len(scopedAdv.XIDHealth.TopFreezeAgeTables) != 0 {
		t.Fatalf("scoped TopFreezeAgeTables must be empty, got %+v", scopedAdv.XIDHealth)
	}
	if scopedAdv.IdleInTxSummary == nil || scopedAdv.IdleInTxSummary.IdleInTxCount < 1 || len(scopedAdv.IdleInTxSummary.Sessions) != 0 {
		t.Fatalf("scoped IdleInTxSummary must keep counts and empty sessions, got %+v", scopedAdv.IdleInTxSummary)
	}

	// 3. Live sqlexec.InspectPGRepackSafety against real PostgreSQL 16.
	execPolicy := sqlexec.DSNPolicy{
		IsProduction:   false,
		ConnectTimeout: 10 * time.Second,
		SSRF: netprobe.SSRFPolicy{
			AllowPrivate:          true,
			AllowLoopbackForTests: true,
		},
	}
	execPin := sqlexec.TargetPin{Host: pgHost, Port: pgPort}

	pkMeta, err := sqlexec.InspectPGRepackSafety(ctx, adminDSN, "depthpg", "public", "orders_pk", execPolicy, execPin)
	if err != nil {
		t.Fatalf("InspectPGRepackSafety(orders_pk): %v", err)
	}
	if pkMeta.IsReplica || !pkMeta.Exists || !pkMeta.IsBaseTable || len(pkMeta.PrimaryKeyColumns) != 1 || pkMeta.PrimaryKeyColumns[0] != "id" {
		t.Fatalf("unexpected orders_pk metadata: %+v", pkMeta)
	}
	if pkMeta.PGRepackExtVersion != "" {
		t.Fatalf("expected stock postgres:16-alpine to lack pg_repack extension, got %q", pkMeta.PGRepackExtVersion)
	}
	// Missing pg_repack extension MUST fail VerifyPGRepackLiveSafety.
	repackBounds := model.SQLExecPlanBounds{PGRepackOptions: &model.SQLExecPGRepackBounds{WaitTimeoutSec: 60, Jobs: 1, NoKillBackend: true}}
	if err := sqlexec.VerifyPGRepackLiveSafety(pkMeta, repackBounds); err == nil || !strings.Contains(err.Error(), "pg_repack extension is not installed") {
		t.Fatalf("expected missing pg_repack extension rejection, got: %v", err)
	}

	// Verify NOT NULL UNIQUE (without PK) passes key check when extension is present, while heap-only fails!
	ukMeta, err := sqlexec.InspectPGRepackSafety(ctx, adminDSN, "depthpg", "public", "orders_uk", execPolicy, execPin)
	if err != nil {
		t.Fatalf("InspectPGRepackSafety(orders_uk): %v", err)
	}
	if len(ukMeta.PrimaryKeyColumns) != 0 || len(ukMeta.NonNullUniqueKeys) == 0 {
		t.Fatalf("expected orders_uk to have 0 PKs and >=1 NonNullUniqueKeys, got %+v", ukMeta)
	}
	ukMeta.PGRepackExtVersion = "1.5.0"
	if err := sqlexec.VerifyPGRepackLiveSafety(ukMeta, repackBounds); err != nil {
		t.Fatalf("expected orders_uk with NOT NULL UNIQUE key to pass VerifyPGRepackLiveSafety, got: %v", err)
	}

	heapMeta, err := sqlexec.InspectPGRepackSafety(ctx, adminDSN, "depthpg", "public", "orders_heap", execPolicy, execPin)
	if err != nil {
		t.Fatalf("InspectPGRepackSafety(orders_heap): %v", err)
	}
	heapMeta.PGRepackExtVersion = "1.5.0"
	if err := sqlexec.VerifyPGRepackLiveSafety(heapMeta, repackBounds); err == nil || !strings.Contains(err.Error(), "PRIMARY KEY or NOT NULL UNIQUE") {
		t.Fatalf("expected orders_heap to fail PK/NOT NULL UNIQUE check, got: %v", err)
	}

	// Live quoted trailing-space relation check: "orders" (has PK) vs "orders " (heap-only)
	// MUST inspect their distinct physical relations without silently trimming "orders " to "orders"!
	ordersExactMeta, err := sqlexec.InspectPGRepackSafety(ctx, adminDSN, "depthpg", "public", "orders", execPolicy, execPin)
	if err != nil || !ordersExactMeta.Exists || ordersExactMeta.TableName != "orders" || len(ordersExactMeta.PrimaryKeyColumns) != 1 {
		t.Fatalf("unexpected live metadata for public.\"orders\": meta=%+v err=%v", ordersExactMeta, err)
	}
	ordersSpaceMeta, err := sqlexec.InspectPGRepackSafety(ctx, adminDSN, "depthpg", "public", "orders ", execPolicy, execPin)
	if err != nil || !ordersSpaceMeta.Exists || ordersSpaceMeta.TableName != "orders " || len(ordersSpaceMeta.PrimaryKeyColumns) != 0 {
		t.Fatalf("unexpected live metadata for public.\"orders \": meta=%+v err=%v", ordersSpaceMeta, err)
	}
	ordersSpaceMeta.PGRepackExtVersion = "1.5.3"
	if err := sqlexec.VerifyPGRepackLiveSafety(ordersSpaceMeta, repackBounds); err == nil || !strings.Contains(err.Error(), "PRIMARY KEY or NOT NULL UNIQUE") {
		t.Fatalf("expected heap-only \"orders \" to fail key check (not silently validate \"orders\"), got: %v", err)
	}
}

func TestV1190_MySQL8_PGRepackRunnerLifecycle(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1190_runner_e2e")
	now := time.Now().UTC().Truncate(time.Millisecond)

	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)
	adminID := insertAuthzTestUser(t, db, "v1190-runner-admin@example.com", "admin")
	adminUser := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
		Name: "v1190-repack-pg", DisplayName: "v1190 Repack PG", EnvironmentID: envID, OwnerID: ownerID,
		LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16.4", "10.20.0.15", 5432, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	kr, err := credvault.NewDerivedKeyring("v1190-runner-e2e-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	secretRef := "0123456789abcdef0123456789abcdef"
	rawPGDSN := "postgres://repack_svc:s3cr3t@10.20.0.15:5432/orders_pg?sslmode=disable"
	ct, keyID, err := kr.EncryptContext(ctx, service.DBExecCredentialAAD(secretRef), rawPGDSN)
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}
	resCred, err := db.Exec(`
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1190-repack-cred', ?, 'postgresql', '10.20.0.15', 5432,
		          '["orders_pg"]', '["pg_repack"]', 1000,
		          ?, ?, ?, 1, 1, 1, ?, ?, ?, ?)
	`, pgRes.ID, secretRef, ct, keyID, adminID, now, now, now)
	if err != nil {
		t.Fatalf("seed pg exec cred: %v", err)
	}
	credID64, _ := resCred.LastInsertId()
	credID := uint64(credID64)

	// Register pull-runner with allowedModes=["pg_repack"].
	runnerRepo := mysql.NewDBDDLRunnerRepository(db)
	runnerSvc := service.NewDBDDLRunnerService(runnerRepo, kr, nil)
	createdRunner, err := runnerSvc.CreateRunner(ctx, adminUser, model.DBDDLRunnerCreateRequest{
		Name:               "pg-repack-e2e-runner",
		AllowedResourceIDs: []uint64{pgRes.ID},
		AllowedModes:       []string{model.DDLRunnerModePGRepack},
	})
	if err != nil {
		t.Fatalf("CreateRunner(pg_repack): %v", err)
	}

	// Seed real change request (with canonical spec_sha256) + pg_repack plan + executing/queued state.
	crRepo := mysql.NewChangeRequestRepository(db)
	createdCR, err := crRepo.CreateChangeRequestWithAudit(ctx, adminUser, model.ChangeRequestCreateRequest{
		Title:              "Repack public.orders",
		Description:        "Online pg_repack reorganization",
		ChangeType:         model.ChangeTypeDatabaseDDL,
		ExecutionKind:      model.ChangeExecutionKindManagedSQL,
		RiskLevel:          "medium",
		ResourceID:         &pgRes.ID,
		ScopeEnvironmentID: &envID,
	}, now)
	if err != nil {
		t.Fatalf("CreateChangeRequestWithAudit: %v", err)
	}
	crID := createdCR.ID
	var specHex string
	if err := db.QueryRow(`SELECT LOWER(HEX(spec_sha256)) FROM change_requests WHERE id = ?`, crID).Scan(&specHex); err != nil {
		t.Fatalf("read change spec_sha256: %v", err)
	}

	resPre, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings, findings_truncated,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, ?, 'postgresql', ?, 'staging', 'orders_pg', 'public',
		          'pg_repack --table "public"."orders"', ?, 1, 'medium', 0, 0,
		          '[]', 'not_requested', ?, ?)
	`, crID, specHex, pgRes.ID, strings.Repeat("e", 64), adminID, now)
	if err != nil {
		t.Fatalf("seed precheck: %v", err)
	}
	preID64, _ := resPre.LastInsertId()

	stepsJSON, _ := json.Marshal([]model.SQLExecPlanStep{{
		Ordinal:      1,
		Kind:         model.SQLExecModePGRepack,
		DDLSubKind:   "pg_repack_table",
		DatabaseName: "orders_pg",
		SchemaName:   "public",
		TableName:    "orders",
		ObjectName:   `"public"."orders"`,
		RenderedSQL:  `pg_repack --table "public"."orders" --wait-timeout 60 --jobs 1 --no-kill-backend`,
	}})
	boundsJSON, _ := json.Marshal(model.SQLExecPlanBounds{
		PGRepackOptions: &model.SQLExecPGRepackBounds{
			OnlyIndexes:    false,
			WaitTimeoutSec: 60,
			Jobs:           1,
			NoKillBackend:  true,
		},
	})
	resPlan, err := db.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version,
			execution_mode, rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, ?, ?, ?,
		          'postgresql', 'postgresql', '16.4', ?, 'staging',
		          'orders_pg', 'public', ?, 1,
		          'pg_repack', ?, ?, ?, ?)
	`, crID, preID64, specHex, strings.Repeat("e", 64), strings.Repeat("f", 64), pgRes.ID, credID, string(stepsJSON), string(boundsJSON), adminID, now)
	if err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	planID64, _ := resPlan.LastInsertId()

	if _, err := db.Exec(`
		UPDATE change_requests
		SET status = 'executing',
		    execution_kind = 'managed_sql',
		    approved_sql_precheck_id = ?,
		    approved_sql_execution_plan_id = ?
		WHERE id = ?
	`, preID64, planID64, crID); err != nil {
		t.Fatalf("mark change_request executing: %v", err)
	}

	if _, err := db.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, created_at, updated_at
		) VALUES ('SQLEXEC-REPACK-1', ?, ?, ?, ?,
		          'orders_pg', 'queued', ?, 1,
		          'postgresql', 'pg_repack', ?, ?, ?)
	`, crID, planID64, preID64, pgRes.ID, credID, adminID, now, now); err != nil {
		t.Fatalf("seed execution: %v", err)
	}

	// Verify in-process worker NEVER claims pg_repack jobs.
	execRepo := mysql.NewSQLExecRepository(db)
	inProcClaimed, err := execRepo.ClaimNextQueuedExecution(ctx, "inproc-worker-1", time.Minute)
	if err != nil {
		t.Fatalf("ClaimNextQueuedExecution: %v", err)
	}
	if inProcClaimed != nil {
		t.Fatalf("in-process worker MUST NOT claim pg_repack jobs, got %+v", inProcClaimed)
	}

	// Runner WITHOUT confirmed pgRepackVersion heartbeat MUST NOT claim pg_repack jobs.
	unprobedRunner, err := runnerRepo.GetRunnerByID(ctx, createdRunner.Runner.ID)
	if err != nil {
		t.Fatalf("GetRunnerByID(unprobed): %v", err)
	}
	unprobedClaim, err := runnerSvc.ClaimJob(ctx, unprobedRunner.DBDDLRunner)
	if err != nil {
		t.Fatalf("ClaimJob(unprobed): %v", err)
	}
	if unprobedClaim.Claimed {
		t.Fatalf("runner without confirmed pgRepackVersion MUST NOT claim pg_repack job, got %+v", unprobedClaim)
	}

	// After heartbeating a confirmed pgRepackVersion, the runner claims the job cleanly.
	if _, err := runnerSvc.RecordHeartbeat(ctx, createdRunner.Runner, model.DDLRunnerHeartbeatRequest{
		RunnerVersion:   "v1.19.0",
		PgRepackVersion: "pg_repack 1.5.0",
	}); err != nil {
		t.Fatalf("RecordHeartbeat: %v", err)
	}
	storedRunner, err := runnerRepo.GetRunnerByID(ctx, createdRunner.Runner.ID)
	if err != nil || storedRunner.ToolVersions == nil || storedRunner.ToolVersions.PgRepackVersion != "pg_repack 1.5.0" {
		t.Fatalf("expected persisted pgRepackVersion, got runner=%+v err=%v", storedRunner, err)
	}

	// Pull-runner claims the queued pg_repack job.
	claimed, err := runnerSvc.ClaimJob(ctx, storedRunner.DBDDLRunner)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if !claimed.Claimed || claimed.JobKind != model.DDLRunnerJobKindPGRepack || claimed.SchemaName != "public" || claimed.TableName != "orders" || claimed.TargetDSN != rawPGDSN {
		t.Fatalf("unexpected claimed pg_repack job: %+v", claimed)
	}

	// Execution detail API (non-admin accessible) MUST surface live RunnerToolVersion!
	liveExec, _, _, err := execRepo.GetExecutionByChangeID(ctx, crID)
	if err != nil {
		t.Fatalf("GetExecutionByChangeID(running): %v", err)
	}
	if liveExec.RunnerToolVersion != "pg_repack 1.5.0" {
		t.Fatalf("liveExec.RunnerToolVersion = %q, want %q", liveExec.RunnerToolVersion, "pg_repack 1.5.0")
	}

	// Control gate: pause MUST be rejected on pg_repack, cancel MUST be accepted.
	if _, err := execRepo.ControlExecutionWithAudit(ctx, adminUser, crID, model.ChangeSQLExecutionControlRequest{
		Action: model.SQLExecSignalPause,
	}); !errors.Is(err, service.ErrSQLExecInvalidState) && !errors.Is(err, service.ErrValidationFailed) {
		t.Fatalf("expected pause on pg_repack to be rejected, got: %v", err)
	}
	if _, err := execRepo.ControlExecutionWithAudit(ctx, adminUser, crID, model.ChangeSQLExecutionControlRequest{
		Action: model.SQLExecSignalCancel,
	}); err != nil {
		t.Fatalf("cancel on pg_repack failed: %v", err)
	}

	// Lease renewal updates progress and delivers the cancel signal.
	pct55 := 55.0
	leaseResp, err := runnerSvc.RenewLease(ctx, storedRunner.DBDDLRunner, claimed.ExecutionID, model.DDLRunnerLeaseRequest{
		LeaseToken:      claimed.LeaseToken,
		AttemptEpoch:    claimed.AttemptEpoch,
		Status:          model.SQLExecStatusRunning,
		ProgressPercent: &pct55,
	})
	if err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if leaseResp.ControlSignal != model.SQLExecSignalCancel || leaseResp.SignalSeq < 1 {
		t.Fatalf("expected cancel signal on lease renewal, got %+v", leaseResp)
	}

	// Complete job with cancelled outcome & acked signal.
	compResp, err := runnerSvc.CompleteJob(ctx, storedRunner.DBDDLRunner, claimed.ExecutionID, model.DDLRunnerCompleteRequest{
		JobKind:         model.DDLRunnerJobKindPGRepack,
		LeaseToken:      claimed.LeaseToken,
		AttemptEpoch:    claimed.AttemptEpoch,
		Outcome:         model.SQLExecStatusCancelled,
		ProgressPercent: &pct55,
		AckedSignalSeq:  leaseResp.SignalSeq,
		ErrorCode:       "sql_exec_cancelled",
		ErrorSummary:    "pg_repack execution cancelled by operator signal",
	})
	if err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	if compResp.Status != model.SQLExecStatusCancelled {
		t.Fatalf("completed status = %q, want cancelled", compResp.Status)
	}
	finalExec, _, _, err := execRepo.GetExecutionByChangeID(ctx, crID)
	if err != nil {
		t.Fatalf("GetExecutionByChangeID(final): %v", err)
	}
	if finalExec.RunnerToolVersion != "pg_repack 1.5.0" {
		t.Fatalf("finalExec.RunnerToolVersion = %q, want %q", finalExec.RunnerToolVersion, "pg_repack 1.5.0")
	}
}

func TestV1190_MySQL8_MixedQueue33JobsNoStarvation(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1190_mixed_queue_33")
	now := time.Now().UTC().Truncate(time.Millisecond)

	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)
	adminID := insertAuthzTestUser(t, db, "v1190-mq-admin@example.com", "admin")
	adminUser := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	kr, err := credvault.NewDerivedKeyring("v1190-mixed-queue-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	crRepo := mysql.NewChangeRequestRepository(db)
	allowedResIDs := make([]uint64, 0, 33)

	// Seed 32 older queued mysql_ghost jobs on 32 resources.
	for i := 1; i <= 32; i++ {
		res, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql",
			Name: fmt.Sprintf("v1190-mq-mysql-%02d", i), DisplayName: fmt.Sprintf("MQ MySQL %02d", i),
			EnvironmentID: envID, OwnerID: ownerID,
			LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatalf("create mysql resource %d: %v", i, err)
		}
		if err := resRepo.UpsertDatabaseInstanceProfile(ctx, res.ID, "mysql", "8.0", "10.30.0.10", 3306, "primary"); err != nil {
			t.Fatalf("upsert mysql profile %d: %v", i, err)
		}
		allowedResIDs = append(allowedResIDs, res.ID)

		secRef := fmt.Sprintf("%032x", i)
		ct, keyID, err := kr.EncryptContext(ctx, service.DBExecCredentialAAD(secRef), "u:p@tcp(10.30.0.10:3306)/appdb")
		if err != nil {
			t.Fatalf("encrypt mysql dsn %d: %v", i, err)
		}
		credRes, err := db.Exec(`
			INSERT INTO db_execution_credentials (
				name, resource_id, engine, bound_host, bound_port,
				allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
				secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
				created_by_user_id, rotated_at, created_at, updated_at
			) VALUES (?, ?, 'mysql', '10.30.0.10', 3306, '["appdb"]', '["mysql_ghost"]', 1000, ?, ?, ?, 1, 1, 1, ?, ?, ?, ?)
		`, fmt.Sprintf("mq-mysql-cred-%02d", i), res.ID, secRef, ct, keyID, adminID, now, now, now)
		if err != nil {
			t.Fatalf("insert mysql cred %d: %v", i, err)
		}
		credID, _ := credRes.LastInsertId()

		createdCR, err := crRepo.CreateChangeRequestWithAudit(ctx, adminUser, model.ChangeRequestCreateRequest{
			Title: fmt.Sprintf("Ghost DDL %02d", i), Description: "Alter", ChangeType: model.ChangeTypeDatabaseDDL,
			ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: "medium",
			ResourceID: &res.ID, ScopeEnvironmentID: &envID,
		}, now)
		if err != nil {
			t.Fatalf("create mysql cr %d: %v", i, err)
		}
		var specHex string
		_ = db.QueryRow(`SELECT LOWER(HEX(spec_sha256)) FROM change_requests WHERE id = ?`, createdCR.ID).Scan(&specHex)
		preRes, err := db.Exec(`
			INSERT INTO change_sql_prechecks (
				change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier, database_name, schema_name,
				sql_text, sql_sha256, statement_count, risk_level, has_critical_findings, findings_truncated,
				findings_json, live_check_status, created_by_user_id, created_at
			) VALUES (?, ?, 'mysql', ?, 'staging', 'appdb', '', 'ALTER TABLE t ADD COLUMN c INT', ?, 1, 'medium', 0, 0, '[]', 'not_requested', ?, ?)
		`, createdCR.ID, specHex, res.ID, strings.Repeat("a", 64), adminID, now)
		if err != nil {
			t.Fatalf("insert mysql precheck %d: %v", i, err)
		}
		preID, _ := preRes.LastInsertId()
		stepsJSON, _ := json.Marshal([]model.SQLExecPlanStep{{Ordinal: 1, Kind: model.SQLExecModeMySQLGhost, DatabaseName: "appdb", TableName: "t", RenderedSQL: "ADD COLUMN c INT"}})
		planRes, err := db.Exec(`
			INSERT INTO change_sql_execution_plans (
				change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
				physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
				database_name, schema_name, exec_credential_id, exec_credential_policy_version,
				execution_mode, rendered_steps_json, bounds_json, created_by_user_id, created_at
			) VALUES (?, ?, ?, ?, ?, 'mysql', 'mysql', '8.0', ?, 'staging', 'appdb', '', ?, 1, 'mysql_ghost', ?, '{}', ?, ?)
		`, createdCR.ID, preID, specHex, strings.Repeat("a", 64), fmt.Sprintf("%064x", i), res.ID, credID, string(stepsJSON), adminID, now)
		if err != nil {
			t.Fatalf("insert mysql plan %d: %v", i, err)
		}
		planID, _ := planRes.LastInsertId()
		_, _ = db.Exec(`UPDATE change_requests SET status='executing', approved_sql_precheck_id=?, approved_sql_execution_plan_id=? WHERE id=?`, preID, planID, createdCR.ID)
		olderAt := now.Add(-time.Duration(100-i) * time.Second)
		if _, err := db.Exec(`
			INSERT INTO change_sql_executions (
				execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
				canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
				engine, execution_mode, initiated_by_user_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'appdb', 'queued', ?, 1, 'mysql', 'mysql_ghost', ?, ?, ?)
		`, fmt.Sprintf("SQLEXEC-MQ-GHOST-%02d", i), createdCR.ID, planID, preID, res.ID, credID, adminID, olderAt, olderAt); err != nil {
			t.Fatalf("insert mysql exec %d: %v", i, err)
		}
	}

	// Seed the 33rd (newest!) job as pg_repack on resource #33.
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
		Name: "v1190-mq-pg-33", DisplayName: "MQ PG 33",
		EnvironmentID: envID, OwnerID: ownerID,
		LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create pg resource 33: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16.4", "10.30.0.33", 5432, "primary"); err != nil {
		t.Fatalf("upsert pg profile 33: %v", err)
	}
	allowedResIDs = append(allowedResIDs, pgRes.ID)

	pgSecRef := strings.Repeat("9", 32)
	pgDSN := "postgres://repack:pw@10.30.0.33:5432/orders_pg?sslmode=disable"
	pgCT, pgKeyID, err := kr.EncryptContext(ctx, service.DBExecCredentialAAD(pgSecRef), pgDSN)
	if err != nil {
		t.Fatalf("encrypt pg dsn: %v", err)
	}
	pgCredRes, err := db.Exec(`
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('mq-pg-cred-33', ?, 'postgresql', '10.30.0.33', 5432, '["orders_pg"]', '["pg_repack"]', 1000, ?, ?, ?, 1, 1, 1, ?, ?, ?, ?)
	`, pgRes.ID, pgSecRef, pgCT, pgKeyID, adminID, now, now, now)
	if err != nil {
		t.Fatalf("insert pg cred: %v", err)
	}
	pgCredID, _ := pgCredRes.LastInsertId()

	pgCR, err := crRepo.CreateChangeRequestWithAudit(ctx, adminUser, model.ChangeRequestCreateRequest{
		Title: "Repack 33rd job", Description: "Repack", ChangeType: model.ChangeTypeDatabaseDDL,
		ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: "medium",
		ResourceID: &pgRes.ID, ScopeEnvironmentID: &envID,
	}, now)
	if err != nil {
		t.Fatalf("create pg cr: %v", err)
	}
	var pgSpecHex string
	_ = db.QueryRow(`SELECT LOWER(HEX(spec_sha256)) FROM change_requests WHERE id = ?`, pgCR.ID).Scan(&pgSpecHex)
	pgPreRes, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings, findings_truncated,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, ?, 'postgresql', ?, 'staging', 'orders_pg', 'public', 'pg_repack --table "public"."orders"', ?, 1, 'low', 0, 0, '[]', 'not_requested', ?, ?)
	`, pgCR.ID, pgSpecHex, pgRes.ID, strings.Repeat("b", 64), adminID, now)
	if err != nil {
		t.Fatalf("insert pg precheck: %v", err)
	}
	pgPreID, _ := pgPreRes.LastInsertId()
	pgStepsJSON, _ := json.Marshal([]model.SQLExecPlanStep{{Ordinal: 1, Kind: model.SQLExecModePGRepack, DatabaseName: "orders_pg", SchemaName: "public", TableName: "orders", ObjectName: `"public"."orders"`, RenderedSQL: `pg_repack --table "public"."orders" --wait-timeout 60 --jobs 1 --no-kill-backend`}})
	pgPlanRes, err := db.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version,
			execution_mode, rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, ?, ?, ?, 'postgresql', 'postgresql', '16.4', ?, 'staging', 'orders_pg', 'public', ?, 1, 'pg_repack', ?, '{}', ?, ?)
	`, pgCR.ID, pgPreID, pgSpecHex, strings.Repeat("b", 64), strings.Repeat("c", 64), pgRes.ID, pgCredID, string(pgStepsJSON), adminID, now)
	if err != nil {
		t.Fatalf("insert pg plan: %v", err)
	}
	pgPlanID, _ := pgPlanRes.LastInsertId()
	_, _ = db.Exec(`UPDATE change_requests SET status='executing', approved_sql_precheck_id=?, approved_sql_execution_plan_id=? WHERE id=?`, pgPreID, pgPlanID, pgCR.ID)
	if _, err := db.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, created_at, updated_at
		) VALUES ('SQLEXEC-MQ-PG-33', ?, ?, ?, ?, 'orders_pg', 'queued', ?, 1, 'postgresql', 'pg_repack', ?, ?, ?)
	`, pgCR.ID, pgPlanID, pgPreID, pgRes.ID, pgCredID, adminID, now, now); err != nil {
		t.Fatalf("insert pg exec 33: %v", err)
	}

	// Register PG-only runner authorized on ALL 33 resources.
	runnerRepo := mysql.NewDBDDLRunnerRepository(db)
	runnerSvc := service.NewDBDDLRunnerService(runnerRepo, kr, nil)
	createdRunner, err := runnerSvc.CreateRunner(ctx, adminUser, model.DBDDLRunnerCreateRequest{
		Name:               "pg-only-33-runner",
		AllowedResourceIDs: allowedResIDs,
		AllowedModes:       []string{model.DDLRunnerModePGRepack},
	})
	if err != nil {
		t.Fatalf("CreateRunner: %v", err)
	}
	if _, err := runnerSvc.RecordHeartbeat(ctx, createdRunner.Runner, model.DDLRunnerHeartbeatRequest{
		RunnerVersion:   "v1.19.0",
		PgRepackVersion: "pg_repack 1.5.3",
	}); err != nil {
		t.Fatalf("RecordHeartbeat: %v", err)
	}
	storedRunner, err := runnerRepo.GetRunnerByID(ctx, createdRunner.Runner.ID)
	if err != nil {
		t.Fatalf("GetRunnerByID: %v", err)
	}

	// MUST claim the 33rd pg_repack job immediately without being starved by the 32 older mysql_ghost jobs!
	claimed, err := runnerSvc.ClaimJob(ctx, storedRunner.DBDDLRunner)
	if err != nil {
		t.Fatalf("ClaimJob(mixed 33): %v", err)
	}
	if !claimed.Claimed || claimed.ExecutionKey != "SQLEXEC-MQ-PG-33" || claimed.JobKind != model.DDLRunnerJobKindPGRepack {
		t.Fatalf("PG-only runner was starved or claimed wrong job: %+v", claimed)
	}
}
