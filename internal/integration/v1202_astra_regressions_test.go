//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/version"
	"github.com/fan/controlhub/internal/webhook"
)

func setupV1202AstraTestServer(t *testing.T, dbPrefix string) (*sql.DB, http.Handler, serverboot.Parts) {
	t.Helper()
	db := setupIsolatedV160DB(t, dbPrefix)
	cfg := config.Config{
		JWTSecret:      "v1202-astra-regression-jwt-secret-0123456789abcdef",
		BuildVersion:   version.Bare(),
		MetricsEnabled: false,
		Scheduler:      config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	return db, api.NewRouter(deps), parts
}

func seedV1202DBResource(t *testing.T, db *sql.DB, name, displayName, engine string, envID, ownerID uint64, host string, port int) uint64 {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	res := mustExecResult(t, db, `
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_instance', ?, ?, ?, ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, engine, name, displayName, envID, ownerID, now, now)
	id64, _ := res.LastInsertId()
	id := uint64(id64)
	mustExec(t, db, `
		INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
		VALUES (?, ?, '8.0', ?, ?, 'primary', '{}')
	`, id, engine, host, port)
	return id
}

func seedV1202ScopedTeam(t *testing.T, db *sql.DB, slug, name string, envID uint64, ownerID *uint64, members ...uint64) uint64 {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	res := mustExecResult(t, db, `INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES (?, ?, '', ?, ?)`, slug, name, now, now)
	tid64, _ := res.LastInsertId()
	tid := uint64(tid64)
	if ownerID != nil {
		mustExec(t, db, `INSERT INTO team_scopes (team_id, environment_id, owner_id, created_at) VALUES (?, ?, ?, ?)`, tid, envID, *ownerID, now)
	} else {
		mustExec(t, db, `INSERT INTO team_scopes (team_id, environment_id, owner_id, created_at) VALUES (?, ?, NULL, ?)`, tid, envID, now)
	}
	for _, uid := range members {
		mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', ?)`, tid, uid, now)
	}
	return tid
}

func lookupEnvAndOwnerIDs(t *testing.T, db *sql.DB) (prodEnvID, stgEnvID, ownerID uint64) {
	t.Helper()
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	return prodEnvID, stgEnvID, ownerID
}

// TestV1202AstraRegressions_P1_1_DraftRebindingAndSubmitTargetGuard verifies
// P1-1: drafts with attached SQL prechecks reject resourceId reassignment,
// clearResourceId, and cross-environment scope changes (409), unauthorized
// targets still return 404, and submission rejects mismatched targetResourceId.
func TestV1202AstraRegressions_P1_1_DraftRebindingAndSubmitTargetGuard(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_1")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)

	stgResA := seedV1202DBResource(t, db, "p11-stg-a", "Staging DB A", "mysql", stgEnvID, ownerID, "10.0.1.11", 3306)
	stgResB := seedV1202DBResource(t, db, "p11-stg-b", "Staging DB B", "mysql", stgEnvID, ownerID, "10.0.1.12", 3306)
	prodRes := seedV1202DBResource(t, db, "p11-prod-a", "Prod DB A", "mysql", prodEnvID, ownerID, "10.0.2.11", 3306)

	_ = seedV160W2UserWithAccessMode(t, db, "p11-admin@example.com", "Admin", "admin", "global")
	stgEditorID := seedV160W2UserWithAccessMode(t, db, "p11-stg-ed@example.com", "Staging Editor", "editor", "scoped")
	seedV1202ScopedTeam(t, db, "p11-stg-team", "P11 Staging Team", stgEnvID, &ownerID, stgEditorID)

	adminTok := mustLogin(t, router, "p11-admin@example.com", "secret123")
	stgEditorTok := mustLogin(t, router, "p11-stg-ed@example.com", "secret123")

	// 1. Draft WITHOUT precheck CAN freely change and clear resourceId.
	createEmpty := doBearerWithBody(t, router, http.MethodPost, "/changes", stgEditorTok, fmt.Sprintf(`{
		"title":"Unbound draft","description":"desc","changeType":"database_dml","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d
	}`, stgResA, stgEnvID, ownerID))
	if createEmpty.Code != http.StatusCreated {
		t.Fatalf("create unbound draft = %d body=%s", createEmpty.Code, createEmpty.Body.String())
	}
	var emptyChg model.ChangeRequest
	_ = json.Unmarshal(createEmpty.Body.Bytes(), &emptyChg)
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", emptyChg.ID), stgEditorTok, fmt.Sprintf(`{"resourceId":%d}`, stgResB)); rec.Code != http.StatusOK {
		t.Fatalf("patch resourceId on draft without precheck = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", emptyChg.ID), stgEditorTok, `{"clearResourceId":true}`); rec.Code != http.StatusOK {
		t.Fatalf("clearResourceId on draft without precheck = %d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// 2. Draft WITH attached SQL precheck MUST reject resourceId swap (409), clearResourceId (409),
	//    and return 404 for an unauthorized out-of-scope target.
	createBound := doBearerWithBody(t, router, http.MethodPost, "/changes", stgEditorTok, fmt.Sprintf(`{
		"title":"Bound DML draft","description":"desc","changeType":"database_dml","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":"UPDATE orders SET status = 'done' WHERE id = 1 LIMIT 1"}
	}`, stgResA, stgEnvID, ownerID))
	if createBound.Code != http.StatusCreated {
		t.Fatalf("create bound draft = %d body=%s", createBound.Code, createBound.Body.String())
	}
	var boundChg model.ChangeRequest
	_ = json.Unmarshal(createBound.Body.Bytes(), &boundChg)

	// Unauthorized prod resource -> 404 (not 409!).
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", boundChg.ID), stgEditorTok, fmt.Sprintf(`{"resourceId":%d}`, prodRes)); rec.Code != http.StatusNotFound {
		t.Fatalf("patch to unauthorized resource = %d body=%s, want 404", rec.Code, rec.Body.String())
	}
	// Authorized different staging resource -> 409 change_invalid_transition!
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", boundChg.ID), stgEditorTok, fmt.Sprintf(`{"resourceId":%d}`, stgResB)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("patch resourceId with precheck = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}
	// Clearing resourceId with precheck -> 409 change_invalid_transition!
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", boundChg.ID), stgEditorTok, `{"clearResourceId":true}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("clearResourceId with precheck = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}

	// 3. Prod-to-staging edit on a prod draft with attached precheck MUST also return 409.
	createProd := doBearerWithBody(t, router, http.MethodPost, "/changes", adminTok, fmt.Sprintf(`{
		"title":"Prod SQL draft","description":"desc","changeType":"database_ddl","riskLevel":"high",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":"ALTER TABLE secret_prod ADD COLUMN flag TINYINT NOT NULL DEFAULT 0"}
	}`, prodRes, prodEnvID, ownerID))
	if createProd.Code != http.StatusCreated {
		t.Fatalf("create prod draft = %d body=%s", createProd.Code, createProd.Body.String())
	}
	var prodChg model.ChangeRequest
	_ = json.Unmarshal(createProd.Body.Bytes(), &prodChg)
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", prodChg.ID), adminTok, fmt.Sprintf(`{"resourceId":%d}`, stgResA)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("prod-to-staging patch with precheck = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}

	// 4. Defense-in-depth in SubmitChangeRequestWithAudit: mismatched target_resource_id is rejected on submit!
	mustExec(t, db, `UPDATE change_requests SET resource_id = ? WHERE id = ?`, stgResB, boundChg.ID)
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", boundChg.ID), stgEditorTok); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("submit with mismatched precheck targetResourceId = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}
	// Restoring matching resource_id allows submission to succeed cleanly.
	mustExec(t, db, `UPDATE change_requests SET resource_id = ? WHERE id = ?`, stgResA, boundChg.ID)
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", boundChg.ID), stgEditorTok); rec.Code != http.StatusOK {
		t.Fatalf("submit with matching precheck targetResourceId = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
}

