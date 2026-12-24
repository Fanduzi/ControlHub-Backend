package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestConsoleAssistantActionAndPageAssistantValidationAndInstructions(t *testing.T) {
	if err := ValidateAction(ActionConsoleAssistant); err != nil {
		t.Fatalf("ValidateAction(console_assistant) = %v", err)
	}
	if err := ValidateContextKind(ContextKindPageAssistant); err != nil {
		t.Fatalf("ValidateContextKind(page_assistant) = %v", err)
	}

	validEnvs := []string{
		`{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}`,
		`{"schema":"controlhub.agent-context/v1","kind":"page_assistant","path":"/query","environment":{"id":1},"subject":{"pageTitle":"Query Workbench","environmentName":"staging","summary":"Inspecting slow SQL"}}`,
		`{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"subject":"nested-ok"}}`,
	}
	for _, raw := range validEnvs {
		if err := ValidateContextEnvelope(ActionConsoleAssistant, json.RawMessage(raw)); err != nil {
			t.Errorf("ValidateContextEnvelope valid %s: %v", raw, err)
		}
	}

	invalidCases := []struct {
		name   string
		action Action
		raw    string
	}{
		{"wrong action for page_assistant", ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}`},
		{"wrong kind for console_assistant", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":1}`},
		{"non-object subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":["a"]}`},
		{"explicit null subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":null}`},
		{"duplicate key null last", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{},"subject":null}`},
		{"duplicate key null first", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":null,"subject":{}}`},
		{"duplicate key secret before null", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"password":"secret"},"subject":null}`},
		{"duplicate key secret before empty object", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"password":"secret"},"subject":{}}`},
		{"duplicate key case-folded Subject before subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","Subject":null,"subject":{}}`},
		{"duplicate key case-folded SUBJECT after subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{},"SUBJECT":null}`},
		{"duplicate key unicode escaped subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","\u0073ubject":null,"subject":{}}`},
		{"duplicate key unicode folded long-s subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","\u017fubject":null,"subject":{}}`},
		{"password field in subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"password":"secret"}}`},
		{"dsn field in subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"dsn":"mysql://root:pw@host/db"}}`},
		{"nested personalToken in subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"meta":{"personal_token":"chmp_abc"}}}`},
		{"apiKey field in subject", ActionConsoleAssistant, `{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"apiKey":"sk-123"}}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateContextEnvelope(tc.action, json.RawMessage(tc.raw))
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("expected ErrBadRequest for %s, got %v", tc.name, err)
			}
		})
	}

	// ActionConsoleAssistant leaves AllowedTools empty so controlhub-mcp exposes all 38 governed tools.
	if tools := MCPToolsForAction(ActionConsoleAssistant); tools != nil {
		t.Fatalf("MCPToolsForAction(console_assistant) = %v, want nil (all 38 governed tools)", tools)
	}

	instrWithMCP := BuildDeveloperInstructions(ActionConsoleAssistant, "controlhub_bridge_abc")
	for _, want := range []string{
		"console_assistant",
		"controlhub_bridge_abc",
		"38",
		"slow-query evidence must come from supplied page context",
		"[[WALKTHROUGH:<guideId>|<label>]]",
		"[[NAVIGATE:<path>|<label>]]",
		"[[SQL_DRAFT:<sql>]]",
		"Read-only and draft boundary",
	} {
		if !strings.Contains(instrWithMCP, want) {
			t.Errorf("console_assistant instructions (MCP on) missing %q:\n%s", want, instrWithMCP)
		}
	}

	instrNoMCP := DeveloperInstructionsForAction(ActionConsoleAssistant, false)
	if !strings.Contains(instrNoMCP, "console_assistant") || !strings.Contains(instrNoMCP, "No ControlHub MCP server is configured") {
		t.Fatalf("unexpected console_assistant instructions (MCP off):\n%s", instrNoMCP)
	}
}

func TestSessionManagerReportsMCPAvailableForPi(t *testing.T) {
	wsDir := canonicalTempDir(t)
	var mu sync.Mutex
	var captured SessionStartRequest
	rt := &fakeRuntime{
		id:          "pi",
		displayName: "Pi Coding Agent",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			mu.Lock()
			captured = req
			mu.Unlock()
			return &fakeHandle{cb: cb, sessionID: req.SessionID}, nil
		},
	}
	wsReg, err := NewWorkspaceRegistry([]string{wsDir})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes:   []Runtime{rt},
		Workspaces: wsReg,
		MCPConfig: MCPConfig{
			Command:               "/usr/local/bin/controlhub-mcp",
			URL:                   "http://127.0.0.1:18780",
			PersonalToken:         "chmp_pi_session_mgr_token",
			AllowInsecureLoopback: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "test_done")

	info, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_1",
		AdapterID:     "pi",
		Action:        ActionConsoleAssistant,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"pageTitle":"Overview"}}`),
	})
	if err != nil {
		t.Fatalf("CreateSession(pi): %v", err)
	}
	mu.Lock()
	gotReq := captured
	mu.Unlock()
	if !gotReq.MCPConfig.Configured() || len(gotReq.MCPConfig.AllowedTools) != 0 {
		t.Fatalf("expected Pi session to receive full configured MCPConfig, got %+v", gotReq.MCPConfig)
	}

	replay, sub, _, hub, err := mgr.SubscribeEvents("auth_1", info.SessionID, 0)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	if sub != nil {
		hub.Unsubscribe(sub)
	}
	if len(replay) == 0 || replay[0].Type != EventSessionReady {
		t.Fatalf("expected session.ready event, got %+v", replay)
	}
	var ready struct {
		Adapter      string `json:"adapter"`
		MCPAvailable bool   `json:"mcpAvailable"`
	}
	if err := json.Unmarshal(replay[0].Payload, &ready); err != nil {
		t.Fatalf("unmarshal session.ready payload: %v", err)
	}
	if ready.Adapter != "pi" || !ready.MCPAvailable {
		t.Fatalf("session.ready = %+v, want adapter=pi mcpAvailable=true", ready)
	}
}

