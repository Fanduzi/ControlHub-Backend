//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func setupV190MySQLRegressionFixture(t *testing.T, db *sql.DB, targetSchema, execUser, execPass string, workerEnabled bool) (
	router http.Handler,
	deps api.Dependencies,
	parts serverboot.Parts,
	adminToken, editorToken string,
	stagingEnvID uint64,
	dbCI model.Resource,
	cred model.DBExecCredential,
	adminDB *sql.DB,
) {
	t.Helper()
	adminDB = globalEnv.db

	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (id, status) VALUES (1, 'pending'), (2, 'pending'), (3, 'pending')
	`, targetSchema))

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

	adminEmail := execUser + "-admin@example.com"
	editorEmail := execUser + "-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	builtDeps, rtParts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
			WorkerEnabled: workerEnabled,
		},
	})
	t.Cleanup(func() { rtParts.Close() })
	deps = builtDeps
	router = api.NewRouter(deps)
	parts = rtParts

	adminToken = mustLogin(t, router, adminEmail, "secret123")
	editorToken = mustLogin(t, router, editorEmail, "secret123")

	ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": execUser + "-db", "displayName": "Regression Orders DB",
		"environmentId": stagingEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": dsnHost, "port": dsnPort},
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("create staging CI = %d %s", ciRec.Code, ciRec.Body.String())
	}
	_ = json.Unmarshal(ciRec.Body.Bytes(), &dbCI)

	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": execUser + "-cred", "resourceId": dbCI.ID, "engine": "mysql",
		"allowedDatabases": []string{targetSchema}, "allowedModes": []string{"dml_single_tx"},
		"maxDmlRowsPerChange": 100, "dsn": rwDSN,
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create exec cred = %d %s", credRec.Code, credRec.Body.String())
	}
	_ = json.Unmarshal(credRec.Body.Bytes(), &cred)
	return router, deps, parts, adminToken, editorToken, stagingEnvID, dbCI, cred, adminDB
}

func compileApproveStagingChange(
	t *testing.T,
	router http.Handler,
	editorToken, adminToken string,
	envID, resID, credID uint64,
	targetSchema, title, sqlStr string,
) (model.ChangeRequest, model.ChangeSQLExecutionPlan) {
	t.Helper()
	chRec := doWave2JSON(t, router, http.MethodPost, "/changes", editorToken, map[string]any{
		"title": title, "description": "Managed SQL regression check",
		"changeType": "database_dml", "riskLevel": "low",
		"resourceId": resID, "scopeEnvironmentId": envID,
	})
	if chRec.Code != http.StatusCreated {
		t.Fatalf("create change %q = %d %s", title, chRec.Code, chRec.Body.String())
	}
	var ch model.ChangeRequest
	_ = json.Unmarshal(chRec.Body.Bytes(), &ch)

	pRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", ch.ID), editorToken, map[string]any{
		"sql": sqlStr, "execCredentialId": credID, "databaseName": targetSchema, "maxAffectedRows": 10,
	})
	if pRec.Code != http.StatusCreated {
		t.Fatalf("compile plan %q = %d %s", title, pRec.Code, pRec.Body.String())
	}
	var pl model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(pRec.Body.Bytes(), &pl)

	if rec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch.ID), "", editorToken); rec.Code != http.StatusOK {
		t.Fatalf("submit %q = %d %s", title, rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch.ID), adminToken, map[string]any{
		"expectedPrecheckId": pl.PrecheckID, "expectedPlanSha256": pl.PlanSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve %q = %d %s", title, rec.Code, rec.Body.String())
	}
	return ch, pl
}

// TestV190Wave1_MySQL80_ExpiredLeaseSQLGuard verifies P0 #1 at the SQL layer:
// an expired (unswept) lease MUST be refused by BOTH RenewExecutionLease and
// FinalizeExecutionWithAudit, and then cleanly swept to 'unknown'.
func TestV190Wave1_MySQL80_ExpiredLeaseSQLGuard(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v190_w1_lease_guard")
	router, _, _, adminToken, editorToken, stagingEnvID, dbCI, cred, _ := setupV190MySQLRegressionFixture(
		t, db, "ch_v190_lease_target", "v190_lease_rw", "v190-lease-pass-123", false,
	)

	ch, pl := compileApproveStagingChange(
		t, router, editorToken, adminToken, stagingEnvID, dbCI.ID, cred.ID,
		"ch_v190_lease_target", "Expired lease SQL guard", "UPDATE orders SET status = 'done' WHERE id = 1",
	)
	admitRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch.ID), editorToken, map[string]any{
		"expectedPlanSha256": pl.PlanSHA256,
	})
	if admitRec.Code != http.StatusCreated {
		t.Fatalf("admit = %d %s", admitRec.Code, admitRec.Body.String())
	}

	ctx := context.Background()
	execRepo := mysql.NewSQLExecRepository(db)
	claimed, err := execRepo.ClaimNextQueuedExecution(ctx, "worker-stale", 30*time.Second)
	if err != nil || claimed == nil {
		t.Fatalf("claim queued execution: claimed=%+v err=%v", claimed, err)
	}

	// Force lease_expires_at into the past WITHOUT running sweeper (expired, unswept lease).
	mustExec(t, db, `UPDATE change_sql_executions SET lease_expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND) WHERE id = ?`, claimed.ExecutionID)

	// 1. RenewExecutionLease MUST refuse expired lease.
	renewed, err := execRepo.RenewExecutionLease(ctx, claimed.ExecutionID, claimed.LeaseToken, claimed.AttemptEpoch, 30*time.Second)
	if err != nil {
		t.Fatalf("RenewExecutionLease err: %v", err)
	}
	if renewed {
		t.Fatal("expected RenewExecutionLease to refuse expired unswept lease (ok=false)")
	}

	// 2. FinalizeExecutionWithAudit MUST refuse expired lease with ErrSQLExecInvalidState.
	finErr := execRepo.FinalizeExecutionWithAudit(ctx, service.SQLExecFinalizeInput{
		ExecutionID:     claimed.ExecutionID,
		ChangeRequestID: claimed.ChangeRequestID,
		LeaseToken:      claimed.LeaseToken,
		AttemptEpoch:    claimed.AttemptEpoch,
		Outcome:         model.SQLExecStatusSucceeded,
		RowsMatched:     1,
		RowsAffected:    1,
		BatchCount:      1,
		Now:             time.Now().UTC(),
	})
	if !errors.Is(finErr, service.ErrSQLExecInvalidState) {
		t.Fatalf("expected ErrSQLExecInvalidState finalizing expired lease, got %v", finErr)
	}

	var curExecStatus, curChangeStatus string
	if err := db.QueryRow(`SELECT status FROM change_sql_executions WHERE id = ?`, claimed.ExecutionID).Scan(&curExecStatus); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, ch.ID).Scan(&curChangeStatus); err != nil {
		t.Fatal(err)
	}
	if curExecStatus != model.SQLExecStatusRunning || curChangeStatus != model.ChangeStatusExecuting {
		t.Fatalf("expired finalize mutated rows: exec=%q change=%q", curExecStatus, curChangeStatus)
	}

	// 3. Sweeper cleanly moves expired running execution to 'unknown' (keeping parent 'executing').
	swept, err := execRepo.SweepExpiredRunningExecutions(ctx)
	if err != nil || swept != 1 {
		t.Fatalf("expected swept=1, got %d err=%v", swept, err)
	}
	if err := db.QueryRow(`SELECT status FROM change_sql_executions WHERE id = ?`, claimed.ExecutionID).Scan(&curExecStatus); err != nil {
		t.Fatal(err)
	}
	if curExecStatus != model.SQLExecStatusUnknown {
		t.Fatalf("expected swept status=unknown, got %q", curExecStatus)
	}
}

// TestV190Wave1_MySQL80_NonUTCSessionTimezone verifies P1 #7: approval expiry,
// admission freshness, and worker lease/execution timestamps work identically
// under non-UTC MySQL session time zones (+08:00 and -05:00).
func TestV190Wave1_MySQL80_NonUTCSessionTimezone(t *testing.T) {
	cases := []struct {
		name     string
		dbName   string
		schema   string
		user     string
		tzParam  string
		wantSess string
	}{
		{"session_+0800", "ch_v190_tz_p08", "ch_v190_tz_p08_tgt", "v190_tz_p08", "%27%2B08%3A00%27", "+08:00"},
		{"session_-0500", "ch_v190_tz_m05", "ch_v190_tz_m05_tgt", "v190_tz_m05", "%27-05%3A00%27", "-05:00"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Prepare migrated isolated DB first, then open a dedicated pool with non-UTC session time_zone!
			_ = setupIsolatedV160DB(t, tc.dbName)
			tzDB, err := sql.Open("mysql", dsnForDatabase(tc.dbName)+"&time_zone="+tc.tzParam)
			if err != nil {
				t.Fatalf("open tz db: %v", err)
			}
			t.Cleanup(func() { _ = tzDB.Close() })

			var sessTZ string
			if err := tzDB.QueryRow(`SELECT @@session.time_zone`).Scan(&sessTZ); err != nil || sessTZ != tc.wantSess {
				t.Fatalf("session time_zone = %q (err=%v), want %q", sessTZ, err, tc.wantSess)
			}

			router, _, parts, adminToken, editorToken, stagingEnvID, dbCI, cred, adminDB := setupV190MySQLRegressionFixture(
				t, tzDB, tc.schema, tc.user, "v190-tz-pass-123", false,
			)
			ch, pl := compileApproveStagingChange(
				t, router, editorToken, adminToken, stagingEnvID, dbCI.ID, cred.ID,
				tc.schema, "Non-UTC timezone check "+tc.name, "UPDATE orders SET status = 'tz_ok' WHERE id = 1",
			)
			admitRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch.ID), editorToken, map[string]any{
				"expectedPlanSha256": pl.PlanSHA256,
			})
			if admitRec.Code != http.StatusCreated {
				t.Fatalf("admit under %s failed = %d %s", tc.name, admitRec.Code, admitRec.Body.String())
			}

			worker := service.NewSQLExecWorker(mysql.NewSQLExecRepository(tzDB), parts.VaultKeyring, config.SQLExecConfig{
				IsProduction:  false,
				AllowPrivate:  true,
				AllowLoopback: true,
			}, nil, service.SQLExecWorkerOptions{WorkerID: "w-tz-" + tc.name})
			claimed, err := worker.RunOnce(context.Background())
			if err != nil || !claimed {
				t.Fatalf("worker RunOnce under %s: claimed=%v err=%v", tc.name, claimed, err)
			}

			exRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", ch.ID), adminToken)
			var ex model.ChangeSQLExecution
			_ = json.Unmarshal(exRec.Body.Bytes(), &ex)
			if ex.Status != model.SQLExecStatusSucceeded || ex.RowsAffected != 1 {
				t.Fatalf("expected succeeded execution under %s, got %+v", tc.name, ex)
			}
			var gotStatus string
			if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 1`, tc.schema)).Scan(&gotStatus); err != nil || gotStatus != "tz_ok" {
				t.Fatalf("expected row 1='tz_ok' under %s, got %q err=%v", tc.name, gotStatus, err)
			}
		})
	}
}

