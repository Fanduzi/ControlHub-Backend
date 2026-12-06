package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const fixtureGeneration = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func snapshotFixture() string { return "cGF5bG9hZA." + strings.Repeat("A", 43) }

func TestOriginAndErrorBoundary(t *testing.T) {
	const secret = "chmp_unit_fixture"
	for _, tc := range []struct {
		origin      string
		fixture, ok bool
	}{
		{"https://console.example.invalid", false, true},
		{"http://127.0.0.1:1234", true, true},
		{"http://127.0.0.1:1234", false, false},
		{"http://example.invalid", true, false},
		{"https://example.invalid/subpath", false, false},
		{"https://user@example.invalid", false, false},
		{"https://example.invalid/?next=elsewhere", false, false},
	} {
		_, err := NewUpstream(tc.origin, secret, tc.fixture)
		if (err == nil) != tc.ok {
			t.Errorf("unexpected origin decision for %s", tc.origin)
		}
	}

	// Reject ASCII whitespace, Unicode whitespace, control characters, and invalid UTF-8 in token.
	for _, badToken := range []string{
		"chmp_null\x00byte",
		"chmp_vtab\vchar",
		"chmp_nbsp\u00a0char",
		"chmp_del\x7fchar",
		"chmp_space char",
		"chmp_tab\tchar",
		"chmp_cr\rchar",
		"chmp_lf\nchar",
		"chmp_\xffinvalidutf8",
	} {
		if _, err := NewUpstream("https://console.example.invalid", badToken, false); err == nil {
			t.Errorf("expected rejection for token %q", badToken)
		}
	}

	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetCalls.Add(1) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	up, err := NewUpstream(origin.URL, secret, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := up.queryClient().targets(t.Context(), 1, 0, ""); err == nil || targetCalls.Load() != 0 {
		t.Fatal("request followed an upstream redirect")
	}
	if strings.Contains(decodeHTTPError(403, strings.NewReader(`{"error":"unknown","message":"`+secret+`"}`), model.MachineScopeGovernedSelect, true, false, secret, nil).Error(), secret) {
		t.Fatal("error leaked credential from message")
	}
	if strings.Contains(decodeHTTPError(403, strings.NewReader(`{"error":"`+secret+`"}`), model.MachineScopeGovernedSelect, true, false, secret, nil).Error(), secret) {
		t.Fatal("error leaked credential from error code")
	}
	if strings.Contains(decodeHTTPError(403, strings.NewReader(`{"error":"\u0063hmp_unit_fixture"}`), model.MachineScopeGovernedSelect, true, false, secret, nil).Error(), secret) {
		t.Fatal("error leaked unicode-escaped credential from error code")
	}
	// Trailing JSON tokens on an error payload must be rejected (no controlled code echoed).
	if got := decodeHTTPError(400, strings.NewReader(`{"error":"validation_failed"}{"trailing":1}`), model.MachineScopeGovernedSelect, true, false, secret, nil).Error(); got != "ControlHub request refused (HTTP 400)" {
		t.Fatalf("trailing error JSON got %q, want generic HTTP 400 refusal", got)
	}
	// Legacy query server keeps exact pre-M13 machine_scope_denied text without scope suffix.
	if got := decodeHTTPError(403, strings.NewReader(`{"error":"machine_scope_denied"}`), model.MachineScopeGovernedSelect, false, true, secret, nil).Error(); got != "machine_scope_denied" {
		t.Fatalf("legacy query error = %q, want exact machine_scope_denied", got)
	}
	// Full server appends the required scope hint cleanly.
	if got := decodeHTTPError(403, strings.NewReader(`{"error":"machine_scope_denied"}`), model.MachineScopeInventoryRead, true, false, secret, nil).Error(); got != `machine_scope_denied: personal token requires scope "inventory:read"` {
		t.Fatalf("full server scope error = %q", got)
	}
}

func TestCanceledToolCallAbortsSingleUpstreamRequest(t *testing.T) {
	started, aborted := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-r.Context().Done():
			close(aborted)
		case <-time.After(6 * time.Second):
		}
	}))
	defer h.Close()
	up, err := NewUpstream(h.URL, "chmp_test_cancel", true)
	if err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	ss, err := NewQueryServer(up).Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "cancel-client", Version: "1"}, nil).Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "run_readonly_query", Arguments: map[string]any{"targetId": 7, "statement": "SELECT 1"}})
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("query was not submitted")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("client cancellation did not return")
	}
	select {
	case <-aborted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request did not observe cancellation")
	}
	if calls.Load() != 1 {
		t.Fatal("query resubmitted after cancellation")
	}
}

