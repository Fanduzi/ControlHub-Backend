//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

type v1240ShiftClock struct {
	mu     sync.RWMutex
	offset time.Duration
}

func (c *v1240ShiftClock) Now() time.Time {
	c.mu.RLock()
	d := c.offset
	c.mu.RUnlock()
	return time.Now().UTC().Add(d)
}

func (c *v1240ShiftClock) SetOffset(d time.Duration) {
	c.mu.Lock()
	c.offset = d
	c.mu.Unlock()
}

func setupV1240ControlPlane(t *testing.T, dbName string) *v190W2Env {
	t.Helper()
	db := setupIsolatedV160DB(t, dbName)
	adminEmail := dbName + "-admin@example.com"
	editorEmail := dbName + "-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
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
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	t.Cleanup(func() { parts.Close() })
	router := api.NewRouter(deps)
	return &v190W2Env{
		t:           t,
		db:          db,
		router:      router,
		parts:       parts,
		adminToken:  mustLogin(t, router, adminEmail, "secret123"),
		editorToken: mustLogin(t, router, editorEmail, "secret123"),
		stagingEnv:  stagingEnvID,
		ownerID:     ownerID,
	}
}

func TestV1240_Migration00076_GuardAndUpDownUp(t *testing.T) {
	const guardSchema = "ch_v1240_mig_76_guard"
	admin := setupTestDB(t)
	dropDatabase(t, admin, guardSchema)
	createDatabase(t, admin, guardSchema)
	t.Cleanup(func() { dropDatabase(t, admin, guardSchema) })

	db := openNamedTestDB(t, guardSchema)
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 76); err != nil {
		t.Fatalf("goose.UpTo(76): %v", err)
	}
	assertUpgradeSchemaVersion(t, db, 76)

	if !tableExists(t, db, "db_cluster_maintenance_locks") {
		t.Fatal("db_cluster_maintenance_locks missing after UpTo(76)")
	}
	for _, chk := range []string{"chk_csep_mode", "chk_cse_mode", "chk_srpst_exec_mode", "chk_srrt_exec_mode"} {
		var clause string
		if err := db.QueryRow(`
			SELECT CHECK_CLAUSE FROM information_schema.CHECK_CONSTRAINTS
			WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_NAME = ?
		`, chk).Scan(&clause); err != nil {
			t.Fatalf("read check %s: %v", chk, err)
		}
		if !strings.Contains(clause, "throttled_archive") || !strings.Contains(clause, "ghost_orphan_cleanup") {
			t.Fatalf("%s missing v1.24.0 modes: %s", chk, clause)
		}
	}

	adminID := insertAuthzTestUser(t, db, "v1240-mig-admin@example.com", "admin")
	now := time.Now().UTC().Truncate(time.Microsecond)
	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("lookup env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(db)
	dbRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql",
		Name: "v1240-mig-mysql", DisplayName: "v1240 Mig MySQL",
		EnvironmentID: envID, OwnerID: ownerID,
		LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}

	// 1. Guard refuses DownTo(75) when db_ddl_runners contains ghost_orphan_cleanup.
	mustExec(t, db, `
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			pinned_image_digest, status, version, created_by_user_id, created_at, updated_at
		) VALUES ('v1240-guard-runner', 'rk_v1240_guard', ?, '[]', '["ghost_orphan_cleanup"]', '', 'active', 1, ?, ?, ?)
	`, strings.Repeat("a", 64), adminID, now, now)
	if err := goose.DownTo(db, ".", 75); err == nil || !strings.Contains(err.Error(), "db_ddl_runners") {
		t.Fatalf("expected guard_v124_down refusal for db_ddl_runners, got: %v", err)
	}
	mustExec(t, db, `DELETE FROM db_ddl_runners WHERE runner_key = 'rk_v1240_guard'`)

	// 2. Guard refuses DownTo(75) when db_execution_credentials contains throttled_archive.
	credRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, allowed_databases_json, allowed_modes_json,
			bound_host, bound_port, secret_ref, dsn_ciphertext, key_id,
			enabled, max_dml_rows_per_change, policy_version, version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1240-guard-cred', ?, 'mysql', '["shop"]', '["throttled_archive"]',
		          '10.0.0.10', 3306, '0123456789abcdef0123456789abcdef', 'cv1.k1.stub', 'k1',
		          1, 10000, 1, 1, ?, ?, ?, ?)
	`, dbRes.ID, adminID, now, now, now)
	credID, _ := credRes.LastInsertId()
	if err := goose.DownTo(db, ".", 75); err == nil || !strings.Contains(err.Error(), "db_execution_credentials") {
		t.Fatalf("expected guard_v124_down refusal for db_execution_credentials, got: %v", err)
	}

	// Switch credential allowed_modes to dml_single_tx so we can test plan + lock guards independently.
	mustExec(t, db, `UPDATE db_execution_credentials SET allowed_modes_json = '["dml_single_tx"]' WHERE id = ?`, credID)

	// Seed change + precheck + plan + execution + cluster lock row.
	chgRes := mustExecResult(t, db, `
		INSERT INTO change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			resource_id, spec_sha256, requester_user_id, version, created_at, updated_at
		) VALUES ('CHG-994381', 'Guard Archive Change', 'desc', 'database_dml', 'managed_sql', 'medium', 'approved',
		          ?, UNHEX(REPEAT('a', 64)), ?, 1, ?, ?)
	`, dbRes.ID, adminID, now, now)
	chgID, _ := chgRes.LastInsertId()
	preRes := mustExecResult(t, db, `
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, target_resource_id, engine, database_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, REPEAT('a', 64), ?, 'mysql', 'shop', 'DELETE FROM orders WHERE id = 1', REPEAT('b', 64),
		          1, 'low', 0, JSON_ARRAY(), 'not_requested', ?, ?)
	`, chgID, dbRes.ID, adminID, now)
	preID, _ := preRes.LastInsertId()

	// 3. Guard refuses DownTo(75) when change_sql_execution_plans uses throttled_archive.
	planRes := mustExecResult(t, db, `
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, target_resource_id, target_environment_tier, database_name,
			exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, REPEAT('a', 64), REPEAT('b', 64), REPEAT('c', 64),
		          'mysql', ?, 'staging', 'shop', ?, 1, 'throttled_archive',
		          JSON_ARRAY(), JSON_OBJECT(), ?, ?)
	`, chgID, preID, dbRes.ID, credID, adminID, now)
	planID, _ := planRes.LastInsertId()
	if err := goose.DownTo(db, ".", 75); err == nil || !strings.Contains(err.Error(), "change_sql_execution_plans") {
		t.Fatalf("expected guard_v124_down refusal for change_sql_execution_plans, got: %v", err)
	}

	// Switch plan mode to dml_single_tx and test db_cluster_maintenance_locks guard.
	mustExec(t, db, `UPDATE change_sql_execution_plans SET execution_mode = 'dml_single_tx' WHERE id = ?`, planID)
	execRes := mustExecResult(t, db, `
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, created_at, updated_at
		) VALUES ('SQLEXEC-994381', ?, ?, ?, ?, 'shop', 'running', ?, 1, 'mysql', 'dml_single_tx', ?, ?, ?)
	`, chgID, planID, preID, dbRes.ID, credID, adminID, now, now)
	execID, _ := execRes.LastInsertId()
	mustExec(t, db, `
		INSERT INTO db_cluster_maintenance_locks (
			cluster_lock_key, holder_execution_id, holder_change_request_id,
			holder_target_resource_id, execution_mode, lock_state,
			member_resource_ids_json, acquired_at, updated_at
		) VALUES ('instance:1', ?, ?, ?, 'dml_single_tx', 'active', JSON_ARRAY(?), ?, ?)
	`, execID, chgID, dbRes.ID, dbRes.ID, now, now)
	if err := goose.DownTo(db, ".", 75); err == nil || !strings.Contains(err.Error(), "db_cluster_maintenance_locks") {
		t.Fatalf("expected guard_v124_down refusal for db_cluster_maintenance_locks, got: %v", err)
	}

	// Clean up and verify 76 -> 75 -> 76 succeeds cleanly.
	mustExec(t, db, `DELETE FROM db_cluster_maintenance_locks`)
	mustExec(t, db, `DELETE FROM change_sql_executions WHERE id = ?`, execID)
	mustExec(t, db, `DELETE FROM change_sql_execution_plans WHERE id = ?`, planID)
	mustExec(t, db, `DELETE FROM change_sql_prechecks WHERE id = ?`, preID)
	mustExec(t, db, `DELETE FROM change_requests WHERE id = ?`, chgID)
	mustExec(t, db, `DELETE FROM db_execution_credentials WHERE id = ?`, credID)

	if err := goose.DownTo(db, ".", 75); err != nil {
		t.Fatalf("clean DownTo(75): %v", err)
	}
	assertUpgradeSchemaVersion(t, db, 75)
	if tableExists(t, db, "db_cluster_maintenance_locks") {
		t.Fatal("db_cluster_maintenance_locks must be dropped on DownTo(75)")
	}
	if err := goose.UpTo(db, ".", 76); err != nil {
		t.Fatalf("clean UpTo(76): %v", err)
	}
	assertUpgradeSchemaVersion(t, db, 76)
	if !tableExists(t, db, "db_cluster_maintenance_locks") {
		t.Fatal("db_cluster_maintenance_locks must exist after re-UpTo(76)")
	}
}

func TestV1240_ClusterWideMutex_ConcurrencyScheduledHeldBusy_UnknownHeld_AndRedaction(t *testing.T) {
	adminDB := setupTestDB(t)
	const (
		dbPrimary = "ch_v1240_mutex_db1"
		dbReplica = "ch_v1240_mutex_db2"
	)
	for _, d := range []string{dbPrimary, dbReplica} {
		dropDatabase(t, adminDB, d)
		createDatabase(t, adminDB, d)
		t.Cleanup(func() { dropDatabase(t, adminDB, d) })
		mustExec(t, adminDB, fmt.Sprintf(`
			CREATE TABLE %s.items (
				id BIGINT NOT NULL PRIMARY KEY,
				status VARCHAR(32) NOT NULL
			) ENGINE=InnoDB
		`, d))
		for i := 1; i <= 200; i++ {
			mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.items (id, status) VALUES (?, 'open')`, d), i)
		}
	}

	mustExec(t, adminDB, `DROP USER IF EXISTS 'v1240_mutex_u'@'%'`)
	mustExec(t, adminDB, `CREATE USER 'v1240_mutex_u'@'%' IDENTIFIED BY 'v1240-mutex-pw'`)
	t.Cleanup(func() { _, _ = adminDB.Exec(`DROP USER IF EXISTS 'v1240_mutex_u'@'%'`) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON %s.* TO 'v1240_mutex_u'@'%%'`, dbPrimary))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON %s.* TO 'v1240_mutex_u'@'%%'`, dbReplica))
	mustExec(t, adminDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'v1240_mutex_u'@'%'`)

	dsnCfg, _ := mysqldriver.ParseDSN(globalEnv.dsn)
	host, portStr, _ := net.SplitHostPort(dsnCfg.Addr)
	portNum, _ := strconv.Atoi(portStr)
	dsn1 := fmt.Sprintf("v1240_mutex_u:v1240-mutex-pw@tcp(%s:%d)/%s", host, portNum, dbPrimary)
	dsn2 := fmt.Sprintf("v1240_mutex_u:v1240-mutex-pw@tcp(%s:%d)/%s", host, portNum, dbReplica)

	env := setupV190Wave2ControlPlane(t, "ch_v1240_mutex_cp")
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Provision Team A (owns primary) and Team B (owns replica) + scoped editor in Team B.
	var ownerA, ownerB uint64
	if err := env.db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerA); err != nil {
		t.Fatalf("lookup ownerA: %v", err)
	}
	resOwnerB := mustExecResult(t, env.db, `INSERT INTO owners (name, email) VALUES ('Team B Owner', 'teamb@example.com')`)
	oB, _ := resOwnerB.LastInsertId()
	ownerB = uint64(oB)

	teamBRes := mustExecResult(t, env.db, `INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v1240-team-b', 'V1240 Team B', '', ?, ?)`, now, now)
	tB, _ := teamBRes.LastInsertId()
	teamBID := uint64(tB)
	mustExec(t, env.db, `INSERT INTO team_scopes (team_id, environment_id, owner_id, created_at) VALUES (?, ?, ?, ?)`, teamBID, env.stagingEnv, ownerB, now)

	scopedEmail := "v1240-scoped-b@example.com"
	scopedUserID := insertAuthzTestUser(t, env.db, scopedEmail, "editor")
	mustExec(t, env.db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedUserID)
	mustExec(t, env.db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', ?)`, teamBID, scopedUserID, now)
	scopedToken := mustLogin(t, env.router, scopedEmail, "secret123")

	// Create database_cluster + primary (ownerA) + sibling replica (ownerB) linked via member_of & replicates_to.
	clusterRec := doWave2JSON(t, env.router, http.MethodPost, "/resources", env.adminToken, map[string]any{
		"resourceType": "database_cluster", "resourceSubtype": "mysql",
		"name": "v1240-orders-cluster", "displayName": "Orders MySQL Cluster",
		"environmentId": env.stagingEnv, "ownerId": ownerA,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "primaryEndpoint": fmt.Sprintf("%s:%d", host, portNum)},
	})
	if clusterRec.Code != http.StatusCreated {
		t.Fatalf("create cluster = %d %s", clusterRec.Code, clusterRec.Body.String())
	}
	var clusterCI model.Resource
	_ = json.Unmarshal(clusterRec.Body.Bytes(), &clusterCI)

	primaryCI, cred1 := env.createTargetAndCred("v1240-primary", "mysql", host, portNum, dbPrimary,
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModeDMLSingleTX}, dsn1)

	repRec := doWave2JSON(t, env.router, http.MethodPost, "/resources", env.adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": "v1240-replica-ci", "displayName": "v1240 Replica CI",
		"environmentId": env.stagingEnv, "ownerId": ownerB,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": host, "port": portNum, "role": "replica"},
	})
	if repRec.Code != http.StatusCreated {
		t.Fatalf("create replica CI = %d %s", repRec.Code, repRec.Body.String())
	}
	var replicaCI model.Resource
	_ = json.Unmarshal(repRec.Body.Bytes(), &replicaCI)

	cred2Rec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-execution-credentials", env.adminToken, map[string]any{
		"name": "v1240-replica-cred", "resourceId": replicaCI.ID, "engine": "mysql",
		"allowedDatabases": []string{dbReplica}, "allowedModes": []string{model.SQLExecModeDMLSingleTX, model.SQLExecModeDMLBatched},
		"maxDmlRowsPerChange": 10000, "dsn": dsn2,
	})
	if cred2Rec.Code != http.StatusCreated {
		t.Fatalf("create replica cred = %d %s", cred2Rec.Code, cred2Rec.Body.String())
	}
	var cred2 model.DBExecCredential
	_ = json.Unmarshal(cred2Rec.Body.Bytes(), &cred2)

	// Wire BOTH member_of (shared cluster) and replicates_to relations.
	mustExec(t, env.db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'member_of', ?)`, primaryCI.ID, clusterCI.ID, now)
	mustExec(t, env.db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'member_of', ?)`, replicaCI.ID, clusterCI.ID, now)
	mustExec(t, env.db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'replicates_to', ?)`, primaryCI.ID, replicaCI.ID, now)

	// Gate primary batched execution on batch 2 so the cluster lock is held cleanly while we test concurrency & redaction!
	batch2Entered := make(chan struct{})
	releaseBatch2 := make(chan struct{})
	var closeOnce sync.Once
	env.parts.SQLExecWorker.Executor().BeforeBatch = func(_ context.Context, batchNo uint32) error {
		if batchNo == 2 {
			closeOnce.Do(func() { close(batch2Entered) })
			<-releaseBatch2
		}
		return nil
	}
	t.Cleanup(func() {
		select {
		case <-releaseBatch2:
		default:
			close(releaseBatch2)
		}
	})

	// 1. Admit batched DML on primary (dbPrimary).
	ch1 := env.createChange(primaryCI.ID, model.ChangeTypeDatabaseDML, "Primary batched update holding cluster lock")
	code, body, plan1 := env.compilePlanRaw(ch1.ID, map[string]any{
		"sql": "UPDATE items SET status = 'done' WHERE status = 'open'", "execCredentialId": cred1.ID,
		"databaseName": dbPrimary, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile plan1 = %d %s", code, body)
	}
	exec1 := env.submitApproveAndAdmit(ch1.ID, plan1)

	select {
	case <-batch2Entered:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for primary execution to reach batch 2")
	}

	// 2. Verify GET /databases/{replica}/maintenance-lock for global admin (full holder) vs scoped Team B user (redacted!).
	wantClusterKey := fmt.Sprintf("cluster:%d", clusterCI.ID)
	lockAdminRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance-lock", replicaCI.ID), env.adminToken, nil)
	if lockAdminRec.Code != http.StatusOK {
		t.Fatalf("admin maintenance-lock = %d %s", lockAdminRec.Code, lockAdminRec.Body.String())
	}
	var lockAdmin model.DBClusterMaintenanceLockResponse
	_ = json.Unmarshal(lockAdminRec.Body.Bytes(), &lockAdmin)
	if !lockAdmin.Locked || lockAdmin.ClusterLockKey != wantClusterKey ||
		lockAdmin.ClusterKeySource != model.ClusterKeySourceDatabaseCluster ||
		len(lockAdmin.MemberResourceIDs) != 2 || lockAdmin.Lock == nil ||
		lockAdmin.Lock.LockState != model.ClusterLockStateActive ||
		lockAdmin.Lock.HolderRestricted ||
		lockAdmin.Lock.HolderExecutionID == nil || *lockAdmin.Lock.HolderExecutionID != exec1.ID {
		t.Fatalf("unexpected admin lock response: %+v raw=%s", lockAdmin, lockAdminRec.Body.String())
	}

	lockScopedRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance-lock", replicaCI.ID), scopedToken, nil)
	if lockScopedRec.Code != http.StatusOK {
		t.Fatalf("scoped maintenance-lock = %d %s", lockScopedRec.Code, lockScopedRec.Body.String())
	}
	var lockScoped model.DBClusterMaintenanceLockResponse
	_ = json.Unmarshal(lockScopedRec.Body.Bytes(), &lockScoped)
	if !lockScoped.Locked || lockScoped.Lock == nil || !lockScoped.Lock.HolderRestricted ||
		lockScoped.Lock.HolderExecutionID != nil || lockScoped.Lock.HolderExecutionKey != nil ||
		lockScoped.Lock.HolderChangeRequestID != nil || lockScoped.Lock.HolderChangeKey != nil ||
		lockScoped.Lock.HolderTargetResourceID != nil || lockScoped.Lock.HolderTargetDisplayName != nil {
		t.Fatalf("scoped user must see holderRestricted=true with nil holder fields: %+v raw=%s", lockScoped, lockScopedRec.Body.String())
	}
	if strings.Contains(lockScopedRec.Body.String(), exec1.ExecutionKey) || strings.Contains(lockScopedRec.Body.String(), ch1.ChangeKey) {
		t.Fatalf("scoped maintenance-lock leaked out-of-scope holder key: %s", lockScopedRec.Body.String())
	}

	// 3. Prepare an approved change on the sibling replica (DIFFERENT DB dbReplica) and prove:
	//    (a) Preflight check #6 emits red / cluster_maintenance_lock_held
	//    (b) Manual admit returns 409 sql_exec_target_busy!
	//    (c) Scheduled admit transitions to held_busy + change.schedule_held outbox event!
	ch2Rec := doWave2JSON(t, env.router, http.MethodPost, "/changes", env.editorToken, map[string]any{
		"title": "Sibling replica DML blocked by cluster lock", "description": "cross-instance mutex test",
		"changeType": model.ChangeTypeDatabaseDML, "riskLevel": "medium",
		"resourceId": replicaCI.ID, "scopeEnvironmentId": env.stagingEnv, "scopeOwnerId": ownerB,
	})
	if ch2Rec.Code != http.StatusCreated {
		t.Fatalf("create ch2 = %d %s", ch2Rec.Code, ch2Rec.Body.String())
	}
	var ch2 model.ChangeRequest
	_ = json.Unmarshal(ch2Rec.Body.Bytes(), &ch2)

	code, body, plan2 := env.compilePlanRaw(ch2.ID, map[string]any{
		"sql": "UPDATE items SET status = 'done' WHERE id = 1", "execCredentialId": cred2.ID,
		"databaseName": dbReplica, "executionMode": model.SQLExecModeDMLSingleTX, "maxAffectedRows": 10,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile plan2 = %d %s", code, body)
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch2.ID), env.editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("submit ch2 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch2.ID), env.adminToken, map[string]any{
		"expectedPrecheckId": plan2.PrecheckID, "expectedPlanSha256": plan2.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve ch2 = %d %s", rec.Code, rec.Body.String())
	}

	// (a) Preflight check #6 for scoped user sees cluster_maintenance_lock_held + redacted holder.
	pfRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight", ch2.ID), scopedToken, nil)
	if pfRec.Code != http.StatusOK {
		t.Fatalf("preflight ch2 = %d %s", pfRec.Code, pfRec.Body.String())
	}
	var pf model.ChangePreflightResult
	_ = json.Unmarshal(pfRec.Body.Bytes(), &pf)
	var chk6 *model.ChangePreflightCheckItem
	for i := range pf.Checks {
		if pf.Checks[i].CheckKey == model.PreflightCheckClusterConflicts {
			chk6 = &pf.Checks[i]
		}
	}
	if chk6 == nil || chk6.Status != model.PreflightStatusRed || chk6.DetailCode != "cluster_maintenance_lock_held" ||
		chk6.Metrics["clusterLockKey"] != wantClusterKey || chk6.Metrics["lockState"] != model.ClusterLockStateActive {
		t.Fatalf("unexpected preflight check #6 while locked: %+v", chk6)
	}
	if strings.Contains(pfRec.Body.String(), exec1.ExecutionKey) {
		t.Fatalf("scoped preflight leaked out-of-scope holder execution key: %s", pfRec.Body.String())
	}

	// (b) Manual admit on sibling replica (different DB!) MUST fail with 409 sql_exec_target_busy!
	admitBlockedRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch2.ID), env.adminToken, map[string]any{
		"expectedPlanSha256": plan2.PlanSHA256,
	})
	if admitBlockedRec.Code != http.StatusConflict || !strings.Contains(admitBlockedRec.Body.String(), `"sql_exec_target_busy"`) {
		t.Fatalf("sibling replica admit while cluster locked = %d %s, want 409 sql_exec_target_busy", admitBlockedRec.Code, admitBlockedRec.Body.String())
	}

	// (c) Schedule ch2 and advance due time -> ScheduledChangeExecWorker transitions it to held_busy + change.schedule_held!
	schedRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", ch2.ID), env.adminToken, map[string]any{
		"scheduledExecuteAt": time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
		"expectedPlanSha256": plan2.PlanSHA256,
	})
	if schedRec.Code != http.StatusOK {
		t.Fatalf("schedule ch2 = %d %s", schedRec.Code, schedRec.Body.String())
	}
	mustExec(t, env.db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND) WHERE id = ?`, ch2.ID)
	deadline := time.Now().Add(15 * time.Second)
	heldBusySeen := false
	for time.Now().Before(deadline) {
		var schedStatus string
		if err := env.db.QueryRow(`SELECT schedule_status FROM change_requests WHERE id = ?`, ch2.ID).Scan(&schedStatus); err == nil && schedStatus == model.ChangeScheduleStatusHeldBusy {
			heldBusySeen = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !heldBusySeen {
		t.Fatal("expected scheduled sibling replica change to transition to held_busy while cluster lock held")
	}
	var outboxHeldCount int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'change.schedule_held' AND aggregate_id = ?`, ch2.ID).Scan(&outboxHeldCount); err != nil || outboxHeldCount == 0 {
		t.Fatalf("expected change.schedule_held outbox event for ch2, count=%d err=%v", outboxHeldCount, err)
	}
	// Cancel schedule on ch2 so we can test manual admit later after reconcile.
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule/cancel", ch2.ID), env.adminToken, map[string]any{"reason": "test cleanup"}); rec.Code != http.StatusOK {
		t.Fatalf("cancel schedule ch2 = %d %s", rec.Code, rec.Body.String())
	}

	// 4. Simulate worker lease expiry -> SweepExpiredRunningExecutions transitions execution to 'unknown'
	//    AND updates db_cluster_maintenance_locks.lock_state = 'unknown_held' (NEVER releasing it!).
	mustExec(t, env.db, `UPDATE change_sql_executions SET lease_expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 MINUTE) WHERE id = ?`, exec1.ID)
	execRepo := mysql.NewSQLExecRepository(env.db)
	swept, err := execRepo.SweepExpiredRunningExecutions(context.Background())
	if err != nil || swept < 1 {
		t.Fatalf("SweepExpiredRunningExecutions = (%d, %v), want >= 1", swept, err)
	}
	close(releaseBatch2) // unblock paused worker goroutine cleanly (its lease is gone so finalization is fenced out!)

	// Verify lock is retained in unknown_held state!
	lockUnkRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance-lock", replicaCI.ID), env.adminToken, nil)
	var lockUnk model.DBClusterMaintenanceLockResponse
	_ = json.Unmarshal(lockUnkRec.Body.Bytes(), &lockUnk)
	if !lockUnk.Locked || lockUnk.Lock == nil || lockUnk.Lock.LockState != model.ClusterLockStateUnknownHeld {
		t.Fatalf("expected unknown_held cluster lock after lease sweep, got %+v raw=%s", lockUnk, lockUnkRec.Body.String())
	}

	// Preflight check #6 MUST emit cluster_lock_unknown_held!
	pfUnkRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight", ch2.ID), env.adminToken, nil)
	var pfUnk model.ChangePreflightResult
	_ = json.Unmarshal(pfUnkRec.Body.Bytes(), &pfUnk)
	var chk6Unk *model.ChangePreflightCheckItem
	for i := range pfUnk.Checks {
		if pfUnk.Checks[i].CheckKey == model.PreflightCheckClusterConflicts {
			chk6Unk = &pfUnk.Checks[i]
		}
	}
	if chk6Unk == nil || chk6Unk.DetailCode != "cluster_lock_unknown_held" || chk6Unk.Metrics["lockState"] != model.ClusterLockStateUnknownHeld {
		t.Fatalf("expected cluster_lock_unknown_held in preflight check #6, got %+v", chk6Unk)
	}

	// New admit on replica MUST STILL fail with 409 sql_exec_target_busy while lock is unknown_held!
	stillBlockedRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch2.ID), env.adminToken, map[string]any{
		"expectedPlanSha256": plan2.PlanSHA256,
	})
	if stillBlockedRec.Code != http.StatusConflict || !strings.Contains(stillBlockedRec.Body.String(), `"sql_exec_target_busy"`) {
		t.Fatalf("sibling replica admit while unknown_held = %d %s, want 409 sql_exec_target_busy", stillBlockedRec.Code, stillBlockedRec.Body.String())
	}

	// 5. Admin reconciles unknown execution -> cluster lock is released -> replica change admits & succeeds!
	recRecon := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", ch1.ID), env.adminToken, map[string]any{
		"finalOutcome": "failed",
		"note":         "Verified batch 2 did not commit after lease loss; releasing cluster lock",
	})
	if recRecon.Code != http.StatusOK {
		t.Fatalf("reconcile ch1 = %d %s", recRecon.Code, recRecon.Body.String())
	}
	lockFreeRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance-lock", replicaCI.ID), env.adminToken, nil)
	var lockFree model.DBClusterMaintenanceLockResponse
	_ = json.Unmarshal(lockFreeRec.Body.Bytes(), &lockFree)
	if lockFree.Locked || lockFree.Lock != nil {
		t.Fatalf("expected cluster lock released after admin reconcile, got %+v", lockFree)
	}

	// Clear BeforeBatch hook and admit ch2 -> succeeds cleanly and releases lock afterward!
	env.parts.SQLExecWorker.Executor().BeforeBatch = nil
	admitOKRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch2.ID), env.adminToken, map[string]any{
		"expectedPlanSha256": plan2.PlanSHA256,
	})
	if admitOKRec.Code != http.StatusCreated {
		t.Fatalf("admit ch2 after reconcile = %d %s", admitOKRec.Code, admitOKRec.Body.String())
	}
	env.waitStatus(ch2.ID, model.SQLExecStatusSucceeded, 20*time.Second)

	// 6. Ambiguous commit hook (io.EOF) -> transitions execution to 'unknown' AND retains unknown_held cluster lock!
	env.parts.SQLExecWorker.Executor().BeforeCommit = func(_ context.Context, _, _ string) error {
		return io.EOF
	}
	ch3 := env.createChange(primaryCI.ID, model.ChangeTypeDatabaseDML, "Ambiguous commit retains unknown_held lock")
	code, body, plan3 := env.compilePlanRaw(ch3.ID, map[string]any{
		"sql": "UPDATE items SET status = 'ambig' WHERE id = 2", "execCredentialId": cred1.ID,
		"databaseName": dbPrimary, "executionMode": model.SQLExecModeDMLSingleTX, "maxAffectedRows": 10,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile plan3 = %d %s", code, body)
	}
	env.submitApproveAndAdmit(ch3.ID, plan3)
	env.waitStatus(ch3.ID, model.SQLExecStatusUnknown, 20*time.Second)
	env.parts.SQLExecWorker.Executor().BeforeCommit = nil

	var lockStateAfterAmbig string
	if err := env.db.QueryRow(`SELECT lock_state FROM db_cluster_maintenance_locks WHERE cluster_lock_key = ?`, wantClusterKey).Scan(&lockStateAfterAmbig); err != nil || lockStateAfterAmbig != model.ClusterLockStateUnknownHeld {
		t.Fatalf("expected unknown_held lock retained after ambiguous commit, got state=%q err=%v", lockStateAfterAmbig, err)
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", ch3.ID), env.adminToken, map[string]any{
		"finalOutcome": "succeeded", "note": "Verified committed in binlog",
	}); rec.Code != http.StatusOK {
		t.Fatalf("reconcile ch3 = %d %s", rec.Code, rec.Body.String())
	}
}

func TestV1240_ThrottledArchive_MySQLAndPG_AIMD_Controls_ZeroPII_AndLifecycle(t *testing.T) {
	adminDB := setupTestDB(t)
	const targetDB = "ch_v1240_archive_m80"
	dropDatabase(t, adminDB, targetDB)
	createDatabase(t, adminDB, targetDB)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetDB) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			created_at DATETIME NOT NULL,
			status VARCHAR(32) NOT NULL,
			customer_note VARCHAR(128) NOT NULL,
			KEY idx_orders_created_at (created_at)
		) ENGINE=InnoDB
	`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders_archive (
			id BIGINT NOT NULL PRIMARY KEY,
			created_at DATETIME NOT NULL,
			status VARCHAR(32) NOT NULL,
			customer_note VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders_bad_target (
			id BIGINT NOT NULL PRIMARY KEY,
			only_one_col VARCHAR(16) NOT NULL
		) ENGINE=InnoDB
	`, targetDB))

	const piiSentinel = "secret-archive-pii-438@corp.internal"
	const whereLiteralSentinel = "2024-06-01 00:00:00"
	// Insert 120 old rows (2024-01..2024-05) and 480 recent rows (2026-01..2026-12) so MySQL 8.0 optimizer picks range scan on idx_orders_created_at!
	for i := 1; i <= 600; i++ {
		if i <= 120 {
			mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders (id, created_at, status, customer_note) VALUES (?, '2024-03-15 10:00:00', 'completed', ?)`, targetDB), i, piiSentinel)
		} else {
			mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders (id, created_at, status, customer_note) VALUES (?, '2026-08-15 10:00:00', 'active', 'recent')`, targetDB), i)
		}
	}
	mustExec(t, adminDB, fmt.Sprintf(`ANALYZE TABLE %s.orders`, targetDB))

	mustExec(t, adminDB, `DROP USER IF EXISTS 'v1240_arch_u'@'%'`)
	mustExec(t, adminDB, `CREATE USER 'v1240_arch_u'@'%' IDENTIFIED BY 'v1240-arch-pw'`)
	t.Cleanup(func() { _, _ = adminDB.Exec(`DROP USER IF EXISTS 'v1240_arch_u'@'%'`) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON %s.* TO 'v1240_arch_u'@'%%'`, targetDB))
	mustExec(t, adminDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'v1240_arch_u'@'%'`)

	dsnCfg, _ := mysqldriver.ParseDSN(globalEnv.dsn)
	host, portStr, _ := net.SplitHostPort(dsnCfg.Addr)
	portNum, _ := strconv.Atoi(portStr)
	execDSN := fmt.Sprintf("v1240_arch_u:v1240-arch-pw@tcp(%s:%d)/%s", host, portNum, targetDB)

	env := setupV1240ControlPlane(t, "ch_v1240_arch_cp")
	ci, cred := env.createTargetAndCred("v1240-arch-m80", "mysql", host, portNum, targetDB,
		[]string{model.SQLExecModeThrottledArchive, model.SQLExecModeDMLBatched}, execDSN)

	// Also bind a db_diagnostic_target so GET /databases/{id}/tables/lifecycle works end-to-end!
	diagCredRec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-diagnostic-credentials", env.adminToken, map[string]any{
		"name": "v1240-arch-diag-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": execDSN,
	})
	if diagCredRec.Code != http.StatusCreated {
		t.Fatalf("create diag cred = %d %s", diagCredRec.Code, diagCredRec.Body.String())
	}
	var diagCred model.DBDiagCredential
	_ = json.Unmarshal(diagCredRec.Body.Bytes(), &diagCred)
	if rec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-diagnostic-targets", env.adminToken, map[string]any{
		"resourceId": ci.ID, "engine": "mysql", "diagCredentialId": diagCred.ID,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create diag target = %d %s", rec.Code, rec.Body.String())
	}

	// 1. Archive estimate rejections: empty WHERE, tautology, full table scan (unindexed status), schema mismatch target.
	estCases := []struct {
		name       string
		payload    map[string]any
		wantSafe   bool
		wantReason string
	}{
		{
			name: "empty_where",
			payload: map[string]any{
				"execCredentialId": cred.ID, "databaseName": targetDB, "tableName": "orders",
				"wherePredicate": "   ", "archiveAction": model.ArchiveActionPurge,
			},
			wantSafe: false, wantReason: model.ArchiveRejectEmptyWhere,
		},
		{
			name: "tautology_where",
			payload: map[string]any{
				"execCredentialId": cred.ID, "databaseName": targetDB, "tableName": "orders",
				"wherePredicate": "created_at < '2024-06-01 00:00:00' OR 1 = 1", "archiveAction": model.ArchiveActionPurge,
			},
			wantSafe: false, wantReason: model.ArchiveRejectTautologyWhere,
		},
		{
			name: "full_table_scan",
			payload: map[string]any{
				"execCredentialId": cred.ID, "databaseName": targetDB, "tableName": "orders",
				"wherePredicate": "status = 'completed'", "archiveAction": model.ArchiveActionPurge,
			},
			wantSafe: false, wantReason: model.ArchiveRejectFullTableScan,
		},
		{
			name: "target_schema_mismatch",
			payload: map[string]any{
				"execCredentialId": cred.ID, "databaseName": targetDB, "tableName": "orders",
				"wherePredicate": "created_at < '" + whereLiteralSentinel + "'",
				"archiveAction":  model.ArchiveActionCopyThenDelete, "archiveTargetTable": "orders_bad_target",
			},
			wantSafe: false, wantReason: model.ArchiveRejectTargetSchemaMismatch,
		},
		{
			name: "valid_copy_then_delete",
			payload: map[string]any{
				"execCredentialId": cred.ID, "databaseName": targetDB, "tableName": "orders",
				"wherePredicate": "created_at < '" + whereLiteralSentinel + "'",
				"archiveAction":  model.ArchiveActionCopyThenDelete, "archiveTargetTable": "orders_archive",
			},
			wantSafe: true,
		},
	}
	for _, tc := range estCases {
		rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/databases/%d/maintenance/archive-estimate", ci.ID), env.editorToken, tc.payload)
		if rec.Code != http.StatusOK {
			t.Fatalf("estimate %s = %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var est model.DBArchiveEstimateResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &est)
		if est.Safe != tc.wantSafe {
			t.Fatalf("estimate %s safe=%v want %v (reasons=%v, access=%q, idx=%q, fullScan=%v)", tc.name, est.Safe, tc.wantSafe, est.RejectionReasons, est.AccessType, est.IndexUsed, est.FullTableScan)
		}
		if tc.wantReason != "" && !strings.Contains(strings.Join(est.RejectionReasons, ","), tc.wantReason) {
			t.Fatalf("estimate %s reasons=%v want %q", tc.name, est.RejectionReasons, tc.wantReason)
		}
		if tc.wantSafe && (est.FullTableScan || est.IndexUsed == "" || est.PKColumn != "id") {
			t.Fatalf("valid estimate missing index/pk metadata: %+v", est)
		}
	}

	// 2. Compile & execute throttled_archive (copy_then_delete) with AIMD threads overload -> recovery + pause/throttle_update(50)/resume!
	var threadsCalls atomic.Int32
	env.parts.SQLExecWorker.Executor().ThreadsProbeOverride = func(context.Context) (int64, bool, error) {
		if threadsCalls.Add(1) == 1 {
			return 60, true, nil // exceeds maxThreadsRunning=25 -> triggers AIMD multiplicative decrease!
		}
		return 5, true, nil // healthy -> triggers AIMD additive increase!
	}
	batch2Ready := make(chan struct{})
	var batch2Once sync.Once
	env.parts.SQLExecWorker.Executor().BeforeBatch = func(_ context.Context, batchNo uint32) error {
		if batchNo == 2 {
			batch2Once.Do(func() { close(batch2Ready) })
			time.Sleep(350 * time.Millisecond)
		}
		return nil
	}

	chArch := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "Throttled archive orders copy_then_delete")
	code, body, planArch := env.compilePlanRaw(chArch.ID, map[string]any{
		"execCredentialId": cred.ID,
		"databaseName":     targetDB,
		"executionMode":    model.SQLExecModeThrottledArchive,
		"maxAffectedRows":  1000,
		"batchSize":        40,
		"sleepMs":          10,
		"maxLagMs":         0,
		"archiveOptions": map[string]any{
			"archiveAction":        model.ArchiveActionCopyThenDelete,
			"archiveTargetTable":   "orders_archive",
			"tableName":            "orders",
			"wherePredicate":       "created_at < '" + whereLiteralSentinel + "'",
			"minBatchSize":         20,
			"maxBatchSize":         80,
			"targetBatchLatencyMs": 500,
			"maxThreadsRunning":    25,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("compile throttled_archive = %d %s", code, body)
	}
	// Verify raw wherePredicate literal is NOT leaked in plan.bounds.archiveOptions!
	if strings.Contains(body, whereLiteralSentinel) && strings.Contains(fmt.Sprintf("%+v", planArch.Bounds.ArchiveOptions), whereLiteralSentinel) {
		t.Fatalf("bounds.archiveOptions leaked raw wherePredicate literal: %+v", planArch.Bounds.ArchiveOptions)
	}
	if planArch.Bounds.ArchiveOptions == nil || planArch.Bounds.ArchiveOptions.TableName != "orders" || planArch.Bounds.ArchiveOptions.IndexUsed == "" {
		t.Fatalf("expected non-sensitive archiveOptions in plan bounds, got %+v", planArch.Bounds)
	}

	env.submitApproveAndAdmit(chArch.ID, planArch)
	select {
	case <-batch2Ready:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for archive batch 2")
	}
	// Exercise pause -> throttle_update (batchSize=50 accepted for throttled_archive!) -> resume.
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chArch.ID), env.editorToken, map[string]any{"action": "pause"}); rec.Code != http.StatusOK {
		t.Fatalf("pause archive = %d %s", rec.Code, rec.Body.String())
	}
	env.waitStatus(chArch.ID, model.SQLExecStatusPaused, 15*time.Second)

	env.parts.SQLExecWorker.Executor().BeforeBatch = nil
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chArch.ID), env.editorToken, map[string]any{
		"action": "throttle_update", "batchSize": 50, "sleepMs": 0,
	}); rec.Code != http.StatusOK {
		t.Fatalf("throttle_update(50) archive = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chArch.ID), env.editorToken, map[string]any{"action": "resume"}); rec.Code != http.StatusOK {
		t.Fatalf("resume archive = %d %s", rec.Code, rec.Body.String())
	}

	exArch := env.waitStatus(chArch.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	env.parts.SQLExecWorker.Executor().ThreadsProbeOverride = nil
	if exArch.RowsAffected != 120 || exArch.ThrottleState == nil ||
		exArch.ThrottleState.RowsArchived == nil || *exArch.ThrottleState.RowsArchived != 120 ||
		exArch.ThrottleState.RowsDeleted == nil || *exArch.ThrottleState.RowsDeleted != 120 ||
		exArch.ThrottleState.BatchDurationMs == nil || exArch.ThrottleState.AIMDAction == "" {
		t.Fatalf("unexpected archive execution result/telemetry: rows=%d throttle=%+v", exArch.RowsAffected, exArch.ThrottleState)
	}

	var srcRemaining, dstArchived int
	_ = adminDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders`, targetDB)).Scan(&srcRemaining)
	_ = adminDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders_archive`, targetDB)).Scan(&dstArchived)
	if srcRemaining != 480 || dstArchived != 120 {
		t.Fatalf("post-archive counts: orders=%d (want 480), orders_archive=%d (want 120)", srcRemaining, dstArchived)
	}

	// Zero PII & zero raw wherePredicate literal in change_sql_executions / audit_events!
	assertZeroPIIInControlHubDB(t, env.db, piiSentinel)
	var auditLeak int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE COALESCE(changes, '') LIKE ? OR COALESCE(changes, '') LIKE ?`, "%"+piiSentinel+"%", "%"+whereLiteralSentinel+"%").Scan(&auditLeak); err != nil || auditLeak != 0 {
		t.Fatalf("audit_events leaked PII or raw where literal: count=%d err=%v", auditLeak, err)
	}

	// Verify throttled_archive appears on base table `orders` lifecycle timeline!
	lcRec := doWave2JSON(t, env.router, http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=%s&table=orders", ci.ID, targetDB), env.editorToken, nil)
	if lcRec.Code != http.StatusOK || !strings.Contains(lcRec.Body.String(), exArch.ExecutionKey) || !strings.Contains(lcRec.Body.String(), model.SQLExecModeThrottledArchive) {
		t.Fatalf("table lifecycle missing throttled_archive execution: status=%d body=%s", lcRec.Code, lcRec.Body.String())
	}

	// 3. throttled_archive (purge) end-to-end on orders_archive (120 rows deleted cleanly).
	mustExec(t, adminDB, fmt.Sprintf(`ALTER TABLE %s.orders_archive ADD INDEX idx_arch_created (created_at)`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders_archive (id, created_at, status, customer_note) VALUES (9001, '2026-09-01 00:00:00', 'keep', 'k')`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`ANALYZE TABLE %s.orders_archive`, targetDB))

	chPurge := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "Throttled purge orders_archive")
	code, body, planPurge := env.compilePlanRaw(chPurge.ID, map[string]any{
		"execCredentialId": cred.ID, "databaseName": targetDB, "executionMode": model.SQLExecModeThrottledArchive,
		"maxAffectedRows": 1000, "batchSize": 50, "sleepMs": 0, "maxLagMs": 0,
		"archiveOptions": map[string]any{
			"archiveAction":  model.ArchiveActionPurge,
			"tableName":      "orders_archive",
			"wherePredicate": "created_at < '2024-06-01 00:00:00'",
			"minBatchSize":   25, "maxBatchSize": 100,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("compile purge = %d %s", code, body)
	}
	env.submitApproveAndAdmit(chPurge.ID, planPurge)
	exPurge := env.waitStatus(chPurge.ID, model.SQLExecStatusSucceeded, 20*time.Second)
	if exPurge.RowsAffected != 120 {
		t.Fatalf("purge rowsAffected = %d, want 120", exPurge.RowsAffected)
	}
	var keptAfterPurge int
	_ = adminDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s.orders_archive`, targetDB)).Scan(&keptAfterPurge)
	if keptAfterPurge != 1 {
		t.Fatalf("orders_archive rows after purge = %d, want 1", keptAfterPurge)
	}

	// 4. PostgreSQL 16 throttled_archive (Seq Scan rejection + indexed copy_then_delete execution).
	ctx := context.Background()
	pgContainer, err := pgc.Run(ctx, "postgres:16-alpine",
		pgc.WithDatabase("archpg"),
		pgc.WithUsername("postgres"),
		pgc.WithPassword("pgtest"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background()) })

	pgHost, _ := pgContainer.Host(ctx)
	if pgHost == "localhost" {
		pgHost = "127.0.0.1"
	}
	pgPortMP, _ := pgContainer.MappedPort(ctx, "5432")
	pgPort, _ := strconv.Atoi(pgPortMP.Port())
	pgDSN := fmt.Sprintf("postgres://postgres:pgtest@%s:%d/archpg?sslmode=disable", pgHost, pgPort)

	pgConn, err := pgx.Connect(ctx, pgDSN)
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	defer pgConn.Close(ctx)

	for _, ddl := range []string{
		`CREATE TABLE public.events (id BIGINT PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL, kind TEXT NOT NULL)`,
		`CREATE INDEX idx_events_created_at ON public.events (created_at)`,
		`CREATE TABLE public.events_archive (id BIGINT PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL, kind TEXT NOT NULL)`,
		`INSERT INTO public.events (id, created_at, kind)
		 SELECT g, CASE WHEN g <= 80 THEN '2024-02-01T00:00:00Z'::timestamptz ELSE '2026-08-01T00:00:00Z'::timestamptz END,
		        CASE WHEN g <= 80 THEN 'old' ELSE 'new' END
		 FROM generate_series(1, 2000) AS g`,
		`ANALYZE public.events`,
	} {
		if _, err := pgConn.Exec(ctx, ddl); err != nil {
			t.Fatalf("seed PG %q: %v", ddl, err)
		}
	}

	pgCI, pgCred := env.createTargetAndCred("v1240-arch-pg16", "postgresql", pgHost, pgPort, "archpg",
		[]string{model.SQLExecModeThrottledArchive}, pgDSN)

	// Unindexed column -> PG Seq Scan strictly rejected!
	pgSeqRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/databases/%d/maintenance/archive-estimate", pgCI.ID), env.editorToken, map[string]any{
		"execCredentialId": pgCred.ID, "databaseName": "archpg", "schemaName": "public", "tableName": "events",
		"wherePredicate": "kind = 'old'", "archiveAction": model.ArchiveActionPurge,
	})
	if pgSeqRec.Code != http.StatusOK || !strings.Contains(pgSeqRec.Body.String(), model.ArchiveRejectFullTableScan) {
		t.Fatalf("expected PG Seq Scan rejection, got %d %s", pgSeqRec.Code, pgSeqRec.Body.String())
	}

	// Indexed created_at -> PG copy_then_delete succeeds!
	chPG := env.createChange(pgCI.ID, model.ChangeTypeDatabaseDML, "PG16 throttled archive copy_then_delete")
	code, body, planPG := env.compilePlanRaw(chPG.ID, map[string]any{
		"execCredentialId": pgCred.ID, "databaseName": "archpg", "schemaName": "public",
		"executionMode":   model.SQLExecModeThrottledArchive,
		"maxAffectedRows": 1000, "batchSize": 30, "sleepMs": 0, "maxLagMs": 0,
		"archiveOptions": map[string]any{
			"archiveAction":      model.ArchiveActionCopyThenDelete,
			"archiveTargetTable": "events_archive",
			"tableName":          "events",
			"wherePredicate":     "created_at < '2024-06-01T00:00:00Z'",
			"minBatchSize":       20, "maxBatchSize": 100,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("compile PG throttled_archive = %d %s", code, body)
	}
	env.submitApproveAndAdmit(chPG.ID, planPG)
	exPG := env.waitStatus(chPG.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	if exPG.RowsAffected != 80 {
		t.Fatalf("PG throttled_archive rowsAffected = %d, want 80", exPG.RowsAffected)
	}
	var pgSrcCnt, pgDstCnt int
	_ = pgConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.events`).Scan(&pgSrcCnt)
	_ = pgConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.events_archive`).Scan(&pgDstCnt)
	if pgSrcCnt != 1920 || pgDstCnt != 80 {
		t.Fatalf("PG post-archive counts: events=%d (want 1920), events_archive=%d (want 80)", pgSrcCnt, pgDstCnt)
	}
}

func TestV1240_GhostOrphanCleanup_3LayerExclusion_PreDrain_Drop_AndLifecycle(t *testing.T) {
	adminDB := setupTestDB(t)
	const targetDB = "ch_v1240_ghost_m80"
	dropDatabase(t, adminDB, targetDB)
	createDatabase(t, adminDB, targetDB)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetDB) })

	// Seed normal business table + active paired _orders_{gho,ghc} + active ControlHub _payments_gho + stale orphans!
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s.orders (id BIGINT PRIMARY KEY, v INT) ENGINE=InnoDB`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s._orders_gho (id BIGINT PRIMARY KEY, v INT) ENGINE=InnoDB`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s._orders_ghc (id BIGINT PRIMARY KEY, last_update TIMESTAMP(6) NOT NULL, hint VARCHAR(64)) ENGINE=InnoDB`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s._orders_ghc (id, last_update, hint) VALUES (1, UTC_TIMESTAMP(6), 'heartbeat')`, targetDB))

	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s._payments_gho (id BIGINT PRIMARY KEY, v INT) ENGINE=InnoDB`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s._stale_small_del (id BIGINT PRIMARY KEY, v INT) ENGINE=InnoDB`, targetDB))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s._stale_large_gho (id BIGINT PRIMARY KEY, v INT) ENGINE=InnoDB`, targetDB))
	for i := 1; i <= 150; i++ {
		mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s._stale_large_gho (id, v) VALUES (?, ?)`, targetDB), i, i)
	}

	mustExec(t, adminDB, `DROP USER IF EXISTS 'v1240_ghost_u'@'%'`)
	mustExec(t, adminDB, `CREATE USER 'v1240_ghost_u'@'%' IDENTIFIED BY 'v1240-ghost-pw'`)
	t.Cleanup(func() { _, _ = adminDB.Exec(`DROP USER IF EXISTS 'v1240_ghost_u'@'%'`) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE, DROP ON %s.* TO 'v1240_ghost_u'@'%%'`, targetDB))
	mustExec(t, adminDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'v1240_ghost_u'@'%'`)

	dsnCfg, _ := mysqldriver.ParseDSN(globalEnv.dsn)
	host, portStr, _ := net.SplitHostPort(dsnCfg.Addr)
	portNum, _ := strconv.Atoi(portStr)
	execDSN := fmt.Sprintf("v1240_ghost_u:v1240-ghost-pw@tcp(%s:%d)/%s", host, portNum, targetDB)

	// Build control plane with injectable shift clock so we test <24h cooldown AND >24h cooled-down drain+drop deterministically!
	db := setupIsolatedV160DB(t, "ch_v1240_ghost_cp")
	adminID := insertAuthzTestUser(t, db, "v1240-ghost-admin@example.com", "admin")
	_ = insertAuthzTestUser(t, db, "v1240-ghost-editor@example.com", "editor")
	var stagingEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	shiftClock := &v1240ShiftClock{}
	keyBytes := bytes.Repeat([]byte{0x77, 0x22}, 16)
	sqlExecCfg := config.SQLExecConfig{IsProduction: false, AllowPrivate: true, AllowLoopback: true, WorkerEnabled: false}
	diagCfg := config.DBDiagnosticsConfig{IsProduction: false, AllowPrivate: true, AllowLoopback: true}
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec:                   sqlExecCfg,
		DBDiagnostics:             diagCfg,
	})
	t.Cleanup(parts.Close)

	// Wire shiftClock onto DBMaintenanceService, SQLExecPlanService, and SQLExecWorker.
	maintRepo := mysql.NewDBMaintenanceRepository(db)
	credRepo := mysql.NewDBExecCredentialRepository(db)
	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	planRepo := mysql.NewSQLExecPlanRepository(db)
	execRepo := mysql.NewSQLExecRepository(db)
	auditRuleSvc := service.NewSQLAuditRuleService(mysql.NewSQLAuditRuleRepository(db))
	deps.DBMaintenanceService = service.NewDBMaintenanceService(maintRepo, credRepo, diagRepo, parts.VaultKeyring, sqlExecCfg, diagCfg, shiftClock)
	deps.SQLExecPlanService = service.NewSQLExecPlanService(planRepo, credRepo, parts.VaultKeyring, sqlExecCfg, nil, shiftClock).
		WithSQLAuditRuleService(auditRuleSvc).
		WithMaintenanceRepo(maintRepo)
	worker := service.NewSQLExecWorker(execRepo, parts.VaultKeyring, sqlExecCfg, shiftClock, service.SQLExecWorkerOptions{
		WorkerID: "v1240-ghost-worker",
	})
	worker.Start()
	t.Cleanup(func() { _ = worker.Close() })

	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "v1240-ghost-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v1240-ghost-editor@example.com", "secret123")

	ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": "v1240-ghost-mysql", "displayName": "V1240 Ghost MySQL",
		"environmentId": stagingEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": host, "port": portNum},
	})
	var ci model.Resource
	_ = json.Unmarshal(ciRec.Body.Bytes(), &ci)

	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "v1240-ghost-exec", "resourceId": ci.ID, "engine": "mysql",
		"allowedDatabases": []string{targetDB}, "allowedModes": []string{model.SQLExecModeGhostOrphanCleanup, model.SQLExecModeMySQLGhost},
		"maxDmlRowsPerChange": 100000, "dsn": execDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create exec cred = %d %s", credRec.Code, credRec.Body.String())
	}
	var cred model.DBExecCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &cred)

	diagCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1240-ghost-diag", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": execDSN,
	})
	var diagCred model.DBDiagCredential
	_ = json.Unmarshal(diagCredRec.Body.Bytes(), &diagCred)
	if rec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
		"resourceId": ci.ID, "engine": "mysql", "diagCredentialId": diagCred.ID,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create diag target = %d %s", rec.Code, rec.Body.String())
	}

	// Seed an active ControlHub mysql_ghost execution targeting `payments` (Layer 1 exclusion!).
	now := time.Now().UTC().Truncate(time.Microsecond)
	actChgRes := mustExecResult(t, db, `
		INSERT INTO change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			resource_id, spec_sha256, requester_user_id, version, created_at, updated_at
		) VALUES ('CHG-994389', 'Active ghost on payments', 'desc', 'database_ddl', 'managed_sql', 'medium', 'executing',
		          ?, UNHEX(REPEAT('1', 64)), ?, 1, ?, ?)
	`, ci.ID, adminID, now, now)
	actChgID, _ := actChgRes.LastInsertId()
	actPreRes := mustExecResult(t, db, `
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, target_resource_id, engine, database_name,
			sql_text, sql_sha256, statement_count, risk_level, has_critical_findings,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, REPEAT('1', 64), ?, 'mysql', ?, 'ALTER TABLE payments ADD COLUMN x INT', REPEAT('2', 64),
		          1, 'low', 0, JSON_ARRAY(), 'not_requested', ?, ?)
	`, actChgID, ci.ID, targetDB, adminID, now)
	actPreID, _ := actPreRes.LastInsertId()
	actPlanRes := mustExecResult(t, db, `
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, target_resource_id, target_environment_tier, database_name,
			exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, REPEAT('1', 64), REPEAT('2', 64), REPEAT('3', 64),
		          'mysql', ?, 'staging', ?, ?, 1, 'mysql_ghost',
		          JSON_ARRAY(JSON_OBJECT('ordinal', 1, 'tableName', 'payments')), JSON_OBJECT(), ?, ?)
	`, actChgID, actPreID, ci.ID, targetDB, cred.ID, adminID, now)
	actPlanID, _ := actPlanRes.LastInsertId()
	actExecRes := mustExecResult(t, db, `
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, created_at, updated_at
		) VALUES ('SQLEXEC-994389', ?, ?, ?, ?, ?, 'running', ?, 1, 'mysql', 'mysql_ghost', ?, ?, ?)
	`, actChgID, actPlanID, actPreID, ci.ID, targetDB, cred.ID, adminID, now, now)
	actExecID, _ := actExecRes.LastInsertId()

	// 1. Scan at T0: verify 3-layer exclusions + cooldown_not_elapsed + normal table NEVER listed!
	scanT0Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance/ghost-orphans", ci.ID), editorToken, nil)
	if scanT0Rec.Code != http.StatusOK {
		t.Fatalf("ghost-orphans T0 = %d %s", scanT0Rec.Code, scanT0Rec.Body.String())
	}
	var scanT0 model.DBGhostOrphanScanResponse
	_ = json.Unmarshal(scanT0Rec.Body.Bytes(), &scanT0)
	byNameT0 := make(map[string]model.DBGhostOrphanItem)
	for _, it := range scanT0.Items {
		if strings.EqualFold(it.DatabaseName, targetDB) {
			byNameT0[it.TableName] = it
		}
	}
	if _, leaked := byNameT0["orders"]; leaked {
		t.Fatal("normal business table `orders` must NEVER appear in ghost-orphans")
	}
	checkReason := func(m map[string]model.DBGhostOrphanItem, tbl, want string) {
		t.Helper()
		it, ok := m[tbl]
		if !ok {
			t.Fatalf("missing orphan %s in scan %+v", tbl, m)
		}
		if it.EligibleForCleanup || it.IneligibleReason == nil || *it.IneligibleReason != want {
			t.Fatalf("%s = eligible:%v reason:%v, want ineligible/%q", tbl, it.EligibleForCleanup, it.IneligibleReason, want)
		}
	}
	checkReason(byNameT0, "_payments_gho", model.GhostReasonActiveControlHubExec)
	checkReason(byNameT0, "_orders_ghc", model.GhostReasonRecentGHCHeartbeat)
	checkReason(byNameT0, "_orders_gho", model.GhostReasonPairedTableActive)
	checkReason(byNameT0, "_stale_small_del", model.GhostReasonCooldownNotElapsed)
	checkReason(byNameT0, "_stale_large_gho", model.GhostReasonCooldownNotElapsed)

	// 2. Refuse compiling ghost_orphan_cleanup for normal business table OR uncooled orphan!
	chgRef := func(title string) model.ChangeRequest {
		rec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
			"title": title, "description": "ghost cleanup test",
			"changeType": model.ChangeTypeDatabaseDDL, "riskLevel": "low",
			"resourceId": ci.ID, "scopeEnvironmentId": stagingEnvID,
		})
		var ch model.ChangeRequest
		_ = json.Unmarshal(rec.Body.Bytes(), &ch)
		return ch
	}
	chBad := chgRef("Refuse normal table drop")
	for _, badTbl := range []string{"orders", "_orders_gho", "_stale_small_del"} {
		rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chBad.ID), editorToken, map[string]any{
			"execCredentialId": cred.ID, "databaseName": targetDB, "executionMode": model.SQLExecModeGhostOrphanCleanup,
			"ghostOrphanCleanupOptions": map[string]any{
				"tables":           []map[string]any{{"databaseName": targetDB, "tableName": badTbl}},
				"minCooldownHours": 24,
			},
		})
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"sql_exec_plan_rejected"`) {
			t.Fatalf("expected 422 sql_exec_plan_rejected for %s, got %d %s", badTbl, rec.Code, rec.Body.String())
		}
	}

	// 3. Complete the mock active payments execution & advance shiftClock by +30h (keeping _orders_ghc heartbeat fresh at +29h!).
	mustExec(t, db, `UPDATE change_sql_executions SET status = 'succeeded' WHERE id = ?`, actExecID)
	mustExec(t, adminDB, fmt.Sprintf(`UPDATE %s._orders_ghc SET last_update = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 29 HOUR) WHERE id = 1`, targetDB))
	shiftClock.SetOffset(30 * time.Hour)

	scanT30Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/maintenance/ghost-orphans", ci.ID), editorToken, nil)
	var scanT30 model.DBGhostOrphanScanResponse
	_ = json.Unmarshal(scanT30Rec.Body.Bytes(), &scanT30)
	byNameT30 := make(map[string]model.DBGhostOrphanItem)
	for _, it := range scanT30.Items {
		if strings.EqualFold(it.DatabaseName, targetDB) {
			byNameT30[it.TableName] = it
		}
	}
	checkReason(byNameT30, "_orders_ghc", model.GhostReasonRecentGHCHeartbeat)
	checkReason(byNameT30, "_orders_gho", model.GhostReasonPairedTableActive)
	if !byNameT30["_stale_small_del"].EligibleForCleanup || !byNameT30["_stale_large_gho"].EligibleForCleanup {
		t.Fatalf("expected cooled-down orphans eligible at +30h, got small=%+v large=%+v", byNameT30["_stale_small_del"], byNameT30["_stale_large_gho"])
	}

	// 4. Compile, approve, admit, and execute ghost_orphan_cleanup for _stale_small_del & _stale_large_gho!
	chClean := chgRef("Cleanup cooled-down ghost orphans")
	planRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", chClean.ID), editorToken, map[string]any{
		"execCredentialId": cred.ID, "databaseName": targetDB, "executionMode": model.SQLExecModeGhostOrphanCleanup,
		"ghostOrphanCleanupOptions": map[string]any{
			"tables": []map[string]any{
				{"databaseName": targetDB, "tableName": "_stale_small_del"},
				{"databaseName": targetDB, "tableName": "_stale_large_gho"},
			},
			"minCooldownHours": 24,
			"drainLargeTables": true,
			"drainBatchSize":   100,
			"drainSleepMs":     0,
		},
	})
	if planRec.Code != http.StatusCreated {
		t.Fatalf("compile ghost_orphan_cleanup = %d %s", planRec.Code, planRec.Body.String())
	}
	var planClean model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(planRec.Body.Bytes(), &planClean)

	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chClean.ID), editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("submit chClean = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chClean.ID), adminToken, map[string]any{
		"expectedPrecheckId": planClean.PrecheckID, "expectedPlanSha256": planClean.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve chClean = %d %s", rec.Code, rec.Body.String())
	}
	admitRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chClean.ID), editorToken, map[string]any{
		"expectedPlanSha256": planClean.PlanSHA256,
	})
	if admitRec.Code != http.StatusCreated {
		t.Fatalf("admit chClean = %d %s", admitRec.Code, admitRec.Body.String())
	}

	deadline := time.Now().Add(20 * time.Second)
	var exClean model.ChangeSQLExecution
	for time.Now().Before(deadline) {
		rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", chClean.ID), editorToken, nil)
		_ = json.Unmarshal(rec.Body.Bytes(), &exClean)
		if exClean.Status == model.SQLExecStatusSucceeded || exClean.Status == model.SQLExecStatusFailed || exClean.Status == model.SQLExecStatusUnknown {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if exClean.Status != model.SQLExecStatusSucceeded {
		t.Fatalf("ghost_orphan_cleanup status = %q err=%v summary=%v", exClean.Status, exClean.ErrorCode, exClean.ErrorSummary)
	}

	// Verify both dropped, while normal business table `orders` and active `_orders_gho`/`_orders_ghc` remain intact!
	tableInTarget := func(tbl string) bool {
		var cnt int
		_ = adminDB.QueryRow(`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, targetDB, tbl).Scan(&cnt)
		return cnt > 0
	}
	if tableInTarget("_stale_small_del") || tableInTarget("_stale_large_gho") {
		t.Fatal("cooled-down orphan tables must be dropped after ghost_orphan_cleanup")
	}
	if !tableInTarget("orders") || !tableInTarget("_orders_gho") || !tableInTarget("_orders_ghc") {
		t.Fatal("business table orders and active _orders_{gho,ghc} must remain untouched")
	}

	// Verify ghost_orphan_cleanup appears on base table `stale_large` lifecycle timeline!
	lcRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/tables/lifecycle?database=%s&table=stale_large", ci.ID, targetDB), editorToken, nil)
	if lcRec.Code != http.StatusOK || !strings.Contains(lcRec.Body.String(), exClean.ExecutionKey) || !strings.Contains(lcRec.Body.String(), model.SQLExecModeGhostOrphanCleanup) {
		t.Fatalf("table lifecycle missing ghost_orphan_cleanup execution on base table stale_large: status=%d body=%s", lcRec.Code, lcRec.Body.String())
	}
}
