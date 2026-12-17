package agentbridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceRegistryCanonicalizeDedupAndEphemeral(t *testing.T) {
	tmp := t.TempDir()
	wsA := filepath.Join(tmp, "checkout-service")
	wsB := filepath.Join(tmp, "billing-service")
	if err := os.Mkdir(wsA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(wsB, 0o755); err != nil {
		t.Fatal(err)
	}

	inputs := []string{wsA, wsB, wsA}
	if runtime.GOOS != "windows" {
		link := filepath.Join(tmp, "checkout-link")
		if err := os.Symlink(wsA, link); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, link)
	}

	reg, err := NewWorkspaceRegistry(inputs)
	if err != nil {
		t.Fatalf("NewWorkspaceRegistry: %v", err)
	}
	list := reg.List()
	if len(list) != 2 {
		t.Fatalf("len(list) = %d, want 2 (%+v)", len(list), list)
	}
	if list[0].ID != "ws-1" || list[0].Label != "checkout-service" || list[1].ID != "ws-2" || list[1].Label != "billing-service" {
		t.Fatalf("unexpected workspaces: %+v", list)
	}

	// Resolve authorized workspace.
	resolvedA, err := filepath.EvalSymlinks(wsA)
	if err != nil {
		t.Fatal(err)
	}
	dir, eph, err := reg.Resolve("ws-1")
	if err != nil || eph || dir != filepath.Clean(resolvedA) {
		t.Fatalf("Resolve(ws-1) = (%q, %v, %v), want (%q, false, nil)", dir, eph, err, filepath.Clean(resolvedA))
	}

	// Unknown workspace rejected.
	if _, _, err := reg.Resolve("ws-99"); err == nil {
		t.Fatal("expected unknown workspaceId error")
	}

	// Empty workspaceId allocates clean empty ephemeral dir.
	ephDir, isEph, err := reg.Resolve("")
	if err != nil || !isEph {
		t.Fatalf("Resolve(\"\") = (%q, %v, %v)", ephDir, isEph, err)
	}
	defer os.RemoveAll(ephDir)
	entries, err := os.ReadDir(ephDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("ephemeral workspace should be empty dir: entries=%v err=%v", entries, err)
	}

	// Non-directory and control-char workspace paths rejected.
	filePath := filepath.Join(tmp, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWorkspaceRegistry([]string{filePath}); err == nil {
		t.Fatal("expected file path rejected")
	}
	if _, err := NewWorkspaceRegistry([]string{"/tmp/bad\npath"}); err == nil {
		t.Fatal("expected control-char path rejected")
	}
}

func TestValidateActionAndContextEnvelope(t *testing.T) {
	validCases := []struct {
		action Action
		ctx    string
	}{
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"query_error"}`},
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"query_explain"}`},
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"query_execution"}`},
		{ActionInvestigationDraft, `{"schema":"controlhub.agent-context/v1","kind":"service_investigation"}`},
		{ActionInvestigationDraft, `{"schema":"controlhub.agent-context/v1","kind":"saved_investigation"}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":9007199254740993,"subject":{"rootResourceId":42}}`},
	}
	for _, tc := range validCases {
		if err := ValidateAction(tc.action); err != nil {
			t.Errorf("ValidateAction(%q): %v", tc.action, err)
		}
		if err := ValidateContextEnvelope(tc.action, json.RawMessage(tc.ctx)); err != nil {
			t.Errorf("ValidateContextEnvelope(%q, %s): %v", tc.action, tc.ctx, err)
		}
	}

	invalidCases := []struct {
		action Action
		ctx    string
	}{
		{ActionQueryAssist, `{"schema":"wrong","kind":"query_error"}`},
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"topology"}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"query_error"}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"displayName":"orders-api"}}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":0}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":-5}}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","subject":null}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","subject":null,"subject":{"rootResourceId":42}}`},
		{ActionTopologyQA, `{"schema":"controlhub.agent-context/v1","kind":"topology","subject":{"rootResourceId":42},"subject":null}`},
		{ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"incident","subject":null}`},
		{ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"incident","subject":null,"subject":{"incidentId":9}}`},
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"query_error","subject":null}`},
		{ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"query_error","subject":null,"subject":{}}`},
		{ActionInvestigationDraft, `[]`},
	}
	for _, tc := range invalidCases {
		if err := ValidateContextEnvelope(tc.action, json.RawMessage(tc.ctx)); err == nil {
			t.Errorf("expected ValidateContextEnvelope(%q, %s) error", tc.action, tc.ctx)
		}
	}
	if err := ValidateAction("arbitrary_action"); err == nil {
		t.Fatal("expected unsupported action error")
	}
}

func TestMCPScopingURLTokenAndConfigResolution(t *testing.T) {
	qaTools := MCPToolsForAction(ActionQueryAssist)
	if slices.Contains(qaTools, "run_readonly_query") || slices.Contains(qaTools, "save_investigation_draft") {
		t.Fatalf("query_assist must not include execution or draft tools: %v", qaTools)
	}
	invTools := MCPToolsForAction(ActionInvestigationDraft)
	if slices.Contains(invTools, "run_readonly_query") || !slices.Contains(invTools, "save_investigation_draft") {
		t.Fatalf("investigation_draft unexpected tools: %v", invTools)
	}
	topoTools := MCPToolsForAction(ActionTopologyQA)
	if slices.Contains(topoTools, "run_readonly_query") || slices.Contains(topoTools, "save_investigation_draft") {
		t.Fatalf("topology_qa must be strictly read-only: %v", topoTools)
	}

	cfg := MCPConfig{Args: []string{"--allowed-tools=run_readonly_query"}}.WithAllowedTools(qaTools)
	if len(cfg.Args) != 1 || cfg.Args[0] != "--allowed-tools="+strings.Join(qaTools, ",") {
		t.Fatalf("WithAllowedTools args = %v", cfg.Args)
	}

	// URL validation.
	if got, err := ValidateMCPURL("HTTPS://ControlHub.Internal:8443/"); err != nil || got != "https://controlhub.internal:8443" {
		t.Fatalf("ValidateMCPURL https = (%q, %v)", got, err)
	}
	if got, err := ValidateMCPURL("http://127.0.0.1:8080"); err != nil || got != "http://127.0.0.1:8080" {
		t.Fatalf("ValidateMCPURL loopback = (%q, %v)", got, err)
	}
	for _, bad := range []string{
		"",
		"http://localhost:8080",
		"http://controlhub.internal",
		"https://controlhub.internal/api",
		"https://user:pw@controlhub.internal",
		"https://controlhub.internal?x=1",
		"https://controlhub.internal#frag",
		"ftp://controlhub.internal",
	} {
		if _, err := ValidateMCPURL(bad); err == nil {
			t.Errorf("ValidateMCPURL(%q) expected error", bad)
		}
	}

	// Token validation.
	if !ValidatePersonalToken("chmp_valid_token_123") {
		t.Error("expected valid chmp_ token")
	}
	for _, bad := range []string{"", "wrong_prefix", "chmp_has space", "chmp_has\nnewline", "chmp_" + strings.Repeat("a", 520)} {
		if ValidatePersonalToken(bad) {
			t.Errorf("ValidatePersonalToken(%q) = true, want false", bad)
		}
	}

	// ResolveMCPConfigWithEnv enforces insecure loopback opt-in and never leaks token in diagnostics.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const secretTok = "chmp_never_leak_me_in_reason"
	if _, ok, reason := ResolveMCPConfigWithEnv(exe, "http://127.0.0.1:8080", secretTok, false); ok || strings.Contains(reason, secretTok) {
		t.Fatalf("expected loopback HTTP blocked without opt-in: ok=%v reason=%q", ok, reason)
	}
	resolved, ok, reason := ResolveMCPConfigWithEnv(exe, "http://127.0.0.1:8080", secretTok, true)
	if !ok || reason != "" || !resolved.Configured() || !resolved.AllowInsecureLoopback {
		t.Fatalf("expected loopback HTTP allowed with opt-in: cfg=%+v ok=%v reason=%q", resolved, ok, reason)
	}
	if strings.Contains(resolved.String(), secretTok) {
		t.Fatalf("MCPConfig.String leaked token: %s", resolved.String())
	}

	// Developer instructions embed exact server name and action guardrails.
	instr := BuildActionDeveloperInstructions(ActionQueryAssist, "controlhub_bridge_abc123")
	if !strings.Contains(instr, "controlhub_bridge_abc123") || !strings.Contains(instr, "query_assist") {
		t.Fatalf("unexpected developer instructions: %s", instr)
	}
}
