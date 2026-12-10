//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
)

func TestV110_ScopedRBAC_AllSurfaces_TopologyRedaction_Engines_AndOIDCTeamSync(t *testing.T) {
	db := setupFuzzDB(t)
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		PersonalQueryTokens:     true,
		PGHTTPEntries:           true,
		DeploymentInvestigation: true,
	})
	defer parts.Close()

	clk := &mfaTestClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth = api.QueryExecutionAuthConfig{Clock: clk.Now}
	router := api.NewRouter(deps)

	// Look up seeded staging and production environments by canonical tier.
	var stagingEnvID, prodEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup production env: %v", err)
	}
	ownerARes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Scope Team Alpha', 'alpha@example.com')`)
	if err != nil {
		t.Fatalf("insert ownerA: %v", err)
	}
	ownerAID64, _ := ownerARes.LastInsertId()
	ownerAID := uint64(ownerAID64)
	ownerBRes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Scope Team Beta', 'beta@example.com')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerBID64, _ := ownerBRes.LastInsertId()
	ownerBID := uint64(ownerBID64)

	adminID := insertAuthzTestUser(t, db, "v110-scope-admin@example.com", "admin")
	adminToken := mustLogin(t, router, "v110-scope-admin@example.com", "secret123")

	// Create scoped editor via POST /admin/users with accessMode="scoped".
	createUserRec := doBearerBody(t, router, http.MethodPost, "/admin/users", `{
		"email":"v110-scoped-editor@example.com",
		"displayName":"Scoped Editor",
		"role":"editor",
		"accessMode":"scoped",
		"password":"ScopedPassword123!"
	}`, adminToken)
	if createUserRec.Code != http.StatusCreated {
		t.Fatalf("create scoped editor = %d %s", createUserRec.Code, createUserRec.Body.String())
	}
	var scopedUser model.ManagedUser
	if err := json.Unmarshal(createUserRec.Body.Bytes(), &scopedUser); err != nil || scopedUser.AccessMode != model.AccessModeScoped {
		t.Fatalf("unexpected scoped user: %+v err=%v", scopedUser, err)
	}
	scopedToken := mustLogin(t, router, "v110-scoped-editor@example.com", "ScopedPassword123!")

	// Admin role with accessMode="scoped" must be rejected with 400 validation_failed.
	badAdminRec := doBearerBody(t, router, http.MethodPost, "/admin/users", `{
		"email":"v110-bad-admin@example.com",
		"displayName":"Bad Admin",
		"role":"admin",
		"accessMode":"scoped",
		"password":"ScopedPassword123!"
	}`, adminToken)
	if badAdminRec.Code != http.StatusBadRequest {
		t.Fatalf("admin with accessMode=scoped = %d %s, want 400", badAdminRec.Code, badAdminRec.Body.String())
	}

	// Create resources in-scope (staging, ownerA) and out-of-scope (ownerB / prod).
	createRes := func(payload string) uint64 {
		t.Helper()
		rec := doBearerBody(t, router, http.MethodPost, "/resources", payload, adminToken)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create resource = %d %s (payload=%s)", rec.Code, rec.Body.String(), payload)
		}
		var out struct {
			ID uint64 `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == 0 {
			t.Fatalf("decode resource id: %v %s", err, rec.Body.String())
		}
		return out.ID
	}
	createSvc := func(name string, envID, ownerID uint64) uint64 {
		return createRes(fmt.Sprintf(
			`{"name":%q,"displayName":%q,"resourceType":"service","resourceSubtype":"api","environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":{"systemName":"v110-system"}}`,
			name, name, envID, ownerID))
	}
	createHost := func(name, ip string, envID, ownerID uint64) uint64 {
		return createRes(fmt.Sprintf(
			`{"name":%q,"displayName":%q,"resourceType":"host","resourceSubtype":"vm","environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":{"hostname":%q,"ipAddress":%q}}`,
			name, name, envID, ownerID, name+".internal", ip))
	}
	createDB := func(name, engine string, port int, envID, ownerID uint64) uint64 {
		return createRes(fmt.Sprintf(
			`{"name":%q,"displayName":%q,"resourceType":"database_instance","resourceSubtype":%q,"environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":{"engine":%q,"version":"1.0","host":"127.0.0.1","port":%d,"role":"primary"}}`,
			name, name, engine, envID, ownerID, engine, port))
	}

	inScopeSvcID := createSvc("svc-alpha-staging", stagingEnvID, ownerAID)
	inScopeMySQLID := createDB("db-alpha-mysql", "mysql", 3306, stagingEnvID, ownerAID)

	outScopeSvcID := createSvc("svc-beta-staging", stagingEnvID, ownerBID)
	outScopeMySQLID := createDB("db-beta-mysql", "mysql", 3307, stagingEnvID, ownerBID)
	outScopeDeepHostID := createHost("host-beta-deep", "10.99.0.10", stagingEnvID, ownerBID)
	outScopePGID := createDB("db-beta-pg", "postgresql", 5432, prodEnvID, ownerBID)
	outScopeCHID := createDB("db-beta-ch", "clickhouse", 9000, stagingEnvID, ownerBID)
	outScopeRedisID := createDB("db-beta-redis", "redis", 6379, stagingEnvID, ownerBID)
	outScopeMongoID := createDB("db-beta-mongo", "mongodb", 27017, stagingEnvID, ownerBID)

	// Connect topology: inScopeSvc -> outScopeMySQL -> outScopeDeepHost.
	rel1 := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/relations", inScopeSvcID),
		fmt.Sprintf(`{"toResourceId":%d,"relationType":"depends_on"}`, outScopeMySQLID), adminToken)
	if rel1.Code != http.StatusCreated {
		t.Fatalf("create rel1 = %d %s", rel1.Code, rel1.Body.String())
	}
	rel2 := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/relations", outScopeMySQLID),
		fmt.Sprintf(`{"toResourceId":%d,"relationType":"runs_on"}`, outScopeDeepHostID), adminToken)
	if rel2.Code != http.StatusCreated {
		t.Fatalf("create rel2 = %d %s", rel2.Code, rel2.Body.String())
	}

	// Save a shared investigation on outScopeSvcID (admin) to verify B8 viewer scope check.
	adminCtx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())
	eventID := "v110-scope-beta-deploy"
	if _, err := deps.DeploymentService.Record(adminCtx, service.DeploymentActor{UserID: adminID}, model.DeploymentReceipt{
		EventID:       eventID,
		ServiceID:     outScopeSvcID,
		EnvironmentID: stagingEnvID,
		DeployedAt:    clk.Now().Add(-2 * time.Minute),
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("b", 40),
	}); err != nil {
		t.Fatalf("record out-of-scope deployment: %v", err)
	}
	reviewed, err := deps.DeploymentService.InvestigateService(adminCtx, outScopeSvcID, eventID)
	if err != nil {
		t.Fatalf("investigate out-of-scope service: %v", err)
	}
	sharedRun, err := deps.DeploymentService.SaveInvestigation(adminCtx, adminID, outScopeSvcID, model.SaveInvestigationRequest{
		Deployment:   eventID,
		Conclusion:   "Beta Shared Incident",
		Visibility:   model.InvestigationVisibilityShared,
		Evidence:     &reviewed,
		CaptureToken: reviewed.CaptureToken,
	})
	if err != nil {
		t.Fatalf("seed shared investigation: %v", err)
	}

	// P0 Fail-Closed Check 0: scoped editor with ZERO teams sees 0 resources (NEVER widens to global!).
	zeroListRec := doBearer(t, router, http.MethodGet, "/resources", scopedToken)
	if zeroListRec.Code != http.StatusOK {
		t.Fatalf("zero-scope GET /resources = %d %s", zeroListRec.Code, zeroListRec.Body.String())
	}
	var zeroList struct {
		Items    []model.Resource `json:"items"`
		PageInfo struct {
			TotalItems int `json:"totalItems"`
		} `json:"pageInfo"`
	}
	if err := json.Unmarshal(zeroListRec.Body.Bytes(), &zeroList); err != nil || zeroList.PageInfo.TotalItems != 0 || len(zeroList.Items) != 0 {
		t.Fatalf("scoped user with zero teams must see 0 resources, got total=%d len=%d", zeroList.PageInfo.TotalItems, len(zeroList.Items))
	}

	// Create team bound to ownerA, assign scope (stagingEnvID AND ownerAID), add scoped editor.
	teamRec := doBearerBody(t, router, http.MethodPost, "/admin/teams", fmt.Sprintf(`{
		"slug":"alpha-platform",
		"name":"Alpha Platform",
		"description":"Owns Alpha staging services",
		"ownerId":%d
	}`, ownerAID), adminToken)
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/teams = %d %s", teamRec.Code, teamRec.Body.String())
	}
	var alphaTeam model.AdminTeam
	if err := json.Unmarshal(teamRec.Body.Bytes(), &alphaTeam); err != nil || alphaTeam.ID == 0 {
		t.Fatalf("decode alphaTeam: %v %s", err, teamRec.Body.String())
	}
	scopeRec := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", alphaTeam.ID),
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stagingEnvID, ownerAID), adminToken)
	if scopeRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/teams/{id}/scopes = %d %s", scopeRec.Code, scopeRec.Body.String())
	}
	memRec := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", alphaTeam.ID, scopedUser.ID),
		`{"role":"lead"}`, adminToken)
	if memRec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/teams/{id}/members/{userId} = %d %s", memRec.Code, memRec.Body.String())
	}

	// GET /teams returns non-sensitive team list WITHOUT member emails.
	pubTeamsRec := doBearer(t, router, http.MethodGet, "/teams", scopedToken)
	if pubTeamsRec.Code != http.StatusOK || strings.Contains(pubTeamsRec.Body.String(), "v110-scoped-editor@example.com") {
		t.Fatalf("GET /teams = %d body=%s (must succeed without member emails)", pubTeamsRec.Code, pubTeamsRec.Body.String())
	}

	// GET /resources PageInfo.total and items strictly match ONLY the 2 in-scope resources.
	listRec := doBearer(t, router, http.MethodGet, "/resources", scopedToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /resources scoped = %d %s", listRec.Code, listRec.Body.String())
	}
	var scopedList struct {
		Items    []model.Resource `json:"items"`
		PageInfo struct {
			TotalItems int `json:"totalItems"`
		} `json:"pageInfo"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &scopedList); err != nil || scopedList.PageInfo.TotalItems != 2 || len(scopedList.Items) != 2 {
		t.Fatalf("scoped GET /resources = total:%d len:%d, want exactly 2 (body=%s)", scopedList.PageInfo.TotalItems, len(scopedList.Items), listRec.Body.String())
	}

	// GET /overview/summary counts exclude out-of-scope resources (totalResources == 2).
	ovRec := doBearer(t, router, http.MethodGet, "/overview/summary", scopedToken)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("GET /overview/summary scoped = %d %s", ovRec.Code, ovRec.Body.String())
	}
	var ov struct {
		Metrics struct {
			Total int `json:"total"`
		} `json:"metrics"`
	}
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil || ov.Metrics.Total != 2 {
		t.Fatalf("scoped GET /overview/summary total = %d, want 2 (body=%s)", ov.Metrics.Total, ovRec.Body.String())
	}

	// Positive direct read on in-scope resource succeeds with 200 OK.
	inScopeGet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d", inScopeMySQLID), scopedToken)
	if inScopeGet.Code != http.StatusOK {
		t.Fatalf("scoped GET /resources/%d (in-scope) = %d %s, want 200", inScopeMySQLID, inScopeGet.Code, inScopeGet.Body.String())
	}

	// Direct ID reads on out-of-scope resources MUST return 404 (no existence disclosure).
	for _, path := range []string{
		fmt.Sprintf("/resources/%d", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/profile", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/effective-values", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/relations", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/members", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/relation-rules", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/topology", outScopeMySQLID),
		fmt.Sprintf("/resources/%d/deployment-investigation", outScopeSvcID),
		fmt.Sprintf("/resources/%d/service-investigation", outScopeSvcID),
		fmt.Sprintf("/investigations/%d", sharedRun.ID),
	} {
		rec := doBearer(t, router, http.MethodGet, path, scopedToken)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("scoped GET %s = %d %s, want 404", path, rec.Code, rec.Body.String())
		}
	}
	// GET /investigations list must exclude the out-of-scope shared investigation.
	invListRec := doBearer(t, router, http.MethodGet, "/investigations", scopedToken)
	if invListRec.Code != http.StatusOK || strings.Contains(invListRec.Body.String(), "Beta Shared Incident") {
		t.Fatalf("scoped GET /investigations leaked out-of-scope shared run: %d %s", invListRec.Code, invListRec.Body.String())
	}

	// Topology from in-scope root shows out-of-scope neighbor ONLY as redacted stub and stops BFS!
	topoRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/topology?depth=3", inScopeSvcID), scopedToken)
	if topoRec.Code != http.StatusOK {
		t.Fatalf("scoped GET topology = %d %s", topoRec.Code, topoRec.Body.String())
	}
	var topo model.TopologyResponse
	if err := json.Unmarshal(topoRec.Body.Bytes(), &topo); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	var sawRestrictedNeighbor, sawDeepOutOfScope bool
	for _, n := range topo.Nodes {
		if n.ID == outScopeMySQLID {
			sawRestrictedNeighbor = true
			if !n.Restricted || n.Name != "" || n.DisplayName != "" || n.EnvironmentID != 0 || n.OwnerID != 0 {
				t.Fatalf("out-of-scope topology neighbor was not properly redacted: %+v", n)
			}
		}
		if n.ID == outScopeDeepHostID {
			sawDeepOutOfScope = true
		}
	}
	if !sawRestrictedNeighbor {
		t.Fatalf("expected restricted stub for direct neighbor %d in topology nodes: %+v", outScopeMySQLID, topo.Nodes)
	}
	if sawDeepOutOfScope {
		t.Fatalf("topology BFS expanded past restricted stub %d into %d!", outScopeMySQLID, outScopeDeepHostID)
	}

	// Issue a personal machine token for the scoped editor to verify B6/B7 personal-token scope inheritance.
	pmRec := doBearerBody(t, router, http.MethodPost, "/me/machine-principals", `{
		"name":"scoped-editor-personal-cli",
		"scopes":["governed-select","investigations:read"]
	}`, scopedToken)
	if pmRec.Code != http.StatusCreated {
		t.Fatalf("POST /me/machine-principals = %d %s", pmRec.Code, pmRec.Body.String())
	}
	var pmResp model.MachineCredentialIssue
	if err := json.Unmarshal(pmRec.Body.Bytes(), &pmResp); err != nil || pmResp.Secret == "" {
		t.Fatalf("decode personal token: %v %s", err, pmRec.Body.String())
	}
	personalToken := pmResp.Secret

	// Configure identical read-only credentials on both in-scope and out-of-scope staging MySQL targets
	// so personal-token discovery (ListPersonal) returns ONLY the in-scope target and excludes the out-of-scope one.
	if rec := doBearerBody(t, router, http.MethodPut, "/admin/query-credential-secrets/SCOPE_MYSQL_RO",
		`{"dsn":"ro:scope-secret@tcp(127.0.0.1:3306)/orders"}`, adminToken); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("put managed secret SCOPE_MYSQL_RO = %d %s", rec.Code, rec.Body.String())
	}
	for _, tid := range []uint64{inScopeMySQLID, outScopeMySQLID} {
		if rec := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", tid),
			`{"credentialRef":"SCOPE_MYSQL_RO","enabled":true,"environmentPolicy":"non_prod_only"}`, adminToken); rec.Code != http.StatusOK {
			t.Fatalf("put target %d credential = %d %s", tid, rec.Code, rec.Body.String())
		}
	}

	// GET /query-targets returns ONLY the 1 in-scope query target for both operator and personal token.
	for label, tok := range map[string]string{"operator": scopedToken, "personalToken": personalToken} {
		qtRec := doBearer(t, router, http.MethodGet, "/query-targets", tok)
		if qtRec.Code != http.StatusOK {
			t.Fatalf("%s GET /query-targets = %d %s", label, qtRec.Code, qtRec.Body.String())
		}
		if strings.Contains(qtRec.Body.String(), "db-beta-") || !strings.Contains(qtRec.Body.String(), "db-alpha-mysql") {
			t.Fatalf("%s GET /query-targets leaked out-of-scope targets or missed in-scope target: %s", label, qtRec.Body.String())
		}
	}

	// All 5 engine paths + explain + schema + saved statements: BOTH scoped editor AND personal token denied on out-of-scope targets!
	for label, tok := range map[string]string{"operator": scopedToken, "personalToken": personalToken} {
		for _, targetID := range []uint64{outScopeMySQLID, outScopePGID, outScopeCHID, outScopeRedisID, outScopeMongoID} {
			execRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID), `{"statement":"SELECT 1"}`, tok)
			if execRec.Code != http.StatusNotFound && execRec.Code != http.StatusForbidden {
				t.Fatalf("%s execute on out-of-scope target %d = %d %s, want 404/403", label, targetID, execRec.Code, execRec.Body.String())
			}
		}
		expRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/explain", outScopeMySQLID), `{"statement":"SELECT 1"}`, tok)
		if expRec.Code != http.StatusNotFound && expRec.Code != http.StatusForbidden {
			t.Fatalf("%s explain on out-of-scope target = %d %s, want 404/403", label, expRec.Code, expRec.Body.String())
		}
	}
	// Operator-only schema & saved-statements on out-of-scope target must also deny.
	for _, path := range []string{
		fmt.Sprintf("/query-targets/%d/schema/databases", outScopeMySQLID),
		fmt.Sprintf("/query-targets/%d/saved-statements", outScopeMySQLID),
	} {
		rec := doBearer(t, router, http.MethodGet, path, scopedToken)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Fatalf("scoped GET %s = %d %s, want 404/403", path, rec.Code, rec.Body.String())
		}
	}

	// OIDC team sync ONLY mutates/removes source='oidc' rows and NEVER removes source='manual' rows!
	oidcTeamRec := doBearerBody(t, router, http.MethodPost, "/admin/teams", `{"slug":"oidc-synced-team","name":"OIDC Synced Team"}`, adminToken)
	if oidcTeamRec.Code != http.StatusCreated {
		t.Fatalf("create oidc team = %d %s", oidcTeamRec.Code, oidcTeamRec.Body.String())
	}
	teamSvc := deps.TeamService.(*service.TeamService)
	if err := teamSvc.SyncOIDCTeamsByEmailContext(context.Background(), "v110-scoped-editor@example.com", []string{"oidc-synced-team"}); err != nil {
		t.Fatalf("SyncOIDCTeams add: %v", err)
	}
	// Syncing empty IdP group list removes oidc-synced-team (source='oidc') while preserving alpha-platform (source='manual')!
	if err := teamSvc.SyncOIDCTeamsByEmailContext(context.Background(), "v110-scoped-editor@example.com", nil); err != nil {
		t.Fatalf("SyncOIDCTeams remove: %v", err)
	}
	var manualStillPresent, oidcCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE user_id = ? AND team_id = ? AND source = 'manual'`, scopedUser.ID, alphaTeam.ID).Scan(&manualStillPresent)
	_ = db.QueryRow(`SELECT COUNT(*) FROM team_members WHERE user_id = ? AND source = 'oidc'`, scopedUser.ID).Scan(&oidcCount)
	if manualStillPresent != 1 || oidcCount != 0 {
		t.Fatalf("OIDC sync provenance violated: manual=%d oidc=%d, want manual=1 oidc=0", manualStillPresent, oidcCount)
	}

	// Removing last team membership from scoped user immediately drops visible resources back to 0 (0ms revocation lag, never widens!).
	rmRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/teams/%d/members/%d", alphaTeam.ID, scopedUser.ID), adminToken)
	if rmRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE team member = %d %s", rmRec.Code, rmRec.Body.String())
	}
	afterRmRec := doBearer(t, router, http.MethodGet, "/resources", scopedToken)
	if afterRmRec.Code != http.StatusOK {
		t.Fatalf("after remove GET /resources = %d %s", afterRmRec.Code, afterRmRec.Body.String())
	}
	var afterRm struct {
		PageInfo struct {
			TotalItems int `json:"totalItems"`
		} `json:"pageInfo"`
	}
	if err := json.Unmarshal(afterRmRec.Body.Bytes(), &afterRm); err != nil || afterRm.PageInfo.TotalItems != 0 {
		t.Fatalf("after removing last team, scoped user must see 0 resources, got %d", afterRm.PageInfo.TotalItems)
	}
}

func TestV110_AdminEnforcedMFAPolicy_ProdAccess_PersonalTokens_ResetCLI_AndDoctor(t *testing.T) {
	db := setupFuzzDB(t)
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
	})
	defer parts.Close()

	clk := &mfaTestClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth = api.QueryExecutionAuthConfig{Clock: clk.Now}
	router := api.NewRouter(deps)

	adminID := insertAuthzTestUser(t, db, "v110-mfa-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v110-mfa-editor@example.com", "editor")
	_ = editorID
	adminToken := mustLogin(t, router, "v110-mfa-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v110-mfa-editor@example.com", "secret123")

	// Issue a personal token for the unenrolled editor BEFORE policy is tightened.
	pmRec := doBearerBody(t, router, http.MethodPost, "/me/machine-principals", `{"name":"editor-mfa-token","scopes":["governed-select"]}`, editorToken)
	if pmRec.Code != http.StatusCreated {
		t.Fatalf("create personal token = %d %s", pmRec.Code, pmRec.Body.String())
	}
	var pmResp model.MachineCredentialIssue
	if err := json.Unmarshal(pmRec.Body.Bytes(), &pmResp); err != nil || pmResp.Secret == "" {
		t.Fatalf("decode editor personal token: %v %s", err, pmRec.Body.String())
	}
	editorPersonalToken := pmResp.Secret

	// M1 Anti-Lockout: unenrolled admin gets 409 actor_mfa_enrollment_required.
	lockRec := doBearerBody(t, router, http.MethodPut, "/admin/security-policy", `{
		"requireMfaForAdmins":true,
		"requireMfaForProductionAccess":false,
		"requireMfaForAllUsers":false
	}`, adminToken)
	if lockRec.Code != http.StatusConflict || !strings.Contains(lockRec.Body.String(), `"actor_mfa_enrollment_required"`) {
		t.Fatalf("unenrolled admin enabling requireMfaForAdmins = %d %s, want 409 actor_mfa_enrollment_required", lockRec.Code, lockRec.Body.String())
	}

	// Enroll and verify TOTP for admin.
	enrRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", "", adminToken)
	if enrRec.Code != http.StatusOK {
		t.Fatalf("enroll admin TOTP = %d %s", enrRec.Code, enrRec.Body.String())
	}
	var enr model.UserMFATOTPEnrollResponse
	_ = json.Unmarshal(enrRec.Body.Bytes(), &enr)
	code, err := totp.GenerateCode(enr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("generate TOTP code: %v", err)
	}
	verRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, code), adminToken)
	if verRec.Code != http.StatusOK {
		t.Fatalf("verify admin TOTP = %d %s", verRec.Code, verRec.Body.String())
	}

	// Enrolled admin enables requireMfaForAllUsers -> 200 OK.
	enableAllRec := doBearerBody(t, router, http.MethodPut, "/admin/security-policy", `{
		"requireMfaForAdmins":true,
		"requireMfaForProductionAccess":true,
		"requireMfaForAllUsers":true
	}`, adminToken)
	if enableAllRec.Code != http.StatusOK || !strings.Contains(enableAllRec.Body.String(), `"appliesToLocalPasswordLogins":true`) {
		t.Fatalf("enable requireMfaForAllUsers = %d %s", enableAllRec.Code, enableAllRec.Body.String())
	}

	// Unenrolled editor can STILL /auth/login!
	reloginToken := mustLogin(t, router, "v110-mfa-editor@example.com", "secret123")
	if reloginToken == "" {
		t.Fatal("relogin must remain allowed when MFA enrollment is pending")
	}

	// General routes return 403 mfa_enrollment_required for unenrolled editor.
	for _, path := range []string{"/resources", "/teams", "/query-targets"} {
		rec := doBearer(t, router, http.MethodGet, path, editorToken)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"mfa_enrollment_required"`) {
			t.Fatalf("unenrolled editor GET %s = %d %s, want 403 mfa_enrollment_required", path, rec.Code, rec.Body.String())
		}
	}
	// Personal token creation rejected with 403 mfa_enrollment_required (M4).
	pmBlocked := doBearerBody(t, router, http.MethodPost, "/me/machine-principals", `{"name":"blocked-tok","scopes":["governed-select"]}`, editorToken)
	if pmBlocked.Code != http.StatusForbidden || !strings.Contains(pmBlocked.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("unenrolled editor POST /me/machine-principals = %d %s, want 403 mfa_enrollment_required", pmBlocked.Code, pmBlocked.Body.String())
	}
	// Existing personal token of non-compliant owner rejected with 401 machine_credential_revoked (M4).
	pmUse := doBearer(t, router, http.MethodGet, "/query-targets", editorPersonalToken)
	if pmUse.Code != http.StatusUnauthorized || !strings.Contains(pmUse.Body.String(), `"machine_credential_revoked"`) {
		t.Fatalf("non-compliant personal token GET /query-targets = %d %s, want 401 machine_credential_revoked", pmUse.Code, pmUse.Body.String())
	}

	// Allowlisted routes succeed while MFA enrollment is pending!
	mePolicyRec := doBearer(t, router, http.MethodGet, "/security-policy/me", editorToken)
	if mePolicyRec.Code != http.StatusOK {
		t.Fatalf("GET /security-policy/me = %d %s, want 200", mePolicyRec.Code, mePolicyRec.Body.String())
	}
	var mePolicy model.SecurityPolicyMeResponse
	_ = json.Unmarshal(mePolicyRec.Body.Bytes(), &mePolicy)
	if !mePolicy.MFARequiredForActor || mePolicy.MFAEnrolled || !mePolicy.AppliesToLocalPasswordLogins {
		t.Fatalf("unexpected /security-policy/me: %+v", mePolicy)
	}
	for _, allowPath := range []string{"/me/mfa/totp"} {
		rec := doBearer(t, router, http.MethodGet, allowPath, editorToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("allowlisted GET %s = %d %s, want 200", allowPath, rec.Code, rec.Body.String())
		}
	}
	enrEditor := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/enroll", "", editorToken)
	if enrEditor.Code != http.StatusOK {
		t.Fatalf("allowlisted POST /me/mfa/totp/enroll = %d %s, want 200", enrEditor.Code, enrEditor.Body.String())
	}
	var editorEnroll model.UserMFATOTPEnrollResponse
	if err := json.Unmarshal(enrEditor.Body.Bytes(), &editorEnroll); err != nil || editorEnroll.Secret == "" {
		t.Fatalf("decode editor TOTP enroll response: %v %s", err, enrEditor.Body.String())
	}

	// M8: Enrolled admin cannot disable MFA while policy requires MFA -> 409 mfa_required_by_policy.
	clk.now = clk.now.Add(35 * time.Second)
	nextCode, _ := totp.GenerateCode(enr.Secret, clk.Now())
	disRec := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/disable",
		fmt.Sprintf(`{"currentPassword":"secret123","code":%q}`, nextCode), adminToken)
	if disRec.Code != http.StatusConflict || !strings.Contains(disRec.Body.String(), `"mfa_required_by_policy"`) {
		t.Fatalf("POST /me/mfa/totp/disable while enforced = %d %s, want 409 mfa_required_by_policy", disRec.Code, disRec.Body.String())
	}

	// M9: requireMfaForProductionAccess blocks production query execution with 403 mfa_enrollment_required while allowing non-prod past MFA gate.
	prodOnlyRec := doBearerBody(t, router, http.MethodPut, "/admin/security-policy", `{
		"requireMfaForAdmins":false,
		"requireMfaForProductionAccess":true,
		"requireMfaForAllUsers":false
	}`, adminToken)
	if prodOnlyRec.Code != http.StatusOK {
		t.Fatalf("set prod-only policy = %d %s", prodOnlyRec.Code, prodOnlyRec.Body.String())
	}
	var prodEnvID, stagingEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' LIMIT 1`).Scan(&stagingEnvID)
	_ = db.QueryRow(`SELECT id FROM owners LIMIT 1`).Scan(&ownerID)
	createTargetWithEngine := func(name, engine string, port int, envID uint64) uint64 {
		rec := doBearerBody(t, router, http.MethodPost, "/resources", fmt.Sprintf(
			`{"name":%q,"displayName":%q,"resourceType":"database_instance","resourceSubtype":%q,"environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":{"engine":%q,"version":"1.0","host":"127.0.0.1","port":%d,"role":"primary"}}`,
			name, name, engine, envID, ownerID, engine, port), adminToken)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create target %s = %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			ID uint64 `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	prodDBID := createTargetWithEngine("mfa-prod-db", "mysql", 3306, prodEnvID)
	stagingDBID := createTargetWithEngine("mfa-staging-db", "mysql", 3306, stagingEnvID)
	prodCHID := createTargetWithEngine("mfa-prod-ch", "clickhouse", 9000, prodEnvID)
	prodRedisID := createTargetWithEngine("mfa-prod-redis", "redis", 6379, prodEnvID)

	prodExec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", prodDBID), `{"statement":"SELECT 1"}`, editorToken)
	if prodExec.Code != http.StatusForbidden || !strings.Contains(prodExec.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("unenrolled editor prod execute = %d %s, want 403 mfa_enrollment_required", prodExec.Code, prodExec.Body.String())
	}
	stagingExec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", stagingDBID), `{"statement":"SELECT 1"}`, editorToken)
	if strings.Contains(stagingExec.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("staging target must NOT be blocked by requireMfaForProductionAccess, got %d %s", stagingExec.Code, stagingExec.Body.String())
	}

	// P0-1: ClickHouse catalog/preview and Redis key search MUST also enforce requireMfaForProductionAccess on production targets.
	prodCHCat := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse-preview", prodCHID), editorToken)
	if prodCHCat.Code != http.StatusForbidden || !strings.Contains(prodCHCat.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("unenrolled editor GET prod clickhouse-preview = %d %s, want 403 mfa_enrollment_required", prodCHCat.Code, prodCHCat.Body.String())
	}
	prodCHPrev := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/clickhouse-preview", prodCHID), `{"generation":"g1","table":"events","columns":["id"],"limit":10}`, editorToken)
	if prodCHPrev.Code != http.StatusForbidden || !strings.Contains(prodCHPrev.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("unenrolled editor POST prod clickhouse-preview = %d %s, want 403 mfa_enrollment_required", prodCHPrev.Code, prodCHPrev.Body.String())
	}
	prodRedisKeys := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/%d/redis/keys?pattern=order:*", prodRedisID), editorToken)
	if prodRedisKeys.Code != http.StatusForbidden || !strings.Contains(prodRedisKeys.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("unenrolled editor GET prod redis/keys = %d %s, want 403 mfa_enrollment_required", prodRedisKeys.Code, prodRedisKeys.Body.String())
	}

	// Once editor completes TOTP enrollment, all 3 ClickHouse/Redis production read paths clear the MFA gate.
	editorCode, err := totp.GenerateCode(editorEnroll.Secret, clk.Now())
	if err != nil {
		t.Fatalf("generate editor TOTP code: %v", err)
	}
	if verEd := doBearerBody(t, router, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, editorCode), editorToken); verEd.Code != http.StatusOK {
		t.Fatalf("verify editor TOTP = %d %s", verEd.Code, verEd.Body.String())
	}
	for _, check := range []struct {
		method, path, body string
	}{
		{http.MethodGet, fmt.Sprintf("/query-targets/%d/clickhouse-preview", prodCHID), ""},
		{http.MethodPost, fmt.Sprintf("/query-targets/%d/clickhouse-preview", prodCHID), `{"generation":"g1","table":"events","columns":["id"],"limit":10}`},
		{http.MethodGet, fmt.Sprintf("/query-targets/%d/redis/keys?pattern=order:*", prodRedisID), ""},
	} {
		rec := doBearerBody(t, router, check.method, check.path, check.body, editorToken)
		if strings.Contains(rec.Body.String(), `"mfa_enrollment_required"`) {
			t.Fatalf("enrolled editor %s %s still blocked by mfa_enrollment_required: %d %s", check.method, check.path, rec.Code, rec.Body.String())
		}
	}

	// Doctor warns if require_mfa_for_admins=1 with 0 enrolled active admins; CLI security-policy reset clears all flags with audit!
	_, _ = db.Exec(`UPDATE security_policies SET require_mfa_for_admins = 1, require_mfa_for_all_users = 1 WHERE id = 1`)
	_, _ = db.Exec(`DELETE FROM user_mfa_totp WHERE user_id = ?`, adminID)
	docReport := opscli.RunDoctor(context.Background(), func(k string) string {
		if k == "JWT_SECRET" {
			return authzIntegrationSecret
		}
		return ""
	}, opscli.DoctorOptions{DB: db})
	var secWarn bool
	for _, c := range docReport.Checks {
		if c.Name == "security_policy" && c.Status == opscli.DoctorWarn && strings.Contains(c.Message, "controlhub security-policy reset") {
			secWarn = true
		}
	}
	if !secWarn {
		t.Fatalf("expected doctor security_policy WARN with reset hint when 0 enrolled admins, got %+v", docReport.Checks)
	}

	resetRes, err := opscli.RunResetSecurityPolicy(context.Background(), db)
	if err != nil {
		t.Fatalf("RunResetSecurityPolicy: %v", err)
	}
	if !resetRes.PreviousRequireMFAForAdmins || !resetRes.PreviousRequireMFAForAllUsers {
		t.Fatalf("unexpected reset result: %+v", resetRes)
	}
	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE actor_user_id IS NULL AND event_type = 'security_policy.updated'`).Scan(&auditCount); err != nil || auditCount < 1 {
		t.Fatalf("expected CLI security_policy.updated audit event, got count=%d err=%v", auditCount, err)
	}
}

