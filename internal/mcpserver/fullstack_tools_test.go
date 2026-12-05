package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

func connectInMemory(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatalf("connect server: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "unit-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callToolText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

func TestServerToolSurfacesAndAnnotations(t *testing.T) {
	up, err := NewUpstream("https://console.example.invalid", "chmp_surface_fixture", false)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("controlhub-query keeps exact 5 read-only query tools", func(t *testing.T) {
		cs := connectInMemory(t, NewQueryServer(up))
		info := cs.InitializeResult().ServerInfo
		if info.Name != "controlhub-query" || info.Version != "1.0.0" {
			t.Fatalf("unexpected query server info: %+v", info)
		}
		listed, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(listed.Tools))
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatalf("query tool %s must advertise ReadOnlyHint=true", tool.Name)
			}
		}
		slices.Sort(names)
		want := []string{
			"describe_table",
			"get_pg_lock_evidence",
			"list_targets",
			"run_readonly_query",
			"search_redis_keys",
		}
		if !slices.Equal(names, want) {
			t.Fatalf("query tools = %v, want %v", names, want)
		}
	})

	t.Run("controlhub exposes exact 14 tools with expected annotations", func(t *testing.T) {
		cs := connectInMemory(t, NewFullServer(up))
		info := cs.InitializeResult().ServerInfo
		if info.Name != "controlhub" || info.Version != "1.0.0" {
			t.Fatalf("unexpected full server info: %+v", info)
		}
		listed, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(listed.Tools))
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
			if tool.Annotations == nil {
				t.Fatalf("tool %s missing annotations", tool.Name)
			}
			if tool.Name == "save_investigation_draft" {
				if tool.Annotations.ReadOnlyHint || tool.Annotations.IdempotentHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
					t.Fatalf("save_investigation_draft annotations = %+v", tool.Annotations)
				}
				rawSchema, err := json.Marshal(tool.InputSchema)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(rawSchema), `"visibility"`) {
					t.Fatalf("save_investigation_draft schema must not expose visibility: %s", rawSchema)
				}
			} else if !tool.Annotations.ReadOnlyHint {
				t.Fatalf("tool %s must advertise ReadOnlyHint=true", tool.Name)
			}
		}
		slices.Sort(names)
		want := []string{
			"describe_table",
			"explain_query",
			"get_deployment_investigation",
			"get_investigation",
			"get_pg_lock_evidence",
			"get_resource_profile",
			"get_service_investigation",
			"list_investigations",
			"list_resources",
			"list_targets",
			"run_readonly_query",
			"save_investigation_draft",
			"search_redis_keys",
			"traverse_topology",
		}
		if !slices.Equal(names, want) {
			t.Fatalf("full tools = %v, want %v", names, want)
		}
	})
}

