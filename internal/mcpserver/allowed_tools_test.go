package mcpserver

import (
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestNewFullServerWithOptionsAllowedTools(t *testing.T) {
	up, err := NewUpstream("https://console.example.invalid", "chmp_allowed_tools_test", false)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("empty AllowedTools registers all 14 tools", func(t *testing.T) {
		srv, err := NewFullServerWithOptions(up, ServerOptions{})
		if err != nil {
			t.Fatalf("NewFullServerWithOptions empty: %v", err)
		}
		cs := connectInMemory(t, srv)
		listed, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Tools) != 14 {
			t.Fatalf("expected 14 tools, got %d", len(listed.Tools))
		}
	})

	t.Run("AllowedTools restricts registered tools and hides excluded tools", func(t *testing.T) {
		srv, err := NewFullServerWithOptions(up, ServerOptions{
			AllowedTools: []string{"list_targets", "describe_table", "explain_query", "get_pg_lock_evidence"},
		})
		if err != nil {
			t.Fatalf("NewFullServerWithOptions restricted: %v", err)
		}
		cs := connectInMemory(t, srv)
		listed, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(listed.Tools))
		for _, tool := range listed.Tools {
			got = append(got, tool.Name)
		}
		slices.Sort(got)
		want := []string{"describe_table", "explain_query", "get_pg_lock_evidence", "list_targets"}
		if !slices.Equal(got, want) {
			t.Fatalf("registered tools = %v, want %v", got, want)
		}

		// Calling an excluded tool fails closed.
		if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "run_readonly_query",
			Arguments: map[string]any{"targetId": 1, "statement": "SELECT 1"},
		}); err == nil {
			t.Fatal("expected excluded tool run_readonly_query to fail closed")
		}
		if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "save_investigation_draft",
			Arguments: map[string]any{},
		}); err == nil {
			t.Fatal("expected excluded tool save_investigation_draft to fail closed")
		}
	})

	t.Run("unknown or empty tool names fail closed", func(t *testing.T) {
		for _, bad := range [][]string{
			{"nonexistent_tool"},
			{"list_targets", "list_query_targets"},
			{""},
			{"   "},
		} {
			if _, err := NewFullServerWithOptions(up, ServerOptions{AllowedTools: bad}); err == nil {
				t.Errorf("NewFullServerWithOptions(%v) expected error, got nil", bad)
			}
		}
	})
}

func TestParseAllowedToolsEnv(t *testing.T) {
	got, err := ParseAllowedToolsEnv("")
	if err != nil || len(got) != 0 {
		t.Fatalf("empty env = (%v, %v), want (nil, nil)", got, err)
	}
	got, err = ParseAllowedToolsEnv("  list_targets, describe_table , list_targets ")
	if err != nil {
		t.Fatalf("valid env error: %v", err)
	}
	if !slices.Equal(got, []string{"list_targets", "describe_table"}) {
		t.Fatalf("parsed tools = %v", got)
	}

	for _, bad := range []string{
		"list_targets,bogus_tool",
		"list_targets,",
		",list_targets",
		"list_targets,,describe_table",
	} {
		if _, err := ParseAllowedToolsEnv(bad); err == nil {
			t.Errorf("ParseAllowedToolsEnv(%q) expected fail-closed error, got nil", bad)
		}
	}

	// Ensure RunStdio honors CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1 for numeric loopback only.
	t.Run("NewUpstream enforces numeric loopback for insecure HTTP", func(t *testing.T) {
		if _, err := NewUpstream("http://127.0.0.1:8080", "chmp_ok", false); err == nil {
			t.Fatal("expected http loopback to fail without allow flag")
		}
		if _, err := NewUpstream("http://127.0.0.1:8080", "chmp_ok", true); err != nil {
			t.Fatalf("expected numeric http loopback to succeed with allow flag, got: %v", err)
		}
		if _, err := NewUpstream("http://localhost:8080", "chmp_ok", true); err == nil || !strings.Contains(err.Error(), "HTTPS") {
			t.Fatalf("expected http://localhost to fail closed even with allow flag, got: %v", err)
		}
	})
}
