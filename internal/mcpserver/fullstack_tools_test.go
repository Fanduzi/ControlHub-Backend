package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/openapi"
	"github.com/fan/controlhub/internal/service"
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

func callToolText(t *testing.T, cs *mcp.ClientSession, name string, args any) (string, bool) {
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
	var mu sync.Mutex
	mode := "ok"
	lastQuery := ""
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
		mu.Lock()
		lastQuery = r.URL.RawQuery
		curMode := mode
		mu.Unlock()
		switch curMode {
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

	setMode := func(m string) {
		mu.Lock()
		mode = m
		mu.Unlock()
	}
	getLastQuery := func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastQuery
	}

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	setMode("ok")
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
	if q := getLastQuery(); q != "environmentId=2&page=1&pageSize=10&q=order&resourceType=service" {
		t.Fatalf("unexpected query string: %q", q)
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

	setMode("scope_denied")
	if msg, isErr := callToolText(t, cs, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "inventory:read") {
		t.Fatalf("403 scope error = %q (isErr=%t), want machine_scope_denied naming inventory:read", msg, isErr)
	}

	setMode("rate_limited")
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
		setMode(tc.m)
		msg, isErr := callToolText(t, cs, "list_resources", map[string]any{})
		if !isErr || !strings.Contains(msg, tc.want) || strings.Contains(msg, token) {
			t.Fatalf("mode %s got %q (isErr=%t), want %q", tc.m, msg, isErr, tc.want)
		}
	}
}

