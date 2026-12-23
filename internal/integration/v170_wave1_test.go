//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestV170Wave1_Migration00061DownGuard(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v170_w1_down_guard")
	adminID := insertAuthzTestUser(t, db, "v170-guard-admin@example.com", "admin")

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	assertDownBlocked := func(label string) {
		t.Helper()
		err := goose.DownTo(db, ".", 60)
		if err == nil {
			t.Fatalf("%s: expected guard_v170_phase3_down to refuse downgrade to 60", label)
		}
		if !strings.Contains(err.Error(), "00061") {
			t.Fatalf("%s: unexpected downgrade error: %v", label, err)
		}
	}

	// 1. team_sql_snippets row blocks downgrade.
	if _, err := db.Exec(`
		INSERT INTO team_sql_snippets (
			name, description, engine_type, statement, tags_json, is_global,
			version, created_by_user_id, created_at, updated_at
		) VALUES ('guard-snip', '', 'mysql', 'SELECT 1', JSON_ARRAY(), 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID); err != nil {
		t.Fatalf("insert team_sql_snippets guard fixture: %v", err)
	}
	assertDownBlocked("team_sql_snippets row")
	if _, err := db.Exec(`DELETE FROM team_sql_snippets`); err != nil {
		t.Fatalf("clear team_sql_snippets: %v", err)
	}

	// 2. change_sql_prechecks row (and change_requests.approved_sql_precheck_id) blocks downgrade.
	now := time.Now().UTC().Truncate(time.Microsecond)
	crRes, err := db.Exec(`
		INSERT INTO change_requests (
			change_key, title, description, change_type, risk_level, status,
			spec_sha256, requester_user_id, version, created_at, updated_at
		) VALUES ('CHG-GUARD-00061', 'Guard Change', 'desc', 'database_ddl', 'low', 'draft', ?, ?, 1, ?, ?)
	`, make([]byte, 32), adminID, now, now)
	if err != nil {
		t.Fatalf("insert change_request guard fixture: %v", err)
	}
	crID, _ := crRes.LastInsertId()
	preRes, err := db.Exec(`
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, sql_text, sql_sha256,
			statement_count, risk_level, has_critical_findings, findings_truncated,
			findings_json, live_check_status, created_by_user_id, created_at
		) VALUES (?, ?, 'mysql', 'SELECT 1', ?, 1, 'low', 0, 0, JSON_ARRAY(), 'not_requested', ?, UTC_TIMESTAMP(6))
	`, crID, strings.Repeat("a", 64), strings.Repeat("b", 64), adminID)
	if err != nil {
		t.Fatalf("insert change_sql_prechecks guard fixture: %v", err)
	}
	preID, _ := preRes.LastInsertId()
	assertDownBlocked("change_sql_prechecks row")

	// Link approved_sql_precheck_id and verify guard still blocks.
	if _, err := db.Exec(`UPDATE change_requests SET approved_sql_precheck_id = ? WHERE id = ?`, preID, crID); err != nil {
		t.Fatalf("link approved_sql_precheck_id: %v", err)
	}
	assertDownBlocked("approved_sql_precheck_id linked")

	// Clear Phase 3 state and verify clean DownTo(60) -> UpTo(61).
	if _, err := db.Exec(`UPDATE change_requests SET approved_sql_precheck_id = NULL WHERE id = ?`, crID); err != nil {
		t.Fatalf("unlink approved_sql_precheck_id: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM change_sql_prechecks`); err != nil {
		t.Fatalf("clear change_sql_prechecks: %v", err)
	}
	if err := goose.DownTo(db, ".", 60); err != nil {
		t.Fatalf("clean goose.DownTo(60) failed: %v", err)
	}
	if err := goose.UpTo(db, ".", 61); err != nil {
		t.Fatalf("re-apply goose.UpTo(61) failed: %v", err)
	}
}

