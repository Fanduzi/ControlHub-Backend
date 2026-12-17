package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/agentbridge"
)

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
	if opts.codexBin != "codex" || opts.piBin != "pi" || opts.pairingTTL != 10*time.Minute || opts.acpAllowUnsandboxed || opts.persistentPairing || opts.stateDir != "" || opts.bootstrapPairingCodeFile != "" || opts.mcpEnvFile != "" {
		t.Errorf("unexpected defaults: %+v", opts)
	}

	opts, err = parseFlags([]string{
		"--listen", "127.0.0.1:0",
		"--allow-origin", "http://localhost:3000,https://console.example",
		"--allow-origin", "http://localhost:3100",
		"--workspace", "/tmp",
		"--mcp-env-file", "/tmp/custom-mcp.env",
		"--pi-bin", "/usr/local/bin/pi",
		"--acp-cmd", "opencode",
		"--acp-arg", "acp",
		"--acp-arg", "--stdio",
		"--acp-allow-unsandboxed",
		"--pairing-ttl", "5m",
		"--bootstrap-pairing-code-file", "/tmp/pair.code",
		"--persistent-pairing",
		"--state-dir", "/tmp/bridge-state",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseFlags custom: %v", err)
	}
	if len(opts.allowedOrigins) != 3 || len(opts.acpArgs) != 2 || opts.pairingTTL != 5*time.Minute || !opts.acpAllowUnsandboxed ||
		opts.piBin != "/usr/local/bin/pi" || !opts.persistentPairing || opts.stateDir != "/tmp/bridge-state" || opts.bootstrapPairingCodeFile != "/tmp/pair.code" || opts.mcpEnvFile != "/tmp/custom-mcp.env" {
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

func TestBuildDefaultRuntimesWiresRealCodexPiAndACPAdapters(t *testing.T) {
	tmp := t.TempDir()
	fakeCodex := filepath.Join(tmp, "codex")
	fakePi := filepath.Join(tmp, "pi")
	fakeACP := filepath.Join(tmp, "opencode")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\necho 'codex-cli 0.177.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakePi, []byte("#!/bin/sh\necho '1.10.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeACP, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Default ACP unset -> codex & pi available (fake), acp unavailable with clear hint.
	rts := buildDefaultRuntimes(cliOptions{
		codexBin: fakeCodex,
		piBin:    fakePi,
	})
	if len(rts) != 3 {
		t.Fatalf("len(rts) = %d, want 3", len(rts))
	}
	if rts[0].ID() != "codex" || rts[0].DisplayName() != "Codex app-server" {
		t.Fatalf("unexpected codex runtime: id=%q display=%q", rts[0].ID(), rts[0].DisplayName())
	}
	if avail, reason := rts[0].Available(); !avail || reason != "" {
		t.Fatalf("expected codex available, got (%v, %q)", avail, reason)
	}
	if rts[1].ID() != "pi" || rts[1].DisplayName() != "Pi Coding Agent" {
		t.Fatalf("unexpected pi runtime: id=%q display=%q", rts[1].ID(), rts[1].DisplayName())
	}
	if avail, reason := rts[1].Available(); !avail || reason != "" {
		t.Fatalf("expected pi available, got (%v, %q)", avail, reason)
	}
	if rts[2].ID() != "acp" || rts[2].DisplayName() != "ACP agent" {
		t.Fatalf("unexpected acp runtime: id=%q display=%q", rts[2].ID(), rts[2].DisplayName())
	}
	if avail, reason := rts[2].Available(); avail || !strings.Contains(reason, "--acp-cmd") {
		t.Fatalf("expected acp unavailable with --acp-cmd hint, got (%v, %q)", avail, reason)
	}

	// 2. ACP binary configured WITHOUT --acp-allow-unsandboxed -> unavailable with clear hint.
	rtsNoOptIn := buildDefaultRuntimes(cliOptions{
		codexBin: fakeCodex,
		piBin:    fakePi,
		acpCmd:   fakeACP,
		acpArgs:  []string{"acp"},
	})
	if rtsNoOptIn[2].DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("acp displayName = %q, want %q", rtsNoOptIn[2].DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtsNoOptIn[2].Available(); avail || !strings.Contains(reason, "--acp-allow-unsandboxed") {
		t.Fatalf("expected acp unavailable without --acp-allow-unsandboxed, got (%v, %q)", avail, reason)
	}

	// 3. All configured with --acp-allow-unsandboxed -> all available and labeled cleanly.
	rtsAll := buildDefaultRuntimes(cliOptions{
		codexBin:            fakeCodex,
		piBin:               fakePi,
		acpCmd:              fakeACP,
		acpArgs:             []string{"acp"},
		acpAllowUnsandboxed: true,
	})
	if rtsAll[2].DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("acp displayName = %q, want %q", rtsAll[2].DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtsAll[2].Available(); !avail || reason != "" {
		t.Fatalf("expected configured acp with opt-in available, got (%v, %q)", avail, reason)
	}
}

func TestRunBootstrapPairingCodeFileAndPersistentPairing(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	codePath := filepath.Join(tmp, "bootstrap-pair.code")
	const bootstrapCode = "CHB-ONECLICKBOOTSTRAP12345"
	if err := os.WriteFile(codePath, []byte(bootstrapCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	startInstance := func() (string, *lockedBuffer, context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		var stderr lockedBuffer
		readyCh := make(chan string, 1)
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- run(
				ctx,
				[]string{
					"--listen", "127.0.0.1:0",
					"--allow-origin", "http://localhost:3000",
					"--bootstrap-pairing-code-file", codePath,
					"--persistent-pairing",
					"--state-dir", stateDir,
				},
				func(string) string { return "" },
				&stderr,
				[]agentbridge.Runtime{},
				func(addr string) { readyCh <- addr },
			)
		}()
		select {
		case addr := <-readyCh:
			return addr, &stderr, cancel, doneCh
		case err := <-doneCh:
			cancel()
			t.Fatalf("bridge exited prematurely: %v (stderr=%s)", err, stderr.String())
			return "", nil, nil, nil
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("timed out waiting for bridge startup")
			return "", nil, nil, nil
		}
	}

	// Instance 1 consumes and immediately deletes the bootstrap pairing code file,
	// and redacts the raw bootstrap code from the stderr startup banner.
	addr1, stderr1, cancel1, done1 := startInstance()
	banner1 := stderr1.String()
	if strings.Contains(banner1, bootstrapCode) {
		cancel1()
		t.Fatalf("startup banner leaked raw bootstrap pairing code to stderr:\n%s", banner1)
	}
	if !strings.Contains(banner1, "(configured via bootstrap file, redacted") {
		cancel1()
		t.Fatalf("startup banner missing bootstrap redaction notice:\n%s", banner1)
	}
	if _, err := os.Stat(codePath); !os.IsNotExist(err) {
		cancel1()
		t.Fatalf("expected bootstrap pairing code file deleted on startup, stat err=%v", err)
	}

	pairReq, _ := http.NewRequest(http.MethodPost, "http://"+addr1+"/v1/pair", strings.NewReader(`{"pairingCode":"`+bootstrapCode+`"}`))
	pairReq.Header.Set("Origin", "http://localhost:3000")
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil {
		cancel1()
		t.Fatal(err)
	}
	var paired struct {
		SessionToken string `json:"sessionToken"`
		Persistent   bool   `json:"persistent"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&paired)
	pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK || !paired.Persistent || paired.SessionToken == "" {
		cancel1()
		t.Fatalf("bootstrap pair failed: status=%d paired=%+v", pairResp.StatusCode, paired)
	}

	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("instance 1 shutdown error: %v", err)
	}

	// Instance 2 starts cleanly even though bootstrap file is gone, and still honors the persisted token!
	addr2, _, cancel2, done2 := startInstance()
	defer func() {
		cancel2()
		<-done2
	}()

	capsReq, _ := http.NewRequest(http.MethodGet, "http://"+addr2+"/v1/capabilities", nil)
	capsReq.Header.Set("Origin", "http://localhost:3000")
	capsReq.Header.Set("Authorization", "Bearer "+paired.SessionToken)
	capsResp, err := http.DefaultClient.Do(capsReq)
	if err != nil {
		t.Fatal(err)
	}
	capsResp.Body.Close()
	if capsResp.StatusCode != http.StatusOK {
		t.Fatalf("persisted token after CLI restart status = %d, want 200", capsResp.StatusCode)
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

func TestRunMCPEnvFileStartupLoadingAndProcessEnvPrecedence(t *testing.T) {
	tmp := t.TempDir()
	envFile := filepath.Join(tmp, "mcp.env")
	fakeMCP, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const fileSecret = "chmp_from_env_file_secret_12345"
	if err := os.WriteFile(envFile, []byte(
		"CONTROLHUB_MCP_URL=http://127.0.0.1:18780\n"+
			"CONTROLHUB_PERSONAL_TOKEN="+fileSecret+"\n"+
			"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Empty process env loads MCP settings from --mcp-env-file without leaking secret to banner.
	ctx, cancel := context.WithCancel(context.Background())
	var stderr lockedBuffer
	readyCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- run(
			ctx,
			[]string{
				"--listen", "127.0.0.1:0",
				"--allow-origin", "http://localhost:3000",
				"--mcp-bin", fakeMCP,
				"--mcp-env-file", envFile,
			},
			func(string) string { return "" },
			&stderr,
			[]agentbridge.Runtime{},
			func(addr string) { readyCh <- addr },
		)
	}()

	var boundAddr string
	select {
	case boundAddr = <-readyCh:
	case err := <-doneCh:
		cancel()
		t.Fatalf("bridge exited prematurely: %v (stderr=%s)", err, stderr.String())
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for bridge startup")
	}

	banner := stderr.String()
	if strings.Contains(banner, fileSecret) {
		cancel()
		t.Fatalf("startup banner leaked file secret:\n%s", banner)
	}
	if !strings.Contains(banner, "ControlHub MCP:  configured") {
		cancel()
		t.Fatalf("expected MCP configured from --mcp-env-file, banner:\n%s", banner)
	}
	reCode := regexp.MustCompile(`CHB-[A-Z2-7]{24,}`)
	pairingCode := reCode.FindString(banner)
	if pairingCode == "" {
		cancel()
		t.Fatalf("missing pairing code in banner:\n%s", banner)
	}

	pairReq, _ := http.NewRequest(http.MethodPost, "http://"+boundAddr+"/v1/pair", strings.NewReader(`{"pairingCode":"`+pairingCode+`"}`))
	pairReq.Header.Set("Origin", "http://localhost:3000")
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var paired struct {
		Capabilities agentbridge.BridgeCapabilities `json:"capabilities"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&paired)
	pairResp.Body.Close()
	if !paired.Capabilities.MCPConfigured || paired.Capabilities.MCPToolCount != 36 || !paired.Capabilities.MCPBinaryAvailable {
		cancel()
		t.Fatalf("unexpected capabilities from --mcp-env-file: %+v", paired.Capabilities)
	}
	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("shutdown error: %v", err)
	}

	// 2. Process env overrides --mcp-env-file (invalid process token does NOT silently fall back to file).
	ctx2, cancel2 := context.WithCancel(context.Background())
	var stderr2 lockedBuffer
	readyCh2 := make(chan string, 1)
	doneCh2 := make(chan error, 1)
	go func() {
		doneCh2 <- run(
			ctx2,
			[]string{
				"--listen", "127.0.0.1:0",
				"--allow-origin", "http://localhost:3000",
				"--mcp-bin", fakeMCP,
				"--mcp-env-file", envFile,
			},
			func(k string) string {
				if k == "CONTROLHUB_PERSONAL_TOKEN" {
					return "invalid_process_override"
				}
				return ""
			},
			&stderr2,
			[]agentbridge.Runtime{},
			func(addr string) { readyCh2 <- addr },
		)
	}()

	select {
	case <-readyCh2:
	case err := <-doneCh2:
		cancel2()
		t.Fatalf("bridge 2 exited prematurely: %v", err)
	case <-time.After(10 * time.Second):
		cancel2()
		t.Fatal("timed out waiting for bridge 2 startup")
	}
	if !strings.Contains(stderr2.String(), "ControlHub MCP:  not configured") {
		cancel2()
		t.Fatalf("expected process env invalid token to override mcp.env, banner:\n%s", stderr2.String())
	}
	cancel2()
	if err := <-doneCh2; err != nil {
		t.Fatalf("shutdown 2 error: %v", err)
	}
}

func TestRunMCPEnvFileRejectsPermissiveAndNonRegularFiles(t *testing.T) {
	const secret = "chmp_cli_perm_reject_secret_555"
	envBody := []byte(
		"CONTROLHUB_MCP_URL=http://127.0.0.1:18780\n" +
			"CONTROLHUB_PERSONAL_TOKEN=" + secret + "\n" +
			"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1\n",
	)

	if runtime.GOOS != "windows" {
		t.Run("rejects_0644_env_file", func(t *testing.T) {
			envFile := filepath.Join(t.TempDir(), "mcp.env")
			if err := os.WriteFile(envFile, envBody, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(envFile, 0o644); err != nil {
				t.Fatal(err)
			}
			var stderr lockedBuffer
			err := run(
				context.Background(),
				[]string{"--listen", "127.0.0.1:0", "--mcp-env-file", envFile},
				func(string) string { return "" },
				&stderr,
				[]agentbridge.Runtime{},
				nil,
			)
			if err == nil {
				t.Fatal("expected CLI run to fail for 0644 --mcp-env-file")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("CLI error leaked secret: %v", err)
			}
			if !strings.Contains(err.Error(), "0600") {
				t.Fatalf("unexpected error for 0644 mcp.env: %v", err)
			}
		})
	}

	t.Run("rejects_directory_env_file", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "mcp-dir")
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		var stderr lockedBuffer
		err := run(
			context.Background(),
			[]string{"--listen", "127.0.0.1:0", "--mcp-env-file", dirPath},
			func(string) string { return "" },
			&stderr,
			[]agentbridge.Runtime{},
			nil,
		)
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected regular file error for directory --mcp-env-file, got %v", err)
		}
	})

	t.Run("missing_env_file_starts_cleanly", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "missing-mcp.env")
		ctx, cancel := context.WithCancel(context.Background())
		var stderr lockedBuffer
		readyCh := make(chan string, 1)
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- run(
				ctx,
				[]string{"--listen", "127.0.0.1:0", "--mcp-env-file", missingPath},
				func(string) string { return "" },
				&stderr,
				[]agentbridge.Runtime{},
				func(addr string) { readyCh <- addr },
			)
		}()
		select {
		case <-readyCh:
			cancel()
		case err := <-doneCh:
			cancel()
			t.Fatalf("bridge exited prematurely for ENOENT --mcp-env-file: %v", err)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("timed out waiting for bridge startup")
		}
		if err := <-doneCh; err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	})
}