func TestGetResourceProfileTool(t *testing.T) {
	const token = "chmp_profile_fixture"
	var mu sync.Mutex
	profileStatus := http.StatusOK
	resourceStatus := http.StatusOK
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pStatus := profileStatus
		rStatus := resourceStatus
		mu.Unlock()
		switch r.URL.Path {
		case "/resources/15":
			if rStatus != http.StatusOK {
				w.WriteHeader(rStatus)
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
			if pStatus == http.StatusNotFound {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"resource_not_found"}`))
				return
			}
			if pStatus == http.StatusForbidden {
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
	mu.Lock()
	profileStatus = http.StatusNotFound
	mu.Unlock()
	text, isErr = callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15})
	if isErr {
		t.Fatalf("404 profile should degrade gracefully, got: %s", text)
	}
	var fallbackOut resourceProfileOutput
	if err := json.Unmarshal([]byte(text), &fallbackOut); err != nil || fallbackOut.Profile == nil || len(fallbackOut.Profile) != 0 || fallbackOut.ReviewPath != "/resources/15" {
		t.Fatalf("unexpected fallback profile output: %s err=%v", text, err)
	}

	// 403 on profile still fails closed and names inventory:read.
	mu.Lock()
	profileStatus = http.StatusForbidden
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "inventory:read") {
		t.Fatalf("profile 403 = %q (isErr=%t)", msg, isErr)
	}

	// 404 on resource itself fails.
	mu.Lock()
	resourceStatus = http.StatusNotFound
	mu.Unlock()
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
	var mu sync.Mutex
	lastPath := ""
	deny := false
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.RequestURI()
		isDenied := deny
		mu.Unlock()
		if isDenied {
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

	getLastPath := func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastPath
	}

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
	if got := getLastPath(); got != "/resources/5/topology?depth=3&direction=downstream&relationType=depends_on" {
		t.Fatalf("unexpected path: %q", got)
	}
	var out topologyOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || !out.Truncated || len(out.Nodes) != 1 || len(out.Edges) != 1 || len(out.Problems) != 1 || out.ReviewPath != "/topology?resourceId=5" {
		t.Fatalf("unexpected topology output: %s err=%v", text, err)
	}

	text, isErr = callToolText(t, cs, "traverse_topology", map[string]any{"environmentId": 2, "depth": 2})
	if isErr || getLastPath() != "/environments/2/topology?depth=2" {
		t.Fatalf("env topology failed: path=%q err=%t text=%s", getLastPath(), isErr, text)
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

	mu.Lock()
	deny = true
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "traverse_topology", map[string]any{"resourceId": 5}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "relations:read") {
		t.Fatalf("403 topology = %q (isErr=%t)", msg, isErr)
	}
}

func TestExplainQueryTool(t *testing.T) {
	const token = "chmp_explain_fixture"
	var calls atomic.Int32
	var mu sync.Mutex
	status := http.StatusOK
	errCode := ""
	var lastReq model.ExplainRequest
	var lastRawBody string

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/query-targets/9/explain" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req model.ExplainRequest
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		lastReq = req
		lastRawBody = string(raw)
		curStatus := status
		curCode := errCode
		mu.Unlock()
		if curStatus != http.StatusOK {
			w.WriteHeader(curStatus)
			if curCode != "" {
				_, _ = w.Write([]byte(`{"error":"` + curCode + `"}`))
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

	getLast := func() (model.ExplainRequest, string) {
		mu.Lock()
		defer mu.Unlock()
		return lastReq, lastRawBody
	}

	up, err := NewUpstream(fixture.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	// PostgreSQL explain forwards both database and schema verbatim.
	text, isErr := callToolText(t, cs, "explain_query", map[string]any{
		"targetId":  9,
		"statement": "SELECT id FROM orders",
		"database":  "orders",
		"schema":    "billing",
	})
	if isErr {
		t.Fatalf("explain_query(pg) failed: %s", text)
	}
	gotReq, gotRaw := getLast()
	if gotReq.Statement != "SELECT id FROM orders" || gotReq.Database != "orders" || gotReq.Schema != "billing" || gotReq.Pagination != nil {
		t.Fatalf("unexpected PG explain request: %+v raw=%s", gotReq, gotRaw)
	}
	var out explainQueryOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.TargetResourceID != 9 || len(out.Nodes) != 1 || len(out.Risks) != 1 || out.ReviewPath != "/query?targetId=9" {
		t.Fatalf("unexpected explain output: %s err=%v", text, err)
	}

	// ClickHouse explain forwards generation, maxRows, and pagination{page, pageSize}.
	text, isErr = callToolText(t, cs, "explain_query", map[string]any{
		"targetId":             9,
		"statement":            "SELECT status FROM events",
		"clickHouseGeneration": fixtureGeneration,
		"maxRows":              100,
		"page":                 2,
		"pageSize":             25,
	})
	if isErr {
		t.Fatalf("explain_query(clickhouse) failed: %s", text)
	}
	gotReq, gotRaw = getLast()
	if gotReq.ClickHouseGeneration != fixtureGeneration || gotReq.MaxRows != 100 || gotReq.Pagination == nil || gotReq.Pagination.Page != 2 || gotReq.Pagination.PageSize != 25 {
		t.Fatalf("unexpected ClickHouse explain request: %+v raw=%s", gotReq, gotRaw)
	}

	// Local validation boundaries.
	for _, bad := range []map[string]any{
		{"targetId": 0, "statement": "SELECT 1"},
		{"targetId": 9, "statement": "   "},
		{"targetId": 9, "statement": strings.Repeat("a", maxExplainStatementBytes+1)},
		{"targetId": 9, "statement": "SELECT '" + token + "'"},
		{"targetId": 9, "statement": "SELECT 1", "schema": "billing"},
		{"targetId": 9, "statement": "SELECT 1", "clickHouseGeneration": "short"},
		{"targetId": 9, "statement": "SELECT 1", "database": "orders", "clickHouseGeneration": fixtureGeneration},
		{"targetId": 9, "statement": "SELECT 1", "database": "orders", "schema": "app", "page": 1, "pageSize": 10},
		{"targetId": 9, "statement": "SELECT 1", "page": 1, "pageSize": 13},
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
		mu.Lock()
		status, errCode = tc.status, tc.code
		mu.Unlock()
		msg, isErr := callToolText(t, cs, "explain_query", map[string]any{"targetId": 9, "statement": "SELECT 1"})
		if !isErr || !strings.Contains(msg, tc.want) || calls.Load()-before != 1 {
			t.Fatalf("explain status=%d code=%s got %q (isErr=%t calls=%d)", tc.status, tc.code, msg, isErr, calls.Load()-before)
		}
	}
}

func TestInvestigationReadTools(t *testing.T) {
	const token = "chmp_inv_read_fixture"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	deny := false
	rateLimited := false
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isDenied := deny
		isRateLimited := rateLimited
		mu.Unlock()
		if isDenied {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied"}`))
			return
		}
		if isRateLimited {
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

	text, isErr := callToolText(t, cs, "get_service_investigation", map[string]any{"serviceId": 5, "deployment": "deploy-1"})
	if isErr {
		t.Fatalf("get_service_investigation failed: %s", text)
	}
	var svcOut serviceInvestigationOutput
	if err := json.Unmarshal([]byte(text), &svcOut); err != nil || svcOut.CaptureToken != "v1.signed.capture" || svcOut.ReviewPath != "/resources/5#service-investigation" {
		t.Fatalf("unexpected service investigation: %s err=%v", text, err)
	}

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

	mu.Lock()
	deny = true
	mu.Unlock()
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

	mu.Lock()
	deny = false
	rateLimited = true
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "list_investigations", map[string]any{}); !isErr || !strings.Contains(msg, "query_rate_limited") {
		t.Fatalf("429 = %q (isErr=%t)", msg, isErr)
	}
}