// TestV1202AstraRegressions_P1_2_ProductionMFARedactionOnEmbeddedSQL verifies
// P1-2: when require_mfa_for_production_access is enabled, unenrolled callers
// denied GET /changes/{id}/sql-prechecks cannot see production SQL text or
// preview in GET /changes/{id} or GET /changes, while change metadata remains
// readable and MFA-enrolled callers receive full SQL.
func TestV1202AstraRegressions_P1_2_ProductionMFARedactionOnEmbeddedSQL(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_2")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	prodRes := seedV1202DBResource(t, db, "p12-prod-db", "Prod DB", "mysql", prodEnvID, ownerID, "10.0.2.20", 3306)
	stgRes := seedV1202DBResource(t, db, "p12-stg-db", "Staging DB", "mysql", stgEnvID, ownerID, "10.0.1.20", 3306)

	adminMFAID := seedV160W2UserWithAccessMode(t, db, "p12-admin-mfa@example.com", "Admin MFA", "admin", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "p12-viewer-nomfa@example.com", "Viewer NoMFA", "viewer", "global")

	adminTok := mustLogin(t, router, "p12-admin-mfa@example.com", "secret123")
	viewerTok := mustLogin(t, router, "p12-viewer-nomfa@example.com", "secret123")

	now := time.Now().UTC().Truncate(time.Microsecond)
	mustExec(t, db, `
		INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, updated_at)
		VALUES (?, 'cv1.k1.dummy-enrolled', 1, ?, ?, ?)
	`, adminMFAID, now, now, now)
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)

	const prodSQL = "ALTER TABLE payroll_secrets ADD COLUMN bonus_cap BIGINT NOT NULL DEFAULT 0"
	const stgSQL = "ALTER TABLE staging_orders ADD COLUMN note VARCHAR(64) NULL"

	recProd := doBearerWithBody(t, router, http.MethodPost, "/changes", adminTok, fmt.Sprintf(`{
		"title":"Prod Payroll DDL","description":"desc","changeType":"database_ddl","riskLevel":"high",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":%q}
	}`, prodRes, prodEnvID, ownerID, prodSQL))
	if recProd.Code != http.StatusCreated {
		t.Fatalf("create prod change = %d body=%s", recProd.Code, recProd.Body.String())
	}
	var prodChg model.ChangeRequest
	_ = json.Unmarshal(recProd.Body.Bytes(), &prodChg)

	recStg := doBearerWithBody(t, router, http.MethodPost, "/changes", adminTok, fmt.Sprintf(`{
		"title":"Staging Orders DDL","description":"desc","changeType":"database_ddl","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":%q}
	}`, stgRes, stgEnvID, ownerID, stgSQL))
	if recStg.Code != http.StatusCreated {
		t.Fatalf("create staging change = %d body=%s", recStg.Code, recStg.Body.String())
	}
	var stgChg model.ChangeRequest
	_ = json.Unmarshal(recStg.Body.Bytes(), &stgChg)

	// 1. Precheck list is denied (403 mfa_enrollment_required) for unenrolled viewer.
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks", prodChg.ID), viewerTok); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer prod precheck list = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	// 2. Change detail returns 200 with metadata readable, but ZERO production SQL bytes!
	detRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", prodChg.ID), viewerTok)
	if detRec.Code != http.StatusOK {
		t.Fatalf("viewer prod change detail = %d, want 200; body=%s", detRec.Code, detRec.Body.String())
	}
	if strings.Contains(detRec.Body.String(), "payroll_secrets") {
		t.Fatalf("prod SQL leaked in GET /changes/{id} for unenrolled caller: %s", detRec.Body.String())
	}
	var det model.ChangeRequest
	_ = json.Unmarshal(detRec.Body.Bytes(), &det)
	if det.LatestSQLPrecheck == nil || det.LatestSQLPrecheck.SQLText != "" || det.LatestSQLPrecheck.SQLPreview != "" {
		t.Fatalf("expected redacted prod SQL summary, got %+v", det.LatestSQLPrecheck)
	}

	// 3. Change list redacts prod SQL preview while preserving staging SQL preview!
	listRec := doBearer(t, router, http.MethodGet, "/changes", viewerTok)
	if listRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /changes = %d body=%s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "payroll_secrets") {
		t.Fatalf("prod SQL leaked in GET /changes list for unenrolled caller: %s", listRec.Body.String())
	}
	if !strings.Contains(listRec.Body.String(), "staging_orders") {
		t.Fatalf("staging SQL preview should remain visible in GET /changes: %s", listRec.Body.String())
	}

	// 4. MFA-enrolled admin receives full prod SQL in GET /changes/{id} and preview in GET /changes.
	adminDetRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", prodChg.ID), adminTok)
	if adminDetRec.Code != http.StatusOK || !strings.Contains(adminDetRec.Body.String(), "payroll_secrets") {
		t.Fatalf("MFA-enrolled admin should see prod SQL in GET /changes/{id}: %d %s", adminDetRec.Code, adminDetRec.Body.String())
	}
	var adminDet model.ChangeRequest
	_ = json.Unmarshal(adminDetRec.Body.Bytes(), &adminDet)
	if adminDet.LatestSQLPrecheck == nil || adminDet.LatestSQLPrecheck.SQLText != prodSQL || adminDet.LatestSQLPrecheck.SQLPreview == "" {
		t.Fatalf("expected full prod SQL for MFA admin, got %+v", adminDet.LatestSQLPrecheck)
	}
}