type cliEchoFailRuntime struct{}

func (cliEchoFailRuntime) ID() string                { return "pi" }
func (cliEchoFailRuntime) DisplayName() string       { return "Pi Coding Agent" }
func (cliEchoFailRuntime) Available() (bool, string) { return true, "" }
func (cliEchoFailRuntime) StartSession(_ context.Context, _ agentbridge.SessionStartRequest, _ agentbridge.SessionCallbacks) (agentbridge.SessionHandle, error) {
	return &cliEchoFailHandle{}, nil
}

type cliEchoFailHandle struct {
	mu      sync.Mutex
	attempt int
}

func (h *cliEchoFailHandle) StartTurn(_ context.Context, req agentbridge.TurnStartRequest) (string, error) {
	h.mu.Lock()
	h.attempt++
	n := h.attempt
	h.mu.Unlock()
	switch n {
	case 1:
		return "", fmt.Errorf("echoed short prompt: %s", req.Prompt)
	case 2:
		return "", errors.New("echoed partial: partial_secret_word")
	default:
		return "", fmt.Errorf("echoed token prompt: %s", req.Prompt)
	}
}

func (h *cliEchoFailHandle) CancelTurn(_ context.Context, _ string) error { return nil }
func (h *cliEchoFailHandle) Close(_ context.Context) error                { return nil }

