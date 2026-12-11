//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/migrations"
)

func TestV130Wave1Migration00055GuardedDown(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m55_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 55); err != nil {
		t.Fatalf("goose UpTo(55): %v", err)
	}

	adminID := insertAuthzTestUser(t, db, "m55-guard-admin@example.com", "admin")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('change_freeze', 'Q4 Freeze', 'peak traffic', 0, 1, 1, ?, ?, ?, ?, ?)
	`, now, now.Add(2*time.Hour), adminID, now, now); err != nil {
		t.Fatalf("insert governance_window: %v", err)
	}

	// DB CHECK constraint must refuse change_freeze with suppress_alerts=1 ([W1-P0-1]).
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('change_freeze', 'Illegal Suppress Freeze', 'bad', 1, 1, 1, ?, ?, ?, ?, ?)
	`, now, now.Add(2*time.Hour), adminID, now, now); err == nil {
		t.Fatal("expected MySQL CHECK constraint to forbid change_freeze with suppress_alerts=1")
	}

	// Guarded Down must refuse rollback while governance_windows holds rows.
	downErr := goose.DownTo(db, ".", 54)
	if downErr == nil {
		t.Fatal("expected guarded DownTo(54) to refuse rollback while governance_windows holds rows")
	}
	if !strings.Contains(downErr.Error(), "cannot drop governance_windows") {
		t.Fatalf("unexpected guarded Down error: %v", downErr)
	}

	if _, err := db.Exec(`DELETE FROM governance_windows`); err != nil {
		t.Fatalf("clear governance_windows: %v", err)
	}
	if err := goose.DownTo(db, ".", 54); err != nil {
		t.Fatalf("expected DownTo(54) to succeed when 00055 evidence tables are empty: %v", err)
	}
	for _, tbl := range []string{"governance_windows", "change_requests", "runbook_targets", "runbooks", "runbook_versions", "runbook_executions", "oncall_schedule_spec_versions"} {
		if tableExists(t, db, tbl) {
			t.Fatalf("table %s must be dropped after DownTo(54)", tbl)
		}
	}
	if err := goose.UpTo(db, ".", 55); err != nil {
		t.Fatalf("re-up 54 -> 55 failed: %v", err)
	}
}