func TestServerMCPConfigureDeleteHotReloadPersistenceAndConcurrency(t *testing.T) {
	stateDir := t.TempDir()
	fakeMCP, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var startedReqs []SessionStartRequest
	rt := &fakeRuntime{
		id:          "pi",
		displayName: "Pi Coding Agent",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			mu.Lock()
			startedReqs = append(startedReqs, req)
			mu.Unlock()
			return &fakeHandle{cb: cb, sessionID: req.SessionID}, nil
		},
	}

	newBridge := func(pairCode, mcpBin string) (*Server, *httptest.Server) {
		srv, err := NewServer(Config{
			AllowedOrigins:     []string{"http://localhost:3000"},
			Runtimes:           []Runtime{rt},
			MCPBin:             mcpBin,
			PairingCode:        pairCode,
			PersistentPairing:  true,
			StateDir:           stateDir,
			MaxSessionsPerAuth: 16,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		return srv, httptest.NewServer(srv.Handler())
	}

	// 1. Missing MCP binary reports mcpBinaryAvailable=false and mcpUnavailableReason=mcp_binary_not_found.
	missingBinPath := filepath.Join(t.TempDir(), "does-not-exist-controlhub-mcp")
	srvMissing, tsMissing := newBridge("CHB-MISSINGMCPBIN12345678", missingBinPath)
	tokMissing := pairTestBridge(t, tsMissing.URL, "CHB-MISSINGMCPBIN12345678")
	rCapsMissing := bridgeHTTPReq(t, tsMissing.URL, http.MethodGet, "/v1/capabilities", tokMissing, "")
	var capsMissing BridgeCapabilities
	_ = json.NewDecoder(rCapsMissing.Body).Decode(&capsMissing)
	rCapsMissing.Body.Close()
	if capsMissing.MCPConfigured || capsMissing.MCPBinaryAvailable || capsMissing.MCPUnavailableReason != "mcp_binary_not_found" || capsMissing.MCPToolCount != 0 {
		t.Fatalf("unexpected capabilities with missing mcp bin: %+v", capsMissing)
	}
	rCfgMissing := bridgeHTTPReq(t, tsMissing.URL, http.MethodPost, "/v1/mcp/configure", tokMissing,
		`{"mcpUrl":"http://127.0.0.1:18780","personalToken":"chmp_valid_token_abc","allowInsecureLoopback":true}`)
	rCfgMissing.Body.Close()
	if rCfgMissing.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /v1/mcp/configure with missing binary = %d, want 400", rCfgMissing.StatusCode)
	}
	_ = srvMissing.Close(context.Background())
	tsMissing.Close()

	// 2. Normal bridge with available MCP binary but no initial token.
	srv1, ts1 := newBridge("CHB-MCPHOTRELOADTEST12345", fakeMCP)
	tok := pairTestBridge(t, ts1.URL, "CHB-MCPHOTRELOADTEST12345")

	// Unauthenticated POST/DELETE rejected with 401.
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		body := ""
		if method == http.MethodPost {
			body = `{"mcpUrl":"http://127.0.0.1:18780","personalToken":"chmp_x","allowInsecureLoopback":true}`
		}
		r := bridgeHTTPReq(t, ts1.URL, method, "/v1/mcp/configure", "", body)
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s /v1/mcp/configure = %d, want 401", method, r.StatusCode)
		}
	}

	// Initial capabilities: not configured, binary available, missing_token.
	rInitCaps := bridgeHTTPReq(t, ts1.URL, http.MethodGet, "/v1/capabilities", tok, "")
	var initCaps BridgeCapabilities
	_ = json.NewDecoder(rInitCaps.Body).Decode(&initCaps)
	rInitCaps.Body.Close()
	if initCaps.MCPConfigured || !initCaps.MCPBinaryAvailable || initCaps.MCPUnavailableReason != "missing_token" || initCaps.MCPToolCount != 0 {
		t.Fatalf("unexpected initial capabilities: %+v", initCaps)
	}

	// Validation rejections -> 400 bad_request, zero secret leak!
	const invalidToken = "bad_prefix_never_echo_this_secret_value"
	for name, body := range map[string]string{
		"unknown field":        `{"mcpUrl":"http://127.0.0.1:18780","personalToken":"chmp_ok","allowInsecureLoopback":true,"extra":1}`,
		"invalid token prefix": `{"mcpUrl":"http://127.0.0.1:18780","personalToken":"` + invalidToken + `","allowInsecureLoopback":true}`,
		"http without opt-in":  `{"mcpUrl":"http://127.0.0.1:18780","personalToken":"chmp_ok","allowInsecureLoopback":false}`,
		"non-loopback http":    `{"mcpUrl":"http://example.com:8080","personalToken":"chmp_ok","allowInsecureLoopback":true}`,
		"url with path":        `{"mcpUrl":"https://controlhub.internal/api","personalToken":"chmp_ok"}`,
	} {
		r := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/mcp/configure", tok, body)
		rawBody, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400 (body=%s)", name, r.StatusCode, string(rawBody))
		}
		if strings.Contains(string(rawBody), invalidToken) {
			t.Fatalf("%s leaked token in error response: %s", name, string(rawBody))
		}
	}

	// Persistence write failure -> 500 internal_error, live state remains unconfigured!
	srv1.mcpMu.Lock()
	srv1.saveMCPEnvHook = func() error { return errors.New("disk full") }
	srv1.mcpMu.Unlock()

	const validToken1 = "chmp_hotreload_token_one_123456"
	rWriteFail := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"http://127.0.0.1:18780","personalToken":"`+validToken1+`","allowInsecureLoopback":true}`)
	rWriteFail.Body.Close()
	if rWriteFail.StatusCode != http.StatusInternalServerError {
		t.Fatalf("persistence write failure status = %d, want 500", rWriteFail.StatusCode)
	}
	if srv1.Capabilities().MCPConfigured {
		t.Fatal("failed persistence write must not mark MCP configured in memory")
	}

	// Clear fault hook -> valid POST /v1/mcp/configure succeeds, persists 0600 mcp.env, and hot-reloads!
	srv1.mcpMu.Lock()
	srv1.saveMCPEnvHook = nil
	srv1.mcpMu.Unlock()

	rCfg := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"http://127.0.0.1:18780","personalToken":"`+validToken1+`","allowInsecureLoopback":true}`)
	var cfgCaps BridgeCapabilities
	if err := json.NewDecoder(rCfg.Body).Decode(&cfgCaps); err != nil {
		t.Fatal(err)
	}
	rCfg.Body.Close()
	if rCfg.StatusCode != http.StatusOK || !cfgCaps.MCPConfigured || cfgCaps.MCPToolCount != 38 || !cfgCaps.MCPBinaryAvailable || cfgCaps.MCPUnavailableReason != "" {
		t.Fatalf("POST /v1/mcp/configure = %d caps=%+v", rCfg.StatusCode, cfgCaps)
	}

	// Verify 0600 mcp.env created on disk.
	envFilePath := filepath.Join(stateDir, mcpEnvFilename)
	envInfo, err := os.Stat(envFilePath)
	if err != nil {
		t.Fatalf("stat mcp.env: %v", err)
	}
	if runtime.GOOS != "windows" && envInfo.Mode().Perm() != 0o600 {
		t.Fatalf("mcp.env mode = %o, want 0600", envInfo.Mode().Perm())
	}

	// Immediately create a console_assistant session -> gets live MCPConfig without bridge restart!
	rSess := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"pageTitle":"Query Workbench"}}}`)
	var sessOut struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.NewDecoder(rSess.Body).Decode(&sessOut)
	rSess.Body.Close()
	if rSess.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/sessions after MCP configure = %d, want 201", rSess.StatusCode)
	}
	mu.Lock()
	if len(startedReqs) != 1 || !startedReqs[0].MCPConfig.Configured() || startedReqs[0].MCPConfig.PersonalToken != validToken1 {
		mu.Unlock()
		t.Fatalf("session did not receive hot-reloaded MCPConfig: %+v", startedReqs)
	}
	mu.Unlock()

	// Concurrent stress test under -race: parallel configure + capabilities + create/delete session.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokVal := fmt.Sprintf("chmp_concurrent_tok_%d_abcdef", idx)
			resp := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/mcp/configure", tok,
				`{"mcpUrl":"https://controlhub.internal","personalToken":"`+tokVal+`","allowInsecureLoopback":false}`)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()

			cResp := bridgeHTTPReq(t, ts1.URL, http.MethodGet, "/v1/capabilities", tok, "")
			_, _ = io.Copy(io.Discard, cResp.Body)
			cResp.Body.Close()

			sResp := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/sessions", tok,
				`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
			var sInfo struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.NewDecoder(sResp.Body).Decode(&sInfo)
			sResp.Body.Close()
			if sInfo.SessionID != "" {
				dResp := bridgeHTTPReq(t, ts1.URL, http.MethodDelete, "/v1/sessions/"+sInfo.SessionID, tok, "")
				dResp.Body.Close()
			}
		}(i)
	}
	wg.Wait()

	// Re-apply known token before simulating restart.
	const validToken2 = "chmp_persisted_across_restart_999"
	rCfg2 := bridgeHTTPReq(t, ts1.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"http://127.0.0.1:18780","personalToken":"`+validToken2+`","allowInsecureLoopback":true}`)
	rCfg2.Body.Close()
	if rCfg2.StatusCode != http.StatusOK {
		t.Fatalf("re-configure before restart = %d", rCfg2.StatusCode)
	}

	_ = srv1.Close(context.Background())
	ts1.Close()

	// 3. Simulate restart -> automatically reloads <stateDir>/mcp.env!
	srv2, ts2 := newBridge("CHB-MCPHOTRELOADRESTART99", fakeMCP)
	defer func() {
		_ = srv2.Close(context.Background())
		ts2.Close()
	}()
	rReloadedCaps := bridgeHTTPReq(t, ts2.URL, http.MethodGet, "/v1/capabilities", tok, "")
	var reloadedCaps BridgeCapabilities
	_ = json.NewDecoder(rReloadedCaps.Body).Decode(&reloadedCaps)
	rReloadedCaps.Body.Close()
	if rReloadedCaps.StatusCode != http.StatusOK || !reloadedCaps.MCPConfigured || reloadedCaps.MCPToolCount != 38 {
		t.Fatalf("capabilities after restart = %d %+v, want mcpConfigured=true toolCount=38", rReloadedCaps.StatusCode, reloadedCaps)
	}

	// 4. DELETE /v1/mcp/configure disk removal failure -> 500 internal_error, memory cleared.
	srv2.mcpMu.Lock()
	srv2.removeMCPEnvHook = func() error { return errors.New("permission denied") }
	srv2.mcpMu.Unlock()
	rDelFail := bridgeHTTPReq(t, ts2.URL, http.MethodDelete, "/v1/mcp/configure", tok, "")
	rDelFail.Body.Close()
	if rDelFail.StatusCode != http.StatusInternalServerError {
		t.Fatalf("DELETE /v1/mcp/configure removal failure = %d, want 500", rDelFail.StatusCode)
	}
	if srv2.Capabilities().MCPConfigured {
		t.Fatal("DELETE /v1/mcp/configure must clear in-memory MCP even when disk removal fails")
	}

	// Retry DELETE /v1/mcp/configure after transient failure clears -> 200 OK and removes mcp.env.
	srv2.mcpMu.Lock()
	srv2.removeMCPEnvHook = nil
	srv2.mcpMu.Unlock()
	rDelOK := bridgeHTTPReq(t, ts2.URL, http.MethodDelete, "/v1/mcp/configure", tok, "")
	var delCaps BridgeCapabilities
	_ = json.NewDecoder(rDelOK.Body).Decode(&delCaps)
	rDelOK.Body.Close()
	if rDelOK.StatusCode != http.StatusOK || delCaps.MCPConfigured || delCaps.MCPToolCount != 0 || !delCaps.MCPBinaryAvailable || delCaps.MCPUnavailableReason != "missing_token" {
		t.Fatalf("DELETE /v1/mcp/configure = %d %+v", rDelOK.StatusCode, delCaps)
	}
	if _, err := os.Stat(envFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected mcp.env removed after DELETE, stat err=%v", err)
	}

	// Subsequent session receives unconfigured MCPConfig.
	mu.Lock()
	beforeCount := len(startedReqs)
	mu.Unlock()
	rSessAfterDel := bridgeHTTPReq(t, ts2.URL, http.MethodPost, "/v1/sessions", tok,
		`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
	rSessAfterDel.Body.Close()
	if rSessAfterDel.StatusCode != http.StatusCreated {
		t.Fatalf("session after DELETE = %d, want 201", rSessAfterDel.StatusCode)
	}
	mu.Lock()
	lastReq := startedReqs[beforeCount]
	mu.Unlock()
	if lastReq.MCPConfig.Configured() {
		t.Fatalf("expected unconfigured MCPConfig after DELETE, got %+v", lastReq.MCPConfig)
	}
}