func TestListResourcesTool(t *testing.T) {
	const token = "chmp_list_resources_fixture"
	var mode string
	var lastQuery string
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"machine_credential_invalid"}`))
			return
		}
		if r.URL.Path != "/resources" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		lastQuery = r.URL.RawQuery
		switch mode {
		case "ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.Resource{{
					ID: 11, ResourceType: model.ResourceTypeService, ResourceSubtype: "api",
					Name: "order-api", DisplayName: "Order API", EnvironmentID: 2, OwnerID: 1,
					LifecycleStatus: "running", HealthStatus: "healthy", HealthFreshness: model.HealthFreshnessFresh,
					Origin: model.ResourceOriginManual,
				}},
				"pageInfo": model.PageInfo{Page: 1, PageSize: 10, TotalItems: 1, TotalPages: 1},
			})
		case "scope_denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied","message":"denied"}`))
		case "rate_limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"query_rate_limited"}`))
		case "unknown_field":
			_, _ = w.Write([]byte(`{"items":[],"pageInfo":{"page":1,"pageSize":20,"totalItems":0,"totalPages":0,"hasNextPage":false,"hasPreviousPage":false},"secret":"nope"}`))
		case "trailing":
			_, _ = w.Write([]byte(`{"items":[],"pageInfo":{"page":1,"pageSize":20,"totalItems":0,"totalPages":0,"hasNextPage":false,"hasPreviousPage":false}}{"extra":true}`))
		case "oversized":
			_, _ = w.Write([]byte(`{"items":[{"name":"` + strings.Repeat("a", maxResponseBytes+10) + `"}]}`))
		case "token_leak":
			_, _ = w.Write([]byte(`{"items":[{"id":1,"name":"` + token + `"}],"pageInfo":{"page":1,"pageSize":20,"totalItems":1,"totalPages":1,"hasNextPage":false,"hasPreviousPage":false}}`))
		}
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	mode = "ok"
	text, isErr := callToolText(t, cs, "list_resources", map[string]any{
		"search":        "order",
		"environmentId": 2,
		"resourceType":  "service",
		"page":          1,
		"pageSize":      10,
	})
	if isErr {
		t.Fatalf("list_resources failed: %s", text)
	}
	if lastQuery != "environmentId=2&page=1&pageSize=10&q=order&resourceType=service" {
		t.Fatalf("unexpected query string: %q", lastQuery)
	}
	var out resourceListOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Items) != 1 || out.Items[0].ID != 11 || out.Items[0].Labels == nil {
		t.Fatalf("unexpected list_resources output: %s err=%v", text, err)
	}

	// Input validation boundaries.
	for _, bad := range []map[string]any{
		{"pageSize": 51},
		{"pageSize": -1},
		{"page": -1},
		{"resourceType": "unknown_kind"},
		{"search": strings.Repeat("x", 129)},
		{"search": "prefix-" + token},
	} {
		if msg, isErr := callToolText(t, cs, "list_resources", bad); !isErr {
			t.Fatalf("expected validation error for %v, got %s", bad, msg)
		}
	}

	mode = "scope_denied"
	if msg, isErr := callToolText(t, cs, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "inventory:read") {
		t.Fatalf("403 scope error = %q (isErr=%t), want machine_scope_denied naming inventory:read", msg, isErr)
	}

	mode = "rate_limited"
	if msg, isErr := callToolText(t, cs, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "query_rate_limited") {
		t.Fatalf("429 error = %q (isErr=%t), want query_rate_limited", msg, isErr)
	}

	for _, tc := range []struct {
		m    string
		want string
	}{
		{"unknown_field", "unexpected ControlHub response contract"},
		{"trailing", "unexpected ControlHub response contract"},
		{"oversized", "oversized"},
		{"token_leak", "unsafe upstream response"},
	} {
		mode = tc.m
		msg, isErr := callToolText(t, cs, "list_resources", map[string]any{})
		if !isErr || !strings.Contains(msg, tc.want) || strings.Contains(msg, token) {
			t.Fatalf("mode %s got %q (isErr=%t), want %q", tc.m, msg, isErr, tc.want)
		}
	}
}

func TestGetResourceProfileTool(t *testing.T) {
	const token = "chmp_profile_fixture"
	profileStatus := http.StatusOK
	resourceStatus := http.StatusOK
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resources/15":
			if resourceStatus != http.StatusOK {
				w.WriteHeader(resourceStatus)
				_, _ = w.Write([]byte(`{"error":"resource_not_found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": model.Resource{
					ID: 15, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
					Name: "orders-pg", DisplayName: "Orders PG", EnvironmentID: 2, OwnerID: 1,
					LifecycleStatus: "running", HealthStatus: "healthy", HealthFreshness: model.HealthFreshnessFresh,
					Origin: model.ResourceOriginManual,
				},
			})
		case "/resources/15/profile":
			if profileStatus == http.StatusNotFound {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"resource_not_found"}`))
				return
			}
			if profileStatus == http.StatusForbidden {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"machine_scope_denied"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID: 15, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
				Profile: map[string]any{"engine": "postgresql", "host": "10.0.0.15", "port": 5432},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	text, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15})
	if isErr {
		t.Fatalf("get_resource_profile failed: %s", text)
	}
	var out resourceProfileOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Resource.ID != 15 || out.Profile["engine"] != "postgresql" || out.ReviewPath != "/resources/15" {
		t.Fatalf("unexpected profile output: %s err=%v", text, err)
	}

	// Graceful 404 on profile endpoint returns empty profile object.
	profileStatus = http.StatusNotFound
	text, isErr = callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15})
	if isErr {
		t.Fatalf("404 profile should degrade gracefully, got: %s", text)
	}
	var fallbackOut resourceProfileOutput
	if err := json.Unmarshal([]byte(text), &fallbackOut); err != nil || fallbackOut.Profile == nil || len(fallbackOut.Profile) != 0 || fallbackOut.ReviewPath != "/resources/15" {
		t.Fatalf("unexpected fallback profile output: %s err=%v", text, err)
	}

	// 403 on profile still fails closed and names inventory:read.
	profileStatus = http.StatusForbidden
	if msg, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "inventory:read") {
		t.Fatalf("profile 403 = %q (isErr=%t)", msg, isErr)
	}

	// 404 on resource itself fails.
	resourceStatus = http.StatusNotFound
	if msg, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15}); !isErr || !strings.Contains(msg, "resource_not_found") {
		t.Fatalf("resource 404 = %q (isErr=%t)", msg, isErr)
	}

	// Zero resourceId rejected locally.
	if _, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 0}); !isErr {
		t.Fatal("expected error for resourceId=0")
	}
}

