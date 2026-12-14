package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

func TestV110Wave3GovernedMCPToolsRoundTrip(t *testing.T) {
	var hitPaths []string
	var draftPostCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.Method+" "+r.URL.RequestURI())
		if got := r.Header.Get("Authorization"); got != "Bearer chmp_test.secret" {
			http.Error(w, `{"error":"unauthorized","message":"missing bearer"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/mcp/capabilities":
			_ = json.NewEncoder(w).Encode(model.BuildMCPCapabilities(88, "agent-personal", 7, []model.MachineScope{
				model.MachineScopeSQLChangeDraft,
				model.MachineScopeQueryAccessRequest,
			}))
		case r.Method == http.MethodPost && r.URL.Path == "/changes/sql-lint":
			_ = json.NewEncoder(w).Encode(model.SQLLintResponse{
				Engine: "mysql", SQLSHA256: strings.Repeat("a", 64), StatementCount: 1,
				RiskLevel: model.ChangeRiskLow, Findings: []model.SQLPrecheckFinding{},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/changes/sql-draft":
			draftPostCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ChangeSQLDraftCreateResponse{
				Change: model.ChangeRequest{
					ID: 501, ChangeKey: "CHG-2026-000501", Title: "Add index",
					Status: model.ChangeStatusDraft, ExecutionKind: model.ChangeExecutionKindManagedSQL,
				},
				Precheck: model.ChangeSQLPrecheck{
					ID: 601, ChangeRequestID: 501, Engine: "mysql", SQLSHA256: strings.Repeat("a", 64),
					StatementCount: 1, RiskLevel: model.ChangeRiskLow, LiveCheckStatus: model.LiveCheckStatusNotRequested,
				},
				ReviewPath: "/changes/501",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/changes/501/sql-prechecks":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.ChangeSQLPrecheck{
				ID: 602, ChangeRequestID: 501, Engine: "mysql", SQLSHA256: strings.Repeat("a", 64),
				StatementCount: 1, RiskLevel: model.ChangeRiskLow, LiveCheckStatus: model.LiveCheckStatusSucceeded,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/query/schema-diff":
			_ = json.NewEncoder(w).Encode(model.SchemaDiffResponse{
				ContractVersion: "v1.10.0-schema-diff-1", EngineFamily: "mysql", VisibilityFiltered: true,
				DiffSHA256: strings.Repeat("b", 64), TableDiffs: []schemadiff.TableDiff{}, Statements: []schemadiff.SynthesizedStatement{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/query/disclosure-explain":
			_ = json.NewEncoder(w).Encode(model.DisclosureExplainResponse{
				TargetResourceID: 10, Engine: "mysql", DatabaseName: "orders_stg", TableName: "orders",
				VisibilityScope: model.DisclosureExplainVisibilityShareableOnly,
				DefaultPolicy:   model.DisclosureExplainDefaultPolicyBlocked,
				Columns: []model.DisclosureExplainColumn{
					{ColumnName: "id", Mode: "raw_copy_allowed", CopyAllowed: true, Reason: "explicit_policy"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/query-access-requests":
			_ = json.NewEncoder(w).Encode(model.QueryAccessRequestListResponse{
				Items: []model.QueryAccessRequest{{ID: 701, Kind: model.QueryAccessRequestKindTargetAccess, Status: model.QueryAccessRequestStatusPending}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/query-access-requests":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(model.QueryAccessRequest{
				ID: 702, Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 10,
				Status: model.QueryAccessRequestStatusPending, EffectiveStatus: model.QueryAccessRequestEffectiveStatusPending,
			})
		default:
			http.Error(w, `{"error":"not_found","message":"unexpected route"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	up, err := NewUpstream(srv.URL, "chmp_test.secret", true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	call := func(tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) error: %v", tool, err)
		}
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %+v", tool, res.Content)
		}
		return res
	}

	// Exercise all 8 new Wave 3 tools.
	call("get_mcp_capabilities", map[string]any{})
	call("lint_sql_change", map[string]any{"engine": "mysql", "sql": "ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"})
	draftRes := call("create_sql_change_draft", map[string]any{
		"targetResourceId": 10, "databaseName": "orders_stg", "engine": "mysql",
		"title": "Add index", "changeType": "database_ddl",
		"sql": "ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL",
	})
	if !strings.Contains(toolResultText(t, draftRes), `"/changes/501"`) {
		t.Fatalf("create_sql_change_draft output missing reviewPath: %s", toolResultText(t, draftRes))
	}
	if draftPostCount.Load() != 1 {
		t.Fatalf("expected strictly 1 POST (no retry on 201), got %d", draftPostCount.Load())
	}

	preRes := call("run_sql_change_precheck", map[string]any{
		"changeId": 501, "engine": "mysql", "sql": "ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL",
	})
	if !strings.Contains(toolResultText(t, preRes), `"/changes/501"`) {
		t.Fatalf("run_sql_change_precheck output missing reviewPath: %s", toolResultText(t, preRes))
	}

	diffRes := call("diff_database_schema", map[string]any{
		"sourceTargetId": 10, "sourceDatabase": "orders_stg",
		"targetTargetId": 11, "targetDatabase": "orders_dev",
	})
	if !strings.Contains(toolResultText(t, diffRes), `"visibilityFiltered":true`) {
		t.Fatalf("diff_database_schema output missing visibilityFiltered: %s", toolResultText(t, diffRes))
	}

	maskRes := call("explain_column_masking", map[string]any{
		"targetResourceId": 10, "databaseName": "orders_stg", "tableName": "orders",
	})
	if !strings.Contains(toolResultText(t, maskRes), `"shareable_only"`) {
		t.Fatalf("explain_column_masking output missing shareable_only: %s", toolResultText(t, maskRes))
	}

	listRes := call("list_my_query_access_requests", map[string]any{"status": "pending"})
	if !strings.Contains(toolResultText(t, listRes), `"id":701`) {
		t.Fatalf("list_my_query_access_requests output = %s", toolResultText(t, listRes))
	}

	reqRes := call("request_query_access", map[string]any{
		"targetResourceId": 10, "reason": "need staging query access", "requestedDurationMinutes": 60,
	})
	if !strings.Contains(toolResultText(t, reqRes), `"/query-access-requests"`) {
		t.Fatalf("request_query_access output = %s", toolResultText(t, reqRes))
	}

	// Verify AllowedTools subset filtering works cleanly with Wave 3 tools.
	subset, err := NewFullServerWithOptions(up, ServerOptions{
		AllowedTools: []string{"get_mcp_capabilities", "lint_sql_change", "create_sql_change_draft"},
	})
	if err != nil {
		t.Fatalf("NewFullServerWithOptions failed: %v", err)
	}
	subCS := connectInMemory(t, subset)
	listed, err := subCS.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var subNames []string
	for _, tool := range listed.Tools {
		subNames = append(subNames, tool.Name)
	}
	slices.Sort(subNames)
	if !slices.Equal(subNames, []string{"create_sql_change_draft", "get_mcp_capabilities", "lint_sql_change"}) {
		t.Fatalf("subset tools = %v", subNames)
	}

	// Verify controlhub-query-mcp remains strictly 5 tools.
	qCS := connectInMemory(t, NewQueryServer(up))
	qListed, err := qCS.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(qListed.Tools) != 5 {
		t.Fatalf("query server tool count = %d, want 5", len(qListed.Tools))
	}
}

func TestV110Wave3Regression_Incomplete201DraftReturnsUnconfirmedWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"change":{"id":501,"status":"draft"}}`))
	}))
	defer srv.Close()

	up, err := NewUpstream(srv.URL, "chmp_test.secret", true)
	if err != nil {
		t.Fatal(err)
	}
	cs := connectInMemory(t, NewFullServer(up))
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "create_sql_change_draft",
		Arguments: map[string]any{
			"targetResourceId": 10, "databaseName": "orders_stg", "engine": "mysql",
			"title": "Add index", "changeType": "database_ddl",
			"sql": "ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL",
		},
	})
	if err != nil {
		t.Fatalf("CallTool transport err: %v", err)
	}
	if !res.IsError || !strings.Contains(toolResultText(t, res), "outcome unconfirmed") {
		t.Fatalf("expected unconfirmed tool error, got isError=%v text=%s", res.IsError, toolResultText(t, res))
	}
	if hits.Load() != 1 {
		t.Fatalf("expected strictly 1 POST without retry, got %d", hits.Load())
	}
}

func toolResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}