func TestSaveInvestigationDraftTool(t *testing.T) {
	const token = "chmp_draft_fixture"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var posts atomic.Int32
	var mu sync.Mutex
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
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var parsed model.SaveInvestigationRequest
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &parsed)

		mu.Lock()
		lastRawBody = raw
		lastReq = parsed
		curMode := mode
		mu.Unlock()

		switch curMode {
		case "ok":
			var exec *model.InvestigationExecution
			if parsed.ExecutionID != "" {
				exec = &model.InvestigationExecution{ExecutionID: parsed.ExecutionID}
			}
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 77, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, Execution: exec, CapturedAt: now,
			})
		case "omitted_owner_flag":
			evBytes, _ := json.Marshal(parsed.Evidence)
			_, _ = fmt.Fprintf(w, `{"id":79,"serviceId":5,"environmentId":1,"visibility":"personal","conclusion":%q,"evidence":%s,"capturedAt":"%s"}`, parsed.Conclusion, evBytes, now.Format(time.RFC3339))
		case "null_owner_flag":
			evBytes, _ := json.Marshal(parsed.Evidence)
			_, _ = fmt.Fprintf(w, `{"id":79,"serviceId":5,"environmentId":1,"visibility":"personal","ownedByCaller":null,"conclusion":%q,"evidence":%s,"capturedAt":"%s"}`, parsed.Conclusion, evBytes, now.Format(time.RFC3339))
		case "shared_response":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 78, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityShared,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "zero_id":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 0, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "missing_env":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 80, ServiceID: 5, EnvironmentID: 0, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "zero_captured_at":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 81, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence,
			})
		case "wrong_evidence_service":
			badEv := *parsed.Evidence
			badEv.Service.ServiceID = 999
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 82, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: badEv, CapturedAt: now,
			})
		case "not_owned_by_caller":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 83, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: false, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "mismatched_conclusion":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 84, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: "different conclusion", Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "mismatched_evidence_env":
			badEv := *parsed.Evidence
			badEv.EnvironmentID = 99
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 85, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: badEv, CapturedAt: now,
			})
		case "mismatched_selected_event":
			badEv := *parsed.Evidence
			sel := *badEv.Selected
			sel.EventID = "other-deploy"
			badEv.Selected = &sel
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 86, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: badEv, CapturedAt: now,
			})
		case "unexpected_execution_attached":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 87, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence,
				Execution: &model.InvestigationExecution{ExecutionID: "42"}, CapturedAt: now,
			})
		case "missing_execution_attachment":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 88, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "mismatched_execution_id":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 89, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence,
				Execution: &model.InvestigationExecution{ExecutionID: "99"}, CapturedAt: now,
			})
		case "4xx_html":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("<html><body>400 Bad Gateway Proxy Error</body></html>"))
		case "4xx_malformed":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":`))
		case "4xx_trailing":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied","message":"denied"}{"extra":1}`))
		case "4xx_oversized":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"` + strings.Repeat("x", maxErrorResponseBytes+64) + `"}`))
		case "4xx_missing_message":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed"}`))
		case "4xx_unknown_code":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"not_in_openapi_enum","message":"unknown"}`))
		case "4xx_invalid_details_type":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":["not","an","object"]}`))
		case "4xx_null_details":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":null}`))
		case "4xx_null_detail_value":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":{"field":null}}`))
		case "4xx_duplicate_null_details":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":null,"details":{}}`))
		case "4xx_duplicate_null_detail_key":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":{"field":null,"field":"ok"}}`))
		case "4xx_case_variant_details":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"bad","details":null,"Details":{}}`))
		case "mismatched_top_env":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 91, ServiceID: 5, EnvironmentID: 2, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: parsed.Conclusion, Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "padded_conclusion":
			_ = json.NewEncoder(w).Encode(model.SavedInvestigationRun{
				ID: 90, ServiceID: 5, EnvironmentID: 1, Visibility: model.InvestigationVisibilityPersonal,
				OwnedByCaller: true, Conclusion: "  " + parsed.Conclusion + "  ", Evidence: *parsed.Evidence, CapturedAt: now,
			})
		case "4xx_token_leak_duplicate":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"validation_failed","message":"\u0063` + token[1:] + `","message":"safe"}`))
		case "scope_denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"machine_scope_denied","message":"machine credential scope is not permitted"}`))
		case "rate_limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"query_rate_limited","message":"personal query window exhausted"}`))
		case "504":
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte("gateway timeout"))
		case "short_body":
			w.Header().Set("Content-Length", "256")
			_, _ = w.Write([]byte(`{"id":77`))
			w.(http.Flusher).Flush()
		case "malformed":
			_, _ = w.Write([]byte(`{"id":`))
		case "malformed_literal_token":
			_, _ = w.Write([]byte(`{"id":77,"note":"` + token))
		case "trailing":
			_, _ = w.Write([]byte(`{"id":77,"serviceId":5,"environmentId":1,"visibility":"personal","ownedByCaller":true,"conclusion":"draft note","evidence":{"service":{"serviceId":5,"name":"Order API"},"environmentId":1,"windowStart":"2026-12-04T12:00:00Z","windowEnd":"2026-12-05T12:00:00Z","deployments":[],"selected":{"eventId":"deploy-1","serviceId":5,"environmentId":1,"deployedAt":"2026-12-05T11:55:00Z","sourceUrl":"https://github.com/Fanduzi/ControlHub-Backend/commit/` + strings.Repeat("a", 40) + `"},"dependencies":[],"topologyTruncated":false,"deploymentTruncated":false},"capturedAt":"2026-12-05T12:00:00Z"}{"extra":1}`))
		case "oversized":
			_, _ = w.Write([]byte(`{"conclusion":"` + strings.Repeat("a", maxResponseBytes+16) + `"}`))
		}
	}))
	defer fixture.Close()

	setMode := func(m string) {
		mu.Lock()
		mode = m
		mu.Unlock()
	}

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
	mu.Lock()
	gotReq := lastReq
	gotRaw := lastRawBody
	mu.Unlock()
	if gotReq.Visibility != model.InvestigationVisibilityPersonal || gotReq.Deployment != "deploy-1" || gotReq.CaptureToken != "v1.signed.capture" || gotReq.ExecutionID != "42" {
		t.Fatalf("unexpected posted draft request: %+v", gotReq)
	}
	if evMap, ok := gotRaw["evidence"].(map[string]any); ok {
		if _, leaked := evMap["reviewPath"]; leaked {
			t.Fatal("reviewPath must not be forwarded inside backend evidence payload")
		}
	}
	var out savedInvestigationOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.ID != 77 || out.Visibility != "personal" || out.ReviewPath != "/investigations/77" {
		t.Fatalf("unexpected saved draft output: %s err=%v", text, err)
	}

	// Attempting to pass visibility="shared" is rejected locally without posting.
	before := posts.Load()
	if _, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{
		"serviceId":  5,
		"conclusion": "try shared",
		"visibility": "shared",
		"evidence":   evidenceArg,
	}); !isErr || posts.Load() != before {
		t.Fatalf("visibility parameter must be rejected locally without posting (posts delta=%d)", posts.Load()-before)
	}

	noEnvEvidence := map[string]any{}
	for k, v := range evidenceArg {
		noEnvEvidence[k] = v
	}
	noEnvEvidence["environmentId"] = 0

	// Local validation checks.
	for _, bad := range []map[string]any{
		{"serviceId": 0, "conclusion": "ok", "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "   ", "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": strings.Repeat("x", 2001), "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "leaked " + token, "evidence": evidenceArg},
		{"serviceId": 5, "conclusion": "ok", "evidence": noEnvEvidence},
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

	// EVERY post-submit ambiguity (5xx, malformed/trailing/oversized/missing-message/
	// unknown-code/token-leaking 4xx, interrupted body, oversized/malformed/trailing 200,
	// omitted/null/false ownedByCaller, mismatched conclusion/env/selected/execution)
	// MUST preserve unconfirmed-outcome signal, leak zero token, and submit exactly 1 POST.
	for _, tc := range []struct {
		mode        string
		executionID string
	}{
		{"504", ""},
		{"short_body", ""},
		{"oversized", ""},
		{"malformed", ""},
		{"malformed_literal_token", ""},
		{"trailing", ""},
		{"4xx_html", ""},
		{"4xx_malformed", ""},
		{"4xx_trailing", ""},
		{"4xx_oversized", ""},
		{"4xx_missing_message", ""},
		{"4xx_unknown_code", ""},
		{"4xx_invalid_details_type", ""},
		{"4xx_null_details", ""},
		{"4xx_null_detail_value", ""},
		{"4xx_duplicate_null_details", ""},
		{"4xx_duplicate_null_detail_key", ""},
		{"4xx_case_variant_details", ""},
		{"4xx_token_leak_duplicate", ""},
		{"shared_response", ""},
		{"zero_id", ""},
		{"missing_env", ""},
		{"mismatched_top_env", ""},
		{"zero_captured_at", ""},
		{"wrong_evidence_service", ""},
		{"omitted_owner_flag", ""},
		{"null_owner_flag", ""},
		{"not_owned_by_caller", ""},
		{"mismatched_conclusion", ""},
		{"padded_conclusion", ""},
		{"mismatched_evidence_env", ""},
		{"mismatched_selected_event", ""},
		{"unexpected_execution_attached", ""},
		{"missing_execution_attachment", "42"},
		{"mismatched_execution_id", "42"},
	} {
		setMode(tc.mode)
		before := posts.Load()
		args := map[string]any{
			"serviceId":  5,
			"conclusion": "draft note",
			"evidence":   evidenceArg,
		}
		if tc.executionID != "" {
			args["executionId"] = tc.executionID
		}
		msg, isErr := callToolText(t, cs, "save_investigation_draft", args)
		if !isErr || !strings.Contains(msg, "investigation draft outcome unconfirmed; no retry was submitted") || strings.Contains(msg, token) || posts.Load()-before != 1 {
			t.Fatalf("mode %s got %q (isErr=%t posts=%d)", tc.mode, msg, isErr, posts.Load()-before)
		}
	}

	// 403 scope error cleanly names investigations:draft; 429 surfaces query_rate_limited.
	setMode("scope_denied")
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}); !isErr || !strings.Contains(msg, "machine_scope_denied") || !strings.Contains(msg, "investigations:draft") {
		t.Fatalf("draft 403 = %q (isErr=%t)", msg, isErr)
	}
	setMode("rate_limited")
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}); !isErr || !strings.Contains(msg, "query_rate_limited") {
		t.Fatalf("draft 429 = %q (isErr=%t)", msg, isErr)
	}

	// Context cancellation also aborts without retry.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "save_investigation_draft", Arguments: map[string]any{"serviceId": 5, "conclusion": "draft", "evidence": evidenceArg}}); err == nil {
		t.Fatal("expected canceled call error")
	}
}

