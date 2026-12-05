package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOriginAndServerIdentity(t *testing.T) {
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
		_, err := newUpstream(tc.origin, secret, tc.fixture)
		if (err == nil) != tc.ok {
			t.Errorf("unexpected origin decision for %s", tc.origin)
		}
	}
}

func TestLegacyQueryMCPWireCompatibility(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	denyTargets := false
	execMode := "mismatch"

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isDenied := denyTargets
		curExec := execMode
		mu.Unlock()
		switch r.URL.Path {
		case "/query-targets":
			if isDenied {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"machine_scope_denied","message":"denied"}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders PG","engine":"postgresql","connections":[{"database":"orders","defaultSchema":"app"}]}]}`))
		case "/query-targets/7/personal-table-schema":
			_, _ = w.Write([]byte(`{"targetId":7,"engine":"postgresql","database":"orders","schema":"app","tables":[{"name":"orders"}]}`))
		case "/query-targets/7/redis/keys":
			_, _ = w.Write([]byte(`{"keys":["order:1"],"truncated":false}`))
		case "/me/query-executions/42/lock-evidence":
			_, _ = w.Write([]byte(`{"executionId":"42","targetId":7,"status":"not_observed","recordedAt":"` + now.Format(time.RFC3339) + `"}`))
		case "/query-targets/7/execute":
			switch curExec {
			case "mismatch":
				// Echo wrong PostgreSQL schema so legacy query connection mismatch triggers.
				_, _ = w.Write([]byte(`{"executionId":91,"targetResourceId":7,"engine":"postgresql","status":"success","columns":[{"name":"id","displayMode":"raw_copy_allowed","copyAllowed":true}],"rows":[[1]],"rowCount":1,"truncated":false,"cellTruncated":[[false]],"context":{"database":"orders","schema":"wrong"},"pagination":{"page":1,"pageSize":20,"hasPreviousPage":false,"hasNextPage":false}}`))
			case "extra_error_fields":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"query_not_allowed","message":"blocked","requestId":"req-legacy-123"}`))
			case "padded_error_4k":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"query_not_allowed","message":"blocked"}` + strings.Repeat(" ", 4200)))
			case "malformed_200":
				_, _ = w.Write([]byte(`{"executionId":91,"rows":[`))
			case "malformed_200_escaped_token":
				_, _ = w.Write([]byte(`{"executionId":91,"note":"\u0063hmp_legacy_wire","rows":[`))
			case "oversized_200":
				_, _ = w.Write([]byte(`{"executionId":91,"rows":[["` + strings.Repeat("a", (1<<20)+16) + `"]]}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()

	up, err := newUpstream(fixture.URL, "chmp_legacy_wire", true)
	if err != nil {
		t.Fatal(err)
	}
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	ss, err := newServer(up).Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "legacy-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. Legacy read tools advertise OutputSchema (typed mcp.AddTool wire contract).
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, readTool := range []string{"list_targets", "describe_table", "search_redis_keys", "get_pg_lock_evidence"} {
		tool, ok := byName[readTool]
		if !ok || tool.OutputSchema == nil {
			t.Fatalf("legacy tool %s must advertise non-nil OutputSchema", readTool)
		}
	}
	if byName["run_readonly_query"].OutputSchema != nil {
		t.Fatal("legacy run_readonly_query must keep nil OutputSchema")
	}

	// 2. Legacy read tools populate StructuredContent.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"list_targets", map[string]any{}},
		{"describe_table", map[string]any{"targetId": 7, "database": "orders"}},
		{"search_redis_keys", map[string]any{"targetId": 7, "prefix": "order:"}},
		{"get_pg_lock_evidence", map[string]any{"executionId": "42"}},
	} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || res == nil || res.IsError || res.StructuredContent == nil {
			t.Fatalf("legacy %s did not return StructuredContent: res=%+v err=%v", tc.name, res, err)
		}
	}

	// 3. Legacy SQL execute preserves exact pre-M13 errors (mismatch, extra error fields, malformed/oversized 200).
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"mismatch", "query connection mismatch"},
		{"extra_error_fields", "query_not_allowed"},
		{"padded_error_4k", "query_not_allowed"},
		{"malformed_200", "unexpected ControlHub response contract"},
		{"malformed_200_escaped_token", "unexpected ControlHub response contract"},
		{"oversized_200", "incomplete or oversized ControlHub response"},
	} {
		mu.Lock()
		execMode = tc.mode
		mu.Unlock()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "run_readonly_query",
			Arguments: map[string]any{"targetId": 7, "database": "orders", "statement": "SELECT id FROM orders"},
		})
		if err != nil || res == nil || !res.IsError || len(res.Content) != 1 {
			t.Fatalf("mode %s expected error, got res=%+v err=%v", tc.mode, res, err)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != tc.want {
			t.Fatalf("mode %s error = %q, want exact %q", tc.mode, got, tc.want)
		}
	}

	// 4. Legacy machine_scope_denied preserves exact pre-M13 wording.
	mu.Lock()
	denyTargets = true
	mu.Unlock()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_targets", Arguments: map[string]any{}})
	if err != nil || res == nil || !res.IsError || len(res.Content) != 1 {
		t.Fatalf("expected tool error, got res=%+v err=%v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "machine_scope_denied" {
		t.Fatalf("legacy controlhub-query-mcp error = %q, want exact %q", got, "machine_scope_denied")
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
	up, err := newUpstream(h.URL, "chmp_test_cancel", true)
	if err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	ss, err := newServer(up).Connect(t.Context(), a, nil)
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
	up, err := newUpstream(upstreamServer.URL, "chmp_unit_fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serverSession, err := newServer(up).Connect(ctx, serverTransport, nil)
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
	if info := session.InitializeResult().ServerInfo; info.Name != "controlhub-query" || info.Version != "1.0.0" {
		t.Fatalf("unexpected server info: %+v", info)
	}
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
