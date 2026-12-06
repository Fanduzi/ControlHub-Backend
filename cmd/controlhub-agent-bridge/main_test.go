package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/agentbridge"
)

func TestMain(m *testing.M) {
	// Act as an instant, zero-shell-overhead controlhub-mcp capability probe
	// fixture when invoked with --print-capabilities by tests in this package.
	if len(os.Args) == 2 && os.Args[1] == "--print-capabilities" {
		_, _ = os.Stdout.WriteString(`{"supportsAllowedTools":true,"supportsEnvVarFlags":true}` + "\n")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestParseFlagsDefaultsAndValidation(t *testing.T) {
	var stderr bytes.Buffer
	opts, err := parseFlags(nil, &stderr)
	if err != nil {
		t.Fatalf("parseFlags defaults: %v", err)
	}
	if opts.listenAddr != agentbridge.DefaultListenAddr {
		t.Errorf("listen = %q, want %q", opts.listenAddr, agentbridge.DefaultListenAddr)
	}
	if len(opts.allowedOrigins) != 2 || opts.allowedOrigins[0] != "http://localhost:3000" || opts.allowedOrigins[1] != "http://localhost:3100" {
		t.Errorf("allowedOrigins = %v", opts.allowedOrigins)
	}
	if opts.codexBin != "codex" || opts.pairingTTL != 10*time.Minute || opts.acpAllowUnsandboxed {
		t.Errorf("unexpected defaults: %+v", opts)
	}

	opts, err = parseFlags([]string{
		"--listen", "127.0.0.1:0",
		"--allow-origin", "http://localhost:3000,https://console.example",
		"--allow-origin", "http://localhost:3100",
		"--workspace", "/tmp",
		"--acp-cmd", "opencode",
		"--acp-arg", "acp",
		"--acp-arg", "--stdio",
		"--acp-allow-unsandboxed",
		"--pairing-ttl", "5m",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseFlags custom: %v", err)
	}
	if len(opts.allowedOrigins) != 3 || len(opts.acpArgs) != 2 || opts.pairingTTL != 5*time.Minute || !opts.acpAllowUnsandboxed {
		t.Fatalf("unexpected custom opts: %+v", opts)
	}

	// Mismatched TLS flags rejected.
	if _, err := parseFlags([]string{"--tls-cert", "/tmp/a.pem"}, &stderr); err == nil {
		t.Error("expected error when --tls-cert set without --tls-key")
	}
	// Non-positive pairing TTL rejected.
	if _, err := parseFlags([]string{"--pairing-ttl", "0s"}, &stderr); err == nil {
		t.Error("expected error for zero --pairing-ttl")
	}
	// Unexpected positional arg rejected.
	if _, err := parseFlags([]string{"extra-arg"}, &stderr); err == nil {
		t.Error("expected error for positional argument")
	}
}

func TestRunRefusesNonLoopbackBind(t *testing.T) {
	var stderr lockedBuffer
	err := run(
		context.Background(),
		[]string{"--listen", "0.0.0.0:4318"},
		func(string) string { return "" },
		&stderr,
		nil,
		nil,
	)
	if err == nil {
		t.Fatal("expected non-loopback --listen to fail closed")
	}
}

func TestRunEndToEndBannerNoSecretLeakAndGracefulShutdown(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "checkout-service")
	if err := os.Mkdir(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeMCP, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	const secretToken = "chmp_cli_banner_secret_never_print_12345"
	env := map[string]string{
		"CONTROLHUB_MCP_URL":        "https://controlhub.internal",
		"CONTROLHUB_PERSONAL_TOKEN": secretToken,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stderr lockedBuffer
	readyCh := make(chan string, 1)
	doneCh := make(chan error, 1)

	go func() {
		doneCh <- run(
			ctx,
			[]string{
				"--listen", "127.0.0.1:0",
				"--allow-origin", "http://localhost:3000",
				"--workspace", wsDir,
				"--mcp-bin", fakeMCP,
			},
			func(k string) string { return env[k] },
			&stderr,
			nil,
			func(boundAddr string) {
				readyCh <- boundAddr
			},
		)
	}()

	var boundAddr string
	select {
	case boundAddr = <-readyCh:
	case err := <-doneCh:
		t.Fatalf("bridge exited prematurely: %v (stderr=%s)", err, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for bridge startup")
	}

	banner := stderr.String()
	if strings.Contains(banner, secretToken) {
		t.Fatalf("startup banner leaked CONTROLHUB_PERSONAL_TOKEN: %s", banner)
	}
	if !strings.Contains(banner, "http://"+boundAddr) ||
		!strings.Contains(banner, "ws-1=checkout-service") ||
		!strings.Contains(banner, "ControlHub MCP:  configured") ||
		strings.Contains(banner, "ControlHub MCP:  not configured") {
		t.Fatalf("unexpected startup banner:\n%s", banner)
	}

	reCode := regexp.MustCompile(`CHB-[A-Z2-7]{24,}`)
	pairingCode := reCode.FindString(banner)
	if pairingCode == "" {
		t.Fatalf("could not find pairing code in banner:\n%s", banner)
	}

	baseURL := "http://" + boundAddr

	// Local CLI health probe works without Origin.
	resp, err := http.Get(baseURL + "/v1/health")
	if err != nil {
		t.Fatalf("GET /v1/health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d, want 200", resp.StatusCode)
	}

	// Pair with the printed one-time pairing code.
	pairReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/pair", strings.NewReader(`{"pairingCode":"`+pairingCode+`"}`))
	pairReq.Header.Set("Origin", "http://localhost:3000")
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil {
		t.Fatalf("POST /v1/pair: %v", err)
	}
	pairBody, _ := io.ReadAll(pairResp.Body)
	pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK {
		t.Fatalf("pair status = %d body=%s", pairResp.StatusCode, string(pairBody))
	}
	if strings.Contains(string(pairBody), secretToken) {
		t.Fatalf("pair response leaked CONTROLHUB_PERSONAL_TOKEN: %s", string(pairBody))
	}

	var parsed struct {
		SessionToken string                         `json:"sessionToken"`
		Capabilities agentbridge.BridgeCapabilities `json:"capabilities"`
	}
	if err := json.Unmarshal(pairBody, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.Capabilities.MCPConfigured {
		t.Fatalf("expected mcpConfigured=true, got %+v", parsed.Capabilities)
	}
	if len(parsed.Capabilities.Workspaces) != 1 || parsed.Capabilities.Workspaces[0].ID != "ws-1" || parsed.Capabilities.Workspaces[0].Label != "checkout-service" {
		t.Fatalf("unexpected workspaces: %+v", parsed.Capabilities.Workspaces)
	}

	// Graceful shutdown via context cancellation.
	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("graceful shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown")
	}
}

func TestBuildDefaultRuntimesWiresRealCodexAndACPAdapters(t *testing.T) {
	tmp := t.TempDir()
	fakeCodex := filepath.Join(tmp, "codex")
	fakeACP := filepath.Join(tmp, "opencode")
	for _, p := range []string{fakeCodex, fakeACP} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Default ACP unset -> codex available (fake), acp unavailable with clear hint.
	rts := buildDefaultRuntimes(cliOptions{
		codexBin: fakeCodex,
	})
	if len(rts) != 2 {
		t.Fatalf("len(rts) = %d, want 2", len(rts))
	}
	if rts[0].ID() != "codex" || rts[0].DisplayName() != "Codex app-server" {
		t.Fatalf("unexpected codex runtime: id=%q display=%q", rts[0].ID(), rts[0].DisplayName())
	}
	if avail, reason := rts[0].Available(); !avail || reason != "" {
		t.Fatalf("expected codex available, got (%v, %q)", avail, reason)
	}
	if rts[1].ID() != "acp" || rts[1].DisplayName() != "ACP agent" {
		t.Fatalf("unexpected acp runtime: id=%q display=%q", rts[1].ID(), rts[1].DisplayName())
	}
	if avail, reason := rts[1].Available(); avail || !strings.Contains(reason, "--acp-cmd") {
		t.Fatalf("expected acp unavailable with --acp-cmd hint, got (%v, %q)", avail, reason)
	}

	// 2. ACP binary configured WITHOUT --acp-allow-unsandboxed -> unavailable with clear hint.
	rtsNoOptIn := buildDefaultRuntimes(cliOptions{
		codexBin: fakeCodex,
		acpCmd:   fakeACP,
		acpArgs:  []string{"acp"},
	})
	if rtsNoOptIn[1].DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("acp displayName = %q, want %q", rtsNoOptIn[1].DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtsNoOptIn[1].Available(); avail || !strings.Contains(reason, "--acp-allow-unsandboxed") {
		t.Fatalf("expected acp unavailable without --acp-allow-unsandboxed, got (%v, %q)", avail, reason)
	}

	// 3. Both configured with --acp-allow-unsandboxed -> both available and labeled cleanly.
	rtsBoth := buildDefaultRuntimes(cliOptions{
		codexBin:            fakeCodex,
		acpCmd:              fakeACP,
		acpArgs:             []string{"acp"},
		acpAllowUnsandboxed: true,
	})
	if rtsBoth[1].DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("acp displayName = %q, want %q", rtsBoth[1].DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtsBoth[1].Available(); !avail || reason != "" {
		t.Fatalf("expected configured acp with opt-in available, got (%v, %q)", avail, reason)
	}
}

func TestRunHelpExitsZeroAndUnknownFlagErrors(t *testing.T) {
	for _, helpArg := range []string{"--help", "-h"} {
		t.Run(helpArg, func(t *testing.T) {
			var stderr lockedBuffer
			err := run(
				context.Background(),
				[]string{helpArg},
				func(string) string { return "" },
				&stderr,
				nil,
				nil,
			)
			if err != nil {
				t.Fatalf("run(%q) returned error %v, want nil (exit 0)", helpArg, err)
			}
			out := stderr.String()
			if !strings.Contains(out, "Usage of controlhub-agent-bridge") || !strings.Contains(out, "-listen") {
				t.Fatalf("run(%q) stderr missing usage output: %q", helpArg, out)
			}
		})
	}

	t.Run("unknown_flag_errors", func(t *testing.T) {
		var stderr lockedBuffer
		err := run(
			context.Background(),
			[]string{"--does-not-exist"},
			func(string) string { return "" },
			&stderr,
			nil,
			nil,
		)
		if err == nil {
			t.Fatal("run(--does-not-exist) returned nil, want non-nil error")
		}
	})
}