func TestMCPToolContract(t *testing.T) {
	var mu sync.Mutex
	var posts int
	reply := `{"executionId":91,"targetResourceId":7,"engine":"mysql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[18446744073709551615]],"rowCount":1,"truncated":false,"cellTruncated":[[false]]}`
	personal := true
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer chmp_unit_fixture" {
			w.WriteHeader(401)
			return
		}
		mu.Lock()
		isPersonal := personal
		curReply := reply
		mu.Unlock()
		switch r.URL.Path {
		case "/query-targets":
			if !isPersonal {
				_, _ = w.Write([]byte(`{"items":[],"pageInfo":{"page":1}}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
		case "/query-targets/7/execute":
			mu.Lock()
			posts++
			mu.Unlock()
			var body struct {
				Key string `json:"clientExecutionId"`
				Max int    `json:"maxRows"`
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Key == "" || body.Max != 20 {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write([]byte(curReply))
		default:
			w.WriteHeader(404)
		}
	}))
	defer upstreamServer.Close()
	up, err := NewUpstream(upstreamServer.URL, "chmp_unit_fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serverSession, err := NewQueryServer(up).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 5 || tools.Tools[0].Name != "describe_table" || tools.Tools[1].Name != "get_pg_lock_evidence" || tools.Tools[2].Name != "list_targets" || tools.Tools[3].Name != "run_readonly_query" || tools.Tools[4].Name != "search_redis_keys" {
		t.Fatal("unexpected tool set")
	}
	call := func() (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: "run_readonly_query", Arguments: map[string]any{"targetId": 7, "statement": "SELECT id FROM orders"}})
	}
	answer, err := call()
	mu.Lock()
	gotPosts := posts
	mu.Unlock()
	if err != nil || answer.IsError || gotPosts != 1 || len(answer.Content) != 1 {
		t.Fatal("missing valid answer")
	}
	if !strings.Contains(answer.Content[0].(*mcp.TextContent).Text, "18446744073709551615") {
		t.Fatal("numeric precision lost")
	}
	mu.Lock()
	reply = strings.Replace(reply, "[[false]]", "[[null]]", 1)
	mu.Unlock()
	answer, err = call()
	mu.Lock()
	gotPosts = posts
	mu.Unlock()
	if err != nil || !answer.IsError || gotPosts != 2 {
		t.Fatal("missing disclosure flag was accepted")
	}
	mu.Lock()
	personal = false
	mu.Unlock()
	answer, err = call()
	mu.Lock()
	gotPosts = posts
	mu.Unlock()
	if err != nil || !answer.IsError || gotPosts != 2 {
		t.Fatal("service-principal target projection reached execute")
	}
}

func TestCrossEngineTargetDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "approved redis and mongo names",
			body: `{"items":[` +
				`{"resourceId":7,"displayName":"Cache","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"order:101"}],"redisSearchPrefixes":["order:"]},` +
				`{"resourceId":8,"displayName":"Ledger","engine":"mongodb","mongoPaging":true,"schemaPreview":[{"kind":"mongo_collection","name":"orders"},{"kind":"mongo_field","name":"status","parent":"orders"}]},` +
				`{"resourceId":9,"displayName":"Events","engine":"clickhouse","clickHouseGeneration":"` + fixtureGeneration + `","schemaPreview":[{"kind":"clickhouse_table","name":"events"}]}]}`,
		},
		{name: "unknown engine", body: `{"items":[{"resourceId":7,"displayName":"Odd","engine":"oracle"}]}`, wantErr: true},
		{name: "credential in a name", body: `{"items":[{"resourceId":7,"displayName":"Cache","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"chmp_cross_engine_fixture:order"}]}]}`, wantErr: true},
		{name: "unicode escaped credential in a name", body: `{"items":[{"resourceId":7,"displayName":"Cache","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"\u0063hmp_cross_engine_fixture:order"}]}]}`, wantErr: true},
		{name: "malformed generation", body: `{"items":[{"resourceId":9,"displayName":"Events","engine":"clickhouse","clickHouseGeneration":"nope"}]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer fixture.Close()
			up, err := NewUpstream(fixture.URL, "chmp_cross_engine_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = up.queryClient().targets(t.Context(), 1, 0, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("targets() error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}

func TestDescribeTableUsesExactMachineRead(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/query-targets/7/personal-table-schema" || r.URL.Query().Get("table") != "order history" || r.URL.Query().Get("database") != "orders" {
			t.Error("metadata request did not preserve the selected identity")
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer chmp_test_fixture" {
			t.Error("metadata request skipped the personal token")
		}
		_ = json.NewEncoder(w).Encode(model.PersonalTableSchemaResponse{
			TargetID: 7, Engine: "postgresql", Database: "orders", Schema: "main",
			Tables: []model.PersonalSchemaTable{{Name: "order history", Columns: []model.PersonalSchemaColumn{{Name: "id", DataType: "bigint", Comment: "Order identifier"}}}},
		})
	}))
	defer remote.Close()
	up, err := NewUpstream(remote.URL, "chmp_test_fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	query := model.PersonalTableSchemaQuery{Database: "orders", Table: "order history"}
	rawOut, err := up.queryClient().describeTable(t.Context(), describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query})
	if err != nil {
		t.Fatalf("describeTable error: %v", err)
	}
	out := rawOut.(model.PersonalTableSchemaResponse)
	if !matchesTableSchema(describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query}, out) || out.Tables[0].Columns[0].Comment != "Order identifier" {
		t.Fatalf("wrong describe result: %+v", out)
	}
	out.Database = "another"
	if matchesTableSchema(describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query}, out) {
		t.Fatal("different database response accepted")
	}
}

func TestMCPRedisRejectsUnexpectedWireResults(t *testing.T) {
	const token = "chmp_redis_wire_fixture"
	const body = `{"executionId":1,"targetResourceId":7,"engine":"redis","status":"success","columns":[{"name":"value","copyAllowed":true,"displayMode":"raw_copy_allowed"}],"truncated":false,`
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"one value", `"rows":[["open"]],"rowCount":1,"cellTruncated":[[false]]`, true},
		{"extra value", `"rows":[["open"],["done"]],"rowCount":2,"cellTruncated":[[false],[false]]`, false},
		{"extra field", `"rows":[["open"]],"rowCount":1,"cellTruncated":[[false]],"private":"fixture"`, false},
		{"missing truncation evidence", `"rows":[["open"]],"rowCount":1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `{"items":[{"resourceId":7,"displayName":"Orders","engine":"redis","schemaPreview":[{"kind":"redis_key","name":"order:101"}]}]}`)
					return
				}
				fmt.Fprint(w, body+tc.fields+"}")
			}))
			defer server.Close()
			up, err := NewUpstream(server.URL, token, true)
			if err != nil {
				t.Fatal(err)
			}
			result, err := up.queryClient().runQuery(t.Context(), queryInput{TargetID: 7, Statement: "GET order:101"})
			if (err == nil && result != nil) != tc.valid {
				t.Fatalf("valid=%t: got %v", tc.valid, err)
			}
		})
	}
}

