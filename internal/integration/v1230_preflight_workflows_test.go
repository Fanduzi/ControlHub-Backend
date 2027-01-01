//go:build integration

package integration

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/mcpserver"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/version"
	"github.com/fan/controlhub/migrations"
)

func setupV1230TestServer(t *testing.T, dbPrefix string) (*sql.DB, http.Handler, serverboot.Parts) {
	t.Helper()
	db := setupIsolatedV160DB(t, dbPrefix)
	keyRaw := bytes.Repeat([]byte{0x4b, 0x19}, 16)
	cfg := config.Config{
		JWTSecret:                 "v1230-integration-jwt-secret-0123456789abcdef",
		BuildVersion:              version.Bare(),
		CredentialEncryptionKey:   keyRaw,
		CredentialEncryptionKeyID: "k1",
		PersonalQueryTokens:       true,
		MetricsEnabled:            false,
		Scheduler:                 config.SchedulerConfig{Enabled: false},
		SQLExec: config.SQLExecConfig{
			WorkerEnabled: false,
		},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	return db, api.NewRouter(deps), parts
}

func TestV1230_Migration00075_GuardAndUpDownUp(t *testing.T) {
	const guardSchema = "ch_v1230_mig_it"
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
	if err := goose.UpTo(db, ".", 75); err != nil {
		t.Fatalf("goose.UpTo(75): %v", err)
	}
	adminID := insertAuthzTestUser(t, db, "v1230-mig-admin@example.com", "admin")
	now := time.Now().UTC().Truncate(time.Microsecond)
	assertUpgradeSchemaVersion(t, db, 75)

	// 1. DB CHECK chk_awp_auto_approve_safe rejects BOTH production AND NULL environment_tier auto_approve=1 at SQL layer.
	if _, err := db.Exec(`
		INSERT INTO approval_workflow_policies (
			name, description, ticket_kind, enabled, priority, environment_tier, auto_approve, stages_json, version, created_by_user_id, created_at, updated_at
		) VALUES ('illegal-prod-auto', '', 'change_request', 1, 10, 'production', 1, JSON_ARRAY(), 1, ?, ?, ?)
	`, adminID, now, now); err == nil {
		t.Fatal("expected chk_awp_auto_approve_safe to reject production auto_approve=1")
	}
	if _, err := db.Exec(`
		INSERT INTO approval_workflow_policies (
			name, description, ticket_kind, enabled, priority, environment_tier, auto_approve, stages_json, version, created_by_user_id, created_at, updated_at
		) VALUES ('illegal-null-tier-auto', '', 'change_request', 1, 10, NULL, 1, JSON_ARRAY(), 1, ?, ?, ?)
	`, adminID, now, now); err == nil {
		t.Fatal("expected chk_awp_auto_approve_safe to reject NULL environment_tier auto_approve=1")
	}

	// 2. Guard refuses DownTo(74) when approval_workflow_policies has data.
	mustExec(t, db, `
		INSERT INTO approval_workflow_policies (
			name, description, ticket_kind, enabled, priority, environment_tier, auto_approve, stages_json, version, created_by_user_id, created_at, updated_at
		) VALUES ('v1230-guard-pol', '', 'change_request', 1, 10, 'staging', 1, JSON_ARRAY(), 1, ?, ?, ?)
	`, adminID, now, now)
	if err := goose.DownTo(db, ".", 74); err == nil || !strings.Contains(err.Error(), "approval_workflow_policies") {
		t.Fatalf("expected guard_v123_down refusal for approval_workflow_policies, got %v", err)
	}
	mustExec(t, db, `DELETE FROM approval_workflow_policies`)

	// 3. Guard refuses DownTo(74) when change_preflight_reports has data.
	chgRes := mustExecResult(t, db, `
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			spec_sha256, requester_user_id, version, created_at, updated_at
		) VALUES ('CHG-990001', 'Guard Change', 'desc', 'config', 'low', 'draft', UNHEX(REPEAT('a', 64)), ?, 1, ?, ?)
	`, adminID, now, now)
	chgID, _ := chgRes.LastInsertId()
	mustExec(t, db, `
		INSERT INTO change_preflight_reports (
			change_request_id, change_spec_sha256, verdict, checks_json, affected_owners_json, notification_draft, created_at
		) VALUES (?, UNHEX(REPEAT('a', 64)), 'green', JSON_ARRAY(), JSON_ARRAY(), 'ok', ?)
	`, chgID, now)
	if err := goose.DownTo(db, ".", 74); err == nil || !strings.Contains(err.Error(), "change_preflight_reports") {
		t.Fatalf("expected guard_v123_down refusal for change_preflight_reports, got %v", err)
	}
	mustExec(t, db, `DELETE FROM change_preflight_reports`)

	// 4. Guard refuses DownTo(74) when ANY of the 9 scheduled execution columns is non-default individually.
	mwRes := mustExecResult(t, db, `
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('maintenance_window', 'Guard Maint Window', 'guard test', 0, 0, 0, ?, ?, ?, ?, ?)
	`, now, now.Add(2*time.Hour), adminID, now, now)
	mwID, _ := mwRes.LastInsertId()

	resetSchedCols := func() {
		mustExec(t, db, `
			UPDATE change_requests
			SET schedule_status = 'none',
			    scheduled_execute_at = NULL,
			    scheduled_window_id = NULL,
			    schedule_status_reason = NULL,
			    scheduled_by_user_id = NULL,
			    scheduled_step_up_proof_ref = NULL,
			    scheduled_expected_plan_sha256 = NULL,
			    scheduled_lease_token = NULL,
			    scheduled_lease_expires_at = NULL
			WHERE id = ?
		`, chgID)
	}
	schedColCases := []struct {
		name string
		sql  string
		arg  any
	}{
		{"schedule_status", `UPDATE change_requests SET schedule_status = ? WHERE id = ?`, "armed"},
		{"scheduled_execute_at", `UPDATE change_requests SET scheduled_execute_at = ? WHERE id = ?`, now.Add(time.Hour)},
		{"scheduled_window_id", `UPDATE change_requests SET scheduled_window_id = ? WHERE id = ?`, mwID},
		{"schedule_status_reason", `UPDATE change_requests SET schedule_status_reason = ? WHERE id = ?`, "held_by_operator"},
		{"scheduled_by_user_id", `UPDATE change_requests SET scheduled_by_user_id = ? WHERE id = ?`, adminID},
		{"scheduled_step_up_proof_ref", `UPDATE change_requests SET scheduled_step_up_proof_ref = ? WHERE id = ?`, "totp:guard:1"},
		{"scheduled_expected_plan_sha256", `UPDATE change_requests SET scheduled_expected_plan_sha256 = ? WHERE id = ?`, strings.Repeat("b", 64)},
		{"scheduled_lease_token", `UPDATE change_requests SET scheduled_lease_token = ? WHERE id = ?`, strings.Repeat("c", 32)},
		{"scheduled_lease_expires_at", `UPDATE change_requests SET scheduled_lease_expires_at = ? WHERE id = ?`, now.Add(time.Minute)},
	}
	for _, tc := range schedColCases {
		resetSchedCols()
		mustExec(t, db, tc.sql, tc.arg, chgID)
		if err := goose.DownTo(db, ".", 74); err == nil || !strings.Contains(err.Error(), "scheduled") {
			t.Fatalf("expected guard_v123_down refusal for %s alone, got %v", tc.name, err)
		}
	}
	resetSchedCols()
	mustExec(t, db, `DELETE FROM change_requests WHERE id = ?`, chgID)
	mustExec(t, db, `DELETE FROM governance_windows WHERE id = ?`, mwID)

	// 5. Clean DownTo(74) -> UpTo(75) succeeds cleanly.
	if err := goose.DownTo(db, ".", 74); err != nil {
		t.Fatalf("clean DownTo(74): %v", err)
	}
	assertUpgradeSchemaVersion(t, db, 74)
	if err := goose.UpTo(db, ".", 75); err != nil {
		t.Fatalf("clean UpTo(75): %v", err)
	}
	assertUpgradeSchemaVersion(t, db, 75)
}

func TestV1230_ChangePreflight_EndToEnd_PersistenceIsolationAndMCP(t *testing.T) {
	db, router, _ := setupV1230TestServer(t, "ch_v1230_pf_it")
	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	stgDB := seedV1202DBResource(t, db, "v1230-pf-stg-db", "PF Staging MySQL", "mysql", stgEnvID, ownerID, "10.23.0.10", 3306)
	svcRes := mustExecResult(t, db, `
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('service', 'http_api', 'v1230-checkout-api', 'Checkout API', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stgEnvID, ownerID, now, now)
	svcID64, _ := svcRes.LastInsertId()
	svcID := uint64(svcID64)
	mustExec(t, db, `
		INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at)
		VALUES (?, ?, 'depends_on', ?)
	`, svcID, stgDB, now)

	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-pf-admin@example.com", "PF Admin", "admin", "global")
	stgLeadID := seedV160W2UserWithAccessMode(t, db, "v1230-pf-lead@example.com", "Alice Platform Lead", "editor", "scoped")
	prodOnlyID := seedV160W2UserWithAccessMode(t, db, "v1230-pf-prodonly@example.com", "Prod Only Editor", "editor", "scoped")

	stgTeamID := seedV1202ScopedTeam(t, db, "v1230-pf-team", "PF Staging Team", stgEnvID, &ownerID)
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, stgTeamID, stgLeadID, now)
	_ = seedV1202ScopedTeam(t, db, "v1230-pf-prod-team", "PF Prod Team", prodEnvID, &ownerID, prodOnlyID)

	adminTok := mustLogin(t, router, "v1230-pf-admin@example.com", "secret123")
	stgLeadTok := mustLogin(t, router, "v1230-pf-lead@example.com", "secret123")
	prodOnlyTok := mustLogin(t, router, "v1230-pf-prodonly@example.com", "secret123")

	// Seed an active P2 incident on stgDB so active_incidents check returns yellow.
	mustExec(t, db, `
		INSERT INTO incidents (
			incident_key, title, summary, severity, status, resource_id, scope_environment_id, scope_owner_id,
			owning_team_id, triggered_at, created_by_user_id, created_at, updated_at
		) VALUES ('INC-230001', 'Staging replication jitter', 'summary', 'p2', 'triggered', ?, ?, ?, ?, ?, ?, ?, ?)
	`, stgDB, stgEnvID, ownerID, stgTeamID, now.Add(-10*time.Minute), adminID, now, now)

	// Create a SQL DDL change with inline precheck.
	createRec := doBearerWithBody(t, router, http.MethodPost, "/changes", stgLeadTok, fmt.Sprintf(`{
		"title":"Add orders.promo_code index",
		"description":"Improve lookup performance",
		"changeType":"database_ddl",
		"riskLevel":"medium",
		"resourceId":%d,
		"scopeEnvironmentId":%d,
		"scopeOwnerId":%d,
		"owningTeamId":%d,
		"sqlPrecheck":{"engine":"mysql","sql":"ALTER TABLE orders ADD INDEX idx_promo (promo_code) -- email leak test: secret@corp.internal"}
	}`, stgDB, stgEnvID, ownerID, stgTeamID))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create change = %d %s", createRec.Code, createRec.Body.String())
	}
	var chg model.ChangeRequest
	_ = json.Unmarshal(createRec.Body.Bytes(), &chg)

	// 1. Read-only GET /changes/{id}/preflight -> 200, 8 checks, zero DB writes, zero PII/SQL leak.
	getRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight", chg.ID), stgLeadTok)
	if getRec.Code != http.StatusOK || getRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET preflight = %d cc=%q body=%s", getRec.Code, getRec.Header().Get("Cache-Control"), getRec.Body.String())
	}
	var pf model.ChangePreflightResult
	if err := json.Unmarshal(getRec.Body.Bytes(), &pf); err != nil {
		t.Fatalf("decode preflight: %v", err)
	}
	if len(pf.Checks) != 8 || pf.ReportID != nil || pf.Verdict != model.PreflightStatusYellow {
		t.Fatalf("unexpected GET preflight: checks=%d reportId=%v verdict=%s body=%s", len(pf.Checks), pf.ReportID, pf.Verdict, getRec.Body.String())
	}
	if strings.Contains(getRec.Body.String(), "secret@corp.internal") || strings.Contains(getRec.Body.String(), "v1230-pf-lead@example.com") || strings.Contains(getRec.Body.String(), "ALTER TABLE") {
		t.Fatalf("GET preflight leaked PII or raw SQL: %s", getRec.Body.String())
	}
	var savedCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM change_preflight_reports WHERE change_request_id = ?`, chg.ID).Scan(&savedCount)
	if savedCount != 0 {
		t.Fatalf("GET preflight must be strictly read-only, found %d persisted rows", savedCount)
	}

	// 2. Out-of-scope user gets 404 isolation.
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight", chg.ID), prodOnlyTok); rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope GET preflight = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	// 3. POST /changes/{id}/preflight -> 201 Created, persists snapshot + audit event.
	postRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/preflight", chg.ID), adminTok, `{}`)
	if postRec.Code != http.StatusCreated {
		t.Fatalf("POST preflight = %d body=%s", postRec.Code, postRec.Body.String())
	}
	var persisted model.ChangePreflightResult
	_ = json.Unmarshal(postRec.Body.Bytes(), &persisted)
	if persisted.ReportID == nil || *persisted.ReportID == 0 {
		t.Fatalf("POST preflight missing reportId: %s", postRec.Body.String())
	}
	var auditCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'change.preflight_checked'`).Scan(&auditCnt)
	if auditCnt != 1 {
		t.Fatalf("change.preflight_checked audit count = %d, want 1", auditCnt)
	}

	// 4. GET /changes/{id}/preflight/history returns the persisted snapshot.
	histRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/preflight/history?limit=5", chg.ID), stgLeadTok)
	if histRec.Code != http.StatusOK {
		t.Fatalf("GET preflight history = %d body=%s", histRec.Code, histRec.Body.String())
	}
	var hist model.ChangePreflightHistoryResponse
	_ = json.Unmarshal(histRec.Body.Bytes(), &hist)
	if len(hist.Items) != 1 || hist.Items[0].ReportID == nil || *hist.Items[0].ReportID != *persisted.ReportID {
		t.Fatalf("unexpected preflight history: %+v", hist)
	}

	// 5. Personal ops:read MCP token can call run_change_preflight (read-only) and is blocked on POST.
	tokRec := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", adminTok, `{"name":"pf-mcp","scopes":["ops:read"]}`)
	if tokRec.Code != http.StatusCreated {
		t.Fatalf("issue personal ops:read token = %d %s", tokRec.Code, tokRec.Body.String())
	}
	var issued model.MachineCredentialIssue
	_ = json.Unmarshal(tokRec.Body.Bytes(), &issued)

	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/preflight", chg.ID), issued.Secret, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("personal MCP POST preflight = %d, want 403", rec.Code)
	}

	ts := httptest.NewServer(router)
	defer ts.Close()
	up, err := mcpserver.NewUpstream(ts.URL, issued.Secret, true)
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	sPipe, cPipe := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewFullServer(up).Connect(t.Context(), sPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp server: %v", err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "v1230-it", Version: "1"}, nil).Connect(t.Context(), cPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp client: %v", err)
	}
	defer cs.Close()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "run_change_preflight",
		Arguments: map[string]any{"changeId": chg.ID},
	})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("MCP run_change_preflight failed: err=%v res=%+v", err, res)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, `"verdict":"yellow"`) || !strings.Contains(txt, fmt.Sprintf(`"reviewPath":"/changes/%d"`, chg.ID)) {
		t.Fatalf("unexpected MCP run_change_preflight payload: %s", txt)
	}
}

func TestV1230_ApprovalWorkflows_MultiStageAutoApproveAndIM(t *testing.T) {
	db, router, _ := setupV1230TestServer(t, "ch_v1230_awf_it")
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Ensure a development tier environment exists for safe auto-approve test.
	var devEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		r := mustExecResult(t, db, `INSERT INTO environments (name, slug, description, tier) VALUES ('Dev V1230', 'dev-v1230', '', 'development')`)
		id64, _ := r.LastInsertId()
		devEnvID = uint64(id64)
	}

	stgDB := seedV1202DBResource(t, db, "v1230-awf-stg-db", "AWF Staging MySQL", "mysql", stgEnvID, ownerID, "10.23.1.10", 3306)
	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-awf-admin@example.com", "AWF Admin", "admin", "global")
	reqID := seedV160W2UserWithAccessMode(t, db, "v1230-awf-req@example.com", "AWF Requester", "editor", "global")
	leadID := seedV160W2UserWithAccessMode(t, db, "v1230-awf-lead@example.com", "AWF Team Lead", "editor", "global")
	otherEdID := seedV160W2UserWithAccessMode(t, db, "v1230-awf-other@example.com", "AWF Other Editor", "editor", "global")

	teamID := seedV1202ScopedTeam(t, db, "v1230-awf-team", "AWF Core Team", stgEnvID, &ownerID, reqID)
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, teamID, leadID, now)
	_ = otherEdID

	adminTok := mustLogin(t, router, "v1230-awf-admin@example.com", "secret123")
	reqTok := mustLogin(t, router, "v1230-awf-req@example.com", "secret123")
	leadTok := mustLogin(t, router, "v1230-awf-lead@example.com", "secret123")
	otherTok := mustLogin(t, router, "v1230-awf-other@example.com", "secret123")

	// 1. Admin creates 2-stage change_request policy + safe development low-risk auto-approve policy.
	p1Rec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, fmt.Sprintf(`{
		"name":"Staging Two-Stage Change",
		"ticketKind":"change_request",
		"enabled":true,
		"priority":50,
		"environmentTier":"staging",
		"minRiskLevel":"medium",
		"autoApprove":false,
		"stages":[
			{"stageOrder":1,"label":"Team Lead Review","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},
			{"stageOrder":2,"label":"Admin Final Sign-Off","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}
		]
	}`, teamID))
	if p1Rec.Code != http.StatusCreated {
		t.Fatalf("create 2-stage change policy = %d %s", p1Rec.Code, p1Rec.Body.String())
	}

	pAutoRec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, `{
		"name":"Dev Low-Risk Auto-Approve",
		"ticketKind":"change_request",
		"enabled":true,
		"priority":10,
		"environmentTier":"development",
		"minRiskLevel":"low",
		"autoApprove":true,
		"stages":[]
	}`)
	if pAutoRec.Code != http.StatusCreated {
		t.Fatalf("create auto-approve policy = %d %s", pAutoRec.Code, pAutoRec.Body.String())
	}

	// 2. Auto-approve safe development low-risk change on submit.
	autoCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"Dev Config Tweak","description":"safe tweak","changeType":"config","riskLevel":"low","scopeEnvironmentId":%d
	}`, devEnvID))
	if autoCreate.Code != http.StatusCreated {
		t.Fatalf("create dev change = %d %s", autoCreate.Code, autoCreate.Body.String())
	}
	var autoChg model.ChangeRequest
	_ = json.Unmarshal(autoCreate.Body.Bytes(), &autoChg)
	autoSub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", autoChg.ID), reqTok)
	if autoSub.Code != http.StatusOK {
		t.Fatalf("submit auto-approve change = %d %s", autoSub.Code, autoSub.Body.String())
	}
	var autoSubRes model.ChangeRequest
	_ = json.Unmarshal(autoSub.Body.Bytes(), &autoSubRes)
	if autoSubRes.Status != model.ChangeStatusApproved || autoSubRes.ApprovedByUserID != nil || autoSubRes.ApprovalWorkflow == nil || !autoSubRes.ApprovalWorkflow.AutoApproved {
		t.Fatalf("expected auto-approved change, got status=%s approvedBy=%v wf=%+v", autoSubRes.Status, autoSubRes.ApprovedByUserID, autoSubRes.ApprovalWorkflow)
	}

	// 3. Multi-stage change request: Stage 1 non-admin team lead -> Stage 2 distinct admin.
	msCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"Staging Config Rollout","description":"two stage","changeType":"config","riskLevel":"medium","scopeEnvironmentId":%d,"owningTeamId":%d
	}`, stgEnvID, teamID))
	if msCreate.Code != http.StatusCreated {
		t.Fatalf("create multistage change = %d %s", msCreate.Code, msCreate.Body.String())
	}
	var msChg model.ChangeRequest
	_ = json.Unmarshal(msCreate.Body.Bytes(), &msChg)
	msSub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", msChg.ID), reqTok)
	if msSub.Code != http.StatusOK {
		t.Fatalf("submit multistage change = %d %s", msSub.Code, msSub.Body.String())
	}

	// Requester self-approval blocked (403 self_approval_forbidden).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", msChg.ID), reqTok, `{"expectedStageOrder":1}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "self_approval_forbidden") {
		t.Fatalf("self-approval = %d %s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}
	// Non-member editor blocked (403 forbidden).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", msChg.ID), otherTok, `{"expectedStageOrder":1}`); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member editor stage 1 approve = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Team lead sees canApproveCurrentStage=true and approves Stage 1!
	leadGet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", msChg.ID), leadTok)
	var leadView model.ChangeRequest
	_ = json.Unmarshal(leadGet.Body.Bytes(), &leadView)
	if leadView.ApprovalWorkflow == nil || !leadView.ApprovalWorkflow.CanApproveCurrentStage || leadView.ApprovalWorkflow.CurrentStageOrder == nil || *leadView.ApprovalWorkflow.CurrentStageOrder != 1 {
		t.Fatalf("lead GET view unexpected approvalWorkflow: %+v", leadView.ApprovalWorkflow)
	}
	s1Rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", msChg.ID), leadTok, `{"expectedStageOrder":1}`)
	if s1Rec.Code != http.StatusOK {
		t.Fatalf("team lead stage 1 approve = %d %s", s1Rec.Code, s1Rec.Body.String())
	}
	var afterS1 model.ChangeRequest
	_ = json.Unmarshal(s1Rec.Body.Bytes(), &afterS1)
	if afterS1.Status != model.ChangeStatusPendingApproval || afterS1.ApprovalWorkflow == nil || afterS1.ApprovalWorkflow.CurrentStageOrder == nil || *afterS1.ApprovalWorkflow.CurrentStageOrder != 2 {
		t.Fatalf("after stage 1 expected pending_approval stage 2, got status=%s wf=%+v", afterS1.Status, afterS1.ApprovalWorkflow)
	}
	// Stale stage 1 replay rejected with 409 change_spec_changed!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", msChg.ID), adminTok, `{"expectedStageOrder":1}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_spec_changed") {
		t.Fatalf("stale stage 1 replay = %d %s, want 409 change_spec_changed", rec.Code, rec.Body.String())
	}
	// Admin approves Stage 2 -> finalized approved!
	s2Rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", msChg.ID), adminTok, `{"expectedStageOrder":2}`)
	if s2Rec.Code != http.StatusOK {
		t.Fatalf("admin stage 2 approve = %d %s", s2Rec.Code, s2Rec.Body.String())
	}
	var afterS2 model.ChangeRequest
	_ = json.Unmarshal(s2Rec.Body.Bytes(), &afterS2)
	if afterS2.Status != model.ChangeStatusApproved {
		t.Fatalf("after stage 2 status = %q, want approved", afterS2.Status)
	}

	// 4. Multi-stage Query Access Request + scope=approvable queue visibility for non-admin team lead.
	qarPolRec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminTok, fmt.Sprintf(`{
		"name":"Staging Query Access Two-Stage",
		"ticketKind":"query_access",
		"enabled":true,
		"priority":50,
		"environmentTier":"staging",
		"autoApprove":false,
		"stages":[
			{"stageOrder":1,"label":"Lead Approval","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},
			{"stageOrder":2,"label":"Admin Approval","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}
		]
	}`, teamID))
	if qarPolRec.Code != http.StatusCreated {
		t.Fatalf("create query_access workflow = %d %s", qarPolRec.Code, qarPolRec.Body.String())
	}
	qarCreate := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", reqTok, fmt.Sprintf(`{
		"kind":"target_access","targetResourceId":%d,"reason":"need staging query access","requestedDurationMinutes":60
	}`, stgDB))
	if qarCreate.Code != http.StatusCreated {
		t.Fatalf("create query_access request = %d %s", qarCreate.Code, qarCreate.Body.String())
	}
	var qar model.QueryAccessRequest
	_ = json.Unmarshal(qarCreate.Body.Bytes(), &qar)

	// Team lead lists scope=approvable and sees the pending request!
	qList := doBearer(t, router, http.MethodGet, "/query-access-requests?scope=approvable", leadTok)
	if qList.Code != http.StatusOK {
		t.Fatalf("lead scope=approvable = %d %s", qList.Code, qList.Body.String())
	}
	var qListResp model.QueryAccessRequestListResponse
	_ = json.Unmarshal(qList.Body.Bytes(), &qListResp)
	if len(qListResp.Items) != 1 || qListResp.Items[0].ID != qar.ID || qListResp.Items[0].ApprovalWorkflow == nil || !qListResp.Items[0].ApprovalWorkflow.CanApproveCurrentStage {
		t.Fatalf("lead scope=approvable unexpected items: %+v", qListResp.Items)
	}
	// Lead approves Stage 1 -> stays pending -> Admin approves Stage 2 -> approved!
	qs1 := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qar.ID), leadTok, `{"expectedStageOrder":1,"decisionNote":"lead ok"}`)
	if qs1.Code != http.StatusOK {
		t.Fatalf("qar stage 1 approve = %d %s", qs1.Code, qs1.Body.String())
	}
	var qarAfterS1 model.QueryAccessRequest
	_ = json.Unmarshal(qs1.Body.Bytes(), &qarAfterS1)
	if qarAfterS1.Status != model.QueryAccessRequestStatusPending {
		t.Fatalf("qar after stage 1 status = %q, want pending", qarAfterS1.Status)
	}
	qs2 := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", qar.ID), adminTok, `{"expectedStageOrder":2,"decisionNote":"admin ok"}`)
	if qs2.Code != http.StatusOK {
		t.Fatalf("qar stage 2 approve = %d %s", qs2.Code, qs2.Body.String())
	}
	var qarAfterS2 model.QueryAccessRequest
	_ = json.Unmarshal(qs2.Body.Bytes(), &qarAfterS2)
	if qarAfterS2.Status != model.QueryAccessRequestStatusApproved {
		t.Fatalf("qar after stage 2 status = %q, want approved", qarAfterS2.Status)
	}

	// 5. IM Interactive Callback multi-stage stepOrder advancement & anti-replay (409 change_spec_changed).
	const slackSecret = "v1230-slack-signing-secret-xyz"
	cbCreate := doBearerWithBody(t, router, http.MethodPost, "/admin/im-callbacks", adminTok, fmt.Sprintf(`{
		"name":"V1230 Slack","provider":"slack","expectedTenantId":"T_V1230","signingSecret":%q
	}`, slackSecret))
	if cbCreate.Code != http.StatusCreated {
		t.Fatalf("create im callback = %d %s", cbCreate.Code, cbCreate.Body.String())
	}
	var cbCfg model.IMCallbackConfig
	_ = json.Unmarshal(cbCreate.Body.Bytes(), &cbCfg)
	for _, bind := range []struct {
		uid uint64
		ext string
	}{{leadID, "U_LEAD_1"}, {adminID, "U_ADMIN_1"}} {
		bRec := doBearerWithBody(t, router, http.MethodPost, "/admin/im-identities", adminTok, fmt.Sprintf(`{
			"userId":%d,"provider":"slack","externalTenantId":"T_V1230","externalUserId":%q
		}`, bind.uid, bind.ext))
		if bRec.Code != http.StatusCreated {
			t.Fatalf("bind IM identity %s = %d %s", bind.ext, bRec.Code, bRec.Body.String())
		}
	}

	imChgCreate := doBearerWithBody(t, router, http.MethodPost, "/changes", reqTok, fmt.Sprintf(`{
		"title":"IM Multi-Stage Change","description":"im card flow","changeType":"config","riskLevel":"medium","scopeEnvironmentId":%d,"owningTeamId":%d
	}`, stgEnvID, teamID))
	var imChg model.ChangeRequest
	_ = json.Unmarshal(imChgCreate.Body.Bytes(), &imChg)
	imSub := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", imChg.ID), reqTok)
	_ = json.Unmarshal(imSub.Body.Bytes(), &imChg)

	sendSlackStageAction := func(extUser, trigID string, version uint64, stepOrder int) *httptest.ResponseRecorder {
		valJSON := fmt.Sprintf(`{"entityType":"change_request","entityId":%d,"entityVersion":%d,"stepOrder":%d,"action":"approve"}`, imChg.ID, version, stepOrder)
		payloadObj := map[string]any{
			"type":       "block_actions",
			"trigger_id": trigID,
			"team":       map[string]any{"id": "T_V1230"},
			"user":       map[string]any{"id": extUser},
			"actions": []map[string]any{{
				"action_id": "controlhub_approve",
				"action_ts": fmt.Sprintf("%d.001", time.Now().Unix()),
				"value":     valJSON,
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

	// Stage 1 via Slack as Team Lead -> 200, stays pending_approval.
	imS1 := sendSlackStageAction("U_LEAD_1", "trig-s1", imChg.Version, 1)
	if imS1.Code != http.StatusOK || !strings.Contains(imS1.Body.String(), `"outcome":"pending_approval"`) {
		t.Fatalf("IM stage 1 approve = %d %s", imS1.Code, imS1.Body.String())
	}
	// Stale Stage 1 replay with new trigger_id -> 409 change_spec_changed!
	imStale := sendSlackStageAction("U_ADMIN_1", "trig-s1-stale", imChg.Version+1, 1)
	if imStale.Code != http.StatusConflict || !strings.Contains(imStale.Body.String(), "change_spec_changed") {
		t.Fatalf("IM stale stage 1 = %d %s, want 409 change_spec_changed", imStale.Code, imStale.Body.String())
	}
	// Stage 2 via Slack as Admin -> 200, finalized approved!
	imS2 := sendSlackStageAction("U_ADMIN_1", "trig-s2", imChg.Version+1, 2)
	if imS2.Code != http.StatusOK || !strings.Contains(imS2.Body.String(), `"outcome":"approved"`) {
		t.Fatalf("IM stage 2 approve = %d %s", imS2.Code, imS2.Body.String())
	}
}

func TestV1230_ScheduledExecution_ArmCancelManualSupersedeAndWorkerHolds(t *testing.T) {
	db, router, parts := setupV1230TestServer(t, "ch_v1230_sched_it")
	if parts.ScheduledChangeExecWorker == nil {
		t.Fatal("expected serverboot Parts.ScheduledChangeExecWorker to be wired")
	}
	_, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	stgDB := seedV1202DBResource(t, db, "v1230-sched-stg-db", "Sched Staging MySQL", "mysql", stgEnvID, ownerID, "10.23.2.10", 3306)
	adminID := seedV160W2UserWithAccessMode(t, db, "v1230-sched-admin@example.com", "Sched Admin", "admin", "global")
	edID := seedV160W2UserWithAccessMode(t, db, "v1230-sched-ed@example.com", "Sched Editor", "editor", "global")
	adminTok := mustLogin(t, router, "v1230-sched-admin@example.com", "secret123")
	edTok := mustLogin(t, router, "v1230-sched-ed@example.com", "secret123")

	// Seed an active DB execution credential pinned to stgDB (host/port aligned with resource profile).
	credRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port, allowed_databases_json, allowed_modes_json,
			secret_ref, dsn_ciphertext, key_id, policy_version, version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1230-sched-cred', ?, 'mysql', '10.23.2.10', 3306, JSON_ARRAY('appdb'), JSON_ARRAY('mysql_instant'),
		          REPEAT('a', 32), 'cv1.k1.stub', 'k1', 1, 1, ?, ?, ?, ?)
	`, stgDB, adminID, now, now, now)
	credID64, _ := credRes.LastInsertId()
	credID := uint64(credID64)

	// Helper to seed an approved managed_sql change with matching precheck & compiled plan.
	seedApprovedManagedChange := func(title, planSHA string) uint64 {
		cRec := doBearerWithBody(t, router, http.MethodPost, "/changes", edTok, fmt.Sprintf(`{
			"title":%q,"description":"scheduled ddl","changeType":"database_ddl","executionKind":"managed_sql","riskLevel":"low",
			"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,
			"sqlPrecheck":{"engine":"mysql","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}
		}`, title, stgDB, stgEnvID, ownerID))
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create managed change = %d %s", cRec.Code, cRec.Body.String())
		}
		var chg model.ChangeRequest
		_ = json.Unmarshal(cRec.Body.Bytes(), &chg)
		precheckID := chg.LatestSQLPrecheck.ID

		planRes := mustExecResult(t, db, `
			INSERT INTO change_sql_execution_plans (
				change_request_id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
				physical_engine, server_flavor, engine_version, target_resource_id, target_environment_tier,
				database_name, schema_name, exec_credential_id, exec_credential_policy_version, execution_mode,
				rendered_steps_json, bounds_json, created_by_user_id, created_at
			) VALUES (?, ?, ?, ?, ?,
			          'mysql', 'mysql_80', '8.0.40', ?, 'staging',
			          'appdb', '', ?, 1, 'mysql_instant',
			          JSON_ARRAY(JSON_OBJECT('ordinal', 1, 'kind', 'ddl', 'ddlSubKind', 'mysql_instant', 'sql', 'ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL')),
			          JSON_OBJECT('maxLagMs', 5000), ?, ?)
		`, chg.ID, precheckID, chg.SpecSHA256, chg.LatestSQLPrecheck.SQLSHA256, planSHA, stgDB, credID, edID, now)
		planID64, _ := planRes.LastInsertId()
		mustExec(t, db, `
			UPDATE change_requests
			SET status = 'approved', approved_by_user_id = ?, approved_at = ?, approval_expires_at = ?,
			    approved_sql_precheck_id = ?, approved_sql_execution_plan_id = ?, version = version + 1
			WHERE id = ?
		`, adminID, now, now.Add(48*time.Hour), precheckID, planID64, chg.ID)
		return chg.ID
	}

	planSHA1 := strings.Repeat("1", 64)
	chg1 := seedApprovedManagedChange("Scheduled Change Worker Flow", planSHA1)

	// 1. Create upcoming maintenance window and arm schedule via API.
	mwRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminTok, fmt.Sprintf(`{
		"windowKind":"maintenance_window","name":"V1230 Maint Window",
		"startsAt":%q,"endsAt":%q,"scopeEnvironmentId":%d
	}`, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(6*time.Hour).Format(time.RFC3339), stgEnvID))
	if mwRec.Code != http.StatusCreated {
		t.Fatalf("create maintenance window = %d %s", mwRec.Code, mwRec.Body.String())
	}
	var mw model.GovernanceWindow
	_ = json.Unmarshal(mwRec.Body.Bytes(), &mw)

	schedAt := now.Add(30 * time.Minute).Format(time.RFC3339)
	armRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chg1), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"scheduledWindowId":%d,"expectedPlanSha256":%q
	}`, schedAt, mw.ID, planSHA1))
	if armRec.Code != http.StatusOK {
		t.Fatalf("arm schedule = %d %s", armRec.Code, armRec.Body.String())
	}
	var armedChg model.ChangeRequest
	_ = json.Unmarshal(armRec.Body.Bytes(), &armedChg)
	if armedChg.ScheduledExecution == nil || armedChg.ScheduledExecution.Status != model.ChangeScheduleStatusArmed {
		t.Fatalf("expected armed schedule, got %+v", armedChg.ScheduledExecution)
	}

	// 2. Cancel armed schedule via API -> cancelled.
	cancelRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule/cancel", chg1), edTok, `{"reason":"reschedule"}`)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel schedule = %d %s", cancelRec.Code, cancelRec.Body.String())
	}
	var cancelledChg model.ChangeRequest
	_ = json.Unmarshal(cancelRec.Body.Bytes(), &cancelledChg)
	if cancelledChg.ScheduledExecution == nil || cancelledChg.ScheduledExecution.Status != model.ChangeScheduleStatusCancelled {
		t.Fatalf("expected cancelled schedule, got %+v", cancelledChg.ScheduledExecution)
	}

	// 3. Re-arm, make due immediately, and verify Worker Hold #1: active change_freeze -> held_freeze + outbox event!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chg1), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"scheduledWindowId":%d,"expectedPlanSha256":%q
	}`, schedAt, mw.ID, planSHA1)); rec.Code != http.StatusOK {
		t.Fatalf("re-arm schedule = %d %s", rec.Code, rec.Body.String())
	}
	frzRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminTok, fmt.Sprintf(`{
		"windowKind":"change_freeze","name":"V1230 Active Freeze",
		"startsAt":%q,"endsAt":%q,"scopeEnvironmentId":%d
	}`, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339), stgEnvID))
	var frz model.GovernanceWindow
	_ = json.Unmarshal(frzRec.Body.Bytes(), &frz)

	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = ? WHERE id = ?`, now.Add(-10*time.Second), chg1)
	if processed, err := parts.ScheduledChangeExecWorker.ProcessOnce(t.Context()); err != nil || processed != 1 {
		t.Fatalf("ProcessOnce (freeze) = (%d, %v), want (1, nil)", processed, err)
	}
	var gotStatus string
	_ = db.QueryRow(`SELECT schedule_status FROM change_requests WHERE id = ?`, chg1).Scan(&gotStatus)
	if gotStatus != model.ChangeScheduleStatusHeldFreeze {
		t.Fatalf("schedule_status after freeze = %q, want held_freeze", gotStatus)
	}
	var heldOutbox int
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'change.schedule_held' AND aggregate_id = ?`, chg1).Scan(&heldOutbox)
	if heldOutbox != 1 {
		t.Fatalf("expected 1 change.schedule_held outbox event, got %d", heldOutbox)
	}

	// 4. Cancel freeze, seed critical replication lag snapshot, re-arm due -> held_lag!
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", frz.ID), adminTok, `{"reason":"freeze over"}`)
	diagCredRes := mustExecResult(t, db, `
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1230-diag-cred', 'mysql', 'diagnostic_ro', REPEAT('b', 32), 'cv1.k1.stub', 'k1', 1, ?, ?, ?, ?)
	`, adminID, now, now, now)
	diagCredID, _ := diagCredRes.LastInsertId()
	mustExec(t, db, `
		INSERT INTO db_diagnostic_targets (
			resource_id, engine, bound_host, bound_port, diag_credential_id, thresholds_json, enabled, target_generation, created_by_user_id, created_at, updated_at
		) VALUES (?, 'mysql', '10.23.2.10', 3306, ?, JSON_OBJECT(), 1, 1, ?, ?, ?)
	`, stgDB, diagCredID, adminID, now, now)
	mustExec(t, db, `
		INSERT INTO db_diagnostic_snapshots (
			resource_id, target_generation, engine, server_flavor, captured_at, status, replication_lag_ms, summary_json
		) VALUES (?, 1, 'mysql', 'mysql_80', ?, 'warning', 9500, JSON_OBJECT())
	`, stgDB, now)

	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chg1), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"scheduledWindowId":%d,"expectedPlanSha256":%q
	}`, schedAt, mw.ID, planSHA1)); rec.Code != http.StatusOK {
		t.Fatalf("re-arm for lag check = %d %s", rec.Code, rec.Body.String())
	}
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = ? WHERE id = ?`, now.Add(-10*time.Second), chg1)
	if processed, err := parts.ScheduledChangeExecWorker.ProcessOnce(t.Context()); err != nil || processed != 1 {
		t.Fatalf("ProcessOnce (lag) = (%d, %v), want (1, nil)", processed, err)
	}
	_ = db.QueryRow(`SELECT schedule_status FROM change_requests WHERE id = ?`, chg1).Scan(&gotStatus)
	if gotStatus != model.ChangeScheduleStatusHeldLag {
		t.Fatalf("schedule_status after lag = %q, want held_lag", gotStatus)
	}

	// 5. Clear lag -> re-arm due -> ProcessOnce dispatches execution!
	mustExec(t, db, `UPDATE db_diagnostic_snapshots SET status = 'healthy', replication_lag_ms = 50 WHERE resource_id = ?`, stgDB)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chg1), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"scheduledWindowId":%d,"expectedPlanSha256":%q
	}`, schedAt, mw.ID, planSHA1)); rec.Code != http.StatusOK {
		t.Fatalf("re-arm for clean dispatch = %d %s", rec.Code, rec.Body.String())
	}
	mustExec(t, db, `UPDATE change_requests SET scheduled_execute_at = ? WHERE id = ?`, now.Add(-10*time.Second), chg1)
	if processed, err := parts.ScheduledChangeExecWorker.ProcessOnce(t.Context()); err != nil || processed != 1 {
		t.Fatalf("ProcessOnce (dispatch) = (%d, %v), want (1, nil)", processed, err)
	}
	var chgStatus, execStatus string
	_ = db.QueryRow(`SELECT status, schedule_status FROM change_requests WHERE id = ?`, chg1).Scan(&chgStatus, &gotStatus)
	_ = db.QueryRow(`SELECT status FROM change_sql_executions WHERE change_request_id = ?`, chg1).Scan(&execStatus)
	if chgStatus != model.ChangeStatusExecuting || gotStatus != model.ChangeScheduleStatusDispatched || execStatus != model.SQLExecStatusQueued {
		t.Fatalf("after dispatch: chgStatus=%q schedStatus=%q execStatus=%q", chgStatus, gotStatus, execStatus)
	}

	// 6. Manual Execute Now supersedes an armed schedule cleanly!
	// Complete chg1's execution through the real terminal worker path and verify
	// its cluster maintenance lock is cleanly released before admitting chg2.
	execRepo := mysql.NewSQLExecRepository(db)
	claimed1, err := execRepo.ClaimNextQueuedExecution(t.Context(), "v1230-test-worker", 60*time.Second)
	if err != nil || claimed1 == nil || claimed1.ChangeRequestID != chg1 {
		t.Fatalf("ClaimNextQueuedExecution for chg1 = (%+v, %v)", claimed1, err)
	}
	if err := execRepo.FinalizeExecutionWithAudit(t.Context(), service.SQLExecFinalizeInput{
		ExecutionID:     claimed1.ExecutionID,
		ChangeRequestID: claimed1.ChangeRequestID,
		LeaseToken:      claimed1.LeaseToken,
		AttemptEpoch:    claimed1.AttemptEpoch,
		Outcome:         model.SQLExecStatusSucceeded,
		RowsMatched:     1,
		RowsAffected:    1,
		Now:             time.Now().UTC().Truncate(time.Microsecond),
	}); err != nil {
		t.Fatalf("FinalizeExecutionWithAudit for chg1: %v", err)
	}
	var remainingLocks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_cluster_maintenance_locks WHERE holder_execution_id = ?`, claimed1.ExecutionID).Scan(&remainingLocks); err != nil || remainingLocks != 0 {
		t.Fatalf("expected cluster lock released after chg1 terminal finalization, got count=%d err=%v", remainingLocks, err)
	}
	planSHA2 := strings.Repeat("2", 64)
	chg2 := seedApprovedManagedChange("Manual Supersede Scheduled Change", planSHA2)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution/schedule", chg2), edTok, fmt.Sprintf(`{
		"scheduledExecuteAt":%q,"expectedPlanSha256":%q
	}`, schedAt, planSHA2)); rec.Code != http.StatusOK {
		t.Fatalf("arm chg2 = %d %s", rec.Code, rec.Body.String())
	}
	manRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", chg2), edTok, fmt.Sprintf(`{
		"expectedPlanSha256":%q
	}`, planSHA2))
	if manRec.Code != http.StatusCreated {
		t.Fatalf("manual admit chg2 = %d %s", manRec.Code, manRec.Body.String())
	}
	var reason sql.NullString
	_ = db.QueryRow(`SELECT schedule_status, schedule_status_reason FROM change_requests WHERE id = ?`, chg2).Scan(&gotStatus, &reason)
	if gotStatus != model.ChangeScheduleStatusCancelled || reason.String != "superseded_by_manual_admit" {
		t.Fatalf("manual supersede = status:%q reason:%q, want cancelled/superseded_by_manual_admit", gotStatus, reason.String)
	}
}
