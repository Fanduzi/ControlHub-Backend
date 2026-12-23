//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/migrations"
)

func TestV190Wave1_Migration00063DownGuard(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v190_w1_down_guard")
	adminID := insertAuthzTestUser(t, db, "v190-guard-admin@example.com", "admin")

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	assertDownBlocked := func(label, wantSubstr string) {
		t.Helper()
		err := goose.DownTo(db, ".", 62)
		if err == nil {
			t.Fatalf("%s: expected guard_v190_sql_exec_down to refuse downgrade to 62", label)
		}
		if !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("%s: unexpected downgrade error: %v (want %q)", label, err, wantSubstr)
		}
	}

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	res, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		Name:            "v190-guard-db",
		ResourceType:    "database_instance",
		EnvironmentID:   envID,
		OwnerID:         ownerID,
		LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create guard resource: %v", err)
	}

	// 1. db_execution_credentials row blocks downgrade.
	credExec, err := db.Exec(`
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES (
			'guard-exec-cred', ?, 'mysql', '10.0.0.5', 3306,
			JSON_ARRAY('appdb'), JSON_ARRAY('dml_single_tx'), 50000,
			'0123456789abcdef0123456789abcdef', 'cv1.k1.ct', 'k1', 1, 1, 1,
			?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, res.ID, adminID)
	if err != nil {
		t.Fatalf("insert db_execution_credentials: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	assertDownBlocked("db_execution_credentials row", "db_execution_credentials")

	// 2. db_ddl_runners row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			status, version, created_by_user_id, created_at, updated_at
		) VALUES (
			'guard-runner', 'rn_0123456789abcdef', REPEAT('a', 64),
			JSON_ARRAY(), JSON_ARRAY('mysql_ghost'), 'active', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, adminID); err != nil {
		t.Fatalf("insert db_ddl_runners: %v", err)
	}
	assertDownBlocked("db_ddl_runners row", "db_ddl_runners")
	mustExec(t, db, `DELETE FROM db_ddl_runners`)

	// Seed a change_request + change_sql_prechecks row for plan/execution/step checks.
	crExec, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			scope_environment_id, spec_sha256, execution_kind,
			requester_user_id, version, created_at, updated_at
		) VALUES (
			'CHG-V190-GUARD', 'Guard Change', 'Guard desc', 'database_dml', 'low', 'draft',
			?, UNHEX(REPEAT('b', 64)), 'managed_sql',
			?, 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, envID, adminID)
	if err != nil {
		t.Fatalf("insert change_request: %v", err)
	}
	crID, _ := crExec.LastInsertId()

	preExec, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, database_name, schema_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings,
			findings_truncated, findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (
			?, REPEAT('b', 64), 'mysql', 'appdb', '',
			'UPDATE orders SET status = ''x'' WHERE id = 1', REPEAT('c', 64), 1, 'low', 0,
			0, JSON_ARRAY(), 'not_requested', ?, UTC_TIMESTAMP(6)
		)
	`, crID, adminID)
	if err != nil {
		t.Fatalf("insert change_sql_prechecks: %v", err)
	}
	preID, _ := preExec.LastInsertId()

	// 3. change_sql_execution_plans row blocks downgrade.
	planExec, err := db.Exec(`
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256,
			plan_sha256, physical_engine, server_flavor, engine_version,
			target_resource_id, target_environment_tier, database_name, schema_name,
			exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (
			?, ?, REPEAT('b', 64), REPEAT('c', 64),
			REPEAT('d', 64), 'mysql', 'mysql', '8.0.40',
			?, 'staging', 'appdb', '',
			?, 1, 'dml_single_tx',
			JSON_ARRAY(), JSON_OBJECT('maxAffectedRows', 10), ?, UTC_TIMESTAMP(6)
		)
	`, crID, preID, res.ID, credID, adminID)
	if err != nil {
		t.Fatalf("insert change_sql_execution_plans: %v", err)
	}
	planID, _ := planExec.LastInsertId()

	// 4. change_sql_executions row blocks downgrade.
	exExec, err := db.Exec(`
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, version, created_at, updated_at
		) VALUES (
			'SQE-2026-000001', ?, ?, ?, ?,
			'appdb', 'queued', ?, 1,
			'mysql', 'dml_single_tx', ?, 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, crID, planID, preID, res.ID, credID, adminID)
	if err != nil {
		t.Fatalf("insert change_sql_executions: %v", err)
	}
	exID, _ := exExec.LastInsertId()

	// 5. change_sql_execution_steps row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO change_sql_execution_steps (
			execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
		) VALUES (?, 1, 1, 'dml_single_tx', 'pending', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, exID); err != nil {
		t.Fatalf("insert change_sql_execution_steps: %v", err)
	}
	assertDownBlocked("change_sql_execution_steps row", "change_sql_execution_steps")
	mustExec(t, db, `DELETE FROM change_sql_execution_steps`)

	assertDownBlocked("change_sql_executions row", "change_sql_executions")
	mustExec(t, db, `DELETE FROM change_sql_executions`)

	// Bind approved_sql_execution_plan_id on change_requests and test every guard branch in order.
	if _, err := db.Exec(`UPDATE change_requests SET approved_sql_execution_plan_id = ? WHERE id = ?`, planID, crID); err != nil {
		t.Fatalf("bind approved_sql_execution_plan_id: %v", err)
	}
	assertDownBlocked("change_requests.approved_sql_execution_plan_id", "approved_sql_execution_plan_id")

	// Clear approved_sql_execution_plan_id -> execution_kind='managed_sql' guard triggers next.
	if _, err := db.Exec(`UPDATE change_requests SET approved_sql_execution_plan_id = NULL WHERE id = ?`, crID); err != nil {
		t.Fatalf("clear approved_sql_execution_plan_id: %v", err)
	}
	assertDownBlocked("change_requests.execution_kind=managed_sql", "execution_kind")

	// Reset execution_kind='manual' -> change_type='database_dml' guard triggers next.
	if _, err := db.Exec(`UPDATE change_requests SET execution_kind = 'manual' WHERE id = ?`, crID); err != nil {
		t.Fatalf("reset execution_kind to manual: %v", err)
	}
	assertDownBlocked("change_requests.change_type=database_dml", "database_dml")

	// Reset change_type='database_ddl' -> change_sql_execution_plans row guard triggers next.
	if _, err := db.Exec(`UPDATE change_requests SET change_type = 'database_ddl' WHERE id = ?`, crID); err != nil {
		t.Fatalf("change type to database_ddl: %v", err)
	}
	assertDownBlocked("change_sql_execution_plans row", "change_sql_execution_plans")
	mustExec(t, db, `DELETE FROM change_sql_execution_plans`)

	// db_execution_credentials row guard triggers last.
	assertDownBlocked("db_execution_credentials row", "db_execution_credentials")
	mustExec(t, db, `DELETE FROM db_execution_credentials`)

	// Clean DownTo(62) -> UpTo(63) MUST now succeed cleanly!
	if err := goose.DownTo(db, ".", 62); err != nil {
		t.Fatalf("clean DownTo(62): %v", err)
	}
	for _, tbl := range []string{"db_execution_credentials", "change_sql_execution_plans", "db_ddl_runners", "change_sql_executions", "change_sql_execution_steps"} {
		if tableExists(t, db, tbl) {
			t.Fatalf("expected table %s dropped on DownTo(62)", tbl)
		}
	}
	if columnExists(t, db, "change_requests", "execution_kind") || columnExists(t, db, "change_requests", "approved_sql_execution_plan_id") {
		t.Fatal("expected change_requests v1.9.0 columns dropped on DownTo(62)")
	}
	if err := goose.UpTo(db, ".", 63); err != nil {
		t.Fatalf("re-apply UpTo(63): %v", err)
	}
}

func TestV190Wave1_MySQL80_ManagedSQL_FullLifecycle_And_SafetyGates(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v190_w1_mysql_exec")
	adminDB := setupTestDB(t)

	const (
		targetSchema = "ch_v190_exec_mysql"
		execUser     = "v190_exec_rw"
		execPass     = "v190-exec-rw-secret-pass"
		dsAPIToken   = "ds-test-token-v190"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			note VARCHAR(64) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (id, status, note) VALUES
		(1, 'pending', 'one'),
		(2, 'pending', 'two'),
		(3, 'pending', 'three'),
		(10, 'pending', 'cap1'),
		(11, 'pending', 'cap2'),
		(12, 'pending', 'cap3'),
		(20, 'pending', 'unk1'),
		(21, 'pending', 'next1'),
		(22, 'pending', 'drift1')
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders_with_trigger (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TRIGGER %s.trg_orders_upd BEFORE UPDATE ON %s.orders_with_trigger
		FOR EACH ROW SET NEW.status = NEW.status
	`, targetSchema, targetSchema))

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, execUser, execPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, UPDATE, DELETE, TRIGGER ON %s.* TO '%s'@'%%'`, targetSchema, execUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split dsn addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)

	rwCfg := *dsnCfg
	rwCfg.User = execUser
	rwCfg.Passwd = execPass
	rwCfg.DBName = targetSchema
	rwCfg.MultiStatements = false
	rwDSN := rwCfg.FormatDSN()

	// Optional mocked DeltaScope Server HTTP endpoint (POST /v1/audit).
	var dsMode atomic.Value
	dsMode.Store("reject")
	var dsSawAPIKey atomic.Bool
	dsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audit" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("X-API-Key") == dsAPIToken {
			dsSawAPIKey.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if dsMode.Load().(string) == "reject" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"verdict":  "reject",
				"coverage": map[string]any{"status": "full"},
				"summary":  map[string]any{"statements": 1, "blockers": 1, "warnings": 0, "notices": 0},
				"statements": []map[string]any{{
					"index": 0,
					"findings": []map[string]any{{
						"rule_id": "dml.test.blocker", "level": "blocker", "message": "mocked policy block",
					}},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"verdict":  "pass",
			"coverage": map[string]any{"status": "full"},
			"summary":  map[string]any{"statements": 1, "blockers": 0, "warnings": 0, "notices": 0},
		})
	}))
	defer dsSrv.Close()

	adminEmail := "v190-mysql-admin@example.com"
	editorEmail := "v190-mysql-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec: config.SQLExecConfig{
			IsProduction:       false,
			AllowPrivate:       true,
			AllowLoopback:      true,
			WorkerEnabled:      true,
			DeltaScopeBaseURL:  dsSrv.URL,
			DeltaScopePreset:   "safety",
			DeltaScopeTimeout:  3 * time.Second,
			DeltaScopeAPIToken: dsAPIToken,
		},
	})
	defer parts.Close()
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	adminTOTPSecret := enrollAdminTOTP(t, router, adminToken, clk)
	editorTOTPSecret := enrollAdminTOTP(t, router, editorToken, clk)

	// Re-login so tokens carry fresh MFA-verified claims.
	adminToken = mustLoginWithTOTP(t, router, adminEmail, "secret123", nextStepTOTPCode(t, adminTOTPSecret, clk))
	editorToken = mustLoginWithTOTP(t, router, editorEmail, "secret123", nextStepTOTPCode(t, editorTOTPSecret, clk))

	// Create Production database_instance CI pinned to live MySQL 8.0 endpoint.
	ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": "v190-prod-orders-mysql", "displayName": "Prod Orders MySQL",
		"environmentId": prodEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": dsnHost, "port": dsnPort},
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("create prod CI = %d %s", ciRec.Code, ciRec.Body.String())
	}
	var dbCI model.Resource
	_ = json.Unmarshal(ciRec.Body.Bytes(), &dbCI)

	// Create Vault-sealed db_execution_credentials and probe /test.
	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "prod-orders-exec-rw", "resourceId": dbCI.ID, "engine": "mysql",
		"allowedDatabases": []string{targetSchema}, "allowedModes": []string{"dml_single_tx"},
		"maxDmlRowsPerChange": 100, "dsn": rwDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create exec credential = %d %s", credRec.Code, credRec.Body.String())
	}
	var cred model.DBExecCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &cred)
	if strings.Contains(credRec.Body.String(), execPass) {
		t.Fatal("credential response leaked raw DSN password!")
	}

	testCredRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-execution-credentials/%d/test", cred.ID), adminToken, map[string]any{})
	if testCredRec.Code != http.StatusOK {
		t.Fatalf("test exec credential = %d %s", testCredRec.Code, testCredRec.Body.String())
	}

	createDraft := func(title string) model.ChangeRequest {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title": title, "description": "Managed SQL wave 1 test",
			"changeType": "database_dml", "riskLevel": "medium",
			"resourceId": dbCI.ID, "scopeEnvironmentId": prodEnvID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create change %q = %d %s", title, rec.Code, rec.Body.String())
		}
		var cr model.ChangeRequest
		_ = json.Unmarshal(rec.Body.Bytes(), &cr)
		return cr
	}

	waitForExecutionStatus := func(changeID uint64, targets ...string) model.ChangeSQLExecution {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), adminToken)
			if rec.Code == http.StatusOK {
				var ex model.ChangeSQLExecution
				_ = json.Unmarshal(rec.Body.Bytes(), &ex)
				for _, want := range targets {
					if ex.Status == want {
						return ex
					}
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), adminToken)
		t.Fatalf("timed out waiting for change %d execution status %v; last=%d %s", changeID, targets, rec.Code, rec.Body.String())
		return model.ChangeSQLExecution{}
	}

	// --- Scenario 1: Trigger rejection, DeltaScope reject -> pass, approval pinning, manual bypass blocked, Step-Up TOTP, execute ---
	ch1 := createDraft("Archive orders 1 and 2")

	// Table with trigger MUST be rejected at compile time (422 sql_exec_plan_rejected).
	trigRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch1.ID), editorToken, map[string]any{
		"sql": "UPDATE orders_with_trigger SET status = 'archived' WHERE id = 1", "execCredentialId": cred.ID, "databaseName": targetSchema,
	})
	if trigRec.Code != http.StatusUnprocessableEntity || !strings.Contains(trigRec.Body.String(), `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected trigger table rejected 422, got %d %s", trigRec.Code, trigRec.Body.String())
	}

	// Mocked DeltaScope reject blocks plan compilation (422 sql_exec_plan_rejected).
	dsRejectRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch1.ID), editorToken, map[string]any{
		"sql": "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)", "execCredentialId": cred.ID, "databaseName": targetSchema,
	})
	if dsRejectRec.Code != http.StatusUnprocessableEntity || !strings.Contains(dsRejectRec.Body.String(), `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected DeltaScope reject 422, got %d %s", dsRejectRec.Code, dsRejectRec.Body.String())
	}
	if !dsSawAPIKey.Load() {
		t.Fatal("expected DeltaScope client to send X-API-Key header")
	}

	// Switch mocked DeltaScope to pass -> compile succeeds and marks change executionKind=managed_sql.
	dsMode.Store("pass")
	plan1Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch1.ID), editorToken, map[string]any{
		"sql": "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)", "execCredentialId": cred.ID, "databaseName": targetSchema, "maxAffectedRows": 10,
	})
	if plan1Rec.Code != http.StatusCreated {
		t.Fatalf("compile plan1 = %d %s", plan1Rec.Code, plan1Rec.Body.String())
	}
	var plan1 model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(plan1Rec.Body.Bytes(), &plan1)
	if plan1.ExternalAudit == nil || plan1.ExternalAudit.Verdict != "pass" || len(plan1.RenderedSteps) != 1 {
		t.Fatalf("unexpected plan1: %+v", plan1)
	}

	// Verify GET /changes/{id} shows executionKind=managed_sql and latestSqlExecutionPlan summary without leaking credential secrets.
	getCh1Rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", ch1.ID), editorToken)
	if getCh1Rec.Code != http.StatusOK || !strings.Contains(getCh1Rec.Body.String(), `"executionKind":"managed_sql"`) ||
		!strings.Contains(getCh1Rec.Body.String(), `"latestSqlExecutionPlan"`) {
		t.Fatalf("expected executionKind=managed_sql and latestSqlExecutionPlan on change detail, got %d %s", getCh1Rec.Code, getCh1Rec.Body.String())
	}
	if strings.Contains(getCh1Rec.Body.String(), execPass) {
		t.Fatal("GET /changes/{id} must not expose credential secrets")
	}

	// Submit change #1.
	if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch1.ID), "", editorToken); rec.Code != http.StatusOK {
		t.Fatalf("submit ch1 = %d %s", rec.Code, rec.Body.String())
	}

	// P1 #6: Rechecking a non-draft managed_sql change MUST be rejected (409 change_invalid_transition).
	recheckRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", ch1.ID), editorToken, map[string]any{
		"engine": "mysql",
		"sql":    "UPDATE orders SET status = 'archived' WHERE id IN (1, 2)",
	})
	if recheckRec.Code != http.StatusConflict || !strings.Contains(recheckRec.Body.String(), `"change_invalid_transition"`) {
		t.Fatalf("expected 409 change_invalid_transition on pending_approval managed_sql recheck, got %d %s", recheckRec.Code, recheckRec.Body.String())
	}

	// Approval without expectedPlanSha256 MUST fail with 409 sql_exec_plan_mismatch.
	badAppRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch1.ID), adminToken, map[string]any{})
	if badAppRec.Code != http.StatusConflict || !strings.Contains(badAppRec.Body.String(), `"sql_exec_plan_mismatch"`) {
		t.Fatalf("expected 409 sql_exec_plan_mismatch when plan pin omitted, got %d %s", badAppRec.Code, badAppRec.Body.String())
	}

	// Self-approval by requester/plan author MUST fail with 403 self_approval_forbidden.
	selfAppRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch1.ID), editorToken, map[string]any{
		"expectedPrecheckId": plan1.PrecheckID, "expectedPlanSha256": plan1.PlanSHA256,
	})
	if selfAppRec.Code != http.StatusForbidden {
		t.Fatalf("expected self approval blocked 403, got %d %s", selfAppRec.Code, selfAppRec.Body.String())
	}

	// Valid two-person approval pinned to (expectedPrecheckId, expectedPlanSha256).
	app1Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch1.ID), adminToken, map[string]any{
		"expectedPrecheckId": plan1.PrecheckID, "expectedPlanSha256": plan1.PlanSHA256,
	})
	if app1Rec.Code != http.StatusOK {
		t.Fatalf("approve ch1 = %d %s", app1Rec.Code, app1Rec.Body.String())
	}
	var approvedCh1 model.ChangeRequest
	_ = json.Unmarshal(app1Rec.Body.Bytes(), &approvedCh1)
	if approvedCh1.ApprovedSQLExecutionPlanID == nil || *approvedCh1.ApprovedSQLExecutionPlanID != plan1.ID {
		t.Fatalf("expected approvedSqlExecutionPlanId=%d, got %+v", plan1.ID, approvedCh1.ApprovedSQLExecutionPlanID)
	}

	// Manual /start and /complete MUST be blocked for managed_sql changes!
	manualStartRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", ch1.ID), editorToken, map[string]any{})
	if manualStartRec.Code != http.StatusConflict || !strings.Contains(manualStartRec.Body.String(), `"change_managed_sql_use_execution_api"`) {
		t.Fatalf("expected manual /start blocked 409, got %d %s", manualStartRec.Code, manualStartRec.Body.String())
	}

	// Production admission without Step-Up TOTP MUST fail with 403 sql_exec_step_up_required!
	noTOTPRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch1.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan1.PlanSHA256,
	})
	if noTOTPRec.Code != http.StatusForbidden || !strings.Contains(noTOTPRec.Body.String(), `"sql_exec_step_up_required"`) {
		t.Fatalf("expected 403 sql_exec_step_up_required without TOTP, got %d %s", noTOTPRec.Code, noTOTPRec.Body.String())
	}

	// Production admission WITH fresh Step-Up TOTP queues and worker executes cleanly!
	admit1Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch1.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan1.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	})
	if admit1Rec.Code != http.StatusCreated {
		t.Fatalf("admit ch1 = %d %s", admit1Rec.Code, admit1Rec.Body.String())
	}

	ex1 := waitForExecutionStatus(ch1.ID, model.SQLExecStatusSucceeded)
	if ex1.RowsMatched != 2 || ex1.RowsAffected != 2 || ex1.RecoveryCoords == nil {
		t.Fatalf("unexpected ex1 result: %+v", ex1)
	}

	// Verify live MySQL 8.0 rows: id 1 & 2 archived, id 3 still pending!
	var s1, s2, s3 string
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 1`, targetSchema)).Scan(&s1); err != nil {
		t.Fatal(err)
	}
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 2`, targetSchema)).Scan(&s2); err != nil {
		t.Fatal(err)
	}
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 3`, targetSchema)).Scan(&s3); err != nil {
		t.Fatal(err)
	}
	if s1 != "archived" || s2 != "archived" || s3 != "pending" {
		t.Fatalf("unexpected live MySQL rows: id1=%q id2=%q id3=%q", s1, s2, s3)
	}

	// Parent change_requests MUST now be completed AND manual /complete blocked.
	ch1DoneRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", ch1.ID), editorToken)
	var ch1Done model.ChangeRequest
	_ = json.Unmarshal(ch1DoneRec.Body.Bytes(), &ch1Done)
	if ch1Done.Status != model.ChangeStatusCompleted {
		t.Fatalf("expected ch1 status=completed, got %q", ch1Done.Status)
	}

	// --- Scenario 2: cap+1 row cap overflow -> immediate ROLLBACK, ZERO rows mutated ---
	ch2 := createDraft("Cap overflow rollback check")
	plan2Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch2.ID), editorToken, map[string]any{
		"sql": "UPDATE orders SET status = 'overflowed' WHERE id BETWEEN 10 AND 12", "execCredentialId": cred.ID, "databaseName": targetSchema, "maxAffectedRows": 2,
	})
	if plan2Rec.Code != http.StatusCreated {
		t.Fatalf("compile plan2 = %d %s", plan2Rec.Code, plan2Rec.Body.String())
	}
	var plan2 model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(plan2Rec.Body.Bytes(), &plan2)
	if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch2.ID), "", editorToken); rec.Code != http.StatusOK {
		t.Fatalf("submit ch2 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch2.ID), adminToken, map[string]any{
		"expectedPrecheckId": plan2.PrecheckID, "expectedPlanSha256": plan2.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve ch2 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch2.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan2.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit ch2 = %d %s", rec.Code, rec.Body.String())
	}
	ex2 := waitForExecutionStatus(ch2.ID, model.SQLExecStatusFailed)
	if ex2.ErrorCode == nil || *ex2.ErrorCode != model.SQLExecErrRowCapExceeded || ex2.RowsAffected != 0 {
		t.Fatalf("expected sql_exec_row_cap_exceeded zero writes, got %+v", ex2)
	}
	var mutatedCnt int
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders WHERE id BETWEEN 10 AND 12 AND status <> 'pending'`, targetSchema)).Scan(&mutatedCnt); err != nil || mutatedCnt != 0 {
		t.Fatalf("expected ZERO rows mutated on cap+1 rollback, got %d err=%v", mutatedCnt, err)
	}

	// --- Scenario 3: Lost commit reply -> unknown locks target DB (409 sql_exec_target_busy) -> admin reconcile unlocks ---
	ch3 := createDraft("Ambiguous commit lock check")
	ch4 := createDraft("Competing execution after reconcile")
	compileAndApprove := func(chID uint64, sqlStr string) model.ChangeSQLExecutionPlan {
		t.Helper()
		pRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chID), editorToken, map[string]any{
			"sql": sqlStr, "execCredentialId": cred.ID, "databaseName": targetSchema, "maxAffectedRows": 5,
		})
		if pRec.Code != http.StatusCreated {
			t.Fatalf("compile plan ch%d = %d %s", chID, pRec.Code, pRec.Body.String())
		}
		var pl model.ChangeSQLExecutionPlan
		_ = json.Unmarshal(pRec.Body.Bytes(), &pl)
		if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chID), "", editorToken); rec.Code != http.StatusOK {
			t.Fatalf("submit ch%d = %d %s", chID, rec.Code, rec.Body.String())
		}
		if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chID), adminToken, map[string]any{
			"expectedPrecheckId": pl.PrecheckID, "expectedPlanSha256": pl.PlanSHA256,
		}); rec.Code != http.StatusOK {
			t.Fatalf("approve ch%d = %d %s", chID, rec.Code, rec.Body.String())
		}
		return pl
	}
	plan3 := compileAndApprove(ch3.ID, "UPDATE orders SET status = 'unk_done' WHERE id = 20")
	plan4 := compileAndApprove(ch4.ID, "UPDATE orders SET status = 'after_reconcile' WHERE id = 21")

	// Inject simulated lost commit reply hook!
	parts.SQLExecWorker.Executor().BeforeCommit = func(context.Context, string, string) error {
		return sqlexec.ErrCommitAmbiguous
	}

	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch3.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan3.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit ch3 = %d %s", rec.Code, rec.Body.String())
	}

	ex3 := waitForExecutionStatus(ch3.ID, model.SQLExecStatusUnknown)
	if ex3.ErrorCode == nil || *ex3.ErrorCode != model.SQLExecErrCommitAmbiguous {
		t.Fatalf("expected unknown with sql_exec_commit_ambiguous, got %+v", ex3)
	}

	// While ch3 is 'unknown', manual /complete MUST still be blocked with 409 change_managed_sql_use_execution_api.
	manualCompRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/complete", ch3.ID), adminToken, map[string]any{"outcome": "failed"})
	if manualCompRec.Code != http.StatusConflict || !strings.Contains(manualCompRec.Body.String(), `"change_managed_sql_use_execution_api"`) {
		t.Fatalf("expected manual /complete blocked 409, got %d %s", manualCompRec.Code, manualCompRec.Body.String())
	}

	// Competing execution ch4 on SAME (target_resource_id, canonical_db_key) MUST be blocked with 409 sql_exec_target_busy!
	busyRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch4.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan4.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	})
	if busyRec.Code != http.StatusConflict || !strings.Contains(busyRec.Body.String(), `"sql_exec_target_busy"`) {
		t.Fatalf("expected 409 sql_exec_target_busy while unknown holds lock, got %d %s", busyRec.Code, busyRec.Body.String())
	}

	// Reconcile without TOTP on production -> 403 sql_exec_step_up_required.
	recNoTOTP := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", ch3.ID), adminToken, map[string]any{
		"finalOutcome": "failed", "note": "Verified rolled back via SHOW MASTER STATUS",
	})
	if recNoTOTP.Code != http.StatusForbidden || !strings.Contains(recNoTOTP.Body.String(), `"sql_exec_step_up_required"`) {
		t.Fatalf("expected 403 sql_exec_step_up_required on prod reconcile without TOTP, got %d %s", recNoTOTP.Code, recNoTOTP.Body.String())
	}

	// Admin reconciles ch3 as failed with a 497-rune multi-byte UTF-8 note (P1 #9 & #10)
	// -> clears committed row counts to 0, stores valid UTF-8 summary, & releases lock!
	cnReconcileNote := "已核实主库事务未提交，数据零变更。" + strings.Repeat("核", 480)
	recOK := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", ch3.ID), adminToken, map[string]any{
		"finalOutcome": "failed",
		"note":         cnReconcileNote,
		"totpCode":     nextStepTOTPCode(t, adminTOTPSecret, clk),
	})
	if recOK.Code != http.StatusOK {
		t.Fatalf("reconcile ch3 = %d %s", recOK.Code, recOK.Body.String())
	}
	var recExec model.ChangeSQLExecution
	if err := json.Unmarshal(recOK.Body.Bytes(), &recExec); err != nil {
		t.Fatalf("decode reconcile ch3: %v", err)
	}
	if recExec.Status != model.SQLExecStatusFailed || recExec.RowsAffected != 0 {
		t.Fatalf("expected reconciled failed execution rowsAffected=0, got status=%q rowsAffected=%d", recExec.Status, recExec.RowsAffected)
	}
	if len(recExec.Steps) != 1 || recExec.Steps[0].RowsAffected != 0 {
		t.Fatalf("expected reconciled failed step rowsAffected=0, got %+v", recExec.Steps)
	}
	if recExec.ReconciliationNote == nil || !utf8.ValidString(*recExec.ReconciliationNote) {
		t.Fatalf("expected valid UTF-8 reconciliation note, got %+v", recExec.ReconciliationNote)
	}
	ch3DoneRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", ch3.ID), adminToken)
	var ch3Done model.ChangeRequest
	_ = json.Unmarshal(ch3DoneRec.Body.Bytes(), &ch3Done)
	if ch3Done.Status != model.ChangeStatusFailed || ch3Done.OutcomeSummary == nil || !utf8.ValidString(*ch3Done.OutcomeSummary) || utf8.RuneCountInString(*ch3Done.OutcomeSummary) > model.MaxChangeOutcomeSummaryRunes {
		t.Fatalf("expected valid UTF-8 truncated parent outcomeSummary, got status=%q summary=%+v", ch3Done.Status, ch3Done.OutcomeSummary)
	}

	// Clear BeforeCommit hook -> ch4 can now acquire lock and execute cleanly!
	parts.SQLExecWorker.Executor().BeforeCommit = nil
	admit4Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch4.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan4.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	})
	if admit4Rec.Code != http.StatusCreated {
		t.Fatalf("admit ch4 after reconcile = %d %s", admit4Rec.Code, admit4Rec.Body.String())
	}
	ex4 := waitForExecutionStatus(ch4.ID, model.SQLExecStatusSucceeded)
	if ex4.RowsAffected != 1 {
		t.Fatalf("expected ex4 rowsAffected=1, got %+v", ex4)
	}
	var s21 string
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 21`, targetSchema)).Scan(&s21); err != nil || s21 != "after_reconcile" {
		t.Fatalf("expected row 21 updated to after_reconcile, got %q err=%v", s21, err)
	}

	// --- Scenario 4 (P0 #3): Pre-mutation table drift check aborts cleanly with ZERO writes ---
	ch5 := createDraft("Pre-mutation table drift check")
	plan5 := compileAndApprove(ch5.ID, "UPDATE orders SET status = 'drifted' WHERE id = 22")
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TRIGGER %s.trg_orders_drift BEFORE UPDATE ON %s.orders
		FOR EACH ROW SET NEW.status = NEW.status
	`, targetSchema, targetSchema))
	t.Cleanup(func() {
		_, _ = adminDB.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s.trg_orders_drift`, targetSchema))
	})
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch5.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan5.PlanSHA256, "totpCode": nextStepTOTPCode(t, editorTOTPSecret, clk),
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit ch5 = %d %s", rec.Code, rec.Body.String())
	}
	ex5 := waitForExecutionStatus(ch5.ID, model.SQLExecStatusFailed)
	if ex5.ErrorCode == nil || *ex5.ErrorCode != model.SQLExecErrPlanMismatch || ex5.RowsAffected != 0 {
		t.Fatalf("expected sql_exec_plan_mismatch zero writes on table drift, got %+v", ex5)
	}
	var s22 string
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 22`, targetSchema)).Scan(&s22); err != nil || s22 != "pending" {
		t.Fatalf("expected row 22 untouched ('pending') on table drift, got %q err=%v", s22, err)
	}
}

func TestV190Wave1_PostgreSQL16_ManagedSQL_And_IMApprovalBlocked(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("execpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_exec_secret_123"),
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

	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_exec_secret_123@%s:%d/execpg?sslmode=disable", pgHost, pgPort)
	pgConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgConn.Close(ctx) }()

	for _, stmt := range []string{
		`CREATE TABLE public.pg_orders (id BIGINT PRIMARY KEY, status TEXT NOT NULL)`,
		`INSERT INTO public.pg_orders (id, status) VALUES (1, 'open'), (2, 'open'), (3, 'open')`,
		`CREATE SCHEMA s2`,
		`CREATE TABLE s2.pg_orders (id BIGINT PRIMARY KEY, status TEXT NOT NULL)`,
		`INSERT INTO s2.pg_orders (id, status) VALUES (10, 'open')`,
		`CREATE TABLE public.parent_orders (id BIGINT PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE TABLE public.child_orders () INHERITS (public.parent_orders)`,
		`INSERT INTO public.parent_orders (id, status) VALUES (1, 'open')`,
		`INSERT INTO public.child_orders (id, status) VALUES (2, 'open')`,
	} {
		if _, err := pgConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	db := setupIsolatedV160DB(t, "ch_v190_w1_pg_exec")
	adminEmail := "v190-pg-admin@example.com"
	editorEmail := "v190-pg-editor@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
			WorkerEnabled: true,
		},
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")

	ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "postgresql",
		"name": "v190-stg-orders-pg", "displayName": "Staging Orders PG16",
		"environmentId": stagingEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "postgresql", "host": pgHost, "port": pgPort},
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("create PG CI = %d %s", ciRec.Code, ciRec.Body.String())
	}
	var pgCI model.Resource
	_ = json.Unmarshal(ciRec.Body.Bytes(), &pgCI)

	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "stg-pg-exec-rw", "resourceId": pgCI.ID, "engine": "postgresql",
		"allowedDatabases": []string{"execpg"}, "allowedModes": []string{"dml_single_tx"},
		"maxDmlRowsPerChange": 50, "dsn": pgAdminDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create PG exec cred = %d %s", credRec.Code, credRec.Body.String())
	}
	var cred model.DBExecCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &cred)

	testRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-execution-credentials/%d/test", cred.ID), adminToken, map[string]any{})
	if testRec.Code != http.StatusOK || !strings.Contains(testRec.Body.String(), `"serverFlavor":"postgresql"`) {
		t.Fatalf("test PG exec cred = %d %s", testRec.Code, testRec.Body.String())
	}

	chRec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
		"title": "Close PG orders 1 and 2", "description": "Staging low-risk managed PG DML",
		"changeType": "database_dml", "riskLevel": "low",
		"resourceId": pgCI.ID, "scopeEnvironmentId": stagingEnvID,
	})
	if chRec.Code != http.StatusCreated {
		t.Fatalf("create PG change = %d %s", chRec.Code, chRec.Body.String())
	}
	var ch model.ChangeRequest
	_ = json.Unmarshal(chRec.Body.Bytes(), &ch)

	planRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch.ID), editorToken, map[string]any{
		"sql": "UPDATE public.pg_orders SET status = 'shipped' WHERE id IN (1, 2)", "execCredentialId": cred.ID, "databaseName": "execpg", "schemaName": "public", "maxAffectedRows": 10,
	})
	if planRec.Code != http.StatusCreated {
		t.Fatalf("compile PG plan = %d %s", planRec.Code, planRec.Body.String())
	}
	var plan model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(planRec.Body.Bytes(), &plan)

	if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch.ID), "", editorToken); rec.Code != http.StatusOK {
		t.Fatalf("submit PG change = %d %s", rec.Code, rec.Body.String())
	}

	// Prove IM one-click approval is UNCONDITIONALLY blocked even for low-risk staging managed_sql!
	imRepo := mysql.NewIMApprovalRepository(db)
	imActor := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}
	_, imErr := imRepo.ProcessIMChangeDecision(ctx, imActor, ch.ID, 0, "approve", "", service.IMApprovalAuditContext{Provider: "feishu"}, time.Now().UTC())
	if imErr == nil || !strings.Contains(imErr.Error(), "production") {
		t.Fatalf("expected IM one-click approval blocked for managed_sql even on staging low-risk, got %v", imErr)
	}

	// Web Console approval pinned to (expectedPrecheckId, expectedPlanSha256).
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch.ID), adminToken, map[string]any{
		"expectedPrecheckId": plan.PrecheckID, "expectedPlanSha256": plan.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve PG change = %d %s", rec.Code, rec.Body.String())
	}

	// Non-prod admission without TOTP succeeds and worker executes against live PostgreSQL 16!
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch.ID), editorToken, map[string]any{
		"expectedPlanSha256": plan.PlanSHA256,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit PG execution = %d %s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(15 * time.Second)
	var ex model.ChangeSQLExecution
	for time.Now().Before(deadline) {
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", ch.ID), adminToken)
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &ex)
			if ex.Status == model.SQLExecStatusSucceeded {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ex.Status != model.SQLExecStatusSucceeded || ex.RowsMatched != 2 || ex.RowsAffected != 2 {
		t.Fatalf("expected PG execution succeeded 2 rows, got %+v", ex)
	}
	if ex.RecoveryCoords == nil || ex.RecoveryCoords.PGWALLSN == "" || ex.RecoveryCoords.PGTxID == "" {
		t.Fatalf("expected PG WAL LSN + txid recovery coordinates, got %+v", ex.RecoveryCoords)
	}

	// Verify live PostgreSQL 16 rows: id 1 & 2 shipped, id 3 still open!
	var p1, p2, p3 string
	if err := pgConn.QueryRow(ctx, `SELECT status FROM public.pg_orders WHERE id = 1`).Scan(&p1); err != nil {
		t.Fatal(err)
	}
	if err := pgConn.QueryRow(ctx, `SELECT status FROM public.pg_orders WHERE id = 2`).Scan(&p2); err != nil {
		t.Fatal(err)
	}
	if err := pgConn.QueryRow(ctx, `SELECT status FROM public.pg_orders WHERE id = 3`).Scan(&p3); err != nil {
		t.Fatal(err)
	}
	if p1 != "shipped" || p2 != "shipped" || p3 != "open" {
		t.Fatalf("unexpected live PG16 rows: id1=%q id2=%q id3=%q", p1, p2, p3)
	}

	// --- P0 #5: PostgreSQL ONLY & table inheritance MUST be rejected at plan compilation ---
	createPGDraft := func(title string) model.ChangeRequest {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title": title, "description": "PG wave 1 regression test",
			"changeType": "database_dml", "riskLevel": "low",
			"resourceId": pgCI.ID, "scopeEnvironmentId": stagingEnvID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create PG draft %q = %d %s", title, rec.Code, rec.Body.String())
		}
		var cr model.ChangeRequest
		_ = json.Unmarshal(rec.Body.Bytes(), &cr)
		return cr
	}

	chReject := createPGDraft("PG ONLY and inheritance rejections")
	for _, badSQL := range []string{
		"UPDATE ONLY public.pg_orders SET status = 'x' WHERE id = 3",
		"UPDATE public.parent_orders SET status = 'x' WHERE id = 1",
		"UPDATE public.child_orders SET status = 'x' WHERE id = 2",
	} {
		rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chReject.ID), editorToken, map[string]any{
			"sql": badSQL, "execCredentialId": cred.ID, "databaseName": "execpg", "schemaName": "public", "maxAffectedRows": 10,
		})
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"sql_exec_plan_rejected"`) {
			t.Fatalf("expected 422 sql_exec_plan_rejected for %q, got %d %s", badSQL, rec.Code, rec.Body.String())
		}
	}

	// --- P0 #4: Database-wide lock across DIFFERENT schemas (public vs s2) in SAME PG database ---
	compileApprovePG := func(chID uint64, schema, sqlStr string) model.ChangeSQLExecutionPlan {
		t.Helper()
		pRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chID), editorToken, map[string]any{
			"sql": sqlStr, "execCredentialId": cred.ID, "databaseName": "execpg", "schemaName": schema, "maxAffectedRows": 10,
		})
		if pRec.Code != http.StatusCreated {
			t.Fatalf("compile PG plan ch%d = %d %s", chID, pRec.Code, pRec.Body.String())
		}
		var pl model.ChangeSQLExecutionPlan
		_ = json.Unmarshal(pRec.Body.Bytes(), &pl)
		if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chID), "", editorToken); rec.Code != http.StatusOK {
			t.Fatalf("submit PG ch%d = %d %s", chID, rec.Code, rec.Body.String())
		}
		if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chID), adminToken, map[string]any{
			"expectedPrecheckId": pl.PrecheckID, "expectedPlanSha256": pl.PlanSHA256,
		}); rec.Code != http.StatusOK {
			t.Fatalf("approve PG ch%d = %d %s", chID, rec.Code, rec.Body.String())
		}
		return pl
	}

	chPub := createPGDraft("PG public schema holds DB lock")
	chS2 := createPGDraft("PG s2 schema contends on same DB")
	planPub := compileApprovePG(chPub.ID, "public", "UPDATE public.pg_orders SET status = 'pub_unk' WHERE id = 3")
	planS2 := compileApprovePG(chS2.ID, "s2", "UPDATE s2.pg_orders SET status = 's2_done' WHERE id = 10")

	parts.SQLExecWorker.Executor().BeforeCommit = func(context.Context, string, string) error {
		return sqlexec.ErrCommitAmbiguous
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chPub.ID), editorToken, map[string]any{
		"expectedPlanSha256": planPub.PlanSHA256,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit chPub = %d %s", rec.Code, rec.Body.String())
	}

	waitPGStatus := func(changeID uint64, want string) model.ChangeSQLExecution {
		t.Helper()
		dl := time.Now().Add(15 * time.Second)
		var out model.ChangeSQLExecution
		for time.Now().Before(dl) {
			rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), adminToken)
			if rec.Code == http.StatusOK {
				_ = json.Unmarshal(rec.Body.Bytes(), &out)
				if out.Status == want {
					return out
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for PG change %d status %q; last=%+v", changeID, want, out)
		return out
	}
	_ = waitPGStatus(chPub.ID, model.SQLExecStatusUnknown)

	// Competing change targeting DIFFERENT schema 's2' in SAME database 'execpg' MUST contend (409 sql_exec_target_busy)!
	busyS2 := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chS2.ID), editorToken, map[string]any{
		"expectedPlanSha256": planS2.PlanSHA256,
	})
	if busyS2.Code != http.StatusConflict || !strings.Contains(busyS2.Body.String(), `"sql_exec_target_busy"`) {
		t.Fatalf("expected 409 sql_exec_target_busy across PG schemas public vs s2, got %d %s", busyS2.Code, busyS2.Body.String())
	}

	// Reconcile chPub as failed -> clears committed rows to 0 and unlocks 'execpg' for s2!
	recPub := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", chPub.ID), adminToken, map[string]any{
		"finalOutcome": "failed",
		"note":         "Verified PG transaction rolled back before commit",
	})
	if recPub.Code != http.StatusOK {
		t.Fatalf("reconcile chPub = %d %s", recPub.Code, recPub.Body.String())
	}
	var recPubExec model.ChangeSQLExecution
	_ = json.Unmarshal(recPub.Body.Bytes(), &recPubExec)
	if recPubExec.RowsAffected != 0 || len(recPubExec.Steps) != 1 || recPubExec.Steps[0].RowsAffected != 0 {
		t.Fatalf("expected PG reconciled failed execution rowsAffected=0, got %+v", recPubExec)
	}

	parts.SQLExecWorker.Executor().BeforeCommit = nil
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chS2.ID), editorToken, map[string]any{
		"expectedPlanSha256": planS2.PlanSHA256,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("admit chS2 after reconcile = %d %s", rec.Code, rec.Body.String())
	}
	exS2 := waitPGStatus(chS2.ID, model.SQLExecStatusSucceeded)
	if exS2.RowsAffected != 1 {
		t.Fatalf("expected chS2 rowsAffected=1, got %+v", exS2)
	}
	var s2Status string
	if err := pgConn.QueryRow(ctx, `SELECT status FROM s2.pg_orders WHERE id = 10`).Scan(&s2Status); err != nil || s2Status != "s2_done" {
		t.Fatalf("expected s2.pg_orders id=10 status='s2_done', got %q err=%v", s2Status, err)
	}
}

func mustLoginWithTOTP(t *testing.T, router http.Handler, email, password, totpCode string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"email": email, "password": password, "totpCode": totpCode})
	req := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login with TOTP (%s) = %d %s", email, rec.Code, rec.Body.String())
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Token == "" {
		t.Fatalf("decode login response: %v %s", err, rec.Body.String())
	}
	return resp.Token
}
