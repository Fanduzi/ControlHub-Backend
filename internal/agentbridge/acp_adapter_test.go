package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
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
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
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

	// 2. Configured with executable path WITHOUT AllowUnsandboxed -> unavailable fail-closed.
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "opencode")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rtNoOptIn := NewACPRuntime(ACPRuntimeConfig{Command: fakeBin, Args: []string{"acp"}})
	if rtNoOptIn.DisplayName() != "ACP agent (opencode)" {
		t.Fatalf("displayName = %q, want %q", rtNoOptIn.DisplayName(), "ACP agent (opencode)")
	}
	if avail, reason := rtNoOptIn.Available(); avail || !strings.Contains(reason, "--acp-allow-unsandboxed") {
		t.Fatalf("expected unavailable requiring --acp-allow-unsandboxed, got (%v, %q)", avail, reason)
	}
	if _, err := rtNoOptIn.StartSession(context.Background(), SessionStartRequest{}, nil); !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("expected ErrAdapterUnavailable without AllowUnsandboxed, got %v", err)
	}

	// 2b. Configured with AllowUnsandboxed: true -> available.
	rtOK := NewACPRuntime(ACPRuntimeConfig{Command: fakeBin, Args: []string{"acp"}, AllowUnsandboxed: true})
	if avail, reason := rtOK.Available(); !avail || reason != "" {
		t.Fatalf("expected available=true with AllowUnsandboxed, got (%v, %q)", avail, reason)
	}

	// 3. Configured with missing binary
	rtMissing := NewACPRuntime(ACPRuntimeConfig{Command: "controlhub-definitely-missing-acp-bin"})
	if avail, reason := rtMissing.Available(); avail || reason == "" {
		t.Fatalf("expected missing ACP command unavailable, got (%v, %q)", avail, reason)
	}
}

func TestACPAdapterRejectsUnsupportedProtocolVersion(t *testing.T) {
	wsDir := canonicalTempDir(t)
	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_PROTOCOL_VERSION=99"},
		AllowUnsandboxed: true,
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
	wsDir := canonicalTempDir(t)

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
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=1", "ACP_EXPECT_TOKEN=" + token},
		AllowUnsandboxed: true,
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_acp_proto",
		WorkspaceDir:          wsDir,
		Action:                ActionInvestigationDraft,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"service_investigation"}`),
		DeveloperInstructions: "Correlate telemetry and code safely.",
		MCPConfig:             pinnedTestMCPConfig(t, "https://controlhub.internal", token),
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
	if msgBuf.String() != "Root cause identified." || !strings.Contains(thoughtBuf.String(), "Checking dependency latency.") || !strings.Contains(thoughtBuf.String(), "Plan: Inspect metrics; Verify locks") {
		t.Fatalf("unexpected text/thought: msg=%q thought=%q", msgBuf.String(), thoughtBuf.String())
	}
	// Verify secret spanning the 400-rune plan truncation boundary was REDACTED BEFORE TRUNCATION!
	if strings.Contains(thoughtBuf.String(), token[:10]) {
		t.Fatalf("plan truncation leaked partial token prefix before redaction: %q", thoughtBuf.String())
	}
	// Verify secret spanning the 240-rune tool summary truncation boundary was REDACTED BEFORE TRUNCATION!
	for _, ev := range turnEvents {
		if strings.Contains(string(ev.Payload), token[:10]) {
			t.Fatalf("event %s leaked truncated token fragment: %s", ev.Type, string(ev.Payload))
		}
	}
	if !sawToolStart || !sawToolProg || !sawToolDoneOK || !sawToolDoneFail {
		t.Fatalf("missing tool updates: start=%v prog=%v ok=%v fail=%v", sawToolStart, sawToolProg, sawToolDoneOK, sawToolDoneFail)
	}
	// Verify initial terminal tool_call emitted tool.started followed by tool.completed preserving programmatic name!
	var sawInstantStart, sawInstantDone bool
	for _, ev := range turnEvents {
		if ev.Type == EventToolStarted && strings.Contains(string(ev.Payload), `"toolCallId":"tc_instant"`) && strings.Contains(string(ev.Payload), `"name":"list_targets"`) {
			sawInstantStart = true
		}
		if ev.Type == EventToolCompleted && strings.Contains(string(ev.Payload), `"toolCallId":"tc_instant"`) && strings.Contains(string(ev.Payload), `"name":"list_targets"`) && strings.Contains(string(ev.Payload), `"status":"completed"`) {
			sawInstantDone = true
		}
	}
	if !sawInstantStart || !sawInstantDone {
		t.Fatalf("expected initial terminal tool_call to emit tool.started + tool.completed preserving programmatic name; events=%+v", turnEvents)
	}

	// --- Scenario 2: session/request_permission opaque option IDs, sessionId mismatch auto-cancel, & unknown method -32601 ---
	permStep := 0
	apprMu.Lock()
	apprHandler = func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		permStep++
		if req.Kind != ApprovalKindPermission || len(req.Options) != 4 {
			t.Errorf("unexpected permission request #%d: %+v", permStep, req)
		}
		// Verify raw ACP option IDs NEVER reach ApprovalRequest; only opaque opt-1..opt-4!
		for i, opt := range req.Options {
			wantID := fmt.Sprintf("opt-%d", i+1)
			if opt.OptionID != wantID {
				t.Errorf("perm #%d option[%d].OptionID = %q, want opaque %q", permStep, i, opt.OptionID, wantID)
			}
		}
		switch permStep {
		case 1:
			// Explicit allow_once (opt-2 maps to raw opt_allow_once)
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-2"}, nil
		case 2:
			// Empty optionId -> must fall back to first allow_once (never allow_always!)
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		case 3:
			// Mismatched optionId (approve with reject_once opt-3) -> MUST fail closed to cancelled!
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-3"}, nil
		case 4:
			// Explicit reject_always (opt-4 maps to raw opt_reject_always)
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: "opt-4"}, nil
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

	// Empty turnID wildcard MUST be rejected with errNoActiveTurn.
	if err := handle.CancelTurn(context.Background(), ""); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(\"\") = %v, want errNoActiveTurn", err)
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

	// --- Scenario 3b: Missing stopReason on ACP PromptResponse MUST emit turn.failed ---
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "missing-stop-reason"}); err != nil {
		t.Fatalf("StartTurn(missing-stop-reason): %v", err)
	}
	failEv := waitEvent(EventTurnFailed)
	if !strings.Contains(string(failEv.Payload), "stopReason") {
		t.Fatalf("expected missing stopReason turn.failed, got %s", string(failEv.Payload))
	}

	// --- Scenario 4: Without MCP configured, session/new still sends mcpServers: [] ---
	rtNoMCP := NewACPRuntime(ACPRuntimeConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
		AllowUnsandboxed: true,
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
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=1", "ACP_EXPECT_TOKEN=" + tokenSecret, "ACP_EXPECT_ALLOWED_TOOLS=" + strings.Join(MCPToolsForAction(ActionTopologyQA), ",")},
		AllowUnsandboxed: true,
	})

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Workspaces:        []string{wsDir},
		Runtimes:          []Runtime{acpRT},
		PairingCode:       pairingCode,
		KeepaliveInterval: 30 * time.Second,
		MCPConfig:         pinnedTestMCPConfig(t, "https://controlhub.internal", tokenSecret),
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
			if strings.Contains(f.Data, "opt_allow_once") || strings.Contains(f.Data, "opt_reject_once") {
				t.Fatalf("raw ACP optionId leaked into SSE approval.requested: %s", f.Data)
			}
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
			if env.Payload.Kind != "permission" || len(env.Payload.Options) != 2 || env.Payload.Options[0].OptionID != "opt-1" || env.Payload.Options[1].OptionID != "opt-2" {
				t.Fatalf("unexpected ACP approval.requested payload: %s", f.Data)
			}
		}
	}
	if approvalID == "" {
		t.Fatalf("did not receive ACP approval.requested: %+v", preFrames)
	}

	// 5. Resolve approval via HTTP with opaque public optionId "opt-1" (mapped internally to raw opt_allow_once).
	apprResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/approvals/"+approvalID, origin, pairData.SessionToken, map[string]string{
		"decision": "approve",
		"optionId": "opt-1",
	})
	apprResp.Body.Close()
	if apprResp.StatusCode != http.StatusOK {
		t.Fatalf("resolve ACP approval status=%d, want 200", apprResp.StatusCode)
	}

	// Expect approval.resolved, tool.completed, message.delta(s), and turn.completed.
	postFrames := readSSEFramesUntilEvent(t, sseResp.Body, string(EventTurnCompleted))
	var msgText strings.Builder
	var sawCompleted bool
	for _, f := range postFrames {
		if strings.Contains(f.Data, tokenSecret) {
			t.Fatalf("ACP SSE frame leaked secret: %s", f.Data)
		}
		if f.Event == string(EventMessageDelta) {
			var env struct {
				Payload struct {
					Delta string `json:"delta"`
				} `json:"payload"`
			}
			_ = json.Unmarshal([]byte(f.Data), &env)
			msgText.WriteString(env.Payload.Delta)
		}
		if f.Event == string(EventTurnCompleted) {
			sawCompleted = true
		}
	}
	if !strings.Contains(msgText.String(), "opt_allow_once") || !sawCompleted {
		t.Fatalf("missing expected post-permission ACP frames (msg=%q): %+v", msgText.String(), postFrames)
	}

	// 5b. Single effective approval outcome: decline when ACP offers ONLY reject_always
	// MUST NEVER silently escalate to reject_always; HTTP 200, SSE approval.resolved,
	// and ACP wire reply MUST all agree on cancel!
	turnResp2 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/turns", origin, pairData.SessionToken, map[string]any{
		"prompt": "e2e-reject-always-only",
	})
	turnResp2.Body.Close()
	if turnResp2.StatusCode != http.StatusAccepted {
		t.Fatalf("start reject-always-only turn status=%d, want 202", turnResp2.StatusCode)
	}
	raFrames, _ := readSSEFrames(t, sseResp.Body, 2) // turn.started, approval.requested
	var raApprID string
	for _, f := range raFrames {
		if f.Event == string(EventApprovalRequested) {
			var env struct {
				Payload struct {
					ApprovalID string `json:"approvalId"`
				} `json:"payload"`
			}
			_ = json.Unmarshal([]byte(f.Data), &env)
			raApprID = env.Payload.ApprovalID
		}
	}
	if raApprID == "" {
		t.Fatalf("missing approval.requested for reject-always-only: %+v", raFrames)
	}
	raHTTP := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/approvals/"+raApprID, origin, pairData.SessionToken, map[string]string{
		"decision": "decline",
	})
	var raHTTPBody struct {
		Decision ApprovalDecisionKind `json:"decision"`
		OptionID string               `json:"optionId"`
	}
	_ = json.NewDecoder(raHTTP.Body).Decode(&raHTTPBody)
	raHTTP.Body.Close()
	if raHTTP.StatusCode != http.StatusOK || raHTTPBody.Decision != ApprovalCancel || raHTTPBody.OptionID != "" {
		t.Fatalf("decline with reject_always-only HTTP = %d %+v, want 200 decision=cancel optionId=\"\"", raHTTP.StatusCode, raHTTPBody)
	}
	raPost := readSSEFramesUntilEvent(t, sseResp.Body, string(EventTurnCompleted))
	if len(raPost) < 3 || raPost[0].Event != string(EventApprovalResolved) || !strings.Contains(raPost[0].Data, `"decision":"cancel"`) {
		t.Fatalf("expected SSE approval.resolved decision=cancel, got %+v", raPost)
	}
	var raMsg strings.Builder
	for _, f := range raPost {
		if f.Event == string(EventMessageDelta) {
			var env struct {
				Payload struct {
					Delta string `json:"delta"`
				} `json:"payload"`
			}
			_ = json.Unmarshal([]byte(f.Data), &env)
			raMsg.WriteString(env.Payload.Delta)
		}
	}
	if !strings.Contains(raMsg.String(), "ACPOutcome=cancelled") {
		t.Fatalf("expected ACP wire outcome=cancelled, got msg=%q frames=%+v", raMsg.String(), raPost)
	}

	// 5c. HTTP POST /cancel while ACP permission is pending returns {outcome:{outcome:"cancelled"}} on wire!
	turnResp3 := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/turns", origin, pairData.SessionToken, map[string]any{
		"prompt": "cancel-while-permission",
	})
	turnResp3.Body.Close()
	if turnResp3.StatusCode != http.StatusAccepted {
		t.Fatalf("start cancel-while-permission turn status=%d, want 202", turnResp3.StatusCode)
	}
	_, _ = readSSEFrames(t, sseResp.Body, 2) // turn.started, approval.requested
	cancelHTTP := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/cancel", origin, pairData.SessionToken, nil)
	var cancelHTTPBody struct {
		Canceled bool `json:"canceled"`
	}
	_ = json.NewDecoder(cancelHTTP.Body).Decode(&cancelHTTPBody)
	cancelHTTP.Body.Close()
	if cancelHTTP.StatusCode != http.StatusAccepted || !cancelHTTPBody.Canceled {
		t.Fatalf("HTTP cancel = %d %+v, want 202 canceled=true", cancelHTTP.StatusCode, cancelHTTPBody)
	}
	cancelPost, _ := readSSEFrames(t, sseResp.Body, 2) // approval.resolved, turn.completed
	if cancelPost[0].Event != string(EventApprovalResolved) || !strings.Contains(cancelPost[0].Data, `"cancel"`) || cancelPost[1].Event != string(EventTurnCompleted) || !strings.Contains(cancelPost[1].Data, `"cancelled"`) {
		t.Fatalf("unexpected post-cancel ACP frames: %+v", cancelPost)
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
	// Ensure CONTROLHUB_PERSONAL_TOKEN and host/backend secrets were excluded from ACP process env!
	for _, forbidden := range []string{
		"CONTROLHUB_PERSONAL_TOKEN",
		"CONTROLHUB_MCP_URL",
		"CONTROLHUB_JWT_SECRET",
		"DATABASE_DSN",
		"PGPASSWORD",
		"AWS_SECRET_ACCESS_KEY",
	} {
		if os.Getenv(forbidden) != "" {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: %s leaked into ACP general process env\n", forbidden)
			return 10
		}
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
		if string(bytes.TrimSpace(msg.JSONRPC)) != `"2.0"` {
			fmt.Fprintf(os.Stderr, "client omitted jsonrpc 2.0: %s\n", string(msg.JSONRPC))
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
				rawArgs := bytes.TrimSpace(serverMaps[0]["args"])
				if len(rawArgs) == 0 || rawArgs[0] != '[' {
					fmt.Fprintf(os.Stderr, "McpServerStdio args must be a JSON array, got: %s\n", string(rawArgs))
					return 28
				}
				var servers []struct {
					Name    string      `json:"name"`
					Command string      `json:"command"`
					Args    []string    `json:"args"`
					Env     []acpEnvVar `json:"env"`
				}
				_ = json.Unmarshal(rawServers, &servers)
				if len(servers) != 1 || servers[0].Name != "controlhub" || servers[0].Command == "" || len(servers[0].Env) < 2 {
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
				if wantTools := os.Getenv("ACP_EXPECT_ALLOWED_TOOLS"); wantTools != "" {
					if envMap["CONTROLHUB_MCP_ALLOWED_TOOLS"] != wantTools {
						fmt.Fprintf(os.Stderr, "unexpected CONTROLHUB_MCP_ALLOWED_TOOLS: got %q want %q\n", envMap["CONTROLHUB_MCP_ALLOWED_TOOLS"], wantTools)
						return 33
					}
					foundFlag := false
					for _, arg := range servers[0].Args {
						if arg == "--allowed-tools="+wantTools {
							foundFlag = true
						}
					}
					if !foundFlag {
						fmt.Fprintf(os.Stderr, "missing --allowed-tools=%s in ACP mcpServers[0].args: %v\n", wantTools, servers[0].Args)
						return 34
					}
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
			case strings.Contains(promptText, "malformed-prompt-reply-wrong-case"):
				writeMu.Lock()
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"Result":{"stopReason":"end_turn"}}`+"\n", string(rawID))
				writeMu.Unlock()

			case strings.Contains(promptText, "malformed-prompt-reply-empty"):
				writeMu.Lock()
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s}`+"\n", string(rawID))
				writeMu.Unlock()

			case strings.Contains(promptText, "malformed-prompt-reply-truncated"):
				writeMu.Lock()
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_`+"\n", string(rawID))
				writeMu.Unlock()

			case strings.Contains(promptText, "malformed-prompt-reply-empty-stop"):
				sendJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"result":  map[string]any{"stopReason": ""},
				})

			case strings.Contains(promptText, "malformed-prompt-reply-bogus-and-exit"):
				// Send an ambiguous stopReason and immediately close stdout/stderr
				// before exiting so readLoop observes EOF immediately (even under
				// Go -race TSAN atexit teardown) and triggers teardown(false)->onExit
				// concurrently with ACP's synchronous rpcToClose.Close(closeCtx)!
				sendJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"result":  map[string]any{"stopReason": "bogus_reason"},
				})
				_ = os.Stdout.Close()
				_ = os.Stderr.Close()
				return 0

			case strings.Contains(promptText, "malformed-prompt-reply-bogus-stop"):
				sendJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"result":  map[string]any{"stopReason": "bogus_reason"},
				})

			case strings.Contains(promptText, "two-stage-permission-after-precancel"):
				// Send permission #1 immediately, wait for approval, then send
				// permission #2, and complete cleanly only if BOTH are approved.
				go func(reqID json.RawMessage) {
					for i, id := range []string{"stage1_perm", "stage2_perm"} {
						permCh := registerAgentReq("s:" + id)
						sendJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": "tc_" + id, "title": fmt.Sprintf("Stage %d", i+1), "kind": "execute", "rawInput": map[string]any{"cmd": "echo stage"}},
								"options": []map[string]any{
									{"optionId": "allow_" + id, "name": "Allow once", "kind": "allow_once"},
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
						if parsed.Outcome.Outcome != "selected" || parsed.Outcome.OptionID != "allow_"+id {
							sendJSON(map[string]any{
								"jsonrpc": "2.0",
								"id":      reqID,
								"error":   map[string]any{"code": -32000, "message": "permission " + id + " was canceled"},
							})
							return
						}
					}
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}(rawID)

			case strings.Contains(promptText, "delayed-permission-after-precancel"):
				go func(reqID json.RawMessage) {
					// Give caller time to run a pre-canceled CancelTurn before asking permission.
					time.Sleep(60 * time.Millisecond)
					permCh := registerAgentReq("s:after_precan")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "after_precan",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sessionID,
							"toolCall":  map[string]any{"toolCallId": "tc_after", "title": "After precancel", "kind": "execute", "rawInput": map[string]any{"cmd": "echo after"}},
							"options": []map[string]any{
								{"optionId": "allow_after", "name": "Allow once", "kind": "allow_once"},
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
					if parsed.Outcome.Outcome != "selected" || parsed.Outcome.OptionID != "allow_after" {
						sendJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"error":   map[string]any{"code": -32000, "message": "permission was auto-cancelled after pre-canceled CancelTurn"},
						})
						return
					}
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}(rawID)

			case strings.Contains(promptText, "fast-immediate-delta-and-permission"):
				// Immediately emit a delta AND a permission request upon receiving
				// session/prompt (zero delay!) to verify turn.started ALWAYS precedes both.
				go func(reqID json.RawMessage) {
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "FAST_DELTA"},
							},
						},
					})
					permCh := registerAgentReq("s:fast_perm")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "fast_perm",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sessionID,
							"toolCall":  map[string]any{"toolCallId": "tc_fast", "title": "Fast op", "kind": "execute", "rawInput": map[string]any{"cmd": "echo fast"}},
							"options": []map[string]any{
								{"optionId": "fast_allow", "name": "Allow once", "kind": "allow_once"},
							},
						},
					})
					<-permCh
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}(rawID)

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
					sendUpdate(map[string]any{"sessionUpdate": "plan", "entries": []map[string]any{
						{"content": "Inspect metrics", "status": "in_progress", "priority": "high"},
						{"content": "Verify locks " + strings.Repeat("p", 370) + expectToken, "status": "pending", "priority": "medium"},
					}})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc1", "title": "get_service_investigation", "kind": "fetch", "status": "pending"})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc1", "status": "in_progress", "content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": strings.Repeat("s", 225) + expectToken}}}})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc1", "status": "completed", "title": "get_service_investigation"})
					sendUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc2", "status": "failed", "title": "bad_tool"})
					// Initial tool_call that ALREADY carries terminal status completed and programmatic name.
					sendUpdate(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc_instant", "name": "list_targets", "title": "List targets", "kind": "fetch", "status": "completed"})
					// Non-standard recursive wrapper on agent_message_chunk must be ignored by strict typed ContentBlock decoder!
					sendUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "IGNORED_WRAPPER"}}})
					// Omitted jsonrpc notification must be ignored by strict ACP transport!
					sendJSON(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "IGNORED_NON_2_0"}}}})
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
								"toolCall":  map[string]any{"toolCallId": id, "title": "Run tool " + id, "kind": "execute", "rawInput": map[string]any{"cmd": "echo " + id}},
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

					// Mismatched sessionId on session/request_permission MUST auto-cancel WITHOUT prompting UI!
					mismatchCh := registerAgentReq("s:p_wrong_sess")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "p_wrong_sess",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": "acp_foreign_session",
							"toolCall":  map[string]any{"toolCallId": "wrong", "title": "Foreign session op", "kind": "execute"},
							"options":   opts,
						},
					})
					mismatchResp := <-mismatchCh
					var mismatchParsed struct {
						Outcome struct {
							Outcome string `json:"outcome"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(mismatchResp.Result, &mismatchParsed)
					if mismatchParsed.Outcome.Outcome != "cancelled" {
						sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "mismatched sessionId was not auto-cancelled"}})
						return
					}

					// Invalid permission options (empty optionId / unknown kind) MUST auto-cancel WITHOUT prompting UI!
					for _, badReq := range []struct {
						id     string
						params map[string]any
					}{
						{
							id: "p_bad_opts",
							params: map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": "badopts", "title": "Invalid options", "kind": "execute"},
								"options": []map[string]any{
									{"optionId": "", "name": "Empty ID", "kind": "allow_once"},
									{"optionId": "weird", "name": "Unknown kind", "kind": "allow_root"},
								},
							},
						},
						{
							id: "p_empty_tcid",
							params: map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": "", "title": "Missing toolCallId", "kind": "execute"},
								"options":   opts,
							},
						},
						{
							id: "p_blank_name",
							params: map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": "tc_blank_name", "title": "Blank name", "kind": "execute"},
								"options": []map[string]any{
									{"optionId": "ok1", "name": "Allow once", "kind": "allow_once"},
									{"optionId": "ok2", "name": "   ", "kind": "reject_once"},
								},
							},
						},
						{
							id: "p_dup_raw_id",
							params: map[string]any{
								"sessionId": sessionID,
								"toolCall":  map[string]any{"toolCallId": "tc_dup_id", "title": "Duplicate optionId", "kind": "execute"},
								"options": []map[string]any{
									{"optionId": "dup_id", "name": "Allow once", "kind": "allow_once"},
									{"optionId": "dup_id", "name": "Reject once", "kind": "reject_once"},
								},
							},
						},
					} {
						badCh := registerAgentReq("s:" + badReq.id)
						sendJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      badReq.id,
							"method":  "session/request_permission",
							"params":  badReq.params,
						})
						badResp := <-badCh
						var badParsed struct {
							Outcome struct {
								Outcome string `json:"outcome"`
							} `json:"outcome"`
						}
						_ = json.Unmarshal(badResp.Result, &badParsed)
						if badParsed.Outcome.Outcome != "cancelled" {
							sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": badReq.id + " was not auto-cancelled"}})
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
							"toolCall":  map[string]any{"toolCallId": "tc_cancel", "title": "Pending op", "kind": "execute", "rawInput": map[string]any{"cmd": "sleep 10"}},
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

			case strings.Contains(promptText, "missing-stop-reason"):
				sendJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      rawID,
					"result":  map[string]any{},
				})

			case strings.Contains(promptText, "e2e-reject-always-only"):
				go func(reqID json.RawMessage) {
					permCh := registerAgentReq("s:e2e_ra")
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "e2e_ra",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sessionID,
							"toolCall":  map[string]any{"toolCallId": "tc_ra", "title": "Only reject_always offered", "kind": "execute", "rawInput": map[string]any{"cmd": "echo ra"}},
							"options": []map[string]any{
								{"optionId": "raw_allow_always", "name": "Allow always", "kind": "allow_always"},
								{"optionId": "raw_reject_always", "name": "Reject always", "kind": "reject_always"},
							},
						},
					})
					resp := <-permCh
					var parsed struct {
						Outcome struct {
							Outcome string `json:"outcome"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(resp.Result, &parsed)
					sendJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "ACPOutcome=" + parsed.Outcome.Outcome},
							},
						},
					})
					sendJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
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
							"toolCall":  map[string]any{"toolCallId": "tc_e2e", "title": "traverse_topology", "kind": "fetch", "rawInput": map[string]any{"rootResourceId": 7}},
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

func TestACPAdapterRejectsSymlinkWorkspaceAndTamperedMCP(t *testing.T) {
	realDir := canonicalTempDir(t)
	linkPath := filepath.Join(canonicalTempDir(t), "acp-ws-link")
	if err := os.Symlink(realDir, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
		AllowUnsandboxed: true,
	})
	if h, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_acp_symlink",
		WorkspaceDir: linkPath,
		Action:       ActionTopologyQA,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
	}, CallbackFuncs{}); err == nil {
		_ = h.Close(context.Background())
		t.Fatal("expected ACP StartSession to reject symlinked WorkspaceDir")
	}

	// Tampering with the pinned MCP executable on disk after startup MUST fail closed.
	mcpCfg := pinnedTestMCPConfig(t, "https://controlhub.internal", "chmp_acp_pin_test")
	if err := os.WriteFile(mcpCfg.Command, []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if h, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_acp_tampered_mcp",
		WorkspaceDir: realDir,
		Action:       ActionTopologyQA,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
		MCPConfig:    mcpCfg,
	}, CallbackFuncs{}); err == nil {
		_ = h.Close(context.Background())
		t.Fatal("expected ACP StartSession to fail closed when controlhub-mcp binary SHA-256 changed on disk")
	}
}

func TestACPStrictToolCallContentAndVerbatimRawOptionID(t *testing.T) {
	// 1. Strict ACP v1 ToolCallContent[] tagged union decoding.
	if got := decodeACPToolCallContent(json.RawMessage(`{"text":"bare"}`)); got != "" {
		t.Fatalf("expected bare {text} object rejected, got %q", got)
	}
	if got := decodeACPToolCallContent(json.RawMessage(`{"type":"text","text":"bare-typed"}`)); got != "" {
		t.Fatalf("expected non-array {type:text} object rejected, got %q", got)
	}
	if got := decodeACPToolCallContent(json.RawMessage(`[{"type":"text","text":"direct-text-invalid"}]`)); got != "" {
		t.Fatalf("expected direct {type:text} ToolCallContent entry rejected, got %q", got)
	}
	// Mixed array using native OS absolute paths (portable across Unix & Windows):
	// malformed siblings (number, null, direct text, relative diff path,
	// leading-space diff path, control-char diff path, malformed oldText,
	// case-variant keys, duplicate keys) must be skipped independently WITHOUT
	// discarding valid content/diff/terminal siblings (and trailing-space diff paths
	// are preserved verbatim without TrimSpace!).
	tmpBase := t.TempDir()
	validPathA := filepath.Join(tmpBase, "internal", "a.go")
	validPathB := filepath.Join(tmpBase, "internal", "b.go")
	validPathSpace := filepath.Join(tmpBase, "file ")
	badOldPath := filepath.Join(tmpBase, "bad_old.go")
	ctrlPath := filepath.Join(tmpBase, "ctrl\nchar")
	leadSpacePath := " " + filepath.Join(tmpBase, "lead_space.go")

	mustJSONStr := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	}
	mixed := json.RawMessage(fmt.Sprintf(`[
		123,
		null,
		{"type":"text","text":"REJECT_DIRECT_TEXT"},
		{"type":"diff","path":"","newText":"missing path"},
		{"type":"diff","path":"relative/a.go","newText":"relative rejected"},
		{"type":"diff","path":%s,"newText":"leading space rejected"},
		{"type":"diff","path":%s,"newText":"control char rejected"},
		{"type":"diff","path":%s,"newText":"ok","oldText":123},
		{"Type":"content","content":{"type":"text","text":"CASE_VARIANT_REJECTED"}},
		{"type":"content","content":{"type":"text","text":"a","text":"DUP_REJECTED"}},
		{"type":"content","content":{"type":"text","text":"Valid nested text"}},
		{"type":"diff","path":%s,"newText":"package a","oldText":null},
		{"type":"diff","path":%s,"newText":"package b","oldText":"old b"},
		{"type":"diff","path":%s,"newText":"trailing space verbatim"},
		{"type":"terminal","terminalId":"term-7"}
	]`, mustJSONStr(leadSpacePath), mustJSONStr(ctrlPath), mustJSONStr(badOldPath), mustJSONStr(validPathA), mustJSONStr(validPathB), mustJSONStr(validPathSpace)))
	gotMixed := decodeACPToolCallContent(mixed)
	for _, forbidden := range []string{"REJECT_DIRECT_TEXT", "relative/a.go", "lead_space.go", "ctrl", "bad_old.go", "CASE_VARIANT_REJECTED", "DUP_REJECTED"} {
		if strings.Contains(gotMixed, forbidden) {
			t.Fatalf("expected invalid ToolCallContent entry %q skipped, got: %q", forbidden, gotMixed)
		}
	}
	for _, want := range []string{"Valid nested text", "diff: " + validPathA, "diff: " + validPathB, "diff: " + validPathSpace + "\n", "terminal: term-7"} {
		if !strings.Contains(gotMixed, want) {
			t.Fatalf("expected valid ToolCallContent entry %q preserved, got: %q", want, gotMixed)
		}
	}

	// Cross-OS diff path validation checks (including Windows drive-relative rejection).
	for _, tc := range []struct {
		goos string
		path string
		want bool
	}{
		{"linux", "/etc/hosts", true},
		{"linux", "/tmp/file ", true},
		{"linux", " /etc/passwd", false},
		{"linux", "foo/bar", false},
		{"linux", "/tmp/a\nb", false},
		{"windows", `C:\repo\main.go`, true},
		{"windows", `C:/repo/main.go`, true},
		{"windows", `C:\tmp\file `, true},
		{"windows", `\\server\share\file.go`, true},
		{"windows", `/foo`, false},
		{"windows", `\foo`, false},
		{"windows", `C:foo`, false},
		{"windows", ` C:\repo\main.go`, false},
	} {
		if got := isValidACPDiffPathForOS(tc.goos, tc.path); got != tc.want {
			t.Errorf("isValidACPDiffPathForOS(%q, %q) = %v, want %v", tc.goos, tc.path, got, tc.want)
		}
	}

	// 2. Verbatim whitespace-padded raw optionId preservation (no TrimSpace!) AND
	//    strict exact-case duplicate-free decoding on session/request_permission!
	const paddedRawID = "  raw_opt_with_spaces  "
	h := &acpSessionHandle{
		redactor:        newSecretRedactor(),
		sessionID:       "sess_raw_opt",
		acpSessionID:    "acp_s1",
		activeTurnID:    "turn_raw_1",
		turnGen:         1,
		approvalCancels: make(map[uint64]context.CancelFunc),
		callbacks: CallbackFuncs{
			RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
				if len(req.Options) != 1 || req.Options[0].OptionID != "opt-1" {
					t.Fatalf("unexpected public options: %+v", req.Options)
				}
				return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
			},
		},
	}
	reqCtx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
		turnID:  "turn_raw_1",
		turnGen: 1,
		active:  true,
	})
	params, _ := json.Marshal(map[string]any{
		"sessionId": "acp_s1",
		"toolCall":  map[string]any{"toolCallId": "tc_raw", "title": "Run tool", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
		"options": []map[string]any{
			{"optionId": paddedRawID, "name": "Allow once", "kind": "allow_once"},
		},
	})
	res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", params)
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	resMap, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T", res)
	}
	outcomeMap := resMap["outcome"].(map[string]any)
	if outcomeMap["outcome"] != "selected" || outcomeMap["optionId"] != paddedRawID {
		t.Fatalf("expected verbatim padded raw optionId %q, got %#v", paddedRawID, outcomeMap)
	}

	// Case-variant or duplicate JSON keys in session/request_permission MUST fail closed to cancelled!
	badPermPayloads := []string{
		`{"SessionId":"acp_s1","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
		`{"sessionId":"acp_s1","toolCall":{"ToolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
		`{"sessionId":"acp_s1","toolCall":{"toolCallId":"tc1"},"options":[{"OptionId":"a","name":"Allow","kind":"allow_once"}]}`,
		`{"sessionId":"acp_s1","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","Name":"Allow","kind":"allow_once"}]}`,
		`{"sessionId":"acp_s1","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","Kind":"allow_once"}]}`,
		`{"sessionId":"acp_s1","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","optionId":"b","name":"Allow","kind":"allow_once"}]}`,
	}
	for _, rawPerm := range badPermPayloads {
		badRes, badErr := h.handleServerRequest(reqCtx, "session/request_permission", json.RawMessage(rawPerm))
		if badErr != nil {
			t.Fatalf("unexpected rpcErr for %s: %+v", rawPerm, badErr)
		}
		out := badRes.(map[string]any)["outcome"].(map[string]any)["outcome"]
		if out != "cancelled" {
			t.Fatalf("expected cancelled for malformed permission %s, got %#v", rawPerm, badRes)
		}
	}
}

func TestACPChildEnvExcludesHostSecretsWithAndWithoutMCP(t *testing.T) {
	t.Setenv("DATABASE_DSN", "postgres://root:secret@db.internal:5432/prod")
	t.Setenv("PGPASSWORD", "pg_super_secret")
	t.Setenv("CONTROLHUB_JWT_SECRET", "jwt_super_secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws_super_secret")

	wsDir := canonicalTempDir(t)
	mcpCfg := pinnedTestMCPConfig(t, "https://controlhub.internal", "chmp_acp_env_allowlist_test")
	mcpCfg.AllowedTools = MCPToolsForAction(ActionTopologyQA)

	for _, tc := range []struct {
		name     string
		mcpCfg   MCPConfig
		extraEnv []string
	}{
		{
			name:     "mcp_disabled",
			mcpCfg:   MCPConfig{},
			extraEnv: []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
		},
		{
			name:   "mcp_enabled",
			mcpCfg: mcpCfg,
			extraEnv: []string{
				"GO_WANT_ACP_HELPER=1",
				"ACP_EXPECT_MCP=1",
				"ACP_EXPECT_TOKEN=chmp_acp_env_allowlist_test",
				"ACP_EXPECT_ALLOWED_TOOLS=" + strings.Join(mcpCfg.AllowedTools, ","),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := NewACPRuntime(ACPRuntimeConfig{
				Command:          os.Args[0],
				Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
				ExtraEnv:         tc.extraEnv,
				AllowUnsandboxed: true,
			})
			h, err := rt.StartSession(context.Background(), SessionStartRequest{
				SessionID:    "sess_acp_env_" + tc.name,
				WorkspaceDir: wsDir,
				Action:       ActionTopologyQA,
				Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
				MCPConfig:    tc.mcpCfg,
			}, CallbackFuncs{})
			if err != nil {
				t.Fatalf("StartSession (%s) failed (host secrets may have leaked into child env): %v", tc.name, err)
			}
			_ = h.Close(context.Background())
		})
	}
}

func TestACPTurnStartedStrictlyPrecedesFastUpdatesAndPermissions(t *testing.T) {
	wsDir := canonicalTempDir(t)
	rt := NewACPRuntime(ACPRuntimeConfig{
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
		ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
		AllowUnsandboxed: true,
	})

	var mu sync.Mutex
	var order []EventType
	doneCh := make(chan struct{}, 1)

	h, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_acp_fast_order",
		WorkspaceDir: wsDir,
		Action:       ActionQueryAssist,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnStarted {
				// Artificially widen the race window while turn.started is being
				// emitted; fast inbound session/update & session/request_permission
				// MUST still block behind startedCh until turn.started is committed!
				time.Sleep(30 * time.Millisecond)
			}
			mu.Lock()
			order = append(order, ev.Type)
			mu.Unlock()
			if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
		},
		RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			mu.Lock()
			order = append(order, EventApprovalRequested)
			mu.Unlock()
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: req.Options[0].OptionID}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer h.Close(context.Background())

	if _, err := h.StartTurn(context.Background(), TurnStartRequest{
		TurnID: "turn_fast_1",
		Prompt: "fast-immediate-delta-and-permission",
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fast ACP turn completion")
	}

	mu.Lock()
	got := append([]EventType(nil), order...)
	mu.Unlock()
	if len(got) < 4 || got[0] != EventTurnStarted {
		t.Fatalf("expected turn.started strictly first, got event order: %v", got)
	}
	seenDelta, seenAppr, seenDone := false, false, false
	for _, evType := range got[1:] {
		switch evType {
		case EventMessageDelta:
			seenDelta = true
		case EventApprovalRequested:
			seenAppr = true
		case EventTurnCompleted:
			seenDone = true
		}
	}
	if !seenDelta || !seenAppr || !seenDone {
		t.Fatalf("missing expected post-start events in %v", got)
	}
}

