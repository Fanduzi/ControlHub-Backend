//go:build integration

package integration

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

func connectFullStackMCP(t *testing.T, bin, origin, token string) *mcp.ClientSession {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = []string{
		"CONTROLHUB_MCP_URL=" + origin,
		"CONTROLHUB_PERSONAL_TOKEN=" + token,
		"CONTROLHUB_E2E_FIXTURE_MODE=1",
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "fullstack-acceptance-client", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("client failed to initialize full-stack stdio server: %v (stderr: %s)", err, stderr.String())
	}
	t.Cleanup(func() {
		_ = session.Close()
		if strings.Contains(stderr.String(), token) {
			t.Error("credential leaked into controlhub-mcp stderr diagnostics")
		}
	})
	info := session.InitializeResult().ServerInfo
	if info.Name != "controlhub" || info.Version != "1.0.0" {
		t.Fatalf("unexpected stdio peer: %+v", info)
	}
	return session
}

func TestPersonalFullStackMCP(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "controlhub-mcp")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", bin, "./cmd/controlhub-mcp")
	build.Dir = filepath.Dir(resolveMigrationsDir())
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build controlhub-mcp: %v\n%s", err, out)
	}

	_, mysqlTarget, db := setupQuerySandboxTarget(t)
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	resRepo := mysql.NewResourceRepository(db)
	serviceRes, err := resRepo.CreateResourceWithProfile(t.Context(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeService,
		ResourceSubtype: "api",
		Name:            "m13-fullstack-api",
		DisplayName:     "M13 FullStack API",
		EnvironmentID:   envStaging,
		OwnerID:         owner,
		LifecycleStatus: model.LifecycleStatusRunning,
		Origin:          model.ResourceOriginManual,
	}, map[string]any{
		"systemName":    "m13-orders",
		"repositoryUrl": "https://github.com/Fanduzi/ControlHub-Backend",
		"runtimeEnv":    "staging",
	})
	if err != nil {
		t.Fatalf("seed service resource: %v", err)
	}
	mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`,
		serviceRes.ID, mysqlTarget, time.Now().UTC().Add(-time.Hour))
	t.Cleanup(func() {
		cleanupQueries := []struct {
			sql  string
			args []any
		}{
			{`delete from service_investigation_runs where service_resource_id = ?`, []any{serviceRes.ID}},
			{`delete from service_deployments where service_resource_id = ?`, []any{serviceRes.ID}},
			{`delete from audit_events where target_resource_id = ?`, []any{serviceRes.ID}},
			{`delete from resource_relations where from_resource_id = ? or to_resource_id = ?`, []any{serviceRes.ID, serviceRes.ID}},
			{`delete from resource_profiles_service where resource_id = ?`, []any{serviceRes.ID}},
			{`delete from resources where id = ?`, []any{serviceRes.ID}},
		}
		for _, q := range cleanupQueries {
			if _, err := db.Exec(q.sql, q.args...); err != nil {
				t.Errorf("cleanup %q: %v", q.sql, err)
			}
		}
	})

	const (
		adminEmail = "m13-fullstack-admin@example.invalid"
		aliceEmail = "m13-fullstack-alice@example.invalid"
		bobEmail   = "m13-fullstack-bob@example.invalid"
	)
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	aliceID := insertAuthzTestUser(t, db, aliceEmail, "editor")
	bobID := insertAuthzTestUser(t, db, bobEmail, "editor")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, adminID)
		deleteAuthzTestUser(t, db, aliceID)
		deleteAuthzTestUser(t, db, bobID)
	})

	deps, _ := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		PersonalQueryTokens:     true,
		DeploymentInvestigation: true,
	})
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	adminLogin := mustLogin(t, router, adminEmail, "secret123")
	aliceLogin := mustLogin(t, router, aliceEmail, "secret123")
	bobLogin := mustLogin(t, router, bobEmail, "secret123")

	deployedAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	const deployEventID = "m13-fullstack-deploy-1"
	receiptBytes, err := json.Marshal(model.DeploymentReceipt{
		EventID:       deployEventID,
		ServiceID:     serviceRes.ID,
		EnvironmentID: envStaging,
		DeployedAt:    deployedAt,
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("c", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", adminLogin, string(receiptBytes)); rec.Code != http.StatusOK {
		t.Fatalf("record deployment receipt = %d %s", rec.Code, rec.Body.String())
	}

	issuePersonal := func(login, name string, scopes []model.MachineScope) model.MachineCredentialIssue {
		t.Helper()
		payload := map[string]any{"name": name, "lifetimeDays": 1}
		if scopes != nil {
			payload["scopes"] = scopes
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		rec := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", login, string(raw))
		var issued model.MachineCredentialIssue
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &issued) != nil || issued.Secret == "" {
			t.Fatalf("issue personal token %q = %d %s", name, rec.Code, rec.Body.String())
		}
		return issued
	}

	fullScopes := []model.MachineScope{
		model.MachineScopeInventoryRead,
		model.MachineScopeRelationsRead,
		model.MachineScopeGovernedSelect,
		model.MachineScopeInvestigationsRead,
		model.MachineScopeInvestigationsDraft,
		model.MachineScopeOpsRead,
	}
	aliceFull := issuePersonal(aliceLogin, "M13 full-stack", fullScopes)
	aliceQueryOnly := issuePersonal(aliceLogin, "M13 query-only", []model.MachineScope{model.MachineScopeGovernedSelect})
	bobFull := issuePersonal(bobLogin, "M13 bob full-stack", fullScopes)

	aliceClient := connectFullStackMCP(t, bin, server.URL, aliceFull.Secret)
	bobClient := connectFullStackMCP(t, bin, server.URL, bobFull.Secret)
	queryOnlyClient := connectFullStackMCP(t, bin, server.URL, aliceQueryOnly.Secret)

	// Verify exact 42-tool surface on controlhub-mcp (including v1.24.0 get_db_maintenance_status).
	listed, err := aliceClient.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	toolNames := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	slices.Sort(toolNames)
	wantTools := []string{
		"create_sql_change_draft",
		"describe_table",
		"diff_database_schema",
		"dry_run_runbook",
		"explain_column_masking",
		"explain_query",
		"get_blast_radius",
		"get_change",
		"get_db_health_profile",
		"get_db_maintenance_status",
		"get_db_workload_attribution",
		"get_deployment_investigation",
		"get_incident",
		"get_incident_forensics",
		"get_investigation",
		"get_mcp_capabilities",
		"get_pg_lock_evidence",
		"get_postmortem_draft",
		"get_resource_profile",
		"get_runbook",
		"get_service_investigation",
		"get_sre_metrics",
		"get_table_lifecycle_timeline",
		"lint_sql_change",
		"list_changes",
		"list_discovery_runs",
		"list_governance_windows",
		"list_incidents",
		"list_investigations",
		"list_my_query_access_requests",
		"list_resources",
		"list_runbooks",
		"list_service_slos",
		"list_targets",
		"request_query_access",
		"run_change_preflight",
		"run_readonly_query",
		"run_sql_change_precheck",
		"save_investigation_draft",
		"save_postmortem_draft",
		"search_redis_keys",
		"traverse_topology",
	}
	if !slices.Equal(toolNames, wantTools) {
		t.Fatalf("controlhub-mcp tools = %v, want %v", toolNames, wantTools)
	}

	// 1. list_resources
	rawList := personalMCPCall(t, aliceClient, "list_resources", map[string]any{
		"search":        "m13-fullstack-api",
		"environmentId": envStaging,
		"resourceType":  "service",
		"page":          1,
		"pageSize":      10,
	}, "")
	var resourcePage struct {
		Items    []model.Resource `json:"items"`
		PageInfo *model.PageInfo  `json:"pageInfo"`
	}
	if err := json.Unmarshal([]byte(rawList), &resourcePage); err != nil || len(resourcePage.Items) != 1 || resourcePage.Items[0].ID != serviceRes.ID {
		t.Fatalf("list_resources unexpected result: %s err=%v", rawList, err)
	}

	// 2. get_resource_profile
	rawProfile := personalMCPCall(t, aliceClient, "get_resource_profile", map[string]any{"resourceId": serviceRes.ID}, "")
	var profileOut struct {
		Resource   model.Resource `json:"resource"`
		Profile    map[string]any `json:"profile"`
		ReviewPath string         `json:"reviewPath"`
	}
	if err := json.Unmarshal([]byte(rawProfile), &profileOut); err != nil ||
		profileOut.Resource.ID != serviceRes.ID ||
		profileOut.Profile["systemName"] != "m13-orders" ||
		profileOut.ReviewPath != fmt.Sprintf("/resources/%d", serviceRes.ID) {
		t.Fatalf("get_resource_profile unexpected result: %s err=%v", rawProfile, err)
	}

	// 3. traverse_topology (resource-rooted and environment-scoped)
	rawTopo := personalMCPCall(t, aliceClient, "traverse_topology", map[string]any{
		"resourceId":   serviceRes.ID,
		"depth":        2,
		"direction":    "downstream",
		"relationType": "depends_on",
	}, "")
	var topoOut struct {
		model.TopologyResponse
		ReviewPath string `json:"reviewPath"`
	}
	if err := json.Unmarshal([]byte(rawTopo), &topoOut); err != nil ||
		topoOut.RootResourceID != serviceRes.ID ||
		len(topoOut.Edges) != 1 ||
		topoOut.Edges[0].ToResourceID != mysqlTarget ||
		topoOut.ReviewPath != fmt.Sprintf("/topology?resourceId=%d", serviceRes.ID) {
		t.Fatalf("traverse_topology(resource) unexpected result: %s err=%v", rawTopo, err)
	}
	rawEnvTopo := personalMCPCall(t, aliceClient, "traverse_topology", map[string]any{"environmentId": envStaging, "depth": 1}, "")
	if !strings.Contains(rawEnvTopo, fmt.Sprintf(`"/topology?environmentId=%d"`, envStaging)) {
		t.Fatalf("traverse_topology(env) missing reviewPath: %s", rawEnvTopo)
	}

	// 4. explain_query against the real MySQL sandbox target
	rawExplain := personalMCPCall(t, aliceClient, "explain_query", map[string]any{
		"targetId":  mysqlTarget,
		"statement": "SELECT id, name FROM qe_sandbox_fixtures WHERE id = 1",
	}, "")
	var explainOut struct {
		model.ExplainResponse
		ReviewPath string `json:"reviewPath"`
	}
	if err := json.Unmarshal([]byte(rawExplain), &explainOut); err != nil ||
		explainOut.TargetResourceID != mysqlTarget ||
		explainOut.Engine != model.ExplainEngineMySQL ||
		explainOut.FormatVersion != model.ExplainFormatVersion ||
		len(explainOut.Nodes) == 0 ||
		explainOut.ReviewPath != fmt.Sprintf("/query?targetId=%d", mysqlTarget) {
		t.Fatalf("explain_query unexpected result: %s err=%v", rawExplain, err)
	}

	// 5. get_deployment_investigation on the MySQL dependency CI
	rawDepInv := personalMCPCall(t, aliceClient, "get_deployment_investigation", map[string]any{"resourceId": mysqlTarget}, "")
	if !strings.Contains(rawDepInv, deployEventID) || !strings.Contains(rawDepInv, fmt.Sprintf("/resources/%d#deployment-investigation", mysqlTarget)) {
		t.Fatalf("get_deployment_investigation unexpected result: %s", rawDepInv)
	}

	// 6. get_service_investigation + save_investigation_draft (personal-only + owner isolation)
	rawSvcInv := personalMCPCall(t, aliceClient, "get_service_investigation", map[string]any{
		"serviceId":  serviceRes.ID,
		"deployment": deployEventID,
	}, "")
	var svcInvMap map[string]any
	if err := json.Unmarshal([]byte(rawSvcInv), &svcInvMap); err != nil {
		t.Fatalf("decode get_service_investigation: %v", err)
	}
	if captureToken, _ := svcInvMap["captureToken"].(string); captureToken == "" {
		t.Fatalf("get_service_investigation missing captureToken: %s", rawSvcInv)
	}
	if reviewPath, _ := svcInvMap["reviewPath"].(string); reviewPath != fmt.Sprintf("/resources/%d#service-investigation", serviceRes.ID) {
		t.Fatalf("get_service_investigation wrong reviewPath: %s", rawSvcInv)
	}

	rawSaved := personalMCPCall(t, aliceClient, "save_investigation_draft", map[string]any{
		"serviceId":  serviceRes.ID,
		"conclusion": "M13 full-stack stdio personal draft",
		"evidence":   svcInvMap,
	}, "")
	var savedOut struct {
		model.SavedInvestigationRun
		ReviewPath string `json:"reviewPath"`
	}
	if err := json.Unmarshal([]byte(rawSaved), &savedOut); err != nil ||
		savedOut.ID == 0 ||
		savedOut.Visibility != model.InvestigationVisibilityPersonal ||
		!savedOut.OwnedByCaller ||
		savedOut.ReviewPath != fmt.Sprintf("/investigations/%d", savedOut.ID) {
		t.Fatalf("save_investigation_draft unexpected result: %s err=%v", rawSaved, err)
	}

	// Verify DB ownership & machine-principal audit attribution for personal-token draft saves:
	// owner_user_id stays aliceID, audit_events attributes actor_machine_principal_id == aliceFull.Principal.ID
	// (actor_user_id IS NULL), and conclusion text is never copied into audit_events.changes.
	var storedOwner uint64
	if err := db.QueryRow(`SELECT owner_user_id FROM service_investigation_runs WHERE id = ?`, savedOut.ID).Scan(&storedOwner); err != nil {
		t.Fatalf("query saved run owner: %v", err)
	}
	if storedOwner != aliceID {
		t.Fatalf("saved run owner_user_id = %d, want aliceID %d", storedOwner, aliceID)
	}
	var auditUser, auditMachine sql.Null[uint64]
	var auditChanges string
	if err := db.QueryRow(`SELECT actor_user_id, actor_machine_principal_id, COALESCE(changes, '')
		FROM audit_events
		WHERE target_resource_id = ? AND event_type = 'service.investigation.saved'
		ORDER BY id DESC LIMIT 1`, serviceRes.ID).Scan(&auditUser, &auditMachine, &auditChanges); err != nil {
		t.Fatalf("query investigation audit event: %v", err)
	}
	if auditUser.Valid || !auditMachine.Valid || auditMachine.V != aliceFull.Principal.ID {
		t.Fatalf("personal draft audit actor = (user:%v machine:%v), want (NULL, %d)", auditUser, auditMachine, aliceFull.Principal.ID)
	}
	if strings.Contains(auditChanges, "M13 full-stack stdio personal draft") {
		t.Fatalf("audit_events.changes leaked conclusion text: %s", auditChanges)
	}

	// Unapproved table in explain_query fails closed with query_result_disclosure_blocked.
	personalMCPCall(t, aliceClient, "explain_query", map[string]any{
		"targetId":  mysqlTarget,
		"statement": "SELECT id FROM users",
	}, "query_result_disclosure_blocked")

	// Alice can read back her personal draft via list_investigations & get_investigation.
	rawInvList := personalMCPCall(t, aliceClient, "list_investigations", map[string]any{"scope": "personal"}, "")
	if !strings.Contains(rawInvList, "M13 full-stack stdio personal draft") {
		t.Fatalf("list_investigations(personal) missing saved draft: %s", rawInvList)
	}
	rawAliceGet := personalMCPCall(t, aliceClient, "get_investigation", map[string]any{"runId": savedOut.ID}, "")
	if !strings.Contains(rawAliceGet, fmt.Sprintf(`"id":%d`, savedOut.ID)) {
		t.Fatalf("get_investigation(alice) unexpected result: %s", rawAliceGet)
	}

	// Bob receives 404 on Alice's personal draft via both MCP and human HTTP session.
	personalMCPCall(t, bobClient, "get_investigation", map[string]any{"runId": savedOut.ID}, "resource_not_found")
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", savedOut.ID), bobLogin); rec.Code != http.StatusNotFound {
		t.Fatalf("bob HTTP GET Alice's personal draft = %d, want 404", rec.Code)
	}

	// 7. Missing-scope token (governed-select only) gets clean machine_scope_denied naming each required scope,
	// while governed-select explain_query still succeeds.
	personalMCPCall(t, queryOnlyClient, "list_resources", map[string]any{}, `machine_scope_denied: personal token requires scope "inventory:read"`)
	personalMCPCall(t, queryOnlyClient, "get_resource_profile", map[string]any{"resourceId": serviceRes.ID}, `machine_scope_denied: personal token requires scope "inventory:read"`)
	personalMCPCall(t, queryOnlyClient, "traverse_topology", map[string]any{"resourceId": serviceRes.ID}, `machine_scope_denied: personal token requires scope "relations:read"`)
	personalMCPCall(t, queryOnlyClient, "get_service_investigation", map[string]any{"serviceId": serviceRes.ID}, `machine_scope_denied: personal token requires scope "investigations:read"`)
	personalMCPCall(t, queryOnlyClient, "save_investigation_draft", map[string]any{
		"serviceId":  serviceRes.ID,
		"conclusion": "should be scope denied",
		"evidence":   svcInvMap,
	}, `machine_scope_denied: personal token requires scope "investigations:draft"`)
	personalMCPCall(t, queryOnlyClient, "explain_query", map[string]any{
		"targetId":  mysqlTarget,
		"statement": "SELECT id FROM qe_sandbox_fixtures WHERE id = 1",
	}, "")

	// 8. get_db_maintenance_status (v1.24.0 Tool #42, ops:read)
	rawMaintStatus := personalMCPCall(t, aliceClient, "get_db_maintenance_status", map[string]any{"resourceId": mysqlTarget}, "")
	if !strings.Contains(rawMaintStatus, `"locked":false`) || !strings.Contains(rawMaintStatus, fmt.Sprintf(`/databases/%d/diagnostics?tab=maintenance`, mysqlTarget)) {
		t.Fatalf("get_db_maintenance_status unexpected result: %s", rawMaintStatus)
	}
	personalMCPCall(t, queryOnlyClient, "get_db_maintenance_status", map[string]any{"resourceId": mysqlTarget}, `machine_scope_denied: personal token requires scope "ops:read"`)
}