func TestLoadMCPEnvFilePermissionsTypeAndErrorPropagation(t *testing.T) {
	const tok = "chmp_env_perm_test_secret_98765"
	envBody := []byte(
		"CONTROLHUB_MCP_URL=http://127.0.0.1:18780\n" +
			"CONTROLHUB_PERSONAL_TOKEN=" + tok + "\n" +
			"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1\n",
	)

	// 1. Missing file (ENOENT) returns empty values and nil error.
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.env")
	vals, err := LoadMCPEnvFile(missingPath)
	if err != nil {
		t.Fatalf("LoadMCPEnvFile(ENOENT) error = %v, want nil", err)
	}
	if vals.URL != "" || vals.PersonalToken != "" || vals.AllowInsecureLoopback || vals.HasAllowInsecureLoopback {
		t.Fatalf("LoadMCPEnvFile(ENOENT) = %+v, want empty", vals)
	}

	// 2. Owner-only 0600 regular file loads cleanly.
	okPath := filepath.Join(t.TempDir(), "mcp.env")
	if err := os.WriteFile(okPath, envBody, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(okPath, 0o600); err != nil {
		t.Fatal(err)
	}
	vals, err = LoadMCPEnvFile(okPath)
	if err != nil {
		t.Fatalf("LoadMCPEnvFile(0600) error = %v", err)
	}
	if vals.URL != "http://127.0.0.1:18780" || vals.PersonalToken != tok || !vals.AllowInsecureLoopback || !vals.HasAllowInsecureLoopback {
		t.Fatalf("LoadMCPEnvFile(0600) = %+v", vals)
	}

	// 3. Group/other-readable files rejected on Unix without leaking secrets.
	if runtime.GOOS != "windows" {
		for _, mode := range []os.FileMode{0o644, 0o640, 0o604} {
			t.Run(fmt.Sprintf("mode_%04o", mode), func(t *testing.T) {
				badPath := filepath.Join(t.TempDir(), "mcp.env")
				if err := os.WriteFile(badPath, envBody, mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(badPath, mode); err != nil {
					t.Fatal(err)
				}
				_, err := LoadMCPEnvFile(badPath)
				if err == nil {
					t.Fatalf("LoadMCPEnvFile(%04o) succeeded, want error", mode)
				}
				if strings.Contains(err.Error(), tok) {
					t.Fatalf("LoadMCPEnvFile error leaked token: %v", err)
				}
				if !strings.Contains(err.Error(), "0600") {
					t.Fatalf("LoadMCPEnvFile(%04o) error = %v, want 0600 guidance", mode, err)
				}

				// NewServer must propagate the load error instead of silently ignoring it.
				srv, srvErr := NewServer(Config{
					AllowedOrigins: []string{"http://localhost:3000"},
					MCPEnvFile:     badPath,
				})
				if srvErr == nil {
					_ = srv.Close(context.Background())
					t.Fatalf("NewServer with %04o mcp.env succeeded, want error", mode)
				}
			})
		}
	}

	// 4. Non-regular file (directory) rejected by both LoadMCPEnvFile and NewServer.
	dirPath := filepath.Join(t.TempDir(), "not-a-regular-file")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPEnvFile(dirPath); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("LoadMCPEnvFile(dir) = %v, want regular file error", err)
	}
	if srv, srvErr := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		MCPEnvFile:     dirPath,
	}); srvErr == nil {
		_ = srv.Close(context.Background())
		t.Fatal("NewServer with directory MCPEnvFile succeeded, want error")
	}

	// 5. NewServer with ENOENT mcp.env succeeds cleanly.
	srv, err := NewServer(Config{
		AllowedOrigins: []string{"http://localhost:3000"},
		MCPEnvFile:     missingPath,
	})
	if err != nil {
		t.Fatalf("NewServer with ENOENT mcp.env error = %v, want nil", err)
	}
	_ = srv.Close(context.Background())
}

