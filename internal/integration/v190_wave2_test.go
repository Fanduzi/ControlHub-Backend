//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/sqlexec"
)

type v190W2Env struct {
	t           *testing.T
	db          *sql.DB
	router      http.Handler
	parts       serverboot.Parts
	adminToken  string
	editorToken string
	stagingEnv  uint64
	ownerID     uint64
}

func setupV190Wave2ControlPlane(t *testing.T, dbName string) *v190W2Env {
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

func (e *v190W2Env) createTargetAndCred(name, engine, host string, port int, dbName string, modes []string, dsn string) (model.Resource, model.DBExecCredential) {
	e.t.Helper()
	ciRec := doWave2JSON(e.t, e.router, http.MethodPost, "/resources", e.adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": engine,
		"name": name + "-ci", "displayName": name + " CI",
		"environmentId": e.stagingEnv, "ownerId": e.ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": engine, "host": host, "port": port},
	})
	if ciRec.Code != http.StatusCreated {
		e.t.Fatalf("create CI %s = %d %s", name, ciRec.Code, ciRec.Body.String())
	}
	var ci model.Resource
	_ = json.Unmarshal(ciRec.Body.Bytes(), &ci)

	credRec := doWave2JSON(e.t, e.router, http.MethodPost, "/admin/db-execution-credentials", e.adminToken, map[string]any{
		"name": name + "-cred", "resourceId": ci.ID, "engine": engine,
		"allowedDatabases": []string{dbName}, "allowedModes": modes,
		"maxDmlRowsPerChange": 100000, "dsn": dsn,
	})
	if credRec.Code != http.StatusCreated {
		e.t.Fatalf("create cred %s = %d %s", name, credRec.Code, credRec.Body.String())
	}
	var cred model.DBExecCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &cred)
	return ci, cred
}

func (e *v190W2Env) createChange(ciID uint64, changeType, title string) model.ChangeRequest {
	e.t.Helper()
	rec := doWave2JSON(e.t, e.router, http.MethodPost, "/changes", e.editorToken, map[string]any{
		"title": title, "description": "Wave 2 managed execution test",
		"changeType": changeType, "riskLevel": "medium",
		"resourceId": ciID, "scopeEnvironmentId": e.stagingEnv,
		"rollbackPlan": "Engine-native coordinates / local rollback",
	})
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create change %q = %d %s", title, rec.Code, rec.Body.String())
	}
	var ch model.ChangeRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	return ch
}

func (e *v190W2Env) compilePlanRaw(changeID uint64, payload map[string]any) (int, string, model.ChangeSQLExecutionPlan) {
	e.t.Helper()
	rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", changeID), e.editorToken, payload)
	var plan model.ChangeSQLExecutionPlan
	if rec.Code == http.StatusCreated {
		_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	}
	return rec.Code, rec.Body.String(), plan
}

func (e *v190W2Env) submitApproveAndAdmit(changeID uint64, plan model.ChangeSQLExecutionPlan) model.ChangeSQLExecution {
	e.t.Helper()
	if rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeID), e.editorToken, map[string]any{}); rec.Code != http.StatusOK {
		e.t.Fatalf("submit change %d = %d %s", changeID, rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeID), e.adminToken, map[string]any{
		"expectedPrecheckId": plan.PrecheckID,
		"expectedPlanSha256": plan.PlanSHA256,
	}); rec.Code != http.StatusOK {
		e.t.Fatalf("approve change %d = %d %s", changeID, rec.Code, rec.Body.String())
	}
	rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", changeID), e.editorToken, map[string]any{
		"expectedPlanSha256": plan.PlanSHA256,
	})
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("admit change %d = %d %s", changeID, rec.Code, rec.Body.String())
	}
	var execItem model.ChangeSQLExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &execItem)
	return execItem
}

func (e *v190W2Env) waitStatus(changeID uint64, wantStatus string, timeout time.Duration) model.ChangeSQLExecution {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	var last model.ChangeSQLExecution
	for time.Now().Before(deadline) {
		rec := doWave2JSON(e.t, e.router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), e.editorToken, nil)
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &last)
			if last.Status == wantStatus {
				return last
			}
			// Fail early on unexpected terminal state.
			if wantStatus != last.Status && (last.Status == model.SQLExecStatusFailed || last.Status == model.SQLExecStatusUnknown || last.Status == model.SQLExecStatusCancelled || last.Status == model.SQLExecStatusSucceeded) {
				var ec, es string
				if last.ErrorCode != nil {
					ec = *last.ErrorCode
				}
				if last.ErrorSummary != nil {
					es = *last.ErrorSummary
				}
				e.t.Fatalf("change %d reached unexpected terminal status %q (want %q): errCode=%q errSummary=%q", changeID, last.Status, wantStatus, ec, es)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatalf("timeout waiting for change %d status %q (last=%+v)", changeID, wantStatus, last)
	return last
}