// TestV1202AstraRegressions_P1_3_IMCardVersionBindingAfterWithdrawResubmit
// verifies P1-3: outbox + interactive cards bind the exact submission version,
// so withdrawing, revising, and resubmitting rejects prior IM cards while
// allowing the current submission version card.
func TestV1202AstraRegressions_P1_3_IMCardVersionBindingAfterWithdrawResubmit(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_3")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	stgRes := seedV1202DBResource(t, db, "p13-stg-db", "Staging DB", "mysql", stgEnvID, ownerID, "10.0.1.30", 3306)

	_ = seedV160W2UserWithAccessMode(t, db, "p13-req@example.com", "Requester", "editor", "global")
	revID := seedV160W2UserWithAccessMode(t, db, "p13-rev@example.com", "Reviewer", "editor", "global")
	reqTok := mustLogin(t, router, "p13-req@example.com", "secret123")

	createRec := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"Initial DML","description":"desc","changeType":"database_dml","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":"UPDATE orders SET status = 'v1' WHERE id = 1 LIMIT 1"}
	}`, stgRes, stgEnvID, ownerID))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create change = %d body=%s", createRec.Code, createRec.Body.String())
	}
	var chg model.ChangeRequest
	_ = json.Unmarshal(createRec.Body.Bytes(), &chg)

	// 1. First submit -> version v1; outbox event embeds entityVersion=v1 and IM card renders it.
	sub1Rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chg.ID), reqTok)
	if sub1Rec.Code != http.StatusOK {
		t.Fatalf("first submit = %d body=%s", sub1Rec.Code, sub1Rec.Body.String())
	}
	var sub1 model.ChangeRequest
	_ = json.Unmarshal(sub1Rec.Body.Bytes(), &sub1)
	v1 := sub1.Version

	var rawOutbox string
	if err := db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE aggregate_id = ? AND event_type = 'change.submitted' ORDER BY id DESC LIMIT 1`, chg.ID).Scan(&rawOutbox); err != nil {
		t.Fatalf("lookup change.submitted outbox: %v", err)
	}
	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(rawOutbox), &ev); err != nil {
		t.Fatalf("unmarshal outbox payload: %v", err)
	}
	cardBytes, err := webhook.FormatPayload(model.WebhookPayloadFormatWeCom, "dlv-v1", ev)
	if err != nil {
		t.Fatalf("FormatPayload(wecom): %v", err)
	}
	wantKey := fmt.Sprintf("ch:change_request:%d:%d:approve", chg.ID, v1)
	if !strings.Contains(string(cardBytes), wantKey) {
		t.Fatalf("expected WeCom card to contain %q, got %s", wantKey, string(cardBytes))
	}

	// 2. Withdraw -> revise title + attach new SQL -> resubmit (version v2 > v1).
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/withdraw", chg.ID), reqTok); rec.Code != http.StatusOK {
		t.Fatalf("withdraw = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", chg.ID), reqTok, `{"title":"Revised DML v2"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch title = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", chg.ID), reqTok, `{"engine":"mysql","sql":"UPDATE orders SET status = 'v2' WHERE id = 2 LIMIT 1"}`); rec.Code != http.StatusCreated {
		t.Fatalf("attach revised precheck = %d body=%s", rec.Code, rec.Body.String())
	}
	sub2Rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chg.ID), reqTok)
	if sub2Rec.Code != http.StatusOK {
		t.Fatalf("second submit = %d body=%s", sub2Rec.Code, sub2Rec.Body.String())
	}
	var sub2 model.ChangeRequest
	_ = json.Unmarshal(sub2Rec.Body.Bytes(), &sub2)
	v2 := sub2.Version
	if v2 <= v1 {
		t.Fatalf("expected version to advance across withdraw+resubmit, got v1=%d v2=%d", v1, v2)
	}

	// 3. Stale card carrying v1 MUST be rejected with ErrChangeSpecChanged and leave change pending_approval!
	imRepo := mysql.NewIMApprovalRepository(db)
	reviewer := service.AuthenticatedUser{ID: revID, Role: "editor"}
	auditCtx := service.IMApprovalAuditContext{Provider: "slack", CallbackConfigID: 1, ExternalUserIDHash: strings.Repeat("a", 32)}
	if _, err := imRepo.ProcessIMChangeDecision(context.Background(), reviewer, chg.ID, v1, model.IMCallbackActionApprove, "", auditCtx, time.Now().UTC()); !errors.Is(err, service.ErrChangeSpecChanged) {
		t.Fatalf("stale IM card (v1=%d vs cur=%d) err = %v, want ErrChangeSpecChanged", v1, v2, err)
	}
	var curStatus string
	if err := db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, chg.ID).Scan(&curStatus); err != nil {
		t.Fatalf("check status after stale card: %v", err)
	}
	if curStatus != model.ChangeStatusPendingApproval {
		t.Fatalf("stale IM card mutated status to %q, want pending_approval", curStatus)
	}

	// 4. Current card carrying v2 succeeds!
	outcome, err := imRepo.ProcessIMChangeDecision(context.Background(), reviewer, chg.ID, v2, model.IMCallbackActionApprove, "", auditCtx, time.Now().UTC())
	if err != nil || outcome != model.ChangeStatusApproved {
		t.Fatalf("current IM card (v2=%d) = (%q, %v), want (approved, nil)", v2, outcome, err)
	}
}

// TestV1202AstraRegressions_P1_4_RunbookExecutionLiveResourceScope verifies
// P1-4: after a resource moves outside an editor's live AccessScope, historical
// runbook execution list/detail remain visible (200) while concealing both
// resourceName and resourceDisplayName.
func TestV1202AstraRegressions_P1_4_RunbookExecutionLiveResourceScope(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_4")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	resID := seedV1202DBResource(t, db, "p14-moving-db", "P14 Moving Staging DB", "mysql", stgEnvID, ownerID, "10.0.1.40", 3306)

	_ = seedV160W2UserWithAccessMode(t, db, "p14-admin@example.com", "Admin", "admin", "global")
	stgEditorID := seedV160W2UserWithAccessMode(t, db, "p14-stg-ed@example.com", "Scoped Editor", "editor", "scoped")
	seedV1202ScopedTeam(t, db, "p14-stg-team", "P14 Staging Team", stgEnvID, &ownerID, stgEditorID)

	adminTok := mustLogin(t, router, "p14-admin@example.com", "secret123")
	stgTok := mustLogin(t, router, "p14-stg-ed@example.com", "secret123")

	// Create and publish a global SOP runbook.
	rbRec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", adminTok, `{
		"slug":"p14-sop-check","name":"P14 SOP","isGlobal":true,"actionKind":"sop_only","sopMarkdown":"Check DB"
	}`)
	if rbRec.Code != http.StatusCreated {
		t.Fatalf("create runbook = %d body=%s", rbRec.Code, rbRec.Body.String())
	}
	var rbDetail model.RunbookDetail
	_ = json.Unmarshal(rbRec.Body.Bytes(), &rbDetail)
	if pubRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", rbDetail.Runbook.ID), adminTok, `{}`); pubRec.Code != http.StatusOK {
		t.Fatalf("publish runbook = %d body=%s", pubRec.Code, pubRec.Body.String())
	}

	// Execute runbook while resource is in staging scope.
	execRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", rbDetail.Runbook.ID), stgTok, fmt.Sprintf(`{"resourceId":%d}`, resID))
	if execRec.Code != http.StatusCreated {
		t.Fatalf("create runbook execution = %d body=%s", execRec.Code, execRec.Body.String())
	}
	var execObj model.RunbookExecution
	_ = json.Unmarshal(execRec.Body.Bytes(), &execObj)

	// Before move: detail and list show resourceName + resourceDisplayName.
	beforeDet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/runbook-executions/%d", execObj.ID), stgTok)
	if beforeDet.Code != http.StatusOK || !strings.Contains(beforeDet.Body.String(), "P14 Moving Staging DB") {
		t.Fatalf("before move detail = %d body=%s", beforeDet.Code, beforeDet.Body.String())
	}

	// Move resource to production (outside scoped editor's AccessScope) and rename it.
	mustExec(t, db, `UPDATE resources SET environment_id = ?, name = 'p14-secret-prod-db', display_name = 'Secret Prod DB' WHERE id = ?`, prodEnvID, resID)
	if rRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d", resID), stgTok); rRec.Code != http.StatusNotFound {
		t.Fatalf("moved resource direct GET = %d, want 404", rRec.Code)
	}

	// After move: detail and list stay 200, but omit BOTH live resource names for scoped editor!
	afterDet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/runbook-executions/%d", execObj.ID), stgTok)
	if afterDet.Code != http.StatusOK {
		t.Fatalf("after move detail = %d, want 200; body=%s", afterDet.Code, afterDet.Body.String())
	}
	if strings.Contains(afterDet.Body.String(), "p14-secret-prod-db") || strings.Contains(afterDet.Body.String(), "Secret Prod DB") {
		t.Fatalf("after move detail leaked out-of-scope resource name: %s", afterDet.Body.String())
	}
	afterList := doBearer(t, router, http.MethodGet, "/runbook-executions", stgTok)
	if afterList.Code != http.StatusOK {
		t.Fatalf("after move list = %d, want 200; body=%s", afterList.Code, afterList.Body.String())
	}
	if strings.Contains(afterList.Body.String(), "p14-secret-prod-db") || strings.Contains(afterList.Body.String(), "Secret Prod DB") {
		t.Fatalf("after move list leaked out-of-scope resource name: %s", afterList.Body.String())
	}

	// Global admin still sees the live names.
	adminDet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/runbook-executions/%d", execObj.ID), adminTok)
	if adminDet.Code != http.StatusOK || !strings.Contains(adminDet.Body.String(), "Secret Prod DB") {
		t.Fatalf("admin should see moved resource name: %d %s", adminDet.Code, adminDet.Body.String())
	}
}

// TestV1202AstraRegressions_P1_5_SQLRolloutPipelineLiveResourceScope verifies
// P1-5: a mixed-environment team rollout pipeline conceals out-of-scope
// production targetDisplayName on both list and detail while showing in-scope
// staging targetDisplayName.
func TestV1202AstraRegressions_P1_5_SQLRolloutPipelineLiveResourceScope(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_5")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	stgRes := seedV1202DBResource(t, db, "p15-stg-db", "Staging Rollout DB", "mysql", stgEnvID, ownerID, "10.0.1.50", 3306)
	prodRes := seedV1202DBResource(t, db, "p15-prod-db", "Secret Prod Rollout DB", "mysql", prodEnvID, ownerID, "10.0.2.50", 3306)

	adminID := seedV160W2UserWithAccessMode(t, db, "p15-admin@example.com", "Admin", "admin", "global")
	stgMemberID := seedV160W2UserWithAccessMode(t, db, "p15-stg-mem@example.com", "Staging Member", "editor", "scoped")
	teamID := seedV1202ScopedTeam(t, db, "p15-rollout-team", "P15 Team", stgEnvID, &ownerID, stgMemberID)

	now := time.Now().UTC().Truncate(time.Microsecond)
	seedExecCred := func(name string, resID uint64, host, secretRef string) uint64 {
		res := mustExecResult(t, db, `
			INSERT INTO db_execution_credentials (
				name, resource_id, engine, bound_host, bound_port,
				allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
				secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
				created_by_user_id, rotated_at, created_at, updated_at
			) VALUES (
				?, ?, 'mysql', ?, 3306,
				JSON_ARRAY('appdb'), JSON_ARRAY('mysql_instant'), 1000,
				?, 'cv1.k1.ct', 'k1', 1, 1, 1,
				?, ?, ?, ?
			)
		`, name, resID, host, secretRef, adminID, now, now, now)
		id64, _ := res.LastInsertId()
		return uint64(id64)
	}
	stgCredID := seedExecCred("p15-stg-cred", stgRes, "10.0.1.50", "0123456789abcdef0123456789abcde1")
	prodCredID := seedExecCred("p15-prod-cred", prodRes, "10.0.2.50", "0123456789abcdef0123456789abcde2")

	adminTok := mustLogin(t, router, "p15-admin@example.com", "secret123")
	stgTok := mustLogin(t, router, "p15-stg-mem@example.com", "secret123")

	createPipe := doBearerWithBody(t, router, http.MethodPost, "/sql-rollout-pipelines", adminTok, fmt.Sprintf(`{
		"name":"Mixed Staging-to-Prod Pipeline",
		"owningTeamId":%d,
		"stages":[
			{"stageOrdinal":1,"name":"Staging","stageMode":"sequential","requireStageApproval":false,"targets":[
				{"targetOrdinal":1,"targetResourceId":%d,"databaseName":"appdb","execCredentialId":%d,"executionMode":"mysql_instant"}
			]},
			{"stageOrdinal":2,"name":"Production","stageMode":"sequential","requireStageApproval":true,"targets":[
				{"targetOrdinal":1,"targetResourceId":%d,"databaseName":"appdb","execCredentialId":%d,"executionMode":"mysql_instant"}
			]}
		]
	}`, teamID, stgRes, stgCredID, prodRes, prodCredID))
	if createPipe.Code != http.StatusCreated {
		t.Fatalf("create mixed pipeline = %d body=%s", createPipe.Code, createPipe.Body.String())
	}
	var pipe model.SQLRolloutPipeline
	_ = json.Unmarshal(createPipe.Body.Bytes(), &pipe)

	// Staging-only member gets 404 on prod resource directly.
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d", prodRes), stgTok); rec.Code != http.StatusNotFound {
		t.Fatalf("prod resource GET for staging member = %d, want 404", rec.Code)
	}

	// Both list and detail show Staging targetDisplayName and omit Production targetDisplayName!
	for _, path := range []string{"/sql-rollout-pipelines", fmt.Sprintf("/sql-rollout-pipelines/%d", pipe.ID)} {
		rec := doBearer(t, router, http.MethodGet, path, stgTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d body=%s", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "Secret Prod Rollout DB") || strings.Contains(rec.Body.String(), "p15-prod-db") {
			t.Fatalf("GET %s leaked out-of-scope production targetDisplayName: %s", path, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Staging Rollout DB") {
			t.Fatalf("GET %s missing in-scope staging targetDisplayName: %s", path, rec.Body.String())
		}
	}

	// Admin still sees both target display names.
	adminDet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollout-pipelines/%d", pipe.ID), adminTok)
	if adminDet.Code != http.StatusOK || !strings.Contains(adminDet.Body.String(), "Secret Prod Rollout DB") {
		t.Fatalf("admin GET pipeline detail missing prod target name: %d %s", adminDet.Code, adminDet.Body.String())
	}
}

// TestV1202AstraRegressions_P1_6_And_P2_1_GitOpsConcurrentAndCaseSensitive
// verifies P1-6 (concurrent deliveries serialize on parent integration so
// strictly 1 pending_adoption revision survives) and P2-1 (case-distinct Git
// branches and file paths do not supersede each other).
func TestV1202AstraRegressions_P1_6_And_P2_1_GitOpsConcurrentAndCaseSensitive(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1202_p1_6")
	adminID := seedV160W2UserWithAccessMode(t, db, "p16-admin@example.com", "Admin", "admin", "global")
	now := time.Now().UTC().Truncate(time.Microsecond)
	teamRes := mustExecResult(t, db, `INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('p16-team', 'P16 Team', '', ?, ?)`, now, now)
	teamID64, _ := teamRes.LastInsertId()

	intRes := mustExecResult(t, db, `
		INSERT INTO gitops_sql_integrations (
			integration_key, name, provider, repo_full_name, sql_path_prefix,
			default_team_id, enabled, secret_sha256, secret_ciphertext, secret_key_id,
			created_by_user_id, version, created_at, updated_at
		) VALUES (
			'chgo_p16_test_key', 'P16 GitOps', 'github_actions', 'acme/p16-sql', 'migrations/',
			?, 1, ?, 'cv1.k1.dummy', 'k1', ?, 1, ?, ?
		)
	`, uint64(teamID64), strings.Repeat("a", 64), adminID, now, now)
	intID64, _ := intRes.LastInsertId()
	integration := model.GitOpsSQLIntegrationRecord{
		GitOpsSQLIntegration: model.GitOpsSQLIntegration{
			ID:            uint64(intID64),
			DefaultTeamID: uint64(teamID64),
		},
	}
	repo := mysql.NewGitOpsSQLRepository(db)

	// 1. P1-6: 3 rounds of 6 concurrent deliveries for the same (branch, filePath) with distinct SHAs.
	for round := 1; round <= 3; round++ {
		const n = 6
		startGate := make(chan struct{})
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startGate
				sha := fmt.Sprintf("%02d%02d%s", round, idx, strings.Repeat("a", 36))
				_, dup, err := repo.IngestGitOpsWebhookTx(context.Background(), service.GitOpsSQLIngestInput{
					Integration:   integration,
					DeliveryID:    fmt.Sprintf("dlv-r%d-%d", round, idx),
					PayloadSHA256: fmt.Sprintf("%02d%02d%s", round, idx, strings.Repeat("b", 60)),
					Payload: model.GitOpsSQLWebhookPayload{
						RepoFullName: "acme/p16-sql",
						Branch:       "main",
						CommitSHA:    sha,
						FilePath:     "migrations/concurrent_target.sql",
						SQLDialect:   "mysql",
						SQL:          fmt.Sprintf("ALTER TABLE orders ADD COLUMN c_%d_%d INT NULL;", round, idx),
					},
					SQLSHA256:   fmt.Sprintf("%02d%02d%s", round, idx, strings.Repeat("c", 60)),
					LintSummary: model.GitOpsSQLLintSummary{Dialect: "mysql", StatementCount: 1},
					Now:         time.Now().UTC(),
				})
				if err != nil {
					errs <- err
				} else if dup {
					errs <- fmt.Errorf("unexpected duplicate on fresh delivery r%d-%d", round, idx)
				}
			}(i)
		}
		close(startGate)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d concurrent ingest error: %v", round, err)
		}

		var pendingCount int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM gitops_sql_revisions
			WHERE integration_id = ?
			  AND CAST(git_branch AS BINARY) = CAST('main' AS BINARY)
			  AND CAST(git_file_path AS BINARY) = CAST('migrations/concurrent_target.sql' AS BINARY)
			  AND status = 'pending_adoption'
		`, integration.ID).Scan(&pendingCount); err != nil {
			t.Fatalf("count pending round %d: %v", round, err)
		}
		if pendingCount != 1 {
			t.Fatalf("round %d: expected strictly 1 pending_adoption revision, got %d", round, pendingCount)
		}
	}

	// 2. P2-1: Case-distinct file paths (add_col.sql vs ADD_COL.sql) and case-distinct branches (feature/A vs feature/a)
	//    must NOT supersede each other, while same-case path still supersedes!
	ingest := func(deliveryID, branch, path, sha string) model.GitOpsSQLRevision {
		t.Helper()
		rev, _, err := repo.IngestGitOpsWebhookTx(context.Background(), service.GitOpsSQLIngestInput{
			Integration:   integration,
			DeliveryID:    deliveryID,
			PayloadSHA256: sha + strings.Repeat("0", 24),
			Payload: model.GitOpsSQLWebhookPayload{
				RepoFullName: "acme/p16-sql",
				Branch:       branch,
				CommitSHA:    sha,
				FilePath:     path,
				SQLDialect:   "mysql",
				SQL:          "ALTER TABLE orders ADD COLUMN x INT NULL;",
			},
			SQLSHA256:   sha + strings.Repeat("1", 24),
			LintSummary: model.GitOpsSQLLintSummary{Dialect: "mysql", StatementCount: 1},
			Now:         time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("ingest %s (%s:%s): %v", deliveryID, branch, path, err)
		}
		return rev
	}
	revLower := ingest("case-1", "feature/CaseTest", "migrations/20261214_add_col.sql", strings.Repeat("1", 40))
	revUpper := ingest("case-2", "feature/CaseTest", "migrations/20261214_ADD_COL.sql", strings.Repeat("2", 40))
	revBranchLower := ingest("case-3", "feature/casetest", "migrations/20261214_add_col.sql", strings.Repeat("3", 40))

	statusOf := func(id uint64) string {
		t.Helper()
		var st string
		if err := db.QueryRow(`SELECT status FROM gitops_sql_revisions WHERE id = ?`, id).Scan(&st); err != nil {
			t.Fatalf("status of rev %d: %v", id, err)
		}
		return st
	}
	if statusOf(revLower.ID) != model.GitOpsSQLRevisionPendingAdoption ||
		statusOf(revUpper.ID) != model.GitOpsSQLRevisionPendingAdoption ||
		statusOf(revBranchLower.ID) != model.GitOpsSQLRevisionPendingAdoption {
		t.Fatalf("case-distinct paths/branches superseded each other: lower=%s upper=%s branchLower=%s",
			statusOf(revLower.ID), statusOf(revUpper.ID), statusOf(revBranchLower.ID))
	}

	// Control: a newer commit on the EXACT same case path supersedes only revLower, leaving revUpper & revBranchLower pending!
	revLowerNext := ingest("case-4", "feature/CaseTest", "migrations/20261214_add_col.sql", strings.Repeat("4", 40))
	if statusOf(revLower.ID) != model.GitOpsSQLRevisionSuperseded {
		t.Fatalf("expected exact same-path prior revLower to be superseded, got %s", statusOf(revLower.ID))
	}
	if statusOf(revLowerNext.ID) != model.GitOpsSQLRevisionPendingAdoption ||
		statusOf(revUpper.ID) != model.GitOpsSQLRevisionPendingAdoption ||
		statusOf(revBranchLower.ID) != model.GitOpsSQLRevisionPendingAdoption {
		t.Fatalf("expected revLowerNext, revUpper, revBranchLower pending; got %s, %s, %s",
			statusOf(revLowerNext.ID), statusOf(revUpper.ID), statusOf(revBranchLower.ID))
	}
}

