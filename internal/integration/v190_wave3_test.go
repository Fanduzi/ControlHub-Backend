//go:build integration

package integration

import (
	"bufio"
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

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/ddlrunner"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/sqlexec"
)

type v190W3Env struct {
	t                *testing.T
	db               *sql.DB
	router           http.Handler
	server           *httptest.Server
	parts            serverboot.Parts
	clk              *v180StepClock
	adminToken       string
	editorToken      string
	adminTOTPSecret  string
	editorTOTPSecret string
	prodEnvID        uint64
	stagingEnvID     uint64
	ownerID          uint64
}

func setupV190Wave3ControlPlane(t *testing.T, dbName string) *v190W3Env {
	t.Helper()
	db := setupIsolatedV160DB(t, dbName)
	adminEmail := dbName + "-admin@example.com"
	editorEmail := dbName + "-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var prodEnvID, stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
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
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
			WorkerEnabled: true,
		},
	})
	t.Cleanup(func() { parts.Close() })
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	router := api.NewRouter(deps)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	adminSecret := enrollAdminTOTP(t, router, adminToken, clk)
	editorSecret := enrollAdminTOTP(t, router, editorToken, clk)
	adminToken = mustLoginWithTOTP(t, router, adminEmail, "secret123", nextStepTOTPCode(t, adminSecret, clk))
	editorToken = mustLoginWithTOTP(t, router, editorEmail, "secret123", nextStepTOTPCode(t, editorSecret, clk))

	return &v190W3Env{
		t:                t,
		db:               db,
		router:           router,
		server:           srv,
		parts:            parts,
		clk:              clk,
		adminToken:       adminToken,
		editorToken:      editorToken,
		adminTOTPSecret:  adminSecret,
		editorTOTPSecret: editorSecret,
		prodEnvID:        prodEnvID,
		stagingEnvID:     stagingEnvID,
		ownerID:          ownerID,
	}
}

func (e *v190W3Env) createTargetAndCred(name string, envID uint64, engine, host string, port int, dbName string, modes []string, dsn string) (model.Resource, model.DBExecCredential) {
	e.t.Helper()
	ciRec := doWave2JSON(e.t, e.router, http.MethodPost, "/resources", e.adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": engine,
		"name": name + "-ci", "displayName": name + " CI",
		"environmentId": envID, "ownerId": e.ownerID,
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

func (e *v190W3Env) createChange(ciID, envID uint64, changeType, title string) model.ChangeRequest {
	e.t.Helper()
	rec := doWave2JSON(e.t, e.router, http.MethodPost, "/changes", e.editorToken, map[string]any{
		"title": title, "description": "Wave 3 governed execution test",
		"changeType": changeType, "riskLevel": "high",
		"resourceId": ciID, "scopeEnvironmentId": envID,
		"rollbackPlan": "binlogviz flashback / gh-ost shadow table abort",
	})
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create change %q = %d %s", title, rec.Code, rec.Body.String())
	}
	var ch model.ChangeRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	return ch
}

func (e *v190W3Env) compilePlanRaw(changeID uint64, payload map[string]any) (int, string, model.ChangeSQLExecutionPlan) {
	e.t.Helper()
	rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", changeID), e.editorToken, payload)
	var plan model.ChangeSQLExecutionPlan
	if rec.Code == http.StatusCreated {
		_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	}
	return rec.Code, rec.Body.String(), plan
}

func (e *v190W3Env) submitApproveAndAdmit(changeID uint64, plan model.ChangeSQLExecutionPlan, isProd bool) model.ChangeSQLExecution {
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
	admitBody := map[string]any{"expectedPlanSha256": plan.PlanSHA256}
	if isProd {
		admitBody["totpCode"] = nextStepTOTPCode(e.t, e.editorTOTPSecret, e.clk)
	}
	rec := doWave2JSON(e.t, e.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", changeID), e.editorToken, admitBody)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("admit change %d = %d %s", changeID, rec.Code, rec.Body.String())
	}
	var execItem model.ChangeSQLExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &execItem)
	return execItem
}

func (e *v190W3Env) getExecution(changeID uint64) model.ChangeSQLExecution {
	e.t.Helper()
	rec := doWave2JSON(e.t, e.router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), e.editorToken, nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET execution for change %d = %d %s", changeID, rec.Code, rec.Body.String())
	}
	var ex model.ChangeSQLExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &ex)
	return ex
}

func (e *v190W3Env) waitStatus(changeID uint64, wantStatus string, timeout time.Duration) model.ChangeSQLExecution {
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
			if wantStatus != last.Status && (last.Status == model.SQLExecStatusFailed || last.Status == model.SQLExecStatusUnknown || last.Status == model.SQLExecStatusCancelled || last.Status == model.SQLExecStatusSucceeded || last.Status == model.SQLExecStatusRolledBack) {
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

func buildRealBinlogvizBinary(t *testing.T) string {
	t.Helper()
	if explicit := strings.TrimSpace(os.Getenv("CONTROLHUB_TEST_BINLOGVIZ_BIN")); explicit != "" {
		return explicit
	}
	if p, err := exec.LookPath("binlogviz"); err == nil {
		if err := exec.Command(p, "flashback", "--help").Run(); err == nil {
			return p
		}
	}
	candidates := []string{}
	if srcEnv := strings.TrimSpace(os.Getenv("CONTROLHUB_TEST_BINLOGVIZ_SRC")); srcEnv != "" {
		candidates = append(candidates, srcEnv)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Clean(filepath.Join(wd, "..", "..", "..", "BinlogVisualizer")))
	}
	for _, srcDir := range candidates {
		if _, err := os.Stat(filepath.Join(srcDir, "go.mod")); err != nil {
			continue
		}
		outBin := filepath.Join(t.TempDir(), "binlogviz")
		cmd := exec.Command("go", "build", "-C", srcDir, "-o", outBin, ".")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build real binlogviz binary from %s: %v\n%s", srcDir, err, string(out))
		}
		return outBin
	}
	if os.Getenv("CI") != "" {
		t.Fatal("binlogviz v0.48.1+ binary is required in CI (set CONTROLHUB_TEST_BINLOGVIZ_BIN)")
	}
	t.Skip("binlogviz v0.48.1+ with flashback support not found on PATH or sibling BinlogVisualizer checkout (set CONTROLHUB_TEST_BINLOGVIZ_BIN)")
	return ""
}

func locateRealMySQLClient(t *testing.T) string {
	t.Helper()
	if explicit := strings.TrimSpace(os.Getenv("CONTROLHUB_TEST_MYSQL_BIN")); explicit != "" {
		return explicit
	}
	for _, candidate := range []string{
		"/opt/homebrew/opt/mysql@8.0/bin/mysql",
		"/opt/homebrew/bin/mysql",
		"/usr/local/bin/mysql",
		"/usr/bin/mysql",
	} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	if p, err := exec.LookPath("mysql"); err == nil {
		return p
	}
	t.Fatal("stock mysql client binary not found in PATH or Homebrew")
	return ""
}