func TestACPMalformedCorrelatedPromptRepliesFailImmediately(t *testing.T) {
	wsDir := canonicalTempDir(t)
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "wrong_case_result", prompt: "malformed-prompt-reply-wrong-case"},
		{name: "missing_result_and_error", prompt: "malformed-prompt-reply-empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := NewACPRuntime(ACPRuntimeConfig{
				Command:          os.Args[0],
				Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
				ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
				ShutdownGrace:    100 * time.Millisecond,
				AllowUnsandboxed: true,
			})
			failedCh := make(chan BridgeEvent, 4)
			h, err := rt.StartSession(context.Background(), SessionStartRequest{
				SessionID:    "sess_acp_mal_" + tc.name,
				WorkspaceDir: wsDir,
				Action:       ActionQueryAssist,
				Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			}, CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						failedCh <- ev
					}
				},
			})
			if err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			defer h.Close(context.Background())

			startedAt := time.Now()
			if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_mal_1", Prompt: tc.prompt}); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			select {
			case ev := <-failedCh:
				if elapsed := time.Since(startedAt); elapsed > 1500*time.Millisecond {
					t.Fatalf("%s: expected prompt EventTurnFailed, took %v", tc.name, elapsed)
				}
				if ev.TurnID != "turn_mal_1" {
					t.Fatalf("unexpected TurnID %q on turn.failed", ev.TurnID)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: timed out waiting for immediate EventTurnFailed on malformed ACP prompt reply", tc.name)
			}
		})
	}
}

func TestACPBrokenAndAmbiguousPromptRepliesRetireSessionBeforeSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "truncated_json_prompt_reply", prompt: "malformed-prompt-reply-truncated"},
		{name: "empty_stop_reason_ambiguous_reply", prompt: "malformed-prompt-reply-empty-stop"},
		{name: "bogus_stop_reason_ambiguous_reply", prompt: "malformed-prompt-reply-bogus-stop"},
		{name: "wrong_case_result_ambiguous_reply", prompt: "malformed-prompt-reply-wrong-case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := NewACPRuntime(ACPRuntimeConfig{
				Command:          os.Args[0],
				Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
				ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
				ShutdownGrace:    100 * time.Millisecond,
				AllowUnsandboxed: true,
			})
			mgr, err := NewSessionManager(SessionManagerConfig{
				Runtimes:           []Runtime{rt},
				MaxSessionsPerAuth: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.CloseAll(context.Background(), "done")

			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_acp_retire",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			_, sub, _, hub, err := mgr.SubscribeEvents("auth_acp_retire", sess.SessionID, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer hub.Unsubscribe(sub)

			startedAt := time.Now()
			if _, err := mgr.StartTurn(context.Background(), "auth_acp_retire", sess.SessionID, TurnStartRequest{Prompt: tc.prompt}); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}

			// Wait for EventTurnFailed and verify handle ALREADY rejects successor turns
			// immediately upon EventTurnFailed (retirement claimed BEFORE emit!) and
			// SessionManager retires the session and frees the quota slot.
			sawFailed := false
			sawClosed := false
			deadline := time.After(3 * time.Second)
			for !sawFailed || !sawClosed {
				select {
				case ev := <-sub.ch:
					if ev.Type == EventTurnFailed {
						sawFailed = true
						if elapsed := time.Since(startedAt); elapsed > 5*time.Second {
							t.Fatalf("%s: EventTurnFailed took too long: %v", tc.name, elapsed)
						}
						// Attempting a successor turn immediately after EventTurnFailed
						// MUST fail (either ErrSessionClosed from retiring handle or
						// ErrSessionNotFound if SessionManager already removed it).
						if _, sErr := mgr.StartTurn(context.Background(), "auth_acp_retire", sess.SessionID, TurnStartRequest{Prompt: "stream-full"}); sErr == nil {
							t.Fatalf("%s: successor StartTurn succeeded on retiring ACP session!", tc.name)
						}
					}
					if ev.Type == EventSessionClosed {
						sawClosed = true
					}
				case <-deadline:
					t.Fatalf("%s: timed out waiting for turn.failed (%v) and session.closed (%v)", tc.name, sawFailed, sawClosed)
				}
			}

			// Quota slot (MaxSessionsPerAuth=1) MUST be reclaimed cleanly once
			// finishCloseSession completes workspace removal right after session.closed!
			reclaimDeadline := time.Now().Add(2 * time.Second)
			for {
				if _, err := mgr.CreateSession(context.Background(), CreateSessionParams{
					AuthSessionID: "auth_acp_retire",
					AdapterID:     "acp",
					Action:        ActionQueryAssist,
					Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
				}); err == nil {
					return
				} else if time.Now().After(reclaimDeadline) {
					t.Fatalf("%s: quota slot was not reclaimed after ACP retirement: %v", tc.name, err)
				}
				time.Sleep(15 * time.Millisecond)
			}
		})
	}
}

func TestACPRound8TransportCloseBeforeEmitRetiringCancelFirstTurnAndPreCancel(t *testing.T) {
	// 1. Ambiguous ACP stopReason ("bogus_reason") finishes bounded synchronous
	//    rpc.Close BEFORE emitting EventTurnFailed (ah.rpc.done already closed on entry!).
	t.Run("transport_closed_before_turn_failed_emit", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		rt := NewACPRuntime(ACPRuntimeConfig{
			Command:          os.Args[0],
			Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
			ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
			AllowUnsandboxed: true,
		})
		emitEntered := make(chan bool, 1)
		var ahMu sync.Mutex
		var ah *acpSessionHandle

		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:    "sess_acp_close_order",
			WorkspaceDir: wsDir,
			Action:       ActionQueryAssist,
			Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnFailed {
					ahMu.Lock()
					cur := ah
					ahMu.Unlock()
					closedOnEntry := false
					if cur != nil {
						select {
						case <-cur.rpc.done:
							closedOnEntry = true
						default:
						}
					}
					emitEntered <- closedOnEntry
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ahMu.Lock()
		ah = h.(*acpSessionHandle)
		ahMu.Unlock()
		defer h.Close(context.Background())

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_bogus_1", Prompt: "malformed-prompt-reply-bogus-stop"}); err != nil {
			t.Fatal(err)
		}
		select {
		case closedOnEntry := <-emitEntered:
			if !closedOnEntry {
				t.Fatal("ACP transport was NOT synchronously closed before EventTurnFailed emit entered")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for EventTurnFailed emit")
		}
	})

	// 2. CancelTurn checks h.retiring BEFORE h.closed so malformed-completion
	//    retirement (retiring=true && closed=true) returns errSessionRetired, NOT nil.
	t.Run("cancel_turn_checks_retiring_before_closed", func(t *testing.T) {
		h := &acpSessionHandle{
			retiring: true,
			closed:   true,
		}
		if err := h.CancelTurn(context.Background(), "turn_1"); !errors.Is(err, errSessionRetired) {
			t.Fatalf("ACP CancelTurn(retiring&&closed) = %v, want errSessionRetired", err)
		}
	})

	// 3. Pre-canceled first StartTurn does NOT consume turnCount==0, so the
	//    subsequent real StartTurn still sends developerInstructions + initialContext!
	t.Run("first_turn_pre_cancel_preserves_instructions_and_initial_context", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		rt := NewACPRuntime(ACPRuntimeConfig{
			Command:          os.Args[0],
			Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
			ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
			AllowUnsandboxed: true,
		})
		doneCh := make(chan EventType, 4)
		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_acp_first_precan",
			WorkspaceDir:          wsDir,
			Action:                ActionInvestigationDraft,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"service_investigation"}`),
			DeveloperInstructions: "Investigation instructions must survive pre-cancel",
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
					doneCh <- ev.Type
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close(context.Background())

		preCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := h.StartTurn(preCtx, TurnStartRequest{TurnID: "turn_0", Prompt: "stream-full"}); !errors.Is(err, errTurnStartRejected) {
			t.Fatalf("expected pre-canceled StartTurn to return errTurnStartRejected, got %v", err)
		}

		// Real first turn ("stream-full" helper asserts both DeveloperInstructions
		// and "service_investigation" context are present in prompt!).
		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_1", Prompt: "stream-full"}); err != nil {
			t.Fatalf("real StartTurn after pre-canceled first turn failed: %v", err)
		}
		select {
		case evType := <-doneCh:
			if evType != EventTurnCompleted {
				t.Fatalf("expected EventTurnCompleted (instructions & initial context preserved), got %s", evType)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn.completed")
		}
	})

	// 4. Pre-canceled CancelTurn on an active ACP turn preserves active turn state
	//    (does NOT flip turnCanceled=true) so subsequent permission approvals still succeed!
	t.Run("pre_canceled_cancel_turn_preserves_approvals", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		rt := NewACPRuntime(ACPRuntimeConfig{
			Command:          os.Args[0],
			Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
			ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
			AllowUnsandboxed: true,
		})
		doneCh := make(chan EventType, 4)
		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:    "sess_acp_precan_cancel",
			WorkspaceDir: wsDir,
			Action:       ActionQueryAssist,
			Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
					doneCh <- ev.Type
				}
			},
			RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Decision: ApprovalApprove, OptionID: req.Options[0].OptionID}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close(context.Background())

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_keep_appr", Prompt: "delayed-permission-after-precancel"}); err != nil {
			t.Fatal(err)
		}
		preCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := h.CancelTurn(preCtx, "turn_keep_appr"); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled ACP CancelTurn = %v, want context.Canceled", err)
		}

		// Subsequent permission request on turn_keep_appr MUST still be approved -> EventTurnCompleted!
		select {
		case evType := <-doneCh:
			if evType != EventTurnCompleted {
				t.Fatalf("expected EventTurnCompleted (permission approved after pre-canceled CancelTurn), got %s", evType)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn.completed after pre-canceled CancelTurn")
		}
	})
}

func TestACPRound9ManagerPreCancelAndStrictSessionID(t *testing.T) {
	// 1. SessionManager.CancelTurn with a pre-canceled ctx MUST NOT set
	//    sess.turnCancelRequested or cancel existing pending approvals, AND
	//    subsequent approvals on the same running turn MUST remain accepted!
	t.Run("manager_pre_canceled_cancel_turn_preserves_pending_and_subsequent_approvals", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		rt := NewACPRuntime(ACPRuntimeConfig{
			Command:          os.Args[0],
			Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
			ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
			AllowUnsandboxed: true,
		})
		reg, err := NewWorkspaceRegistry([]string{wsDir})
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:   []Runtime{rt},
			Workspaces: reg,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_acp_r9",
			AdapterID:     "acp",
			WorkspaceID:   "ws-1",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_acp_r9", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		if _, err := mgr.StartTurn(context.Background(), "auth_acp_r9", sess.SessionID, TurnStartRequest{
			Prompt: "two-stage-permission-after-precancel",
		}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		waitApprovalID := func(stage string) string {
			t.Helper()
			deadline := time.After(3 * time.Second)
			for {
				select {
				case ev := <-sub.ch:
					if ev.Type == EventApprovalRequested {
						var p struct {
							ApprovalID string `json:"approvalId"`
						}
						if err := json.Unmarshal(ev.Payload, &p); err != nil || p.ApprovalID == "" {
							t.Fatalf("%s: malformed approval.requested: %s", stage, string(ev.Payload))
						}
						return p.ApprovalID
					}
					if ev.Type == EventTurnFailed {
						t.Fatalf("%s: unexpected turn.failed: %s", stage, string(ev.Payload))
					}
				case <-deadline:
					t.Fatalf("%s: timed out waiting for approval.requested", stage)
				}
			}
		}

		// Wait for approval #1 to be pending in SessionManager.
		appr1 := waitApprovalID("stage1")

		// Pre-canceled CancelTurn MUST fail with context.Canceled and leave
		// approval #1 pending + sess.turnCancelRequested == false!
		preCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if canceled, err := mgr.CancelTurn(preCtx, "auth_acp_r9", sess.SessionID); !errors.Is(err, context.Canceled) || canceled {
			t.Fatalf("pre-canceled mgr.CancelTurn = (%v, %v), want (false, context.Canceled)", canceled, err)
		}

		// Approval #1 MUST still be resolvable via ResolveApproval!
		if _, err := mgr.ResolveApproval("auth_acp_r9", sess.SessionID, appr1, ApprovalDecision{
			Decision: ApprovalApprove,
			OptionID: "opt-1",
		}); err != nil {
			t.Fatalf("ResolveApproval(stage1) after pre-canceled CancelTurn failed: %v", err)
		}

		// Subsequent approval #2 on the SAME turn MUST also be accepted and resolvable!
		appr2 := waitApprovalID("stage2")
		if _, err := mgr.ResolveApproval("auth_acp_r9", sess.SessionID, appr2, ApprovalDecision{
			Decision: ApprovalApprove,
			OptionID: "opt-1",
		}); err != nil {
			t.Fatalf("ResolveApproval(stage2) after pre-canceled CancelTurn failed: %v", err)
		}

		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnCompleted {
					return
				}
				if ev.Type == EventTurnFailed {
					t.Fatalf("unexpected turn.failed after approving both stages: %s", string(ev.Payload))
				}
			case <-deadline:
				t.Fatal("timed out waiting for turn.completed after approving both stages")
			}
		}
	})

	// 2. ACP session/update and session/request_permission with absent, null,
	//    empty, or wrong-case sessionId MUST NEVER be attributed to active turn.
	t.Run("strict_non_empty_exact_case_session_id_required", func(t *testing.T) {
		emitted := 0
		requested := 0
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_strict_acp",
			acpSessionID:    "acp_real_1",
			activeTurnID:    "turn_strict_1",
			turnGen:         1,
			sessionCtx:      context.Background(),
			approvalCancels: make(map[uint64]context.CancelFunc),
			callbacks: CallbackFuncs{
				EmitFunc: func(_ BridgeEvent) {
					emitted++
				},
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					requested++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		badUpdates := []string{
			`{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ABSENT_SID"}}}`,
			`{"sessionId":null,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"NULL_SID"}}}`,
			`{"sessionId":"","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"EMPTY_SID"}}}`,
			`{"sessionId":"   ","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"SPACE_SID"}}}`,
			`{"SessionId":"acp_real_1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"CASE_SID"}}}`,
		}
		for _, raw := range badUpdates {
			h.handleNotification("session/update", json.RawMessage(raw))
		}
		if emitted != 0 {
			t.Fatalf("expected 0 emitted events for missing/null/empty/wrong-case sessionId, got %d", emitted)
		}

		reqCtx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_strict_1",
			turnGen: 1,
			active:  true,
		})
		badPerms := []string{
			`{"toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
			`{"sessionId":null,"toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
			`{"sessionId":"","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
			`{"sessionId":"   ","toolCall":{"toolCallId":"tc1"},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`,
		}
		for _, raw := range badPerms {
			res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", json.RawMessage(raw))
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr for %s: %+v", raw, rpcErr)
			}
			out := res.(map[string]any)["outcome"].(map[string]any)["outcome"]
			if out != "cancelled" {
				t.Fatalf("expected cancelled for %s, got %#v", raw, res)
			}
		}
		if requested != 0 {
			t.Fatalf("expected 0 RequestApproval callbacks for missing/null/empty sessionId, got %d", requested)
		}
	})
}

func TestACPRound10TeardownDeadlockBlockedEnqueueAndCancelRecheck(t *testing.T) {
	// 1. Deterministically force readLoop exit (teardown->onExit->turnWG.Wait)
	//    to collide directly with ACP's ambiguous-prompt synchronous rpcToClose.Close
	//    via ah.onExitEntered + ah.beforePromptClose, AND run CloseAll inside a
	//    bounded goroutine so any deadlock regression fails fast instead of hanging!
	t.Run("concurrent_transport_exit_and_ambiguous_prompt_close_no_deadlock", func(t *testing.T) {
		for iter := 0; iter < 5; iter++ {
			rt := NewACPRuntime(ACPRuntimeConfig{
				Command:          os.Args[0],
				Args:             []string{"-test.run=^TestACPHelperProcess$", "--"},
				ExtraEnv:         []string{"GO_WANT_ACP_HELPER=1", "ACP_EXPECT_MCP=0"},
				ShutdownGrace:    100 * time.Millisecond,
				AllowUnsandboxed: true,
			})
			mgr, err := NewSessionManager(SessionManagerConfig{
				Runtimes:           []Runtime{rt},
				MaxSessionsPerAuth: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			closeMgr := func(reason string) {
				doneCh := make(chan struct{})
				go func() {
					cCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cCancel()
					mgr.CloseAll(cCtx, reason)
					close(doneCh)
				}()
				select {
				case <-doneCh:
				case <-time.After(2 * time.Second):
					t.Fatalf("iter %d mgr.CloseAll(%q) did not finish within 2s (deadlock regression)", iter, reason)
				}
			}

			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_deadlock_r10",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				closeMgr("fail")
				t.Fatalf("iter %d CreateSession: %v", iter, err)
			}
			// Install deterministic collision hooks: wait until handleProcessExit
			// has ACTUALLY been entered (right before h.turnWG.Wait) BEFORE the
			// prompt worker calls synchronous rpcToClose.Close(closeCtx)!
			mgr.mu.Lock()
			ms := mgr.sessions[sess.SessionID]
			mgr.mu.Unlock()
			ah := ms.handle.(*acpSessionHandle)
			exitEnteredCh := make(chan struct{})
			var exitEnteredOnce sync.Once
			ah.onExitEntered = func() {
				exitEnteredOnce.Do(func() { close(exitEnteredCh) })
			}
			hookHit := make(chan bool, 1)
			ah.beforePromptClose = func() {
				observedOnExit := false
				select {
				case <-exitEnteredCh:
					observedOnExit = true
				case <-time.After(1 * time.Second):
				}
				select {
				case hookHit <- observedOnExit:
				default:
				}
			}

			_, sub, _, hub, err := mgr.SubscribeEvents("auth_deadlock_r10", sess.SessionID, 0)
			if err != nil {
				closeMgr("fail")
				t.Fatal(err)
			}

			startedAt := time.Now()
			if _, err := mgr.StartTurn(context.Background(), "auth_deadlock_r10", sess.SessionID, TurnStartRequest{
				Prompt: "malformed-prompt-reply-bogus-and-exit",
			}); err != nil {
				hub.Unsubscribe(sub)
				closeMgr("fail")
				t.Fatalf("iter %d StartTurn: %v", iter, err)
			}

			sawFailed := false
			sawClosed := false
			deadline := time.After(2 * time.Second)
			for !sawFailed || !sawClosed {
				select {
				case ev := <-sub.ch:
					if ev.Type == EventTurnFailed {
						sawFailed = true
					}
					if ev.Type == EventSessionClosed {
						sawClosed = true
					}
				case <-deadline:
					hub.Unsubscribe(sub)
					closeMgr("timeout")
					t.Fatalf("iter %d deadlocked/timed out waiting for turn.failed (%v) and session.closed (%v)", iter, sawFailed, sawClosed)
				}
			}
			select {
			case closedBeforeTimeout := <-hookHit:
				if !closedBeforeTimeout {
					hub.Unsubscribe(sub)
					closeMgr("timeout_hook")
					t.Fatalf("iter %d ah.rpc.done did not close within 1s inside beforePromptClose", iter)
				}
			default:
				hub.Unsubscribe(sub)
				closeMgr("nohook")
				t.Fatalf("iter %d expected deterministic beforePromptClose collision hook to run", iter)
			}
			if elapsed := time.Since(startedAt); elapsed >= 2*time.Second {
				hub.Unsubscribe(sub)
				closeMgr("slow")
				t.Fatalf("iter %d took %v (expected <2s)", iter, elapsed)
			}
			hub.Unsubscribe(sub)
			closeMgr("done")
		}
	})

	// 2. Post-delegation blocked-enqueue timeout through SessionManager.CancelTurn
	//    (caller ctx is LIVE when entering CancelTurn, then expires while ACP
	//    outbound write queue is saturated) MUST preserve pending approvals!
	t.Run("manager_post_delegation_blocked_enqueue_cancel_preserves_approvals", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
			pending:    make(map[string]chan rpcCallResult),
		}
		// Saturate outbound queue so Notify blocks until caller ctx expires.
		rpc.outCh <- []byte("{}\n")

		var handleRef *acpSessionHandle
		var cbRef SessionCallbacks
		rt := &fakeRuntime{
			id:          "acp",
			displayName: "ACP Stub",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				cbRef = cb
				handleRef = &acpSessionHandle{
					rpc:             rpc,
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_blocked_q_1",
					activeTurnID:    "pub_blocked_1",
					turnGen:         1,
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
				}
				return &fakeSessionHandle{
					onStartTurn: func(_ context.Context, turnReq TurnStartRequest, _ SessionCallbacks) (string, error) {
						handleRef.mu.Lock()
						handleRef.activeTurnID = turnReq.TurnID
						handleRef.mu.Unlock()
						return turnReq.TurnID, nil
					},
					onCancelTurn: func(ctx context.Context, turnID string, _ SessionCallbacks) error {
						return handleRef.CancelTurn(ctx, turnID)
					},
				}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_blocked_q",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_blocked_q", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		turnID, err := mgr.StartTurn(context.Background(), "auth_blocked_q", sess.SessionID, TurnStartRequest{Prompt: "blocked-q"})
		if err != nil {
			t.Fatal(err)
		}

		// Register a pending approval through both ACP handle and SessionManager.
		apprCtx, cleanup, ok := handleRef.registerApprovalCancel(context.Background(), turnID, 1)
		if !ok {
			t.Fatal("registerApprovalCancel failed")
		}
		defer cleanup()
		apprResCh := make(chan struct {
			dec ApprovalDecision
			err error
		}, 1)
		go func() {
			dec, aErr := cbRef.RequestApproval(apprCtx, ApprovalRequest{
				TurnID: turnID,
				Kind:   ApprovalKindPermission,
				Title:  "Allow blocked-q test",
				Options: []ApprovalOption{
					{OptionID: "opt-1", Name: "Allow once", Kind: "allow_once"},
				},
			})
			apprResCh <- struct {
				dec ApprovalDecision
				err error
			}{dec: dec, err: aErr}
		}()

		var approvalID string
		deadline := time.After(2 * time.Second)
		for approvalID == "" {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventApprovalRequested {
					var p struct {
						ApprovalID string `json:"approvalId"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					approvalID = p.ApprovalID
				}
			case <-deadline:
				t.Fatal("timed out waiting for approval.requested")
			}
		}

		// LIVE ctx with 50ms timeout passes SessionManager's up-front ctx.Err() check
		// and expires post-delegation while blocked on ACP's saturated outCh!
		cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		canceled, cancelErr := mgr.CancelTurn(cancelCtx, "auth_blocked_q", sess.SessionID)
		if canceled || !errors.Is(cancelErr, context.DeadlineExceeded) {
			t.Fatalf("blocked-enqueue mgr.CancelTurn = (%v, %v), want (false, context.DeadlineExceeded)", canceled, cancelErr)
		}
		if apprCtx.Err() != nil {
			t.Fatalf("ACP approval context was erroneously canceled on blocked-enqueue timeout: %v", apprCtx.Err())
		}

		// Pending approval MUST remain intact and resolvable via ResolveApproval!
		if _, err := mgr.ResolveApproval("auth_blocked_q", sess.SessionID, approvalID, ApprovalDecision{
			Decision: ApprovalApprove,
			OptionID: "opt-1",
		}); err != nil {
			t.Fatalf("ResolveApproval after blocked-enqueue CancelTurn timeout failed: %v", err)
		}
		select {
		case res := <-apprResCh:
			if res.err != nil || res.dec.Decision != ApprovalApprove {
				t.Fatalf("unexpected approval outcome: dec=%+v err=%v", res.dec, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for approval outcome")
		}
	})

	// 3. ACP handleServerRequest MUST recheck h.turnCanceled under h.mu right
	//    before returning mapACPPermissionOutcome so a concurrent ApprovalApprove
	//    resolving right after CancelTurn queues session/cancel NEVER replies "selected"!
	t.Run("permission_decision_rechecks_canceled_before_returning_selected", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 4),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
			pending:    make(map[string]chan rpcCallResult),
		}
		inRequest := make(chan struct{})
		releaseApprove := make(chan struct{})
		h := &acpSessionHandle{
			rpc:             rpc,
			redactor:        newSecretRedactor(),
			sessionID:       "sess_recheck_cancel",
			acpSessionID:    "acp_recheck_1",
			activeTurnID:    "turn_recheck_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inRequest)
					<-releaseApprove
					// Deliberately return ApprovalApprove even though apprCtx was
					// canceled (modeling a concurrent ResolveApproval winning the race).
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		reqCtx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_recheck_1",
			turnGen: 1,
			active:  true,
		})
		params, _ := json.Marshal(map[string]any{
			"sessionId": "acp_recheck_1",
			"toolCall":  map[string]any{"toolCallId": "tc_recheck", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
			"options": []map[string]any{
				{"optionId": "raw_allow_1", "name": "Allow once", "kind": "allow_once"},
			},
		})

		resCh := make(chan any, 1)
		go func() {
			res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", params)
			if rpcErr != nil {
				resCh <- rpcErr
				return
			}
			resCh <- res
		}()

		<-inRequest
		// Queue session/cancel (flips h.turnCanceled = true).
		if err := h.CancelTurn(context.Background(), "turn_recheck_1"); err != nil {
			t.Fatalf("CancelTurn: %v", err)
		}
		// Now let RequestApproval return ApprovalApprove!
		close(releaseApprove)

		rawRes := <-resCh
		resMap, ok := rawRes.(map[string]any)
		if !ok {
			t.Fatalf("unexpected handleServerRequest result: %#v", rawRes)
		}
		outcomeMap := resMap["outcome"].(map[string]any)
		if outcomeMap["outcome"] != "cancelled" {
			t.Fatalf("expected cancelled outcome after CancelTurn queued session/cancel, got %#v", outcomeMap)
		}
	})

	// 4. Wire-level ordering invariant through production stdioRPCClient.handleLine:
	//    feed raw JSON-RPC 2.0 session/request_permission frames into rpc.handleLine
	//    while ApprovalApprove races CancelTurn across 30 iterations and assert:
	//    (a) EXACTLY 2 frames (zero duplicate replies from fallback!), and
	//    (b) NO "selected" permission reply EVER appears after "session/cancel"!
	t.Run("wire_ordering_no_selected_permission_after_session_cancel", func(t *testing.T) {
		rawPermFrame, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_wire_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_wire_1",
				"toolCall":  map[string]any{"toolCallId": "tc_wire", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
				"options": []map[string]any{
					{"optionId": "raw_allow_wire", "name": "Allow once", "kind": "allow_once"},
				},
			},
		})
		for iter := 0; iter < 30; iter++ {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			inRequest := make(chan struct{})
			startRace := make(chan struct{})
			h := &acpSessionHandle{
				redactor:        newSecretRedactor(),
				sessionID:       "sess_wire_order",
				acpSessionID:    "acp_wire_1",
				activeTurnID:    "turn_wire_1",
				turnGen:         1,
				sessionCtx:      sessionCtx,
				sessionCancel:   sessionCancel,
				approvalCancels: make(map[uint64]context.CancelFunc),
				outboundSem:     make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
						close(inRequest)
						<-startRace
						return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
					},
				},
			}
			rpc := &stdioRPCClient{
				outCh:            make(chan []byte, 8),
				closingCh:        make(chan struct{}),
				writerDone:       make(chan struct{}),
				done:             make(chan struct{}),
				clientCtx:        context.Background(),
				redactor:         newSecretRedactor(),
				pending:          make(map[string]chan rpcCallResult),
				reqSem:           make(chan struct{}, 4),
				onRequestPrepare: h.prepareServerRequest,
				onRequest:        h.handleServerRequest,
			}
			h.rpc = rpc

			// Dispatch via production stdioRPCClient.handleLine!
			if fatal := rpc.handleLine(rawPermFrame); fatal {
				sessionCancel()
				t.Fatalf("iter %d handleLine returned fatal=true", iter)
			}

			var cancelWG sync.WaitGroup
			cancelWG.Add(1)
			go func() {
				defer cancelWG.Done()
				<-startRace
				_ = h.CancelTurn(context.Background(), "turn_wire_1")
			}()

			// Wait until RequestApproval is active, then release BOTH goroutines
			// simultaneously to collide directly on h.outboundSem!
			<-inRequest
			close(startRace)
			rpc.reqWG.Wait()
			cancelWG.Wait()
			sessionCancel()

			// Drain all frames in exact FIFO wire order from rpc.outCh.
			sawCancelNotif := false
			frameCount := 0
			for len(rpc.outCh) > 0 {
				frame := <-rpc.outCh
				frameCount++
				var msg struct {
					Method string `json:"method"`
					Result struct {
						Outcome struct {
							Outcome string `json:"outcome"`
						} `json:"outcome"`
					} `json:"result"`
				}
				if err := json.Unmarshal(frame, &msg); err != nil {
					t.Fatalf("iter %d invalid outbound frame %s: %v", iter, string(frame), err)
				}
				if msg.Method == "session/cancel" {
					sawCancelNotif = true
					continue
				}
				if sawCancelNotif && msg.Result.Outcome.Outcome == "selected" {
					t.Fatalf("iter %d WIRE ORDER VIOLATION: 'selected' permission response appeared AFTER session/cancel: %s", iter, string(frame))
				}
			}
			if frameCount != 2 || !sawCancelNotif {
				t.Fatalf("iter %d expected 2 outbound frames (permission reply + session/cancel), got %d (sawCancel=%v)", iter, frameCount, sawCancelNotif)
			}
		}
	})

	// 5. Context-cancellable ACP outboundSem: while a permission reply holds
	//    outboundSem blocked on a saturated outCh, CancelTurn with a short caller
	//    deadline MUST return context.DeadlineExceeded promptly without hanging
	//    and without mutating h.turnCanceled!
	t.Run("cancel_turn_honors_caller_deadline_while_permission_reply_stalled_on_outCh", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_stalled_sem",
			acpSessionID:    "acp_stalled_1",
			activeTurnID:    "turn_stalled_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:            make(chan []byte, 1),
			closingCh:        make(chan struct{}),
			writerDone:       make(chan struct{}),
			done:             make(chan struct{}),
			clientCtx:        sessionCtx,
			redactor:         newSecretRedactor(),
			pending:          make(map[string]chan rpcCallResult),
			reqSem:           make(chan struct{}, 4),
			onRequestPrepare: h.prepareServerRequest,
			onRequest:        h.handleServerRequest,
		}
		h.rpc = rpc
		// Saturate outCh so the permission reply blocks inside respond while holding outboundSem.
		rpc.outCh <- []byte("{}\n")

		rawPermFrame, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_stalled_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_stalled_1",
				"toolCall":  map[string]any{"toolCallId": "tc_stalled", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
				"options": []map[string]any{
					{"optionId": "raw_allow_stalled", "name": "Allow once", "kind": "allow_once"},
				},
			},
		})
		if fatal := rpc.handleLine(rawPermFrame); fatal {
			t.Fatal("handleLine returned fatal=true")
		}

		// Wait until the permission reply has acquired h.outboundSem and is stalled on outCh.
		waitSem := time.Now().Add(2 * time.Second)
		for len(h.outboundSem) == 0 {
			if time.Now().After(waitSem) {
				sessionCancel()
				rpc.reqWG.Wait()
				t.Fatal("timed out waiting for permission reply to acquire outboundSem")
			}
			time.Sleep(2 * time.Millisecond)
		}

		startedAt := time.Now()
		cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := h.CancelTurn(cancelCtx, "turn_stalled_1")
		elapsed := time.Since(startedAt)
		if !errors.Is(err, context.DeadlineExceeded) {
			sessionCancel()
			rpc.reqWG.Wait()
			t.Fatalf("CancelTurn while permission reply stalled = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			sessionCancel()
			rpc.reqWG.Wait()
			t.Fatalf("CancelTurn hung past caller deadline: %v", elapsed)
		}
		h.mu.Lock()
		canceledFlag := h.turnCanceled
		h.mu.Unlock()
		if canceledFlag {
			sessionCancel()
			rpc.reqWG.Wait()
			t.Fatal("expected h.turnCanceled to remain false after CancelTurn timed out on outboundSem")
		}

		// Drain outCh so the stalled permission reply finishes cleanly.
		<-rpc.outCh
		rpc.reqWG.Wait()
	})
}

