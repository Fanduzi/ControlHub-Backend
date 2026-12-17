package agentbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func liveCanonicalTempDir(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return filepath.Clean(resolved)
}

// TestLiveCodexAppServerHandshakeSmoke verifies a real local `codex app-server --stdio`
// handshake (initialize -> initialized -> thread/start -> Close) without issuing any LLM turn.
// Opt-in via CONTROLHUB_BRIDGE_LIVE_SMOKE=1 so CI stays hermetic.
func TestLiveCodexAppServerHandshakeSmoke(t *testing.T) {
	if os.Getenv("CONTROLHUB_BRIDGE_LIVE_SMOKE") != "1" {
		t.Skip("set CONTROLHUB_BRIDGE_LIVE_SMOKE=1 to run live codex app-server handshake smoke test")
	}

	rt := NewCodexRuntime(CodexRuntimeConfig{
		Binary:      "codex",
		InitTimeout: 20 * time.Second,
	})
	if avail, reason := rt.Available(); !avail {
		t.Skipf("codex unavailable: %s", reason)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	handle, err := rt.StartSession(ctx, SessionStartRequest{
		SessionID:             "sess_live_codex_smoke",
		WorkspaceDir:          liveCanonicalTempDir(t),
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: DeveloperInstructionsForAction(ActionQueryAssist, false),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("live codex StartSession handshake failed: %v", err)
	}
	// Verify `-c features.hooks=false` and `-c notify=[]` took effect live!
	ch, ok := handle.(*codexSessionHandle)
	if !ok || ch.rpc == nil {
		_ = handle.Close(context.Background())
		t.Fatal("expected *codexSessionHandle with active rpc client")
	}
	var hooksResp struct {
		Data []struct {
			Hooks *[]json.RawMessage `json:"hooks"`
		} `json:"data"`
	}
	if err := ch.rpc.Call(ctx, "hooks/list", map[string]any{}, &hooksResp); err != nil {
		_ = handle.Close(context.Background())
		t.Fatalf("live codex hooks/list failed: %v", err)
	}
	if len(hooksResp.Data) == 0 {
		_ = handle.Close(context.Background())
		t.Fatal("expected non-empty hooks/list data[] response from codex app-server")
	}
	for i, entry := range hooksResp.Data {
		if entry.Hooks == nil || len(*entry.Hooks) != 0 {
			_ = handle.Close(context.Background())
			t.Fatalf("expected present non-null empty hooks[] in data[%d] with -c features.hooks=false, got %v", i, entry.Hooks)
		}
	}

	var cfgResp struct {
		Config struct {
			Notify   *[]json.RawMessage `json:"notify"`
			Features map[string]any     `json:"features"`
		} `json:"config"`
	}
	if err := ch.rpc.Call(ctx, "config/read", map[string]any{}, &cfgResp); err != nil {
		_ = handle.Close(context.Background())
		t.Fatalf("live codex config/read failed: %v", err)
	}
	if cfgResp.Config.Notify == nil || len(*cfgResp.Config.Notify) != 0 {
		_ = handle.Close(context.Background())
		t.Fatalf("expected present non-null empty notify=[] in live codex config/read, got %v", cfgResp.Config.Notify)
	}
	if hooksFlag, exists := cfgResp.Config.Features["hooks"]; !exists || hooksFlag != false {
		_ = handle.Close(context.Background())
		t.Fatalf("expected features.hooks=false in live codex config/read, got %#v (exists=%v)", hooksFlag, exists)
	}
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("live codex Close failed: %v", err)
	}
}

// TestLiveOpenCodeACPHandshakeSmoke verifies a real local `opencode acp`
// handshake (initialize protocolVersion=1 -> session/new -> Close) without issuing any LLM turn.
// Opt-in via CONTROLHUB_BRIDGE_LIVE_SMOKE=1 so CI stays hermetic.
func TestLiveOpenCodeACPHandshakeSmoke(t *testing.T) {
	if os.Getenv("CONTROLHUB_BRIDGE_LIVE_SMOKE") != "1" {
		t.Skip("set CONTROLHUB_BRIDGE_LIVE_SMOKE=1 to run live opencode acp handshake smoke test")
	}

	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:          "opencode",
		Args:             []string{"acp"},
		InitTimeout:      20 * time.Second,
		AllowUnsandboxed: true,
	})
	if avail, reason := rt.Available(); !avail {
		t.Skipf("opencode unavailable: %s", reason)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	handle, err := rt.StartSession(ctx, SessionStartRequest{
		SessionID:             "sess_live_acp_smoke",
		WorkspaceDir:          liveCanonicalTempDir(t),
		Action:                ActionTopologyQA,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
		DeveloperInstructions: DeveloperInstructionsForAction(ActionTopologyQA, false),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("live opencode acp StartSession handshake failed: %v", err)
	}
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("live opencode acp Close failed: %v", err)
	}
}

