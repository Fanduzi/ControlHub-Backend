package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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
	}, &bytes.Buffer{}, &bytes.Buffer{}, mcpserver.RunStdioWithOptions); err == nil {
		t.Fatal("expected runWithIO to fail closed on invalid CONTROLHUB_MCP_ALLOWED_TOOLS")
	}
}

func TestControlHubMCPRunWithIOFlagsAndCapabilities(t *testing.T) {
	// 1. --print-capabilities prints valid JSON advertising both supportsAllowedTools
	//    and supportsEnvVarFlags and exits 0 without needing credentials.
	var stdout, stderr bytes.Buffer
	if err := runWithIO([]string{"--print-capabilities"}, func(string) string { return "" }, &stdout, &stderr, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
		t.Fatal("serve callback must not be invoked for --print-capabilities")
		return nil
	}); err != nil {
		t.Fatalf("--print-capabilities failed: %v", err)
	}
	var caps struct {
		SupportsAllowedTools  bool `json:"supportsAllowedTools"`
		SupportsEnvVarFlags   bool `json:"supportsEnvVarFlags"`
		SupportsLifecycleSock bool `json:"supportsLifecycleSock"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &caps); err != nil || !caps.SupportsAllowedTools || !caps.SupportsEnvVarFlags || !caps.SupportsLifecycleSock {
		t.Fatalf("unexpected --print-capabilities output: %q (err=%v)", stdout.String(), err)
	}

	// 2. --allowed-tools, --token-env, --url-env, and --allow-insecure-loopback
	//    wire exact filtered tool surface and isolated env-var lookups without
	//    ever touching CONTROLHUB_PERSONAL_TOKEN / CONTROLHUB_MCP_URL!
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
	// Verify the selected options produce a valid loopback Upstream.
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

	// 3. Default standalone behavior (no flags) reads CONTROLHUB_MCP_URL,
	//    CONTROLHUB_PERSONAL_TOKEN, and CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK.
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

	// 4. Empty, unknown, or invalid env var flag names fail closed.
	for _, badArgs := range [][]string{
		{"--allowed-tools="},
		{"--allowed-tools=unknown_tool"},
		{"--token-env="},
		{"--token-env=1INVALID"},
		{"--token-env=BAD-NAME"},
		{"--token-env=FOO=BAR"},
		{"--url-env="},
		{"--url-env=https://evil.example"},
		{"--lifecycle-sock="},
		{"extra-positional"},
	} {
		if err := runWithIO(badArgs, func(string) string { return "" }, &bytes.Buffer{}, &bytes.Buffer{}, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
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
			var stdout, stderr bytes.Buffer
			err := runWithIO([]string{helpArg}, func(string) string { return "" }, &stdout, &stderr, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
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
		var stdout, stderr bytes.Buffer
		err := runWithIO([]string{"--does-not-exist"}, func(string) string { return "" }, &stdout, &stderr, func(mcpserver.StdioOptions, func(*mcpserver.Upstream) *mcp.Server) error {
			t.Fatal("serve must not be invoked on unknown flag")
			return nil
		})
		if err == nil {
			t.Fatal("runWithIO(--does-not-exist) returned nil, want non-nil error")
		}
	})
}

func TestControlHubMCPLifecycleSocketTeardown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain lifecycle socket test runs on unix")
	}
	dir, err := os.MkdirTemp("/tmp", "chbmcp-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(dir)
	sockPath := filepath.Join(dir, "s")

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	acceptedCh := make(chan *net.UnixConn, 1)
	go func() {
		conn, aErr := ln.AcceptUnix()
		if aErr == nil {
			acceptedCh <- conn
		}
	}()

	serveEntered := make(chan struct{})
	ctxCanceled := make(chan struct{})
	releaseServeReturn := make(chan struct{})
	runDone := make(chan error, 1)

	go func() {
		runDone <- runWithIO(
			[]string{"--lifecycle-sock=" + sockPath},
			func(k string) string {
				switch k {
				case "CONTROLHUB_MCP_URL":
					return "https://controlhub.example"
				case "CONTROLHUB_PERSONAL_TOKEN":
					return "chmp_lifecycle_test"
				default:
					return ""
				}
			},
			&bytes.Buffer{},
			&bytes.Buffer{},
			func(opts mcpserver.StdioOptions, _ func(*mcpserver.Upstream) *mcp.Server) error {
				if opts.Context == nil {
					t.Error("expected non-nil opts.Context")
					return nil
				}
				close(serveEntered)
				<-opts.Context.Done()
				close(ctxCanceled)
				<-releaseServeReturn
				return nil
			},
		)
	}()

	var peer *net.UnixConn
	select {
	case peer = <-acceptedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for controlhub-mcp to dial --lifecycle-sock")
	}
	defer peer.Close()

	peerEOF := make(chan struct{})
	go func() {
		defer close(peerEOF)
		var buf [1]byte
		_, _ = peer.Read(buf[:])
	}()

	select {
	case <-serveEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serve callback")
	}

	// Half-close write side from bridge -> controlhub-mcp MUST cancel opts.Context promptly!
	if err := peer.CloseWrite(); err != nil {
		t.Fatalf("peer.CloseWrite: %v", err)
	}
	select {
	case <-ctxCanceled:
	case <-time.After(2 * time.Second):
		close(releaseServeReturn)
		t.Fatal("opts.Context was not canceled after lifecycle socket CloseWrite")
	}

	// Peer EOF MUST NOT fire before serve actually returns!
	select {
	case <-peerEOF:
		close(releaseServeReturn)
		t.Fatal("controlhub-mcp closed lifecycle socket BEFORE serve() returned")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseServeReturn)

	select {
	case <-peerEOF:
	case <-time.After(2 * time.Second):
		t.Fatal("bridge did not observe peer EOF after serve() returned")
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("runWithIO returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runWithIO to return")
	}
}

func TestControlHubMCPLifecycleSocketCancelsActiveUpstreamToolCall(t *testing.T) {
	// Round-37 Item 3: End-to-end production-server test using the REAL
	// mcpserver.NewFullServerWithOptions + mcpserver.RunStdioWithOptions +
	// blocking httptest.Server + Unix --lifecycle-sock. Half-closing the
	// lifecycle socket while a real list_targets tool call is blocked in
	// Upstream.doRequest MUST cancel the upstream HTTP request immediately and
	// finish serving + close the lifecycle socket well inside the 2s wait!
	if runtime.GOOS == "windows" {
		t.Skip("unix domain lifecycle socket test runs on unix")
	}

	upstreamEntered := make(chan struct{}, 1)
	upstreamCanceled := make(chan struct{}, 1)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upstreamEntered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case upstreamCanceled <- struct{}{}:
			default:
			}
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"targets":[]}`))
		}
	}))
	defer upstreamSrv.Close()

	dir, err := os.MkdirTemp("/tmp", "chbmcp-e2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(dir)
	sockPath := filepath.Join(dir, "s")

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	acceptedCh := make(chan *net.UnixConn, 1)
	go func() {
		conn, aErr := ln.AcceptUnix()
		if aErr == nil {
			acceptedCh <- conn
		}
	}()

	// Use real OS pipes wrapped in mcp.IOTransport so server stdin/stdout reads
	// mirror production stdio behavior without mutating process-global os.Stdin.
	c2sR, c2sW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe c2s: %v", err)
	}
	defer c2sR.Close()
	defer c2sW.Close()
	s2cR, s2cW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe s2c: %v", err)
	}
	defer s2cR.Close()
	defer s2cW.Close()

	serverTransport := &mcp.IOTransport{Reader: c2sR, Writer: s2cW}
	clientTransport := &mcp.IOTransport{Reader: s2cR, Writer: c2sW}

	runDone := make(chan error, 1)
	go func() {
		runDone <- runWithIO(
			[]string{
				"--lifecycle-sock=" + sockPath,
				"--allowed-tools=list_targets",
				"--allow-insecure-loopback",
			},
			func(k string) string {
				switch k {
				case "CONTROLHUB_MCP_URL":
					return upstreamSrv.URL
				case "CONTROLHUB_PERSONAL_TOKEN":
					return "chmp_r37_live_cancel_test"
				default:
					return ""
				}
			},
			&bytes.Buffer{},
			&bytes.Buffer{},
			func(opts mcpserver.StdioOptions, build func(*mcpserver.Upstream) *mcp.Server) error {
				opts.Transport = serverTransport
				return mcpserver.RunStdioWithOptions(opts, build)
			},
		)
	}()

	var peer *net.UnixConn
	select {
	case peer = <-acceptedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for controlhub-mcp to dial --lifecycle-sock")
	}
	defer peer.Close()

	peerEOF := make(chan struct{})
	go func() {
		defer close(peerEOF)
		var buf [1]byte
		_, _ = peer.Read(buf[:])
	}()

	// Connect a real MCP client and invoke list_targets (blocks in upstreamSrv).
	clientCtx, cancelClient := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelClient()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "r37-test-client", Version: "1"}, nil).Connect(clientCtx, clientTransport, nil)
	if err != nil {
		t.Fatalf("mcp client Connect: %v", err)
	}
	defer cs.Close()

	toolDone := make(chan error, 1)
	go func() {
		_, callErr := cs.CallTool(clientCtx, &mcp.CallToolParams{Name: "list_targets"})
		toolDone <- callErr
	}()

	select {
	case <-upstreamEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for list_targets tool call to reach upstream HTTP server")
	}

	// Half-close the lifecycle socket while list_targets is actively blocked!
	start := time.Now()
	if err := peer.CloseWrite(); err != nil {
		t.Fatalf("peer.CloseWrite: %v", err)
	}

	select {
	case <-upstreamCanceled:
	case <-time.After(1 * time.Second):
		t.Fatal("upstream HTTP request context was NOT canceled within 1s after lifecycle socket CloseWrite")
	}

	select {
	case <-peerEOF:
	case <-time.After(1 * time.Second):
		t.Fatal("controlhub-mcp did not close lifecycle socket within 1s after CloseWrite")
	}

	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("runWithIO returned error: %v", runErr)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("runWithIO did not return within 1s after lifecycle socket CloseWrite")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("lifecycle teardown took %v, want < 1s", elapsed)
	}
	<-toolDone
}