// TestV190Wave1_MySQL80_NewFreezeBetweenAdmitAndDispatch verifies P1 #8:
// an admin freeze override saved for window W1 at admission does NOT authorize
// a newly active freeze window W2 that appears before worker dispatch.
func TestV190Wave1_MySQL80_NewFreezeBetweenAdmitAndDispatch(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v190_w1_freeze_dispatch")
	router, deps, parts, adminToken, editorToken, stagingEnvID, dbCI, cred, adminDB := setupV190MySQLRegressionFixture(
		t, db, "ch_v190_freeze_tgt", "v190_frz_rw", "v190-frz-pass-123", false,
	)

	// Enroll admin TOTP because emergency freeze override requires admin + Step-Up TOTP!
	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	adminSecret := enrollAdminTOTP(t, router, adminToken, clk)
	adminToken = mustLoginWithTOTP(t, router, "v190_frz_rw-admin@example.com", "secret123", nextStepTOTPCode(t, adminSecret, clk))

	ch, pl := compileApproveStagingChange(
		t, router, editorToken, adminToken, stagingEnvID, dbCI.ID, cred.ID,
		"ch_v190_freeze_tgt", "Freeze override scope check", "UPDATE orders SET status = 'bypassed' WHERE id = 1",
	)

	now := time.Now().UTC()
	// Create active freeze window W1 (emergency-overridable) covering staging environment.
	w1Rec := doWave2JSON(t, router, http.MethodPost, "/governance-windows", adminToken, map[string]any{
		"windowKind":             "change_freeze",
		"name":                   "Initial Staging Freeze W1",
		"reason":                 "Release cutover window 1",
		"allowEmergencyOverride": true,
		"scopeEnvironmentId":     stagingEnvID,
		"startsAt":               now.Add(-5 * time.Minute).Format(time.RFC3339),
		"endsAt":                 now.Add(1 * time.Hour).Format(time.RFC3339),
	})
	if w1Rec.Code != http.StatusCreated {
		t.Fatalf("create freeze W1 = %d %s", w1Rec.Code, w1Rec.Body.String())
	}

	// Admin admits execution overriding W1 with valid Step-Up TOTP (worker is paused so execution stays queued).
	admitRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", ch.ID), adminToken, map[string]any{
		"expectedPlanSha256":   pl.PlanSHA256,
		"freezeOverride":       true,
		"freezeOverrideReason": "Emergency incident mitigation authorized for W1",
		"totpCode":             nextStepTOTPCode(t, adminSecret, clk),
	})
	if admitRec.Code != http.StatusCreated {
		t.Fatalf("admit with W1 override = %d %s", admitRec.Code, admitRec.Body.String())
	}

	// Now a NEW active freeze window W2 appears between admission and dispatch!
	w2Rec := doWave2JSON(t, router, http.MethodPost, "/governance-windows", adminToken, map[string]any{
		"windowKind":             "change_freeze",
		"name":                   "Newly Active Emergency Freeze W2",
		"reason":                 "Unrelated incident freeze started after admission",
		"allowEmergencyOverride": true,
		"scopeEnvironmentId":     stagingEnvID,
		"startsAt":               now.Add(-1 * time.Minute).Format(time.RFC3339),
		"endsAt":                 now.Add(1 * time.Hour).Format(time.RFC3339),
	})
	if w2Rec.Code != http.StatusCreated {
		t.Fatalf("create freeze W2 = %d %s", w2Rec.Code, w2Rec.Body.String())
	}

	// Worker dispatches -> MUST detect uncovered W2 and fail cleanly with change_freeze_active & ZERO writes!
	worker := service.NewSQLExecWorker(mysql.NewSQLExecRepository(db), parts.VaultKeyring, config.SQLExecConfig{
		IsProduction:  false,
		AllowPrivate:  true,
		AllowLoopback: true,
	}, nil, service.SQLExecWorkerOptions{WorkerID: "w-freeze-test"})
	claimed, err := worker.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("worker RunOnce: claimed=%v err=%v", claimed, err)
	}

	exRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", ch.ID), adminToken)
	var ex model.ChangeSQLExecution
	_ = json.Unmarshal(exRec.Body.Bytes(), &ex)
	if ex.Status != model.SQLExecStatusFailed || ex.ErrorCode == nil || *ex.ErrorCode != model.SQLExecErrFreezeActive || ex.RowsAffected != 0 {
		t.Fatalf("expected failed with change_freeze_active zero writes, got %+v", ex)
	}
	var gotStatus string
	if err := adminDB.QueryRow(`SELECT status FROM ch_v190_freeze_tgt.orders WHERE id = 1`).Scan(&gotStatus); err != nil || gotStatus != "pending" {
		t.Fatalf("expected row 1 untouched ('pending') when W2 blocked dispatch, got %q err=%v", gotStatus, err)
	}
}