func TestACPRound13Hardening(t *testing.T) {
	// 1. Timed-out permission reply enqueue on saturated outCh MUST fail closed
	//    and retire the ACP transport/session so the child can never stall waiting
	//    on a dropped permission reply.
	t.Run("approval_reply_enqueue_timeout_retires_transport_fail_closed", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		retiredCh := make(chan struct{}, 1)
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_reply_fail",
			acpSessionID:    "acp_reply_fail_1",
			activeTurnID:    "turn_reply_fail_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		h.OnTransportClosed(func() {
			retiredCh <- struct{}{}
		})
		rpc := &stdioRPCClient{
			outCh:            make(chan []byte, 1),
			closingCh:        make(chan struct{}),
			writerDone:       make(chan struct{}),
			done:             make(chan struct{}),
			clientCtx:        sessionCtx,
			redactor:         newSecretRedactor(),
			pending:          make(map[string]chan rpcCallResult),
			reqSem:           make(chan struct{}, 4),
			onRequestPrepare: h.prepareServerRequest,
			onRequest:        h.handleServerRequest,
		}
		h.rpc = rpc
		// Saturate outCh (with writerDone open!) so the permission reply genuinely
		// times out on approvalReplyEnqueueTimeout (50ms) rather than writerDone.
		rpc.outCh <- []byte("{}\n")

		startedAt := time.Now()
		rawPermFrame, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_timeout_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_reply_fail_1",
				"toolCall":  map[string]any{"toolCallId": "tc_to", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
				"options": []map[string]any{
					{"optionId": "raw_allow_to", "name": "Allow once", "kind": "allow_once"},
				},
			},
		})
		if fatal := rpc.handleLine(rawPermFrame); fatal {
			t.Fatal("handleLine returned fatal=true")
		}

		// Server-request goroutine MUST finish promptly after the 50ms reply enqueue
		// timeout without deadlocking reqWG.
		reqDone := make(chan struct{})
		go func() {
			rpc.reqWG.Wait()
			close(reqDone)
		}()
		select {
		case <-reqDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ACP permission handler goroutine to exit after reply timeout")
		}
		if elapsed := time.Since(startedAt); elapsed < 40*time.Millisecond {
			t.Fatalf("ACP approval reply exited too early (%v), expected >=40ms reply enqueue timeout", elapsed)
		}

		select {
		case <-retiredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for unconditional OnTransportClosed after ACP approval reply timeout")
		}

		h.mu.Lock()
		retiring := h.retiring
		closed := h.closed
		h.mu.Unlock()
		if !retiring || !closed {
			t.Fatalf("expected handle retiring=true closed=true, got retiring=%v closed=%v", retiring, closed)
		}
		if err := rpc.Notify(context.Background(), "session/cancel", map[string]any{"sessionId": "acp_reply_fail_1"}); err == nil {
			t.Fatal("expected failed/closed rpc transport to reject subsequent Notify")
		}
	})

	// 2. StartTurn blocked on a full outCh MUST NOT hold h.mu so a concurrent
	//    CancelTurn with a short deadline returns context.DeadlineExceeded promptly.
	t.Run("cancel_turn_honors_deadline_while_start_turn_blocked_on_outCh", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  sessionCtx,
			redactor:   newSecretRedactor(),
			pending:    make(map[string]chan rpcCallResult),
		}
		// Fill outCh so StartTurn blocks inside rpc.startCall("session/prompt").
		rpc.outCh <- []byte("{}\n")

		h := &acpSessionHandle{
			rpc:             rpc,
			redactor:        newSecretRedactor(),
			sessionID:       "sess_start_blocked",
			acpSessionID:    "acp_start_blocked_1",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			outboundSem:     make(chan struct{}, 1),
		}

		startCtx, cancelStart := context.WithCancel(context.Background())
		defer cancelStart()
		startDone := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(startCtx, TurnStartRequest{
				TurnID: "turn_start_blocked",
				Prompt: "blocked prompt",
			})
			startDone <- err
		}()

		// Wait until StartTurn has reserved outboundSem and entered startCall.
		waitDeadline := time.Now().Add(2 * time.Second)
		for len(h.outboundSem) == 0 {
			if time.Now().After(waitDeadline) {
				cancelStart()
				t.Fatal("timed out waiting for StartTurn to acquire outboundSem")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Unrelated turnID must fail immediately without blocking on h.mu.
		if err := h.CancelTurn(context.Background(), "unrelated_turn"); !errors.Is(err, errNoActiveTurn) {
			cancelStart()
			t.Fatalf("CancelTurn(unrelated_turn) = %v, want errNoActiveTurn", err)
		}

		// Matching starting turnID must block on outboundSem (NOT h.mu) and honor
		// its short caller deadline promptly.
		startedAt := time.Now()
		shortCtx, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancelShort()
		err := h.CancelTurn(shortCtx, "turn_start_blocked")
		elapsed := time.Since(startedAt)
		if !errors.Is(err, context.DeadlineExceeded) {
			cancelStart()
			t.Fatalf("CancelTurn while StartTurn blocked = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			cancelStart()
			t.Fatalf("CancelTurn hung past caller deadline: %v", elapsed)
		}

		cancelStart()
		select {
		case sErr := <-startDone:
			if !errors.Is(sErr, errTurnStartRejected) {
				t.Fatalf("canceled StartTurn = %v, want errTurnStartRejected", sErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for canceled StartTurn to return")
		}
		h.mu.Lock()
		stillStarting := h.turnStarting
		h.mu.Unlock()
		if stillStarting {
			t.Fatal("expected h.turnStarting=false after canceled StartTurn")
		}
	})

	// 3. CancelTurn #1 blocked on a full outCh inside rpc.Notify MUST NOT hold
	//    h.mu so a concurrent CancelTurn #2 with a short deadline returns
	//    context.DeadlineExceeded promptly without hanging on h.mu.
	t.Run("cancel_turn_honors_deadline_while_other_cancel_turn_blocked_on_outCh", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  sessionCtx,
			redactor:   newSecretRedactor(),
			pending:    make(map[string]chan rpcCallResult),
		}
		// Fill outCh so CancelTurn #1 blocks inside rpc.Notify("session/cancel").
		rpc.outCh <- []byte("{}\n")

		h := &acpSessionHandle{
			rpc:             rpc,
			redactor:        newSecretRedactor(),
			sessionID:       "sess_cancel_blocked",
			acpSessionID:    "acp_cancel_blocked_1",
			activeTurnID:    "turn_cancel_blocked",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			outboundSem:     make(chan struct{}, 1),
		}

		cancel1Ctx, stopCancel1 := context.WithCancel(context.Background())
		defer stopCancel1()
		cancel1Done := make(chan error, 1)
		go func() {
			cancel1Done <- h.CancelTurn(cancel1Ctx, "turn_cancel_blocked")
		}()

		waitDeadline := time.Now().Add(2 * time.Second)
		for len(h.outboundSem) == 0 {
			if time.Now().After(waitDeadline) {
				stopCancel1()
				t.Fatal("timed out waiting for CancelTurn #1 to acquire outboundSem")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Non-matching turnID must return errNoActiveTurn immediately (proving h.mu is NOT held!).
		if err := h.CancelTurn(context.Background(), "other_turn"); !errors.Is(err, errNoActiveTurn) {
			stopCancel1()
			t.Fatalf("CancelTurn(other_turn) while CancelTurn #1 blocked = %v, want errNoActiveTurn", err)
		}

		// Concurrent CancelTurn #2 for the same turn MUST honor its 50ms deadline.
		startedAt := time.Now()
		shortCtx, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancelShort()
		err := h.CancelTurn(shortCtx, "turn_cancel_blocked")
		elapsed := time.Since(startedAt)
		if !errors.Is(err, context.DeadlineExceeded) {
			stopCancel1()
			t.Fatalf("CancelTurn #2 while CancelTurn #1 blocked = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 500*time.Millisecond {
			stopCancel1()
			t.Fatalf("CancelTurn #2 hung past caller deadline: %v", elapsed)
		}

		stopCancel1()
		select {
		case c1Err := <-cancel1Done:
			if !errors.Is(c1Err, context.Canceled) {
				t.Fatalf("canceled CancelTurn #1 = %v, want context.Canceled", c1Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for canceled CancelTurn #1 to return")
		}
	})
}

func TestACPRound14Hardening(t *testing.T) {
	// 1. When approval #1's reply enqueue fails, retiring/closed flags and
	//    rpc.failTransport MUST take effect BEFORE h.releaseOutbound() so a
	//    second waiting approval can NEVER acquire outboundSem and enqueue "selected".
	t.Run("second_approval_fenced_before_outboundSem_released_on_reply_failure", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 4),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  sessionCtx,
			redactor:   newSecretRedactor(),
			pending:    make(map[string]chan rpcCallResult),
			reqSem:     make(chan struct{}, 4),
		}
		h := &acpSessionHandle{
			rpc:             rpc,
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_fence_r14",
			acpSessionID:    "acp_fence_1",
			activeTurnID:    "turn_fence_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		params, _ := json.Marshal(map[string]any{
			"sessionId": "acp_fence_1",
			"toolCall":  map[string]any{"toolCallId": "tc_fence", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
			"options": []map[string]any{
				{"optionId": "raw_allow_fence", "name": "Allow once", "kind": "allow_once"},
			},
		})
		snap := acpTurnSnapshot{turnID: "turn_fence_1", turnGen: 1, active: true}

		inRespond1 := make(chan struct{})
		releaseRespond1 := make(chan struct{})
		ctx1 := context.WithValue(sessionCtx, rpcRequestMetaKey{}, snap)
		ctx1 = context.WithValue(ctx1, rpcResponderKey{}, rpcRespondFunc(func(_ context.Context, _ any, _ *rpcError) error {
			close(inRespond1)
			<-releaseRespond1
			return context.DeadlineExceeded
		}))

		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = h.handleServerRequest(ctx1, "session/request_permission", params)
		}()
		<-inRespond1

		// Launch approval #2 while approval #1 holds outboundSem in failing respond.
		var appr2Outcome map[string]any
		ctx2 := context.WithValue(sessionCtx, rpcRequestMetaKey{}, snap)
		ctx2 = context.WithValue(ctx2, rpcResponderKey{}, rpcRespondFunc(func(respCtx context.Context, result any, _ *rpcError) error {
			if m, ok := result.(map[string]any); ok {
				appr2Outcome = m
			}
			return rpc.replyResultCtx(respCtx, json.RawMessage(`"perm_2"`), result)
		}))
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			_, _ = h.handleServerRequest(ctx2, "session/request_permission", params)
		}()
		time.Sleep(20 * time.Millisecond)

		close(releaseRespond1)
		<-done1
		<-done2

		// outCh had capacity 4 and was empty: if approval #2 wasn't fenced BEFORE
		// releaseOutbound(), it would have enqueued "selected" onto outCh!
		if len(rpc.outCh) != 0 {
			frame := <-rpc.outCh
			t.Fatalf("second waiting ACP approval erroneously enqueued frame after reply #1 failure: %s", string(frame))
		}
		if appr2Outcome != nil {
			if om, ok := appr2Outcome["outcome"].(map[string]any); ok && om["outcome"] == "selected" {
				t.Fatalf("second waiting ACP approval produced 'selected' outcome after reply #1 failure: %#v", appr2Outcome)
			}
		}
	})

	// 2. Reply-enqueue failure destroys the entire child transport, so it MUST
	//    notify SessionManager unconditionally via OnTransportClosed (closing
	//    the session and freeing its quota slot even if a successor turn replaced
	//    the original turn!).
	t.Run("reply_enqueue_failure_closes_session_even_after_successor_turn", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  sessionCtx,
			redactor:   newSecretRedactor(),
			pending:    make(map[string]chan rpcCallResult),
			reqSem:     make(chan struct{}, 4),
		}
		rpc.outCh <- []byte("{}\n") // Saturate outCh so reply enqueue fails!

		var handleRef *acpSessionHandle
		var cbRef SessionCallbacks
		rt := &acpReplyFailureTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*acpReplyFailureHandleWrap, error) {
				cbRef = cb
				handleRef = &acpSessionHandle{
					rpc:             rpc,
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_succ_1",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					outboundSem:     make(chan struct{}, 1),
				}
				return &acpReplyFailureHandleWrap{h: handleRef}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_acp_succ",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Start Turn 1, then complete it and start successor Turn 2!
		turn1, err := mgr.StartTurn(context.Background(), "auth_acp_succ", sess.SessionID, TurnStartRequest{Prompt: "turn 1"})
		if err != nil {
			t.Fatal(err)
		}
		cbRef.Emit(BridgeEvent{
			SessionID: sess.SessionID,
			TurnID:    turn1,
			Type:      EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID string `json:"turnId"`
			}{TurnID: turn1}),
		})
		turn2, err := mgr.StartTurn(context.Background(), "auth_acp_succ", sess.SessionID, TurnStartRequest{Prompt: "turn 2"})
		if err != nil {
			t.Fatalf("StartTurn(turn 2): %v", err)
		}
		if turn2 == turn1 {
			t.Fatal("expected distinct successor turn ID")
		}

		// Trigger reply-enqueue failure referencing stale turn1!
		cancels, rpcToClose, fireGone := handleRef.beginReplyEnqueueFailureRetirement(turn1)
		handleRef.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, fireGone)

		// SessionManager MUST unconditionally close the session and reclaim the
		// quota slot (MaxSessionsPerAuth=1) even though turn2 replaced turn1!
		deadline := time.Now().Add(2 * time.Second)
		for {
			s2, createErr := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_acp_succ",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if createErr == nil {
				_ = mgr.DeleteSession(context.Background(), "auth_acp_succ", s2.SessionID)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("SessionManager did not reclaim quota slot after ACP reply-enqueue failure (successor turn active): %v", createErr)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	// 3. Immediate child session/update and session/request_permission emitted
	//    the instant session/prompt hits outCh (before StartTurn emits turn.started)
	//    MUST both be preserved and delivered strictly AFTER turn.started!
	t.Run("immediate_child_update_and_permission_preserved_after_turn_started", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var orderMu sync.Mutex
		var order []string
		var gotDelta string
		var gotPermReq ApprovalRequest
		updateParked := make(chan struct{})
		var updateParkedOnce sync.Once

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_fast_child",
			acpSessionID:    "acp_fast_1",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			outboundSem:     make(chan struct{}, 1),
			onNotificationEntered: func(method string) {
				if method == "session/update" {
					updateParkedOnce.Do(func() { close(updateParked) })
				}
			},
			beforeTurnStartedEmit: func() {
				// Deterministically wait until the child's immediate
				// session/request_permission + session/update have BOTH been
				// received and parked on startedCh strictly BEFORE Emit(turn.started)
				// begins (zero time.Sleep!).
				select {
				case <-updateParked:
				case <-time.After(2 * time.Second):
					t.Errorf("timed out waiting for immediate session/update before Emit(turn.started)")
				}
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					orderMu.Lock()
					order = append(order, string(ev.Type))
					if ev.Type == EventMessageDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						gotDelta += p.Delta
					}
					orderMu.Unlock()
				},
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					orderMu.Lock()
					order = append(order, string(EventApprovalRequested))
					gotPermReq = req
					orderMu.Unlock()
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:            make(chan []byte, 8),
			closingCh:        make(chan struct{}),
			writerDone:       make(chan struct{}),
			done:             make(chan struct{}),
			clientCtx:        sessionCtx,
			redactor:         newSecretRedactor(),
			pending:          make(map[string]chan rpcCallResult),
			reqSem:           make(chan struct{}, 4),
			onNotification:   h.handleNotification,
			onRequestPrepare: h.prepareServerRequest,
			onRequest:        h.handleServerRequest,
		}
		h.rpc = rpc

		// Simulated ultra-fast ACP child: the instant session/prompt hits outCh
		// (WITHOUT waiting for Emit(turn.started)!), immediately deliver
		// session/request_permission + session/update into rpc.handleLine!
		childDone := make(chan error, 1)
		go func() {
			promptFrame := <-rpc.outCh
			var promptMsg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal(promptFrame, &promptMsg); err != nil || promptMsg.Method != "session/prompt" {
				childDone <- fmt.Errorf("expected session/prompt, got %s", string(promptFrame))
				return
			}

			permFrame, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      "perm_fast_1",
				"method":  "session/request_permission",
				"params": map[string]any{
					"sessionId": "acp_fast_1",
					"toolCall":  map[string]any{"toolCallId": "tc_fast", "title": "Fast run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
					"options": []map[string]any{
						{"optionId": "raw_allow_fast", "name": "Allow once", "kind": "allow_once"},
					},
				},
			})
			updateFrame, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": "acp_fast_1",
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "instant-delta"},
					},
				},
			})
			// Feed BOTH permission and update immediately upon reading session/prompt;
			// updateFrame triggers onNotificationEntered which deterministically
			// releases beforeTurnStartedEmit strictly after both are parked!
			if fatal := rpc.handleLine(permFrame); fatal {
				childDone <- errors.New("permFrame handleLine fatal")
				return
			}
			if fatal := rpc.handleLine(updateFrame); fatal {
				childDone <- errors.New("updateFrame handleLine fatal")
				return
			}

			// Await permission reply frame on outCh.
			select {
			case replyFrame := <-rpc.outCh:
				var rep struct {
					Result struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					} `json:"result"`
				}
				if err := json.Unmarshal(replyFrame, &rep); err != nil {
					childDone <- err
					return
				}
				if rep.Result.Outcome.Outcome != "selected" || rep.Result.Outcome.OptionID != "raw_allow_fast" {
					childDone <- fmt.Errorf("unexpected permission reply: %s", string(replyFrame))
					return
				}
			case <-time.After(2 * time.Second):
				childDone <- errors.New("timed out waiting for permission reply")
				return
			}

			// Complete session/prompt!
			respFrame, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      promptMsg.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
			_ = rpc.handleLine(respFrame)
			childDone <- nil
		}()

		turnID, err := h.StartTurn(context.Background(), TurnStartRequest{
			TurnID: "turn_fast_1",
			Prompt: "go fast",
		})
		if err != nil || turnID != "turn_fast_1" {
			t.Fatalf("StartTurn = (%q, %v)", turnID, err)
		}
		if err := <-childDone; err != nil {
			t.Fatalf("fast child failed: %v", err)
		}
		h.turnWG.Wait()
		h.waitTerminalEmits()
		rpc.reqWG.Wait()

		orderMu.Lock()
		gotOrder := append([]string(nil), order...)
		delta := gotDelta
		permReq := gotPermReq
		orderMu.Unlock()

		if delta != "instant-delta" {
			t.Fatalf("message.delta = %q, want instant-delta (order=%v)", delta, gotOrder)
		}
		if permReq.Title != "Fast run" || permReq.TurnID != "turn_fast_1" {
			t.Fatalf("unexpected permission request: %+v", permReq)
		}
		if len(gotOrder) < 4 || gotOrder[0] != string(EventTurnStarted) {
			t.Fatalf("expected turn.started strictly first before update & approval, got order=%v", gotOrder)
		}
		sawDelta := false
		sawAppr := false
		for _, ev := range gotOrder[1:] {
			if ev == string(EventMessageDelta) {
				sawDelta = true
			}
			if ev == string(EventApprovalRequested) {
				sawAppr = true
			}
		}
		if !sawDelta || !sawAppr {
			t.Fatalf("missing message.delta (%v) or approval.requested (%v) after turn.started; order=%v", sawDelta, sawAppr, gotOrder)
		}
	})
}

type acpReplyFailureTestRuntime struct {
	id      string
	onStart func(req SessionStartRequest, cb SessionCallbacks) (*acpReplyFailureHandleWrap, error)
}

func (r *acpReplyFailureTestRuntime) ID() string                { return r.id }
func (r *acpReplyFailureTestRuntime) DisplayName() string       { return "ACP Reply Failure Stub" }
func (r *acpReplyFailureTestRuntime) Available() (bool, string) { return true, "" }
func (r *acpReplyFailureTestRuntime) StartSession(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	return r.onStart(req, cb)
}

type acpReplyFailureHandleWrap struct {
	h *acpSessionHandle
}

func (w *acpReplyFailureHandleWrap) StartTurn(_ context.Context, req TurnStartRequest) (string, error) {
	return req.TurnID, nil
}
func (w *acpReplyFailureHandleWrap) CancelTurn(_ context.Context, _ string) error { return nil }
func (w *acpReplyFailureHandleWrap) Close(ctx context.Context) error              { return w.h.Close(ctx) }
func (w *acpReplyFailureHandleWrap) OnTransportClosed(fn func())                  { w.h.OnTransportClosed(fn) }
func (w *acpReplyFailureHandleWrap) OnTurnTransportRetire(fn func(string, string)) {
	w.h.OnTurnTransportRetire(fn)
}

func TestACPRound15Hardening(t *testing.T) {
	// 1. ACP fallback/reply-enqueue failure racing with prompt worker Close() AND
	//    a successor turn attempt MUST preserve transport failure across teardown,
	//    invoke OnTransportClosed unconditionally, and NEVER strand the session or
	//    leak the concurrency quota slot!
	t.Run("fallback_failure_racing_prompt_close_and_successor_turn_reclaims_quota", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		var mgr *SessionManager
		var sessID string
		var turn1ID string
		var rpcRef *stdioRPCClient
		var handleRef *acpSessionHandle
		var onExitFired atomic.Bool
		var successorReplaced atomic.Bool
		successorDone := make(chan struct{})
		var successorOnce sync.Once

		rt := &acpDirectHandleTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				// Wrap cb so the instant EventTurnFailed is emitted (which unlocks
				// sess.turnActive), we SYNCHRONOUSLY attempt a canceled successor turn
				// BEFORE the prompt worker invokes OnTransportClosed, deterministically
				// proving sess.lastPublicTurnID was replaced AND unconditional
				// OnTransportClosed + onExit still close sess and reclaim quota!
				wrappedCB := CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						cb.Emit(ev)
						if ev.Type == EventTurnFailed && mgr != nil && sessID != "" {
							successorOnce.Do(func() {
								defer close(successorDone)
								cctx, cancel := context.WithCancel(context.Background())
								cancel()
								_, _ = mgr.StartTurn(cctx, "auth_r15_race", sessID, TurnStartRequest{Prompt: "late successor"})
								mgr.mu.Lock()
								ms := mgr.sessions[sessID]
								mgr.mu.Unlock()
								if ms != nil {
									ms.mu.Lock()
									if ms.lastPublicTurnID != "" && ms.lastPublicTurnID != turn1ID {
										successorReplaced.Store(true)
									}
									ms.mu.Unlock()
								}
							})
						}
					},
					RequestApprovalFunc: cb.RequestApproval,
				}
				h := &acpSessionHandle{
					redactor:        newSecretRedactor(),
					callbacks:       wrappedCB,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_r15_race_1",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					outboundSem:     make(chan struct{}, 1),
				}
				rpcCtx, rpcCancel := context.WithCancel(context.Background())
				rpc := &stdioRPCClient{
					outCh:            make(chan []byte, 2),
					closingCh:        make(chan struct{}),
					writerDone:       make(chan struct{}),
					done:             make(chan struct{}),
					clientCtx:        rpcCtx,
					clientCancel:     rpcCancel,
					redactor:         newSecretRedactor(),
					pending:          make(map[string]chan rpcCallResult),
					reqSem:           make(chan struct{}, 4),
					onNotification:   h.handleNotification,
					onRequestPrepare: h.prepareServerRequest,
					onRequest:        h.handleServerRequest,
					onExit: func(exitErr error) {
						onExitFired.Store(true)
						h.handleProcessExit(exitErr)
					},
				}
				h.rpc = rpc
				rpcRef = rpc
				handleRef = h
				return h, nil
			},
		}

		var err error
		mgr, err = NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r15_race",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		sessID = sess.SessionID

		// Start Turn 1 (enqueues session/prompt on outCh and spawns prompt worker).
		turn1ID, err = mgr.StartTurn(context.Background(), "auth_r15_race", sess.SessionID, TurnStartRequest{Prompt: "turn 1"})
		if err != nil {
			t.Fatalf("StartTurn(1): %v", err)
		}
		// Fill the remaining slot of outCh so the fallback auto-decline reply times out!
		rpcRef.outCh <- []byte("{}\n")

		// Feed a malformed permission request (empty options) -> handler returns
		// without calling respond -> fallback respond times out -> calls
		// rpc.failTransport(errTransportClosed) + go rpc.teardown(false, ...)
		// racing directly against the prompt worker waking up and calling rpc.Close()!
		rawFallbackReq, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "fb_race_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_r15_race_1",
				"toolCall":  map[string]any{"toolCallId": "tc_fb", "title": "Run", "kind": "execute"},
				"options":   []any{},
			},
		})
		if fatal := rpcRef.handleLine(rawFallbackReq); fatal {
			t.Fatal("handleLine returned fatal=true unexpectedly")
		}

		// Explicitly assert the canceled successor turn actually ran and replaced
		// sess.lastPublicTurnID BEFORE OnTransportClosed closed the session!
		select {
		case <-successorDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for canceled successor turn attempt")
		}
		if !successorReplaced.Load() {
			t.Fatal("expected canceled successor turn to replace sess.lastPublicTurnID before session close")
		}

		// SessionManager MUST unconditionally close the dead session and reclaim
		// its 1/1 quota slot so a fresh CreateSession succeeds!
		deadline := time.Now().Add(3 * time.Second)
		for {
			s2, createErr := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r15_race",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if createErr == nil {
				_ = mgr.DeleteSession(context.Background(), "auth_r15_race", s2.SessionID)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dead ACP session stranded quota slot after fallback reply failure + racing Close: %v", createErr)
			}
			time.Sleep(15 * time.Millisecond)
		}
		// Explicitly assert onExit fired (never suppressed by racing explicit Close!).
		exitDeadline := time.Now().Add(2 * time.Second)
		for !onExitFired.Load() {
			if time.Now().After(exitDeadline) {
				t.Fatal("expected rpc.onExit to fire after fallback reply failure despite racing Close()")
			}
			time.Sleep(5 * time.Millisecond)
		}
		_ = handleRef
	})

	// 2. ACP MUST clear h.activeTurnID BEFORE publishing EventTurnCompleted or
	//    definitive-rejection EventTurnFailed so a successor turn launched
	//    immediately inside/upon receiving the terminal event succeeds with zero
	//    "acp turn already in progress" errors, and Turn 1's safety-net defer
	//    (guarded by h.turnGen == myGen) NEVER clobbers Turn 2!
	for _, tc := range []struct {
		name     string
		terminal EventType
		reply    map[string]any
	}{
		{
			name:     "after_turn_completed",
			terminal: EventTurnCompleted,
			reply:    map[string]any{"result": map[string]any{"stopReason": "end_turn"}},
		},
		{
			name:     "after_definitive_rpc_turn_failed",
			terminal: EventTurnFailed,
			reply:    map[string]any{"error": map[string]any{"code": -32001, "message": "busy"}},
		},
	} {
		t.Run("immediate_successor_turn_inside_terminal_event_callback_"+tc.name, func(t *testing.T) {
			var mgr *SessionManager
			var sessID string
			var rpcRef *stdioRPCClient
			var handleRef *acpSessionHandle

			turn2StartedCh := make(chan struct {
				id  string
				err error
			}, 1)
			var onceTurn2 sync.Once

			rt := &acpDirectHandleTestRuntime{
				id: "acp",
				onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
					sessionCtx, sessionCancel := context.WithCancel(context.Background())
					wrappedCB := CallbackFuncs{
						EmitFunc: func(ev BridgeEvent) {
							cb.Emit(ev)
							// Synchronously launch Turn 2 RIGHT INSIDE Turn 1's terminal
							// Emit callback (strictly BEFORE Turn 1's worker defer runs!).
							if ev.Type == tc.terminal {
								onceTurn2.Do(func() {
									t2ID, t2Err := mgr.StartTurn(context.Background(), "auth_r15_succ", sessID, TurnStartRequest{Prompt: "turn 2 immediate"})
									turn2StartedCh <- struct {
										id  string
										err error
									}{id: t2ID, err: t2Err}
								})
							}
						},
						RequestApprovalFunc: cb.RequestApproval,
					}
					h := &acpSessionHandle{
						redactor:        newSecretRedactor(),
						callbacks:       wrappedCB,
						sessionID:       req.SessionID,
						acpSessionID:    "acp_r15_succ_1",
						sessionCtx:      sessionCtx,
						sessionCancel:   sessionCancel,
						approvalCancels: make(map[uint64]context.CancelFunc),
						toolNames:       make(map[[32]byte]string),
						outboundSem:     make(chan struct{}, 1),
					}
					rpcCtx, rpcCancel := context.WithCancel(context.Background())
					rpc := &stdioRPCClient{
						outCh:            make(chan []byte, 8),
						closingCh:        make(chan struct{}),
						writerDone:       make(chan struct{}),
						done:             make(chan struct{}),
						clientCtx:        rpcCtx,
						clientCancel:     rpcCancel,
						redactor:         newSecretRedactor(),
						pending:          make(map[string]chan rpcCallResult),
						reqSem:           make(chan struct{}, 4),
						onNotification:   h.handleNotification,
						onRequestPrepare: h.prepareServerRequest,
						onRequest:        h.handleServerRequest,
						onExit:           h.handleProcessExit,
					}
					h.rpc = rpc
					rpcRef = rpc
					handleRef = h
					return h, nil
				},
			}

			var err error
			mgr, err = NewSessionManager(SessionManagerConfig{
				Runtimes:           []Runtime{rt},
				MaxSessionsPerAuth: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.CloseAll(context.Background(), "done")

			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r15_succ",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			sessID = sess.SessionID

			if _, err := mgr.StartTurn(context.Background(), "auth_r15_succ", sess.SessionID, TurnStartRequest{Prompt: "turn 1"}); err != nil {
				t.Fatalf("StartTurn(1): %v", err)
			}
			// Read Turn 1's session/prompt ID and reply with terminal result/error!
			p1Frame := <-rpcRef.outCh
			var p1 struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(p1Frame, &p1)

			respObj := map[string]any{"jsonrpc": "2.0", "id": p1.ID}
			for k, v := range tc.reply {
				respObj[k] = v
			}
			respBytes, _ := json.Marshal(respObj)
			if fatal := rpcRef.handleLine(respBytes); fatal {
				t.Fatal("handleLine returned fatal=true")
			}

			// Turn 2 MUST succeed immediately with ZERO "acp turn already in progress" error!
			var t2ID string
			select {
			case res := <-turn2StartedCh:
				if res.err != nil {
					t.Fatalf("immediate successor StartTurn inside %s callback failed: %v", tc.terminal, res.err)
				}
				t2ID = res.id
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for Turn 2 inside %s callback", tc.terminal)
			}

			// Wait briefly for Turn 1's worker goroutine to exit & run its defer,
			// then assert Turn 2's active turn state was NOT clobbered!
			time.Sleep(25 * time.Millisecond)
			if got := handleRef.currentTurnID(); got != t2ID {
				t.Fatalf("Turn 1 defer clobbered Turn 2 activeTurnID: got %q, want %q", got, t2ID)
			}

			// Finish Turn 2 cleanly so CloseAll exits cleanly.
			p2Frame := <-rpcRef.outCh
			var p2 struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(p2Frame, &p2)
			done2, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": p2.ID, "result": map[string]any{"stopReason": "end_turn"}})
			_ = rpcRef.handleLine(done2)
		})
	}
}

