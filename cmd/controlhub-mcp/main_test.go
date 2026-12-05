package main

import (
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
	if err := run(); err == nil {
		t.Fatal("expected run() to fail closed on invalid CONTROLHUB_MCP_ALLOWED_TOOLS")
	}
}