func TestExecuteInterruptedResponseBody(t *testing.T) {
	for _, mode := range []string{"short body", "body timeout"} {
		t.Run(mode, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Length", "256")
				_, _ = w.Write([]byte(`{"rows":[`))
				w.(http.Flusher).Flush()
				if mode == "body timeout" {
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			up, err := NewUpstream(server.URL, "chmp_body_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			result, err := up.queryClient().runQuery(ctx, queryInput{TargetID: 7, Statement: "SELECT id FROM orders"})
			if result != nil || err == nil || !strings.Contains(err.Error(), "query outcome unconfirmed; no retry was submitted") || posts.Load() != 1 {
				t.Fatalf("interrupted body: result present=%t error=%v POST count=%d", result != nil, err, posts.Load())
			}
		})
	}
}

func TestToolQueryBindsEachEngine(t *testing.T) {
	generation := fixtureGeneration
	for _, tc := range []struct {
		name    string
		in      queryInput
		target  model.PersonalQueryTarget
		want    func(model.QueryExecuteRequest) bool
		wantErr bool
	}{
		{
			name:    "clickhouse needs the listed generation",
			in:      queryInput{Statement: "SELECT status FROM events", ClickHouseGeneration: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			target:  model.PersonalQueryTarget{Engine: "clickhouse", ClickHouseGeneration: generation},
			wantErr: true,
		},
		{
			name:   "clickhouse accepts the listed generation",
			in:     queryInput{Statement: "SELECT status FROM events", ClickHouseGeneration: generation},
			target: model.PersonalQueryTarget{Engine: "clickhouse", ClickHouseGeneration: generation},
			want: func(r model.QueryExecuteRequest) bool {
				return r.ClickHouseGeneration == generation && r.ClientExecutionID == ""
			},
		},
		{
			name:    "mongo page two needs the first page snapshot",
			in:      queryInput{Statement: `db.orders.find({})`, Page: 2, PageSize: 2},
			target:  model.PersonalQueryTarget{Engine: "mongodb", MongoPaging: true},
			wantErr: true,
		},
		{
			name:   "mongo page two with snapshot",
			in:     queryInput{Statement: `db.orders.find({})`, Page: 2, PageSize: 10, MongoSnapshot: snapshotFixture()},
			target: model.PersonalQueryTarget{Engine: "mongodb", MongoPaging: true},
			want: func(r model.QueryExecuteRequest) bool {
				return r.Pagination != nil && r.Pagination.Page == 2 && r.Pagination.PageSize == 10 && r.MongoSnapshot != ""
			},
		},
		{
			name:   "redis is a single value",
			in:     queryInput{Statement: "GET order:101", MaxRows: 20},
			target: model.PersonalQueryTarget{Engine: "redis"},
			want:   func(r model.QueryExecuteRequest) bool { return r.MaxRows == 1 },
		},
		{
			name:   "sql keeps an attempt key",
			in:     queryInput{Statement: "SELECT id FROM orders"},
			target: model.PersonalQueryTarget{Engine: "mysql"},
			want:   func(r model.QueryExecuteRequest) bool { return r.ClientExecutionID != "" },
		},
		{
			name:    "page on a SQL target",
			in:      queryInput{Statement: "SELECT id FROM orders", Page: 1, PageSize: 10},
			target:  model.PersonalQueryTarget{Engine: "mysql"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := model.QueryExecuteRequest{Statement: tc.in.Statement, MaxRows: 20}
			err := bindToolQuery(&req, tc.in, tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("bindToolQuery error = %v, wantErr %t", err, tc.wantErr)
			}
			if err == nil && !tc.want(req) {
				t.Fatalf("bound request = %+v", req)
			}
		})
	}
}
