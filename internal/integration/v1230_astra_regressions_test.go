//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/mcpserver"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
)

type skewedTestClock struct{ now time.Time }

func (c skewedTestClock) Now() time.Time { return c.now }

// TestV1230_ScheduledExec_AstraRegressions covers P1-01 (DB UTC clock skew,
// expired lease token, maintenance window cancelled before admission), P1-02
// (concurrent two-worker barrier on sibling cluster members, >64 cluster peers,
// indeterminate diagnostic read error), and P1-03 (global nil parent + staging
// target single-use Step-Up TOTP enforcement and replay rejection).
func TestV1230_ScheduledExec_AstraRegressions(t *testing.T) {
	db, router, parts := setupV1230TestServer(t, "ch_v1230_sched_astra_it")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	clusterRes := mustExecResult(t, db, `
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_cluster', 'mysql_cluster', 'v1230-astra-cluster', 'Astra Cluster', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stgEnvID, ownerID, now, now)
	clusterID64, _ := clusterRes.LastInsertId()
	clusterID := uint64(clusterID64)

	dbA := seedV1202DBResource(t, db, "v1230-astra-db-a", "Astra DB A", "mysql", stgEnvID, ownerID, "10.23.9.10", 3306)
	dbB := seedV1202DBResource(t, db, "v1230-astra-db-b", "Astra DB B", "mysql", stgEnvID, ownerID, "10.23.9.11", 3306)
	mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'member_of', ?), (?, ?, 'member_of', ?)`,
		dbA, clusterID, now, dbB, clusterID, now)

	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-sa-admin@example.com", "SA Admin", "admin", "global")
	edID := seedV160W2UserWithAccessMode(t, db, "v1230-sa-ed@example.com", "SA Editor", "editor", "global")
	adminTok := mustLogin(t, router, "v1230-sa-admin@example.com", "secret123")
	edTok := mustLogin(t, router, "v1230-sa-ed@example.com", "secret123")

	seedExecCred := func(name string, resID uint64, host string) uint64 {
		r := mustExecResult(t, db, `
			INSERT INTO db_execution_credentials (
				name, resource_id, engine, bound_host, bound_port, allowed_databases_json, allowed_modes_json,
				secret_ref, dsn_ciphertext, key_id, policy_version, version,
				created_by_user_id, rotated_at, created_at, updated_at
			) VALUES (?, ?, 'mysql', ?, 3306, JSON_ARRAY('appdb'), JSON_ARRAY('mysql_instant'),
			          ?, 'cv1.k1.stub', 'k1', 1, 1, ?, ?, ?, ?)
		`, name, resID, host, strings.Repeat("a", 31)+fmt.Sprintf("%d", resID%10), adminID, now, now, now)
		id64, _ := r.LastInsertId()
		return uint64(id64)
	}
	credA := seedExecCred("v1230-sa-cred-a", dbA, "10.23.9.10")
	credB := seedExecCred("v1230-sa-cred-b", dbB, "10.23.9.11")

	seedApprovedChange := func(title string, resID, credID uint64, planSHA string, scopeEnv *uint64) uint64 {
		payload := map[string]any{
			"title":         title,
			"description":   "scheduled ddl test",
			"changeType":    "database_ddl",
			"executionKind": "managed_sql",
			"riskLevel":     "low",
			"sqlPrecheck": map[string]any{
				"engine": "mysql",
				"sql":    "ALTER TABLE orders ADD COLUMN tag VARCHAR(16) NULL",
			},
		}
		if scopeEnv != nil {
			payload["resourceId"] = resID
			payload["scopeEnvironmentId"] = *scopeEnv
			payload["scopeOwnerId"] = ownerID
		}
		raw, _ := json.Marshal(payload)
		cRec := doBearerWithBody(t, router, http.MethodPost, "/changes", edTok, string(raw))
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create change %s = %d %s", title, cRec.Code, cRec.Body.String())
		}
		var chg model.ChangeRequest
		_ = json.Unmarshal(cRec.Body.Bytes(), &chg)
		preID := chg.LatestSQLPrecheck.ID
		planRes := mustExecResult(t, db, `
			INSERT INTO change_sql_execution_plans (
				change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
				physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
				database_name, schema_name, exec_credential_id, exec_credential_policy_version, execution_mode,
				rendered_steps_json, bounds_json, created_by_user_id, created_at
			) VALUES (?, ?, ?, ?, ?,
			          'mysql', 'mysql_80', '8.0.40', ?, 'staging',
			          'appdb', '', ?, 1, 'mysql_instant',
			          JSON_ARRAY(JSON_OBJECT('ordinal', 1, 'kind', 'ddl', 'ddlSubKind', 'mysql_instant', 'sql', 'ALTER TABLE orders ADD COLUMN tag VARCHAR(16) NULL')),
			          JSON_OBJECT('maxLagMs', 5000), ?, ?)
		`, chg.ID, preID, chg.SpecSHA256, chg.LatestSQLPrecheck.SQLSHA256, planSHA, resID, credID, edID, now)
		planID64, _ := planRes.LastInsertId()
		mustExec(t, db, `
			UPDATE change_requests
			SET status = 'approved', approved_by_user_id = ?, approved_at = UTC_TIMESTAMP(6),
			    approval_expires_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 48 HOUR),
			    approved_sql_precheck_id = ?, approved_sql_execution_plan_id = ?, version = version + 1
			WHERE id = ?
		`, adminID, preID, planID64, chg.ID)
		return chg.ID
	}

	execRepo := mysql.NewSQLExecRepository(db)

	// --- P1-01A: Fast replica wall clock ahead of MySQL UTC_TIMESTAMP(6) MUST NOT claim or dispatch early ---
	planSkew := strings.Repeat("3", 64)
	chgSkew := seedApprovedChange("Clock Skew Future Schedule", dbA, credA, planSkew, &stgEnvID)
	futureAt := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Second)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgSkew), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"expectedPlanSha256":%q
	}`, futureAt.Format(time.RFC3339), planSkew)); rec.Code != http.StatusOK {
		t.Fatalf("arm skew change = %d %s", rec.Code, rec.Body.String())
	}
	fastWorker := service.NewScheduledChangeExecWorker(execRepo, skewedTestClock{now: time.Now().UTC().Add(20 * time.Minute)}, service.ScheduledChangeExecWorkerOptions{})
	if processed, err := fastWorker.ProcessOnce(t.Context()); err != nil || processed != 0 {
		t.Fatalf("fast-clock worker ProcessOnce = (%d, %v), want (0, nil)", processed, err)
	}
	var execCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_sql_executions WHERE change_request_id = ?`, chgSkew).Scan(&execCnt)
	if execCnt != 0 {
		t.Fatalf("fast-clock worker must not insert executions early, got %d", execCnt)
	}

	// --- P1-01B: Expired lease token MUST be rejected at final admission with 0 queued rows ---
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND), scheduled_lease_token = 'expiredtoken00000000000000000001', scheduled_lease_expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 SECOND) WHERE id = ?`, chgSkew)
	if _, err := execRepo.AdmitScheduledExecutionWithAudit(t.Context(), service.ScheduledChangeCandidate{
		ChangeID:                 chgSkew,
		LeaseToken:               "expiredtoken00000000000000000001",
		ScheduledByUserID:        &edID,
		ScheduledExpectedPlanSHA: planSkew,
	}, time.Now().UTC()); !errors.Is(err, service.ErrSQLExecInvalidState) {
		t.Fatalf("AdmitScheduledExecutionWithAudit with expired lease err = %v, want ErrSQLExecInvalidState", err)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_sql_executions WHERE change_request_id = ?`, chgSkew).Scan(&execCnt)
	if execCnt != 0 {
		t.Fatalf("expired lease must insert 0 queued rows, got %d", execCnt)
	}
	// Cancel chgSkew so it does not interfere with later subtests.
	mustExec(t, db, `UPDATE change_requests SET schedule_status = 'cancelled', scheduled_lease_token = NULL, scheduled_lease_expires_at = NULL WHERE id = ?`, chgSkew)

	// --- P1-01C: Maintenance window cancelled between evaluation and admission cancels with outbox alert & 0 queued rows ---
	mwRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminTok, fmt.Sprintf(`{
		"windowKind":"maintenance_window","name":"P1-01 Race Maint Window",
		"startsAt":%q,"endsAt":%q,"scopeEnvironmentId":%d
	}`, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(4*time.Hour).Format(time.RFC3339), stgEnvID))
	if mwRec.Code != http.StatusCreated {
		t.Fatalf("create maint window = %d %s", mwRec.Code, mwRec.Body.String())
	}
	var mw model.GovernanceWindow
	_ = json.Unmarshal(mwRec.Body.Bytes(), &mw)

	planWin := strings.Repeat("4", 64)
	chgWin := seedApprovedChange("Cancelled Window Between Eval And Admit", dbA, credA, planWin, &stgEnvID)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgWin), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"scheduledWindowId":%d,"expectedPlanSha256":%q
	}`, now.Add(20*time.Minute).Format(time.RFC3339), mw.ID, planWin)); rec.Code != http.StatusOK {
		t.Fatalf("arm chgWin = %d %s", rec.Code, rec.Body.String())
	}
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND) WHERE id = ?`, chgWin)
	candWin, err := execRepo.ClaimNextDueScheduledChange(t.Context(), "winracetoken00000000000000000001", 90*time.Second, time.Now().UTC())
	if err != nil || candWin == nil || candWin.ChangeID != chgWin {
		t.Fatalf("claim chgWin = (%+v, %v)", candWin, err)
	}
	safetyWin, err := execRepo.EvaluateScheduledPreDispatchSafety(t.Context(), *candWin, time.Now().UTC())
	if err != nil || safetyWin.InvalidReason != "" {
		t.Fatalf("eval chgWin before window cancel = (%+v, %v), want clean", safetyWin, err)
	}
	// Window is cancelled AFTER evaluation and BEFORE admission!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", mw.ID), adminTok, `{"reason":"window revoked"}`); rec.Code != http.StatusOK {
		t.Fatalf("cancel maint window = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := execRepo.AdmitScheduledExecutionWithAudit(t.Context(), *candWin, time.Now().UTC()); !errors.Is(err, service.ErrScheduledWindowInvalid) {
		t.Fatalf("AdmitScheduledExecutionWithAudit after window cancel err = %v, want ErrScheduledWindowInvalid", err)
	}
	// Mark cancelled cleanly via worker transition and assert outbox alert + 0 queued executions.
	if err := execRepo.MarkScheduledChangeHeldOrCancelledWithAudit(t.Context(), *candWin, model.ChangeScheduleStatusCancelled, "Bound maintenance window cancelled", time.Now().UTC()); err != nil {
		t.Fatalf("MarkScheduledChangeHeldOrCancelledWithAudit: %v", err)
	}
	var winSchedStatus string
	var winOutboxCnt int
	_ = db.QueryRow(`SELECT schedule_status FROM change_requests WHERE id = ?`, chgWin).Scan(&winSchedStatus)
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_sql_executions WHERE change_request_id = ?`, chgWin).Scan(&execCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'change.schedule_held' AND aggregate_id = ?`, chgWin).Scan(&winOutboxCnt)
	if winSchedStatus != model.ChangeScheduleStatusCancelled || execCnt != 0 || winOutboxCnt != 1 {
		t.Fatalf("window cancel race result: status=%q execCnt=%d outbox=%d, want cancelled/0/1", winSchedStatus, execCnt, winOutboxCnt)
	}

	// --- P1-02A: Concurrent two-worker barrier on sibling cluster members -> exactly 1 admitted, 1 held_busy ---
	planA := strings.Repeat("5", 64)
	planB := strings.Repeat("6", 64)
	chgA := seedApprovedChange("Cluster Sibling Change A", dbA, credA, planA, &stgEnvID)
	chgB := seedApprovedChange("Cluster Sibling Change B", dbB, credB, planB, &stgEnvID)
	for _, item := range []struct {
		id  uint64
		sha string
	}{{chgA, planA}, {chgB, planB}} {
		if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", item.id), edTok, fmt.Sprintf(`{
			"scheduledExecuteAt":%q,"expectedPlanSha256":%q
		}`, now.Add(20*time.Minute).Format(time.RFC3339), item.sha)); rec.Code != http.StatusOK {
			t.Fatalf("arm sibling change %d = %d %s", item.id, rec.Code, rec.Body.String())
		}
	}
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND) WHERE id IN (?, ?)`, chgA, chgB)

	cand1, err := execRepo.ClaimNextDueScheduledChange(t.Context(), "sibtoken000000000000000000000001", 90*time.Second, time.Now().UTC())
	if err != nil || cand1 == nil {
		t.Fatalf("claim sibling 1 = (%+v, %v)", cand1, err)
	}
	cand2, err := execRepo.ClaimNextDueScheduledChange(t.Context(), "sibtoken000000000000000000000002", 90*time.Second, time.Now().UTC())
	if err != nil || cand2 == nil || cand2.ChangeID == cand1.ChangeID {
		t.Fatalf("claim sibling 2 = (%+v, %v)", cand2, err)
	}
	// Both workers pass pre-dispatch safety BEFORE either admits!
	if s1, err := execRepo.EvaluateScheduledPreDispatchSafety(t.Context(), *cand1, time.Now().UTC()); err != nil || s1.BusyBlocked {
		t.Fatalf("pre-dispatch sibling 1 = (%+v, %v)", s1, err)
	}
	if s2, err := execRepo.EvaluateScheduledPreDispatchSafety(t.Context(), *cand2, time.Now().UTC()); err != nil || s2.BusyBlocked {
		t.Fatalf("pre-dispatch sibling 2 = (%+v, %v)", s2, err)
	}
	// Synchronize both workers at a barrier right before AdmitScheduledExecutionWithAudit!
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	cands := []*service.ScheduledChangeCandidate{cand1, cand2}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			_, aErr := execRepo.AdmitScheduledExecutionWithAudit(t.Context(), *cands[idx], time.Now().UTC())
			if errors.Is(aErr, service.ErrSQLExecTargetBusy) {
				if hErr := execRepo.MarkScheduledChangeHeldOrCancelledWithAudit(t.Context(), *cands[idx], model.ChangeScheduleStatusHeldBusy, "Sibling cluster execution active", time.Now().UTC()); hErr != nil {
					errs[idx] = hErr
					return
				}
			}
			errs[idx] = aErr
		}(i)
	}
	close(startGate)
	wg.Wait()

	admittedCount, busyCount := 0, 0
	for i, e := range errs {
		switch {
		case e == nil:
			admittedCount++
		case errors.Is(e, service.ErrSQLExecTargetBusy):
			busyCount++
		default:
			t.Fatalf("sibling worker %d unexpected error: %v", i, e)
		}
	}
	if admittedCount != 1 || busyCount != 1 {
		t.Fatalf("sibling cluster barrier: admitted=%d busy=%d, want exactly 1 admitted and 1 held_busy", admittedCount, busyCount)
	}
	var totalQueued, totalHeldBusy, heldOutbox int
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_sql_executions WHERE change_request_id IN (?, ?) AND status = 'queued'`, chgA, chgB).Scan(&totalQueued)
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_requests WHERE id IN (?, ?) AND schedule_status = 'held_busy'`, chgA, chgB).Scan(&totalHeldBusy)
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'change.schedule_held' AND aggregate_id IN (?, ?)`, chgA, chgB).Scan(&heldOutbox)
	if totalQueued != 1 || totalHeldBusy != 1 || heldOutbox != 1 {
		t.Fatalf("sibling cluster DB state: queued=%d held_busy=%d outbox=%d, want 1/1/1", totalQueued, totalHeldBusy, heldOutbox)
	}
	// Clear chgA/chgB executions & schedules before next subtest.
	mustExec(t, db, `UPDATE change_sql_executions SET status = 'succeeded' WHERE change_request_id IN (?, ?)`, chgA, chgB)
	mustExec(t, db, `UPDATE change_requests SET schedule_status = 'cancelled' WHERE id IN (?, ?)`, chgA, chgB)

	// --- P1-02B: Cluster peer beyond the old 64-peer cap is still detected and blocks dispatch ---
	bigClusterRes := mustExecResult(t, db, `
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_cluster', 'mysql_cluster', 'v1230-big-cluster', 'Big Cluster', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stgEnvID, ownerID, now, now)
	bigClusterID64, _ := bigClusterRes.LastInsertId()
	bigClusterID := uint64(bigClusterID64)

	var firstPeerID, peer70ID uint64
	for i := 1; i <= 70; i++ {
		rid := seedV1202DBResource(t, db, fmt.Sprintf("v1230-peer-%03d", i), fmt.Sprintf("Peer %d", i), "mysql", stgEnvID, ownerID, fmt.Sprintf("10.23.10.%d", i), 3306)
		mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'member_of', ?)`, rid, bigClusterID, now)
		if i == 1 {
			firstPeerID = rid
		}
		if i == 70 {
			peer70ID = rid
		}
	}
	credP1 := seedExecCred("v1230-p1-cred", firstPeerID, "10.23.10.1")
	credP70 := seedExecCred("v1230-p70-cred", peer70ID, "10.23.10.70")
	planP70 := strings.Repeat("7", 64)
	chgP70 := seedApprovedChange("Active Execution On Peer 70", peer70ID, credP70, planP70, &stgEnvID)
	// Insert an active running execution on peer #70.
	var p70PlanID, p70PreID uint64
	_ = db.QueryRow(`SELECT approved_sql_execution_plan_id, approved_sql_precheck_id FROM change_requests WHERE id = ?`, chgP70).Scan(&p70PlanID, &p70PreID)
	mustExec(t, db, `
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, step_up_proof_ref,
			version, created_at, updated_at
		) VALUES ('SQLEXEC-070070', ?, ?, ?, ?, 'mysql:appdb', 'running', ?, 1, 'mysql', 'mysql_instant', ?, 'nonprod:p70', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, chgP70, p70PlanID, p70PreID, peer70ID, credP70, edID)

	planP1 := strings.Repeat("8", 64)
	chgP1 := seedApprovedChange("Scheduled Change On Peer 1 Blocked By Peer 70", firstPeerID, credP1, planP1, &stgEnvID)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgP1), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"expectedPlanSha256":%q
	}`, now.Add(20*time.Minute).Format(time.RFC3339), planP1)); rec.Code != http.StatusOK {
		t.Fatalf("arm chgP1 = %d %s", rec.Code, rec.Body.String())
	}
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND) WHERE id = ?`, chgP1)
	if processed, err := parts.ScheduledChangeExecWorker.ProcessOnce(t.Context()); err != nil || processed != 1 {
		t.Fatalf("ProcessOnce (>64 peers) = (%d, %v), want (1, nil)", processed, err)
	}
	var p1SchedStatus string
	_ = db.QueryRow(`SELECT schedule_status FROM change_requests WHERE id = ?`, chgP1).Scan(&p1SchedStatus)
	if p1SchedStatus != model.ChangeScheduleStatusHeldBusy {
		t.Fatalf("peer #1 schedule_status with active execution on peer #70 = %q, want held_busy", p1SchedStatus)
	}
	mustExec(t, db, `UPDATE change_sql_executions SET status = 'succeeded' WHERE change_request_id = ?`, chgP70)

	// --- P1-02C: Indeterminate diagnostic read error returns error and does NOT dispatch ---
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := execRepo.EvaluateScheduledPreDispatchSafety(cancelledCtx, service.ScheduledChangeCandidate{
		ChangeID:                 chgP1,
		ScheduledExpectedPlanSHA: planP1,
	}, time.Now().UTC()); err == nil {
		t.Fatal("expected EvaluateScheduledPreDispatchSafety to return error on cancelled/failed DB read")
	}

	// --- P1-03: Global (nil parent scope) change targeting staging DB requires single-use Step-Up TOTP ---
	// Enroll TOTP MFA for edID through the real API.
	enrollRec := doBearerWithBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", edTok, `{}`)
	if enrollRec.Code != http.StatusOK {
		t.Fatalf("enroll TOTP = %d %s", enrollRec.Code, enrollRec.Body.String())
	}
	var enr model.UserMFATOTPEnrollResponse
	_ = json.Unmarshal(enrollRec.Body.Bytes(), &enr)
	initCode, err := totp.GenerateCode(enr.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate initial TOTP code: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/me/mfa/totp/verify", edTok, fmt.Sprintf(`{"code":%q}`, initCode)); rec.Code != http.StatusOK {
		t.Fatalf("verify TOTP enroll = %d %s", rec.Code, rec.Body.String())
	}

	planGlobal := strings.Repeat("9", 64)
	chgGlobal := seedApprovedChange("Global Parent Staging Target Change", dbA, credA, planGlobal, nil)
	schedBodyNoCode := fmt.Sprintf(`{"scheduledExecuteAt":%q,"expectedPlanSha256":%q}`, now.Add(30*time.Minute).Format(time.RFC3339), planGlobal)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgGlobal), edTok, schedBodyNoCode); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sql_exec_step_up_required") {
		t.Fatalf("global parent + staging without TOTP = %d %s, want 403 sql_exec_step_up_required", rec.Code, rec.Body.String())
	}
	// Generate a fresh TOTP code in the next step window if needed (shift last_used_step back so current code is fresh).
	mustExec(t, db, `UPDATE user_mfa_totp SET last_used_step = last_used_step - 2 WHERE user_id = ?`, edID)
	freshCode, err := totp.GenerateCode(enr.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate fresh TOTP code: %v", err)
	}
	schedBodyWithCode := fmt.Sprintf(`{"scheduledExecuteAt":%q,"expectedPlanSha256":%q,"totpCode":%q}`, now.Add(30*time.Minute).Format(time.RFC3339), planGlobal, freshCode)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgGlobal), edTok, schedBodyWithCode); rec.Code != http.StatusOK {
		t.Fatalf("global parent + staging with valid TOTP = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var storedProof string
	_ = db.QueryRow(`SELECT COALESCE(scheduled_step_up_proof_ref, '') FROM change_requests WHERE id = ?`, chgGlobal).Scan(&storedProof)
	if storedProof == "" || strings.HasPrefix(storedProof, "nonprod:") {
		t.Fatalf("global parent stored proof ref = %q, must be verified TOTP proof (never nonprod:)", storedProof)
	}
	// Replaying the exact same single-use TOTP code is rejected with 401 invalid_mfa_code!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chgGlobal), edTok, schedBodyWithCode); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid_mfa_code") {
		t.Fatalf("global parent + staging TOTP replay = %d %s, want 401 invalid_mfa_code", rec.Code, rec.Body.String())
	}
	// Defense in depth: repository dispatch rejects any forged nonprod: proof on global change.
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND), scheduled_step_up_proof_ref = 'nonprod:forged', scheduled_lease_token = 'forgedtoken000000000000000000001', scheduled_lease_expires_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 60 SECOND) WHERE id = ?`, chgGlobal)
	if _, err := execRepo.AdmitScheduledExecutionWithAudit(t.Context(), service.ScheduledChangeCandidate{
		ChangeID:                 chgGlobal,
		LeaseToken:               "forgedtoken000000000000000000001",
		ScheduledByUserID:        &edID,
		ScheduledStepUpProofRef:  "nonprod:forged",
		ScheduledExpectedPlanSHA: planGlobal,
	}, time.Now().UTC()); !errors.Is(err, service.ErrSQLExecStepUpRequired) {
		t.Fatalf("forged nonprod: proof on global change err = %v, want ErrSQLExecStepUpRequired", err)
	}
}

// TestV1230_Workflows_AstraRegressions covers P1-04 (bound resource moving
// staging->production between draft & compile/submit blocks auto-approval),
// P1-05 (bulk rollout multi-stage child workflows + rolloutRunId hydration),
// P1-06 (SQL precheck/plan author SoD on Console reject & IM reject),
// P1-07 (stale expectedWorkflowRound rejected after withdraw+resubmit), and
// P2-05 (withdraw + disable policy + resubmit falls back to legacy admin).
func TestV1230_Workflows_AstraRegressions(t *testing.T) {
	db, router, _ := setupV1230TestServer(t, "ch_v1230_wf_astra_it")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	stgDB := seedV1202DBResource(t, db, "v1230-wfa-stg-db", "WFA Staging DB", "mysql", stgEnvID, ownerID, "10.23.11.10", 3306)
	movableDB := seedV1202DBResource(t, db, "v1230-wfa-move-db", "WFA Movable DB", "mysql", stgEnvID, ownerID, "10.23.11.11", 3306)

	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-wfa-admin@example.com", "WFA Admin", "admin", "global")
	reqID := seedV160W2UserWithAccessMode(t, db, "v1230-wfa-req@example.com", "WFA Requester", "editor", "global")
	leadID := seedV160W2UserWithAccessMode(t, db, "v1230-wfa-lead@example.com", "WFA Lead", "editor", "global")
	lead2ID := seedV160W2UserWithAccessMode(t, db, "v1230-wfa-lead2@example.com", "WFA Lead 2", "editor", "global")

	teamID := seedV1202ScopedTeam(t, db, "v1230-wfa-team", "WFA Core Team", stgEnvID, &ownerID, reqID)
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?), (?, ?, 'lead', ?)`,
		teamID, leadID, now, teamID, lead2ID, now)

	adminTok := mustLogin(t, router, "v1230-wfa-admin@example.com", "secret123")
	reqTok := mustLogin(t, router, "v1230-wfa-req@example.com", "secret123")
	leadTok := mustLogin(t, router, "v1230-wfa-lead@example.com", "secret123")
	lead2Tok := mustLogin(t, router, "v1230-wfa-lead2@example.com", "secret123")

	// --- P1-04: Resource moved staging -> production between draft and compile/submit MUST NOT auto-approve ---
	autoPolRec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, `{
		"name":"Staging Low-Risk Auto-Approve",
		"ticketKind":"change_request",
		"enabled":true,
		"priority":10,
		"environmentTier":"staging",
		"minRiskLevel":"low",
		"autoApprove":true,
		"stages":[]
	}`)
	if autoPolRec.Code != http.StatusCreated {
		t.Fatalf("create staging auto policy = %d %s", autoPolRec.Code, autoPolRec.Body.String())
	}
	var autoPol model.ApprovalWorkflowPolicy
	_ = json.Unmarshal(autoPolRec.Body.Bytes(), &autoPol)

	// Create low-risk draft bound to movableDB while movableDB is still in staging.
	moveCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"Staging Draft Bound To Movable DB","description":"test tier drift","changeType":"config","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,"owningTeamId":%d
	}`, movableDB, stgEnvID, ownerID, teamID))
	if moveCreate.Code != http.StatusCreated {
		t.Fatalf("create movable draft = %d %s", moveCreate.Code, moveCreate.Body.String())
	}
	var moveChg model.ChangeRequest
	_ = json.Unmarshal(moveCreate.Body.Bytes(), &moveChg)

	// Move movableDB from staging to production BEFORE submit!
	mustExec(t, db, `UPDATE resources SET environment_id = ? WHERE id = ?`, prodEnvID, movableDB)

	moveSub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", moveChg.ID), reqTok)
	if moveSub.Code != http.StatusOK {
		t.Fatalf("submit moved-resource change = %d %s", moveSub.Code, moveSub.Body.String())
	}
	var moveSubRes model.ChangeRequest
	_ = json.Unmarshal(moveSub.Body.Bytes(), &moveSubRes)
	if moveSubRes.Status != model.ChangeStatusPendingApproval {
		t.Fatalf("change whose bound resource moved to production got status %q, want pending_approval (must NOT auto-approve!)", moveSubRes.Status)
	}
	// Disable auto-approve policy before multi-stage tests.
	if rec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/approval-workflows/%d", autoPol.ID), adminTok); rec.Code != http.StatusNoContent {
		t.Fatalf("delete auto policy = %d %s", rec.Code, rec.Body.String())
	}

	// Create 2-stage staging change_request policy (Stage 1: team_lead, Stage 2: admin).
	twoStageRec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, fmt.Sprintf(`{
		"name":"Staging Two-Stage Policy",
		"ticketKind":"change_request",
		"enabled":true,
		"priority":20,
		"environmentTier":"staging",
		"minRiskLevel":"low",
		"autoApprove":false,
		"stages":[
			{"stageOrder":1,"label":"Team Lead Stage","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},
			{"stageOrder":2,"label":"Admin Final Stage","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}
		]
	}`, teamID))
	if twoStageRec.Code != http.StatusCreated {
		t.Fatalf("create 2-stage policy = %d %s", twoStageRec.Code, twoStageRec.Body.String())
	}
	var twoStagePol model.ApprovalWorkflowPolicy
	_ = json.Unmarshal(twoStageRec.Body.Bytes(), &twoStagePol)

	// --- P1-06: SQL precheck/plan author SoD on Console Reject (intermediate & final) and IM Reject ---
	// Requester is reqID; precheck author is leadID (who is ALSO an eligible Stage 1 team_lead!).
	sodCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"SoD Author Reject Guard","description":"author sod","changeType":"database_ddl","riskLevel":"medium",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,"owningTeamId":%d
	}`, stgDB, stgEnvID, ownerID, teamID))
	if sodCreate.Code != http.StatusCreated {
		t.Fatalf("create sod change = %d %s", sodCreate.Code, sodCreate.Body.String())
	}
	var sodChg model.ChangeRequest
	_ = json.Unmarshal(sodCreate.Body.Bytes(), &sodChg)
	// leadID (NOT reqID) attaches the SQL precheck!
	preRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", sodChg.ID), leadTok, `{
		"engine":"mysql","sql":"ALTER TABLE orders ADD COLUMN sod_col INT NULL"
	}`)
	if preRec.Code != http.StatusCreated {
		t.Fatalf("attach precheck by lead = %d %s", preRec.Code, preRec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", sodChg.ID), reqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit sod change = %d %s", rec.Code, rec.Body.String())
	}
	// Precheck author (leadID) tries to REJECT Stage 1 via Console -> 403 self_approval_forbidden, steps unchanged!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/reject", sodChg.ID), leadTok, `{"reason":"self reject","expectedStageOrder":1}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "self_approval_forbidden") {
		t.Fatalf("precheck author stage 1 reject = %d %s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}
	// Precheck author (leadID) tries to REJECT via IM callback -> ErrSelfApprovalForbidden!
	imRepo := mysql.NewIMApprovalRepository(db)
	imLeadActor := service.AuthenticatedUser{ID: leadID, Role: "editor", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	if _, err := imRepo.ProcessIMChangeDecision(t.Context(), imLeadActor, sodChg.ID, 0, model.IMCallbackActionReject, "im reject", service.IMApprovalAuditContext{Provider: "slack", StepOrder: 1}, time.Now().UTC()); !errors.Is(err, service.ErrSelfApprovalForbidden) {
		t.Fatalf("IM precheck author reject err = %v, want ErrSelfApprovalForbidden", err)
	}
	// Verify ticket & steps remained unchanged (still pending_approval, stage 1 pending).
	var sodStatus string
	var pendingSteps int
	_ = db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, sodChg.ID).Scan(&sodStatus)
	_ = db.QueryRow(`SELECT COUNT(*) FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND status = 'pending'`, sodChg.ID).Scan(&pendingSteps)
	if sodStatus != model.ChangeStatusPendingApproval || pendingSteps != 2 {
		t.Fatalf("after blocked author reject: status=%q pendingSteps=%d, want pending_approval/2", sodStatus, pendingSteps)
	}
	// Non-author lead2 approves Stage 1 -> advance to Stage 2 (final stage).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", sodChg.ID), lead2Tok, `{"expectedStageOrder":1}`); rec.Code != http.StatusOK {
		t.Fatalf("lead2 approve stage 1 = %d %s", rec.Code, rec.Body.String())
	}
	// Also test final-stage reject by admin precheck author: attach a new admin-authored change or check admin author on final stage.
	mustExec(t, db, `UPDATE change_sql_prechecks SET created_by_user_id = ? WHERE change_request_id = ?`, adminID, sodChg.ID)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/reject", sodChg.ID), adminTok, `{"reason":"author final reject","expectedStageOrder":2}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "self_approval_forbidden") {
		t.Fatalf("precheck author final stage reject = %d %s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}

	// --- P1-07 & P2-05: Stale expectedWorkflowRound rejected after withdraw+edit+resubmit, and withdraw+disable-policy+resubmit restores legacy admin fallback ---
	roundCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"Round 1 Title","description":"desc v1","changeType":"config","riskLevel":"medium",
		"scopeEnvironmentId":%d,"owningTeamId":%d
	}`, stgEnvID, teamID))
	var rChg model.ChangeRequest
	_ = json.Unmarshal(roundCreate.Body.Bytes(), &rChg)
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", rChg.ID), reqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit round 1 = %d %s", rec.Code, rec.Body.String())
	}
	// Withdraw -> edit -> resubmit to Round 2 Stage 1!
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/withdraw", rChg.ID), reqTok); rec.Code != http.StatusOK {
		t.Fatalf("withdraw round 1 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", rChg.ID), reqTok, `{"title":"Round 2 Edited Title"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch after withdraw = %d %s", rec.Code, rec.Body.String())
	}
	r2Sub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", rChg.ID), reqTok)
	if r2Sub.Code != http.StatusOK {
		t.Fatalf("submit round 2 = %d %s", r2Sub.Code, r2Sub.Body.String())
	}
	var r2Chg model.ChangeRequest
	_ = json.Unmarshal(r2Sub.Body.Bytes(), &r2Chg)
	if r2Chg.ApprovalWorkflow == nil || r2Chg.ApprovalWorkflow.WorkflowRound != 2 {
		t.Fatalf("expected workflowRound=2 after resubmit, got %+v", r2Chg.ApprovalWorkflow)
	}
	// Stale Console decision carrying old expectedWorkflowRound=1 MUST return 409 change_spec_changed without advancing Round 2!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", rChg.ID), leadTok, `{"expectedStageOrder":1,"expectedWorkflowRound":1}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_spec_changed") {
		t.Fatalf("stale round 1 approve = %d %s, want 409 change_spec_changed", rec.Code, rec.Body.String())
	}
	// Verify Round 2 stage 1 is STILL pending!
	var r2s1Status string
	_ = db.QueryRow(`SELECT status FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND workflow_round = 2 AND stage_order = 1`, rChg.ID).Scan(&r2s1Status)
	if r2s1Status != model.ApprovalStepStatusPending {
		t.Fatalf("round 2 stage 1 mutated by stale round 1 decision: status=%q", r2s1Status)
	}
	// Fresh expectedWorkflowRound=2 succeeds!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", rChg.ID), leadTok, `{"expectedStageOrder":1,"expectedWorkflowRound":2}`); rec.Code != http.StatusOK {
		t.Fatalf("fresh round 2 approve = %d %s", rec.Code, rec.Body.String())
	}

	// P2-05: Withdraw Round 2 (has 1 approved + 1 skipped), disable policy, resubmit -> WorkflowProgress is nil, legacy admin approves cleanly!
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/withdraw", rChg.ID), reqTok); rec.Code != http.StatusOK {
		t.Fatalf("withdraw round 2 = %d %s", rec.Code, rec.Body.String())
	}
	mustExec(t, db, `UPDATE approval_workflow_policies SET enabled = 0 WHERE id = ?`, twoStagePol.ID)
	r3Sub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", rChg.ID), reqTok)
	if r3Sub.Code != http.StatusOK {
		t.Fatalf("resubmit without policy = %d %s", r3Sub.Code, r3Sub.Body.String())
	}
	var r3Chg model.ChangeRequest
	_ = json.Unmarshal(r3Sub.Body.Bytes(), &r3Chg)
	if r3Chg.Status != model.ChangeStatusPendingApproval || r3Chg.ApprovalWorkflow != nil {
		t.Fatalf("resubmitted without policy expected pending_approval + nil approvalWorkflow, got status=%s wf=%+v", r3Chg.Status, r3Chg.ApprovalWorkflow)
	}
	// Stale expectedStageOrder/expectedWorkflowRound rejected with 409 when ticket has no active stage!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", rChg.ID), adminTok, `{"expectedStageOrder":1}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_spec_changed") {
		t.Fatalf("stale expectedStageOrder with no active workflow = %d %s, want 409 change_spec_changed", rec.Code, rec.Body.String())
	}
	// Legacy admin approval without stage expectation succeeds, while historical skipped steps remain in DB!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", rChg.ID), adminTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("legacy admin approve after withdraw+disable = %d %s", rec.Code, rec.Body.String())
	}
	var histRows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ?`, rChg.ID).Scan(&histRows)
	if histRows < 4 {
		t.Fatalf("expected historical skipped workflow step rows preserved, found %d", histRows)
	}

	// --- P1-05: Bulk Rollout Stage Submit & Approve obey 2-stage policy + hydrate ChangeRequest.rolloutRunId ---
	mustExec(t, db, `UPDATE approval_workflow_policies SET enabled = 1 WHERE id = ?`, twoStagePol.ID)
	credRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port, allowed_databases_json, allowed_modes_json,
			secret_ref, dsn_ciphertext, key_id, policy_version, version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1230-rollout-cred', ?, 'mysql', '10.23.11.10', 3306, JSON_ARRAY('appdb'), JSON_ARRAY('mysql_instant'),
		          REPEAT('d', 32), 'cv1.k1.stub', 'k1', 1, 1, ?, ?, ?, ?)
	`, stgDB, adminID, now, now, now)
	credID64, _ := credRes.LastInsertId()
	credID := uint64(credID64)

	pipeRec := doBearerWithBody(t, router, http.MethodPost, "/sql-rollout-pipelines", adminTok, fmt.Sprintf(`{
		"name":"V1230 Multi-Stage Rollout Pipeline",
		"owningTeamId":%d,
		"stages":[{
			"stageOrdinal":1,"name":"Staging","stageMode":"sequential","requireStageApproval":true,
			"targets":[{"targetOrdinal":1,"targetResourceId":%d,"databaseName":"appdb","execCredentialId":%d,"executionMode":"mysql_instant"}]
		}]
	}`, teamID, stgDB, credID))
	if pipeRec.Code != http.StatusCreated {
		t.Fatalf("create rollout pipeline = %d %s", pipeRec.Code, pipeRec.Body.String())
	}
	var pipe model.SQLRolloutPipeline
	_ = json.Unmarshal(pipeRec.Body.Bytes(), &pipe)

	runSQL := "ALTER TABLE orders ADD COLUMN rollout_tag VARCHAR(16) NULL"
	runRec := doBearerWithBody(t, router, http.MethodPost, "/sql-rollouts", reqTok, fmt.Sprintf(`{
		"pipelineId":%d,"title":"Rollout With 2-Stage Policy","description":"bulk workflow test","changeType":"database_ddl","riskLevel":"medium","sql":%q
	}`, pipe.ID, runSQL))
	if runRec.Code != http.StatusCreated {
		t.Fatalf("create rollout run = %d %s", runRec.Code, runRec.Body.String())
	}
	var run model.SQLRolloutRun
	_ = json.Unmarshal(runRec.Body.Bytes(), &run)
	childID := run.Stages[0].Targets[0].ChangeRequestID

	// Verify ChangeRequest.rolloutRunId is hydrated on GET /changes/{childID}!
	childGet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", childID), reqTok)
	if childGet.Code != http.StatusOK {
		t.Fatalf("GET child change = %d %s", childGet.Code, childGet.Body.String())
	}
	var childChg model.ChangeRequest
	_ = json.Unmarshal(childGet.Body.Bytes(), &childChg)
	if childChg.RolloutRunID == nil || *childChg.RolloutRunID != run.ID {
		t.Fatalf("child ChangeRequest.rolloutRunId = %v, want %d", childChg.RolloutRunID, run.ID)
	}

	// Seed compiled precheck + plan for childID (matching run.SQLSHA256 and rollout target binding).
	preRes := mustExecResult(t, db, `
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier,
			database_name, schema_name, sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_truncated, findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, ?, 'mysql', ?, 'staging', 'appdb', '', ?, ?, 1, 'low', 0, 0, JSON_ARRAY(), 'not_requested', ?, ?)
	`, childID, childChg.SpecSHA256, stgDB, runSQL, run.SQLSHA256, reqID, now)
	childPreID, _ := preRes.LastInsertId()
	childPlanSHA := strings.Repeat("e", 64)
	childPlanRes := mustExecResult(t, db, `
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, ?, ?, ?, 'mysql', 'mysql_80', '8.0.40', ?, 'staging', 'appdb', '', ?, 1, 'mysql_instant',
		          JSON_ARRAY(JSON_OBJECT('ordinal', 1, 'kind', 'ddl', 'ddlSubKind', 'mysql_instant', 'sql', ?)),
		          JSON_OBJECT('maxLagMs', 5000), ?, ?)
	`, childID, childPreID, childChg.SpecSHA256, run.SQLSHA256, childPlanSHA, stgDB, credID, runSQL, reqID, now)
	childPlanID, _ := childPlanRes.LastInsertId()
	_ = childPlanID

	// Bulk SubmitStage -> materializes 2 pending approval_workflow_steps on childID!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/submit", run.ID), reqTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("submit rollout stage 1 = %d %s", rec.Code, rec.Body.String())
	}
	var childStepsCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND status = 'pending'`, childID).Scan(&childStepsCnt)
	if childStepsCnt != 2 {
		t.Fatalf("rollout SubmitStage materialized %d pending steps, want 2", childStepsCnt)
	}
	// Fetch stage plans digest.
	runGetRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollouts/%d", run.ID), adminTok)
	var runAfterSub model.SQLRolloutRun
	_ = json.Unmarshal(runGetRec.Body.Bytes(), &runAfterSub)
	digest := runAfterSub.Stages[0].StagePlansDigestSHA256

	// Stage 1 bulk approve by Team Lead -> leaves child pending_approval with step 1 approved & step 2 pending!
	s1Bulk := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), leadTok, fmt.Sprintf(`{"expectedStagePlansDigestSha256":%q}`, digest))
	if s1Bulk.Code != http.StatusOK {
		t.Fatalf("rollout bulk stage 1 approve = %d %s", s1Bulk.Code, s1Bulk.Body.String())
	}
	var childStatusAfterS1, step1St, step2St string
	_ = db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, childID).Scan(&childStatusAfterS1)
	_ = db.QueryRow(`SELECT status FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND stage_order = 1`, childID).Scan(&step1St)
	_ = db.QueryRow(`SELECT status FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND stage_order = 2`, childID).Scan(&step2St)
	if childStatusAfterS1 != model.ChangeStatusPendingApproval || step1St != model.ApprovalStepStatusApproved || step2St != model.ApprovalStepStatusPending {
		t.Fatalf("after rollout bulk stage 1: childStatus=%q s1=%q s2=%q, want pending_approval/approved/pending", childStatusAfterS1, step1St, step2St)
	}
	// Same reviewer attempting stage 2 is blocked by requireDistinctApprover (403 self_approval_forbidden)!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), leadTok, fmt.Sprintf(`{"expectedStagePlansDigestSha256":%q}`, digest)); rec.Code != http.StatusForbidden {
		t.Fatalf("same reviewer stage 2 rollout approve = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Stage 2 bulk approve by distinct Admin -> child transitions to approved!
	s2Bulk := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), adminTok, fmt.Sprintf(`{"expectedStagePlansDigestSha256":%q}`, digest))
	if s2Bulk.Code != http.StatusOK {
		t.Fatalf("rollout bulk stage 2 approve = %d %s", s2Bulk.Code, s2Bulk.Body.String())
	}
	_ = db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, childID).Scan(&childStatusAfterS1)
	_ = db.QueryRow(`SELECT status FROM approval_workflow_steps WHERE ticket_kind = 'change_request' AND ticket_id = ? AND stage_order = 2`, childID).Scan(&step2St)
	if childStatusAfterS1 != model.ChangeStatusApproved || step2St != model.ApprovalStepStatusApproved {
		t.Fatalf("after rollout bulk stage 2: childStatus=%q s2=%q, want approved/approved", childStatusAfterS1, step2St)
	}
}

// TestV1230_IMQueryAccessStage2ExportVersionAndQueuePagination covers P1-08
// (2-stage IM query-access emitting exactly 1 stage-2 outbox card + stale
// entityVersion rejection on both query-access and data-export with distinct
// nonces) and P2-06 (scope=approvable paginating past >200 newer ineligible rows).
func TestV1230_IMQueryAccessStage2ExportVersionAndQueuePagination(t *testing.T) {
	db, router, _ := setupV1230TestServer(t, "ch_v1230_im_q_it")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	stgDB := seedV1202DBResource(t, db, "v1230-imq-stg-db", "IMQ Staging DB", "mysql", stgEnvID, ownerID, "10.23.12.10", 3306)
	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-imq-admin@example.com", "IMQ Admin", "admin", "global")
	reqID := seedV160W2UserWithAccessMode(t, db, "v1230-imq-req@example.com", "IMQ Requester", "editor", "global")
	leadID := seedV160W2UserWithAccessMode(t, db, "v1230-imq-lead@example.com", "IMQ Lead", "editor", "global")

	teamID := seedV1202ScopedTeam(t, db, "v1230-imq-team", "IMQ Team", stgEnvID, &ownerID, reqID)
	otherTeamID := seedV1202ScopedTeam(t, db, "v1230-imq-other-team", "IMQ Other Team", stgEnvID, &ownerID)
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, teamID, leadID, now)

	adminTok := mustLogin(t, router, "v1230-imq-admin@example.com", "secret123")
	reqTok := mustLogin(t, router, "v1230-imq-req@example.com", "secret123")
	leadTok := mustLogin(t, router, "v1230-imq-lead@example.com", "secret123")

	// Configure Slack IM callback + bindings for leadID & adminID.
	const slackSecret = "v1230-imq-slack-secret-123"
	cbRec := doBearerWithBody(t, router, http.MethodPost, "/admin/im-callbacks", adminTok, fmt.Sprintf(`{
		"name":"IMQ Slack","provider":"slack","expectedTenantId":"T_IMQ","signingSecret":%q
	}`, slackSecret))
	var cbCfg model.IMCallbackConfig
	_ = json.Unmarshal(cbRec.Body.Bytes(), &cbCfg)
	for _, b := range []struct {
		uid uint64
		ext string
	}{{leadID, "U_IMQ_LEAD"}, {adminID, "U_IMQ_ADMIN"}} {
		if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/im-identities", adminTok, fmt.Sprintf(`{
			"userId":%d,"provider":"slack","externalTenantId":"T_IMQ","externalUserId":%q
		}`, b.uid, b.ext)); rec.Code != http.StatusCreated {
			t.Fatalf("bind IM identity %s = %d %s", b.ext, rec.Code, rec.Body.String())
		}
	}

	sendSlack := func(extUser, trigID, entityType string, entityID, entityVersion uint64, stepOrder int) *httptest.ResponseRecorder {
		act := map[string]any{
			"entityType": entityType,
			"entityId":   entityID,
			"action":     "approve",
		}
		if entityVersion > 0 {
			act["entityVersion"] = entityVersion
		}
		if stepOrder > 0 {
			act["stepOrder"] = stepOrder
		}
		valRaw, _ := json.Marshal(act)
		payloadObj := map[string]any{
			"type":       "block_actions",
			"trigger_id": trigID,
			"team":       map[string]any{"id": "T_IMQ"},
			"user":       map[string]any{"id": extUser},
			"actions": []map[string]any{{
				"action_id": "controlhub_approve",
				"action_ts": fmt.Sprintf("%d.001", time.Now().Unix()),
				"value":     string(valRaw),
			}},
		}
		pb, _ := json.Marshal(payloadObj)
		rawBody := []byte(url.Values{"payload": {string(pb)}}.Encode())
		tsSec := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(slackSecret))
		_, _ = mac.Write([]byte("v0:" + tsSec + ":" + string(rawBody)))
		sig := "v0=" + hex.EncodeToString(mac.Sum(nil))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+cbCfg.CallbackKey, bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Slack-Request-Timestamp", tsSec)
		req.Header.Set("X-Slack-Signature", sig)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Create 2-stage policies for query_access and data_export.
	for _, kind := range []string{"query_access", "data_export"} {
		if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, fmt.Sprintf(`{
			"name":"Two-Stage %s","ticketKind":%q,"enabled":true,"priority":10,"environmentTier":"staging","autoApprove":false,
			"stages":[
				{"stageOrder":1,"label":"Lead Review","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},
				{"stageOrder":2,"label":"Admin Final","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}
			]
		}`, kind, kind, teamID)); rec.Code != http.StatusCreated {
			t.Fatalf("create %s policy = %d %s", kind, rec.Code, rec.Body.String())
		}
	}

	// --- P1-08A: 2-stage IM query-access approval emits exactly 1 stage-2 outbox card + rejects stale entityVersion ---
	qarRec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", reqTok, fmt.Sprintf(`{
		"kind":"target_access","targetResourceId":%d,"reason":"need staging query access","requestedDurationMinutes":60
	}`, stgDB))
	if qarRec.Code != http.StatusCreated {
		t.Fatalf("create QAR = %d %s", qarRec.Code, qarRec.Body.String())
	}
	var qar model.QueryAccessRequest
	_ = json.Unmarshal(qarRec.Body.Bytes(), &qar)

	// Stage 1 via Slack with entityVersion=11 (round 1, stage 1) -> 200 pending + emits 1 stage-2 outbox card!
	if rec := sendSlack("U_IMQ_LEAD", "imq-qar-s1", model.IMCallbackEntityQueryAccessRequest, qar.ID, 11, 1); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"pending"`) {
		t.Fatalf("IM QAR stage 1 = %d %s", rec.Code, rec.Body.String())
	}
	var stage2Payload string
	var stage2Count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'query_access_request.submitted' AND aggregate_id = ?`, qar.ID).Scan(&stage2Count)
	if stage2Count != 1 {
		t.Fatalf("expected exactly 1 stage-2 query_access_request.submitted outbox row, got %d", stage2Count)
	}
	_ = db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE event_type = 'query_access_request.submitted' AND aggregate_id = ?`, qar.ID).Scan(&stage2Payload)
	if !strings.Contains(stage2Payload, `"stepOrder":2`) || !strings.Contains(stage2Payload, `"entityVersion":12`) || !strings.Contains(stage2Payload, `"imApprovalEligible":true`) {
		t.Fatalf("stage-2 QAR outbox payload missing stage 2 / revision 12 / eligibility: %s", stage2Payload)
	}
	// Stale entityVersion=11 with a brand new nonce (and omitted stepOrder) MUST fail with 409 change_spec_changed!
	if rec := sendSlack("U_IMQ_ADMIN", "imq-qar-stale-ver", model.IMCallbackEntityQueryAccessRequest, qar.ID, 11, 0); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_spec_changed") {
		t.Fatalf("IM QAR stale entityVersion=11 = %d %s, want 409 change_spec_changed", rec.Code, rec.Body.String())
	}
	// Stage 2 with entityVersion=12 succeeds!
	if rec := sendSlack("U_IMQ_ADMIN", "imq-qar-s2", model.IMCallbackEntityQueryAccessRequest, qar.ID, 12, 2); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"approved"`) {
		t.Fatalf("IM QAR stage 2 = %d %s", rec.Code, rec.Body.String())
	}

	// --- P1-08B: 2-stage IM data-export rejects stale entityVersion separately from duplicate nonce ---
	expRes := mustExecResult(t, db, `
		INSERT INTO data_export_requests (
			target_resource_id, engine, database_name, schema_name, statement_text, statement_sha256,
			spec_sha256, format, max_rows, masking_mode, ttl_hours, max_downloads, reason,
			status, projected_columns_json, masked_columns_json, requester_user_id, version, created_at, updated_at
		) VALUES (?, 'mysql', 'appdb', '', 'SELECT 1', REPEAT('a', 64), REPEAT('b', 64),
		          'csv', 100, 'redact_masked', 24, 1, 'im export version test',
		          'pending_approval', JSON_ARRAY('col1'), JSON_ARRAY(), ?, 1, ?, ?)
	`, stgDB, reqID, now, now)
	expID64, _ := expRes.LastInsertId()
	expID := uint64(expID64)
	mustExec(t, db, `
		INSERT INTO approval_workflow_steps (
			ticket_kind, ticket_id, workflow_round, policy_id, policy_name,
			stage_order, stage_label, approver_kind, approver_team_id,
			allow_admin_fallback, require_distinct_approver, status, decision_note, created_at, updated_at
		) VALUES
			('data_export', ?, 1, NULL, 'Two-Stage data_export', 1, 'Lead Review', 'team_lead', ?, 1, 1, 'pending', '', ?, ?),
			('data_export', ?, 1, NULL, 'Two-Stage data_export', 2, 'Admin Final', 'admin', NULL, 1, 1, 'pending', '', ?, ?)
	`, expID, teamID, now, now, expID, now, now)

	// Stage 1 with version=1 -> 200 pending_approval, bumps version -> 2!
	if rec := sendSlack("U_IMQ_LEAD", "imq-exp-s1", model.IMCallbackEntityDataExportTicket, expID, 1, 1); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"pending_approval"`) {
		t.Fatalf("IM export stage 1 = %d %s", rec.Code, rec.Body.String())
	}
	// Stale entityVersion=1 with brand new trigger_id (and omitted stepOrder) -> 409 change_spec_changed!
	if rec := sendSlack("U_IMQ_ADMIN", "imq-exp-stale-ver", model.IMCallbackEntityDataExportTicket, expID, 1, 0); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_spec_changed") {
		t.Fatalf("IM export stale entityVersion=1 = %d %s, want 409 change_spec_changed", rec.Code, rec.Body.String())
	}
	// Stage 2 with entityVersion=2 -> 200 approved!
	if rec := sendSlack("U_IMQ_ADMIN", "imq-exp-s2", model.IMCallbackEntityDataExportTicket, expID, 2, 2); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"approved"`) {
		t.Fatalf("IM export stage 2 = %d %s", rec.Code, rec.Body.String())
	}

	// --- P2-06: Approvable query-access queue paginates past >200 newer ineligible rows to find 1 older assigned row ---
	olderTS := now.Add(-10 * time.Hour)
	oldQARRes := mustExecResult(t, db, `
		INSERT INTO query_access_requests (
			requester_user_id, target_resource_id, database_name, schema_name, object_name, column_name,
			kind, status, reason, requested_duration_minutes, created_at, updated_at
		) VALUES (?, ?, 'appdb', '', '', '', 'target_access', 'pending', 'older assigned to lead', 60, ?, ?)
	`, reqID, stgDB, olderTS, olderTS)
	oldQARID64, _ := oldQARRes.LastInsertId()
	oldQARID := uint64(oldQARID64)
	mustExec(t, db, `
		INSERT INTO approval_workflow_steps (
			ticket_kind, ticket_id, workflow_round, policy_id, policy_name,
			stage_order, stage_label, approver_kind, approver_team_id,
			allow_admin_fallback, require_distinct_approver, status, decision_note, created_at, updated_at
		) VALUES ('query_access', ?, 1, NULL, 'Old Assigned', 1, 'Lead Stage', 'team_lead', ?, 1, 1, 'pending', '', ?, ?)
	`, oldQARID, teamID, olderTS, olderTS)

	// Insert 210 NEWER pending rows assigned to otherTeamID (ineligible for leadID!).
	for i := 1; i <= 210; i++ {
		ts := now.Add(-time.Duration(210-i) * time.Second)
		r := mustExecResult(t, db, `
			INSERT INTO query_access_requests (
				requester_user_id, target_resource_id, database_name, schema_name, object_name, column_name,
				kind, status, reason, requested_duration_minutes, created_at, updated_at
			) VALUES (?, ?, 'appdb', '', '', '', 'target_access', 'pending', 'newer other team', 60, ?, ?)
		`, reqID, stgDB, ts, ts)
		qid, _ := r.LastInsertId()
		mustExec(t, db, `
			INSERT INTO approval_workflow_steps (
				ticket_kind, ticket_id, workflow_round, policy_id, policy_name,
				stage_order, stage_label, approver_kind, approver_team_id,
				allow_admin_fallback, require_distinct_approver, status, decision_note, created_at, updated_at
			) VALUES ('query_access', ?, 1, NULL, 'Other Team', 1, 'Other Lead', 'team_lead', ?, 0, 1, 'pending', '', ?, ?)
		`, qid, otherTeamID, ts, ts)
	}

	qListRec := doBearer(t, router, http.MethodGet, "/query-access-requests?scope=approvable", leadTok)
	if qListRec.Code != http.StatusOK {
		t.Fatalf("GET approvable past 200 rows = %d %s", qListRec.Code, qListRec.Body.String())
	}
	var qList model.QueryAccessRequestListResponse
	_ = json.Unmarshal(qListRec.Body.Bytes(), &qList)
	if len(qList.Items) != 1 || qList.Items[0].ID != oldQARID {
		t.Fatalf("approvable queue past 210 ineligible rows = %d items (first=%+v), want exactly 1 item with ID=%d", len(qList.Items), qList.Items, oldQARID)
	}
}

// TestV1230_Preflight_HistoryProjectionVisibilityAndRedaction covers P1-10
// (caller-scoped projection on history reads + post-save scope narrowing across
// human and personal ops:read MCP/API tokens), P1-11 (live target resource
// visibility on single change ownership change & team-visible mixed-scope
// rollout stage preflight), and P2-04 (metadata redaction of SQL literals &
// emails in change title & target display name including MCP projection).
func TestV1230_Preflight_HistoryProjectionVisibilityAndRedaction(t *testing.T) {
	db, router, _ := setupV1230TestServer(t, "ch_v1230_pf_astra_it")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Create a second owner for production / secret isolation.
	secOwnerRes := mustExecResult(t, db, `INSERT INTO owners (name, email) VALUES ('Secret Billing Owner', 'billing-owner@example.com')`)
	secOwnerID64, _ := secOwnerRes.LastInsertId()
	secOwnerID := uint64(secOwnerID64)

	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-pfa-admin@example.com", "PFA Admin", "admin", "global")
	stgReaderID := seedV160W2UserWithAccessMode(t, db, "v1230-pfa-stg@example.com", "PFA Staging Reader", "editor", "scoped")
	narrowingID := seedV160W2UserWithAccessMode(t, db, "v1230-pfa-narrow@example.com", "PFA Narrowing User", "editor", "scoped")

	stgTeamID := seedV1202ScopedTeam(t, db, "v1230-pfa-stg-team", "PFA Staging Team", stgEnvID, &ownerID, stgReaderID, narrowingID)
	prodTeamID := seedV1202ScopedTeam(t, db, "v1230-pfa-prod-team", "PFA Secret Billing Team", prodEnvID, &secOwnerID, narrowingID)
	prodLeadID := seedV160W2UserWithAccessMode(t, db, "v1230-pfa-prodlead@example.com", "Secret Prod Lead", "editor", "scoped")
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, prodTeamID, prodLeadID, now)

	// Cluster sharing stgDB (staging, ownerID) and prodPeerDB (prod, secOwnerID).
	clusterRes := mustExecResult(t, db, `
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_cluster', 'mysql_cluster', 'v1230-pfa-cluster', 'PFA Cluster', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stgEnvID, ownerID, now, now)
	clusterID64, _ := clusterRes.LastInsertId()
	clusterID := uint64(clusterID64)

	// Give stgDB a display name carrying a synthetic SQL literal & email for P2-04!
	stgDB := seedV1202DBResource(t, db, "v1230-pfa-stg-db", "StagingDB 'db_secret_tok' (dba@corp.internal)", "mysql", stgEnvID, ownerID, "10.23.13.10", 3306)
	prodPeerDB := seedV1202DBResource(t, db, "v1230-pfa-prod-peer", "Prod Secret Billing DB", "mysql", prodEnvID, secOwnerID, "10.23.13.11", 3306)
	mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'member_of', ?), (?, ?, 'member_of', ?)`,
		stgDB, clusterID, now, prodPeerDB, clusterID, now)

	// Upstream services: one visible staging service (ownerID) and one out-of-scope prod service (secOwnerID).
	visSvcRes := mustExecResult(t, db, `
		INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels, created_at, updated_at)
		VALUES ('service', 'http_api', 'v1230-stg-api', 'Visible Staging API', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stgEnvID, ownerID, now, now)
	visSvcID, _ := visSvcRes.LastInsertId()
	hidSvcRes := mustExecResult(t, db, `
		INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels, created_at, updated_at)
		VALUES ('service', 'http_api', 'v1230-secret-billing-api', 'Secret Billing Prod API', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, prodEnvID, secOwnerID, now, now)
	hidSvcID, _ := hidSvcRes.LastInsertId()
	mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'depends_on', ?), (?, ?, 'depends_on', ?)`,
		visSvcID, stgDB, now, hidSvcID, stgDB, now)

	// Seed an out-of-scope P1 incident on prodPeerDB and an out-of-scope running SQL execution on prodPeerDB.
	mustExec(t, db, `
		INSERT INTO incidents (
			incident_key, title, summary, severity, status, resource_id, scope_environment_id, scope_owner_id,
			owning_team_id, triggered_at, created_by_user_id, created_at, updated_at
		) VALUES ('INC-SECRET-PROD-77', 'Prod billing outage', 'secret', 'p1', 'triggered', ?, ?, ?, ?, ?, ?, ?, ?)
	`, prodPeerDB, prodEnvID, secOwnerID, prodTeamID, now.Add(-5*time.Minute), adminID, now, now)

	prodChgRes := mustExecResult(t, db, `
		INSERT INTO change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			spec_sha256, requester_user_id, version, created_at, updated_at
		) VALUES ('CHG-PROD-88', 'Prod Active DDL', 'desc', 'database_ddl', 'managed_sql', 'high', 'executing',
		          ?, ?, ?, ?, UNHEX(REPEAT('c', 64)), ?, 1, ?, ?)
	`, prodPeerDB, prodEnvID, secOwnerID, prodTeamID, adminID, now, now)
	prodChgID, _ := prodChgRes.LastInsertId()
	prodCredRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port, allowed_databases_json, allowed_modes_json,
			secret_ref, dsn_ciphertext, key_id, policy_version, version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1230-pfa-prod-cred', ?, 'mysql', '10.23.13.11', 3306, JSON_ARRAY('billing'), JSON_ARRAY('mysql_instant'),
		          REPEAT('f', 32), 'cv1.k1.stub', 'k1', 1, 1, ?, ?, ?, ?)
	`, prodPeerDB, adminID, now, now, now)
	prodCredID, _ := prodCredRes.LastInsertId()
	prodPreRes := mustExecResult(t, db, `
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, target_resource_id, target_environment_tier,
			database_name, schema_name, sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_truncated, findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, REPEAT('c', 64), 'mysql', ?, 'production', 'billing', '', 'ALTER TABLE invoices ADD COLUMN x INT', REPEAT('a', 64), 1, 'low', 0, 0, JSON_ARRAY(), 'not_requested', ?, ?)
	`, prodChgID, prodPeerDB, adminID, now)
	prodPreID, _ := prodPreRes.LastInsertId()
	prodPlanRes := mustExecResult(t, db, `
		INSERT INTO change_sql_execution_plans (
			change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
			database_name, schema_name, exec_credential_id, exec_credential_policy_version, execution_mode,
			rendered_steps_json, bounds_json, created_by_user_id, created_at
		) VALUES (?, ?, REPEAT('c', 64), REPEAT('a', 64), REPEAT('b', 64), 'mysql', 'mysql_80', '8.0.40', ?, 'production', 'billing', '', ?, 1, 'mysql_instant',
		          JSON_ARRAY(), JSON_OBJECT('maxLagMs', 5000), ?, ?)
	`, prodChgID, prodPreID, prodPeerDB, prodCredID, adminID, now)
	prodPlanID, _ := prodPlanRes.LastInsertId()
	mustExec(t, db, `
		INSERT INTO change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, step_up_proof_ref,
			version, created_at, updated_at
		) VALUES ('SQLEXEC-SECRET-88', ?, ?, ?, ?, 'mysql:billing', 'running', ?, 1, 'mysql', 'mysql_instant', ?, 'totp:prod:1', 1, ?, ?)
	`, prodChgID, prodPlanID, prodPreID, prodPeerDB, prodCredID, adminID, now, now)

	adminTok := mustLogin(t, router, "v1230-pfa-admin@example.com", "secret123")
	stgReaderTok := mustLogin(t, router, "v1230-pfa-stg@example.com", "secret123")
	narrowingTok := mustLogin(t, router, "v1230-pfa-narrow@example.com", "secret123")

	// Create staging change with synthetic SQL literal + email in title (P2-04).
	chgRec := doBearerWithBody(t, router, http.MethodPost, "/changes", stgReaderTok, fmt.Sprintf(`{
		"title":"Fix orders WHERE ssn='999-88-7777' notify sec@corp.internal",
		"description":"staging change",
		"changeType":"database_ddl",
		"riskLevel":"medium",
		"resourceId":%d,
		"scopeEnvironmentId":%d,
		"scopeOwnerId":%d,
		"owningTeamId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":"ALTER TABLE orders ADD INDEX idx_created (created_at)"}
	}`, stgDB, stgEnvID, ownerID, stgTeamID))
	if chgRec.Code != http.StatusCreated {
		t.Fatalf("create change = %d %s", chgRec.Code, chgRec.Body.String())
	}
	var chg model.ChangeRequest
	_ = json.Unmarshal(chgRec.Body.Bytes(), &chg)

	// 1. Broad admin persists a preflight report (sees INC-SECRET-PROD-77, SQLEXEC-SECRET-88, Secret Billing Team/Lead/API).
	saveRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/preflight", chg.ID), adminTok, `{}`)
	if saveRec.Code != http.StatusCreated {
		t.Fatalf("admin POST preflight = %d %s", saveRec.Code, saveRec.Body.String())
	}
	// Verify P2-04 redaction even for admin!
	for _, secretLit := range []string{"999-88-7777", "sec@corp.internal", "db_secret_tok", "dba@corp.internal"} {
		if strings.Contains(saveRec.Body.String(), secretLit) {
			t.Fatalf("POST preflight leaked metadata literal/email %q: %s", secretLit, saveRec.Body.String())
		}
	}

	// 2. Narrower staging reader reads history via human session -> MUST NOT see out-of-scope incident key, exec key, team, lead, or service!
	assertRedactedHistory := func(label, body string) {
		t.Helper()
		for _, leaked := range []string{
			"INC-SECRET-PROD-77", "SQLEXEC-SECRET-88", "PFA Secret Billing Team", "Secret Prod Lead", "Secret Billing Prod API",
			"999-88-7777", "sec@corp.internal", "db_secret_tok", "dba@corp.internal",
		} {
			if strings.Contains(body, leaked) {
				t.Fatalf("%s leaked %q: %s", label, leaked, body)
			}
		}
		var hist model.ChangePreflightHistoryResponse
		if err := json.Unmarshal([]byte(body), &hist); err != nil || len(hist.Items) != 1 {
			t.Fatalf("%s decode history failed: err=%v body=%s", label, err, body)
		}
		if hist.Items[0].RestrictedImpactedCount < 1 {
			t.Fatalf("%s expected restrictedImpactedCount >= 1, got %d", label, hist.Items[0].RestrictedImpactedCount)
		}
	}

	stgHistRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight/history?limit=5", chg.ID), stgReaderTok)
	if stgHistRec.Code != http.StatusOK {
		t.Fatalf("staging reader GET history = %d %s", stgHistRec.Code, stgHistRec.Body.String())
	}
	assertRedactedHistory("human staging reader history", stgHistRec.Body.String())

	// 3. Narrower staging reader reads history via personal ops:read API token -> same caller-scoped projection!
	tokRec := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", stgReaderTok, `{"name":"pfa-stg-mcp","scopes":["ops:read"]}`)
	if tokRec.Code != http.StatusCreated {
		t.Fatalf("issue staging personal token = %d %s", tokRec.Code, tokRec.Body.String())
	}
	var stgIssued model.MachineCredentialIssue
	_ = json.Unmarshal(tokRec.Body.Bytes(), &stgIssued)
	apiHistRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight/history?limit=5", chg.ID), stgIssued.Secret)
	if apiHistRec.Code != http.StatusOK {
		t.Fatalf("personal ops:read GET history = %d %s", apiHistRec.Code, apiHistRec.Body.String())
	}
	assertRedactedHistory("personal ops:read history", apiHistRec.Body.String())

	// Verify P2-04 via MCP run_change_preflight tool too!
	ts := httptest.NewServer(router)
	defer ts.Close()
	up, err := mcpserver.NewUpstream(ts.URL, stgIssued.Secret, true)
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	sPipe, cPipe := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewFullServer(up).Connect(t.Context(), sPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp server: %v", err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "v1230-pfa-mcp", Version: "1"}, nil).Connect(t.Context(), cPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp client: %v", err)
	}
	defer cs.Close()
	mcpRes, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "run_change_preflight",
		Arguments: map[string]any{"changeId": chg.ID},
	})
	if err != nil || mcpRes.IsError || len(mcpRes.Content) == 0 {
		t.Fatalf("MCP run_change_preflight failed: err=%v res=%+v", err, mcpRes)
	}
	mcpTxt := mcpRes.Content[0].(*mcp.TextContent).Text
	for _, secretLit := range []string{"999-88-7777", "sec@corp.internal", "db_secret_tok", "dba@corp.internal", "INC-SECRET-PROD-77", "SQLEXEC-SECRET-88", "Secret Billing Prod API"} {
		if strings.Contains(mcpTxt, secretLit) {
			t.Fatalf("MCP run_change_preflight leaked %q: %s", secretLit, mcpTxt)
		}
	}

	// 4. Post-save scope narrowing: narrowingID removes prodTeamID membership -> subsequent history read hides prod data!
	beforeNarrow := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight/history?limit=5", chg.ID), narrowingTok)
	if beforeNarrow.Code != http.StatusOK || !strings.Contains(beforeNarrow.Body.String(), "INC-SECRET-PROD-77") {
		t.Fatalf("before narrowing expected broad user to see INC-SECRET-PROD-77: code=%d body=%s", beforeNarrow.Code, beforeNarrow.Body.String())
	}
	mustExec(t, db, `DELETE FROM team_members WHERE team_id = ? AND user_id = ?`, prodTeamID, narrowingID)
	mustExec(t, db, `UPDATE users SET authorization_version = authorization_version + 1 WHERE id = ?`, narrowingID)
	narrowedTok := mustLogin(t, router, "v1230-pfa-narrow@example.com", "secret123")
	afterNarrow := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight/history?limit=5", chg.ID), narrowedTok)
	if afterNarrow.Code != http.StatusOK {
		t.Fatalf("after narrowing GET history = %d %s", afterNarrow.Code, afterNarrow.Body.String())
	}
	assertRedactedHistory("post-save narrowed reader history", afterNarrow.Body.String())

	// --- P1-11A: Team-visible mixed-scope rollout redacts out-of-scope target metadata ---
	stgCredRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port, allowed_databases_json, allowed_modes_json,
			secret_ref, dsn_ciphertext, key_id, policy_version, version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1230-pfa-stg-cred', ?, 'mysql', '10.23.13.10', 3306, JSON_ARRAY('appdb'), JSON_ARRAY('mysql_instant'),
		          REPEAT('1', 32), 'cv1.k1.stub', 'k1', 1, 1, ?, ?, ?, ?)
	`, stgDB, adminID, now, now, now)
	stgCredID, _ := stgCredRes.LastInsertId()

	mixPipeRec := doBearerWithBody(t, router, http.MethodPost, "/sql-rollout-pipelines", adminTok, fmt.Sprintf(`{
		"name":"Mixed Scope Rollout",
		"owningTeamId":%d,
		"stages":[{
			"stageOrdinal":1,"name":"Mixed Stage","stageMode":"sequential","requireStageApproval":true,
			"targets":[
				{"targetOrdinal":1,"targetResourceId":%d,"databaseName":"appdb","execCredentialId":%d,"executionMode":"mysql_instant"},
				{"targetOrdinal":2,"targetResourceId":%d,"databaseName":"secret_billing_db","execCredentialId":%d,"executionMode":"mysql_instant"}
			]
		}]
	}`, stgTeamID, stgDB, stgCredID, prodPeerDB, prodCredID))
	if mixPipeRec.Code != http.StatusCreated {
		t.Fatalf("create mixed rollout pipeline = %d %s", mixPipeRec.Code, mixPipeRec.Body.String())
	}
	var mixPipe model.SQLRolloutPipeline
	_ = json.Unmarshal(mixPipeRec.Body.Bytes(), &mixPipe)
	mixRunRec := doBearerWithBody(t, router, http.MethodPost, "/sql-rollouts", adminTok, fmt.Sprintf(`{
		"pipelineId":%d,"title":"Mixed Scope Run","description":"test","changeType":"database_ddl","riskLevel":"medium","sql":"ALTER TABLE t ADD COLUMN c INT"
	}`, mixPipe.ID))
	if mixRunRec.Code != http.StatusCreated {
		t.Fatalf("create mixed rollout run = %d %s", mixRunRec.Code, mixRunRec.Body.String())
	}
	var mixRun model.SQLRolloutRun
	_ = json.Unmarshal(mixRunRec.Body.Bytes(), &mixRun)

	// Staging reader calls GET /sql-rollouts/{id}/stages/1/preflight -> must NEVER leak Prod Secret Billing DB or secret_billing_db!
	mixPFRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollouts/%d/stages/1/preflight", mixRun.ID), stgReaderTok)
	if mixPFRec.Code != http.StatusOK {
		t.Fatalf("mixed rollout stage preflight = %d %s", mixPFRec.Code, mixPFRec.Body.String())
	}
	if strings.Contains(mixPFRec.Body.String(), "Prod Secret Billing DB") || strings.Contains(mixPFRec.Body.String(), "secret_billing_db") {
		t.Fatalf("mixed rollout stage preflight leaked out-of-scope target metadata: %s", mixPFRec.Body.String())
	}
	var mixPF model.SQLRolloutStagePreflightResponse
	_ = json.Unmarshal(mixPFRec.Body.Bytes(), &mixPF)
	if len(mixPF.Targets) != 2 || mixPF.Targets[1].TargetDisplayName != "" || mixPF.Targets[1].DatabaseName != "" || mixPF.Targets[1].Verdict != model.PreflightStatusGray {
		t.Fatalf("expected restricted target 2 to be redacted gray, got %+v", mixPF.Targets)
	}

	// --- P1-11B: Resource ownership changes out of caller's AccessScope after change creation -> 404 on live preflight ---
	mustExec(t, db, `UPDATE resources SET owner_id = ?, environment_id = ? WHERE id = ?`, secOwnerID, prodEnvID, stgDB)
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight", chg.ID), stgReaderTok); rec.Code != http.StatusNotFound {
		t.Fatalf("GET preflight after resource moved out of caller scope = %d %s, want 404", rec.Code, rec.Body.String())
	}
}
