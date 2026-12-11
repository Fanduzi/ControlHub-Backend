//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestV130Wave1AuditP0SecurityRegressionsAndConcurrency(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w1_p0_sec", true)

	var prodEnvID, stgEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup stg env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	// Provision MFA-enrolled admin2, unrestricted non-admin editor, and Team A (staging-only) vs Team B.
	admin2ID := insertAuthzTestUser(t, db, "w1-p0-admin2@example.com", "admin")
	admin2Token := mustLogin(t, router, "w1-p0-admin2@example.com", "secret123")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, updated_at)
		VALUES (?, 'v1:stub-totp', 1, ?, ?, ?)
	`, admin2ID, now, now, now); err != nil {
		t.Fatalf("enroll admin2 mfa: %v", err)
	}

	insertAuthzTestUser(t, db, "w1-p0-unrestr-ed@example.com", "editor")
	unrestrEdToken := mustLogin(t, router, "w1-p0-unrestr-ed@example.com", "secret123")

	teamARec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"p0-team-a","name":"P0 Team A","ownerId":%d}`, ownerID))
	if teamARec.Code != http.StatusCreated {
		t.Fatalf("create teamA = %d body=%s", teamARec.Code, teamARec.Body.String())
	}
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamARec.Body.Bytes(), &teamA)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownerID)); rec.Code != http.StatusOK {
		t.Fatalf("set teamA scopes = %d body=%s", rec.Code, rec.Body.String())
	}

	teamBRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"p0-team-b","name":"P0 Team B"}`)
	if teamBRec.Code != http.StatusCreated {
		t.Fatalf("create teamB = %d body=%s", teamBRec.Code, teamBRec.Body.String())
	}
	var teamB model.AdminTeam
	_ = json.Unmarshal(teamBRec.Body.Bytes(), &teamB)

	scopedEdAID := insertAuthzTestUser(t, db, "w1-p0-scoped-ed@example.com", "editor")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedEdAID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, scopedEdAID), adminToken, `{"role":"member"}`)
	scopedEdAToken := mustLogin(t, router, "w1-p0-scoped-ed@example.com", "secret123")

	stgSvc, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "p0-stg-svc", DisplayName: "P0 Staging Svc",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create stgSvc: %v", err)
	}

	var slowHits atomic.Int32
	slowWH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowHits.Add(1)
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer slowWH.Close()

	// Create 3 webhook targets: prod-bound, nil-env (fail-closed prod), and staging-bound.
	mustCreateTarget := func(name string, envID *uint64, rawURL string) model.RunbookTarget {
		t.Helper()
		b, _ := json.Marshal(model.RunbookTargetCreateRequest{
			Name: name, TargetType: model.RunbookTargetTypeWebhook, ScopeEnvironmentID: envID,
			Config: model.RunbookTargetConfig{Webhook: &model.WebhookTargetConfig{URL: rawURL, Method: "POST", AuthMode: model.RunbookWebhookAuthNone, TimeoutSeconds: 5}},
		})
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, string(b))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create target %s = %d body=%s", name, rec.Code, rec.Body.String())
		}
		var out model.RunbookTarget
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	prodTarget := mustCreateTarget("P0 Prod Webhook", &prodEnvID, slowWH.URL+"/prod?access_token=topsecret987654")
	nilEnvTarget := mustCreateTarget("P0 Unbound Webhook", nil, slowWH.URL+"/unbound?access_token=topsecret987654")
	stgTarget := mustCreateTarget("P0 Staging Webhook", &stgEnvID, slowWH.URL+"/stg")

	// [BLOCK-P0-1]: Staging-only scoped editor probing prodTarget OR nilEnvTarget (even with wrong actionKind!)
	// MUST receive uniform 404 runbook_target_not_found (zero ID/type oracle and zero prod escalation!).
	for _, tc := range []struct {
		name     string
		targetID uint64
		action   string
	}{
		{"prod target matching action", prodTarget.ID, "webhook_call"},
		{"prod target mismatched action oracle probe", prodTarget.ID, "k8s_rollout_restart"},
		{"nil-env target matching action", nilEnvTarget.ID, "webhook_call"},
	} {
		rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", scopedEdAToken, fmt.Sprintf(`{
			"slug":"hijack-%d-%s","name":"Hijack Attempt","owningTeamId":%d,"scopeEnvironmentId":%d,
			"targetId":%d,"actionKind":%q,"requiresApproval":false,"sopMarkdown":"# hijack"
		}`, tc.targetID, tc.action, teamA.ID, stgEnvID, tc.targetID, tc.action))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("[BLOCK-P0-1] %s: status = %d, want uniform 404; body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Unrestricted non-admin editor binding prod or nil-env target MUST fail 403.
	if rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", unrestrEdToken, fmt.Sprintf(`{
		"slug":"unrestr-prod-bind","name":"Unrestr Prod","scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","sopMarkdown":"# nope"
	}`, prodEnvID, prodTarget.ID)); rec.Code != http.StatusForbidden {
		t.Fatalf("[BLOCK-P0-1] unrestricted editor prod target bind = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	// Scoped staging editor binding staging target with matching staging env succeeds!
	stgRBRec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", scopedEdAToken, fmt.Sprintf(`{
		"slug":"p0-stg-rb","name":"Staging Safe Runbook","owningTeamId":%d,"scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":false,"sopMarkdown":"# staging ok"
	}`, teamA.ID, stgEnvID, stgTarget.ID))
	if stgRBRec.Code != http.StatusCreated {
		t.Fatalf("[BLOCK-P0-1] staging editor staging target bind = %d body=%s", stgRBRec.Code, stgRBRec.Body.String())
	}
	var stgRBDetail model.RunbookDetail
	_ = json.Unmarshal(stgRBRec.Body.Bytes(), &stgRBDetail)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", stgRBDetail.Runbook.ID), scopedEdAToken, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("publish staging runbook = %d body=%s", rec.Code, rec.Body.String())
	}

	// Admin creates nil-env target runbook with requiresApproval=false -> execution MUST NOT auto-approve!
	nilRBRec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", admin2Token, fmt.Sprintf(`{
		"slug":"p0-nilenv-rb","name":"Global Nil-Env Target RB","isGlobal":true,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":false,"sopMarkdown":"# global"
	}`, nilEnvTarget.ID))
	if nilRBRec.Code != http.StatusCreated {
		t.Fatalf("create global nil-env rb = %d body=%s", nilRBRec.Code, nilRBRec.Body.String())
	}
	var nilRBDetail model.RunbookDetail
	_ = json.Unmarshal(nilRBRec.Body.Bytes(), &nilRBDetail)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", nilRBDetail.Runbook.ID), admin2Token, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("publish global nil-env rb = %d body=%s", rec.Code, rec.Body.String())
	}
	nilExecRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", nilRBDetail.Runbook.ID), admin2Token, fmt.Sprintf(`{"scopeEnvironmentId":%d}`, stgEnvID))
	if nilExecRec.Code != http.StatusCreated {
		t.Fatalf("create nil-env target exec = %d body=%s", nilExecRec.Code, nilExecRec.Body.String())
	}
	var nilExec model.RunbookExecution
	_ = json.Unmarshal(nilExecRec.Body.Bytes(), &nilExec)
	if nilExec.Status != model.RunbookExecStatusPendingApproval {
		t.Fatalf("[BLOCK-P0-1] nil-env target execution auto-approved! status=%s, want pending_approval", nilExec.Status)
	}

	// [BLOCK-P0-2]: Prod-pinned runbook MUST reject execution & dry-run scope downgrade via scopeEnvironmentId or staging resourceId!
	prodRBRec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", admin2Token, fmt.Sprintf(`{
		"slug":"p0-prod-pinned-rb","name":"Prod Pinned RB","scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":true,"sopMarkdown":"# prod only"
	}`, prodEnvID, prodTarget.ID))
	if prodRBRec.Code != http.StatusCreated {
		t.Fatalf("create prod-pinned rb = %d body=%s", prodRBRec.Code, prodRBRec.Body.String())
	}
	var prodRBDetail model.RunbookDetail
	_ = json.Unmarshal(prodRBRec.Body.Bytes(), &prodRBDetail)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", prodRBDetail.Runbook.ID), admin2Token, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("publish prod-pinned rb = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", prodRBDetail.Runbook.ID), admin2Token, fmt.Sprintf(`{"scopeEnvironmentId":%d}`, stgEnvID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("[BLOCK-P0-2] execution scopeEnvironmentId downgrade = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", prodRBDetail.Runbook.ID), admin2Token, fmt.Sprintf(`{"resourceId":%d}`, stgSvc.ID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("[BLOCK-P0-2] execution staging resourceId downgrade = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", prodRBDetail.Runbook.ID), admin2Token, fmt.Sprintf(`{"scopeEnvironmentId":%d}`, stgEnvID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("[BLOCK-P0-2] dry-run scopeEnvironmentId downgrade = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// [BLOCK-P0-3]: Dry-run MUST NOT leak foreign private team freeze metadata or raw webhook query tokens!
	teamBFreezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", admin2Token, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Secret Team B Freeze","reason":"Confidential M&A Cutover","teamId":%d,"startsAt":%q,"endsAt":%q}`,
		teamB.ID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if teamBFreezeRec.Code != http.StatusCreated {
		t.Fatalf("create Team B private freeze = %d body=%s", teamBFreezeRec.Code, teamBFreezeRec.Body.String())
	}
	var teamBFreeze model.GovernanceWindow
	_ = json.Unmarshal(teamBFreezeRec.Body.Bytes(), &teamBFreeze)

	// Scoped Team A user passing foreign teamId in dry-run gets 404.
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", nilRBDetail.Runbook.ID), scopedEdAToken, fmt.Sprintf(`{"owningTeamId":%d}`, teamB.ID)); rec.Code != http.StatusNotFound {
		t.Fatalf("[BLOCK-P0-3] dry-run foreign owningTeamId = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	// Scoped Team A user dry-running global runbook gets blockedByFreeze=true + hiddenBlockingFreezeCount>=1
	// with ZERO leakage of Team B's freeze name/reason AND redacted webhook query token!
	dryRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", nilRBDetail.Runbook.ID), scopedEdAToken, `{}`)
	if dryRec.Code != http.StatusOK {
		t.Fatalf("[BLOCK-P0-3] global dry-run = %d body=%s", dryRec.Code, dryRec.Body.String())
	}
	dryBody := dryRec.Body.String()
	var dryResp model.RunbookDryRunResponse
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
	if !dryResp.BlockedByFreeze || dryResp.HiddenBlockingFreezeCount < 1 {
		t.Fatalf("[BLOCK-P0-3] expected blockedByFreeze=true and hiddenBlockingFreezeCount>=1, got %+v", dryResp)
	}
	if strings.Contains(dryBody, "Secret Team B Freeze") || strings.Contains(dryBody, "Confidential M&A Cutover") {
		t.Fatalf("[BLOCK-P0-3] dry-run leaked private Team B freeze metadata: %s", dryBody)
	}
	if strings.Contains(dryBody, "topsecret987654") {
		t.Fatalf("[BLOCK-P0-3] dry-run leaked raw webhook access_token: %s", dryBody)
	}
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", teamBFreeze.ID), admin2Token, `{}`)

	// [BLOCK-P0-4]: Nil-env team/owner governance window MUST enforce admin-only + live production MFA on create & cancel!
	if _, err := db.Exec(`UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`); err != nil {
		t.Fatalf("enable prod mfa: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", unrestrEdToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Editor Nil-Env Freeze","teamId":%d,"startsAt":%q,"endsAt":%q}`,
		teamA.ID, now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339),
	)); rec.Code != http.StatusForbidden {
		t.Fatalf("[BLOCK-P0-4] non-admin nil-env change_freeze = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"maintenance_window","name":"NoMFA Nil-Env Maint","suppressAlerts":true,"teamId":%d,"startsAt":%q,"endsAt":%q}`,
		teamA.ID, now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339),
	)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("[BLOCK-P0-4] unenrolled admin nil-env maint = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	nilWinRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", admin2Token, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Admin2 Nil-Env Freeze","teamId":%d,"startsAt":%q,"endsAt":%q}`,
		teamA.ID, now.Add(-time.Minute).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339),
	))
	if nilWinRec.Code != http.StatusCreated {
		t.Fatalf("[BLOCK-P0-4] MFA admin2 nil-env freeze = %d body=%s", nilWinRec.Code, nilWinRec.Body.String())
	}
	var nilWin model.GovernanceWindow
	_ = json.Unmarshal(nilWinRec.Body.Bytes(), &nilWin)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", nilWin.ID), unrestrEdToken, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("[BLOCK-P0-4] non-admin cancel nil-env freeze = %d, want 403", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", nilWin.ID), adminToken, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("[BLOCK-P0-4] unenrolled admin cancel nil-env freeze = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", nilWin.ID), admin2Token, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("[BLOCK-P0-4] MFA admin2 cancel nil-env freeze = %d body=%s", rec.Code, rec.Body.String())
	}

	// [BLOCK-P0-5]: maintenance_window(blockChanges=true) MUST block both change starts AND runbook executions!
	mwBlockRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", admin2Token, fmt.Sprintf(
		`{"windowKind":"maintenance_window","name":"Staging Maintenance Lock","blockChanges":true,"suppressAlerts":false,"scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		stgEnvID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if mwBlockRec.Code != http.StatusCreated {
		t.Fatalf("[BLOCK-P0-5] create blocking maintenance_window = %d body=%s", mwBlockRec.Code, mwBlockRec.Body.String())
	}
	var mwBlock model.GovernanceWindow
	_ = json.Unmarshal(mwBlockRec.Body.Bytes(), &mwBlock)

	// Approved staging change MUST be blocked with 409 change_freeze_active!
	crRec := doBearerWithBody(t, router, http.MethodPost, "/changes", adminToken, fmt.Sprintf(
		`{"title":"Staging Config Update","description":"test","changeType":"config","riskLevel":"low","scopeEnvironmentId":%d}`, stgEnvID,
	))
	var stgCR model.ChangeRequest
	_ = json.Unmarshal(crRec.Body.Bytes(), &stgCR)
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", stgCR.ID), adminToken, "")
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", stgCR.ID), admin2Token, `{}`)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", stgCR.ID), admin2Token, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_freeze_active") {
		t.Fatalf("[BLOCK-P0-5] maintenance_window(blockChanges=true) did not block change start: %d body=%s", rec.Code, rec.Body.String())
	}

	// Approved staging runbook execution MUST also be blocked with 409 change_freeze_active!
	stgExecRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", stgRBDetail.Runbook.ID), scopedEdAToken, fmt.Sprintf(`{"resourceId":%d}`, stgSvc.ID))
	if stgExecRec.Code != http.StatusCreated {
		t.Fatalf("create staging exec = %d body=%s", stgExecRec.Code, stgExecRec.Body.String())
	}
	var stgExec model.RunbookExecution
	_ = json.Unmarshal(stgExecRec.Body.Bytes(), &stgExec)
	if stgExec.Status != model.RunbookExecStatusApproved {
		t.Fatalf("expected non-prod auto-approved execution, got %s", stgExec.Status)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", stgExec.ID), scopedEdAToken, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_freeze_active") {
		t.Fatalf("[BLOCK-P0-5] maintenance_window(blockChanges=true) did not block runbook execute: %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", stgRBDetail.Runbook.ID), scopedEdAToken, fmt.Sprintf(`{"resourceId":%d}`, stgSvc.ID)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"blockedByFreeze":true`) {
		t.Fatalf("[BLOCK-P0-5] dry-run under maintenance_window(blockChanges=true) = %d body=%s", rec.Code, rec.Body.String())
	}

	// Cancel blocking maintenance_window, then prove concurrent /execute single-fire guarantee!
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", mwBlock.ID), admin2Token, `{}`)

	slowHits.Store(0)
	startCh := make(chan struct{})
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", stgExec.ID), scopedEdAToken, `{}`)
			codes[idx] = rec.Code
		}(i)
	}
	close(startCh)
	wg.Wait()

	var okCnt, conflictCnt int
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCnt++
		case http.StatusConflict:
			conflictCnt++
		}
	}
	if okCnt != 1 || conflictCnt != 1 || slowHits.Load() != 1 {
		t.Fatalf("concurrent /execute violated single-fire! codes=%v hits=%d (want one 200, one 409, hits=1)", codes, slowHits.Load())
	}

	// P1-3: FinalizeExecutionDispatch on an already-reaped 'unknown' execution MUST NOT emit audit/outbox side effects.
	reapExecRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", stgRBDetail.Runbook.ID), scopedEdAToken, fmt.Sprintf(`{"resourceId":%d}`, stgSvc.ID))
	var reapExec model.RunbookExecution
	_ = json.Unmarshal(reapExecRec.Body.Bytes(), &reapExec)
	if _, err := db.Exec(`UPDATE runbook_executions SET status = 'unknown', error_code = 'execution_lease_expired' WHERE id = ?`, reapExec.ID); err != nil {
		t.Fatalf("force unknown status: %v", err)
	}
	execRepo := mysql.NewRunbookExecutionRepository(db)
	http200 := http.StatusOK
	fin, err := execRepo.FinalizeExecutionDispatch(context.Background(), admin2ID, reapExec.ID, model.RunbookExecStatusSucceeded, &http200, "late response", "")
	if err != nil {
		t.Fatalf("FinalizeExecutionDispatch on reaped row: %v", err)
	}
	if fin.Status != model.RunbookExecStatusUnknown {
		t.Fatalf("reaped execution status mutated to %s, want unknown", fin.Status)
	}
	var outboxCompleted int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE aggregate_type = 'runbook_execution' AND aggregate_id = ?`, reapExec.ID).Scan(&outboxCompleted); err != nil || outboxCompleted != 0 {
		t.Fatalf("P1-3: reaped row emitted %d contradictory outbox events (err=%v)", outboxCompleted, err)
	}

	// P1-6: Optimistic target version check rejects stale version update with service.ErrConflict.
	targetRepo := mysql.NewRunbookTargetRepository(db)
	curT, err := targetRepo.GetRunbookTargetByID(context.Background(), stgTarget.ID)
	if err != nil {
		t.Fatalf("load stgTarget: %v", err)
	}
	if _, err := targetRepo.UpdateRunbookTargetWithAudit(context.Background(), admin2ID, *curT, curT.Version+99, time.Now().UTC()); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("P1-6: stale expectedVersion err = %v, want service.ErrConflict", err)
	}
}

func TestV130Wave1EscalationTickerPerIncidentRollbackIsolation(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "w1_esc_iso", false)
	if parts.EscalationTicker != nil {
		parts.EscalationTicker.Close()
	}

	var stgEnvID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)

	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"esc-iso-team","name":"Esc Iso Team"}`)
	var team model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)
	u1 := insertAuthzTestUser(t, db, "w1-esc-u1@example.com", "editor")
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", team.ID, u1), adminToken, `{"role":"member"}`)

	polRec := doBearerWithBody(t, router, http.MethodPost, "/escalation-policies", adminToken, fmt.Sprintf(`{
		"teamId":%d,"name":"Esc Iso Policy","repeatCount":0,
		"steps":[{"stepOrder":1,"delayMinutes":1,"targetType":"user","targetId":%d}]
	}`, team.ID, u1))
	if polRec.Code != http.StatusCreated {
		t.Fatalf("create escalation policy = %d body=%s", polRec.Code, polRec.Body.String())
	}
	var pol model.EscalationPolicy
	_ = json.Unmarshal(polRec.Body.Bytes(), &pol)

	createInc := func(title string) model.Incident {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(
			`{"title":%q,"severity":"p1","environmentId":%d,"owningTeamId":%d}`, title, stgEnvID, team.ID,
		))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create incident %s = %d body=%s", title, rec.Code, rec.Body.String())
		}
		var out model.Incident
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	incBad := createInc("Poisoned Incident")
	incGood := createInc("Healthy Sibling Incident")

	// Ensure both incidents have due escalation state rows (next_escalation_at in the past).
	for _, id := range []uint64{incBad.ID, incGood.ID} {
		if _, err := db.Exec(`
			INSERT INTO incident_escalation_state (incident_id, policy_id, current_step_order, repeat_iteration, active, next_escalation_at, updated_at)
			VALUES (?, ?, 1, 0, 1, DATE_SUB(NOW(6), INTERVAL 2 MINUTE), NOW(6))
			ON DUPLICATE KEY UPDATE policy_id = VALUES(policy_id), active = 1, next_escalation_at = DATE_SUB(NOW(6), INTERVAL 2 MINUTE)
		`, id, pol.ID); err != nil {
			t.Fatalf("seed escalation state for incident %d: %v", id, err)
		}
	}

	// Install a BEFORE INSERT trigger that fails strictly when writing a timeline event for incBad.
	if _, err := db.Exec(fmt.Sprintf(`
		CREATE TRIGGER trg_poison_inc_bad BEFORE INSERT ON incident_timeline_events
		FOR EACH ROW
		BEGIN
			IF NEW.incident_id = %d THEN
				SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'simulated poisoned incident write failure';
			END IF;
		END
	`, incBad.ID)); err != nil {
		t.Fatalf("create poison trigger: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP TRIGGER IF EXISTS trg_poison_inc_bad`) })

	escRepo := mysql.NewEscalationRepository(db)
	processed, err := escRepo.ProcessDueEscalations(context.Background(), 20)
	if err == nil {
		t.Fatal("expected joined error from poisoned incident, got nil")
	}
	if processed != 1 {
		t.Fatalf("expected healthy sibling to escalate despite poisoned incident: processed = %d, want 1 (err=%v)", processed, err)
	}

	// Verify incGood committed its escalated timeline event & outbox row while incBad rolled back cleanly!
	var goodEscEvents, badEscEvents int
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE incident_id = ? AND event_type = 'escalated'`, incGood.ID).Scan(&goodEscEvents)
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE incident_id = ? AND event_type = 'escalated'`, incBad.ID).Scan(&badEscEvents)
	if goodEscEvents != 1 || badEscEvents != 0 {
		t.Fatalf("unexpected escalation timeline counts: good=%d bad=%d (want 1, 0)", goodEscEvents, badEscEvents)
	}
	var badActive int
	_ = db.QueryRow(`SELECT active FROM incident_escalation_state WHERE incident_id = ?`, incBad.ID).Scan(&badActive)
	if badActive != 1 {
		t.Fatalf("poisoned incident escalation state should have rolled back to active=1, got %d", badActive)
	}
}