func TestV170Wave1_SQLPrecheck_LiveMySQLReadOnly_AndCriticalApprovalGate(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v170_w1_precheck")
	adminDB := setupTestDB(t)

	// Create a separate target schema and strictly SELECT-only MySQL user to prove
	// zero writes and no EXPLAIN ANALYZE / raw DML are ever sent to the target DB.
	const targetSchema = "ch_v170_ro_target"
	const roUser = "v170_precheck_ro"
	const roPass = "v170-ro-pass-only"
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL,
			amount_cents BIGINT NOT NULL,
			KEY idx_orders_status (status)
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (id, status, amount_cents) VALUES
			(1, 'active', 1200),
			(2, 'active', 3400),
			(3, 'pending', 5600)
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, targetSchema, roUser))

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
	roCfg.DBName = targetSchema
	roCfg.MultiStatements = false
	const credRef = "V170_RO_TARGET_MYSQL"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+credRef, roCfg.FormatDSN())

	cfg := config.Config{
		JWTSecret:      "v170-wave1-precheck-jwt-secret-0123456789abcdef",
		BuildVersion:   "1.7.0",
		MetricsEnabled: true,
		MetricsToken:   "v170-metrics-token",
		Scheduler:      config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	// Find non-production (staging) environment + owner.
	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	// Register MySQL database_instance target CI + enabled non_prod_only query credential.
	now := time.Now().UTC().Truncate(time.Microsecond)
	resIns, err := db.Exec(`
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_instance', 'mysql', 'v170-ro-orders-db', 'Orders Staging DB', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stagingEnvID, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert db resource: %v", err)
	}
	targetID64, _ := resIns.LastInsertId()
	targetID := uint64(targetID64)
	mustExec(t, db, `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec) VALUES (?, 'mysql', '8.0', ?, ?, 'primary', '{}')`, targetID, dsnHost, dsnPort)
	seedCredentialRow(t, db, targetID, "mysql", credRef, true, string(model.QueryEnvPolicyNonProdOnly))

	// Seed global admin, two editors, and a viewer.
	adminID := seedV160W2UserWithAccessMode(t, db, "v170-admin@example.com", "Admin Reviewer", "admin", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "v170-editor-req@example.com", "Editor Requester", "editor", "global")
	editorRevID := seedV160W2UserWithAccessMode(t, db, "v170-editor-rev@example.com", "Editor Reviewer", "editor", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "v170-viewer@example.com", "Viewer User", "viewer", "global")

	adminTok := mustLogin(t, router, "v170-admin@example.com", "secret123")
	editorReqTok := mustLogin(t, router, "v170-editor-req@example.com", "secret123")
	editorRevTok := mustLogin(t, router, "v170-editor-rev@example.com", "secret123")
	viewerTok := mustLogin(t, router, "v170-viewer@example.com", "secret123")

	// 1. Stateless POST /changes/sql-lint: editor OK, viewer 403, chmp_* 403 machine_scope_denied.
	rec := doBearerWithBody(t, router, http.MethodPost, "/changes/sql-lint", editorReqTok, `{"engine":"mysql","sql":"UPDATE orders SET status = 'archived' WHERE status = 'active' AND 1 = 1 LIMIT 100"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint editor = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var lintResp model.SQLLintResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &lintResp); err != nil {
		t.Fatalf("decode lint response: %v", err)
	}
	if lintResp.HasCriticalFindings || lintResp.RiskLevel != "low" {
		t.Fatalf("expected non-tautology UPDATE with LIMIT to be low risk, got risk=%s critical=%v findings=%+v", lintResp.RiskLevel, lintResp.HasCriticalFindings, lintResp.Findings)
	}

	if rec := doBearerWithBody(t, router, http.MethodPost, "/changes/sql-lint", viewerTok, `{"engine":"mysql","sql":"SELECT 1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /changes/sql-lint = %d, want 403", rec.Code)
	}
	issued, err := parts.MachinePrincipals.Create(context.Background(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "v170-precheck-machine",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("create machine principal: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/changes/sql-lint", issued.Secret, `{"engine":"mysql","sql":"SELECT 1"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "machine_scope_denied") {
		t.Fatalf("machine POST /changes/sql-lint = %d body=%s, want 403 machine_scope_denied", rec.Code, rec.Body.String())
	}

	// 2. Create Change A (filtered non-critical UPDATE), attach LIVE MySQL read-only precheck using SELECT-only DB user!
	createChangeWithType := func(title, changeType string) model.ChangeRequest {
		t.Helper()
		payload := fmt.Sprintf(`{"title":%q,"description":"SQL change","changeType":%q,"riskLevel":"medium","resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d}`, title, changeType, targetID, stagingEnvID, ownerID)
		r := doBearerWithBody(t, router, http.MethodPost, "/changes", editorReqTok, payload)
		if r.Code != http.StatusCreated {
			t.Fatalf("create change %q = %d; body=%s", title, r.Code, r.Body.String())
		}
		var cr model.ChangeRequest
		if err := json.Unmarshal(r.Body.Bytes(), &cr); err != nil {
			t.Fatalf("decode change: %v", err)
		}
		return cr
	}
	createChange := func(title string) model.ChangeRequest {
		t.Helper()
		return createChangeWithType(title, "database_ddl")
	}

	changeA := createChange("Live Read-Only Precheck Filtered Update")
	attachBody := fmt.Sprintf(`{"engine":"mysql","sql":"UPDATE orders SET status = 'archived' WHERE id = 1 LIMIT 1","targetResourceId":%d}`, targetID)
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeA.ID), editorReqTok, attachBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /changes/%d/sql-prechecks = %d, want 201; body=%s", changeA.ID, rec.Code, rec.Body.String())
	}
	var preA model.ChangeSQLPrecheck
	if err := json.Unmarshal(rec.Body.Bytes(), &preA); err != nil {
		t.Fatalf("decode precheck A: %v", err)
	}
	if preA.LiveCheckStatus != model.LiveCheckStatusSucceeded || preA.Impact == nil {
		t.Fatalf("expected live check succeeded with impact, got status=%s impact=%+v", preA.LiveCheckStatus, preA.Impact)
	}
	if len(preA.Impact.Tables) != 1 || !preA.Impact.Tables[0].Exists || preA.Impact.Tables[0].TableName != "orders" || preA.Impact.Tables[0].IndexCount < 2 {
		t.Fatalf("unexpected Tier A table impact: %+v", preA.Impact.Tables)
	}
	if len(preA.Impact.Explains) != 1 || preA.Impact.Explains[0].Status != model.ExplainImpactStatusSucceeded {
		t.Fatalf("expected Tier B synthesized SELECT EXPLAIN succeeded under SELECT-only user, got %+v", preA.Impact.Explains)
	}

	// Prove ZERO rows were modified in targetSchema.orders!
	var status1 string
	if err := adminDB.QueryRow(fmt.Sprintf(`SELECT status FROM %s.orders WHERE id = 1`, targetSchema)).Scan(&status1); err != nil {
		t.Fatalf("verify target table untouched: %v", err)
	}
	if status1 != "active" {
		t.Fatalf("ZERO-WRITE INVARIANT VIOLATED: target orders.id=1 status mutated to %q!", status1)
	}

	// Submit and approve Change A (non-critical precheck) -> binds approvedSqlPrecheckId automatically!
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeA.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit change A = %d; body=%s", rec.Code, rec.Body.String())
	}
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeA.ID), editorRevTok, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor approve non-critical change A = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var approvedA model.ChangeRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &approvedA)
	if approvedA.ApprovedSQLPrecheckID == nil || *approvedA.ApprovedSQLPrecheckID != preA.ID {
		t.Fatalf("approvedSqlPrecheckId = %v, want %d", approvedA.ApprovedSQLPrecheckID, preA.ID)
	}

	// Attaching a precheck after approval MUST fail with 409 change_invalid_transition!
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeA.ID), editorReqTok, `{"engine":"mysql","sql":"SELECT 1"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("attach on approved change = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}

	// 3. Create Change B with CRITICAL precheck (DROP TABLE orders) -> verify GET /changes/{id} latestSqlPrecheck,
	// non-admin 403, missing/mismatched ack 409 change_sql_critical_ack_required, IM one-click blocked, and admin ack OK!
	changeB := createChange("Critical Drop Table Change")
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeB.ID), editorReqTok, `{"engine":"mysql","sql":"DROP TABLE orders"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("attach critical precheck B = %d; body=%s", rec.Code, rec.Body.String())
	}
	var preB model.ChangeSQLPrecheck
	_ = json.Unmarshal(rec.Body.Bytes(), &preB)
	if !preB.HasCriticalFindings || preB.RiskLevel != "critical" {
		t.Fatalf("expected critical precheck B, got risk=%s critical=%v", preB.RiskLevel, preB.HasCriticalFindings)
	}

	// Verify GET /changes/{id} embeds latestSqlPrecheck summary and GET list/detail work for viewer!
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", changeB.ID), viewerTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer GET /changes/%d = %d; body=%s", changeB.ID, rec.Code, rec.Body.String())
	}
	var detailB model.ChangeRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &detailB)
	if detailB.LatestSQLPrecheck == nil || detailB.LatestSQLPrecheck.ID != preB.ID || !detailB.LatestSQLPrecheck.HasCriticalFindings {
		t.Fatalf("expected GET /changes/%d to embed latestSqlPrecheck=%d critical=true, got %+v", changeB.ID, preB.ID, detailB.LatestSQLPrecheck)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks", changeB.ID), viewerTok); rec.Code != http.StatusOK {
		t.Fatalf("viewer list sql-prechecks = %d", rec.Code)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks/%d", changeB.ID, preB.ID), viewerTok); rec.Code != http.StatusOK {
		t.Fatalf("viewer get sql-precheck detail = %d", rec.Code)
	}

	// Submit Change B.
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeB.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit change B = %d; body=%s", rec.Code, rec.Body.String())
	}

	// Non-admin reviewer cannot approve critical SQL change (403 forbidden).
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeB.ID), editorRevTok, fmt.Sprintf(`{"acknowledgeCriticalSql":true,"criticalPrecheckId":%d}`, preB.ID))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("editor approve critical SQL change = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	// Admin without acknowledgement -> 409 change_sql_critical_ack_required.
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeB.ID), adminTok, `{}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_sql_critical_ack_required") {
		t.Fatalf("admin approve without ack = %d body=%s, want 409 change_sql_critical_ack_required", rec.Code, rec.Body.String())
	}

	// Admin with acknowledgeCriticalSql=true but omitted criticalPrecheckId -> 409 change_sql_critical_ack_required (ADR-4).
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeB.ID), adminTok, `{"acknowledgeCriticalSql":true}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_sql_critical_ack_required") {
		t.Fatalf("admin approve incomplete ack = %d body=%s, want 409 change_sql_critical_ack_required", rec.Code, rec.Body.String())
	}

	// Admin with stale/wrong criticalPrecheckId (anti-TOCTOU) -> 409 change_sql_critical_ack_required.
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeB.ID), adminTok, fmt.Sprintf(`{"acknowledgeCriticalSql":true,"criticalPrecheckId":%d}`, preB.ID+999))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_sql_critical_ack_required") {
		t.Fatalf("admin approve wrong precheckId = %d body=%s, want 409 change_sql_critical_ack_required", rec.Code, rec.Body.String())
	}

	// IM one-click approval MUST also refuse critical SQL change with ErrChangeSQLCriticalAckRequired!
	imRepo := mysql.NewIMApprovalRepository(db)
	_, imErr := imRepo.ProcessIMChangeDecision(
		context.Background(),
		service.AuthenticatedUser{ID: adminID, Role: "admin"},
		changeB.ID,
		0,
		"approve",
		"",
		service.IMApprovalAuditContext{
			Provider:           "slack",
			CallbackConfigID:   1,
			ExternalUserIDHash: strings.Repeat("c", 64),
		},
		time.Now().UTC(),
	)
	if !errors.Is(imErr, service.ErrChangeSQLCriticalAckRequired) {
		t.Fatalf("IM one-click approve on critical SQL change err = %v, want ErrChangeSQLCriticalAckRequired", imErr)
	}

	// Admin with exact acknowledgeCriticalSql + criticalPrecheckId -> 200 OK!
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeB.ID), adminTok, fmt.Sprintf(`{"acknowledgeCriticalSql":true,"criticalPrecheckId":%d}`, preB.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin approve with exact critical ack = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var approvedB model.ChangeRequest
	_ = json.Unmarshal(rec.Body.Bytes(), &approvedB)
	if approvedB.ApprovedSQLPrecheckID == nil || *approvedB.ApprovedSQLPrecheckID != preB.ID {
		t.Fatalf("approvedB.approvedSqlPrecheckId = %v, want %d", approvedB.ApprovedSQLPrecheckID, preB.ID)
	}

	// Verify atomic audit_events recorded change.sql_precheck.attached and change.approved critical ack without raw SQL!
	var attachedAuditDetails, approvedAuditDetails string
	if err := db.QueryRow(`SELECT CAST(changes AS CHAR) FROM audit_events WHERE event_type = 'change.sql_precheck.attached' ORDER BY id DESC LIMIT 1`).Scan(&attachedAuditDetails); err != nil {
		t.Fatalf("lookup attach audit: %v", err)
	}
	if strings.Contains(attachedAuditDetails, "DROP TABLE") {
		t.Fatalf("audit details must NEVER leak raw SQL text: %s", attachedAuditDetails)
	}
	if err := db.QueryRow(`SELECT CAST(changes AS CHAR) FROM audit_events WHERE event_type = 'change.approved' ORDER BY id DESC LIMIT 1`).Scan(&approvedAuditDetails); err != nil {
		t.Fatalf("lookup approve audit: %v", err)
	}
	if !strings.Contains(approvedAuditDetails, `"change.acknowledgedCriticalPrecheckId"`) {
		t.Fatalf("expected critical ack metadata in change.approved audit, got %s", approvedAuditDetails)
	}

	// 4. Change C with ZERO prechecks approves 100% unchanged (v1.3.0 backward compatibility
	// for standard non-SQL change types), and attempting to attach a FIRST precheck post-submit
	// (pending_approval) is refused with 409!
	changeC := createChangeWithType("Zero Precheck Standard Change", "config")
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeC.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit change C = %d", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeC.ID), editorReqTok, `{"engine":"mysql","sql":"SELECT 1"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("first precheck attach on pending_approval = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeC.ID), editorRevTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("approve zero-precheck change C = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// 4b. Separation of Duties: precheck author cannot approve their own SQL payload via HTTP or IM!
	changeD := createChange("SoD Precheck Author Gate")
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeD.ID), editorRevTok, `{"engine":"mysql","sql":"UPDATE orders SET status = 'archived' WHERE id = 2 LIMIT 1"}`); rec.Code != http.StatusCreated {
		t.Fatalf("editorRev attach precheck D = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeD.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit change D = %d", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeD.ID), editorRevTok, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "self_approval_forbidden") {
		t.Fatalf("precheck author HTTP self-approve = %d body=%s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}
	if _, err := imRepo.ProcessIMChangeDecision(
		context.Background(),
		service.AuthenticatedUser{ID: editorRevID, Role: "editor"},
		changeD.ID, 0, "approve", "",
		service.IMApprovalAuditContext{Provider: "slack", CallbackConfigID: 1, ExternalUserIDHash: strings.Repeat("d", 64)},
		time.Now().UTC(),
	); !errors.Is(err, service.ErrSelfApprovalForbidden) {
		t.Fatalf("precheck author IM self-approve err = %v, want ErrSelfApprovalForbidden", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeD.ID), adminTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("independent admin approve change D = %d; body=%s", rec.Code, rec.Body.String())
	}

	// 4c. Post-submit SQL swap is rejected (409), while re-running identical sql_sha256 succeeds
	// and blocks IM one-click approval so Console review is required.
	changeE := createChange("Post-Submit Swap and IM Guard")
	const sqlE = "UPDATE orders SET status = 'archived' WHERE id = 2 LIMIT 1"
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeE.ID), editorReqTok, fmt.Sprintf(`{"engine":"mysql","sql":%q}`, sqlE)); rec.Code != http.StatusCreated {
		t.Fatalf("attach initial precheck E = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", changeE.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("submit change E = %d", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeE.ID), editorReqTok, `{"engine":"mysql","sql":"UPDATE orders SET status = 'archived' WHERE id = 3 LIMIT 1"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_invalid_transition") {
		t.Fatalf("post-submit SQL swap = %d body=%s, want 409 change_invalid_transition", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeE.ID), editorReqTok, fmt.Sprintf(`{"engine":"mysql","sql":%q}`, sqlE)); rec.Code != http.StatusCreated {
		t.Fatalf("post-submit identical sql_sha256 re-check = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	if _, err := imRepo.ProcessIMChangeDecision(
		context.Background(),
		service.AuthenticatedUser{ID: editorRevID, Role: "editor"},
		changeE.ID, 0, "approve", "",
		service.IMApprovalAuditContext{Provider: "slack", CallbackConfigID: 1, ExternalUserIDHash: strings.Repeat("e", 64)},
		time.Now().UTC(),
	); !errors.Is(err, service.ErrChangeSQLCriticalAckRequired) {
		t.Fatalf("IM approve after post-submit precheck err = %v, want ErrChangeSQLCriticalAckRequired", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", changeE.ID), editorRevTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("Console approve change E after post-submit recheck = %d; body=%s", rec.Code, rec.Body.String())
	}

	// 4d. Target binding enforcement: mismatched resourceId on bound change AND prod target on non-prod change -> 400!
	otherResIns, err := db.Exec(`
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_instance', 'mysql', 'v170-other-staging-db', 'Other Staging DB', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stagingEnvID, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert other staging db: %v", err)
	}
	otherStagingID, _ := otherResIns.LastInsertId()

	var prodEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	prodResIns, err := db.Exec(`
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_instance', 'mysql', 'v170-prod-db', 'Prod DB', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, prodEnvID, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert prod db: %v", err)
	}
	prodTargetID, _ := prodResIns.LastInsertId()

	changeBound := createChange("Bound Target Check")
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeBound.ID), editorReqTok, fmt.Sprintf(`{"engine":"mysql","sql":"SELECT 1","targetResourceId":%d}`, otherStagingID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched targetResourceId on bound change = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	unboundPayload := fmt.Sprintf(`{"title":"Unbound Staging Change","description":"desc","changeType":"database_ddl","riskLevel":"low","scopeEnvironmentId":%d,"scopeOwnerId":%d}`, stagingEnvID, ownerID)
	unboundRec := doBearerWithBody(t, router, http.MethodPost, "/changes", editorReqTok, unboundPayload)
	if unboundRec.Code != http.StatusCreated {
		t.Fatalf("create unbound staging change = %d; body=%s", unboundRec.Code, unboundRec.Body.String())
	}
	var changeUnbound model.ChangeRequest
	_ = json.Unmarshal(unboundRec.Body.Bytes(), &changeUnbound)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeUnbound.ID), editorReqTok, fmt.Sprintf(`{"engine":"mysql","sql":"SELECT 1","targetResourceId":%d}`, prodTargetID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("prod target on non-prod change = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 5. Verify /metrics exposes Phase 3 SQL precheck counters and histograms after real calls!
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer v170-metrics-token")
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", mRec.Code)
	}
	mBody := mRec.Body.String()
	for _, want := range []string{
		`controlhub_build_info{version="1.7.0"} 1`,
		`controlhub_sql_prechecks_total{engine="mysql",risk_level="low",result="live_succeeded"} 1`,
		`controlhub_sql_prechecks_total{engine="mysql",risk_level="critical",result="lint_only"} 1`,
		`controlhub_sql_precheck_duration_seconds_count{engine="mysql",mode="live_impact"} 1`,
		`controlhub_team_snippets_total{action="created",engine="mysql"} 0`,
	} {
		if !strings.Contains(mBody, want) {
			t.Fatalf("GET /metrics missing %q", want)
		}
	}

	// 6. Staging lint-only precheck MFA regression guard: with require_mfa_for_production_access = 1,
	// a non-MFA staging operator attaching a lint-only precheck (targetResourceId == nil) MUST be able
	// to read both GET /changes/{id}/sql-prechecks and GET /changes/{id}/sql-prechecks/{precheckId} (200 OK).
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)
	changeMFA := createChange("Staging Lint-Only Under Prod MFA Policy")
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", changeMFA.ID), editorReqTok, `{"engine":"mysql","sql":"UPDATE orders SET status = 'archived' WHERE id = 1 LIMIT 1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("non-MFA staging lint-only attach under prod MFA policy = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var preMFA model.ChangeSQLPrecheck
	_ = json.Unmarshal(rec.Body.Bytes(), &preMFA)
	if preMFA.TargetResourceID != nil || preMFA.TargetEnvironmentTier != nil {
		t.Fatalf("expected lint-only precheck with nil target fields, got targetID=%v tier=%v", preMFA.TargetResourceID, preMFA.TargetEnvironmentTier)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks", changeMFA.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("non-MFA staging list lint-only prechecks under prod MFA policy = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/sql-prechecks/%d", changeMFA.ID, preMFA.ID), editorReqTok); rec.Code != http.StatusOK {
		t.Fatalf("non-MFA staging get lint-only precheck under prod MFA policy = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestV170Wave1_TeamSQLSnippets_GovernanceUniquenessAndOptimisticLock(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v170_w1_snippets")
	cfg := config.Config{
		JWTSecret:      "v170-wave1-snippets-jwt-secret-0123456789abcdef",
		BuildVersion:   "1.7.0",
		MetricsEnabled: true,
		MetricsToken:   "v170-snip-metrics-token",
		Scheduler:      config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("lookup env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	// Seed a second owner for distinct team scope isolation.
	now := time.Now().UTC().Truncate(time.Microsecond)
	o2Res, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Team B Owner', 'v170-team-b-owner@example.com')`)
	if err != nil {
		t.Fatalf("insert second owner: %v", err)
	}
	o2ID64, _ := o2Res.LastInsertId()
	owner2ID := uint64(o2ID64)

	_ = seedV160W2UserWithAccessMode(t, db, "v170-snip-admin@example.com", "Global Admin", "admin", "global")
	scopedAdminID := seedV160W2UserWithAccessMode(t, db, "v170-snip-scoped-admin@example.com", "Scoped Admin", "admin", "scoped")
	editorTeamAID := seedV160W2UserWithAccessMode(t, db, "v170-snip-editor-a@example.com", "Editor A", "editor", "scoped")
	editorTeamBID := seedV160W2UserWithAccessMode(t, db, "v170-snip-editor-b@example.com", "Editor B", "editor", "scoped")
	_ = seedV160W2UserWithAccessMode(t, db, "v170-snip-viewer@example.com", "Viewer", "viewer", "global")

	teamAID := seedV160W2TeamWithScope(t, db, "v170-team-alpha", "Team Alpha", ownerID, envID, editorTeamAID)
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'lead', ?)`, teamAID, scopedAdminID, now); err != nil {
		t.Fatalf("add scoped admin to team A: %v", err)
	}
	teamBID := seedV160W2TeamWithScope(t, db, "v170-team-beta", "Team Beta", owner2ID, envID, editorTeamBID)

	adminTok := mustLogin(t, router, "v170-snip-admin@example.com", "secret123")
	scopedAdminTok := mustLogin(t, router, "v170-snip-scoped-admin@example.com", "secret123")
	editorATok := mustLogin(t, router, "v170-snip-editor-a@example.com", "secret123")
	editorBTok := mustLogin(t, router, "v170-snip-editor-b@example.com", "secret123")
	viewerTok := mustLogin(t, router, "v170-snip-viewer@example.com", "secret123")

	// 1. Global snippet creation: global admin succeeds; duplicate global name on same engine -> 409 team_snippet_conflict
	// (proves generated scope_uniqueness_key eliminates MySQL NULL != NULL duplicate bypass!).
	globalBody := `{"name":"Active Connections","description":"Read active queries","engineType":"mysql","statement":"SELECT 1 AS active_count","tags":["mysql","ops"],"isGlobal":true}`
	rec := doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", adminTok, globalBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create global snippet = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var globalSnip model.TeamSQLSnippet
	_ = json.Unmarshal(rec.Body.Bytes(), &globalSnip)
	if !globalSnip.IsGlobal || globalSnip.OwningTeamID != nil || globalSnip.Version != 1 {
		t.Fatalf("unexpected global snippet: %+v", globalSnip)
	}

	rec = doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", adminTok, globalBody)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "team_snippet_conflict") {
		t.Fatalf("duplicate global snippet = %d body=%s, want 409 team_snippet_conflict", rec.Code, rec.Body.String())
	}

	// Non-global-admin (scoped admin, editor, viewer) CANNOT create/update/delete global snippets!
	for name, tok := range map[string]string{"scoped_admin": scopedAdminTok, "editor": editorATok, "viewer": viewerTok} {
		if r := doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", tok, `{"name":"Blocked Global","engineType":"mysql","statement":"SELECT 1","isGlobal":true}`); r.Code != http.StatusForbidden {
			t.Fatalf("%s create global = %d, want 403; body=%s", name, r.Code, r.Body.String())
		}
		if r := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/query/team-snippets/%d", globalSnip.ID), tok, `{"expectedVersion":1,"name":"Hijacked"}`); r.Code != http.StatusForbidden {
			t.Fatalf("%s patch global = %d, want 403; body=%s", name, r.Code, r.Body.String())
		}
		if r := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/query/team-snippets/%d", globalSnip.ID), tok); r.Code != http.StatusForbidden {
			t.Fatalf("%s delete global = %d, want 403; body=%s", name, r.Code, r.Body.String())
		}
	}

	// 2. Mandatory read-only AST validation & Unicode C1/Cf/invisible-only rejection (never 500!).
	for name, body := range map[string]string{
		"mysql_dml":         fmt.Sprintf(`{"name":"Bad MySQL","engineType":"mysql","statement":"DELETE FROM orders WHERE id = 1","owningTeamId":%d}`, teamAID),
		"pg_ddl":            fmt.Sprintf(`{"name":"Bad PG","engineType":"postgresql","statement":"DROP TABLE users","owningTeamId":%d}`, teamAID),
		"clickhouse_url":    fmt.Sprintf(`{"name":"Bad CH URL","engineType":"clickhouse","statement":"SELECT * FROM url('http://169.254.169.254/latest/meta-data', 'RawBLOB')","owningTeamId":%d}`, teamAID),
		"clickhouse_out":    fmt.Sprintf(`{"name":"Bad CH Outfile","engineType":"clickhouse","statement":"SELECT 1 INTO OUTFILE '/tmp/pwn'","owningTeamId":%d}`, teamAID),
		"c1_control_name":   fmt.Sprintf(`{"name":"\u0098","engineType":"mysql","statement":"SELECT 1","owningTeamId":%d}`, teamAID),
		"invisible_cf_name": fmt.Sprintf(`{"name":"\u200b","engineType":"mysql","statement":"SELECT 1","owningTeamId":%d}`, teamAID),
		"combining_only":    fmt.Sprintf(`{"name":"\u05af","engineType":"mysql","statement":"SELECT 1","owningTeamId":%d}`, teamAID),
	} {
		r := doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", editorATok, body)
		if r.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 validation_failed, got %d body=%s", name, r.Code, r.Body.String())
		}
	}

	// 3. Team-scoped snippets:
	// Scoped Editor A restricted to (envID, ownerID) cannot escalate across all environments by omitting scopeEnvironmentId.
	escalateBody := fmt.Sprintf(`{"name":"Cross-Env Escalation","engineType":"clickhouse","statement":"SELECT 1 AS cnt LIMIT 10","owningTeamId":%d}`, teamAID)
	if r := doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", editorATok, escalateBody); r.Code != http.StatusNotFound {
		t.Fatalf("scoped editor A without scopeEnvironmentId = %d body=%s, want 404 team_snippet_not_found", r.Code, r.Body.String())
	}
	// With in-scope owningTeamId + scopeEnvironmentId, Editor A creates a ClickHouse snippet on Team A;
	// Editor B CANNOT read/patch/delete Team A snippets (404 team_snippet_not_found), but CAN see global snippets!
	teamASnipBody := fmt.Sprintf(`{"name":"ClickHouse Top Events","description":"Safe ClickHouse read","engineType":"clickhouse","statement":"SELECT 1 AS cnt LIMIT 10","tags":["clickhouse","triage"],"owningTeamId":%d,"scopeEnvironmentId":%d}`, teamAID, envID)
	rec = doBearerWithBody(t, router, http.MethodPost, "/query/team-snippets", editorATok, teamASnipBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("editor A create team snippet = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var teamASnip model.TeamSQLSnippet
	_ = json.Unmarshal(rec.Body.Bytes(), &teamASnip)

	// Editor B cannot see Team A snippet directly or in list.
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/query/team-snippets/%d", teamASnip.ID), editorBTok)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "team_snippet_not_found") {
		t.Fatalf("editor B get team A snippet = %d body=%s, want 404 team_snippet_not_found", rec.Code, rec.Body.String())
	}
	rec = doBearer(t, router, http.MethodGet, "/query/team-snippets", editorBTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor B list snippets = %d", rec.Code)
	}
	var listB model.TeamSQLSnippetListResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &listB)
	if len(listB.Items) != 1 || listB.Items[0].ID != globalSnip.ID {
		t.Fatalf("editor B should see strictly global snippet %d (not Team A %d), got %+v", globalSnip.ID, teamASnip.ID, listB.Items)
	}
	_ = teamBID

	// Filters (engine, tag, q) work for Editor A.
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/query/team-snippets?engine=clickhouse&teamId=%d&tag=triage&q=Top", teamAID), editorATok)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor A filtered list = %d; body=%s", rec.Code, rec.Body.String())
	}
	var filteredA model.TeamSQLSnippetListResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &filteredA)
	if len(filteredA.Items) != 1 || filteredA.Items[0].ID != teamASnip.ID {
		t.Fatalf("filtered list mismatch: %+v", filteredA.Items)
	}

	// 4. Optimistic locking (PATCH expectedVersion): stale version -> 409 team_snippet_conflict, exact version -> version 2!
	rec = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/query/team-snippets/%d", teamASnip.ID), editorATok, `{"expectedVersion":99,"name":"Stale Update"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "team_snippet_conflict") {
		t.Fatalf("stale expectedVersion patch = %d body=%s, want 409 team_snippet_conflict", rec.Code, rec.Body.String())
	}
	rec = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/query/team-snippets/%d", teamASnip.ID), editorATok, `{"expectedVersion":1,"name":"ClickHouse Top Events v2"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid expectedVersion patch = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var patchedA model.TeamSQLSnippet
	_ = json.Unmarshal(rec.Body.Bytes(), &patchedA)
	if patchedA.Version != 2 || patchedA.Name != "ClickHouse Top Events v2" {
		t.Fatalf("unexpected patched snippet: %+v", patchedA)
	}

	// 5. Delete Team A snippet & verify atomic audit_events omit raw SQL!
	if rec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/query/team-snippets/%d", teamASnip.ID), editorATok); rec.Code != http.StatusNoContent {
		t.Fatalf("delete team A snippet = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	for _, action := range []string{"team_snippet.created", "team_snippet.updated", "team_snippet.deleted"} {
		var details string
		if err := db.QueryRow(`SELECT CAST(changes AS CHAR) FROM audit_events WHERE event_type = ? ORDER BY id DESC LIMIT 1`, action).Scan(&details); err != nil {
			t.Fatalf("lookup audit %s: %v", action, err)
		}
		if strings.Contains(details, "SELECT 1 AS cnt") {
			t.Fatalf("audit %s leaked raw SQL: %s", action, details)
		}
	}

	// 6. Verify /metrics exposes controlhub_team_snippets_total counters!
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer v170-snip-metrics-token")
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", mRec.Code)
	}
	mBody := mRec.Body.String()
	for _, want := range []string{
		`controlhub_team_snippets_total{action="created",engine="mysql"} 1`,
		`controlhub_team_snippets_total{action="created",engine="clickhouse"} 1`,
		`controlhub_team_snippets_total{action="updated",engine="clickhouse"} 1`,
		`controlhub_team_snippets_total{action="deleted",engine="clickhouse"} 1`,
	} {
		if !strings.Contains(mBody, want) {
			t.Fatalf("GET /metrics missing %q", want)
		}
	}
}

func TestV170Wave1_SQLPrecheck_LivePostgreSQLReadOnly(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v170_w1_pg_precheck")
	pg := newPGDiscFixture(t)

	const pgCredRef = "V170_PG_PRECHECK_RO"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+pgCredRef,
		pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 5))

	cfg := config.Config{
		JWTSecret:      "v170-wave1-pg-precheck-jwt-secret-0123456789abcdef",
		BuildVersion:   "1.7.0",
		PGHTTPEntries:  true,
		MetricsEnabled: true,
		MetricsToken:   "v170-pg-metrics-token",
		Scheduler:      config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	resIns, err := db.Exec(`
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('database_instance', 'postgresql', 'v170-pg-orders-staging', 'PG Orders Staging', ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, stagingEnvID, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert pg resource: %v", err)
	}
	pgTargetID64, _ := resIns.LastInsertId()
	pgTargetID := uint64(pgTargetID64)
	mustExec(t, db, `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec) VALUES (?, 'postgresql', '16', ?, ?, 'primary', '{}')`, pgTargetID, pg.host, pg.port)
	insertPGCredential(t, db, pgTargetID, pg.db, "app", pgCredRef, true, string(model.QueryEnvPolicyNonProdOnly))

	_ = seedV160W2UserWithAccessMode(t, db, "v170-pg-editor@example.com", "PG Editor", "editor", "global")
	editorTok := mustLogin(t, router, "v170-pg-editor@example.com", "secret123")

	// Create a change request bound to the PostgreSQL staging resource.
	crRec := doBearerWithBody(t, router, http.MethodPost, "/changes", editorTok, fmt.Sprintf(
		`{"title":"PG Live Precheck Update","description":"Verify PG Tier A + Tier B read-only","changeType":"database_ddl","riskLevel":"medium","resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d}`,
		pgTargetID, stagingEnvID, ownerID,
	))
	if crRec.Code != http.StatusCreated {
		t.Fatalf("create PG change = %d; body=%s", crRec.Code, crRec.Body.String())
	}
	var cr model.ChangeRequest
	_ = json.Unmarshal(crRec.Body.Bytes(), &cr)

	// 1. Live PostgreSQL read-only precheck with SELECT-only ro_disc role:
	// Tier A inspects pg_catalog for app.orders; Tier B runs synthesized SELECT EXPLAIN.
	attachBody := fmt.Sprintf(
		`{"engine":"postgresql","sql":"UPDATE app.orders SET note = 'mutated' WHERE id = 1","targetResourceId":%d,"database":%q,"schema":"app"}`,
		pgTargetID, pg.db,
	)
	rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", cr.ID), editorTok, attachBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST PG sql-precheck = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var pre model.ChangeSQLPrecheck
	if err := json.Unmarshal(rec.Body.Bytes(), &pre); err != nil {
		t.Fatalf("decode PG precheck: %v", err)
	}
	if pre.LiveCheckStatus != model.LiveCheckStatusSucceeded || pre.Impact == nil {
		t.Fatalf("PG precheck liveCheckStatus = %q impact=%+v, want succeeded", pre.LiveCheckStatus, pre.Impact)
	}
	if pre.Impact.TargetEngine != "postgresql" || pre.Impact.DatabaseName != pg.db || pre.Impact.SchemaName != "app" {
		t.Fatalf("unexpected PG impact target context: %+v", pre.Impact)
	}
	if len(pre.Impact.Tables) != 1 || !pre.Impact.Tables[0].Exists || pre.Impact.Tables[0].Engine != "postgresql" || pre.Impact.Tables[0].TableName != "orders" || pre.Impact.Tables[0].IndexCount < 1 {
		t.Fatalf("unexpected PG Tier A table metadata: %+v", pre.Impact.Tables)
	}
	if len(pre.Impact.Explains) != 1 || pre.Impact.Explains[0].Status != model.ExplainImpactStatusSucceeded || len(pre.Impact.Explains[0].Nodes) == 0 {
		t.Fatalf("expected PG Tier B normalized EXPLAIN succeeded, got %+v", pre.Impact.Explains)
	}

	// 2. Prove ZERO rows were modified in real PostgreSQL app.orders!
	pgAdmin := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	defer pgAdmin.Close(context.Background())
	var note string
	if err := pgAdmin.QueryRow(context.Background(), `SELECT note FROM app.orders WHERE id = 1`).Scan(&note); err != nil {
		t.Fatalf("verify PG app.orders untouched: %v", err)
	}
	if note != "n1" {
		t.Fatalf("PG ZERO-WRITE INVARIANT VIOLATED: app.orders.id=1 note mutated to %q!", note)
	}

	// 3. Unbound PostgreSQL database returns controlled 404 query_connection_not_found (never HTTP 500).
	missingDBBody := fmt.Sprintf(
		`{"engine":"postgresql","sql":"SELECT id FROM app.orders LIMIT 1","targetResourceId":%d,"database":"nonexistent_db","schema":"app"}`,
		pgTargetID,
	)
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", cr.ID), editorTok, missingDBBody)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "query_connection_not_found") {
		t.Fatalf("missing PG connection = %d body=%s, want 404 query_connection_not_found", rec.Code, rec.Body.String())
	}
}
