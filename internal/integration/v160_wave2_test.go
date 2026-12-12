//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func seedV160W2ServiceResource(t *testing.T, db *sql.DB, envID, ownerID uint64, name, displayName, repoURL string) uint64 {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	res, err := db.Exec(`
		INSERT INTO resources (
			resource_type, resource_subtype, name, display_name,
			environment_id, owner_id, lifecycle_status, health_status,
			origin, labels, created_at, updated_at
		) VALUES ('service', 'http', ?, ?, ?, ?, 'running', 'healthy', 'manual', JSON_OBJECT(), ?, ?)
	`, name, displayName, envID, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert service resource %s: %v", name, err)
	}
	id64, _ := res.LastInsertId()
	resID := uint64(id64)
	if _, err := db.Exec(`
		INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec)
		VALUES (?, ?, ?, 'go', JSON_OBJECT())
	`, resID, name, repoURL); err != nil {
		t.Fatalf("insert service profile %s: %v", name, err)
	}
	return resID
}

func seedV160W2UserWithAccessMode(t *testing.T, db *sql.DB, email, displayName, role, accessMode string) uint64 {
	t.Helper()
	uid := insertAuthzTestUser(t, db, email, role)
	if _, err := db.Exec(`UPDATE users SET display_name = ?, access_mode = ? WHERE id = ?`, displayName, accessMode, uid); err != nil {
		t.Fatalf("update user %s mode/displayName: %v", email, err)
	}
	return uid
}

func seedV160W2TeamWithScope(t *testing.T, db *sql.DB, slug, name string, ownerID, envID, memberUserID uint64) uint64 {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	res, err := db.Exec(`
		INSERT INTO teams (slug, name, description, owner_id, created_at, updated_at)
		VALUES (?, ?, '', ?, ?, ?)
	`, slug, name, ownerID, now, now)
	if err != nil {
		t.Fatalf("insert team %s: %v", slug, err)
	}
	tid64, _ := res.LastInsertId()
	tid := uint64(tid64)
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id, created_at) VALUES (?, ?, ?, ?)`, tid, envID, ownerID, now); err != nil {
		t.Fatalf("insert team_scope: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', ?)`, tid, memberUserID, now); err != nil {
		t.Fatalf("insert team_member: %v", err)
	}
	return tid
}

func TestV160Wave2_StatusPageComponentsCRUD_RBAC_And_Audits(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_comp_crud")
	cfg := config.Config{
		JWTSecret: "v160-wave2-comp-crud-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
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

	_ = seedV160W2UserWithAccessMode(t, db, "w2-global-admin@example.com", "Global Admin", "admin", "global")
	scopedAdminID := seedV160W2UserWithAccessMode(t, db, "w2-scoped-admin@example.com", "Scoped Admin", "admin", "scoped")
	_ = seedV160W2UserWithAccessMode(t, db, "w2-editor@example.com", "Editor User", "editor", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "w2-viewer@example.com", "Viewer User", "viewer", "global")
	_ = seedV160W2TeamWithScope(t, db, "w2-scoped-admin-team", "Scoped Admin Team", ownerID, envID, scopedAdminID)

	adminTok := mustLogin(t, router, "w2-global-admin@example.com", "secret123")
	scopedAdminTok := mustLogin(t, router, "w2-scoped-admin@example.com", "secret123")
	editorTok := mustLogin(t, router, "w2-editor@example.com", "secret123")
	viewerTok := mustLogin(t, router, "w2-viewer@example.com", "secret123")

	svcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-checkout-svc", "Checkout Internal CI", "https://git.internal/checkout")

	// Seed a non-service CI (database_instance) to prove non-service rejection.
	var dbCIID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE resource_type = 'database_instance' AND archived_at IS NULL LIMIT 1`).Scan(&dbCIID); err != nil {
		now := time.Now().UTC()
		r, err2 := db.Exec(`INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, origin, labels, created_at, updated_at) VALUES ('database_instance','mysql','w2-db-ci','W2 DB',?,?,'running','manual',JSON_OBJECT(),?,?)`, envID, ownerID, now, now)
		if err2 != nil {
			t.Fatalf("seed db ci: %v", err2)
		}
		id64, _ := r.LastInsertId()
		dbCIID = uint64(id64)
	}

	// Non-global-admin actors (scoped admin, editor, viewer) MUST receive 403 forbidden.
	for name, tok := range map[string]string{"scoped_admin": scopedAdminTok, "editor": editorTok, "viewer": viewerTok} {
		rec := doBearer(t, router, http.MethodGet, "/admin/status-page/components", tok)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s GET /admin/status-page/components = %d, want 403; body=%s", name, rec.Code, rec.Body.String())
		}
		rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", tok, fmt.Sprintf(`{"resourceId":%d,"displayName":"Blocked"}`, svcID))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s POST /admin/status-page/components = %d, want 403; body=%s", name, rec.Code, rec.Body.String())
		}
	}

	// Machine credential rejected with 403 machine_scope_denied.
	issued, err := parts.MachinePrincipals.Create(context.Background(), service.AuthenticatedUser{ID: 1, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "w2-machine-check",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("create machine principal: %v", err)
	}
	rec := doBearer(t, router, http.MethodGet, "/admin/status-page/components", issued.Secret)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"machine_scope_denied"`) {
		t.Fatalf("machine GET /admin/status-page/components = %d body=%s, want 403 machine_scope_denied", rec.Code, rec.Body.String())
	}

	// Reject non-service CI with 400 validation_failed.
	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Not A Service"}`, dbCIID))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"validation_failed"`) {
		t.Fatalf("non-service POST = %d body=%s, want 400 validation_failed", rec.Code, rec.Body.String())
	}

	// Reject HTML angle brackets.
	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"<img src=x onerror=alert(1)>"}`, svcID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("HTML POST = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Create valid component -> 201 + atomic audit.
	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Checkout API","componentGroup":"Customer Traffic","description":"Public checkout pipeline","displayOrder":10,"isPublished":true}`, svcID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create component = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	var comp model.StatusPageComponent
	if err := json.Unmarshal(rec.Body.Bytes(), &comp); err != nil {
		t.Fatalf("decode component: %v", err)
	}
	if comp.ResourceID != svcID || comp.DisplayName != "Checkout API" || comp.ComponentGroup != "Customer Traffic" || !comp.IsPublished {
		t.Fatalf("unexpected created component: %+v", comp)
	}

	// Duplicate resourceId -> 409 status_component_conflict.
	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Duplicate"}`, svcID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"status_component_conflict"`) {
		t.Fatalf("duplicate component = %d body=%s, want 409 status_component_conflict", rec.Code, rec.Body.String())
	}

	// Missing component PATCH/DELETE -> 404 status_component_not_found.
	rec = doBearerWithBody(t, router, http.MethodPatch, "/admin/status-page/components/999999", adminTok, `{"displayName":"Ghost"}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"status_component_not_found"`) {
		t.Fatalf("missing PATCH = %d body=%s, want 404 status_component_not_found", rec.Code, rec.Body.String())
	}

	// PATCH updates component + atomic audit.
	rec = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminTok,
		`{"displayName":"Checkout API v2","displayOrder":5,"isPublished":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH component = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var updated model.StatusPageComponent
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated component: %v", err)
	}
	if updated.DisplayName != "Checkout API v2" || updated.DisplayOrder != 5 || updated.IsPublished {
		t.Fatalf("unexpected updated component: %+v", updated)
	}

	// GET lists the component.
	rec = doBearer(t, router, http.MethodGet, "/admin/status-page/components", adminTok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Checkout API v2") {
		t.Fatalf("GET components = %d body=%s", rec.Code, rec.Body.String())
	}

	// DELETE removes component + atomic audit.
	rec = doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminTok)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE component = %d body=%s, want 204", rec.Code, rec.Body.String())
	}

	// Verify all 3 atomic audit events exist.
	for _, ev := range []string{"status_component.created", "status_component.updated", "status_component.deleted"} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = ?`, ev).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("expected 1 audit_events row for %s, got cnt=%d err=%v", ev, cnt, err)
		}
	}
}