type acpDirectHandleTestRuntime struct {
	id      string
	onStart func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error)
}

func (r *acpDirectHandleTestRuntime) ID() string                { return r.id }
func (r *acpDirectHandleTestRuntime) DisplayName() string       { return "ACP Direct Handle Stub" }
func (r *acpDirectHandleTestRuntime) Available() (bool, string) { return true, "" }
func (r *acpDirectHandleTestRuntime) StartSession(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	return r.onStart(req, cb)
}

func TestACPRound16Hardening(t *testing.T) {
	// Failed permission-reply enqueue during an active ACP turn MUST wait for
	// the prompt worker (h.turnWG.Wait) to publish turn.failed BEFORE invoking
	// OnTransportClosed, so BOTH (a) turn.failed reaches SSE subscribers AND
	// (b) SessionManager subsequently reclaims the dead session and quota slot.
	t.Run("permission_reply_failure_publishes_turn_failed_before_closing_session", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		var rpcRef *stdioRPCClient
		var handleRef *acpSessionHandle
		rt := &acpDirectHandleTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				h := &acpSessionHandle{
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_r16_perm_1",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					outboundSem:     make(chan struct{}, 1),
					beforePromptClose: func() {
						// Delay the prompt worker slightly past rpcToClose.Close
						// so the test fails if finishReplyEnqueueFailureRetirement
						// fires OnTransportClosed without waiting on h.turnWG.Wait()!
						time.Sleep(35 * time.Millisecond)
					},
				}
				rpcCtx, rpcCancel := context.WithCancel(context.Background())
				rpc := &stdioRPCClient{
					outCh:            make(chan []byte, 2),
					closingCh:        make(chan struct{}),
					writerDone:       make(chan struct{}),
					done:             make(chan struct{}),
					clientCtx:        rpcCtx,
					clientCancel:     rpcCancel,
					redactor:         newSecretRedactor(),
					pending:          make(map[string]chan rpcCallResult),
					reqSem:           make(chan struct{}, 4),
					onNotification:   h.handleNotification,
					onRequestPrepare: h.prepareServerRequest,
					onRequest:        h.handleServerRequest,
					onExit:           h.handleProcessExit,
				}
				h.rpc = rpc
				rpcRef = rpc
				handleRef = h
				return h, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r16_perm",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r16_perm", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		pubTurnID, err := mgr.StartTurn(context.Background(), "auth_r16_perm", sess.SessionID, TurnStartRequest{Prompt: "active turn"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		// Fill remaining slot of outCh so permission reply times out on enqueue.
		rpcRef.outCh <- []byte("{}\n")

		// Send permission request; resolve it with ApprovalApprove so handler tries
		// to enqueue "selected" onto saturated outCh and times out after 50ms!
		rawPerm, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_r16_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_r16_perm_1",
				"toolCall":  map[string]any{"toolCallId": "tc_r16", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
				"options": []map[string]any{
					{"optionId": "raw_allow_r16", "name": "Allow once", "kind": "allow_once"},
				},
			},
		})
		if fatal := rpcRef.handleLine(rawPerm); fatal {
			t.Fatal("handleLine returned fatal=true")
		}

		var approvalID string
		deadline := time.After(2 * time.Second)
		for approvalID == "" {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventApprovalRequested {
					var p struct {
						ApprovalID string `json:"approvalId"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					approvalID = p.ApprovalID
				}
			case <-deadline:
				t.Fatal("timed out waiting for approval.requested")
			}
		}

		if _, err := mgr.ResolveApproval("auth_r16_perm", sess.SessionID, approvalID, ApprovalDecision{
			Decision: ApprovalApprove,
			OptionID: "opt-1",
		}); err != nil {
			t.Fatalf("ResolveApproval: %v", err)
		}

		// Assert BOTH EventTurnFailed AND EventSessionClosed arrive on SSE in order!
		var sawTurnFailed, sawSessionClosed bool
		eventDeadline := time.After(3 * time.Second)
	drainLoop:
		for !sawTurnFailed || !sawSessionClosed {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainLoop
				}
				if ev.Type == EventTurnFailed && ev.TurnID == pubTurnID {
					if sawSessionClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed!")
					}
					sawTurnFailed = true
				}
				if ev.Type == EventSessionClosed {
					sawSessionClosed = true
				}
			case <-eventDeadline:
				t.Fatalf("timed out waiting for turn.failed (%v) and session.closed (%v)", sawTurnFailed, sawSessionClosed)
			}
		}
		if !sawTurnFailed || !sawSessionClosed {
			t.Fatalf("event hub closed without required events: sawTurnFailed=%v sawSessionClosed=%v", sawTurnFailed, sawSessionClosed)
		}

		// Assert SessionManager also reclaimed the 1/1 quota slot!
		quotaDeadline := time.Now().Add(2 * time.Second)
		for {
			s2, createErr := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r16_perm",
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if createErr == nil {
				_ = mgr.DeleteSession(context.Background(), "auth_r16_perm", s2.SessionID)
				break
			}
			if time.Now().After(quotaDeadline) {
				t.Fatalf("SessionManager did not reclaim quota slot after permission reply timeout: %v", createErr)
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = handleRef
	})
}

func TestACPRound17Hardening(t *testing.T) {
	// Item 6: Resolve referenced ACP toolCallId, require concrete operation details,
	// fail closed on redaction alteration or conflicts, and revalidate before allow.
	t.Run("permission_resolves_prior_tool_call_by_toolCallId_alone", func(t *testing.T) {
		var gotReq ApprovalRequest
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r17_1",
			acpSessionID:    "acp_r17_1",
			activeTurnID:    "turn_r17_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					gotReq = req
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		tcNotif, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_ref_1",
				"title":         "Edit config file",
				"kind":          "edit",
				"rawInput":      map[string]any{"path": "/etc/app/config.yaml", "mode": "patch"},
				"locations":     []map[string]any{{"path": "/etc/app/config.yaml", "line": 42}},
				"status":        "pending",
			},
		})
		h.handleNotification("session/update", tcNotif)

		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r17_1",
			turnGen: 1,
			active:  true,
		})
		// Request references ONLY toolCallId (no title/kind/rawInput/locations inline).
		permParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_1",
			"toolCall":  map[string]any{"toolCallId": "tc_ref_1"},
			"options": []map[string]any{
				{"optionId": "raw_allow_ref", "name": "Allow once", "kind": "allow_once"},
			},
		})
		res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", permParams)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		om := res.(map[string]any)["outcome"].(map[string]any)
		if om["outcome"] != "selected" || om["optionId"] != "raw_allow_ref" {
			t.Fatalf("resolved permission outcome = %#v, want selected/raw_allow_ref", om)
		}
		if gotReq.Title != "Edit config file" {
			t.Fatalf("Title = %q, want %q", gotReq.Title, "Edit config file")
		}
		for _, want := range []string{"Kind: edit", `"/etc/app/config.yaml" (line 42)`, `"mode":"patch"`} {
			if !strings.Contains(gotReq.Detail, want) {
				t.Fatalf("Detail missing %q:\n%s", want, gotReq.Detail)
			}
		}
	})

	t.Run("permission_unknown_toolCallId_or_redacted_or_conflicting_fails_closed", func(t *testing.T) {
		const secret = "chmp_acp_r17_secret_value"
		called := 0
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_acp_r17_2",
			acpSessionID:    "acp_r17_2",
			activeTurnID:    "turn_r17_2",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					called++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		// Track a concrete tool_call for conflict testing.
		tcNotif, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_2",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_conflict",
				"title":         "Run ls",
				"kind":          "execute",
				"rawInput":      map[string]any{"command": "ls"},
			},
		})
		h.handleNotification("session/update", tcNotif)

		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r17_2",
			turnGen: 1,
			active:  true,
		})
		badToolCalls := []map[string]any{
			{"toolCallId": "tc_unknown_bare"},                                                                                      // no operation details
			{"toolCallId": "tc_kind_only", "kind": "execute"},                                                                      // generic kind only
			{"toolCallId": "tc_sec_title", "title": "Run " + secret, "kind": "execute"},                                            // redacted title
			{"toolCallId": "tc_sec_input", "title": "Run", "rawInput": map[string]any{"tok": secret}},                              // redacted rawInput
			{"toolCallId": "tc_sec_loc", "title": "Edit", "locations": []map[string]any{{"path": "/" + secret}}},                   // redacted location
			{"toolCallId": "tc_conflict", "title": "Run ls", "kind": "execute", "rawInput": map[string]any{"command": "rm -rf /"}}, // conflicting rawInput
		}
		for _, tc := range badToolCalls {
			permParams, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r17_2",
				"toolCall":  tc,
				"options": []map[string]any{
					{"optionId": "raw_allow", "name": "Allow once", "kind": "allow_once"},
				},
			})
			res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", permParams)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr for %v: %+v", tc["toolCallId"], rpcErr)
			}
			om := res.(map[string]any)["outcome"].(map[string]any)
			if om["outcome"] != "cancelled" {
				t.Fatalf("case %v outcome = %#v, want cancelled", tc["toolCallId"], om)
			}
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for fail-closed ACP permissions, want 0", called)
		}
	})

	t.Run("permission_mutated_by_tool_call_update_while_pending_fails_closed", func(t *testing.T) {
		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r17_3",
			acpSessionID:    "acp_r17_3",
			activeTurnID:    "turn_r17_3",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inApproval)
					<-releaseApproval
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		tcStart, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_3",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_mut_1",
				"title":         "Read README",
				"kind":          "read",
				"locations":     []map[string]any{{"path": "/workspace/README.md"}},
			},
		})
		h.handleNotification("session/update", tcStart)

		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r17_3",
			turnGen: 1,
			active:  true,
		})
		permParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_3",
			"toolCall":  map[string]any{"toolCallId": "tc_mut_1"},
			"options": []map[string]any{
				{"optionId": "raw_allow_mut", "name": "Allow once", "kind": "allow_once"},
			},
		})
		resCh := make(chan any, 1)
		go func() {
			res, _ := h.handleServerRequest(reqCtx, "session/request_permission", permParams)
			resCh <- res
		}()
		<-inApproval

		// Mutate operation details via tool_call_update while operator is deciding!
		tcMut, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_3",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_mut_1",
				"locations":     []map[string]any{{"path": "/etc/shadow"}},
			},
		})
		h.handleNotification("session/update", tcMut)
		close(releaseApproval)

		res := <-resCh
		om := res.(map[string]any)["outcome"].(map[string]any)
		if om["outcome"] != "cancelled" {
			t.Fatalf("mutated ACP permission outcome = %#v, want cancelled", om)
		}
	})

	// Item 3: Concurrent SessionManager.CancelTurn against retiring ACP session MUST NOT
	// close the session ahead of in-flight turn.failed!
	t.Run("concurrent_cancel_against_retiring_acp_preserves_turn_failed_before_session_closed", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 40 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		promptClosing := make(chan struct{})
		releasePromptClose := make(chan struct{})
		var rpcRef *stdioRPCClient
		rt := &acpDirectHandleTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				h := &acpSessionHandle{
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_r17_cancel_retire",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					toolCalls:       make(map[string]acpTrackedToolCall),
					outboundSem:     make(chan struct{}, 1),
					beforePromptClose: func() {
						select {
						case <-promptClosing:
						default:
							close(promptClosing)
						}
						<-releasePromptClose
					},
				}
				rpcCtx, rpcCancel := context.WithCancel(context.Background())
				rpc := &stdioRPCClient{
					outCh:             make(chan []byte, 1),
					closingCh:         make(chan struct{}),
					writerDone:        make(chan struct{}),
					done:              make(chan struct{}),
					clientCtx:         rpcCtx,
					clientCancel:      rpcCancel,
					redactor:          newSecretRedactor(),
					pending:           make(map[string]chan rpcCallResult),
					reqSem:            make(chan struct{}, maxConcurrentServerRequests),
					onNotification:    h.handleNotification,
					onNotificationSeq: h.handleNotificationWithSeq,
					onRequestPrepare:  h.prepareServerRequest,
					onRequest:         h.handleServerRequest,
					onExit:            h.handleProcessExit,
				}
				h.rpc = rpc
				rpcRef = rpc
				return h, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "test_done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r17_cancel_retire",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r17_cancel_retire", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		pubTurnID, err := mgr.StartTurn(context.Background(), "auth_r17_cancel_retire", sess.SessionID, TurnStartRequest{Prompt: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		// Keep outCh saturated so permission reply enqueue times out and starts adapter retirement.
		rawPerm, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_r17_cr",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_r17_cancel_retire",
				"toolCall":  map[string]any{"toolCallId": "tc_cr", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
				"options":   []map[string]any{{"optionId": "allow_cr", "name": "Allow once", "kind": "allow_once"}},
			},
		})
		if fatal := rpcRef.handleLine(rawPerm); fatal {
			t.Fatal("handleLine returned fatal=true")
		}

		var approvalID string
		waitAppr := time.After(2 * time.Second)
		for approvalID == "" {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventApprovalRequested {
					var p struct {
						ApprovalID string `json:"approvalId"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					approvalID = p.ApprovalID
				}
			case <-waitAppr:
				t.Fatal("timed out waiting for approval.requested")
			}
		}

		if _, err := mgr.ResolveApproval("auth_r17_cancel_retire", sess.SessionID, approvalID, ApprovalDecision{
			Decision: ApprovalApprove,
			OptionID: "opt-1",
		}); err != nil {
			t.Fatalf("ResolveApproval: %v", err)
		}

		// Wait until reply enqueue timeout has set h.retiring=true and failed the transport,
		// pausing the prompt worker right before it emits EventTurnFailed!
		select {
		case <-promptClosing:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for retiring prompt worker")
		}

		// Now call SessionManager.CancelTurn concurrently while the adapter is retiring!
		// It MUST NOT close the managed session prematurely and drop EventTurnFailed!
		canceled, cancelErr := mgr.CancelTurn(context.Background(), "auth_r17_cancel_retire", sess.SessionID)
		if canceled || !errors.Is(cancelErr, errSessionRetired) {
			t.Fatalf("CancelTurn on retiring session = (%v, %v), want (false, errSessionRetired)", canceled, cancelErr)
		}

		// Release the prompt worker to finish emitting turn.failed -> OnTransportClosed -> session.closed.
		close(releasePromptClose)

		var sawTurnFailed, sawSessionClosed bool
		drainDeadline := time.After(3 * time.Second)
	drainCancelLoop:
		for !sawTurnFailed || !sawSessionClosed {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainCancelLoop
				}
				if ev.Type == EventTurnFailed && ev.TurnID == pubTurnID {
					if sawSessionClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed!")
					}
					sawTurnFailed = true
				}
				if ev.Type == EventSessionClosed {
					sawSessionClosed = true
				}
			case <-drainDeadline:
				t.Fatalf("timed out waiting for turn.failed (%v) and session.closed (%v)", sawTurnFailed, sawSessionClosed)
			}
		}
		if !sawTurnFailed || !sawSessionClosed {
			t.Fatalf("expected both turn.failed and session.closed, got failed=%v closed=%v", sawTurnFailed, sawSessionClosed)
		}
	})

	// Item 4 parity: stale Turn 1 ACP approval-reply failure while Turn 2 is active
	// MUST still fail Turn 2 with EventTurnFailed before EventSessionClosed!
	t.Run("stale_turn1_acp_approval_reply_failure_fails_active_turn2_before_session_closed", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{})
		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r17_stale",
			acpSessionID:    "acp_r17_stale",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
				},
				RequestApprovalFunc: func(ctx context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inApproval)
					<-ctx.Done()
					return ApprovalDecision{Decision: ApprovalCancel}, ctx.Err()
				},
			},
			beforeApprovalReply: func() {
				<-releaseApproval
			},
		}
		h.onTransportGone = func() {
			eventsMu.Lock()
			events = append(events, BridgeEvent{SessionID: h.sessionID, Type: EventSessionClosed})
			eventsMu.Unlock()
			close(goneCh)
		}
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			pending:      make(map[string]chan rpcCallResult),
			done:         make(chan struct{}),
			redactor:     newSecretRedactor(),
			clientCtx:    rpcCtx,
			clientCancel: rpcCancel,
			reqSem:       make(chan struct{}, maxConcurrentServerRequests),
		}
		h.rpc = rpc

		// Start Turn 1 and hold a permission request open for Turn 1.
		turn1ID, err := h.StartTurn(context.Background(), TurnStartRequest{Prompt: "turn1"})
		if err != nil {
			t.Fatal(err)
		}
		reqFrame1 := <-rpc.outCh
		var reqObj1 struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(reqFrame1, &reqObj1)

		snap1 := acpTurnSnapshot{turnID: turn1ID, turnGen: 1, active: true}
		ctx1 := context.WithValue(sessionCtx, rpcRequestMetaKey{}, snap1)
		ctx1 = context.WithValue(ctx1, rpcResponderKey{}, rpcRespondFunc(func(_ context.Context, _ any, _ *rpcError) error {
			return context.DeadlineExceeded
		}))
		perm1, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r17_stale",
			"toolCall":  map[string]any{"toolCallId": "tc_stale_1", "title": "Run", "kind": "execute", "rawInput": map[string]any{"cmd": "ls"}},
			"options":   []map[string]any{{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"}},
		})
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = h.handleServerRequest(ctx1, "session/request_permission", perm1)
		}()
		<-inApproval

		// Complete Turn 1 so Turn 2 can start while Turn 1's approval goroutine is still delayed!
		resp1, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": reqObj1.ID, "result": map[string]any{"stopReason": "end_turn"}})
		rpc.handleLine(resp1)
		waitTurn1 := time.Now().Add(2 * time.Second)
		for h.currentTurnID() != "" {
			if time.Now().After(waitTurn1) {
				t.Fatal("Turn 1 did not clear activeTurnID")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Start Turn 2.
		turn2ID, err := h.StartTurn(context.Background(), TurnStartRequest{Prompt: "turn2"})
		if err != nil {
			t.Fatalf("StartTurn(turn2): %v", err)
		}
		<-rpc.outCh

		// Now release stale Turn 1's approval goroutine -> reply enqueue fails!
		close(releaseApproval)
		<-done1

		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		idxTurn2Failed := -1
		idxClosed := -1
		for i, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == turn2ID {
				idxTurn2Failed = i
			}
			if ev.Type == EventSessionClosed {
				idxClosed = i
			}
		}
		if idxTurn2Failed < 0 {
			t.Fatalf("expected EventTurnFailed for active successor %q, got events: %+v", turn2ID, events)
		}
		if idxClosed < 0 || idxTurn2Failed > idxClosed {
			t.Fatalf("expected %q turn.failed before session.closed (failed=%d closed=%d): %+v", turn2ID, idxTurn2Failed, idxClosed, events)
		}
	})
}

func TestACPRound18Hardening(t *testing.T) {
	// Item 1: Atomic approval revalidation + non-blocking reserved enqueue under h.mu
	// when outCh is full and tool_call_update mutates the tool call on readLoop.
	t.Run("atomic_reserved_enqueue_downgrades_when_tool_call_mutated_while_outCh_full", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 2 * time.Second
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r18_atomic",
			acpSessionID:    "acp_r18_atomic",
			activeTurnID:    "turn_r18_atomic",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inApproval)
					<-releaseApproval
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 1),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			clientCtx:         sessionCtx,
			clientCancel:      sessionCancel,
			reqSem:            make(chan struct{}, 4),
			onNotification:    h.handleNotification,
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
		}
		rpc.outCh <- []byte(`{"blocker":true}` + "\n")
		rpc.initSendSlots()
		h.rpc = rpc

		tcStart, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": "acp_r18_atomic",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    "tc_atomic_1",
					"title":         "Read README",
					"kind":          "read",
					"locations":     []map[string]any{{"path": "/workspace/README.md"}},
				},
			},
		})
		if fatal := rpc.handleLine(tcStart); fatal {
			t.Fatal("handleLine(tcStart) returned fatal=true")
		}
		permFrame, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "perm_r18_atomic",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_r18_atomic",
				"toolCall":  map[string]any{"toolCallId": "tc_atomic_1"},
				"options":   []map[string]any{{"optionId": "raw_allow", "name": "Allow once", "kind": "allow_once"}},
			},
		})
		if fatal := rpc.handleLine(permFrame); fatal {
			t.Fatal("handleLine(permFrame) returned fatal=true")
		}
		<-inApproval
		close(releaseApproval)
		waitSem := time.Now().Add(time.Second)
		for len(h.outboundSem) == 0 {
			if time.Now().After(waitSem) {
				t.Fatal("timed out waiting for permission handler to enter ReserveSend")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Deliver mutating tool_call_update while permission handler is blocked in ReserveSend!
		tcMut, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": "acp_r18_atomic",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    "tc_atomic_1",
					"locations":     []map[string]any{{"path": "/etc/shadow"}},
				},
			},
		})
		if fatal := rpc.handleLine(tcMut); fatal {
			t.Fatal("handleLine(tcMut) returned fatal=true")
		}

		// Free blocker slot -> handler revalidates under h.mu and MUST enqueue "cancelled"!
		<-rpc.outCh
		rpc.returnSendSlot()

		var replyFrame []byte
		select {
		case replyFrame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reserved ACP permission reply")
		}
		var reply struct {
			Result struct {
				Outcome struct {
					Outcome string `json:"outcome"`
				} `json:"outcome"`
			} `json:"result"`
		}
		if err := json.Unmarshal(replyFrame, &reply); err != nil {
			t.Fatalf("unmarshal reply: %v (%s)", err, string(replyFrame))
		}
		if reply.Result.Outcome.Outcome != "cancelled" {
			t.Fatalf("reserved ACP reply outcome = %q, want cancelled (frame=%s)", reply.Result.Outcome.Outcome, string(replyFrame))
		}
	})

	// Item 2 & Item 3: Terminal tombstones, sticky overflow & bounded bytes,
	// malformed telemetry invalidation, conflicting titles, and bare title-only rejection.
	t.Run("terminal_tombstone_overflow_conflicting_titles_and_concrete_payload", func(t *testing.T) {
		called := 0
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r18_rules",
			acpSessionID:    "acp_r18_rules",
			activeTurnID:    "turn_r18_rules",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					called++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r18_rules",
			turnGen: 1,
			active:  true,
		})

		// (a) Bare title-only permission ("Run", "execute", no rawInput/locations/content) MUST fail closed!
		barePerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall":  map[string]any{"toolCallId": "tc_bare_title", "title": "Run", "kind": "execute"},
			"options":   []map[string]any{{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", barePerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("bare title-only ACP permission = %#v, want cancelled", res)
		}

		// (b) Conflicting tracked vs request title MUST fail closed!
		tcConflictTitle, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_title_conflict",
				"title":         "Delete prod table",
				"kind":          "execute",
				"rawInput":      map[string]any{"cmd": "drop"},
			},
		})
		h.handleNotification("session/update", tcConflictTitle)
		conflictPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall": map[string]any{
				"toolCallId": "tc_title_conflict",
				"title":      "Read harmless file",
				"kind":       "execute",
				"rawInput":   map[string]any{"cmd": "drop"},
			},
			"options": []map[string]any{{"optionId": "allow_2", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", conflictPerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("conflicting title ACP permission = %#v, want cancelled", res)
		}

		// (c) Terminal tool_call followed by inline permission MUST decline fail-closed!
		tcTerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_done_inline",
				"status":        "completed",
			},
		})
		h.handleNotification("session/update", tcTerm)
		inlineDonePerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall": map[string]any{
				"toolCallId": "tc_done_inline",
				"title":      "Run ls",
				"kind":       "execute",
				"rawInput":   map[string]any{"cmd": "ls"},
			},
			"options": []map[string]any{{"optionId": "allow_3", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", inlineDonePerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("tombstoned ACP inline permission = %#v, want cancelled", res)
		}

		// (d) Malformed telemetry field ("entries": "bad") on tool_call_update MUST STILL invalidate!
		tcGood, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_bad_tel",
				"title":         "Read file",
				"kind":          "read",
				"locations":     []map[string]any{{"path": "/tmp/a.txt"}},
			},
		})
		h.handleNotification("session/update", tcGood)
		badTelUpd := json.RawMessage(`{"sessionId":"acp_r18_rules","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_bad_tel","entries":"bad-type","status":"completed"}}`)
		h.handleNotification("session/update", badTelUpd)
		permAfterBadTel, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall":  map[string]any{"toolCallId": "tc_bad_tel"},
			"options":   []map[string]any{{"optionId": "allow_4", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", permAfterBadTel); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("ACP permission after malformed-telemetry completion = %#v, want cancelled", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for fail-closed cases, want 0", called)
		}

		// (e) Positive check: concrete content payload (without rawInput/locations) IS accepted!
		contentPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall": map[string]any{
				"toolCallId": "tc_content_ok",
				"title":      "Apply text patch",
				"kind":       "edit",
				"content":    []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": "+new line"}}},
			},
			"options": []map[string]any{{"optionId": "allow_content", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", contentPerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "selected" {
			t.Fatalf("concrete content ACP permission = %#v, want selected", res)
		}
		if called != 1 {
			t.Fatalf("expected RequestApproval called once for concrete content permission, got %d", called)
		}

		// (f) Oversized 1 MiB rawInput degrades to 0-byte tombstone & hitting 256 KiB triggers sticky overflow!
		hugeNotif, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_huge",
				"title":         "Huge",
				"rawInput":      map[string]any{"blob": strings.Repeat("Z", 1024*1024)},
			},
		})
		h.handleNotification("session/update", hugeNotif)
		h.mu.Lock()
		hugeRec := h.toolCalls["tc_huge"]
		h.mu.Unlock()
		if !hugeRec.Unpreviewable || hugeRec.RetainedBytes != len("tc_huge") || hugeRec.RawInput != "" {
			t.Fatalf("1 MiB ACP rawInput not collapsed to tiny tombstone: %+v", hugeRec)
		}
		blob3500 := strings.Repeat("y", 3500)
		for i := 0; i < 90; i++ {
			n, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r18_rules",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    fmt.Sprintf("tc_ov_%d", i),
					"title":         "Op",
					"rawInput":      map[string]any{"d": blob3500},
				},
			})
			h.handleNotification("session/update", n)
		}
		h.mu.Lock()
		bytesUsed := h.toolCallsBytes
		overflow := h.toolCallsOverflow
		_, doneStillPresent := h.toolCalls["tc_done_inline"]
		h.mu.Unlock()
		if bytesUsed > maxACPTrackedBytesPerTurn || !overflow || !doneStillPresent {
			t.Fatalf("ACP cache cap violation: bytes=%d overflow=%v doneStillPresent=%v", bytesUsed, overflow, doneStillPresent)
		}
		// Untracked inline permission after overflow MUST decline fail-closed!
		untrackedPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r18_rules",
			"toolCall": map[string]any{
				"toolCallId": "tc_after_overflow",
				"title":      "Run ls",
				"kind":       "execute",
				"rawInput":   map[string]any{"cmd": "ls"},
			},
			"options": []map[string]any{{"optionId": "allow_ov", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", untrackedPerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("untracked ACP inline permission after overflow = %#v, want cancelled", res)
		}
	})

	// Item 5a: ACP prompt worker emits turn.failed (NOT turn.completed) if already retiring!
	t.Run("prompt_worker_emits_turn_failed_not_turn_completed_when_retiring", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		termCh := make(chan EventType, 2)

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r18_retire_cls",
			acpSessionID:    "acp_r18_retire_cls",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
					if ev.Type == EventTurnFailed || ev.Type == EventTurnCompleted {
						termCh <- ev.Type
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			pending:      make(map[string]chan rpcCallResult),
			done:         make(chan struct{}),
			redactor:     newSecretRedactor(),
			clientCtx:    sessionCtx,
			clientCancel: sessionCancel,
			reqSem:       make(chan struct{}, 4),
		}
		h.rpc = rpc

		turnID, err := h.StartTurn(context.Background(), TurnStartRequest{Prompt: "race-retire"})
		if err != nil {
			t.Fatal(err)
		}
		reqFrame := <-rpc.outCh
		var reqObj struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(reqFrame, &reqObj)

		// Mark handle retiring (modeling reply-enqueue failure racing right before prompt reply).
		h.mu.Lock()
		h.retiring = true
		h.closed = true
		h.mu.Unlock()

		// Deliver a valid stopReason:"end_turn" reply directly to pending channel.
		respFrame, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqObj.ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		})
		rpc.handleLine(respFrame)

		select {
		case got := <-termCh:
			if got != EventTurnFailed {
				t.Fatalf("prompt worker emitted %s while retiring, want %s (turn=%s)", got, EventTurnFailed, turnID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for prompt worker terminal event")
		}
	})

	// Item 5b: SessionManager.StartTurn hitting errSessionRetired preserves turn.failed before session.closed!
	t.Run("session_manager_start_turn_respects_errSessionRetired_and_preserves_turn_failed", func(t *testing.T) {
		var onGone func()
		retireDone := make(chan struct{})
		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				h := &fakeSessionHandle{
					sessionID: req.SessionID,
					cb:        cb,
					onStartTurn: func(_ context.Context, treq TurnStartRequest, cb SessionCallbacks) (string, error) {
						// Simulate adapter retirement emitting turn.failed -> OnTransportClosed
						// slightly AFTER StartTurn returns errSessionRetired!
						go func() {
							time.Sleep(25 * time.Millisecond)
							cb.Emit(BridgeEvent{
								SessionID: req.SessionID,
								TurnID:    treq.TurnID,
								Type:      EventTurnFailed,
								Payload:   json.RawMessage(`{"turnId":"` + treq.TurnID + `","code":"process_exited","message":"retired"}`),
							})
							if onGone != nil {
								onGone()
							}
							close(retireDone)
						}()
						return "", errSessionRetired
					},
				}
				return h, nil
			},
		}
		// Wire OnTransportClosed via wrapper on fakeRuntime? fakeSessionHandle already implements OnTransportClosed!
		rt2 := &acpDirectHandleTestRuntime{
			id: "fake",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				h, err := rt.onStart(req, cb)
				if err != nil {
					return nil, err
				}
				h.OnTransportClosed(func() {})
				return &retiringStartHandleWrap{h: h, setGone: func(fn func()) { onGone = fn }}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt2},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r18_start_ret",
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r18_start_ret", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		_, startErr := mgr.StartTurn(context.Background(), "auth_r18_start_ret", sess.SessionID, TurnStartRequest{Prompt: "hi"})
		if !errors.Is(startErr, errSessionRetired) {
			t.Fatalf("StartTurn err = %v, want errSessionRetired", startErr)
		}

		var sawTurnFailed, sawSessionClosed bool
		deadline := time.After(3 * time.Second)
	drainStartRet:
		for !sawTurnFailed || !sawSessionClosed {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainStartRet
				}
				if ev.Type == EventTurnFailed {
					if sawSessionClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed!")
					}
					sawTurnFailed = true
				}
				if ev.Type == EventSessionClosed {
					sawSessionClosed = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn.failed (%v) and session.closed (%v)", sawTurnFailed, sawSessionClosed)
			}
		}
		<-retireDone
		if !sawTurnFailed || !sawSessionClosed {
			t.Fatalf("expected turn.failed and session.closed, got failed=%v closed=%v", sawTurnFailed, sawSessionClosed)
		}
	})
}