func startLiveMySQL80ForWave3(t *testing.T) (string, int, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mysql:8.0",
			ExposedPorts: []string{"3306/tcp"},
			Cmd: []string{
				"--log-bin=mysql-bin",
				"--server-id=803",
				"--gtid-mode=ON",
				"--enforce-gtid-consistency=ON",
				"--binlog-format=ROW",
				"--binlog-row-image=FULL",
			},
			Env: map[string]string{"MYSQL_ROOT_PASSWORD": "test"},
			WaitingFor: wait.ForLog("port: 3306  MySQL Community Server - GPL").
				WithOccurrence(1).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mysql:8.0: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("mysql:8.0 host: %v", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	mp, err := c.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mysql:8.0 port: %v", err)
	}
	portNum, _ := strconv.Atoi(mp.Port())

	rootDSN := fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum)
	rootDB, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatalf("open mysql:8.0: %v", err)
	}
	t.Cleanup(func() { _ = rootDB.Close() })
	if err := rootDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mysql:8.0: %v", err)
	}
	return host, portNum, rootDB
}

func TestV190Wave3_MySQL80_RealBinlogvizFlashbackDriftAndRollback(t *testing.T) {
	binlogvizBin := buildRealBinlogvizBinary(t)
	mysqlBin := locateRealMySQLClient(t)
	host, portNum, rootDB := startLiveMySQL80ForWave3(t)

	mustExec(t, rootDB, `CREATE DATABASE w3fb`)
	mustExec(t, rootDB, `
		CREATE TABLE w3fb.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			customer_email VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`)
	const piiSentinel = "secret-w3-flashback-alice@corp.internal"
	for i := 1; i <= 150; i++ {
		mustExec(t, rootDB, `INSERT INTO w3fb.orders (id, status, customer_email) VALUES (?, 'pending', ?)`, i, piiSentinel)
	}
	mustExec(t, rootDB, `INSERT INTO w3fb.orders (id, status, customer_email) VALUES (200, 'other', ?)`, piiSentinel)
	mustExec(t, rootDB, `INSERT INTO w3fb.orders (id, status, customer_email) VALUES (201, 'nopfs_pending', ?)`, piiSentinel)

	mustExec(t, rootDB, `CREATE USER 'execw3'@'%' IDENTIFIED WITH mysql_native_password BY 'execw3-pass'`)
	mustExec(t, rootDB, `GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON w3fb.* TO 'execw3'@'%'`)
	mustExec(t, rootDB, `GRANT SELECT ON performance_schema.* TO 'execw3'@'%'`)
	mustExec(t, rootDB, `GRANT ALL PRIVILEGES ON binlogviz.* TO 'execw3'@'%'`)
	mustExec(t, rootDB, `GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'execw3'@'%'`)

	// Second credential intentionally lacks SELECT on performance_schema.* so
	// per-session exact GTID capture fails closed (P0 #1 negative gate).
	mustExec(t, rootDB, `CREATE USER 'execw3_nopfs'@'%' IDENTIFIED WITH mysql_native_password BY 'execw3-nopfs-pass'`)
	mustExec(t, rootDB, `GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON w3fb.* TO 'execw3_nopfs'@'%'`)
	mustExec(t, rootDB, `GRANT REPLICATION CLIENT ON *.* TO 'execw3_nopfs'@'%'`)

	env := setupV190Wave3ControlPlane(t, "ch_v190_w3_fb")
	execDSN := fmt.Sprintf("execw3:execw3-pass@tcp(%s:%d)/w3fb", host, portNum)
	ci, cred := env.createTargetAndCred("w3-prod-orders", env.prodEnvID, "mysql", host, portNum, "w3fb",
		[]string{model.SQLExecModeDMLBatched, model.SQLExecModeMySQLGhost}, execDSN)

	noPFSCredRec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-execution-credentials", env.adminToken, map[string]any{
		"name": "w3-prod-orders-nopfs-cred", "resourceId": ci.ID, "engine": "mysql",
		"allowedDatabases": []string{"w3fb"}, "allowedModes": []string{model.SQLExecModeDMLBatched},
		"maxDmlRowsPerChange": 100000, "dsn": fmt.Sprintf("execw3_nopfs:execw3-nopfs-pass@tcp(%s:%d)/w3fb", host, portNum),
	})
	if noPFSCredRec.Code != http.StatusCreated {
		t.Fatalf("create nopfs cred = %d %s", noPFSCredRec.Code, noPFSCredRec.Body.String())
	}
	var noPFSCred model.DBExecCredential
	_ = json.Unmarshal(noPFSCredRec.Body.Bytes(), &noPFSCred)

	// 1. Register pull-mode DDL runner with pinned image digest; verify token secrecy, rotation overlap, and digest pinning!
	pinnedDigest := "sha256:" + strings.Repeat("a", 64)
	createRunnerRec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-ddl-runners", env.adminToken, map[string]any{
		"name":               "w3-prod-runner",
		"scopeEnvironmentId": env.prodEnvID,
		"allowedResourceIds": []uint64{ci.ID},
		"allowedModes":       []string{model.DDLRunnerModeMySQLGhost, model.DDLRunnerModeBinlogVizFlashback},
		"pinnedImageDigest":  pinnedDigest,
	})
	if createRunnerRec.Code != http.StatusCreated {
		t.Fatalf("create ddl runner = %d %s", createRunnerRec.Code, createRunnerRec.Body.String())
	}
	var issued model.DBDDLRunnerIssueResponse
	_ = json.Unmarshal(createRunnerRec.Body.Bytes(), &issued)
	if !model.IsValidDDLRunnerToken(issued.Token) {
		t.Fatalf("expected valid chdr_ token, got %q", issued.Token)
	}

	// GET /admin/db-ddl-runners must NEVER expose token or tokenHash.
	listRec := doWave2JSON(t, env.router, http.MethodGet, "/admin/db-ddl-runners", env.adminToken, nil)
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), issued.Token) || strings.Contains(listRec.Body.String(), "tokenHash") {
		t.Fatalf("unexpected GET /admin/db-ddl-runners response: %d %s", listRec.Code, listRec.Body.String())
	}

	// Mismatched image digest must be refused with 403 ddl_runner_digest_mismatch.
	badDigestClient, err := ddlrunner.NewClient(ddlrunner.ClientConfig{
		BaseURL:               env.server.URL,
		Token:                 issued.Token,
		ImageDigest:           "sha256:" + strings.Repeat("9", 64),
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient(badDigest): %v", err)
	}
	if _, hbErr := badDigestClient.Heartbeat(context.Background(), model.DDLRunnerHeartbeatRequest{RunnerVersion: "v1.9.0"}); hbErr == nil || !strings.Contains(hbErr.Error(), "ddl_runner_digest_mismatch") {
		t.Fatalf("expected ddl_runner_digest_mismatch, got %v", hbErr)
	}

	// Rotate token (grace 15m): verify BOTH old and new tokens authenticate during grace overlap!
	rotRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/admin/db-ddl-runners/%d/rotate-token", issued.Runner.ID), env.adminToken, map[string]any{"graceMinutes": 15})
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate token = %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotated model.DBDDLRunnerIssueResponse
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotated)

	oldClient, err := ddlrunner.NewClient(ddlrunner.ClientConfig{
		BaseURL:               env.server.URL,
		Token:                 issued.Token,
		ImageDigest:           pinnedDigest,
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient(old): %v", err)
	}
	if _, err := oldClient.Heartbeat(context.Background(), model.DDLRunnerHeartbeatRequest{RunnerVersion: "v1.9.0"}); err != nil {
		t.Fatalf("previous token should succeed during rotation grace overlap: %v", err)
	}

	runnerClient, err := ddlrunner.NewClient(ddlrunner.ClientConfig{
		BaseURL:               env.server.URL,
		Token:                 rotated.Token,
		ImageDigest:           pinnedDigest,
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient(rotated): %v", err)
	}
	runner := ddlrunner.NewRunner(runnerClient, ddlrunner.RunnerConfig{
		RunnerVersion:         "v1.9.0-test",
		ImageDigest:           pinnedDigest,
		BinlogvizBinary:       binlogvizBin,
		MySQLBinary:           mysqlBin,
		WorkDir:               t.TempDir(),
		LeaseRenewInterval:    500 * time.Millisecond,
		AllowInsecureLocalDev: true,
	})
	if _, err := runner.SendHeartbeat(context.Background()); err != nil {
		t.Fatalf("SendHeartbeat failed: %v", err)
	}

	// 2. Run 2-batch governed dml_batched updating rows 1..150 to 'archived' on production MySQL 8.0,
	// WHILE an interleaved concurrent writer updates row id=200 on the SAME table strictly between
	// batch 1 and batch 2! Flashback MUST undo ONLY our 2 exact committed GTIDs (P0 #1).
	ch := env.createChange(ci.ID, env.prodEnvID, model.ChangeTypeDatabaseDML, "Wave 3 archive pending orders")
	code, body, plan := env.compilePlanRaw(ch.ID, map[string]any{
		"sql":              "UPDATE orders SET status = 'archived' WHERE status = 'pending'",
		"execCredentialId": cred.ID,
		"databaseName":     "w3fb",
		"executionMode":    model.SQLExecModeDMLBatched,
		"maxAffectedRows":  200,
		"batchSize":        100,
		"sleepMs":          600,
		"maxLagMs":         0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile dml_batched failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(ch.ID, plan, true)

	// Interleave a concurrent writer on the SAME table between batch 1 (100 rows) and batch 2 (50 rows).
	concurrentDone := make(chan error, 1)
	concurrentInterleaved := make(chan bool, 1)
	go func() {
		deadline := time.Now().Add(20 * time.Second)
		interleaved := false
		for time.Now().Before(deadline) {
			var archived int
			if err := rootDB.QueryRow(`SELECT COUNT(*) FROM w3fb.orders WHERE status = 'archived'`).Scan(&archived); err == nil && archived >= 100 {
				interleaved = archived < 150
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		_, err := rootDB.Exec(`UPDATE w3fb.orders SET status = 'concurrent_writer_ok' WHERE id = 200`)
		concurrentInterleaved <- interleaved
		concurrentDone <- err
	}()

	exDone := env.waitStatus(ch.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	if wErr := <-concurrentDone; wErr != nil {
		t.Fatalf("concurrent writer UPDATE failed: %v", wErr)
	}
	if !<-concurrentInterleaved {
		t.Fatalf("expected concurrent writer to commit strictly between batch 1 and batch 2")
	}
	if exDone.RowsAffected != 150 || exDone.CurrentBatch != 2 || exDone.RecoveryCoords == nil ||
		exDone.RecoveryCoords.PreMySQLGTID == "" || exDone.RecoveryCoords.MySQLGTID == "" ||
		exDone.RecoveryCoords.GTIDScope != model.GTIDScopeSessionExact ||
		exDone.RecoveryCoords.CoordinatesIncomplete ||
		len(exDone.RecoveryCoords.CommittedGTIDs) != 2 ||
		!strings.Contains(exDone.RecoveryCoords.PreSchemaDDL, "CREATE TABLE `orders`") {
		t.Fatalf("expected 150 affected rows across 2 batches + 2 exact session GTIDs, got rows=%d batches=%d coords=%+v",
			exDone.RowsAffected, exDone.CurrentBatch, exDone.RecoveryCoords)
	}

	// 3. Mutate row id=2 externally to create real write drift!
	mustExec(t, rootDB, `UPDATE w3fb.orders SET status = 'manual_override' WHERE id = 2`)

	// 4. Request sanitized binlogviz flashback --plan --conflict guard preview via pull-mode runner.
	fbReqRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/flashback-plan", ch.ID), env.editorToken, map[string]any{})
	if fbReqRec.Code != http.StatusAccepted {
		t.Fatalf("POST flashback-plan = %d %s", fbReqRec.Code, fbReqRec.Body.String())
	}

	claimed, err := runner.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("runner.RunOnce(flashback-plan) claimed=%v err=%v", claimed, err)
	}

	exWithPlan := env.getExecution(ch.ID)
	if exWithPlan.RecoveryCoords == nil || exWithPlan.RecoveryCoords.FlashbackPlan == nil {
		t.Fatalf("expected pinned flashbackPlan in recoveryCoords, got %+v", exWithPlan.RecoveryCoords)
	}
	fbPlan := exWithPlan.RecoveryCoords.FlashbackPlan
	if fbPlan.PlanVersion != 2 || fbPlan.ConflictMode != "guard" || fbPlan.ConflictCount != 1 || fbPlan.EstimatedRows != 150 ||
		fbPlan.WouldRefuse || len(fbPlan.PlanSHA256) != 64 || len(fbPlan.ArtifactSHA256) != 64 || len(fbPlan.CommittedGTIDs) != 2 {
		t.Fatalf("unexpected real binlogviz flashback plan summary: %+v", fbPlan)
	}
	// CRITICAL: ZERO PII sentinel anywhere in ControlHub DB!
	assertZeroPIIInControlHubDB(t, env.db, piiSentinel)

	// 5. Rollback without Step-Up TOTP -> 403 sql_exec_step_up_required; wrong SHA -> 409 sql_exec_plan_mismatch.
	noTOTP := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", ch.ID), env.editorToken, map[string]any{
		"reason":                      "Revert order archive after drift review",
		"expectedFlashbackPlanSha256": fbPlan.PlanSHA256,
	})
	if noTOTP.Code != http.StatusForbidden || !strings.Contains(noTOTP.Body.String(), `"sql_exec_step_up_required"`) {
		t.Fatalf("expected 403 sql_exec_step_up_required, got %d %s", noTOTP.Code, noTOTP.Body.String())
	}

	badSHA := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", ch.ID), env.editorToken, map[string]any{
		"reason":                      "Revert order archive after drift review",
		"expectedFlashbackPlanSha256": strings.Repeat("0", 64),
		"totpCode":                    nextStepTOTPCode(t, env.editorTOTPSecret, env.clk),
	})
	if badSHA.Code != http.StatusConflict || !strings.Contains(badSHA.Body.String(), `"sql_exec_plan_mismatch"`) {
		t.Fatalf("expected 409 sql_exec_plan_mismatch, got %d %s", badSHA.Code, badSHA.Body.String())
	}

	// 6. Queue governed MySQL flashback rollback with exact pinned SHA + Step-Up TOTP -> 202 Accepted!
	rbRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/rollback", ch.ID), env.editorToken, map[string]any{
		"reason":                      "Revert order archive safely with conflict guard",
		"expectedFlashbackPlanSha256": fbPlan.PlanSHA256,
		"totpCode":                    nextStepTOTPCode(t, env.editorTOTPSecret, env.clk),
	})
	if rbRec.Code != http.StatusAccepted {
		t.Fatalf("POST rollback (MySQL flashback) = %d %s", rbRec.Code, rbRec.Body.String())
	}

	// P1 #7: pause/throttle_update on a queued/running flashback apply job MUST be rejected with 409!
	fbPauseRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", ch.ID), env.editorToken, map[string]any{
		"action": "pause",
	})
	if fbPauseRec.Code != http.StatusConflict || !strings.Contains(fbPauseRec.Body.String(), `"sql_exec_invalid_state"`) {
		t.Fatalf("expected 409 sql_exec_invalid_state rejecting pause on flashback job, got %d %s", fbPauseRec.Code, fbPauseRec.Body.String())
	}

	// Pull-mode runner executes real `binlogviz flashback --conflict guard --include-gtids ...` + `verify` + stock `mysql`!
	claimed, err = runner.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("runner.RunOnce(flashback-apply) claimed=%v err=%v", claimed, err)
	}

	exRolledBack := env.waitStatus(ch.ID, model.SQLExecStatusRolledBack, 10*time.Second)
	if exRolledBack.Status != model.SQLExecStatusRolledBack {
		t.Fatalf("final execution status = %q, want rolled_back", exRolledBack.Status)
	}

	// Verify live MySQL 8.0 table state:
	// - rows 1, 3..150 (149 rows) restored to 'pending'
	// - drifted row id=2 kept 'manual_override'
	// - interleaved concurrent writer row id=200 STILL 'concurrent_writer_ok' (NOT undone!)
	// - untouched row id=201 STILL 'nopfs_pending'
	rows, err := rootDB.Query(`SELECT id, status FROM w3fb.orders ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query orders after flashback: %v", err)
	}
	defer rows.Close()
	gotStatuses := make(map[int]string)
	for rows.Next() {
		var id int
		var st string
		if err := rows.Scan(&id, &st); err != nil {
			t.Fatalf("scan order: %v", err)
		}
		gotStatuses[id] = st
	}
	for i := 1; i <= 150; i++ {
		want := "pending"
		if i == 2 {
			want = "manual_override"
		}
		if gotStatuses[i] != want {
			t.Fatalf("row id=%d status after exact-GTID flashback = %q, want %q", i, gotStatuses[i], want)
		}
	}
	if gotStatuses[200] != "concurrent_writer_ok" {
		t.Fatalf("CRITICAL P0 #1 VIOLATION: interleaved concurrent writer row id=200 status = %q, want concurrent_writer_ok", gotStatuses[200])
	}
	if gotStatuses[201] != "nopfs_pending" {
		t.Fatalf("row id=201 status = %q, want nopfs_pending", gotStatuses[201])
	}
	assertZeroPIIInControlHubDB(t, env.db, piiSentinel)

	// 7. P0 #1 fail-closed check: execution without exact session GTID evidence
	// (no performance_schema privilege) MUST be rejected with 409 sql_exec_rollback_unavailable!
	chNoPFS := env.createChange(ci.ID, env.prodEnvID, model.ChangeTypeDatabaseDML, "Wave 3 incomplete GTID evidence check")
	code, body, planNoPFS := env.compilePlanRaw(chNoPFS.ID, map[string]any{
		"sql":              "UPDATE orders SET status = 'nopfs_done' WHERE id = 201",
		"execCredentialId": noPFSCred.ID,
		"databaseName":     "w3fb",
		"executionMode":    model.SQLExecModeDMLBatched,
		"maxAffectedRows":  100,
		"batchSize":        100,
		"sleepMs":          0,
		"maxLagMs":         0,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile nopfs dml_batched failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chNoPFS.ID, planNoPFS, true)
	exNoPFS := env.waitStatus(chNoPFS.ID, model.SQLExecStatusSucceeded, 30*time.Second)
	if exNoPFS.RecoveryCoords == nil || !exNoPFS.RecoveryCoords.CoordinatesIncomplete || exNoPFS.RecoveryCoords.GTIDScope == model.GTIDScopeSessionExact {
		t.Fatalf("expected coordinatesIncomplete=true without performance_schema SELECT, got %+v", exNoPFS.RecoveryCoords)
	}
	noPFSPlanRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/flashback-plan", chNoPFS.ID), env.editorToken, map[string]any{})
	if noPFSPlanRec.Code != http.StatusConflict || !strings.Contains(noPFSPlanRec.Body.String(), `"sql_exec_rollback_unavailable"`) {
		t.Fatalf("expected 409 sql_exec_rollback_unavailable on incomplete GTID evidence, got %d %s", noPFSPlanRec.Code, noPFSPlanRec.Body.String())
	}

	// 8. Deleting a runner referenced by change_sql_executions MUST fail with 409 db_ddl_runner_in_use (ON DELETE RESTRICT)!
	delRec := doWave2JSON(t, env.router, http.MethodDelete, fmt.Sprintf("/admin/db-ddl-runners/%d", issued.Runner.ID), env.adminToken, nil)
	if delRec.Code != http.StatusConflict || !strings.Contains(delRec.Body.String(), `"db_ddl_runner_in_use"`) {
		t.Fatalf("DELETE referenced runner = %d %s, want 409 db_ddl_runner_in_use", delRec.Code, delRec.Body.String())
	}
}

// TestWave3FakeGhostSubprocess runs as a child process simulating gh-ost v1.1.11
// with a real Unix domain socket, --postpone-cut-over-flag-file, and --panic-flag-file.
func TestWave3FakeGhostSubprocess(t *testing.T) {
	if os.Getenv("CONTROLHUB_W3_FAKE_GHOST") != "1" {
		return
	}
	mode := os.Getenv("CONTROLHUB_W3_FAKE_GHOST_MODE")
	var sockPath, postponePath, panicPath, assumeMaster string
	for _, arg := range os.Args {
		switch {
		case strings.HasPrefix(arg, "--serve-socket-file="):
			sockPath = strings.TrimPrefix(arg, "--serve-socket-file=")
		case strings.HasPrefix(arg, "--postpone-cut-over-flag-file="):
			postponePath = strings.TrimPrefix(arg, "--postpone-cut-over-flag-file=")
		case strings.HasPrefix(arg, "--panic-flag-file="):
			panicPath = strings.TrimPrefix(arg, "--panic-flag-file=")
		case strings.HasPrefix(arg, "--assume-master-host="):
			assumeMaster = strings.TrimPrefix(arg, "--assume-master-host=")
		}
	}
	if sockPath == "" || assumeMaster == "" {
		os.Exit(2)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer func() { _ = ln.Close() }()

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			if strings.TrimSpace(line) == "status" {
				_, _ = conn.Write([]byte("Copy: 500/500 100.0%; Lag: 0.01s, State: postponing cut-over; Chunk size: 500\n"))
			} else {
				_, _ = conn.Write([]byte("ok\n"))
			}
			_ = conn.Close()
		}
	}()

	if mode == "fail_before_cutover" {
		time.Sleep(150 * time.Millisecond)
		fmt.Fprintln(os.Stderr, "simulated gh-ost error before cut-over")
		os.Exit(1)
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if panicPath != "" {
			if _, err := os.Stat(panicPath); err == nil {
				os.Exit(1)
			}
		}
		if postponePath != "" {
			if _, err := os.Stat(postponePath); os.IsNotExist(err) {
				os.Exit(0)
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	os.Exit(3)
}

func makeWave3FakeGhostBinary(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	p := filepath.Join(t.TempDir(), "fake-gh-ost")
	body := fmt.Sprintf("#!/bin/sh\nexport CONTROLHUB_W3_FAKE_GHOST=1\nexport CONTROLHUB_W3_FAKE_GHOST_MODE=%s\nexec %q -test.run=^TestWave3FakeGhostSubprocess$ -- \"$@\"\n", mode, exe)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatalf("write fake gh-ost wrapper: %v", err)
	}
	return p
}

func TestV190Wave3_MySQL80_GhostPullRunnerLifecycleFreezeCutoverAndLeaseLoss(t *testing.T) {
	host, portNum, rootDB := startLiveMySQL80ForWave3(t)
	mustExec(t, rootDB, `CREATE DATABASE w3gh`)
	mustExec(t, rootDB, `
		CREATE TABLE w3gh.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`)
	mustExec(t, rootDB, `CREATE USER 'execgh'@'%' IDENTIFIED WITH mysql_native_password BY 'execgh-pass'`)
	mustExec(t, rootDB, `GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON w3gh.* TO 'execgh'@'%'`)
	mustExec(t, rootDB, `GRANT REPLICATION CLIENT ON *.* TO 'execgh'@'%'`)

	env := setupV190Wave3ControlPlane(t, "ch_v190_w3_ghost")
	execDSN := fmt.Sprintf("execgh:execgh-pass@tcp(%s:%d)/w3gh", host, portNum)
	ci, cred := env.createTargetAndCred("w3-ghost-prod", env.prodEnvID, "mysql", host, portNum, "w3gh",
		[]string{model.SQLExecModeMySQLGhost}, execDSN)

	// 1. Register pull-mode runner authorized for mysql_ghost on this production CI.
	runnerRec := doWave2JSON(t, env.router, http.MethodPost, "/admin/db-ddl-runners", env.adminToken, map[string]any{
		"name":               "w3-ghost-runner",
		"scopeEnvironmentId": env.prodEnvID,
		"allowedResourceIds": []uint64{ci.ID},
		"allowedModes":       []string{model.DDLRunnerModeMySQLGhost},
	})
	if runnerRec.Code != http.StatusCreated {
		t.Fatalf("create ghost runner = %d %s", runnerRec.Code, runnerRec.Body.String())
	}
	var issued model.DBDDLRunnerIssueResponse
	_ = json.Unmarshal(runnerRec.Body.Bytes(), &issued)

	// 2. Production compile gates: cutoverRequired=false MUST be rejected; implicit primary without allowOnMaster MUST be rejected!
	chGate := env.createChange(ci.ID, env.prodEnvID, model.ChangeTypeDatabaseDDL, "Wave 3 ghost prod gates")
	code, body, _ := env.compilePlanRaw(chGate.ID, map[string]any{
		"sql":              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
		"execCredentialId": cred.ID,
		"databaseName":     "w3gh",
		"executionMode":    model.SQLExecModeMySQLGhost,
		"cutoverRequired":  false,
		"allowOnMaster":    true,
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 rejecting prod cutoverRequired=false, got %d %s", code, body)
	}
	code, body, _ = env.compilePlanRaw(chGate.ID, map[string]any{
		"sql":              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
		"execCredentialId": cred.ID,
		"databaseName":     "w3gh",
		"executionMode":    model.SQLExecModeMySQLGhost,
		"cutoverRequired":  true,
		"allowOnMaster":    false,
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 rejecting implicit primary without allowOnMaster, got %d %s", code, body)
	}

	// 3. Compile valid mysql_ghost plan -> approve -> admit with Step-Up TOTP -> runner runs live precheck + awaiting_cutover -> freeze blocks cut-over -> TOTP cut-over succeeds!
	code, body, plan := env.compilePlanRaw(chGate.ID, map[string]any{
		"sql":              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
		"execCredentialId": cred.ID,
		"databaseName":     "w3gh",
		"executionMode":    model.SQLExecModeMySQLGhost,
		"cutoverRequired":  true,
		"allowOnMaster":    true,
		"batchSize":        500,
		"maxLagMs":         1500,
		"criticalLoad":     "Threads_running=40",
	})
	if code != http.StatusCreated {
		t.Fatalf("compile valid mysql_ghost plan failed: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chGate.ID, plan, true)

	// Start pull-mode runner with real DefaultGhostPrecheck against live MySQL 8.0 and fake gh-ost subprocess.
	workDir1 := t.TempDir()
	client, err := ddlrunner.NewClient(ddlrunner.ClientConfig{
		BaseURL:               env.server.URL,
		Token:                 issued.Token,
		AllowInsecureLocalDev: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	runner1 := ddlrunner.NewRunner(client, ddlrunner.RunnerConfig{
		GhOstBinary:           makeWave3FakeGhostBinary(t, "normal"),
		WorkDir:               workDir1,
		LeaseRenewInterval:    100 * time.Millisecond,
		SocketPollInterval:    50 * time.Millisecond,
		AllowInsecureLocalDev: true,
	})

	run1ErrCh := make(chan error, 1)
	go func() {
		_, rErr := runner1.RunOnce(context.Background())
		run1ErrCh <- rErr
	}()

	// Wait for awaiting_cutover!
	exAwait := env.waitStatus(chGate.ID, model.SQLExecStatusAwaitingCutover, 30*time.Second)
	if exAwait.RunnerID == nil || *exAwait.RunnerID != issued.Runner.ID {
		t.Fatalf("expected runnerId=%d on awaiting_cutover execution, got %+v", issued.Runner.ID, exAwait.RunnerID)
	}

	// Activate live change_freeze window -> POST /changes/{id}/execution/cut-over MUST return 409 change_freeze_active!
	freezeRec := doWave2JSON(t, env.router, http.MethodPost, "/governance-windows", env.adminToken, map[string]any{
		"name":               "w3-cutover-freeze",
		"windowKind":         "change_freeze",
		"scopeEnvironmentId": env.prodEnvID,
		"blockChanges":       true,
		"startsAt":           time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
		"endsAt":             time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
		"reason":             "Block cut-over during peak traffic",
	})
	if freezeRec.Code != http.StatusCreated {
		t.Fatalf("create change_freeze = %d %s", freezeRec.Code, freezeRec.Body.String())
	}
	var freezeWin model.GovernanceWindow
	_ = json.Unmarshal(freezeRec.Body.Bytes(), &freezeWin)

	cutFreezeRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/cut-over", chGate.ID), env.editorToken, map[string]any{
		"totpCode": nextStepTOTPCode(t, env.editorTOTPSecret, env.clk),
	})
	if cutFreezeRec.Code != http.StatusConflict || !strings.Contains(cutFreezeRec.Body.String(), `"change_freeze_active"`) {
		t.Fatalf("expected 409 change_freeze_active blocking cut-over, got %d %s", cutFreezeRec.Code, cutFreezeRec.Body.String())
	}

	// Cancel freeze -> pause blocks cut-over (P1 #4 stop precedence) -> resume restores awaiting_cutover -> cut-over WITHOUT TOTP returns 403!
	cancelFreezeRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", freezeWin.ID), env.adminToken, map[string]any{})
	if cancelFreezeRec.Code != http.StatusOK {
		t.Fatalf("cancel change_freeze = %d %s", cancelFreezeRec.Code, cancelFreezeRec.Body.String())
	}
	pauseRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chGate.ID), env.editorToken, map[string]any{
		"action": "pause",
	})
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("pause awaiting_cutover execution = %d %s", pauseRec.Code, pauseRec.Body.String())
	}
	cutWhilePaused := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/cut-over", chGate.ID), env.editorToken, map[string]any{
		"totpCode": nextStepTOTPCode(t, env.editorTOTPSecret, env.clk),
	})
	if cutWhilePaused.Code != http.StatusConflict || !strings.Contains(cutWhilePaused.Body.String(), `"sql_exec_invalid_state"`) {
		t.Fatalf("expected 409 sql_exec_invalid_state rejecting cut-over while pause pending/paused, got %d %s", cutWhilePaused.Code, cutWhilePaused.Body.String())
	}
	env.waitStatus(chGate.ID, model.SQLExecStatusPaused, 10*time.Second)
	resumeRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chGate.ID), env.editorToken, map[string]any{
		"action": "resume",
	})
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("resume paused ghost execution = %d %s", resumeRec.Code, resumeRec.Body.String())
	}
	env.waitStatus(chGate.ID, model.SQLExecStatusAwaitingCutover, 10*time.Second)

	cutNoTOTP := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/cut-over", chGate.ID), env.editorToken, map[string]any{})
	if cutNoTOTP.Code != http.StatusForbidden || !strings.Contains(cutNoTOTP.Body.String(), `"sql_exec_step_up_required"`) {
		t.Fatalf("expected 403 sql_exec_step_up_required on prod cut-over without TOTP, got %d %s", cutNoTOTP.Code, cutNoTOTP.Body.String())
	}

	// Authorize cut-over WITH fresh Step-Up TOTP -> runner removes flag file -> succeeds!
	cutOK := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/cut-over", chGate.ID), env.editorToken, map[string]any{
		"totpCode": nextStepTOTPCode(t, env.editorTOTPSecret, env.clk),
	})
	if cutOK.Code != http.StatusOK {
		t.Fatalf("POST cut-over with TOTP = %d %s", cutOK.Code, cutOK.Body.String())
	}
	if err := <-run1ErrCh; err != nil {
		t.Fatalf("runner1.RunOnce returned error: %v", err)
	}
	env.waitStatus(chGate.ID, model.SQLExecStatusSucceeded, 10*time.Second)

	// 4. Lease-loss test: expire lease while awaiting_cutover -> postpone flag MUST remain intact on disk AND execution sweeps to unknown!
	chLease := env.createChange(ci.ID, env.prodEnvID, model.ChangeTypeDatabaseDDL, "Wave 3 ghost lease loss")
	code, body, planLease := env.compilePlanRaw(chLease.ID, map[string]any{
		"sql":              "ALTER TABLE orders ADD COLUMN note2 VARCHAR(64) NULL",
		"execCredentialId": cred.ID,
		"databaseName":     "w3gh",
		"executionMode":    model.SQLExecModeMySQLGhost,
		"cutoverRequired":  true,
		"allowOnMaster":    true,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile lease-loss ghost plan: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chLease.ID, planLease, true)

	workDir2 := t.TempDir()
	runner2 := ddlrunner.NewRunner(client, ddlrunner.RunnerConfig{
		GhOstBinary:           makeWave3FakeGhostBinary(t, "normal"),
		WorkDir:               workDir2,
		LeaseRenewInterval:    100 * time.Millisecond,
		SocketPollInterval:    50 * time.Millisecond,
		AllowInsecureLocalDev: true,
	})
	run2ErrCh := make(chan error, 1)
	go func() {
		_, rErr := runner2.RunOnce(context.Background())
		run2ErrCh <- rErr
	}()

	exLeaseAwait := env.waitStatus(chLease.ID, model.SQLExecStatusAwaitingCutover, 15*time.Second)
	// P1 #5: Transition runner-leased execution to paused, then expire lease!
	// Both resume and cancel MUST be refused (409), the sweeper MUST sweep the
	// expired paused runner execution to unknown WITH _orders_gho/_orders_ghc
	// orphan guidance, AND postpone-cutover.flag MUST remain intact on disk!
	if pRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chLease.ID), env.editorToken, map[string]any{"action": "pause"}); pRec.Code != http.StatusOK {
		t.Fatalf("pause chLease before lease expiry = %d %s", pRec.Code, pRec.Body.String())
	}
	env.waitStatus(chLease.ID, model.SQLExecStatusPaused, 10*time.Second)
	// Force lease expiration in ControlHub DB to simulate network partition / lease loss!
	if _, err := env.db.Exec(`UPDATE change_sql_executions SET lease_expires_at = UTC_TIMESTAMP(6) - INTERVAL 15 SECOND WHERE id = ?`, exLeaseAwait.ID); err != nil {
		t.Fatalf("force expire lease: %v", err)
	}
	if rRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chLease.ID), env.editorToken, map[string]any{"action": "resume"}); rRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 refusing resume on expired runner-leased paused execution, got %d %s", rRec.Code, rRec.Body.String())
	}
	if cRec := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/control", chLease.ID), env.editorToken, map[string]any{"action": "cancel"}); cRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 refusing cancel on expired runner-leased paused execution, got %d %s", cRec.Code, cRec.Body.String())
	}
	if err := <-run2ErrCh; err != nil {
		t.Fatalf("runner2.RunOnce error after lease loss: %v", err)
	}
	// Control-plane sweeper transitions expired runner-held paused execution to unknown with orphan guidance!
	exLeaseUnknown := env.waitStatus(chLease.ID, model.SQLExecStatusUnknown, 15*time.Second)
	if exLeaseUnknown.RecoveryCoords == nil || exLeaseUnknown.RecoveryCoords.OrphanGuidance == nil ||
		exLeaseUnknown.RecoveryCoords.OrphanGuidance.GhostTable != "_orders_gho" ||
		exLeaseUnknown.RecoveryCoords.OrphanGuidance.ChangelogTable != "_orders_ghc" {
		t.Fatalf("expected swept ghost unknown execution to include _orders_gho/_orders_ghc orphan guidance, got %+v", exLeaseUnknown.RecoveryCoords)
	}

	// CRITICAL INVARIANT: verify postpone-cutover.flag STILL EXISTS in workDir2 AND .my.cnf does NOT!
	matches, _ := filepath.Glob(filepath.Join(workDir2, "chdr-*", "postpone-cutover.flag"))
	if len(matches) != 1 {
		t.Fatalf("CRITICAL VIOLATION: expected postpone-cutover.flag preserved on disk after lease loss, found %v", matches)
	}
	cnfMatches, _ := filepath.Glob(filepath.Join(workDir2, "chdr-*", ".my.cnf"))
	if len(cnfMatches) != 0 {
		t.Fatalf("expected .my.cnf deleted after lease loss, found %v", cnfMatches)
	}

	// Reconcile unknown execution to release uk_cse_active_target_db lock.
	recRes := doWave2JSON(t, env.router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/reconcile", chLease.ID), env.adminToken, map[string]any{
		"finalOutcome": "failed",
		"note":         "Verified cut-over flag remained intact and shadow tables cleaned up",
		"totpCode":     nextStepTOTPCode(t, env.adminTOTPSecret, env.clk),
	})
	if recRes.Code != http.StatusOK {
		t.Fatalf("reconcile unknown execution = %d %s", recRes.Code, recRes.Body.String())
	}

	// 5. Subprocess failure before cut-over preserves flag AND persists sanitized orphan _gho/_ghc/_del guidance!
	chFail := env.createChange(ci.ID, env.prodEnvID, model.ChangeTypeDatabaseDDL, "Wave 3 ghost crash orphan guidance")
	code, body, planFail := env.compilePlanRaw(chFail.ID, map[string]any{
		"sql":              "ALTER TABLE orders ADD COLUMN note3 VARCHAR(64) NULL",
		"execCredentialId": cred.ID,
		"databaseName":     "w3gh",
		"executionMode":    model.SQLExecModeMySQLGhost,
		"cutoverRequired":  true,
		"allowOnMaster":    true,
	})
	if code != http.StatusCreated {
		t.Fatalf("compile fail ghost plan: %d %s", code, body)
	}
	env.submitApproveAndAdmit(chFail.ID, planFail, true)

	workDir3 := t.TempDir()
	runner3 := ddlrunner.NewRunner(client, ddlrunner.RunnerConfig{
		GhOstBinary:           makeWave3FakeGhostBinary(t, "fail_before_cutover"),
		WorkDir:               workDir3,
		LeaseRenewInterval:    100 * time.Millisecond,
		SocketPollInterval:    50 * time.Millisecond,
		AllowInsecureLocalDev: true,
	})
	if claimed, err := runner3.RunOnce(context.Background()); err != nil || !claimed {
		t.Fatalf("runner3.RunOnce claimed=%v err=%v", claimed, err)
	}
	exFailed := env.waitStatus(chFail.ID, model.SQLExecStatusFailed, 10*time.Second)
	if exFailed.RecoveryCoords == nil || exFailed.RecoveryCoords.OrphanGuidance == nil ||
		exFailed.RecoveryCoords.OrphanGuidance.GhostTable != "_orders_gho" ||
		exFailed.RecoveryCoords.OrphanGuidance.ChangelogTable != "_orders_ghc" {
		t.Fatalf("expected sanitized orphan _gho/_ghc guidance on failed ghost execution, got %+v", exFailed.RecoveryCoords)
	}
	flagMatches3, _ := filepath.Glob(filepath.Join(workDir3, "chdr-*", "postpone-cutover.flag"))
	if len(flagMatches3) != 1 {
		t.Fatalf("CRITICAL VIOLATION: expected postpone-cutover.flag preserved on error, found %v", flagMatches3)
	}
}

func TestV190Wave3_MySQL57_And_MariaDB114_GhostPrecheckGates(t *testing.T) {
	ctx := context.Background()

	runPrecheckSuite := func(t *testing.T, label, image, platform string, cmdArgs []string, waitLog string, waitOccurrences int, dbName string, checkGalera bool) {
		t.Helper()
		req := testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"3306/tcp"},
			Cmd:          cmdArgs,
			Env:          map[string]string{"MYSQL_ROOT_PASSWORD": "test"},
			WaitingFor: wait.ForLog(waitLog).
				WithOccurrence(waitOccurrences).
				WithStartupTimeout(120 * time.Second),
		}
		if platform != "" {
			req.ImagePlatform = platform
		}
		c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: req,
			Started:          true,
		})
		if err != nil {
			t.Fatalf("start %s (%s): %v", label, image, err)
		}
		t.Cleanup(func() { _ = c.Terminate(context.Background()) })

		host, _ := c.Host(ctx)
		if host == "localhost" {
			host = "127.0.0.1"
		}
		mp, _ := c.MappedPort(ctx, "3306")
		portNum, _ := strconv.Atoi(mp.Port())

		rootDSN := fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", host, portNum)
		rootDB, err := sql.Open("mysql", rootDSN)
		if err != nil {
			t.Fatalf("open %s: %v", label, err)
		}
		defer rootDB.Close()
		var pingErr error
		for i := 0; i < 30; i++ {
			if pingErr = rootDB.PingContext(ctx); pingErr == nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if pingErr != nil {
			t.Fatalf("ping %s: %v", label, pingErr)
		}

		mustExec(t, rootDB, fmt.Sprintf(`CREATE DATABASE %s`, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TABLE %s.clean_tbl (id BIGINT NOT NULL PRIMARY KEY, v VARCHAR(32)) ENGINE=InnoDB`, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TABLE %s.parent_tbl (id BIGINT NOT NULL PRIMARY KEY) ENGINE=InnoDB`, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TABLE %s.child_tbl (id BIGINT NOT NULL PRIMARY KEY, parent_id BIGINT NOT NULL, CONSTRAINT fk_child_parent FOREIGN KEY (parent_id) REFERENCES %s.parent_tbl(id)) ENGINE=InnoDB`, dbName, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TABLE %s.trig_tbl (id BIGINT NOT NULL PRIMARY KEY, v INT) ENGINE=InnoDB`, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TRIGGER %s.tr_trig_tbl BEFORE INSERT ON %s.trig_tbl FOR EACH ROW SET NEW.v = COALESCE(NEW.v, 0)`, dbName, dbName))
		mustExec(t, rootDB, fmt.Sprintf(`CREATE TABLE %s.nopk_tbl (a INT NULL, b VARCHAR(32)) ENGINE=InnoDB`, dbName))

		mustExec(t, rootDB, `CREATE USER 'ghcheck'@'%' IDENTIFIED BY 'ghcheck-pass'`)
		mustExec(t, rootDB, fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE, ALTER, INDEX, TRIGGER ON %s.* TO 'ghcheck'@'%%'`, dbName))
		if checkGalera {
			// MariaDB 10.5+ splits REPLICA MONITOR from REPLICATION CLIENT (BINLOG MONITOR).
			mustExec(t, rootDB, `GRANT REPLICATION CLIENT, REPLICA MONITOR ON *.* TO 'ghcheck'@'%'`)
		} else {
			mustExec(t, rootDB, `GRANT REPLICATION CLIENT ON *.* TO 'ghcheck'@'%'`)
		}

		env := setupV190Wave3ControlPlane(t, "ch_v190_w3_"+label)
		execDSN := fmt.Sprintf("ghcheck:ghcheck-pass@tcp(%s:%d)/%s", host, portNum, dbName)
		ci, cred := env.createTargetAndCred("w3-"+label, env.stagingEnvID, "mysql", host, portNum, dbName,
			[]string{model.SQLExecModeMySQLGhost}, execDSN)

		ch := env.createChange(ci.ID, env.stagingEnvID, model.ChangeTypeDatabaseDDL, label+" ghost precheck suite")
		tryCompile := func(sqlText string) (int, string) {
			code, body, _ := env.compilePlanRaw(ch.ID, map[string]any{
				"sql":              sqlText,
				"execCredentialId": cred.ID,
				"databaseName":     dbName,
				"executionMode":    model.SQLExecModeMySQLGhost,
				"allowOnMaster":    true,
				"cutoverRequired":  true,
			})
			return code, body
		}

		// Clean table compiles cleanly!
		if code, body := tryCompile("ALTER TABLE clean_tbl ADD COLUMN note VARCHAR(32) NULL"); code != http.StatusCreated {
			t.Fatalf("%s clean table expected 201, got %d %s", label, code, body)
		}
		// Inbound FK (parent_tbl referenced by child_tbl) rejected!
		if code, body := tryCompile("ALTER TABLE parent_tbl ADD COLUMN x INT NULL"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s inbound FK expected 422, got %d %s", label, code, body)
		}
		// Outbound FK (child_tbl owns FK to parent_tbl) rejected!
		if code, body := tryCompile("ALTER TABLE child_tbl ADD COLUMN x INT NULL"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s outbound FK expected 422, got %d %s", label, code, body)
		}
		// Trigger rejected!
		if code, body := tryCompile("ALTER TABLE trig_tbl ADD COLUMN x INT NULL"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s trigger table expected 422, got %d %s", label, code, body)
		}
		// Missing PK/UK rejected!
		if code, body := tryCompile("ALTER TABLE nopk_tbl ADD COLUMN x INT NULL"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s no-PK table expected 422, got %d %s", label, code, body)
		}
		// Dropping the only shared PK rejected!
		if code, body := tryCompile("ALTER TABLE clean_tbl DROP PRIMARY KEY"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s DROP PRIMARY KEY expected 422, got %d %s", label, code, body)
		}

		// binlog_row_image != FULL rejected!
		mustExec(t, rootDB, `SET GLOBAL binlog_row_image = 'MINIMAL'`)
		if code, body := tryCompile("ALTER TABLE clean_tbl ADD COLUMN note2 VARCHAR(32) NULL"); code != http.StatusUnprocessableEntity {
			t.Fatalf("%s binlog_row_image=MINIMAL expected 422, got %d %s", label, code, body)
		}
		mustExec(t, rootDB, `SET GLOBAL binlog_row_image = 'FULL'`)

		// P0 #2: read_only = ON target rejected (must be writable primary)!
		mustExec(t, rootDB, `SET GLOBAL read_only = ON`)
		if code, body := tryCompile("ALTER TABLE clean_tbl ADD COLUMN note_ro VARCHAR(32) NULL"); code != http.StatusUnprocessableEntity {
			mustExec(t, rootDB, `SET GLOBAL read_only = OFF`)
			t.Fatalf("%s read_only=ON expected 422, got %d %s", label, code, body)
		}
		mustExec(t, rootDB, `SET GLOBAL read_only = OFF`)

		// Live Galera / PXC wsrep_on=ON gate verification against live inspected metadata.
		if checkGalera {
			meta, err := sqlexec.InspectMySQLGhostSafety(
				ctx,
				execDSN,
				dbName,
				"clean_tbl",
				sqlexec.DSNPolicy{SSRF: netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true}},
				sqlexec.TargetPin{Host: host, Port: portNum},
			)
			if err != nil {
				t.Fatalf("%s InspectMySQLGhostSafety failed: %v", label, err)
			}
			alter, err := sqlexec.ParseMySQLGhostAlter(dbName, "ALTER TABLE clean_tbl ADD COLUMN note3 VARCHAR(32) NULL")
			if err != nil {
				t.Fatalf("ParseMySQLGhostAlter: %v", err)
			}
			meta.WsrepOn = "ON"
			if err := sqlexec.VerifyMySQLGhostLiveSafety(dbName, alter, meta, model.SQLExecPlanBounds{AllowOnMaster: true, CutoverRequired: true}, false); err == nil || !strings.Contains(strings.ToLower(err.Error()), "wsrep") {
				t.Fatalf("%s expected wsrep_on=ON Galera rejection, got %v", label, err)
			}
		}
	}

	t.Run("mysql57", func(t *testing.T) {
		runPrecheckSuite(t, "m57", "mysql:5.7", "linux/amd64", []string{
			"--log-bin=mysql-bin", "--server-id=573", "--gtid-mode=ON",
			"--enforce-gtid-consistency=ON", "--binlog-format=ROW", "--binlog-row-image=FULL",
		}, "port: 3306  MySQL Community Server (GPL)", 1, "w3m57", false)
	})

	t.Run("mariadb114", func(t *testing.T) {
		runPrecheckSuite(t, "maria114", "mariadb:11.4", "", []string{
			"--log-bin=mariadb-bin", "--server-id=1143", "--binlog-format=ROW", "--binlog-row-image=FULL",
		}, "ready for connections", 2, "w3maria", true)
	})
}