// TestV1202AstraRegressions_P1_7_StaticTiDBDialectPersistence verifies P1-7:
// static TiDB prechecks (both no-target and inherited static fallback without
// query credentials) persist the requested dialect durably under schema v72 and
// read back identically as "tidb" with impact=null across create, attach, list,
// detail, history, and plan loading — even if the resource profile changes.
func TestV1202AstraRegressions_P1_7_StaticTiDBDialectPersistence(t *testing.T) {
	db, router, _ := setupV1202AstraTestServer(t, "ch_v1202_p1_7")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	tidbRes := seedV1202DBResource(t, db, "p17-tidb-nocred", "TiDB No Cred", "tidb", stgEnvID, ownerID, "10.0.1.70", 4000)

	_ = seedV160W2UserWithAccessMode(t, db, "p17-editor@example.com", "Editor", "editor", "global")
	edTok := mustLogin(t, router, "p17-editor@example.com", "secret123")

	planRepo := mysql.NewSQLExecPlanRepository(db)

	assertEverywhereTiDB := func(label string, changeID, precheckID uint64) {
		t.Helper()
		// 1. GET /changes/{id}
		detRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", changeID), edTok)
		if detRec.Code != http.StatusOK {
			t.Fatalf("%s detail = %d body=%s", label, detRec.Code, detRec.Body.String())
		}
		var det model.ChangeRequest
		_ = json.Unmarshal(detRec.Body.Bytes(), &det)
		if det.LatestSQLPrecheck == nil || det.LatestSQLPrecheck.Engine != "tidb" {
			t.Fatalf("%s GET /changes/{id} latestSqlPrecheck.engine = %+v, want tidb", label, det.LatestSQLPrecheck)
		}

		// 2. GET /changes (list)
		listRec := doBearer(t, router, http.MethodGet, "/changes", edTok)
		if listRec.Code != http.StatusOK {
			t.Fatalf("%s list = %d body=%s", label, listRec.Code, listRec.Body.String())
		}
		var listResp model.ChangeRequestListResponse
		_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
		found := false
		for _, item := range listResp.Items {
			if item.ID == changeID {
				found = true
				if item.LatestSQLPrecheck == nil || item.LatestSQLPrecheck.Engine != "tidb" {
					t.Fatalf("%s GET /changes list latestSqlPrecheck.engine = %+v, want tidb", label, item.LatestSQLPrecheck)
				}
			}
		}
		if !found {
			t.Fatalf("%s change %d missing from GET /changes", label, changeID)
		}

		// 3. GET /changes/{id}/sql-prechecks (history)
		histRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks", changeID), edTok)
		if histRec.Code != http.StatusOK {
			t.Fatalf("%s history = %d body=%s", label, histRec.Code, histRec.Body.String())
		}
		if strings.Contains(histRec.Body.String(), "declaredEngine") {
			t.Fatalf("%s history leaked internal declaredEngine marker: %s", label, histRec.Body.String())
		}
		var histResp model.ChangeSQLPrecheckListResponse
		_ = json.Unmarshal(histRec.Body.Bytes(), &histResp)
		if len(histResp.Items) == 0 || histResp.Items[0].Engine != "tidb" || histResp.Items[0].Impact != nil {
			t.Fatalf("%s history item = %+v, want engine=tidb impact=nil", label, histResp.Items)
		}

		// 4. GET /changes/{id}/sql-prechecks/{precheckID}
		getPreRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks/%d", changeID, precheckID), edTok)
		if getPreRec.Code != http.StatusOK {
			t.Fatalf("%s get precheck = %d body=%s", label, getPreRec.Code, getPreRec.Body.String())
		}
		var preObj model.ChangeSQLPrecheck
		_ = json.Unmarshal(getPreRec.Body.Bytes(), &preObj)
		if preObj.Engine != "tidb" || preObj.Impact != nil {
			t.Fatalf("%s precheck detail = engine=%q impact=%+v, want tidb/nil", label, preObj.Engine, preObj.Impact)
		}

		// 5. SQLExecPlanRepository.GetPlanCompileParent (plan loading)
		parent, err := planRepo.GetPlanCompileParent(context.Background(), changeID, &precheckID)
		if err != nil || parent.Precheck == nil || parent.Precheck.Engine != "tidb" {
			t.Fatalf("%s GetPlanCompileParent = (%+v, %v), want Precheck.Engine=tidb", label, parent.Precheck, err)
		}
	}

	// Case A: Inline static TiDB precheck with NO targetResourceId at all.
	noTargetRec := doBearerWithBody(t, router, http.MethodPost, "/changes", edTok, fmt.Sprintf(`{
		"title":"Static TiDB no target","description":"desc","changeType":"database_ddl","riskLevel":"low",
		"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"tidb","sql":"ALTER TABLE ledger ADD COLUMN memo VARCHAR(64) NULL"}
	}`, stgEnvID, ownerID))
	if noTargetRec.Code != http.StatusCreated {
		t.Fatalf("create no-target tidb = %d body=%s", noTargetRec.Code, noTargetRec.Body.String())
	}
	var noTargetChg model.ChangeRequest
	_ = json.Unmarshal(noTargetRec.Body.Bytes(), &noTargetChg)
	if noTargetChg.LatestSQLPrecheck == nil || noTargetChg.LatestSQLPrecheck.Engine != "tidb" {
		t.Fatalf("create no-target tidb response engine = %+v, want tidb", noTargetChg.LatestSQLPrecheck)
	}
	assertEverywhereTiDB("no-target", noTargetChg.ID, noTargetChg.LatestSQLPrecheck.ID)

	// Case B: Inherited TiDB resource without query credential (static fallback),
	//         followed by mutating the resource profile engine to mysql!
	inheritedRec := doBearerWithBody(t, router, http.MethodPost, "/changes", edTok, fmt.Sprintf(`{
		"title":"Inherited TiDB static fallback","description":"desc","changeType":"database_ddl","riskLevel":"low",
		"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
		"sqlPrecheck":{"engine":"tidb","sql":"ALTER TABLE accounts ADD COLUMN tag VARCHAR(32) NULL"}
	}`, tidbRes, stgEnvID, ownerID))
	if inheritedRec.Code != http.StatusCreated {
		t.Fatalf("create inherited tidb = %d body=%s", inheritedRec.Code, inheritedRec.Body.String())
	}
	var inheritedChg model.ChangeRequest
	_ = json.Unmarshal(inheritedRec.Body.Bytes(), &inheritedChg)
	if inheritedChg.LatestSQLPrecheck == nil || inheritedChg.LatestSQLPrecheck.Engine != "tidb" || inheritedChg.LatestSQLPrecheck.LiveCheckStatus != model.LiveCheckStatusNotRequested {
		t.Fatalf("create inherited tidb response = %+v, want tidb + not_requested", inheritedChg.LatestSQLPrecheck)
	}
	// Mutate profile engine to mysql to prove durable persistence independent of mutable profile!
	mustExec(t, db, `UPDATE resource_profiles_database_instance SET engine = 'mysql' WHERE resource_id = ?`, tidbRes)
	assertEverywhereTiDB("inherited-after-profile-mutation", inheritedChg.ID, inheritedChg.LatestSQLPrecheck.ID)

	// Case C: Standalone POST /changes/{id}/sql-prechecks with static TiDB.
	attachRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", noTargetChg.ID), edTok, `{
		"engine":"tidb","sql":"ALTER TABLE ledger ADD COLUMN memo2 VARCHAR(64) NULL"
	}`)
	if attachRec.Code != http.StatusCreated {
		t.Fatalf("standalone attach tidb = %d body=%s", attachRec.Code, attachRec.Body.String())
	}
	var attached model.ChangeSQLPrecheck
	_ = json.Unmarshal(attachRec.Body.Bytes(), &attached)
	if attached.Engine != "tidb" || attached.Impact != nil {
		t.Fatalf("standalone attach tidb = engine=%q impact=%+v", attached.Engine, attached.Impact)
	}
	assertEverywhereTiDB("standalone-attach", noTargetChg.ID, attached.ID)
}

// TestV1202AstraRegressions_P2_2_SREMetricsBatchingOver32768Resources verifies
// P2-2: SREMetricsRepository succeeds cleanly with >= 32,768 visible active
// resources (no MySQL error 1390) and preserves structural relation
// deduplication across batch boundaries.
func TestV1202AstraRegressions_P2_2_SREMetricsBatchingOver32768Resources(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1202_p2_2")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Bulk-insert 32,800 active resources (> 32,768 boundary that previously triggered MySQL error 1390).
	const totalRes = 32800
	const insertChunk = 1000
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin bulk insert: %v", err)
	}
	for start := 0; start < totalRes; start += insertChunk {
		end := min(start+insertChunk, totalRes)
		var sb strings.Builder
		sb.WriteString(`INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels, created_at, updated_at) VALUES `)
		args := make([]any, 0, (end-start)*6)
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteByte(',')
			}
			sb.WriteString(`('host','linux',?,?,?,?,'running','healthy','manual',JSON_OBJECT(),?,?)`)
			name := fmt.Sprintf("p22-host-%05d", i)
			args = append(args, name, name, stgEnvID, ownerID, now, now)
		}
		if _, err := tx.Exec(sb.String(), args...); err != nil {
			_ = tx.Rollback()
			t.Fatalf("bulk insert chunk %d: %v", start, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit bulk insert: %v", err)
	}

	// Grab first, mid-boundary (~4005), and tail (~32790) resource IDs and connect them with structural relations.
	var idFirst, idMid, idTail uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE name = 'p22-host-00000'`).Scan(&idFirst); err != nil {
		t.Fatalf("lookup idFirst: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM resources WHERE name = 'p22-host-04005'`).Scan(&idMid); err != nil {
		t.Fatalf("lookup idMid: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM resources WHERE name = 'p22-host-32790'`).Scan(&idTail); err != nil {
		t.Fatalf("lookup idTail: %v", err)
	}
	mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'runs_on', ?), (?, ?, 'member_of', ?)`,
		idFirst, idMid, now, idMid, idTail, now)

	sreRepo := mysql.NewSREMetricsRepository(db, model.HealthFreshnessThresholds{})
	snap, err := sreRepo.GetSREMetrics(context.Background(), model.SREMetricsQuery{}, now.Add(-24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetSREMetrics with %d active resources failed: %v", totalRes, err)
	}
	if snap.Fleet.ActiveResourcesTotal < totalRes {
		t.Fatalf("ActiveResourcesTotal = %d, want >= %d", snap.Fleet.ActiveResourcesTotal, totalRes)
	}
	if snap.Fleet.CICompletenessRate == nil || *snap.Fleet.CICompletenessRate <= 0 {
		t.Fatalf("expected positive CICompletenessRate, got %v", snap.Fleet.CICompletenessRate)
	}
}