func TestTraverseTopologyTool(t *testing.T) {
	const token = "chmp_topology_fixture"
	var lastPath string
	deny := false
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.RequestURI()
		if deny {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied"}`))
			return
		}
		switch r.URL.Path {
		case "/resources/5/topology":
			_ = json.NewEncoder(w).Encode(model.TopologyResponse{
				RootResourceID: 5, Depth: 3, Direction: model.TopologyDirectionDownstream,
				Nodes:     []model.TopologyNode{{ID: 5, Name: "order-api", DisplayName: "Order API", ResourceType: model.ResourceTypeService, IsRoot: true}},
				Edges:     []model.TopologyEdge{{ID: 1, FromResourceID: 5, ToResourceID: 3, RelationType: model.RelationTypeDependsOn, SemanticType: model.EdgeSemanticDependency}},
				Groups:    []model.TopologyGroup{},
				Truncated: true,
				Problems:  []model.TopologyProblemSummary{{ResourceID: 3, ResourceName: "orders-db", ResourceType: "database_instance", Severity: "warning", Problems: []model.TopologyProblem{{Severity: "warning", Code: "stale", Message: "stale health"}}}},
			})
		case "/environments/2/topology":
			_ = json.NewEncoder(w).Encode(model.TopologyResponse{
				RootResourceID: 0, Depth: 2, Direction: model.TopologyDirectionBoth,
				Nodes: []model.TopologyNode{{ID: 5, Name: "order-api", DisplayName: "Order API", ResourceType: model.ResourceTypeService}},
				Edges: []model.TopologyEdge{},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	text, isErr := callToolText(t, cs, "traverse_topology", map[string]any{
		"resourceId":   5,
		"depth":        3,
		"direction":    "downstream",
		"relationType": "depends_on",
	})
	if isErr {
		t.Fatalf("resource topology failed: %s", text)
	}
	if lastPath != "/resources/5/topology?depth=3&direction=downstream&relationType=depends_on" {
		t.Fatalf("unexpected path: %q", lastPath)
	}
	var out topologyOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || !out.Truncated || len(out.Nodes) != 1 || len(out.Edges) != 1 || len(out.Problems) != 1 || out.ReviewPath != "/topology?resourceId=5" {
		t.Fatalf("unexpected topology output: %s err=%v", text, err)
	}

	text, isErr = callToolText(t, cs, "traverse_topology", map[string]any{"environmentId": 2, "depth": 2})
	if isErr || lastPath != "/environments/2/topology?depth=2" {
		t.Fatalf("env topology failed: path=%q err=%t text=%s", lastPath, isErr, text)
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.ReviewPath != "/topology?environmentId=2" {
		t.Fatalf("unexpected env topology output: %s err=%v", text, err)
	}

	for _, bad := range []map[string]any{
		{},
		{"resourceId": 5, "environmentId": 2},
		{"resourceId": 5, "depth": 33},
		{"resourceId": 5, "depth": -1},
		{"environmentId": 2, "direction": "upstream"},
		{"environmentId": 2, "relationType": "depends_on"},
		{"resourceId": 5, "direction": "sideways"},
		{"resourceId": 5, "relationType": "bogus"},
	} {
		if msg, isErr := callToolText(t, cs, "traverse_topology", bad); !isErr {
			t.Fatalf("expected validation error for %v, got %s", bad, msg)
		}
	}

	deny = true
	if msg, isErr := callToolText(t, cs, "traverse_topology", map[string]any{"resourceId": 5}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "relations:read") {
		t.Fatalf("403 topology = %q (isErr=%t)", msg, isErr)
	}
}

func TestExplainQueryTool(t *testing.T) {
	const token = "chmp_explain_fixture"
	var calls atomic.Int32
	status := http.StatusOK
	errCode := ""
	var lastReq model.ExplainRequest
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/query-targets/9/explain" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&lastReq); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			if errCode != "" {
				_, _ = w.Write([]byte(`{"error":"` + errCode + `"}`))
			}
			return
		}
		_ = json.NewEncoder(w).Encode(model.ExplainResponse{
			TargetResourceID: 9,
			Engine:           model.ExplainEnginePostgreSQL,
			FormatVersion:    model.ExplainFormatVersion,
			Nodes: []model.ExplainNode{{
				ID: "n1", Operation: model.ExplainOpTableAccess, Access: model.ExplainAccessFullScan,
				Relation: "orders", Label: "Seq Scan",
			}},
			Risks:     []model.ExplainRisk{{Code: model.ExplainRiskFullTableScan, Severity: model.ExplainSeverityWarning}},
			Truncated: false,
		})
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	text, isErr := callToolText(t, cs, "explain_query", map[string]any{
		"targetId":  9,
		"statement": "SELECT id FROM orders",
		"database":  "orders",
	})
	if isErr {
		t.Fatalf("explain_query failed: %s", text)
	}
	if lastReq.Statement != "SELECT id FROM orders" || lastReq.Database != "orders" {
		t.Fatalf("unexpected explain request: %+v", lastReq)
	}
	var out explainQueryOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.TargetResourceID != 9 || len(out.Nodes) != 1 || len(out.Risks) != 1 || out.ReviewPath != "/query?targetId=9" {
		t.Fatalf("unexpected explain output: %s err=%v", text, err)
	}

	// ClickHouse explain inputs pass validation.
	text, isErr = callToolText(t, cs, "explain_query", map[string]any{
		"targetId":             9,
		"statement":            "SELECT status FROM events",
		"clickHouseGeneration": fixtureGeneration,
		"maxRows":              100,
	})
	if isErr || lastReq.ClickHouseGeneration != fixtureGeneration || lastReq.MaxRows != 100 {
		t.Fatalf("clickhouse explain failed: text=%s req=%+v", text, lastReq)
	}

	// Local validation boundaries.
	for _, bad := range []map[string]any{
		{"targetId": 0, "statement": "SELECT 1"},
		{"targetId": 9, "statement": "   "},
		{"targetId": 9, "statement": strings.Repeat("a", maxExplainStatementBytes+1)},
		{"targetId": 9, "statement": "SELECT '" + token + "'"},
		{"targetId": 9, "statement": "SELECT 1", "clickHouseGeneration": "short"},
		{"targetId": 9, "statement": "SELECT 1", "database": "orders", "clickHouseGeneration": fixtureGeneration},
		{"targetId": 9, "statement": "SELECT 1", "maxRows": 501},
	} {
		if msg, isErr := callToolText(t, cs, "explain_query", bad); !isErr {
			t.Fatalf("expected validation error for %v, got %s", bad, msg)
		}
	}

	for _, tc := range []struct {
		status int
		code   string
		want   string
	}{
		{http.StatusForbidden, "machine_scope_denied", "governed-select"},
		{http.StatusConflict, "query_explain_not_supported", "query_explain_not_supported"},
		{http.StatusTooManyRequests, "query_rate_limited", "query_rate_limited"},
		{http.StatusBadGateway, "query_backend_error", "query_backend_error"},
	} {
		before := calls.Load()
		status, errCode = tc.status, tc.code
		msg, isErr := callToolText(t, cs, "explain_query", map[string]any{"targetId": 9, "statement": "SELECT 1"})
		if !isErr || !strings.Contains(msg, tc.want) || calls.Load()-before != 1 {
			t.Fatalf("explain status=%d code=%s got %q (isErr=%t calls=%d)", tc.status, tc.code, msg, isErr, calls.Load()-before)
		}
	}
}

func TestInvestigationReadTools(t *testing.T) {
	const token = "chmp_inv_read_fixture"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	deny := false
	rateLimited := false
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deny {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied"}`))
			return
		}
		if rateLimited {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"query_rate_limited"}`))
			return
		}
		switch r.URL.Path {
		case "/resources/5/service-investigation":
			selected := &model.DeploymentReceipt{
				EventID: "deploy-1", ServiceID: 5, EnvironmentID: 1, DeployedAt: now.Add(-5 * time.Minute),
				SourceURL: "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
			}
			_ = json.NewEncoder(w).Encode(model.ServiceInvestigation{
				Service:       model.InvestigationService{ServiceID: 5, Name: "Order API"},
				EnvironmentID: 1, WindowStart: now.Add(-24 * time.Hour), WindowEnd: now,
				Deployments:  []model.DeploymentReceipt{*selected},
				Selected:     selected,
				Dependencies: []model.InvestigationDependency{{ResourceID: 3, Name: "Orders DB", Type: "database_instance", Freshness: "current"}},
				CaptureToken: "v1.signed.capture",
			})
		case "/resources/3/deployment-investigation":
			_ = json.NewEncoder(w).Encode(model.DeploymentInvestigation{
				SymptomAt: now, WindowStart: now.Add(-24 * time.Hour), EnvironmentID: 1,
				Services: []model.DeploymentDependency{{ServiceID: 5, Name: "Order API", Freshness: "current", Deployments: []model.DeploymentReceipt{}}},
			})
		case "/investigations":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRunPage{
				Items: []model.SavedInvestigationRun{{ID: 101, ServiceID: 5, EnvironmentID: 1, Visibility: "shared", OwnedByCaller: false, Conclusion: "shared note"}},
			})
		case "/me/investigations":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRunPage{
				Items: []model.SavedInvestigationRun{{ID: 102, ServiceID: 5, EnvironmentID: 1, Visibility: "personal", OwnedByCaller: true, Conclusion: "personal note"}},
			})
		case "/investigations/101":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 101, ServiceID: 5, EnvironmentID: 1, Visibility: "shared", OwnedByCaller: false,
				Conclusion: "shared note",
				Execution: &model.InvestigationExecution{
					Summary:           &model.InvestigationExecutionSummary{TargetID: 3, Engine: "postgresql", Status: "success", RowCount: 2, RecordedAt: now},
					OwnerOnlyRedacted: true,
				},
			})
		case "/investigations/999":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"resource_not_found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	// get_service_investigation
	text, isErr := callToolText(t, cs, "get_service_investigation", map[string]any{"serviceId": 5, "deployment": "deploy-1"})
	if isErr {
		t.Fatalf("get_service_investigation failed: %s", text)
	}
	var svcOut serviceInvestigationOutput
	if err := json.Unmarshal([]byte(text), &svcOut); err != nil || svcOut.CaptureToken != "v1.signed.capture" || svcOut.ReviewPath != "/resources/5#service-investigation" {
		t.Fatalf("unexpected service investigation: %s err=%v", text, err)
	}

	// get_deployment_investigation
	text, isErr = callToolText(t, cs, "get_deployment_investigation", map[string]any{"resourceId": 3, "at": now.Format(time.RFC3339)})
	if isErr {
		t.Fatalf("get_deployment_investigation failed: %s", text)
	}
	var depOut deploymentInvestigationOutput
	if err := json.Unmarshal([]byte(text), &depOut); err != nil || len(depOut.Services) != 1 || depOut.ReviewPath != "/resources/3#deployment-investigation" {
		t.Fatalf("unexpected deployment investigation: %s err=%v", text, err)
	}
	if _, isErr := callToolText(t, cs, "get_deployment_investigation", map[string]any{"resourceId": 3, "at": "not-a-timestamp"}); !isErr {
		t.Fatal("expected error for invalid at timestamp")
	}

	// list_investigations (default visible + explicit personal + invalid scope)
	text, isErr = callToolText(t, cs, "list_investigations", map[string]any{})
	if isErr || !strings.Contains(text, `"id":101`) {
		t.Fatalf("list_investigations(visible) failed: %s", text)
	}
	text, isErr = callToolText(t, cs, "list_investigations", map[string]any{"scope": "personal"})
	if isErr || !strings.Contains(text, `"id":102`) {
		t.Fatalf("list_investigations(personal) failed: %s", text)
	}
	if _, isErr := callToolText(t, cs, "list_investigations", map[string]any{"scope": "shared"}); !isErr {
		t.Fatal("expected error for unsupported scope=shared")
	}

	// get_investigation preserves ownerOnlyRedacted and 404 isolation
	text, isErr = callToolText(t, cs, "get_investigation", map[string]any{"runId": 101})
	if isErr {
		t.Fatalf("get_investigation(101) failed: %s", text)
	}
	var runOut savedInvestigationOutput
	if err := json.Unmarshal([]byte(text), &runOut); err != nil || runOut.Execution == nil || !runOut.Execution.OwnerOnlyRedacted || runOut.Execution.ExecutionID != "" || runOut.ReviewPath != "/investigations/101" {
		t.Fatalf("unexpected get_investigation output: %s err=%v", text, err)
	}
	if msg, isErr := callToolText(t, cs, "get_investigation", map[string]any{"runId": 999}); !isErr || !strings.Contains(msg, "resource_not_found") {
		t.Fatalf("foreign personal run 404 = %q (isErr=%t)", msg, isErr)
	}

	// Scope denial cleanly names investigations:read across all 4 read tools.
	deny = true
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"get_service_investigation", map[string]any{"serviceId": 5}},
		{"get_deployment_investigation", map[string]any{"resourceId": 3}},
		{"list_investigations", map[string]any{}},
		{"get_investigation", map[string]any{"runId": 101}},
	} {
		msg, isErr := callToolText(t, cs, tc.tool, tc.args)
		if !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "investigations:read") {
			t.Fatalf("%s 403 = %q (isErr=%t)", tc.tool, msg, isErr)
		}
	}

	deny = false
	rateLimited = true
	if msg, isErr := callToolText(t, cs, "list_investigations", map[string]any{}); !isErr || !strings.Contains(msg, "query_rate_limited") {
		t.Fatalf("429 = %q (isErr=%t)", msg, isErr)
	}
}

func TestSaveInvestigationDraftTool(t *testing.T) {
	const token = "chmp_draft_fixture"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var posts atomic.Int32
	var lastRawBody map[string]any
	var lastReq model.SaveInvestigationRequest
	mode := "ok"

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/resources/5/investigations" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var raw map[string]any
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		lastRawBody = raw
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &lastReq)

		switch mode {
		case "ok":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 77, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: lastReq.Conclusion, Evidence: *lastReq.Evidence, CapturedAt: now,
			})
		case "shared_response":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 78, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityShared,
				OwnedByCaller: true, Conclusion: lastReq.Conclusion, CapturedAt: now,
			})
		case "scope_denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied"}`))
		case "rate_limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"query_rate_limited"}`))
		case "504":
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte("gateway timeout"))
		case "short_body":
			w.Header().Set("Content-Length", "256")
			_, _ = w.Write([]byte(`{"id":77`))
			w.(http.Flusher).Flush()
		}
	}))
	defer fixture.Close()

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	evidenceArg := map[string]any{
		"service":       map[string]any{"serviceId": 5, "name": "Order API"},
		"environmentId": 1,
		"windowStart":   now.Add(-24 * time.Hour).Format(time.RFC3339),
		"windowEnd":     now.Format(time.RFC3339),
		"deployments": []map[string]any{{
			"eventId": "deploy-1", "serviceId": 5, "environmentId": 1,
			"deployedAt": now.Add(-5 * time.Minute).Format(time.RFC3339),
			"sourceUrl":  "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
		}},
		"selected": map[string]any{
			"eventId": "deploy-1", "serviceId": 5, "environmentId": 1,
			"deployedAt": now.Add(-5 * time.Minute).Format(time.RFC3339),
			"sourceUrl":  "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
		},
		"dependencies":        []any{},
		"topologyTruncated":   false,
		"deploymentTruncated": false,
		"captureToken":        "v1.signed.capture",
		"reviewPath":          "/resources/5#service-investigation",
	}

	// Happy path: accepts echoed reviewPath, strips it before POST, forces visibility="personal".
	text, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{
		"serviceId":   5,
		"conclusion":  "Latency rose after deploy-1; holding as personal draft.",
		"evidence":    evidenceArg,
		"executionId": "42",
	})
	if isErr {
		t.Fatalf("save_investigation_draft failed: %s", text)
	}
	if lastReq.Visibility != model.InvestigationVisibilityPersonal || lastReq.Deployment != "deploy-1" || lastReq.CaptureToken != "v1.signed.capture" || lastReq.ExecutionID != "42" {
		t.Fatalf("unexpected posted draft request: %+v", lastReq)
	}
	if evMap, ok := lastRawBody["evidence"].(map[string]any); ok {
		if _, leaked := evMap["reviewPath"]; leaked {
			t.Fatal("reviewPath must not be forwarded inside backend evidence payload")
		}
	}
	var out savedInvestigationOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.ID != 77 || out.Visibility != "personal" || out.ReviewPath != "/investigations/77" {
		t.Fatalf("unexpected saved draft output: %s err=%v", text, err)
	}

	// Attempting to pass visibility="shared" is rejected before reaching backend.
	before := posts.Load()
	if _, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{
		"serviceId":  5,
		"conclusion": "try shared",
		"visibility": "shared",
		"evidence":   evidenceArg,
	}); !isErr || posts.Load() != before {
		t.Fatalf("visibility parameter must be rejected locally without posting (posts delta=%d)", posts.Load()-before)
	}

	// Local validation checks.
	for _, bad := range []map[string]any{
		{"serviceId": 0, "conclusion": "ok", "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "   ", "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": strings.Repeat("x", 2001), "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "leaked " + token, "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "ok", "evidence": evidenceArg, "executionId": "0"},
		{"serviceId": 5, "conclusion": "ok", "evidence": evidenceArg, "executionId": "01"},
		{"serviceId": 5, "conclusion": "ok", "evidence": evidenceArg, "executionId": "abc"},
		{"serviceId": 6, "conclusion": "mismatched serviceId", "evidence": evidenceArg},
	} {
		before := posts.Load()
		if _, isErr := callToolText(t, cs, "save_investigation_draft", bad); !isErr || posts.Load() != before {
			t.Fatalf("expected local rejection for %v", bad)
		}
	}

	// Never retries on 504 or interrupted body; reports unconfirmed outcome.
	for _, m := range []string{"504", "short_body"} {
		mode = m
		before := posts.Load()
		msg, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{
			"serviceId":  5,
			"conclusion": "draft note",
			"evidence":   evidenceArg,
		})
		if !isErr || !strings.Contains(msg, "investigation draft outcome unconfirmed; no retry was submitted") || posts.Load()-before != 1 {
			t.Fatalf("mode %s got %q (isErr=%t posts=%d)", m, msg, isErr, posts.Load()-before)
		}
	}

	// 403 scope error cleanly names investigations:draft; 429 surfaces query_rate_limited.
	mode = "scope_denied"
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "investigations:draft") {
		t.Fatalf("draft 403 = %q (isErr=%t)", msg, isErr)
	}
	mode = "rate_limited"
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}); !isErr || !strings.Contains(msg, "query_rate_limited") {
		t.Fatalf("draft 429 = %q (isErr=%t)", msg, isErr)
	}
	// Fail-closed if backend unexpectedly reports non-personal visibility.
	mode = "shared_response"
	if _, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}); !isErr {
		t.Fatal("expected fail-closed error on non-personal response")
	}

	// Context cancellation also aborts without retry.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "save_investigation_draft", Arguments: map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}}); err == nil {
		t.Fatal("expected canceled call error")
	}
}