func TestV160Wave2_IncidentStatusUpdates_Scope_Retraction_And_Audits(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_inc_updates")
	cfg := config.Config{
		JWTSecret: "v160-wave2-inc-upd-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	// Pick two distinct environments or create a second owner for strict scope separation.
	var envID, ownerA, ownerB uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("lookup env: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rA, err := db.Exec(`INSERT INTO owners (name, email, created_at) VALUES ('W2 Team A', 'w2-team-a@example.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert ownerA: %v", err)
	}
	oA, _ := rA.LastInsertId()
	ownerA = uint64(oA)
	rB, err := db.Exec(`INSERT INTO owners (name, email, created_at) VALUES ('W2 Team B', 'w2-team-b@example.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	oB, _ := rB.LastInsertId()
	ownerB = uint64(oB)

	_ = seedV160W2UserWithAccessMode(t, db, "w2-upd-admin@example.com", "Admin Op", "admin", "global")
	editorAID := seedV160W2UserWithAccessMode(t, db, "w2-editor-a-secret@corp.internal", "Alice SRE", "editor", "scoped")
	viewerAID := seedV160W2UserWithAccessMode(t, db, "w2-viewer-a@corp.internal", "Bob Viewer", "viewer", "scoped")
	teamA := seedV160W2TeamWithScope(t, db, "w2-team-a-slug", "Team A", ownerA, envID, editorAID)
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', ?)`, teamA, viewerAID, now); err != nil {
		t.Fatalf("add viewerA to teamA: %v", err)
	}

	adminTok := mustLogin(t, router, "w2-upd-admin@example.com", "secret123")
	editorATok := mustLogin(t, router, "w2-editor-a-secret@corp.internal", "secret123")
	viewerATok := mustLogin(t, router, "w2-viewer-a@corp.internal", "secret123")

	svcA := seedV160W2ServiceResource(t, db, envID, ownerA, "w2-svc-a", "Service A", "https://git.internal/svc-a")
	svcB := seedV160W2ServiceResource(t, db, envID, ownerB, "w2-svc-b", "Service B", "https://git.internal/svc-b")

	// Publish Service A on the status page.
	rec := doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Payments API","isPublished":true}`, svcA))
	if rec.Code != http.StatusCreated {
		t.Fatalf("publish svcA = %d body=%s", rec.Code, rec.Body.String())
	}

	// Create Incident A (in Team A scope) and Incident B (in Team B scope).
	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok,
		fmt.Sprintf(`{"title":"Internal alert on svcA","severity":"p2","resourceId":%d}`, svcA))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create incident A = %d body=%s", rec.Code, rec.Body.String())
	}
	var incA model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &incA)

	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok,
		fmt.Sprintf(`{"title":"Internal alert on svcB","severity":"p2","resourceId":%d}`, svcB))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create incident B = %d body=%s", rec.Code, rec.Body.String())
	}
	var incB model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &incB)

	// Scoped editor A gets 404 incident_not_found on out-of-scope Incident B!
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/status-updates", incB.ID), editorATok)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"incident_not_found"`) {
		t.Fatalf("out-of-scope GET updates = %d body=%s, want 404 incident_not_found", rec.Code, rec.Body.String())
	}
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", incB.ID), editorATok,
		`{"statusPhase":"investigating","impactLevel":"minor","headline":"Should fail","message":"Out of scope"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope POST update = %d body=%s, want 404", rec.Code, rec.Body.String())
	}

	// Viewer A blocked on POST/PATCH (403 forbidden) but allowed on GET (200).
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", incA.ID), viewerATok,
		`{"statusPhase":"investigating","impactLevel":"minor","headline":"Viewer write","message":"Blocked"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST status-update = %d, want 403", rec.Code)
	}

	// Editor A posts curated published update on in-scope Incident A -> 201.
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", incA.ID), editorATok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"Payments checkout unavailable","message":"Engineering is investigating payment timeouts.","isPublished":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("editorA POST status-update = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "w2-editor-a-secret@corp.internal") {
		t.Fatalf("status update response MUST NOT expose author email: %s", rec.Body.String())
	}
	var upd model.IncidentStatusUpdate
	_ = json.Unmarshal(rec.Body.Bytes(), &upd)
	if upd.AuthorDisplayName == nil || *upd.AuthorDisplayName != "Alice SRE" || !upd.IsPublished {
		t.Fatalf("unexpected created update: %+v", upd)
	}

	// Viewer A can read in-scope updates (zero emails).
	rec = doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/status-updates", incA.ID), viewerATok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Payments checkout unavailable") || strings.Contains(rec.Body.String(), "w2-editor-a-secret@corp.internal") {
		t.Fatalf("viewer GET updates failed or leaked email: %d body=%s", rec.Code, rec.Body.String())
	}

	// Mismatched incident_id on PATCH returns 404 status_update_not_found.
	rec = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", incB.ID, upd.ID), adminTok,
		`{"isPublished":false}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"status_update_not_found"`) {
		t.Fatalf("mismatched incident_id PATCH = %d body=%s, want 404 status_update_not_found", rec.Code, rec.Body.String())
	}

	// Before retraction: GET /status/overview shows major_outage and Incident A!
	rec = doBearer(t, router, http.MethodGet, "/status/overview", viewerATok)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status/overview = %d body=%s", rec.Code, rec.Body.String())
	}
	var ovBefore model.StatusOverviewResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &ovBefore)
	if ovBefore.OverallStatus != model.StatusPageStatusMajorOutage || len(ovBefore.ActiveIncidents) != 1 {
		t.Fatalf("expected major_outage with 1 active incident before retraction, got %+v", ovBefore)
	}

	// Retract update (isPublished: false) -> immediately hidden from /status/overview!
	rec = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", incA.ID, upd.ID), editorATok,
		`{"isPublished":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("retract PATCH = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	rec = doBearer(t, router, http.MethodGet, "/status/overview", viewerATok)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status/overview after retract = %d body=%s", rec.Code, rec.Body.String())
	}
	var ovAfter model.StatusOverviewResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &ovAfter)
	if ovAfter.OverallStatus != model.StatusPageStatusOperational || len(ovAfter.ActiveIncidents) != 0 || len(ovAfter.RecentIncidents) != 0 {
		t.Fatalf("retracted incident must immediately disappear from /status/overview, got %+v", ovAfter)
	}
	if strings.Contains(rec.Body.String(), "Payments checkout unavailable") {
		t.Fatalf("retracted update text still present in /status/overview: %s", rec.Body.String())
	}

	// Verify atomic audit_events AND incident_timeline_events recorded for create + retract.
	var auditCnt, timelineCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type IN ('incident.status_update_created','incident.status_update_updated')`).Scan(&auditCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE incident_id = ? AND event_type IN ('status_update_posted','status_update_updated')`, incA.ID).Scan(&timelineCnt)
	if auditCnt != 2 || timelineCnt != 2 {
		t.Fatalf("expected 2 audit events and 2 timeline events, got audit=%d timeline=%d", auditCnt, timelineCnt)
	}
}

func TestV160Wave2_StatusOverview_Derivation_SLO_Maintenance_And_NegativeRedactionProof(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_redaction_proof")
	cfg := config.Config{
		JWTSecret: "v160-wave2-redaction-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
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
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Separate owner for scoped viewer so viewer has ZERO scope overlap with published or unpublished services.
	rViewerOwner, err := db.Exec(`INSERT INTO owners (name, email, created_at) VALUES ('Viewer Isolated Owner', 'viewer-isolated@example.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert viewer owner: %v", err)
	}
	vOwner64, _ := rViewerOwner.LastInsertId()
	viewerOwnerID := uint64(vOwner64)

	adminID := seedV160W2UserWithAccessMode(t, db, "admin-secret-email@corp.internal", "Admin Secret", "admin", "global")
	editorID := seedV160W2UserWithAccessMode(t, db, "sre-author-secret@corp.internal", "SRE Author", "editor", "global")
	scopedViewerID := seedV160W2UserWithAccessMode(t, db, "scoped-viewer@corp.internal", "Scoped Viewer", "viewer", "scoped")
	_ = seedV160W2TeamWithScope(t, db, "viewer-only-team", "Viewer Only Team", viewerOwnerID, envID, scopedViewerID)

	adminTok := mustLogin(t, router, "admin-secret-email@corp.internal", "secret123")
	editorTok := mustLogin(t, router, "sre-author-secret@corp.internal", "secret123")
	scopedViewerTok := mustLogin(t, router, "scoped-viewer@corp.internal", "secret123")

	// 1. Seed two published service CIs + one unpublished confidential service CI.
	pubSvc1ID := seedV160W2ServiceResource(t, db, envID, ownerID, "internal-checkout-ci-name-01", "Internal Checkout CI", "https://git.internal.corp/secret-checkout-repo")
	pubSvc2ID := seedV160W2ServiceResource(t, db, envID, ownerID, "internal-billing-ci-name-02", "Internal Billing CI", "https://git.internal.corp/secret-billing-repo")
	secretSvcID := seedV160W2ServiceResource(t, db, envID, ownerID, "project-aurora-secret-payments-svc", "Project Aurora Confidential", "https://git.internal.corp/aurora-secret")

	rec := doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Checkout Gateway","componentGroup":"Customer Traffic","description":"Handles customer orders","displayOrder":1,"isPublished":true}`, pubSvc1ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pub comp 1 = %d body=%s", rec.Code, rec.Body.String())
	}
	var comp1 model.StatusPageComponent
	_ = json.Unmarshal(rec.Body.Bytes(), &comp1)

	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Billing Engine","componentGroup":"Back Office","description":"Invoice generation","displayOrder":2,"isPublished":true}`, pubSvc2ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pub comp 2 = %d body=%s", rec.Code, rec.Body.String())
	}
	var comp2 model.StatusPageComponent
	_ = json.Unmarshal(rec.Body.Bytes(), &comp2)

	// Also seed an UNPUBLISHED draft component for secretSvcID -> must NEVER appear!
	rec = doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminTok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Aurora Draft Secret","componentGroup":"Confidential","displayOrder":3,"isPublished":false}`, secretSvcID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create unpublished draft comp = %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Seed 30d probe_availability SLOs on comp1 (with real probe buckets -> 99.0%) and comp2 (0 buckets -> honest null actualPercent).
	for _, item := range []struct {
		resID uint64
		name  string
	}{
		{pubSvc1ID, "INTERNAL_SLO_NAME_CHECKOUT_DO_NOT_LEAK"},
		{pubSvc2ID, "INTERNAL_SLO_NAME_BILLING_DO_NOT_LEAK"},
	} {
		if _, err := db.Exec(`
			INSERT INTO service_slos (
				resource_id, name, description, sli_kind, target_value, window_days,
				severity_filter, burn_rate_fast_threshold, burn_rate_slow_threshold,
				is_active, version, created_by_user_id, updated_by_user_id, created_at, updated_at
			) VALUES (?, ?, 'secret slo desc', 'probe_availability', 99.5, 30, 'all', 14.4, 6.0, 1, 1, ?, ?, ?, ?)
		`, item.resID, item.name, adminID, adminID, now, now); err != nil {
			t.Fatalf("seed slo: %v", err)
		}
	}
	bucketHour := now.Add(-2 * time.Hour).Truncate(time.Hour)
	if _, err := db.Exec(`
		INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, healthy_count, warning_count, critical_count, unknown_count, updated_at)
		VALUES (?, ?, 99, 0, 1, 0, ?)
	`, pubSvc1ID, bucketHour, now); err != nil {
		t.Fatalf("seed probe buckets: %v", err)
	}

	// 3. Seed active incident on pubSvc1 packed with sensitive internal data + one published & one retracted stakeholder update.
	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok,
		fmt.Sprintf(`{"title":"INTERNAL_SECRET_TITLE_10.99.88.77_DB_LOCK","summary":"INTERNAL_SECRET_SUMMARY_redis-master-01.prod.internal:6379","severity":"p1","resourceId":%d}`, pubSvc1ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create active incident = %d body=%s", rec.Code, rec.Body.String())
	}
	var activeInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &activeInc)

	if _, err := db.Exec(`
		UPDATE incidents
		SET postmortem_summary = 'POSTMORTEM_SECRET_ROOT_CAUSE_XYZ',
		    postmortem_root_cause = 'POSTMORTEM_SECRET_DETAIL_123',
		    postmortem_action_items = 'POSTMORTEM_SECRET_ACTION_456',
		    postmortem_updated_at = ?
		WHERE id = ?
	`, now, activeInc.ID); err != nil {
		t.Fatalf("update postmortem fields: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO incident_postmortem_drafts (incident_id, owner_user_id, summary, root_cause, action_items, created_at, updated_at)
		VALUES (?, ?, 'PRIVATE_DRAFT_SECRET_ABC', 'draft rca', 'draft actions', ?, ?)
	`, activeInc.ID, editorID, now, now); err != nil {
		t.Fatalf("insert postmortem draft: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO incident_timeline_events (incident_id, event_type, actor_user_id, message, created_at)
		VALUES (?, 'note', ?, 'INTERNAL_TIMELINE_NOTE_DO_NOT_LEAK', ?)
	`, activeInc.ID, editorID, now); err != nil {
		t.Fatalf("insert internal timeline note: %v", err)
	}
	// Seed an alert integration + raw alert linked to activeInc containing internal URLs/annotations.
	intRes, err := db.Exec(`
		INSERT INTO alert_integrations (name, provider, integration_key, secret_sha256, is_active, created_by_user_id, created_at, updated_at)
		VALUES ('W2 Test Alertmanager', 'alertmanager', 'w2intkey0123456789abcdef0123456789abcdef012', UNHEX(SHA2('w2-secret', 256)), 1, ?, ?, ?)
	`, adminID, now, now)
	if err != nil {
		t.Fatalf("seed alert integration: %v", err)
	}
	intID64, _ := intRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO alerts (
			integration_id, fingerprint_sha256, provider, status, severity,
			title, summary, labels_json, generator_url, runbook_url,
			resource_id, incident_id, fired_count, first_seen_at, last_seen_at
		) VALUES (?, UNHEX(SHA2('w2-alert-fp', 256)), 'alertmanager', 'firing', 'critical',
		          'RAW_ALERT_TITLE_SECRET', 'RAW_ALERT_SUMMARY_SECRET', JSON_OBJECT('instance','10.99.88.77:9100'),
		          'https://prom.secret.internal/graph', 'https://wiki.secret.internal/runbook',
		          ?, ?, 1, ?, ?)
	`, intID64, pubSvc1ID, activeInc.ID, now, now); err != nil {
		t.Fatalf("seed raw alert: %v", err)
	}

	// Curated published stakeholder update + unpublished/retracted draft update on activeInc.
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", activeInc.ID), editorTok,
		`{"statusPhase":"identified","impactLevel":"major","headline":"Checkout delays in progress","message":"We identified elevated checkout latency and are applying a fix.","isPublished":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post published update = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", activeInc.ID), editorTok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"RETRACTED_DRAFT_HEADLINE_SECRET","message":"RETRACTED_DRAFT_MESSAGE_SECRET","isPublished":false}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post draft update = %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Incident on unpublished confidential service with non-admin editor update -> MUST NOT appear on /status/overview!
	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok,
		fmt.Sprintf(`{"title":"AURORA_SECRET_INCIDENT","severity":"p1","resourceId":%d}`, secretSvcID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create secret incident = %d", rec.Code)
	}
	var secretInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &secretInc)
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", secretInc.ID), editorTok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"UNPUBLISHED_EDITOR_LEAK_HEADLINE","message":"Should stay hidden","isPublished":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post editor update on secret svc = %d", rec.Code)
	}

	// 5. Recent resolved workspace-wide admin incident (1d ago) AND stale resolved incident (10d ago).
	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok, `{"title":"INTERNAL_SSO_RAW_TITLE","severity":"p2"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create recent workspace incident = %d", rec.Code)
	}
	var recentInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &recentInc)
	rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", recentInc.ID), adminTok,
		`{"statusPhase":"resolved","impactLevel":"minor","headline":"Workspace SSO login restored","message":"All logins are operating normally.","isPublished":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post recent admin update = %d", rec.Code)
	}
	if _, err := db.Exec(`UPDATE incidents SET status = 'resolved', resolved_at = ? WHERE id = ?`, now.Add(-24*time.Hour), recentInc.ID); err != nil {
		t.Fatalf("mark recentInc resolved: %v", err)
	}

	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", adminTok, `{"title":"STALE_RAW_TITLE","severity":"p3"}`)
	var staleInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &staleInc)
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", staleInc.ID), adminTok,
		`{"statusPhase":"resolved","impactLevel":"minor","headline":"STALE_10D_INCIDENT_SHOULD_HIDE","message":"Old update","isPublished":true}`)
	tenDaysAgo := now.Add(-10 * 24 * time.Hour)
	_, _ = db.Exec(`UPDATE incidents SET status = 'resolved', resolved_at = ? WHERE id = ?`, tenDaysAgo, staleInc.ID)
	_, _ = db.Exec(`UPDATE incident_status_updates SET created_at = ?, updated_at = ? WHERE incident_id = ?`, tenDaysAgo, tenDaysAgo, staleInc.ID)

	// 6. Seed Maintenance Windows & Change Freezes.
	// 6a. Upcoming maintenance bound to pubSvc1 (MUST appear, WITHOUT reason!).
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			scope_environment_id, scope_owner_id, resource_id, starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('maintenance_window', 'Checkout DB Patch', 'SECRET_MAINT_REASON_INTERNAL_TICKET_999', 1, 1, 1,
		          ?, ?, ?, ?, ?, ?, ?, ?)
	`, envID, ownerID, pubSvc1ID, now.Add(2*time.Hour), now.Add(4*time.Hour), adminID, now, now); err != nil {
		t.Fatalf("seed pub maintenance window: %v", err)
	}
	// 6b. Global change_freeze (MUST NEVER appear!).
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('change_freeze', 'SECRET_CHANGE_FREEZE_BLACK_FRIDAY', 'SECRET_FREEZE_REASON', 0, 1, 1,
		          ?, ?, ?, ?, ?)
	`, now.Add(-time.Hour), now.Add(24*time.Hour), adminID, now, now); err != nil {
		t.Fatalf("seed change_freeze: %v", err)
	}
	// 6c. Maintenance window bound to unpublished confidential service (MUST NEVER appear!).
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			scope_environment_id, scope_owner_id, resource_id, starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('maintenance_window', 'SECRET_UNPUBLISHED_MAINT_WINDOW', 'secret', 1, 1, 1,
		          ?, ?, ?, ?, ?, ?, ?, ?)
	`, envID, ownerID, secretSvcID, now.Add(time.Hour), now.Add(3*time.Hour), adminID, now, now); err != nil {
		t.Fatalf("seed unpublished maintenance window: %v", err)
	}

	// 7. Auth boundary checks on GET /status/overview.
	anonReq := httptest.NewRequest(http.MethodGet, "/status/overview", nil)
	anonRec := httptest.NewRecorder()
	router.ServeHTTP(anonRec, anonReq)
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET /status/overview = %d, want 401", anonRec.Code)
	}
	issued, err := parts.MachinePrincipals.Create(context.Background(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "w2-overview-machine",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("create machine principal: %v", err)
	}
	machRec := doBearer(t, router, http.MethodGet, "/status/overview", issued.Secret)
	if machRec.Code != http.StatusForbidden || !strings.Contains(machRec.Body.String(), `"machine_scope_denied"`) {
		t.Fatalf("machine GET /status/overview = %d body=%s, want 403 machine_scope_denied", machRec.Code, machRec.Body.String())
	}

	// 8. Scoped Viewer fetches GET /status/overview -> 200 OK!
	rec = doBearer(t, router, http.MethodGet, "/status/overview", scopedViewerTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped viewer GET /status/overview = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	rawBody := rec.Body.String()

	var overview model.StatusOverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatalf("decode status overview: %v", err)
	}

	// Positive assertions:
	if overview.OverallStatus != model.StatusPageStatusPartialOutage {
		t.Fatalf("overallStatus = %q, want partial_outage (major active incident)", overview.OverallStatus)
	}
	if len(overview.Groups) != 2 {
		t.Fatalf("expected 2 published groups, got %d: %+v", len(overview.Groups), overview.Groups)
	}
	if overview.Groups[0].Name != "Customer Traffic" || len(overview.Groups[0].Components) != 1 {
		t.Fatalf("unexpected group[0]: %+v", overview.Groups[0])
	}
	c1 := overview.Groups[0].Components[0]
	if c1.ID != comp1.ID || c1.Status != model.StatusPageStatusPartialOutage {
		t.Fatalf("unexpected comp1 projection: %+v", c1)
	}
	if c1.SLO30d == nil || c1.SLO30d.DataStatus != model.SLODataStatusOK || c1.SLO30d.ActualPercent == nil || *c1.SLO30d.ActualPercent != 99.0 {
		t.Fatalf("expected comp1 30d SLO actualPercent=99.0 ok, got %+v", c1.SLO30d)
	}
	c2 := overview.Groups[1].Components[0]
	if c2.ID != comp2.ID || c2.Status != model.StatusPageStatusOperational {
		t.Fatalf("unexpected comp2 projection: %+v", c2)
	}
	if c2.SLO30d == nil || c2.SLO30d.DataStatus != model.SLODataStatusInsufficientData || c2.SLO30d.ActualPercent != nil {
		t.Fatalf("expected comp2 30d SLO honest insufficient_data with null actualPercent (NEVER fake 100%%), got %+v", c2.SLO30d)
	}
	if len(overview.ActiveIncidents) != 1 || overview.ActiveIncidents[0].Headline != "Checkout delays in progress" ||
		len(overview.ActiveIncidents[0].AffectedComponentIDs) != 1 || overview.ActiveIncidents[0].AffectedComponentIDs[0] != comp1.ID ||
		len(overview.ActiveIncidents[0].Updates) != 1 {
		t.Fatalf("unexpected activeIncidents: %+v", overview.ActiveIncidents)
	}
	if len(overview.RecentIncidents) != 1 || overview.RecentIncidents[0].Headline != "Workspace SSO login restored" || len(overview.RecentIncidents[0].AffectedComponentIDs) != 0 {
		t.Fatalf("unexpected recentIncidents: %+v", overview.RecentIncidents)
	}
	if len(overview.MaintenanceWindows) != 1 || overview.MaintenanceWindows[0].Name != "Checkout DB Patch" ||
		overview.MaintenanceWindows[0].Status != model.StatusMaintenanceScheduled ||
		len(overview.MaintenanceWindows[0].AffectedComponentIDs) != 1 || overview.MaintenanceWindows[0].AffectedComponentIDs[0] != comp1.ID {
		t.Fatalf("unexpected maintenanceWindows: %+v", overview.MaintenanceWindows)
	}

	// NEGATIVE REDACTION PROOF (W2-P0-4): ZERO substring leak of ANY internal/unpublished/confidential string!
	forbiddenLeaks := []string{
		"project-aurora-secret-payments-svc",
		"Project Aurora Confidential",
		"Aurora Draft Secret",
		"aurora-secret",
		"internal-checkout-ci-name-01",
		"Internal Checkout CI",
		"secret-checkout-repo",
		"internal-billing-ci-name-02",
		"secret-billing-repo",
		"INTERNAL_SLO_NAME_CHECKOUT_DO_NOT_LEAK",
		"INTERNAL_SLO_NAME_BILLING_DO_NOT_LEAK",
		"INTERNAL_SECRET_TITLE_10.99.88.77_DB_LOCK",
		"INTERNAL_SECRET_SUMMARY_redis-master-01.prod.internal:6379",
		"10.99.88.77",
		"redis-master-01.prod.internal",
		"POSTMORTEM_SECRET_ROOT_CAUSE_XYZ",
		"POSTMORTEM_SECRET_DETAIL_123",
		"POSTMORTEM_SECRET_ACTION_456",
		"PRIVATE_DRAFT_SECRET_ABC",
		"INTERNAL_TIMELINE_NOTE_DO_NOT_LEAK",
		"RAW_ALERT_TITLE_SECRET",
		"RAW_ALERT_SUMMARY_SECRET",
		"prom.secret.internal",
		"wiki.secret.internal",
		"RETRACTED_DRAFT_HEADLINE_SECRET",
		"RETRACTED_DRAFT_MESSAGE_SECRET",
		"AURORA_SECRET_INCIDENT",
		"UNPUBLISHED_EDITOR_LEAK_HEADLINE",
		"INTERNAL_SSO_RAW_TITLE",
		"STALE_10D_INCIDENT_SHOULD_HIDE",
		"admin-secret-email@corp.internal",
		"sre-author-secret@corp.internal",
		"scoped-viewer@corp.internal",
		"SECRET_MAINT_REASON_INTERNAL_TICKET_999",
		"SECRET_CHANGE_FREEZE_BLACK_FRIDAY",
		"SECRET_FREEZE_REASON",
		"SECRET_UNPUBLISHED_MAINT_WINDOW",
	}
	for _, secret := range forbiddenLeaks {
		if strings.Contains(rawBody, secret) {
			t.Fatalf("REDACTION VIOLATION: GET /status/overview leaked forbidden secret %q!\nbody=%s", secret, rawBody)
		}
	}
}

func TestV160Wave2_SchedulerMetricsAndDoctorCheck11_RealMySQL(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_metrics_doctor")
	cfg := config.Config{
		JWTSecret:      "v160-wave2-metrics-jwt-secret-0123456789abcdef",
		BuildVersion:   "1.6.0",
		MetricsEnabled: true,
		MetricsToken:   "w2-metrics-bearer-token",
		Scheduler: config.SchedulerConfig{
			Enabled:       false,
			PollInterval:  10 * time.Second,
			LeaseDuration: 60 * time.Second,
			Concurrency:   4,
		},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	// 1. Verify GET /metrics pre-seeds all 5 new scheduler/probe/TLS/expiry metric families with zero DB queries.
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer w2-metrics-bearer-token")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`controlhub_build_info{version="1.6.0"} 1`,
		`controlhub_scheduler_runs_total{job_kind="active_health_probe",result="succeeded"} 0`,
		`controlhub_scheduler_run_duration_seconds_count{job_kind="active_health_probe"} 0`,
		`controlhub_active_probes_total{protocol="https",result="healthy"} 0`,
		`controlhub_tls_scans_total{result="verified"} 0`,
		`controlhub_expiry_alerts_total{item_kind="tls_cert",bucket="7d"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /metrics missing %q", want)
		}
	}

	// 2. Verify live expiry sweep emits controlhub_expiry_alerts_total via wired metrics observer!
	adminID := insertAuthzTestUser(t, db, "w2-metrics-admin@example.com", "admin")
	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)
	svcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-tls-metric-svc", "TLS Metric Svc", "")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES (?, 'tls.example.com', 443, 'tls.example.com', 'tls.example.com', 'Test CA',
		          '01', REPEAT('a', 64), 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, svcID, now.Add(-24*time.Hour), now.Add(5*24*time.Hour), now, now); err != nil {
		t.Fatalf("seed tls cert: %v", err)
	}
	sweepSummary, err := deps.ExpiryRadarService.(*service.ExpiryRadarService).RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || sweepSummary.AlertsDispatched != 1 {
		t.Fatalf("RunSweep = (%+v, %v), want AlertsDispatched=1", sweepSummary, err)
	}

	var buf bytes.Buffer
	deps.MetricsRegistry.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `controlhub_expiry_alerts_total{item_kind="tls_cert",bucket="7d"} 1`) {
		t.Fatalf("expected controlhub_expiry_alerts_total{item_kind=\"tls_cert\",bucket=\"7d\"} 1 after live sweep")
	}

	// 3. Verify opscli.RunDoctor reports 11 checks with builtin_scheduler=ok, then warn on stuck expired lease!
	doctorEnv := map[string]string{
		"CONTROLHUB_ENVIRONMENT":             "nonproduction",
		"JWT_SECRET":                         cfg.JWTSecret,
		"CONTROLHUB_REPLICA_ID":              "w2-doctor-replica",
		"CONTROLHUB_BUILTIN_SCHEDULER":       "on",
		"CONTROLHUB_SCHEDULER_POLL_INTERVAL": "10s",
	}
	repOK := opscli.RunDoctor(context.Background(), func(k string) string { return doctorEnv[k] }, opscli.DoctorOptions{DB: db})
	if len(repOK.Checks) != 11 {
		t.Fatalf("expected 11 doctor checks, got %d: %+v", len(repOK.Checks), repOK.Checks)
	}
	schedChk := repOK.Checks[10]
	if schedChk.Name != "builtin_scheduler" || schedChk.Status != opscli.DoctorOK {
		t.Fatalf("check #11 = %+v, want builtin_scheduler=ok", schedChk)
	}

	// Seed a stuck expired lease row and verify doctor Check #11 transitions to warn!
	if _, err := db.Exec(`
		INSERT INTO ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			config_json, status, next_run_at, claimable_at, lease_token, lease_owner, lease_expires_at,
			created_by_user_id, created_at, updated_at
		) VALUES ('w2-stuck-job', '', 'expiry_radar_sweep', '*/15 * * * *', 'UTC', 1, 1,
		          JSON_OBJECT('horizonDays', 30), 'running', ?, ?, REPEAT('b', 32), 'dead-replica', ?,
		          ?, ?, ?)
	`, now.Add(-5*time.Minute), now.Add(-2*time.Minute), now.Add(-2*time.Minute), adminID, now, now); err != nil {
		t.Fatalf("seed stuck scheduled job: %v", err)
	}
	repWarn := opscli.RunDoctor(context.Background(), func(k string) string { return doctorEnv[k] }, opscli.DoctorOptions{DB: db})
	schedWarn := repWarn.Checks[10]
	if schedWarn.Name != "builtin_scheduler" || schedWarn.Status != opscli.DoctorWarn || schedWarn.Details["stuckExpiredLeases"] != 1 {
		t.Fatalf("check #11 with stuck lease = %+v, want warn with stuckExpiredLeases=1", schedWarn)
	}

	// Also exercise ReapExpiredDisabledLeases observer wiring directly!
	schedRepo := mysql.NewScheduledJobRepository(db)
	var reapedKinds []string
	schedRepo.WithLeaseExpiredObserver(func(kind string) { reapedKinds = append(reapedKinds, kind) })
	_, _ = db.Exec(`UPDATE ops_scheduled_jobs SET enabled = 0 WHERE name = 'w2-stuck-job'`)
	reaped, err := schedRepo.ReapExpiredDisabledLeases(context.Background(), 4)
	if err != nil || reaped != 1 || len(reapedKinds) != 1 || reapedKinds[0] != model.ScheduledJobKindExpiryRadarSweep {
		t.Fatalf("ReapExpiredDisabledLeases = (%d, %v, kinds=%v), want (1, nil, [expiry_radar_sweep])", reaped, err, reapedKinds)
	}
}