func TestV130Wave1ChangeFreezeNonSuppressionMaintenanceWindowAndSuppressedKeyNonCollision(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w1_freeze_page", false)

	// Provision production and staging environments, owners, teams, and CIs.
	var prodEnvID, stgEnvID uint64
	var prodEnvSlug string
	if err := db.QueryRow(`SELECT id, slug FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID, &prodEnvSlug); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	var ownerID uint64
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"team-alpha","name":"Team Alpha","ownerId":%d}`, ownerID))
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create team = %d body=%s", teamRec.Code, teamRec.Body.String())
	}
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &teamA)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownerID)); rec.Code != http.StatusOK {
		t.Fatalf("set teamA scopes = %d body=%s", rec.Code, rec.Body.String())
	}

	editorAID := insertAuthzTestUser(t, db, "w1-scoped-a@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, editorAID); err != nil {
		t.Fatalf("set scoped mode: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, editorAID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("add teamA member = %d body=%s", rec.Code, rec.Body.String())
	}
	editorAToken := mustLogin(t, router, "w1-scoped-a@example.com", "secret123")

	// [W1-P0-3]: Scoped user (staging only) attempting to inject prod env alongside own teamId MUST get 404.
	now := time.Now().UTC().Truncate(time.Second)
	if rec := doBearerWithBody(t, router, http.MethodPost, "/alert-silences", editorAToken, fmt.Sprintf(
		`{"name":"Injected Prod Silence","teamId":%d,"scopeEnvironmentId":%d,"endsAt":%q}`, teamA.ID, prodEnvID, now.Add(2*time.Hour).Format(time.RFC3339),
	)); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped silence teamId+prodEnv = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", editorAToken, fmt.Sprintf(
		`{"windowKind":"maintenance_window","name":"Injected Prod Maint","suppressAlerts":true,"teamId":%d,"scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		teamA.ID, prodEnvID, now.Add(-time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	)); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped governance window teamId+prodEnv = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	// [W1-P0-1]: API MUST reject change_freeze with suppressAlerts=true.
	if rec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Bad Freeze","suppressAlerts":true,"scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		prodEnvID, now.Add(-time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	)); rec.Code != http.StatusBadRequest {
		t.Fatalf("change_freeze suppressAlerts=true = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	// Create valid prod CI and alert integration.
	prodRes, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "prod-checkout-w1", DisplayName: "Prod Checkout",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create prod resource: %v", err)
	}
	intRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"W1 Alertmanager","provider":"alertmanager"}`)
	if intRec.Code != http.StatusCreated {
		t.Fatalf("create alert integration = %d body=%s", intRec.Code, intRec.Body.String())
	}
	var issued model.AlertIntegrationWithSecret
	_ = json.Unmarshal(intRec.Body.Bytes(), &issued)

	// Activate a Production change_freeze window.
	freezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Black Friday Freeze","reason":"Peak traffic","scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		prodEnvID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if freezeRec.Code != http.StatusCreated {
		t.Fatalf("create change_freeze = %d body=%s", freezeRec.Code, freezeRec.Body.String())
	}

	// Fire a P1 alert against prodRes while change_freeze is active -> MUST trigger an incident (NEVER suppressed!).
	p1Body := []byte(fmt.Sprintf(`{"alerts":[{"status":"firing","labels":{"alertname":"CheckoutDown","severity":"critical","service":"prod-checkout-w1","env":%q},"annotations":{"summary":"checkout down"}}]}`, prodEnvSlug))
	ingRec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+issued.Integration.IntegrationKey, issued.Secret, "", "", "", "127.0.0.1:1234", p1Body)
	if ingRec.Code != http.StatusAccepted && ingRec.Code != http.StatusOK {
		t.Fatalf("ingest P1 under change_freeze = %d body=%s", ingRec.Code, ingRec.Body.String())
	}
	var ingRes model.AlertIngestResult
	_ = json.Unmarshal(ingRec.Body.Bytes(), &ingRes)
	if ingRes.Suppressed != 0 || ingRes.IncidentsCreated != 1 {
		t.Fatalf("change_freeze MUST NEVER suppress P1 alerts: got %+v", ingRes)
	}

	// [W1-P0-2]: Create alert_silence #1 AND maintenance_window #2 (and test exact numeric ID collision safety).
	// Force both silence and maintenance_window to have colliding IDs by creating a fresh alert_silence (id=1)
	// and a maintenance_window (id=2 -> update silence id or insert silence id=2 matching maint window id=2!).
	mwRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"maintenance_window","name":"Prod Patching","suppressAlerts":true,"resourceId":%d,"startsAt":%q,"endsAt":%q}`,
		prodRes.ID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if mwRec.Code != http.StatusCreated {
		t.Fatalf("create maintenance_window = %d body=%s", mwRec.Code, mwRec.Body.String())
	}
	var mw model.GovernanceWindow
	_ = json.Unmarshal(mwRec.Body.Bytes(), &mw)

	// Fire alert twice while maintenance_window(suppressAlerts=true) is active -> suppressed & deduplicated!
	mwAlertBody := []byte(fmt.Sprintf(`{"alerts":[{"status":"firing","labels":{"alertname":"PatchRestart","severity":"warning","service":"prod-checkout-w1","env":%q},"annotations":{"summary":"restarting"}}]}`, prodEnvSlug))
	for i := 0; i < 2; i++ {
		rec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+issued.Integration.IntegrationKey, issued.Secret, "", "", "", "127.0.0.1:1234", mwAlertBody)
		if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
			t.Fatalf("ingest under maintenance_window #%d = %d body=%s", i, rec.Code, rec.Body.String())
		}
		var out model.AlertIngestResult
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Suppressed != 1 || out.IncidentsCreated != 0 {
			t.Fatalf("expected maintenance_window suppression #%d, got %+v", i, out)
		}
	}

	// Now cancel maintenance_window and create an alert_silence with the EXACT SAME numeric ID as mw.ID!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", mw.ID), adminToken, `{"reason":"done"}`); rec.Code != http.StatusOK {
		t.Fatalf("cancel maintenance_window = %d body=%s", rec.Code, rec.Body.String())
	}
	var adminUserID uint64
	_ = db.QueryRow(`SELECT id FROM users WHERE email = 'v120-admin@example.com'`).Scan(&adminUserID)
	if _, err := db.Exec(`
		INSERT INTO alert_silences (id, kind, name, reason, resource_id, scope_environment_id, scope_owner_id, matchers_json, starts_at, ends_at, created_by_user_id, created_at)
		VALUES (?, 'silence', 'Colliding ID Silence', 'test', ?, ?, ?, '{}', ?, ?, ?, ?)
	`, mw.ID, prodRes.ID, prodEnvID, ownerID, now.Add(-5*time.Minute), now.Add(2*time.Hour), adminUserID, now); err != nil {
		t.Fatalf("insert alert_silence with colliding id=%d: %v", mw.ID, err)
	}

	// Fire the EXACT SAME alert fingerprint now suppressed by alert_silence(id == mw.ID).
	// Thanks to VARBINARY(41) 1-byte kind prefix ([W1-P0-2]), both rows coexist cleanly without colliding!
	silAlertRec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+issued.Integration.IntegrationKey, issued.Secret, "", "", "", "127.0.0.1:1234", mwAlertBody)
	if silAlertRec.Code != http.StatusAccepted && silAlertRec.Code != http.StatusOK {
		t.Fatalf("ingest under colliding-ID silence = %d body=%s", silAlertRec.Code, silAlertRec.Body.String())
	}
	var distinctRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM alerts WHERE status = 'suppressed' AND suppressed_by_id = ?`, mw.ID).Scan(&distinctRows); err != nil {
		t.Fatalf("count distinct suppressed rows: %v", err)
	}
	if distinctRows != 2 {
		t.Fatalf("expected 2 distinct suppressed alert rows (0x01 silence + 0x02 maintenance_window) for suppressed_by_id=%d, got %d", mw.ID, distinctRows)
	}
}

