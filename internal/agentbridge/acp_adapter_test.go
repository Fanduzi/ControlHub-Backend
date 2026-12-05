package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestACPAdapterAvailabilityAndDisplayName(t *testing.T) {
	// 1. Unconfigured (--acp-cmd omitted)
	rtEmpty := NewACPRuntime(ACPRuntimeConfig{})
	if rtEmpty.ID() != "acp" || rtEmpty.DisplayName() != "ACP agent" {
		t.Fatalf("unexpected unconfigured identity: id=%q display=%q", rtEmpty.ID(), rtEmpty.DisplayName())
	}
	if avail, reason := rtEmpty.Available(); avail || !strings.Contains(reason, "--acp-cmd") {
		t.Fatalf("expected unconfigured unavailable reason mentioning --acp-cmd, got (%v, %q)", avail, reason)
	}
	if _, err := rtEmpty.StartSession(context.Background(), SessionStartRequest{}, nil); !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("expected ErrAdapterUnavailable, got %v", err)
	}

	// 2. Configured with executable path
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "opencode")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rtOK := NewACPRuntime(ACPRuntimeConfig{Command: fakeBin, Args: []string{"acp"}})
	if rtOK.DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("displayName = %q, want %q", rtOK.DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtOK.Available(); !avail || reason != "" {
		t.Fatalf("expected available=true, got (%v, %q)", avail, reason)
	}

	// 3. Configured with missing binary
	rtMissing := NewACPRuntime(ACPRuntimeConfig{Command: "controlhub-definitely-missing-acp-bin"})
	if avail, reason := rtMissing.Available(); avail || reason == "" {
		t.Fatalf("expected missing ACP command unavailable, got (%v, %q)", avail, reason)
	}
}

func TestACPAdapterRejectsUnsupportedProtocolVersion(t *testing.T) {
	wsDir := t.TempDir()
	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:  os.Args[0],
		Args:     []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv: []string{"GO_WANT_ACP_HELPER=1", "ACP_PROTOCOL_VERSION=99"},
	})
	_, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_acp_badver",
		WorkspaceDir: wsDir,
		Action:       ActionQueryAssist,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	}, CallbackFuncs{})
	if err == nil || !strings.Contains(err.Error(), "protocolVersion 99") {
		t.Fatalf("expected unsupported protocolVersion error, got %v", err)
	}
}

