//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
)

func TestLiveTierPromotionTOCTOU_RealMySQLGuardsAndAcyclicLocks(t *testing.T) {
	db, router, parts := setupV1230TestServer(t, "ch_plan006_toctou_it")
	adminDB := setupTestDB(t)

	const (
		targetSchema = "ch_plan006_exp_target"
		roUser       = "ch_plan006_exp_ro"
		roPass       = "plan006-export-ro-secret"
		credRef      = "PLAN006_EXPORT_TARGET_RO"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			amount_cents INT NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`INSERT INTO %s.orders (amount_cents) VALUES (4200), (9900)`, targetSchema))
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
	roDSN := roCfg.FormatDSN()

	prodEnvID, stgEnvID, ownerID := lookupEnvAndOwnerIDs(t, db)
	now := time.Now().UTC().Truncate(time.Microsecond)

	adminMFAEmail := "plan006-admin-mfa@example.com"
	adminMFAID := insertAuthzTestUser(t, db, adminMFAEmail, "admin")
	adminNoMFAEmail := "plan006-admin-nomfa@example.com"
	_ = insertAuthzTestUser(t, db, adminNoMFAEmail, "admin")
	editorReqEmail := "plan006-editor-req@example.com"
	editorReqID := insertAuthzTestUser(t, db, editorReqEmail, "editor")
	editorRevEmail := "plan006-editor-rev@example.com"
	editorRevID := insertAuthzTestUser(t, db, editorRevEmail, "editor")

	adminMFATok := mustLogin(t, router, adminMFAEmail, "secret123")
	adminNoMFATok := mustLogin(t, router, adminNoMFAEmail, "secret123")
	editorReqTok := mustLogin(t, router, editorReqEmail, "secret123")
	editorRevTok := mustLogin(t, router, editorRevEmail, "secret123")

	// Enroll real TOTP MFA for adminMFA so we can generate valid Step-Up TOTP codes.
	enrollRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/enroll", adminMFATok, nil)
	if enrollRec.Code != http.StatusOK {
		t.Fatalf("enroll adminMFA totp = %d body=%s", enrollRec.Code, enrollRec.Body.String())
	}
	var enrollOut struct {
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(enrollRec.Body).Decode(&enrollOut); err != nil || enrollOut.Secret == "" {
		t.Fatalf("decode enroll secret err=%v secret=%q", err, enrollOut.Secret)
	}
	codeNow, err := totp.GenerateCode(enrollOut.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate initial totp: %v", err)
	}
	if verRec := doWave2JSON(t, router, http.MethodPost, "/me/mfa/totp/verify", adminMFATok, map[string]any{"code": codeNow}); verRec.Code != http.StatusOK {
		t.Fatalf("verify adminMFA totp = %d body=%s", verRec.Code, verRec.Body.String())
	}
	mustExec(t, db, `UPDATE user_mfa_totp SET last_used_step = last_used_step - 2 WHERE user_id = ?`, adminMFAID)

	// Enable production MFA enforcement workspace-wide.
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)

	// Create team for multi-stage workflow.
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminMFATok, fmt.Sprintf(`{"slug":"plan006-team","name":"Plan 006 Team","ownerId":%d}`, ownerID))
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create team = %d body=%s", teamRec.Code, teamRec.Body.String())
	}
	var team model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", team.ID, editorRevID), adminMFATok, `{"role":"lead"}`); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("add team lead = %d body=%s", rec.Code, rec.Body.String())
	}

	// Create staging DB CI bound to all test tickets.
	resRepo := mysql.NewResourceRepository(db)
	dbCI, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "plan006-movable-mysql", DisplayName: "Plan 006 Movable MySQL", ResourceType: "database_instance",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create staging db CI: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), dbCI.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert db profile: %v", err)
	}

	// Bind query credential + disclosure policy so we can create real staging data export tickets.
	if rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+credRef, adminMFATok, map[string]any{"dsn": roDSN}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("upsert query credential secret = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", dbCI.ID), adminMFATok, map[string]any{
		"credentialRef": credRef, "enabled": true, "environmentPolicy": "all_environments", "confirmAllEnvironments": true,
	}); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("bind target credential = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, col := range []string{"id", "amount_cents"} {
		if rec := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminMFATok, map[string]any{
			"targetResourceId": dbCI.ID, "databaseName": targetSchema, "objectName": "orders", "columnName": col, "mode": "raw_copy_allowed",
		}); rec.Code != http.StatusCreated {
			t.Fatalf("create disclosure policy %s = %d body=%s", col, rec.Code, rec.Body.String())
		}
	}

	// --- Seed tickets WHILE dbCI is still in STAGING ---

	// (A) Single-stage staging change (pending_approval).
	createAndSubmitChange := func(title, risk string) model.ChangeRequest {
		t.Helper()
		cRec := doBearerWithBody(t, router, http.MethodPost, "/changes", editorReqTok, fmt.Sprintf(`{
			"title":%q,"description":"plan 006 live tier test","changeType":"config","riskLevel":%q,
			"resourceId":%d,"scopeEnvironmentId":%d,"scopeOwnerId":%d,"owningTeamId":%d
		}`, title, risk, dbCI.ID, stgEnvID, ownerID, team.ID))
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create change %q = %d body=%s", title, cRec.Code, cRec.Body.String())
		}
		var chg model.ChangeRequest
		_ = json.Unmarshal(cRec.Body.Bytes(), &chg)
		subRec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", chg.ID), editorReqTok)
		if subRec.Code != http.StatusOK {
			t.Fatalf("submit change %q = %d body=%s", title, subRec.Code, subRec.Body.String())
		}
		_ = json.Unmarshal(subRec.Body.Bytes(), &chg)
		return chg
	}

	chgSingle := createAndSubmitChange("Plan006 Single-Stage Staging Change", model.ChangeRiskLow)
	chgStart := createAndSubmitChange("Plan006 Pre-Approved Staging Change", model.ChangeRiskLow)
	// Approve chgStart while dbCI is still in staging (editorRev without MFA is allowed for staging low-risk).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chgStart.ID), editorRevTok, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("pre-approve staging chgStart = %d body=%s", rec.Code, rec.Body.String())
	}

	// (B) 2-stage staging workflow policy -> submit chgMulti while dbCI is still in staging.
	polRec := doBearerWithBody(t, router, http.MethodPost, "/admin/approval-workflows", adminMFATok, fmt.Sprintf(`{
		"name":"Plan006 Staging Two-Stage",
		"ticketKind":"change_request",
		"enabled":true,
		"priority":10,
		"environmentTier":"staging",
		"minRiskLevel":"low",
		"autoApprove":false,
		"stages":[
			{"stageOrder":1,"label":"Lead Review","approverKind":"team_lead","approverTeamId":%d,"allowAdminFallback":true,"requireDistinctApprover":true},
			{"stageOrder":2,"label":"Admin Sign-Off","approverKind":"admin","allowAdminFallback":true,"requireDistinctApprover":true}
		]
	}`, team.ID))
	if polRec.Code != http.StatusCreated {
		t.Fatalf("create 2-stage policy = %d body=%s", polRec.Code, polRec.Body.String())
	}
	chgMulti := createAndSubmitChange("Plan006 Multi-Stage Staging Change", model.ChangeRiskLow)

	// (C) Active production change freeze targeting prodEnvID ONLY.
	freezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminMFATok, fmt.Sprintf(`{
		"windowKind":"change_freeze","name":"Plan006 Prod Freeze","reason":"Peak traffic freeze",
		"blockChanges":true,"allowEmergencyOverride":true,"scopeEnvironmentId":%d,
		"startsAt":%q,"endsAt":%q
	}`, prodEnvID, now.Add(-10*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339)))
	if freezeRec.Code != http.StatusCreated {
		t.Fatalf("create prod freeze = %d body=%s", freezeRec.Code, freezeRec.Body.String())
	}

	// (D) Two staging data export tickets: one stays pending_approval (expApprove),
	// one is approved & executed to status=ready before promotion (expDownload).
	submitExport := func(reason string) model.DataExportTicket {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/data-exports", editorReqTok, map[string]any{
			"targetResourceId": dbCI.ID, "databaseName": targetSchema,
			"statement": "SELECT id, amount_cents FROM orders ORDER BY id", "format": "csv", "maxRows": 100, "reason": reason,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("submit staging export %q = %d body=%s", reason, rec.Code, rec.Body.String())
		}
		var tk model.DataExportTicket
		_ = json.NewDecoder(rec.Body).Decode(&tk)
		return tk
	}
	expApprove := submitExport("plan006 staging export awaiting approval")
	expDownload := submitExport("plan006 staging export ready before promotion")

	// Approve expDownload while still staging (no Step-Up TOTP required on staging) and seed ready artifact.
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", expDownload.ID), adminMFATok, map[string]any{
		"expectedSpecSha256": expDownload.SpecSHA256,
	}); rec.Code != http.StatusOK {
		t.Fatalf("approve staging expDownload = %d body=%s", rec.Code, rec.Body.String())
	}
	// Run one worker cycle synchronously so expDownload becomes ready with a real encrypted artifact.
	claimed, err := parts.DataExportWorker.RunOnce(context.Background())
	if err != nil || !claimed {
		t.Fatalf("DataExportWorker.RunOnce: claimed=%v err=%v", claimed, err)
	}
	var readyStatus string
	if err := db.QueryRow(`SELECT status FROM data_export_requests WHERE id = ?`, expDownload.ID).Scan(&readyStatus); err != nil || readyStatus != model.DataExportStatusReady {
		t.Fatalf("expDownload status = %q err=%v, want ready", readyStatus, err)
	}

	// --- PROMOTE dbCI from STAGING -> PRODUCTION via UpdateResourceWithAudit ---
	if _, err := resRepo.UpdateResourceWithAudit(
		context.Background(),
		dbCI.ID,
		model.ResourceUpdateInput{EnvironmentID: &prodEnvID},
		adminMFAID,
		"resource.updated",
	); err != nil {
		t.Fatalf("UpdateResourceWithAudit promote staging->production: %v", err)
	}

	// --- Gate 1: IM callback approve & reject MUST fail closed with ErrIMCallbackProductionForbidden ---
	imRepo := mysql.NewIMApprovalRepository(db)
	imAudit := service.IMApprovalAuditContext{Provider: "slack", CallbackConfigID: 1, ExternalUserIDHash: "hash1"}
	for _, action := range []string{model.IMCallbackActionApprove, model.IMCallbackActionReject} {
		if _, err := imRepo.ProcessIMChangeDecision(
			context.Background(),
			service.AuthenticatedUser{ID: adminMFAID, Role: "admin"},
			chgSingle.ID, chgSingle.Version, action, "im attempt after promotion", imAudit, time.Now().UTC(),
		); !errors.Is(err, service.ErrIMCallbackProductionForbidden) {
			t.Fatalf("ProcessIMChangeDecision(%s) on promoted resource = %v, want ErrIMCallbackProductionForbidden", action, err)
		}
	}

	// --- Gate 2: Change Approve/Reject enforces admin + live MFA, and multi-stage outbox sets imApprovalEligible=false ---
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chgSingle.ID), editorRevTok, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("editor approve promoted change = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/reject", chgSingle.ID), editorRevTok, `{"reason":"nope"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("editor reject promoted change = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chgSingle.ID), adminNoMFATok, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("adminNoMFA approve promoted change = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/reject", chgSingle.ID), adminNoMFATok, `{"reason":"nope"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("adminNoMFA reject promoted change = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	// Stage 1 approval on chgMulti by adminMFA succeeds, and stage-2 outbox MUST mark imApprovalEligible=false & environmentTier="production".
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", chgMulti.ID), adminMFATok, `{"expectedStageOrder":1}`); rec.Code != http.StatusOK {
		t.Fatalf("adminMFA stage-1 approve chgMulti = %d body=%s", rec.Code, rec.Body.String())
	}
	var outboxPayloadRaw string
	if err := db.QueryRow(`
		SELECT payload_json
		  FROM ops_event_outbox
		 WHERE aggregate_type = 'change_request' AND aggregate_id = ? AND event_type = 'change.submitted'
		 ORDER BY id DESC LIMIT 1
	`, chgMulti.ID).Scan(&outboxPayloadRaw); err != nil {
		t.Fatalf("query stage-2 outbox payload: %v", err)
	}
	var outboxPayload struct {
		Summary map[string]any `json:"summary"`
	}
	if err := json.Unmarshal([]byte(outboxPayloadRaw), &outboxPayload); err != nil {
		t.Fatalf("unmarshal stage-2 outbox payload: %v", err)
	}
	if gotTier, _ := outboxPayload.Summary["environmentTier"].(string); gotTier != model.EnvironmentTierProduction {
		t.Fatalf("stage-2 outbox environmentTier = %q, want production (raw=%s)", gotTier, outboxPayloadRaw)
	}
	if gotEligible, _ := outboxPayload.Summary["imApprovalEligible"].(bool); gotEligible {
		t.Fatalf("stage-2 outbox imApprovalEligible = true, want false for promoted production resource (raw=%s)", outboxPayloadRaw)
	}

	// --- Gate 3: Change Start enforces live production MFA AND active production change freeze ---
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", chgStart.ID), editorReqTok, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("unenrolled editor start promoted change = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", chgStart.ID), adminMFATok, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_freeze_active") {
		t.Fatalf("adminMFA start promoted change under prod freeze = %d body=%s, want 409 change_freeze_active", rec.Code, rec.Body.String())
	}

	// --- Gate 4: Data Export Approve Step-Up TOCTOU & Download MFA ---
	expRepo := mysql.NewDataExportRepository(db)
	mfaAdminCtx := service.WithActorMFAState(context.Background(), true, true)
	// Direct repo call with stepUpVerified=false simulates concurrent promotion right after a staging preflight read.
	if _, err := expRepo.ApproveWithAudit(
		mfaAdminCtx,
		service.AuthenticatedUser{ID: adminMFAID, Role: "admin"},
		expApprove.ID, expApprove.SpecSHA256, "toctou attempt", false, time.Now().UTC(),
	); !errors.Is(err, service.ErrDataExportStepUpRequired) {
		t.Fatalf("DataExportRepository.ApproveWithAudit(stepUp=false) on promoted prod = %v, want ErrDataExportStepUpRequired", err)
	}
	// HTTP approve without TOTP fails 403 data_export_step_up_required; with valid TOTP succeeds.
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", expApprove.ID), adminMFATok, map[string]any{
		"expectedSpecSha256": expApprove.SpecSHA256,
	}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "data_export_step_up_required") {
		t.Fatalf("HTTP approve promoted export without TOTP = %d body=%s, want 403 data_export_step_up_required", rec.Code, rec.Body.String())
	}
	stepCode, err := totp.GenerateCode(enrollOut.Secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("generate step-up totp: %v", err)
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/data-exports/%d/approve", expApprove.ID), adminMFATok, map[string]any{
		"expectedSpecSha256": expApprove.SpecSHA256, "totpCode": stepCode,
	}); rec.Code != http.StatusOK {
		t.Fatalf("HTTP approve promoted export with TOTP = %d body=%s", rec.Code, rec.Body.String())
	}

	// Unenrolled requester cannot download ready export once its resource is promoted to production;
	// download_count and data_export_artifacts row MUST remain untouched.
	dlReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/data-exports/%d/download", expDownload.ID), nil)
	dlReq.Header.Set("Authorization", "Bearer "+editorReqTok)
	dlRec := httptest.NewRecorder()
	router.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusForbidden || !strings.Contains(dlRec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("unenrolled requester download promoted export = %d body=%s, want 403 mfa_enrollment_required", dlRec.Code, dlRec.Body.String())
	}
	var dlCount, artCount int
	if err := db.QueryRow(`SELECT download_count FROM data_export_requests WHERE id = ?`, expDownload.ID).Scan(&dlCount); err != nil {
		t.Fatalf("query download_count: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM data_export_artifacts WHERE export_id = ?`, expDownload.ID).Scan(&artCount); err != nil {
		t.Fatalf("query artifact count: %v", err)
	}
	if dlCount != 0 || artCount != 1 {
		t.Fatalf("rejected download mutated state: download_count=%d artCount=%d, want 0/1", dlCount, artCount)
	}

	// --- Gate 5: Concurrent InnoDB lock-order stress (zero deadlocks) ---
	// Seed a fresh pending export ticket so concurrent ApproveWithAudit + UpdateResourceWithAudit
	// race on the exact same resource row under real InnoDB locking.
	expSpecHash := sha256.Sum256([]byte("plan006-stress-spec"))
	expSpecHex := hex.EncodeToString(expSpecHash[:])
	stressExport, err := expRepo.CreateWithAudit(mfaAdminCtx, service.DataExportCreateRecord{
		TargetResourceID: dbCI.ID, Engine: model.DataExportEngineMySQL, DatabaseName: targetSchema,
		Statement: "SELECT id FROM orders", StatementSHA256: expSpecHex, StatementPreview: "SELECT id FROM orders",
		SpecSHA256: expSpecHex, Format: model.DataExportFormatCSV, MaxRows: 100,
		MaskingMode: model.DataExportMaskingModeRedactMasked, TTLHours: 24, MaxDownloads: 1,
		Reason: "lock order concurrency test", ProjectedColumns: []string{"id"}, MaskedColumns: []string{},
		RequesterUserID: editorReqID,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("seed stress export: %v", err)
	}

	crRepo := mysql.NewChangeRequestRepository(db)
	var deadlocks atomic.Int64
	checkDeadlock := func(err error) {
		if err == nil {
			return
		}
		var myErr *mysqldriver.MySQLError
		if errors.As(err, &myErr) && myErr.Number == 1213 {
			deadlocks.Add(1)
		}
	}

	var wg sync.WaitGroup
	// Goroutine 1: repeatedly flip dbCI between production and staging via UpdateResourceWithAudit.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			targetEnv := stgEnvID
			if i%2 == 0 {
				targetEnv = prodEnvID
			}
			_, err := resRepo.UpdateResourceWithAudit(context.Background(), dbCI.ID, model.ResourceUpdateInput{EnvironmentID: &targetEnv}, adminMFAID, "resource.updated")
			checkDeadlock(err)
		}
	}()
	// Goroutine 2: repeatedly contend on chgStart with StartChangeRequestWithAudit (blocked by freeze on prod).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, err := crRepo.StartChangeRequestWithAudit(mfaAdminCtx, service.AuthenticatedUser{ID: adminMFAID, Role: "admin"}, chgStart.ID, model.ChangeRequestStartRequest{})
			checkDeadlock(err)
		}
	}()
	// Goroutine 3: repeatedly contend on chgSingle with ProcessIMChangeDecision (mismatched version ensures every iteration locks ticket->resources->environments without mutating chgSingle).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, err := imRepo.ProcessIMChangeDecision(context.Background(), service.AuthenticatedUser{ID: adminMFAID, Role: "admin"}, chgSingle.ID, chgSingle.Version+99, model.IMCallbackActionApprove, "race", imAudit, time.Now().UTC())
			checkDeadlock(err)
		}
	}()
	// Goroutine 4: repeatedly contend on stressExport with ApproveWithAudit(stepUp=false, mismatched spec ensures every iteration locks ticket->resources->environments without mutating stressExport).
	wg.Add(1)
	go func() {
		defer wg.Done()
		wrongSpec := strings.Repeat("f", 64)
		for i := 0; i < 20; i++ {
			_, err := expRepo.ApproveWithAudit(mfaAdminCtx, service.AuthenticatedUser{ID: adminMFAID, Role: "admin"}, stressExport.ID, wrongSpec, "race", false, time.Now().UTC())
			checkDeadlock(err)
		}
	}()
	wg.Wait()

	if deadlocks.Load() > 0 {
		t.Fatalf("observed %d InnoDB deadlocks (MySQL 1213) under concurrent promotion + ticket locks", deadlocks.Load())
	}
}