func TestV130Wave1ChangeLifecycleFreezeBlockingAndEmergencyOverride(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w1_changes", false)

	var prodEnvID, stgEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	admin2ID := insertAuthzTestUser(t, db, "w1-admin2@example.com", "admin")
	admin2Token := mustLogin(t, router, "w1-admin2@example.com", "secret123")
	outsiderID := insertAuthzTestUser(t, db, "w1-outsider@example.com", "editor")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, outsiderID)
	outsiderToken := mustLogin(t, router, "w1-outsider@example.com", "secret123")

	// Create an incident so we can test auto-linking.
	incRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Prod Latency Spike","severity":"p1","environmentId":%d}`, prodEnvID))
	if incRec.Code != http.StatusCreated {
		t.Fatalf("create incident = %d body=%s", incRec.Code, incRec.Body.String())
	}
	var inc model.Incident
	_ = json.Unmarshal(incRec.Body.Bytes(), &inc)

	// 1. Create draft change linked to incident, patch while draft, then submit.
	crRec := doBearerWithBody(t, router, http.MethodPost, "/changes", adminToken, fmt.Sprintf(
		`{"title":"Roll back checkout v2","description":"Revert memory leak","changeType":"deployment","riskLevel":"high","scopeEnvironmentId":%d,"linkedIncidentId":%d}`,
		prodEnvID, inc.ID,
	))
	if crRec.Code != http.StatusCreated {
		t.Fatalf("create change = %d body=%s", crRec.Code, crRec.Body.String())
	}
	var cr model.ChangeRequest
	_ = json.Unmarshal(crRec.Body.Bytes(), &cr)

	patchRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", cr.ID), adminToken, `{"title":"Roll back checkout v2.1"}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch draft change = %d body=%s", patchRec.Code, patchRec.Body.String())
	}
	var patched model.ChangeRequest
	_ = json.Unmarshal(patchRec.Body.Bytes(), &patched)
	if patched.SpecSHA256 == cr.SpecSHA256 {
		t.Fatal("expected specSha256 to change after draft patch")
	}

	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", cr.ID), adminToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("submit change = %d body=%s", rec.Code, rec.Body.String())
	}
	// Post-submit patch MUST fail 409.
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", cr.ID), adminToken, `{"title":"Tampered"}`); rec.Code != http.StatusConflict {
		t.Fatalf("patch submitted change = %d, want 409", rec.Code)
	}
	// Out-of-scope user gets 404.
	if rec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/changes/%d", cr.ID), outsiderToken, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider GET change = %d, want 404", rec.Code)
	}
	// Self-approval MUST fail 403 self_approval_forbidden.
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", cr.ID), adminToken, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "self_approval_forbidden") {
		t.Fatalf("self-approval = %d body=%s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}

	// Enable require_mfa_for_production_access -> unenrolled admin2 gets 403 mfa_enrollment_required!
	if _, err := db.Exec(`UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`); err != nil {
		t.Fatalf("enable prod mfa policy: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", cr.ID), admin2Token, `{}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "mfa_enrollment_required") {
		t.Fatalf("unenrolled prod approval = %d body=%s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
	}
	// Enroll admin2 in TOTP MFA (verified) and approve cleanly.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, updated_at)
		VALUES (?, 'v1:stub-totp', 1, ?, ?, ?)
	`, admin2ID, now, now, now); err != nil {
		t.Fatalf("enroll admin2 mfa: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", cr.ID), admin2Token, `{"approvalTtlHours":12}`); rec.Code != http.StatusOK {
		t.Fatalf("enrolled admin2 approve = %d body=%s", rec.Code, rec.Body.String())
	}

	// Also create & approve a GLOBAL (nil-env) change request to verify fail-closed prod freeze blocking ([W1-P0-4]).
	globalCRRec := doBearerWithBody(t, router, http.MethodPost, "/changes", adminToken, `{"title":"Global DNS Change","description":"Global change","changeType":"infrastructure","riskLevel":"high"}`)
	if globalCRRec.Code != http.StatusCreated {
		t.Fatalf("create global change = %d body=%s", globalCRRec.Code, globalCRRec.Body.String())
	}
	var globalCR model.ChangeRequest
	_ = json.Unmarshal(globalCRRec.Body.Bytes(), &globalCR)
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", globalCR.ID), adminToken, "")
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", globalCR.ID), admin2Token, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("approve global change = %d body=%s", rec.Code, rec.Body.String())
	}

	// Activate a Production change_freeze window (created by MFA-enrolled admin2).
	freezeRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", admin2Token, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Prod Freeze","reason":"Year-end peak","scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		prodEnvID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339),
	))
	if freezeRec.Code != http.StatusCreated {
		t.Fatalf("create prod freeze = %d body=%s", freezeRec.Code, freezeRec.Body.String())
	}

	// Both Prod change AND Global change MUST be blocked with 409 change_freeze_active!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", cr.ID), admin2Token, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_freeze_active") {
		t.Fatalf("prod start under freeze = %d body=%s, want 409 change_freeze_active", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", globalCR.ID), admin2Token, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_freeze_active") {
		t.Fatalf("global start under prod freeze = %d body=%s, want 409 change_freeze_active ([W1-P0-4])", rec.Code, rec.Body.String())
	}

	// Requester attempting emergency freeze override gets 403 self_approval_forbidden ([W1-P0-5]).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", cr.ID), adminToken, `{"freezeOverride":true,"freezeOverrideReason":"Emergency rollback for active P1 incident"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("self freeze override = %d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// Distinct MFA-enrolled admin2 overrides freeze for cr.ID ONLY!
	ovRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", cr.ID), admin2Token, `{"freezeOverride":true,"freezeOverrideReason":"Emergency rollback for active P1 incident"}`)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("admin2 emergency freeze override = %d body=%s", ovRec.Code, ovRec.Body.String())
	}
	var started model.ChangeRequest
	_ = json.Unmarshal(ovRec.Body.Bytes(), &started)
	if !started.FreezeOverride || started.Status != model.ChangeStatusExecuting || started.FreezeOverrideWindowID == nil {
		t.Fatalf("unexpected started change after freeze override: %+v", started)
	}

	// Freeze MUST remain active and still block globalCR!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", globalCR.ID), admin2Token, `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("freeze should remain active for second change, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Complete change and check incident auto-link + outbox event!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/complete", cr.ID), admin2Token, `{"outcome":"completed","outcomeSummary":"Memory usage recovered"}`); rec.Code != http.StatusOK {
		t.Fatalf("complete change = %d body=%s", rec.Code, rec.Body.String())
	}
	incDetailRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), adminToken, "")
	if incDetailRec.Code != http.StatusOK || !strings.Contains(incDetailRec.Body.String(), `"linkType":"change"`) {
		t.Fatalf("expected incident detail to include linked change, got %d body=%s", incDetailRec.Code, incDetailRec.Body.String())
	}

	// Verify expired approval returns 409 change_approval_expired.
	if _, err := db.Exec(`UPDATE change_requests SET approval_expires_at = DATE_SUB(NOW(6), INTERVAL 1 MINUTE) WHERE id = ?`, globalCR.ID); err != nil {
		t.Fatalf("expire globalCR approval: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/start", globalCR.ID), admin2Token, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "change_approval_expired") {
		t.Fatalf("expired approval start = %d body=%s, want 409 change_approval_expired", rec.Code, rec.Body.String())
	}

	var outboxFreezeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE aggregate_type = 'change_request' AND event_type = 'change.freeze_override' AND aggregate_id = ?`, cr.ID).Scan(&outboxFreezeCount); err != nil || outboxFreezeCount != 1 {
		t.Fatalf("expected 1 change.freeze_override outbox event, got count=%d err=%v", outboxFreezeCount, err)
	}
}

func TestV130Wave1RunbooksAntiTOCTOUVaultRewrapDryRunExecutionAndSuggestedSOPs(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w1_runbooks", true)

	var stgEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	admin2ID := insertAuthzTestUser(t, db, "w1-rb-admin2@example.com", "admin")
	admin2Token := mustLogin(t, router, "w1-rb-admin2@example.com", "secret123")
	_ = admin2ID

	// Create Team A and Team B for scoped Suggested SOP isolation ([W1-P0-10]).
	teamARec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"rb-team-a","name":"RB Team A","ownerId":%d}`, ownerID))
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamARec.Body.Bytes(), &teamA)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownerID))

	teamBRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"rb-team-b","name":"RB Team B"}`)
	var teamB model.AdminTeam
	_ = json.Unmarshal(teamBRec.Body.Bytes(), &teamB)

	userAID := insertAuthzTestUser(t, db, "w1-rb-usera@example.com", "editor")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, userAID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, userAID), adminToken, `{"role":"member"}`)
	userAToken := mustLogin(t, router, "w1-rb-usera@example.com", "secret123")

	// Seed staging service CI and incident.
	stgSvc, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "stg-orders-rb", DisplayName: "Staging Orders",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual",
		Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create staging service: %v", err)
	}
	incRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Orders High Latency","severity":"p2","resourceId":%d}`, stgSvc.ID))
	var inc model.Incident
	_ = json.Unmarshal(incRec.Body.Bytes(), &inc)

	// Start local stub servers for webhook, CA-pinned K8s API, and GitHub Actions CI dispatch.
	var webhookHits atomic.Int32
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"result":"restarted","leaked":"Bearer supersecret999"}`))
	}))
	defer whSrv.Close()

	var k8sPath string
	k8sSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k8sPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"scaled":true}`))
	}))
	defer k8sSrv.Close()
	k8sCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k8sSrv.Certificate().Raw}))

	var ciPath, ciQuery, ciAuth string
	ciSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ciPath = r.URL.Path
		ciQuery = r.URL.RawQuery
		ciAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ciSrv.Close()
	ciCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ciSrv.Certificate().Raw}))

	// 1. Register all 3 staging target types and verify secrets are never serialized.
	whTargetBody, _ := json.Marshal(model.RunbookTargetCreateRequest{
		Name: "Staging Webhook Target", TargetType: model.RunbookTargetTypeWebhook, ScopeEnvironmentID: &stgEnvID, AuthSecret: "wh-secret-token-123",
		Config: model.RunbookTargetConfig{Webhook: &model.WebhookTargetConfig{URL: whSrv.URL, Method: "POST", AuthMode: model.RunbookWebhookAuthBearer, TimeoutSeconds: 5}},
	})
	whTargetRec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, string(whTargetBody))
	if whTargetRec.Code != http.StatusCreated || strings.Contains(whTargetRec.Body.String(), "wh-secret-token-123") {
		t.Fatalf("create webhook target = %d body=%s", whTargetRec.Code, whTargetRec.Body.String())
	}
	var whTarget model.RunbookTarget
	_ = json.Unmarshal(whTargetRec.Body.Bytes(), &whTarget)

	k8sTargetBody, _ := json.Marshal(model.RunbookTargetCreateRequest{
		Name: "Staging K8s Cluster", TargetType: model.RunbookTargetTypeK8sAPI, ScopeEnvironmentID: &stgEnvID, AuthSecret: "k8s-sa-token-456",
		Config: model.RunbookTargetConfig{K8sAPI: &model.K8sAPITargetConfig{ServerURL: k8sSrv.URL, CACertPEM: k8sCA, AllowedNamespaces: []string{"staging"}, TimeoutSeconds: 5}},
	})
	k8sTargetRec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, string(k8sTargetBody))
	if k8sTargetRec.Code != http.StatusCreated {
		t.Fatalf("create k8s target = %d body=%s", k8sTargetRec.Code, k8sTargetRec.Body.String())
	}
	var k8sTarget model.RunbookTarget
	_ = json.Unmarshal(k8sTargetRec.Body.Bytes(), &k8sTarget)

	ciTargetBody, _ := json.Marshal(model.RunbookTargetCreateRequest{
		Name: "GitHub Actions CI", TargetType: model.RunbookTargetTypeCIPipeline, ScopeEnvironmentID: &stgEnvID, AuthSecret: "ghp_citoken7890123456",
		Config: model.RunbookTargetConfig{CIPipeline: &model.CIPipelineTargetConfig{
			Provider: model.RunbookCIProviderGitHubActions, BaseURL: ciSrv.URL, Owner: "Fanduzi", Repo: "ControlHub",
			AllowedWorkflows: []string{"deploy.yml"}, AllowedRefs: []string{"main"}, CACertPEM: ciCA, TimeoutSeconds: 5,
		}},
	})
	ciTargetRec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, string(ciTargetBody))
	if ciTargetRec.Code != http.StatusCreated {
		t.Fatalf("create ci target = %d body=%s", ciTargetRec.Code, ciTargetRec.Body.String())
	}
	var ciTarget model.RunbookTarget
	_ = json.Unmarshal(ciTargetRec.Body.Bytes(), &ciTarget)

	// 2. Verify Vault key rotation rewrap covers runbook_targets ([W1-P0-7]).
	oldKeyring, err := credvault.NewDerivedKeyring(authzIntegrationSecret, nil)
	if err != nil {
		t.Fatalf("old keyring: %v", err)
	}
	newKeyRaw := bytes.Repeat([]byte{0x77}, 32)
	// Extract the derived legacy key by using the same JWT_SECRET derived keyring as legacy key in a new primary keyring.
	var oldKeyID string
	_ = db.QueryRow(`SELECT secret_key_id FROM runbook_targets WHERE id = ?`, whTarget.ID).Scan(&oldKeyID)
	// Encrypt one row with a dedicated legacy key and rewrap with RunVaultRewrap.
	legacyKey := bytes.Repeat([]byte{0x19}, 32)
	legacyKR, _ := credvault.NewKeyring("legacy-k0", legacyKey, nil)
	var whSecretRef string
	_ = db.QueryRow(`SELECT secret_ref FROM runbook_targets WHERE id = ?`, whTarget.ID).Scan(&whSecretRef)
	legacyCT, _, _ := legacyKR.Encrypt("runbook-target-auth:"+whSecretRef, "wh-secret-token-123")
	_, _ = db.Exec(`UPDATE runbook_targets SET secret_ciphertext = ?, secret_key_id = 'legacy-k0' WHERE id = ?`, legacyCT, whTarget.ID)

	// Rewrap onto a fresh keyring (primary=k-new, legacy=legacy-k0 + derived) using opscli.RunVaultRewrap.
	_ = oldKeyring
	_ = oldKeyID
	// Rewrap ONLY whTarget by verifying RunVaultRewrap succeeds when all targets' keys are in the keyring:
	// First encrypt all 3 targets under legacy-k0 so RunVaultRewrap rewraps all 3 cleanly onto k-new!
	for _, tid := range []uint64{whTarget.ID, k8sTarget.ID, ciTarget.ID} {
		var sref string
		_ = db.QueryRow(`SELECT secret_ref FROM runbook_targets WHERE id = ?`, tid).Scan(&sref)
		ct, _, _ := legacyKR.Encrypt("runbook-target-auth:"+sref, "rewrap-secret-check")
		_, _ = db.Exec(`UPDATE runbook_targets SET secret_ciphertext = ?, secret_key_id = 'legacy-k0' WHERE id = ?`, ct, tid)
	}
	rotatedKR, err := credvault.NewKeyring("k-new", newKeyRaw, map[string][]byte{"legacy-k0": legacyKey})
	if err != nil {
		t.Fatalf("rotated keyring: %v", err)
	}
	rewrapRes, err := opscli.RunVaultRewrap(context.Background(), db, rotatedKR)
	if err != nil {
		t.Fatalf("RunVaultRewrap: %v", err)
	}
	if rewrapRes.RewrappedCount < 3 {
		t.Fatalf("expected >= 3 runbook targets rewrapped, got %+v", rewrapRes)
	}
	// Restore original target ciphertexts via PATCH so the router's derived keyring can decrypt them during execution tests.
	for _, pair := range []struct {
		id     uint64
		secret string
	}{
		{whTarget.ID, "wh-secret-token-123"},
		{k8sTarget.ID, "k8s-sa-token-456"},
		{ciTarget.ID, "ghp_citoken7890123456"},
	} {
		rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/runbook-targets/%d", pair.id), adminToken, fmt.Sprintf(`{"authSecret":%q}`, pair.secret))
		if rec.Code != http.StatusOK {
			t.Fatalf("restore target %d secret = %d body=%s", pair.id, rec.Code, rec.Body.String())
		}
	}

	// 3. Create & publish Webhook, K8s Scale, CI Dispatch, Team B private SOP, and Global SOP runbooks.
	createAndPublish := func(body string) model.Runbook {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", adminToken, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create runbook = %d body=%s", rec.Code, rec.Body.String())
		}
		var detail model.RunbookDetail
		_ = json.Unmarshal(rec.Body.Bytes(), &detail)
		pubRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", detail.Runbook.ID), adminToken, `{}`)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("publish runbook = %d body=%s", pubRec.Code, pubRec.Body.String())
		}
		var rb model.Runbook
		_ = json.Unmarshal(pubRec.Body.Bytes(), &rb)
		return rb
	}

	whRB := createAndPublish(fmt.Sprintf(`{
		"slug":"restart-orders-wh","name":"Restart Orders Webhook","owningTeamId":%d,"scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"webhook_call","requiresApproval":true,"resourceType":"service",
		"sopMarkdown":"# Restart Orders\nRun safely.",
		"parametersSchema":[{"name":"reason","format":"plain_text","required":true}]
	}`, teamA.ID, stgEnvID, whTarget.ID))

	k8sRB := createAndPublish(fmt.Sprintf(`{
		"slug":"scale-orders-k8s","name":"Scale Orders Deployment","owningTeamId":%d,"scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"k8s_scale_deployment","requiresApproval":true,
		"sopMarkdown":"# Scale Orders",
		"parametersSchema":[
			{"name":"namespace","format":"k8s_dns_label","required":true},
			{"name":"deployment","format":"k8s_dns_label","required":true},
			{"name":"replicas","format":"int_range","required":true,"minInt":0,"maxInt":10}
		]
	}`, teamA.ID, stgEnvID, k8sTarget.ID))

	ciRB := createAndPublish(fmt.Sprintf(`{
		"slug":"dispatch-orders-ci","name":"Dispatch Orders CI","owningTeamId":%d,"scopeEnvironmentId":%d,
		"targetId":%d,"actionKind":"ci_dispatch","requiresApproval":true,
		"sopMarkdown":"# Dispatch CI",
		"parametersSchema":[
			{"name":"workflowId","format":"alnum_slug","required":true},
			{"name":"ref","format":"git_ref","required":true}
		]
	}`, teamA.ID, stgEnvID, ciTarget.ID))

	// Private Team B SOP & Global SOP matching resourceType="service" ([W1-P0-10]).
	teamBSOP := createAndPublish(fmt.Sprintf(`{
		"slug":"team-b-secret-sop","name":"Team B Private SOP","owningTeamId":%d,
		"actionKind":"sop_only","resourceType":"service","sopMarkdown":"# Team B Secret"
	}`, teamB.ID))
	globalSOP := createAndPublish(`{
		"slug":"global-service-sop","name":"Global Service Triage SOP","isGlobal":true,
		"actionKind":"sop_only","resourceType":"service","sopMarkdown":"# Global Triage"
	}`)

	// Verify GET /incidents/{id} as Team A scoped user returns whRB + globalSOP and STRICTLY HIDES teamBSOP!
	incARec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), userAToken, "")
	if incARec.Code != http.StatusOK {
		t.Fatalf("Team A GET incident = %d body=%s", incARec.Code, incARec.Body.String())
	}
	var incADetail model.IncidentDetail
	_ = json.Unmarshal(incARec.Body.Bytes(), &incADetail)
	var sawTeamA, sawGlobal, sawTeamB bool
	for _, s := range incADetail.SuggestedRunbooks {
		switch s.ID {
		case whRB.ID:
			sawTeamA = true
		case globalSOP.ID:
			sawGlobal = true
		case teamBSOP.ID:
			sawTeamB = true
		}
	}
	if !sawTeamA || !sawGlobal || sawTeamB {
		t.Fatalf("suggestedRunbooks scope leak/miss! sawTeamA=%t sawGlobal=%t sawTeamB=%t items=%+v", sawTeamA, sawGlobal, sawTeamB, incADetail.SuggestedRunbooks)
	}

	// 4. Dry-run preview under active staging freeze -> reports blockedByFreeze + blastRadius with ZERO HTTP hits!
	now := time.Now().UTC().Truncate(time.Second)
	frRec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken, fmt.Sprintf(
		`{"windowKind":"change_freeze","name":"Staging Freeze","scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
		stgEnvID, now.Add(-5*time.Minute).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339),
	))
	var stgFreeze model.GovernanceWindow
	_ = json.Unmarshal(frRec.Body.Bytes(), &stgFreeze)

	dryRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", whRB.ID), userAToken, fmt.Sprintf(`{"resourceId":%d,"params":{"reason":"dry run check"}}`, stgSvc.ID))
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry-run = %d body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp model.RunbookDryRunResponse
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
	if !dryResp.BlockedByFreeze || dryResp.BlastRadius == nil || dryResp.ResolvedResource == nil || webhookHits.Load() != 0 {
		t.Fatalf("unexpected dry-run response: %+v webhookHits=%d", dryResp, webhookHits.Load())
	}

	// Cancel staging freeze so we can test anti-TOCTOU and live stub execution.
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", stgFreeze.ID), adminToken, `{}`)

	// 5. Anti-TOCTOU ([W1-P0-7]): Create execution -> approve -> mutate target -> execute MUST fail 409 target_version_changed!
	execReqRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", whRB.ID), adminToken, fmt.Sprintf(`{"resourceId":%d,"linkedIncidentId":%d,"params":{"reason":"restart pod"}}`, stgSvc.ID, inc.ID))
	if execReqRec.Code != http.StatusCreated {
		t.Fatalf("create runbook execution = %d body=%s", execReqRec.Code, execReqRec.Body.String())
	}
	var rbx model.RunbookExecution
	_ = json.Unmarshal(execReqRec.Body.Bytes(), &rbx)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/approve", rbx.ID), admin2Token, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("approve runbook execution = %d body=%s", rec.Code, rec.Body.String())
	}
	// Mutate target after approval (bumps target.version!).
	if rec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/runbook-targets/%d", whTarget.ID), adminToken, `{"description":"mutated after approval"}`); rec.Code != http.StatusOK {
		t.Fatalf("mutate webhook target = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", rbx.ID), admin2Token, `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "target_version_changed") {
		t.Fatalf("post-approval target mutation execute = %d body=%s, want 409 target_version_changed", rec.Code, rec.Body.String())
	}

	// 6. Fresh executions across Webhook, CA-pinned K8s API, and GitHub Actions CI!
	runApprovedExec := func(rbID uint64, body string) model.RunbookExecution {
		t.Helper()
		cRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", rbID), adminToken, body)
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create exec rb=%d = %d body=%s", rbID, cRec.Code, cRec.Body.String())
		}
		var ex model.RunbookExecution
		_ = json.Unmarshal(cRec.Body.Bytes(), &ex)
		if aRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/approve", ex.ID), admin2Token, `{}`); aRec.Code != http.StatusOK {
			t.Fatalf("approve exec %d = %d body=%s", ex.ID, aRec.Code, aRec.Body.String())
		}
		eRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbook-executions/%d/execute", ex.ID), admin2Token, `{}`)
		if eRec.Code != http.StatusOK {
			t.Fatalf("execute exec %d = %d body=%s", ex.ID, eRec.Code, eRec.Body.String())
		}
		var done model.RunbookExecution
		_ = json.Unmarshal(eRec.Body.Bytes(), &done)
		return done
	}

	whDone := runApprovedExec(whRB.ID, fmt.Sprintf(`{"resourceId":%d,"linkedIncidentId":%d,"params":{"reason":"live restart"}}`, stgSvc.ID, inc.ID))
	if whDone.Status != model.RunbookExecStatusSucceeded || whDone.OutputSummary == nil || strings.Contains(*whDone.OutputSummary, "supersecret999") {
		t.Fatalf("webhook execution failed or leaked secret: %+v", whDone)
	}

	k8sDone := runApprovedExec(k8sRB.ID, fmt.Sprintf(`{"resourceId":%d,"params":{"namespace":"staging","deployment":"orders-api","replicas":3}}`, stgSvc.ID))
	if k8sDone.Status != model.RunbookExecStatusSucceeded || k8sPath != "/apis/apps/v1/namespaces/staging/deployments/orders-api/scale" {
		t.Fatalf("k8s execution failed: %+v path=%q", k8sDone, k8sPath)
	}

	ciDone := runApprovedExec(ciRB.ID, fmt.Sprintf(`{"resourceId":%d,"params":{"workflowId":"deploy.yml","ref":"main"}}`, stgSvc.ID))
	if ciDone.Status != model.RunbookExecStatusSucceeded || ciPath != "/repos/Fanduzi/ControlHub/actions/workflows/deploy.yml/dispatches" || ciQuery != "" || ciAuth != "Bearer ghp_citoken7890123456" {
		t.Fatalf("ci execution failed: %+v path=%q query=%q auth=%q", ciDone, ciPath, ciQuery, ciAuth)
	}

	// Verify linked incident received automatic incident_links(link_type='runbook')!
	incAfterRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), adminToken, "")
	if incAfterRec.Code != http.StatusOK || !strings.Contains(incAfterRec.Body.String(), `"linkType":"runbook"`) {
		t.Fatalf("expected incident detail to include auto-linked runbook, got %d body=%s", incAfterRec.Code, incAfterRec.Body.String())
	}
}