func TestRunEmitsRedactedDiagnosticLogsToStderr(t *testing.T) {
	fakeMCP, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const (
		mcpSecret       = "chmp_cli_configured_mcp_secret_777"
		badSecret       = "chmp_cli_diag_secret_never_log_999"
		unknownAdapter  = "missing-rt-bearer-secret"
		shortPrompt     = "z!q"
		partialPrompt   = "SELECT * FROM partial_secret_word WHERE id = 1"
		tokenPromptTail = "cli_ledger_tail_88"
		tokenPrompt     = "check " + mcpSecret + " on " + tokenPromptTail
	)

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
				"--mcp-bin", fakeMCP,
			},
			func(k string) string {
				switch k {
				case "CONTROLHUB_MCP_URL":
					return "https://controlhub.internal"
				case "CONTROLHUB_PERSONAL_TOKEN":
					return mcpSecret
				default:
					return ""
				}
			},
			&stderr,
			[]agentbridge.Runtime{cliEchoFailRuntime{}},
			func(addr string) { readyCh <- addr },
		)
	}()

	var boundAddr string
	select {
	case boundAddr = <-readyCh:
	case err := <-doneCh:
		t.Fatalf("bridge exited prematurely: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for bridge startup")
	}

	reCode := regexp.MustCompile(`CHB-[A-Z2-7]{24,}`)
	pairingCode := reCode.FindString(stderr.String())
	if pairingCode == "" {
		t.Fatalf("missing pairing code in banner:\n%s", stderr.String())
	}

	baseURL := "http://" + boundAddr
	pairReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/pair", strings.NewReader(`{"pairingCode":"`+pairingCode+`"}`))
	pairReq.Header.Set("Origin", "http://localhost:3000")
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil {
		t.Fatal(err)
	}
	var paired struct {
		SessionToken string `json:"sessionToken"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&paired)
	pairResp.Body.Close()

	// 1. Trigger a session start failure with an unknown adapter -> must log adapter=unknown.
	sessReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sessions", strings.NewReader(`{"adapter":"`+unknownAdapter+`","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`))
	sessReq.Header.Set("Origin", "http://localhost:3000")
	sessReq.Header.Set("Authorization", "Bearer "+paired.SessionToken)
	sessReq.Header.Set("Content-Type", "application/json")
	sessResp, err := http.DefaultClient.Do(sessReq)
	if err != nil {
		t.Fatal(err)
	}
	sessResp.Body.Close()

	// 2. Create a valid Pi session and trigger failing turns echoing short (3-byte), partial, and token-bearing prompts.
	okSessReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sessions", strings.NewReader(`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`))
	okSessReq.Header.Set("Origin", "http://localhost:3000")
	okSessReq.Header.Set("Authorization", "Bearer "+paired.SessionToken)
	okSessReq.Header.Set("Content-Type", "application/json")
	okSessResp, err := http.DefaultClient.Do(okSessReq)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(okSessResp.Body).Decode(&created)
	okSessResp.Body.Close()
	if okSessResp.StatusCode != http.StatusCreated || created.SessionID == "" {
		t.Fatalf("create pi session = %d (%+v)", okSessResp.StatusCode, created)
	}

	for _, prompt := range []string{shortPrompt, partialPrompt, tokenPrompt} {
		turnReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sessions/"+created.SessionID+"/turns",
			strings.NewReader(fmt.Sprintf(`{"prompt":%q}`, prompt)))
		turnReq.Header.Set("Origin", "http://localhost:3000")
		turnReq.Header.Set("Authorization", "Bearer "+paired.SessionToken)
		turnReq.Header.Set("Content-Type", "application/json")
		turnResp, err := http.DefaultClient.Do(turnReq)
		if err != nil {
			t.Fatal(err)
		}
		turnResp.Body.Close()
		if turnResp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("failing turn (%q) = %d, want 500", prompt, turnResp.StatusCode)
		}
	}

	// 3. Trigger a rejected MCP configure.
	mcpReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/mcp/configure", strings.NewReader(`{"mcpUrl":"http://evil.example","personalToken":"`+badSecret+`","allowInsecureLoopback":true}`))
	mcpReq.Header.Set("Origin", "http://localhost:3000")
	mcpReq.Header.Set("Authorization", "Bearer "+paired.SessionToken)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpResp, err := http.DefaultClient.Do(mcpReq)
	if err != nil {
		t.Fatal(err)
	}
	mcpResp.Body.Close()

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("shutdown error: %v", err)
	}

	out := stderr.String()
	for _, want := range []string{
		"agentbridge: session start failed: adapter=unknown action=console_assistant code=bad_request reason=invalid_request",
		"agentbridge: turn start failed: session=",
		"adapter=pi turn=",
		"code=internal_error reason=internal_error",
		"agentbridge: mcp configure rejected: code=bad_request reason=invalid_mcp_url",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stderr missing expected diagnostic %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{
		unknownAdapter,
		shortPrompt,
		partialPrompt,
		"partial_secret_word",
		tokenPrompt,
		tokenPromptTail,
		mcpSecret,
		badSecret,
		paired.SessionToken,
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("stderr leaked forbidden value %q:\n%s", forbidden, out)
		}
	}
}