// TestLivePiRPCHandshakeSmoke verifies a real local `pi --mode rpc --no-session`
// version probe and `get_state` handshake + clean shutdown without issuing any LLM turn.
// Opt-in via CONTROLHUB_BRIDGE_LIVE_SMOKE=1 so CI stays hermetic.
func TestLivePiRPCHandshakeSmoke(t *testing.T) {
	if os.Getenv("CONTROLHUB_BRIDGE_LIVE_SMOKE") != "1" {
		t.Skip("set CONTROLHUB_BRIDGE_LIVE_SMOKE=1 to run live pi rpc handshake smoke test")
	}

	rt := NewPiRuntime(PiRuntimeConfig{
		Binary:      "pi",
		InitTimeout: 20 * time.Second,
	})
	info := rt.DescribeAdapter()
	if !info.Available {
		t.Skipf("pi unavailable: %s", info.UnavailableReason)
	}
	if info.CLIVersion == "" {
		t.Fatal("expected non-empty cliVersion from live pi --version probe")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	handle, err := rt.StartSession(ctx, SessionStartRequest{
		SessionID:             "sess_live_pi_smoke",
		WorkspaceDir:          liveCanonicalTempDir(t),
		EphemeralWorkspace:    true,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: DeveloperInstructionsForAction(ActionQueryAssist, false),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("live pi StartSession handshake failed: %v", err)
	}
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("live pi Close failed: %v", err)
	}

	// Verify ephemeral --agent-dir with sanitized ~/.pi/agent/settings.json + mcp.json
	// completes get_state cleanly in < 3s with zero npm/git package-install noise.
	fakeMCP := filepath.Join(t.TempDir(), "noop-mcp.sh")
	if err := os.WriteFile(fakeMCP, []byte("#!/bin/sh\nexec cat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mcpStart := time.Now()
	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer mcpCancel()
	mcpHandle, err := rt.StartSession(mcpCtx, SessionStartRequest{
		SessionID:          "sess_live_pi_mcp_smoke",
		WorkspaceDir:       liveCanonicalTempDir(t),
		EphemeralWorkspace: true,
		Action:             ActionConsoleAssistant,
		Context:            json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}`),
		MCPConfig: MCPConfig{
			Command:               fakeMCP,
			URL:                   "http://127.0.0.1:18780",
			PersonalToken:         "chmp_live_pi_smoke_test_token",
			AllowInsecureLoopback: true,
		},
	}, CallbackFuncs{})
	elapsed := time.Since(mcpStart)
	if err != nil {
		t.Fatalf("live pi MCP StartSession failed after %s: %v", elapsed, err)
	}
	piH := mcpHandle.(*piSessionHandle)
	if err := mcpHandle.Close(context.Background()); err != nil {
		t.Fatalf("live pi MCP Close failed: %v", err)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("live pi MCP get_state took %s, want < 3s", elapsed)
	}
	if stderr := piH.Stderr(); containsPackageInstallNoise(stderr) {
		t.Fatalf("live pi MCP stderr contained unexpected package install noise: %q", stderr)
	}
	t.Logf("live pi MCP get_state handshake completed cleanly in %s", elapsed)
}

func containsPackageInstallNoise(s string) bool {
	for _, needle := range []string{"added ", "packages in", "Cloning into"} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