func TestV160Wave2_ActiveOutageNotDisplacedBy500ResolvedUpdates(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_active_outage_501")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: "v160-wave2-p11-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	})
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	adminID := insertAuthzTestUser(t, db, "w2-p11-admin@example.com", "admin")
	_ = insertAuthzTestUser(t, db, "w2-p11-viewer@example.com", "viewer")
	viewerToken := mustLogin(t, router, "w2-p11-viewer@example.com", "secret123")

	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	svcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-p11-payments", "Payments Core", "")
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Published component with healthy probe observation (so ONLY the active outage can drive major_outage).
	compRes, err := db.Exec(`
		INSERT INTO status_page_components (
			resource_id, display_name, component_group, description, display_order, is_published,
			created_by_user_id, created_at, updated_at
		) VALUES (?, 'Payments API', 'Core Services', '', 1, 1, ?, ?, ?)
	`, svcID, adminID, now, now)
	if err != nil {
		t.Fatalf("seed component: %v", err)
	}
	compID64, _ := compRes.LastInsertId()
	compID := uint64(compID64)
	if _, err := db.Exec(`
		INSERT INTO resource_health_observations (resource_id, observer, health_status, observed_at)
		VALUES (?, 'active-probe', 'healthy', ?)
	`, svcID, now.Add(-2*time.Minute)); err != nil {
		t.Fatalf("seed healthy observation: %v", err)
	}

	// 1 live critical outage with 1 update from yesterday (24h ago).
	liveAt := now.Add(-24 * time.Hour)
	liveIncRes, err := db.Exec(`
		INSERT INTO incidents (
			incident_key, title, severity, status, source,
			resource_id, scope_environment_id, scope_owner_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) VALUES ('INC-LIVE-501', 'Live Critical DB Outage', 'p1', 'triggered', 'manual', ?, ?, ?, ?, ?, 1, ?, ?)
	`, svcID, envID, ownerID, liveAt, adminID, liveAt, liveAt)
	if err != nil {
		t.Fatalf("seed live incident: %v", err)
	}
	liveIncID64, _ := liveIncRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO incident_status_updates (
			incident_id, status_phase, impact_level, headline, message,
			is_published, author_user_id, created_at, updated_at
		) VALUES (?, 'investigating', 'critical', 'Ongoing Payments Outage', 'Engineers are mitigating.', 1, ?, ?, ?)
	`, liveIncID64, adminID, liveAt, liveAt); err != nil {
		t.Fatalf("seed live incident update: %v", err)
	}

	// 50 resolved incidents x 10 newer updates each = 500 newer updates (501 total rows!).
	for i := 1; i <= 50; i++ {
		incStart := now.Add(-time.Duration(12*60-i*10) * time.Minute)
		incEnd := incStart.Add(5 * time.Minute)
		resInc, err := db.Exec(`
			INSERT INTO incidents (
				incident_key, title, severity, status, source,
				resource_id, scope_environment_id, scope_owner_id,
				triggered_at, resolved_at, created_by_user_id, version, created_at, updated_at
			) VALUES (?, ?, 'p3', 'resolved', 'manual', ?, ?, ?, ?, ?, ?, 1, ?, ?)
		`, fmt.Sprintf("INC-RES-%03d", i), fmt.Sprintf("Resolved chatter %d", i), svcID, envID, ownerID, incStart, incEnd, adminID, incStart, incEnd)
		if err != nil {
			t.Fatalf("seed resolved incident %d: %v", i, err)
		}
		resIncID, _ := resInc.LastInsertId()
		for j := 1; j <= 10; j++ {
			updAt := incStart.Add(time.Duration(j*20) * time.Second)
			phase := "monitoring"
			if j == 10 {
				phase = "resolved"
			}
			if _, err := db.Exec(`
				INSERT INTO incident_status_updates (
					incident_id, status_phase, impact_level, headline, message,
					is_published, author_user_id, created_at, updated_at
				) VALUES (?, ?, 'minor', ?, 'Resolved chatter update', 1, ?, ?, ?)
			`, resIncID, phase, fmt.Sprintf("Resolved chatter %d #%d", i, j), adminID, updAt, updAt); err != nil {
				t.Fatalf("seed resolved update %d/%d: %v", i, j, err)
			}
		}
	}

	rec := doBearerWithBody(t, router, http.MethodGet, "/status/overview", viewerToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status/overview = %d body=%s", rec.Code, rec.Body.String())
	}
	var overview model.StatusOverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(overview.ActiveIncidents) != 1 || overview.ActiveIncidents[0].Headline != "Ongoing Payments Outage" {
		t.Fatalf("live critical outage displaced! activeIncidents=%+v", overview.ActiveIncidents)
	}
	if overview.OverallStatus != model.StatusPageStatusMajorOutage {
		t.Fatalf("overallStatus = %q, want major_outage", overview.OverallStatus)
	}
	if len(overview.Groups) != 1 || len(overview.Groups[0].Components) != 1 ||
		overview.Groups[0].Components[0].ID != compID ||
		overview.Groups[0].Components[0].Status != model.StatusPageStatusMajorOutage {
		t.Fatalf("component status must reflect live critical outage, got %+v", overview.Groups)
	}
	if len(overview.RecentIncidents) != 50 {
		t.Fatalf("expected 50 bounded recent resolved incidents, got %d", len(overview.RecentIncidents))
	}
}

func TestV160Wave2_IncidentSLOSessionTimezoneAndProbeWindowBoundaries(t *testing.T) {
	const dbName = "ch_v160_w2_slo_tz_windows"
	db := setupIsolatedV160DB(t, dbName)

	adminID := insertAuthzTestUser(t, db, "w2-tz-admin@example.com", "admin")
	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	// 1. P1-2: Real resource creation under BOTH -05:00 and +08:00 MySQL session offsets
	// must honor the 1-hour incident_availability insufficient_data boundary accurately.
	for _, tc := range []struct {
		name string
		tz   string
	}{
		{"negative_offset_minus0500", "-05:00"},
		{"positive_offset_plus0800", "+08:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawDSN := dsnForDatabase(dbName) + "&time_zone=" + url.QueryEscape("'"+tc.tz+"'")
			normDSN, err := config.NormalizeControlPlaneDSN(rawDSN)
			if err != nil {
				t.Fatalf("NormalizeControlPlaneDSN(%s): %v", tc.tz, err)
			}
			tzDB, err := sql.Open("mysql", normDSN)
			if err != nil {
				t.Fatalf("sql.Open(%s): %v", tc.tz, err)
			}
			defer tzDB.Close()

			resRepo := mysql.NewResourceRepository(tzDB)
			createdRes, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
				ResourceType:    model.ResourceTypeService,
				ResourceSubtype: "http",
				Name:            "w2-tz-svc-" + tc.name,
				DisplayName:     "TZ Service " + tc.name,
				EnvironmentID:   envID,
				OwnerID:         ownerID,
				LifecycleStatus: model.LifecycleStatusRunning,
				HealthStatus:    model.HealthStatusHealthy,
				Source:          "manual",
				Labels:          map[string]string{},
			})
			if err != nil {
				t.Fatalf("CreateResource(%s): %v", tc.tz, err)
			}

			statusRepo := mysql.NewStatusPageRepository(tzDB)
			comp, err := statusRepo.CreateStatusPageComponentWithAudit(context.Background(), adminID, model.StatusPageComponentCreateRequest{
				ResourceID:  createdRes.ID,
				DisplayName: "TZ Component " + tc.name,
			})
			if err != nil {
				t.Fatalf("CreateStatusPageComponent: %v", err)
			}
			defer func() { _ = statusRepo.DeleteStatusPageComponentWithAudit(context.Background(), adminID, comp.ID) }()

			sloRepo := mysql.NewServiceSLORepository(tzDB)
			fast, slow := 14.4, 6.0
			createdSLO, err := sloRepo.CreateServiceSLOWithAudit(context.Background(), adminID, model.ServiceSLOCreateRequest{
				ResourceID:            createdRes.ID,
				Name:                  "TZ Incident Avail 30d",
				SLIKind:               model.SLIKindIncidentAvailability,
				TargetValue:           99.5,
				WindowDays:            30,
				SeverityFilter:        model.SLOSeverityFilterAll,
				BurnRateFastThreshold: &fast,
				BurnRateSlowThreshold: &slow,
			}, time.Now().UTC())
			if err != nil {
				t.Fatalf("CreateServiceSLOWithAudit: %v", err)
			}

			// Brand-new resource (< 1h old): BOTH ServiceSLORepository and GetStatusOverview MUST return insufficient_data (actualPercent == nil)!
			if createdSLO.Evaluation.DataStatus != model.SLODataStatusInsufficientData || createdSLO.Evaluation.ActualPercent != nil {
				t.Fatalf("[%s] fresh resource ServiceSLO = %+v, want insufficient_data / nil actualPercent", tc.tz, createdSLO.Evaluation)
			}
			overviewFresh, err := statusRepo.GetStatusOverview(context.Background())
			if err != nil {
				t.Fatalf("[%s] GetStatusOverview fresh: %v", tc.tz, err)
			}
			var freshSLO *model.StatusOverviewSLOSummary
			for _, g := range overviewFresh.Groups {
				for _, c := range g.Components {
					if c.ID == comp.ID {
						freshSLO = c.SLO30d
					}
				}
			}
			if freshSLO == nil || freshSLO.DataStatus != model.SLODataStatusInsufficientData || freshSLO.ActualPercent != nil {
				t.Fatalf("[%s] fresh resource StatusOverview SLO = %+v, want insufficient_data / nil actualPercent", tc.tz, freshSLO)
			}

			// Age resource by 2 hours in the session's native clock -> BOTH readers must now report ok / 100.0%.
			if _, err := tzDB.Exec(`UPDATE resources SET created_at = NOW() - INTERVAL 2 HOUR WHERE id = ?`, createdRes.ID); err != nil {
				t.Fatalf("[%s] age resource: %v", tc.tz, err)
			}
			agedSLO, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, time.Now().UTC())
			if err != nil {
				t.Fatalf("[%s] GetServiceSLOByID aged: %v", tc.tz, err)
			}
			if agedSLO.Evaluation.DataStatus != model.SLODataStatusOK || agedSLO.Evaluation.ActualPercent == nil || math.Abs(*agedSLO.Evaluation.ActualPercent-100.0) > 1e-6 {
				t.Fatalf("[%s] aged resource ServiceSLO = %+v, want ok / 100.0%%", tc.tz, agedSLO.Evaluation)
			}
			overviewAged, err := statusRepo.GetStatusOverview(context.Background())
			if err != nil {
				t.Fatalf("[%s] GetStatusOverview aged: %v", tc.tz, err)
			}
			var agedOverviewSLO *model.StatusOverviewSLOSummary
			for _, g := range overviewAged.Groups {
				for _, c := range g.Components {
					if c.ID == comp.ID {
						agedOverviewSLO = c.SLO30d
					}
				}
			}
			if agedOverviewSLO == nil || agedOverviewSLO.DataStatus != model.SLODataStatusOK || agedOverviewSLO.ActualPercent == nil || math.Abs(*agedOverviewSLO.ActualPercent-100.0) > 1e-6 {
				t.Fatalf("[%s] aged resource StatusOverview SLO = %+v, want ok / 100.0%%", tc.tz, agedOverviewSLO)
			}
		})
	}

	// 2. P1-3 & P2-8: Probe availability window boundaries (stale-only, boundary, 1h/6h burn windows)
	// and multi-component batched overview evaluation.
	t.Run("probe_availability_boundaries_and_multi_component_batch", func(t *testing.T) {
		sloRepo := mysql.NewServiceSLORepository(db)
		statusRepo := mysql.NewStatusPageRepository(db)
		fast, slow := 14.4, 6.0

		svcBoundary := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-probe-boundary", "Probe Boundary Svc", "")
		svcMultiA := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-probe-multi-a", "Probe Multi A", "")
		svcMultiB := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-probe-multi-b", "Probe Multi B", "")

		evalNow := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)
		createdSLO, err := sloRepo.CreateServiceSLOWithAudit(context.Background(), adminID, model.ServiceSLOCreateRequest{
			ResourceID:            svcBoundary,
			Name:                  "Boundary Probe 30d",
			SLIKind:               model.SLIKindProbeAvailability,
			TargetValue:           99.0,
			WindowDays:            30,
			SeverityFilter:        model.SLOSeverityFilterAll,
			BurnRateFastThreshold: &fast,
			BurnRateSlowThreshold: &slow,
		}, evalNow)
		if err != nil {
			t.Fatalf("create boundary SLO: %v", err)
		}

		// (a) Stale-only sample 20m before 30d cutoff (2026-11-12 12:10 -> bucket 12:00) MUST NOT count.
		staleBucket := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 10, 10, 0, 0, 0)
		`, svcBoundary, staleBucket); err != nil {
			t.Fatalf("seed stale bucket: %v", err)
		}
		evStale, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, evalNow)
		if err != nil {
			t.Fatalf("eval stale-only SLO: %v", err)
		}
		if evStale.Evaluation.DataStatus != model.SLODataStatusInsufficientData || evStale.Evaluation.ActualPercent != nil {
			t.Fatalf("stale-only 12:10 bucket must yield insufficient_data / nil, got %+v", evStale.Evaluation)
		}

		// (b) Bucket inside boundary (2026-11-12 13:00) MUST count -> 100%, burn1h/burn6h still nil.
		inBoundaryBucket := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 10, 10, 0, 0, 0)
		`, svcBoundary, inBoundaryBucket); err != nil {
			t.Fatalf("seed in-boundary bucket: %v", err)
		}
		evBound, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, evalNow)
		if err != nil {
			t.Fatalf("eval in-boundary SLO: %v", err)
		}
		if evBound.Evaluation.DataStatus != model.SLODataStatusOK || evBound.Evaluation.ActualPercent == nil || math.Abs(*evBound.Evaluation.ActualPercent-100.0) > 1e-6 ||
			evBound.Evaluation.BurnRate6h != nil || evBound.Evaluation.BurnRate1h != nil {
			t.Fatalf("in-boundary eval = %+v, want 100%% with nil 1h/6h burn rates", evBound.Evaluation)
		}

		// (c) 6h and 1h burn-window boundary checks:
		// 06:00 (6h20m ago) must stay excluded from BurnRate6h; 07:00 included in BurnRate6h;
		// 11:00 (1h20m ago) excluded from BurnRate1h; 12:00 included in BurnRate1h.
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 10, 0, 0, 10, 0)
		`, svcBoundary, time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("seed 06:00 bucket: %v", err)
		}
		evPre6h, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, evalNow)
		if err != nil {
			t.Fatalf("eval pre-6h SLO: %v", err)
		}
		if evPre6h.Evaluation.BurnRate6h != nil {
			t.Fatalf("06:00 bucket (6h20m ago) must NOT enter 6h burn window, got BurnRate6h=%v", *evPre6h.Evaluation.BurnRate6h)
		}
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 10, 9, 0, 1, 0), (?, ?, 10, 10, 0, 0, 0)
		`, svcBoundary, time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC),
			svcBoundary, time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("seed 07:00 and 11:00 buckets: %v", err)
		}
		evIn6hPre1h, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, evalNow)
		if err != nil {
			t.Fatalf("eval in-6h pre-1h SLO: %v", err)
		}
		if evIn6hPre1h.Evaluation.BurnRate6h == nil || evIn6hPre1h.Evaluation.BurnRate1h != nil {
			t.Fatalf("07:00+11:00 buckets must populate BurnRate6h only (BurnRate1h nil), got 6h=%v 1h=%v",
				evIn6hPre1h.Evaluation.BurnRate6h, evIn6hPre1h.Evaluation.BurnRate1h)
		}
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 10, 8, 0, 2, 0)
		`, svcBoundary, time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("seed 12:00 bucket: %v", err)
		}
		evIn1h, err := sloRepo.GetServiceSLOByID(context.Background(), createdSLO.ServiceSLO.ID, evalNow)
		if err != nil {
			t.Fatalf("eval in-1h SLO: %v", err)
		}
		if evIn1h.Evaluation.BurnRate1h == nil || math.Abs(*evIn1h.Evaluation.BurnRate1h-20.0) > 1e-6 {
			t.Fatalf("12:00 bucket must populate BurnRate1h=20.0 (20%% bad / 1%% allowed), got %v", evIn1h.Evaluation.BurnRate1h)
		}

		// (d) Live multi-component batched GetStatusOverview (P2-8):
		// svcMultiA: stale-only bucket (31d ago) -> nil actualPercent.
		// svcMultiB: current-hour 95/100 -> 95.0%.
		liveNow := time.Now().UTC().Truncate(time.Hour)
		order1, order2 := 1, 2
		compA, err := statusRepo.CreateStatusPageComponentWithAudit(context.Background(), adminID, model.StatusPageComponentCreateRequest{
			ResourceID: svcMultiA, DisplayName: "Multi Probe A", DisplayOrder: &order1,
		})
		if err != nil {
			t.Fatalf("create compA: %v", err)
		}
		compB, err := statusRepo.CreateStatusPageComponentWithAudit(context.Background(), adminID, model.StatusPageComponentCreateRequest{
			ResourceID: svcMultiB, DisplayName: "Multi Probe B", DisplayOrder: &order2,
		})
		if err != nil {
			t.Fatalf("create compB: %v", err)
		}
		if _, err := sloRepo.CreateServiceSLOWithAudit(context.Background(), adminID, model.ServiceSLOCreateRequest{
			ResourceID: svcMultiA, Name: "Multi A 30d", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.9, WindowDays: 30,
			SeverityFilter: model.SLOSeverityFilterAll, BurnRateFastThreshold: &fast, BurnRateSlowThreshold: &slow,
		}, liveNow); err != nil {
			t.Fatalf("create SLO A: %v", err)
		}
		if _, err := sloRepo.CreateServiceSLOWithAudit(context.Background(), adminID, model.ServiceSLOCreateRequest{
			ResourceID: svcMultiB, Name: "Multi B 30d", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.0, WindowDays: 30,
			SeverityFilter: model.SLOSeverityFilterAll, BurnRateFastThreshold: &fast, BurnRateSlowThreshold: &slow,
		}, liveNow); err != nil {
			t.Fatalf("create SLO B: %v", err)
		}
		if _, err := db.Exec(`
			INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
			VALUES (?, ?, 20, 20, 0, 0, 0), (?, ?, 100, 95, 0, 5, 0)
		`, svcMultiA, liveNow.Add(-31*24*time.Hour), svcMultiB, liveNow); err != nil {
			t.Fatalf("seed multi probe buckets: %v", err)
		}

		overview, err := statusRepo.GetStatusOverview(context.Background())
		if err != nil {
			t.Fatalf("GetStatusOverview multi-component: %v", err)
		}
		sloByComp := make(map[uint64]*model.StatusOverviewSLOSummary)
		for _, g := range overview.Groups {
			for _, c := range g.Components {
				sloByComp[c.ID] = c.SLO30d
			}
		}
		if sloByComp[compA.ID] == nil || sloByComp[compA.ID].ActualPercent != nil || sloByComp[compA.ID].DataStatus != model.SLODataStatusInsufficientData {
			t.Fatalf("compA stale-only SLO = %+v, want nil / insufficient_data", sloByComp[compA.ID])
		}
		if sloByComp[compB.ID] == nil || sloByComp[compB.ID].ActualPercent == nil || math.Abs(*sloByComp[compB.ID].ActualPercent-95.0) > 1e-6 {
			t.Fatalf("compB live SLO = %+v, want 95.0%%", sloByComp[compB.ID])
		}
	})
}