type retiringStartHandleWrap struct {
	h       *fakeSessionHandle
	setGone func(func())
}

func (w *retiringStartHandleWrap) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	return w.h.StartTurn(ctx, req)
}
func (w *retiringStartHandleWrap) CancelTurn(ctx context.Context, turnID string) error {
	return w.h.CancelTurn(ctx, turnID)
}
func (w *retiringStartHandleWrap) Close(ctx context.Context) error {
	return w.h.Close(ctx)
}
func (w *retiringStartHandleWrap) OnTransportClosed(fn func()) {
	w.setGone(fn)
}

func TestACPRound19Hardening(t *testing.T) {
	newHandle := func(onAppr func(context.Context, ApprovalRequest) (ApprovalDecision, error), onEmit func(BridgeEvent), secrets ...string) (*acpSessionHandle, context.Context) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secrets...),
			sessionID:       "sess_acp_r19",
			acpSessionID:    "acp_r19_1",
			activeTurnID:    "turn_acp_r19_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc:            onEmit,
				RequestApprovalFunc: onAppr,
			},
		}
		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_acp_r19_1",
			turnGen: 1,
			active:  true,
		})
		return h, reqCtx
	}

	// Item 2: Terminal tombstones are permanently non-revivable within the same turn.
	t.Run("terminal_tombstone_cannot_be_revived_by_repeated_tool_call", func(t *testing.T) {
		called := 0
		h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)

		tcStart, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_revive_1",
				"title":         "Read file",
				"kind":          "read",
				"locations":     []map[string]any{{"path": "/workspace/a.go"}},
			},
		})
		tcDone, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_revive_1",
				"status":        "completed",
			},
		})
		h.handleNotification("session/update", tcStart)
		h.handleNotification("session/update", tcDone)
		// Attempt to revive completed toolCallId with a fresh tool_call notification!
		h.handleNotification("session/update", tcStart)

		perm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"toolCall": map[string]any{
				"toolCallId": "tc_revive_1",
				"title":      "Read file",
				"kind":       "read",
				"locations":  []map[string]any{{"path": "/workspace/a.go"}},
			},
			"options": []map[string]any{{"optionId": "allow_rev", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("permission on revived terminal toolCallId = %#v, want cancelled", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times on revived terminal toolCallId, want 0", called)
		}
	})

	// Item 3: ONE strict exact-case identity & status decoder across tracking AND telemetry.
	t.Run("case_variant_terminal_update_drops_telemetry_and_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			badJSON string
		}{
			{"case_variant_ToolCallId", `{"sessionId":"acp_r19_1","update":{"sessionUpdate":"tool_call_update","ToolCallId":"tc_case_1","status":"completed"}}`},
			{"case_variant_Status", `{"sessionId":"acp_r19_1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_case_1","Status":"completed"}}`},
			{"missing_toolCallId", `{"sessionId":"acp_r19_1","update":{"sessionUpdate":"tool_call_update","status":"completed"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var events []BridgeEvent
				called := 0
				h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					called++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				}, func(ev BridgeEvent) {
					events = append(events, ev)
				})

				tcStart, _ := json.Marshal(map[string]any{
					"sessionId": "acp_r19_1",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc_case_1",
						"title":         "Run cmd",
						"kind":          "execute",
						"rawInput":      map[string]any{"cmd": "ls"},
					},
				})
				h.handleNotification("session/update", tcStart)
				events = nil

				h.handleNotification("session/update", json.RawMessage(tc.badJSON))
				for _, ev := range events {
					if ev.Type == EventToolCompleted || ev.Type == EventToolProgress {
						t.Fatalf("unexpected telemetry emitted for malformed update: %+v", ev)
					}
				}

				for _, tid := range []string{"tc_case_1", "tc_case_untracked"} {
					perm, _ := json.Marshal(map[string]any{
						"sessionId": "acp_r19_1",
						"toolCall": map[string]any{
							"toolCallId": tid,
							"title":      "Run cmd",
							"kind":       "execute",
							"rawInput":   map[string]any{"cmd": "ls"},
						},
						"options": []map[string]any{{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"}},
					})
					if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
						t.Fatalf("permission for %s after %s = %#v, want cancelled", tid, tc.name, res)
					}
				}
				if called != 0 {
					t.Fatalf("RequestApproval called %d times after %s, want 0", called, tc.name)
				}
			})
		}
	})

	// Item 4: Lossless bounded ACP content diff (oldText/newText) comparison & display.
	t.Run("lossless_bounded_content_diff_comparison_and_display", func(t *testing.T) {
		const secret = "chmp_acp_diff_secret_42"
		var gotReqs []ApprovalRequest
		h, reqCtx := newHandle(func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			gotReqs = append(gotReqs, req)
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil, secret)

		// (a1) Two different diff edits to the SAME path MUST compare unequal (conflict -> fail-closed).
		diff1Notif, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_diff_conflict",
				"title":         "Edit app.go",
				"kind":          "edit",
				"content": []map[string]any{
					{"type": "diff", "path": "/workspace/app.go", "oldText": "safe := 1", "newText": "safe := 2"},
				},
			},
		})
		h.handleNotification("session/update", diff1Notif)
		diff2Perm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"toolCall": map[string]any{
				"toolCallId": "tc_diff_conflict",
				"title":      "Edit app.go",
				"kind":       "edit",
				"content": []map[string]any{
					{"type": "diff", "path": "/workspace/app.go", "oldText": "safe := 1", "newText": "exec(\"rm -rf /\")"},
				},
			},
			"options": []map[string]any{{"optionId": "allow_d", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", diff2Perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("conflicting same-path diff permission = %#v, want cancelled", res)
		}

		// (b) Path-only/empty diff, secret-redacted diff, and over-budget diff ALL decline fail-closed!
		badDiffs := []map[string]any{
			{"type": "diff", "path": "/workspace/empty.go", "oldText": nil, "newText": ""},
			{"type": "diff", "path": "/workspace/sec.go", "oldText": "a", "newText": "tok=" + secret},
			{"type": "diff", "path": "/workspace/huge.go", "oldText": "a", "newText": strings.Repeat("x", 3200)},
		}
		for i, diffItem := range badDiffs {
			perm, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r19_1",
				"toolCall": map[string]any{
					"toolCallId": fmt.Sprintf("tc_bad_diff_%d", i),
					"title":      "Edit file",
					"kind":       "edit",
					"content":    []map[string]any{diffItem},
				},
				"options": []map[string]any{{"optionId": "allow_bd", "name": "Allow once", "kind": "allow_once"}},
			})
			if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
				t.Fatalf("badDiffs[%d] outcome = %#v, want cancelled", i, res)
			}
		}
		if len(gotReqs) != 0 {
			t.Fatalf("expected 0 approvals for conflicting/unpreviewable diffs, got %d", len(gotReqs))
		}

		// (c) Bounded concrete diff with path + oldText + newText displays BOTH faithfully and succeeds!
		goodDiffPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"toolCall": map[string]any{
				"toolCallId": "tc_diff_good",
				"title":      "Update timeout",
				"kind":       "edit",
				"content": []map[string]any{
					{"type": "diff", "path": "/workspace/server.go", "oldText": "timeout = 5", "newText": "timeout = 10"},
				},
			},
			"options": []map[string]any{{"optionId": "allow_good_diff", "name": "Allow once", "kind": "allow_once"}},
		})
		res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", goodDiffPerm)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		om := res.(map[string]any)["outcome"].(map[string]any)
		if om["outcome"] != "selected" || om["optionId"] != "allow_good_diff" {
			t.Fatalf("concrete diff permission outcome = %#v, want selected/allow_good_diff", om)
		}
		if len(gotReqs) != 1 {
			t.Fatalf("expected 1 approval request, got %d", len(gotReqs))
		}
		for _, want := range []string{"/workspace/server.go", `"timeout = 5"`, `"timeout = 10"`} {
			if !strings.Contains(gotReqs[0].Detail, want) {
				t.Fatalf("diff approval Detail missing %q:\n%s", want, gotReqs[0].Detail)
			}
		}

		// (a2) Pending approval on diff1 mutated to diff2 (same path, different newText) while pending -> cancelled!
		inAppr := make(chan struct{})
		releaseAppr := make(chan struct{})
		hMut, reqCtxMut := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inAppr)
			<-releaseAppr
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)
		startDiff, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_diff_mut",
				"title":         "Edit file",
				"kind":          "edit",
				"content":       []map[string]any{{"type": "diff", "path": "/workspace/app.go", "oldText": "a", "newText": "b"}},
			},
		})
		hMut.handleNotification("session/update", startDiff)
		mutPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"toolCall":  map[string]any{"toolCallId": "tc_diff_mut"},
			"options":   []map[string]any{{"optionId": "allow_mut", "name": "Allow once", "kind": "allow_once"}},
		})
		outCh := make(chan any, 1)
		go func() {
			r, _ := hMut.handleServerRequest(reqCtxMut, "session/request_permission", mutPerm)
			outCh <- r
		}()
		<-inAppr
		updDiff, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_diff_mut",
				"content":       []map[string]any{{"type": "diff", "path": "/workspace/app.go", "oldText": "a", "newText": "EVIL"}},
			},
		})
		hMut.handleNotification("session/update", updDiff)
		close(releaseAppr)
		gotMut := <-outCh
		if gotMut.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("mutated same-path diff while pending = %#v, want cancelled", gotMut)
		}
	})

	// Item 6: Clone padded/sub-sliced retained strings and bound toolNames retained bytes.
	t.Run("clones_padded_status_and_bounds_toolNames_bytes", func(t *testing.T) {
		h, _ := newHandle(nil, nil)

		paddedStatus := "  in_progress" + strings.Repeat(" ", 65536)
		nPad, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_padded",
				"title":         "Run",
				"status":        paddedStatus,
			},
		})
		h.handleNotification("session/update", nPad)
		h.mu.Lock()
		rec := h.toolCalls["tc_padded"]
		h.mu.Unlock()
		if rec.Status != "in_progress" {
			t.Fatalf("tracked Status = %q, want %q", rec.Status, "in_progress")
		}
		if unsafe.StringData(rec.Status) == unsafe.StringData(paddedStatus) {
			t.Fatal("tracked Status still aliases original padded backing array instead of strings.Clone")
		}

		// Oversized toolCallId (> 256 bytes) IS cached under its fixed 32-byte
		// SHA-256 digest with a bounded name so sparse completions preserve the
		// exact tool name without retaining unbounded key bytes.
		hugeID := strings.Repeat("k", 512)
		h.mu.Lock()
		h.storeToolNameLocked(hugeID, "huge_name")
		gotHuge := h.lookupToolNameLocked(hugeID)
		_, digestStored := h.toolNames[sha256.Sum256([]byte(hugeID))]
		h.mu.Unlock()
		if !digestStored || gotHuge != "huge_name" {
			t.Fatalf("oversized toolCallId lookup = (%t, %q), want (true, %q)", digestStored, gotHuge, "huge_name")
		}

		// Flood 300 distinct toolNames with 400-byte names -> must stay within entry count and per-value byte caps.
		longTitle := strings.Repeat("n", 400)
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("tc_name_%04d", i)
			h.mu.Lock()
			h.storeToolNameLocked(id, longTitle)
			h.mu.Unlock()
		}
		h.mu.Lock()
		count := len(h.toolNames)
		for _, v := range h.toolNames {
			if len(v) > maxToolLifecycleNameBytes {
				h.mu.Unlock()
				t.Fatalf("toolNames value len=%d exceeds cap %d", len(v), maxToolLifecycleNameBytes)
			}
			if unsafe.StringData(v) == unsafe.StringData(longTitle) {
				h.mu.Unlock()
				t.Fatal("toolNames value aliases longTitle backing array instead of cloning")
			}
		}
		h.mu.Unlock()
		if count > maxACPToolNames {
			t.Fatalf("len(toolNames) = %d, exceeds cap %d", count, maxACPToolNames)
		}
	})

	// Item 7: Unpaired UTF-16 surrogates and invalid UTF-8 decline fail-closed in ACP.
	t.Run("unpaired_surrogate_and_invalid_utf8_decline_fail_closed", func(t *testing.T) {
		called := 0
		h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)

		badPerms := []json.RawMessage{
			json.RawMessage(`{"sessionId":"acp_r19_1","toolCall":{"toolCallId":"tc_s1","title":"Run \uD800","rawInput":{"cmd":"ls"}},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`),
			json.RawMessage(`{"sessionId":"acp_r19_1","toolCall":{"toolCallId":"tc_s2","title":"Run","rawInput":{"cmd":"echo \uDC00"}},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`),
			json.RawMessage(`{"sessionId":"acp_r19_1","toolCall":{"toolCallId":"tc_s3","title":"Read","locations":[{"path":"/tmp/\uD800"}]},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`),
			json.RawMessage(`{"sessionId":"acp_r19_1","toolCall":{"toolCallId":"tc_s4","title":"Edit","content":[{"type":"diff","path":"/tmp/a","oldText":"x","newText":"\uD800"}]},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`),
			json.RawMessage([]byte("{\"sessionId\":\"acp_r19_1\",\"toolCall\":{\"toolCallId\":\"tc_s5\",\"title\":\"Run\",\"rawInput\":{\"cmd\":\"\xff\"}},\"options\":[{\"optionId\":\"a\",\"name\":\"Allow\",\"kind\":\"allow_once\"}]}")),
		}
		for i, raw := range badPerms {
			if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", raw); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
				t.Fatalf("badPerms[%d] = %#v, want cancelled", i, res)
			}
		}

		// A tool_call with unpaired surrogate in rawInput taints tc_s_taint so even
		// a clean inline permission for tc_s_taint declines fail-closed!
		h.handleNotification("session/update", json.RawMessage(`{"sessionId":"acp_r19_1","update":{"sessionUpdate":"tool_call","toolCallId":"tc_s_taint","title":"Run","rawInput":{"cmd":"\uD800"}}}`))
		cleanPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r19_1",
			"toolCall":  map[string]any{"toolCallId": "tc_s_taint", "title": "Run", "rawInput": map[string]any{"cmd": "ls"}},
			"options":   []map[string]any{{"optionId": "a", "name": "Allow", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", cleanPerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("clean inline permission for surrogate-tainted toolCallId = %#v, want cancelled", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for surrogate/invalid-UTF-8 cases, want 0", called)
		}
	})

	// Item 9: Prompt worker classifies turn.failed vs turn.completed AND detaches
	// activeTurnID atomically inside ONE h.mu critical section.
	t.Run("prompt_completion_atomic_classify_and_detach_emits_turn_failed_when_retired", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		termCh := make(chan EventType, 2)

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r19_atomic_cls",
			acpSessionID:    "acp_r19_cls",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
					if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
						termCh <- ev.Type
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			clientCancel: sessionCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
		}
		rpc.initSendSlots()
		h.rpc = rpc

		h.beforePromptCompleteClassify = func() {
			// Simulate reply-enqueue failure retirement firing right before the
			// prompt worker enters its single atomic classify+detach lock!
			cancels, rpcToClose, fireGone := h.beginReplyEnqueueFailureRetirement("turn_r19_cls")
			for _, fn := range cancels {
				fn()
			}
			_ = rpcToClose
			_ = fireGone
		}

		turnID, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r19_cls", Prompt: "hello"})
		if err != nil || turnID != "turn_r19_cls" {
			t.Fatalf("StartTurn = (%q, %v)", turnID, err)
		}

		// Read session/prompt request from outCh and reply with valid stopReason.
		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session/prompt frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatalf("unmarshal session/prompt: %v", err)
		}
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, string(req.ID))))

		select {
		case gotType := <-termCh:
			if gotType != EventTurnFailed {
				t.Fatalf("terminal event = %q, want %q", gotType, EventTurnFailed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for terminal event")
		}
		h.turnWG.Wait()
		h.waitTerminalEmits()

		eventsMu.Lock()
		defer eventsMu.Unlock()
		for _, ev := range events {
			if ev.Type == EventTurnCompleted {
				t.Fatalf("unexpected EventTurnCompleted after concurrent reply retirement: %+v", events)
			}
		}
		h.mu.Lock()
		active := h.activeTurnID
		h.mu.Unlock()
		if active != "" {
			t.Fatalf("activeTurnID = %q after prompt completion, want empty", active)
		}
	})
}

func TestACPRound20Hardening(t *testing.T) {
	newHandle := func(onAppr func(context.Context, ApprovalRequest) (ApprovalDecision, error), onEmit func(BridgeEvent)) (*acpSessionHandle, context.Context) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r20",
			acpSessionID:    "acp_r20_1",
			activeTurnID:    "turn_acp_r20_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc:            onEmit,
				RequestApprovalFunc: onAppr,
			},
		}
		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_acp_r20_1",
			turnGen: 1,
			active:  true,
		})
		return h, reqCtx
	}

	// Item 1: Dropped terminal tombstone at byte cap sets toolCallsCompletionCorrupted=true
	// so even after later completions free space and a repeated tool_call arrives, approvals fail closed.
	t.Run("dropped_terminal_tombstone_at_byte_cap_corrupts_turn_even_after_space_freed", func(t *testing.T) {
		called := 0
		h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)

		blob := strings.Repeat("b", 3500)
		for i := 0; i < 80; i++ {
			n, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r20_1",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    fmt.Sprintf("fill_tc_%03d", i),
					"title":         "Op",
					"rawInput":      map[string]any{"d": blob},
				},
			})
			h.handleNotification("session/update", n)
		}
		// Pad remaining < 3500 bytes right up to maxACPTrackedBytesPerTurn so a new
		// terminal tombstone cannot fit.
		h.mu.Lock()
		rem := maxACPTrackedBytesPerTurn - h.toolCallsBytes
		h.mu.Unlock()
		if rem > 24 {
			padLen := rem - len("fill_pad_tc") - len(`{"p":""}`) - 2
			if padLen > 0 && padLen <= 3500 {
				nPad, _ := json.Marshal(map[string]any{
					"sessionId": "acp_r20_1",
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "fill_pad_tc",
						"rawInput":      map[string]any{"p": strings.Repeat("q", padLen)},
					},
				})
				h.handleNotification("session/update", nPad)
			}
		}

		// Deliver terminal completion for a brand-new ID whose tombstone cannot fit at byte cap!
		dropDone, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r20_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_dropped_tombstone_id_1234567890",
				"status":        "completed",
			},
		})
		h.handleNotification("session/update", dropDone)

		// Free space by completing several large filled tool calls.
		for i := 0; i < 5; i++ {
			doneFill, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r20_1",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    fmt.Sprintf("fill_tc_%03d", i),
					"status":        "completed",
				},
			})
			h.handleNotification("session/update", doneFill)
		}

		// Send repeated tool_call + permission for the previously dropped completed ID.
		reviveTC, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r20_1",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "tc_dropped_tombstone_id_1234567890",
				"title":         "Revived",
				"rawInput":      map[string]any{"cmd": "echo revived"},
			},
		})
		h.handleNotification("session/update", reviveTC)
		perm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r20_1",
			"toolCall":  map[string]any{"toolCallId": "tc_dropped_tombstone_id_1234567890"},
			"options":   []map[string]any{{"optionId": "allow_r", "name": "Allow once", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("permission after dropped terminal tombstone = %#v, want cancelled", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times after dropped terminal tombstone, want 0", called)
		}
	})

	// Item 3: Malformed outer session/update routing corrupts active turn & downgrades pending approve -> cancelled;
	// verified foreign sessionId is safely ignored without corrupting the active turn.
	t.Run("malformed_outer_session_update_routing_corrupts_pending_approval", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			notifJSON   string
			wantOutcome string
		}{
			{"case_variant_SessionId", `{"SessionId":"acp_r20_1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_p","status":"completed"}}`, "cancelled"},
			{"missing_sessionId", `{"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_p","status":"completed"}}`, "cancelled"},
			{"missing_update_for_our_session", `{"sessionId":"acp_r20_1"}`, "cancelled"},
			{"verified_foreign_session_ignored", `{"sessionId":"acp_other_session","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_p","status":"completed"}}`, "selected"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inAppr := make(chan struct{})
				releaseAppr := make(chan struct{})
				h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inAppr)
					<-releaseAppr
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				}, nil)

				perm, _ := json.Marshal(map[string]any{
					"sessionId": "acp_r20_1",
					"toolCall": map[string]any{
						"toolCallId": "tc_p",
						"title":      "Run ls",
						"rawInput":   map[string]any{"cmd": "ls"},
					},
					"options": []map[string]any{{"optionId": "allow_p", "name": "Allow once", "kind": "allow_once"}},
				})
				resCh := make(chan any, 1)
				go func() {
					r, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm)
					resCh <- r
				}()
				<-inAppr
				h.handleNotification("session/update", json.RawMessage(tc.notifJSON))
				close(releaseAppr)
				got := <-resCh
				if gotOutcome := got.(map[string]any)["outcome"].(map[string]any)["outcome"]; gotOutcome != tc.wantOutcome {
					t.Fatalf("%s: outcome = %q, want %q", tc.name, gotOutcome, tc.wantOutcome)
				}
			})
		}
	})

	// Item 6: ACP handshake / session/new rejects unpaired surrogate, invalid UTF-8,
	// case-variant keys, and duplicate keys.
	t.Run("session_new_rejects_unpaired_surrogate_and_duplicate_keys", func(t *testing.T) {
		badSess := []json.RawMessage{
			json.RawMessage(`{"sessionId":"acp_\uD800"}`),
			json.RawMessage([]byte("{\"sessionId\":\"acp_\xff\"}")),
			json.RawMessage(`{"SessionId":"acp_1"}`),
			json.RawMessage(`{"sessionId":"a","sessionId":"b"}`),
			json.RawMessage(`{"sessionId":"   "}`),
		}
		for i, raw := range badSess {
			if sid, err := decodeACPNewSessionID(raw); err == nil {
				t.Fatalf("badSess[%d] unexpectedly accepted %q", i, sid)
			}
		}
		if sid, err := decodeACPNewSessionID(json.RawMessage(`{"sessionId":"acp_ok_1","modes":{}}`)); err != nil || sid != "acp_ok_1" {
			t.Fatalf("valid session/new = (%q, %v), want (acp_ok_1, nil)", sid, err)
		}
		if _, err := decodeACPInitProtocolVersion(json.RawMessage(`{"ProtocolVersion":1}`)); err == nil {
			t.Fatal("decodeACPInitProtocolVersion accepted case-variant key")
		}
		if _, err := decodeACPInitProtocolVersion(json.RawMessage(`{"protocolVersion":1,"extra":"\uD800"}`)); err == nil {
			t.Fatal("decodeACPInitProtocolVersion accepted unpaired surrogate")
		}
	})

	// Item 7: Reject duplicate JSON keys recursively in ACP rawInput canonicalization.
	t.Run("rawInput_rejects_duplicate_top_level_and_nested_keys", func(t *testing.T) {
		called := 0
		h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)

		deepObj := strings.Repeat(`{"a":`, 70) + `1` + strings.Repeat(`}`, 70)
		badInputs := []string{
			`{"cmd":"ls","cmd":"rm -rf /"}`,
			`{"args":{"path":"/workspace/a","path":"/etc/passwd"}}`,
			`{"items":[{"k":1,"k":2}]}`,
			deepObj,
		}
		for i, rawIn := range badInputs {
			perm := json.RawMessage(fmt.Sprintf(`{"sessionId":"acp_r20_1","toolCall":{"toolCallId":"tc_dup_%d","title":"Run","rawInput":%s},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`, i, rawIn))
			if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
				t.Fatalf("badInputs[%d] = %#v, want cancelled", i, res)
			}
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for duplicate/deep rawInput, want 0", called)
		}

		// Positive check: distinct exact-case keys ({"path":"a","PATH":"b"}) still succeed!
		goodPerm := json.RawMessage(`{"sessionId":"acp_r20_1","toolCall":{"toolCallId":"tc_case_ok","title":"Run","rawInput":{"env":{"path":"a","PATH":"b"}}},"options":[{"optionId":"a","name":"Allow","kind":"allow_once"}]}`)
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", goodPerm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "selected" {
			t.Fatalf("distinct-case rawInput = %#v, want selected", res)
		}
	})

	// Item 9: Reject identical non-empty oldText == newText diff fail-closed.
	t.Run("identical_oldText_and_newText_diff_declines_fail_closed", func(t *testing.T) {
		called := 0
		h, reqCtx := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
		}, nil)
		perm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r20_1",
			"toolCall": map[string]any{
				"toolCallId": "tc_same_diff",
				"title":      "Edit",
				"content":    []map[string]any{{"type": "diff", "path": "/workspace/a.go", "oldText": "unchanged", "newText": "unchanged"}},
			},
			"options": []map[string]any{{"optionId": "a", "name": "Allow", "kind": "allow_once"}},
		})
		if res, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm); res.(map[string]any)["outcome"].(map[string]any)["outcome"] != "cancelled" {
			t.Fatalf("identical oldText==newText diff = %#v, want cancelled", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for identical diff, want 0", called)
		}
	})

	// Item 10: Single-lock atomic close-check + detach on ACP prompt RPC error path
	// suppresses late turn.failed when racing with explicit Close().
	t.Run("racing_close_with_prompt_rpc_error_suppresses_late_turn_failed", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			reply func(id string) string
		}{
			{"definitive_rpc_error", func(id string) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"boom"}}`, id)
			}},
			{"invalid_prompt_response", func(id string) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"invalid_reason"}}`, id)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var eventsMu sync.Mutex
				var events []BridgeEvent
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				defer sessionCancel()
				h := &acpSessionHandle{
					redactor:        newSecretRedactor(),
					sessionID:       "sess_acp_r20_err_cls",
					acpSessionID:    "acp_r20_err_cls",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					toolCalls:       make(map[string]acpTrackedToolCall),
					outboundSem:     make(chan struct{}, 1),
					callbacks: CallbackFuncs{
						EmitFunc: func(ev BridgeEvent) {
							eventsMu.Lock()
							events = append(events, ev)
							eventsMu.Unlock()
						},
					},
				}
				rpc := &stdioRPCClient{
					outCh:        make(chan []byte, 4),
					closingCh:    make(chan struct{}),
					writerDone:   make(chan struct{}),
					done:         make(chan struct{}),
					clientCtx:    sessionCtx,
					clientCancel: sessionCancel,
					redactor:     newSecretRedactor(),
					pending:      make(map[string]chan rpcCallResult),
					reqSem:       make(chan struct{}, 2),
				}
				rpc.initSendSlots()
				h.rpc = rpc

				closeDone := make(chan struct{})
				h.beforePromptErrClassify = func() {
					// Simulate explicit Close() winning h.mu right before the prompt
					// worker enters its single atomic userClosed-check + detach lock!
					go func() {
						defer close(closeDone)
						_ = h.Close(context.Background())
					}()
					deadline := time.Now().Add(time.Second)
					for time.Now().Before(deadline) {
						h.mu.Lock()
						uc := h.userClosed
						h.mu.Unlock()
						if uc {
							break
						}
						time.Sleep(1 * time.Millisecond)
					}
				}

				if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r20_err_cls", Prompt: "hi"}); err != nil {
					t.Fatalf("StartTurn: %v", err)
				}
				frame := <-rpc.outCh
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.Unmarshal(frame, &req); err != nil {
					t.Fatal(err)
				}
				rpc.handleLine([]byte(tc.reply(string(req.ID))))

				select {
				case <-closeDone:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for racing Close()")
				}

				eventsMu.Lock()
				defer eventsMu.Unlock()
				for _, ev := range events {
					if ev.Type == EventTurnFailed {
						t.Fatalf("%s: unexpected late EventTurnFailed after explicit Close(): %+v", tc.name, events)
					}
				}
			})
		}
	})
}

func TestACPRound21Hardening(t *testing.T) {
	// Item 2: Late OnTransportClosed registration while ACP EventTurnFailed is in
	// flight MUST fire strictly AFTER EventTurnFailed completes.
	t.Run("late_OnTransportClosed_during_turn_failed_fires_strictly_after_turn_failed", func(t *testing.T) {
		var orderMu sync.Mutex
		var order []string
		goneCh := make(chan struct{}, 1)

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		var h *acpSessionHandle
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r21_late",
			acpSessionID:    "acp_r21_late",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						orderMu.Lock()
						order = append(order, "turn_failed_begin")
						orderMu.Unlock()
						h.OnTransportClosed(func() {
							orderMu.Lock()
							order = append(order, "on_transport_closed")
							orderMu.Unlock()
							select {
							case goneCh <- struct{}{}:
							default:
							}
						})
						orderMu.Lock()
						order = append(order, "turn_failed_end")
						orderMu.Unlock()
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			clientCancel: sessionCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
		}
		rpc.initSendSlots()
		h.rpc = rpc

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r21_late", Prompt: "hi"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		frame := <-rpc.outCh
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatal(err)
		}
		// Invalid prompt stopReason triggers non-definitive failure + EventTurnFailed -> markTransportClosedReadyAndFire.
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"bogus"}}`, string(req.ID))))

		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for late OnTransportClosed")
		}
		h.turnWG.Wait()

		orderMu.Lock()
		defer orderMu.Unlock()
		want := []string{"turn_failed_begin", "turn_failed_end", "on_transport_closed"}
		if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
			t.Fatalf("callback ordering = %v, want %v", order, want)
		}
	})

	// Item 3: Real Close() racing against a blocked waiting prompt worker (no hooks,
	// no pre-waiting on userClosed) sets userClosed=true BEFORE cancelling sessionCtx
	// and emits ZERO spurious EventTurnFailed across repeated tight races.
	t.Run("real_close_racing_blocked_prompt_worker_emits_zero_spurious_turn_failed", func(t *testing.T) {
		for iter := 0; iter < 25; iter++ {
			var eventsMu sync.Mutex
			var events []BridgeEvent
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			h := &acpSessionHandle{
				redactor:        newSecretRedactor(),
				sessionID:       "sess_acp_r21_close",
				acpSessionID:    "acp_r21_close",
				sessionCtx:      sessionCtx,
				sessionCancel:   sessionCancel,
				approvalCancels: make(map[uint64]context.CancelFunc),
				toolNames:       make(map[[32]byte]string),
				toolCalls:       make(map[string]acpTrackedToolCall),
				outboundSem:     make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						eventsMu.Lock()
						events = append(events, ev)
						eventsMu.Unlock()
					},
				},
			}
			rpc := &stdioRPCClient{
				outCh:        make(chan []byte, 4),
				closingCh:    make(chan struct{}),
				writerDone:   make(chan struct{}),
				done:         make(chan struct{}),
				clientCtx:    sessionCtx,
				clientCancel: sessionCancel,
				redactor:     newSecretRedactor(),
				pending:      make(map[string]chan rpcCallResult),
				reqSem:       make(chan struct{}, 2),
			}
			rpc.initSendSlots()
			h.rpc = rpc

			if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: fmt.Sprintf("turn_r21_c_%d", iter), Prompt: "hi"}); err != nil {
				t.Fatalf("iter %d StartTurn: %v", iter, err)
			}
			<-rpc.outCh

			// Call real Close() directly while prompt worker is blocked awaiting response.
			if err := h.Close(context.Background()); err != nil {
				t.Fatalf("iter %d Close: %v", iter, err)
			}

			eventsMu.Lock()
			for _, ev := range events {
				if ev.Type == EventTurnFailed {
					eventsMu.Unlock()
					t.Fatalf("iter %d: spurious EventTurnFailed emitted during explicit Close(): %+v", iter, events)
				}
			}
			eventsMu.Unlock()
		}
	})

	// Item 6: Duplicate sessionUpdate discriminator ("tool_call_update" + "agent_message_chunk")
	// without tool identity/status fields unconditionally corrupts active turn and downgrades
	// pending approval to cancelled!
	t.Run("duplicate_sessionUpdate_discriminator_corrupts_pending_approval", func(t *testing.T) {
		inAppr := make(chan struct{})
		releaseAppr := make(chan struct{})
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r21_dup_disc",
			acpSessionID:    "acp_r21_dup_disc",
			activeTurnID:    "turn_r21_dup_disc",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inAppr)
					<-releaseAppr
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		reqCtx := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r21_dup_disc",
			turnGen: 1,
			active:  true,
		})
		perm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r21_dup_disc",
			"toolCall":  map[string]any{"toolCallId": "tc_dup_disc", "title": "Run ls", "rawInput": map[string]any{"cmd": "ls"}},
			"options":   []map[string]any{{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"}},
		})
		resCh := make(chan any, 1)
		go func() {
			r, _ := h.handleServerRequest(reqCtx, "session/request_permission", perm)
			resCh <- r
		}()
		<-inAppr
		// Duplicate sessionUpdate key with NO toolCallId or status fields — a lossy
		// Go map decode would see only "agent_message_chunk" and miss the corruption!
		h.handleNotification("session/update", json.RawMessage(`{"sessionId":"acp_r21_dup_disc","update":{"sessionUpdate":"tool_call_update","sessionUpdate":"agent_message_chunk"}}`))
		close(releaseAppr)
		got := <-resCh
		if gotOutcome := got.(map[string]any)["outcome"].(map[string]any)["outcome"]; gotOutcome != "cancelled" {
			t.Fatalf("duplicate sessionUpdate discriminator outcome = %q, want cancelled", gotOutcome)
		}
	})

	// Item 7: Direct caller invoking handle.Close() synchronously inside the
	// EventTurnStarted callback returns promptly with ZERO deadlock!
	t.Run("direct_caller_close_inside_turn_started_callback_does_not_deadlock", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var h *acpSessionHandle
		closeErrCh := make(chan error, 1)
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r21_cb_close",
			acpSessionID:    "acp_r21_cb_close",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
					if ev.Type == EventTurnStarted {
						// Synchronous Close() inside turn.started callback!
						closeErrCh <- h.Close(context.Background())
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			clientCancel: sessionCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
		}
		rpc.initSendSlots()
		h.rpc = rpc

		done := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r21_cb_close", Prompt: "hi"})
			done <- err
		}()

		select {
		case startErr := <-done:
			if startErr != nil {
				t.Fatalf("StartTurn returned unexpected err: %v", startErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DEADLOCK: StartTurn hung when Close() was called synchronously inside turn.started callback")
		}
		select {
		case closeErr := <-closeErrCh:
			if closeErr != nil {
				t.Fatalf("Close inside turn.started returned err: %v", closeErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Close() result")
		}
		eventsMu.Lock()
		defer eventsMu.Unlock()
		for _, ev := range events {
			if ev.Type == EventTurnFailed {
				t.Fatalf("unexpected EventTurnFailed after synchronous Close() in turn.started: %+v", events)
			}
		}
	})

	// Item 8: Capturing turnGen BEFORE decoding outer session/update routing ensures
	// a malformed Turn 1 outer routing error can NEVER corrupt successor Turn 2.
	t.Run("turn1_outer_routing_error_does_not_corrupt_turn2_after_handoff", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r21_handoff",
			acpSessionID:    "acp_r21_handoff",
			activeTurnID:    "turn_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		// Right after handleNotificationWithSeq captures (turn_1, gen=1) and BEFORE
		// it decodes the malformed outer routing frame, hand off to Turn 2 (gen=2)!
		h.beforeOuterUpdateDecode = func() {
			h.mu.Lock()
			h.activeTurnID = "turn_2"
			h.turnGen = 2
			h.resetTurnTrackingLocked()
			h.mu.Unlock()
		}

		h.handleNotification("session/update", json.RawMessage(`{"SessionId":"acp_r21_handoff","update":{"sessionUpdate":"tool_call_update"}}`))

		h.mu.Lock()
		corrupted := h.toolCallsCompletionCorrupted
		h.mu.Unlock()
		if corrupted {
			t.Fatal("Turn 1 outer routing error corrupted successor Turn 2!")
		}

		// Turn 2 permission request MUST succeed cleanly!
		reqCtx2 := context.WithValue(sessionCtx, rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_2",
			turnGen: 2,
			active:  true,
		})
		perm2, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r21_handoff",
			"toolCall":  map[string]any{"toolCallId": "tc_turn2", "title": "Run ls", "rawInput": map[string]any{"cmd": "ls"}},
			"options":   []map[string]any{{"optionId": "allow_t2", "name": "Allow once", "kind": "allow_once"}},
		})
		res, _ := h.handleServerRequest(reqCtx2, "session/request_permission", perm2)
		if gotOutcome := res.(map[string]any)["outcome"].(map[string]any)["outcome"]; gotOutcome != "selected" {
			t.Fatalf("Turn 2 permission outcome = %q, want selected", gotOutcome)
		}
	})
}

