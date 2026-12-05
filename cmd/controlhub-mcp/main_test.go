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