func TestACPAdapterFullProtocolStreamingPermissionsAndCancel(t *testing.T) {
	const token = "chmp_acp_secret_only_in_session_new_888"
	wsDir := t.TempDir()

	// Ensure parent env secret does NOT leak into ACP child's general env.
	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", "chmp_parent_env_must_be_stripped")
	t.Setenv("CONTROLHUB_MCP_URL", "https://stale.example")

	eventCh := make(chan BridgeEvent, 128)
	var apprMu sync.Mutex
	var apprHandler func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

	cb := CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			eventCh <- ev
		},
		RequestApprovalFunc: func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			apprMu.Lock()
			fn := apprHandler
			apprMu.Unlock()
			if fn != nil {
				return fn(ctx, req)
			}
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		},
	}

	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:  os.Args[0],
		Args:     []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv: []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=1", "ACP_EXPECT_TOKEN=" + token},
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_acp_proto",
		WorkspaceDir:          wsDir,
		Action:                ActionInvestigationDraft,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"service_investigation"}`),
		DeveloperInstructions: "Correlate telemetry and code safely.",
		MCPConfig: MCPConfig{
			Command:       "/usr/local/bin/controlhub-mcp",
			URL:           "https://controlhub.internal",
			PersonalToken: token,
		},
	}, cb)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	waitEvent := func(want EventType) BridgeEvent {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-eventCh:
				if strings.Contains(string(ev.Payload), token) {
					t.Fatalf("ACP event %s leaked token: %s", ev.Type, string(ev.Payload))
				}
				if ev.Type == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for ACP event %s", want)
			}
		}
	}

	// --- Scenario 1: Async StartTurn returns immediately; streaming session/update order preserved ---
	turnID, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "stream-full"})
	if err != nil {
		t.Fatalf("StartTurn(stream-full): %v", err)
	}
	if !strings.HasPrefix(turnID, "turn_") {
		t.Fatalf("unexpected turnID %q", turnID)
	}

	var turnEvents []BridgeEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-eventCh:
			if strings.Contains(string(ev.Payload), token) {
				t.Fatalf("event %s leaked token: %s", ev.Type, string(ev.Payload))
			}
			turnEvents = append(turnEvents, ev)
			if ev.Type == EventTurnCompleted {
				goto doneStream
			}
		case <-deadline:
			t.Fatalf("timed out waiting for ACP turn.completed; got %d events", len(turnEvents))
		}
	}
doneStream:
	// First event must be turn.started and last must be turn.completed (causal ordering preserved!).
	if len(turnEvents) < 6 || turnEvents[0].Type != EventTurnStarted || turnEvents[len(turnEvents)-1].Type != EventTurnCompleted {
		t.Fatalf("unexpected ACP event sequence: %+v", turnEvents)
	}
	var msgBuf, thoughtBuf strings.Builder
	var sawToolStart, sawToolProg, sawToolDoneOK, sawToolDoneFail bool
	for _, ev := range turnEvents {
		switch ev.Type {
		case EventMessageDelta:
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			msgBuf.WriteString(p.Delta)
		case EventReasoningDelta:
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			thoughtBuf.WriteString(p.Delta)
		case EventToolStarted:
			sawToolStart = true
		case EventToolProgress:
			sawToolProg = true
		case EventToolCompleted:
			var p struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if p.Status == "completed" {
				sawToolDoneOK = true
			}
			if p.Status == "failed" {
				sawToolDoneFail = true
			}
		}
	}
	if msgBuf.String() != "Root cause identified." || thoughtBuf.String() != "Checking dependency latency." {
		t.Fatalf("unexpected text/thought: msg=%q thought=%q", msgBuf.String(), thoughtBuf.String())
	}
	if !sawToolStart || !sawToolProg || !sawToolDoneOK || !sawToolDoneFail {
		t.Fatalf("missing tool updates: start=%v prog=%v ok=%v fail=%v", sawToolStart, sawToolProg, sawToolDoneOK, sawToolDoneFail)
	}

	// --- Scenario 2: session/request_permission option validation & unknown method -32601 ---
	permStep := 0
	apprMu.Lock()
	apprHandler = func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		permStep++
		if req.Kind != ApprovalKindPermission || len(req.Options) != 4 {
			t.Errorf("unexpected permission request #%d: %+v", permStep, req)
		}
		switch permStep {
		case 1:
			// Explicit allow_once
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt_allow_once"}, nil
		case 2:
			// Empty optionId -> must fall back to first allow_once (never allow_always!)
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		case 3:
			// Mismatched optionId (approve with reject_once) -> MUST fail closed to cancelled!
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt_reject_once"}, nil
		case 4:
			// Explicit reject_always
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: "opt_reject_always"}, nil
		case 5:
			// Empty decline optionId -> falls back to first reject_once
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		default:
			// Timeout/error -> cancelled
			return ApprovalDecision{Decision: ApprovalDecline}, ErrApprovalTimeout
		}
	}
	apprMu.Unlock()

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "permissions"}); err != nil {
		t.Fatalf("StartTurn(permissions): %v", err)
	}
	permCompleted := waitEvent(EventTurnCompleted)
	var permPayload struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(permCompleted.Payload, &permPayload)
	if permPayload.StopReason != "end_turn" {
		t.Fatalf("permissions turn stopReason = %q, want end_turn", permPayload.StopReason)
	}

	// --- Scenario 3: CancelTurn sends session/cancel notification AND cancels pending permission with { outcome: { outcome: "cancelled" } } ---
	permBlocked := make(chan struct{}, 1)
	apprMu.Lock()
	apprHandler = func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		permBlocked <- struct{}{}
		<-ctx.Done()
		return ApprovalDecision{Decision: ApprovalCancel}, ctx.Err()
	}
	apprMu.Unlock()

	cancelTurnID, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "cancel-while-permission"})
	if err != nil {
		t.Fatalf("StartTurn(cancel-while-permission): %v", err)
	}
	select {
	case <-permBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pending permission before CancelTurn")
	}

	if err := handle.CancelTurn(context.Background(), cancelTurnID); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	canceledEv := waitEvent(EventTurnCompleted)
	var cancelPayload struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(canceledEv.Payload, &cancelPayload)
	if cancelPayload.StopReason != "cancelled" {
		t.Fatalf("ACP cancel stopReason = %q, want cancelled", cancelPayload.StopReason)
	}

	// --- Scenario 4: Without MCP configured, session/new still sends mcpServers: [] ---
	rtNoMCP := NewACPRuntime(ACPRuntimeConfig{
		Command:  os.Args[0],
		Args:     []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv: []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
	})
	handleNoMCP, err := rtNoMCP.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_acp_nomcp",
		WorkspaceDir: wsDir,
		Action:       ActionTopologyQA,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("StartSession without MCP: %v", err)
	}
	if err := handleNoMCP.Close(context.Background()); err != nil {
		t.Fatalf("Close no-mcp handle: %v", err)
	}
}

func TestACPAdapterEndToEndHTTPAndSSE(t *testing.T) {
	const (
		origin      = "http://localhost:3000"
		pairingCode = "CHB-ACP-E2E-TEST-CODE"
		tokenSecret = "chmp_acp_e2e_secret_444"
	)
	wsDir := t.TempDir()

	acpRT := NewACPRuntime(ACPRuntimeConfig{
		Command:  os.Args[0],
		Args:     []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv: []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=1", "ACP_EXPECT_TOKEN=" + tokenSecret},
	})

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Workspaces:        []string{wsDir},
		Runtimes:          []Runtime{acpRT},
		PairingCode:       pairingCode,
		KeepaliveInterval: 30 * time.Second,
		MCPConfig: MCPConfig{
			Command:       "/usr/local/bin/controlhub-mcp",
			URL:           "https://controlhub.internal",
			PersonalToken: tokenSecret,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close(context.Background())

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Pair
	pairResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/pair", origin, "", map[string]string{
		"pairingCode": pairingCode,
	})
	pairBody, _ := io.ReadAll(pairResp.Body)
	pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK {
		t.Fatalf("pair status=%d body=%s", pairResp.StatusCode, string(pairBody))
	}
	var pairData struct {
		SessionToken string `json:"sessionToken"`
	}
	if err := json.Unmarshal(pairBody, &pairData); err != nil {
		t.Fatal(err)
	}

	// 2. Create ACP session
	sessResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, pairData.SessionToken, map[string]any{
		"adapter":     "acp",
		"workspaceId": "ws-1",
		"action":      "topology_qa",
		"context":     json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology","resourceId":42}`),
	})
	sessBody, _ := io.ReadAll(sessResp.Body)
	sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create ACP session status=%d body=%s", sessResp.StatusCode, string(sessBody))
	}
	var sessInfo SessionInfo
	if err := json.Unmarshal(sessBody, &sessInfo); err != nil {
		t.Fatal(err)
	}

	// 3. Open SSE stream
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/events?afterSeq=0", nil)
	sseReq.Header.Set("Origin", origin)
	sseReq.Header.Set("Authorization", "Bearer "+pairData.SessionToken)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer sseResp.Body.Close()

	// 4. Start turn that requests interactive permission
	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/turns", origin, pairData.SessionToken, map[string]any{
		"prompt": "e2e-permission",
	})
	turnBody, _ := io.ReadAll(turnResp.Body)
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start ACP turn status=%d body=%s", turnResp.StatusCode, string(turnBody))
	}

	// Expect session.ready, turn.started, tool.started, approval.requested
	preFrames, _ := readSSEFrames(t, sseResp.Body, 4)
	var approvalID string
	for _, f := range preFrames {
		if strings.Contains(f.Data, tokenSecret) {
			t.Fatalf("ACP SSE frame leaked secret: %s", f.Data)
		}
		if f.Event == string(EventApprovalRequested) {
			var env struct {
				Payload struct {
					ApprovalID string           `json:"approvalId"`
					Kind       string           `json:"kind"`
					Options    []ApprovalOption `json:"options"`
				} `json:"payload"`
			}
			if err := json.Unmarshal([]byte(f.Data), &env); err != nil {
				t.Fatal(err)
			}
			approvalID = env.Payload.ApprovalID
			if env.Payload.Kind != "permission" || len(env.Payload.Options) != 2 {
				t.Fatalf("unexpected ACP approval.requested payload: %s", f.Data)
			}
		}
	}
	if approvalID == "" {
		t.Fatalf("did not receive ACP approval.requested: %+v", preFrames)
	}

	// 5. Resolve approval via HTTP with opt_allow_once
	apprResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/approvals/"+approvalID, origin, pairData.SessionToken, map[string]string{
		"decision": "approve",
		"optionId": "opt_allow_once",
	})
	apprResp.Body.Close()
	if apprResp.StatusCode != http.StatusOK {
		t.Fatalf("resolve ACP approval status=%d, want 200", apprResp.StatusCode)
	}

	// Expect approval.resolved, tool.completed, message.delta, turn.completed
	postFrames, _ := readSSEFrames(t, sseResp.Body, 4)
	var sawDelta, sawCompleted bool
	for _, f := range postFrames {
		if strings.Contains(f.Data, tokenSecret) {
			t.Fatalf("ACP SSE frame leaked secret: %s", f.Data)
		}
		if f.Event == string(EventMessageDelta) && strings.Contains(f.Data, "opt_allow_once") {
			sawDelta = true
		}
		if f.Event == string(EventTurnCompleted) {
			sawCompleted = true
		}
	}
	if !sawDelta || !sawCompleted {
		t.Fatalf("missing expected post-permission ACP frames: %+v", postFrames)
	}

	// 6. Delete session cleanly
	delResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sessInfo.SessionID, origin, pairData.SessionToken, nil)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete ACP session status=%d, want 204", delResp.StatusCode)
	}
}

