package main

import (
	"bytes"
	"slices"
	"strings"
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
		"create_sql_change_draft",
		"describe_table",
		"diff_database_schema",
		"dry_run_runbook",
		"explain_column_masking",
		"explain_query",
		"get_blast_radius",
		"get_change",
		"get_db_health_profile",
		"get_db_maintenance_status",
		"get_db_workload_attribution",
		"get_deployment_investigation",
		"get_incident",
		"get_incident_forensics",
		"get_investigation",
		"get_mcp_capabilities",
		"get_pg_lock_evidence",
		"get_postmortem_draft",
		"get_resource_profile",
		"get_runbook",
		"get_service_investigation",
		"get_sre_metrics",
		"get_table_lifecycle_timeline",
		"lint_sql_change",
		"list_changes",
		"list_discovery_runs",
		"list_governance_windows",
		"list_incidents",
		"list_investigations",
		"list_my_query_access_requests",
		"list_resources",
		"list_runbooks",
		"list_service_slos",
		"list_targets",
		"request_query_access",
		"run_change_preflight",
		"run_readonly_query",
		"run_sql_change_precheck",
		"save_investigation_draft",
		"save_postmortem_draft",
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

	if _, err := newServerWithEnv(up, "list_targets,unknown_tool"); err == nil {
		t.Fatal("expected unknown tool in CONTROLHUB_MCP_ALLOWED_TOOLS to fail closed")
	}

	if err := runWithIO(nil, func(k string) string {
		if k == "CONTROLHUB_MCP_ALLOWED_TOOLS" {
			return "bogus_tool"
		}
		return ""
	}, &bytes.Buffer{}, mcpserver.RunStdioWithOptions); err == nil {
		t.Fatal("expected runWithIO to fail closed on invalid CONTROLHUB_MCP_ALLOWED_TOOLS")
	}
}

func TestControlHubMCPRunWithIOFlags(t *testing.T) {
	up, err := newUpstream("https://console.example.invalid", "chmp_flag_test", false)
	if err != nil {
		t.Fatal(err)
	}
	var built *mcp.Server
	var gotOpts mcpserver.StdioOptions
	err = runWithIO(
		[]string{
			"--allowed-tools=list_targets,describe_table",
			"--token-env=CONTROLHUB_BRIDGE_TOKEN_abc123",
			"--url-env=CONTROLHUB_BRIDGE_URL_abc123",
			"--allow-insecure-loopback",
		},
		func(k string) string {
			switch k {
			case "CONTROLHUB_MCP_ALLOWED_TOOLS":
				return "run_readonly_query"
			case "CONTROLHUB_PERSONAL_TOKEN":
				return "chmp_wrong_default_token"
			case "CONTROLHUB_MCP_URL":
				return "https://wrong.example.invalid"
			case "CONTROLHUB_BRIDGE_TOKEN_abc123":
				return "chmp_isolated_session_token"
			case "CONTROLHUB_BRIDGE_URL_abc123":
				return "http://127.0.0.1:8080"
			default:
				return ""
			}
		},
		&bytes.Buffer{},
		func(opts mcpserver.StdioOptions, build func(*mcpserver.Upstream) *mcp.Server) error {
			gotOpts = opts
			built = build(up)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("runWithIO flags: %v", err)
	}
	if gotOpts.URL != "http://127.0.0.1:8080" || gotOpts.PersonalToken != "chmp_isolated_session_token" || !gotOpts.AllowInsecureLoopback {
		t.Fatalf("unexpected StdioOptions from custom env flags: %+v", gotOpts)
	}
	if _, err := mcpserver.NewUpstream(gotOpts.URL, gotOpts.PersonalToken, gotOpts.AllowInsecureLoopback); err != nil {
		t.Fatalf("NewUpstream from custom env flags failed: %v", err)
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

	// Standalone default reads CONTROLHUB_MCP_URL, CONTROLHUB_PERSONAL_TOKEN, and CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK.
	var defaultOpts mcpserver.StdioOptions
	err = runWithIO(
		nil,
		func(k string) string {
			switch k {
			case "CONTROLHUB_MCP_URL":
				return "http://127.0.0.1:9090"
			case "CONTROLHUB_PERSONAL_TOKEN":
				return "chmp_default_standalone"
			case "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK":
				return "1"
			default:
				return ""
			}
		},
		&bytes.Buffer{},
		func(opts mcpserver.StdioOptions, _ func(*mcpserver.Upstream) *mcp.Server) error {
			defaultOpts = opts
			return nil
		},
	)
	if err != nil {
		t.Fatalf("runWithIO standalone defaults failed: %v", err)
	}
	if defaultOpts.URL != "http://127.0.0.1:9090" || defaultOpts.PersonalToken != "chmp_default_standalone" || !defaultOpts.AllowInsecureLoopback {
		t.Fatalf("unexpected default StdioOptions: %+v", defaultOpts)
	}

	// Invalid flag values fail closed.
	for _, badArgs := range [][]string{
		{"--allowed-tools="},
		{"--allowed-tools=unknown_tool"},
		{"--token-env="},
		{"--token-env=1INVALID"},
		{"--token-env=BAD-NAME"},
		{"--token-env=FOO=BAR"},
		{"--url-env="},
		{"--url-env=https://evil.example"},
		{"extra-positional"},
	} {
		if err := runWithIO(badArgs, func(string) string { return "" }, &bytes.Buffer{}, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
			t.Fatalf("serve must not run for bad args %v", badArgs)
			return nil
		}); err == nil {
			t.Errorf("expected error for args %v", badArgs)
		}
	}
}

func TestControlHubMCPHelpExitsZeroAndUnknownFlagErrors(t *testing.T) {
	for _, helpArg := range []string{"--help", "-h"} {
		t.Run(helpArg, func(t *testing.T) {
			var stderr bytes.Buffer
			err := runWithIO([]string{helpArg}, func(string) string { return "" }, &stderr, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
				t.Fatal("serve must not be invoked on help")
				return nil
			})
			if err != nil {
				t.Fatalf("runWithIO(%q) returned error %v, want nil (exit 0)", helpArg, err)
			}
			if !strings.Contains(stderr.String(), "Usage of controlhub-mcp") || !strings.Contains(stderr.String(), "-allowed-tools") {
				t.Fatalf("runWithIO(%q) stderr missing usage: %q", helpArg, stderr.String())
			}
		})
	}

	t.Run("unknown_flag_errors", func(t *testing.T) {
		var stderr bytes.Buffer
		err := runWithIO([]string{"--does-not-exist"}, func(string) string { return "" }, &stderr, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
			t.Fatal("serve must not be invoked on unknown flag")
			return nil
		})
		if err == nil {
			t.Fatal("runWithIO(--does-not-exist) returned nil, want non-nil error")
		}
	})
}