func TestV110_WeComHardenedWebhooks_AndWorkbookP1Cleanups(t *testing.T) {
	db := setupFuzzDB(t)
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		WebhookAllowPrivateURLs: true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	insertAuthzTestUser(t, db, "v110-wh-admin@example.com", "admin")
	adminToken := mustLogin(t, router, "v110-wh-admin@example.com", "secret123")

	// Local WeCom mock server returning HTTP 200 with nonzero business errcode.
	const rawSecretKey = "wecom-super-secret-integration-key-9876"
	var gotQuery string
	wecomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook key"}`))
	}))
	defer wecomSrv.Close()

	createWH := doBearerBody(t, router, http.MethodPost, "/admin/webhooks", fmt.Sprintf(`{
		"name":"WeCom Ops Bot",
		"url":"%s/cgi-bin/webhook/send?key=%s",
		"signingSecret":"whsec_integration_test_secret_0123456789",
		"eventTypes":["security_policy.updated","team.membership_changed","workbook_engine.updated"],
		"payloadFormat":"wecom"
	}`, wecomSrv.URL, rawSecretKey), adminToken)
	if createWH.Code != http.StatusCreated {
		t.Fatalf("POST /admin/webhooks (wecom) = %d %s", createWH.Code, createWH.Body.String())
	}
	var createdWH model.GovernanceWebhook
	_ = json.Unmarshal(createWH.Body.Bytes(), &createdWH)
	if strings.Contains(createWH.Body.String(), rawSecretKey) || !strings.Contains(createdWH.URL, "key=****9876") {
		t.Fatalf("create webhook response leaked raw secret key or missed redaction: %s", createWH.Body.String())
	}

	// Verify DB stored redacted URL + encrypted url_ciphertext, and audit events never contain rawSecretKey.
	var storedURL, storedCipher string
	if err := db.QueryRow(`SELECT url, url_ciphertext FROM governance_webhooks WHERE id = ?`, createdWH.ID).Scan(&storedURL, &storedCipher); err != nil {
		t.Fatalf("query governance_webhooks: %v", err)
	}
	if strings.Contains(storedURL, rawSecretKey) || storedCipher == "" || strings.Contains(storedCipher, rawSecretKey) {
		t.Fatalf("DB URL encryption/redaction failed: url=%q cipherLen=%d", storedURL, len(storedCipher))
	}
	var leakedAudits int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE CAST(changes AS CHAR) LIKE ?`, "%"+rawSecretKey+"%").Scan(&leakedAudits)
	if leakedAudits != 0 {
		t.Fatalf("raw webhook secret key leaked into %d audit_events rows", leakedAudits)
	}

	// Trigger test ping -> HTTP 200 {"errcode":93000} MUST be recorded as FAILED with errorCode=wecom_errcode_93000!
	testRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/test", createdWH.ID), "", adminToken)
	if testRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/webhooks/{id}/test = %d %s", testRec.Code, testRec.Body.String())
	}
	var testRes model.GovernanceWebhookTestResult
	_ = json.Unmarshal(testRec.Body.Bytes(), &testRes)
	if testRes.Delivered || testRes.ErrorCode != "wecom_errcode_93000" {
		t.Fatalf("expected WeCom 200 errcode=93000 to fail with wecom_errcode_93000, got %+v", testRes)
	}
	if gotQuery != "key="+rawSecretKey {
		t.Fatalf("outbound WeCom request query = %q, want decrypted key", gotQuery)
	}

	// Fetch delivery log -> status=failed, payloadFormat=wecom, no raw key.
	delivRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/admin/webhooks/%d/deliveries", createdWH.ID), adminToken)
	if delivRec.Code != http.StatusOK || strings.Contains(delivRec.Body.String(), rawSecretKey) {
		t.Fatalf("GET deliveries = %d %s", delivRec.Code, delivRec.Body.String())
	}
	var delivList model.GovernanceWebhookDeliveryListResponse
	_ = json.Unmarshal(delivRec.Body.Bytes(), &delivList)
	if len(delivList.Items) == 0 || delivList.Items[0].Status != "failed" || delivList.Items[0].PayloadFormat != "wecom" {
		t.Fatalf("unexpected WeCom delivery record: %+v", delivList.Items)
	}

	// Change webhook payloadFormat to slack -> replaying the wecom delivery MUST return 409 webhook_format_changed!
	patchRec := doBearerBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/webhooks/%d", createdWH.ID), `{"payloadFormat":"slack"}`, adminToken)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH webhook format to slack = %d %s", patchRec.Code, patchRec.Body.String())
	}
	replayRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/deliveries/%d/replay", createdWH.ID, delivList.Items[0].ID), "", adminToken)
	if replayRec.Code != http.StatusConflict || !strings.Contains(replayRec.Body.String(), `"webhook_format_changed"`) {
		t.Fatalf("replay after payloadFormat change = %d %s, want 409 webhook_format_changed", replayRec.Code, replayRec.Body.String())
	}

	// Wave 1 P1: PUT /admin/workbook-engines/{resourceId} permits data-name map keys like "password"
	// and saves cleanly with version incrementing 1 -> 2.
	var stagingEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' LIMIT 1`).Scan(&stagingEnvID)
	_ = db.QueryRow(`SELECT id FROM owners LIMIT 1`).Scan(&ownerID)
	resRec := doBearerBody(t, router, http.MethodPost, "/resources", fmt.Sprintf(
		`{"name":"wb-dup-redis","displayName":"wb-dup-redis","resourceType":"database_instance","resourceSubtype":"redis","environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":{"engine":"redis","version":"7.2","host":"127.0.0.1","port":6379,"role":"primary"}}`,
		stagingEnvID, ownerID), adminToken)
	if resRec.Code != http.StatusCreated {
		t.Fatalf("create wb-dup-redis = %d %s", resRec.Code, resRec.Body.String())
	}
	var wbRes struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(resRec.Body.Bytes(), &wbRes)
	wbBody := `{
		"engine":"redis",
		"credentialRef":"WB_DUP_REDIS_RO",
		"environmentPolicy":"non_prod_only",
		"enabled":true,
		"config":{"address":"127.0.0.1:6379","user":"ro","users":[1],"keys":{"password":"masked_no_copy"}}
	}`
	wbPut := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", wbRes.ID), wbBody, adminToken)
	if wbPut.Code != http.StatusOK {
		t.Fatalf("PUT /admin/workbook-engines/{resourceId} with data-name key 'password' = %d %s, want 200", wbPut.Code, wbPut.Body.String())
	}
	// Root-level secret key must STILL fail closed with 400!
	wbBadPut := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", wbRes.ID), `{
		"engine":"redis",
		"credentialRef":"WB_DUP_REDIS_RO",
		"environmentPolicy":"non_prod_only",
		"enabled":true,
		"config":{"address":"127.0.0.1:6379","user":"ro","password":"leak","users":[1]}
	}`, adminToken)
	if wbBadPut.Code != http.StatusBadRequest {
		t.Fatalf("PUT /admin/workbook-engines/{resourceId} with root password = %d %s, want 400", wbBadPut.Code, wbBadPut.Body.String())
	}
}
