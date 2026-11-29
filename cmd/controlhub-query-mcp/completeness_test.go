package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPPostgresPageAndGatewayTimeout pins the two signals a client needs to
// tell "this is the whole answer" from "there is more" and from "the Execute
// may or may not have run". A page that reports hasNextPage but not truncated
// would look complete, and a 504 reported as a refusal would invite a retry
// that duplicates a query that already ran.
func TestMCPPostgresPageAndGatewayTimeout(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		gateway, next, limit bool
	}{
		{name: "more pages", next: true},
		{name: "complete page"},
		{name: "row budget reached", limit: true},
		{name: "gateway timeout", gateway: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"postgresql","connections":[{"database":"orders","defaultSchema":"app"}]}]}`))
					return
				}
				posts.Add(1)
				if tc.gateway {
					w.WriteHeader(http.StatusGatewayTimeout)
					w.Write([]byte("gateway timeout"))
					return
				}
				rows, flags := make([][]int, 50), make([][]bool, 50)
				for i := range rows {
					rows[i], flags[i] = []int{i + 1}, []bool{false}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"executionId": 91, "targetResourceId": 7, "engine": "postgresql", "status": "success",
					"columns": []map[string]any{{"name": "id", "displayMode": "raw_copy_allowed", "copyAllowed": true}},
					"rows":    rows, "rowCount": 50, "truncated": tc.limit, "cellTruncated": flags,
					"context":    map[string]string{"database": "orders", "schema": "app"},
					"pagination": map[string]any{"page": 1, "pageSize": 50, "hasNextPage": tc.next, "hasPreviousPage": false},
				})
			}))
			defer fixture.Close()
			up, err := newUpstream(fixture.URL, "chmp_protocol_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			serverPipe, clientPipe := mcp.NewInMemoryTransports()
			server, err := newServer(up).Connect(t.Context(), serverPipe, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			client, err := mcp.NewClient(&mcp.Implementation{Name: "acceptance", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "run_readonly_query",
				Arguments: map[string]any{"targetId": 7, "database": "orders", "statement": "SELECT id FROM app.orders", "maxRows": 100},
			})
			if err != nil || result == nil {
				t.Fatalf("tool call failed: %v", err)
			}
			var text strings.Builder
			for _, c := range result.Content {
				if body, ok := c.(*mcp.TextContent); ok {
					text.WriteString(body.Text)
				}
			}
			if posts.Load() != 1 {
				t.Fatalf("Execute submitted %d times, want exactly once", posts.Load())
			}
			if tc.gateway {
				if !result.IsError || !strings.Contains(text.String(), "outcome unconfirmed") || strings.Contains(text.String(), "refused") {
					t.Fatalf("gateway timeout must report an unknown outcome, got %q", text.String())
				}
				return
			}
			var page struct {
				Rows       [][]int `json:"rows"`
				Truncated  *bool   `json:"truncated"`
				Pagination *struct {
					HasNextPage *bool `json:"hasNextPage"`
				} `json:"pagination"`
			}
			if result.IsError || json.Unmarshal([]byte(text.String()), &page) != nil {
				t.Fatalf("unexpected answer %q", text.String())
			}
			if len(page.Rows) != 50 || page.Truncated == nil || page.Pagination == nil || page.Pagination.HasNextPage == nil {
				t.Fatalf("completeness signals missing from %q", text.String())
			}
			if *page.Pagination.HasNextPage != tc.next || *page.Truncated != (tc.next || tc.limit) {
				t.Fatalf("truncated=%v hasNextPage=%v for next=%v limit=%v", *page.Truncated, *page.Pagination.HasNextPage, tc.next, tc.limit)
			}
		})
	}
}

// Execute 5xx responses can follow a failed evidence commit; the response code
// alone cannot establish whether SQL ran or a terminal record exists.
func TestDocumentedErrorCodesStayRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{name: "conflict code on 409", status: http.StatusConflict, code: "execution_already_exists", want: "execution_already_exists"},
		{name: "claim conflict on 409", status: http.StatusConflict, code: "client_execution_id_conflict", want: "client_execution_id_conflict"},
		{name: "index refused on 422", status: http.StatusUnprocessableEntity, code: "query_index_required", want: "query_index_required"},
		{name: "evidence failure on 502", status: http.StatusBadGateway, code: "query_backend_error", want: "query outcome unconfirmed; no retry was submitted"},
		{name: "version refused on 400", status: http.StatusBadRequest, code: "pg_version_unsupported", want: "pg_version_unsupported"},
		{name: "page refused on 400", status: http.StatusBadRequest, code: "page_out_of_range", want: "page_out_of_range"},
		{name: "connection disabled on 403", status: http.StatusForbidden, code: "query_connection_disabled", want: "query_connection_disabled"},
		{name: "malformed code is not echoed", status: http.StatusBadRequest, code: "Not A Code!", want: "ControlHub request refused (HTTP 400)"},
		{name: "well-formed 4xx code is surfaced", status: http.StatusForbidden, code: "something_new", want: "something_new"},
		{name: "undocumented 5xx is unknown", status: http.StatusGatewayTimeout, code: "", want: "query outcome unconfirmed; no retry was submitted"},
		{name: "shaped gateway code on 504 is unknown", status: http.StatusGatewayTimeout, code: "gateway_timeout", want: "query outcome unconfirmed; no retry was submitted"},
		{name: "upstream unavailable is unknown", status: http.StatusServiceUnavailable, code: "upstream_unavailable", want: "query outcome unconfirmed; no retry was submitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
					return
				}
				posts.Add(1)
				w.WriteHeader(tc.status)
				if tc.code != "" {
					w.Write([]byte(`{"error":"` + tc.code + `"}`))
				}
			}))
			defer fixture.Close()
			up, err := newUpstream(fixture.URL, "chmp_error_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			serverPipe, clientPipe := mcp.NewInMemoryTransports()
			server, err := newServer(up).Connect(t.Context(), serverPipe, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			client, err := mcp.NewClient(&mcp.Implementation{Name: "refusal-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "run_readonly_query",
				Arguments: map[string]any{"targetId": 7, "statement": "SELECT id FROM orders"},
			})
			if err != nil || result == nil || !result.IsError {
				t.Fatalf("expected a tool error, got %v", err)
			}
			var text strings.Builder
			for _, c := range result.Content {
				if body, ok := c.(*mcp.TextContent); ok {
					text.WriteString(body.Text)
				}
			}
			if posts.Load() != 1 {
				t.Fatalf("Execute submitted %d times", posts.Load())
			}
			if !strings.Contains(text.String(), tc.want) {
				t.Fatalf("got %q, want it to contain %q", text.String(), tc.want)
			}
		})
	}
}

// TestPostgresPageWithoutPaginationIsRefused pins the fail-closed rule: an
// envelope that omits page metadata cannot show whether more rows exist, so it
// must never be presented as a complete answer.
func TestPostgresPageWithoutPaginationIsRefused(t *testing.T) {
	for _, pagination := range []string{"", `,"pagination":{"page":1,"pageSize":50,"hasPreviousPage":false}`, `,"pagination":{"page":1,"pageSize":50,"hasPreviousPage":false,"hasNextPage":null}`} {
		checkIncompletePGPage(t, pagination)
	}
}

func checkIncompletePGPage(t *testing.T, pagination string) {
	t.Helper()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"postgresql","connections":[{"database":"orders","defaultSchema":"app"}]}]}`))
			return
		}
		w.Write([]byte(`{"executionId":91,"targetResourceId":7,"engine":"postgresql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":1,"truncated":false,"cellTruncated":[[false]],"context":{"database":"orders","schema":"app"}` + pagination + `}`))
	}))
	defer fixture.Close()
	up, err := newUpstream(fixture.URL, "chmp_no_pagination", true)
	if err != nil {
		t.Fatal(err)
	}
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	server, err := newServer(up).Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "no-pagination", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "run_readonly_query",
		Arguments: map[string]any{"targetId": 7, "database": "orders", "statement": "SELECT id FROM app.orders"},
	})
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("a page without pagination must fail closed, got %v", err)
	}
}