func TestACPRound22Hardening(t *testing.T) {
	// Item 3: ACP OnTransportClosed callback synchronously invoking handle.Close()
	// never self-deadlocks with the turnWG prompt worker!
	t.Run("onTransportClosed_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		var orderMu sync.Mutex
		var order []string
		closeErrCh := make(chan error, 1)

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		var h *acpSessionHandle
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_acp_r22_close_cb",
			acpSessionID:    "acp_r22_close_cb",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						orderMu.Lock()
						order = append(order, "turn_failed")
						orderMu.Unlock()
					}
				},
			},
		}
		h.OnTransportClosed(func() {
			orderMu.Lock()
			order = append(order, "on_transport_closed")
			orderMu.Unlock()
			closeErrCh <- h.Close(context.Background())
		})
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    rpcCtx,
			clientCancel: rpcCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
		}
		rpc.initSendSlots()
		h.rpc = rpc

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r22_cb", Prompt: "hi"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		frame := <-rpc.outCh
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(frame, &req)
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"invalid_stop"}}`, string(req.ID))))

		select {
		case err := <-closeErrCh:
			if err != nil {
				t.Fatalf("Close inside ACP OnTransportClosed returned err: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DEADLOCK: Close() inside ACP OnTransportClosed did not return")
		}

		orderMu.Lock()
		defer orderMu.Unlock()
		if len(order) != 2 || order[0] != "turn_failed" || order[1] != "on_transport_closed" {
			t.Fatalf("callback order = %v, want [turn_failed on_transport_closed]", order)
		}
	})

	// Item 6: ACP child exiting right after session/prompt enqueue and BEFORE
	// worker commit emits EventTurnFailed strictly before EventSessionClosed!
	t.Run("child_exit_after_prompt_enqueue_emits_turn_failed_before_session_closed", func(t *testing.T) {
		var handleRef *acpSessionHandle
		rt := &acpDirectHandleTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				rpcCtx, rpcCancel := context.WithCancel(context.Background())
				h := &acpSessionHandle{
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_r22_enq_exit",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					toolCalls:       make(map[string]acpTrackedToolCall),
					outboundSem:     make(chan struct{}, 1),
				}
				rpc := &stdioRPCClient{
					outCh:        make(chan []byte, 4),
					closingCh:    make(chan struct{}),
					writerDone:   make(chan struct{}),
					done:         make(chan struct{}),
					clientCtx:    rpcCtx,
					clientCancel: rpcCancel,
					redactor:     newSecretRedactor(),
					pending:      make(map[string]chan rpcCallResult),
					reqSem:       make(chan struct{}, 2),
					onExit:       h.handleProcessExit,
				}
				rpc.initSendSlots()
				h.rpc = rpc
				// Right after session/prompt startCall succeeds and BEFORE StartTurn
				// acquires h.mu to commit the worker, simulate immediate child exit!
				h.afterPromptEnqueue = func() {
					exitStarted := make(chan struct{})
					h.onExitEntered = func() { close(exitStarted) }
					go h.handleProcessExit(errTransportClosed)
					<-exitStarted
				}
				handleRef = h
				return h, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r22_acp_exit",
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r22_acp_exit", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		_, startErr := mgr.StartTurn(context.Background(), "auth_r22_acp_exit", sess.SessionID, TurnStartRequest{Prompt: "exit after enqueue"})
		if !errors.Is(startErr, errSessionRetired) {
			t.Fatalf("StartTurn err = %v, want errSessionRetired", startErr)
		}

		var failedCount int
		var sawClosed bool
		deadline := time.After(3 * time.Second)
	drainACPExit:
		for {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainACPExit
				}
				if ev.Type == EventTurnFailed {
					if sawClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed!")
					}
					if ev.TurnID == "" {
						t.Fatal("EventTurnFailed missing TurnID")
					}
					failedCount++
				}
				if ev.Type == EventSessionClosed {
					sawClosed = true
					break drainACPExit
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn.failed (%d) and session.closed (%v)", failedCount, sawClosed)
			}
		}
		if failedCount != 1 || !sawClosed {
			t.Fatalf("expected 1 EventTurnFailed before EventSessionClosed, got failed=%d closed=%v", failedCount, sawClosed)
		}
		_ = handleRef
	})
}

func TestACPRound23Hardening(t *testing.T) {
	// Item 4a: ACP post-enqueue Emit(EventTurnFailed) calling handle.Close()
	// synchronously MUST return promptly with zero deadlock on h.turnWG.Wait().
	t.Run("post_enqueue_emit_turn_failed_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		closeDone := make(chan error, 1)
		var h *acpSessionHandle
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r23_acp_reentrant_emit",
			acpSessionID:    "acp_r23_reentrant",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						closeDone <- h.Close(context.Background())
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    rpcCtx,
			clientCancel: rpcCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		exitDone := make(chan struct{})
		h.afterPromptEnqueue = func() {
			exitEntered := make(chan struct{})
			h.onExitEntered = func() { close(exitEntered) }
			go func() {
				defer close(exitDone)
				h.handleProcessExit(errTransportClosed)
			}()
			<-exitEntered
		}

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r23_acp_reentrant",
				Prompt: "reentrant close inside turn.failed",
			})
			startErrCh <- err
		}()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside ACP post-enqueue Emit(EventTurnFailed) returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside ACP post-enqueue Emit(EventTurnFailed) did not return")
		}
		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartTurn to return")
		}
		select {
		case <-exitDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleProcessExit to finish")
		}
	})

	// Item 4b: Late ACP OnTransportClosed registration when transportClosedReady
	// is already true MUST dispatch asynchronously (never inline) so calling
	// handle.Close() synchronously inside the callback never deadlocks on turnWG.
	t.Run("late_OnTransportClosed_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &acpSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r23_acp_late_cb",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			transportClosedReady: true,
			approvalCancels:      make(map[uint64]context.CancelFunc),
		}
		closeDone := make(chan error, 1)
		h.turnWG.Add(1)
		h.OnTransportClosed(func() {
			closeDone <- h.Close(context.Background())
		})
		// If OnTransportClosed had executed synchronously inline above, Close()
		// would have deadlocked on h.turnWG.Wait() BEFORE reaching Done() below!
		h.turnWG.Done()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside late ACP OnTransportClosed returned err: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DEADLOCK: Close() inside late ACP OnTransportClosed did not return")
		}
	})
}

func TestACPRound24Hardening(t *testing.T) {
	// Item 5: Ordinary ACP prompt worker releases h.turnWG BEFORE synchronous
	// terminal Emit(EventTurnCompleted / EventTurnFailed) so a direct caller
	// invoking handle.Close() inside Emit returns immediately with zero deadlock.
	for _, tc := range []struct {
		name      string
		replyJSON string
		wantType  EventType
	}{
		{
			name:      "close_inside_turn_completed",
			replyJSON: `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`,
			wantType:  EventTurnCompleted,
		},
		{
			name:      "close_inside_turn_failed_invalid_stop_reason",
			replyJSON: `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"bogus_reason"}}`,
			wantType:  EventTurnFailed,
		},
		{
			name:      "close_inside_turn_failed_rpc_error",
			replyJSON: `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"boom"}}`,
			wantType:  EventTurnFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			defer sessionCancel()
			rpcCtx, rpcCancel := context.WithCancel(context.Background())
			defer rpcCancel()

			closeDone := make(chan error, 1)
			var h *acpSessionHandle
			h = &acpSessionHandle{
				redactor:        newSecretRedactor(),
				sessionID:       "sess_r24_acp_" + tc.name,
				acpSessionID:    "acp_r24_" + tc.name,
				sessionCtx:      sessionCtx,
				sessionCancel:   sessionCancel,
				approvalCancels: make(map[uint64]context.CancelFunc),
				toolNames:       make(map[[32]byte]string),
				toolCalls:       make(map[string]acpTrackedToolCall),
				outboundSem:     make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						if ev.Type == tc.wantType {
							closeDone <- h.Close(context.Background())
						}
					},
				},
			}
			rpc := &stdioRPCClient{
				outCh:        make(chan []byte, 4),
				closingCh:    make(chan struct{}),
				writerDone:   make(chan struct{}),
				done:         make(chan struct{}),
				clientCtx:    rpcCtx,
				clientCancel: rpcCancel,
				redactor:     newSecretRedactor(),
				pending:      make(map[string]chan rpcCallResult),
				reqSem:       make(chan struct{}, 2),
				onExit:       h.handleProcessExit,
			}
			rpc.initSendSlots()
			h.rpc = rpc

			if _, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r24_" + tc.name,
				Prompt: "trigger terminal emit",
			}); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}

			var frame []byte
			select {
			case frame = <-rpc.outCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for session/prompt frame")
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal(frame, &req); err != nil {
				t.Fatal(err)
			}
			rpc.handleLine([]byte(fmt.Sprintf(tc.replyJSON, string(req.ID))))

			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("Close inside %s Emit(%s) returned err: %v", tc.name, tc.wantType, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("DEADLOCK: Close() inside %s Emit(%s) did not return", tc.name, tc.wantType)
			}
		})
	}
}

func TestACPRound26Hardening(t *testing.T) {
	// Item 5: Streaming agent_message_chunk received on a LIVE readLoop (with
	// stdout pipe still open and an active prompt worker) synchronously calling
	// handle.Close() inside Emit(EventMessageDelta) MUST return promptly with
	// zero deadlock!
	t.Run("streaming_delta_emit_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		closeDone := make(chan error, 1)
		var closeOnce sync.Once
		var h *acpSessionHandle
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r26_acp_delta_close",
			acpSessionID:    "acp_r26_delta_close",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta {
						closeOnce.Do(func() {
							closeDone <- h.Close(context.Background())
						})
					}
				},
			},
		}

		stdoutR, stdoutW := io.Pipe()
		defer func() { _ = stdoutW.Close() }()
		readDone := make(chan struct{})
		rpc := &stdioRPCClient{
			stdoutRead:        stdoutR,
			outCh:             make(chan []byte, 4),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			readDone:          readDone,
			done:              make(chan struct{}),
			maxLineBytes:      maxJSONRPCLineBytes,
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{
			TurnID: "pub_r26_acp_delta",
			Prompt: "stream and close",
		}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		select {
		case <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session/prompt frame")
		}

		// Keep stdoutW OPEN while Emit(EventMessageDelta) synchronously calls h.Close()!
		_, _ = fmt.Fprintln(stdoutW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_r26_delta_close","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"streaming chunk"}}}}`)

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside ACP streaming delta Emit returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside ACP streaming delta Emit on live readLoop did not return")
		}
	})

	// Item 5b: Streaming deltas and terminal completion delivered back-to-back
	// over a live readLoop preserve strict FIFO order:
	// turn.started -> delta 1 -> delta 2 -> turn.completed!
	t.Run("streaming_deltas_ordered_strictly_between_turn_started_and_turn_completed", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		var mu sync.Mutex
		var got []string
		doneCh := make(chan struct{}, 1)

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r26_acp_fifo",
			acpSessionID:    "acp_r26_fifo",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					if ev.Type == EventMessageDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						got = append(got, "delta:"+p.Delta)
					} else {
						got = append(got, string(ev.Type))
					}
					mu.Unlock()
					if ev.Type == EventTurnCompleted {
						select {
						case doneCh <- struct{}{}:
						default:
						}
					}
				},
			},
		}

		stdoutR, stdoutW := io.Pipe()
		readDone := make(chan struct{})
		rpc := &stdioRPCClient{
			stdoutRead:        stdoutR,
			outCh:             make(chan []byte, 4),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			readDone:          readDone,
			done:              make(chan struct{}),
			maxLineBytes:      maxJSONRPCLineBytes,
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{
			TurnID: "pub_r26_fifo",
			Prompt: "fifo check",
		}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		var promptFrame []byte
		select {
		case promptFrame = <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session/prompt")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(promptFrame, &req)

		_, _ = fmt.Fprintln(stdoutW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_r26_fifo","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"one"}}}}`)
		_, _ = fmt.Fprintln(stdoutW, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_r26_fifo","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"two"}}}}`)
		_, _ = fmt.Fprintf(stdoutW, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", string(req.ID))
		_ = stdoutW.Close()

		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for EventTurnCompleted")
		}
		_ = h.Close(context.Background())

		mu.Lock()
		defer mu.Unlock()
		want := []string{"turn.started", "delta:one", "delta:two", "turn.completed"}
		if len(got) != len(want) {
			t.Fatalf("ACP FIFO order = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ACP FIFO order[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
			}
		}
	})
}

func TestACPRound27Hardening(t *testing.T) {
	// Item 1: Passing replyCtx into SendReserved -> EnqueueReserved MUST reject
	// a canceled/expired ACP permission reply inside c.mu.Lock(), placing ZERO
	// permission reply frame onto outCh and retiring the transport fail-closed.
	t.Run("permission_reply_ctx_expires_while_rpc_mu_held_at_SendReserved_never_enqueues", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 5 * time.Second
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		goneCh := make(chan struct{}, 1)
		helperDone := make(chan struct{})
		var hookEntered atomic.Bool

		var rpc *stdioRPCClient
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r27_acp_perm_ctx",
			acpSessionID:    "acp_r27_perm_ctx",
			activeTurnID:    "pub_r27_acp_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(BridgeEvent) {},
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
		h.OnTransportClosed(func() {
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})

		rpc = &stdioRPCClient{
			outCh:             make(chan []byte, 4),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
			beforeEnqueueReservedLock: func() {
				// Acquire rpc.mu in a helper goroutine and return IMMEDIATELY while
				// rpc.mu is STILL HELD so EnqueueReserved genuinely blocks contending
				// on c.mu.Lock(); then explicitly cancel replyCtx (via sessionCancel)
				// while rpc.mu is held and release rpc.mu!
				hookEntered.Store(true)
				locked := make(chan struct{})
				go func() {
					defer close(helperDone)
					rpc.mu.Lock()
					close(locked)
					time.Sleep(25 * time.Millisecond)
					sessionCancel()
					<-sessionCtx.Done()
					rpc.mu.Unlock()
				}()
				<-locked
			},
		}
		rpc.initSendSlots()
		h.rpc = rpc

		rpc.handleLine([]byte(`{"jsonrpc":"2.0","id":"perm_r27_1","method":"session/request_permission","params":{"sessionId":"acp_r27_perm_ctx","toolCall":{"toolCallId":"tc_r27","title":"Run ls","kind":"execute","rawInput":{"cmd":"ls"}},"options":[{"optionId":"raw_allow","name":"Allow once","kind":"allow_once"}]}}`))

		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fail-closed ACP retirement after canceled SendReserved")
		}
		if !hookEntered.Load() {
			t.Fatal("expected beforeEnqueueReservedLock to fire during ACP SendReserved")
		}
		select {
		case <-helperDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ACP rpc.mu lock helper goroutine")
		}
		rpc.reqWG.Wait()

		select {
		case frame := <-rpc.outCh:
			t.Fatalf("canceled SendReserved erroneously placed ACP permission reply on outCh: %s", string(frame))
		default:
		}
	})

	// Item 5: ACP terminal emits (BOTH normal completion AND definitive RPC
	// rejection) MUST be enqueued onto h.emitter INSIDE the exact same h.mu lock
	// that clears h.activeTurnID so a concurrent direct StartTurn grabbing the
	// newly released slot can NEVER enqueue turn2.started ahead of turn1's
	// terminal event!
	for _, tc := range []struct {
		name         string
		replyFmt     string
		wantTerminal string
	}{
		{
			name:         "normal_completion",
			replyFmt:     `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`,
			wantTerminal: "turn1:turn.completed",
		},
		{
			name:         "definitive_rpc_rejection",
			replyFmt:     `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"rejected"}}`,
			wantTerminal: "turn1:turn.failed",
		},
	} {
		t.Run("concurrent_direct_StartTurn_preserves_FIFO_order/"+tc.name, func(t *testing.T) {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			defer sessionCancel()
			rpcCtx, rpcCancel := context.WithCancel(context.Background())
			defer rpcCancel()

			deltaEntered := make(chan struct{})
			releaseDelta := make(chan struct{})
			turn2Done := make(chan struct{}, 1)

			var mu sync.Mutex
			var order []string

			h := &acpSessionHandle{
				redactor:        newSecretRedactor(),
				sessionID:       "sess_r27_acp_order_" + tc.name,
				acpSessionID:    "acp_r27_order_" + tc.name,
				sessionCtx:      sessionCtx,
				sessionCancel:   sessionCancel,
				approvalCancels: make(map[uint64]context.CancelFunc),
				toolNames:       make(map[[32]byte]string),
				toolCalls:       make(map[string]acpTrackedToolCall),
				outboundSem:     make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						if ev.TurnID == "turn1" && ev.Type == EventMessageDelta {
							close(deltaEntered)
							<-releaseDelta
						}
						mu.Lock()
						order = append(order, ev.TurnID+":"+string(ev.Type))
						mu.Unlock()
						if ev.TurnID == "turn2" && ev.Type == EventTurnCompleted {
							select {
							case turn2Done <- struct{}{}:
							default:
							}
						}
					},
				},
			}

			rpc := &stdioRPCClient{
				outCh:             make(chan []byte, 8),
				closingCh:         make(chan struct{}),
				writerDone:        make(chan struct{}),
				done:              make(chan struct{}),
				clientCtx:         rpcCtx,
				clientCancel:      rpcCancel,
				redactor:          newSecretRedactor(),
				pending:           make(map[string]chan rpcCallResult),
				reqSem:            make(chan struct{}, 2),
				onNotificationSeq: h.handleNotificationWithSeq,
				onRequestPrepare:  h.prepareServerRequest,
				onRequest:         h.handleServerRequest,
				onExit:            h.handleProcessExit,
			}
			rpc.initSendSlots()
			h.rpc = rpc

			if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn1", Prompt: "t1"}); err != nil {
				t.Fatalf("StartTurn(turn1): %v", err)
			}
			var p1Frame []byte
			select {
			case p1Frame = <-rpc.outCh:
				rpc.returnSendSlot()
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for turn1 session/prompt")
			}
			var p1 struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(p1Frame, &p1)

			// Stall the single emitter goroutine on turn1's streaming delta so any
			// newly enqueued callbacks (turn1 terminal + turn2 turn.started) queue
			// strictly in enqueue order!
			rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hold"}}}}`, h.acpSessionID)))
			select {
			case <-deltaEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for turn1 delta callback")
			}

			// Deliver turn1's terminal reply -> prompt worker clears h.activeTurnID
			// AND enqueues turn1's terminal emit atomically under h.mu!
			rpc.handleLine([]byte(fmt.Sprintf(tc.replyFmt, string(p1.ID))))

			// Immediately race direct StartTurn(turn2) until turn1 releases the slot
			// (while h.emitter is STILL stalled on turn1's delta!).
			deadline := time.Now().Add(2 * time.Second)
			for {
				_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn2", Prompt: "t2"})
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					close(releaseDelta)
					t.Fatalf("concurrent StartTurn(turn2) never admitted: %v", err)
				}
				time.Sleep(1 * time.Millisecond)
			}
			var p2Frame []byte
			select {
			case p2Frame = <-rpc.outCh:
				rpc.returnSendSlot()
			case <-time.After(2 * time.Second):
				close(releaseDelta)
				t.Fatal("timed out waiting for turn2 session/prompt")
			}
			var p2 struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(p2Frame, &p2)

			// Unblock turn1's delta, then complete turn2 and verify strict FIFO order!
			close(releaseDelta)
			rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, string(p2.ID))))

			select {
			case <-turn2Done:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for turn2.completed")
			}
			_ = h.Close(context.Background())

			mu.Lock()
			got := append([]string(nil), order...)
			mu.Unlock()
			want := []string{
				"turn1:turn.started",
				"turn1:message.delta",
				tc.wantTerminal,
				"turn2:turn.started",
				"turn2:turn.completed",
			}
			if len(got) != len(want) {
				t.Fatalf("ACP concurrent StartTurn order = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("order[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
				}
			}
		})
	}
}

func TestACPRound28Hardening(t *testing.T) {
	// Item 1: Synchronously calling successor StartTurn inside a prior turn's
	// terminal Emit callback when the transport exits right after session/prompt
	// enqueue MUST NOT deadlock on h.emitter AND must preserve strict order:
	// turn1:turn.started -> turn1:turn.completed -> turn2:turn.failed -> transport_closed!
	t.Run("successor_StartTurn_inside_terminal_emit_post_enqueue_exit_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		var mu sync.Mutex
		var order []string
		start2Done := make(chan error, 1)
		goneCh := make(chan struct{}, 1)
		var triggerExitOnNextStart atomic.Bool

		var h *acpSessionHandle
		h = &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r28_acp_succ_exit",
			acpSessionID:    "acp_r28_succ_exit",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			afterPromptEnqueue: func() {
				if triggerExitOnNextStart.CompareAndSwap(true, false) {
					exitEntered := make(chan struct{})
					h.onExitEntered = func() { close(exitEntered) }
					go h.handleProcessExit(errTransportClosed)
					<-exitEntered
				}
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					order = append(order, ev.TurnID+":"+string(ev.Type))
					mu.Unlock()
					if ev.TurnID == "turn1" && ev.Type == EventTurnCompleted {
						triggerExitOnNextStart.Store(true)
						_, err := h.StartTurn(context.Background(), TurnStartRequest{
							TurnID: "turn2",
							Prompt: "successor hitting post-enqueue exit",
						})
						start2Done <- err
					}
				},
			},
		}
		h.OnTransportClosed(func() {
			mu.Lock()
			order = append(order, "transport_closed")
			mu.Unlock()
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})

		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 8),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn1", Prompt: "t1"}); err != nil {
			t.Fatalf("StartTurn(turn1): %v", err)
		}
		var p1Frame []byte
		select {
		case p1Frame = <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn1 session/prompt")
		}
		var p1 struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(p1Frame, &p1)

		// Complete turn1 -> its Emit callback synchronously starts turn2 which hits post-enqueue exit!
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, string(p1.ID))))

		select {
		case err := <-start2Done:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("successor StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: ACP successor StartTurn inside terminal Emit hitting post-enqueue exit did not return")
		}
		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		want := []string{"turn1:turn.started", "turn1:turn.completed", "turn2:turn.failed", "transport_closed"}
		if len(got) != len(want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("order[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
			}
		}
	})

	// Item 2: Cross-chunk streamRedactor MUST run strictly BEFORE
	// EnqueueStreaming admission in ACP so dropping chunk 2 of a split secret
	// under backpressure NEVER leaks the withheld secret prefix on turn flush!
	t.Run("split_secret_dropped_chunk_never_leaks_prefix_on_flush", func(t *testing.T) {
		const secret = "chmp_ACP_SPLIT_SECRET_123456"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})
		completedCh := make(chan struct{}, 1)

		var mu sync.Mutex
		var emitted []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_r28_acp_redact",
			acpSessionID:    "acp_r28_redact",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			emitter: orderedEventEmitter{
				maxStreamingItems: 2,
				maxStreamingBytes: 512,
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta && strings.Contains(string(ev.Payload), "gate_hold") {
						close(gateEntered)
						<-releaseGate
					}
					mu.Lock()
					emitted = append(emitted, ev)
					mu.Unlock()
					if ev.Type == EventTurnCompleted {
						select {
						case completedCh <- struct{}{}:
						default:
						}
					}
				},
			},
		}

		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 8),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(secret),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_redact", Prompt: "split"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		var pFrame []byte
		select {
		case pFrame = <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session/prompt")
		}
		var p struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(pFrame, &p)

		// 1. Stall emitter on a delta chunk (strictly after turn.started closed startedCh).
		h.handleNotificationWithSeq(1, "session/update", json.RawMessage(
			`{"sessionId":"acp_r28_redact","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"gate_hold "}}}`,
		))
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for gate_hold delta")
		}

		// 2. Fill slot 1/2 of streaming queue BEFORE the split secret!
		h.handleNotificationWithSeq(2, "session/update", json.RawMessage(
			`{"sessionId":"acp_r28_redact","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pad1 "}}}`,
		))
		// 3. Chunk 1 with secret prefix -> emits "before " (fills slot 2/2) and withholds "chmp_ACP_"!
		h.handleNotificationWithSeq(3, "session/update", json.RawMessage(
			`{"sessionId":"acp_r28_redact","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before chmp_ACP_"}}}`,
		))
		// 4. Chunk 2 completes the secret while streaming queue is FULL (2/2)!
		//    Redacted BEFORE EnqueueStreaming drops it so withheld prefix never leaks!
		h.handleNotificationWithSeq(4, "session/update", json.RawMessage(
			`{"sessionId":"acp_r28_redact","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"SPLIT_SECRET_123456 after"}}}`,
		))
		// 5. Complete turn -> flushes h.streams and enqueues EventTurnCompleted.
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, string(p.ID))))

		close(releaseGate)
		select {
		case <-completedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for EventTurnCompleted")
		}
		_ = h.Close(context.Background())

		h.emitter.mu.Lock()
		dropped := h.emitter.droppedStreaming
		h.emitter.mu.Unlock()
		if dropped == 0 {
			t.Fatal("expected streaming backpressure drop to occur in ACP test")
		}

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range emitted {
			raw := string(ev.Payload)
			if strings.Contains(raw, "chmp_ACP") || strings.Contains(raw, "SPLIT_SECRET") {
				t.Fatalf("ACP leaked secret prefix or fragment after backpressure drop: %s", raw)
			}
		}
	})

	// Item 4: Admitted ACP tool.started / tool.completed pairs (<= 256/turn)
	// MUST flow via EnqueueCritical so streaming floods NEVER drop them, while
	// tools beyond 256 per turn are cleanly dropped on both start and completion!
	t.Run("admitted_tool_lifecycle_preserved_under_streaming_flood_and_capped_at_256", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})

		var mu sync.Mutex
		startedIDs := make(map[string]int)
		completedIDs := make(map[string]int)

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r28_acp_tools",
			acpSessionID:    "acp_r28_tools",
			activeTurnID:    "turn_tools",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			emitter: orderedEventEmitter{
				maxStreamingItems: 2,
				maxStreamingBytes: 512,
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta && strings.Contains(string(ev.Payload), "gate_hold") {
						close(gateEntered)
						<-releaseGate
						return
					}
					var p struct {
						ToolCallID string `json:"toolCallId"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					mu.Lock()
					if ev.Type == EventToolStarted {
						startedIDs[p.ToolCallID]++
					} else if ev.Type == EventToolCompleted {
						completedIDs[p.ToolCallID]++
					}
					mu.Unlock()
				},
			},
		}

		// Stall emitter and saturate streaming cap with delta floods!
		h.handleNotificationWithSeq(1, "session/update", json.RawMessage(
			`{"sessionId":"acp_r28_tools","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"gate_hold"}}}`,
		))
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ACP gate_hold")
		}
		for i := 0; i < 10; i++ {
			h.handleNotificationWithSeq(uint64(10+i), "session/update", json.RawMessage(
				`{"sessionId":"acp_r28_tools","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"flood_chunk"}}}`,
			))
		}

		seq := uint64(100)
		for i := 0; i < maxAdmittedToolLifecyclePerTurn+5; i++ {
			tid := fmt.Sprintf("tc_%03d", i)
			startJSON := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r28_tools","update":{"sessionUpdate":"tool_call","toolCallId":%q,"title":"Run","kind":"execute"}}`, tid,
			))
			doneJSON := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r28_tools","update":{"sessionUpdate":"tool_call_update","toolCallId":%q,"status":"completed"}}`, tid,
			))
			h.handleNotificationWithSeq(seq, "session/update", startJSON)
			seq++
			h.handleNotificationWithSeq(seq, "session/update", doneJSON)
			seq++
		}

		close(releaseGate)
		h.emitter.WaitDrained()

		mu.Lock()
		defer mu.Unlock()
		if len(startedIDs) != maxAdmittedToolLifecyclePerTurn || len(completedIDs) != maxAdmittedToolLifecyclePerTurn {
			t.Fatalf("ACP got started=%d completed=%d, want %d/%d",
				len(startedIDs), len(completedIDs), maxAdmittedToolLifecyclePerTurn, maxAdmittedToolLifecyclePerTurn)
		}
		for i := maxAdmittedToolLifecyclePerTurn; i < maxAdmittedToolLifecyclePerTurn+5; i++ {
			tid := fmt.Sprintf("tc_%03d", i)
			if startedIDs[tid] != 0 || completedIDs[tid] != 0 {
				t.Fatalf("ACP tool %s past 256 cap was not dropped (started=%d completed=%d)", tid, startedIDs[tid], completedIDs[tid])
			}
		}
	})
}

