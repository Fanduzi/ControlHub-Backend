//go:build integration

package integration

import (
	"context"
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

func TestV180Wave1_Migration00062DownGuard(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v180_w1_down_guard")
	adminID := insertAuthzTestUser(t, db, "v180-guard-admin@example.com", "admin")

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	assertDownBlocked := func(label, wantSubstr string) {
		t.Helper()
		err := goose.DownTo(db, ".", 61)
		if err == nil {
			t.Fatalf("%s: expected guard_v180_db_diag_down to refuse downgrade to 61", label)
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
	createdGuardRes, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		Name:            "v180-guard-db",
		ResourceType:    "database_instance",
		EnvironmentID:   envID,
		OwnerID:         ownerID,
		LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("insert guard resource: %v", err)
	}
	resID := createdGuardRes.ID

	// 1. db_diagnostic_credentials row blocks downgrade.
	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('guard-cred', 'mysql', 'diagnostic_ro', '0123456789abcdef0123456789abcdef', 'cv1.k1.ct', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("insert cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	assertDownBlocked("db_diagnostic_credentials row", "db_diagnostic_credentials")

	// 2. db_diagnostic_targets row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO db_diagnostic_targets (
			resource_id, target_generation, engine, bound_host, bound_port,
			diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
			created_by_user_id, created_at, updated_at
		) VALUES (?, 1, 'mysql', '10.0.0.10', 3306, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, resID, credID, adminID); err != nil {
		t.Fatalf("insert target: %v", err)
	}
	assertDownBlocked("db_diagnostic_targets row", "db_diagnostic_targets")

	// 2b. Remove target row so db_diagnostic_target_generations row is tested in isolation.
	if _, err := db.Exec(`DELETE FROM db_diagnostic_targets`); err != nil {
		t.Fatalf("clear targets before generation guard check: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO db_diagnostic_target_generations (
			resource_id, last_generation, updated_at
		) VALUES (?, 1, UTC_TIMESTAMP(6))
	`, resID); err != nil {
		t.Fatalf("insert target generation: %v", err)
	}
	assertDownBlocked("db_diagnostic_target_generations row", "db_diagnostic_target_generations")

	// 3. db_diagnostic_snapshots row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO db_diagnostic_snapshots (
			resource_id, target_generation, engine, server_flavor, captured_at, status, summary_json
		) VALUES (?, 1, 'mysql', 'mysql_80', UTC_TIMESTAMP(6), 'healthy', JSON_OBJECT())
	`, resID); err != nil {
		t.Fatalf("insert snapshot: %v", err)
	}
	assertDownBlocked("db_diagnostic_snapshots row", "db_diagnostic_snapshots")

	// 4. db_remediation_actions row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO db_remediation_actions (
			action_key, idempotency_key, resource_id, target_generation,
			engine, action_kind, target_session_ref, observation_handle_sha256,
			fingerprint_json, reason, actor_user_id, step_up_proof_ref, status,
			created_at, updated_at
		) VALUES ('DBREM-GUARD-1', 'idem-guard-1', ?, 1, 'mysql', 'mysql_kill_query', '99', ?, JSON_OBJECT(), 'guard', ?, 'proof-1', 'intent_committed', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, resID, strings.Repeat("a", 64), adminID); err != nil {
		t.Fatalf("insert remediation action: %v", err)
	}
	assertDownBlocked("db_remediation_actions row", "db_remediation_actions")

	// Clean all 5 new tables and test ops_scheduled_jobs / runs with db_diagnostics_sweep.
	for _, stmt := range []string{
		`DELETE FROM db_remediation_actions`,
		`DELETE FROM db_diagnostic_snapshots`,
		`DELETE FROM db_diagnostic_targets`,
		`DELETE FROM db_diagnostic_target_generations`,
		`DELETE FROM db_diagnostic_credentials`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	jobExec, err := db.Exec(`
		INSERT INTO ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			config_json, status, next_run_at, claimable_at, version, created_by_user_id,
			created_at, updated_at
		) VALUES ('guard-diag-sweep', '', 'db_diagnostics_sweep', '*/5 * * * *', 'UTC', 1, 1, JSON_OBJECT(), 'idle', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("insert db_diagnostics_sweep job: %v", err)
	}
	jobID, _ := jobExec.LastInsertId()
	assertDownBlocked("ops_scheduled_jobs db_diagnostics_sweep", "ops_scheduled_jobs")

	if _, err := db.Exec(`
		INSERT INTO ops_scheduled_job_runs (
			job_id, job_kind, trigger_source, replica_id, status, started_at
		) VALUES (?, 'db_diagnostics_sweep', 'schedule', 'rep-1', 'succeeded', UTC_TIMESTAMP(6))
	`, jobID); err != nil {
		t.Fatalf("insert db_diagnostics_sweep run: %v", err)
	}
	assertDownBlocked("ops_scheduled_job_runs db_diagnostics_sweep", "ops_scheduled_job_runs")

	if _, err := db.Exec(`DELETE FROM ops_scheduled_job_runs`); err != nil {
		t.Fatalf("clear runs: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM ops_scheduled_jobs`); err != nil {
		t.Fatalf("clear jobs: %v", err)
	}

	// Clean DownTo(61) -> UpTo(62) must succeed!
	if err := goose.DownTo(db, ".", 61); err != nil {
		t.Fatalf("clean DownTo(61): %v", err)
	}
	if err := goose.UpTo(db, ".", 62); err != nil {
		t.Fatalf("re-apply UpTo(62): %v", err)
	}
}

func TestV180Wave1_MySQLLiveDiagnostics_BlockingTree_ZeroLeak_Drift_MFA_AndScope(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v180_w1_live_diag")
	adminDB := setupTestDB(t)

	// Provision a separate target schema + least-privilege diagnostic_ro MySQL user + overprivileged user.
	const (
		targetSchema    = "ch_v180_diag_target"
		roUser          = "v180_diag_ro"
		roPass          = "diag-ro-secret-pass-v180"
		overUser        = "v180_diag_over"
		overPass        = "diag-over-secret-pass-v180"
		sentinelRowVal  = "SENTINEL_SECRET_ROW_VALUE_V180_999"
		sentinelSQLText = "SENTINEL_SECRET_SQL_V180_888"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.diag_lock_demo (
			id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
			secret_col VARCHAR(128) NOT NULL,
			note VARCHAR(128) NOT NULL,
			KEY idx_secret_col (secret_col)
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.diag_lock_demo (id, secret_col, note) VALUES (1, '%s', 'initial')
	`, targetSchema, sentinelRowVal))

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, overUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, overUser, overPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, overUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT, INSERT, DROP ON *.* TO '%s'@'%%'`, overUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, overUser))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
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

	overCfg := *dsnCfg
	overCfg.User = overUser
	overCfg.Passwd = overPass
	overCfg.DBName = ""
	overCfg.MultiStatements = false
	overDSN := overCfg.FormatDSN()

	// Seed users, environments, teams, and target database_instance CI.
	adminEmail := "v180-admin@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	scopedAllowEmail := "v180-scoped-allow@example.com"
	scopedAllowID := insertAuthzTestUser(t, db, scopedAllowEmail, "editor")
	scopedDenyEmail := "v180-scoped-deny@example.com"
	scopedDenyID := insertAuthzTestUser(t, db, scopedDenyEmail, "editor")

	var prodEnvID, stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	// Scope scopedAllowID to stagingEnvID (target's env) and scopedDenyID to prodEnvID (different env).
	resRepo := mysql.NewResourceRepository(db)
	createdRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name:            "v180-live-mysql",
		ResourceType:    "database_instance",
		EnvironmentID:   stagingEnvID,
		OwnerID:         ownerID,
		LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), createdRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile: %v", err)
	}

	// Build teams and scopes for scoped users.
	teamAllowRes, err := db.Exec(`INSERT INTO teams (slug, name, description, version, created_at, updated_at) VALUES ('v180-allow', 'V180 Allow', '', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert team allow: %v", err)
	}
	teamAllowID, _ := teamAllowRes.LastInsertId()
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_members (team_id, user_id, role, source) VALUES (%d, %d, 'member', 'manual')`, teamAllowID, scopedAllowID))
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (%d, %d, NULL)`, teamAllowID, stagingEnvID))
	mustExec(t, db, fmt.Sprintf(`UPDATE users SET access_mode = 'scoped' WHERE id = %d`, scopedAllowID))

	teamDenyRes, err := db.Exec(`INSERT INTO teams (slug, name, description, version, created_at, updated_at) VALUES ('v180-deny', 'V180 Deny', '', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert team deny: %v", err)
	}
	teamDenyID, _ := teamDenyRes.LastInsertId()
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_members (team_id, user_id, role, source) VALUES (%d, %d, 'member', 'manual')`, teamDenyID, scopedDenyID))
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (%d, %d, NULL)`, teamDenyID, prodEnvID))
	mustExec(t, db, fmt.Sprintf(`UPDATE users SET access_mode = 'scoped' WHERE id = %d`, scopedDenyID))

	// Boot ControlHub server in nonproduction mode allowing loopback for Testcontainers MySQL.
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
	scopedAllowToken := mustLogin(t, router, scopedAllowEmail, "secret123")
	scopedDenyToken := mustLogin(t, router, scopedDenyEmail, "secret123")

	// 1. Create least-privilege diagnostic_ro credential & probe it.
	createCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v180-live-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": roDSN,
	})
	if createCredRec.Code != http.StatusCreated {
		t.Fatalf("create ro cred = %d %s", createCredRec.Code, createCredRec.Body.String())
	}
	if strings.Contains(createCredRec.Body.String(), roPass) {
		t.Fatal("credential create response leaked password!")
	}
	var roCred model.DBDiagCredential
	_ = json.Unmarshal(createCredRec.Body.Bytes(), &roCred)

	testCredRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-diagnostic-credentials/%d/test", roCred.ID), adminToken, map[string]any{})
	if testCredRec.Code != http.StatusOK {
		t.Fatalf("test ro cred = %d %s", testCredRec.Code, testCredRec.Body.String())
	}
	var testRes model.DBDiagCredentialTestResult
	_ = json.Unmarshal(testCredRec.Body.Bytes(), &testRes)
	if !testRes.Reachable || testRes.Overprivileged || testRes.Capabilities.Sessions != model.DBDiagCapAvailable ||
		testRes.Capabilities.Locks != model.DBDiagCapAvailable || testRes.Capabilities.Replication != model.DBDiagCapAvailable ||
		testRes.Capabilities.SlowDigests != model.DBDiagCapAvailable {
		t.Fatalf("unexpected ro capability probe result: %+v", testRes)
	}

	// 2. Overprivileged diagnostic_ro credential warns in nonprod, and rejects 422 in production!
	createOverRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v180-live-over", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": overDSN,
	})
	if createOverRec.Code != http.StatusCreated {
		t.Fatalf("create over cred = %d %s", createOverRec.Code, createOverRec.Body.String())
	}
	var overCred model.DBDiagCredential
	_ = json.Unmarshal(createOverRec.Body.Bytes(), &overCred)

	testOverNonProd := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/db-diagnostic-credentials/%d/test", overCred.ID), adminToken, map[string]any{})
	if testOverNonProd.Code != http.StatusOK {
		t.Fatalf("nonprod test overprivileged = %d %s, want 200 with warning", testOverNonProd.Code, testOverNonProd.Body.String())
	}
	var overNonProdRes model.DBDiagCredentialTestResult
	_ = json.Unmarshal(testOverNonProd.Body.Bytes(), &overNonProdRes)
	if !overNonProdRes.Overprivileged || len(overNonProdRes.Warnings) == 0 {
		t.Fatalf("expected nonprod overprivileged warning, got %+v", overNonProdRes)
	}

	// Verify production mode strictly rejects plaintext / skip-verify DSNs at credential creation.
	prodDeps, prodParts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  true,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer prodParts.Close()
	prodRouter := api.NewRouter(prodDeps)
	for _, weakSuffix := range []string{"", "?tls=false", "?tls=skip-verify", "?tls=preferred"} {
		weakRec := doWave2JSON(t, prodRouter, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
			"name": "v180-prod-weak-" + weakSuffix, "engine": "mysql", "credentialKind": "diagnostic_ro",
			"dsn": fmt.Sprintf("%s:%s@tcp(%s:%d)/%s", roUser, roPass, dsnHost, dsnPort, weakSuffix),
		})
		if weakRec.Code != http.StatusBadRequest || !strings.Contains(weakRec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("prod weak TLS %q = %d %s, want 400 validation_failed", weakSuffix, weakRec.Code, weakRec.Body.String())
		}
	}

	// Verify rename preserves last-test metadata, while DSN rotation clears all 4 last-test columns (P1-10).
	renameRec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/db-diagnostic-credentials/%d", roCred.ID), adminToken, map[string]any{
		"name": "v180-live-ro-renamed",
	})
	if renameRec.Code != http.StatusOK {
		t.Fatalf("rename ro cred = %d %s", renameRec.Code, renameRec.Body.String())
	}
	var renamedCred model.DBDiagCredential
	_ = json.Unmarshal(renameRec.Body.Bytes(), &renamedCred)
	if renamedCred.LastTestedAt == nil || renamedCred.LastTestFlavor == nil || renamedCred.LastCapabilities == nil {
		t.Fatalf("rename must preserve last-test metadata, got %+v", renamedCred)
	}
	rotSameRec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/db-diagnostic-credentials/%d", roCred.ID), adminToken, map[string]any{
		"dsn": roDSN,
	})
	if rotSameRec.Code != http.StatusOK {
		t.Fatalf("rotate ro cred = %d %s", rotSameRec.Code, rotSameRec.Body.String())
	}
	var rotatedCred model.DBDiagCredential
	_ = json.Unmarshal(rotSameRec.Body.Bytes(), &rotatedCred)
	if rotatedCred.LastTestedAt != nil || rotatedCred.LastTestFlavor != nil || rotatedCred.LastTestVersion != nil || rotatedCred.LastCapabilities != nil {
		t.Fatalf("DSN rotation must clear last-test metadata, got %+v", rotatedCred)
	}

	// 3. Bind target CI to roCred.
	createTargetRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId": createdRes.ID, "engine": "mysql", "diagCredentialId": roCred.ID,
	})
	if createTargetRec.Code != http.StatusCreated {
		t.Fatalf("create target = %d %s", createTargetRec.Code, createTargetRec.Body.String())
	}
	var target model.DBDiagTarget
	_ = json.Unmarshal(createTargetRec.Body.Bytes(), &target)
	if target.TargetGeneration != 1 || target.BoundHost != dsnHost || target.BoundPort != dsnPort {
		t.Fatalf("unexpected bound target: %+v", target)
	}

	// Bound credential cannot be deleted -> 409 db_diag_credential_in_use.
	delInUse := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/db-diagnostic-credentials/%d", roCred.ID), adminToken)
	if delInUse.Code != http.StatusConflict || !strings.Contains(delInUse.Body.String(), `"error":"db_diag_credential_in_use"`) {
		t.Fatalf("delete in-use cred = %d %s, want 409 db_diag_credential_in_use", delInUse.Code, delInUse.Body.String())
	}

	// 4. Create a LIVE two-session InnoDB row-lock wait carrying secret sentinel values!
	targetDB := openNamedTestDB(t, targetSchema)
	defer targetDB.Close()

	ctx := context.Background()
	connA, err := targetDB.Conn(ctx)
	if err != nil {
		t.Fatalf("open connA: %v", err)
	}
	defer connA.Close()
	connB, err := targetDB.Conn(ctx)
	if err != nil {
		t.Fatalf("open connB: %v", err)
	}
	defer connB.Close()

	var connAID, connBID uint64
	if err := connA.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&connAID); err != nil {
		t.Fatalf("connA id: %v", err)
	}
	if err := connB.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&connBID); err != nil {
		t.Fatalf("connB id: %v", err)
	}
	if _, err := connB.ExecContext(ctx, `SET SESSION innodb_lock_wait_timeout = 30`); err != nil {
		t.Fatalf("set lock wait timeout: %v", err)
	}

	txA, err := connA.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin txA: %v", err)
	}
	defer func() { _ = txA.Rollback() }()
	var lockedID uint64
	if err := txA.QueryRowContext(ctx, fmt.Sprintf(`SELECT id FROM diag_lock_demo WHERE secret_col = '%s' FOR UPDATE`, sentinelRowVal)).Scan(&lockedID); err != nil {
		t.Fatalf("txA SELECT FOR UPDATE: %v", err)
	}

	// Launch Session B in background to block on Session A's row lock.
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		txB, txErr := connB.BeginTx(waiterCtx, nil)
		if txErr != nil {
			return
		}
		_, _ = txB.ExecContext(waiterCtx, fmt.Sprintf(`UPDATE diag_lock_demo SET note = '%s' WHERE id = 1`, sentinelSQLText))
		_ = txB.Rollback()
	}()

	// Wait until InnoDB registers the lock wait in performance_schema.data_lock_waits.
	waitReady := false
	for i := 0; i < 40; i++ {
		var cnt int
		if err := adminDB.QueryRow(`SELECT COUNT(*) FROM performance_schema.data_lock_waits`).Scan(&cnt); err == nil && cnt > 0 {
			waitReady = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !waitReady {
		t.Fatal("timed out waiting for two-session InnoDB lock wait to materialize")
	}

	// 5. Call live GET /databases/{id}/diagnostics/overview as Global Admin!
	ovRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", createdRes.ID), adminToken)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("admin overview = %d %s", ovRec.Code, ovRec.Body.String())
	}
	var ov model.DBDiagOverviewResponse
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if ov.DetailRedactedByScope {
		t.Fatal("global admin overview must NOT be redacted by scope")
	}
	if ov.Locks.Status != model.DBDiagCapAvailable || ov.Locks.BlockedSessions == nil || *ov.Locks.BlockedSessions < 1 ||
		ov.Locks.RootBlockerCount == nil || *ov.Locks.RootBlockerCount < 1 || len(ov.Locks.BlockingWaits) < 1 {
		t.Fatalf("expected live blocking tree, got %+v", ov.Locks)
	}
	foundEdge := false
	for _, e := range ov.Locks.BlockingWaits {
		if e.BlockerSessionID == strconv.FormatUint(connAID, 10) && e.WaiterSessionID == strconv.FormatUint(connBID, 10) {
			foundEdge = true
			break
		}
	}
	if !foundEdge {
		t.Fatalf("expected blocking edge blocker=%d -> waiter=%d in %+v", connAID, connBID, ov.Locks.BlockingWaits)
	}
	if ov.Replication.Status != model.DBDiagCapAvailable || ov.Replication.Role != model.DBDiagRoleStandalone {
		t.Fatalf("expected available standalone replication, got %+v", ov.Replication)
	}
	if ov.SlowDigests.Status != model.DBDiagCapAvailable {
		t.Fatalf("expected available slowDigests, got %+v", ov.SlowDigests)
	}

	// 6. Scoped non-admin editor WITH access gets redacted whole-instance rows + intact aggregates!
	scopedAllowRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", createdRes.ID), scopedAllowToken)
	if scopedAllowRec.Code != http.StatusOK {
		t.Fatalf("scoped allow overview = %d %s", scopedAllowRec.Code, scopedAllowRec.Body.String())
	}
	var scopedOv model.DBDiagOverviewResponse
	_ = json.Unmarshal(scopedAllowRec.Body.Bytes(), &scopedOv)
	if !scopedOv.DetailRedactedByScope || len(scopedOv.Locks.Sessions) != 0 || len(scopedOv.Locks.BlockingWaits) != 0 || len(scopedOv.SlowDigests.Items) != 0 {
		t.Fatalf("scoped non-admin MUST have whole-instance detail redacted: %+v", scopedOv)
	}
	if scopedOv.Locks.BlockedSessions == nil || *scopedOv.Locks.BlockedSessions < 1 {
		t.Fatalf("scoped non-admin must still receive blockedSessions aggregate, got %+v", scopedOv.Locks)
	}

	// 7. Scoped non-admin editor WITHOUT access gets 404 (no existence leak!).
	scopedDenyRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", createdRes.ID), scopedDenyToken)
	if scopedDenyRec.Code != http.StatusNotFound || !strings.Contains(scopedDenyRec.Body.String(), `"error":"db_diag_target_not_found"`) {
		t.Fatalf("out-of-scope overview = %d %s, want 404 db_diag_target_not_found", scopedDenyRec.Code, scopedDenyRec.Body.String())
	}

	// Release lock wait cleanly before history/drift/MFA checks.
	_ = txA.Rollback()
	cancelWaiter()
	<-waiterDone

	// 8. Check History + SENTINEL ZERO-LEAK PROOF across overview, snapshots, history, and audit_events!
	histRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/history", createdRes.ID), adminToken)
	if histRec.Code != http.StatusOK {
		t.Fatalf("history = %d %s", histRec.Code, histRec.Body.String())
	}
	var hist model.DBDiagHistoryResponse
	_ = json.Unmarshal(histRec.Body.Bytes(), &hist)
	if hist.TargetGeneration != 1 || len(hist.Items) < 2 {
		t.Fatalf("expected >= 2 generation-1 snapshots in history, got %+v", hist)
	}

	var allSnapshotsText, allAuditsText strings.Builder
	snapRows, err := db.Query(`SELECT CAST(summary_json AS CHAR) FROM db_diagnostic_snapshots`)
	if err != nil {
		t.Fatalf("query snapshots: %v", err)
	}
	for snapRows.Next() {
		var s string
		_ = snapRows.Scan(&s)
		allSnapshotsText.WriteString(s)
	}
	_ = snapRows.Close()

	auditRows, err := db.Query(`SELECT COALESCE(CAST(changes AS CHAR), '') FROM audit_events`)
	if err != nil {
		t.Fatalf("query audit_events: %v", err)
	}
	for auditRows.Next() {
		var s string
		_ = auditRows.Scan(&s)
		allAuditsText.WriteString(s)
	}
	_ = auditRows.Close()

	for _, sentinel := range []string{sentinelRowVal, sentinelSQLText, roPass, overPass} {
		for label, blob := range map[string]string{
			"overview response": ovRec.Body.String(),
			"history response":  histRec.Body.String(),
			"snapshots table":   allSnapshotsText.String(),
			"audit_events":      allAuditsText.String(),
		} {
			if strings.Contains(blob, sentinel) {
				t.Fatalf("PRIVACY/SECRET LEAK: sentinel %q found in %s!", sentinel, label)
			}
		}
	}

	// 9. Production MFA enforcement (fail-closed): move CI to production env + enable policy -> 403 mfa_enrollment_required!
	mustExec(t, db, fmt.Sprintf(`UPDATE resources SET environment_id = %d WHERE id = %d`, prodEnvID, createdRes.ID))
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)
	mfaOvRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", createdRes.ID), adminToken)
	if mfaOvRec.Code != http.StatusForbidden || !strings.Contains(mfaOvRec.Body.String(), `"error":"mfa_enrollment_required"`) {
		t.Fatalf("prod overview without MFA = %d %s, want 403 mfa_enrollment_required", mfaOvRec.Code, mfaOvRec.Body.String())
	}
	mfaHistRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/history", createdRes.ID), adminToken)
	if mfaHistRec.Code != http.StatusForbidden || !strings.Contains(mfaHistRec.Body.String(), `"error":"mfa_enrollment_required"`) {
		t.Fatalf("prod history without MFA = %d %s, want 403 mfa_enrollment_required", mfaHistRec.Code, mfaHistRec.Body.String())
	}
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 0 WHERE id = 1`)

	// 10. Live CMDB endpoint drift -> 409 db_diag_target_drift!
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), createdRes.ID, "mysql", "8.0.40", "10.99.99.99", dsnPort, "primary"); err != nil {
		t.Fatalf("drift profile host: %v", err)
	}
	driftRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/overview", createdRes.ID), adminToken)
	if driftRec.Code != http.StatusConflict || !strings.Contains(driftRec.Body.String(), `"error":"db_diag_target_drift"`) {
		t.Fatalf("drifted target overview = %d %s, want 409 db_diag_target_drift", driftRec.Code, driftRec.Body.String())
	}

	// Rebind endpoint after rotating credential DSN -> targetGeneration bumps to 2 and history is isolated!
	driftedCfg := roCfg
	driftedCfg.Addr = fmt.Sprintf("10.99.99.99:%d", dsnPort)
	rotRec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/db-diagnostic-credentials/%d", roCred.ID), adminToken, map[string]any{
		"dsn": driftedCfg.FormatDSN(),
	})
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate cred dsn = %d %s", rotRec.Code, rotRec.Body.String())
	}
	rebindRec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/db-diagnostic-targets/%d", target.ID), adminToken, map[string]any{
		"rebindEndpoint": true,
	})
	if rebindRec.Code != http.StatusOK {
		t.Fatalf("rebind target = %d %s", rebindRec.Code, rebindRec.Body.String())
	}
	var rebound model.DBDiagTarget
	_ = json.Unmarshal(rebindRec.Body.Bytes(), &rebound)
	if rebound.TargetGeneration != 2 || rebound.BoundHost != "10.99.99.99" {
		t.Fatalf("expected generation=2 boundHost=10.99.99.99, got %+v", rebound)
	}
	histGen2Rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/diagnostics/history", createdRes.ID), adminToken)
	if histGen2Rec.Code != http.StatusOK {
		t.Fatalf("history gen2 = %d %s", histGen2Rec.Code, histGen2Rec.Body.String())
	}
	var histGen2 model.DBDiagHistoryResponse
	_ = json.Unmarshal(histGen2Rec.Body.Bytes(), &histGen2)
	if histGen2.TargetGeneration != 2 || len(histGen2.Items) != 0 {
		t.Fatalf("expected 0 generation-1 snapshots visible after rebind to generation 2, got %+v", histGen2)
	}

	// 11. Partial thresholds object rejected with 400 validation_failed (P1-13).
	partialThreshRec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/db-diagnostic-targets/%d", target.ID), adminToken, map[string]any{
		"thresholds": map[string]any{"lockWaitWarningMs": 1000},
	})
	if partialThreshRec.Code != http.StatusBadRequest || !strings.Contains(partialThreshRec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("partial thresholds update = %d %s, want 400 validation_failed", partialThreshRec.Code, partialThreshRec.Body.String())
	}

	// 12. P0-1: Delete + recreate target (even with 0 gen-2 snapshots!) MUST allocate generation 3, never reuse 1 or 2,
	// and a late snapshot completion from stale generation 1 MUST NOT persist.
	delTargetRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/db-diagnostic-targets/%d", target.ID), adminToken)
	if delTargetRec.Code != http.StatusNoContent {
		t.Fatalf("delete target = %d %s", delTargetRec.Code, delTargetRec.Body.String())
	}
	recreateTargetRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId": createdRes.ID, "engine": "mysql", "diagCredentialId": roCred.ID,
	})
	if recreateTargetRec.Code != http.StatusCreated {
		t.Fatalf("recreate target = %d %s", recreateTargetRec.Code, recreateTargetRec.Body.String())
	}
	var recreatedTarget model.DBDiagTarget
	_ = json.Unmarshal(recreateTargetRec.Body.Bytes(), &recreatedTarget)
	if recreatedTarget.TargetGeneration != 3 {
		t.Fatalf("delete+recreate generation = %d, want 3 (must never reuse gen 1 or 2)", recreatedTarget.TargetGeneration)
	}

	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	staleWrite, err := diagRepo.RecordOverviewSnapshot(ctx, service.DBDiagOverviewSnapshotWrite{
		ResourceID:         createdRes.ID,
		ExpectedGeneration: 1,
		Engine:             "mysql",
		ServerFlavor:       model.DBDiagFlavorMySQL80,
		CapturedAt:         time.Now().UTC(),
		Status:             model.DBDiagStatusHealthy,
		SummaryJSON:        `{"status":"healthy","deadlockTotal":99}`,
	})
	if err != nil {
		t.Fatalf("stale RecordOverviewSnapshot: %v", err)
	}
	if staleWrite.Persisted || !staleWrite.StaleBinding {
		t.Fatalf("stale gen-1 snapshot must be skipped cleanly, got %+v", staleWrite)
	}

	// 13. P1-12: Real MySQL serialized deadlock delta ordered strictly by target
	//     measurement timestamp (deadlockMeasuredAt) with matching measurable-row
	//     predicate across both hasNewer and priorBaseline.
	baseT := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	writeDL := func(capturedAt, measuredAt time.Time, total uint64) service.DBDiagOverviewSnapshotWriteResult {
		t.Helper()
		tot := total
		mAt := measuredAt
		res, wErr := diagRepo.RecordOverviewSnapshot(ctx, service.DBDiagOverviewSnapshotWrite{
			ResourceID:         createdRes.ID,
			ExpectedGeneration: 3,
			Engine:             "mysql",
			ServerFlavor:       model.DBDiagFlavorMySQL80,
			CapturedAt:         capturedAt,
			Status:             model.DBDiagStatusHealthy,
			DeadlockTotal:      &tot,
			DeadlockMeasuredAt: &mAt,
			SummaryJSON: fmt.Sprintf(
				`{"status":"healthy","deadlockTotal":%d,"deadlockMeasuredAt":"%s"}`,
				tot, service.FormatDBDiagMeasuredAt(mAt),
			),
		})
		if wErr != nil {
			t.Fatalf("RecordOverviewSnapshot(total=%d): %v", total, wErr)
		}
		return res
	}
	// Baseline: (t0, 10) -> delta=nil.
	if r := writeDL(baseT, baseT, 10); !r.Persisted || r.DeadlockDelta != nil {
		t.Fatalf("first gen-3 deadlock snapshot expected delta=nil, got %+v", r)
	}
	// Case A: Reversed request vs measurement order!
	// A starts first (capturedAt=t+1s), measures LATER (t+200ms, total=11) and commits FIRST -> delta=1.
	if r := writeDL(baseT.Add(1*time.Second), baseT.Add(200*time.Millisecond), 11); r.DeadlockDelta == nil || *r.DeadlockDelta != 1 {
		t.Fatalf("Case A request A expected delta=1, got %+v", r)
	}
	// B starts second (capturedAt=t+2s), measured EARLIER (t+100ms, total=10) and commits SECOND -> hasNewer sees A -> delta=nil.
	if r := writeDL(baseT.Add(2*time.Second), baseT.Add(100*time.Millisecond), 10); r.DeadlockDelta != nil {
		t.Fatalf("Case A request B (earlier measurement committing after A) expected delta=nil, got %+v", r)
	}
	// C measures at t+300ms with total=11 -> priorBaseline orders by deadlockMeasuredAt DESC -> picks A (11) -> delta=0!
	if r := writeDL(baseT.Add(3*time.Second), baseT.Add(300*time.Millisecond), 11); r.DeadlockDelta == nil || *r.DeadlockDelta != 0 {
		t.Fatalf("Case A request C expected delta=0 (no double warning!), got %+v", r)
	}
	// Equal-timestamp tie at t+300ms with total=11 -> delta=0.
	if r := writeDL(baseT.Add(3*time.Second), baseT.Add(300*time.Millisecond), 11); r.DeadlockDelta == nil || *r.DeadlockDelta != 0 {
		t.Fatalf("equal-timestamp 11 reading expected delta=0, got %+v", r)
	}

	// Case B: Newer unreachable snapshot (no deadlockTotal/deadlockMeasuredAt) commits BEFORE valid sample!
	errUnreach := "db_diag_unreachable"
	if r, wErr := diagRepo.RecordOverviewSnapshot(ctx, service.DBDiagOverviewSnapshotWrite{
		ResourceID:         createdRes.ID,
		ExpectedGeneration: 3,
		Engine:             "mysql",
		ServerFlavor:       model.DBDiagFlavorUnknown,
		CapturedAt:         baseT.Add(10 * time.Second),
		Status:             model.DBDiagStatusUnreachable,
		SummaryJSON:        `{"status":"unreachable"}`,
		ErrorCode:          &errUnreach,
	}); wErr != nil || !r.Persisted {
		t.Fatalf("Case B unreachable snapshot write: res=%+v err=%v", r, wErr)
	}
	// Valid sample measured at t+5s (earlier than unreachable row's t+10s) with total=21 MUST compute delta=10!
	if r := writeDL(baseT.Add(5*time.Second), baseT.Add(5*time.Second), 21); r.DeadlockDelta == nil || *r.DeadlockDelta != 10 {
		t.Fatalf("Case B sample after newer unreachable row must preserve delta=10, got %+v", r)
	}
	// Follow-up at t+12s with total=21 -> delta=0 (exactly one critical increase of 10).
	if r := writeDL(baseT.Add(12*time.Second), baseT.Add(12*time.Second), 21); r.DeadlockDelta == nil || *r.DeadlockDelta != 0 {
		t.Fatalf("Case B follow-up expected delta=0, got %+v", r)
	}

	// Real counter reset (2 < 21) -> delta=nil, then next reading (3 vs 2) -> delta=1!
	if r := writeDL(baseT.Add(15*time.Second), baseT.Add(15*time.Second), 2); r.DeadlockDelta != nil {
		t.Fatalf("counter reset (2 < 21) must leave delta=nil, got %+v", r)
	}
	if r := writeDL(baseT.Add(20*time.Second), baseT.Add(20*time.Second), 3); r.DeadlockDelta == nil || *r.DeadlockDelta != 1 {
		t.Fatalf("reading after reset (3 vs 2) expected delta=1, got %+v", r)
	}
}