func TestV130Wave1OutboxCrossAggregateFIFOAndVersionedScheduleSpecs(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "w1_outbox_spec", false)
	// Stop background outbox worker so we can test ClaimDue deterministically.
	if parts.OutboxWorker != nil {
		parts.OutboxWorker.Close()
	}

	// [W1-P0-11]: Insert a leased incident event with aggregate_id=1 AND a pending change_request event with aggregate_id=1.
	incPayload, _ := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType: model.WebhookEventIncidentTriggered, IncidentID: 1, IncidentKey: "INC-000001", Title: "Inc 1", Priority: "P1", State: "triggered", StateVersion: 1,
	})
	chgPayload, _ := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType: model.WebhookEventChangeApproved, EntityType: "change_request", EntityID: 1, EntityKey: "CHG-000001", Title: "Change 1", Status: "approved",
	})
	if _, err := db.Exec(`
		INSERT INTO ops_event_outbox (event_uuid, event_type, aggregate_type, aggregate_id, aggregate_version, dedupe_key, payload_json, status, attempts, max_attempts, claimable_at, created_at)
		VALUES
		  (UUID(), 'incident.triggered', 'incident', 1, 1, 'fifo-inc-1', ?, 'leased', 1, 8, DATE_ADD(NOW(6), INTERVAL 5 MINUTE), NOW(6)),
		  (UUID(), 'change.approved', 'change_request', 1, 1, 'fifo-chg-1', ?, 'pending', 0, 8, NOW(6), NOW(6))
	`, incPayload, chgPayload); err != nil {
		t.Fatalf("seed cross-aggregate outbox rows: %v", err)
	}

	outboxRepo := mysql.NewOutboxRepository(db)
	claimed, err := outboxRepo.ClaimDue(context.Background(), "test-replica", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	var claimedChange bool
	for _, ev := range claimed {
		if ev.AggregateType == "change_request" && ev.AggregateID == 1 {
			claimedChange = true
		}
	}
	if !claimedChange {
		t.Fatalf("change_request aggregate_id=1 was blocked by leased incident aggregate_id=1! claimed=%+v", claimed)
	}

	// [W1-P0-12]: Create an on-call schedule, edit handoffTime, verify oncall_schedule_spec_versions records 2 versions.
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"spec-ver-team","name":"Spec Ver Team"}`)
	var team model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)
	u1 := insertAuthzTestUser(t, db, "w1-spec-u1@example.com", "editor")
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", team.ID, u1), adminToken, `{"role":"member"}`)

	sRec := doBearerWithBody(t, router, http.MethodPost, "/oncall/schedules", adminToken, fmt.Sprintf(
		`{"teamId":%d,"name":"Spec Ver Rotation","timezone":"UTC","rotationStartDate":"2026-01-05","handoffTime":"09:00","shiftLengthDays":7,"memberUserIds":[%d]}`,
		team.ID, u1,
	))
	if sRec.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d body=%s", sRec.Code, sRec.Body.String())
	}
	var sched model.OncallSchedule
	_ = json.Unmarshal(sRec.Body.Bytes(), &sched)

	if uRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/oncall/schedules/%d", sched.ID), adminToken, `{"handoffTime":"17:00"}`); uRec.Code != http.StatusOK {
		t.Fatalf("update schedule handoffTime = %d body=%s", uRec.Code, uRec.Body.String())
	}
	var specCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM oncall_schedule_spec_versions WHERE schedule_id = ?`, sched.ID).Scan(&specCount); err != nil || specCount != 2 {
		t.Fatalf("expected 2 versioned rows in oncall_schedule_spec_versions after handoffTime edit, got count=%d err=%v", specCount, err)
	}
}
