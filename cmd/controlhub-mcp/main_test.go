package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/mcpserver"
)

func TestFullMCPServerIdentityAndToolSurface(t *testing.T) {
	up, err := newUpstream("https://console.example.invalid", "chmp_fullstack_entry", false)
	if err != nil {
		t.Fatal(err)
	}
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	ss, err := newServer(up).Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "entry-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	if info := cs.InitializeResult().ServerInfo; info.Name != "controlhub" || info.Version != "1.0.0" {
		t.Fatalf("unexpected server info: %+v", info)
	}
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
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
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestControlHubMCPAllowedToolsEnvFilteringAndFailClosed(t *testing.T) {
	up, err := newUpstream("https://console.example.invalid", "chmp_fullstack_entry", false)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := newServerWithEnv(up, "list_targets,describe_table,explain_query,get_pg_lock_evidence")
	if err != nil {
		t.Fatalf("newServerWithEnv valid: %v", err)
	}
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "entry-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"describe_table", "explain_query", "get_pg_lock_evidence", "list_targets"}
	if !slices.Equal(names, want) {
		t.Fatalf("filtered tools = %v, want %v", names, want)
	}

	// Unknown tool name fails closed at startup.
	if _, err := newServerWithEnv(up, "list_targets,unknown_tool"); err == nil {
		t.Fatal("expected unknown tool in CONTROLHUB_MCP_ALLOWED_TOOLS to fail closed")
	}

	t.Setenv("CONTROLHUB_MCP_ALLOWED_TOOLS", "bogus_tool")
	if err := runWithIO(nil, func(k string) string {
		if k == "CONTROLHUB_MCP_ALLOWED_TOOLS" {
			return "bogus_tool"
		}
		return ""
	}, &bytes.Buffer{}, &bytes.Buffer{}, mcpserver.RunStdio); err == nil {
		t.Fatal("expected runWithIO to fail closed on invalid CONTROLHUB_MCP_ALLOWED_TOOLS")
	}
}

func TestControlHubMCPRunWithIOFlagsAndCapabilities(t *testing.T) {
	// 1. --print-capabilities prints valid JSON and exits 0 without needing credentials.
	var stdout, stderr bytes.Buffer
	if err := runWithIO([]string{"--print-capabilities"}, func(string) string { return "" }, &stdout, &stderr, func(func(*mcpserver.Upstream) *mcp.Server) error {
		t.Fatal("serve callback must not be invoked for --print-capabilities")
		return nil
	}); err != nil {
		t.Fatalf("--print-capabilities failed: %v", err)
	}
	var caps struct {
		SupportsAllowedTools bool `json:"supportsAllowedTools"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &caps); err != nil || !caps.SupportsAllowedTools {
		t.Fatalf("unexpected --print-capabilities output: %q (err=%v)", stdout.String(), err)
	}

	// 2. --allowed-tools overrides env and wires exact filtered tool surface via production run callback.
	up, err := newUpstream("https://console.example.invalid", "chmp_flag_test", false)
	if err != nil {
		t.Fatal(err)
	}
	var built *mcp.Server
	err = runWithIO(
		[]string{"--allowed-tools=list_targets,describe_table"},
		func(k string) string {
			if k == "CONTROLHUB_MCP_ALLOWED_TOOLS" {
				return "run_readonly_query"
			}
			return ""
		},
		&bytes.Buffer{},
		&bytes.Buffer{},
		func(build func(*mcpserver.Upstream) *mcp.Server) error {
			built = build(up)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("runWithIO --allowed-tools: %v", err)
	}
	serverPipe, clientPipe := mcp.NewInMemoryTransports()
	ss, err := built.Connect(t.Context(), serverPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "flag-client", Version: "1"}, nil).Connect(t.Context(), clientPipe, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"describe_table", "list_targets"}) {
		t.Fatalf("--allowed-tools registered %v, want [describe_table list_targets]", names)
	}

	// 3. Empty or unknown --allowed-tools fails closed.
	for _, badArgs := range [][]string{
		{"--allowed-tools="},
		{"--allowed-tools=unknown_tool"},
		{"extra-positional"},
	} {
		if err := runWithIO(badArgs, func(string) string { return "" }, &bytes.Buffer{}, &bytes.Buffer{}, func(func(*mcpserver.Upstream) *mcp.Server) error {
			t.Fatalf("serve must not run for bad args %v", badArgs)
			return nil
		}); err == nil {
			t.Errorf("expected error for args %v", badArgs)
		}
	}
}