// TestEscapedTokenLeakFailClosed pins the P1 security boundary: JSON unicode
// escapes like \u0063hmp_... inside nested metadata, JSON map keys, query result
// cells, or outgoing draft evidence must fail closed and never emit the token.
func TestEscapedTokenLeakFailClosed(t *testing.T) {
	const token = "chmp_escaped_secret"
	escapedToken := `\u0063` + token[1:]

	var mu sync.Mutex
	profileBody := ""
	listBody := ""
	executeBody := ""
	var draftPosts atomic.Int32

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		pBody, lBody, eBody := profileBody, listBody, executeBody
		mu.Unlock()
		switch r.URL.Path {
		case "/resources":
			_, _ = w.Write([]byte(lBody))
		case "/resources/15":
			_, _ = w.Write([]byte(`{"resource":{"id":15,"resourceType":"service","resourceSubtype":"api","name":"api","displayName":"API","environmentId":1,"ownerId":1,"lifecycleStatus":"running","healthStatus":"healthy","healthFreshness":"fresh","origin":"manual","aliases":[],"externalIdentifiers":[],"labels":{},"createdAt":"2026-12-05T00:00:00Z","updatedAt":"2026-12-05T00:00:00Z"}}`))
		case "/resources/15/profile":
			_, _ = w.Write([]byte(pBody))
		case "/query-targets":
			_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
		case "/query-targets/7/execute":
			_, _ = w.Write([]byte(eBody))
		case "/resources/5/investigations":
			draftPosts.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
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

	// 1. Escaped token inside nested resource metadata value.
	mu.Lock()
	listBody = `{"items":[{"id":15,"resourceType":"service","resourceSubtype":"api","name":"api","displayName":"note ` + escapedToken + `","environmentId":1,"ownerId":1,"lifecycleStatus":"running","healthStatus":"healthy","healthFreshness":"fresh","origin":"manual","aliases":[],"externalIdentifiers":[],"labels":{},"createdAt":"2026-12-05T00:00:00Z","updatedAt":"2026-12-05T00:00:00Z"}],"pageInfo":{"page":1,"pageSize":20,"totalItems":1,"totalPages":1,"hasNextPage":false,"hasPreviousPage":false}}`
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("escaped nested metadata leak not blocked: isErr=%t msg=%q", isErr, msg)
	}

	// 2. Escaped token inside a JSON map key in typed profile.
	mu.Lock()
	profileBody = `{"resourceId":15,"resourceType":"service","resourceSubtype":"api","profile":{"` + escapedToken + `":"value"}}`
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("escaped JSON map key leak not blocked: isErr=%t msg=%q", isErr, msg)
	}

	// 3. Escaped token inside a query result cell.
	mu.Lock()
	executeBody = `{"executionId":91,"targetResourceId":7,"engine":"mysql","status":"success","columns":[{"name":"note","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[["` + escapedToken + `"]],"rowCount":1,"truncated":false,"cellTruncated":[[false]]}`
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "run_readonly_query", map[string]any{"targetId": 7, "statement": "SELECT note FROM orders"}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("escaped query result cell leak not blocked: isErr=%t msg=%q", isErr, msg)
	}

	// 4. Escaped token inside outgoing save_investigation_draft evidence fails before POST.
	rawArgs := json.RawMessage(`{"serviceId":5,"conclusion":"ok","evidence":{"service":{"serviceId":5,"name":"` + escapedToken + `"},"environmentId":1,"windowStart":"2026-12-04T12:00:00Z","windowEnd":"2026-12-05T12:00:00Z","deployments":[],"selected":{"eventId":"d1","serviceId":5,"environmentId":1,"deployedAt":"2026-12-05T11:55:00Z","sourceUrl":"https://github.com/Fanduzi/ControlHub-Backend/commit/` + strings.Repeat("a", 40) + `"},"dependencies":[],"topologyTruncated":false,"deploymentTruncated":false,"captureToken":"v1.tok"}}`)
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", rawArgs); !isErr || draftPosts.Load() != 0 || strings.Contains(msg, token) {
		t.Fatalf("escaped outgoing evidence leak not blocked: isErr=%t posts=%d msg=%q", isErr, draftPosts.Load(), msg)
	}

	// 5. Duplicate JSON member hiding an escaped token in an earlier key MUST NOT
	// be overwritten or dropped on either outgoing evidence OR incoming upstream replies.
	dupOutgoingArgs := json.RawMessage(`{"serviceId":5,"conclusion":"ok","evidence":{"service":{"serviceId":5,"name":"` + escapedToken + `","name":"safe"},"environmentId":1,"windowStart":"2026-12-04T12:00:00Z","windowEnd":"2026-12-05T12:00:00Z","deployments":[],"selected":{"eventId":"d1","serviceId":5,"environmentId":1,"deployedAt":"2026-12-05T11:55:00Z","sourceUrl":"https://github.com/Fanduzi/ControlHub-Backend/commit/` + strings.Repeat("a", 40) + `"},"dependencies":[],"topologyTruncated":false,"deploymentTruncated":false,"captureToken":"v1.tok"}}`)
	if msg, isErr := callToolText(t, cs, "save_investigation_draft", dupOutgoingArgs); !isErr || draftPosts.Load() != 0 || strings.Contains(msg, token) {
		t.Fatalf("duplicate-key escaped outgoing evidence leak not blocked: isErr=%t posts=%d msg=%q", isErr, draftPosts.Load(), msg)
	}
	mu.Lock()
	profileBody = `{"resourceId":15,"resourceType":"service","resourceSubtype":"api","profile":{"a":"` + escapedToken + `","a":"safe"}}`
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "get_resource_profile", map[string]any{"resourceId": 15}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("duplicate-key escaped upstream profile leak not blocked: isErr=%t msg=%q", isErr, msg)
	}
	mu.Lock()
	listBody = `{"items":[{"id":15,"resourceType":"service","resourceSubtype":"api","name":"api","displayName":"` + escapedToken + `","displayName":"safe","environmentId":1,"ownerId":1,"lifecycleStatus":"running","healthStatus":"healthy","healthFreshness":"fresh","origin":"manual","aliases":[],"externalIdentifiers":[],"labels":{},"createdAt":"2026-12-05T00:00:00Z","updatedAt":"2026-12-05T00:00:00Z"}],"pageInfo":{"page":1,"pageSize":20,"totalItems":1,"totalPages":1,"hasNextPage":false,"hasPreviousPage":false}}`
	mu.Unlock()
	if msg, isErr := callToolText(t, cs, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("duplicate-key escaped upstream list leak not blocked: isErr=%t msg=%q", isErr, msg)
	}
	// 6. Read-tool 4xx duplicate-key escaped token leak fails closed with unsafe upstream response.
	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"resource_not_found","message":"` + escapedToken + `","message":"safe"}`))
	}))
	defer errServer.Close()
	errUp, err := NewUpstream(errServer.URL, token, true)
	if err != nil {
		t.Fatal(err)
	}
	errCS := connectInMemory(t, NewFullServer(errUp))
	if msg, isErr := callToolText(t, errCS, "list_resources", map[string]any{}); !isErr || !strings.Contains(msg, "unsafe upstream response") || strings.Contains(msg, token) {
		t.Fatalf("read-tool 4xx duplicate escaped token leak not blocked: isErr=%t msg=%q", isErr, msg)
	}
}

func TestKnownControlledErrorCodesMatchOpenAPI(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}
	errSchema := doc.Components.Schemas["ErrorResponse"]
	if errSchema == nil || errSchema.Value == nil {
		t.Fatal("ErrorResponse schema missing from OpenAPI")
	}
	codeProp := errSchema.Value.Properties["error"]
	if codeProp == nil || codeProp.Value == nil {
		t.Fatal("ErrorResponse.error property missing from OpenAPI")
	}
	openapiSet := make(map[string]struct{}, len(codeProp.Value.Enum))
	for _, raw := range codeProp.Value.Enum {
		code, ok := raw.(string)
		if !ok {
			t.Fatalf("non-string enum value %#v", raw)
		}
		openapiSet[code] = struct{}{}
		if !isKnownControlledErrorCode(code) {
			t.Errorf("OpenAPI ErrorResponse code %q missing from knownControlledErrorCodes", code)
		}
	}
	for code := range knownControlledErrorCodes {
		if _, ok := openapiSet[code]; !ok {
			t.Errorf("knownControlledErrorCodes contains %q which is not in OpenAPI ErrorResponse.error enum", code)
		}
	}
}

// TestRunQueryUnconfirmedOutcomesAndStrictSQL pins P2 findings #1, #2, and #5:
// once POST /execute is submitted, malformed/unknown/missing-message/token-leaking 4xx,
// oversized/malformed/trailing/unknown-field/inconsistent 200 responses all return the
// unconfirmed-outcome error with exactly 1 POST sent and zero token leakage.
func TestRunQueryUnconfirmedOutcomesAndStrictSQL(t *testing.T) {
	const token = "chmp_unconfirmed_sql"
	escapedToken := `\u0063` + token[1:]
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"504 gateway timeout", http.StatusGatewayTimeout, "gateway timeout"},
		{"400 HTML gateway error", http.StatusBadRequest, "<html>400 Bad Request</html>"},
		{"400 malformed JSON", http.StatusBadRequest, `{"error":`},
		{"403 trailing JSON on error", http.StatusForbidden, `{"error":"machine_scope_denied","message":"denied"}{"trailing":1}`},
		{"400 oversized error body", http.StatusBadRequest, `{"error":"validation_failed","message":"` + strings.Repeat("a", maxErrorResponseBytes+64) + `"}`},
		{"400 missing message", http.StatusBadRequest, `{"error":"validation_failed"}`},
		{"400 unknown code outside OpenAPI enum", http.StatusBadRequest, `{"error":"not_in_openapi_enum","message":"unknown"}`},
		{"400 non-controlled code", http.StatusBadRequest, `{"error":"Not A Code!","message":"bad"}`},
		{"400 duplicate key escaped token leak", http.StatusBadRequest, `{"error":"validation_failed","message":"` + escapedToken + `","message":"safe"}`},
		{"oversized 200 body", http.StatusOK, `{"executionId":1,"rows":[["` + strings.Repeat("a", maxResponseBytes+16) + `"]]}`},
		{"malformed 200 JSON", http.StatusOK, `{"executionId":1,"rows":[`},
		{"malformed 200 JSON containing literal token preserves unconfirmed", http.StatusOK, `{"executionId":1,"rows":[["` + token + `"`},
		{"malformed 200 JSON containing escaped token preserves unconfirmed", http.StatusOK, `{"executionId":1,"rows":[["` + escapedToken + `"`},
		{"trailing JSON after valid SQL reply", http.StatusOK, `{"executionId":91,"targetResourceId":7,"engine":"mysql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":1,"truncated":false,"cellTruncated":[[false]]}{"trailing":true}`},
		{"unknown field on SQL reply in full server", http.StatusOK, `{"executionId":91,"targetResourceId":7,"engine":"mysql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":1,"truncated":false,"cellTruncated":[[false]],"unexpectedExtra":"blocked"}`},
		{"inconsistent targetResourceId", http.StatusOK, `{"executionId":91,"targetResourceId":999,"engine":"mysql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":1,"truncated":false,"cellTruncated":[[false]]}`},
		{"rowCount mismatch", http.StatusOK, `{"executionId":91,"targetResourceId":7,"engine":"mysql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":2,"truncated":false,"cellTruncated":[[false]]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
					return
				}
				posts.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer fixture.Close()

			up, err := NewUpstream(fixture.URL, token, true)
			if err != nil {
				t.Fatal(err)
			}
			cs := connectInMemory(t, NewFullServer(up))
			msg, isErr := callToolText(t, cs, "run_readonly_query", map[string]any{"targetId": 7, "statement": "SELECT id FROM orders"})
			if !isErr || !strings.Contains(msg, "query outcome unconfirmed; no retry was submitted") || strings.Contains(msg, token) || posts.Load() != 1 {
				t.Fatalf("got isErr=%t msg=%q posts=%d, want unconfirmed error, no token, and 1 POST", isErr, msg, posts.Load())
			}
		})
	}
}

type bigIDFixedClock struct{ now time.Time }

func (c bigIDFixedClock) Now() time.Time { return c.now }

type bigIDTopoRepo struct {
	service *model.Resource
	dep     *model.Resource
	rel     model.ResourceRelation
}

func (r *bigIDTopoRepo) GetResourceContext(_ context.Context, id uint64) (*model.Resource, error) {
	if id == r.service.ID {
		return r.service, nil
	}
	if id == r.dep.ID {
		return r.dep, nil
	}
	return nil, service.ErrResourceNotFound
}

func (r *bigIDTopoRepo) GetResourcesByIDsContext(_ context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	out := map[uint64]*model.Resource{}
	for _, id := range ids {
		if id == r.service.ID {
			out[id] = r.service
		}
		if id == r.dep.ID {
			out[id] = r.dep
		}
	}
	return out, nil
}

func (r *bigIDTopoRepo) ListTopologyRelationsByResourceIDs(_ context.Context, _ []uint64, _ model.TopologyDirection, _ model.RelationType, _ int) ([]model.ResourceRelation, error) {
	return []model.ResourceRelation{r.rel}, nil
}

func (r *bigIDTopoRepo) ListTopologyCandidates(_ context.Context, _ uint64, _ int) ([]model.Resource, error) {
	return []model.Resource{*r.service, *r.dep}, nil
}

type bigIDDeploymentRepo struct {
	receipt model.DeploymentReceipt
}

func (r *bigIDDeploymentRepo) RecordDeployment(_ context.Context, _ service.DeploymentActor, rec model.DeploymentReceipt, _ time.Time) (model.DeploymentReceipt, error) {
	return rec, nil
}

func (r *bigIDDeploymentRepo) IsDeploymentEnvironment(_ context.Context, envID uint64) (bool, error) {
	return envID == r.receipt.EnvironmentID, nil
}

func (r *bigIDDeploymentRepo) DeploymentServiceEvidence(_ context.Context, ids []uint64) (map[uint64]model.DeploymentServiceEvidence, error) {
	out := make(map[uint64]model.DeploymentServiceEvidence, len(ids))
	for _, id := range ids {
		out[id] = model.DeploymentServiceEvidence{Owner: "Platform"}
	}
	return out, nil
}

func (r *bigIDDeploymentRepo) ListDeployments(_ context.Context, _ uint64, _ []uint64, _, _ time.Time, _ int) ([]model.DeploymentReceipt, error) {
	return []model.DeploymentReceipt{r.receipt}, nil
}

type bigIDRunRepo struct {
	mu   sync.Mutex
	runs map[uint64]model.SavedInvestigationRun
}

func (r *bigIDRunRepo) InsertInvestigationRun(_ context.Context, _ uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run.ID = 9007199254740997
	run.CapturedAt = now
	r.runs[run.ID] = run
	return run, nil
}

func (r *bigIDRunRepo) ListInvestigationRuns(_ context.Context, _ uint64, _ int) ([]model.SavedInvestigationRun, error) {
	return nil, nil
}

func (r *bigIDRunRepo) GetInvestigationRun(_ context.Context, _ uint64, id uint64) (model.SavedInvestigationRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[id], nil
}

// TestLargeUint64PrecisionAndSignedEvidenceRoundTrip pins P2 finding #4:
// uint64 values above 2^53 (9007199254740993) must survive MCP tool calls
// without float64 rounding, including the signed get_service_investigation ->
// save_investigation_draft HMAC capture-token verification round-trip.
func TestLargeUint64PrecisionAndSignedEvidenceRoundTrip(t *testing.T) {
	const (
		bigServiceID uint64 = 9007199254740993 // 2^53 + 1
		bigEnvID     uint64 = 9007199254740995 // 2^53 + 3
		bigDepID     uint64 = 9007199254740999 // 2^53 + 7
		bigRunID     uint64 = 9007199254740997 // 2^53 + 5
		token               = "chmp_uint64_precision"
	)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	svcRes := &model.Resource{
		ID: bigServiceID, ResourceType: model.ResourceTypeService, ResourceSubtype: "api",
		Name: "big-api", DisplayName: "Big API", EnvironmentID: bigEnvID, OwnerID: 1,
		LifecycleStatus: "running", HealthStatus: "healthy", HealthFreshness: model.HealthFreshnessFresh,
		Origin: model.ResourceOriginManual, Labels: map[string]string{}, Aliases: []string{}, ExternalIdentifiers: []model.ResourceExternalIdentifier{},
	}
	depRes := &model.Resource{
		ID: bigDepID, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "postgresql",
		Name: "big-db", DisplayName: "Big DB", EnvironmentID: bigEnvID, OwnerID: 1,
		LifecycleStatus: "running", HealthStatus: "healthy", HealthFreshness: model.HealthFreshnessFresh,
		Origin: model.ResourceOriginManual, Labels: map[string]string{}, Aliases: []string{}, ExternalIdentifiers: []model.ResourceExternalIdentifier{},
	}
	receipt := model.DeploymentReceipt{
		EventID:       "deploy-big-1",
		ServiceID:     bigServiceID,
		EnvironmentID: bigEnvID,
		DeployedAt:    now.Add(-5 * time.Minute),
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("e", 40),
	}
	topo := service.NewTopologyService(&bigIDTopoRepo{
		service: svcRes,
		dep:     depRes,
		rel: model.ResourceRelation{
			ID: 1, FromResourceID: bigServiceID, ToResourceID: bigDepID,
			RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-time.Hour),
		},
	})
	runRepo := &bigIDRunRepo{runs: map[uint64]model.SavedInvestigationRun{}}
	deployments := service.NewDeploymentService(&bigIDDeploymentRepo{receipt: receipt}, topo, bigIDFixedClock{now: now}).
		WithCaptureKey([]byte("big-uint64-hmac-key")).
		WithInvestigationRuns(runRepo)

	var mu sync.Mutex
	var seenPaths []string
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case fmt.Sprintf("/resources/%d", bigServiceID):
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": svcRes})
		case fmt.Sprintf("/resources/%d/profile", bigServiceID):
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID: bigServiceID, ResourceType: model.ResourceTypeService, ResourceSubtype: "api",
				Profile: map[string]any{"systemName": "big-orders"},
			})
		case fmt.Sprintf("/resources/%d/service-investigation", bigServiceID):
			inv, err := deployments.InvestigateService(r.Context(), bigServiceID, r.URL.Query().Get("deployment"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"validation_failed"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(inv)
		case fmt.Sprintf("/resources/%d/investigations", bigServiceID):
			var req model.SaveInvestigationRequest
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"validation_failed"}`))
				return
			}
			saved, err := deployments.SaveInvestigation(r.Context(), 7, bigServiceID, req)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"validation_failed"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(saved)
		case fmt.Sprintf("/investigations/%d", bigRunID):
			run, err := deployments.GetInvestigation(r.Context(), 7, bigRunID)
			if err != nil || run.ID == 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"resource_not_found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(run)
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

	// 1. Exact uint64 > 2^53 lookup on get_resource_profile.
	profText, isErr := callToolText(t, cs, "get_resource_profile", json.RawMessage(fmt.Sprintf(`{"resourceId":%d}`, bigServiceID)))
	if isErr || !strings.Contains(profText, fmt.Sprintf(`"id":%d`, bigServiceID)) || !strings.Contains(profText, fmt.Sprintf(`"/resources/%d"`, bigServiceID)) {
		t.Fatalf("get_resource_profile lost uint64 precision: isErr=%t text=%s", isErr, profText)
	}

	// 2. Signed get_service_investigation -> save_investigation_draft round-trip with real HMAC verification!
	invText, isErr := callToolText(t, cs, "get_service_investigation", json.RawMessage(fmt.Sprintf(`{"serviceId":%d,"deployment":"deploy-big-1"}`, bigServiceID)))
	if isErr || !strings.Contains(invText, fmt.Sprintf(`"serviceId":%d`, bigServiceID)) || !strings.Contains(invText, fmt.Sprintf(`"environmentId":%d`, bigEnvID)) || !strings.Contains(invText, fmt.Sprintf(`"resourceId":%d`, bigDepID)) {
		t.Fatalf("get_service_investigation lost uint64 precision: isErr=%t text=%s", isErr, invText)
	}

	saveArgs := json.RawMessage(fmt.Sprintf(`{"serviceId":%d,"conclusion":"Big uint64 HMAC verified","evidence":%s}`, bigServiceID, invText))
	savedText, isErr := callToolText(t, cs, "save_investigation_draft", saveArgs)
	if isErr || !strings.Contains(savedText, fmt.Sprintf(`"id":%d`, bigRunID)) || !strings.Contains(savedText, fmt.Sprintf(`"/investigations/%d"`, bigRunID)) {
		t.Fatalf("save_investigation_draft failed HMAC or lost uint64 precision: isErr=%t text=%s", isErr, savedText)
	}

	// 3. Exact uint64 > 2^53 lookup on get_investigation.
	getText, isErr := callToolText(t, cs, "get_investigation", json.RawMessage(fmt.Sprintf(`{"runId":%d}`, bigRunID)))
	if isErr || !strings.Contains(getText, fmt.Sprintf(`"id":%d`, bigRunID)) || !strings.Contains(getText, fmt.Sprintf(`"serviceId":%d`, bigServiceID)) {
		t.Fatalf("get_investigation lost uint64 precision: isErr=%t text=%s", isErr, getText)
	}

	mu.Lock()
	paths := append([]string(nil), seenPaths...)
	mu.Unlock()
	for _, want := range []string{
		fmt.Sprintf("GET /resources/%d", bigServiceID),
		fmt.Sprintf("GET /resources/%d/profile", bigServiceID),
		fmt.Sprintf("GET /resources/%d/service-investigation", bigServiceID),
		fmt.Sprintf("POST /resources/%d/investigations", bigServiceID),
		fmt.Sprintf("GET /investigations/%d", bigRunID),
	} {
		if !slices.Contains(paths, want) {
			t.Fatalf("backend never received exact uint64 path %q; seen=%v", want, paths)
		}
	}
}