func assertZeroPIIInControlHubDB(t *testing.T, db *sql.DB, piiSentinel string) {
	t.Helper()
	var cnt int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM change_sql_executions
		WHERE CAST(recovery_coords_json AS CHAR) LIKE ?
		   OR CAST(throttle_state_json AS CHAR) LIKE ?
		   OR COALESCE(error_summary, '') LIKE ?
	`, "%"+piiSentinel+"%", "%"+piiSentinel+"%", "%"+piiSentinel+"%").Scan(&cnt); err != nil {
		t.Fatalf("scan controlhub DB for PII: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("SECURITY VIOLATION: found PII sentinel %q in change_sql_executions (%d rows)", piiSentinel, cnt)
	}
}

func TestV190Wave2_MySQL57_DDLAndBatchedDML(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:         "mysql:5.7",
			ImagePlatform: "linux/amd64",
			ExposedPorts:  []string{"3306/tcp"},
			Cmd: []string{
				"--log-bin=mysql-bin",
				"--server-id=57",
				"--gtid-mode=ON",
				"--enforce-gtid-consistency=ON",
				"--binlog-format=ROW",
			},
			Env: map[string]string{"MYSQL_ROOT_PASSWORD": "test"},
			WaitingFor: wait.ForLog("port: 3306  MySQL Community Server (GPL)").
				WithOccurrence(1).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mysql:5.7: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mysql:5.7 host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mp, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mysql:5.7 port: %v", err)
	}
	portNum, _ := strconv.Atoi(mp.Port())

	rootDSN := fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum)
	rootDB, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatalf("open mysql:5.7: %v", err)
	}
	defer rootDB.Close()
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mysql:5.7: %v", err)
	}

	mustExec(t, rootDB, `CREATE DATABASE w2m57`)
	mustExec(t, rootDB, `
		CREATE TABLE w2m57.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			customer_email VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`)
	const piiSentinel = "secret-alice-pii-57@corp.internal"
	for i := 1; i <= 250; i++ {
		mustExec(t, rootDB, `INSERT INTO w2m57.orders (id, status, customer_email) VALUES (?, 'pending', ?)`, i, piiSentinel)
	}
	mustExec(t, rootDB, `CREATE USER 'exec57'@'%' IDENTIFIED BY 'exec57-pass'`)
	mustExec(t, rootDB, `GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON w2m57.* TO 'exec57'@'%'`)
	mustExec(t, rootDB, `GRANT REPLICATION CLIENT ON *.* TO 'exec57'@'%'`)

	env := setupV190Wave2ControlPlane(t, "ch_v190_w2_m57")
	execDSN := fmt.Sprintf("exec57:exec57-pass@tcp(%s:%d)/w2m57", host, portNum)
	ci, cred := env.createTargetAndCred("m57-orders", "mysql", host, portNum, "w2m57",
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace}, execDSN)

	// 1. mysql_instant MUST be rejected on MySQL 5.7!
	chInst := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 5.7 instant rejected")
	code, body, _ := env.compilePlanRaw(chInst.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", "execCredentialId": cred.ID,
		"databaseName": "w2m57", "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected on MySQL 5.7 mysql_instant, got %d %s", code, body)
	}

	// 2. mysql_inplace (ALGORITHM=INPLACE, LOCK=NONE) MUST succeed on MySQL 5.7!
	chInpl := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 5.7 inplace add index")
	code, body, planInpl := env.compilePlanRaw(chInpl.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD INDEX idx_orders_status (status)", "execCredentialId": cred.ID,
		"databaseName": "w2m57", "executionMode": model.SQLExecModeMySQLInplace,
	})
	if code != http.StatusCreated || !strings.Contains(planInpl.RenderedSteps[0].RenderedSQL, "ALGORITHM=INPLACE, LOCK=NONE") {
		t.Fatalf("compile MySQL 5.7 inplace failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chInpl.ID, planInpl)
	exInpl := env.waitStatus(chInpl.ID, model.SQLExecStatusSucceeded, 20*time.Second)
	if exInpl.RecoveryCoords == nil || !strings.Contains(exInpl.RecoveryCoords.PreSchemaDDL, "CREATE TABLE `orders`") {
		t.Fatalf("expected PreSchemaDDL snapshot in MySQL 5.7 DDL recoveryCoords, got %+v", exInpl.RecoveryCoords)
	}

	// 3. dml_batched across 3 batches (250 rows, batchSize=100) captures SHOW CREATE TABLE + binlog/GTID with ZERO PII!
	chBatch := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 5.7 batched update")
	code, body, planBatch := env.compilePlanRaw(chBatch.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'archived' WHERE status = 'pending'", "execCredentialId": cred.ID,
		"databaseName": "w2m57", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile MySQL 5.7 batched failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chBatch.ID, planBatch)
	exBatch := env.waitStatus(chBatch.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	if exBatch.RowsAffected != 250 || exBatch.CurrentBatch != 3 {
		t.Fatalf("expected 250 rows across 3 batches on MySQL 5.7, got rows=%d batches=%d", exBatch.RowsAffected, exBatch.CurrentBatch)
	}
	if exBatch.RecoveryCoords == nil ||
		!strings.Contains(exBatch.RecoveryCoords.PreSchemaDDL, "CREATE TABLE `orders`") ||
		exBatch.RecoveryCoords.BinlogFile == "" ||
		exBatch.RecoveryCoords.MySQLGTID == "" ||
		!strings.EqualFold(exBatch.RecoveryCoords.BinlogFormat, "ROW") {
		t.Fatalf("expected SHOW CREATE TABLE + binlog + GTID + ROW binlogFormat on MySQL 5.7, got %+v", exBatch.RecoveryCoords)
	}
	assertZeroPIIInControlHubDB(t, env.db, piiSentinel)
}

func TestV190Wave2_MySQL80_InstantRowVersions_InplaceNoCopy_And_BatchedControls(t *testing.T) {
	adminDB := setupTestDB(t)
	const targetDB = "ch_v190_w2_m80"
	dropDatabase(t, adminDB, targetDB)
	createDatabase(t, adminDB, targetDB)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetDB) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			amount INT NOT NULL
		) ENGINE=InnoDB
	`, targetDB))
	for i := 1; i <= 350; i++ {
		mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders (id, status, amount) VALUES (?, 'pending', ?)`, targetDB), i, i*10)
	}
	// Dedicated table pushed to TOTAL_ROW_VERSIONS = 64 for live INSTANT ceiling test!
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.rowver_cap (
			id BIGINT NOT NULL PRIMARY KEY,
			v0 INT NULL
		) ENGINE=InnoDB
	`, targetDB))
	for i := 1; i <= 64; i++ {
		mustExec(t, adminDB, fmt.Sprintf(`ALTER TABLE %s.rowver_cap ADD COLUMN c%d INT NULL, ALGORITHM=INSTANT`, targetDB, i))
	}

	mustExec(t, adminDB, `DROP USER IF EXISTS 'v190_w2_m80'@'%'`)
	mustExec(t, adminDB, `CREATE USER 'v190_w2_m80'@'%' IDENTIFIED BY 'w2-m80-pass'`)
	t.Cleanup(func() { _, _ = adminDB.Exec(`DROP USER IF EXISTS 'v190_w2_m80'@'%'`) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON %s.* TO 'v190_w2_m80'@'%%'`, targetDB))
	mustExec(t, adminDB, `GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'v190_w2_m80'@'%'`)

	dsnCfg, _ := mysqldriver.ParseDSN(globalEnv.dsn)
	host, portStr, _ := net.SplitHostPort(dsnCfg.Addr)
	portNum, _ := strconv.Atoi(portStr)
	execDSN := fmt.Sprintf("v190_w2_m80:w2-m80-pass@tcp(%s:%d)/%s", host, portNum, targetDB)

	env := setupV190Wave2ControlPlane(t, "ch_v190_w2_m80_cp")
	ci, cred := env.createTargetAndCred("m80-orders", "mysql", host, portNum, targetDB,
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace}, execDSN)

	// 1. Live mysql_instant omits LOCK= and succeeds on MySQL 8.0, incrementing TOTAL_ROW_VERSIONS!
	chInst := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 8.0 instant add column")
	code, body, planInst := env.compilePlanRaw(chInst.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusCreated || !strings.HasSuffix(planInst.RenderedSteps[0].RenderedSQL, "ALGORITHM=INSTANT") || strings.Contains(strings.ToUpper(planInst.RenderedSteps[0].RenderedSQL), "LOCK=") {
		t.Fatalf("compile MySQL 8.0 instant unexpected: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chInst.ID, planInst)
	env.waitStatus(chInst.ID, model.SQLExecStatusSucceeded, 20*time.Second)

	var rvAfter int64
	if err := adminDB.QueryRow(`SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME = ?`, targetDB+"/orders").Scan(&rvAfter); err != nil || rvAfter < 1 {
		t.Fatalf("expected orders TOTAL_ROW_VERSIONS >= 1 after INSTANT add column, got %d err=%v", rvAfter, err)
	}

	// 2. Live TOTAL_ROW_VERSIONS == 64 cap REJECTS mysql_instant!
	var rvCap int64
	if err := adminDB.QueryRow(`SELECT TOTAL_ROW_VERSIONS FROM information_schema.INNODB_TABLES WHERE NAME = ?`, targetDB+"/rowver_cap").Scan(&rvCap); err != nil || rvCap < 64 {
		t.Fatalf("expected rowver_cap TOTAL_ROW_VERSIONS >= 64, got %d err=%v", rvCap, err)
	}
	chCap := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 8.0 row versions cap")
	code, body, _ = env.compilePlanRaw(chCap.ID, map[string]any{
		"sql": "ALTER TABLE rowver_cap ADD COLUMN c65 INT NULL", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected at TOTAL_ROW_VERSIONS=64, got %d %s", code, body)
	}

	// 2b. Live TOTAL_ROW_VERSIONS 63 -> 64 drift between compile and dispatch MUST fail closed!
	mustExec(t, adminDB, fmt.Sprintf(`CREATE TABLE %s.rowver_drift (id BIGINT NOT NULL PRIMARY KEY, v0 INT NULL) ENGINE=InnoDB`, targetDB))
	for i := 1; i <= 63; i++ {
		mustExec(t, adminDB, fmt.Sprintf(`ALTER TABLE %s.rowver_drift ADD COLUMN c%d INT NULL, ALGORITHM=INSTANT`, targetDB, i))
	}
	chDrift := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 8.0 row versions 63->64 drift")
	code, body, planDrift := env.compilePlanRaw(chDrift.ID, map[string]any{
		"sql": "ALTER TABLE rowver_drift ADD COLUMN c65 INT NULL", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile MySQL 8.0 instant at 63 row versions failed: %d %s", code, body)
	}
	mustExec(t, adminDB, fmt.Sprintf(`ALTER TABLE %s.rowver_drift ADD COLUMN c64 INT NULL, ALGORITHM=INSTANT`, targetDB))
	env.submitApproveAndAdmit(chDrift.ID, planDrift)
	exDrift := env.waitStatus(chDrift.ID, model.SQLExecStatusFailed, 20*time.Second)
	if exDrift.ErrorCode == nil || *exDrift.ErrorCode != model.SQLExecErrDDLAlgoUnsupported {
		t.Fatalf("expected sql_exec_ddl_algorithm_unsupported on 63->64 live drift, got %+v", exDrift)
	}

	// 2c. Unreadable TOTAL_ROW_VERSIONS (user lacking PROCESS privilege on MySQL 8.0.29+) MUST fail closed!
	mustExec(t, adminDB, `DROP USER IF EXISTS 'v190_w2_noprocess'@'%'`)
	mustExec(t, adminDB, `CREATE USER 'v190_w2_noprocess'@'%' IDENTIFIED BY 'w2-noproc-pass'`)
	t.Cleanup(func() { _, _ = adminDB.Exec(`DROP USER IF EXISTS 'v190_w2_noprocess'@'%'`) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON %s.* TO 'v190_w2_noprocess'@'%%'`, targetDB))
	noProcDSN := fmt.Sprintf("v190_w2_noprocess:w2-noproc-pass@tcp(%s:%d)/%s", host, portNum, targetDB)
	noProcRec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-execution-credentials", env.adminToken, map[string]any{
		"name": "m80-noprocess-cred", "resourceId": ci.ID, "engine": "mysql",
		"allowedDatabases": []string{targetDB}, "allowedModes": []string{model.SQLExecModeMySQLInstant},
		"maxDmlRowsPerChange": 10000, "dsn": noProcDSN,
	})
	if noProcRec.Code != http.StatusCreated {
		t.Fatalf("create no-process cred = %d %s", noProcRec.Code, noProcRec.Body.String())
	}
	var noProcCred model.DBExecCredential
	_ = json.Unmarshal(noProcRec.Body.Bytes(), &noProcCred)
	chNoProc := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 8.0 unreadable TOTAL_ROW_VERSIONS rejected")
	code, body, _ = env.compilePlanRaw(chNoProc.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD COLUMN tag_np VARCHAR(32) NULL", "execCredentialId": noProcCred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected when TOTAL_ROW_VERSIONS unreadable, got %d %s", code, body)
	}

	// 3. mysql_inplace refuses silent fallback to COPY (INT -> BIGINT raises Error 1845/1846 -> sql_exec_ddl_algorithm_unsupported)!
	chNoCopy := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MySQL 8.0 inplace refuses COPY")
	code, body, planNoCopy := env.compilePlanRaw(chNoCopy.ID, map[string]any{
		"sql": "ALTER TABLE orders MODIFY COLUMN amount BIGINT NOT NULL", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeMySQLInplace,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile MySQL 8.0 inplace modify failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chNoCopy.ID, planNoCopy)
	exNoCopy := env.waitStatus(chNoCopy.ID, model.SQLExecStatusFailed, 20*time.Second)
	if exNoCopy.ErrorCode == nil || *exNoCopy.ErrorCode != model.SQLExecErrDDLAlgoUnsupported {
		t.Fatalf("expected errorCode=sql_exec_ddl_algorithm_unsupported on COPY-only ALTER, got %+v", exNoCopy)
	}

	// 4. dml_batched pause -> throttle_update -> resume -> complete (350 rows: batch1=100 -> pause -> update batchSize=150 -> resume -> finishes 350)!
	chPause := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 batched pause/throttle/resume")
	code, body, planPause := env.compilePlanRaw(chPause.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'archived' WHERE status = 'pending'", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile batched pause failed: %d %s", code, body)
	}
	var pauseIssued atomic.Bool
	env.parts.SQLExecWorker.Executor().BeforeBatch = func(_ context.Context, batchNo uint32) error {
		// After batch 1 completes (right before batch 2 starts), pause cleanly!
		if batchNo == 2 && pauseIssued.CompareAndSwap(false, true) {
			rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chPause.ID), env.editorToken, map[string]any{
				"action": "pause",
			})
			if rec.Code != http.StatusOK {
				t.Errorf("pause signal = %d %s", rec.Code, rec.Body.String())
			}
		}
		return nil
	}
	env.submitApproveAndAdmit(chPause.ID, planPause)
	exPaused := env.waitStatus(chPause.ID, model.SQLExecStatusPaused, 20*time.Second)
	if exPaused.RowsAffected != 200 && exPaused.RowsAffected != 100 {
		t.Fatalf("expected paused after batch 1 or 2, got rows=%d batch=%d", exPaused.RowsAffected, exPaused.CurrentBatch)
	}
	if exPaused.ThrottleState == nil || exPaused.ThrottleState.BatchNo == 0 || exPaused.ThrottleState.RowsProcessed != exPaused.RowsAffected {
		t.Fatalf("expected sanitized batchNo/rowsProcessed in throttleState when paused, got %+v", exPaused.ThrottleState)
	}
	// P0 #3: Verify throttle_state_json in ControlHub DB contains ZERO raw business PK cursor fields!
	var rawThrottleJSON string
	if err := env.db.QueryRow(`SELECT COALESCE(CAST(throttle_state_json AS CHAR), '') FROM change_sql_executions WHERE id = ?`, exPaused.ID).Scan(&rawThrottleJSON); err != nil {
		t.Fatalf("query throttle_state_json: %v", err)
	}
	if strings.Contains(rawThrottleJSON, "lastCursorPk") || strings.Contains(rawThrottleJSON, "hasCursor") {
		t.Fatalf("throttle_state_json must NEVER expose raw business PK cursor, got %s", rawThrottleJSON)
	}

	// P1 #3: throttle_update must NOT overwrite a pending unacknowledged pause signal (verified via queued/paused synthetic check below),
	// and P0 #2: credential policy_version drift MUST block resume (409 sql_exec_plan_mismatch)!
	if _, err := env.db.Exec(`UPDATE db_execution_credentials SET policy_version = policy_version + 1 WHERE id = ?`, cred.ID); err != nil {
		t.Fatalf("bump cred policy_version: %v", err)
	}
	if drRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chPause.ID), env.editorToken, map[string]any{
		"action": "resume",
	}); drRec.Code != http.StatusConflict || !strings.Contains(drRec.Body.String(), `"sql_exec_plan_mismatch"`) {
		t.Fatalf("expected 409 sql_exec_plan_mismatch when resuming after policy_version drift, got %d %s", drRec.Code, drRec.Body.String())
	}
	if _, err := env.db.Exec(`UPDATE db_execution_credentials SET policy_version = policy_version - 1 WHERE id = ?`, cred.ID); err != nil {
		t.Fatalf("restore cred policy_version: %v", err)
	}

	// Clear BeforeBatch hook, verify active change_freeze blocks resume (409 change_freeze_active), then lift freeze, apply throttle_update (batchSize=150, sleepMs=0), and resume!
	env.parts.SQLExecWorker.Executor().BeforeBatch = nil
	nowUTC := time.Now().UTC()
	fwRec := doWave2JSON(t, env.router, http.MethodPost, "/governance-windows", env.adminToken, map[string]any{
		"name": "w2-resume-freeze", "windowKind": "change_freeze",
		"scopeEnvironmentId": env.stagingEnv,
		"startsAt":           nowUTC.Add(-5 * time.Minute).Format(time.RFC3339),
		"endsAt":             nowUTC.Add(30 * time.Minute).Format(time.RFC3339),
		"reason":             "Verify resume re-checks live governance_windows freezes",
	})
	if fwRec.Code != http.StatusCreated {
		t.Fatalf("create freeze window = %d %s", fwRec.Code, fwRec.Body.String())
	}
	var fw model.GovernanceWindow
	_ = json.Unmarshal(fwRec.Body.Bytes(), &fw)
	if resBlocked := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chPause.ID), env.editorToken, map[string]any{
		"action": "resume",
	}); resBlocked.Code != http.StatusConflict || !strings.Contains(resBlocked.Body.String(), `"change_freeze_active"`) {
		t.Fatalf("expected 409 change_freeze_active when resuming under active freeze, got %d %s", resBlocked.Code, resBlocked.Body.String())
	}
	if cancelFW := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", fw.ID), env.adminToken, map[string]any{}); cancelFW.Code != http.StatusOK {
		t.Fatalf("cancel freeze window = %d %s", cancelFW.Code, cancelFW.Body.String())
	}

	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chPause.ID), env.editorToken, map[string]any{
		"action": "throttle_update", "batchSize": 150, "sleepMs": 0,
	}); rec.Code != http.StatusOK {
		t.Fatalf("throttle_update = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chPause.ID), env.editorToken, map[string]any{
		"action": "resume",
	}); rec.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", rec.Code, rec.Body.String())
	}
	exResumed := env.waitStatus(chPause.ID, model.SQLExecStatusSucceeded, 20*time.Second)
	if exResumed.RowsAffected != 350 {
		t.Fatalf("expected 350 total rows affected after resume, got %d", exResumed.RowsAffected)
	}
	if exResumed.ThrottleState == nil || exResumed.ThrottleState.BatchSize != 150 {
		t.Fatalf("expected updated batchSize=150 persisted in throttleState, got %+v", exResumed.ThrottleState)
	}

	// 5. dml_batched cancel mid-run + lag-gated timeout!
	chCancel := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 batched cancel")
	code, body, planCancel := env.compilePlanRaw(chCancel.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'done' WHERE status = 'archived'", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile batched cancel failed: %d %s", code, body)
	}
	// P1 #3: throttle_update MUST NOT overwrite an unacknowledged cancel signal!
	var cancelChecked atomic.Bool
	var throttleErrCode atomic.Int32
	var cancelIssued atomic.Bool
	env.parts.SQLExecWorker.Executor().BeforeBatch = func(_ context.Context, batchNo uint32) error {
		if batchNo == 2 && cancelIssued.CompareAndSwap(false, true) {
			rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chCancel.ID), env.editorToken, map[string]any{
				"action": "cancel",
			})
			if rec.Code != http.StatusOK {
				t.Errorf("cancel signal = %d %s", rec.Code, rec.Body.String())
			}
			// Immediately try throttle_update before worker acknowledges cancel -> MUST be rejected with 409!
			tRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chCancel.ID), env.editorToken, map[string]any{
				"action": "throttle_update", "batchSize": 200,
			})
			throttleErrCode.Store(int32(tRec.Code))
			cancelChecked.Store(true)
		}
		return nil
	}
	env.submitApproveAndAdmit(chCancel.ID, planCancel)
	exCancelled := env.waitStatus(chCancel.ID, model.SQLExecStatusCancelled, 20*time.Second)
	env.parts.SQLExecWorker.Executor().BeforeBatch = nil
	if !cancelChecked.Load() || throttleErrCode.Load() != http.StatusConflict {
		t.Fatalf("expected throttle_update over unacked cancel to return 409, got checked=%v code=%d", cancelChecked.Load(), throttleErrCode.Load())
	}
	if exCancelled.RowsAffected >= 350 {
		t.Fatalf("expected cancel to stop before all 350 rows, got %d", exCancelled.RowsAffected)
	}

	// 6. Lag-gated throttling hold timeout (sql_exec_lag_timeout) on unmeasured connected replica + reject maxLagMs=0 under lagCheckMode=required!
	chLag := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 lag timeout")
	code, body, planLag := env.compilePlanRaw(chLag.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'final' WHERE status = 'archived'", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0,
		"maxLagMs": 100, "lagCheckMode": "required", "lagHoldTimeoutSec": 1,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile lag test failed: %d %s", code, body)
	}
	// P1 #2: Connected replica with Measured=false MUST hold and time out under lagCheckMode=required!
	var lagRejectCode atomic.Int32
	var lagChecked atomic.Bool
	env.parts.SQLExecWorker.Executor().LagProbeOverride = func(context.Context) (sqlexec.ReplicaLagProbe, error) {
		if lagChecked.CompareAndSwap(false, true) {
			rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chLag.ID), env.editorToken, map[string]any{
				"action": "throttle_update", "maxLagMs": 0,
			})
			lagRejectCode.Store(int32(rec.Code))
		}
		return sqlexec.ReplicaLagProbe{HasReplica: true, Measured: false, LagMs: 0}, nil
	}
	t.Cleanup(func() { env.parts.SQLExecWorker.Executor().LagProbeOverride = nil })
	env.submitApproveAndAdmit(chLag.ID, planLag)
	exLag := env.waitStatus(chLag.ID, model.SQLExecStatusFailed, 20*time.Second)
	env.parts.SQLExecWorker.Executor().LagProbeOverride = nil
	if exLag.ErrorCode == nil || *exLag.ErrorCode != model.SQLExecErrLagTimeout {
		t.Fatalf("expected sql_exec_lag_timeout, got %+v", exLag)
	}
	if !lagChecked.Load() || lagRejectCode.Load() != http.StatusBadRequest {
		t.Fatalf("expected runtime throttle_update maxLagMs=0 on lagCheckMode=required to return 400, got checked=%v code=%d", lagChecked.Load(), lagRejectCode.Load())
	}

	// 7. P1 #1 + P1 #7: Batched DML ambiguous commit on batch 2 preserves committed batch 1 rows (100, NOT 200) across unknown AND reconcile -> failed!
	chUnk := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 batched unknown committed row preservation")
	code, body, planUnk := env.compilePlanRaw(chUnk.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'unk_test' WHERE status IN ('done', 'archived')", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile batched unknown test failed: %d %s", code, body)
	}
	var commitCount atomic.Int32
	env.parts.SQLExecWorker.Executor().BeforeCommit = func(context.Context, string, string) error {
		if commitCount.Add(1) == 2 {
			return io.EOF
		}
		return nil
	}
	t.Cleanup(func() { env.parts.SQLExecWorker.Executor().BeforeCommit = nil })
	env.submitApproveAndAdmit(chUnk.ID, planUnk)
	exUnk := env.waitStatus(chUnk.ID, model.SQLExecStatusUnknown, 20*time.Second)
	env.parts.SQLExecWorker.Executor().BeforeCommit = nil
	if exUnk.RowsAffected != 100 {
		t.Fatalf("expected unknown batched DML to keep committed rows only (100), got %d", exUnk.RowsAffected)
	}
	if exUnk.RecoveryCoords == nil || (exUnk.RecoveryCoords.PreMySQLGTID != "" && exUnk.RecoveryCoords.GTIDScope != "server_global") {
		t.Fatalf("expected gtidScope=server_global when GTID present, got %+v", exUnk.RecoveryCoords)
	}
	recFail := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", chUnk.ID), env.adminToken, map[string]any{
		"finalOutcome": "failed",
		"note":         "Batch 2 rolled back cleanly; batch 1 committed 100 rows remain.",
	})
	if recFail.Code != http.StatusOK {
		t.Fatalf("reconcile batched unknown -> failed = %d %s", recFail.Code, recFail.Body.String())
	}
	var exRecFail model.ChangeSQLExecution
	_ = json.Unmarshal(recFail.Body.Bytes(), &exRecFail)
	if exRecFail.RowsAffected != 100 {
		t.Fatalf("reconciling batched DML unknown->failed MUST preserve committed earlier batches (100), got %d", exRecFail.RowsAffected)
	}

	// 8. P0 #5: Reject child FK with ON DELETE SET NULL at BOTH compile and pre-mutation recheck!
	chFKDrift := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 ON DELETE SET NULL drift rejection")
	code, body, planFKDrift := env.compilePlanRaw(chFKDrift.ID, map[string]any{
		"sql": "DELETE FROM orders WHERE id = 1", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 100, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile pre-FK delete failed: %d %s", code, body)
	}
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.order_children (
			id BIGINT NOT NULL PRIMARY KEY,
			order_id BIGINT NULL,
			CONSTRAINT fk_child_setnull FOREIGN KEY (order_id) REFERENCES %s.orders(id) ON DELETE SET NULL
		) ENGINE=InnoDB
	`, targetDB, targetDB))
	// Pre-mutation drift check rejects!
	env.submitApproveAndAdmit(chFKDrift.ID, planFKDrift)
	exFKDrift := env.waitStatus(chFKDrift.ID, model.SQLExecStatusFailed, 20*time.Second)
	if exFKDrift.ErrorCode == nil || *exFKDrift.ErrorCode != model.SQLExecErrPlanMismatch {
		t.Fatalf("expected sql_exec_plan_mismatch when ON DELETE SET NULL FK added after compile, got %+v", exFKDrift)
	}
	// Compile-time check also rejects!
	chFKCompile := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MySQL 8.0 ON DELETE SET NULL compile rejection")
	code, body, _ = env.compilePlanRaw(chFKCompile.ID, map[string]any{
		"sql": "DELETE FROM orders WHERE id = 1", "execCredentialId": cred.ID,
		"databaseName": targetDB, "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 100, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected for ON DELETE SET NULL child FK, got %d %s", code, body)
	}
}

func TestV190Wave2_MariaDB114_InstantInplaceAndBatchedDML(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mariadb:11.4",
			ExposedPorts: []string{"3306/tcp"},
			Cmd: []string{
				"--log-bin=mariadb-bin",
				"--server-id=114",
				"--binlog-format=ROW",
			},
			Env: map[string]string{"MARIADB_ROOT_PASSWORD": "test"},
			WaitingFor: wait.ForLog("ready for connections").
				WithOccurrence(2).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mariadb:11.4: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mariadb host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mp, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mariadb port: %v", err)
	}
	portNum, _ := strconv.Atoi(mp.Port())

	rootDB, err := sql.Open("mysql", fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum))
	if err != nil {
		t.Fatalf("open mariadb: %v", err)
	}
	defer rootDB.Close()
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mariadb: %v", err)
	}

	mustExec(t, rootDB, `CREATE DATABASE w2maria`)
	mustExec(t, rootDB, `
		CREATE TABLE w2maria.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`)
	for i := 1; i <= 220; i++ {
		mustExec(t, rootDB, `INSERT INTO w2maria.orders (id, status) VALUES (?, 'pending')`, i)
	}
	mustExec(t, rootDB, `CREATE USER 'execm'@'%' IDENTIFIED BY 'execm-pass'`)
	mustExec(t, rootDB, `GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON w2maria.* TO 'execm'@'%'`)
	mustExec(t, rootDB, `GRANT BINLOG MONITOR ON *.* TO 'execm'@'%'`)

	env := setupV190Wave2ControlPlane(t, "ch_v190_w2_maria")
	execDSN := fmt.Sprintf("execm:execm-pass@tcp(%s:%d)/w2maria", host, portNum)
	ci, cred := env.createTargetAndCred("maria114-orders", "mysql", host, portNum, "w2maria",
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace}, execDSN)

	// 1. MariaDB 11.4 mysql_instant (ALGORITHM=INSTANT, never touching MySQL-8-only TOTAL_ROW_VERSIONS).
	chInst := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MariaDB 11.4 instant add column")
	code, body, planInst := env.compilePlanRaw(chInst.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL", "execCredentialId": cred.ID,
		"databaseName": "w2maria", "executionMode": model.SQLExecModeMySQLInstant,
	})
	if code != http.StatusCreated || !strings.HasSuffix(planInst.RenderedSteps[0].RenderedSQL, "ALGORITHM=INSTANT") {
		t.Fatalf("compile MariaDB instant failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chInst.ID, planInst)
	env.waitStatus(chInst.ID, model.SQLExecStatusSucceeded, 20*time.Second)

	// 2. MariaDB 11.4 mysql_inplace (ALGORITHM=NOCOPY, LOCK=NONE).
	chInpl := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "MariaDB 11.4 nocopy add index")
	code, body, planInpl := env.compilePlanRaw(chInpl.ID, map[string]any{
		"sql": "ALTER TABLE orders ADD INDEX idx_status (status)", "execCredentialId": cred.ID,
		"databaseName": "w2maria", "executionMode": model.SQLExecModeMySQLInplace,
	})
	if code != http.StatusCreated || !strings.Contains(planInpl.RenderedSteps[0].RenderedSQL, "ALGORITHM=NOCOPY, LOCK=NONE") {
		t.Fatalf("compile MariaDB inplace failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chInpl.ID, planInpl)
	env.waitStatus(chInpl.ID, model.SQLExecStatusSucceeded, 20*time.Second)

	// 3. MariaDB 11.4 dml_batched captures MariaDB GTID + binlog + SHOW CREATE TABLE.
	chBatch := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "MariaDB 11.4 batched update")
	code, body, planBatch := env.compilePlanRaw(chBatch.ID, map[string]any{
		"sql": "UPDATE orders SET status = 'done' WHERE status = 'pending'", "execCredentialId": cred.ID,
		"databaseName": "w2maria", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile MariaDB batched failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chBatch.ID, planBatch)
	exBatch := env.waitStatus(chBatch.ID, model.SQLExecStatusSucceeded, 20*time.Second)
	if exBatch.RowsAffected != 220 || exBatch.CurrentBatch != 3 {
		t.Fatalf("expected 220 rows across 3 batches on MariaDB 11.4, got rows=%d batches=%d", exBatch.RowsAffected, exBatch.CurrentBatch)
	}
	if exBatch.RecoveryCoords == nil || exBatch.RecoveryCoords.MySQLGTID == "" || exBatch.RecoveryCoords.PreSchemaDDL == "" {
		t.Fatalf("expected MariaDB GTID + PreSchemaDDL recovery coords, got %+v", exBatch.RecoveryCoords)
	}
}

func TestV190Wave2_PostgreSQL16_LocalCASRollback_And_SafeDDL(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("execpgw2"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_w2_secret_123"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	pgHost, _ := container.Host(startCtx)
	if pgHost == "localhost" {
		pgHost = "127.0.0.1"
	}
	pgMapped, _ := container.MappedPort(startCtx, "5432/tcp")
	pgPort, _ := strconv.Atoi(pgMapped.Port())
	pgDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_w2_secret_123@%s:%d/execpgw2?sslmode=disable", pgHost, pgPort)

	pgConn, err := pgx.Connect(ctx, pgDSN)
	if err != nil {
		t.Fatalf("connect pg: %v", err)
	}
	defer func() { _ = pgConn.Close(ctx) }()

	const piiSentinel = "pg-secret-bob-pii@corp.internal"
	for _, stmt := range []string{
		`CREATE TABLE public.pg_orders (id BIGINT PRIMARY KEY, status TEXT NOT NULL, code TEXT NOT NULL, customer_email TEXT NOT NULL, extra_note TEXT NOT NULL DEFAULT 'init', tags INT[] NOT NULL DEFAULT '[2:3]={10,20}'::int[])`,
		`CREATE INDEX idx_preexisting_status ON public.pg_orders (status)`,
	} {
		if _, err := pgConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}
	for i := 1; i <= 250; i++ {
		codeVal := fmt.Sprintf("CODE-%04d", i)
		if i == 2 {
			codeVal = "CODE-0001" // intentional duplicate for CREATE UNIQUE INDEX CONCURRENTLY failure test!
		}
		if _, err := pgConn.Exec(ctx, `INSERT INTO public.pg_orders (id, status, code, customer_email) VALUES ($1, 'open', $2, $3)`, i, codeVal, piiSentinel); err != nil {
			t.Fatalf("pg insert %d: %v", i, err)
		}
	}

	env := setupV190Wave2ControlPlane(t, "ch_v190_w2_pg")
	ci, cred := env.createTargetAndCred("pg16-orders", "postgresql", pgHost, pgPort, "execpgw2",
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModePGSafeDDL}, pgDSN)

	// --- Scenario 1: dml_batched with enableLocalRollback=true -> external write drift -> CAS drift-safe rollback ---
	chRB := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "PG16 batched update with local rollback")
	code, body, planRB := env.compilePlanRaw(chRB.ID, map[string]any{
		"sql": "UPDATE pg_orders SET status = 'archived' WHERE status = 'open'", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 1000, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
		"enableLocalRollback": true, "rollbackTtlHours": 24,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile PG batched rollback failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chRB.ID, planRB)
	exRB := env.waitStatus(chRB.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	if exRB.RowsAffected != 250 || exRB.CurrentBatch != 3 {
		t.Fatalf("expected 250 rows across 3 batches on PG16, got rows=%d batches=%d", exRB.RowsAffected, exRB.CurrentBatch)
	}
	if exRB.RecoveryCoords == nil || exRB.RecoveryCoords.PGRollbackSchema != model.PGRollbackSchemaName || !model.IsValidPGRollbackTableName(exRB.RecoveryCoords.PGRollbackTable) {
		t.Fatalf("expected PG local rollback coords, got %+v", exRB.RecoveryCoords)
	}
	assertZeroPIIInControlHubDB(t, env.db, piiSentinel)

	// Verify 250 rows exist inside target PG _controlhub_rollback.rb_<exec_key>!
	var rbRowCnt int64
	if err := pgConn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "_controlhub_rollback"."%s"`, exRB.RecoveryCoords.PGRollbackTable)).Scan(&rbRowCnt); err != nil || rbRowCnt != 250 {
		t.Fatalf("expected 250 rows in target PG rollback table, got %d err=%v", rbRowCnt, err)
	}

	// Simulate external write drift on modified column of row id=42 AND external
	// update to UNMODIFIED column extra_note on row id=10 BEFORE rollback (P0 #4)!
	if _, err := pgConn.Exec(ctx, `UPDATE public.pg_orders SET status = 'externally_modified' WHERE id = 42`); err != nil {
		t.Fatalf("simulate external drift: %v", err)
	}
	if _, err := pgConn.Exec(ctx, `UPDATE public.pg_orders SET extra_note = 'touched_unmodified' WHERE id = 10`); err != nil {
		t.Fatalf("update unmodified column on id=10: %v", err)
	}

	// P0 #1: Prepare a competing change request to prove competing admission returns
	// 409 sql_exec_target_busy WHILE rollback holds uk_cse_active_target_db!
	chCompete := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "PG16 competing admission during rollback")
	code, body, planCompete := env.compilePlanRaw(chCompete.ID, map[string]any{
		"sql": "UPDATE pg_orders SET extra_note = 'competing' WHERE id = 1", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 10, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile competing change failed: %d %s", code, body)
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chCompete.ID), env.editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("submit competing change: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chCompete.ID), env.adminToken, map[string]any{
		"expectedPrecheckId": planCompete.PrecheckID, "expectedPlanSha256": planCompete.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve competing change: %d %s", rec.Code, rec.Body.String())
	}

	// Hold a brief PostgreSQL row lock on id=1 so rollback blocks in PG while holding ControlHub uk_cse_active_target_db!
	rbHoldConn, err := pgx.Connect(ctx, pgDSN)
	if err != nil {
		t.Fatalf("connect rbHoldConn: %v", err)
	}
	defer func() { _ = rbHoldConn.Close(ctx) }()
	rbHoldTx, err := rbHoldConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin rbHoldTx: %v", err)
	}
	if _, err := rbHoldTx.Exec(ctx, `SELECT id FROM public.pg_orders WHERE id = 1 FOR UPDATE`); err != nil {
		t.Fatalf("lock row 1: %v", err)
	}
	rbDoneCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rbDoneCh <- doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", chRB.ID), env.editorToken, map[string]any{
			"reason": "Revert unintended status archival while preserving newer external writes",
		})
	}()
	// Wait until rollback transitions change_sql_executions -> 'running' (holding uk_cse_active_target_db)!
	lockHeldDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(lockHeldDeadline) {
		var st string
		_ = env.db.QueryRow(`SELECT status FROM change_sql_executions WHERE id = ?`, exRB.ID).Scan(&st)
		if st == model.SQLExecStatusRunning {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Competing admission MUST be rejected with 409 sql_exec_target_busy!
	compRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chCompete.ID), env.editorToken, map[string]any{
		"expectedPlanSha256": planCompete.PlanSHA256,
	})
	_ = rbHoldTx.Commit(ctx)
	rbRec := <-rbDoneCh
	if compRec.Code != http.StatusConflict || !strings.Contains(compRec.Body.String(), `"sql_exec_target_busy"`) {
		t.Fatalf("expected 409 sql_exec_target_busy for competing admission during rollback, got %d %s", compRec.Code, compRec.Body.String())
	}
	if rbRec.Code != http.StatusOK {
		t.Fatalf("POST /changes/%d/execution/rollback = %d %s", chRB.ID, rbRec.Code, rbRec.Body.String())
	}
	var rbResp model.ChangeSQLExecutionRollbackResponse
	if err := json.Unmarshal(rbRec.Body.Bytes(), &rbResp); err != nil {
		t.Fatalf("decode rollback response: %v", err)
	}
	if rbResp.Execution.Status != model.SQLExecStatusRolledBack ||
		rbResp.Rollback.RestoredRows != 249 ||
		rbResp.Rollback.SkippedDriftedRows != 1 ||
		rbResp.Rollback.FailedRows != 0 {
		t.Fatalf("expected CAS rollback restored=249 skippedDrifted=1 failed=0, got %+v", rbResp)
	}
	var row42Status, row10Status, row10Note string
	var row10ArrLower int
	var openCount int64
	_ = pgConn.QueryRow(ctx, `SELECT status FROM public.pg_orders WHERE id = 42`).Scan(&row42Status)
	_ = pgConn.QueryRow(ctx, `SELECT status, extra_note, array_lower(tags, 1) FROM public.pg_orders WHERE id = 10`).Scan(&row10Status, &row10Note, &row10ArrLower)
	_ = pgConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.pg_orders WHERE status = 'open'`).Scan(&openCount)
	if row42Status != "externally_modified" || openCount != 249 {
		t.Fatalf("CAS drift safety failed: row42=%q openCount=%d", row42Status, openCount)
	}
	if row10Status != "open" || row10Note != "touched_unmodified" || row10ArrLower != 2 {
		t.Fatalf("P0 #4 unmodified columns must remain untouched (status=open, extra_note=touched_unmodified, array_lower=2), got status=%q note=%q arrLower=%d", row10Status, row10Note, row10ArrLower)
	}

	// Verify DELETE CAS local rollback (ON CONFLICT DO NOTHING skips externally re-inserted PK!).
	chDelRB := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "PG16 batched DELETE with local rollback")
	code, body, planDelRB := env.compilePlanRaw(chDelRB.ID, map[string]any{
		"sql": "DELETE FROM pg_orders WHERE id BETWEEN 241 AND 250", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 100, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
		"enableLocalRollback": true, "rollbackTtlHours": 24,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile PG batched DELETE failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chDelRB.ID, planDelRB)
	exDelRB := env.waitStatus(chDelRB.ID, model.SQLExecStatusSucceeded, 20*time.Second)
	if exDelRB.RowsAffected != 10 {
		t.Fatalf("expected 10 deleted rows, got %d", exDelRB.RowsAffected)
	}
	// Externally re-insert PK 250 so DELETE rollback skips it via ON CONFLICT DO NOTHING!
	if _, err := pgConn.Exec(ctx, `INSERT INTO public.pg_orders (id, status, code, customer_email) VALUES (250, 'reinserted', 'CODE-REINS', 'new@corp.internal')`); err != nil {
		t.Fatalf("reinsert PK 250: %v", err)
	}
	delRBRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", chDelRB.ID), env.editorToken, map[string]any{
		"reason": "Restore deleted rows without clobbering reinserted PK",
	})
	if delRBRec.Code != http.StatusOK {
		t.Fatalf("DELETE rollback = %d %s", delRBRec.Code, delRBRec.Body.String())
	}
	var delRBResp model.ChangeSQLExecutionRollbackResponse
	_ = json.Unmarshal(delRBRec.Body.Bytes(), &delRBResp)
	if delRBResp.Rollback.RestoredRows != 9 || delRBResp.Rollback.SkippedDriftedRows != 1 {
		t.Fatalf("expected DELETE CAS rollback restored=9 skippedDrifted=1, got %+v", delRBResp.Rollback)
	}

	// P1 #1: Verify ambiguous PG rollback commit returns 502 sql_exec_commit_ambiguous,
	// settles execution to 'unknown' holding uk_cse_active_target_db, and reconciles cleanly with finalOutcome='rolled_back'!
	chUnkRB := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "PG16 rollback uncertain commit + reconcile rolled_back")
	code, body, planUnkRB := env.compilePlanRaw(chUnkRB.ID, map[string]any{
		"sql": "UPDATE pg_orders SET status = 'tmp_unk' WHERE id = 1", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 10, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
		"enableLocalRollback": true, "rollbackTtlHours": 24,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile PG unk rollback failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chUnkRB.ID, planUnkRB)
	env.waitStatus(chUnkRB.ID, model.SQLExecStatusSucceeded, 20*time.Second)

	unkRBExec := sqlexec.NewExecutor()
	unkRBExec.BeforeCommit = func(context.Context, string, string) error { return io.EOF }
	env.parts.SQLExecService.WithPGRollbackExecutor(unkRBExec.ExecutePGLocalRollback)
	unkRBRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", chUnkRB.ID), env.editorToken, map[string]any{
		"reason": "Trigger ambiguous commit during PG rollback",
	})
	env.parts.SQLExecService.WithPGRollbackExecutor(sqlexec.NewExecutor().ExecutePGLocalRollback)
	if unkRBRec.Code != http.StatusBadGateway || !strings.Contains(unkRBRec.Body.String(), `"sql_exec_commit_ambiguous"`) {
		t.Fatalf("expected 502 sql_exec_commit_ambiguous on uncertain PG rollback commit, got %d %s", unkRBRec.Code, unkRBRec.Body.String())
	}
	exUnkRB := env.waitStatus(chUnkRB.ID, model.SQLExecStatusUnknown, 5*time.Second)
	if exUnkRB.Status != model.SQLExecStatusUnknown {
		t.Fatalf("expected execution settled to unknown, got %+v", exUnkRB)
	}
	recRB := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", chUnkRB.ID), env.adminToken, map[string]any{
		"finalOutcome": "rolled_back",
		"note":         "Confirmed target PG row 1 was rolled back cleanly.",
	})
	if recRB.Code != http.StatusOK {
		t.Fatalf("reconcile finalOutcome=rolled_back = %d %s", recRB.Code, recRB.Body.String())
	}
	var exRecRB model.ChangeSQLExecution
	_ = json.Unmarshal(recRB.Body.Bytes(), &exRecRB)
	if exRecRB.Status != model.SQLExecStatusRolledBack {
		t.Fatalf("expected reconciled status=rolled_back, got %+v", exRecRB)
	}

	// P1 #8: Non-starving PG rollback TTL cleanup: 12 unexpired empty tables MUST NOT starve 2 expired populated + 2 stale empty tables!
	futureTTL := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339Nano)
	pastTTL := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	for i := 1; i <= 12; i++ {
		tbl := fmt.Sprintf("rb_00_empty_unexpired_%02d", i)
		if _, err := pgConn.Exec(ctx, fmt.Sprintf(`
			CREATE TABLE "_controlhub_rollback"."%s" (
				id BIGSERIAL PRIMARY KEY, batch_no INTEGER NOT NULL, pk_val BIGINT NOT NULL,
				op TEXT NOT NULL, before_row_jsonb JSONB NOT NULL, after_row_jsonb JSONB NULL,
				captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), expires_at TIMESTAMPTZ NOT NULL
			);
			COMMENT ON TABLE "_controlhub_rollback"."%s" IS '%s';
		`, tbl, tbl, futureTTL)); err != nil {
			t.Fatalf("create unexpired empty rb table %d: %v", i, err)
		}
	}
	for i := 1; i <= 2; i++ {
		popTbl := fmt.Sprintf("rb_99_expired_pop_%02d", i)
		emptyExpTbl := fmt.Sprintf("rb_99_expired_empty_%02d", i)
		if _, err := pgConn.Exec(ctx, fmt.Sprintf(`
			CREATE TABLE "_controlhub_rollback"."%s" (
				id BIGSERIAL PRIMARY KEY, batch_no INTEGER NOT NULL, pk_val BIGINT NOT NULL,
				op TEXT NOT NULL, before_row_jsonb JSONB NOT NULL, after_row_jsonb JSONB NULL,
				captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), expires_at TIMESTAMPTZ NOT NULL
			);
			INSERT INTO "_controlhub_rollback"."%s" (batch_no, pk_val, op, before_row_jsonb, expires_at)
			VALUES (1, 1, 'update', '{}'::jsonb, NOW() - INTERVAL '2 hours');
			CREATE TABLE "_controlhub_rollback"."%s" (
				id BIGSERIAL PRIMARY KEY, batch_no INTEGER NOT NULL, pk_val BIGINT NOT NULL,
				op TEXT NOT NULL, before_row_jsonb JSONB NOT NULL, after_row_jsonb JSONB NULL,
				captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), expires_at TIMESTAMPTZ NOT NULL
			);
			COMMENT ON TABLE "_controlhub_rollback"."%s" IS '%s';
		`, popTbl, popTbl, emptyExpTbl, emptyExpTbl, pastTTL)); err != nil {
			t.Fatalf("create expired cleanup tables %d: %v", i, err)
		}
	}
	dropped, err := sqlexec.CleanupExpiredPGRollbackTables(ctx, pgDSN, "execpgw2", sqlexec.DSNPolicy{
		SSRF: netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}, sqlexec.TargetPin{Host: pgHost, Port: pgPort}, 10)
	if err != nil || dropped != 4 {
		t.Fatalf("expected CleanupExpiredPGRollbackTables dropped=4 (2 expired populated + 2 expired empty, unstarved by 12 unexpired empty), got %d err=%v", dropped, err)
	}

	// --- Scenario 2: pg_safe_ddl SET LOCAL lock_timeout retry on 55P03 with real concurrent blocker ---
	chLock := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 fast alter lock_timeout retry on 55P03")
	code, body, planLock := env.compilePlanRaw(chLock.ID, map[string]any{
		"sql": "ALTER TABLE pg_orders ADD COLUMN note TEXT", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
		"lockTimeoutSec": 1, "maxLockRetries": 5,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile PG fast alter failed: %d %s", code, body)
	}
	blockerConn, err := pgx.Connect(ctx, pgDSN)
	if err != nil {
		t.Fatalf("connect PG blocker: %v", err)
	}
	defer func() { _ = blockerConn.Close(ctx) }()
	blockerTx, err := blockerConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin PG blocker tx: %v", err)
	}
	if _, err := blockerTx.Exec(ctx, `LOCK TABLE public.pg_orders IN ACCESS SHARE MODE`); err != nil {
		t.Fatalf("acquire ACCESS SHARE lock: %v", err)
	}
	env.submitApproveAndAdmit(chLock.ID, planLock)
	var blockerWG sync.WaitGroup
	blockerWG.Add(1)
	go func() {
		defer blockerWG.Done()
		time.Sleep(1800 * time.Millisecond)
		_ = blockerTx.Commit(context.Background())
	}()
	exLock := env.waitStatus(chLock.ID, model.SQLExecStatusSucceeded, 25*time.Second)
	blockerWG.Wait()
	if len(exLock.Steps) != 1 {
		t.Fatalf("expected 1 step for fast alter, got %+v", exLock.Steps)
	}
	if retries, _ := exLock.Steps[0].Telemetry["lockRetries"].(float64); retries < 1 {
		t.Fatalf("expected >= 1 55P03 lock_timeout retry in telemetry, got %+v", exLock.Steps[0].Telemetry)
	}

	// --- Scenario 3: CREATE UNIQUE INDEX CONCURRENTLY failure -> OID-verified INVALID index cleanup (pre-existing untouched) ---
	chDupIdx := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 unique concurrent index duplicate cleanup")
	code, body, planDupIdx := env.compilePlanRaw(chDupIdx.ID, map[string]any{
		"sql": "CREATE UNIQUE INDEX CONCURRENTLY idx_dup_code ON pg_orders (code)", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
		"lockTimeoutSec": 2, "maxLockRetries": 2,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile dup unique index failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chDupIdx.ID, planDupIdx)
	exDupIdx := env.waitStatus(chDupIdx.ID, model.SQLExecStatusFailed, 25*time.Second)
	if len(exDupIdx.Steps) != 1 || exDupIdx.Steps[0].Telemetry["invalidIndexOid"] == nil || exDupIdx.Steps[0].Telemetry["invalidIndexCleanedUp"] != true {
		t.Fatalf("expected invalidIndexOid + invalidIndexCleanedUp=true in step telemetry, got %+v", exDupIdx.Steps)
	}
	var invalidRemaining, preExistingCount int
	_ = pgConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_index WHERE NOT indisvalid`).Scan(&invalidRemaining)
	_ = pgConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_indexes WHERE schemaname = 'public' AND indexname = 'idx_preexisting_status'`).Scan(&preExistingCount)
	if invalidRemaining != 0 || preExistingCount != 1 {
		t.Fatalf("expected 0 invalid indexes and pre-existing index untouched, got invalid=%d preexisting=%d", invalidRemaining, preExistingCount)
	}

	// Valid CREATE INDEX CONCURRENTLY succeeds outside any TX block and verifies indisvalid=true.
	chGoodIdx := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 valid concurrent index")
	code, body, planGoodIdx := env.compilePlanRaw(chGoodIdx.ID, map[string]any{
		"sql": "CREATE INDEX CONCURRENTLY idx_pg_orders_note ON pg_orders (note)", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile valid concurrent index failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chGoodIdx.ID, planGoodIdx)
	exGoodIdx := env.waitStatus(chGoodIdx.ID, model.SQLExecStatusSucceeded, 25*time.Second)
	if len(exGoodIdx.Steps) != 1 || exGoodIdx.Steps[0].Telemetry["indexValid"] != true {
		t.Fatalf("expected verified indexValid=true in CREATE INDEX CONCURRENTLY telemetry, got %+v", exGoodIdx.Steps)
	}

	// P0 #7: Reject CREATE INDEX CONCURRENTLY IF NOT EXISTS at compile time.
	chIFNE := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 reject IF NOT EXISTS concurrent index")
	code, body, _ = env.compilePlanRaw(chIFNE.ID, map[string]any{
		"sql": "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ifne_bad ON pg_orders (note)", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected for CREATE INDEX CONCURRENTLY IF NOT EXISTS, got %d %s", code, body)
	}

	// --- Scenario 4: Two-phase ADD CONSTRAINT ... NOT VALID -> VALIDATE CONSTRAINT + partial-state resume ---
	chCon := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 two-phase CHECK constraint")
	code, body, planCon := env.compilePlanRaw(chCon.ID, map[string]any{
		"sql": "ALTER TABLE pg_orders ADD CONSTRAINT chk_pg_orders_status_nonempty CHECK (status <> '')", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
	})
	if code != http.StatusCreated || len(planCon.RenderedSteps) != 2 {
		t.Fatalf("compile two-phase constraint failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chCon.ID, planCon)
	exCon := env.waitStatus(chCon.ID, model.SQLExecStatusSucceeded, 25*time.Second)
	if len(exCon.Steps) != 2 || exCon.Steps[0].Status != model.SQLExecStepSucceeded || exCon.Steps[1].Status != model.SQLExecStepSucceeded {
		t.Fatalf("expected 2 succeeded steps for two-phase constraint, got %+v", exCon.Steps)
	}
	var conValid bool
	if err := pgConn.QueryRow(ctx, `SELECT convalidated FROM pg_catalog.pg_constraint WHERE conname = 'chk_pg_orders_status_nonempty'`).Scan(&conValid); err != nil || !conValid {
		t.Fatalf("expected chk_pg_orders_status_nonempty convalidated=true, got %v err=%v", conValid, err)
	}

	// Partial-state resume: pre-create NOT VALID constraint -> Step 1 skips cleanly, Step 2 validates!
	if _, err := pgConn.Exec(ctx, `ALTER TABLE public.pg_orders ADD CONSTRAINT chk_pg_orders_id_pos CHECK (id > 0) NOT VALID`); err != nil {
		t.Fatalf("pre-create NOT VALID constraint: %v", err)
	}
	chConResume := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 two-phase constraint partial resume")
	code, body, planConResume := env.compilePlanRaw(chConResume.ID, map[string]any{
		"sql": "ALTER TABLE pg_orders ADD CONSTRAINT chk_pg_orders_id_pos CHECK (id > 0)", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
	})
	if code != http.StatusCreated || len(planConResume.RenderedSteps) != 2 {
		t.Fatalf("compile two-phase resume failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chConResume.ID, planConResume)
	exConResume := env.waitStatus(chConResume.ID, model.SQLExecStatusSucceeded, 25*time.Second)
	if len(exConResume.Steps) != 2 || exConResume.Steps[0].Status != model.SQLExecStepSkipped || exConResume.Steps[1].Status != model.SQLExecStepSucceeded {
		t.Fatalf("expected Step 1 skipped (already NOT VALID) and Step 2 succeeded, got %+v", exConResume.Steps)
	}
	if err := pgConn.QueryRow(ctx, `SELECT convalidated FROM pg_catalog.pg_constraint WHERE conname = 'chk_pg_orders_id_pos'`).Scan(&conValid); err != nil || !conValid {
		t.Fatalf("expected chk_pg_orders_id_pos convalidated=true after resume, got %v err=%v", conValid, err)
	}

	// P1 #4: Partial-state resume with DRIFTED NOT VALID constraint definition MUST be rejected with sql_exec_plan_mismatch!
	if _, err := pgConn.Exec(ctx, `ALTER TABLE public.pg_orders ADD CONSTRAINT chk_pg_orders_drift CHECK (id > 999) NOT VALID`); err != nil {
		t.Fatalf("pre-create drifted NOT VALID constraint: %v", err)
	}
	chConDrift := env.createChange(ci.ID, model.ChangeTypeDatabaseDDL, "PG16 two-phase drifted constraint rejected")
	code, body, planConDrift := env.compilePlanRaw(chConDrift.ID, map[string]any{
		"sql": "ALTER TABLE pg_orders ADD CONSTRAINT chk_pg_orders_drift CHECK (id > 0)", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModePGSafeDDL,
	})
	if code != http.StatusCreated || len(planConDrift.RenderedSteps) != 2 {
		t.Fatalf("compile drifted constraint test failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chConDrift.ID, planConDrift)
	exConDrift := env.waitStatus(chConDrift.ID, model.SQLExecStatusFailed, 25*time.Second)
	if exConDrift.ErrorCode == nil || *exConDrift.ErrorCode != model.SQLExecErrPlanMismatch {
		t.Fatalf("expected sql_exec_plan_mismatch when existing NOT VALID constraint definition drifted, got %+v", exConDrift)
	}

	// P0 #5: PG child FK with ON DELETE SET NULL rejected at compile time!
	if _, err := pgConn.Exec(ctx, `CREATE TABLE public.pg_order_children (id BIGINT PRIMARY KEY, order_id BIGINT REFERENCES public.pg_orders(id) ON DELETE SET NULL)`); err != nil {
		t.Fatalf("create PG SET NULL child table: %v", err)
	}
	chPGFK := env.createChange(ci.ID, model.ChangeTypeDatabaseDML, "PG16 reject ON DELETE SET NULL FK")
	code, body, _ = env.compilePlanRaw(chPGFK.ID, map[string]any{
		"sql": "DELETE FROM pg_orders WHERE id = 1", "execCredentialId": cred.ID,
		"databaseName": "execpgw2", "schemaName": "public", "executionMode": model.SQLExecModeDMLBatched,
		"maxAffectedRows": 10, "batchSize": 100, "sleepMs": 0, "maxLagMs": 0,
	})
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"sql_exec_plan_rejected"`) {
		t.Fatalf("expected 422 sql_exec_plan_rejected for PG ON DELETE SET NULL child FK, got %d %s", code, body)
	}
}