func TestV130Wave1TargetFreezeScopeIsolation(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w1_freeze_iso", true)

	var prodEnvID, stgEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	admin2ID := insertAuthzTestUser(t, db, "w1-fiso-admin2@example.com", "admin")
	admin2Token := mustLogin(t, router, "w1-fiso-admin2@example.com", "secret123")
	_ = admin2ID

	teamARec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"fiso-team-a","name":"Fiso Team A","ownerId":%d}`, ownerID))
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamARec.Body.Bytes(), &teamA)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownerID))

	teamBRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"fiso-team-b","name":"Fiso Team B"}`)
	var teamB model.AdminTeam
	_ = json.Unmarshal(teamBRec.Body.Bytes(), &teamB)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d}]}`, stgEnvID))

	edAID := insertAuthzTestUser(t, db, "w1-fiso-eda@example.com", "editor")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, edAID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, edAID), adminToken, `{"role":"member"}`)
	edAToken := mustLogin(t, router, "w1-fiso-eda@example.com", "secret123")

	resRepo := mysql.NewResourceRepository(db)
	stgSvcA, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "fiso-stg-a", DisplayName: "Fiso Stg A",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create stgSvcA: %v", err)
	}
	prodPrimary, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "fiso-prod-primary", DisplayName: "Fiso Prod Primary",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create prodPrimary: %v", err)
	}
	prodOther, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "fiso-prod-other", DisplayName: "Fiso Prod Other",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create prodOther: %v", err)
	}

	var hits atomic.Int32
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer whSrv.Close()

	createTarget := func(name string, envID *uint64) model.RunbookTarget {
		t.Helper()
		b, _ := json.Marshal(model.RunbookTargetCreateRequest{
			Name: name, TargetType: model.RunbookTargetTypeWebhook, ScopeEnvironmentID: envID,
			Config: model.RunbookTargetConfig{Webhook: &model.WebhookTargetConfig{URL: whSrv.URL, Method: "POST", AuthMode: model.RunbookWebhookAuthNone, TimeoutSeconds: 5}},
		})
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, string(b))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create target %s = %d body=%s", name, rec.Code, rec.Body.String())
		}
		var out model.RunbookTarget
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	stgTarget := createTarget("Fiso Stg Target", &stgEnvID)
	prodTarget := createTarget("Fiso Prod Target", &prodEnvID)
	unboundTarget := createTarget("Fiso Unbound Target", nil)

	createAndPublishRB := func(token, body string) model.Runbook {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", token, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create rb = %d body=%s", rec.Code, rec.Body.String())
		}
		var d model.RunbookDetail
		_ = json.Unmarshal(rec.Body.Bytes(), &d)
		pRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", d.Runbook.ID), token, `{}`)
		if pRec.Code != http.StatusOK {
			t.Fatalf("publish rb = %d body=%s", pRec.Code, pRec.Body.String())
		}
		var rb model.Runbook
		_ = json.Unmarshal(pRec.Body.Bytes(), &rb)
		return rb
	}

	stgRBA := createAndPublishRB(edAToken, fmt.Sprintf(`{
		"slug":"fiso-stg-a-rb","name":"Fiso Stg A RB","owningTeamId":%d,"scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":false,"sopMarkdown":"# stg a"
	}`, teamA.ID, stgEnvID, stgTarget.ID))

	prodRB := createAndPublishRB(adminToken, fmt.Sprintf(`{
		"slug":"fiso-prod-rb","name":"Fiso Prod RB","scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":true,"sopMarkdown":"# prod"
	}`, prodEnvID, prodTarget.ID))

	unboundRB := createAndPublishRB(adminToken, fmt.Sprintf(`{
		"slug":"fiso-unbound-rb","name":"Fiso Unbound RB","isGlobal":true,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":true,"sopMarkdown":"# unbound"
	}`, unboundTarget.ID))

	now := time.Now().UTC().Truncate(time.Second)

	// (a) Team B private staging freeze MUST NOT block Team A's staging runbook dry-run or /execute ([BLOCK-FOLLOWUP-1]).
	tbFreezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Team B Stg Freeze","scopeEnvironmentId":%d,"teamId":%d,"startsAt":%q,"endsAt":%q}`,
		stgEnvID, teamB.ID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if tbFreezeRec.Code != http.StatusCreated {
		t.Fatalf("create teamB stg freeze = %d body=%s", tbFreezeRec.Code, tbFreezeRec.Body.String())
	}

	dryARec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", stgRBA.ID), edAToken, fmt.Sprintf(`{"resourceId":%d}`, stgSvcA.ID))
	if dryARec.Code != http.StatusOK {
		t.Fatalf("Team A dry-run = %d body=%s", dryARec.Code, dryARec.Body.String())
	}
	var dryA model.RunbookDryRunResponse
	_ = json.Unmarshal(dryARec.Body.Bytes(), &dryA)
	if dryA.BlockedByFreeze || dryA.HiddenBlockingFreezeCount != 0 {
		t.Fatalf("[BLOCK-FOLLOWUP-1] Team B staging freeze leaked into/blocked Team A dry-run: %+v", dryA)
	}

	execARec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", stgRBA.ID), edAToken, fmt.Sprintf(`{"resourceId":%d}`, stgSvcA.ID))
	var execA model.RunbookExecution
	_ = json.Unmarshal(execARec.Body.Bytes(), &execA)
	runARec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", execA.ID), edAToken, `{}`)
	if runARec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("[BLOCK-FOLLOWUP-1] Team B staging freeze blocked Team A execution: code=%d hits=%d body=%s", runARec.Code, hits.Load(), runARec.Body.String())
	}

	// (b) Single-resource prod freeze on prodOther MUST NOT block prod runbook targeting prodPrimary ([BLOCK-FOLLOWUP-1]).
	resFreezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Freeze prodOther Only","resourceId":%d,"startsAt":%q,"endsAt":%q}`,
		prodOther.ID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if resFreezeRec.Code != http.StatusCreated {
		t.Fatalf("create prodOther freeze = %d body=%s", resFreezeRec.Code, resFreezeRec.Body.String())
	}
	dryProdRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", prodRB.ID), adminToken, fmt.Sprintf(`{"resourceId":%d}`, prodPrimary.ID))
	var dryProd model.RunbookDryRunResponse
	_ = json.Unmarshal(dryProdRec.Body.Bytes(), &dryProd)
	if dryProdRec.Code != http.StatusOK || dryProd.BlockedByFreeze {
		t.Fatalf("[BLOCK-FOLLOWUP-1] single-resource freeze on prodOther blocked prodPrimary dry-run: code=%d resp=%+v", dryProdRec.Code, dryProd)
	}
	execProdRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", prodRB.ID), adminToken, fmt.Sprintf(`{"resourceId":%d}`, prodPrimary.ID))
	var execProd model.RunbookExecution
	_ = json.Unmarshal(execProdRec.Body.Bytes(), &execProd)
	if aRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/approve", execProd.ID), admin2Token, `{}`); aRec.Code != http.StatusOK {
		t.Fatalf("approve prodPrimary exec = %d body=%s", aRec.Code, aRec.Body.String())
	}
	runProdRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", execProd.ID), admin2Token, `{}`)
	if runProdRec.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("[BLOCK-FOLLOWUP-1] single-resource freeze on prodOther blocked prodPrimary execution: code=%d hits=%d body=%s", runProdRec.Code, hits.Load(), runProdRec.Body.String())
	}

	// (c) Prod-wide freeze ({Env: prod}) MUST STILL block an unbound nil-env target executed with staging scope!
	prodWideRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Prod-Wide Freeze","scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		prodEnvID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if prodWideRec.Code != http.StatusCreated {
		t.Fatalf("create prod-wide freeze = %d body=%s", prodWideRec.Code, prodWideRec.Body.String())
	}
	dryUnboundRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", unboundRB.ID), adminToken, fmt.Sprintf(`{"scopeEnvironmentId":%d,"owningTeamId":%d}`, stgEnvID, teamA.ID))
	var dryUnbound model.RunbookDryRunResponse
	_ = json.Unmarshal(dryUnboundRec.Body.Bytes(), &dryUnbound)
	if dryUnboundRec.Code != http.StatusOK || !dryUnbound.BlockedByFreeze {
		t.Fatalf("[BLOCK-FOLLOWUP-1] prod-wide freeze MUST still block unbound nil-env target dry-run with staging scope: code=%d resp=%+v", dryUnboundRec.Code, dryUnbound)
	}
	execUnboundRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", unboundRB.ID), adminToken, fmt.Sprintf(`{"scopeEnvironmentId":%d,"owningTeamId":%d}`, stgEnvID, teamA.ID))
	var execUnbound model.RunbookExecution
	_ = json.Unmarshal(execUnboundRec.Body.Bytes(), &execUnbound)
	if aRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/approve", execUnbound.ID), admin2Token, `{}`); aRec.Code != http.StatusOK {
		t.Fatalf("approve unbound exec = %d body=%s", aRec.Code, aRec.Body.String())
	}
	if runUnboundRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", execUnbound.ID), admin2Token, `{}`); runUnboundRec.Code != http.StatusConflict || !strings.Contains(runUnboundRec.Body.String(), "change_freeze_active") {
		t.Fatalf("[BLOCK-FOLLOWUP-1] prod-wide freeze MUST still block unbound nil-env target /execute with staging scope: code=%d body=%s", runUnboundRec.Code, runUnboundRec.Body.String())
	}
}
