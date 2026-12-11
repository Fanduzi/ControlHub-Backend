//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/migrations"
)

func setupV140Wave1TestServer(t *testing.T, prefix string) (*sql.DB, http.Handler, serverboot.Parts, string) {
	t.Helper()
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName(prefix)
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const adminEmail = "v140-w1-admin@example.com"
	insertAuthzTestUser(t, db, adminEmail, "admin")

	cfg := config.Config{
		JWTSecret:               authzIntegrationSecret,
		PersonalQueryTokens:     true,
		DeploymentInvestigation: true,
		WebhookAllowPrivateURLs: true,
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)

	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	return db, router, parts, adminToken
}

func assertAPIErrorCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("HTTP status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
	}
	var env struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, rec.Body.String())
	}
	if env.Error != wantCode {
		t.Fatalf("error = %q, want %q; body=%s", env.Error, wantCode, rec.Body.String())
	}
}

func TestV140Wave1Migration00057RoundTrip(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m57_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 56); err != nil {
		t.Fatalf("goose UpTo(56): %v", err)
	}
	if err := goose.UpTo(db, ".", 57); err != nil {
		t.Fatalf("goose UpTo(57): %v", err)
	}
	for _, tbl := range []string{"incident_postmortem_drafts", "resource_health_probe_buckets", "service_slos"} {
		if !tableExists(t, db, tbl) {
			t.Fatalf("expected table %s after UpTo(57)", tbl)
		}
	}

	adminID := insertAuthzTestUser(t, db, "m57-admin@example.com", "admin")
	var prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	svc, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "m57-svc", DisplayName: "M57 Svc",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	mpRes, err := db.Exec(`
		INSERT INTO machine_principals (name, created_by_user_id, created_at)
		VALUES ('m57-wide-mp', ?, ?)
	`, adminID, now)
	if err != nil {
		t.Fatalf("insert machine_principal: %v", err)
	}
	mpID, _ := mpRes.LastInsertId()

	// 1. Widened CHECK must accept 9 scopes and guarded Down must refuse rollback while >8 scopes exist.
	nineScopes := `["inventory:read","relations:read","audit:read","named-views:read","inventory:ingest","health:write","deployments:write","ops:read","postmortem:draft"]`
	credRes, err := db.Exec(`
		INSERT INTO machine_principal_credentials (machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (?, 'm57wide000000001', UNHEX(REPEAT('a', 64)), CAST(? AS JSON), ?, ?, ?)
	`, mpID, nineScopes, now.Add(24*time.Hour), adminID, now)
	if err != nil {
		t.Fatalf("insert 9-scope credential under 00057: %v", err)
	}
	credID, _ := credRes.LastInsertId()
	if err := goose.DownTo(db, ".", 56); err == nil || !strings.Contains(err.Error(), ">8 scopes") {
		t.Fatalf("expected guarded Down refusal on >8 scopes, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM machine_principal_credentials WHERE id = ?`, credID); err != nil {
		t.Fatalf("clear wide credential: %v", err)
	}

	// 2. Guarded Down must refuse rollback while incident_postmortem_drafts holds rows.
	incRes, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, severity, status, resource_id, scope_environment_id, scope_owner_id, triggered_at, created_at, updated_at)
		VALUES ('INC-M57-001', 'M57 Incident', 'p1', 'triggered', ?, ?, ?, ?, ?, ?)
	`, svc.ID, prodEnvID, ownerID, now, now, now)
	if err != nil {
		t.Fatalf("insert incident: %v", err)
	}
	incID, _ := incRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO incident_postmortem_drafts (incident_id, owner_user_id, summary, root_cause, action_items, created_at, updated_at)
		VALUES (?, ?, 'Draft summary', 'Draft cause', 'Draft actions', ?, ?)
	`, incID, adminID, now, now); err != nil {
		t.Fatalf("insert postmortem draft: %v", err)
	}
	if err := goose.DownTo(db, ".", 56); err == nil || !strings.Contains(err.Error(), "incident_postmortem_drafts") {
		t.Fatalf("expected guarded Down refusal on incident_postmortem_drafts, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM incident_postmortem_drafts`); err != nil {
		t.Fatalf("clear postmortem drafts: %v", err)
	}

	// 3. DB CHECK constraints on service_slos must reject invalid target_value / window_days / burn thresholds,
	//    and guarded Down must refuse rollback while service_slos holds rows.
	for _, bad := range []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "ratio target 100 rejected",
			query: `INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, created_by_user_id, updated_by_user_id) VALUES (?, 'Bad100', 'probe_availability', 100.0000, 30, ?, ?)`,
			args:  []any{svc.ID, adminID, adminID},
		},
		{
			name:  "mttr target 0 rejected",
			query: `INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, created_by_user_id, updated_by_user_id) VALUES (?, 'Bad0', 'incident_mttr', 0.0000, 30, ?, ?)`,
			args:  []any{svc.ID, adminID, adminID},
		},
		{
			name:  "mttr target above 604800 rejected",
			query: `INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, created_by_user_id, updated_by_user_id) VALUES (?, 'BadMax', 'incident_mttr', 604801.0000, 30, ?, ?)`,
			args:  []any{svc.ID, adminID, adminID},
		},
		{
			name:  "window 14 rejected",
			query: `INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, created_by_user_id, updated_by_user_id) VALUES (?, 'BadWin', 'probe_availability', 99.9000, 14, ?, ?)`,
			args:  []any{svc.ID, adminID, adminID},
		},
		{
			name:  "fast burn threshold below slow rejected",
			query: `INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, burn_rate_fast_threshold, burn_rate_slow_threshold, created_by_user_id, updated_by_user_id) VALUES (?, 'BadBurn', 'probe_availability', 99.9000, 30, 4.00, 6.00, ?, ?)`,
			args:  []any{svc.ID, adminID, adminID},
		},
	} {
		if _, err := db.Exec(bad.query, bad.args...); err == nil {
			t.Fatalf("expected DB CHECK failure for %s", bad.name)
		}
	}

	if _, err := db.Exec(`
		INSERT INTO service_slos (resource_id, name, sli_kind, target_value, window_days, created_by_user_id, updated_by_user_id)
		VALUES (?, 'Valid Avail', 'probe_availability', 99.9000, 30, ?, ?)
	`, svc.ID, adminID, adminID); err != nil {
		t.Fatalf("insert valid service_slo: %v", err)
	}
	if err := goose.DownTo(db, ".", 56); err == nil || !strings.Contains(err.Error(), "service_slos") {
		t.Fatalf("expected guarded Down refusal on service_slos, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM service_slos`); err != nil {
		t.Fatalf("clear service_slos: %v", err)
	}

	// 4. Guarded Down must refuse rollback while resource_health_probe_buckets holds rows.
	if _, err := db.Exec(`
		INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count)
		VALUES (?, ?, 1, 1)
	`, svc.ID, now.Truncate(time.Hour)); err != nil {
		t.Fatalf("insert probe bucket: %v", err)
	}
	if err := goose.DownTo(db, ".", 56); err == nil || !strings.Contains(err.Error(), "resource_health_probe_buckets") {
		t.Fatalf("expected guarded Down refusal on resource_health_probe_buckets, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM resource_health_probe_buckets`); err != nil {
		t.Fatalf("clear probe buckets: %v", err)
	}

	// 5. Clean DownTo(56) must drop all 3 tables and restore the 1..8 scope CHECK.
	if err := goose.DownTo(db, ".", 56); err != nil {
		t.Fatalf("clean DownTo(56): %v", err)
	}
	for _, tbl := range []string{"incident_postmortem_drafts", "resource_health_probe_buckets", "service_slos"} {
		if tableExists(t, db, tbl) {
			t.Fatalf("table %s must be dropped after DownTo(56)", tbl)
		}
	}
	if _, err := db.Exec(`
		INSERT INTO machine_principal_credentials (machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (?, 'm57old8000000001', UNHEX(REPEAT('b', 64)), CAST(? AS JSON), ?, ?, ?)
	`, mpID, nineScopes, now.Add(24*time.Hour), adminID, now); err == nil {
		t.Fatal("expected restored 00056 CHECK to reject 9-scope credential")
	}

	// 6. Re-upgrade 56 -> 57 cleanly.
	if err := goose.UpTo(db, ".", 57); err != nil {
		t.Fatalf("re-up 56 -> 57: %v", err)
	}
	for _, tbl := range []string{"incident_postmortem_drafts", "resource_health_probe_buckets", "service_slos"} {
		if !tableExists(t, db, tbl) {
			t.Fatalf("expected table %s after re-up 56 -> 57", tbl)
		}
	}
}

func TestV140Wave1PersonalSREMCPAccessProdMFAAndPostmortemDrafts(t *testing.T) {
	db, router, _, adminToken := setupV140Wave1TestServer(t, "v140_sre_mfa")
	httpSrv := httptest.NewServer(router)
	defer httpSrv.Close()

	var prodEnvID, stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	ownerBRes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Billing Team V140', 'billing-v140@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := ownerBRes.LastInsertId()
	ownerB := uint64(ownerB64)

	createTeam := func(slug, name string, ownerID uint64, scopesJSON string) model.AdminTeam {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken,
			fmt.Sprintf(`{"slug":%q,"name":%q,"ownerId":%d}`, slug, name, ownerID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create team %s = %d body=%s", slug, rec.Code, rec.Body.String())
		}
		var team model.AdminTeam
		_ = json.Unmarshal(rec.Body.Bytes(), &team)
		if sRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", team.ID), adminToken, scopesJSON); sRec.Code != http.StatusOK {
			t.Fatalf("set scopes for %s = %d body=%s", slug, sRec.Code, sRec.Body.String())
		}
		return team
	}
	teamA := createTeam("v140-team-a", "V140 Team A", ownerA,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d},{"environmentId":%d,"ownerId":%d}]}`, prodEnvID, ownerA, stgEnvID, ownerA))
	teamB := createTeam("v140-team-b", "V140 Team B", ownerB,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, prodEnvID, ownerB))

	editorAID := insertAuthzTestUser(t, db, "v140-editor-a@example.com", "editor")
	editorBID := insertAuthzTestUser(t, db, "v140-editor-b@example.com", "editor")
	insertAuthzTestUser(t, db, "v140-viewer@example.com", "viewer")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, editorAID, editorBID)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, editorAID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add editorA = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, editorBID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add editorB = %d body=%s", rec.Code, rec.Body.String())
	}
	editorAToken := mustLogin(t, router, "v140-editor-a@example.com", "secret123")
	editorBToken := mustLogin(t, router, "v140-editor-b@example.com", "secret123")
	viewerToken := mustLogin(t, router, "v140-viewer@example.com", "secret123")

	// [W1-P0-2]: Viewer cannot mint personal tokens; service machine principals cannot receive personal-only SRE scopes.
	if rec := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", viewerToken, `{"name":"viewer-sre","scopes":["ops:read"]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer personal token mint = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	for _, badScope := range []string{"ops:read", "postmortem:draft"} {
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/machine-principals", adminToken,
			fmt.Sprintf(`{"name":"svc-bad-%s","scopes":[%q]}`, strings.ReplaceAll(badScope, ":", "-"), badScope))
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Fatalf("service principal with personal-only scope %q = %d, want 400/403; body=%s", badScope, rec.Code, rec.Body.String())
		}
	}

	// Mint editorA personal token with all 7 personal scopes (exercising widened scope set).
	mintRec := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", editorAToken, `{
		"name":"editorA-sre-byoa",
		"lifetimeDays":1,
		"scopes":["inventory:read","relations:read","governed-select","investigations:read","investigations:draft","ops:read","postmortem:draft"]
	}`)
	if mintRec.Code != http.StatusCreated {
		t.Fatalf("mint editorA personal token = %d body=%s", mintRec.Code, mintRec.Body.String())
	}
	var personalCred model.MachineCredentialIssue
	if err := json.Unmarshal(mintRec.Body.Bytes(), &personalCred); err != nil || personalCred.Secret == "" {
		t.Fatalf("decode personal token: %v body=%s", err, mintRec.Body.String())
	}

	// Seed active services (Team A prod + staging + staging-cross-prod, Team B prod).
	resRepo := mysql.NewResourceRepository(db)
	mustCreateSvc := func(name string, envID, ownerID uint64) *model.Resource {
		t.Helper()
		r, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: name, DisplayName: strings.ToUpper(name),
			EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatalf("create svc %s: %v", name, err)
		}
		return r
	}
	prodSvcA := mustCreateSvc("v140-prod-svc-a", prodEnvID, ownerA)
	stgSvcA := mustCreateSvc("v140-stg-svc-a", stgEnvID, ownerA)
	stgLinkedProdSvcA := mustCreateSvc("v140-stg-linked-prod-a", stgEnvID, ownerA)
	prodSvcB := mustCreateSvc("v140-prod-svc-b", prodEnvID, ownerB)

	now := time.Now().UTC().Truncate(time.Second)
	// Prod service depends_on staging resource -> blast radius of staging resource impacts prod (highestTier == production)!
	mustExec(t, db, `INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type, created_at) VALUES (?, ?, 'depends_on', ?)`,
		prodSvcA.ID, stgLinkedProdSvcA.ID, now)

	// Seed incidents, changes, governance windows, runbooks, discovery run, and service SLOs.
	mustCreateIncident := func(title string, resID, envID uint64) model.Incident {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken,
			fmt.Sprintf(`{"title":%q,"severity":"p1","resourceId":%d,"environmentId":%d}`, title, resID, envID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create incident %s = %d body=%s", title, rec.Code, rec.Body.String())
		}
		var inc model.Incident
		_ = json.Unmarshal(rec.Body.Bytes(), &inc)
		return inc
	}
	prodIncA := mustCreateIncident("Team A Prod Outage", prodSvcA.ID, prodEnvID)
	stgIncA := mustCreateIncident("Team A Staging Blip", stgSvcA.ID, stgEnvID)
	prodIncB := mustCreateIncident("Team B Prod Outage", prodSvcB.ID, prodEnvID)

	mustCreateChange := func(title string, resID, envID uint64) model.ChangeRequest {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/changes", adminToken,
			fmt.Sprintf(`{"title":%q,"description":"planned rollout","changeType":"deployment","riskLevel":"medium","resourceId":%d,"scopeEnvironmentId":%d}`, title, resID, envID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create change %s = %d body=%s", title, rec.Code, rec.Body.String())
		}
		var ch model.ChangeRequest
		_ = json.Unmarshal(rec.Body.Bytes(), &ch)
		return ch
	}
	prodChgA := mustCreateChange("Team A Prod Deploy", prodSvcA.ID, prodEnvID)
	stgChgA := mustCreateChange("Team A Staging Deploy", stgSvcA.ID, stgEnvID)

	mustCreateGW := func(name string, resID, envID uint64) model.GovernanceWindow {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/governance-windows", adminToken,
			fmt.Sprintf(`{"windowKind":"maintenance_window","name":%q,"resourceId":%d,"scopeEnvironmentId":%d,"startsAt":%q,"endsAt":%q}`,
				name, resID, envID, now.Add(-10*time.Minute).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create gw %s = %d body=%s", name, rec.Code, rec.Body.String())
		}
		var gw model.GovernanceWindow
		_ = json.Unmarshal(rec.Body.Bytes(), &gw)
		return gw
	}
	prodGWA := mustCreateGW("Prod Maint A", prodSvcA.ID, prodEnvID)
	stgGWA := mustCreateGW("Staging Maint A", stgSvcA.ID, stgEnvID)

	// Create published prod (with required param), global, and staging SOP runbooks (all matching resourceType="service").
	mustCreateRunbookJSON := func(slug, body string) model.Runbook {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", adminToken, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create runbook %s = %d body=%s", slug, rec.Code, rec.Body.String())
		}
		var detail model.RunbookDetail
		_ = json.Unmarshal(rec.Body.Bytes(), &detail)
		pubRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", detail.Runbook.ID), adminToken, `{}`)
		if pubRec.Code != http.StatusOK {
			t.Fatalf("publish runbook %s = %d body=%s", slug, pubRec.Code, pubRec.Body.String())
		}
		var rb model.Runbook
		_ = json.Unmarshal(pubRec.Body.Bytes(), &rb)
		return rb
	}
	prodRBA := mustCreateRunbookJSON("v140-prod-sop-a", fmt.Sprintf(
		`{"slug":"v140-prod-sop-a","name":"Prod SOP A","owningTeamId":%d,"scopeEnvironmentId":%d,"actionKind":"sop_only","resourceType":"service","sopMarkdown":"# Prod SOP A\nSafe steps.","parametersSchema":[{"name":"reason","format":"plain_text","required":true}]}`,
		teamA.ID, prodEnvID))
	stgRBA := mustCreateRunbookJSON("v140-stg-sop-a", fmt.Sprintf(
		`{"slug":"v140-stg-sop-a","name":"Staging SOP A","owningTeamId":%d,"scopeEnvironmentId":%d,"actionKind":"sop_only","resourceType":"service","sopMarkdown":"# Staging SOP A\nSafe steps."}`,
		teamA.ID, stgEnvID))
	globalRB := mustCreateRunbookJSON("v140-global-sop", `{"slug":"v140-global-sop","name":"Global SOP","isGlobal":true,"actionKind":"sop_only","resourceType":"service","sopMarkdown":"# Global SOP\nGlobal steps."}`)

	// Seed a staging CI + staging incident, then reassign the CI to production to test [P1-1] live CI tier re-check.
	movedSvcA := mustCreateSvc("v140-moved-to-prod-a", stgEnvID, ownerA)
	movedIncA := mustCreateIncident("Team A Moved CI Incident", movedSvcA.ID, stgEnvID)
	mustExec(t, db, `UPDATE resources SET environment_id = ? WHERE id = ?`, prodEnvID, movedSvcA.ID)

	// Seed a staging discovery run.
	mustExec(t, db, `
		INSERT INTO discovery_runs (batch_scan_id, source, status, environment_id, discovered_count, created_count, updated_count, omitted_count, skipped_count, started_at, completed_at)
		VALUES ('v140-stg-scan-1', 'k8s', 'completed', ?, 1, 1, 0, 0, 0, ?, ?)
	`, stgEnvID, now.Add(-time.Minute), now)

	// Seed service SLOs for Team A prod/staging and Team B prod.
	mustCreateSLO := func(name string, resID uint64) model.ServiceSLOWithEvaluation {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
			fmt.Sprintf(`{"resourceId":%d,"name":%q,"sliKind":"probe_availability","targetValue":99.9,"windowDays":30}`, resID, name))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create slo %s = %d body=%s", name, rec.Code, rec.Body.String())
		}
		var out model.ServiceSLOWithEvaluation
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	prodSLOA := mustCreateSLO("Team A Prod Avail", prodSvcA.ID)
	stgSLOA := mustCreateSLO("Team A Staging Avail", stgSvcA.ID)
	prodSLOB := mustCreateSLO("Team B Prod Avail", prodSvcB.ID)

	// [W1-P0-3]: Personal token reading GET /incidents/{id} must return 200 (zero HTTP 500!),
	// out-of-scope Team B incident returns 404, and PersonalQueryBudget records reservations.
	budgetCountBefore := catalogCount(t, db, fmt.Sprintf(`SELECT COUNT(*) FROM personal_query_reservations WHERE owner_user_id = %d`, editorAID))
	incRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncA.ID), personalCred.Secret)
	if incRec.Code != http.StatusOK {
		t.Fatalf("personal GET /incidents/%d = %d, want 200 (zero 500 regression); body=%s", prodIncA.ID, incRec.Code, incRec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncB.ID), personalCred.Secret); rec.Code != http.StatusNotFound {
		t.Fatalf("personal GET Team B incident = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	budgetCountAfter := catalogCount(t, db, fmt.Sprintf(`SELECT COUNT(*) FROM personal_query_reservations WHERE owner_user_id = %d`, editorAID))
	if budgetCountAfter <= budgetCountBefore {
		t.Fatalf("expected PersonalQueryBudget reservations to increment on personal SRE reads (before=%d after=%d)", budgetCountBefore, budgetCountAfter)
	}

	// [W1-P0-4]: Enable require_mfa_for_production_access = 1 while editorA is NOT enrolled in MFA.
	// Every unfiltered or production SRE read/draft (plus transitive prod blast-radius!) MUST fail closed with 403 mfa_enrollment_required.
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)
	blockedProdChecks := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/incidents", ""},
		{http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncA.ID), ""},
		{http.MethodGet, fmt.Sprintf("/incidents/%d", movedIncA.ID), ""}, // [P1-1]: staging incident whose CI moved to production
		{http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius", prodSvcA.ID), ""},
		{http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius", stgLinkedProdSvcA.ID), ""}, // transitive prod impact
		{http.MethodGet, "/changes", ""},
		{http.MethodGet, fmt.Sprintf("/changes/%d", prodChgA.ID), ""},
		{http.MethodGet, "/governance-windows", ""},
		{http.MethodGet, fmt.Sprintf("/governance-windows/%d", prodGWA.ID), ""},
		{http.MethodGet, "/runbooks", ""},
		{http.MethodGet, fmt.Sprintf("/runbooks/%d", prodRBA.ID), ""},
		{http.MethodGet, fmt.Sprintf("/runbooks/%d", globalRB.ID), ""},
		{http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", prodRBA.ID), `{}`},                                           // [P0-1]: missing required param must return 403, not 400 oracle
		{http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", globalRB.ID), fmt.Sprintf(`{"resourceId":%d}`, stgSvcA.ID)}, // [P0-1]: global runbook + staging CI must return 403
		{http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", globalRB.ID), fmt.Sprintf(`{"scopeEnvironmentId":%d}`, stgEnvID)},
		{http.MethodGet, "/ops/metrics/sre", ""},
		{http.MethodGet, "/ops/metrics/sre?tier=staging", ""}, // missing explicit environmentId -> fail closed
		{http.MethodGet, "/ops/metrics/sre/trends", ""},
		{http.MethodGet, "/ops/discovery-runs", ""},
		{http.MethodGet, "/ops/slos", ""},
		{http.MethodGet, fmt.Sprintf("/ops/slos/%d", prodSLOA.ID), ""},
		{http.MethodGet, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), ""},
		{http.MethodPut, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), `{"summary":"blocked prod draft"}`},
		{http.MethodDelete, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), ""},
	}
	for _, tc := range blockedProdChecks {
		var rec *httptest.ResponseRecorder
		if tc.body != "" {
			rec = doBearerWithBody(t, router, tc.method, tc.path, personalCred.Secret, tc.body)
		} else {
			rec = doBearer(t, router, tc.method, tc.path, personalCred.Secret)
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("unenrolled personal %s %s = %d, want 403 mfa_enrollment_required; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		assertAPIErrorCode(t, rec, http.StatusForbidden, "mfa_enrollment_required")
	}

	// Explicitly staging-scoped SRE reads & staging draft save/get/delete MUST succeed even without MFA!
	// Reset editorA's 1-minute PersonalQueryBudget window between test phases so 20 blocked + 18 staging calls don't trip the 30 req/min cap.
	mustExec(t, db, `DELETE FROM personal_query_reservations WHERE owner_user_id = ?`, editorAID)
	allowedStagingChecks := []struct {
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{http.MethodGet, fmt.Sprintf("/incidents?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/incidents/%d", stgIncA.ID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius", stgSvcA.ID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/changes?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/changes/%d", stgChgA.ID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/governance-windows?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/governance-windows/%d", stgGWA.ID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/runbooks?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/runbooks/%d", stgRBA.ID), "", http.StatusOK},
		{http.MethodPost, fmt.Sprintf("/runbooks/%d/dry-run", stgRBA.ID), `{}`, http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/ops/metrics/sre?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/ops/metrics/sre/trends?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/ops/discovery-runs?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/ops/slos?environmentId=%d", stgEnvID), "", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/ops/slos/%d", stgSLOA.ID), "", http.StatusOK},
		{http.MethodPut, fmt.Sprintf("/incidents/%d/postmortem-draft", stgIncA.ID), `{"summary":"Staging RCA","rootCause":"Config typo","actionItems":"Add lint"}`, http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/incidents/%d/postmortem-draft", stgIncA.ID), "", http.StatusOK},
		{http.MethodDelete, fmt.Sprintf("/incidents/%d/postmortem-draft", stgIncA.ID), "", http.StatusNoContent},
	}
	for _, tc := range allowedStagingChecks {
		var rec *httptest.ResponseRecorder
		if tc.body != "" {
			rec = doBearerWithBody(t, router, tc.method, tc.path, personalCred.Secret, tc.body)
		} else {
			rec = doBearer(t, router, tc.method, tc.path, personalCred.Secret)
		}
		if rec.Code != tc.wantStatus {
			t.Fatalf("unenrolled personal staging %s %s = %d, want %d; body=%s", tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
		}
		// [P1-1]: Staging incident detail for unenrolled personal token must include staging suggested runbook
		// while strictly omitting production and global suggested runbooks.
		if tc.method == http.MethodGet && tc.path == fmt.Sprintf("/incidents/%d", stgIncA.ID) {
			var incDetail model.IncidentDetail
			if err := json.Unmarshal(rec.Body.Bytes(), &incDetail); err != nil {
				t.Fatalf("decode staging incident detail: %v", err)
			}
			var sawStg bool
			for _, sr := range incDetail.SuggestedRunbooks {
				if sr.ID == prodRBA.ID || sr.ID == globalRB.ID {
					t.Fatalf("unenrolled personal staging incident leaked prod/global suggested runbook: %+v", sr)
				}
				if sr.ID == stgRBA.ID {
					sawStg = true
				}
			}
			if !sawStg {
				t.Fatalf("expected staging suggested runbook %d in staging incident detail, got %+v", stgRBA.ID, incDetail.SuggestedRunbooks)
			}
		}
	}
	// Confirm machine-attributed discard audit event was written for staging draft delete.
	var discardAuditCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM audit_events
		WHERE event_type = 'incident.postmortem_draft.discarded'
		  AND actor_machine_principal_id = ?
		  AND actor_user_id IS NULL
	`, personalCred.Principal.ID).Scan(&discardAuditCount); err != nil || discardAuditCount != 1 {
		t.Fatalf("expected 1 machine-attributed discard audit row, got count=%d err=%v", discardAuditCount, err)
	}

	// Enroll editorA in TOTP MFA -> prod SRE reads now succeed strictly within Team A scope!
	mustExec(t, db, `DELETE FROM personal_query_reservations WHERE owner_user_id = ?`, editorAID)
	mustExec(t, db, `
		INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, updated_at)
		VALUES (?, 'v1:v140-totp-stub', 1, ?, ?, ?)
	`, editorAID, now, now, now)
	for _, path := range []string{
		"/incidents",
		fmt.Sprintf("/incidents/%d", prodIncA.ID),
		fmt.Sprintf("/incidents/%d", movedIncA.ID),
		fmt.Sprintf("/resources/%d/blast-radius", prodSvcA.ID),
		fmt.Sprintf("/changes/%d", prodChgA.ID),
		"/ops/metrics/sre",
		fmt.Sprintf("/ops/slos/%d", prodSLOA.ID),
	} {
		if rec := doBearer(t, router, http.MethodGet, path, personalCred.Secret); rec.Code != http.StatusOK {
			t.Fatalf("MFA-enrolled personal GET %s = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
		}
	}
	// Team B SLO & incident stay invisible (404) even after MFA enrollment.
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/slos/%d", prodSLOB.ID), personalCred.Secret); rec.Code != http.StatusNotFound {
		t.Fatalf("personal GET Team B SLO = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	// [W1-P0-5]: Private Personal Postmortem Draft Air-Gap & Human-Only Promotion.
	saveRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), personalCred.Secret, `{
		"summary":"Cache stampede saturated DB pool",
		"rootCause":"Missing singleflight on hot product key",
		"actionItems":"1. Add singleflight\n2. Alert at 75% pool saturation",
		"evidence":{"incidentRef":"INC-V140","queries":["show processlist"]}
	}`)
	if saveRec.Code != http.StatusOK {
		t.Fatalf("personal PUT postmortem-draft = %d body=%s", saveRec.Code, saveRec.Body.String())
	}
	var savedDraft model.PostmortemDraft
	if err := json.Unmarshal(saveRec.Body.Bytes(), &savedDraft); err != nil {
		t.Fatalf("decode saved draft: %v", err)
	}
	if savedDraft.Status != model.PostmortemDraftStatusDraft || savedDraft.ActorMachinePrincipalID == nil || *savedDraft.ActorMachinePrincipalID != personalCred.Principal.ID {
		t.Fatalf("unexpected saved draft metadata: %+v", savedDraft)
	}
	// Shared incidents.postmortem_summary MUST remain NULL until human promotion!
	var sharedSummary sql.NullString
	if err := db.QueryRow(`SELECT postmortem_summary FROM incidents WHERE id = ?`, prodIncA.ID).Scan(&sharedSummary); err != nil {
		t.Fatalf("query shared incident postmortem: %v", err)
	}
	if sharedSummary.Valid {
		t.Fatalf("shared incidents.postmortem_summary leaked draft before promotion: %q", sharedSummary.String)
	}
	// Machine-attributed saved audit row.
	var savedAuditCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM audit_events
		WHERE event_type = 'incident.postmortem_draft.saved'
		  AND actor_machine_principal_id = ?
		  AND actor_user_id IS NULL
	`, personalCred.Principal.ID).Scan(&savedAuditCount); err != nil || savedAuditCount < 1 {
		t.Fatalf("expected machine-attributed saved audit row, got count=%d err=%v", savedAuditCount, err)
	}
	// Strict per-owner isolation: even admin and editorB get 404 reading editorA's private draft!
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), adminToken); rec.Code != http.StatusNotFound {
		t.Fatalf("admin reading editorA private draft = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncA.ID), editorBToken); rec.Code != http.StatusNotFound {
		t.Fatalf("editorB reading editorA private draft = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	// Out-of-scope incident write rejected with 404.
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/incidents/%d/postmortem-draft", prodIncB.ID), personalCred.Secret, `{"summary":"cross team"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("personal PUT Team B draft = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	// Mutating / approval / execution / promotion routes MUST reject personal token with 403!
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, fmt.Sprintf("/incidents/%d/postmortem-draft/promote", prodIncA.ID), `{}`},
		{http.MethodPost, fmt.Sprintf("/incidents/%d/acknowledge", prodIncA.ID), `{}`},
		{http.MethodPost, fmt.Sprintf("/incidents/%d/resolve", prodIncA.ID), `{}`},
		{http.MethodPost, fmt.Sprintf("/changes/%d/approve", prodChgA.ID), `{}`},
		{http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", prodRBA.ID), `{}`},
		{http.MethodPost, "/ops/slos", fmt.Sprintf(`{"resourceId":%d,"name":"Forbidden","sliKind":"probe_availability","targetValue":99.5,"windowDays":7}`, prodSvcA.ID)},
	} {
		rec := doBearerWithBody(t, router, tc.method, tc.path, personalCred.Secret, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("personal token mutating %s %s = %d, want 403; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Human owner promotes draft -> atomically updates incidents.postmortem_*, timeline, draft status, and human-attributed audit!
	promRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/postmortem-draft/promote", prodIncA.ID), editorAToken, `{}`)
	if promRec.Code != http.StatusOK {
		t.Fatalf("human POST promote = %d body=%s", promRec.Code, promRec.Body.String())
	}
	var promResp model.PostmortemDraftPromoteResponse
	if err := json.Unmarshal(promRec.Body.Bytes(), &promResp); err != nil {
		t.Fatalf("decode promote response: %v", err)
	}
	if promResp.Draft.Status != model.PostmortemDraftStatusPromoted || promResp.Draft.PromotedAt == nil {
		t.Fatalf("unexpected promoted draft state: %+v", promResp.Draft)
	}
	if promResp.Incident.PostmortemSummary == nil || *promResp.Incident.PostmortemSummary != "Cache stampede saturated DB pool" {
		t.Fatalf("promoted incident summary = %v, want draft summary", promResp.Incident.PostmortemSummary)
	}
	var promAuditCount int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM audit_events
		WHERE event_type = 'incident.postmortem_draft.promoted'
		  AND actor_user_id = ?
		  AND actor_machine_principal_id IS NULL
	`, editorAID).Scan(&promAuditCount); err != nil || promAuditCount != 1 {
		t.Fatalf("expected 1 human-attributed promote audit row, got count=%d err=%v", promAuditCount, err)
	}
	// Second promote must conflict with 409 postmortem_draft_already_promoted.
	secondProm := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/postmortem-draft/promote", prodIncA.ID), editorAToken, `{}`)
	assertAPIErrorCode(t, secondProm, http.StatusConflict, "postmortem_draft_already_promoted")

	// [W1-P0-6]: End-to-end compiled controlhub-mcp stdio verification for SRE tools + confirmed postmortem draft!
	bin := filepath.Join(t.TempDir(), "controlhub-mcp")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", bin, "./cmd/controlhub-mcp")
	build.Dir = filepath.Dir(resolveMigrationsDir())
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build controlhub-mcp: %v\n%s", err, out)
	}
	mcpClient := connectFullStackMCP(t, bin, httpSrv.URL, personalCred.Secret)
	incText := personalMCPCall(t, mcpClient, "get_incident", map[string]any{"incidentId": prodIncA.ID}, "")
	if !strings.Contains(incText, "Team A Prod Outage") {
		t.Fatalf("MCP get_incident missing title: %s", incText)
	}
	sloText := personalMCPCall(t, mcpClient, "list_service_slos", map[string]any{"resourceId": prodSvcA.ID}, "")
	if !strings.Contains(sloText, "Team A Prod Avail") {
		t.Fatalf("MCP list_service_slos missing SLO: %s", sloText)
	}
	// Unknown/forbidden field injection (e.g. status="promoted") must fail closed client-side before hitting upstream.
	badDraftRes, err := mcpClient.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "save_postmortem_draft",
		Arguments: map[string]any{
			"incidentId": stgIncA.ID,
			"summary":    "Injected status",
			"status":     "promoted",
		},
	})
	if err != nil {
		t.Fatalf("MCP CallTool bad field transport error: %v", err)
	}
	if !badDraftRes.IsError {
		t.Fatalf("expected save_postmortem_draft with unknown status field to return IsError=true")
	}
	// Valid save_postmortem_draft writes staging draft and get_postmortem_draft reads it back cleanly.
	savedMCPText := personalMCPCall(t, mcpClient, "save_postmortem_draft", map[string]any{
		"incidentId":  stgIncA.ID,
		"summary":     "MCP authored staging RCA",
		"rootCause":   "Staging queue backlog",
		"actionItems": "Increase consumer concurrency",
	}, "")
	if !strings.Contains(savedMCPText, "MCP authored staging RCA") {
		t.Fatalf("MCP save_postmortem_draft response = %s", savedMCPText)
	}
	readMCPDraft := personalMCPCall(t, mcpClient, "get_postmortem_draft", map[string]any{
		"incidentId": stgIncA.ID,
	}, "")
	if !strings.Contains(readMCPDraft, "MCP authored staging RCA") {
		t.Fatalf("MCP get_postmortem_draft response = %s", readMCPDraft)
	}

	// [W1-P0-2] Defense-in-depth: demoting owner to viewer immediately blocks personal token at auth!
	mustExec(t, db, `UPDATE users SET role_id = (SELECT id FROM roles WHERE name = 'viewer') WHERE id = ?`, editorAID)
	demotedRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncA.ID), personalCred.Secret)
	assertAPIErrorCode(t, demotedRec, http.StatusForbidden, "machine_scope_denied")
}

func TestV140Wave1ReplaySafeProbeBucketsAndServiceSLOs(t *testing.T) {
	db, router, _, adminToken := setupV140Wave1TestServer(t, "v140_slo_probes")

	var prodEnvID, stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	ownerBRes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Search Team V140', 'search-v140@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := ownerBRes.LastInsertId()
	ownerB := uint64(ownerB64)

	resRepo := mysql.NewResourceRepository(db)
	mustCreateRes := func(resType model.ResourceType, subtype, name string, envID, ownerID uint64) *model.Resource {
		t.Helper()
		r, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
			ResourceType: resType, ResourceSubtype: subtype, Name: name, DisplayName: name,
			EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatalf("create resource %s: %v", name, err)
		}
		return r
	}

	probeSvc := mustCreateRes(model.ResourceTypeService, "api", "v140-probe-svc", stgEnvID, ownerA)
	emptySvc := mustCreateRes(model.ResourceTypeService, "api", "v140-empty-svc", stgEnvID, ownerA)
	sloSvc := mustCreateRes(model.ResourceTypeService, "api", "v140-live-slo-svc", stgEnvID, ownerA)
	prodSvcA := mustCreateRes(model.ResourceTypeService, "api", "v140-prod-slo-svc", prodEnvID, ownerA)
	dbCI := mustCreateRes(model.ResourceTypeDatabaseInstance, "mysql", "v140-non-service-db", stgEnvID, ownerA)

	// 1. [W1-P0-7]: Replay-safe atomic UpsertHealthObservation rollup + PruneProbeBuckets.
	// Use the previous full UTC hour so t0..t3 are always safely in the past regardless of the current minute.
	baseHour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	t0 := baseHour.Add(5 * time.Minute)
	t1 := baseHour.Add(10 * time.Minute)
	t2 := baseHour.Add(15 * time.Minute)
	t3 := baseHour.Add(20 * time.Minute)
	obsSeq := []model.HealthObservation{
		{Observer: "prom-1", Status: model.HealthStatusHealthy, ObservedAt: t1},  // first -> +1 healthy
		{Observer: "prom-1", Status: model.HealthStatusCritical, ObservedAt: t1}, // exact replay -> NO bucket increment
		{Observer: "prom-1", Status: model.HealthStatusCritical, ObservedAt: t0}, // stale -> NO bucket increment
		{Observer: "prom-1", Status: model.HealthStatusCritical, ObservedAt: t2}, // strictly newer -> +1 critical
		{Observer: "prom-1", Status: model.HealthStatusUnknown, ObservedAt: t3},  // strictly newer -> +1 unknown
		{Observer: "prom-2", Status: model.HealthStatusHealthy, ObservedAt: t1},  // new observer -> +1 healthy
	}
	for i, obs := range obsSeq {
		if err := resRepo.UpsertHealthObservation(context.Background(), probeSvc.ID, obs); err != nil {
			t.Fatalf("UpsertHealthObservation[%d]: %v", i, err)
		}
	}
	var gotTotal, gotHealthy, gotWarning, gotCritical, gotUnknown uint32
	if err := db.QueryRow(`
		SELECT total_count, healthy_count, warning_count, critical_count, unknown_count
		FROM resource_health_probe_buckets
		WHERE resource_id = ? AND bucket_start = ?
	`, probeSvc.ID, baseHour).Scan(&gotTotal, &gotHealthy, &gotWarning, &gotCritical, &gotUnknown); err != nil {
		t.Fatalf("read probe bucket: %v", err)
	}
	if gotTotal != 4 || gotHealthy != 2 || gotWarning != 0 || gotCritical != 1 || gotUnknown != 1 {
		t.Fatalf("probe bucket = (total=%d healthy=%d warning=%d critical=%d unknown=%d), want (4,2,0,1,1)",
			gotTotal, gotHealthy, gotWarning, gotCritical, gotUnknown)
	}
	// Verify PruneProbeBuckets removes buckets older than cutoff while keeping recent ones.
	oldBucket := baseHour.Add(-130 * 24 * time.Hour)
	mustExec(t, db, `INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count) VALUES (?, ?, 10, 10)`, probeSvc.ID, oldBucket)
	if err := resRepo.PruneProbeBuckets(context.Background(), baseHour.Add(-120*24*time.Hour)); err != nil {
		t.Fatalf("PruneProbeBuckets: %v", err)
	}
	if got := catalogCount(t, db, fmt.Sprintf(`SELECT COUNT(*) FROM resource_health_probe_buckets WHERE resource_id = %d`, probeSvc.ID)); got != 1 {
		t.Fatalf("expected 1 remaining recent probe bucket after prune, got %d", got)
	}

	// 2. [W1-P0-8]: Zero-fake insufficient_data on fresh service across all 4 SLI kinds.
	for _, spec := range []struct {
		kind   string
		target float64
	}{
		{model.SLIKindProbeAvailability, 99.9},
		{model.SLIKindIncidentAvailability, 99.5},
		{model.SLIKindIncidentMTTR, 1800},
		{model.SLIKindChangeFailureRate, 15.0},
	} {
		rec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
			fmt.Sprintf(`{"resourceId":%d,"name":"Empty %s","sliKind":%q,"targetValue":%v,"windowDays":7}`, emptySvc.ID, spec.kind, spec.kind, spec.target))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create empty SLO %s = %d body=%s", spec.kind, rec.Code, rec.Body.String())
		}
		var out model.ServiceSLOWithEvaluation
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode empty SLO %s: %v", spec.kind, err)
		}
		ev := out.Evaluation
		if ev.DataStatus != model.SLODataStatusInsufficientData || ev.BudgetStatus != model.SLOBudgetStatusInsufficientData {
			t.Fatalf("empty SLO %s status = (%s, %s), want insufficient_data", spec.kind, ev.DataStatus, ev.BudgetStatus)
		}
		if ev.TargetMet != nil || ev.ActualPercent != nil || ev.ActualSeconds != nil || ev.P95Seconds != nil ||
			ev.AttainmentPercent != nil || ev.BudgetRemainingPercent != nil || ev.BurnRate1h != nil || ev.BurnRate6h != nil || ev.BurnRateOverall != nil {
			t.Fatalf("empty SLO %s must keep all nullable metrics strictly nil, got %+v", spec.kind, ev)
		}
	}

	// 3. [W1-P0-8]: Live evaluation math on sloSvc across all 4 SLI kinds.
	now := time.Now().UTC().Truncate(time.Second)
	// Age sloSvc to 48 hours ago so incident_availability observedWindow >= 1h.
	mustExec(t, db, `UPDATE resources SET created_at = ? WHERE id = ?`, now.Add(-48*time.Hour), sloSvc.ID)
	// Seed current-hour probe bucket: 98 healthy, 2 critical, 5 unknown (unknown excluded from good+bad=100!).
	mustExec(t, db, `
		INSERT INTO resource_health_probe_buckets (resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
		VALUES (?, ?, 105, 98, 0, 2, 5)
	`, sloSvc.ID, now.Truncate(time.Hour))
	// Seed 2 overlapping P1 incidents in last 4h: [-3h, -1h] and [-2h, -30m] -> merged downtime = 2.5h = 9000s (< naive 3.5h = 12600s)!
	// Plus 1 earlier resolved P1 incident [-20h, -19h50m] (600s) for MTTR sample set: {600s, 5400s, 7200s} -> median = 5400s!
	inc1Res, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, severity, status, resource_id, scope_environment_id, scope_owner_id, triggered_at, resolved_at, created_at, updated_at)
		VALUES ('INC-SLO-001', 'Overlap P1 A', 'p1', 'resolved', ?, ?, ?, ?, ?, ?, ?)
	`, sloSvc.ID, stgEnvID, ownerA, now.Add(-3*time.Hour), now.Add(-1*time.Hour), now.Add(-3*time.Hour), now)
	if err != nil {
		t.Fatalf("insert overlap inc1: %v", err)
	}
	inc1ID, _ := inc1Res.LastInsertId()
	mustExec(t, db, `
		INSERT INTO incidents (incident_key, title, severity, status, resource_id, scope_environment_id, scope_owner_id, triggered_at, resolved_at, created_at, updated_at)
		VALUES ('INC-SLO-002', 'Overlap P1 B', 'p1', 'resolved', ?, ?, ?, ?, ?, ?, ?)
	`, sloSvc.ID, stgEnvID, ownerA, now.Add(-2*time.Hour), now.Add(-30*time.Minute), now.Add(-2*time.Hour), now)
	mustExec(t, db, `
		INSERT INTO incidents (incident_key, title, severity, status, resource_id, scope_environment_id, scope_owner_id, triggered_at, resolved_at, created_at, updated_at)
		VALUES ('INC-SLO-003', 'Short P1 C', 'p1', 'resolved', ?, ?, ?, ?, ?, ?, ?)
	`, sloSvc.ID, stgEnvID, ownerA, now.Add(-20*time.Hour), now.Add(-19*time.Hour-50*time.Minute), now.Add(-20*time.Hour), now)

	// Seed 4 terminal changes for CFR deduplication check:
	//   1) clean completed (good)
	//   2) failed (bad)
	//   3) rolled_back AND linked to inc1ID (MUST count ONCE as bad, NOT twice!)
	//   4) completed AND linked to inc1ID (bad)
	// => total=4, bad=3, CFR=75.0%.
	var adminID uint64
	_ = db.QueryRow(`SELECT id FROM users WHERE email = 'v140-w1-admin@example.com'`).Scan(&adminID)
	mustExec(t, db, `
		INSERT INTO change_requests (change_key, title, description, change_type, risk_level, status, resource_id, scope_environment_id, scope_owner_id, spec_sha256, requester_user_id, completed_at, created_at, updated_at)
		VALUES
			('CHG-SLO-001', 'Clean Deploy', 'ok', 'deployment', 'low', 'completed', ?, ?, ?, UNHEX(REPEAT('1', 64)), ?, ?, ?, ?),
			('CHG-SLO-002', 'Failed Deploy', 'boom', 'deployment', 'medium', 'failed', ?, ?, ?, UNHEX(REPEAT('2', 64)), ?, ?, ?, ?)
	`, sloSvc.ID, stgEnvID, ownerA, adminID, now.Add(-2*time.Hour), now, now,
		sloSvc.ID, stgEnvID, ownerA, adminID, now.Add(-90*time.Minute), now, now)
	mustExec(t, db, `
		INSERT INTO change_requests (change_key, title, description, change_type, risk_level, status, resource_id, scope_environment_id, scope_owner_id, spec_sha256, linked_incident_id, requester_user_id, completed_at, created_at, updated_at)
		VALUES
			('CHG-SLO-003', 'Rolled Back + Linked', 'rb', 'deployment', 'high', 'rolled_back', ?, ?, ?, UNHEX(REPEAT('3', 64)), ?, ?, ?, ?, ?),
			('CHG-SLO-004', 'Completed + Linked', 'caused inc', 'deployment', 'medium', 'completed', ?, ?, ?, UNHEX(REPEAT('4', 64)), ?, ?, ?, ?, ?)
	`, sloSvc.ID, stgEnvID, ownerA, inc1ID, adminID, now.Add(-80*time.Minute), now, now,
		sloSvc.ID, stgEnvID, ownerA, inc1ID, adminID, now.Add(-70*time.Minute), now, now)

	createLiveSLO := func(body string) model.ServiceSLOWithEvaluation {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create live SLO = %d body=%s", rec.Code, rec.Body.String())
		}
		var out model.ServiceSLOWithEvaluation
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode live SLO: %v", err)
		}
		return out
	}

	probeSLO := createLiveSLO(fmt.Sprintf(`{"resourceId":%d,"name":"Live Probe Avail","sliKind":"probe_availability","targetValue":99.0,"windowDays":7}`, sloSvc.ID))
	if probeSLO.Evaluation.DataStatus != model.SLODataStatusOK || probeSLO.Evaluation.GoodCount != 98 || probeSLO.Evaluation.BadCount != 2 || probeSLO.Evaluation.TotalCount != 100 || probeSLO.Evaluation.UnknownCount != 5 {
		t.Fatalf("unexpected probe SLO counts: %+v", probeSLO.Evaluation)
	}
	if probeSLO.Evaluation.ActualPercent == nil || math.Abs(*probeSLO.Evaluation.ActualPercent-98.0) > 1e-6 {
		t.Fatalf("probe actualPercent = %v, want 98.0", probeSLO.Evaluation.ActualPercent)
	}
	if probeSLO.Evaluation.BurnRate1h == nil || math.Abs(*probeSLO.Evaluation.BurnRate1h-2.0) > 1e-6 {
		t.Fatalf("probe burnRate1h = %v, want 2.0", probeSLO.Evaluation.BurnRate1h)
	}
	if probeSLO.Evaluation.BudgetRemainingPercent == nil || *probeSLO.Evaluation.BudgetRemainingPercent >= 0 {
		t.Fatalf("probe budgetRemainingPercent = %v, want negative overspend", probeSLO.Evaluation.BudgetRemainingPercent)
	}

	incAvailSLO := createLiveSLO(fmt.Sprintf(`{"resourceId":%d,"name":"Live Inc Avail","sliKind":"incident_availability","targetValue":95.0,"windowDays":7,"severityFilter":"p1_only"}`, sloSvc.ID))
	// Merged downtime = 9000s (overlap) + 600s (short P1 C) = 9600s (< naive 13200s!).
	if incAvailSLO.Evaluation.DataStatus != model.SLODataStatusOK || incAvailSLO.Evaluation.DowntimeSeconds == nil {
		t.Fatalf("unexpected incident_availability evaluation: %+v", incAvailSLO.Evaluation)
	}
	if math.Abs(*incAvailSLO.Evaluation.DowntimeSeconds-9600.0) > 2.0 {
		t.Fatalf("merged downtimeSeconds = %v, want ~9600s (overlap merged!)", *incAvailSLO.Evaluation.DowntimeSeconds)
	}

	mttrSLO := createLiveSLO(fmt.Sprintf(`{"resourceId":%d,"name":"Live MTTR","sliKind":"incident_mttr","targetValue":6000,"windowDays":7,"severityFilter":"p1_only"}`, sloSvc.ID))
	if mttrSLO.Evaluation.DataStatus != model.SLODataStatusOK || mttrSLO.Evaluation.ActualSeconds == nil || math.Abs(*mttrSLO.Evaluation.ActualSeconds-5400.0) > 2.0 {
		t.Fatalf("unexpected MTTR evaluation: %+v", mttrSLO.Evaluation)
	}
	if mttrSLO.Evaluation.BurnRate1h != nil || mttrSLO.Evaluation.BurnRate6h != nil || mttrSLO.Evaluation.BurnRateOverall != nil {
		t.Fatalf("incident_mttr must keep burn rates nil: %+v", mttrSLO.Evaluation)
	}
	if mttrSLO.Evaluation.TargetMet == nil || !*mttrSLO.Evaluation.TargetMet {
		t.Fatalf("MTTR targetMet = %v, want true (median 5400s <= 6000s)", mttrSLO.Evaluation.TargetMet)
	}

	cfrSLO := createLiveSLO(fmt.Sprintf(`{"resourceId":%d,"name":"Live CFR","sliKind":"change_failure_rate","targetValue":20.0,"windowDays":7}`, sloSvc.ID))
	if cfrSLO.Evaluation.DataStatus != model.SLODataStatusOK || cfrSLO.Evaluation.TotalCount != 4 || cfrSLO.Evaluation.BadCount != 3 || cfrSLO.Evaluation.GoodCount != 1 {
		t.Fatalf("unexpected CFR counts (dedup check): %+v", cfrSLO.Evaluation)
	}
	if cfrSLO.Evaluation.ActualPercent == nil || math.Abs(*cfrSLO.Evaluation.ActualPercent-75.0) > 1e-6 {
		t.Fatalf("CFR actualPercent = %v, want 75.0", cfrSLO.Evaluation.ActualPercent)
	}

	// 4. [W1-P0-9]: Validation, duplicate conflict, scope isolation, RBAC, prod-MFA, PATCH/DELETE & audit trail.
	// Non-service CI rejected with 400.
	nonSvcRec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Bad DB SLO","sliKind":"probe_availability","targetValue":99.9,"windowDays":7}`, dbCI.ID))
	assertAPIErrorCode(t, nonSvcRec, http.StatusBadRequest, "validation_failed")
	// targetValue = 100 rejected with 400.
	badTargetRec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Bad 100","sliKind":"probe_availability","targetValue":100,"windowDays":30}`, sloSvc.ID))
	assertAPIErrorCode(t, badTargetRec, http.StatusBadRequest, "validation_failed")
	// Duplicate (resourceId, sliKind, windowDays) -> 409 slo_conflict.
	dupRec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", adminToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Dup Probe","sliKind":"probe_availability","targetValue":99.5,"windowDays":7}`, sloSvc.ID))
	assertAPIErrorCode(t, dupRec, http.StatusConflict, "slo_conflict")

	// Provision viewer, scoped Team A editor (unenrolled), and scoped Team B editor.
	viewerID := insertAuthzTestUser(t, db, "v140-slo-viewer@example.com", "viewer")
	_ = viewerID
	viewerToken := mustLogin(t, router, "v140-slo-viewer@example.com", "secret123")
	if rec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", viewerToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Viewer SLO","sliKind":"probe_availability","targetValue":99.5,"windowDays":30}`, sloSvc.ID)); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /ops/slos = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}

	teamARec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"v140-slo-ta","name":"SLO Team A","ownerId":%d}`, ownerA))
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamARec.Body.Bytes(), &teamA)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d},{"environmentId":%d,"ownerId":%d}]}`, prodEnvID, ownerA, stgEnvID, ownerA))
	teamBRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"v140-slo-tb","name":"SLO Team B","ownerId":%d}`, ownerB))
	var teamB model.AdminTeam
	_ = json.Unmarshal(teamBRec.Body.Bytes(), &teamB)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, prodEnvID, ownerB))

	edAID := insertAuthzTestUser(t, db, "v140-slo-eda@example.com", "editor")
	edBID := insertAuthzTestUser(t, db, "v140-slo-edb@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, edAID, edBID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, edAID), adminToken, `{"role":"member"}`)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, edBID), adminToken, `{"role":"member"}`)
	edAToken := mustLogin(t, router, "v140-slo-eda@example.com", "secret123")
	edBToken := mustLogin(t, router, "v140-slo-edb@example.com", "secret123")

	// Team B out-of-scope GET / PATCH / DELETE on Team A SLO -> 404 slo_not_found, and GET /ops/slos hides Team A SLOs!
	assertAPIErrorCode(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/slos/%d", probeSLO.ID), edBToken), http.StatusNotFound, "slo_not_found")
	assertAPIErrorCode(t, doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/ops/slos/%d", probeSLO.ID), edBToken, `{"targetValue":99.5}`), http.StatusNotFound, "slo_not_found")
	assertAPIErrorCode(t, doBearer(t, router, http.MethodDelete, fmt.Sprintf("/ops/slos/%d", probeSLO.ID), edBToken), http.StatusNotFound, "slo_not_found")
	listBRec := doBearer(t, router, http.MethodGet, "/ops/slos", edBToken)
	if listBRec.Code != http.StatusOK {
		t.Fatalf("Team B GET /ops/slos = %d body=%s", listBRec.Code, listBRec.Body.String())
	}
	var listB model.ServiceSLOListResponse
	_ = json.Unmarshal(listBRec.Body.Bytes(), &listB)
	if len(listB.Items) != 0 {
		t.Fatalf("Team B saw %d out-of-scope SLOs, want 0", len(listB.Items))
	}

	// Production MFA enforcement on human SLO writes: unenrolled edA blocked on prodSvcA, allowed on staging probeSvc!
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)
	prodWriteRec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", edAToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Prod SLO Blocked","sliKind":"probe_availability","targetValue":99.9,"windowDays":30}`, prodSvcA.ID))
	assertAPIErrorCode(t, prodWriteRec, http.StatusForbidden, "mfa_enrollment_required")

	stgCreateRec := doBearerWithBody(t, router, http.MethodPost, "/ops/slos", edAToken,
		fmt.Sprintf(`{"resourceId":%d,"name":"Stg SLO Allowed","sliKind":"probe_availability","targetValue":99.0,"windowDays":30}`, probeSvc.ID))
	if stgCreateRec.Code != http.StatusCreated {
		t.Fatalf("edA staging POST /ops/slos = %d body=%s", stgCreateRec.Code, stgCreateRec.Body.String())
	}
	var stgCreated model.ServiceSLOWithEvaluation
	_ = json.Unmarshal(stgCreateRec.Body.Bytes(), &stgCreated)

	patchRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/ops/slos/%d", stgCreated.ID), edAToken, `{"targetValue":99.5,"isActive":false}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("edA staging PATCH /ops/slos/%d = %d body=%s", stgCreated.ID, patchRec.Code, patchRec.Body.String())
	}
	var stgPatched model.ServiceSLOWithEvaluation
	_ = json.Unmarshal(patchRec.Body.Bytes(), &stgPatched)
	if stgPatched.Version != 2 || stgPatched.IsActive || math.Abs(stgPatched.TargetValue-99.5) > 1e-6 {
		t.Fatalf("unexpected patched SLO: %+v", stgPatched.ServiceSLO)
	}

	delRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/ops/slos/%d", stgCreated.ID), edAToken)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("edA staging DELETE /ops/slos/%d = %d body=%s", stgCreated.ID, delRec.Code, delRec.Body.String())
	}

	// Verify atomic audit trail for slo.created, slo.updated, slo.deleted.
	for _, evType := range []string{"slo.created", "slo.updated", "slo.deleted"} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = ? AND actor_user_id = ?`, evType, edAID).Scan(&cnt); err != nil || cnt < 1 {
			t.Fatalf("expected audit_events %q for edA, got count=%d err=%v", evType, cnt, err)
		}
	}
}