func TestServerMCPBinaryRemovalAndRestorationSyncedAcrossCapabilitiesRescanAndSessions(t *testing.T) {
	binDir := t.TempDir()
	backupDir := t.TempDir()
	mcpBinName := "controlhub-mcp"
	if runtime.GOOS == "windows" {
		mcpBinName += ".exe"
	}
	mcpBinPath := filepath.Join(binDir, mcpBinName)
	backupPath := filepath.Join(backupDir, mcpBinName)
	if err := os.WriteFile(mcpBinPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var startedReqs []SessionStartRequest
	rt := &fakeRuntime{
		id:          "pi",
		displayName: "Pi Coding Agent",
		available:   true,
		onStart: func(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (*fakeHandle, error) {
			mu.Lock()
			startedReqs = append(startedReqs, req)
			mu.Unlock()
			return &fakeHandle{cb: cb, sessionID: req.SessionID}, nil
		},
	}

	srv, err := NewServer(Config{
		AllowedOrigins:     []string{"http://localhost:3000"},
		Runtimes:           []Runtime{rt},
		MCPBin:             mcpBinPath,
		PairingCode:        "CHB-MCPRESCANREMOVE12345",
		MaxSessionsPerAuth: 16,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		_ = srv.Close(context.Background())
		ts.Close()
	}()

	tok := pairTestBridge(t, ts.URL, "CHB-MCPRESCANREMOVE12345")

	// Configure MCP while binary is present.
	rCfg := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/mcp/configure", tok,
		`{"mcpUrl":"http://127.0.0.1:18780","personalToken":"chmp_rescan_sync_tok_12345","allowInsecureLoopback":true}`)
	var cfgCaps BridgeCapabilities
	_ = json.NewDecoder(rCfg.Body).Decode(&cfgCaps)
	rCfg.Body.Close()
	if rCfg.StatusCode != http.StatusOK || !cfgCaps.MCPConfigured || !cfgCaps.MCPBinaryAvailable || cfgCaps.MCPToolCount != ControlHubMCPToolCount {
		t.Fatalf("configure = %d caps=%+v", rCfg.StatusCode, cfgCaps)
	}

	fetchCaps := func(method, path string) BridgeCapabilities {
		t.Helper()
		resp := bridgeHTTPReq(t, ts.URL, method, path, tok, "")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d", method, path, resp.StatusCode)
		}
		var caps BridgeCapabilities
		if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
			t.Fatal(err)
		}
		return caps
	}

	createSessionAndCheckMCP := func(wantConfigured bool) {
		t.Helper()
		mu.Lock()
		idx := len(startedReqs)
		mu.Unlock()

		resp := bridgeHTTPReq(t, ts.URL, http.MethodPost, "/v1/sessions", tok,
			`{"adapter":"pi","action":"console_assistant","context":{"schema":"controlhub.agent-context/v1","kind":"page_assistant"}}`)
		var out struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST /v1/sessions = %d, want 201", resp.StatusCode)
		}
		mu.Lock()
		req := startedReqs[idx]
		mu.Unlock()
		if req.MCPConfig.Configured() != wantConfigured {
			t.Fatalf("session MCPConfig.Configured() = %v, want %v (%+v)", req.MCPConfig.Configured(), wantConfigured, req.MCPConfig)
		}
		dResp := bridgeHTTPReq(t, ts.URL, http.MethodDelete, "/v1/sessions/"+out.SessionID, tok, "")
		dResp.Body.Close()
	}

	// 1. Before removal: session gets MCP.
	createSessionAndCheckMCP(true)

	// 2. Remove configured binary -> Rescan, Capabilities, and subsequent sessions all report unavailable.
	if err := os.Rename(mcpBinPath, backupPath); err != nil {
		t.Fatal(err)
	}
	rescanRemoved := fetchCaps(http.MethodPost, "/v1/rescan")
	if rescanRemoved.MCPConfigured || rescanRemoved.MCPBinaryAvailable || rescanRemoved.MCPToolCount != 0 || rescanRemoved.MCPUnavailableReason != "mcp_binary_not_found" {
		t.Fatalf("rescan after removal = %+v, want unconfigured mcp_binary_not_found", rescanRemoved)
	}
	capsRemoved := fetchCaps(http.MethodGet, "/v1/capabilities")
	if capsRemoved.MCPConfigured || capsRemoved.MCPBinaryAvailable || capsRemoved.MCPToolCount != 0 || capsRemoved.MCPUnavailableReason != "mcp_binary_not_found" {
		t.Fatalf("capabilities after removal = %+v, want unconfigured mcp_binary_not_found", capsRemoved)
	}
	createSessionAndCheckMCP(false)

	// 3. Restore configured binary -> Rescan, Capabilities, and subsequent sessions recover MCP cleanly.
	if err := os.Rename(backupPath, mcpBinPath); err != nil {
		t.Fatal(err)
	}
	rescanRestored := fetchCaps(http.MethodPost, "/v1/rescan")
	if !rescanRestored.MCPConfigured || !rescanRestored.MCPBinaryAvailable || rescanRestored.MCPToolCount != ControlHubMCPToolCount || rescanRestored.MCPUnavailableReason != "" {
		t.Fatalf("rescan after restoration = %+v, want configured with %d tools", rescanRestored, ControlHubMCPToolCount)
	}
	capsRestored := fetchCaps(http.MethodGet, "/v1/capabilities")
	if !capsRestored.MCPConfigured || !capsRestored.MCPBinaryAvailable || capsRestored.MCPToolCount != ControlHubMCPToolCount || capsRestored.MCPUnavailableReason != "" {
		t.Fatalf("capabilities after restoration = %+v, want configured with %d tools", capsRestored, ControlHubMCPToolCount)
	}
	createSessionAndCheckMCP(true)
}