// TestACPHelperProcess is a deterministic stdio fake ACP v1 agent subprocess
// executed via os.Args[0] during ACP adapter tests.
func TestACPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_HELPER") != "1" {
		return
	}
	os.Exit(runACPHelperMain())
}

func runACPHelperMain() int {
	// Ensure CONTROLHUB_PERSONAL_TOKEN was stripped from ACP process's general env!
	if os.Getenv("CONTROLHUB_PERSONAL_TOKEN") != "" || os.Getenv("CONTROLHUB_MCP_URL") != "" {
		fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: CONTROLHUB_MCP_* leaked into ACP general process env\n")
		return 10
	}

	protoVer := 1
	if v := os.Getenv("ACP_PROTOCOL_VERSION"); v != "" {
		_, _ = fmt.Sscanf(v, "%d", &protoVer)
	}
	expectMCP := os.Getenv("ACP_EXPECT_MCP") == "1"
	expectToken := os.Getenv("ACP_EXPECT_TOKEN")

	var writeMu sync.Mutex
	sendJSON := func(v any) {
		b, _ := json.Marshal(v)
		b = append(b, '\n')
		writeMu.Lock()
		_, _ = os.Stdout.Write(b)
		writeMu.Unlock()
	}

	var respMu sync.Mutex
	agentRespCh := make(map[string]chan rpcWireMessage)
	registerAgentReq := func(id string) chan rpcWireMessage {
		ch := make(chan rpcWireMessage, 1)
		respMu.Lock()
		agentRespCh[id] = ch
		respMu.Unlock()
		return ch
	}

	cancelCh := make(chan string, 4)
	sessionID := "acp_sess_1"

	br := bufio.NewReaderSize(os.Stdin, 256*1024)
	for {
		line, err := readBoundedLine(br, maxJSONRPCLineBytes)
		if len(bytes.TrimSpace(line)) == 0 {
			if err != nil {
				return 0
			}
			continue
		}

		var msg rpcWireMessage
		if uErr := json.Unmarshal(line, &msg); uErr != nil {
			fmt.Fprintf(os.Stderr, "invalid json from client: %v\n", uErr)
			return 20
		}
		if msg.JSONRPC != "2.0" {
			fmt.Fprintf(os.Stderr, "client omitted jsonrpc 2.0: %q\n", msg.JSONRPC)
			return 21
		}

		// Response to agent -> client request.
		if msg.Method == "" && hasRPCID(msg.ID) {
			key, _ := canonicalRPCID(msg.ID)
			respMu.Lock()
			ch, ok := agentRespCh[key]
			delete(agentRespCh, key)
			respMu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			var p struct {
				ProtocolVersion    int `json:"protocolVersion"`
				ClientCapabilities struct {
					FS struct {
						ReadTextFile  bool `json:"readTextFile"`
						WriteTextFile bool `json:"writeTextFile"`
					} `json:"fs"`
					Terminal bool `json:"terminal"`
				} `json:"clientCapabilities"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if p.ProtocolVersion != 1 || p.ClientCapabilities.FS.ReadTextFile || p.ClientCapabilities.FS.WriteTextFile || p.ClientCapabilities.Terminal {
				fmt.Fprintf(os.Stderr, "invalid ACP initialize params: %+v\n", p)
				return 22
			}
			sendJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": protoVer,
				},
			})

		case "session/new":
			// Verify mcpServers is ALWAYS a JSON array and McpServerStdio has NO "type" field!
			var rawMap map[string]json.RawMessage
			if err := json.Unmarshal(msg.Params, &rawMap); err != nil {
				return 23
			}
			rawServers := bytes.TrimSpace(rawMap["mcpServers"])
			if len(rawServers) == 0 || rawServers[0] != '[' {
				fmt.Fprintf(os.Stderr, "mcpServers must be a JSON array, got: %s\n", string(rawServers))
				return 24
			}
			var serverMaps []map[string]json.RawMessage
			if err := json.Unmarshal(rawServers, &serverMaps); err != nil {
				return 25
			}
			if expectMCP {
				if len(serverMaps) != 1 {
					fmt.Fprintf(os.Stderr, "expected 1 mcpServer, got %d\n", len(serverMaps))
					return 26
				}
				if _, hasType := serverMaps[0]["type"]; hasType {
					fmt.Fprintf(os.Stderr, "McpServerStdio MUST NOT include type field: %s\n", string(rawServers))
					return 27
				}
				if string(bytes.TrimSpace(serverMaps[0]["args"])) != "[]" {
					fmt.Fprintf(os.Stderr, "McpServerStdio args must be [] not null: %s\n", string(serverMaps[0]["args"]))
					return 28
				}
				var srv struct {
					Name    string      `json:"name"`
					Command string      `json:"command"`
					Env     []acpEnvVar `json:"env"`
				}
				_ = json.Unmarshal(rawServers, &[]any{&srv})
				var servers []struct {
					Name    string      `json:"name"`
					Command string      `json:"command"`
					Env     []acpEnvVar `json:"env"`
				}
				_ = json.Unmarshal(rawServers, &servers)
				if len(servers) != 1 || servers[0].Name != "controlhub" || servers[0].Command == "" || len(servers[0].Env) != 2 {
					fmt.Fprintf(os.Stderr, "unexpected mcpServer entry: %+v\n", servers)
					return 29
				}
				envMap := map[string]string{}
				for _, e := range servers[0].Env {
					envMap[e.Name] = e.Value
				}
				if envMap["CONTROLHUB_MCP_URL"] != "https://controlhub.internal" || envMap["CONTROLHUB_PERSONAL_TOKEN"] != expectToken {
					fmt.Fprintf(os.Stderr, "unexpected mcpServer env vars\n")
					return 30
				}
			} else if len(serverMaps) != 0 {
				fmt.Fprintf(os.Stderr, "expected empty mcpServers [], got %d\n", len(serverMaps))
				return 31
			}

			sendJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId": sessionID,
				},
			})

		case "session/cancel":
			if hasRPCID(msg.ID) {
				fmt.Fprintf(os.Stderr, "session/cancel MUST be a notification without id\n")
				return 32
			}
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			select {
			case cancelCh <- p.SessionID:
			default:
			}

		case "session/prompt":
			rawID := append(json.RawMessage(nil), msg.ID...)
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			promptText := ""
			if len(p.Prompt) > 0 {
				promptText = p.Prompt[0].Text
			}

			switch {
			case strings.Contains(promptText, "stream-full"):
				go func(reqID json.RawMessage) {
					// First turn must include developer instructions and context!
					if !strings.Contains(promptText, "[ControlHub Developer Instructions]") ||
						!strings.Contains(promptText, "service_investigation") {
						sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32602, "message": "missing instructions or context"}})
						return
					}
					sendUpdate := func(u map[string]any) {
						sendJSON(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sessionID,
								"update":    u,
							},
						})
					}
					sendUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "Checking dependency latency."}})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc1", "title": "get_service_investigation", "kind": "fetch", "status": "pending"})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc1", "status": "in_progress", "content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "reading evidence " + expectToken}}}})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc1", "status": "completed", "title": "get_service_investigation"})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc2", "status": "failed", "title": "bad_tool"})
					sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Root cause "}})
					sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "identified."}})
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}(rawID)

			case strings.Contains(promptText, "permissions"):
				go func(reqID json.RawMessage) {
					opts := []map[string]any{
						{"optionId": "opt_allow_always", "name": "Allow always", "kind": "allow_always"},
						{"optionId": "opt_allow_once", "name": "Allow once", "kind": "allow_once"},
						{"optionId": "opt_reject_once", "name": "Reject once", "kind": "reject_once"},
						{"optionId": "opt_reject_always", "name": "Reject always", "kind": "reject_always"},
					}
					askPerm := func(id string) (outcome, optionID string) {
						ch := registerAgentReq("s:" + id)
						sendJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": id, "title": "Run tool " + id, "kind": "execute"},
								"options":   opts,
							},
						})
						resp := <-ch
						var parsed struct {
							Outcome struct {
								Outcome  string `json:"outcome"`
								OptionID string `json:"optionId"`
							} `json:"outcome"`
						}
						_ = json.Unmarshal(resp.Result, &parsed)
						return parsed.Outcome.Outcome, parsed.Outcome.OptionID
					}

					checks := []struct {
						id        string
						wantOut   string
						wantOptID string
					}{
						{"p1", "selected", "opt_allow_once"},
						{"p2", "selected", "opt_allow_once"}, // empty approve MUST pick allow_once (never allow_always!)
						{"p3", "cancelled", ""},              // approve with reject option MUST fail closed!
						{"p4", "selected", "opt_reject_always"},
						{"p5", "selected", "opt_reject_once"},
						{"p6", "cancelled", ""}, // timeout/error -> cancelled
					}
					for _, tc := range checks {
						gotOut, gotOpt := askPerm(tc.id)
						if gotOut != tc.wantOut || gotOpt != tc.wantOptID {
							sendJSON(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"error":   map[string]any{"code": -32000, "message": fmt.Sprintf("%s got (%q,%q), want (%q,%q)", tc.id, gotOut, gotOpt, tc.wantOut, tc.wantOptID)},
							})
							return
						}
					}

					// Unknown agent request (fs/read_text_file) must return -32601!
					fsCh := registerAgentReq("s:fs1")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "fs1",
						"method":  "fs/read_text_file",
						"params":  map[string]any{"path": "/etc/passwd"},
					})
					fsResp := <-fsCh
					if fsResp.Error == nil || fsResp.Error.Code != -32601 {
						sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "fs/read_text_file did not return -32601"}})
						return
					}

					sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}(rawID)

			case strings.Contains(promptText, "cancel-while-permission"):
				go func(reqID json.RawMessage) {
					permCh := registerAgentReq("s:perm_cancel")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "perm_cancel",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sessionID,
							"toolCall":  map[string]any{"toolCallId": "tc_cancel", "title": "Pending op", "kind": "execute"},
							"options": []map[string]any{
								{"optionId": "opt_allow_once", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "opt_reject_once", "name": "Reject once", "kind": "reject_once"},
							},
						},
					})

					gotCancelSess := <-cancelCh
					permResp := <-permCh
					var parsed struct {
						Outcome struct {
							Outcome string `json:"outcome"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(permResp.Result, &parsed)
					if gotCancelSess != sessionID || parsed.Outcome.Outcome != "cancelled" {
						sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "cancel protocol mismatch"}})
						return
					}
					sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
				}(rawID)

			case strings.Contains(promptText, "e2e-permission"):
				go func(reqID json.RawMessage) {
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc_e2e",
								"title":         "traverse_topology",
								"kind":          "fetch",
							},
						},
					})
					permCh := registerAgentReq("s:e2e_perm")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "e2e_perm",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sessionID,
							"toolCall":  map[string]any{"toolCallId": "tc_e2e", "title": "Allow topology lookup", "kind": "fetch"},
							"options": []map[string]any{
								{"optionId": "opt_allow_once", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "opt_reject_once", "name": "Reject once", "kind": "reject_once"},
							},
						},
					})
					resp := <-permCh
					var parsed struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(resp.Result, &parsed)
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "tc_e2e",
								"title":         "traverse_topology",
								"status":        "completed",
							},
						},
					})
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "Selected " + parsed.Outcome.OptionID},
							},
						},
					})
					sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}(rawID)
			}
		}

		if err != nil {
			return 0
		}
	}
}