func TestV160Wave2_ArchivedServiceComponentCannotBePublishedButAllowsCleanup(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_archived_publish")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: "v160-wave2-p27-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	})
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	_ = insertAuthzTestUser(t, db, "w2-arch-admin@example.com", "admin")
	adminToken := mustLogin(t, router, "w2-arch-admin@example.com", "secret123")

	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	svcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-arch-svc", "Archivable Service", "")

	// 1. Create published component for active service.
	createRec := doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", adminToken,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Archivable API","isPublished":true}`, svcID))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create component = %d body=%s", createRec.Code, createRec.Body.String())
	}
	var comp model.StatusPageComponent
	if err := json.Unmarshal(createRec.Body.Bytes(), &comp); err != nil {
		t.Fatalf("decode component: %v", err)
	}

	// 2. Archive the underlying service resource.
	if _, err := db.Exec(`UPDATE resources SET archived_at = NOW(), updated_at = NOW() WHERE id = ?`, svcID); err != nil {
		t.Fatalf("archive service: %v", err)
	}

	// 3. PATCH with isPublished=true MUST be rejected (400 validation_error).
	recPub := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminToken,
		`{"isPublished":true}`)
	if recPub.Code != http.StatusBadRequest {
		t.Fatalf("PATCH isPublished=true on archived service = %d body=%s, want 400", recPub.Code, recPub.Body.String())
	}

	// 4. PATCH keeping isPublished=true implicitly MUST also be rejected (400 validation_error).
	recKeep := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminToken,
		`{"displayName":"Still Published"}`)
	if recKeep.Code != http.StatusBadRequest {
		t.Fatalf("PATCH implicit published on archived service = %d body=%s, want 400", recKeep.Code, recKeep.Body.String())
	}

	// 5. PATCH unpublishing (isPublished=false) MUST succeed for cleanup!
	recUnpub := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminToken,
		`{"isPublished":false}`)
	if recUnpub.Code != http.StatusOK {
		t.Fatalf("PATCH isPublished=false on archived service = %d body=%s, want 200", recUnpub.Code, recUnpub.Body.String())
	}
	var unpublished model.StatusPageComponent
	if err := json.Unmarshal(recUnpub.Body.Bytes(), &unpublished); err != nil {
		t.Fatalf("decode unpublished: %v", err)
	}
	if unpublished.IsPublished {
		t.Fatalf("expected isPublished=false after cleanup patch")
	}

	// 6. DELETE MUST succeed for cleanup!
	recDel := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/admin/status-page/components/%d", comp.ID), adminToken, "")
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE archived component = %d body=%s, want 204", recDel.Code, recDel.Body.String())
	}
}

func TestV160Wave2_SecurityVisibilityHardening_GlobalAdminGate_Unpublish_Archive_Demotion_And_Audit(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_w2_sec_hardening")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: "v160-wave2-sec-hardening-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	})
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	admin1ID := seedV160W2UserWithAccessMode(t, db, "w2-sec-admin1@example.com", "Global Admin 1", "admin", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "w2-sec-admin2@example.com", "Global Admin 2", "admin", "global")
	scopedAdminID := seedV160W2UserWithAccessMode(t, db, "w2-sec-scoped-admin@example.com", "Scoped Admin", "admin", "scoped")
	editorID := seedV160W2UserWithAccessMode(t, db, "w2-sec-editor@example.com", "Global Editor", "editor", "global")
	_ = seedV160W2UserWithAccessMode(t, db, "w2-sec-viewer@example.com", "Global Viewer", "viewer", "global")
	_ = seedV160W2TeamWithScope(t, db, "w2-sec-scoped-team", "Scoped Sec Team", ownerID, envID, scopedAdminID)

	admin1Tok := mustLogin(t, router, "w2-sec-admin1@example.com", "secret123")
	admin2Tok := mustLogin(t, router, "w2-sec-admin2@example.com", "secret123")
	scopedAdminTok := mustLogin(t, router, "w2-sec-scoped-admin@example.com", "secret123")
	editorTok := mustLogin(t, router, "w2-sec-editor@example.com", "secret123")
	viewerTok := mustLogin(t, router, "w2-sec-viewer@example.com", "secret123")

	fetchOverview := func() model.StatusOverviewResponse {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodGet, "/status/overview", viewerTok, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /status/overview = %d body=%s", rec.Code, rec.Body.String())
		}
		var out model.StatusOverviewResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode overview: %v", err)
		}
		return out
	}

	// 1. P2-2: Scoped admin hitting /admin/status-page/components gets 403 AND emits auth.authorization denied audit.
	var deniedBefore int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'auth.authorization' AND actor_user_id = ?`, scopedAdminID).Scan(&deniedBefore)
	recScoped := doBearerWithBody(t, router, http.MethodGet, "/admin/status-page/components", scopedAdminTok, "")
	if recScoped.Code != http.StatusForbidden {
		t.Fatalf("scoped admin GET /admin/status-page/components = %d, want 403", recScoped.Code)
	}
	var deniedAfter int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'auth.authorization' AND actor_user_id = ?`, scopedAdminID).Scan(&deniedAfter)
	if deniedAfter <= deniedBefore {
		t.Fatalf("expected auth.authorization denied audit for scoped admin, before=%d after=%d", deniedBefore, deniedAfter)
	}

	// 2. P0-1: Workspace-wide (resource_id IS NULL) incident status updates strictly require Global Admin!
	rec := doBearerWithBody(t, router, http.MethodPost, "/incidents", admin1Tok, `{"title":"Global Network Event","severity":"p1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create workspace incident = %d body=%s", rec.Code, rec.Body.String())
	}
	var wsInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &wsInc)

	// Admin creates one draft and one published update on the workspace-wide incident.
	recDraft := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", wsInc.ID), admin1Tok,
		`{"statusPhase":"investigating","impactLevel":"major","headline":"Admin Workspace Draft","message":"Draft only.","isPublished":false}`)
	if recDraft.Code != http.StatusCreated {
		t.Fatalf("admin create draft = %d body=%s", recDraft.Code, recDraft.Body.String())
	}
	var wsDraft model.IncidentStatusUpdate
	_ = json.Unmarshal(recDraft.Body.Bytes(), &wsDraft)

	recPub := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", wsInc.ID), admin1Tok,
		`{"statusPhase":"identified","impactLevel":"minor","headline":"Workspace SSO Latency","message":"Investigating regional latency.","isPublished":true}`)
	if recPub.Code != http.StatusCreated {
		t.Fatalf("admin create published = %d body=%s", recPub.Code, recPub.Body.String())
	}
	var wsPub model.IncidentStatusUpdate
	_ = json.Unmarshal(recPub.Body.Bytes(), &wsPub)

	// Global editor CANNOT POST published update, CANNOT publish admin draft, CANNOT edit/retract published workspace update.
	for _, attempt := range []struct {
		name   string
		method string
		path   string
		tok    string
		body   string
	}{
		{"editor POST published on resource_id=NULL", http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", wsInc.ID), editorTok,
			`{"statusPhase":"investigating","impactLevel":"critical","headline":"Editor Hijack","message":"Boom","isPublished":true}`},
		{"editor PATCH admin draft to published", http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", wsInc.ID, wsDraft.ID), editorTok,
			`{"isPublished":true,"impactLevel":"critical"}`},
		{"editor PATCH admin published headline", http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", wsInc.ID, wsPub.ID), editorTok,
			`{"headline":"Tampered By Editor"}`},
		{"editor PATCH retract admin published", http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", wsInc.ID, wsPub.ID), editorTok,
			`{"isPublished":false}`},
	} {
		r := doBearerWithBody(t, router, attempt.method, attempt.path, attempt.tok, attempt.body)
		if r.Code != http.StatusForbidden {
			t.Fatalf("%s: status = %d body=%s, want 403", attempt.name, r.Code, r.Body.String())
		}
	}

	// 3. P1-2 (Demotion): Demoting admin1 to viewer MUST NOT drop the published workspace-wide outage!
	if _, err := db.Exec(`UPDATE users SET role_id = (SELECT id FROM roles WHERE name = 'viewer') WHERE id = ?`, admin1ID); err != nil {
		t.Fatalf("demote admin1: %v", err)
	}
	ov := fetchOverview()
	if len(ov.ActiveIncidents) != 1 || ov.ActiveIncidents[0].Headline != "Workspace SSO Latency" {
		t.Fatalf("demoting admin1 silently dropped workspace-wide incident! got %+v", ov.ActiveIncidents)
	}
	// Another global admin can cleanly retract the workspace-wide update.
	if r := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/incidents/%d/status-updates/%d", wsInc.ID, wsPub.ID), admin2Tok, `{"isPublished":false}`); r.Code != http.StatusOK {
		t.Fatalf("admin2 retract ws update = %d body=%s", r.Code, r.Body.String())
	}
	if ov2 := fetchOverview(); len(ov2.ActiveIncidents) != 0 || ov2.OverallStatus != model.StatusPageStatusOperational {
		t.Fatalf("expected clean operational state after retract, got status=%s active=%+v", ov2.OverallStatus, ov2.ActiveIncidents)
	}

	// 4. P1-1 & P1-2 (Unpublished confidential service): Admin update AND editor->admin promotion MUST NEVER leak!
	secretSvcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-sec-confidential", "Confidential Vault", "")
	rec = doBearerWithBody(t, router, http.MethodPost, "/incidents", admin2Tok,
		fmt.Sprintf(`{"title":"Confidential Outage","severity":"p1","resourceId":%d}`, secretSvcID))
	var secInc model.Incident
	_ = json.Unmarshal(rec.Body.Bytes(), &secInc)
	if r := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", secInc.ID), admin2Tok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"SECRET_ADMIN_UNPUB_LEAK","message":"Should NEVER appear","isPublished":true}`); r.Code != http.StatusCreated {
		t.Fatalf("admin update on unpublished svc = %d body=%s", r.Code, r.Body.String())
	}
	if r := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", secInc.ID), editorTok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"SECRET_EDITOR_PROMOTED_LEAK","message":"Should NEVER appear","isPublished":true}`); r.Code != http.StatusCreated {
		t.Fatalf("editor update on unpublished svc = %d body=%s", r.Code, r.Body.String())
	}
	// Promote editor -> admin!
	if _, err := db.Exec(`UPDATE users SET role_id = (SELECT id FROM roles WHERE name = 'admin') WHERE id = ?`, editorID); err != nil {
		t.Fatalf("promote editor: %v", err)
	}
	if ovSec := fetchOverview(); len(ovSec.ActiveIncidents) != 0 || ovSec.OverallStatus != model.StatusPageStatusOperational {
		t.Fatalf("unpublished service incident leaked onto /status/overview! status=%s active=%+v", ovSec.OverallStatus, ovSec.ActiveIncidents)
	}

	// 5. P1-1 (Unpublish, Archive, Delete): Admin-authored incident on published component hides IMMEDIATELY!
	pubSvcA := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-sec-pub-a", "Pub Service A", "")
	pubSvcB := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-sec-pub-b", "Pub Service B", "")

	recCompA := doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", admin2Tok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Public API A","isPublished":true}`, pubSvcA))
	var compA model.StatusPageComponent
	_ = json.Unmarshal(recCompA.Body.Bytes(), &compA)

	recCompB := doBearerWithBody(t, router, http.MethodPost, "/admin/status-page/components", admin2Tok,
		fmt.Sprintf(`{"resourceId":%d,"displayName":"Public API B","isPublished":true}`, pubSvcB))
	var compB model.StatusPageComponent
	_ = json.Unmarshal(recCompB.Body.Bytes(), &compB)

	recIncA := doBearerWithBody(t, router, http.MethodPost, "/incidents", admin2Tok,
		fmt.Sprintf(`{"title":"Pub A Outage","severity":"p1","resourceId":%d}`, pubSvcA))
	var incA model.Incident
	_ = json.Unmarshal(recIncA.Body.Bytes(), &incA)
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", incA.ID), admin2Tok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"API A Major Outage","message":"Down.","isPublished":true}`)

	// Visible while published:
	if ovA := fetchOverview(); ovA.OverallStatus != model.StatusPageStatusMajorOutage || len(ovA.ActiveIncidents) != 1 {
		t.Fatalf("expected API A outage visible while published, got status=%s active=%d", ovA.OverallStatus, len(ovA.ActiveIncidents))
	}
	// Unpublish component A -> IMMEDIATELY hidden!
	if r := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", compA.ID), admin2Tok, `{"isPublished":false}`); r.Code != http.StatusOK {
		t.Fatalf("unpublish compA = %d", r.Code)
	}
	if ovUnpub := fetchOverview(); ovUnpub.OverallStatus != model.StatusPageStatusOperational || len(ovUnpub.ActiveIncidents) != 0 {
		t.Fatalf("admin-authored incident stayed visible after unpublishing compA! status=%s active=%+v", ovUnpub.OverallStatus, ovUnpub.ActiveIncidents)
	}
	// Re-publish A, then archive pubSvcA -> IMMEDIATELY hidden!
	_ = doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/status-page/components/%d", compA.ID), admin2Tok, `{"isPublished":true}`)
	if _, err := db.Exec(`UPDATE resources SET archived_at = NOW() WHERE id = ?`, pubSvcA); err != nil {
		t.Fatalf("archive pubSvcA: %v", err)
	}
	if ovArch := fetchOverview(); ovArch.OverallStatus != model.StatusPageStatusOperational || len(ovArch.ActiveIncidents) != 0 {
		t.Fatalf("admin-authored incident stayed visible after archiving pubSvcA! status=%s active=%+v", ovArch.OverallStatus, ovArch.ActiveIncidents)
	}
	// Publish admin incident on B, then DELETE compB -> IMMEDIATELY hidden!
	recIncB := doBearerWithBody(t, router, http.MethodPost, "/incidents", admin2Tok,
		fmt.Sprintf(`{"title":"Pub B Outage","severity":"p1","resourceId":%d}`, pubSvcB))
	var incB model.Incident
	_ = json.Unmarshal(recIncB.Body.Bytes(), &incB)
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/status-updates", incB.ID), admin2Tok,
		`{"statusPhase":"investigating","impactLevel":"critical","headline":"API B Major Outage","message":"Down.","isPublished":true}`)
	if r := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/admin/status-page/components/%d", compB.ID), admin2Tok, ""); r.Code != http.StatusNoContent {
		t.Fatalf("delete compB = %d", r.Code)
	}
	if ovDel := fetchOverview(); ovDel.OverallStatus != model.StatusPageStatusOperational || len(ovDel.ActiveIncidents) != 0 {
		t.Fatalf("admin-authored incident stayed visible after deleting compB! status=%s active=%+v", ovDel.OverallStatus, ovDel.ActiveIncidents)
	}

	// 6. P2-1: Maintenance window name strips HTML angle brackets on projection.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('maintenance_window', 'Core <script>DB</script> Upgrade', 'internal reason', 1, 1, 1, ?, ?, ?, ?, ?)
	`, now.Add(time.Hour), now.Add(2*time.Hour), admin1ID, now, now); err != nil {
		t.Fatalf("seed angle-bracket maintenance window: %v", err)
	}
	ovMaint := fetchOverview()
	if len(ovMaint.MaintenanceWindows) != 1 || strings.ContainsAny(ovMaint.MaintenanceWindows[0].Name, "<>") ||
		ovMaint.MaintenanceWindows[0].Name != "Core scriptDB/script Upgrade" {
		t.Fatalf("maintenance window name must strip < and >, got %+v", ovMaint.MaintenanceWindows)
	}
}

func TestV160Wave2_OverviewRepeatableReadSnapshot_And_DSTElapsedAge(t *testing.T) {
	const dbName = "ch_v160_w2_snapshot_dst"
	db := setupIsolatedV160DB(t, dbName)

	adminID := insertAuthzTestUser(t, db, "w2-snap-admin@example.com", "admin")
	var envID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	// 1. Concurrent resolve/reopen snapshot consistency (pi P2):
	// Under REPEATABLE READ, GetStatusOverview MUST see each incident in EXACTLY ONE
	// bucket (active OR recent, NEVER 0 and NEVER duplicated) with ZERO duplicate updates.
	svcID := seedV160W2ServiceResource(t, db, envID, ownerID, "w2-snap-svc", "Snapshot Svc", "")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO status_page_components (
			resource_id, display_name, component_group, description, display_order, is_published,
			created_by_user_id, created_at, updated_at
		) VALUES (?, 'Snapshot API', 'Core Services', '', 1, 1, ?, ?, ?)
	`, svcID, adminID, now, now); err != nil {
		t.Fatalf("seed snapshot component: %v", err)
	}
	incRes, err := db.Exec(`
		INSERT INTO incidents (
			incident_key, title, severity, status, source,
			resource_id, scope_environment_id, scope_owner_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) VALUES ('INC-SNAP-001', 'Toggle Incident', 'p1', 'triggered', 'manual', ?, ?, ?, ?, ?, 1, ?, ?)
	`, svcID, envID, ownerID, now.Add(-time.Hour), adminID, now.Add(-time.Hour), now)
	if err != nil {
		t.Fatalf("seed toggle incident: %v", err)
	}
	incID64, _ := incRes.LastInsertId()
	for i := 1; i <= 5; i++ {
		updAt := now.Add(-time.Duration(10-i) * time.Minute)
		if _, err := db.Exec(`
			INSERT INTO incident_status_updates (
				incident_id, status_phase, impact_level, headline, message,
				is_published, author_user_id, created_at, updated_at
			) VALUES (?, 'investigating', 'major', ?, 'Snapshot check', 1, ?, ?, ?)
		`, incID64, fmt.Sprintf("Update #%d", i), adminID, updAt, updAt); err != nil {
			t.Fatalf("seed snapshot update %d: %v", i, err)
		}
	}

	stopFlip := make(chan struct{})
	flipDone := make(chan struct{})
	go func() {
		defer close(flipDone)
		resolved := false
		for {
			select {
			case <-stopFlip:
				return
			default:
				resolved = !resolved
				if resolved {
					_, _ = db.Exec(`UPDATE incidents SET status = 'resolved', resolved_at = UTC_TIMESTAMP(6) WHERE id = ?`, incID64)
				} else {
					_, _ = db.Exec(`UPDATE incidents SET status = 'triggered', resolved_at = NULL WHERE id = ?`, incID64)
				}
			}
		}
	}()

	statusRepo := mysql.NewStatusPageRepository(db)
	for iter := 0; iter < 40; iter++ {
		ov, err := statusRepo.GetStatusOverview(context.Background())
		if err != nil {
			close(stopFlip)
			<-flipDone
			t.Fatalf("GetStatusOverview iter %d: %v", iter, err)
		}
		totalMatches := len(ov.ActiveIncidents) + len(ov.RecentIncidents)
		if totalMatches != 1 {
			close(stopFlip)
			<-flipDone
			t.Fatalf("snapshot tear at iter %d: active=%d recent=%d (must sum to 1)", iter, len(ov.ActiveIncidents), len(ov.RecentIncidents))
		}
		var updates []model.StatusOverviewIncidentUpdate
		if len(ov.ActiveIncidents) == 1 {
			updates = ov.ActiveIncidents[0].Updates
		} else {
			updates = ov.RecentIncidents[0].Updates
		}
		if len(updates) != 5 {
			close(stopFlip)
			<-flipDone
			t.Fatalf("snapshot tear at iter %d: expected 5 unique updates, got %d", iter, len(updates))
		}
		seen := make(map[uint64]bool, len(updates))
		for _, u := range updates {
			if seen[u.ID] {
				close(stopFlip)
				<-flipDone
				t.Fatalf("duplicate update id %d at iter %d", u.ID, iter)
			}
			seen[u.ID] = true
		}
	}
	close(stopFlip)
	<-flipDone

	// 2. DST spring-forward & fall-back elapsed age (pi P1-2):
	// Verify UNIX_TIMESTAMP() - UNIX_TIMESTAMP(r.created_at) computes exact UTC
	// elapsed seconds across America/New_York spring-forward (01:50 -> 03:10 = 1200s, NOT 4800s!)
	// and fall-back (00:50 EDT -> second 01:10 EST = 4800s, NOT 1200s!).
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SET time_zone = 'America/New_York'`); err != nil {
		// Stock mysql:8.0 image may ship without loaded named tz tables; verify fixed-offset UTC epoch subtraction as fallback.
		t.Logf("named timezone America/New_York unavailable in MySQL container (%v); verifying fixed-offset session epoch subtraction", err)
		if _, err := conn.ExecContext(context.Background(), `SET time_zone = '-05:00'`); err != nil {
			t.Fatalf("SET time_zone -05:00: %v", err)
		}
		if _, err := conn.ExecContext(context.Background(), `SET timestamp = 1772953800`); err != nil {
			t.Fatalf("SET timestamp: %v", err)
		}
		defer func() { _, _ = conn.ExecContext(context.Background(), `SET timestamp = DEFAULT`) }()
		var ageSec int64
		if err := conn.QueryRowContext(context.Background(), `
			SELECT CAST(UNIX_TIMESTAMP() AS SIGNED) - CAST(UNIX_TIMESTAMP('2026-03-08 01:50:00') AS SIGNED)
		`).Scan(&ageSec); err != nil {
			t.Fatalf("query epoch age: %v", err)
		}
		if ageSec != 1200 {
			t.Fatalf("fixed-offset ageSec = %d, want 1200", ageSec)
		}
		return
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `SET timestamp = DEFAULT`)
		_, _ = conn.ExecContext(context.Background(), `SET time_zone = DEFAULT`)
	}()

	// Spring-forward: 2026-03-08 01:50:00 EST (06:50 UTC) -> 03:10:00 EDT (07:10 UTC, epoch 1772953800) => 1200s exact!
	if _, err := conn.ExecContext(context.Background(), `SET timestamp = 1772953800`); err != nil {
		t.Fatalf("SET spring-forward timestamp: %v", err)
	}
	var springAge int64
	if err := conn.QueryRowContext(context.Background(), `
		SELECT CAST(UNIX_TIMESTAMP() AS SIGNED) - CAST(UNIX_TIMESTAMP('2026-03-08 01:50:00') AS SIGNED)
	`).Scan(&springAge); err != nil {
		t.Fatalf("query spring-forward age: %v", err)
	}
	if springAge != 1200 {
		t.Fatalf("DST spring-forward elapsed seconds = %d, want 1200 (20m, NOT 4800s)", springAge)
	}

	// Fall-back: 2026-11-01 00:50:00 EDT (04:50 UTC) -> second 01:10:00 EST (06:10 UTC, epoch 1793513400) => 4800s exact!
	if _, err := conn.ExecContext(context.Background(), `SET timestamp = 1793513400`); err != nil {
		t.Fatalf("SET fall-back timestamp: %v", err)
	}
	var fallAge int64
	if err := conn.QueryRowContext(context.Background(), `
		SELECT CAST(UNIX_TIMESTAMP() AS SIGNED) - CAST(UNIX_TIMESTAMP('2026-11-01 00:50:00') AS SIGNED)
	`).Scan(&fallAge); err != nil {
		t.Fatalf("query fall-back age: %v", err)
	}
	if fallAge != 4800 {
		t.Fatalf("DST fall-back elapsed seconds = %d, want 4800 (80m, NOT 1200s)", fallAge)
	}
}