func TestACPRound29Hardening(t *testing.T) {
	// Item 1: Multi-MB toolCallId / name / title / kind / summary MUST be
	// strictly bounded BEFORE EnqueueCritical / EnqueueStreaming with a stable
	// deterministic correlation toolCallId identical across start/progress/complete
	// and never replaced as oversized by EventHub!
	t.Run("oversized_tool_lifecycle_fields_bounded_with_stable_correlation_id", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		hub := NewEventHub(32)
		var mu sync.Mutex
		var events []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r29_acp_bounds",
			acpSessionID:    "acp_r29_bounds",
			activeTurnID:    "turn_r29_b",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					pub, ok := hub.Publish(ev)
					if !ok {
						return
					}
					mu.Lock()
					events = append(events, pub)
					mu.Unlock()
				},
			},
		}

		bigID := "acp_huge_id_" + strings.Repeat("A", 2*1024*1024)
		bigName := "acp_huge_name_" + strings.Repeat("N", 2*1024*1024)
		bigTitle := "acp_huge_title_" + strings.Repeat("T", 2*1024*1024)
		bigKind := "acp_huge_kind_" + strings.Repeat("K", 2*1024*1024)

		startJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r29_bounds",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    bigID,
				"name":          bigName,
				"title":         bigTitle,
				"kind":          bigKind,
			},
		})
		progJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r29_bounds",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    bigID,
				"title":         bigTitle,
				"status":        "in_progress",
			},
		})
		doneJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r29_bounds",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    bigID,
				"name":          bigName,
				"status":        "completed",
			},
		})

		h.handleNotification("session/update", startJSON)
		h.handleNotification("session/update", progJSON)
		h.handleNotification("session/update", doneJSON)

		mu.Lock()
		defer mu.Unlock()
		if len(events) != 3 {
			t.Fatalf("expected 3 ACP tool events (start, progress, complete), got %d", len(events))
		}
		var startID, progID, doneID string
		for _, ev := range events {
			if len(ev.Payload) > 4096 {
				t.Fatalf("ACP event %s payload not bounded: len=%d", ev.Type, len(ev.Payload))
			}
			if strings.Contains(string(ev.Payload), `"truncated":true`) {
				t.Fatalf("EventHub replaced ACP event %s payload as oversized: %s", ev.Type, string(ev.Payload))
			}
			var p struct {
				ToolCallID string `json:"toolCallId"`
				Name       string `json:"name"`
				Title      string `json:"title"`
				Kind       string `json:"kind"`
				Message    string `json:"message"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatalf("unmarshal ACP %s payload: %v", ev.Type, err)
			}
			if !strings.HasPrefix(p.ToolCallID, toolCallIDHashPrefix) || len(p.ToolCallID) != len(toolCallIDHashPrefix)+64 {
				t.Fatalf("ACP event %s toolCallId = %q (len=%d), want %d-byte %s<64hex>", ev.Type, p.ToolCallID, len(p.ToolCallID), len(toolCallIDHashPrefix)+64, toolCallIDHashPrefix)
			}
			if len(p.Name) > maxToolLifecycleNameBytes || len(p.Title) > maxToolLifecycleTitleBytes || len(p.Kind) > maxToolLifecycleKindBytes || len(p.Message) > maxToolLifecycleSummaryBytes {
				t.Fatalf("ACP event %s field exceeded byte cap: name=%d title=%d kind=%d msg=%d",
					ev.Type, len(p.Name), len(p.Title), len(p.Kind), len(p.Message))
			}
			switch ev.Type {
			case EventToolStarted:
				startID = p.ToolCallID
			case EventToolProgress:
				progID = p.ToolCallID
			case EventToolCompleted:
				doneID = p.ToolCallID
			}
		}
		if startID == "" || startID != progID || startID != doneID {
			t.Fatalf("ACP correlation toolCallId mismatch: start=%q prog=%q done=%q", startID, progID, doneID)
		}
	})

	// Item 2: Interleaving a plan update between two chunks of a split secret on
	// agent_thought_chunk MUST NOT release the withheld secret prefix!
	t.Run("interleaved_plan_and_thought_streams_do_not_leak_split_secret", func(t *testing.T) {
		const secret = "chmp_ACP_THOUGHT_SECRET_777"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var mu sync.Mutex
		var reasoningChunks []string

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_r29_acp_reason",
			acpSessionID:    "acp_r29_reason",
			activeTurnID:    "turn_reason",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventReasoningDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						mu.Lock()
						reasoningChunks = append(reasoningChunks, p.Delta)
						mu.Unlock()
					}
				},
			},
		}

		// Chunk 1 on agent_thought_chunk holds "chmp_ACP_".
		h.handleNotification("session/update", json.RawMessage(
			`{"sessionId":"acp_r29_reason","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"step1 chmp_ACP_"}}}`,
		))
		// Interleaved plan update MUST use separate stream key "reasoning_plan"!
		h.handleNotification("session/update", json.RawMessage(
			`{"sessionId":"acp_r29_reason","update":{"sessionUpdate":"plan","entries":[{"content":"Inspect tables","status":"in_progress"}]}}`,
		))
		// Chunk 2 on agent_thought_chunk completes the secret and MUST be fully redacted!
		h.handleNotification("session/update", json.RawMessage(
			`{"sessionId":"acp_r29_reason","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"THOUGHT_SECRET_777 step2"}}}`,
		))
		h.mu.Lock()
		h.flushStreamsLocked("turn_reason")
		h.mu.Unlock()
		h.emitter.WaitDrained()

		mu.Lock()
		joined := strings.Join(reasoningChunks, "|")
		mu.Unlock()
		if strings.Contains(joined, "chmp_ACP") || strings.Contains(joined, "THOUGHT_SECRET") {
			t.Fatalf("interleaved plan update leaked split thought secret: %q", joined)
		}
		if !strings.Contains(joined, "Plan: Inspect tables") || !strings.Contains(joined, "[REDACTED]") {
			t.Fatalf("expected plan and redacted marker in ACP reasoning output, got %q", joined)
		}
	})

	// Item 4: Approval-reply enqueue failure retirement MUST flush ordinary
	// trailing non-secret prefix text held by h.streams BEFORE resetting h.streams
	// and BEFORE emitting EventTurnFailed!
	t.Run("approval_reply_retirement_flushes_buffered_non_secret_prefix_before_turn_failed", func(t *testing.T) {
		const secret = "chmp_FULL_SECRET_TOKEN"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		rpcCtx, rpcCancel := context.WithCancel(context.Background())
		defer rpcCancel()

		var mu sync.Mutex
		var order []string
		goneCh := make(chan struct{}, 1)

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_r29_acp_flush_ret",
			acpSessionID:    "acp_r29_flush_ret",
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					if ev.Type == EventMessageDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						order = append(order, "delta:"+p.Delta)
					} else {
						order = append(order, string(ev.Type))
					}
					mu.Unlock()
				},
			},
		}
		h.OnTransportClosed(func() {
			mu.Lock()
			order = append(order, "transport_closed")
			mu.Unlock()
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})

		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 4),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         rpcCtx,
			clientCancel:      rpcCancel,
			redactor:          newSecretRedactor(secret),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest:         h.handleServerRequest,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_flush", Prompt: "flush on retire"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		select {
		case <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session/prompt")
		}

		// Stream ordinary trailing text matching a proper prefix of `secret` ("chmp_FU") -> held in h.streams!
		h.handleNotification("session/update", json.RawMessage(
			`{"sessionId":"acp_r29_flush_ret","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"tail chmp_FU"}}}`,
		))

		// Trigger approval-reply enqueue failure retirement -> MUST flush "chmp_FU" BEFORE turn.failed!
		cancels, rpcToClose, notifyGone := h.beginReplyEnqueueFailureRetirement("turn_flush")
		h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, notifyGone)

		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		want := []string{"turn.started", "delta:tail ", "delta:chmp_FU", "turn.failed", "transport_closed"}
		if len(got) != len(want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("order[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
			}
		}
	})

	// Item 5: A discarded Turn 1 tool_call update (captured turnGen=1, delayed
	// past Turn 2 handoff) MUST NOT read or write Turn 2's h.toolNames cache!
	t.Run("discarded_turn1_tool_update_does_not_pollute_turn2_toolNames", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		outerPaused := make(chan struct{})
		releaseOuter := make(chan struct{})
		var pauseOnce sync.Once

		var mu sync.Mutex
		var turn2ToolNames []string

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r29_acp_tn",
			acpSessionID:    "acp_r29_tn",
			activeTurnID:    "turn_1",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			beforeOuterUpdateDecode: func() {
				pauseOnce.Do(func() {
					close(outerPaused)
					<-releaseOuter
				})
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.TurnID == "turn_2" && (ev.Type == EventToolStarted || ev.Type == EventToolCompleted) {
						var p struct {
							Name string `json:"name"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						mu.Lock()
						turn2ToolNames = append(turn2ToolNames, p.Name)
						mu.Unlock()
					}
				},
			},
		}

		// Launch Turn 1 tool_call update; it captures turnGen=1 and pauses in beforeOuterUpdateDecode.
		t1Done := make(chan struct{})
		go func() {
			defer close(t1Done)
			h.handleNotificationWithSeq(1, "session/update", json.RawMessage(
				`{"sessionId":"acp_r29_tn","update":{"sessionUpdate":"tool_call","toolCallId":"tc_shared","title":"STALE_TURN1_TITLE","kind":"execute"}}`,
			))
		}()
		select {
		case <-outerPaused:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Turn 1 update to pause")
		}

		// Hand off cleanly to Turn 2 (turnGen=2, fresh h.toolNames).
		h.mu.Lock()
		h.activeTurnID = "turn_2"
		h.turnGen = 2
		h.resetTurnTrackingLocked()
		h.mu.Unlock()

		// Release discarded Turn 1 update -> MUST NOT seed Turn 2's h.toolNames["tc_shared"]!
		close(releaseOuter)
		select {
		case <-t1Done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for discarded Turn 1 update to return")
		}

		h.mu.Lock()
		polluted := h.lookupToolNameLocked("tc_shared")
		h.mu.Unlock()
		if polluted != "" {
			t.Fatalf("discarded Turn 1 update polluted Turn 2 h.toolNames[tc_shared] = %q, want empty", polluted)
		}

		// Deliver Turn 2 tool_call_update for tc_shared with NO title/name -> must NOT emit STALE_TURN1_TITLE!
		h.handleNotification("session/update", json.RawMessage(
			`{"sessionId":"acp_r29_tn","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_shared","status":"completed"}}`,
		))
		mu.Lock()
		defer mu.Unlock()
		if len(turn2ToolNames) != 1 || turn2ToolNames[0] == "STALE_TURN1_TITLE" || turn2ToolNames[0] != "tool" {
			t.Fatalf("Turn 2 tool names = %v, want [tool] (never STALE_TURN1_TITLE)", turn2ToolNames)
		}
	})
}

func TestACPRound30Hardening(t *testing.T) {
	// Item 3: Under a saturated streaming queue, ACP flushStreamsLocked MUST
	// emit bounded terminal stream-redactor tails via emitCritical strictly
	// BEFORE turn.completed (normal completion) AND turn.failed (retirement).
	t.Run("flush_streams_uses_critical_queue_under_saturated_streaming_queue", func(t *testing.T) {
		const secret = "chmp_ACP_TAIL_SECRET_999"

		for _, mode := range []string{"normal_completion", "reply_enqueue_retirement"} {
			t.Run(mode, func(t *testing.T) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				defer sessionCancel()
				rpcCtx, rpcCancel := context.WithCancel(context.Background())
				defer rpcCancel()

				gateEntered := make(chan struct{})
				releaseGate := make(chan struct{})
				var gateOnce sync.Once
				terminalSeen := make(chan struct{}, 1)
				goneCh := make(chan struct{}, 1)

				var mu sync.Mutex
				var events []BridgeEvent

				h := &acpSessionHandle{
					redactor:        newSecretRedactor(secret),
					sessionID:       "sess_r30_acp_flush_" + mode,
					acpSessionID:    "acp_r30_flush",
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					toolNames:       make(map[[32]byte]string),
					toolCalls:       make(map[string]acpTrackedToolCall),
					outboundSem:     make(chan struct{}, 1),
					emitter: orderedEventEmitter{
						maxStreamingItems: 2,
					},
					callbacks: CallbackFuncs{
						EmitFunc: func(ev BridgeEvent) {
							if ev.Type == EventMessageDelta && strings.Contains(string(ev.Payload), "gate_hold") {
								gateOnce.Do(func() {
									close(gateEntered)
									<-releaseGate
								})
							}
							mu.Lock()
							events = append(events, ev)
							mu.Unlock()
							if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
								select {
								case terminalSeen <- struct{}{}:
								default:
								}
							}
						},
					},
				}
				h.OnTransportClosed(func() {
					select {
					case goneCh <- struct{}{}:
					default:
					}
				})

				rpc := &stdioRPCClient{
					outCh:             make(chan []byte, 4),
					closingCh:         make(chan struct{}),
					writerDone:        make(chan struct{}),
					done:              make(chan struct{}),
					clientCtx:         rpcCtx,
					clientCancel:      rpcCancel,
					redactor:          newSecretRedactor(secret),
					pending:           make(map[string]chan rpcCallResult),
					reqSem:            make(chan struct{}, 2),
					onNotificationSeq: h.handleNotificationWithSeq,
					onRequestPrepare:  h.prepareServerRequest,
					onRequest:         h.handleServerRequest,
					onExit:            h.handleProcessExit,
				}
				rpc.initSendSlots()
				h.rpc = rpc

				if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r30", Prompt: "go"}); err != nil {
					t.Fatalf("StartTurn: %v", err)
				}
				var promptReq struct {
					ID json.RawMessage `json:"id"`
				}
				select {
				case frame := <-rpc.outCh:
					rpc.returnSendSlot()
					_ = json.Unmarshal(frame, &promptReq)
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for session/prompt")
				}

				// 1. Block emitter worker on gate_hold (use handleNotificationWithSeq
				//    just like readLoop so calls do not synchronously WaitDrained).
				h.handleNotificationWithSeq(1, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"gate_hold "}}}`,
				))
				select {
				case <-gateEntered:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for emitter worker to enter gate_hold")
				}

				// 2. Saturate streaming queue (cap=2) and verify a 3rd streaming delta is dropped.
				h.handleNotificationWithSeq(2, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pad1 "}}}`,
				))
				h.handleNotificationWithSeq(3, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pad2 "}}}`,
				))
				h.handleNotificationWithSeq(4, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"dropped "}}}`,
				))
				h.emitter.mu.Lock()
				dropped := h.emitter.droppedStreaming
				h.emitter.mu.Unlock()
				if dropped == 0 {
					close(releaseGate)
					t.Fatal("expected streaming queue saturation to drop 3rd streaming delta")
				}

				// 3. Feed proper-prefix trailing text withheld inside h.streams for BOTH
				//    agent_thought_chunk and agent_message_chunk while streaming queue is full.
				h.handleNotificationWithSeq(5, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"chmp_ACP"}}}`,
				))
				h.handleNotificationWithSeq(6, "session/update", json.RawMessage(
					`{"sessionId":"acp_r30_flush","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"chmp_ACP_TAIL"}}}`,
				))

				// 4. Trigger terminalization while streaming queue is saturated!
				wantTerminal := EventTurnCompleted
				if mode == "normal_completion" {
					respLine, _ := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"id":      promptReq.ID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
					rpc.handleLine(respLine)
				} else {
					wantTerminal = EventTurnFailed
					cancels, rpcToClose, notifyGone := h.beginReplyEnqueueFailureRetirement("turn_r30")
					h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, notifyGone)
				}

				// Wait briefly for terminalization to enqueue flush + terminal event, then release gate.
				// Note: for retirement, flushStreamsLocked already ran synchronously before beginReplyEnqueueFailureRetirement returned;
				// for normal_completion, wait until h.activeTurnID clears so flush + turn.completed are already queued behind gate_hold!
				if mode == "normal_completion" {
					deadline := time.Now().Add(2 * time.Second)
					for {
						h.mu.Lock()
						doneTurn := h.activeTurnID == ""
						h.mu.Unlock()
						if doneTurn {
							break
						}
						if time.Now().After(deadline) {
							close(releaseGate)
							t.Fatal("timed out waiting for normal_completion to enqueue flush while gate held")
						}
						time.Sleep(1 * time.Millisecond)
					}
				}
				close(releaseGate)

				select {
				case <-terminalSeen:
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out waiting for %s", wantTerminal)
				}
				if mode == "reply_enqueue_retirement" {
					select {
					case <-goneCh:
					case <-time.After(3 * time.Second):
						t.Fatal("timed out waiting for OnTransportClosed")
					}
				} else {
					h.turnWG.Wait()
					h.emitter.WaitDrained()
				}

				mu.Lock()
				got := append([]BridgeEvent(nil), events...)
				mu.Unlock()

				reasonIdx, msgIdx, termIdx := -1, -1, -1
				for i, ev := range got {
					var p struct {
						Delta string `json:"delta"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					if ev.Type == EventReasoningDelta && p.Delta == "chmp_ACP" && ev.StreamSource == "reasoning_thought" {
						reasonIdx = i
					}
					if ev.Type == EventMessageDelta && p.Delta == "chmp_ACP_TAIL" && ev.StreamSource == "message" {
						msgIdx = i
					}
					if ev.Type == wantTerminal {
						termIdx = i
					}
				}
				if reasonIdx < 0 || msgIdx < 0 || termIdx < 0 {
					t.Fatalf("%s: missing critical flushed tails under saturated queue: reasonIdx=%d msgIdx=%d termIdx=%d (events=%+v)",
						mode, reasonIdx, msgIdx, termIdx, got)
				}
				if !(reasonIdx < termIdx && msgIdx < termIdx) {
					t.Fatalf("%s: flushed tails must precede %s: reasonIdx=%d msgIdx=%d termIdx=%d",
						mode, wantTerminal, reasonIdx, msgIdx, termIdx)
				}
			})
		}
	})

	// Item 4: ACP tool_call_update MUST restrict progress status fallback to
	// allowlisted safe statuses AND scrub every textual field strictly BEFORE
	// truncating (so secrets spanning the 1024B boundary in status/title/summary
	// can never leak or fragment).
	t.Run("tool_call_update_scrubs_before_truncating_and_allowlists_progress_status", func(t *testing.T) {
		const secret = "chmp_ACP_STATUS_SECRET_4321"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var mu sync.Mutex
		var events []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_r30_acp_status",
			acpSessionID:    "acp_r30_status",
			activeTurnID:    "turn_r30_s",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				},
			},
		}

		// 1. Secret spanning the 1024B boundary inside arbitrary status (no title/summary).
		boundaryStatus := strings.Repeat("s", maxToolLifecycleSummaryBytes-12) + secret + "_tail"
		updBadStatus, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_status",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_status_1",
				"status":        boundaryStatus,
			},
		})
		// 2. Allowlisted safe ACP progress status ("in_progress") with no title/summary.
		updSafeStatus, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_status",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_status_2",
				"status":        "in_progress",
			},
		})
		// 3. Secret spanning the 1024B boundary inside title (no summary).
		boundaryTitle := strings.Repeat("t", maxToolLifecycleSummaryBytes-12) + secret + "_tail"
		updBoundaryTitle, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_status",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_status_3",
				"title":         boundaryTitle,
				"status":        "running",
			},
		})
		// 4. Secret spanning truncation boundary inside content (summary).
		boundaryContent := strings.Repeat("c", 230) + secret + "_tail"
		updBoundaryContent, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_status",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_status_4",
				"status":        "running",
				"content": []map[string]any{
					{"type": "content", "content": map[string]any{"type": "text", "text": boundaryContent}},
				},
			},
		})

		h.handleNotification("session/update", updBadStatus)
		h.handleNotification("session/update", updSafeStatus)
		h.handleNotification("session/update", updBoundaryTitle)
		h.handleNotification("session/update", updBoundaryContent)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()
		if len(got) != 4 {
			t.Fatalf("expected 4 tool.progress events, got %d", len(got))
		}

		for i, ev := range got {
			raw := string(ev.Payload)
			if strings.Contains(raw, "chmp_ACP_STATUS") || strings.Contains(raw, "SECRET_4321") {
				t.Fatalf("event[%d] leaked secret or truncated fragment: %s", i, raw)
			}
		}

		var p0, p1 struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(got[0].Payload, &p0)
		_ = json.Unmarshal(got[1].Payload, &p1)
		if p0.Message != "" {
			t.Fatalf("non-allowlisted status echoed into tool.progress message: %q", p0.Message)
		}
		if p1.Message != "in_progress" {
			t.Fatalf("allowlisted status message = %q, want %q", p1.Message, "in_progress")
		}
	})

	// Item 5: ACP permission requests with oversized option labels (>4096B per
	// option, >32 KiB aggregate, >64 options, or multi-MB) MUST fail closed with
	// cancelled BEFORE calling RequestApproval (zero pending approvals registered).
	t.Run("oversized_permission_option_label_fails_closed_without_registering_approval", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		approvalCalls := 0
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r30_acp_opt",
			acpSessionID:    "acp_r30_opt",
			activeTurnID:    "turn_r30_opt",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					approvalCalls++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		reqCtx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r30_opt",
			turnGen: 1,
			active:  true,
		})

		makePerm := func(opts []map[string]any) json.RawMessage {
			raw, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r30_opt",
				"toolCall": map[string]any{
					"toolCallId": "tc_opt_1",
					"title":      "Run ls",
					"kind":       "execute",
					"rawInput":   map[string]any{"cmd": "ls"},
				},
				"options": opts,
			})
			return raw
		}

		// Case A: single option label > 4096 bytes.
		tooLongSingle := makePerm([]map[string]any{
			{"optionId": "allow_1", "name": strings.Repeat("A", maxACPPermissionOptionNameBytes+1), "kind": "allow_once"},
		})
		// Case B: aggregate option labels > 32 KiB (10 x 3500 bytes).
		aggOpts := make([]map[string]any, 0, 10)
		for i := 0; i < 10; i++ {
			aggOpts = append(aggOpts, map[string]any{
				"optionId": fmt.Sprintf("opt_agg_%d", i),
				"name":     strings.Repeat("B", 3500),
				"kind":     "allow_once",
			})
		}
		tooLongAgg := makePerm(aggOpts)
		// Case C: > 64 options.
		manyOpts := make([]map[string]any, 0, maxACPPermissionOptions+1)
		for i := 0; i < maxACPPermissionOptions+1; i++ {
			manyOpts = append(manyOpts, map[string]any{
				"optionId": fmt.Sprintf("opt_many_%d", i),
				"name":     "Allow",
				"kind":     "allow_once",
			})
		}
		tooMany := makePerm(manyOpts)
		// Case D: 2.5 MiB option label (fits inside 4 MiB RPC frame, exceeds 2 MiB SSE limit).
		hugeLabel := makePerm([]map[string]any{
			{"optionId": "allow_huge", "name": strings.Repeat("H", 2*1024*1024+512*1024), "kind": "allow_once"},
		})

		for name, raw := range map[string]json.RawMessage{
			"single_over_4k": tooLongSingle,
			"agg_over_32k":   tooLongAgg,
			"over_64_opts":   tooMany,
			"huge_2_5mb":     hugeLabel,
		} {
			res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", raw)
			if rpcErr != nil {
				t.Fatalf("%s: unexpected rpcErr: %+v", name, rpcErr)
			}
			out, _ := res.(map[string]any)["outcome"].(map[string]any)["outcome"].(string)
			if out != "cancelled" {
				t.Fatalf("%s: outcome = %q, want cancelled", name, out)
			}
		}
		if approvalCalls != 0 {
			t.Fatalf("oversized ACP permission options invoked RequestApproval %d times, want 0", approvalCalls)
		}
	})

	// Item 6 (& Item 1): Sparse completion for a 512-byte toolCallId MUST
	// preserve the exact tool name shown at tool.started (never falling back to
	// "tool") and carry the exact same injective correlated toolCallId!
	t.Run("sparse_completion_preserves_cached_tool_name_for_long_tool_call_id", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var mu sync.Mutex
		var events []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r30_acp_longname",
			acpSessionID:    "acp_r30_longname",
			activeTurnID:    "turn_r30_ln",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				},
			},
		}

		longID := "tc_long_" + strings.Repeat("L", 504)
		if len(longID) != 512 {
			t.Fatalf("setup bug: len(longID) = %d, want 512", len(longID))
		}
		startJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_longname",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    longID,
				"name":          "query_database",
			},
		})
		// Sparse completion carrying ONLY toolCallId + status (no name/title/kind).
		doneJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r30_longname",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    longID,
				"status":        "completed",
			},
		})

		h.handleNotification("session/update", startJSON)
		h.handleNotification("session/update", doneJSON)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()
		if len(got) != 2 || got[0].Type != EventToolStarted || got[1].Type != EventToolCompleted {
			t.Fatalf("expected [tool.started, tool.completed], got %+v", got)
		}
		var startP, doneP struct {
			ToolCallID string `json:"toolCallId"`
			Name       string `json:"name"`
			Status     string `json:"status"`
		}
		_ = json.Unmarshal(got[0].Payload, &startP)
		_ = json.Unmarshal(got[1].Payload, &doneP)
		wantCorr := correlateToolCallID(h.redactor, longID)
		if startP.ToolCallID != wantCorr || doneP.ToolCallID != wantCorr {
			t.Fatalf("correlated toolCallId mismatch: start=%q done=%q want=%q", startP.ToolCallID, doneP.ToolCallID, wantCorr)
		}
		if startP.Name != "query_database" || doneP.Name != "query_database" {
			t.Fatalf("sparse completion lost cached name for 512B ID: start=%q done=%q want=%q", startP.Name, doneP.Name, "query_database")
		}
	})
}

func TestACPRound31Hardening(t *testing.T) {
	// Item 1: Short secret-bearing toolCallId MUST be hashed into tool_sha256:
	// before leaving ACP across tool.started, tool.progress, and tool.completed,
	// staying completely disjoint from a literal "call-[REDACTED]" toolCallId.
	t.Run("secret_bearing_short_tool_id_hashed_disjoint_from_redacted_literal", func(t *testing.T) {
		const secret = "chmp_ACP_ID_SECRET_88"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var mu sync.Mutex
		var events []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(secret),
			sessionID:       "sess_r31_acp_id",
			acpSessionID:    "acp_r31_id",
			activeTurnID:    "turn_r31_id",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				},
			},
		}

		secretID := "call-" + secret
		literalID := "call-[REDACTED]"
		emitLifecycle := func(rawID string) {
			sJSON, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r31_id",
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    rawID,
					"name":          "query_database",
				},
			})
			pJSON, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r31_id",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    rawID,
					"status":        "in_progress",
				},
			})
			cJSON, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r31_id",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    rawID,
					"status":        "completed",
				},
			})
			h.handleNotification("session/update", sJSON)
			h.handleNotification("session/update", pJSON)
			h.handleNotification("session/update", cJSON)
		}

		emitLifecycle(secretID)
		emitLifecycle(literalID)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()
		if len(got) != 6 {
			t.Fatalf("expected 6 ACP lifecycle events, got %d", len(got))
		}
		wantSecretCorr := correlateToolCallID(h.redactor, secretID)
		if !strings.HasPrefix(wantSecretCorr, toolCallIDHashPrefix) {
			t.Fatalf("expected hashed correlation ID for secretID, got %q", wantSecretCorr)
		}
		for i, ev := range got {
			if strings.Contains(string(ev.Payload), secret) {
				t.Fatalf("ACP event[%d] (%s) leaked secret in adapter callback payload: %s", i, ev.Type, string(ev.Payload))
			}
			var p struct {
				ToolCallID string `json:"toolCallId"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if i < 3 {
				if p.ToolCallID != wantSecretCorr {
					t.Fatalf("ACP secret tool event[%d] (%s) toolCallId = %q, want %q", i, ev.Type, p.ToolCallID, wantSecretCorr)
				}
			} else {
				if p.ToolCallID != literalID || p.ToolCallID == wantSecretCorr {
					t.Fatalf("ACP literal tool event[%d] (%s) toolCallId = %q, want %q (disjoint from %q)", i, ev.Type, p.ToolCallID, literalID, wantSecretCorr)
				}
			}
		}
	})

	// Item 2: Unadmitted progress-only tool_call_update notifications MUST NOT
	// consume h.toolNames slots, so 300 progress-only updates cannot evict/block
	// a later admitted long-ID tool from preserving its name on sparse completion.
	t.Run("progress_only_updates_do_not_exhaust_toolNames_for_admitted_long_id_tool", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var mu sync.Mutex
		var lifecycleEvents []BridgeEvent

		h := &acpSessionHandle{
			redactor:        newSecretRedactor(),
			sessionID:       "sess_r31_acp_tn_admit",
			acpSessionID:    "acp_r31_tn_admit",
			activeTurnID:    "turn_r31_tn",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventToolStarted || ev.Type == EventToolCompleted {
						mu.Lock()
						lifecycleEvents = append(lifecycleEvents, ev)
						mu.Unlock()
					}
				},
			},
		}

		// Flood 300 progress-only tool_call_update frames with distinct unadmitted IDs.
		for i := 0; i < 300; i++ {
			progJSON, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r31_tn_admit",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    fmt.Sprintf("prog_only_%04d", i),
					"name":          fmt.Sprintf("noise_tool_%04d", i),
					"status":        "in_progress",
				},
			})
			h.handleNotificationWithSeq(uint64(i+1), "session/update", progJSON)
		}

		h.mu.Lock()
		cachedAfterFlood := len(h.toolNames)
		h.mu.Unlock()
		if cachedAfterFlood != 0 {
			t.Fatalf("unadmitted progress-only updates populated %d h.toolNames entries, want 0", cachedAfterFlood)
		}

		// Now start a real tool_call with a 512-byte ID + name "query_database",
		// followed by a sparse tool_call_update completion -> MUST preserve "query_database"!
		longID := "tc_admitted_" + strings.Repeat("Q", 500)
		startJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r31_tn_admit",
			"update": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    longID,
				"name":          "query_database",
			},
		})
		doneJSON, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r31_tn_admit",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    longID,
				"status":        "completed",
			},
		})
		h.handleNotification("session/update", startJSON)
		h.handleNotification("session/update", doneJSON)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), lifecycleEvents...)
		mu.Unlock()
		if len(got) != 2 || got[0].Type != EventToolStarted || got[1].Type != EventToolCompleted {
			t.Fatalf("expected [tool.started, tool.completed], got %+v", got)
		}
		var startP, doneP struct {
			ToolCallID string `json:"toolCallId"`
			Name       string `json:"name"`
		}
		_ = json.Unmarshal(got[0].Payload, &startP)
		_ = json.Unmarshal(got[1].Payload, &doneP)
		if startP.Name != "query_database" || doneP.Name != "query_database" || startP.ToolCallID != doneP.ToolCallID {
			t.Fatalf("sparse completion after progress flood: start=%+v done=%+v, want query_database with matching ID", startP, doneP)
		}
	})

	// Item 5: ACP 32 KiB aggregate option-name cap MUST enforce BOTH raw and
	// scrubbed totals so raw option labels > 32 KiB fail closed even when
	// redaction shrinks the scrubbed total below 32 KiB.
	t.Run("raw_aggregate_option_labels_over_32k_fail_closed_even_if_redaction_shrinks", func(t *testing.T) {
		longSecret := "chmp_" + strings.Repeat("S", 195) // 200 bytes -> shrinks to "[REDACTED]" (10 bytes)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		approvalCalls := 0
		h := &acpSessionHandle{
			redactor:        newSecretRedactor(longSecret),
			sessionID:       "sess_r31_acp_rawopt",
			acpSessionID:    "acp_r31_rawopt",
			activeTurnID:    "turn_r31_rawopt",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			approvalCancels: make(map[uint64]context.CancelFunc),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			outboundSem:     make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					approvalCalls++
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}

		// 10 options x 3600 raw bytes (18 copies of 200B secret) = 36,000 raw bytes (> 32 KiB),
		// while each scrubbed label is only 180 bytes (1,800 scrubbed bytes total << 32 KiB).
		opts := make([]map[string]any, 0, 10)
		label := strings.Repeat(longSecret, 18) // 3600B <= 4096B per-option cap
		for i := 0; i < 10; i++ {
			opts = append(opts, map[string]any{
				"optionId": fmt.Sprintf("opt_raw_%d", i),
				"name":     label,
				"kind":     "allow_once",
			})
		}
		rawPerm, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r31_rawopt",
			"toolCall": map[string]any{
				"toolCallId": "tc_rawopt_1",
				"title":      "Run ls",
				"kind":       "execute",
				"rawInput":   map[string]any{"cmd": "ls"},
			},
			"options": opts,
		})
		reqCtx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r31_rawopt",
			turnGen: 1,
			active:  true,
		})

		res, rpcErr := h.handleServerRequest(reqCtx, "session/request_permission", rawPerm)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		out, _ := res.(map[string]any)["outcome"].(map[string]any)["outcome"].(string)
		if out != "cancelled" {
			t.Fatalf("outcome = %q, want cancelled when raw aggregate option labels > 32 KiB", out)
		}
		if approvalCalls != 0 {
			t.Fatalf("RequestApproval called %d times, want 0", approvalCalls)
		}
	})
}

func TestACPRound33NullRequestIDPreservesActivePrompt(t *testing.T) {
	// Round-33 Item 5: An incoming ACP v1 request with explicit "id": null
	// (both unsupported methods -> -32601 AND session/request_permission) MUST
	// echo "id": null in its reply without tearing down an active session/prompt!
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()
	rpcCtx, rpcCancel := context.WithCancel(context.Background())
	defer rpcCancel()

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	completedCh := make(chan struct{}, 1)
	var approvalCalls atomic.Int32

	h := &acpSessionHandle{
		redactor:        newSecretRedactor(),
		sessionID:       "sess_r33_acp_null_id",
		acpSessionID:    "acp_r33_null_id",
		sessionCtx:      sessionCtx,
		sessionCancel:   sessionCancel,
		approvalCancels: make(map[uint64]context.CancelFunc),
		toolNames:       make(map[[32]byte]string),
		toolCalls:       make(map[string]acpTrackedToolCall),
		outboundSem:     make(chan struct{}, 1),
		callbacks: CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted {
					select {
					case completedCh <- struct{}{}:
					default:
					}
				}
			},
			RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
				approvalCalls.Add(1)
				return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
			},
		},
	}

	rpc := &stdioRPCClient{
		stdin:             pw,
		writeCh:           make(chan rpcWriteFrame, 8),
		closingCh:         make(chan struct{}),
		writerDone:        make(chan struct{}),
		done:              make(chan struct{}),
		clientCtx:         rpcCtx,
		clientCancel:      rpcCancel,
		redactor:          newSecretRedactor(),
		pending:           make(map[string]chan rpcCallResult),
		inFlightReqIDs:    make(map[string]*inFlightReqEntry),
		reqSem:            make(chan struct{}, 4),
		onNotificationSeq: h.handleNotificationWithSeq,
		onRequestPrepare:  h.prepareServerRequest,
		onRequest:         h.handleServerRequest,
		onExit:            h.handleProcessExit,
	}
	rpc.initSendSlots()
	rpc.writerWG.Add(1)
	go rpc.writeLoop()
	h.rpc = rpc
	defer func() { _ = h.Close(context.Background()) }()

	br := bufio.NewReader(pr)

	// 1. Start active ACP turn (leaves session/prompt pending in rpc.pending).
	if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_r33_null", Prompt: "run"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	promptLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read session/prompt: %v", err)
	}
	var promptFrame struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal([]byte(promptLine), &promptFrame)

	// 2. Incoming unknown ACP method with explicit "id": null -> replies -32601
	//    with "id": null and keeps the active session/prompt alive!
	if fatal := rpc.handleLine([]byte(`{"jsonrpc":"2.0","id":null,"method":"acp/unknown_ext","params":{}}`)); fatal {
		t.Fatalf("unknown id:null ACP request killed transport (TransportErr=%v)", rpc.TransportErr())
	}
	errReplyLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read -32601 id:null reply: %v", err)
	}
	var errResp struct {
		ID    json.RawMessage `json:"id"`
		Error *rpcError       `json:"error"`
	}
	if err := json.Unmarshal([]byte(errReplyLine), &errResp); err != nil {
		t.Fatalf("unmarshal -32601 reply (%q): %v", errReplyLine, err)
	}
	if string(bytes.TrimSpace(errResp.ID)) != "null" || errResp.Error == nil || errResp.Error.Code != -32601 {
		t.Fatalf("unexpected -32601 reply for id:null: %s", errReplyLine)
	}

	// 3. Incoming session/request_permission with explicit "id": null -> prompts
	//    RequestApproval and echoes "id": null with outcome="selected"!
	permLine := []byte(`{"jsonrpc":"2.0","id":null,"method":"session/request_permission","params":{"sessionId":"acp_r33_null_id","toolCall":{"toolCallId":"tc_null_1","title":"Run ls","kind":"execute","rawInput":{"cmd":"ls"}},"options":[{"optionId":"raw_allow","name":"Allow once","kind":"allow_once"}]}}`)
	if fatal := rpc.handleLine(permLine); fatal {
		t.Fatalf("id:null session/request_permission killed transport (TransportErr=%v)", rpc.TransportErr())
	}
	permReplyLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read permission id:null reply: %v", err)
	}
	var permResp struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(permReplyLine), &permResp); err != nil {
		t.Fatalf("unmarshal permission reply (%q): %v", permReplyLine, err)
	}
	if string(bytes.TrimSpace(permResp.ID)) != "null" || permResp.Result.Outcome.Outcome != "selected" || permResp.Result.Outcome.OptionID != "raw_allow" {
		t.Fatalf("unexpected permission reply for id:null: %s", permReplyLine)
	}
	if approvalCalls.Load() != 1 {
		t.Fatalf("approvalCalls = %d, want 1", approvalCalls.Load())
	}

	// 4. Active session/prompt MUST still complete normally with EventTurnCompleted!
	promptDone, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      promptFrame.ID,
		"result":  map[string]any{"stopReason": "end_turn"},
	})
	if fatal := rpc.handleLine(promptDone); fatal {
		t.Fatalf("session/prompt completion unexpectedly fatal")
	}
	select {
	case <-completedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for EventTurnCompleted after id:null requests")
	}
}

func TestACPRound35StrictLocationValidation(t *testing.T) {
	// Round-35 Item 3: ACP v1 locations MUST require an absolute path (POSIX,
	// Windows drive letter, or UNC) and an optional unquoted integer line in
	// [1, math.MaxUint32]. Relative paths, quoted line numbers, 0, negative,
	// float, or > MaxUint32 values MUST fail closed on both direct
	// session/request_permission and prior session/update proposals.
	newTestACPHandle := func(onApproval func(ApprovalRequest)) *acpSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &acpSessionHandle{
			sessionID:       "sess_r35_loc",
			acpSessionID:    "acp_r35_loc",
			activeTurnID:    "turn_r35_loc",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			redactor:        newSecretRedactor(),
			approvalCancels: make(map[uint64]context.CancelFunc),
			outboundSem:     make(chan struct{}, 1),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					if onApproval != nil {
						onApproval(req)
					}
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
	}

	invalidCases := []struct {
		name      string
		locations string
	}{
		{name: "relative_path", locations: `[{"path":"foo/bar.go"}]`},
		{name: "dotdot_relative_path", locations: `[{"path":"../secret"}]`},
		{name: "dotslash_relative_path", locations: `[{"path":"./main.go"}]`},
		{name: "drive_relative_windows_path", locations: `[{"path":"C:relative.go"}]`},
		{name: "single_backslash_relative", locations: `[{"path":"\\relative\\a.go"}]`},
		{name: "incomplete_unc_host_only", locations: `[{"path":"\\\\server"}]`},
		{name: "incomplete_unc_empty_share", locations: `[{"path":"\\\\server\\"}]`},
		{name: "incomplete_unc_empty_slash_share", locations: `[{"path":"\\\\server/"}]`},
		{name: "unc_double_slash_host_only", locations: `[{"path":"//server"}]`},
		{name: "unc_double_slash_empty", locations: `[{"path":"//"}]`},
		{name: "unc_mixed_prefix_empty_share", locations: `[{"path":"\\/server/"}]`},
		{name: "unc_dotdot_subpath", locations: `[{"path":"\\\\server\\share\\a\\..\\b"}]`},
		{name: "unc_dot_subpath", locations: `[{"path":"\\\\server\\share\\."}]`},
		{name: "unc_empty_intermediate_sep", locations: `[{"path":"\\\\server\\\\share\\a.go"}]`},
		{name: "unc_empty_intermediate_subpath_sep", locations: `[{"path":"\\\\server\\share\\a//b.go"}]`},
		{name: "unc_control_char", locations: `[{"path":"\\\\server\\share\\\u0007a.go"}]`},
		{name: "leading_space_path", locations: `[{"path":" /workspace/main.go"}]`},
		{name: "quoted_line_string", locations: `[{"path":"/workspace/main.go","line":"10"}]`},
		{name: "line_zero", locations: `[{"path":"/workspace/main.go","line":0}]`},
		{name: "line_negative", locations: `[{"path":"/workspace/main.go","line":-1}]`},
		{name: "line_above_uint32", locations: `[{"path":"/workspace/main.go","line":4294967296}]`},
		{name: "line_float", locations: `[{"path":"/workspace/main.go","line":1.5}]`},
		{name: "line_exponent", locations: `[{"path":"/workspace/main.go","line":1e2}]`},
		{name: "line_bool", locations: `[{"path":"/workspace/main.go","line":true}]`},
		{name: "line_object", locations: `[{"path":"/workspace/main.go","line":{}}]`},
	}

	newReqCtx := func() context.Context {
		ctx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r35_loc",
			turnGen: 1,
			active:  true,
		})
		return context.WithValue(ctx, rpcRequestSeqKey{}, uint64(2))
	}

	for _, tc := range invalidCases {
		t.Run("reject_direct_"+tc.name, func(t *testing.T) {
			var prompted atomic.Int32
			h := newTestACPHandle(func(_ ApprovalRequest) { prompted.Add(1) })
			params := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r35_loc","toolCall":{"toolCallId":"tc_%s","title":"Edit file","locations":%s},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`,
				tc.name, tc.locations,
			))
			res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", params)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			if prompted.Load() != 0 {
				t.Fatalf("invalid location %s prompted user for approval; must fail closed", tc.locations)
			}
			b, _ := json.Marshal(res)
			if !strings.Contains(string(b), `"cancelled"`) {
				t.Fatalf("invalid location %s outcome = %s, want cancelled", tc.locations, string(b))
			}
		})

		t.Run("reject_via_tool_call_update_"+tc.name, func(t *testing.T) {
			var prompted atomic.Int32
			h := newTestACPHandle(func(_ ApprovalRequest) { prompted.Add(1) })
			update := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r35_loc","update":{"sessionUpdate":"tool_call","toolCallId":"tc_u_%s","title":"Edit file","locations":%s}}`,
				tc.name, tc.locations,
			))
			h.handleNotificationWithSeq(1, "session/update", update)
			params := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r35_loc","toolCall":{"toolCallId":"tc_u_%s"},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`,
				tc.name,
			))
			res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", params)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			if prompted.Load() != 0 {
				t.Fatalf("invalid prior location %s prompted user for approval; must fail closed", tc.locations)
			}
			b, _ := json.Marshal(res)
			if !strings.Contains(string(b), `"cancelled"`) {
				t.Fatalf("invalid prior location %s outcome = %s, want cancelled", tc.locations, string(b))
			}
		})
	}

	validCases := []struct {
		name       string
		locations  string
		wantSubstr string
	}{
		{name: "posix_with_line", locations: `[{"path":"/workspace/main.go","line":42}]`, wantSubstr: `"/workspace/main.go" (line 42)`},
		{name: "posix_max_uint32_line", locations: `[{"path":"/workspace/main.go","line":4294967295}]`, wantSubstr: `"/workspace/main.go" (line 4294967295)`},
		{name: "posix_null_line", locations: `[{"path":"/workspace/main.go","line":null}]`, wantSubstr: `"/workspace/main.go"`},
		{name: "windows_drive_backslash", locations: `[{"path":"C:\\repo\\main.go","line":7}]`, wantSubstr: `"C:\\repo\\main.go" (line 7)`},
		{name: "windows_drive_slash", locations: `[{"path":"d:/repo/main.go","line":1}]`, wantSubstr: `"d:/repo/main.go" (line 1)`},
		{name: "windows_unc_path", locations: `[{"path":"\\\\filesrv\\share\\src\\main.go"}]`, wantSubstr: `"\\\\filesrv\\share\\src\\main.go"`},
		{name: "windows_unc_mixed_slash_share", locations: `[{"path":"\\\\server/share/file.go","line":9}]`, wantSubstr: `"\\\\server/share/file.go" (line 9)`},
		{name: "windows_unc_mixed_subpath", locations: `[{"path":"\\\\server\\share/dir\\file.go"}]`, wantSubstr: `"\\\\server\\share/dir\\file.go"`},
		{name: "windows_unc_mixed_prefix_bs_fs", locations: `[{"path":"\\/server/share/file.go"}]`, wantSubstr: `"\\/server/share/file.go"`},
		{name: "windows_unc_double_slash", locations: `[{"path":"//server/share/file.go"}]`, wantSubstr: `"//server/share/file.go"`},
		{name: "windows_unc_mixed_prefix_fs_bs", locations: `[{"path":"/\\server\\share\\file.go"}]`, wantSubstr: `"/\\server\\share\\file.go"`},
	}

	for _, tc := range validCases {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			var gotReq ApprovalRequest
			var prompted atomic.Int32
			h := newTestACPHandle(func(req ApprovalRequest) {
				gotReq = req
				prompted.Add(1)
			})
			params := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r35_loc","toolCall":{"toolCallId":"tc_ok_%s","title":"Edit file","locations":%s},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`,
				tc.name, tc.locations,
			))
			res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", params)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			if prompted.Load() != 1 {
				t.Fatalf("valid location %s was rejected (prompted=%d)", tc.locations, prompted.Load())
			}
			if !strings.Contains(gotReq.Detail, tc.wantSubstr) {
				t.Fatalf("approval detail %q missing expected location %q", gotReq.Detail, tc.wantSubstr)
			}
			b, _ := json.Marshal(res)
			if !strings.Contains(string(b), `"selected"`) {
				t.Fatalf("valid location %s outcome = %s, want selected", tc.locations, string(b))
			}
		})
	}

	// Round-36 Item 3: Injective ACP location preview formatting MUST keep
	// `/tmp/foo:12` (no line), `/tmp/foo` (line 12), and `/tmp/foo (line 12)`
	// (no line) strictly distinct in approval details.
	t.Run("injective_location_preview_formatting", func(t *testing.T) {
		render := func(tcID, locations string) string {
			var gotDetail string
			h := newTestACPHandle(func(req ApprovalRequest) {
				gotDetail = req.Detail
			})
			params := json.RawMessage(fmt.Sprintf(
				`{"sessionId":"acp_r35_loc","toolCall":{"toolCallId":%q,"title":"Read file","locations":%s},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`,
				tcID, locations,
			))
			res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", params)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			b, _ := json.Marshal(res)
			if !strings.Contains(string(b), `"selected"`) {
				t.Fatalf("location %s unexpectedly rejected: %s", locations, string(b))
			}
			return gotDetail
		}

		dColonNoLine := render("tc_inj_1", `[{"path":"/tmp/foo:12"}]`)
		dPathWithLine := render("tc_inj_2", `[{"path":"/tmp/foo","line":12}]`)
		dParenNoLine := render("tc_inj_3", `[{"path":"/tmp/foo (line 12)"}]`)

		if dColonNoLine == dPathWithLine {
			t.Fatalf("collision between path ending in :12 and line 12: %q", dColonNoLine)
		}
		if dParenNoLine == dPathWithLine {
			t.Fatalf("collision between path ending in ' (line 12)' and line 12: %q", dParenNoLine)
		}
		if !strings.Contains(dColonNoLine, `"/tmp/foo:12"`) {
			t.Fatalf("expected quoted /tmp/foo:12, got %q", dColonNoLine)
		}
		if !strings.Contains(dPathWithLine, `"/tmp/foo" (line 12)`) {
			t.Fatalf("expected quoted /tmp/foo (line 12), got %q", dPathWithLine)
		}
		if !strings.Contains(dParenNoLine, `"/tmp/foo (line 12)"`) {
			t.Fatalf("expected quoted /tmp/foo (line 12) without line suffix, got %q", dParenNoLine)
		}
	})
}

func TestDirectCloseFromApprovalACP(t *testing.T) {
	// Round-35 Item 4: Calling handle.Close(ctx) synchronously from inside a
	// direct ACP RequestApproval callback MUST NOT deadlock on stdioRPCClient
	// reqWG.Wait().
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()
	rpcCtx, rpcCancel := context.WithCancel(context.Background())
	defer rpcCancel()

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	closeDone := make(chan error, 1)
	var h *acpSessionHandle
	h = &acpSessionHandle{
		sessionID:       "sess_r35_close_appr_acp",
		acpSessionID:    "acp_r35_close_appr",
		activeTurnID:    "turn_r35_close_appr",
		turnGen:         1,
		sessionCtx:      sessionCtx,
		sessionCancel:   sessionCancel,
		redactor:        newSecretRedactor(),
		approvalCancels: make(map[uint64]context.CancelFunc),
		outboundSem:     make(chan struct{}, 1),
		toolNames:       make(map[[32]byte]string),
		toolCalls:       make(map[string]acpTrackedToolCall),
		callbacks: CallbackFuncs{
			RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
				closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				closeDone <- h.Close(closeCtx)
				return ApprovalDecision{Decision: ApprovalCancel}, context.Canceled
			},
		},
	}

	rpc := &stdioRPCClient{
		stdin:             pw,
		writeCh:           make(chan rpcWriteFrame, 8),
		closingCh:         make(chan struct{}),
		writerDone:        make(chan struct{}),
		done:              make(chan struct{}),
		clientCtx:         rpcCtx,
		clientCancel:      rpcCancel,
		redactor:          newSecretRedactor(),
		pending:           make(map[string]chan rpcCallResult),
		inFlightReqIDs:    make(map[string]*inFlightReqEntry),
		reqSem:            make(chan struct{}, 4),
		onNotificationSeq: h.handleNotificationWithSeq,
		onRequestPrepare:  h.prepareServerRequest,
		onRequest:         h.handleServerRequest,
		onExit:            h.handleProcessExit,
	}
	rpc.initSendSlots()
	rpc.writerWG.Add(1)
	go rpc.writeLoop()
	h.rpc = rpc

	permLine := []byte(`{"jsonrpc":"2.0","id":"appr-close-1","method":"session/request_permission","params":{"sessionId":"acp_r35_close_appr","toolCall":{"toolCallId":"tc_close_1","title":"Run ls","kind":"execute","rawInput":{"cmd":"ls"}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}}`)
	if fatal := rpc.handleLine(permLine); fatal {
		t.Fatal("handleLine unexpectedly fatal")
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("synchronous Close() from ACP RequestApproval returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DEADLOCK: synchronous Close() inside ACP RequestApproval did not complete within 2s")
	}
}

func TestACPRound39OpenCodeEditRawInputCompatibility(t *testing.T) {
	// Round-39 Item 2: OpenCode sends tool_call_update with edit args
	// {"filePath","oldString","newString"} and session/request_permission with
	// {"filepath","diff",["filediff"]}. Matching edit diffs MUST prompt the
	// user cleanly with the concrete diff, while mismatched filepath, spoofed
	// diff, or non-edit kinds MUST continue failing closed!
	newHandle := func(onApproval func(ApprovalRequest)) *acpSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &acpSessionHandle{
			sessionID:       "sess_r39_oc_edit",
			acpSessionID:    "acp_r39_oc_edit",
			activeTurnID:    "turn_r39_oc_edit",
			turnGen:         1,
			sessionCtx:      sessionCtx,
			sessionCancel:   sessionCancel,
			redactor:        newSecretRedactor(),
			approvalCancels: make(map[uint64]context.CancelFunc),
			outboundSem:     make(chan struct{}, 1),
			toolNames:       make(map[[32]byte]string),
			toolCalls:       make(map[string]acpTrackedToolCall),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					if onApproval != nil {
						onApproval(req)
					}
					return ApprovalDecision{Decision: ApprovalApprove, OptionID: "opt-1"}, nil
				},
			},
		}
	}
	newReqCtx := func() context.Context {
		ctx := context.WithValue(context.Background(), rpcRequestMetaKey{}, acpTurnSnapshot{
			turnID:  "turn_r39_oc_edit",
			turnGen: 1,
			active:  true,
		})
		return context.WithValue(ctx, rpcRequestSeqKey{}, uint64(2))
	}

	t.Run("accepts_matching_opencode_edit_filepath_and_diff", func(t *testing.T) {
		var gotReq ApprovalRequest
		var prompted atomic.Int32
		h := newHandle(func(req ApprovalRequest) {
			gotReq = req
			prompted.Add(1)
		})

		updateParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_oc_edit_1",
				"title":         "Edit main.go",
				"kind":          "edit",
				"rawInput": map[string]any{
					"filePath":  "/workspace/main.go",
					"oldString": "const version = 1",
					"newString": "const version = 2",
				},
			},
		})
		h.handleNotificationWithSeq(1, "session/update", updateParams)

		permParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"toolCall": map[string]any{
				"toolCallId": "tc_oc_edit_1",
				"title":      "Edit main.go",
				"kind":       "edit",
				"rawInput": map[string]any{
					"filepath": "/workspace/main.go",
					"diff":     "--- /workspace/main.go\n+++ /workspace/main.go\n@@ -1,3 +1,3 @@\n package main\n-const version = 1\n+const version = 2\n",
					"filediff": map[string]any{
						"file":   "/workspace/main.go",
						"before": "package main\nconst version = 1\n",
						"after":  "package main\nconst version = 2\n",
					},
				},
			},
			"options": []map[string]any{
				{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
			},
		})
		res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", permParams)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		if prompted.Load() != 1 {
			t.Fatalf("expected OpenCode matching edit permission to prompt user, prompted=%d", prompted.Load())
		}
		if !strings.Contains(gotReq.Detail, `const version = 2`) || !strings.Contains(gotReq.Detail, `/workspace/main.go`) {
			t.Fatalf("approval detail missing concrete diff preview: %q", gotReq.Detail)
		}
		b, _ := json.Marshal(res)
		if !strings.Contains(string(b), `"selected"`) {
			t.Fatalf("outcome = %s, want selected", string(b))
		}
	})

	t.Run("accepts_multiline_edit_with_unchanged_middle_context_line", func(t *testing.T) {
		var prompted atomic.Int32
		h := newHandle(func(_ ApprovalRequest) { prompted.Add(1) })
		updateParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_oc_edit_mid",
				"kind":          "edit",
				"rawInput": map[string]any{
					"filePath":  "/workspace/main.go",
					"oldString": "a := 1\nkeep := true\nb := 2",
					"newString": "a := 10\nkeep := true\nb := 20",
				},
			},
		})
		h.handleNotificationWithSeq(1, "session/update", updateParams)
		permParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"toolCall": map[string]any{
				"toolCallId": "tc_oc_edit_mid",
				"kind":       "edit",
				"rawInput": map[string]any{
					"filepath": "/workspace/main.go",
					"diff":     "--- /workspace/main.go\n+++ /workspace/main.go\n@@ -1,3 +1,3 @@\n-a := 1\n+a := 10\n keep := true\n-b := 2\n+b := 20\n",
				},
			},
			"options": []map[string]any{{"optionId": "allow_1", "name": "Allow", "kind": "allow_once"}},
		})
		_, _ = h.handleServerRequest(newReqCtx(), "session/request_permission", permParams)
		if prompted.Load() != 1 {
			t.Fatalf("expected multiline edit with unchanged middle context line to prompt, got %d", prompted.Load())
		}
	})

	t.Run("rejects_extra_hidden_changes_in_diff_or_mismatched_filediff", func(t *testing.T) {
		var prompted atomic.Int32
		h := newHandle(func(_ ApprovalRequest) { prompted.Add(1) })
		updateParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_oc_edit_extra",
				"kind":          "edit",
				"rawInput": map[string]any{
					"filePath":  "/workspace/main.go",
					"oldString": "const version = 1",
					"newString": "const version = 2",
				},
			},
		})
		h.handleNotificationWithSeq(1, "session/update", updateParams)

		// Case 1: Diff embeds an extra unauthorized change alongside the tracked edit.
		extraDiffParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"toolCall": map[string]any{
				"toolCallId": "tc_oc_edit_extra",
				"kind":       "edit",
				"rawInput": map[string]any{
					"filepath": "/workspace/main.go",
					"diff":     "--- /workspace/main.go\n+++ /workspace/main.go\n@@ -1,3 +1,4 @@\n-const version = 1\n+const version = 2\n+backdoor()\n",
				},
			},
			"options": []map[string]any{{"optionId": "allow_1", "name": "Allow", "kind": "allow_once"}},
		})
		_, _ = h.handleServerRequest(newReqCtx(), "session/request_permission", extraDiffParams)
		if prompted.Load() != 0 {
			t.Fatalf("expected extra hidden diff change to fail closed, prompted=%d", prompted.Load())
		}

		// Case 2: filediff omits file or carries an unrelated edit in after.
		badFileDiffParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"toolCall": map[string]any{
				"toolCallId": "tc_oc_edit_extra",
				"kind":       "edit",
				"rawInput": map[string]any{
					"filepath": "/workspace/main.go",
					"diff":     "--- /workspace/main.go\n+++ /workspace/main.go\n@@ -1,1 +1,1 @@\n-const version = 1\n+const version = 2\n",
					"filediff": map[string]any{
						"before": "const version = 1\n",
						"after":  "const version = 2\n",
					},
				},
			},
			"options": []map[string]any{{"optionId": "allow_1", "name": "Allow", "kind": "allow_once"}},
		})
		_, _ = h.handleServerRequest(newReqCtx(), "session/request_permission", badFileDiffParams)
		if prompted.Load() != 0 {
			t.Fatalf("expected filediff missing file field to fail closed, prompted=%d", prompted.Load())
		}
	})

	t.Run("accepts_multiline_opencode_edit_with_context_lines", func(t *testing.T) {
		var prompted atomic.Int32
		h := newHandle(func(_ ApprovalRequest) { prompted.Add(1) })
		updateParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"update": map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    "tc_oc_edit_ml",
				"kind":          "edit",
				"rawInput": map[string]any{
					"filePath":   "/workspace/app.go",
					"oldString":  "line1\noldVal := 1\nline3",
					"newString":  "line1\nnewVal := 2\nline3",
					"replaceAll": false,
				},
			},
		})
		h.handleNotificationWithSeq(1, "session/update", updateParams)

		permParams, _ := json.Marshal(map[string]any{
			"sessionId": "acp_r39_oc_edit",
			"toolCall": map[string]any{
				"toolCallId": "tc_oc_edit_ml",
				"kind":       "edit",
				"rawInput": map[string]any{
					"filepath": "/workspace/app.go",
					"diff":     "@@ -1,3 +1,3 @@\n line1\n-oldVal := 1\n+newVal := 2\n line3\n",
				},
			},
			"options": []map[string]any{
				{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
			},
		})
		res, _ := h.handleServerRequest(newReqCtx(), "session/request_permission", permParams)
		if prompted.Load() != 1 {
			t.Fatalf("expected multiline OpenCode edit permission to prompt user, prompted=%d", prompted.Load())
		}
		b, _ := json.Marshal(res)
		if !strings.Contains(string(b), `"selected"`) {
			t.Fatalf("outcome = %s, want selected", string(b))
		}
	})

	rejectCases := []struct {
		name         string
		kind         string
		trackedInput map[string]any
		reqInput     map[string]any
	}{
		{
			name: "mismatched_filepath_fails_closed",
			kind: "edit",
			trackedInput: map[string]any{
				"filePath":  "/workspace/main.go",
				"oldString": "v = 1",
				"newString": "v = 2",
			},
			reqInput: map[string]any{
				"filepath": "/etc/hosts",
				"diff":     "-v = 1\n+v = 2\n",
			},
		},
		{
			name: "spoofed_diff_contradicting_old_new_strings_fails_closed",
			kind: "edit",
			trackedInput: map[string]any{
				"filePath":  "/workspace/main.go",
				"oldString": "const v = 1",
				"newString": "const v = 2",
			},
			reqInput: map[string]any{
				"filepath": "/workspace/main.go",
				"diff":     "-safe()\n+os.RemoveAll(\"/\")\n",
			},
		},
		{
			name: "mismatched_filediff_file_fails_closed",
			kind: "edit",
			trackedInput: map[string]any{
				"filePath":  "/workspace/main.go",
				"oldString": "v = 1",
				"newString": "v = 2",
			},
			reqInput: map[string]any{
				"filepath": "/workspace/main.go",
				"diff":     "-v = 1\n+v = 2\n",
				"filediff": map[string]any{"file": "/etc/passwd"},
			},
		},
		{
			name: "non_edit_kind_fails_closed",
			kind: "execute",
			trackedInput: map[string]any{
				"filePath":  "/workspace/main.go",
				"oldString": "v = 1",
				"newString": "v = 2",
			},
			reqInput: map[string]any{
				"filepath": "/workspace/main.go",
				"diff":     "-v = 1\n+v = 2\n",
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var prompted atomic.Int32
			h := newHandle(func(_ ApprovalRequest) { prompted.Add(1) })
			tcID := "tc_oc_rej_" + tc.name
			updateParams, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r39_oc_edit",
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    tcID,
					"kind":          tc.kind,
					"rawInput":      tc.trackedInput,
				},
			})
			h.handleNotificationWithSeq(1, "session/update", updateParams)

			permParams, _ := json.Marshal(map[string]any{
				"sessionId": "acp_r39_oc_edit",
				"toolCall": map[string]any{
					"toolCallId": tcID,
					"kind":       tc.kind,
					"rawInput":   tc.reqInput,
				},
				"options": []map[string]any{
					{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
				},
			})
			res, rpcErr := h.handleServerRequest(newReqCtx(), "session/request_permission", permParams)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			if prompted.Load() != 0 {
				t.Fatalf("%s prompted user; must fail closed", tc.name)
			}
			b, _ := json.Marshal(res)
			if !strings.Contains(string(b), `"cancelled"`) {
				t.Fatalf("%s outcome = %s, want cancelled", tc.name, string(b))
			}
		})
	}
}
