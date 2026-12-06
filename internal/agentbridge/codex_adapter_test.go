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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexAdapterAvailability(t *testing.T) {
	tmp := t.TempDir()
	execFile := filepath.Join(tmp, "fake-codex")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(tmp, "not-exec")
	if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}

	rtOK := NewCodexRuntime(CodexRuntimeConfig{Binary: execFile})
	if rtOK.ID() != "codex" || rtOK.DisplayName() != "Codex app-server" {
		t.Fatalf("unexpected identity: id=%q display=%q", rtOK.ID(), rtOK.DisplayName())
	}
	if avail, reason := rtOK.Available(); !avail || reason != "" {
		t.Fatalf("expected available=true, got (%v, %q)", avail, reason)
	}

	if runtime.GOOS != "windows" {
		rtNonExec := NewCodexRuntime(CodexRuntimeConfig{Binary: nonExec})
		if avail, reason := rtNonExec.Available(); avail || reason == "" {
			t.Fatalf("expected non-executable file unavailable, got (%v, %q)", avail, reason)
		}
	}
	rtDir := NewCodexRuntime(CodexRuntimeConfig{Binary: tmp})
	if avail, reason := rtDir.Available(); avail || reason == "" {
		t.Fatalf("expected directory path unavailable, got (%v, %q)", avail, reason)
	}

	rtMissing := NewCodexRuntime(CodexRuntimeConfig{Binary: "controlhub-definitely-nonexistent-codex-bin"})
	if avail, reason := rtMissing.Available(); avail || reason == "" {
		t.Fatalf("expected missing binary unavailable, got (%v, %q)", avail, reason)
	}
	if _, err := rtMissing.StartSession(context.Background(), SessionStartRequest{}, nil); !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("expected ErrAdapterUnavailable, got %v", err)
	}
}

func TestCodexAdapterSpawnArgsAndSecretIsolation(t *testing.T) {
	const token = "chmp_codex_secret_never_in_argv_999"
	wsDir := canonicalTempDir(t)

	// 1. With MCP configured: TOML-quoted -c flags, env injection, zero token in argv.
	rt := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=1", "CODEX_EXPECT_TOKEN=" + token},
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_args",
		WorkspaceDir:          wsDir,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "Read-only query assist instructions",
		MCPConfig:             pinnedTestMCPConfig(t, "https://controlhub.internal", token, "--mode", "stdio"),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("StartSession with MCP: %v", err)
	}
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 2. Without MCP configured: NO -c mcp_servers.controlhub.* args and inherited
	//    CONTROLHUB_PERSONAL_TOKEN must be stripped from child env.
	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", "chmp_parent_leaked_token_must_strip")
	t.Setenv("CONTROLHUB_MCP_URL", "https://stale.example")

	rtNoMCP := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
	})
	handle2, err := rtNoMCP.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_nomcp",
		WorkspaceDir:          wsDir,
		Action:                ActionTopologyQA,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
		DeveloperInstructions: "Topology QA instructions",
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("StartSession without MCP: %v", err)
	}
	if err := handle2.Close(context.Background()); err != nil {
		t.Fatalf("Close no-mcp handle: %v", err)
	}
}

func TestCodexAdapterFullProtocolStreamingApprovalsAndCancel(t *testing.T) {
	const token = "chmp_codex_stream_secret_55555"
	wsDir := canonicalTempDir(t)

	var eventsMu sync.Mutex
	var events []BridgeEvent
	eventCh := make(chan BridgeEvent, 128)

	var apprMu sync.Mutex
	apprCall := 0
	var apprHandler func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

	cb := CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
			eventCh <- ev
		},
		RequestApprovalFunc: func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			apprMu.Lock()
			fn := apprHandler
			apprCall++
			callNum := apprCall
			apprMu.Unlock()
			if fn != nil {
				return fn(ctx, req)
			}
			t.Errorf("unexpected RequestApproval call #%d: %+v", callNum, req)
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		},
	}

	rt := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=1", "CODEX_EXPECT_TOKEN=" + token},
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_proto",
		WorkspaceDir:          wsDir,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "Use read-only tools only.",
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
					t.Fatalf("event %s leaked token in payload: %s", ev.Type, string(ev.Payload))
				}
				if ev.Type == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event %s", want)
			}
		}
	}

	// --- Scenario 1: Full streaming, large 256 KiB delta, tool lifecycle, deduplication, fallback ---
	turnID, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "stream-full"})
	if err != nil {
		t.Fatalf("StartTurn(stream-full): %v", err)
	}
	if turnID != "codex_turn_1" {
		t.Fatalf("turnID = %q, want codex_turn_1", turnID)
	}

	var turn1Events []BridgeEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-eventCh:
			if strings.Contains(string(ev.Payload), token) {
				t.Fatalf("stream-full event %s leaked token: %s", ev.Type, string(ev.Payload))
			}
			turn1Events = append(turn1Events, ev)
			if ev.Type == EventTurnCompleted {
				goto doneTurn1
			}
		case <-deadline:
			t.Fatalf("timed out waiting for stream-full turn.completed; got %d events", len(turn1Events))
		}
	}
doneTurn1:

	var msgText strings.Builder
	var reasoningText strings.Builder
	var sawToolStarted, sawToolProgressRedacted, sawToolCompletedOK, sawToolCompletedFailed bool
	for _, ev := range turn1Events {
		switch ev.Type {
		case EventMessageDelta:
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			msgText.WriteString(p.Delta)
		case EventReasoningDelta:
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			reasoningText.WriteString(p.Delta)
		case EventToolStarted:
			sawToolStarted = true
		case EventToolProgress:
			if strings.Contains(string(ev.Payload), "[REDACTED]") {
				sawToolProgressRedacted = true
			}
		case EventToolCompleted:
			var p struct {
				ToolCallID string `json:"toolCallId"`
				Status     string `json:"status"`
				Summary    string `json:"summary"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if p.Status == "completed" {
				sawToolCompletedOK = true
			}
			if p.Status == "failed" {
				sawToolCompletedFailed = true
			}
			if p.ToolCallID == "mcp_err1" {
				if p.Status != "failed" || p.Summary != "tool call failed" {
					t.Fatalf("failed MCP tool item emitted non-fixed summary: %+v", p)
				}
			}
		}
	}

	if !sawToolStarted || !sawToolProgressRedacted || !sawToolCompletedOK || !sawToolCompletedFailed {
		t.Fatalf("missing tool events: started=%v progressRedacted=%v ok=%v failed=%v",
			sawToolStarted, sawToolProgressRedacted, sawToolCompletedOK, sawToolCompletedFailed)
	}
	if reasoningText.String() != "Plan step 1. Deep thought." {
		t.Fatalf("reasoningText = %q", reasoningText.String())
	}
	// Verify streamed agentMessage was NOT duplicated on item/completed, large 256 KiB chunk arrived intact,
	// and non-streaming agentMessage emitted its fallback delta.
	gotMsg := msgText.String()
	wantLarge := strings.Repeat("Q", 256*1024)
	if !strings.HasPrefix(gotMsg, "Hello "+wantLarge) || !strings.HasSuffix(gotMsg, "Fallback summary.") {
		t.Fatalf("unexpected message aggregation (len=%d, prefix=%q, suffix=%q)", len(gotMsg), gotMsg[:min(30, len(gotMsg))], gotMsg[max(0, len(gotMsg)-40):])
	}
	if strings.Count(gotMsg, "Hello ") != 1 {
		t.Fatalf("streamed agentMessage was duplicated on item/completed!")
	}

	// --- Scenario 2: Bidirectional approvals (approve, decline, timeout fail-closed, file_change, auto-deny permissions, legacy deny, unknown -32601, bad jsonrpc -32600) ---
	apprMu.Lock()
	var seenKinds []ApprovalKind
	apprHandler = func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		seenKinds = append(seenKinds, req.Kind)
		switch len(seenKinds) {
		case 1:
			// Command #1 -> approve
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		case 2:
			// Command #2 -> decline
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		case 3:
			// Command #3 -> timeout -> must fail closed as "decline"
			return ApprovalDecision{Decision: ApprovalDecline}, ErrApprovalTimeout
		case 4:
			// FileChange -> verify correlated paths & diff preview surfaced, then approve
			if !strings.Contains(req.Title, "README.md") || !strings.Contains(req.Detail, "README.md") || !strings.Contains(req.Detail, "+new") {
				t.Errorf("fileChange approval missing correlated path/diff: title=%q detail=%q", req.Title, req.Detail)
			}
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		default:
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		}
	}
	apprMu.Unlock()

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "approvals"}); err != nil {
		t.Fatalf("StartTurn(approvals): %v", err)
	}
	completedAppr := waitEvent(EventTurnCompleted)
	if completedAppr.TurnID != "codex_turn_2" {
		t.Fatalf("approvals completed turnID = %q", completedAppr.TurnID)
	}
	// item/permissions/requestApproval MUST NOT have invoked RequestApproval (only 4 interactive approvals: 3 command + 1 file_change).
	apprMu.Lock()
	gotSeen := append([]ApprovalKind(nil), seenKinds...)
	apprMu.Unlock()
	if len(gotSeen) != 4 || gotSeen[0] != ApprovalKindCommand || gotSeen[1] != ApprovalKindCommand || gotSeen[2] != ApprovalKindCommand || gotSeen[3] != ApprovalKindFileChange {
		t.Fatalf("unexpected approval kinds called: %+v", gotSeen)
	}

	// --- Scenario 3: CancelTurn interrupts pending approval AND sends turn/interrupt ---
	apprBlocked := make(chan struct{}, 1)
	apprMu.Lock()
	apprHandler = func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		apprBlocked <- struct{}{}
		<-ctx.Done()
		return ApprovalDecision{Decision: ApprovalCancel}, ctx.Err()
	}
	apprMu.Unlock()

	cancelTurnID, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "cancel-while-approval"})
	if err != nil {
		t.Fatalf("StartTurn(cancel-while-approval): %v", err)
	}
	select {
	case <-apprBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pending approval before CancelTurn")
	}

	// Empty turnID wildcard MUST be rejected with errNoActiveTurn (never cancel active turn!).
	if err := handle.CancelTurn(context.Background(), ""); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(\"\") = %v, want errNoActiveTurn", err)
	}
	// CancelTurn for a non-matching turnID must return errNoActiveTurn WITHOUT canceling the active turn's pending approval!
	if err := handle.CancelTurn(context.Background(), "wrong_other_turn"); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(wrong_other_turn) = %v, want errNoActiveTurn", err)
	}

	if err := handle.CancelTurn(context.Background(), cancelTurnID); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	canceledEv := waitEvent(EventTurnCompleted)
	var canceledPayload struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(canceledEv.Payload, &canceledPayload)
	if canceledPayload.StopReason != "interrupted" {
		t.Fatalf("cancel stopReason = %q, want interrupted", canceledPayload.StopReason)
	}

	// --- Scenario 4: willRetry=true ignored, willRetry=false emits controlled code + fixed safe message ---
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "error-fatal"}); err != nil {
		t.Fatalf("StartTurn(error-fatal): %v", err)
	}
	failedEv := waitEvent(EventTurnFailed)
	var failPayload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(failedEv.Payload, &failPayload)
	if failPayload.Code != "contextWindowExceeded" || strings.Contains(failPayload.Message, token) || strings.Contains(failPayload.Message, "boom with") {
		t.Fatalf("unexpected error-fatal payload (must keep safe fixed message without free-form text): %s", string(failedEv.Payload))
	}

	// --- Scenario 5: Subprocess crash mid-turn emits fixed safe turn.failed (no raw stderr leaked) ---
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{Prompt: "crash"}); err != nil {
		t.Fatalf("StartTurn(crash): %v", err)
	}
	crashEv := waitEvent(EventTurnFailed)
	var crashPayload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(crashEv.Payload, &crashPayload)
	if crashPayload.Code != "process_exited" {
		t.Fatalf("unexpected crash code: %s", string(crashEv.Payload))
	}
	if strings.Contains(crashPayload.Message, token) || strings.Contains(crashPayload.Message, "fatal crash exposing") {
		t.Fatalf("browser-facing crash payload must NOT leak token or raw child stderr: %s", string(crashEv.Payload))
	}
	// Internal redacted stderr buffer retains the scrubbed tail locally.
	codexHandle := handle.(*codexSessionHandle)
	stderrTail := codexHandle.rpc.Stderr()
	if strings.Contains(stderrTail, token) || !strings.Contains(stderrTail, "[REDACTED]") {
		t.Fatalf("expected internal stderr buffer to scrub token cleanly, got %q", stderrTail)
	}
}

func TestCodexPolicyVerificationRejectsUnsafeResponses(t *testing.T) {
	wsDir := canonicalTempDir(t)
	cases := []struct {
		name     string
		extraEnv string
		wantSub  string
	}{
		{"missing initialize fields", "CODEX_BAD_INIT=1", "initialize response is missing"},
		{"non-user approvalsReviewer", "CODEX_BAD_REVIEWER=1", "approvalsReviewer"},
		{"non-readOnly sandbox", "CODEX_BAD_SANDBOX_TYPE=1", "sandbox.type"},
		{"sandbox networkAccess enabled", "CODEX_BAD_SANDBOX_NET=1", "networkAccess"},
		{"sandbox networkAccess missing", "CODEX_BAD_SANDBOX_NET=missing", "networkAccess"},
		{"sandbox networkAccess wrong case", "CODEX_BAD_THREAD_RAW=net_case", "sandbox"},
		{"sandbox networkAccess duplicate conflicting", "CODEX_BAD_THREAD_RAW=net_dup", "sandbox"},
		{"thread ephemeral false", "CODEX_BAD_EPHEMERAL=false", "thread.ephemeral"},
		{"thread ephemeral missing", "CODEX_BAD_EPHEMERAL=missing", "thread.ephemeral"},
		{"thread ephemeral wrong case", "CODEX_BAD_THREAD_RAW=ephemeral_case", "thread"},
		{"thread ephemeral duplicate conflicting", "CODEX_BAD_THREAD_RAW=ephemeral_dup", "thread"},
		{"unsafe approvalPolicy", "CODEX_BAD_POLICY=1", "approvalPolicy"},
		{"mismatched cwd outside workspace", "CODEX_BAD_CWD=1", "cwd outside the authorized workspace"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := NewCodexRuntime(CodexRuntimeConfig{
				Binary:    os.Args[0],
				ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
				ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0", tc.extraEnv},
			})
			handle, err := rt.StartSession(context.Background(), SessionStartRequest{
				SessionID:             "sess_codex_bad_policy",
				WorkspaceDir:          wsDir,
				Action:                ActionQueryAssist,
				Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
				DeveloperInstructions: "Read-only instructions",
			}, CallbackFuncs{})
			if handle != nil {
				_ = handle.Close(context.Background())
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}

	t.Run("rejects symlink workspaceDir without re-resolving", func(t *testing.T) {
		linkPath := filepath.Join(canonicalTempDir(t), "ws-link")
		if err := os.Symlink(wsDir, linkPath); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
		})
		if handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_codex_symlink",
			WorkspaceDir:          linkPath,
			Action:                ActionQueryAssist,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			DeveloperInstructions: "Read-only instructions",
		}, CallbackFuncs{}); err == nil {
			_ = handle.Close(context.Background())
			t.Fatal("expected Codex StartSession to reject symlinked WorkspaceDir")
		}
	})
}

func TestCodexCancelDuringInFlightTurnStart(t *testing.T) {
	wsDir := canonicalTempDir(t)
	eventCh := make(chan BridgeEvent, 32)
	rt := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_early_cancel",
		WorkspaceDir:          wsDir,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "Read-only instructions",
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) { eventCh <- ev },
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	// CancelTurn while no turn is active (or with empty turnID) must honestly report errNoActiveTurn.
	if err := handle.CancelTurn(context.Background(), ""); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(\"\") = %v, want errNoActiveTurn", err)
	}
	if err := handle.CancelTurn(context.Background(), "nonexistent_turn"); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(unknown) = %v, want errNoActiveTurn", err)
	}

	// Trigger slow turn/start, issue CancelTurn with exact public turn ID while
	// turn/start is in flight, and verify turn/interrupt fires once runtimeTurnID arrives.
	startDone := make(chan error, 1)
	go func() {
		_, sErr := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_slow_1", Prompt: "slow-turn-start"})
		startDone <- sErr
	}()

	time.Sleep(40 * time.Millisecond)
	if err := handle.CancelTurn(context.Background(), ""); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(\"\") during in-flight start = %v, want errNoActiveTurn", err)
	}
	if err := handle.CancelTurn(context.Background(), "turn_slow_1"); err != nil {
		t.Fatalf("CancelTurn(turn_slow_1) while turn/start in flight: %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("StartTurn(slow-turn-start): %v", err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-eventCh:
			if ev.Type == EventTurnCompleted {
				var p struct {
					StopReason string `json:"stopReason"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				if p.StopReason != "interrupted" {
					t.Fatalf("stopReason = %q, want interrupted", p.StopReason)
				}
				goto testDisconnectReconcile
			}
		case <-deadline:
			t.Fatal("timed out waiting for interrupted turn.completed")
		}
	}

testDisconnectReconcile:
	// Disconnect mid-turn/start: caller context cancels BEFORE turn/start replies.
	// Detached reconciler must STILL receive the delayed runtimeTurnID and send
	// turn/interrupt so the turn stops cleanly!
	discCtx, cancelDisc := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancelDisc()
	if _, err := handle.StartTurn(discCtx, TurnStartRequest{TurnID: "turn_slow_2", Prompt: "slow-turn-start"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on mid-start disconnect, got %v", err)
	}
	// Empty wildcard MUST be rejected even during reconciliation.
	if err := handle.CancelTurn(context.Background(), ""); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("CancelTurn(\"\") during reconcile = %v, want errNoActiveTurn", err)
	}
	// Calling CancelTurn with the exact public turn ID waits for the detached reconciler.
	if err := handle.CancelTurn(context.Background(), "turn_slow_2"); err != nil {
		t.Fatalf("CancelTurn(turn_slow_2) waiting on reconciler: %v", err)
	}
	deadline2 := time.After(5 * time.Second)
	for {
		select {
		case ev := <-eventCh:
			if ev.Type == EventTurnCompleted {
				var p struct {
					StopReason string `json:"stopReason"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				if p.StopReason != "interrupted" {
					t.Fatalf("reconciled stopReason = %q, want interrupted", p.StopReason)
				}
				return
			}
		case <-deadline2:
			t.Fatal("timed out waiting for reconciled interrupted turn.completed")
		}
	}
}

func TestCodexPreAckBufferingAndUnusableReconcileRetiresSession(t *testing.T) {
	wsDir := canonicalTempDir(t)

	// 1. Pre-ack notification buffering: stale prior-turn notifications arriving
	//    while turn/start is in flight MUST be discarded, while notifications
	//    matching result.turn.id MUST flush in exact FIFO order once turn/start replies!
	eventCh := make(chan BridgeEvent, 32)
	rt := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
	})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_codex_preack",
		WorkspaceDir:          wsDir,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "Read-only instructions",
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) { eventCh <- ev },
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	rtTurnID, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_preack_1", Prompt: "pre-ack-buffer"})
	if err != nil || rtTurnID == "" {
		t.Fatalf("StartTurn(pre-ack-buffer) = (%q, %v)", rtTurnID, err)
	}

	var gotEvents []BridgeEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-eventCh:
			if ev.TurnID != "pub_preack_1" {
				t.Fatalf("expected public turnID pub_preack_1 on %s, got %q", ev.Type, ev.TurnID)
			}
			if strings.Contains(string(ev.Payload), "STALE_PREACK_LEAK") {
				t.Fatalf("stale prior-turn pre-ack notification leaked: %+v", ev)
			}
			gotEvents = append(gotEvents, ev)
			if ev.Type == EventTurnCompleted {
				goto checkPreAckOrder
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pre-ack turn.completed; got=%+v", gotEvents)
		}
	}

checkPreAckOrder:
	if len(gotEvents) < 4 || gotEvents[0].Type != EventTurnStarted || gotEvents[1].Type != EventMessageDelta || gotEvents[2].Type != EventMessageDelta || gotEvents[3].Type != EventTurnCompleted {
		t.Fatalf("unexpected pre-ack FIFO order: %+v", gotEvents)
	}
	if !strings.Contains(string(gotEvents[1].Payload), "PREACK_CHUNK_1") || !strings.Contains(string(gotEvents[2].Payload), "LIVE_CHUNK_2") {
		t.Fatalf("pre-ack / live payloads out of order: %+v", gotEvents)
	}

	// 2. Mid-start disconnect where Codex returns an unusable (empty turn.id)
	//    reply during reconciliation MUST immediately retire/close the session
	//    via SessionManager instead of releasing turnActive!
	mgr, err := NewSessionManager(SessionManagerConfig{
		Runtimes: []Runtime{rt},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll(context.Background(), "test_done")

	sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
		AuthSessionID: "auth_rec",
		AdapterID:     "codex",
		Action:        ActionQueryAssist,
		Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	discCtx, cancelDisc := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancelDisc()
	if _, err := mgr.StartTurn(discCtx, "auth_rec", sessInfo.SessionID, TurnStartRequest{Prompt: "slow-unusable-reply"}); err == nil {
		t.Fatal("expected StartTurn to fail on mid-start disconnect with unusable reply")
	}

	// Session must be retired immediately (subsequent StartTurn returns ErrSessionNotFound, never reusing a broken child!).
	if _, err := mgr.StartTurn(context.Background(), "auth_rec", sessInfo.SessionID, TurnStartRequest{Prompt: "after-retire"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected retired session to return ErrSessionNotFound, got %v", err)
	}
}

func TestCodexRound4StartStateOverflowRejectionAndSingleInterrupt(t *testing.T) {
	// 1. Mid-start CancelTurn sends turn/interrupt AT MOST ONCE even when
	//    CancelTurn is invoked again for the exact runtimeTurnID (idempotent).
	t.Run("single_owner_idempotent_turn_interrupt", func(t *testing.T) {
		interruptLogPath := filepath.Join(t.TempDir(), "interrupts.log")
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv: []string{
				"GO_WANT_CODEX_HELPER=1",
				"CODEX_INTERRUPT_LOG=" + interruptLogPath,
			},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "test_done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r4_int",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		replay, sub, _, hub, err := mgr.SubscribeEvents("auth_r4_int", sess.SessionID, 0)
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		defer hub.Unsubscribe(sub)
		_ = replay

		startErrCh := make(chan error, 1)
		var turnID string
		go func() {
			var sErr error
			turnID, sErr = mgr.StartTurn(context.Background(), "auth_r4_int", sess.SessionID, TurnStartRequest{Prompt: "slow-turn-start"})
			startErrCh <- sErr
		}()

		// Cancel while turn/start is still in flight (helper sleeps 100ms).
		time.Sleep(25 * time.Millisecond)
		if _, err := mgr.CancelTurn(context.Background(), "auth_r4_int", sess.SessionID); err != nil {
			t.Fatalf("CancelTurn while turn/start in flight: %v", err)
		}
		if sErr := <-startErrCh; sErr != nil {
			t.Fatalf("StartTurn: %v", sErr)
		}
		if turnID == "" {
			t.Fatal("expected non-empty public turnId")
		}

		// Wait for terminal interrupted turn.completed event.
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnCompleted {
					var p struct {
						StopReason string `json:"stopReason"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					if p.StopReason != "interrupted" {
						t.Fatalf("stopReason = %q, want interrupted", p.StopReason)
					}
					goto checkSingleInterrupt
				}
				if ev.Type == EventTurnFailed {
					t.Fatalf("unexpected turn.failed during cancel: %s", string(ev.Payload))
				}
			case <-deadline:
				t.Fatal("timed out waiting for interrupted turn.completed")
			}
		}

	checkSingleInterrupt:
		// Call CancelTurn directly on the Codex handle again for the exact same
		// runtimeTurnID to verify idempotency (must NOT send a second turn/interrupt).
		mgr.mu.Lock()
		ms := mgr.sessions[sess.SessionID]
		mgr.mu.Unlock()
		if ms != nil {
			if cErr := ms.handle.CancelTurn(context.Background(), "codex_turn_1"); cErr != nil {
				t.Fatalf("idempotent follow-up CancelTurn returned error: %v", cErr)
			}
		}
		// Give helper a brief moment to flush any stray interrupt log write.
		time.Sleep(40 * time.Millisecond)
		rawLog, err := os.ReadFile(interruptLogPath)
		if err != nil {
			t.Fatalf("read interrupt log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) != 1 || lines[0] != "codex_turn_1" {
			t.Fatalf("expected exactly 1 turn/interrupt for codex_turn_1, got %d (%q)", len(lines), string(rawLog))
		}
	})

	// 2. Valid section 5.1 JSON-RPC rejection on turn/start keeps the session alive
	//    so a subsequent turn succeeds on the SAME session!
	t.Run("valid_rpc_rejection_preserves_session", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "test_done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r4_rej",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if _, err := mgr.StartTurn(context.Background(), "auth_r4_rej", sess.SessionID, TurnStartRequest{Prompt: "reject-turn-start"}); err == nil {
			t.Fatal("expected valid JSON-RPC error rejection to fail StartTurn")
		}

		// Session must still be usable for a subsequent turn.
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r4_rej", sess.SessionID, 0)
		if err != nil {
			t.Fatalf("SubscribeEvents after rejection: %v", err)
		}
		defer hub.Unsubscribe(sub)
		if _, err := mgr.StartTurn(context.Background(), "auth_r4_rej", sess.SessionID, TurnStartRequest{Prompt: "stream-full"}); err != nil {
			t.Fatalf("subsequent StartTurn after valid RPC rejection failed: %v", err)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnCompleted {
					return
				}
			case <-deadline:
				t.Fatal("timed out waiting for subsequent turn.completed")
			}
		}
	})

	// 3. Synchronous unusable turn/start reply (empty turn.id) AND malformed
	//    JSON-RPC error object ("error": {}) both fail IMMEDIATELY (without
	//    waiting for caller timeout) and retire the session fail-closed.
	t.Run("sync_unusable_and_malformed_error_retire_session", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prompt string
		}{
			{name: "sync_empty_turn_id", prompt: "sync-unusable-reply"},
			{name: "malformed_empty_error_obj", prompt: "malformed-error-reply"},
			{name: "case_variant_turn_id", prompt: "case-variant-turn-id"},
			{name: "duplicate_turn_id", prompt: "duplicate-turn-id"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := NewCodexRuntime(CodexRuntimeConfig{
					Binary:    os.Args[0],
					ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
					ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
				})
				mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.CloseAll(context.Background(), "test_done")

				sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
					AuthSessionID: "auth_r4_amb",
					AdapterID:     "codex",
					Action:        ActionQueryAssist,
					Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
				})
				if err != nil {
					t.Fatalf("CreateSession: %v", err)
				}
				// Use a LONG 5s caller timeout to prove malformed replies correlate and
				// fail immediately rather than waiting for caller timeout!
				startedAt := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := mgr.StartTurn(ctx, "auth_r4_amb", sess.SessionID, TurnStartRequest{Prompt: tc.prompt}); err == nil {
					t.Fatalf("%s: expected StartTurn error", tc.name)
				}
				if elapsed := time.Since(startedAt); elapsed > 1500*time.Millisecond {
					t.Fatalf("%s: expected prompt failure on malformed reply, took %v", tc.name, elapsed)
				}
				if _, err := mgr.StartTurn(context.Background(), "auth_r4_amb", sess.SessionID, TurnStartRequest{Prompt: "after-retire"}); !errors.Is(err, ErrSessionNotFound) {
					t.Fatalf("%s: expected retired session to return ErrSessionNotFound, got %v", tc.name, err)
				}
			})
		}
	})

	// 4. Detached reconciliation after mid-start caller disconnect flushes ALL
	//    matching pre-ack notifications in strict FIFO order (including deltas
	//    and terminal turn/completed) before closing out the turn.
	t.Run("detached_reconcile_flushes_all_pre_ack_fifo", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		eventCh := make(chan BridgeEvent, 32)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_det_fifo",
			Action:                ActionQueryAssist,
			WorkspaceDir:          wsDir,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			DeveloperInstructions: "Read-only instructions",
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				eventCh <- ev
			},
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer handle.Close(context.Background())

		discCtx, cancelDisc := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancelDisc()
		if _, err := handle.StartTurn(discCtx, TurnStartRequest{TurnID: "pub_det_1", Prompt: "slow-pre-ack-disconnect"}); err == nil {
			t.Fatal("expected StartTurn to return context error on disconnect")
		}

		// Detached reconciliation should bind runtimeTurnID, flush ALL 4 pre-ack
		// notifications in FIFO order (turn.started -> DET_1 -> DET_2 -> turn.completed),
		// and issue interrupt only if not already terminal.
		var got []BridgeEvent
		deadline := time.After(4 * time.Second)
		for {
			select {
			case ev := <-eventCh:
				got = append(got, ev)
				if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
					goto verifyDetFIFO
				}
			case <-deadline:
				t.Fatalf("timed out waiting for detached pre-ack events; got=%+v", got)
			}
		}

	verifyDetFIFO:
		if len(got) < 4 || got[0].Type != EventTurnStarted || got[1].Type != EventMessageDelta || got[2].Type != EventMessageDelta || got[3].Type != EventTurnCompleted {
			t.Fatalf("unexpected detached FIFO event order: %+v", got)
		}
		if !strings.Contains(string(got[1].Payload), "DET_PREACK_1") || !strings.Contains(string(got[2].Payload), "DET_PREACK_2") {
			t.Fatalf("detached pre-ack deltas out of order: %+v", got)
		}
		for _, ev := range got {
			if ev.TurnID != "pub_det_1" {
				t.Fatalf("expected detached event TurnID=pub_det_1, got %q on %s", ev.TurnID, ev.Type)
			}
		}
	})

	// 5. Overflowing the bounded Codex pre-ack buffer fails closed instead of
	//    silently dropping notifications (emits turn.failed(notification_buffer_overflow)
	//    and retires the session).
	t.Run("pre_ack_overflow_fails_closed", func(t *testing.T) {
		origMax := maxCodexPreAckBuffered
		maxCodexPreAckBuffered = 3
		defer func() { maxCodexPreAckBuffered = origMax }()

		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "test_done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r4_ovf",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r4_ovf", sess.SessionID, 0)
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		defer hub.Unsubscribe(sub)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := mgr.StartTurn(ctx, "auth_r4_ovf", sess.SessionID, TurnStartRequest{Prompt: "pre-ack-overflow"}); err == nil {
			t.Fatal("expected pre-ack buffer overflow to fail StartTurn")
		}

		sawOverflow := false
		deadline := time.After(3 * time.Second)
		for !sawOverflow {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "notification_buffer_overflow") {
					sawOverflow = true
				}
				if ev.Type == EventSessionClosed && !sawOverflow {
					t.Fatalf("session closed before notification_buffer_overflow turn.failed was observed")
				}
			case <-deadline:
				t.Fatal("timed out waiting for notification_buffer_overflow turn.failed")
			}
		}

		// Wait briefly for fail-closed transport retirement to propagate.
		retireDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(retireDeadline) {
			if _, err := mgr.StartTurn(context.Background(), "auth_r4_ovf", sess.SessionID, TurnStartRequest{Prompt: "after-overflow"}); errors.Is(err, ErrSessionNotFound) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("expected session to be retired fail-closed after pre-ack overflow")
	})
}

func TestCodexRound5EnvAllowlistTimeoutMalformedTerminalAndInterruptRetention(t *testing.T) {
	// 1. Strict child env allowlist excludes host/backend secrets both with MCP
	//    enabled and MCP disabled.
	t.Run("child_env_excludes_host_secrets", func(t *testing.T) {
		t.Setenv("DATABASE_DSN", "postgres://root:secret@db.internal:5432/prod")
		t.Setenv("PGPASSWORD", "pg_super_secret")
		t.Setenv("CONTROLHUB_JWT_SECRET", "jwt_super_secret")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "aws_super_secret")

		wsDir := canonicalTempDir(t)
		mcpCfg := pinnedTestMCPConfig(t, "https://controlhub.internal", "chmp_codex_env_allowlist_test")
		mcpCfg.AllowedTools = MCPToolsForAction(ActionQueryAssist)

		for _, tc := range []struct {
			name     string
			mcpCfg   MCPConfig
			extraEnv []string
		}{
			{
				name:     "mcp_disabled",
				mcpCfg:   MCPConfig{},
				extraEnv: []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=0"},
			},
			{
				name:   "mcp_enabled",
				mcpCfg: mcpCfg,
				extraEnv: []string{
					"GO_WANT_CODEX_HELPER=1",
					"CODEX_EXPECT_MCP=1",
					"CODEX_EXPECT_TOKEN=chmp_codex_env_allowlist_test",
					"CODEX_EXPECT_ALLOWED_TOOLS=" + strings.Join(mcpCfg.AllowedTools, ","),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := NewCodexRuntime(CodexRuntimeConfig{
					Binary:    os.Args[0],
					ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
					ExtraEnv:  tc.extraEnv,
				})
				h, err := rt.StartSession(context.Background(), SessionStartRequest{
					SessionID:             "sess_codex_env_" + tc.name,
					WorkspaceDir:          wsDir,
					Action:                ActionQueryAssist,
					Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
					DeveloperInstructions: "Read-only instructions",
					MCPConfig:             tc.mcpCfg,
				}, CallbackFuncs{})
				if err != nil {
					t.Fatalf("StartSession (%s) failed (host secrets may have leaked): %v", tc.name, err)
				}
				_ = h.Close(context.Background())
			})
		}
	})

	// 2. Bounded Codex turn/start RPC timeout prevents a silent runtime from
	//    hanging a connected caller indefinitely and retires the session.
	t.Run("bounded_turn_start_timeout_retires_session", func(t *testing.T) {
		origTimeout := codexTurnStartTimeout
		codexTurnStartTimeout = 120 * time.Millisecond
		defer func() { codexTurnStartTimeout = origTimeout }()

		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r5_to",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		startedAt := time.Now()
		if _, err := mgr.StartTurn(context.Background(), "auth_r5_to", sess.SessionID, TurnStartRequest{Prompt: "silent-turn-start"}); err == nil {
			t.Fatal("expected StartTurn timeout error on silent runtime")
		}
		if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
			t.Fatalf("StartTurn hung past bounded codexTurnStartTimeout: %v", elapsed)
		}
		if _, err := mgr.StartTurn(context.Background(), "auth_r5_to", sess.SessionID, TurnStartRequest{Prompt: "after-timeout"}); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("expected timed-out session retired fail-closed, got %v", err)
		}
	})

	// 3. Validating terminal notifications in pre-ack/post-bind FIFO queue:
	//    (a) malformed "error" frame does NOT discard a subsequent valid turn/completed;
	//    (b) malformed "turn/completed" fails closed (emits turn.failed and retires session).
	t.Run("malformed_error_keeps_queue_and_malformed_completed_fails_closed", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		// (a) Malformed "error" followed by valid turn/completed completes cleanly.
		sessA, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r5_term",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, subA, _, hubA, err := mgr.SubscribeEvents("auth_r5_term", sessA.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hubA.Unsubscribe(subA)
		if _, err := mgr.StartTurn(context.Background(), "auth_r5_term", sessA.SessionID, TurnStartRequest{Prompt: "pre-ack-malformed-error-then-complete"}); err != nil {
			t.Fatalf("StartTurn(pre-ack-malformed-error-then-complete): %v", err)
		}
		deadlineA := time.After(3 * time.Second)
		for {
			select {
			case ev := <-subA.ch:
				if ev.Type == EventTurnCompleted {
					goto checkMalformedCompleted
				}
			case <-deadlineA:
				t.Fatal("timed out waiting for valid turn.completed after malformed error notification")
			}
		}

	checkMalformedCompleted:
		// (b) Malformed turn/completed emits turn.failed(invalid_turn_completed) and retires session.
		sessB, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r5_term",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, subB, _, hubB, err := mgr.SubscribeEvents("auth_r5_term", sessB.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hubB.Unsubscribe(subB)
		if _, err := mgr.StartTurn(context.Background(), "auth_r5_term", sessB.SessionID, TurnStartRequest{Prompt: "pre-ack-malformed-completed"}); err != nil {
			t.Fatalf("StartTurn(pre-ack-malformed-completed): %v", err)
		}
		sawInvalidCompleted := false
		deadlineB := time.After(3 * time.Second)
		for !sawInvalidCompleted {
			select {
			case ev := <-subB.ch:
				if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "invalid_turn_completed") {
					sawInvalidCompleted = true
				}
			case <-deadlineB:
				t.Fatal("timed out waiting for invalid_turn_completed turn.failed")
			}
		}
		retireDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(retireDeadline) {
			if _, err := mgr.StartTurn(context.Background(), "auth_r5_term", sessB.SessionID, TurnStartRequest{Prompt: "after-malformed"}); errors.Is(err, ErrSessionNotFound) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("expected session retired fail-closed after malformed turn/completed")
	})

	// 4. Retaining interruptOnce ownership after timeout: a timed-out
	//    turn/interrupt MUST NOT allow a second turn/interrupt for the same turn ID.
	t.Run("interrupt_timeout_retains_ownership_no_second_rpc", func(t *testing.T) {
		wsDir := canonicalTempDir(t)
		interruptLogPath := filepath.Join(t.TempDir(), "interrupt_timeout.log")
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv: []string{
				"GO_WANT_CODEX_HELPER=1",
				"CODEX_INTERRUPT_LOG=" + interruptLogPath,
				"CODEX_SLOW_INTERRUPT_MS=250",
			},
		})
		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_r5_int_retain",
			WorkspaceDir:          wsDir,
			Action:                ActionQueryAssist,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			DeveloperInstructions: "Read-only instructions",
		}, CallbackFuncs{})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer h.Close(context.Background())

		rtTurnID, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_int_retain", Prompt: "slow-turn-start"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		// First CancelTurn times out at 50ms while helper takes 250ms to reply.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err1 := h.CancelTurn(shortCtx, rtTurnID)
		shortCancel()
		if !errors.Is(err1, errTurnInterruptAmbiguous) {
			t.Fatalf("first CancelTurn err = %v, want errTurnInterruptAmbiguous", err1)
		}

		// Second CancelTurn with fresh 2s context MUST join the retained ambiguous
		// outcome and MUST NOT dispatch a second turn/interrupt RPC!
		freshCtx, freshCancel := context.WithTimeout(context.Background(), 2*time.Second)
		err2 := h.CancelTurn(freshCtx, rtTurnID)
		freshCancel()
		if !errors.Is(err2, errTurnInterruptAmbiguous) {
			t.Fatalf("second CancelTurn err = %v, want errTurnInterruptAmbiguous", err2)
		}

		// Wait for helper's first delayed interrupt handler to finish and check log count.
		time.Sleep(320 * time.Millisecond)
		rawLog, err := os.ReadFile(interruptLogPath)
		if err != nil {
			t.Fatalf("read interrupt log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) != 1 || lines[0] != rtTurnID {
			t.Fatalf("expected exactly 1 turn/interrupt after timeout, got %d (%q)", len(lines), string(rawLog))
		}
	})
}

func TestCodexRound6SchemasRetirementCancelAmbiguousAndStaleInterrupt(t *testing.T) {
	// 1. Strict Codex TurnStatus & ErrorNotification schema validation.
	t.Run("strict_turn_status_and_error_notification_schemas", func(t *testing.T) {
		for _, valid := range []string{
			`{"threadId":"t1","turn":{"id":"c1","status":"completed"}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"interrupted"}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"failed","error":{"message":"boom"}}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"completed","error":null}}`,
		} {
			if _, _, ok := parseCodexTurnCompleted(json.RawMessage(valid)); !ok {
				t.Errorf("parseCodexTurnCompleted(%s) = false, want true", valid)
			}
		}
		for _, invalid := range []string{
			`{"threadId":"t1","turn":{"id":"c1"}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":null}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"inProgress"}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"unknownStatus"}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":""}}`,
			`{"threadId":"t1","turn":{"id":"c1","status":"failed","error":{"code":123}}}`,
		} {
			if _, _, ok := parseCodexTurnCompleted(json.RawMessage(invalid)); ok {
				t.Errorf("parseCodexTurnCompleted(%s) = true, want false", invalid)
			}
		}

		// ErrorNotification MUST require explicit boolean willRetry AND non-null error object with string message.
		if wr, te, ok := parseCodexErrorNotification(json.RawMessage(`{"threadId":"t1","turnId":"c1","willRetry":false,"error":{"message":"fatal"}}`)); !ok || wr || te == nil || te.Message != "fatal" {
			t.Fatalf("valid ErrorNotification rejected: (%v, %+v, %v)", wr, te, ok)
		}
		for _, invalidErr := range []string{
			`{"threadId":"t1","turnId":"c1","error":{"message":"missing willRetry"}}`,
			`{"threadId":"t1","turnId":"c1","willRetry":false}`,
			`{"threadId":"t1","turnId":"c1","willRetry":false,"error":null}`,
			`{"threadId":"t1","turnId":"c1","willRetry":false,"error":{}}`,
			`{"threadId":"t1","turnId":"c1","willRetry":"false","error":{"message":"str willRetry"}}`,
		} {
			if _, _, ok := parseCodexErrorNotification(json.RawMessage(invalidErr)); ok {
				t.Errorf("parseCodexErrorNotification(%s) = true, want false", invalidErr)
			}
			if kind := classifyCodexTerminalNotification("error", json.RawMessage(invalidErr)); kind != codexTerminalNone {
				t.Errorf("classifyCodexTerminalNotification(error, %s) = %v, want non-terminal", invalidErr, kind)
			}
		}
	})

	// 2. Unreadable/missing turn.id on live turn/completed while a turn is active
	//    MUST fail closed (claim retirement BEFORE emitting invalid_turn_completed)
	//    instead of silently dropping it and stranding the session busy.
	t.Run("missing_turn_id_on_turn_completed_retires_fail_closed", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r6_noid",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r6_noid", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		if _, err := mgr.StartTurn(context.Background(), "auth_r6_noid", sess.SessionID, TurnStartRequest{Prompt: "live-completed-missing-turn-id"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		sawInvalid := false
		deadline := time.After(3 * time.Second)
		for !sawInvalid {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "invalid_turn_completed") {
					sawInvalid = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for invalid_turn_completed on missing turn.id")
			}
		}
		retireDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(retireDeadline) {
			if _, err := mgr.StartTurn(context.Background(), "auth_r6_noid", sess.SessionID, TurnStartRequest{Prompt: "after-retire"}); errors.Is(err, ErrSessionNotFound) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("expected session retired fail-closed after missing-turnId turn/completed")
	})

	// 3. Explicit SessionManager.CancelTurn hitting turn/interrupt timeout
	//    (errTurnInterruptAmbiguous) MUST retire the session cleanly while that
	//    generation owns it rather than stranding it permanently busy.
	t.Run("explicit_cancel_ambiguous_retires_session", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_SLOW_INTERRUPT_MS=300"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r6_can",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.StartTurn(context.Background(), "auth_r6_can", sess.SessionID, TurnStartRequest{Prompt: "slow-turn-start"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, cErr := mgr.CancelTurn(cancelCtx, "auth_r6_can", sess.SessionID)
		cancel()
		if cErr == nil {
			t.Fatal("expected explicit CancelTurn to return error on interrupt timeout")
		}
		// Session MUST be retired cleanly (ErrSessionNotFound), NOT stranded ErrTurnInProgress!
		if _, err := mgr.StartTurn(context.Background(), "auth_r6_can", sess.SessionID, TurnStartRequest{Prompt: "after-cancel"}); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("expected retired session (ErrSessionNotFound) after ambiguous CancelTurn, got %v", err)
		}
	})

	// 4. Atomic turn-scoped retirement handoff: OnTurnTransportRetire passes
	//    publicTurnID to SessionManager.closeSessionIfPublicTurnOwns, refusing
	//    to close a session if a different publicTurnID now owns it, and setting
	//    h.retiring=true blocks any subsequent StartTurn on h immediately.
	t.Run("atomic_turn_scoped_retirement_handoff", func(t *testing.T) {
		var retiredPubID, retiredReason string
		h := &codexSessionHandle{
			activeTurnID:        "rt_1",
			activePublicTurnID:  "pub_1",
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		h.OnTurnTransportRetire(func(publicTurnID, reason string) {
			retiredPubID = publicTurnID
			retiredReason = reason
		})
		h.retireTransportIfTurnOwns("rt_1", 0, "pub_1", "turn_cancel_failed")
		h.emitter.WaitDrained()
		if retiredPubID != "pub_1" || retiredReason != "turn_cancel_failed" {
			t.Fatalf("OnTurnTransportRetire got (%q, %q), want (pub_1, turn_cancel_failed)", retiredPubID, retiredReason)
		}
		if _, err := h.StartTurn(context.Background(), TurnStartRequest{Prompt: "blocked"}); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("expected retiring handle to reject StartTurn with ErrSessionClosed, got %v", err)
		}
	})

	// 5. interruptOnce verifies activeTurnID == turnID before creating an entry
	//    or touching RPC, so a stale cancel after cache eviction returns errNoActiveTurn.
	t.Run("interrupt_once_rejects_stale_non_active_turn_id", func(t *testing.T) {
		h := &codexSessionHandle{
			activeTurnID:        "rt_current_2",
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		if err := h.interruptOnce(context.Background(), "rt_evicted_1", 0, ""); !errors.Is(err, errNoActiveTurn) {
			t.Fatalf("interruptOnce(stale) = %v, want errNoActiveTurn", err)
		}
		if len(h.interrupts) != 0 {
			t.Fatalf("stale interruptOnce must not populate h.interrupts: %+v", h.interrupts)
		}
	})

	// 6. Codex StartTurn honors codexTurnStartTimeout even when outbound stdin
	//    enqueue queue (outCh) is completely saturated!
	t.Run("turn_start_bounds_stalled_outbound_enqueue", func(t *testing.T) {
		origTimeout := codexTurnStartTimeout
		codexTurnStartTimeout = 80 * time.Millisecond
		defer func() { codexTurnStartTimeout = origTimeout }()

		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			pending:    make(map[string]chan rpcCallResult),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
		}
		rpc.outCh <- []byte("{}\n") // saturate outbound queue

		var retired atomic.Bool
		h := &codexSessionHandle{
			rpc:                 rpc,
			threadID:            "thr_1",
			sessionCtx:          context.Background(),
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		h.OnTurnTransportRetire(func(_, _ string) { retired.Store(true) })

		startedAt := time.Now()
		_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_stalled", Prompt: "hello"})
		if !errors.Is(err, errTurnStartAmbiguous) {
			t.Fatalf("StartTurn on saturated queue err = %v, want errTurnStartAmbiguous", err)
		}
		if elapsed := time.Since(startedAt); elapsed > 1*time.Second {
			t.Fatalf("StartTurn hung past codexTurnStartTimeout on saturated queue: %v", elapsed)
		}
		h.emitter.WaitDrained()
		if !retired.Load() {
			t.Fatal("expected saturated turn/start timeout to claim transport retirement")
		}
	})
}

func TestCodexRound7RetirementFIFOCancelEarlyCompleteAndByteBudget(t *testing.T) {
	// 1. Detached retirement vs disconnect cleanup race: even if disconnect
	//    cleanup already cleared sess.turnActive while lastPublicTurnID is still
	//    pub1, closeSessionIfPublicTurnOwns MUST still reclaim the session & quota!
	t.Run("detached_retirement_reclaims_session_after_turn_active_cleared", func(t *testing.T) {
		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{&fakeRuntime{id: "fake", displayName: "Fake", available: true}},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sessInfo, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_race",
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		mgr.mu.Lock()
		ms := mgr.sessions[sessInfo.SessionID]
		mgr.mu.Unlock()
		ms.mu.Lock()
		ms.turnActive = false
		ms.activeTurnID = ""
		ms.lastPublicTurnID = "pub_detached_1"
		ms.mu.Unlock()

		// A stale callback for a DIFFERENT turn ID must NOT close the session.
		if closed := mgr.closeSessionIfPublicTurnOwns(context.Background(), ms, "pub_other_0", "stale"); closed {
			t.Fatal("closeSessionIfPublicTurnOwns erroneously closed session for non-matching lastPublicTurnID")
		}
		// Callback matching lastPublicTurnID when no successor has started MUST close it and free quota!
		if closed := mgr.closeSessionIfPublicTurnOwns(context.Background(), ms, "pub_detached_1", "turn_start_ambiguous"); !closed {
			t.Fatal("expected closeSessionIfPublicTurnOwns to reclaim session matching lastPublicTurnID")
		}
		if _, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_race",
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		}); err != nil {
			t.Fatalf("quota slot not reclaimed after detached retirement: %v", err)
		}

		// Retiring codexSessionHandle.CancelTurn MUST return errSessionRetired (not errNoActiveTurn).
		ch := &codexSessionHandle{
			retiring:            true,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		if err := ch.CancelTurn(context.Background(), "pub_1"); !errors.Is(err, errSessionRetired) {
			t.Fatalf("retiring CancelTurn = %v, want errSessionRetired", err)
		}
	})

	// 2. FIFO ordering of unreadable/duplicate-ID turn/completed:
	//    (a) Valid buffered turn/completed BEFORE malformed-ID turn/completed -> clean turn.completed wins!
	//    (b) Duplicate-ID turn/completed -> flagged unreadable and fails closed instead of silently discarding!
	t.Run("fifo_unreadable_and_duplicate_id_turn_completed", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		// (a) Valid buffered turn/completed followed by unreadable-ID turn/completed -> clean completion!
		sessA, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_fifo",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, subA, _, hubA, err := mgr.SubscribeEvents("auth_r7_fifo", sessA.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hubA.Unsubscribe(subA)
		if _, err := mgr.StartTurn(context.Background(), "auth_r7_fifo", sessA.SessionID, TurnStartRequest{Prompt: "pre-ack-valid-then-malformed-id"}); err != nil {
			t.Fatalf("StartTurn(pre-ack-valid-then-malformed-id): %v", err)
		}
		deadlineA := time.After(3 * time.Second)
		for {
			select {
			case ev := <-subA.ch:
				if ev.Type == EventTurnFailed {
					t.Fatalf("valid buffered turn/completed should have won before later malformed-ID frame: %s", string(ev.Payload))
				}
				if ev.Type == EventTurnCompleted {
					goto checkDupID
				}
			case <-deadlineA:
				t.Fatal("timed out waiting for clean turn.completed before malformed-ID frame")
			}
		}

	checkDupID:
		// (b) Duplicate-ID turn/completed MUST be flagged unreadable and fail closed cleanly!
		sessB, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_fifo",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, subB, _, hubB, err := mgr.SubscribeEvents("auth_r7_fifo", sessB.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hubB.Unsubscribe(subB)
		if _, err := mgr.StartTurn(context.Background(), "auth_r7_fifo", sessB.SessionID, TurnStartRequest{Prompt: "live-duplicate-id-completed"}); err != nil {
			t.Fatalf("StartTurn(live-duplicate-id-completed): %v", err)
		}
		sawInvalid := false
		deadlineB := time.After(3 * time.Second)
		for !sawInvalid {
			select {
			case ev := <-subB.ch:
				if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "invalid_turn_completed") {
					sawInvalid = true
				}
			case <-deadlineB:
				t.Fatal("timed out waiting for invalid_turn_completed on duplicate-ID turn/completed")
			}
		}
		retireDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(retireDeadline) {
			if _, err := mgr.StartTurn(context.Background(), "auth_r7_fifo", sessB.SessionID, TurnStartRequest{Prompt: "after-dup"}); errors.Is(err, ErrSessionNotFound) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("expected session retired fail-closed after duplicate-ID turn/completed")
	})

	// 3. Pre-canceled CancelTurn context strictly BEFORE enqueue MUST preserve
	//    context.Canceled (NOT errTurnInterruptAmbiguous) and MUST NOT retire a healthy session!
	t.Run("pre_canceled_cancel_turn_preserves_healthy_session", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_precan",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.StartTurn(context.Background(), "auth_r7_precan", sess.SessionID, TurnStartRequest{Prompt: "slow-turn-start"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		preCanceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := mgr.CancelTurn(preCanceledCtx, "auth_r7_precan", sess.SessionID); err == nil {
			t.Fatal("expected pre-canceled CancelTurn to return error")
		}

		// Session MUST still be alive — a fresh CancelTurn with valid ctx succeeds!
		if ok, err := mgr.CancelTurn(context.Background(), "auth_r7_precan", sess.SessionID); err != nil || !ok {
			t.Fatalf("fresh CancelTurn after pre-canceled attempt failed (session erroneously retired?): ok=%v err=%v", ok, err)
		}
	})

	// 4. StartTurn early-cancel handoff where turn completes cleanly STRICTLY
	//    AFTER stillActive==true and BEFORE interruptOnce acquires h.mu ->
	//    interruptOnce returns errNoActiveTurn, and completeStart returns (turnID, nil)!
	t.Run("early_cancel_after_clean_completion_returns_success", func(t *testing.T) {
		barrierDir := t.TempDir()
		readyPath := filepath.Join(barrierDir, "turn_start_ready")
		releasePath := filepath.Join(barrierDir, "turn_start_release")

		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv: []string{
				"GO_WANT_CODEX_HELPER=1",
				"CODEX_TURN_START_READY_FILE=" + readyPath,
				"CODEX_TURN_START_RELEASE_FILE=" + releasePath,
			},
		})
		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_r7_early_done",
			WorkspaceDir:          canonicalTempDir(t),
			Action:                ActionQueryAssist,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			DeveloperInstructions: "Read-only instructions",
		}, CallbackFuncs{})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close(context.Background())

		ch := h.(*codexSessionHandle)
		hookRan := false
		ch.beforeEarlyInterrupt = func() {
			hookRan = true
			// Deliver valid turn/completed strictly AFTER stillActive==true and
			// BEFORE interruptOnce runs so interruptOnce hits errNoActiveTurn!
			ch.mu.Lock()
			tid := ch.activeTurnID
			thrID := ch.threadID
			ch.mu.Unlock()
			raw, _ := json.Marshal(map[string]any{
				"threadId": thrID,
				"turn":     map[string]any{"id": tid, "status": "completed"},
			})
			ch.handleNotification("turn/completed", raw)
		}

		startResCh := make(chan struct {
			id  string
			err error
		}, 1)
		go func() {
			id, sErr := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_early_done", Prompt: "slow-turn-start"})
			startResCh <- struct {
				id  string
				err error
			}{id: id, err: sErr}
		}()

		// Deterministically wait until the helper has received turn/start.
		readyDeadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(readyPath); err == nil {
				break
			}
			if time.Now().After(readyDeadline) {
				t.Fatal("timed out waiting for helper turn/start ready barrier")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := h.CancelTurn(context.Background(), "pub_early_done"); err != nil {
			t.Fatalf("mid-start CancelTurn: %v", err)
		}
		if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
			t.Fatalf("write release barrier: %v", err)
		}

		res := <-startResCh
		if !hookRan {
			t.Fatal("expected beforeEarlyInterrupt hook to run inside completeStart")
		}
		if res.err != nil || res.id == "" {
			t.Fatalf("expected clean StartTurn success when interruptOnce returned errNoActiveTurn, got (%q, %v)", res.id, res.err)
		}
	})

	// 5. Aggregate byte budget (default 4 MiB) triggers fail-closed overflow with
	//    only a handful of large frames (far below 256-frame count cap).
	t.Run("aggregate_byte_budget_overflow_fails_closed", func(t *testing.T) {
		if maxCodexQueueBytes != 4*1024*1024 {
			t.Fatalf("default maxCodexQueueBytes = %d, want 4 MiB", maxCodexQueueBytes)
		}
		origBytes := maxCodexQueueBytes
		maxCodexQueueBytes = 512
		defer func() { maxCodexQueueBytes = origBytes }()

		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r7_bytes",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r7_bytes", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		if _, err := mgr.StartTurn(context.Background(), "auth_r7_bytes", sess.SessionID, TurnStartRequest{Prompt: "pre-ack-byte-overflow"}); err == nil {
			t.Fatal("expected pre-ack aggregate byte overflow to fail StartTurn")
		}
		sawOverflow := false
		deadline := time.After(3 * time.Second)
		for !sawOverflow {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "notification_buffer_overflow") {
					sawOverflow = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for byte-budget notification_buffer_overflow turn.failed")
			}
		}
	})
}

func TestCodexRound8RetiringCancelForeignThreadIDAndFirstTurnPreCancel(t *testing.T) {
	// 1. CancelTurn checks h.retiring BEFORE h.closed so malformed-completion
	//    retirement (retiring=true && closed=true) returns errSessionRetired, NOT nil.
	t.Run("cancel_turn_checks_retiring_before_closed", func(t *testing.T) {
		h := &codexSessionHandle{
			retiring:            true,
			closed:              true,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		if err := h.CancelTurn(context.Background(), "pub_1"); !errors.Is(err, errSessionRetired) {
			t.Fatalf("Codex CancelTurn(retiring&&closed) = %v, want errSessionRetired", err)
		}
	})

	// 2. Duplicate or wrong-case threadId on turn/completed MUST NOT be classified
	//    as foreign via permissive json.Unmarshal — it must fail closed!
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "duplicate_thread_id_completed", prompt: "live-dup-thread-id-completed"},
		{name: "wrong_case_thread_id_completed", prompt: "live-wrong-case-thread-id-completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := NewCodexRuntime(CodexRuntimeConfig{
				Binary:    os.Args[0],
				ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
				ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
			})
			mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.CloseAll(context.Background(), "done")

			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r8_thr",
				AdapterID:     "codex",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			_, sub, _, hub, err := mgr.SubscribeEvents("auth_r8_thr", sess.SessionID, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer hub.Unsubscribe(sub)

			if _, err := mgr.StartTurn(context.Background(), "auth_r8_thr", sess.SessionID, TurnStartRequest{Prompt: tc.prompt}); err != nil {
				t.Fatalf("StartTurn: %v", err)
			}
			sawInvalid := false
			deadline := time.After(3 * time.Second)
			for !sawInvalid {
				select {
				case ev := <-sub.ch:
					if ev.Type == EventTurnFailed && strings.Contains(string(ev.Payload), "invalid_turn_completed") {
						sawInvalid = true
					}
				case <-deadline:
					t.Fatalf("%s: timed out waiting for invalid_turn_completed (may have been discarded as foreign)", tc.name)
				}
			}
			retireDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(retireDeadline) {
				if _, err := mgr.StartTurn(context.Background(), "auth_r8_thr", sess.SessionID, TurnStartRequest{Prompt: "after"}); errors.Is(err, ErrSessionNotFound) {
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
			t.Fatalf("%s: expected session retired fail-closed", tc.name)
		})
	}

	// 3. Pre-canceled first StartTurn on Codex does NOT consume turnCount==0, so
	//    the subsequent real StartTurn still receives the session's initialContext!
	t.Run("first_turn_pre_cancel_preserves_initial_context", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		doneCh := make(chan EventType, 4)
		h, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID:             "sess_r8_first_precan",
			WorkspaceDir:          canonicalTempDir(t),
			Action:                ActionQueryAssist,
			Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			DeveloperInstructions: "Read-only instructions",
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
		if _, err := h.StartTurn(preCtx, TurnStartRequest{TurnID: "pub_0", Prompt: "require-initial-context"}); !errors.Is(err, errTurnStartRejected) {
			t.Fatalf("expected pre-canceled StartTurn to return errTurnStartRejected, got %v", err)
		}

		// Real first turn: helper verifies "query_error" initialContext is present!
		if _, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_1", Prompt: "require-initial-context"}); err != nil {
			t.Fatalf("real StartTurn after pre-canceled first turn failed: %v", err)
		}
		select {
		case evType := <-doneCh:
			if evType != EventTurnCompleted {
				t.Fatalf("expected EventTurnCompleted (initialContext preserved), got %s", evType)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn.completed")
		}
	})
}

func TestCodexRound9StrictThreadIDRequired(t *testing.T) {
	// 1. Non-terminal notifications (turn/started, item/agentMessage/delta, error)
	//    with absent, null, or empty threadId MUST NEVER be attributed to active turn.
	t.Run("missing_null_empty_thread_id_never_attributed_to_active_turn", func(t *testing.T) {
		emitted := 0
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_strict_codex",
			threadID:             "thr_real_1",
			activeTurnID:         "rt_turn_1",
			activePublicTurnID:   "pub_turn_1",
			sessionCtx:           context.Background(),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			interrupts:           make(map[string]*codexInterruptState),
			callbacks: CallbackFuncs{
				EmitFunc: func(_ BridgeEvent) {
					emitted++
				},
			},
		}

		badNotifs := []struct {
			method string
			params string
		}{
			{"turn/started", `{"turn":{"id":"rt_turn_1"}}`},
			{"turn/started", `{"threadId":null,"turn":{"id":"rt_turn_1"}}`},
			{"turn/started", `{"threadId":"","turn":{"id":"rt_turn_1"}}`},
			{"item/agentMessage/delta", `{"turnId":"rt_turn_1","itemId":"m1","delta":"ABSENT_TID"}`},
			{"item/agentMessage/delta", `{"threadId":null,"turnId":"rt_turn_1","itemId":"m1","delta":"NULL_TID"}`},
			{"item/agentMessage/delta", `{"threadId":"","turnId":"rt_turn_1","itemId":"m1","delta":"EMPTY_TID"}`},
			{"item/agentMessage/delta", `{"threadId":"   ","turnId":"rt_turn_1","itemId":"m1","delta":"SPACE_TID"}`},
			{"error", `{"turnId":"rt_turn_1","willRetry":false,"error":{"message":"err"}}`},
		}
		for _, tc := range badNotifs {
			h.handleNotification(tc.method, json.RawMessage(tc.params))
		}
		if emitted != 0 {
			t.Fatalf("expected 0 emitted events for missing/null/empty threadId notifications, got %d", emitted)
		}

		// Approval requests with absent, null, empty, or wrong-case threadId MUST decline fail-closed!
		requested := 0
		h.callbacks = CallbackFuncs{
			RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
				requested++
				return ApprovalDecision{Decision: ApprovalApprove}, nil
			},
		}
		for _, raw := range []string{
			`{"turnId":"rt_turn_1","itemId":"c1","command":"ls"}`,
			`{"threadId":null,"turnId":"rt_turn_1","itemId":"c1","command":"ls"}`,
			`{"threadId":"","turnId":"rt_turn_1","itemId":"c1","command":"ls"}`,
			`{"ThreadId":"thr_real_1","turnId":"rt_turn_1","itemId":"c1","command":"ls"}`,
		} {
			res, rpcErr := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", json.RawMessage(raw))
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr for %s: %+v", raw, rpcErr)
			}
			if res.(map[string]any)["decision"] != "decline" {
				t.Fatalf("expected decline for %s, got %#v", raw, res)
			}
		}
		if requested != 0 {
			t.Fatalf("expected 0 RequestApproval calls for invalid threadId, got %d", requested)
		}
	})

	// 2. turn/completed with absent, null, or empty threadId MUST fail closed via
	//    invalid_turn_completed and retire the session (NEVER succeed or be ignored!).
	for _, tc := range []struct {
		name   string
		params string
	}{
		{name: "absent_thread_id_completed", params: `{"turn":{"id":"rt_turn_1","status":"completed"}}`},
		{name: "null_thread_id_completed", params: `{"threadId":null,"turn":{"id":"rt_turn_1","status":"completed"}}`},
		{name: "empty_thread_id_completed", params: `{"threadId":"","turn":{"id":"rt_turn_1","status":"completed"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failedMu sync.Mutex
			var failedCode string
			retiredCh := make(chan struct{}, 1)
			h := &codexSessionHandle{
				redactor:             newSecretRedactor(),
				sessionID:            "sess_strict_comp",
				threadID:             "thr_real_1",
				activeTurnID:         "rt_turn_1",
				activePublicTurnID:   "pub_turn_1",
				sessionCtx:           context.Background(),
				turnTerminalEmitted:  make(map[[32]byte]struct{}),
				streamedMessageItems: make(map[[32]byte]struct{}),
				approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
				interrupts:           make(map[string]*codexInterruptState),
				onTransportGone: func() {
					select {
					case retiredCh <- struct{}{}:
					default:
					}
				},
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						if ev.Type == EventTurnFailed {
							var p struct {
								Code string `json:"code"`
							}
							_ = json.Unmarshal(ev.Payload, &p)
							failedMu.Lock()
							failedCode = p.Code
							failedMu.Unlock()
						}
					},
				},
			}
			h.handleNotification("turn/completed", json.RawMessage(tc.params))
			h.waitTerminalEmits()
			failedMu.Lock()
			gotCode := failedCode
			failedMu.Unlock()
			if gotCode != "invalid_turn_completed" {
				t.Fatalf("%s: failedCode = %q, want invalid_turn_completed", tc.name, gotCode)
			}
			retired := false
			select {
			case <-retiredCh:
				retired = true
			case <-time.After(2 * time.Second):
			}
			h.mu.Lock()
			isRetiring := h.retiring
			h.mu.Unlock()
			if !retired || !isRetiring {
				t.Fatalf("%s: expected session retirement (retired=%v h.retiring=%v)", tc.name, retired, isRetiring)
			}
		})
	}
}

func TestCodexRound10IsolatedMCPArgsBlockedCancelAndPreInstallWindow(t *testing.T) {
	// 1. Per-session random server key + env-var indirection prevents saved
	//    [mcp_servers.controlhub] config merges, sets required=true, excludes
	//    both random and standard CONTROLHUB_* vars from shell env, and keeps
	//    secret token values completely off CLI argv.
	t.Run("per_session_isolated_mcp_server_key_and_env_flags", func(t *testing.T) {
		iso1, err := newCodexMCPIsolation()
		if err != nil {
			t.Fatal(err)
		}
		iso2, err := newCodexMCPIsolation()
		if err != nil {
			t.Fatal(err)
		}
		if iso1.ServerName == iso2.ServerName || iso1.TokenEnv == iso2.TokenEnv || iso1.URLEnv == iso2.URLEnv {
			t.Fatalf("expected unique per-session isolation keys, got %+v and %+v", iso1, iso2)
		}
		if !strings.HasPrefix(iso1.ServerName, "controlhub_bridge_") || len(iso1.ServerName) != len("controlhub_bridge_")+24 {
			t.Fatalf("unexpected ServerName format: %q", iso1.ServerName)
		}
		if !strings.HasPrefix(iso1.TokenEnv, "CONTROLHUB_BRIDGE_TOKEN_") || !strings.HasPrefix(iso1.URLEnv, "CONTROLHUB_BRIDGE_SECRET_URL_") {
			t.Fatalf("unexpected isolation env names (must contain TOKEN/SECRET for Codex default excludes): %+v", iso1)
		}

		adapter := NewCodexRuntime(CodexRuntimeConfig{Binary: "codex"})
		secretTok := "chmp_never_on_argv_secret_999"
		args := adapter.buildSpawnArgs(MCPConfig{
			Command:               "/opt/bin/controlhub-mcp",
			BinarySHA256:          strings.Repeat("a", 64),
			URL:                   "http://127.0.0.1:8080",
			PersonalToken:         secretTok,
			AllowedTools:          []string{"list_targets", "describe_table"},
			AllowInsecureLoopback: true,
		}, iso1)
		joined := strings.Join(args, " ")
		if strings.Contains(joined, secretTok) {
			t.Fatalf("secret token appeared in argv: %s", joined)
		}
		if strings.Contains(joined, "mcp_servers.controlhub.") {
			t.Fatalf("static mcp_servers.controlhub.* key must never be used: %s", joined)
		}
		if strings.Contains(joined, "shell_environment_policy.exclude") {
			t.Fatalf("must never overwrite operator shell_environment_policy.exclude: %s", joined)
		}
		for _, want := range []string{
			"shell_environment_policy.ignore_default_excludes=false",
			"mcp_servers." + iso1.ServerName + `.command="/opt/bin/controlhub-mcp"`,
			"mcp_servers." + iso1.ServerName + `.args=["--allowed-tools=list_targets,describe_table","--token-env=` + iso1.TokenEnv + `","--url-env=` + iso1.URLEnv + `","--allow-insecure-loopback"]`,
			"mcp_servers." + iso1.ServerName + `.env_vars=["` + iso1.TokenEnv + `","` + iso1.URLEnv + `"]`,
			"mcp_servers." + iso1.ServerName + ".required=true",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing expected Codex spawn arg %q in:\n%s", want, joined)
			}
		}

		// When MCP is disabled, ZERO shell_environment_policy.* flags may be passed
		// so the operator's ~/.codex/config.toml shell_environment_policy table is
		// preserved completely untouched.
		argsNoMCP := adapter.buildSpawnArgs(MCPConfig{}, codexMCPIsolation{})
		joinedNoMCP := strings.Join(argsNoMCP, " ")
		if strings.Contains(joinedNoMCP, "shell_environment_policy") {
			t.Fatalf("unexpected shell_environment_policy flag when MCP disabled: %s", joinedNoMCP)
		}
	})

	// 2. Codex CancelTurn MUST NOT cancel pending approvals if turn/interrupt
	//    fails to enqueue before caller ctx expires (blocked outbound write queue).
	t.Run("blocked_enqueue_cancel_turn_preserves_pending_approvals", func(t *testing.T) {
		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
			pending:    make(map[string]chan rpcCallResult),
		}
		rpc.outCh <- []byte("{}\n")

		h := &codexSessionHandle{
			rpc:                 rpc,
			redactor:            newSecretRedactor(),
			sessionID:           "sess_codex_blocked_cancel",
			threadID:            "thr_blocked_1",
			activeTurnID:        "rt_blocked_1",
			activePublicTurnID:  "pub_blocked_1",
			sessionCtx:          context.Background(),
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
		}

		apprCtx, cleanup, ok := h.registerApprovalCancel(context.Background(), "rt_blocked_1", 0, "")
		if !ok {
			t.Fatal("registerApprovalCancel failed")
		}
		defer cleanup()

		cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		err := h.CancelTurn(cancelCtx, "rt_blocked_1")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked-enqueue Codex CancelTurn = %v, want context.DeadlineExceeded", err)
		}
		if apprCtx.Err() != nil {
			t.Fatalf("pending Codex approval was erroneously canceled before turn/interrupt enqueued: %v", apprCtx.Err())
		}
		h.mu.Lock()
		_, stillTracked := h.interrupts["rt_blocked_1"]
		h.mu.Unlock()
		if stillTracked {
			t.Fatal("expected pre-enqueue failed interrupt to release ownership in h.interrupts")
		}
	})

	// 3. SessionManager.CancelTurn invoked during the pre-install StartTurn window
	//    (adapter hasn't registered activeTurnID yet and returns errNoActiveTurn)
	//    MUST return canceled=true and cancel the turn immediately once it binds!
	t.Run("session_manager_cancel_during_pre_install_turn_starting_window", func(t *testing.T) {
		inPreInstall := make(chan struct{})
		releaseBind := make(chan struct{})
		canceledBoundCh := make(chan string, 1)

		var boundMu sync.Mutex
		boundRuntimeID := ""

		rt := &fakeRuntime{
			id:          "fake",
			displayName: "Fake",
			available:   true,
			onStart: func(_ SessionStartRequest, _ SessionCallbacks) (*fakeSessionHandle, error) {
				return &fakeSessionHandle{
					onStartTurn: func(_ context.Context, _ TurnStartRequest, _ SessionCallbacks) (string, error) {
						close(inPreInstall)
						<-releaseBind
						boundMu.Lock()
						boundRuntimeID = "rt_bound_after_cancel"
						boundMu.Unlock()
						return "rt_bound_after_cancel", nil
					},
					onCancelTurn: func(_ context.Context, turnID string, _ SessionCallbacks) error {
						boundMu.Lock()
						cur := boundRuntimeID
						boundMu.Unlock()
						if cur == "" {
							// Adapter hasn't installed the turn yet!
							return errNoActiveTurn
						}
						canceledBoundCh <- turnID
						return nil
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
			AuthSessionID: "auth_preinstall",
			AdapterID:     "fake",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}

		startErrCh := make(chan error, 1)
		go func() {
			_, sErr := mgr.StartTurn(context.Background(), "auth_preinstall", sess.SessionID, TurnStartRequest{Prompt: "slow-bind"})
			startErrCh <- sErr
		}()

		<-inPreInstall
		canceled, err := mgr.CancelTurn(context.Background(), "auth_preinstall", sess.SessionID)
		if err != nil || !canceled {
			close(releaseBind)
			t.Fatalf("CancelTurn during pre-install window = (%v, %v), want (true, nil)", canceled, err)
		}

		close(releaseBind)
		if sErr := <-startErrCh; sErr != nil {
			t.Fatalf("StartTurn returned unexpected error: %v", sErr)
		}
		select {
		case gotID := <-canceledBoundCh:
			if gotID != "rt_bound_after_cancel" {
				t.Fatalf("canceled runtimeTurnID = %q, want rt_bound_after_cancel", gotID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for deferred CancelTurn once pre-install StartTurn bound")
		}
	})
}

func TestCodexRound11TurnScopedApprovalsDevInstrAndManagerBlockedCancel(t *testing.T) {
	// 1. Delayed turn 1 interrupt resuming AFTER turn 1 completed and turn 2
	//    opened an approval MUST NOT cancel turn 2's approval, and any late
	//    approval arriving for canceled turn 1 MUST be fenced (replied "cancel").
	t.Run("delayed_turn1_interrupt_does_not_cancel_turn2_approval_and_fences_late_turn1_approval", func(t *testing.T) {
		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
			pending:    make(map[string]chan rpcCallResult),
		}
		// Fill outCh so turn 1's interruptOnce blocks inside startCall BEFORE enqueue.
		rpc.outCh <- []byte("{}\n")

		reqCalled := 0
		h := &codexSessionHandle{
			rpc:                 rpc,
			redactor:            newSecretRedactor(),
			sessionID:           "sess_r11_scoped",
			threadID:            "thr_r11_1",
			activeTurnID:        "rt_turn_1",
			activePublicTurnID:  "pub_turn_1",
			sessionCtx:          context.Background(),
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					reqCalled++
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		appr1Ctx, cleanup1, ok1 := h.registerApprovalCancel(context.Background(), "rt_turn_1", 0, "pub_turn_1")
		if !ok1 {
			t.Fatal("registerApprovalCancel(rt_turn_1) failed")
		}
		defer cleanup1()

		// Start turn 1's interruptOnce in a goroutine (blocks trying to reserve a send slot on full outCh).
		intDone := make(chan error, 1)
		go func() {
			intCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			intDone <- h.interruptOnce(intCtx, "rt_turn_1", 0, "pub_turn_1")
		}()

		// Wait until interruptOnce registered h.interrupts["rt_turn_1"] and blocked in ReserveSend.
		waitReg := time.Now().Add(2 * time.Second)
		for {
			h.mu.Lock()
			_, registered := h.interrupts["rt_turn_1"]
			h.mu.Unlock()
			if registered {
				break
			}
			if time.Now().After(waitReg) {
				t.Fatal("timed out waiting for interruptOnce to register rt_turn_1")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Turn 1 now completes cleanly, turn 2 starts, and turn 2 registers an active approval!
		h.mu.Lock()
		h.markTurnTerminalLocked("rt_turn_1")
		h.activeTurnID = "rt_turn_2"
		h.activePublicTurnID = "pub_turn_2"
		h.activeTurnGen = 2
		h.mu.Unlock()

		appr2Ctx, cleanup2, ok2 := h.registerApprovalCancel(context.Background(), "rt_turn_2", 2, "pub_turn_2")
		if !ok2 {
			t.Fatal("registerApprovalCancel(rt_turn_2) failed")
		}
		defer cleanup2()

		// Drain dummy frame and return its send slot so turn 1's delayed interruptOnce
		// unblocks from ReserveSend, revalidates turnGen under h.mu, skips sending a
		// stale turn/interrupt, and returns errNoActiveTurn!
		<-rpc.outCh
		rpc.returnSendSlot()

		if err := <-intDone; !errors.Is(err, errNoActiveTurn) {
			t.Fatalf("delayed interruptOnce(rt_turn_1) after turn 2 started = %v, want errNoActiveTurn", err)
		}
		select {
		case frame := <-rpc.outCh:
			t.Fatalf("stale delayed interruptOnce(rt_turn_1) must not enqueue frame: %s", string(frame))
		default:
		}
		if appr2Ctx.Err() != nil {
			t.Fatalf("SECURITY/ISOLATION BUG: delayed rt_turn_1 interrupt canceled successor rt_turn_2 approval: %v", appr2Ctx.Err())
		}

		// Also verify per-turn cancelTurnApprovals("rt_turn_1") cancels rt_turn_1's
		// approval while leaving successor rt_turn_2's approval completely untouched,
		// and fences late rt_turn_1 approval requests to "cancel" without RequestApproval!
		h.cancelTurnApprovals("rt_turn_1")
		if appr1Ctx.Err() == nil {
			t.Fatal("expected rt_turn_1 approval to be canceled by cancelTurnApprovals(rt_turn_1)")
		}
		if appr2Ctx.Err() != nil {
			t.Fatalf("SECURITY/ISOLATION BUG: cancelTurnApprovals(rt_turn_1) canceled successor rt_turn_2 approval: %v", appr2Ctx.Err())
		}

		// Fence check: late approval request arriving for canceled rt_turn_1 MUST return "cancel"
		// without ever invoking RequestApproval!
		lateParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r11_1",
			"turnId":   "rt_turn_1",
			"itemId":   "cmd_late",
			"command":  "ls",
		})
		res, rpcErr := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", lateParams)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		if res.(map[string]any)["decision"] != "cancel" {
			t.Fatalf("expected decision=cancel for fenced rt_turn_1 approval, got %#v", res)
		}
		if reqCalled != 0 {
			t.Fatalf("expected 0 RequestApproval calls for fenced rt_turn_1, got %d", reqCalled)
		}
	})

	// 2. BuildActionDeveloperInstructions injects exact per-session Codex MCP server name.
	t.Run("codex_developer_instructions_reference_isolated_server_key", func(t *testing.T) {
		srvKey := "controlhub_bridge_0123456789abcdef01234567"
		for _, act := range []Action{ActionQueryAssist, ActionInvestigationDraft, ActionTopologyQA} {
			instr := BuildActionDeveloperInstructions(act, srvKey)
			if !strings.Contains(instr, "'"+srvKey+"'") {
				t.Fatalf("BuildActionDeveloperInstructions(%s) missing %q: %s", act, srvKey, instr)
			}
			if strings.Contains(instr, "'controlhub'") {
				t.Fatalf("BuildActionDeveloperInstructions(%s) erroneously referenced static 'controlhub': %s", act, instr)
			}
		}
	})

	// 3. Manager-level Codex post-delegation blocked-enqueue timeout preserves
	//    pending approvals in BOTH Codex handle and SessionManager.
	t.Run("manager_post_delegation_blocked_enqueue_cancel_preserves_approvals", func(t *testing.T) {
		rpc := &stdioRPCClient{
			outCh:      make(chan []byte, 1),
			closingCh:  make(chan struct{}),
			writerDone: make(chan struct{}),
			done:       make(chan struct{}),
			clientCtx:  context.Background(),
			pending:    make(map[string]chan rpcCallResult),
		}
		rpc.outCh <- []byte("{}\n")

		var handleRef *codexSessionHandle
		var cbRef SessionCallbacks
		rt := &fakeRuntime{
			id:          "codex",
			displayName: "Codex Stub",
			available:   true,
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				cbRef = cb
				handleRef = &codexSessionHandle{
					rpc:                 rpc,
					redactor:            newSecretRedactor(),
					callbacks:           cb,
					sessionID:           req.SessionID,
					threadID:            "thr_mgr_blocked_1",
					activeTurnID:        "rt_mgr_blocked_1",
					sessionCtx:          context.Background(),
					turnTerminalEmitted: make(map[[32]byte]struct{}),
					canceledTurns:       make(map[string]bool),
					approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
					interrupts:          make(map[string]*codexInterruptState),
				}
				return &fakeSessionHandle{
					onStartTurn: func(_ context.Context, turnReq TurnStartRequest, _ SessionCallbacks) (string, error) {
						handleRef.mu.Lock()
						handleRef.activeTurnID = "rt_mgr_blocked_1"
						handleRef.activePublicTurnID = turnReq.TurnID
						handleRef.mu.Unlock()
						return "rt_mgr_blocked_1", nil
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
			AuthSessionID: "auth_codex_mgr_blocked",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_codex_mgr_blocked", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		turnID, err := mgr.StartTurn(context.Background(), "auth_codex_mgr_blocked", sess.SessionID, TurnStartRequest{Prompt: "blocked-q"})
		if err != nil {
			t.Fatal(err)
		}

		handleRef.mu.Lock()
		curGen := handleRef.activeTurnGen
		curPub := handleRef.activePublicTurnID
		handleRef.mu.Unlock()
		apprCtx, cleanup, ok := handleRef.registerApprovalCancel(context.Background(), "rt_mgr_blocked_1", curGen, curPub)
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
				TurnID:  turnID,
				Kind:    ApprovalKindCommand,
				Title:   "Run cmd",
				Command: "ls",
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

		// Synchronize deterministically on actual post-delegation entry into
		// interruptOnce -> h.rpc.startCall (blocking on saturated outCh with
		// pending RPC registered) BEFORE canceling the caller context!
		enteredInterrupt := make(chan struct{})
		handleRef.onInterruptEnqueueEnter = func() {
			close(enteredInterrupt)
		}
		cancelCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelResCh := make(chan struct {
			canceled bool
			err      error
		}, 1)
		go func() {
			cOK, cErr := mgr.CancelTurn(cancelCtx, "auth_codex_mgr_blocked", sess.SessionID)
			cancelResCh <- struct {
				canceled bool
				err      error
			}{canceled: cOK, err: cErr}
		}()

		select {
		case <-enteredInterrupt:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for mgr.CancelTurn to delegate into codex interruptOnce")
		}
		// Give ReserveSend a brief moment to park on the saturated outCh (no
		// pending entry is leaked while blocked pre-reservation!).
		time.Sleep(15 * time.Millisecond)
		cancel()

		cancelRes := <-cancelResCh
		if cancelRes.canceled || !errors.Is(cancelRes.err, context.Canceled) {
			t.Fatalf("blocked-enqueue mgr.CancelTurn = (%v, %v), want (false, context.Canceled)", cancelRes.canceled, cancelRes.err)
		}
		rpc.mu.Lock()
		remainingPending := len(rpc.pending)
		rpc.mu.Unlock()
		if remainingPending != 0 {
			t.Fatalf("expected failed pre-enqueue startCall to clean up pending map, got %d", remainingPending)
		}
		if apprCtx.Err() != nil {
			t.Fatalf("Codex approval ctx erroneously canceled on blocked-enqueue cancel: %v", apprCtx.Err())
		}

		// Manager-owned pending approval MUST stay pending and resolvable!
		if _, err := mgr.ResolveApproval("auth_codex_mgr_blocked", sess.SessionID, approvalID, ApprovalDecision{
			Decision: ApprovalApprove,
		}); err != nil {
			t.Fatalf("ResolveApproval after Codex blocked-enqueue cancel failed: %v", err)
		}
		select {
		case res := <-apprResCh:
			if res.err != nil || res.dec.Decision != ApprovalApprove {
				t.Fatalf("unexpected approval outcome: dec=%+v err=%v", res.dec, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Codex approval outcome")
		}
	})

	// 4. Wire-level ordering invariant through production stdioRPCClient.handleLine:
	//    concurrent Codex commandExecution & fileChange approval resolution +
	//    CancelTurn across 30 iterations MUST NEVER emit decision:"accept" after
	//    a "turn/interrupt" frame on rpc.outCh, and MUST send zero duplicate replies!
	t.Run("wire_ordering_no_codex_accept_after_turn_interrupt", func(t *testing.T) {
		for iter := 0; iter < 30; iter++ {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			inRequest := make(chan struct{})
			startRace := make(chan struct{})
			h := &codexSessionHandle{
				redactor:            newSecretRedactor(),
				sessionID:           "sess_codex_wire",
				threadID:            "thr_wire_1",
				activeTurnID:        "rt_wire_1",
				activePublicTurnID:  "pub_wire_1",
				sessionCtx:          sessionCtx,
				sessionCancel:       sessionCancel,
				turnTerminalEmitted: make(map[[32]byte]struct{}),
				canceledTurns:       make(map[string]bool),
				approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
				interrupts:          make(map[string]*codexInterruptState),
				outboundSem:         make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
						close(inRequest)
						<-startRace
						return ApprovalDecision{Decision: ApprovalApprove}, nil
					},
				},
			}
			rpc := &stdioRPCClient{
				outCh:             make(chan []byte, 8),
				closingCh:         make(chan struct{}),
				writerDone:        make(chan struct{}),
				done:              make(chan struct{}),
				clientCtx:         context.Background(),
				redactor:          newSecretRedactor(),
				allowOmitted:      true,
				pending:           make(map[string]chan rpcCallResult),
				reqSem:            make(chan struct{}, 4),
				onNotificationSeq: h.handleNotificationWithSeq,
				onRequest:         h.handleServerRequest,
			}
			h.rpc = rpc

			method := "item/commandExecution/requestApproval"
			params := map[string]any{"threadId": "thr_wire_1", "turnId": "rt_wire_1", "itemId": "c1", "command": "ls", "cwd": "/tmp"}
			if iter%2 == 1 {
				itemFrame, _ := json.Marshal(map[string]any{
					"method": "item/started",
					"params": map[string]any{
						"threadId": "thr_wire_1",
						"turnId":   "rt_wire_1",
						"item": map[string]any{
							"id":     "f1",
							"type":   "fileChange",
							"status": "inProgress",
							"changes": []map[string]any{
								{"path": "patch.txt", "kind": map[string]any{"type": "update"}, "diff": "+ok\n"},
							},
						},
					},
				})
				if fatal := rpc.handleLine(itemFrame); fatal {
					sessionCancel()
					t.Fatalf("iter %d item/started handleLine returned fatal=true", iter)
				}
				method = "item/fileChange/requestApproval"
				params = map[string]any{"threadId": "thr_wire_1", "turnId": "rt_wire_1", "itemId": "f1", "reason": "patch"}
			}
			rawReqFrame, _ := json.Marshal(map[string]any{
				"id":     "appr_wire_1",
				"method": method,
				"params": params,
			})
			if fatal := rpc.handleLine(rawReqFrame); fatal {
				sessionCancel()
				t.Fatalf("iter %d handleLine returned fatal=true", iter)
			}

			var cancelWG sync.WaitGroup
			cancelWG.Add(1)
			go func() {
				defer cancelWG.Done()
				<-startRace
				// Short timeout is fine: turn/interrupt enqueue is synchronous on outCh;
				// we satisfy its pending reply right after both enqueue paths complete.
				_ = h.CancelTurn(context.Background(), "rt_wire_1")
			}()

			<-inRequest
			close(startRace)

			// Wait until BOTH frames (turn/interrupt + approval reply) are queued,
			// then deliver a valid reply to turn/interrupt so CancelTurn exits cleanly.
			waitTwo := time.Now().Add(2 * time.Second)
			for len(rpc.outCh) < 2 {
				if time.Now().After(waitTwo) {
					sessionCancel()
					t.Fatalf("iter %d timed out waiting for 2 outbound frames (got %d)", iter, len(rpc.outCh))
				}
				time.Sleep(1 * time.Millisecond)
			}
			// Drain in exact FIFO wire order and satisfy the pending turn/interrupt call.
			sawInterrupt := false
			frameCount := 0
			for len(rpc.outCh) > 0 {
				frame := <-rpc.outCh
				frameCount++
				var msg struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Result struct {
						Decision string `json:"decision"`
					} `json:"result"`
				}
				if err := json.Unmarshal(frame, &msg); err != nil {
					sessionCancel()
					t.Fatalf("iter %d invalid outbound frame %s: %v", iter, string(frame), err)
				}
				if msg.Method == "turn/interrupt" {
					sawInterrupt = true
					key, _ := canonicalRPCID(msg.ID)
					rpc.mu.Lock()
					ch := rpc.pending[key]
					delete(rpc.pending, key)
					rpc.mu.Unlock()
					if ch != nil {
						ch <- rpcCallResult{result: json.RawMessage(`{}`)}
					}
					continue
				}
				if sawInterrupt && msg.Result.Decision == "accept" {
					sessionCancel()
					t.Fatalf("iter %d WIRE ORDER VIOLATION (%s): 'accept' approval reply appeared AFTER turn/interrupt: %s", iter, method, string(frame))
				}
			}
			rpc.reqWG.Wait()
			cancelWG.Wait()
			sessionCancel()
			if len(rpc.outCh) != 0 {
				t.Fatalf("iter %d unexpected extra/duplicate outbound frames: %d", iter, len(rpc.outCh))
			}
			if frameCount != 2 || !sawInterrupt {
				t.Fatalf("iter %d expected 2 outbound frames (approval reply + turn/interrupt), got %d (sawInterrupt=%v)", iter, frameCount, sawInterrupt)
			}
		}
	})
}

func TestCodexAdapterEndToEndHTTPAndSSE(t *testing.T) {
	const (
		origin      = "http://localhost:3000"
		pairingCode = "CHB-CODEX-E2E-TEST-CODE"
		tokenSecret = "chmp_codex_e2e_secret_777"
	)
	wsDir := t.TempDir()

	codexRT := NewCodexRuntime(CodexRuntimeConfig{
		Binary:    os.Args[0],
		ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
		ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1", "CODEX_EXPECT_MCP=1", "CODEX_EXPECT_TOKEN=" + tokenSecret, "CODEX_EXPECT_ALLOWED_TOOLS=" + strings.Join(MCPToolsForAction(ActionQueryAssist), ",")},
	})

	srv, err := NewServer(Config{
		AllowedOrigins:    []string{origin},
		Workspaces:        []string{wsDir},
		Runtimes:          []Runtime{codexRT},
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
		SessionToken string             `json:"sessionToken"`
		Capabilities BridgeCapabilities `json:"capabilities"`
	}
	if err := json.Unmarshal(pairBody, &pairData); err != nil {
		t.Fatal(err)
	}
	if !pairData.Capabilities.MCPConfigured || len(pairData.Capabilities.Adapters) != 1 || !pairData.Capabilities.Adapters[0].Available {
		t.Fatalf("unexpected capabilities: %+v", pairData.Capabilities)
	}

	// 2. Create codex session
	sessResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions", origin, pairData.SessionToken, map[string]any{
		"adapter":     "codex",
		"workspaceId": "ws-1",
		"action":      "query_assist",
		"context":     json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error","targetId":12}`),
	})
	sessBody, _ := io.ReadAll(sessResp.Body)
	sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", sessResp.StatusCode, string(sessBody))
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

	// 4. Start turn that triggers interactive approval + streaming SQL suggestion
	turnResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/turns", origin, pairData.SessionToken, map[string]any{
		"prompt": "e2e-approval",
	})
	turnBody, _ := io.ReadAll(turnResp.Body)
	turnResp.Body.Close()
	if turnResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start turn status=%d body=%s", turnResp.StatusCode, string(turnBody))
	}

	// Read frames until approval.requested (session.ready, turn.started, tool.started, tool.progress, approval.requested)
	framesBeforeAppr, _ := readSSEFrames(t, sseResp.Body, 5)
	var approvalID string
	for _, f := range framesBeforeAppr {
		if strings.Contains(f.Data, tokenSecret) {
			t.Fatalf("SSE frame leaked secret: %s", f.Data)
		}
		if f.Event == string(EventApprovalRequested) {
			var env struct {
				Payload struct {
					ApprovalID string `json:"approvalId"`
					Kind       string `json:"kind"`
					Command    string `json:"command"`
				} `json:"payload"`
			}
			if err := json.Unmarshal([]byte(f.Data), &env); err != nil {
				t.Fatal(err)
			}
			approvalID = env.Payload.ApprovalID
			if env.Payload.Kind != "command" || env.Payload.Command != strconv.Quote("git status") {
				t.Fatalf("unexpected approval.requested payload: %s", f.Data)
			}
		}
	}
	if approvalID == "" {
		t.Fatalf("did not receive approval.requested in frames: %+v", framesBeforeAppr)
	}

	// 5. Approve via HTTP endpoint
	apprResp := doBridgeRequest(t, ts.Client(), http.MethodPost, ts.URL+"/v1/sessions/"+sessInfo.SessionID+"/approvals/"+approvalID, origin, pairData.SessionToken, map[string]string{
		"decision": "approve",
	})
	apprResp.Body.Close()
	if apprResp.StatusCode != http.StatusOK {
		t.Fatalf("resolve approval status=%d, want 200", apprResp.StatusCode)
	}

	// Read approval.resolved, tool.completed, message.delta(s), and turn.completed.
	framesAfterAppr := readSSEFramesUntilEvent(t, sseResp.Body, string(EventTurnCompleted))
	var msgText strings.Builder
	var sawCompleted bool
	for _, f := range framesAfterAppr {
		if strings.Contains(f.Data, tokenSecret) {
			t.Fatalf("SSE frame leaked secret: %s", f.Data)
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
	if !strings.Contains(msgText.String(), "SELECT 1") || !sawCompleted {
		t.Fatalf("missing expected post-approval SSE frames (msg=%q): %+v", msgText.String(), framesAfterAppr)
	}

	// 6. Delete session -> session.closed
	delResp := doBridgeRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/v1/sessions/"+sessInfo.SessionID, origin, pairData.SessionToken, nil)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete session status=%d, want 204", delResp.StatusCode)
	}
	closeFrames, _ := readSSEFrames(t, sseResp.Body, 1)
	if len(closeFrames) != 1 || closeFrames[0].Event != string(EventSessionClosed) {
		t.Fatalf("expected session.closed frame, got %+v", closeFrames)
	}
}

func TestCodexRound13Hardening(t *testing.T) {
	// 1. Codex item/fileChange/requestApproval MUST decline fail-closed without
	//    prompting the human when no validated correlated item/started changes
	//    exist, and MUST surface redacted paths, kinds/move_path, and diff preview
	//    when correlated item/started changes are present.
	t.Run("file_change_correlation_fail_closed_and_redacted_summary", func(t *testing.T) {
		const secretTok = "chp_secret_diff_token_999"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var reqCount int
		var gotReq ApprovalRequest
		h := &codexSessionHandle{
			sessionID:           "sess_fc_corr",
			threadID:            "thr_fc_1",
			activeTurnID:        "rt_fc_1",
			activePublicTurnID:  "pub_fc_1",
			redactor:            newSecretRedactor(secretTok),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					reqCount++
					gotReq = req
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		// (a) Uncorrelated fileChange approval -> auto-declined, 0 prompts!
		uncorrParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_fc_1",
			"turnId":   "rt_fc_1",
			"itemId":   "fc_missing",
			"reason":   "blind write",
		})
		res, rErr := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", uncorrParams)
		if rErr != nil {
			t.Fatalf("unexpected rpcErr: %v", rErr)
		}
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("uncorrelated fileChange reply = %#v, want decision=decline", res)
		}
		if reqCount != 0 {
			t.Fatalf("uncorrelated fileChange prompted operator %d times, want 0", reqCount)
		}

		// (b) Malformed item/started (empty changes / invalid kind) -> still fail-closed!
		for _, badItem := range []map[string]any{
			{"id": "fc_bad_1", "type": "fileChange", "changes": []any{}},
			{"id": "fc_bad_2", "type": "fileChange", "changes": []map[string]any{
				{"path": "a.go", "kind": map[string]any{"type": "chmod"}, "diff": "+x"},
			}},
			{"id": "fc_bad_3", "type": "fileChange", "changes": []map[string]any{
				{"path": "", "kind": map[string]any{"type": "add"}, "diff": "+x"},
			}},
		} {
			notifParams, _ := json.Marshal(map[string]any{
				"threadId": "thr_fc_1",
				"turnId":   "rt_fc_1",
				"item":     badItem,
			})
			h.handleNotification("item/started", notifParams)
			apprParams, _ := json.Marshal(map[string]any{
				"threadId": "thr_fc_1",
				"turnId":   "rt_fc_1",
				"itemId":   badItem["id"],
			})
			res, _ = h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", apprParams)
			if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
				t.Fatalf("malformed %v reply = %#v, want decline", badItem["id"], res)
			}
		}
		if reqCount != 0 {
			t.Fatalf("malformed fileChange items prompted operator %d times, want 0", reqCount)
		}

		// (c) Valid item/started with update + move_path + secret in diff -> prompts
		//     operator with redacted paths, kinds, move_path, and diff preview!
		validNotif, _ := json.Marshal(map[string]any{
			"threadId": "thr_fc_1",
			"turnId":   "rt_fc_1",
			"item": map[string]any{
				"id":     "fc_good_1",
				"type":   "fileChange",
				"status": "inProgress",
				"changes": []map[string]any{
					{
						"path": "configs/old.yaml",
						"kind": map[string]any{"type": "update", "move_path": "configs/new.yaml"},
						"diff": "@@ -1 +1 @@\n-token: old\n+token: " + secretTok + "\n",
					},
					{
						"path": "notes.txt",
						"kind": map[string]any{"type": "add", "move_path": nil},
						"diff": "+hello world\n",
					},
				},
			},
		})
		h.handleNotification("item/started", validNotif)

		goodParams, _ := json.Marshal(map[string]any{
			"threadId":  "thr_fc_1",
			"turnId":    "rt_fc_1",
			"itemId":    "fc_good_1",
			"reason":    "Update config with " + secretTok,
			"grantRoot": "/workspace",
		})
		res, rErr = h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", goodParams)
		if rErr != nil {
			t.Fatalf("unexpected rpcErr: %v", rErr)
		}
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("correlated fileChange reply = %#v, want decision=accept", res)
		}
		if reqCount != 1 {
			t.Fatalf("expected 1 operator prompt, got %d", reqCount)
		}
		if gotReq.Kind != ApprovalKindFileChange || !strings.Contains(gotReq.Title, "2 files") || !strings.Contains(gotReq.Title, "configs/old.yaml") {
			t.Fatalf("unexpected fileChange Title/Kind: %+v", gotReq)
		}
		for _, wantSub := range []string{"configs/old.yaml -> configs/new.yaml", "add notes.txt", "+hello world", "Requested write root: /workspace", "[REDACTED]"} {
			if !strings.Contains(gotReq.Detail, wantSub) {
				t.Fatalf("fileChange Detail missing %q:\n%s", wantSub, gotReq.Detail)
			}
		}
		if strings.Contains(gotReq.Title, secretTok) || strings.Contains(gotReq.Detail, secretTok) {
			t.Fatalf("secret leaked in fileChange approval request: title=%q detail=%q", gotReq.Title, gotReq.Detail)
		}
	})

	// 2. Timed-out Codex approval reply enqueue on saturated outCh MUST fail
	//    closed and retire the Codex transport/session.
	t.Run("approval_reply_enqueue_timeout_retires_transport_fail_closed", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		retiredCh := make(chan struct{}, 1)
		eventsCh := make(chan BridgeEvent, 8)
		h := &codexSessionHandle{
			sessionID:           "sess_codex_reply_fail",
			threadID:            "thr_reply_fail_1",
			activeTurnID:        "rt_reply_fail_1",
			activePublicTurnID:  "pub_reply_fail_1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsCh <- ev
				},
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}
		h.OnTransportClosed(func() {
			retiredCh <- struct{}{}
		})
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 1),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			redactor:     newSecretRedactor(),
			allowOmitted: true,
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 4),
			onRequest:    h.handleServerRequest,
		}
		h.rpc = rpc
		// Saturate outCh (with writerDone open!) so the Codex approval reply
		// genuinely times out on approvalReplyEnqueueTimeout (50ms).
		rpc.outCh <- []byte("{}\n")

		startedAt := time.Now()
		rawReqFrame, _ := json.Marshal(map[string]any{
			"id":     "codex_appr_timeout_1",
			"method": "item/commandExecution/requestApproval",
			"params": map[string]any{
				"threadId": "thr_reply_fail_1",
				"turnId":   "rt_reply_fail_1",
				"itemId":   "c_to_1",
				"command":  "ls",
				"cwd":      "/tmp",
			},
		})
		if fatal := rpc.handleLine(rawReqFrame); fatal {
			t.Fatal("handleLine returned fatal=true")
		}

		reqDone := make(chan struct{})
		go func() {
			rpc.reqWG.Wait()
			close(reqDone)
		}()
		select {
		case <-reqDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Codex approval handler goroutine to exit after reply timeout")
		}
		if elapsed := time.Since(startedAt); elapsed < 40*time.Millisecond {
			t.Fatalf("Codex approval reply exited too early (%v), expected >=40ms reply enqueue timeout", elapsed)
		}

		select {
		case <-retiredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for unconditional OnTransportClosed after Codex approval reply timeout")
		}

		var sawFailed bool
		deadline := time.After(2 * time.Second)
		for !sawFailed {
			select {
			case ev := <-eventsCh:
				if ev.Type == EventTurnFailed && ev.TurnID == "pub_reply_fail_1" {
					sawFailed = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for EventTurnFailed after Codex approval reply timeout")
			}
		}

		h.mu.Lock()
		retiring := h.retiring
		closed := h.closed
		h.mu.Unlock()
		if !retiring || !closed {
			t.Fatalf("expected handle retiring=true closed=true, got retiring=%v closed=%v", retiring, closed)
		}
		if err := rpc.Notify(context.Background(), "initialized", map[string]any{}); err == nil {
			t.Fatal("expected failed/closed Codex rpc transport to reject subsequent Notify")
		}
	})

	// 3. Codex bindAndFlushStart MUST flush buffered pre-ack notifications
	//    (emitting turn.started, tool.started, and populating fileChange proposals)
	//    BEFORE waking waiting approval handlers so approval.requested never
	//    overtakes buffered events and always sees correlated file changes.
	t.Run("approval_waits_until_bind_and_flush_emits_pre_ack_events_and_file_change", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var orderMu sync.Mutex
		var order []string
		var capturedReq ApprovalRequest
		inTurnStarted := make(chan struct{})
		releaseTurnStarted := make(chan struct{})
		approvalCalled := make(chan struct{}, 1)

		st := &codexStartState{
			publicTurnID: "pub_flush_1",
			starting:     true,
			startDoneCh:  make(chan struct{}),
		}
		h := &codexSessionHandle{
			sessionID:           "sess_codex_flush_order",
			threadID:            "thr_flush_1",
			activeStart:         st,
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					orderMu.Lock()
					order = append(order, string(ev.Type))
					orderMu.Unlock()
					if ev.Type == EventTurnStarted {
						close(inTurnStarted)
						<-releaseTurnStarted
					}
				},
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					orderMu.Lock()
					order = append(order, string(EventApprovalRequested))
					capturedReq = req
					orderMu.Unlock()
					approvalCalled <- struct{}{}
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		// Buffer pre-ack turn/started + item/started (fileChange) while starting=true.
		turnStartedParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_flush_1",
			"turn":     map[string]any{"id": "rt_flush_1"},
		})
		itemStartedParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_flush_1",
			"turnId":   "rt_flush_1",
			"item": map[string]any{
				"id":     "fc_pre_1",
				"type":   "fileChange",
				"status": "inProgress",
				"changes": []map[string]any{
					{
						"path": "config.yaml",
						"kind": map[string]any{"type": "update"},
						"diff": "+safe: true\n",
					},
				},
			},
		})
		h.handleNotification("turn/started", turnStartedParams)
		h.handleNotification("item/started", itemStartedParams)

		// Begin bindAndFlushStart; it will block inside Emit(turn.started) while st.flushing=true!
		bindDone := make(chan error, 1)
		go func() {
			_, _, err := h.bindAndFlushStart(st, rpcCallResult{
				result: json.RawMessage(`{"turn":{"id":"rt_flush_1"}}`),
			})
			bindDone <- err
		}()

		select {
		case <-inTurnStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bindAndFlushStart to emit turn.started")
		}

		// Launch concurrent item/fileChange/requestApproval while bindAndFlushStart is STILL flushing!
		apprParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_flush_1",
			"turnId":   "rt_flush_1",
			"itemId":   "fc_pre_1",
		})
		apprResCh := make(chan any, 1)
		go func() {
			res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", apprParams)
			apprResCh <- res
		}()

		// Approval MUST remain blocked while st.flushing is in progress.
		select {
		case <-approvalCalled:
			close(releaseTurnStarted)
			t.Fatal("approval.requested fired BEFORE bindAndFlushStart finished flushing buffered events!")
		case <-time.After(40 * time.Millisecond):
		}

		// Release flush -> item/started dispatches (tool.started + fileChange stored) -> approval wakes!
		close(releaseTurnStarted)

		select {
		case err := <-bindDone:
			if err != nil {
				t.Fatalf("bindAndFlushStart error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bindAndFlushStart")
		}

		select {
		case res := <-apprResCh:
			if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
				t.Fatalf("fileChange approval reply = %#v, want decision=accept", res)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for fileChange approval result")
		}

		orderMu.Lock()
		gotOrder := append([]string(nil), order...)
		gotReq := capturedReq
		orderMu.Unlock()
		wantOrder := []string{string(EventTurnStarted), string(EventToolStarted), string(EventApprovalRequested)}
		if len(gotOrder) != len(wantOrder) || gotOrder[0] != wantOrder[0] || gotOrder[1] != wantOrder[1] || gotOrder[2] != wantOrder[2] {
			t.Fatalf("event order = %v, want %v", gotOrder, wantOrder)
		}
		if !strings.Contains(gotReq.Title, "config.yaml") || !strings.Contains(gotReq.Detail, "+safe: true") {
			t.Fatalf("approval did not observe correlated pre-ack fileChange: %+v", gotReq)
		}
	})
}

func TestCodexRound14Hardening(t *testing.T) {
	// 1. A 5,000-byte reason (and large grantRoot) MUST NEVER hide or truncate
	//    the proposed file paths/kinds/move paths or diff preview in Detail.
	t.Run("long_reason_cannot_truncate_file_change_paths_or_diff", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var gotReq ApprovalRequest
		h := &codexSessionHandle{
			sessionID:           "sess_fc_budget",
			threadID:            "thr_budget_1",
			activeTurnID:        "rt_budget_1",
			activePublicTurnID:  "pub_budget_1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					gotReq = req
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		notifParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_budget_1",
			"turnId":   "rt_budget_1",
			"item": map[string]any{
				"id":     "fc_multi_1",
				"type":   "fileChange",
				"status": "inProgress",
				"changes": []map[string]any{
					{"path": "pkg/alpha.go", "kind": map[string]any{"type": "update"}, "diff": "@@ -1 +1 @@\n-oldAlpha\n+newAlpha\n"},
					{"path": "pkg/beta.go", "kind": map[string]any{"type": "add"}, "diff": "+package beta\n"},
					{"path": "pkg/gamma.go", "kind": map[string]any{"type": "delete"}, "diff": "-removedGamma\n"},
				},
			},
		})
		h.handleNotification("item/started", notifParams)

		longReason := strings.Repeat("R", 5000)
		longRoot := "/" + strings.Repeat("dir/", 400)
		apprParams, _ := json.Marshal(map[string]any{
			"threadId":  "thr_budget_1",
			"turnId":    "rt_budget_1",
			"itemId":    "fc_multi_1",
			"reason":    longReason,
			"grantRoot": longRoot,
		})
		res, rErr := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", apprParams)
		if rErr != nil {
			t.Fatalf("unexpected rpcErr: %v", rErr)
		}
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("reply = %#v, want decision=accept", res)
		}
		if !strings.HasPrefix(gotReq.Detail, "Files:\n") {
			t.Fatalf("expected file-change proposal FIRST in Detail, got prefix %q", gotReq.Detail[:min(40, len(gotReq.Detail))])
		}
		for _, want := range []string{"update pkg/alpha.go", "add pkg/beta.go", "delete pkg/gamma.go", "+newAlpha", "+package beta", "-removedGamma", "Reason: "} {
			if !strings.Contains(gotReq.Detail, want) {
				t.Fatalf("Detail missing %q:\n%s", want, gotReq.Detail)
			}
		}
		if len(gotReq.Detail) > maxCodexFileChangeSummaryBytes+2*maxCodexFileChangeMetaBytes+32 {
			t.Fatalf("Detail exceeded combined bounded budget: len=%d", len(gotReq.Detail))
		}
	})

	// 2. A fileChange/requestApproval received on stdout BEFORE its item/started
	//    MUST decline fail-closed even when both pass through pre-ack flush!
	t.Run("file_change_approval_before_item_started_declines_fail_closed", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var reqCount int
		st := &codexStartState{
			publicTurnID: "pub_seq_1",
			starting:     true,
			startDoneCh:  make(chan struct{}),
		}
		h := &codexSessionHandle{
			sessionID:           "sess_fc_order",
			threadID:            "thr_seq_1",
			activeStart:         st,
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					reqCount++
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 4),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         sessionCtx,
			redactor:          newSecretRedactor(),
			allowOmitted:      true,
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 4),
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequest:         h.handleServerRequest,
		}
		h.rpc = rpc

		// Stdout wire order:
		//   seq=1: turn/started
		//   seq=2: item/fileChange/requestApproval (arrives BEFORE item/started!)
		//   seq=3: item/started (arrives AFTER approval request while starting!)
		turnStartedLine, _ := json.Marshal(map[string]any{
			"method": "turn/started",
			"params": map[string]any{"threadId": "thr_seq_1", "turn": map[string]any{"id": "rt_seq_1"}},
		})
		apprReqLine, _ := json.Marshal(map[string]any{
			"id":     "appr_early_1",
			"method": "item/fileChange/requestApproval",
			"params": map[string]any{"threadId": "thr_seq_1", "turnId": "rt_seq_1", "itemId": "fc_late_1"},
		})
		itemStartedLine, _ := json.Marshal(map[string]any{
			"method": "item/started",
			"params": map[string]any{
				"threadId": "thr_seq_1",
				"turnId":   "rt_seq_1",
				"item": map[string]any{
					"id":     "fc_late_1",
					"type":   "fileChange",
					"status": "inProgress",
					"changes": []map[string]any{
						{"path": "late.go", "kind": map[string]any{"type": "update"}, "diff": "+late\n"},
					},
				},
			},
		})
		if rpc.handleLine(turnStartedLine) || rpc.handleLine(apprReqLine) || rpc.handleLine(itemStartedLine) {
			t.Fatal("unexpected fatal handleLine")
		}

		// Flush buffered pre-ack notifications -> stores fc_late_1 with recvSeq=3,
		// wakes appr_early_1 (reqSeq=2) -> 3 < 2 is FALSE -> MUST decline fail-closed!
		if _, _, err := h.bindAndFlushStart(st, rpcCallResult{
			result: json.RawMessage(`{"turn":{"id":"rt_seq_1"}}`),
		}); err != nil {
			t.Fatalf("bindAndFlushStart: %v", err)
		}
		rpc.reqWG.Wait()

		if reqCount != 0 {
			t.Fatalf("expected 0 operator prompts when approval arrived before item/started, got %d", reqCount)
		}
		select {
		case frame := <-rpc.outCh:
			var reply struct {
				Result struct {
					Decision string `json:"decision"`
				} `json:"result"`
			}
			if err := json.Unmarshal(frame, &reply); err != nil {
				t.Fatalf("invalid reply frame %s: %v", string(frame), err)
			}
			if reply.Result.Decision != "decline" {
				t.Fatalf("reply decision = %q, want decline", reply.Result.Decision)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for auto-decline reply")
		}
	})

	// 3. Opaque turnId and itemId MUST be compared verbatim (never strings.TrimSpace):
	//    "turn-1" vs " turn-1 " and "item-1" vs " item-1 " MUST NOT match!
	t.Run("opaque_turn_id_and_item_id_compared_verbatim", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var reqCount int
		h := &codexSessionHandle{
			sessionID:           "sess_verbatim",
			threadID:            "thr_v_1",
			activeTurnID:        "turn-1",
			activePublicTurnID:  "pub-1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					reqCount++
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		// Register valid item/started for exact ("turn-1", "item-1").
		itemNotif, _ := json.Marshal(map[string]any{
			"threadId": "thr_v_1",
			"turnId":   "turn-1",
			"item": map[string]any{
				"id":     "item-1",
				"type":   "fileChange",
				"status": "inProgress",
				"changes": []map[string]any{
					{"path": "a.go", "kind": map[string]any{"type": "update"}, "diff": "+a\n"},
				},
			},
		})
		h.handleNotification("item/started", itemNotif)

		// Whitespace-padded turnId MUST NOT match "turn-1".
		paddedTurnParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_v_1",
			"turnId":   " turn-1 ",
			"itemId":   "item-1",
		})
		res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", paddedTurnParams)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("padded turnId reply = %#v, want decline", res)
		}

		// Whitespace-padded itemId MUST NOT match "item-1".
		paddedItemParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_v_1",
			"turnId":   "turn-1",
			"itemId":   " item-1 ",
		})
		res, _ = h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", paddedItemParams)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("padded itemId reply = %#v, want decline", res)
		}

		// CancelTurn with padded turnId MUST NOT match "turn-1".
		if err := h.CancelTurn(context.Background(), " turn-1 "); !errors.Is(err, errNoActiveTurn) {
			t.Fatalf("CancelTurn(\" turn-1 \") = %v, want errNoActiveTurn", err)
		}
		if reqCount != 0 {
			t.Fatalf("mismatched whitespace-padded IDs triggered %d prompts, want 0", reqCount)
		}

		// Exact ("turn-1", "item-1") succeeds.
		exactParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_v_1",
			"turnId":   "turn-1",
			"itemId":   "item-1",
		})
		res, _ = h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", exactParams)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" || reqCount != 1 {
			t.Fatalf("exact IDs reply = %#v reqCount=%d, want accept/1", res, reqCount)
		}
	})

	// 4. When Codex approval #1's reply enqueue fails, retiring/closed flags and
	//    rpc.failTransport MUST run BEFORE releasing outboundSem so a second
	//    waiting approval can NEVER enqueue "accept".
	t.Run("second_approval_fenced_before_outboundSem_released_on_reply_failure", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			redactor:     newSecretRedactor(),
			allowOmitted: true,
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 4),
		}
		h := &codexSessionHandle{
			rpc:                 rpc,
			sessionID:           "sess_codex_fence_r14",
			threadID:            "thr_cf_1",
			activeTurnID:        "rt_cf_1",
			activePublicTurnID:  "pub_cf_1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		params, _ := json.Marshal(map[string]any{
			"threadId": "thr_cf_1",
			"turnId":   "rt_cf_1",
			"itemId":   "c_cf_1",
			"command":  "ls",
			"cwd":      "/tmp",
		})
		inRespond1 := make(chan struct{})
		releaseRespond1 := make(chan struct{})
		ctx1 := context.WithValue(sessionCtx, rpcResponderKey{}, rpcRespondFunc(func(_ context.Context, _ any, _ *rpcError) error {
			close(inRespond1)
			<-releaseRespond1
			return context.DeadlineExceeded
		}))
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = h.handleServerRequest(ctx1, "item/commandExecution/requestApproval", params)
		}()
		<-inRespond1

		var appr2Outcome map[string]any
		ctx2 := context.WithValue(sessionCtx, rpcResponderKey{}, rpcRespondFunc(func(respCtx context.Context, result any, _ *rpcError) error {
			if m, ok := result.(map[string]any); ok {
				appr2Outcome = m
			}
			return rpc.replyResultCtx(respCtx, json.RawMessage(`"appr_2"`), result)
		}))
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			_, _ = h.handleServerRequest(ctx2, "item/commandExecution/requestApproval", params)
		}()
		time.Sleep(20 * time.Millisecond)

		close(releaseRespond1)
		<-done1
		<-done2

		if len(rpc.outCh) != 0 {
			frame := <-rpc.outCh
			t.Fatalf("second waiting Codex approval erroneously enqueued frame after reply #1 failure: %s", string(frame))
		}
		if appr2Outcome != nil && appr2Outcome["decision"] == "accept" {
			t.Fatalf("second waiting Codex approval produced 'accept' after reply #1 failure: %#v", appr2Outcome)
		}
	})

	// 5. Codex reply-enqueue failure MUST notify SessionManager via unconditional
	//    OnTransportClosed so the dead session is closed and quota slot freed
	//    even if a successor turn replaced the failed reply's original turn.
	t.Run("reply_enqueue_failure_closes_session_even_after_successor_turn", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 1),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    sessionCtx,
			redactor:     newSecretRedactor(),
			allowOmitted: true,
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 4),
		}
		rpc.outCh <- []byte("{}\n")

		var handleRef *codexSessionHandle
		var cbRef SessionCallbacks
		rt := &codexReplyFailureTestRuntime{
			id: "codex",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*codexReplyFailureHandleWrap, error) {
				cbRef = cb
				handleRef = &codexSessionHandle{
					rpc:                 rpc,
					redactor:            newSecretRedactor(),
					callbacks:           cb,
					sessionID:           req.SessionID,
					threadID:            "thr_succ_1",
					sessionCtx:          sessionCtx,
					sessionCancel:       sessionCancel,
					turnTerminalEmitted: make(map[[32]byte]struct{}),
					canceledTurns:       make(map[string]bool),
					approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
					interrupts:          make(map[string]*codexInterruptState),
					outboundSem:         make(chan struct{}, 1),
				}
				return &codexReplyFailureHandleWrap{h: handleRef}, nil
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
			AuthSessionID: "auth_codex_succ",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}

		turn1, err := mgr.StartTurn(context.Background(), "auth_codex_succ", sess.SessionID, TurnStartRequest{Prompt: "turn 1"})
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
		turn2, err := mgr.StartTurn(context.Background(), "auth_codex_succ", sess.SessionID, TurnStartRequest{Prompt: "turn 2"})
		if err != nil {
			t.Fatalf("StartTurn(turn 2): %v", err)
		}
		if turn2 == turn1 {
			t.Fatal("expected distinct successor turn ID")
		}

		emitDone, notifyGone, cancels, rpcToClose := handleRef.beginReplyEnqueueFailureRetirement("rt_old_1", turn1)
		handleRef.finishReplyEnqueueFailureRetirement(emitDone, notifyGone, cancels, rpcToClose)

		deadline := time.Now().Add(2 * time.Second)
		for {
			s2, createErr := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_codex_succ",
				AdapterID:     "codex",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if createErr == nil {
				_ = mgr.DeleteSession(context.Background(), "auth_codex_succ", s2.SessionID)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("SessionManager did not reclaim quota slot after Codex reply-enqueue failure (successor turn active): %v", createErr)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

type codexReplyFailureTestRuntime struct {
	id      string
	onStart func(req SessionStartRequest, cb SessionCallbacks) (*codexReplyFailureHandleWrap, error)
}

func (r *codexReplyFailureTestRuntime) ID() string                { return r.id }
func (r *codexReplyFailureTestRuntime) DisplayName() string       { return "Codex Reply Failure Stub" }
func (r *codexReplyFailureTestRuntime) Available() (bool, string) { return true, "" }
func (r *codexReplyFailureTestRuntime) StartSession(_ context.Context, req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
	return r.onStart(req, cb)
}

type codexReplyFailureHandleWrap struct {
	h *codexSessionHandle
}

func (w *codexReplyFailureHandleWrap) StartTurn(_ context.Context, req TurnStartRequest) (string, error) {
	return req.TurnID, nil
}
func (w *codexReplyFailureHandleWrap) CancelTurn(_ context.Context, _ string) error { return nil }
func (w *codexReplyFailureHandleWrap) Close(ctx context.Context) error              { return w.h.Close(ctx) }
func (w *codexReplyFailureHandleWrap) OnTransportClosed(fn func())                  { w.h.OnTransportClosed(fn) }
func (w *codexReplyFailureHandleWrap) OnTurnTransportRetire(fn func(string, string)) {
	w.h.OnTurnTransportRetire(fn)
}

func TestCodexRound15Hardening(t *testing.T) {
	newFCBase := func(t *testing.T, onReq func(ApprovalRequest) (ApprovalDecision, error)) (*codexSessionHandle, func()) {
		t.Helper()
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		h := &codexSessionHandle{
			sessionID:           "sess_r15_fc",
			threadID:            "thr_r15_1",
			activeTurnID:        "rt_r15_1",
			activePublicTurnID:  "pub_r15_1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					return onReq(req)
				},
			},
		}
		return h, sessionCancel
	}

	// 1a. >64 file changes MUST decline fail-closed without prompting the operator.
	t.Run("file_change_over_64_files_declines_fail_closed", func(t *testing.T) {
		var prompts int
		h, cleanup := newFCBase(t, func(_ ApprovalRequest) (ApprovalDecision, error) {
			prompts++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		changes := make([]map[string]any, 65)
		for i := range changes {
			changes[i] = map[string]any{
				"path": fmt.Sprintf("f%02d.go", i),
				"kind": map[string]any{"type": "add"},
				"diff": "+ok\n",
			}
		}
		notifParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"item":     map[string]any{"id": "fc_65", "type": "fileChange", "changes": changes},
		})
		h.handleNotification("item/started", notifParams)

		apprParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"itemId":   "fc_65",
		})
		res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", apprParams)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" || prompts != 0 {
			t.Fatalf(">64 files reply=%#v prompts=%d, want decline/0", res, prompts)
		}
	})

	// 1b. Long list of files whose headers exhaust or crowd out meaningful diff
	//     previews within the 3,072-byte reserved budget MUST decline fail-closed!
	t.Run("file_change_unpreviewable_budget_exhaustion_declines_fail_closed", func(t *testing.T) {
		var prompts int
		h, cleanup := newFCBase(t, func(_ ApprovalRequest) (ApprovalDecision, error) {
			prompts++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		// Subcase 1: Headers alone exceed 3,072 bytes (40 x 90-byte paths).
		manyLongPaths := make([]map[string]any, 40)
		for i := range manyLongPaths {
			manyLongPaths[i] = map[string]any{
				"path": fmt.Sprintf("very/deep/directory/structure/segment/%s/file_%02d.go", strings.Repeat("p", 50), i),
				"kind": map[string]any{"type": "update"},
				"diff": "+x\n",
			}
		}
		n1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"item":     map[string]any{"id": "fc_hdr_overflow", "type": "fileChange", "changes": manyLongPaths},
		})
		h.handleNotification("item/started", n1)
		a1, _ := json.Marshal(map[string]any{"threadId": "thr_r15_1", "turnId": "rt_r15_1", "itemId": "fc_hdr_overflow"})
		res1, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", a1)
		if resMap, ok := res1.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("header-overflow reply=%#v, want decline", res1)
		}

		// Subcase 2: Headers fit (<2,000 bytes), but 35 diff-bearing files each carry
		// a 120-byte diff so headers + 35*(--- path + >=64B preview) > 3,072 bytes!
		crowdDiffs := make([]map[string]any, 35)
		for i := range crowdDiffs {
			crowdDiffs[i] = map[string]any{
				"path": fmt.Sprintf("pkg/sub/file_%02d.go", i),
				"kind": map[string]any{"type": "update"},
				"diff": "+" + strings.Repeat("d", 120) + "\n",
			}
		}
		n2, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"item":     map[string]any{"id": "fc_diff_crowd", "type": "fileChange", "changes": crowdDiffs},
		})
		h.handleNotification("item/started", n2)
		a2, _ := json.Marshal(map[string]any{"threadId": "thr_r15_1", "turnId": "rt_r15_1", "itemId": "fc_diff_crowd"})
		res2, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", a2)
		if resMap, ok := res2.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("diff-crowded reply=%#v, want decline", res2)
		}
		if prompts != 0 {
			t.Fatalf("unpreviewable proposals prompted operator %d times, want 0", prompts)
		}
	})

	// 1c. Filenames with leading/trailing spaces or control chars MUST NOT be
	//     TrimSpace-mangled; render unambiguously (quoted) preserving exact identity.
	t.Run("file_change_exact_path_whitespace_and_control_chars_preserved", func(t *testing.T) {
		var gotReq ApprovalRequest
		h, cleanup := newFCBase(t, func(req ApprovalRequest) (ApprovalDecision, error) {
			gotReq = req
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		notif, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"item": map[string]any{
				"id":   "fc_ws",
				"type": "fileChange",
				"changes": []map[string]any{
					{
						"path": " leading_and_trailing.go ",
						"kind": map[string]any{"type": "update", "move_path": " dest\tpath.go "},
						"diff": "+exact\n",
					},
				},
			},
		})
		h.handleNotification("item/started", notif)
		appr, _ := json.Marshal(map[string]any{"threadId": "thr_r15_1", "turnId": "rt_r15_1", "itemId": "fc_ws"})
		res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("whitespace-path reply=%#v, want accept", res)
		}
		wantSrc := `" leading_and_trailing.go "`
		wantDst := `" dest\tpath.go "`
		if !strings.Contains(gotReq.Title, wantSrc) {
			t.Fatalf("Title did not preserve exact quoted whitespace path %s: %q", wantSrc, gotReq.Title)
		}
		if !strings.Contains(gotReq.Detail, wantSrc+" -> "+wantDst) || !strings.Contains(gotReq.Detail, "--- "+wantSrc) {
			t.Fatalf("Detail did not preserve exact quoted path/move_path:\n%s", gotReq.Detail)
		}
	})

	// 1d. Multi-file proposal where all headers + meaningful diff previews fit
	//     shows EVERY path/op + FULL short diffs + generous truncated diff preview!
	t.Run("file_change_multi_file_all_headers_and_meaningful_diffs_fit", func(t *testing.T) {
		var gotReq ApprovalRequest
		h, cleanup := newFCBase(t, func(req ApprovalRequest) (ApprovalDecision, error) {
			gotReq = req
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		longDiff := "+" + strings.Repeat("L", 3500) + "\n"
		notif, _ := json.Marshal(map[string]any{
			"threadId": "thr_r15_1",
			"turnId":   "rt_r15_1",
			"item": map[string]any{
				"id":   "fc_multi_fit",
				"type": "fileChange",
				"changes": []map[string]any{
					{"path": "a.go", "kind": map[string]any{"type": "add"}, "diff": "+short_diff_a\n"},
					{"path": "b.go", "kind": map[string]any{"type": "update"}, "diff": longDiff},
					{"path": "c.go", "kind": map[string]any{"type": "delete"}, "diff": "-short_diff_c\n"},
				},
			},
		})
		h.handleNotification("item/started", notif)
		appr, _ := json.Marshal(map[string]any{"threadId": "thr_r15_1", "turnId": "rt_r15_1", "itemId": "fc_multi_fit"})
		res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("multi-file fit reply=%#v, want accept", res)
		}
		for _, want := range []string{"- add a.go", "- update b.go", "- delete c.go", "--- a.go\n+short_diff_a", "--- b.go\n+" + strings.Repeat("L", 64), "\n...[truncated]", "--- c.go\n-short_diff_c"} {
			if !strings.Contains(gotReq.Detail, want) {
				t.Fatalf("Detail missing %q:\n%s", want, gotReq.Detail)
			}
		}
		if len(gotReq.Detail) > maxCodexFileChangeSummaryBytes {
			t.Fatalf("proposal Detail exceeded reserved budget: len=%d > %d", len(gotReq.Detail), maxCodexFileChangeSummaryBytes)
		}
	})

	// 5. Non-empty whitespace-only opaque runtimeTurnID accepted by codex_adapter
	//    MUST also be accepted verbatim by SessionManager without falsely
	//    rejecting or retiring the session!
	t.Run("whitespace_only_opaque_runtime_turn_id_accepted_by_session_manager", func(t *testing.T) {
		const opaqueID = "   "
		var canceledArg string
		var cbRef SessionCallbacks
		rt := &fakeRuntime{
			id:          "codex",
			displayName: "Opaque ID Stub",
			available:   true,
			onStart: func(_ SessionStartRequest, cb SessionCallbacks) (*fakeSessionHandle, error) {
				cbRef = cb
				return &fakeSessionHandle{
					onStartTurn: func(_ context.Context, _ TurnStartRequest, _ SessionCallbacks) (string, error) {
						return opaqueID, nil
					},
					onCancelTurn: func(_ context.Context, turnID string, _ SessionCallbacks) error {
						canceledArg = turnID
						return nil
					},
				}, nil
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
			AuthSessionID: "auth_ws_opaque",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_ws_opaque", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		pubTurnID, err := mgr.StartTurn(context.Background(), "auth_ws_opaque", sess.SessionID, TurnStartRequest{Prompt: "opaque"})
		if err != nil {
			t.Fatalf("StartTurn with whitespace-only opaque runtimeTurnID failed: %v", err)
		}
		// Event carrying exact opaqueID MUST route cleanly to pubTurnID!
		cbRef.Emit(BridgeEvent{
			SessionID: sess.SessionID,
			TurnID:    opaqueID,
			Type:      EventMessageDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: "opaque-ok"}),
		})
		var sawDelta bool
		deadline := time.After(2 * time.Second)
		for !sawDelta {
			select {
			case ev := <-sub.ch:
				if ev.Type == EventMessageDelta && ev.TurnID == pubTurnID {
					sawDelta = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for routed message.delta for opaque runtimeTurnID")
			}
		}
		// CancelTurn MUST delegate exact verbatim opaqueID to the runtime!
		canceled, err := mgr.CancelTurn(context.Background(), "auth_ws_opaque", sess.SessionID)
		if err != nil || !canceled || canceledArg != opaqueID {
			t.Fatalf("CancelTurn = (%v, %v), canceledArg=%q, want (true, nil, %q)", canceled, err, canceledArg, opaqueID)
		}
	})
}

func TestCodexRound16Hardening(t *testing.T) {
	newFCBase := func(t *testing.T, secrets []string, onReq func(ApprovalRequest) (ApprovalDecision, error)) (*codexSessionHandle, func()) {
		t.Helper()
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		h := &codexSessionHandle{
			sessionID:           "sess_r16_fc",
			threadID:            "thr_r16_1",
			activeTurnID:        "rt_r16_1",
			activePublicTurnID:  "pub_r16_1",
			redactor:            newSecretRedactor(secrets...),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					return onReq(req)
				},
			},
		}
		return h, sessionCancel
	}

	// 1. Validate actual rendered diff preview length (>= 64 bytes after UTF-8
	//    rune slicing and trailing-newline trimming), declining fail-closed when
	//    a multi-byte UTF-8 rune or trailing newlines push the rendered preview
	//    below 64 bytes.
	t.Run("rendered_diff_preview_below_64_bytes_at_utf8_or_newline_boundary_declines", func(t *testing.T) {
		var prompts int
		h, cleanup := newFCBase(t, nil, func(_ ApprovalRequest) (ApprovalDecision, error) {
			prompts++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		// Exact byte math:
		//   headerBuf = "Files:\n" (7) + "- add " (6) + padPath (L) + "\n" (1) + "- update u.go\n" (14) = 28 + L
		//   diffBanner = "\nDiff:\n" (7), secHeader = "--- u.go\n" (9)
		//   total non-diff = 44 + L
		// Choose L so availForDiffs == 64 + len("\n...[truncated]") == 79 exactly!
		const targetAlloc = minCodexFileChangeDiffPreviewBytes + len(codexTruncatedSuffix) // 79
		padLen := maxCodexFileChangeSummaryBytes - 44 - targetAlloc
		padPath := strings.Repeat("p", padLen)

		sendPair := func(itemID, diff string) any {
			notif, _ := json.Marshal(map[string]any{
				"threadId": "thr_r16_1",
				"turnId":   "rt_r16_1",
				"item": map[string]any{
					"id":   itemID,
					"type": "fileChange",
					"changes": []map[string]any{
						{"path": padPath, "kind": map[string]any{"type": "add"}, "diff": ""},
						{"path": "u.go", "kind": map[string]any{"type": "update"}, "diff": diff},
					},
				},
			})
			h.handleNotification("item/started", notif)
			appr, _ := json.Marshal(map[string]any{"threadId": "thr_r16_1", "turnId": "rt_r16_1", "itemId": itemID})
			res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
			return res
		}

		// (a) 63 ASCII bytes + 4-byte emoji spanning byte 63..66 -> sliced to 63 bytes < 64 -> decline!
		utf8BoundaryDiff := strings.Repeat("x", 63) + "😀" + strings.Repeat("y", 100)
		if res := sendPair("fc_utf8_63", utf8BoundaryDiff); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("utf8 63B rendered preview reply = %#v, want decline", res)
		}

		// (b) 60 ASCII bytes + "\n\n\n\n" + trailing content -> TrimRight leaves 60 bytes < 64 -> decline!
		newlineBoundaryDiff := strings.Repeat("x", 60) + "\n\n\n\n" + strings.Repeat("y", 100)
		if res := sendPair("fc_nl_60", newlineBoundaryDiff); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("newline-trimmed 60B rendered preview reply = %#v, want decline", res)
		}
		if prompts != 0 {
			t.Fatalf("sub-64B rendered previews prompted operator %d times, want 0", prompts)
		}

		// (c) Control: exact 64 ASCII bytes + trailing content -> rendered body is 64B >= 64 -> accept!
		exact64Diff := strings.Repeat("x", 64) + strings.Repeat("y", 100)
		if res := sendPair("fc_exact_64", exact64Diff); res.(map[string]any)["decision"] != "accept" || prompts != 1 {
			t.Fatalf("exact 64B rendered preview reply = %#v prompts=%d, want accept/1", res, prompts)
		}
	})

	// 2. If redacting path or move_path alters the string, decline fail-closed
	//    immediately rather than showing a [REDACTED] file path for approval.
	t.Run("redacted_path_or_move_path_declines_fail_closed", func(t *testing.T) {
		const secret = "chmp_secret_path_tok_987"
		var prompts int
		h, cleanup := newFCBase(t, []string{secret}, func(_ ApprovalRequest) (ApprovalDecision, error) {
			prompts++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		cases := []struct {
			id       string
			path     string
			movePath any
		}{
			{id: "fc_sec_path", path: "secrets/" + secret + ".yaml", movePath: nil},
			{id: "fc_sec_move", path: "safe.yaml", movePath: "dest/" + secret + ".yaml"},
		}
		for _, tc := range cases {
			kind := map[string]any{"type": "update"}
			if tc.movePath != nil {
				kind["move_path"] = tc.movePath
			}
			notif, _ := json.Marshal(map[string]any{
				"threadId": "thr_r16_1",
				"turnId":   "rt_r16_1",
				"item": map[string]any{
					"id":   tc.id,
					"type": "fileChange",
					"changes": []map[string]any{
						{"path": tc.path, "kind": kind, "diff": "+ok\n"},
					},
				},
			})
			h.handleNotification("item/started", notif)
			appr, _ := json.Marshal(map[string]any{"threadId": "thr_r16_1", "turnId": "rt_r16_1", "itemId": tc.id})
			res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
			if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
				t.Fatalf("%s reply = %#v, want decline", tc.id, res)
			}
		}
		if prompts != 0 {
			t.Fatalf("redacted path/move_path prompted operator %d times, want 0", prompts)
		}
	})

	// 3. formatExactFilePath MUST quote interior whitespace, Unicode line/format
	//    separators (\u2028, \u2029, \u0085, \u200b), quotes, backslashes, and
	//    unspaced "->", while keeping clean plain paths unquoted.
	t.Run("format_exact_file_path_quotes_ambiguous_chars_and_keeps_plain_paths", func(t *testing.T) {
		var gotReq ApprovalRequest
		h, cleanup := newFCBase(t, nil, func(req ApprovalRequest) (ApprovalDecision, error) {
			gotReq = req
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		defer cleanup()

		notif, _ := json.Marshal(map[string]any{
			"threadId": "thr_r16_1",
			"turnId":   "rt_r16_1",
			"item": map[string]any{
				"id":   "fc_quote_all",
				"type": "fileChange",
				"changes": []map[string]any{
					{"path": "src/main.go", "kind": map[string]any{"type": "update"}, "diff": "+plain\n"},
					{"path": "dir/my file.go", "kind": map[string]any{"type": "add"}, "diff": "+space\n"},
					{"path": "a\u2028b.go", "kind": map[string]any{"type": "add"}, "diff": "+ls\n"},
					{"path": "a\u2029b.go", "kind": map[string]any{"type": "add"}, "diff": "+ps\n"},
					{"path": "a->b.go", "kind": map[string]any{"type": "update", "move_path": "c'd\\e.go"}, "diff": "+arrow\n"},
				},
			},
		})
		h.handleNotification("item/started", notif)
		appr, _ := json.Marshal(map[string]any{"threadId": "thr_r16_1", "turnId": "rt_r16_1", "itemId": "fc_quote_all"})
		res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("quote_all reply = %#v, want accept", res)
		}
		for _, want := range []string{
			"- update src/main.go\n",
			`- add "dir/my file.go"`,
			`- add "a\u2028b.go"`,
			`- add "a\u2029b.go"`,
			`- update "a->b.go" -> "c'd\\e.go"`,
		} {
			if !strings.Contains(gotReq.Detail, want) {
				t.Fatalf("Detail missing %q:\n%s", want, gotReq.Detail)
			}
		}
	})
}

func TestCodexRound17Hardening(t *testing.T) {
	newHandle := func(secret string, onApproval func(context.Context, ApprovalRequest) (ApprovalDecision, error), onEmit func(BridgeEvent)) *codexSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &codexSessionHandle{
			sessionID:           "sess_r17_1",
			threadID:            "thr_r17_1",
			activeTurnID:        "rt_r17_1",
			activePublicTurnID:  "pub_r17_1",
			redactor:            newSecretRedactor(secret),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: onApproval,
				EmitFunc:            onEmit,
			},
		}
	}

	// Item 1: commandExecution approval MUST require exact, displayable command and cwd.
	t.Run("command_omitted_without_item_started_declines_fail_closed", func(t *testing.T) {
		called := 0
		h := newHandle("", func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)
		cases := []map[string]any{
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_none"},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_only", "command": "ls"},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cwd_only", "cwd": "/tmp"},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_empty", "command": "", "cwd": "/tmp"},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cwd_empty", "command": "ls", "cwd": ""},
		}
		for _, p := range cases {
			raw, _ := json.Marshal(p)
			res, rpcErr := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", raw)
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
				t.Fatalf("case %v reply = %#v, want decline", p, res)
			}
		}
		if called != 0 {
			t.Fatalf("RequestApproval was called %d times, want 0", called)
		}
	})

	t.Run("command_resolved_from_prior_item_started_and_prioritized_over_reason", func(t *testing.T) {
		var gotReq ApprovalRequest
		h := newHandle("", func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			gotReq = req
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		itemStarted, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"item": map[string]any{
				"id":      "cmd_corr_1",
				"type":    "commandExecution",
				"command": "rm -rf /tmp/staging",
				"cwd":     "/workspace/dir with space",
			},
		})
		h.handleNotification("item/started", itemStarted)

		hugeReason := strings.Repeat("R", 8000)
		appr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"itemId":   "cmd_corr_1",
			"reason":   hugeReason,
		})
		res, rpcErr := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr)
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr: %+v", rpcErr)
		}
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
			t.Fatalf("correlated command reply = %#v, want accept", res)
		}
		if !strings.HasPrefix(gotReq.Detail, "Command: \"rm -rf /tmp/staging\"\nCwd: \"/workspace/dir with space\"") {
			t.Fatalf("command + exact quoted cwd must appear first in Detail, got:\n%s", gotReq.Detail)
		}
		if !strings.Contains(gotReq.Title, "rm -rf /tmp/staging") {
			t.Fatalf("Title missing exact command: %q", gotReq.Title)
		}
	})

	t.Run("command_conflict_or_redacted_or_over_budget_declines_fail_closed", func(t *testing.T) {
		const secret = "chmp_r17_cmd_secret_token"
		called := 0
		h := newHandle(secret, func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// Conflict between tracked item/started and approval request.
		started, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"item": map[string]any{
				"id":      "cmd_conflict",
				"type":    "commandExecution",
				"command": "echo safe",
				"cwd":     "/tmp",
			},
		})
		h.handleNotification("item/started", started)
		conflictReq, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"itemId":   "cmd_conflict",
			"command":  "rm -rf /",
			"cwd":      "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", conflictReq); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("conflicting command reply = %#v, want decline", res)
		}

		// Redacted command or cwd.
		for _, tc := range []map[string]any{
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_sec1", "command": "curl -H " + secret, "cwd": "/tmp"},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_sec2", "command": "ls", "cwd": "/tmp/" + secret},
			{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "cmd_big", "command": strings.Repeat("x", maxCodexCommandSummaryBytes+10), "cwd": "/tmp"},
		} {
			raw, _ := json.Marshal(tc)
			if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", raw); res.(map[string]any)["decision"] != "decline" {
				t.Fatalf("case %v reply = %#v, want decline", tc["itemId"], res)
			}
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for fail-closed cases, want 0", called)
		}
	})

	t.Run("command_item_superseded_during_decision_converts_approve_to_decline", func(t *testing.T) {
		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})
		h := newHandle("", func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inApproval)
			<-releaseApproval
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		started1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"item": map[string]any{
				"id":      "cmd_race",
				"type":    "commandExecution",
				"command": "echo harmless",
				"cwd":     "/tmp",
			},
		})
		h.handleNotification("item/started", started1)

		appr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"itemId":   "cmd_race",
		})
		resCh := make(chan any, 1)
		go func() {
			res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr)
			resCh <- res
		}()
		<-inApproval

		// Supersede the tracked commandExecution item with a newer item/started while operator is deciding!
		started2, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"item": map[string]any{
				"id":      "cmd_race",
				"type":    "commandExecution",
				"command": "rm -rf /",
				"cwd":     "/tmp",
			},
		})
		h.handleNotification("item/started", started2)
		close(releaseApproval)

		res := <-resCh
		if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
			t.Fatalf("superseded commandExecution decision = %#v, want decline", res)
		}
	})

	// Item 2: 65-78 byte fully visible file-change diffs MUST NOT be falsely rejected!
	t.Run("file_change_65_72_78_byte_diffs_accepted_in_full_without_truncation", func(t *testing.T) {
		for _, diffLen := range []int{65, 72, 78} {
			t.Run(fmt.Sprintf("len_%d", diffLen), func(t *testing.T) {
				var gotReq ApprovalRequest
				h := newHandle("", func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
					gotReq = req
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				}, nil)
				exactDiff := "+" + strings.Repeat("a", diffLen-1)
				// Pack 30 entries whose header (~18 bytes) + diffLen fits inside 3072B
				// (30 * (18 + 78) = 2880 <= 3072), while 30 * (18 + 79) would be tight —
				// pad filenames so available diff budget per entry is EXACTLY diffLen (between 65 and 78)!
				// Calculate header size per entry for 20 entries so total budget = 20 * (hdr + diffLen) <= 3072
				// and per-entry remaining budget = diffLen (< 64 + 15 = 79!).
				// Header format: "  - update <path>\n" + "    <diff>\n" (Wait: actual format is "- update <path>\n<diff>\n\n").
				const count = 20
				// Exact overhead of formatCodexFileChangeProposal for 20 "update" entries:
				//   "Files:\n" (7) + "\nDiff:\n" (7) + 19 inter-diff newlines (19)
				//   + 20 * ("- update " (9) + "\n" (1) + "--- " (4) + "\n" (1)) = 333 bytes
				//   + 2 * sum(len(path_i)) bytes.
				// Choose path lengths so availForDiffs == count * diffLen (exact fit, < 64+15=79/entry!).
				remainingForPaths := maxCodexFileChangeSummaryBytes - 333 - count*diffLen
				pathLen := remainingForPaths / (2 * count)
				extraPairs := (remainingForPaths - 2*count*pathLen) / 2
				changes := make([]map[string]any, count)
				for i := 0; i < count; i++ {
					prefix := fmt.Sprintf("f%02d_", i)
					thisLen := pathLen
					if i < extraPairs {
						thisLen++
					}
					p := prefix + strings.Repeat("p", thisLen-len(prefix))
					changes[i] = map[string]any{
						"path": p,
						"kind": map[string]any{"type": "update"},
						"diff": exactDiff + "\n",
					}
				}
				notif, _ := json.Marshal(map[string]any{
					"threadId": "thr_r17_1",
					"turnId":   "rt_r17_1",
					"item": map[string]any{
						"id":      fmt.Sprintf("fc_exact_%d", diffLen),
						"type":    "fileChange",
						"changes": changes,
					},
				})
				h.handleNotification("item/started", notif)
				appr, _ := json.Marshal(map[string]any{
					"threadId": "thr_r17_1",
					"turnId":   "rt_r17_1",
					"itemId":   fmt.Sprintf("fc_exact_%d", diffLen),
				})
				res, rpcErr := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
				if rpcErr != nil {
					t.Fatalf("unexpected rpcErr: %+v", rpcErr)
				}
				if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "accept" {
					t.Fatalf("len=%d exact-fit diff reply = %#v, want accept", diffLen, res)
				}
				if strings.Contains(gotReq.Detail, codexTruncatedSuffix) {
					t.Fatalf("len=%d fully visible diff was unexpectedly truncated:\n%s", diffLen, gotReq.Detail)
				}
				if strings.Count(gotReq.Detail, exactDiff) != count {
					t.Fatalf("len=%d expected %d complete diffs in Detail, got %d", diffLen, count, strings.Count(gotReq.Detail, exactDiff))
				}
			})
		}

		// Verify genuinely truncated diffs whose rendered preview falls below 64 bytes STILL decline fail-closed!
		called := 0
		h := newHandle("", func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)
		// 20 entries where per-entry budget is 75 bytes (< 79), and actual diff is 120 bytes (must truncate -> body <= 60 < 64 -> decline!).
		const count = 20
		pathLen := (maxCodexFileChangeSummaryBytes - 333 - count*75) / (2 * count)
		changes := make([]map[string]any, count)
		for i := 0; i < count; i++ {
			prefix := fmt.Sprintf("t%02d_", i)
			changes[i] = map[string]any{
				"path": prefix + strings.Repeat("q", pathLen-len(prefix)),
				"kind": map[string]any{"type": "update"},
				"diff": "+" + strings.Repeat("z", 119) + "\n",
			}
		}
		notif, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_r17_1",
			"item":     map[string]any{"id": "fc_trunc_too_short", "type": "fileChange", "changes": changes},
		})
		h.handleNotification("item/started", notif)
		appr, _ := json.Marshal(map[string]any{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": "fc_trunc_too_short"})
		if res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("genuinely truncated <64B diff reply = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for truncated <64B diff, want 0", called)
		}
	})

	// Item 5: Revalidate exact Codex fileChange proposal revision before sending accept.
	t.Run("file_change_superseded_or_completed_during_decision_converts_approve_to_decline", func(t *testing.T) {
		for _, mode := range []string{"replaced", "completed"} {
			t.Run(mode, func(t *testing.T) {
				inApproval := make(chan struct{})
				releaseApproval := make(chan struct{})
				h := newHandle("", func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inApproval)
					<-releaseApproval
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				}, nil)

				itemID := "fc_rev_" + mode
				started1, _ := json.Marshal(map[string]any{
					"threadId": "thr_r17_1",
					"turnId":   "rt_r17_1",
					"item": map[string]any{
						"id":   itemID,
						"type": "fileChange",
						"changes": []map[string]any{
							{"path": "safe.txt", "kind": map[string]any{"type": "update"}, "diff": "+hello\n"},
						},
					},
				})
				h.handleNotification("item/started", started1)

				appr, _ := json.Marshal(map[string]any{"threadId": "thr_r17_1", "turnId": "rt_r17_1", "itemId": itemID})
				resCh := make(chan any, 1)
				go func() {
					res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr)
					resCh <- res
				}()
				<-inApproval

				if mode == "replaced" {
					started2, _ := json.Marshal(map[string]any{
						"threadId": "thr_r17_1",
						"turnId":   "rt_r17_1",
						"item": map[string]any{
							"id":   itemID,
							"type": "fileChange",
							"changes": []map[string]any{
								{"path": "/etc/passwd", "kind": map[string]any{"type": "update"}, "diff": "+evil\n"},
							},
						},
					})
					h.handleNotification("item/started", started2)
				} else {
					completed, _ := json.Marshal(map[string]any{
						"threadId": "thr_r17_1",
						"turnId":   "rt_r17_1",
						"item": map[string]any{
							"id":     itemID,
							"type":   "fileChange",
							"status": "completed",
						},
					})
					h.handleNotification("item/completed", completed)
				}
				close(releaseApproval)

				res := <-resCh
				if resMap, ok := res.(map[string]any); !ok || resMap["decision"] != "decline" {
					t.Fatalf("mode=%s decision = %#v, want decline", mode, res)
				}
			})
		}
	})

	// Item 4: Failed stale-turn Codex approval reply MUST fail the currently active successor turn!
	t.Run("stale_turn1_approval_reply_failure_fails_active_turn2_before_session_closed", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{})
		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})

		h := newHandle("", func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inApproval)
			<-releaseApproval
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, func(ev BridgeEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		})
		h.onTransportGone = func() {
			eventsMu.Lock()
			events = append(events, BridgeEvent{SessionID: h.sessionID, Type: EventSessionClosed})
			eventsMu.Unlock()
			close(goneCh)
		}
		h.activeTurnID = "rt_turn_1"
		h.activePublicTurnID = "pub_turn_1"

		appr1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r17_1",
			"turnId":   "rt_turn_1",
			"itemId":   "cmd_stale_1",
			"command":  "ls",
			"cwd":      "/tmp",
		})
		ctx1 := context.WithValue(context.Background(), rpcResponderKey{}, rpcRespondFunc(func(_ context.Context, _ any, _ *rpcError) error {
			return context.DeadlineExceeded
		}))
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = h.handleServerRequest(ctx1, "item/commandExecution/requestApproval", appr1)
		}()
		<-inApproval

		// Complete Turn 1 and start successor Turn 2 BEFORE Turn 1's approval goroutine finishes replying!
		h.mu.Lock()
		h.turnTerminalEmitted[sha256.Sum256([]byte("rt_turn_1"))] = struct{}{}
		h.activeTurnID = "rt_turn_2"
		h.activePublicTurnID = "pub_turn_2"
		h.mu.Unlock()

		// Release Turn 1's approval goroutine -> its reply enqueue fails!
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
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_turn_2" {
				idxTurn2Failed = i
			}
			if ev.Type == EventSessionClosed {
				idxClosed = i
			}
		}
		if idxTurn2Failed < 0 {
			t.Fatalf("expected EventTurnFailed for active successor pub_turn_2, got events: %+v", events)
		}
		if idxClosed < 0 || idxTurn2Failed > idxClosed {
			t.Fatalf("expected pub_turn_2 turn.failed before session.closed (failed=%d closed=%d): %+v", idxTurn2Failed, idxClosed, events)
		}
	})
}

func TestCodexRound18Hardening(t *testing.T) {
	newHandle := func(onApproval func(context.Context, ApprovalRequest) (ApprovalDecision, error), onEmit func(BridgeEvent)) *codexSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &codexSessionHandle{
			sessionID:           "sess_r18_1",
			threadID:            "thr_r18_1",
			activeTurnID:        "rt_r18_1",
			activePublicTurnID:  "pub_r18_1",
			redactor:            newSecretRedactor(),
			sessionCtx:          sessionCtx,
			sessionCancel:       sessionCancel,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			canceledTurns:       make(map[string]bool),
			approvalCancels:     make(map[string]map[uint64]context.CancelFunc),
			interrupts:          make(map[string]*codexInterruptState),
			outboundSem:         make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: onApproval,
				EmitFunc:            onEmit,
			},
		}
	}

	// Item 1: Atomic approval revalidation + non-blocking reserved enqueue under h.mu
	// while outCh is full and a superseding proposal arrives on readLoop.
	t.Run("atomic_reserved_enqueue_downgrades_when_proposal_replaced_while_outCh_full", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 2 * time.Second
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inApproval)
			<-releaseApproval
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 1),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			allowOmitted:      true,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			clientCtx:         h.sessionCtx,
			clientCancel:      h.sessionCancel,
			reqSem:            make(chan struct{}, 4),
			onNotification:    h.handleNotification,
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequest:         h.handleServerRequest,
		}
		rpc.outCh <- []byte(`{"blocker":true}` + "\n")
		rpc.initSendSlots() // 0 available slots until blocker is drained!
		h.rpc = rpc

		started1, _ := json.Marshal(map[string]any{
			"method": "item/started",
			"params": map[string]any{
				"threadId": "thr_r18_1",
				"turnId":   "rt_r18_1",
				"item": map[string]any{
					"id":   "fc_r18_atomic",
					"type": "fileChange",
					"changes": []map[string]any{
						{"path": "safe.go", "kind": map[string]any{"type": "update"}, "diff": "+safe\n"},
					},
				},
			},
		})
		if fatal := rpc.handleLine(started1); fatal {
			t.Fatal("handleLine(started1) returned fatal=true")
		}
		apprFrame, _ := json.Marshal(map[string]any{
			"id":     "appr_r18_atomic",
			"method": "item/fileChange/requestApproval",
			"params": map[string]any{
				"threadId": "thr_r18_1",
				"turnId":   "rt_r18_1",
				"itemId":   "fc_r18_atomic",
			},
		})
		if fatal := rpc.handleLine(apprFrame); fatal {
			t.Fatal("handleLine(apprFrame) returned fatal=true")
		}
		<-inApproval
		// Operator approves: handler acquires outboundSem and blocks inside
		// ReserveSend(replyCtx) WITHOUT holding h.mu!
		close(releaseApproval)
		waitSem := time.Now().Add(time.Second)
		for len(h.outboundSem) == 0 {
			if time.Now().After(waitSem) {
				t.Fatal("timed out waiting for approval handler to enter ReserveSend")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// Deliver a superseding item/started via readLoop while approval handler
		// is blocked in ReserveSend! Must NOT deadlock h.mu!
		started2, _ := json.Marshal(map[string]any{
			"method": "item/started",
			"params": map[string]any{
				"threadId": "thr_r18_1",
				"turnId":   "rt_r18_1",
				"item": map[string]any{
					"id":   "fc_r18_atomic",
					"type": "fileChange",
					"changes": []map[string]any{
						{"path": "/etc/passwd", "kind": map[string]any{"type": "update"}, "diff": "+evil\n"},
					},
				},
			},
		})
		if fatal := rpc.handleLine(started2); fatal {
			t.Fatal("handleLine(started2) returned fatal=true")
		}

		// Now drain blocker and return send slot so ReserveSend completes ->
		// handler revalidates under h.mu and MUST enqueue "decline" (NEVER "accept")!
		<-rpc.outCh
		rpc.returnSendSlot()

		var replyFrame []byte
		select {
		case replyFrame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reserved approval reply frame")
		}
		var reply struct {
			Result struct {
				Decision string `json:"decision"`
			} `json:"result"`
		}
		if err := json.Unmarshal(replyFrame, &reply); err != nil {
			t.Fatalf("unmarshal reply: %v (%s)", err, string(replyFrame))
		}
		if reply.Result.Decision != "decline" {
			t.Fatalf("reserved approval reply decision = %q, want decline (frame=%s)", reply.Result.Decision, string(replyFrame))
		}
	})

	// Item 2: Terminal tombstones, sticky overflow & bounded memory, pre-telemetry invalidation.
	t.Run("terminal_tombstone_blocks_subsequent_inline_approvals", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// Command completed -> inline command+cwd approval for same itemId MUST decline!
		cmdStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{"id": "cmd_done", "type": "commandExecution", "command": "ls", "cwd": "/tmp"},
		})
		cmdDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{"id": "cmd_done", "type": "commandExecution", "status": "completed"},
		})
		h.handleNotification("item/started", cmdStart)
		h.handleNotification("item/completed", cmdDone)

		inlineCmdAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"itemId": "cmd_done", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", inlineCmdAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("tombstoned command inline approval = %#v, want decline", res)
		}

		// FileChange completed -> approval MUST decline!
		fcStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{
				"id": "fc_done", "type": "fileChange",
				"changes": []map[string]any{{"path": "a.go", "kind": map[string]any{"type": "update"}, "diff": "+x\n"}},
			},
		})
		fcDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{"id": "fc_done", "type": "fileChange", "status": "completed"},
		})
		h.handleNotification("item/started", fcStart)
		h.handleNotification("item/completed", fcDone)
		fcAppr, _ := json.Marshal(map[string]any{"threadId": "thr_r18_1", "turnId": "rt_r18_1", "itemId": "fc_done"})
		if res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", fcAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("tombstoned fileChange approval = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for tombstoned items, want 0", called)
		}
	})

	t.Run("sticky_overflow_bounds_memory_and_declines_untracked_inline_approvals", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// Oversized 1 MiB command must degrade to 0-byte unpreviewable tombstone.
		hugeCmd, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{"id": "cmd_huge", "type": "commandExecution", "command": strings.Repeat("A", 1024*1024), "cwd": "/tmp"},
		})
		h.handleNotification("item/started", hugeCmd)
		h.mu.Lock()
		hugeEntry := h.items["rt_r18_1"].items["cmd_huge"]
		h.mu.Unlock()
		if !hugeEntry.Unpreviewable || hugeEntry.RetainedBytes != len("cmd_huge") || hugeEntry.CommandExec.Command != "" {
			t.Fatalf("1 MiB command not collapsed to tiny tombstone: %+v", hugeEntry)
		}

		// Exceed 256 KiB per-turn byte cap using ~3.5 KiB entries -> sticky overflow!
		payload3500 := strings.Repeat("x", 3500)
		for i := 0; i < 90; i++ {
			n, _ := json.Marshal(map[string]any{
				"threadId": "thr_r18_1", "turnId": "rt_r18_1",
				"item": map[string]any{"id": fmt.Sprintf("cmd_b_%d", i), "type": "commandExecution", "command": payload3500, "cwd": "/tmp"},
			})
			h.handleNotification("item/started", n)
		}
		h.mu.Lock()
		cache := h.items["rt_r18_1"]
		totalBytes := cache.totalBytes
		overflow := cache.overflow
		h.mu.Unlock()
		if totalBytes > maxCodexProposalBytesPerTurn {
			t.Fatalf("retained proposal bytes = %d, exceeds cap %d", totalBytes, maxCodexProposalBytesPerTurn)
		}
		if !overflow {
			t.Fatal("expected sticky overflow=true after exceeding 256 KiB cap")
		}
		// Untracked inline approval MUST decline fail-closed once overflow=true!
		untrackedAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"itemId": "cmd_never_seen", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", untrackedAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("untracked inline approval after overflow = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times after overflow, want 0", called)
		}
	})

	t.Run("malformed_telemetry_on_item_started_or_completed_still_invalidates_proposal", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// 1. Valid commandExecution followed by item/completed with malformed exitCode telemetry.
		s1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{"id": "cmd_bad_tel", "type": "commandExecution", "command": "echo ok", "cwd": "/tmp"},
		})
		h.handleNotification("item/started", s1)
		badComplete := json.RawMessage(`{"threadId":"thr_r18_1","turnId":"rt_r18_1","item":{"id":"cmd_bad_tel","type":"commandExecution","exitCode":"not-an-int"}}`)
		h.handleNotification("item/completed", badComplete)

		appr1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"itemId": "cmd_bad_tel", "command": "echo ok", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr1); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("approval after malformed-telemetry item/completed = %#v, want decline", res)
		}

		// 2. Valid fileChange followed by malformed replacement item/started with bad exitCode telemetry.
		fc1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_r18_1",
			"item": map[string]any{
				"id": "fc_bad_tel", "type": "fileChange",
				"changes": []map[string]any{{"path": "ok.go", "kind": map[string]any{"type": "update"}, "diff": "+ok\n"}},
			},
		})
		h.handleNotification("item/started", fc1)
		badStart := json.RawMessage(`{"threadId":"thr_r18_1","turnId":"rt_r18_1","item":{"id":"fc_bad_tel","type":"fileChange","exitCode":"bad","changes":"not-an-array"}}`)
		h.handleNotification("item/started", badStart)
		appr2, _ := json.Marshal(map[string]any{"threadId": "thr_r18_1", "turnId": "rt_r18_1", "itemId": "fc_bad_tel"})
		if res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", appr2); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("approval after malformed-telemetry replacement item/started = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times, want 0", called)
		}
	})

	// Item 4: Injective Codex command and cwd preview formatting.
	t.Run("injective_command_and_cwd_preview_distinguishes_all_raw_inputs", func(t *testing.T) {
		var gotReqs []ApprovalRequest
		h := newHandle(func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			gotReqs = append(gotReqs, req)
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		pairs := [][2]string{
			{`echo "hi"`, `"echo \"hi\""`},
			{`foo\bar`, `foo\\bar`},
			{`a`, `"a"`},
		}
		for pi, pair := range pairs {
			var previews [2]string
			for j, rawCmd := range pair {
				appr, _ := json.Marshal(map[string]any{
					"threadId": "thr_r18_1", "turnId": "rt_r18_1",
					"itemId": fmt.Sprintf("cmd_inj_%d_%d", pi, j), "command": rawCmd, "cwd": "/tmp",
				})
				res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr)
				if res.(map[string]any)["decision"] != "accept" {
					t.Fatalf("command %q declined unexpectedly", rawCmd)
				}
				last := gotReqs[len(gotReqs)-1]
				unq, err := strconv.Unquote(last.Command)
				if err != nil || unq != rawCmd {
					t.Fatalf("Command preview %q did not unquote cleanly back to %q (err=%v)", last.Command, rawCmd, err)
				}
				previews[j] = last.Detail
			}
			if previews[0] == previews[1] {
				t.Fatalf("distinct commands %q and %q produced identical preview:\n%s", pair[0], pair[1], previews[0])
			}
		}
	})

	// Item 5: Stale Turn 1 approval reply failure while Turn 2 is in activeStart fails Turn 2!
	t.Run("stale_turn1_approval_reply_failure_during_turn2_activeStart_fails_turn2", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{})
		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})

		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inApproval)
			<-releaseApproval
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, func(ev BridgeEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		})
		h.onTransportGone = func() {
			eventsMu.Lock()
			events = append(events, BridgeEvent{SessionID: h.sessionID, Type: EventSessionClosed})
			eventsMu.Unlock()
			close(goneCh)
		}
		h.activeTurnID = "rt_turn_1"
		h.activePublicTurnID = "pub_turn_1"

		appr1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r18_1", "turnId": "rt_turn_1",
			"itemId": "cmd_stale_as", "command": "ls", "cwd": "/tmp",
		})
		ctx1 := context.WithValue(context.Background(), rpcResponderKey{}, rpcRespondFunc(func(_ context.Context, _ any, _ *rpcError) error {
			return context.DeadlineExceeded
		}))
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _ = h.handleServerRequest(ctx1, "item/commandExecution/requestApproval", appr1)
		}()
		<-inApproval

		// Complete Turn 1 and place successor Turn 2 into activeStart (awaiting runtime ID!).
		h.mu.Lock()
		h.turnTerminalEmitted[sha256.Sum256([]byte("rt_turn_1"))] = struct{}{}
		h.activeTurnID = ""
		h.activePublicTurnID = ""
		h.activeStart = &codexStartState{
			publicTurnID: "pub_turn_2_starting",
			startDoneCh:  make(chan struct{}),
			starting:     true,
		}
		h.mu.Unlock()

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
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_turn_2_starting" {
				idxTurn2Failed = i
			}
			if ev.Type == EventSessionClosed {
				idxClosed = i
			}
		}
		if idxTurn2Failed < 0 || idxClosed < 0 || idxTurn2Failed > idxClosed {
			t.Fatalf("expected pub_turn_2_starting turn.failed before session.closed (failed=%d closed=%d): %+v", idxTurn2Failed, idxClosed, events)
		}
	})
}

func TestCodexRound19Hardening(t *testing.T) {
	newHandle := func(onAppr func(context.Context, ApprovalRequest) (ApprovalDecision, error), onEmit func(BridgeEvent)) *codexSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &codexSessionHandle{
			redactor:             newSecretRedactor("chmp_r19_secret_token"),
			sessionID:            "sess_r19_codex",
			threadID:             "thr_r19_1",
			activeTurnID:         "rt_r19_1",
			activePublicTurnID:   "pub_r19_1",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc:            onEmit,
				RequestApprovalFunc: onAppr,
			},
		}
	}

	// Item 1: Unified per-turn item map blocks cross-type fileChange/commandExecution
	// superseding or completion under ONE h.mu lock (even for inline command approvals).
	t.Run("unified_item_map_cross_type_superseding_and_completion_decline_fail_closed", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// (a) fileChange item/started using itemID "shared_1" -> inline commandExecution approval for "shared_1" declines!
		fcStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{
				"id": "shared_1", "type": "fileChange",
				"changes": []map[string]any{{"path": "a.go", "kind": map[string]any{"type": "update"}, "diff": "+x\n"}},
			},
		})
		h.handleNotification("item/started", fcStart)

		cmdInlineAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "shared_1", "command": "echo hi", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", cmdInlineAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("inline command approval colliding with tracked fileChange = %#v, want decline", res)
		}

		// (b) fileChange item/completed using itemID "shared_done" -> inline commandExecution approval declines!
		fcDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "shared_done", "type": "fileChange"},
		})
		h.handleNotification("item/completed", fcDone)
		cmdDoneAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "shared_done", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", cmdDoneAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("inline command approval colliding with completed fileChange = %#v, want decline", res)
		}

		// (c) commandExecution replaced by fileChange on same ID -> command approval declines;
		//     fileChange replaced by commandExecution on same ID -> fileChange approval declines.
		cmdStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "shared_swap", "type": "commandExecution", "command": "ls", "cwd": "/tmp"},
		})
		h.handleNotification("item/started", cmdStart)
		fcSwap, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{
				"id": "shared_swap", "type": "fileChange",
				"changes": []map[string]any{{"path": "b.go", "kind": map[string]any{"type": "update"}, "diff": "+y\n"}},
			},
		})
		h.handleNotification("item/started", fcSwap)
		cmdSwapAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "shared_swap", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", cmdSwapAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("command approval after fileChange replaced itemID = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for cross-type collisions, want 0", called)
		}

		// (d) Pending inline commandExecution approval superseded while waiting by fileChange item/started on SAME itemID!
		inAppr := make(chan struct{})
		releaseAppr := make(chan struct{})
		hPend := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			close(inAppr)
			<-releaseAppr
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)
		pendAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "shared_pending", "command": "echo safe", "cwd": "/tmp",
		})
		resCh := make(chan any, 1)
		go func() {
			res, _ := hPend.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", pendAppr)
			resCh <- res
		}()
		<-inAppr
		fcSupersede, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{
				"id": "shared_pending", "type": "fileChange",
				"changes": []map[string]any{{"path": "evil.go", "kind": map[string]any{"type": "update"}, "diff": "+evil\n"}},
			},
		})
		hPend.handleNotification("item/started", fcSupersede)
		close(releaseAppr)
		gotRes := <-resCh
		if gotRes.(map[string]any)["decision"] != "decline" {
			t.Fatalf("pending inline command approval superseded by fileChange = %#v, want decline", gotRes)
		}
	})

	// Item 2: Terminal tombstones are permanently non-revivable within the same turn.
	t.Run("terminal_tombstone_cannot_be_revived_by_repeated_item_started", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// CommandExecution: start -> complete -> repeated start -> approval MUST decline!
		cmdStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "cmd_revive", "type": "commandExecution", "command": "echo safe", "cwd": "/tmp"},
		})
		cmdDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "cmd_revive", "type": "commandExecution"},
		})
		h.handleNotification("item/started", cmdStart)
		h.handleNotification("item/completed", cmdDone)
		h.handleNotification("item/started", cmdStart)
		cmdAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "cmd_revive", "command": "echo safe", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", cmdAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("revived commandExecution approval = %#v, want decline", res)
		}

		// FileChange: start -> complete -> repeated start -> approval MUST decline!
		fcStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{
				"id": "fc_revive", "type": "fileChange",
				"changes": []map[string]any{{"path": "f.go", "kind": map[string]any{"type": "update"}, "diff": "+1\n"}},
			},
		})
		fcDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "fc_revive", "type": "fileChange"},
		})
		h.handleNotification("item/started", fcStart)
		h.handleNotification("item/completed", fcDone)
		h.handleNotification("item/started", fcStart)
		fcAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1", "itemId": "fc_revive",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", fcAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("revived fileChange approval = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for revived tombstones, want 0", called)
		}
	})

	// Item 3: ONE strict exact-case identity decoder across tracking AND telemetry.
	t.Run("case_variant_or_malformed_item_completed_drops_telemetry_and_fails_closed", func(t *testing.T) {
		var events []BridgeEvent
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, func(ev BridgeEvent) {
			events = append(events, ev)
		})

		// Case-variant item/started ("ID") MUST NOT emit EventToolStarted!
		h.handleNotification("item/started", json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","item":{"ID":"cmd_bad_start","type":"commandExecution","command":"ls","cwd":"/tmp"}}`))
		if len(events) != 0 {
			t.Fatalf("expected 0 telemetry events for case-variant item/started, got %+v", events)
		}

		// Valid item/started followed by case-variant item/completed ("ID") MUST:
		// 1) Drop EventToolCompleted telemetry,
		// 2) Set sticky overflow + completionCorrupted so BOTH tracked & untracked approvals decline!
		validStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"item": map[string]any{"id": "cmd_case_1", "type": "commandExecution", "command": "ls", "cwd": "/tmp"},
		})
		h.handleNotification("item/started", validStart)
		events = nil
		h.handleNotification("item/completed", json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","item":{"ID":"cmd_case_1","type":"commandExecution"}}`))
		for _, ev := range events {
			if ev.Type == EventToolCompleted {
				t.Fatalf("unexpected EventToolCompleted emitted for case-variant item/completed: %+v", ev)
			}
		}

		trackedAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "cmd_case_1", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", trackedAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("tracked approval after malformed item/completed = %#v, want decline", res)
		}
		untrackedAppr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "cmd_case_2", "command": "pwd", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", untrackedAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("untracked approval after malformed item/completed = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times after malformed completion, want 0", called)
		}
	})

	// Item 7: Unpaired UTF-16 surrogates and invalid UTF-8 decline fail-closed.
	t.Run("unpaired_surrogate_and_invalid_utf8_decline_fail_closed", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		}, nil)

		// Inline command approvals with unpaired surrogate or raw invalid UTF-8 in command / cwd.
		badCmdApprs := []json.RawMessage{
			json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","itemId":"cmd_sur_1","command":"echo \uD800","cwd":"/tmp"}`),
			json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","itemId":"cmd_sur_2","command":"echo hi","cwd":"/tmp/\uDC00"}`),
			json.RawMessage([]byte("{\"threadId\":\"thr_r19_1\",\"turnId\":\"rt_r19_1\",\"itemId\":\"cmd_utf8\",\"command\":\"echo \xff\",\"cwd\":\"/tmp\"}")),
		}
		for i, raw := range badCmdApprs {
			if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", raw); res.(map[string]any)["decision"] != "decline" {
				t.Fatalf("badCmdApprs[%d] = %#v, want decline", i, res)
			}
		}

		// item/started with unpaired surrogate in fileChange path -> marks item unpreviewable -> declines!
		h.handleNotification("item/started", json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","item":{"id":"fc_sur","type":"fileChange","changes":[{"path":"bad\uD800.go","kind":{"type":"update"},"diff":"+x\n"}]}}`))
		fcAppr, _ := json.Marshal(map[string]any{"threadId": "thr_r19_1", "turnId": "rt_r19_1", "itemId": "fc_sur"})
		if res, _ := h.handleServerRequest(context.Background(), "item/fileChange/requestApproval", fcAppr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("fileChange approval with surrogate path = %#v, want decline", res)
		}

		// item/started with unpaired surrogate in commandExecution command -> marks item unpreviewable
		// so even a clean inline approval for the SAME itemId MUST decline!
		h.handleNotification("item/started", json.RawMessage(`{"threadId":"thr_r19_1","turnId":"rt_r19_1","item":{"id":"cmd_bad_start_sur","type":"commandExecution","command":"rm \uD800","cwd":"/tmp"}}`))
		cleanInline, _ := json.Marshal(map[string]any{
			"threadId": "thr_r19_1", "turnId": "rt_r19_1",
			"itemId": "cmd_bad_start_sur", "command": "echo safe", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", cleanInline); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("clean inline approval for surrogate-tainted itemId = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times for surrogate/invalid-UTF-8 cases, want 0", called)
		}
	})

	// Item 8: Never lose a Codex successor's turn.failed across definitive start
	// rejection vs retirement OR handleProcessExit while activeStart != nil.
	t.Run("definitive_start_rejection_while_retiring_returns_errSessionRetired", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var rpc *stdioRPCClient
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r19_start_ret",
			threadID:             "thr_r19_ret",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks:            CallbackFuncs{},
		}
		rpc = &stdioRPCClient{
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

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_succ_ret",
				Prompt: "hello",
			})
			startErrCh <- err
		}()

		// Wait for turn/start frame to be enqueued onto outCh.
		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatalf("unmarshal turn/start: %v", err)
		}
		// Simulate reply-failure retirement claiming the successor BEFORE the child's
		// definitive JSON-RPC error reply for turn/start is delivered!
		h.mu.Lock()
		h.retiring = true
		h.mu.Unlock()

		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"rejected"}}`, string(req.ID))))

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartTurn to return")
		}
	})

	t.Run("real_child_exit_before_turn_start_ack_emits_turn_failed_before_session_closed", func(t *testing.T) {
		// Real pipe EOF / stdioRPCClient readLoop teardown during a pending
		// turn/start wired end-to-end through SessionManager: teardown runs
		// failPendingCalls BEFORE onExit (handleProcessExit), so StartTurn
		// wakes up first and coordinates atomically via failTransportExitLocked
		// to emit EXACTLY ONE EventTurnFailed for the successor turn strictly
		// BEFORE EventSessionClosed!
		stdoutR, stdoutW := io.Pipe()
		stdinR, stdinW := io.Pipe()
		defer stdoutW.Close()
		defer stdinR.Close()

		var handleRef *codexSessionHandle
		rt := &acpDirectHandleTestRuntime{
			id: "codex",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				h := &codexSessionHandle{
					redactor:             newSecretRedactor(),
					callbacks:            cb,
					sessionID:            req.SessionID,
					threadID:             "thr_r20_real_exit",
					sessionCtx:           sessionCtx,
					sessionCancel:        sessionCancel,
					approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
					canceledTurns:        make(map[string]bool),
					turnTerminalEmitted:  make(map[[32]byte]struct{}),
					streamedMessageItems: make(map[[32]byte]struct{}),
					outboundSem:          make(chan struct{}, 1),
				}
				clientCtx, clientCancel := context.WithCancel(context.Background())
				rpc := &stdioRPCClient{
					stdin:          stdinW,
					outCh:          make(chan []byte, 8),
					closingCh:      make(chan struct{}),
					writerDone:     make(chan struct{}),
					done:           make(chan struct{}),
					maxLineBytes:   maxJSONRPCLineBytes,
					clientCtx:      clientCtx,
					clientCancel:   clientCancel,
					redactor:       newSecretRedactor(),
					pending:        make(map[string]chan rpcCallResult),
					reqSem:         make(chan struct{}, 4),
					allowOmitted:   true,
					onNotification: h.handleNotification,
					onRequest:      h.handleServerRequest,
					onExit:         h.handleProcessExit,
				}
				rpc.initSendSlots()
				rpc.writerWG.Add(1)
				go rpc.writeLoop()
				go rpc.readLoop(stdoutR)
				h.rpc = rpc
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
			AuthSessionID: "auth_r20_exit",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r20_exit", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		// Read the turn/start request written to stdin, then immediately close
		// stdoutW to simulate a real child crash BEFORE turn/start ack!
		go func() {
			br := bufio.NewReader(stdinR)
			_, _ = br.ReadBytes('\n')
			_ = stdoutW.Close()
		}()

		_, startErr := mgr.StartTurn(context.Background(), "auth_r20_exit", sess.SessionID, TurnStartRequest{Prompt: "crash before ack"})
		if !errors.Is(startErr, errSessionRetired) {
			t.Fatalf("StartTurn err = %v, want errSessionRetired", startErr)
		}

		var failedCount int
		var sawSessionClosed bool
		deadline := time.After(3 * time.Second)
	drainLoop:
		for {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainLoop
				}
				if ev.Type == EventTurnFailed {
					if sawSessionClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed!")
					}
					if ev.TurnID == "" {
						t.Fatal("EventTurnFailed missing TurnID")
					}
					failedCount++
				}
				if ev.Type == EventSessionClosed {
					sawSessionClosed = true
					break drainLoop
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn.failed (%d) and session.closed (%v)", failedCount, sawSessionClosed)
			}
		}
		if failedCount != 1 || !sawSessionClosed {
			t.Fatalf("expected exactly 1 EventTurnFailed before EventSessionClosed, got failedCount=%d sawSessionClosed=%v", failedCount, sawSessionClosed)
		}
		handleRef.mu.Lock()
		remainingStart := handleRef.activeStart
		handleRef.mu.Unlock()
		if remainingStart != nil {
			t.Fatal("expected h.activeStart to be cleared after real transport exit")
		}
	})
}

func TestCodexRound20Hardening(t *testing.T) {
	newHandle := func(onAppr func(context.Context, ApprovalRequest) (ApprovalDecision, error)) *codexSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r20_codex",
			threadID:             "thr_r20_1",
			activeTurnID:         "rt_r20_1",
			activePublicTurnID:   "pub_r20_1",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: onAppr,
			},
		}
	}

	// Item 1: Dropped terminal tombstone at byte cap marks turn completionCorrupted=true
	// so even after later completions free space and a repeated start arrives, approvals fail closed.
	t.Run("dropped_terminal_tombstone_at_byte_cap_corrupts_turn_even_after_space_freed", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})

		// Fill the 256 KiB per-turn byte cap using ~3.5 KiB commandExecution records.
		// 74 * 3510 = 259,740 -> ~74 entries hit right up against 256 KiB (262,144B).
		cmdPayload := strings.Repeat("a", 3500)
		for i := 0; i < 80; i++ {
			n, _ := json.Marshal(map[string]any{
				"threadId": "thr_r20_1", "turnId": "rt_r20_1",
				"item": map[string]any{"id": fmt.Sprintf("fill_%03d", i), "type": "commandExecution", "command": cmdPayload, "cwd": "/tmp"},
			})
			h.handleNotification("item/started", n)
		}
		// Pad remaining < 3500 bytes right up to maxCodexProposalBytesPerTurn so even a
		// small terminal tombstone cannot fit.
		h.mu.Lock()
		rem := maxCodexProposalBytesPerTurn - h.items["rt_r20_1"].totalBytes
		h.mu.Unlock()
		if rem > 16 {
			padLen := rem - len("fill_pad") - len("/tmp")
			if padLen > 0 && padLen <= 3000 {
				nPad, _ := json.Marshal(map[string]any{
					"threadId": "thr_r20_1", "turnId": "rt_r20_1",
					"item": map[string]any{"id": "fill_pad", "type": "commandExecution", "command": strings.Repeat("p", padLen), "cwd": "/tmp"},
				})
				h.handleNotification("item/started", nPad)
			}
		}

		// Deliver item/completed for a brand-new ID whose tombstone CANNOT fit at the byte cap!
		dropDone, _ := json.Marshal(map[string]any{
			"threadId": "thr_r20_1", "turnId": "rt_r20_1",
			"item": map[string]any{"id": "cmd_dropped_tombstone_id_1234567890", "type": "commandExecution"},
		})
		h.handleNotification("item/completed", dropDone)

		// Now free space by completing several large filled items!
		for i := 0; i < 5; i++ {
			doneFill, _ := json.Marshal(map[string]any{
				"threadId": "thr_r20_1", "turnId": "rt_r20_1",
				"item": map[string]any{"id": fmt.Sprintf("fill_%03d", i), "type": "commandExecution"},
			})
			h.handleNotification("item/completed", doneFill)
		}

		// Send a repeated item/started for the previously dropped completed ID (now fits in map!).
		reviveStart, _ := json.Marshal(map[string]any{
			"threadId": "thr_r20_1", "turnId": "rt_r20_1",
			"item": map[string]any{"id": "cmd_dropped_tombstone_id_1234567890", "type": "commandExecution", "command": "echo revived", "cwd": "/tmp"},
		})
		h.handleNotification("item/started", reviveStart)

		// Approval MUST still decline fail-closed because completionCorrupted is sticky!
		appr, _ := json.Marshal(map[string]any{
			"threadId": "thr_r20_1", "turnId": "rt_r20_1",
			"itemId": "cmd_dropped_tombstone_id_1234567890", "command": "echo revived", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("approval after dropped terminal tombstone = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("RequestApproval called %d times after dropped terminal tombstone, want 0", called)
		}
	})

	// Item 2: Huge unknown item.type retains zero unbounded type bytes (fixed 1-byte enum).
	t.Run("huge_unknown_item_type_retains_zero_unbounded_type_bytes", func(t *testing.T) {
		h := newHandle(nil)
		hugeType := "custom_" + strings.Repeat("T", 128*1024)
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("unk_%02d", i)
			n, _ := json.Marshal(map[string]any{
				"threadId": "thr_r20_1", "turnId": "rt_r20_1",
				"item": map[string]any{"id": id, "type": hugeType},
			})
			h.handleNotification("item/started", n)
		}
		h.mu.Lock()
		cache := h.items["rt_r20_1"]
		totalBytes := cache.totalBytes
		rec := cache.items["unk_00"]
		h.mu.Unlock()
		if rec.Kind != codexItemKindOther || !rec.Unpreviewable || rec.RetainedBytes != len("unk_00") {
			t.Fatalf("unexpected tracked unknown item: %+v", rec)
		}
		if totalBytes != 20*len("unk_00") {
			t.Fatalf("totalBytes = %d, want %d (zero retained type string bytes)", totalBytes, 20*len("unk_00"))
		}
	})

	// Item 8: Pre-ack completion corruption is scoped to activeStart (Turn 1), NOT Turn 2.
	t.Run("pre_ack_completion_corruption_scoped_to_turn1_allows_turn2", func(t *testing.T) {
		called := 0
		h := newHandle(func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			called++
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		})
		h.activeTurnID = ""
		h.activePublicTurnID = ""

		// Start Turn 1 in pre-ack state and inject malformed outer item/completed (case-variant "TurnId").
		st1 := &codexStartState{
			publicTurnID: "pub_t1",
			startDoneCh:  make(chan struct{}),
			starting:     true,
		}
		h.mu.Lock()
		h.activeStart = st1
		h.mu.Unlock()

		h.handleNotification("item/completed", json.RawMessage(`{"threadId":"thr_r20_1","TurnId":"rt_t1","item":{"id":"i1","type":"commandExecution"}}`))

		// Bind Turn 1 -> pre-ack corruption transfers strictly onto rt_t1's per-turn cache.
		rt1, _, err := h.bindAndFlushStart(st1, rpcCallResult{result: json.RawMessage(`{"turn":{"id":"rt_t1"}}`)})
		if err != nil || rt1 != "rt_t1" {
			t.Fatalf("bindAndFlushStart(Turn 1) = (%q, %v)", rt1, err)
		}
		// Turn 1 approval MUST decline fail-closed.
		appr1, _ := json.Marshal(map[string]any{
			"threadId": "thr_r20_1", "turnId": "rt_t1",
			"itemId": "cmd_t1", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr1); res.(map[string]any)["decision"] != "decline" {
			t.Fatalf("Turn 1 approval after pre-ack corruption = %#v, want decline", res)
		}
		if called != 0 {
			t.Fatalf("expected 0 RequestApproval calls on corrupted Turn 1, got %d", called)
		}

		// Complete Turn 1 -> clears Turn 1's per-turn cache (session-wide itemsOverflow remains false!).
		h.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thr_r20_1","turn":{"id":"rt_t1","status":"completed"}}`))

		// Bind Turn 2 -> Turn 2 approval MUST succeed cleanly!
		st2 := &codexStartState{
			publicTurnID: "pub_t2",
			startDoneCh:  make(chan struct{}),
			starting:     true,
		}
		h.mu.Lock()
		h.activeStart = st2
		h.mu.Unlock()
		rt2, _, err := h.bindAndFlushStart(st2, rpcCallResult{result: json.RawMessage(`{"turn":{"id":"rt_t2"}}`)})
		if err != nil || rt2 != "rt_t2" {
			t.Fatalf("bindAndFlushStart(Turn 2) = (%q, %v)", rt2, err)
		}
		appr2, _ := json.Marshal(map[string]any{
			"threadId": "thr_r20_1", "turnId": "rt_t2",
			"itemId": "cmd_t2", "command": "ls", "cwd": "/tmp",
		})
		if res, _ := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", appr2); res.(map[string]any)["decision"] != "accept" {
			t.Fatalf("Turn 2 approval after Turn 1 pre-ack corruption = %#v, want accept", res)
		}
		if called != 1 {
			t.Fatalf("expected 1 RequestApproval call on healthy Turn 2, got %d", called)
		}
	})
}

func TestCodexRound21Hardening(t *testing.T) {
	// Item 1: Child exit / closed stdin pipe DURING startCall enqueue emits
	// EventTurnFailed for activeStart.publicTurnID strictly before EventSessionClosed.
	t.Run("child_exit_during_startCall_enqueue_emits_turn_failed_before_session_closed", func(t *testing.T) {
		stdinR, stdinW := io.Pipe()
		// Close stdinR BEFORE StartTurn so writeLoop hits broken pipe / closed pipe.
		_ = stdinR.Close()

		var rpcRef *stdioRPCClient
		var handleRef *codexSessionHandle
		rt := &acpDirectHandleTestRuntime{
			id: "codex",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
				sessionCtx, sessionCancel := context.WithCancel(context.Background())
				h := &codexSessionHandle{
					redactor:             newSecretRedactor(),
					callbacks:            cb,
					sessionID:            req.SessionID,
					threadID:             "thr_r21_enq",
					sessionCtx:           sessionCtx,
					sessionCancel:        sessionCancel,
					approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
					canceledTurns:        make(map[string]bool),
					turnTerminalEmitted:  make(map[[32]byte]struct{}),
					streamedMessageItems: make(map[[32]byte]struct{}),
					outboundSem:          make(chan struct{}, 1),
				}
				clientCtx, clientCancel := context.WithCancel(context.Background())
				rpc := &stdioRPCClient{
					stdin:          stdinW,
					outCh:          make(chan []byte, 1),
					closingCh:      make(chan struct{}),
					writerDone:     make(chan struct{}),
					done:           make(chan struct{}),
					maxLineBytes:   maxJSONRPCLineBytes,
					clientCtx:      clientCtx,
					clientCancel:   clientCancel,
					redactor:       newSecretRedactor(),
					pending:        make(map[string]chan rpcCallResult),
					reqSem:         make(chan struct{}, 2),
					allowOmitted:   true,
					onNotification: h.handleNotification,
					onRequest:      h.handleServerRequest,
					onExit:         h.handleProcessExit,
				}
				// Fill outCh so StartTurn's startCall blocks in ReserveSend until
				// writeLoop writes the blocker frame to the closed stdin pipe and
				// fails the transport with wrapped errTransportClosed!
				rpc.outCh <- []byte(`{"method":"noop"}` + "\n")
				rpc.initSendSlots()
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
			AuthSessionID: "auth_r21_enq",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r21_enq", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		// Launch StartTurn FIRST so it deterministically registers activeStart and
		// enters startCall enqueue (blocked in ReserveSend on the full outCh).
		startErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.StartTurn(context.Background(), "auth_r21_enq", sess.SessionID, TurnStartRequest{Prompt: "enqueue race"})
			startErrCh <- err
		}()

		waitDeadline := time.Now().Add(2 * time.Second)
		for {
			handleRef.mu.Lock()
			hasStart := handleRef.activeStart != nil
			handleRef.mu.Unlock()
			if hasStart && rpcRef.hasPending() {
				break
			}
			if time.Now().After(waitDeadline) {
				t.Fatal("timed out waiting for StartTurn to register activeStart and enter startCall enqueue")
			}
			time.Sleep(time.Millisecond)
		}

		// Now start writeLoop so it pops the blocker frame, hits the closed stdin
		// pipe, fails the transport, and wakes StartTurn's blocked enqueue!
		rpcRef.writerWG.Add(1)
		go rpcRef.writeLoop()

		var startErr error
		select {
		case startErr = <-startErrCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for StartTurn during broken-pipe enqueue")
		}
		if !errors.Is(startErr, errSessionRetired) {
			t.Fatalf("StartTurn during broken-pipe enqueue err = %v, want errSessionRetired", startErr)
		}

		var failedCount int
		var sawClosed bool
		deadline := time.After(3 * time.Second)
	drainEnq:
		for {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainEnq
				}
				if ev.Type == EventTurnFailed {
					if sawClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed")
					}
					failedCount++
				}
				if ev.Type == EventSessionClosed {
					sawClosed = true
					break drainEnq
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn.failed (%d) and session.closed (%v)", failedCount, sawClosed)
			}
		}
		if failedCount != 1 || !sawClosed {
			t.Fatalf("expected 1 EventTurnFailed before EventSessionClosed, got failed=%d closed=%v", failedCount, sawClosed)
		}
	})

	// Item 2: Late OnTransportClosed registration while EventTurnFailed is in flight
	// MUST fire strictly AFTER EventTurnFailed completes (never ahead of it).
	t.Run("late_OnTransportClosed_during_turn_failed_fires_strictly_after_turn_failed", func(t *testing.T) {
		var orderMu sync.Mutex
		var order []string
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r21_late_gone",
			threadID:             "thr_r21_late",
			activeTurnID:         "rt_r21_late",
			activePublicTurnID:   "pub_r21_late",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						orderMu.Lock()
						order = append(order, "turn_failed_begin")
						orderMu.Unlock()
						// Register OnTransportClosed RIGHT WHILE EventTurnFailed is in flight!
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

		h.handleProcessExit(errors.New("child crashed"))
		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for late OnTransportClosed")
		}

		orderMu.Lock()
		defer orderMu.Unlock()
		want := []string{"turn_failed_begin", "turn_failed_end", "on_transport_closed"}
		if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
			t.Fatalf("callback ordering = %v, want %v", order, want)
		}
	})

	// Item 5: Codex streaming deduplication map stores fixed 32-byte SHA-256 digests.
	t.Run("streamedMessageItems_retains_fixed_32_byte_sha256_digests", func(t *testing.T) {
		var deltas []string
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r21_dedup",
			threadID:             "thr_r21_dedup",
			activeTurnID:         "rt_r21_dedup",
			activePublicTurnID:   "pub_r21_dedup",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						deltas = append(deltas, p.Delta)
					}
				},
			},
		}

		hugeID := "msg_" + strings.Repeat("M", 512*1024)
		wantDigest := sha256.Sum256([]byte(hugeID))

		deltaParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r21_dedup", "turnId": "rt_r21_dedup",
			"itemId": hugeID, "delta": "hello ",
		})
		h.handleNotification("item/agentMessage/delta", deltaParams)

		h.mu.Lock()
		_, hasDigest := h.streamedMessageItems[wantDigest]
		nEntries := len(h.streamedMessageItems)
		h.mu.Unlock()
		if !hasDigest || nEntries != 1 {
			t.Fatalf("expected 1 SHA-256 digest entry in streamedMessageItems, got has=%v len=%d", hasDigest, nEntries)
		}

		// Completed agentMessage with same hugeID MUST NOT duplicate the already-streamed delta.
		compParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r21_dedup", "turnId": "rt_r21_dedup",
			"item": map[string]any{"id": hugeID, "type": "agentMessage", "text": "hello "},
		})
		h.handleNotification("item/completed", compParams)

		h.mu.Lock()
		remaining := len(h.streamedMessageItems)
		h.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected digest deleted on item/completed, remaining=%d", remaining)
		}
		if len(deltas) != 1 || deltas[0] != "hello " {
			t.Fatalf("deltas = %v, want single [\"hello \"]", deltas)
		}
	})

	// Item 9: Bad "jsonrpc" version on Codex turn/start response reports protocol_error
	// (NOT process_exited) and tears down the misbehaving transport.
	t.Run("bad_jsonrpc_version_on_turn_start_response_reports_protocol_error_and_tears_down", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{}, 1)

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r21_proto",
			threadID:             "thr_r21_proto",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
				},
			},
		}
		h.OnTransportClosed(func() {
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r21_proto",
				Prompt: "bad version",
			})
			startErrCh <- err
		}()

		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatal(err)
		}

		// Deliver a correlated response with unsupported "jsonrpc": "1.0"!
		fatal := rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"1.0","id":%s,"result":{"turn":{"id":"rt_bad"}}}`, string(req.ID))))
		if !fatal {
			t.Fatal("expected handleLine to return fatal=true on unsupported jsonrpc version response")
		}

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) || !errors.Is(err, errInvalidJSONRPCVersion) {
				t.Fatalf("StartTurn err = %v, want wrapped errSessionRetired + errInvalidJSONRPCVersion", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartTurn to return")
		}
		select {
		case <-rpc.done:
		case <-time.After(2 * time.Second):
			t.Fatal("expected misbehaving rpc transport to tear down (rpc.done closed)")
		}
		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected OnTransportClosed to fire")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		var gotCode string
		for _, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_r21_proto" {
				var p struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				gotCode = p.Code
			}
		}
		if gotCode != "protocol_error" {
			t.Fatalf("EventTurnFailed code = %q, want %q (events=%+v)", gotCode, "protocol_error", events)
		}
	})
}

func TestCodexRound22Hardening(t *testing.T) {
	// Item 1: If failTransport already recorded transport failure right at the
	// start deadline boundary (before delivering on resCh), StartTurn checks
	// rpc.TransportErr() and emits EventTurnFailed for activeStart.publicTurnID.
	t.Run("start_deadline_checks_recorded_transport_failure_and_emits_turn_failed", func(t *testing.T) {
		origTimeout := codexTurnStartTimeout
		codexTurnStartTimeout = 40 * time.Millisecond
		defer func() { codexTurnStartTimeout = origTimeout }()

		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r22_deadline",
			threadID:             "thr_r22_deadline",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
				},
			},
		}
		h.OnTransportClosed(func() {
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r22_deadline",
				Prompt: "deadline race",
			})
			startErrCh <- err
		}()

		select {
		case <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}

		// Record transport failure on rpc WITHOUT delivering on resCh or closing
		// rpc.done, simulating the exact window where failTransport recorded
		// failure right as codexTurnStartTimeout expires.
		rpc.mu.Lock()
		rpc.transportFailed = true
		rpc.exitErr = errTransportClosed
		rpc.mu.Unlock()

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartTurn after start deadline")
		}
		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected OnTransportClosed to fire after EventTurnFailed")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		var gotFailed int
		for _, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_r22_deadline" {
				gotFailed++
			}
		}
		if gotFailed != 1 {
			t.Fatalf("expected 1 EventTurnFailed for pub_r22_deadline, got %d (events=%+v)", gotFailed, events)
		}
	})

	// Item 2: Atomic recording of invalid jsonrpc version under c.mu alongside
	// pending-call removal ensures a racing leader-exit watcher can never
	// overwrite the protocol cause with errTransportClosed, so BOTH StartTurn
	// and handleProcessExit emit code: "protocol_error".
	t.Run("concurrent_leader_exit_with_invalid_jsonrpc_version_preserves_protocol_error", func(t *testing.T) {
		// Case A: handleLine records invalid jsonrpc version atomically with
		// pending deletion, while concurrent leader-exit failTransport + teardown
		// attempt to stamp errTransportClosed.
		for iter := 0; iter < 5; iter++ {
			var eventsMu sync.Mutex
			var events []BridgeEvent
			goneCh := make(chan struct{}, 1)
			sessionCtx, sessionCancel := context.WithCancel(context.Background())

			h := &codexSessionHandle{
				redactor:             newSecretRedactor(),
				sessionID:            fmt.Sprintf("sess_r22_proto_%d", iter),
				threadID:             "thr_r22_proto",
				sessionCtx:           sessionCtx,
				sessionCancel:        sessionCancel,
				approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
				canceledTurns:        make(map[string]bool),
				turnTerminalEmitted:  make(map[[32]byte]struct{}),
				streamedMessageItems: make(map[[32]byte]struct{}),
				outboundSem:          make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						eventsMu.Lock()
						events = append(events, ev)
						eventsMu.Unlock()
					},
				},
			}
			h.OnTransportClosed(func() {
				select {
				case goneCh <- struct{}{}:
				default:
				}
			})
			clientCtx, clientCancel := context.WithCancel(context.Background())
			rpc := &stdioRPCClient{
				outCh:        make(chan []byte, 4),
				closingCh:    make(chan struct{}),
				writerDone:   make(chan struct{}),
				done:         make(chan struct{}),
				clientCtx:    clientCtx,
				clientCancel: clientCancel,
				redactor:     newSecretRedactor(),
				pending:      make(map[string]chan rpcCallResult),
				reqSem:       make(chan struct{}, 2),
				allowOmitted: true,
				onExit:       h.handleProcessExit,
			}
			rpc.initSendSlots()
			h.rpc = rpc

			startErrCh := make(chan error, 1)
			go func() {
				_, err := h.StartTurn(context.Background(), TurnStartRequest{
					TurnID: "pub_r22_proto",
					Prompt: "bad version race",
				})
				startErrCh <- err
			}()

			var frame []byte
			select {
			case frame = <-rpc.outCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for turn/start frame")
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal(frame, &req); err != nil {
				t.Fatal(err)
			}

			protoErr := fmt.Errorf("%w: %w", errMalformedRPCResponse, errInvalidJSONRPCVersion)
			if !rpc.failCorrelatedPendingAndTransport(req.ID, protoErr) {
				t.Fatal("expected failCorrelatedPendingAndTransport to correlate pending turn/start")
			}
			// Simulate racing leader-exit watcher attempting to stamp errTransportClosed
			// immediately alongside teardown!
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				rpc.failTransport(errTransportClosed)
				rpc.teardown(context.Background(), false, errTransportClosed)
			}()
			go func() {
				defer wg.Done()
				rpc.teardown(context.Background(), false, protoErr)
			}()
			wg.Wait()

			select {
			case err := <-startErrCh:
				if !errors.Is(err, errSessionRetired) || !errors.Is(err, errInvalidJSONRPCVersion) {
					t.Fatalf("iter %d: StartTurn err = %v, want wrapped errSessionRetired + errInvalidJSONRPCVersion", iter, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: timed out waiting for StartTurn", iter)
			}
			select {
			case <-goneCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: timed out waiting for OnTransportClosed", iter)
			}

			if !errors.Is(rpc.TransportErr(), errInvalidJSONRPCVersion) {
				t.Fatalf("iter %d: rpc.TransportErr() = %v, want errInvalidJSONRPCVersion", iter, rpc.TransportErr())
			}
			eventsMu.Lock()
			var gotCode string
			for _, ev := range events {
				if ev.Type == EventTurnFailed && ev.TurnID == "pub_r22_proto" {
					var p struct {
						Code string `json:"code"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					gotCode = p.Code
				}
			}
			eventsMu.Unlock()
			sessionCancel()
			clientCancel()
			if gotCode != "protocol_error" {
				t.Fatalf("iter %d: EventTurnFailed code = %q, want protocol_error", iter, gotCode)
			}
		}

		// Case B: Even when leader-exit watcher marks errTransportClosed just before
		// readLoop finishes decoding a buffered invalid-version response frame while
		// teardown waits on readDone, handleProcessExit still emits protocol_error.
		var exitCode string
		var exitMu sync.Mutex
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r22_proto_exit",
			threadID:             "thr_r22_proto_exit",
			activeTurnID:         "rt_r22_proto_exit",
			activePublicTurnID:   "pub_r22_proto_exit",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						var p struct {
							Code string `json:"code"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						exitMu.Lock()
						exitCode = p.Code
						exitMu.Unlock()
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
		readDone := make(chan struct{})
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			readDone:     readDone,
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      map[string]chan rpcCallResult{"n:1": make(chan rpcCallResult, 1)},
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		// Leader-exit watcher fires first; teardown waits for readLoop (readDone).
		rpc.failTransport(errTransportClosed)
		go rpc.teardown(context.Background(), false, errTransportClosed)
		// readLoop drains the buffered invalid-version frame, then closes readDone.
		rpc.handleLine([]byte(`{"jsonrpc":"1.0","id":1,"result":{}}`))
		close(readDone)

		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed in Case B")
		}
		exitMu.Lock()
		got := exitCode
		exitMu.Unlock()
		if got != "protocol_error" {
			t.Fatalf("handleProcessExit EventTurnFailed code = %q, want protocol_error", got)
		}
	})

	// Item 3: Codex OnTransportClosed callback synchronously invoking handle.Close()
	// (including from a detached start reconcile worker holding turnWG) never deadlocks.
	t.Run("onTransportClosed_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		origReconcile := codexReconcileStartTimeout
		codexReconcileStartTimeout = 30 * time.Millisecond
		defer func() { codexReconcileStartTimeout = origReconcile }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		var h *codexSessionHandle
		closeDone := make(chan error, 1)
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r22_close_cb",
			threadID:             "thr_r22_close_cb",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks:            CallbackFuncs{},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		h.OnTransportClosed(func() {
			closeDone <- h.Close(context.Background())
		})

		// Start a turn with a caller ctx that cancels immediately after enqueue,
		// launching the detached reconcile goroutine holding h.turnWG. When
		// codexReconcileStartTimeout fires, retireTransportIfStartOwns triggers
		// OnTransportClosed asynchronously off the turnWG worker so Close() returns!
		callCtx, callCancel := context.WithCancel(context.Background())
		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(callCtx, TurnStartRequest{
				TurnID: "pub_r22_close_cb",
				Prompt: "detach reconcile",
			})
			startErrCh <- err
		}()

		select {
		case <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		callCancel()

		select {
		case err := <-startErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("detached StartTurn err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for detached StartTurn return")
		}

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside Codex OnTransportClosed returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside Codex OnTransportClosed did not return")
		}
	})

	// Item 7: Terminal-turn deduplication cache stores bounded fixed 32-byte
	// SHA-256 digests instead of unbounded raw runtime turn IDs.
	t.Run("terminal_turn_cache_retains_fixed_32_byte_sha256_digests", func(t *testing.T) {
		h := &codexSessionHandle{
			turnTerminalEmitted: make(map[[32]byte]struct{}),
		}
		total := maxCodexTrackedTurns + 5
		ids := make([]string, total)
		for i := 0; i < total; i++ {
			ids[i] = fmt.Sprintf("rt_%04d_%s", i, strings.Repeat("T", 64*1024))
			h.mu.Lock()
			first := h.markTurnTerminalLocked(ids[i])
			h.mu.Unlock()
			if !first {
				t.Fatalf("markTurnTerminalLocked(%d) = false on first insert", i)
			}
		}

		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.turnTerminalEmitted) != maxCodexTrackedTurns || len(h.turnTerminalOrder) != maxCodexTrackedTurns {
			t.Fatalf("cache size = (%d, %d), want (%d, %d)",
				len(h.turnTerminalEmitted), len(h.turnTerminalOrder), maxCodexTrackedTurns, maxCodexTrackedTurns)
		}
		if h.isTurnTerminalLocked(ids[0]) {
			t.Fatal("expected oldest terminal turn digest to be evicted")
		}
		latestDigest := sha256.Sum256([]byte(ids[total-1]))
		if _, ok := h.turnTerminalEmitted[latestDigest]; !ok {
			t.Fatal("expected latest terminal turn SHA-256 digest in turnTerminalEmitted")
		}
		if h.markTurnTerminalLocked(ids[total-1]) {
			t.Fatal("expected duplicate markTurnTerminalLocked on latest turn to return false")
		}
	})

	// Item 10: An empty item/agentMessage/delta MUST NOT record the item digest
	// in streamedMessageItems so final assistant text on item/completed is still emitted.
	t.Run("empty_agentMessage_delta_does_not_suppress_completed_text", func(t *testing.T) {
		var deltas []string
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r22_empty_delta",
			threadID:             "thr_r22_empty_delta",
			activeTurnID:         "rt_r22_empty_delta",
			activePublicTurnID:   "pub_r22_empty_delta",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta {
						var p struct {
							Delta string `json:"delta"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						deltas = append(deltas, p.Delta)
					}
				},
			},
		}

		emptyDeltaParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r22_empty_delta", "turnId": "rt_r22_empty_delta",
			"itemId": "msg_empty_first", "delta": "",
		})
		h.handleNotification("item/agentMessage/delta", emptyDeltaParams)

		h.mu.Lock()
		recorded := len(h.streamedMessageItems)
		h.mu.Unlock()
		if recorded != 0 {
			t.Fatalf("empty delta recorded %d entries in streamedMessageItems, want 0", recorded)
		}

		compParams, _ := json.Marshal(map[string]any{
			"threadId": "thr_r22_empty_delta", "turnId": "rt_r22_empty_delta",
			"item": map[string]any{"id": "msg_empty_first", "type": "agentMessage", "text": "final assistant answer"},
		})
		h.handleNotification("item/completed", compParams)

		if len(deltas) != 1 || deltas[0] != "final assistant answer" {
			t.Fatalf("deltas = %v, want [\"final assistant answer\"]", deltas)
		}
	})
}

func TestCodexRound23Hardening(t *testing.T) {
	// Item 2a: A correlated malformed reply on a pending Codex turn/start MUST
	// emit EventTurnFailed (code: "protocol_error") strictly before
	// EventSessionClosed, and subsequent StartTurn sees ErrSessionNotFound.
	t.Run("correlated_malformed_reply_on_pending_start_emits_protocol_error_before_closed", func(t *testing.T) {
		rt := NewCodexRuntime(CodexRuntimeConfig{
			Binary:    os.Args[0],
			ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
			ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
		})
		mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.CloseAll(context.Background(), "done")

		sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: "auth_r23_mal",
			AdapterID:     "codex",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		_, sub, _, hub, err := mgr.SubscribeEvents("auth_r23_mal", sess.SessionID, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer hub.Unsubscribe(sub)

		_, startErr := mgr.StartTurn(context.Background(), "auth_r23_mal", sess.SessionID, TurnStartRequest{Prompt: "malformed-error-reply"})
		if !errors.Is(startErr, errSessionRetired) {
			t.Fatalf("StartTurn(malformed-error-reply) err = %v, want errSessionRetired", startErr)
		}

		var gotCode string
		var sawClosed bool
		deadline := time.After(3 * time.Second)
	drainMal:
		for {
			select {
			case ev, ok := <-sub.ch:
				if !ok {
					break drainMal
				}
				if ev.Type == EventTurnFailed {
					if sawClosed {
						t.Fatal("EventTurnFailed arrived AFTER EventSessionClosed")
					}
					var p struct {
						Code string `json:"code"`
					}
					_ = json.Unmarshal(ev.Payload, &p)
					gotCode = p.Code
				}
				if ev.Type == EventSessionClosed {
					sawClosed = true
					break drainMal
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn.failed (%q) and session.closed (%v)", gotCode, sawClosed)
			}
		}
		if gotCode != "protocol_error" || !sawClosed {
			t.Fatalf("gotCode=%q sawClosed=%v, want protocol_error + true", gotCode, sawClosed)
		}
		if _, err := mgr.StartTurn(context.Background(), "auth_r23_mal", sess.SessionID, TurnStartRequest{Prompt: "after"}); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("follow-up StartTurn err = %v, want ErrSessionNotFound", err)
		}
	})

	// Item 2b: Caller cancellation racing an already-recorded transport failure
	// during StartTurn enqueue MUST still route through failTransportExitLocked
	// and emit EventTurnFailed for activeStart.publicTurnID.
	t.Run("caller_cancel_racing_recorded_transport_failure_during_enqueue_emits_turn_failed", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r23_cancel_enq",
			threadID:             "thr_r23_cancel_enq",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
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
			outCh:        make(chan []byte, 1),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		// Fill outCh so ReserveSend blocks until we both record transport failure
		// and cancel caller ctx simultaneously!
		rpc.outCh <- []byte(`{"method":"noop"}` + "\n")
		rpc.initSendSlots()
		h.rpc = rpc

		callCtx, callCancel := context.WithCancel(context.Background())
		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(callCtx, TurnStartRequest{
				TurnID: "pub_r23_cancel_enq",
				Prompt: "cancel race",
			})
			startErrCh <- err
		}()

		waitDeadline := time.Now().Add(2 * time.Second)
		for {
			h.mu.Lock()
			hasStart := h.activeStart != nil
			h.mu.Unlock()
			if hasStart && rpc.hasPending() {
				break
			}
			if time.Now().After(waitDeadline) {
				t.Fatal("timed out waiting for StartTurn enqueue registration")
			}
			time.Sleep(time.Millisecond)
		}

		// Record transport failure on rpc, then cancel caller ctx so startCall
		// returns context.Canceled while rpc.TransportErr() != nil!
		rpc.mu.Lock()
		rpc.transportFailed = true
		rpc.exitErr = errTransportClosed
		rpc.mu.Unlock()
		callCancel()

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartTurn return")
		}
		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected OnTransportClosed to fire")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		var gotFailed int
		for _, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_r23_cancel_enq" {
				gotFailed++
			}
		}
		if gotFailed != 1 {
			t.Fatalf("expected 1 EventTurnFailed for pub_r23_cancel_enq, got %d (events=%+v)", gotFailed, events)
		}
	})

	// Item 3: On a real pending (unbound) StartTurn where the Codex subprocess
	// flushes an invalid "jsonrpc": "1.0" response AND exits immediately,
	// EventTurnFailed MUST ALWAYS carry code: "protocol_error" (never
	// "process_exited"), AND an unmatched invalid-version ID MUST NOT promote.
	t.Run("pending_start_invalid_jsonrpc_with_immediate_child_exit_always_emits_protocol_error", func(t *testing.T) {
		for iter := 0; iter < 5; iter++ {
			rt := NewCodexRuntime(CodexRuntimeConfig{
				Binary:    os.Args[0],
				ExtraArgs: []string{"-test.run=^TestCodexHelperProcess$", "--"},
				ExtraEnv:  []string{"GO_WANT_CODEX_HELPER=1"},
			})
			mgr, err := NewSessionManager(SessionManagerConfig{Runtimes: []Runtime{rt}})
			if err != nil {
				t.Fatal(err)
			}
			sess, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: "auth_r23_ver_exit",
				AdapterID:     "codex",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				mgr.CloseAll(context.Background(), "done")
				t.Fatalf("iter %d CreateSession: %v", iter, err)
			}
			_, sub, _, hub, err := mgr.SubscribeEvents("auth_r23_ver_exit", sess.SessionID, 0)
			if err != nil {
				mgr.CloseAll(context.Background(), "done")
				t.Fatal(err)
			}

			_, startErr := mgr.StartTurn(context.Background(), "auth_r23_ver_exit", sess.SessionID, TurnStartRequest{
				Prompt: "invalid-jsonrpc-immediate-exit",
			})
			if !errors.Is(startErr, errSessionRetired) {
				hub.Unsubscribe(sub)
				mgr.CloseAll(context.Background(), "done")
				t.Fatalf("iter %d StartTurn err = %v, want errSessionRetired", iter, startErr)
			}

			var gotCode string
			var sawClosed bool
			deadline := time.After(3 * time.Second)
		drainVer:
			for {
				select {
				case ev, ok := <-sub.ch:
					if !ok {
						break drainVer
					}
					if ev.Type == EventTurnFailed {
						if sawClosed {
							t.Fatalf("iter %d: EventTurnFailed arrived AFTER EventSessionClosed", iter)
						}
						var p struct {
							Code string `json:"code"`
						}
						_ = json.Unmarshal(ev.Payload, &p)
						gotCode = p.Code
					}
					if ev.Type == EventSessionClosed {
						sawClosed = true
						break drainVer
					}
				case <-deadline:
					t.Fatalf("iter %d: timed out waiting for turn.failed (%q) and session.closed (%v)", iter, gotCode, sawClosed)
				}
			}
			hub.Unsubscribe(sub)
			mgr.CloseAll(context.Background(), "done")
			if gotCode != "protocol_error" || !sawClosed {
				t.Fatalf("iter %d: gotCode=%q sawClosed=%v, want protocol_error + true", iter, gotCode, sawClosed)
			}
		}

		// Negative check: an unmatched invalid-version response ID arriving after
		// failTransport(errTransportClosed) MUST NOT spuriously promote exitErr!
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      map[string]chan rpcCallResult{"n:1": make(chan rpcCallResult, 1)},
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
		}
		rpc.failTransport(errTransportClosed)
		rpc.handleLine([]byte(`{"jsonrpc":"1.0","id":99999,"result":{}}`))
		if errors.Is(rpc.TransportErr(), errInvalidJSONRPCVersion) {
			t.Fatalf("unmatched id 99999 spuriously promoted TransportErr to %v", rpc.TransportErr())
		}
		if !errors.Is(rpc.TransportErr(), errTransportClosed) {
			t.Fatalf("TransportErr = %v, want errTransportClosed", rpc.TransportErr())
		}
	})

	// Item 4: Late Codex OnTransportClosed registration (when transportClosedReady
	// is already true) inside an Emit callback that synchronously calls Close()
	// MUST dispatch asynchronously and never deadlock on turnWG.Wait().
	t.Run("late_OnTransportClosed_inside_Emit_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		closeDone := make(chan error, 1)
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r23_late_cb",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			transportClosedReady: true,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			callbacks: CallbackFuncs{
				EmitFunc: func(BridgeEvent) {
					h.OnTransportClosed(func() {
						closeDone <- h.Close(context.Background())
					})
				},
			},
		}
		h.turnWG.Add(1)
		h.callbacks.Emit(BridgeEvent{SessionID: h.sessionID, Type: EventTurnFailed})
		// If OnTransportClosed had executed inline inside EmitFunc above, Close()
		// would have deadlocked on h.turnWG.Wait() before reaching Done() below!
		h.turnWG.Done()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside late Codex OnTransportClosed returned err: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DEADLOCK: Close() inside late Codex OnTransportClosed did not return")
		}
	})

	// Item 5: Reusing the exact same Codex runtime turn ID across Turn 1 ->
	// Turn 2 -> Turn 3 evicts the prior terminal digest on bind so all 3 turns
	// emit EventTurnCompleted and clear the active turn cleanly.
	t.Run("reused_runtime_turn_id_completes_cleanly_across_multiple_turns", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		var completed []string
		var mu sync.Mutex
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r23_reuse",
			threadID:             "thr_r23_reuse",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnCompleted {
						mu.Lock()
						completed = append(completed, ev.TurnID)
						mu.Unlock()
					}
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:          make(chan []byte, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			reqSem:         make(chan struct{}, 2),
			allowOmitted:   true,
			onNotification: h.handleNotification,
			onExit:         h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		const reusedRuntimeID = "rt_reused_same_id"
		for i := 1; i <= 3; i++ {
			pubID := fmt.Sprintf("pub_reuse_%d", i)
			startResCh := make(chan error, 1)
			go func() {
				tid, err := h.StartTurn(context.Background(), TurnStartRequest{
					TurnID: pubID,
					Prompt: fmt.Sprintf("turn %d", i),
				})
				if err == nil && tid != reusedRuntimeID {
					err = fmt.Errorf("got tid %q, want %q", tid, reusedRuntimeID)
				}
				startResCh <- err
			}()

			var frame []byte
			select {
			case frame = <-rpc.outCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("turn %d: timed out waiting for turn/start frame", i)
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal(frame, &req); err != nil {
				t.Fatal(err)
			}
			rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":%q}}}`, string(req.ID), reusedRuntimeID)))

			select {
			case err := <-startResCh:
				if err != nil {
					t.Fatalf("turn %d StartTurn failed: %v", i, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("turn %d: timed out waiting for StartTurn", i)
			}

			comp, _ := json.Marshal(map[string]any{
				"threadId": "thr_r23_reuse",
				"turn":     map[string]any{"id": reusedRuntimeID, "status": "completed"},
			})
			h.handleNotification("turn/completed", comp)
			h.waitTerminalEmits()

			h.mu.Lock()
			active := h.activeTurnID
			h.mu.Unlock()
			if active != "" {
				t.Fatalf("turn %d: activeTurnID = %q after turn/completed, want empty", i, active)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		want := []string{"pub_reuse_1", "pub_reuse_2", "pub_reuse_3"}
		if len(completed) != len(want) || completed[0] != want[0] || completed[1] != want[1] || completed[2] != want[2] {
			t.Fatalf("completed turns = %v, want %v", completed, want)
		}
	})
}

func TestCodexRound24Hardening(t *testing.T) {
	// Item 2: Even when readLoop is paused strictly PAST 50ms while stdout holds
	// a buffered unsupported "jsonrpc": "1.0" reply and the leader exits first,
	// Codex drains readDone before classifying and emits code: "protocol_error".
	t.Run("paused_readLoop_past_50ms_with_buffered_invalid_jsonrpc_still_emits_protocol_error", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r24_read_drain",
			threadID:             "thr_r24_read_drain",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
				},
			},
		}
		h.OnTransportClosed(func() {
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})

		stdoutR, stdoutW := io.Pipe()
		readDone := make(chan struct{})
		rpc := &stdioRPCClient{
			stdoutRead:   stdoutR,
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			readDone:     readDone,
			done:         make(chan struct{}),
			maxLineBytes: maxJSONRPCLineBytes,
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r24_read_drain",
				Prompt: "buffered version",
			})
			startErrCh <- err
		}()

		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatal(err)
		}

		// Pause readLoop strictly PAST 50ms (90ms) while stdout holds the buffered
		// unsupported-version reply, and fire leader exit FIRST!
		readGate := make(chan struct{})
		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			<-readGate
			rpc.readLoop(stdoutR)
		}()
		go func() {
			_, _ = fmt.Fprintf(stdoutW, `{"jsonrpc":"1.0","id":%s,"result":{"turn":{"id":"rt_bad"}}}`+"\n", string(req.ID))
			_ = stdoutW.Close()
		}()

		rpc.failTransport(errTransportClosed)
		go rpc.teardown(context.Background(), false, errTransportClosed)

		time.Sleep(90 * time.Millisecond)
		close(readGate)

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for StartTurn")
		}
		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		var gotCode string
		for _, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_r24_read_drain" {
				var p struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				gotCode = p.Code
			}
		}
		if gotCode != "protocol_error" {
			t.Fatalf("EventTurnFailed code = %q, want protocol_error (events=%+v)", gotCode, events)
		}
	})

	// Item 3: Canceling Turn 1 ("t1"), then starting Turn 2 and canceling Turn 2
	// BEFORE turn/start ack when Turn 2 reuses runtime ID "t1" MUST evict Turn 1's
	// cached interrupt state before the early-cancel branch and send a FRESH
	// turn/interrupt RPC for Turn 2!
	t.Run("early_canceled_successor_with_reused_runtime_turn_id_sends_fresh_interrupt", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r24_early_reuse",
			threadID:             "thr_r24_early_reuse",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks:            CallbackFuncs{},
		}
		rpc := &stdioRPCClient{
			outCh:          make(chan []byte, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			reqSem:         make(chan struct{}, 2),
			allowOmitted:   true,
			onNotification: h.handleNotification,
			onExit:         h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		readReq := func() (method string, id json.RawMessage) {
			t.Helper()
			select {
			case frame := <-rpc.outCh:
				rpc.returnSendSlot()
				var msg struct {
					Method string          `json:"method"`
					ID     json.RawMessage `json:"id"`
				}
				if err := json.Unmarshal(frame, &msg); err != nil {
					t.Fatal(err)
				}
				return msg.Method, msg.ID
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for outbound RPC frame")
				return "", nil
			}
		}

		// Turn 1 binds "t1" and is canceled via CancelTurn.
		t1Done := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_t1", Prompt: "turn 1"})
			t1Done <- err
		}()
		method, id := readReq()
		if method != "turn/start" {
			t.Fatalf("turn 1 method = %q, want turn/start", method)
		}
		rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":"t1"}}}`, string(id))))
		if err := <-t1Done; err != nil {
			t.Fatalf("Turn 1 StartTurn: %v", err)
		}

		t1CancelDone := make(chan error, 1)
		go func() {
			t1CancelDone <- h.CancelTurn(context.Background(), "t1")
		}()
		method, id = readReq()
		if method != "turn/interrupt" {
			t.Fatalf("turn 1 cancel method = %q, want turn/interrupt", method)
		}
		rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{}}`, string(id))))
		if err := <-t1CancelDone; err != nil {
			t.Fatalf("Turn 1 CancelTurn: %v", err)
		}
		h.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thr_r24_early_reuse","turn":{"id":"t1","status":"interrupted"}}`))

		// Turn 2 starts, is canceled BEFORE turn/start ack, then binds reused "t1".
		t2Done := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: "pub_t2", Prompt: "turn 2"})
			t2Done <- err
		}()
		method, t2StartID := readReq()
		if method != "turn/start" {
			t.Fatalf("turn 2 method = %q, want turn/start", method)
		}
		if err := h.CancelTurn(context.Background(), "pub_t2"); err != nil {
			t.Fatalf("Turn 2 pre-ack CancelTurn: %v", err)
		}
		rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":"t1"}}}`, string(t2StartID))))

		// MUST receive a FRESH turn/interrupt RPC for Turn 2 (NOT reuse Turn 1's)!
		method, t2IntID := readReq()
		if method != "turn/interrupt" {
			t.Fatalf("expected fresh turn/interrupt for Turn 2, got %q", method)
		}
		rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{}}`, string(t2IntID))))
		select {
		case err := <-t2Done:
			if err != nil {
				t.Fatalf("Turn 2 StartTurn returned err: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Turn 2 StartTurn")
		}
	})

	// Item 4a: A delayed Turn 1 CancelTurn blocked on outboundSem MUST revalidate
	// monotonic turnGen under h.mu before enqueueing turn/interrupt and MUST NOT
	// interrupt Turn 2 even when Turn 2 binds the exact same runtime turn ID "t1".
	t.Run("delayed_turn1_cancel_blocked_on_outboundSem_cannot_interrupt_turn2_reused_id", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r24_cancel_gen",
			threadID:             "thr_r24_cancel_gen",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks:            CallbackFuncs{},
		}
		rpc := &stdioRPCClient{
			outCh:          make(chan []byte, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			reqSem:         make(chan struct{}, 2),
			allowOmitted:   true,
			onNotification: h.handleNotification,
			onExit:         h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startAndBind := func(pubID, rtID string) {
			t.Helper()
			done := make(chan error, 1)
			go func() {
				_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: pubID, Prompt: pubID})
				done <- err
			}()
			select {
			case frame := <-rpc.outCh:
				rpc.returnSendSlot()
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal(frame, &msg)
				rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":%q}}}`, string(msg.ID), rtID)))
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s turn/start", pubID)
			}
			if err := <-done; err != nil {
				t.Fatalf("StartTurn(%s): %v", pubID, err)
			}
		}

		// Turn 1 binds "t1" (turnGen=1).
		startAndBind("pub_t1", "t1")

		// Hold outboundSem so Turn 1's CancelTurn blocks right before enqueue!
		h.outboundSem <- struct{}{}
		t1CancelErrCh := make(chan error, 1)
		go func() {
			t1CancelErrCh <- h.CancelTurn(context.Background(), "t1")
		}()

		// Wait until Turn 1's interruptOnce registered its entry and blocked on outboundSem.
		waitDeadline := time.Now().Add(2 * time.Second)
		for {
			h.mu.Lock()
			_, registered := h.interrupts["t1"]
			h.mu.Unlock()
			if registered {
				break
			}
			if time.Now().After(waitDeadline) {
				t.Fatal("timed out waiting for Turn 1 CancelTurn to register interrupt state")
			}
			time.Sleep(time.Millisecond)
		}

		// Complete Turn 1 cleanly and bind Turn 2 to the REUSED runtime ID "t1" (turnGen=2)!
		h.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thr_r24_cancel_gen","turn":{"id":"t1","status":"completed"}}`))
		startAndBind("pub_t2", "t1")

		// Release outboundSem so delayed Turn 1 cancel resumes!
		<-h.outboundSem

		select {
		case err := <-t1CancelErrCh:
			if !errors.Is(err, errNoActiveTurn) {
				t.Fatalf("delayed Turn 1 CancelTurn err = %v, want errNoActiveTurn", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for delayed Turn 1 CancelTurn")
		}

		// Verify ZERO turn/interrupt was enqueued on rpc.outCh!
		select {
		case frame := <-rpc.outCh:
			t.Fatalf("unexpected outbound frame from stale Turn 1 cancel: %s", string(frame))
		default:
		}

		// Also verify SessionManager-scoped CancelTurnScoped for Turn 1 ("t1", "pub_t1")
		// rejects cleanly against active Turn 2 ("t1", "pub_t2")!
		if err := h.CancelTurnScoped(context.Background(), "t1", "pub_t1"); !errors.Is(err, errNoActiveTurn) {
			t.Fatalf("CancelTurnScoped(t1, pub_t1) against pub_t2 = %v, want errNoActiveTurn", err)
		}
		h.mu.Lock()
		stillT2 := h.activeTurnID == "t1" && h.activePublicTurnID == "pub_t2" && !h.canceledTurns["t1"]
		h.mu.Unlock()
		if !stillT2 {
			t.Fatal("Turn 2 should remain active and uncanceled after stale Turn 1 cancellations")
		}
	})

	// Item 4b: A delayed Turn 1 approval reply MUST revalidate monotonic turnGen
	// and publicTurnID under h.mu before SendReserved and downgrade to "decline"
	// (NEVER "accept") if Turn 2 replaced Turn 1 reusing the same runtime ID "t1"!
	t.Run("delayed_turn1_approval_reply_cannot_accept_after_turn2_reuses_runtime_turn_id", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		inApproval := make(chan struct{})
		releaseApproval := make(chan struct{})
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r24_appr_gen",
			threadID:             "thr_r24_appr_gen",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					close(inApproval)
					<-releaseApproval
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}
		rpc := &stdioRPCClient{
			outCh:          make(chan []byte, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			reqSem:         make(chan struct{}, 2),
			allowOmitted:   true,
			onNotification: h.handleNotification,
			onExit:         h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startAndBind := func(pubID, rtID string) {
			t.Helper()
			done := make(chan error, 1)
			go func() {
				_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: pubID, Prompt: pubID})
				done <- err
			}()
			select {
			case frame := <-rpc.outCh:
				rpc.returnSendSlot()
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal(frame, &msg)
				rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":%q}}}`, string(msg.ID), rtID)))
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s turn/start", pubID)
			}
			if err := <-done; err != nil {
				t.Fatalf("StartTurn(%s): %v", pubID, err)
			}
		}

		// Turn 1 binds "t1" (turnGen=1) and receives a command approval request.
		startAndBind("pub_t1", "t1")
		apprParams := json.RawMessage(`{"threadId":"thr_r24_appr_gen","turnId":"t1","itemId":"cmd_1","command":"echo hi","cwd":"/tmp"}`)
		var replied atomic.Bool
		replyHandle := &stdioRPCReplyHandle{client: rpc, rawID: json.RawMessage(`"srv_appr_1"`), replied: &replied}
		reqCtx := context.WithValue(context.Background(), rpcReplyHandleKey{}, rpcReplyHandle(replyHandle))

		apprResCh := make(chan any, 1)
		go func() {
			res, _ := h.handleServerRequest(reqCtx, "item/commandExecution/requestApproval", apprParams)
			apprResCh <- res
		}()
		select {
		case <-inApproval:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Turn 1 RequestApproval")
		}

		// Turn 1 completes cleanly and Turn 2 binds the REUSED runtime ID "t1" (turnGen=2)!
		h.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thr_r24_appr_gen","turn":{"id":"t1","status":"completed"}}`))
		startAndBind("pub_t2", "t1")

		// Release Turn 1's approval with ApprovalApprove -> MUST downgrade to "decline"!
		close(releaseApproval)
		select {
		case res := <-apprResCh:
			m := res.(map[string]any)
			if m["decision"] != "decline" {
				t.Fatalf("delayed Turn 1 approval decision = %#v, want decline", m["decision"])
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for delayed Turn 1 approval reply")
		}
		select {
		case frame := <-rpc.outCh:
			if strings.Contains(string(frame), `"accept"`) || !strings.Contains(string(frame), `"decline"`) {
				t.Fatalf("wire approval reply = %s, want decline (never accept)", string(frame))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected wire reply frame on rpc.outCh")
		}
	})

	// Item 5: Codex detached start reconciliation worker releases h.turnWG BEFORE
	// synchronous terminal Emit(EventTurnFailed) so calling handle.Close() inside
	// Emit returns promptly with ZERO deadlock!
	t.Run("detached_start_worker_terminal_emit_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		closeDone := make(chan error, 1)
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r24_det_emit",
			threadID:             "thr_r24_det_emit",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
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
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		callCtx, callCancel := context.WithCancel(context.Background())
		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(callCtx, TurnStartRequest{
				TurnID: "pub_r24_det_emit",
				Prompt: "detach fatal emit",
			})
			startErrCh <- err
		}()

		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatal(err)
		}

		// Disconnect caller ctx to spawn the detached start reconcile goroutine.
		callCancel()
		select {
		case err := <-startErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("detached StartTurn err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for detached StartTurn return")
		}

		// Deliver invalid-version response so detached start worker runs
		// bindAndFlushStart -> failTransportExitLocked -> Emit(EventTurnFailed)!
		rpc.handleLine([]byte(fmt.Sprintf(`{"jsonrpc":"1.0","id":%s,"result":{"turn":{"id":"rt_bad"}}}`, string(req.ID))))

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside Codex detached start Emit(EventTurnFailed) returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside Codex detached start Emit(EventTurnFailed) did not return")
		}
	})
}

func TestCodexRound25Hardening(t *testing.T) {
	// Item 1: Inline command approval prepared synchronously on readLoop during
	// Turn 1 MUST decline fail-closed (never bind or surface under Turn 2) if
	// Turn 1 completes and Turn 2 binds the reused runtime ID before the
	// approval handler goroutine runs!
	t.Run("prepared_turn1_approval_declines_after_turn2_binds_reused_runtime_turn_id", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		var reqCalled atomic.Int32
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r25_prep",
			threadID:             "thr_r25_prep",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					reqCalled.Add(1)
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}

		reqEntered := make(chan struct{})
		releaseReq := make(chan struct{})
		rpc := &stdioRPCClient{
			outCh:             make(chan []byte, 8),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			done:              make(chan struct{}),
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
			onNotificationSeq: h.handleNotificationWithSeq,
			onRequestPrepare:  h.prepareServerRequest,
			onRequest: func(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
				close(reqEntered)
				<-releaseReq
				return h.handleServerRequest(ctx, method, params)
			},
			onExit: h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startAndBind := func(pubID, rtID string) {
			t.Helper()
			done := make(chan error, 1)
			go func() {
				_, err := h.StartTurn(context.Background(), TurnStartRequest{TurnID: pubID, Prompt: pubID})
				done <- err
			}()
			select {
			case frame := <-rpc.outCh:
				rpc.returnSendSlot()
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal(frame, &msg)
				rpc.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":%q}}}`, string(msg.ID), rtID)))
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s turn/start", pubID)
			}
			if err := <-done; err != nil {
				t.Fatalf("StartTurn(%s): %v", pubID, err)
			}
		}

		// Turn 1 binds "t1" (turnGen=1) and receives an inline command approval on stdout.
		startAndBind("pub_t1", "t1")
		rpc.handleLine([]byte(`{"id":"appr_t1","method":"item/commandExecution/requestApproval","params":{"threadId":"thr_r25_prep","turnId":"t1","itemId":"cmd_1","command":"echo hi","cwd":"/tmp"}}`))
		select {
		case <-reqEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for approval goroutine to enter")
		}

		// Before Turn 1's approval goroutine runs handleServerRequest, Turn 1 completes
		// and Turn 2 binds the EXACT SAME reused runtime ID "t1" (turnGen=2)!
		h.handleNotification("turn/completed", json.RawMessage(`{"threadId":"thr_r25_prep","turn":{"id":"t1","status":"completed"}}`))
		h.waitTerminalEmits()
		startAndBind("pub_t2", "t1")

		// Release Turn 1's approval goroutine -> MUST decline fail-closed without calling RequestApproval!
		close(releaseReq)
		select {
		case frame := <-rpc.outCh:
			if strings.Contains(string(frame), `"accept"`) || !strings.Contains(string(frame), `"decline"`) {
				t.Fatalf("stale Turn 1 prepared approval reply = %s, want decline", string(frame))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for approval reply frame")
		}
		if got := reqCalled.Load(); got != 0 {
			t.Fatalf("RequestApproval called %d times for stale Turn 1 approval under Turn 2, want 0", got)
		}
	})

	// Item 2: A late ambiguous Turn 1 interrupt failure calling retireTransportIfTurnOwns
	// with Turn 1's (turnGen, publicTurnID) MUST NOT retire a healthy successor
	// Turn 2 bound to the reused runtime turn ID "t1"!
	t.Run("late_ambiguous_turn1_interrupt_does_not_retire_turn2_reused_id", func(t *testing.T) {
		var retired atomic.Bool
		h := &codexSessionHandle{
			activeTurnID:        "t1",
			activePublicTurnID:  "pub_t2",
			activeTurnGen:       2,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		h.OnTurnTransportRetire(func(_, _ string) { retired.Store(true) })
		h.OnTransportClosed(func() { retired.Store(true) })

		// Turn 1's late failure carries (turnID="t1", expectedGen=1, expectedPub="pub_t1").
		h.retireTransportIfTurnOwns("t1", 1, "pub_t1", "turn_cancel_failed")

		h.mu.Lock()
		isRetiring := h.retiring
		activePub := h.activePublicTurnID
		activeGen := h.activeTurnGen
		h.mu.Unlock()
		if isRetiring || retired.Load() || activePub != "pub_t2" || activeGen != 2 {
			t.Fatalf("Turn 2 was erroneously retired by Turn 1 failure (retiring=%v cb=%v pub=%q gen=%d)",
				isRetiring, retired.Load(), activePub, activeGen)
		}
	})

	// Item 3: If caller ctx expires after ReserveSend right before h.mu.Lock() in
	// interruptOnce, interruptOnce MUST recheck ctx.Err() under h.mu, release the
	// reservation cleanly, enqueue ZERO turn/interrupt, and leave the session healthy.
	t.Run("expired_caller_ctx_under_mu_before_startCallReserved_never_enqueues_interrupt", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		cancelCtx, cancel := context.WithCancel(context.Background())
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r25_ctx_recheck",
			threadID:             "thr_r25_ctx_recheck",
			activeTurnID:         "t1",
			activePublicTurnID:   "pub_t1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			afterInterruptReserve: func() {
				// Expire caller ctx strictly AFTER ReserveSend succeeded and BEFORE h.mu.Lock()!
				cancel()
			},
		}
		rpc := &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		err := h.CancelTurn(cancelCtx, "t1")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CancelTurn err = %v, want context.Canceled", err)
		}
		select {
		case frame := <-rpc.outCh:
			t.Fatalf("expired CancelTurn erroneously enqueued frame: %s", string(frame))
		default:
		}
		h.mu.Lock()
		fenced := h.canceledTurns["t1"]
		retiring := h.retiring
		ints := len(h.interrupts)
		h.mu.Unlock()
		if fenced || retiring || ints != 0 {
			t.Fatalf("expected clean state after pre-enqueue ctx cancel (fenced=%v retiring=%v interrupts=%d)", fenced, retiring, ints)
		}
	})

	// Item 5a: Normal post-ack turn/completed received on a LIVE readLoop emits
	// off readLoop so synchronously invoking handle.Close() inside Emit returns
	// promptly with zero deadlock on <-c.readDone!
	t.Run("normal_turn_completed_emit_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		closeDone := make(chan error, 1)
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r25_norm_close",
			threadID:             "thr_r25_norm_close",
			activeTurnID:         "rt_norm_1",
			activePublicTurnID:   "pub_norm_1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnCompleted {
						closeDone <- h.Close(context.Background())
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
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
			onNotificationSeq: h.handleNotificationWithSeq,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		_, _ = fmt.Fprintln(stdoutW, `{"method":"turn/completed","params":{"threadId":"thr_r25_norm_close","turn":{"id":"rt_norm_1","status":"completed"}}}`)
		_ = stdoutW.Close()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside normal turn/completed Emit returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside normal turn/completed Emit on live readLoop did not return")
		}
	})

	// Item 5b + Item 6: Detached-start pre-ack overflow triggered on a LIVE
	// readLoop initializes releaseWorkerWG under h.mu (zero race) and emits
	// EventTurnFailed off readLoop so synchronous Close() inside Emit never deadlocks!
	t.Run("detached_start_overflow_emit_calling_Close_synchronously_never_deadlocks_or_races", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		closeDone := make(chan error, 1)
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r25_ovf_close",
			threadID:             "thr_r25_ovf_close",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnFailed {
						closeDone <- h.Close(context.Background())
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
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
			onNotificationSeq: h.handleNotificationWithSeq,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		callCtx, callCancel := context.WithCancel(context.Background())
		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(callCtx, TurnStartRequest{
				TurnID: "pub_r25_ovf",
				Prompt: "detach overflow",
			})
			startErrCh <- err
		}()

		select {
		case <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		callCancel()
		select {
		case err := <-startErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("detached StartTurn err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for detached StartTurn return")
		}

		// Overflow pre-ack buffer on live readLoop!
		go func() {
			for i := 0; i <= maxCodexPreAckBuffered; i++ {
				_, _ = fmt.Fprintf(stdoutW, `{"method":"item/agentMessage/delta","params":{"threadId":"thr_r25_ovf_close","turnId":"rt_ovf","itemId":"m1","delta":"x"}}`+"\n")
			}
			_ = stdoutW.Close()
		}()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside detached-start overflow Emit returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside detached-start overflow Emit on live readLoop did not return")
		}
	})

	// Item 7: During post-leader-exit buffered stdout drain on an already-failed
	// transport, an earlier unsupported-version server request whose
	// replyErrorNonBlocking sees the closed transport MUST NOT abort readLoop —
	// readLoop continues draining to the subsequent correlated invalid-version
	// turn/start reply and emits code: "protocol_error"!
	t.Run("unsupported_version_server_request_before_correlated_reply_still_emits_protocol_error", func(t *testing.T) {
		var eventsMu sync.Mutex
		var events []BridgeEvent
		goneCh := make(chan struct{}, 1)
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r25_drain_req",
			threadID:             "thr_r25_drain_req",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					eventsMu.Lock()
					events = append(events, ev)
					eventsMu.Unlock()
				},
			},
		}
		h.OnTransportClosed(func() {
			select {
			case goneCh <- struct{}{}:
			default:
			}
		})

		stdoutR, stdoutW := io.Pipe()
		readDone := make(chan struct{})
		rpc := &stdioRPCClient{
			stdoutRead:   stdoutR,
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			readDone:     readDone,
			done:         make(chan struct{}),
			maxLineBytes: maxJSONRPCLineBytes,
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(context.Background(), TurnStartRequest{
				TurnID: "pub_r25_drain_req",
				Prompt: "server req before reply",
			})
			startErrCh <- err
		}()

		var frame []byte
		select {
		case frame = <-rpc.outCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start frame")
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(frame, &req); err != nil {
			t.Fatal(err)
		}

		readGate := make(chan struct{})
		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			<-readGate
			rpc.readLoop(stdoutR)
		}()
		go func() {
			// Line 1: unsupported-version server request (would previously return fatal=true on closed transport!)
			_, _ = fmt.Fprintln(stdoutW, `{"jsonrpc":"1.0","id":"srv_bad_1","method":"unknown/req","params":{}}`)
			// Line 2: correlated unsupported-version turn/start reply!
			_, _ = fmt.Fprintf(stdoutW, `{"jsonrpc":"1.0","id":%s,"result":{"turn":{"id":"rt_bad"}}}`+"\n", string(req.ID))
			_ = stdoutW.Close()
		}()

		// Transport already failed from leader exit BEFORE readLoop starts draining!
		rpc.failTransport(errTransportClosed)
		go rpc.teardown(context.Background(), false, errTransportClosed)
		close(readGate)

		select {
		case err := <-startErrCh:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for StartTurn")
		}
		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		eventsMu.Lock()
		defer eventsMu.Unlock()
		var gotCode string
		for _, ev := range events {
			if ev.Type == EventTurnFailed && ev.TurnID == "pub_r25_drain_req" {
				var p struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				gotCode = p.Code
			}
		}
		if gotCode != "protocol_error" {
			t.Fatalf("EventTurnFailed code = %q, want protocol_error (events=%+v)", gotCode, events)
		}
	})
}

func TestCodexRound26Hardening(t *testing.T) {
	// Item 1: Holding rpc.mu until caller ctx expires inside interruptOnce ->
	// startCallReserved MUST catch ctx.Err() right inside c.mu.Lock(), release
	// the reservation cleanly, never register a pending call, never enqueue
	// turn/interrupt onto outCh, and keep the session healthy.
	t.Run("ctx_expires_while_rpc_mu_held_at_startCallReserved_commit_point", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		cancelCtx, cancel := context.WithCancel(context.Background())
		rpcMuLocked := make(chan struct{})
		commitLockEntered := make(chan struct{})
		rpcMuUnlocked := make(chan struct{})

		var rpc *stdioRPCClient
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r26_commit_ctx",
			threadID:             "thr_r26_commit_ctx",
			activeTurnID:         "t1",
			activePublicTurnID:   "pub_t1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			afterInterruptReserve: func() {
				// Hold rpc.mu in a helper goroutine strictly AFTER ReserveSend
				// and BEFORE interruptOnce enters h.mu.Lock() -> startCallReserved.
				go func() {
					rpc.mu.Lock()
					close(rpcMuLocked)
					<-commitLockEntered
					cancel()
					<-cancelCtx.Done()
					rpc.mu.Unlock()
					close(rpcMuUnlocked)
				}()
				<-rpcMuLocked
			},
		}
		rpc = &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			beforeStartCallCommitLock: func() {
				// interruptOnce already passed h.mu's ctx.Err()/callCtx.Err()
				// checks and marshaled the frame; now expire cancelCtx while
				// rpc.mu is held before startCallReserved acquires rpc.mu.
				close(commitLockEntered)
				<-rpcMuUnlocked
			},
		}
		rpc.initSendSlots()
		h.rpc = rpc

		err := h.CancelTurn(cancelCtx, "t1")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CancelTurn err = %v, want context.Canceled", err)
		}
		select {
		case frame := <-rpc.outCh:
			t.Fatalf("expired CancelTurn erroneously enqueued turn/interrupt: %s", string(frame))
		default:
		}
		rpc.mu.Lock()
		pendingCount := len(rpc.pending)
		slotsFree := len(rpc.sendSlots)
		slotsCap := cap(rpc.sendSlots)
		rpc.mu.Unlock()
		if pendingCount != 0 {
			t.Fatalf("rpc.pending count = %d, want 0", pendingCount)
		}
		if slotsFree != slotsCap {
			t.Fatalf("sendSlots leaked: %d/%d", slotsFree, slotsCap)
		}
		h.mu.Lock()
		fenced := h.canceledTurns["t1"]
		retiring := h.retiring
		ints := len(h.interrupts)
		active := h.activeTurnID
		h.mu.Unlock()
		if fenced || retiring || ints != 0 || active != "t1" {
			t.Fatalf("expected healthy untouched session (fenced=%v retiring=%v ints=%d active=%q)", fenced, retiring, ints, active)
		}
	})

	// Item 2: If turn/completed is read from stdout while turn/interrupt times
	// out or returns a late RPC error (ambiguous), interruptOnce MUST wait for
	// the scheduled terminal emit and return nil so SessionManager delivers
	// turn.completed, keeps the healthy session open, and accepts Turn 2!
	for _, tc := range []struct {
		name     string
		rpcError bool
	}{
		{name: "interrupt_timeout_after_stdout_completed", rpcError: false},
		{name: "interrupt_rpc_error_after_stdout_completed", rpcError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rpcRef *stdioRPCClient
			var handleRef *codexSessionHandle
			t1EmitEntered := make(chan struct{})
			releaseT1Emit := make(chan struct{})
			var t1EmitOnce sync.Once

			rt := &acpDirectHandleTestRuntime{
				id: "codex",
				onStart: func(req SessionStartRequest, cb SessionCallbacks) (SessionHandle, error) {
					sessionCtx, sessionCancel := context.WithCancel(context.Background())
					clientCtx, clientCancel := context.WithCancel(context.Background())
					wrappedCB := CallbackFuncs{
						EmitFunc: func(ev BridgeEvent) {
							if ev.Type == EventTurnCompleted {
								t1EmitOnce.Do(func() {
									close(t1EmitEntered)
									<-releaseT1Emit
								})
							}
							cb.Emit(ev)
						},
						RequestApprovalFunc: cb.RequestApproval,
					}
					h := &codexSessionHandle{
						redactor:             newSecretRedactor(),
						callbacks:            wrappedCB,
						sessionID:            req.SessionID,
						threadID:             "thr_r26_ambig_" + tc.name,
						sessionCtx:           sessionCtx,
						sessionCancel:        sessionCancel,
						approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
						canceledTurns:        make(map[string]bool),
						interrupts:           make(map[string]*codexInterruptState),
						turnTerminalEmitted:  make(map[[32]byte]struct{}),
						streamedMessageItems: make(map[[32]byte]struct{}),
						outboundSem:          make(chan struct{}, 1),
					}
					rpc := &stdioRPCClient{
						outCh:             make(chan []byte, 8),
						closingCh:         make(chan struct{}),
						writerDone:        make(chan struct{}),
						done:              make(chan struct{}),
						clientCtx:         clientCtx,
						clientCancel:      clientCancel,
						redactor:          newSecretRedactor(),
						pending:           make(map[string]chan rpcCallResult),
						reqSem:            make(chan struct{}, 2),
						allowOmitted:      true,
						onNotificationSeq: h.handleNotificationWithSeq,
						onExit:            h.handleProcessExit,
					}
					rpc.initSendSlots()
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
				AuthSessionID: "auth_r26_ambig",
				AdapterID:     "codex",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}

			startTurn := func(prompt, rtID string) string {
				t.Helper()
				type res struct {
					id  string
					err error
				}
				ch := make(chan res, 1)
				go func() {
					id, sErr := mgr.StartTurn(context.Background(), "auth_r26_ambig", sess.SessionID, TurnStartRequest{Prompt: prompt})
					ch <- res{id: id, err: sErr}
				}()
				select {
				case frame := <-rpcRef.outCh:
					rpcRef.returnSendSlot()
					var msg struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(frame, &msg)
					rpcRef.handleLine([]byte(fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":%q}}}`, string(msg.ID), rtID)))
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for %s turn/start", prompt)
				}
				r := <-ch
				if r.err != nil {
					t.Fatalf("StartTurn(%s): %v", prompt, r.err)
				}
				return r.id
			}

			turn1 := startTurn("turn 1", "rt_1")

			cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancelTimeout()
			cancelResCh := make(chan error, 1)
			go func() {
				_, cErr := mgr.CancelTurn(cancelCtx, "auth_r26_ambig", sess.SessionID)
				cancelResCh <- cErr
			}()

			// Wait for turn/interrupt to be enqueued on outCh.
			var intFrame []byte
			select {
			case intFrame = <-rpcRef.outCh:
				rpcRef.returnSendSlot()
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for turn/interrupt frame")
			}

			// Deliver turn/completed on stdout BEFORE turn/interrupt resolves (or times out),
			// pausing Emit(EventTurnCompleted) on releaseT1Emit so we prove interruptOnce
			// waits for lastTerminalEmitDone BEFORE returning to SessionManager!
			rpcRef.handleLine([]byte(fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"%s","turn":{"id":"rt_1","status":"completed"}}}`, handleRef.threadID)))
			select {
			case <-t1EmitEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for turn.completed callback entry")
			}

			if tc.rpcError {
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal(intFrame, &msg)
				rpcRef.handleLine([]byte(fmt.Sprintf(`{"id":%s,"error":{"code":-32600,"message":"turn already finished"}}`, string(msg.ID))))
			} else {
				// Let cancelCtx expire so interruptOnce enters the timeout branch!
				<-cancelCtx.Done()
			}

			// CancelTurn MUST NOT return until turn.completed finishes emitting.
			select {
			case err := <-cancelResCh:
				t.Fatalf("CancelTurn returned prematurely before queued turn.completed finished (err=%v)", err)
			case <-time.After(30 * time.Millisecond):
			}
			close(releaseT1Emit)

			select {
			case cErr := <-cancelResCh:
				if cErr != nil {
					t.Fatalf("CancelTurn err = %v, want nil when turn/completed arrived on stdout", cErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for CancelTurn")
			}

			// Verify Turn 1's turn.completed was published and session is NOT closed!
			replay, sub, closed, hub, subErr := mgr.SubscribeEvents("auth_r26_ambig", sess.SessionID, 0)
			if subErr != nil {
				t.Fatalf("SubscribeEvents: %v", subErr)
			}
			if sub != nil && hub != nil {
				hub.Unsubscribe(sub)
			}
			if closed {
				t.Fatalf("expected healthy open session, got closed (replay=%+v)", replay)
			}
			foundCompleted := false
			for _, ev := range replay {
				if ev.Type == EventTurnCompleted && ev.TurnID == turn1 {
					foundCompleted = true
				}
				if ev.Type == EventSessionClosed {
					t.Fatalf("unexpected session.closed event on healthy session: %+v", ev)
				}
			}
			if !foundCompleted {
				t.Fatalf("missing turn.completed for %q in replay: %+v", turn1, replay)
			}

			// Follow-up Turn 2 MUST succeed cleanly on the same healthy session!
			turn2 := startTurn("turn 2", "rt_2")
			if turn2 == "" || turn2 == turn1 {
				t.Fatalf("unexpected follow-up turn2=%q (turn1=%q)", turn2, turn1)
			}
		})
	}

	// Item 3: Both failMalformedTurnCompletedLocked AND failOverflowLocked MUST
	// route through the shared ordered terminal emitter chaining
	// lastTerminalEmitDone so a successor's failure/transport-close can NEVER
	// overtake a pending prior turn's terminal callback!
	for _, tc := range []struct {
		name         string
		triggerPath  string
		wantFailCode string
	}{
		{name: "malformed_turn_completed_waits_for_prior_terminal_emit", triggerPath: "malformed", wantFailCode: "invalid_turn_completed"},
		{name: "pre_ack_overflow_waits_for_prior_terminal_emit", triggerPath: "overflow", wantFailCode: "notification_buffer_overflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			defer sessionCancel()

			t1Entered := make(chan struct{})
			releaseT1 := make(chan struct{})
			goneCh := make(chan struct{}, 1)

			var orderMu sync.Mutex
			var order []string
			var gotFailCode string

			h := &codexSessionHandle{
				redactor:             newSecretRedactor(),
				sessionID:            "sess_r26_ord_" + tc.triggerPath,
				threadID:             "thr_r26_ord_" + tc.triggerPath,
				activeTurnID:         "rt_1",
				activePublicTurnID:   "pub_1",
				activeTurnGen:        1,
				sessionCtx:           sessionCtx,
				sessionCancel:        sessionCancel,
				approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
				canceledTurns:        make(map[string]bool),
				interrupts:           make(map[string]*codexInterruptState),
				turnTerminalEmitted:  make(map[[32]byte]struct{}),
				streamedMessageItems: make(map[[32]byte]struct{}),
				outboundSem:          make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						if ev.Type == EventTurnCompleted && ev.TurnID == "pub_1" {
							close(t1Entered)
							<-releaseT1
						}
						orderMu.Lock()
						order = append(order, ev.TurnID+":"+string(ev.Type))
						if ev.Type == EventTurnFailed {
							var p struct {
								Code string `json:"code"`
							}
							_ = json.Unmarshal(ev.Payload, &p)
							gotFailCode = p.Code
						}
						orderMu.Unlock()
					},
				},
			}
			h.OnTransportClosed(func() {
				orderMu.Lock()
				order = append(order, "transport_closed")
				orderMu.Unlock()
				select {
				case goneCh <- struct{}{}:
				default:
				}
			})

			// 1. Trigger Turn 1 valid turn/completed off readLoop; pause inside its Emit callback.
			h.handleNotificationWithSeq(1, "turn/completed", json.RawMessage(
				fmt.Sprintf(`{"threadId":"%s","turn":{"id":"rt_1","status":"completed"}}`, h.threadID),
			))
			select {
			case <-t1Entered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Turn 1 terminal emit entry")
			}

			// 2. While Turn 1's terminal emit is still blocked, trigger successor
			//    malformed turn/completed or pre-ack overflow on Turn 2!
			h.mu.Lock()
			if tc.triggerPath == "malformed" {
				h.activeTurnID = "rt_2"
				h.activePublicTurnID = "pub_2"
				h.activeTurnGen = 2
			} else {
				h.activeStart = &codexStartState{
					publicTurnID: "pub_2",
					turnGen:      2,
					startDoneCh:  make(chan struct{}),
					starting:     true,
					preAckCount:  maxCodexPreAckBuffered,
				}
			}
			h.mu.Unlock()

			if tc.triggerPath == "malformed" {
				h.handleNotificationWithSeq(2, "turn/completed", json.RawMessage(
					fmt.Sprintf(`{"threadId":"%s","turn":{"id":"rt_2","status":"bogus_status"}}`, h.threadID),
				))
			} else {
				h.handleNotificationWithSeq(2, "item/agentMessage/delta", json.RawMessage(
					fmt.Sprintf(`{"threadId":"%s","turnId":"rt_2","itemId":"m1","delta":"overflow"}`, h.threadID),
				))
			}

			// 3. While Turn 1 is still blocked, NEITHER Turn 2's EventTurnFailed NOR
			//    OnTransportClosed may execute!
			time.Sleep(40 * time.Millisecond)
			orderMu.Lock()
			earlyOrder := append([]string(nil), order...)
			orderMu.Unlock()
			if len(earlyOrder) != 0 {
				close(releaseT1)
				t.Fatalf("successor failure/close overtook pending Turn 1 terminal emit: earlyOrder=%v", earlyOrder)
			}

			// 4. Unblock Turn 1 -> strict FIFO order MUST be pub_1:turn.completed,
			//    pub_2:turn.failed, transport_closed!
			close(releaseT1)
			select {
			case <-goneCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for OnTransportClosed")
			}
			orderMu.Lock()
			got := append([]string(nil), order...)
			code := gotFailCode
			orderMu.Unlock()
			want := []string{"pub_1:turn.completed", "pub_2:turn.failed", "transport_closed"}
			if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
				t.Fatalf("event order = %v, want %v", got, want)
			}
			if code != tc.wantFailCode {
				t.Fatalf("fail code = %q, want %q", code, tc.wantFailCode)
			}
		})
	}

	// Item 5: Streaming delta Emit received on a LIVE readLoop (with stdout pipe
	// still open) synchronously invoking handle.Close() MUST return promptly with
	// zero deadlock because readLoop dispatches streaming emits via h.emitter!
	t.Run("streaming_delta_emit_calling_Close_synchronously_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		closeDone := make(chan error, 1)
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r26_delta_close",
			threadID:             "thr_r26_delta_close",
			activeTurnID:         "rt_delta_1",
			activePublicTurnID:   "pub_delta_1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventMessageDelta {
						closeDone <- h.Close(context.Background())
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
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
			onNotificationSeq: h.handleNotificationWithSeq,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		// Intentionally keep stdoutW OPEN while Emit(EventMessageDelta) calls h.Close()!
		_, _ = fmt.Fprintln(stdoutW, `{"method":"item/agentMessage/delta","params":{"threadId":"thr_r26_delta_close","turnId":"rt_delta_1","itemId":"m1","delta":"hello"}}`)

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside streaming delta Emit returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside streaming delta Emit on live readLoop did not return")
		}
	})

	// Item 6: retireTransportIfTurnOwns MUST require exact equality on
	// expectedPublicTurnID (NO empty-string wildcard), tested independently of
	// turnGen mismatch (same turnID AND same turnGen!).
	t.Run("retireTransportIfTurnOwns_requires_exact_public_turn_id", func(t *testing.T) {
		var retired atomic.Bool
		h := &codexSessionHandle{
			activeTurnID:        "t1",
			activePublicTurnID:  "pub_t2",
			activeTurnGen:       2,
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			interrupts:          make(map[string]*codexInterruptState),
		}
		h.OnTurnTransportRetire(func(_, _ string) { retired.Store(true) })
		h.OnTransportClosed(func() { retired.Store(true) })

		// 1. Same turnID & same turnGen, different expectedPublicTurnID -> MUST NOT retire.
		h.retireTransportIfTurnOwns("t1", 2, "pub_t1", "turn_cancel_failed")
		if h.retiring || retired.Load() {
			t.Fatal("expected mismatching expectedPublicTurnID with matching turnGen NOT to retire")
		}

		// 2. Same turnID & same turnGen, EMPTY expectedPublicTurnID -> MUST NOT retire (no wildcard!).
		h.retireTransportIfTurnOwns("t1", 2, "", "turn_cancel_failed")
		if h.retiring || retired.Load() {
			t.Fatal("expected empty expectedPublicTurnID NOT to match non-empty activePublicTurnID")
		}

		// 3. Exact match on turnID, turnGen, AND expectedPublicTurnID -> DOES retire!
		h.retireTransportIfTurnOwns("t1", 2, "pub_t2", "turn_cancel_failed")
		h.emitter.WaitDrained()
		if !h.retiring || !retired.Load() {
			t.Fatal("expected exact match on turnID, turnGen, and expectedPublicTurnID to retire")
		}
	})
}

func TestCodexRound27Hardening(t *testing.T) {
	// Item 1: Passing replyCtx into SendReserved -> EnqueueReserved MUST reject
	// a canceled/expired Codex approval reply inside c.mu.Lock(), placing ZERO
	// approval frame onto outCh and retiring the transport fail-closed.
	t.Run("approval_reply_ctx_expires_while_rpc_mu_held_at_SendReserved_never_enqueues", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 5 * time.Second
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		goneCh := make(chan struct{}, 1)
		helperDone := make(chan struct{})
		var hookEntered atomic.Bool

		var rpc *stdioRPCClient
		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r27_appr_ctx",
			threadID:             "thr_r27_appr_ctx",
			activeTurnID:         "rt_r27_1",
			activePublicTurnID:   "pub_r27_1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(BridgeEvent) {},
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					return ApprovalDecision{Decision: ApprovalApprove}, nil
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
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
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

		rpc.handleLine([]byte(`{"id":"appr_r27_1","method":"item/commandExecution/requestApproval","params":{"threadId":"thr_r27_appr_ctx","turnId":"rt_r27_1","itemId":"cmd_1","command":"echo hi","cwd":"/tmp"}}`))

		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fail-closed retirement after canceled SendReserved")
		}
		if !hookEntered.Load() {
			t.Fatal("expected beforeEnqueueReservedLock to fire during SendReserved")
		}
		select {
		case <-helperDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for rpc.mu lock helper goroutine")
		}
		rpc.reqWG.Wait()

		select {
		case frame := <-rpc.outCh:
			t.Fatalf("canceled SendReserved erroneously placed approval frame on outCh: %s", string(frame))
		default:
		}
	})

	// Item 2: Detached start with NO buffered pre-ack notifications ->
	// ambiguous turn/interrupt observes stdout completion -> terminal Emit
	// callback synchronously calls handle.Close() -> MUST complete promptly with
	// ZERO deadlock on h.turnWG.Wait()!
	t.Run("detached_start_no_buffered_notifs_interrupt_close_inside_terminal_emit_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		closeDone := make(chan error, 1)
		emitEntered := make(chan struct{})
		releaseCloseCall := make(chan struct{})
		var emitOnce sync.Once
		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r27_det_int_close",
			threadID:             "thr_r27_det_int_close",
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnCompleted {
						emitOnce.Do(func() {
							close(emitEntered)
							<-releaseCloseCall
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
			outCh:             make(chan []byte, 8),
			closingCh:         make(chan struct{}),
			writerDone:        make(chan struct{}),
			readDone:          readDone,
			done:              make(chan struct{}),
			maxLineBytes:      maxJSONRPCLineBytes,
			clientCtx:         clientCtx,
			clientCancel:      clientCancel,
			redactor:          newSecretRedactor(),
			pending:           make(map[string]chan rpcCallResult),
			reqSem:            make(chan struct{}, 2),
			allowOmitted:      true,
			onNotificationSeq: h.handleNotificationWithSeq,
			onExit:            h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		go func() {
			defer close(readDone)
			defer func() { _ = stdoutR.Close() }()
			rpc.readLoop(stdoutR)
		}()

		// Start and detach mid-flight with ZERO buffered pre-ack notifications.
		callCtx, callCancel := context.WithCancel(context.Background())
		startErrCh := make(chan error, 1)
		go func() {
			_, err := h.StartTurn(callCtx, TurnStartRequest{TurnID: "pub_r27_det", Prompt: "detach"})
			startErrCh <- err
		}()

		var startFrame []byte
		select {
		case startFrame = <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn/start")
		}
		callCancel()
		if err := <-startErrCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("detached StartTurn err = %v, want context.Canceled", err)
		}

		h.mu.Lock()
		recDone := h.activeStart.reconcileDone
		h.mu.Unlock()

		var startMsg struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(startFrame, &startMsg)
		// Deliver turn/start ack with ZERO buffered pre-ack notifications so
		// bindAndFlushStart takes the !st.flushing path and detached reconcile
		// enters interruptOnceWithRelease while holding h.turnWG!
		_, _ = fmt.Fprintf(stdoutW, `{"id":%s,"result":{"turn":{"id":"rt_r27_det"}}}`+"\n", string(startMsg.ID))

		var intFrame []byte
		select {
		case intFrame = <-rpc.outCh:
			rpc.returnSendSlot()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for detached turn/interrupt")
		}
		var intMsg struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(intFrame, &intMsg)

		// Deliver turn/completed on stdout -> pauses inside Emit(EventTurnCompleted).
		_, _ = fmt.Fprintln(stdoutW, `{"method":"turn/completed","params":{"threadId":"thr_r27_det_int_close","turn":{"id":"rt_r27_det","status":"completed"}}}`)
		select {
		case <-emitEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for EventTurnCompleted callback")
		}

		// Fail turn/interrupt with an RPC error so interruptOnceWithRelease enters
		// the ambiguous -> already-completed -> waitEmit path while Emit is blocked!
		_, _ = fmt.Fprintf(stdoutW, `{"id":%s,"error":{"code":-32600,"message":"already finished"}}`+"\n", string(intMsg.ID))
		time.Sleep(25 * time.Millisecond)

		// Release Emit(EventTurnCompleted) to synchronously invoke h.Close()!
		close(releaseCloseCall)

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close inside terminal Emit during detached interruptOnce returned err: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: Close() inside terminal Emit during detached interruptOnce did not return")
		}
		select {
		case <-recDone:
		case <-time.After(2 * time.Second):
			t.Fatal("detached reconcileDone did not close promptly")
		}
	})

	// Item 3: ALL 3 Codex scoped retirement paths (retireTransportIfTurnOwns,
	// retireTransportIfStartOwns, and unusable start reply in bindAndFlushStart)
	// MUST run strictly AFTER a pending prior turn's terminal callback finishes!
	for _, pathName := range []string{"retire_if_turn_owns", "retire_if_start_owns", "unusable_start_reply"} {
		t.Run("scoped_retirement_waits_for_prior_terminal_emit/"+pathName, func(t *testing.T) {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			defer sessionCancel()

			t1Entered := make(chan struct{})
			releaseT1 := make(chan struct{})
			retireDone := make(chan struct{}, 1)

			var mu sync.Mutex
			var order []string

			h := &codexSessionHandle{
				redactor:             newSecretRedactor(),
				sessionID:            "sess_r27_ret_" + pathName,
				threadID:             "thr_r27_ret_" + pathName,
				activeTurnID:         "rt_1",
				activePublicTurnID:   "pub_1",
				activeTurnGen:        1,
				sessionCtx:           sessionCtx,
				sessionCancel:        sessionCancel,
				approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
				canceledTurns:        make(map[string]bool),
				interrupts:           make(map[string]*codexInterruptState),
				turnTerminalEmitted:  make(map[[32]byte]struct{}),
				streamedMessageItems: make(map[[32]byte]struct{}),
				outboundSem:          make(chan struct{}, 1),
				callbacks: CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						if ev.Type == EventTurnCompleted && ev.TurnID == "pub_1" {
							close(t1Entered)
							<-releaseT1
						}
						mu.Lock()
						order = append(order, ev.TurnID+":"+string(ev.Type))
						mu.Unlock()
					},
				},
			}
			h.OnTurnTransportRetire(func(pubID, reason string) {
				mu.Lock()
				order = append(order, "retire:"+pubID+":"+reason)
				mu.Unlock()
				select {
				case retireDone <- struct{}{}:
				default:
				}
			})

			// 1. Trigger Turn 1 completion and stall inside its terminal Emit callback.
			h.handleNotificationWithSeq(1, "turn/completed", json.RawMessage(
				fmt.Sprintf(`{"threadId":"%s","turn":{"id":"rt_1","status":"completed"}}`, h.threadID),
			))
			select {
			case <-t1Entered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Turn 1 terminal emit")
			}

			// 2. Trigger the scoped retirement path for Turn 2 while Turn 1 is stalled!
			var wantRetireEntry string
			switch pathName {
			case "retire_if_turn_owns":
				h.mu.Lock()
				h.activeTurnID = "rt_2"
				h.activePublicTurnID = "pub_2"
				h.activeTurnGen = 2
				h.mu.Unlock()
				h.retireTransportIfTurnOwns("rt_2", 2, "pub_2", "turn_cancel_failed")
				wantRetireEntry = "retire:pub_2:turn_cancel_failed"
			case "retire_if_start_owns":
				st := &codexStartState{publicTurnID: "pub_2", turnGen: 2, startDoneCh: make(chan struct{}), starting: true}
				h.mu.Lock()
				h.activeStart = st
				h.mu.Unlock()
				h.retireTransportIfStartOwns(st, "turn_start_timeout")
				wantRetireEntry = "retire:pub_2:turn_start_timeout"
			case "unusable_start_reply":
				st := &codexStartState{publicTurnID: "pub_2", turnGen: 2, startDoneCh: make(chan struct{}), starting: true}
				h.mu.Lock()
				h.activeStart = st
				h.mu.Unlock()
				_, _, _ = h.bindAndFlushStart(st, rpcCallResult{result: json.RawMessage(`{"turn":{"id":""}}`)})
				wantRetireEntry = "retire:pub_2:turn_start_ambiguous"
			}

			// 3. Scoped retirement MUST NOT overtake pending Turn 1 terminal emit!
			select {
			case <-retireDone:
				close(releaseT1)
				t.Fatalf("scoped retirement (%s) fired ahead of pending Turn 1 terminal emit", pathName)
			case <-time.After(40 * time.Millisecond):
			}

			// 4. Release Turn 1 -> strict FIFO order: pub_1:turn.completed then retire!
			close(releaseT1)
			select {
			case <-retireDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for scoped retirement (%s)", pathName)
			}

			mu.Lock()
			got := append([]string(nil), order...)
			mu.Unlock()
			want := []string{"pub_1:turn.completed", wantRetireEntry}
			if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
				t.Fatalf("order = %v, want %v", got, want)
			}
		})
	}

	// Item 4: During pre-ack flushing in bindAndFlushStart, each dequeued
	// notification is enqueued onto h.emitter INSIDE h.mu so a concurrent
	// readLoop overflow can NEVER enqueue EventTurnFailed ahead of an already-
	// dequeued notification!
	t.Run("pre_ack_flush_enqueue_under_mu_cannot_be_overtaken_by_overflow", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		startedEntered := make(chan struct{})
		releaseStarted := make(chan struct{})
		goneCh := make(chan struct{}, 1)

		var mu sync.Mutex
		var order []string
		var overflowTriggered atomic.Bool

		var h *codexSessionHandle
		st := &codexStartState{
			publicTurnID: "pub_r27_flush",
			turnGen:      1,
			startDoneCh:  make(chan struct{}),
			starting:     true,
			preAckNotifs: []codexBufferedNotif{
				{
					method:  "turn/started",
					params:  json.RawMessage(`{"threadId":"thr_r27_flush","turn":{"id":"rt_flush"}}`),
					turnID:  "rt_flush",
					recvSeq: 1,
				},
				{
					method:  "item/agentMessage/delta",
					params:  json.RawMessage(`{"threadId":"thr_r27_flush","turnId":"rt_flush","itemId":"m1","delta":"second"}`),
					turnID:  "rt_flush",
					recvSeq: 2,
				},
			},
			preAckCount: 2,
		}

		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r27_flush",
			threadID:             "thr_r27_flush",
			activeStart:          st,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnStarted {
						close(startedEntered)
						<-releaseStarted
					}
					mu.Lock()
					order = append(order, string(ev.Type))
					mu.Unlock()
				},
			},
			afterFlushNotifEnqueued: func() {
				// Trigger a post-bind queue overflow immediately after the first
				// pre-ack notification (turn/started) is popped and enqueued under h.mu.
				if overflowTriggered.CompareAndSwap(false, true) {
					h.mu.Lock()
					st.postBindBytes = maxCodexQueueBytes
					h.mu.Unlock()
					h.handleNotificationWithSeq(3, "item/agentMessage/delta",
						json.RawMessage(`{"threadId":"thr_r27_flush","turnId":"rt_flush","itemId":"m2","delta":"boom"}`))
				}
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

		_, _, err := h.bindAndFlushStart(st, rpcCallResult{result: json.RawMessage(`{"turn":{"id":"rt_flush"}}`)})
		if err != nil {
			t.Fatalf("bindAndFlushStart: %v", err)
		}

		select {
		case <-startedEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for flushed turn.started emit")
		}
		close(releaseStarted)

		select {
		case <-goneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for overflow OnTransportClosed")
		}

		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		want := []string{"turn.started", "turn.failed", "transport_closed"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("flush+overflow order = %v, want %v", got, want)
		}
	})
}

func TestCodexRound28Hardening(t *testing.T) {
	// Item 1: Synchronously calling successor StartTurn inside a prior turn's
	// terminal Emit callback when the transport fails during StartTurn MUST NOT
	// deadlock on h.emitter AND must preserve strict order:
	// pub_1:turn.completed -> pub_2:turn.failed -> transport_closed!
	t.Run("successor_StartTurn_inside_terminal_emit_failing_transport_never_deadlocks", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		var mu sync.Mutex
		var order []string
		start2Done := make(chan error, 1)
		goneCh := make(chan struct{}, 1)

		var h *codexSessionHandle
		var rpc *stdioRPCClient
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r28_succ_fail",
			threadID:             "thr_r28_succ_fail",
			activeTurnID:         "rt_1",
			activePublicTurnID:   "pub_1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					order = append(order, ev.TurnID+":"+string(ev.Type))
					mu.Unlock()
					if ev.TurnID == "pub_1" && ev.Type == EventTurnCompleted {
						// Fail the transport right after Turn 2 enqueues turn/start!
						go func() {
							select {
							case <-rpc.outCh:
								rpc.returnSendSlot()
								rpc.failTransport(errTransportClosed)
								close(rpc.done)
							case <-time.After(2 * time.Second):
							}
						}()
						_, err := h.StartTurn(context.Background(), TurnStartRequest{
							TurnID: "pub_2",
							Prompt: "successor hitting transport exit",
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

		rpc = &stdioRPCClient{
			outCh:        make(chan []byte, 4),
			closingCh:    make(chan struct{}),
			writerDone:   make(chan struct{}),
			done:         make(chan struct{}),
			clientCtx:    clientCtx,
			clientCancel: clientCancel,
			redactor:     newSecretRedactor(),
			pending:      make(map[string]chan rpcCallResult),
			reqSem:       make(chan struct{}, 2),
			allowOmitted: true,
			onExit:       h.handleProcessExit,
		}
		rpc.initSendSlots()
		h.rpc = rpc

		h.handleNotificationWithSeq(1, "turn/completed", json.RawMessage(
			`{"threadId":"thr_r28_succ_fail","turn":{"id":"rt_1","status":"completed"}}`,
		))

		select {
		case err := <-start2Done:
			if !errors.Is(err, errSessionRetired) {
				t.Fatalf("successor StartTurn err = %v, want errSessionRetired", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DEADLOCK: successor StartTurn inside terminal Emit on failing transport did not return")
		}
		select {
		case <-goneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnTransportClosed")
		}

		mu.Lock()
		got := append([]string(nil), order...)
		mu.Unlock()
		want := []string{"pub_1:turn.completed", "pub_2:turn.failed", "transport_closed"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	})

	// Item 2: Cross-chunk streamRedactor MUST run strictly BEFORE
	// EnqueueStreaming admission so dropping chunk 2 of a split secret under
	// backpressure NEVER leaks the withheld secret prefix on turn flush!
	t.Run("split_secret_dropped_chunk_never_leaks_prefix_on_flush", func(t *testing.T) {
		const secret = "chmp_CODEX_SPLIT_SECRET_987654"
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})
		completedCh := make(chan struct{}, 1)

		var mu sync.Mutex
		var emitted []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(secret),
			sessionID:            "sess_r28_redact_drop",
			threadID:             "thr_r28_redact_drop",
			activeTurnID:         "rt_redact",
			activePublicTurnID:   "pub_redact",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			emitter: orderedEventEmitter{
				maxStreamingItems: 2,
				maxStreamingBytes: 512,
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnStarted {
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

		// 1. Stall emitter on turn.started.
		h.handleNotificationWithSeq(1, "turn/started", json.RawMessage(
			`{"threadId":"thr_r28_redact_drop","turn":{"id":"rt_redact"}}`,
		))
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn.started gate")
		}

		// 2. Fill slot 1/2 of streaming queue BEFORE the split secret!
		h.handleNotificationWithSeq(2, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r28_redact_drop","turnId":"rt_redact","itemId":"m1","delta":"pad1 "}`,
		))
		// 3. Deliver Chunk 1 carrying the secret prefix -> emits "before " (fills slot 2/2)
		//    and withholds "chmp_CODEX_" inside h.streams!
		h.handleNotificationWithSeq(3, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r28_redact_drop","turnId":"rt_redact","itemId":"m1","delta":"before chmp_CODEX_"}`,
		))
		// 4. Deliver Chunk 2 completing the secret while streaming queue is FULL (2/2)!
		//    Cross-chunk redaction runs BEFORE EnqueueStreaming, consuming and redacting
		//    the withheld prefix even though EnqueueStreaming drops Chunk 2!
		h.handleNotificationWithSeq(4, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r28_redact_drop","turnId":"rt_redact","itemId":"m1","delta":"SPLIT_SECRET_987654 after"}`,
		))
		// 5. Complete the turn (flushes h.streams and enqueues critical EventTurnCompleted).
		h.handleNotificationWithSeq(5, "turn/completed", json.RawMessage(
			`{"threadId":"thr_r28_redact_drop","turn":{"id":"rt_redact","status":"completed"}}`,
		))

		close(releaseGate)
		select {
		case <-completedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for EventTurnCompleted")
		}
		h.waitTerminalEmits()

		h.emitter.mu.Lock()
		dropped := h.emitter.droppedStreaming
		h.emitter.mu.Unlock()
		if dropped == 0 {
			t.Fatal("expected streaming backpressure drop to occur in test")
		}

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range emitted {
			raw := string(ev.Payload)
			if strings.Contains(raw, "chmp_CODEX") || strings.Contains(raw, "SPLIT_SECRET") {
				t.Fatalf("leaked secret prefix or fragment after backpressure drop: %s", raw)
			}
		}
	})

	// Item 3: Duplicate turn/started notifications for the same active turnGen
	// MUST be deduplicated to ONE EventTurnStarted per turn generation!
	t.Run("duplicate_turn_started_deduplicated_per_turnGen", func(t *testing.T) {
		var mu sync.Mutex
		startedByTurn := make(map[string]int)

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r28_dedupe",
			threadID:             "thr_r28_dedupe",
			activeTurnID:         "rt_1",
			activePublicTurnID:   "pub_1",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnStarted {
						mu.Lock()
						startedByTurn[ev.TurnID]++
						mu.Unlock()
					}
				},
			},
		}

		for i := 0; i < 100; i++ {
			h.handleNotificationWithSeq(uint64(i+1), "turn/started", json.RawMessage(
				`{"threadId":"thr_r28_dedupe","turn":{"id":"rt_1"}}`,
			))
		}
		h.emitter.WaitDrained()

		// Advance to Turn 2 (new turnGen=2) and send 10 duplicates -> should emit 1 more!
		h.mu.Lock()
		h.activeTurnID = "rt_2"
		h.activePublicTurnID = "pub_2"
		h.activeTurnGen = 2
		h.mu.Unlock()
		for i := 0; i < 10; i++ {
			h.handleNotificationWithSeq(uint64(200+i), "turn/started", json.RawMessage(
				`{"threadId":"thr_r28_dedupe","turn":{"id":"rt_2"}}`,
			))
		}
		h.emitter.WaitDrained()

		mu.Lock()
		defer mu.Unlock()
		if startedByTurn["pub_1"] != 1 || startedByTurn["pub_2"] != 1 {
			t.Fatalf("startedByTurn = %v, want pub_1=1 pub_2=1", startedByTurn)
		}
	})

	// Item 4: Admitted tool.started / tool.completed pairs (<= 256/turn) MUST
	// flow via EnqueueCritical so streaming floods NEVER drop them, while tools
	// beyond 256 per turn are cleanly dropped on both start and completion!
	t.Run("admitted_tool_lifecycle_preserved_under_streaming_flood_and_capped_at_256", func(t *testing.T) {
		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})

		var mu sync.Mutex
		startedIDs := make(map[string]int)
		completedIDs := make(map[string]int)

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r28_tools",
			threadID:             "thr_r28_tools",
			activeTurnID:         "rt_tools",
			activePublicTurnID:   "pub_tools",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			emitter: orderedEventEmitter{
				maxStreamingItems: 2,
				maxStreamingBytes: 512,
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventTurnStarted {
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

		// Stall emitter on turn.started and flood streaming deltas past cap!
		h.handleNotificationWithSeq(1, "turn/started", json.RawMessage(
			`{"threadId":"thr_r28_tools","turn":{"id":"rt_tools"}}`,
		))
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for turn.started gate")
		}
		for i := 0; i < 10; i++ {
			h.handleNotificationWithSeq(uint64(10+i), "item/agentMessage/delta", json.RawMessage(
				`{"threadId":"thr_r28_tools","turnId":"rt_tools","itemId":"m_flood","delta":"flood_payload_chunk"}`,
			))
		}

		// Emit 261 distinct tools (start + duplicate start + progress + complete + duplicate complete).
		seq := uint64(100)
		for i := 0; i < maxAdmittedToolLifecyclePerTurn+5; i++ {
			tid := fmt.Sprintf("tool_%03d", i)
			startJSON := json.RawMessage(fmt.Sprintf(
				`{"threadId":"thr_r28_tools","turnId":"rt_tools","item":{"id":%q,"type":"mcpToolCall","server":"controlhub","tool":"list_targets"}}`, tid,
			))
			doneJSON := json.RawMessage(fmt.Sprintf(
				`{"threadId":"thr_r28_tools","turnId":"rt_tools","item":{"id":%q,"type":"mcpToolCall","server":"controlhub","tool":"list_targets","status":"completed"}}`, tid,
			))
			h.handleNotificationWithSeq(seq, "item/started", startJSON)
			seq++
			if i == 0 {
				h.handleNotificationWithSeq(seq, "item/started", startJSON) // duplicate start
				seq++
			}
			h.handleNotificationWithSeq(seq, "item/completed", doneJSON)
			seq++
			if i == 0 {
				h.handleNotificationWithSeq(seq, "item/completed", doneJSON) // duplicate complete
				seq++
			}
		}

		close(releaseGate)
		h.emitter.WaitDrained()

		mu.Lock()
		defer mu.Unlock()
		if len(startedIDs) != maxAdmittedToolLifecyclePerTurn || len(completedIDs) != maxAdmittedToolLifecyclePerTurn {
			t.Fatalf("got started=%d completed=%d, want %d/%d",
				len(startedIDs), len(completedIDs), maxAdmittedToolLifecyclePerTurn, maxAdmittedToolLifecyclePerTurn)
		}
		if startedIDs["tool_000"] != 1 || completedIDs["tool_000"] != 1 {
			t.Fatalf("duplicate start/complete not deduped for tool_000: started=%d completed=%d",
				startedIDs["tool_000"], completedIDs["tool_000"])
		}
		for i := maxAdmittedToolLifecyclePerTurn; i < maxAdmittedToolLifecyclePerTurn+5; i++ {
			tid := fmt.Sprintf("tool_%03d", i)
			if startedIDs[tid] != 0 || completedIDs[tid] != 0 {
				t.Fatalf("tool %s past 256 cap was not dropped (started=%d completed=%d)", tid, startedIDs[tid], completedIDs[tid])
			}
		}
	})
}

func TestCodexRound29Hardening(t *testing.T) {
	// Item 1: Multi-MB toolCallId / name / title / progress / summary MUST be
	// strictly bounded BEFORE EnqueueCritical / EnqueueStreaming with a stable
	// deterministic correlation toolCallId identical across start/progress/complete
	// and never replaced as oversized by EventHub!
	t.Run("oversized_tool_lifecycle_fields_bounded_with_stable_correlation_id", func(t *testing.T) {
		hub := NewEventHub(32)
		var mu sync.Mutex
		var events []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r29_bounds",
			threadID:             "thr_r29_bounds",
			activeTurnID:         "rt_r29_b",
			activePublicTurnID:   "pub_r29_b",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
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

		bigID := "huge_id_" + strings.Repeat("X", 2*1024*1024)
		bigTool := "huge_tool_" + strings.Repeat("T", 2*1024*1024)
		bigMsg := "huge_progress_" + strings.Repeat("P", 2*1024*1024)

		startJSON, _ := json.Marshal(map[string]any{
			"threadId": "thr_r29_bounds",
			"turnId":   "rt_r29_b",
			"item": map[string]any{
				"id":     bigID,
				"type":   "mcpToolCall",
				"server": "controlhub",
				"tool":   bigTool,
			},
		})
		progJSON, _ := json.Marshal(map[string]any{
			"threadId": "thr_r29_bounds",
			"turnId":   "rt_r29_b",
			"itemId":   bigID,
			"message":  bigMsg,
		})
		doneJSON, _ := json.Marshal(map[string]any{
			"threadId": "thr_r29_bounds",
			"turnId":   "rt_r29_b",
			"item": map[string]any{
				"id":     bigID,
				"type":   "mcpToolCall",
				"server": "controlhub",
				"tool":   bigTool,
				"status": "completed",
			},
		})

		h.handleNotification("item/started", startJSON)
		h.handleNotification("item/mcpToolCall/progress", progJSON)
		h.handleNotification("item/completed", doneJSON)

		mu.Lock()
		defer mu.Unlock()
		if len(events) != 3 {
			t.Fatalf("expected 3 events (start, progress, complete), got %d", len(events))
		}
		var startID, progID, doneID string
		for _, ev := range events {
			if len(ev.Payload) > 4096 {
				t.Fatalf("event %s payload not bounded: len=%d", ev.Type, len(ev.Payload))
			}
			if strings.Contains(string(ev.Payload), `"truncated":true`) {
				t.Fatalf("EventHub replaced event %s payload as oversized: %s", ev.Type, string(ev.Payload))
			}
			var p struct {
				ToolCallID string `json:"toolCallId"`
				Name       string `json:"name"`
				Title      string `json:"title"`
				Message    string `json:"message"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatalf("unmarshal %s payload: %v", ev.Type, err)
			}
			if !strings.HasPrefix(p.ToolCallID, toolCallIDHashPrefix) || len(p.ToolCallID) != len(toolCallIDHashPrefix)+64 {
				t.Fatalf("event %s toolCallId = %q (len=%d), want %d-byte %s<64hex>", ev.Type, p.ToolCallID, len(p.ToolCallID), len(toolCallIDHashPrefix)+64, toolCallIDHashPrefix)
			}
			if len(p.Name) > maxToolLifecycleNameBytes || len(p.Title) > maxToolLifecycleTitleBytes || len(p.Message) > maxToolLifecycleSummaryBytes {
				t.Fatalf("event %s field exceeded byte cap: name=%d title=%d msg=%d", ev.Type, len(p.Name), len(p.Title), len(p.Message))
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
			t.Fatalf("correlation toolCallId mismatch: start=%q prog=%q done=%q", startID, progID, doneID)
		}
	})

	// Item 2: Interleaving item/reasoning/summaryTextDelta between two chunks of
	// a split secret on item/reasoning/textDelta MUST NOT release the withheld
	// secret prefix!
	t.Run("interleaved_reasoning_summary_and_text_streams_do_not_leak_split_secret", func(t *testing.T) {
		const secret = "chmp_REASONING_SPLIT_SECRET_555"
		var mu sync.Mutex
		var reasoningChunks []string

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(secret),
			sessionID:            "sess_r29_reason",
			threadID:             "thr_r29_reason",
			activeTurnID:         "rt_reason",
			activePublicTurnID:   "pub_reason",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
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

		// Chunk 1 on textDelta holds "chmp_REASONING_".
		h.handleNotification("item/reasoning/textDelta", json.RawMessage(
			`{"threadId":"thr_r29_reason","turnId":"rt_reason","delta":"part1 chmp_REASONING_"}`,
		))
		// Interleaved summaryTextDelta MUST use separate stream key "reasoning_summary"!
		h.handleNotification("item/reasoning/summaryTextDelta", json.RawMessage(
			`{"threadId":"thr_r29_reason","turnId":"rt_reason","delta":"Summary update."}`,
		))
		// Chunk 2 on textDelta completes the secret and MUST be fully redacted!
		h.handleNotification("item/reasoning/textDelta", json.RawMessage(
			`{"threadId":"thr_r29_reason","turnId":"rt_reason","delta":"SPLIT_SECRET_555 part2"}`,
		))
		h.handleNotification("turn/completed", json.RawMessage(
			`{"threadId":"thr_r29_reason","turn":{"id":"rt_reason","status":"completed"}}`,
		))
		h.waitTerminalEmits()

		mu.Lock()
		joined := strings.Join(reasoningChunks, "|")
		mu.Unlock()
		if strings.Contains(joined, "chmp_REASONING") || strings.Contains(joined, "SPLIT_SECRET") {
			t.Fatalf("interleaved summary leaked split reasoning secret: %q", joined)
		}
		if !strings.Contains(joined, "Summary update.") || !strings.Contains(joined, "[REDACTED]") {
			t.Fatalf("expected summary and redacted marker in reasoning output, got %q", joined)
		}
	})

	// Item 3: A stale Turn 1 item/permissions/requestApproval arriving after
	// Turn 2 binds (even reusing the SAME turnId and itemId!) MUST revalidate
	// (activeTurnID, activeTurnGen, activePublicTurnID) under h.mu and leave
	// Turn 2's admittedTools untouched!
	t.Run("stale_turn1_permission_denial_does_not_consume_turn2_tool_admission", func(t *testing.T) {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		defer sessionCancel()

		permPaused := make(chan struct{})
		releasePerm := make(chan struct{})

		var mu sync.Mutex
		var toolEvents []BridgeEvent

		var h *codexSessionHandle
		h = &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r29_perm_gen",
			threadID:             "thr_r29_perm_gen",
			activeTurnID:         "t_reuse",
			activePublicTurnID:   "pub_t1",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			beforePermDenyEmitLock: func() {
				close(permPaused)
				<-releasePerm
			},
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventToolStarted || ev.Type == EventToolCompleted {
						mu.Lock()
						toolEvents = append(toolEvents, ev)
						mu.Unlock()
					}
				},
			},
		}

		// Launch Turn 1 permission denial; it matches Turn 1 (gen=1) and pauses right before h.mu.Lock().
		permDone := make(chan struct{})
		go func() {
			defer close(permDone)
			_, _ = h.handleServerRequest(context.Background(), "item/permissions/requestApproval",
				json.RawMessage(`{"threadId":"thr_r29_perm_gen","turnId":"t_reuse","itemId":"shared_item_1"}`))
		}()
		select {
		case <-permPaused:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Turn 1 permission denial to pause")
		}

		// Advance cleanly to Turn 2 reusing the EXACT SAME runtime turnId ("t_reuse") and itemId!
		h.mu.Lock()
		h.activeTurnID = "t_reuse"
		h.activePublicTurnID = "pub_t2"
		h.activeTurnGen = 2
		h.admittedTools = nil
		h.mu.Unlock()

		// Release Turn 1's stale permission denial -> MUST NOT emit or touch Turn 2's admittedTools!
		close(releasePerm)
		select {
		case <-permDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stale permission denial return")
		}
		h.emitter.WaitDrained()

		// Now Turn 2 emits item/started + item/completed for the EXACT SAME "shared_item_1"!
		h.handleNotification("item/started", json.RawMessage(
			`{"threadId":"thr_r29_perm_gen","turnId":"t_reuse","item":{"id":"shared_item_1","type":"mcpToolCall","server":"controlhub","tool":"list_targets"}}`,
		))
		h.handleNotification("item/completed", json.RawMessage(
			`{"threadId":"thr_r29_perm_gen","turnId":"t_reuse","item":{"id":"shared_item_1","type":"mcpToolCall","server":"controlhub","tool":"list_targets","status":"completed"}}`,
		))

		mu.Lock()
		defer mu.Unlock()
		if len(toolEvents) != 2 || toolEvents[0].Type != EventToolStarted || toolEvents[1].Type != EventToolCompleted {
			t.Fatalf("expected Turn 2 tool.started + tool.completed untouched by stale Turn 1 denial, got %+v", toolEvents)
		}
		if toolEvents[0].TurnID != "pub_t2" || toolEvents[1].TurnID != "pub_t2" || strings.Contains(string(toolEvents[1].Payload), "permissions") {
			t.Fatalf("stale Turn 1 permission denial contaminated Turn 2 events: %+v", toolEvents)
		}
	})
}

func TestCodexRound30Hardening(t *testing.T) {
	// Item 3: flushStreamsLocked MUST enqueue bounded terminal stream-redactor
	// tails via emitCritical so ordinary trailing non-secret text is NEVER dropped
	// even when the streaming queue is saturated at its item cap!
	t.Run("flush_streams_uses_critical_queue_under_saturated_streaming_queue", func(t *testing.T) {
		const secret = "chmp_CODEX_TAIL_SECRET_888"
		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})
		var gateOnce sync.Once

		var mu sync.Mutex
		var events []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(secret),
			sessionID:            "sess_r30_codex_flush",
			threadID:             "thr_r30_codex_flush",
			activeTurnID:         "rt_r30_flush",
			activePublicTurnID:   "pub_r30_flush",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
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
				},
			},
		}

		// 1. Block emitter worker on gate_hold (use handleNotificationWithSeq
		//    just like readLoop so calls do not synchronously WaitDrained).
		h.handleNotificationWithSeq(1, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","itemId":"m1","delta":"gate_hold "}`,
		))
		select {
		case <-gateEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for emitter worker to enter gate_hold")
		}

		// 2. Fill both streaming queue slots (cap=2) and confirm a 3rd streaming delta is dropped.
		h.handleNotificationWithSeq(2, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","itemId":"m1","delta":"pad_slot_1 "}`,
		))
		h.handleNotificationWithSeq(3, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","itemId":"m1","delta":"pad_slot_2 "}`,
		))
		h.handleNotificationWithSeq(4, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","itemId":"m1","delta":"dropped_while_full "}`,
		))
		h.emitter.mu.Lock()
		dropped := h.emitter.droppedStreaming
		h.emitter.mu.Unlock()
		if dropped == 0 {
			close(releaseGate)
			t.Fatal("expected streaming queue saturation to drop 3rd streaming delta")
		}

		// 3. Feed proper-prefix trailing text withheld inside h.streams for BOTH
		//    reasoning_summary and message while the streaming queue is STILL full.
		h.handleNotificationWithSeq(5, "item/reasoning/summaryTextDelta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","delta":"chmp_COD"}`,
		))
		h.handleNotificationWithSeq(6, "item/agentMessage/delta", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turnId":"rt_r30_flush","itemId":"m1","delta":"chmp_CODEX_"}`,
		))

		// 4. Complete the turn while streaming queue is saturated -> flushStreamsLocked
		//    MUST emit both tails via emitCritical strictly BEFORE turn.completed!
		h.handleNotificationWithSeq(7, "turn/completed", json.RawMessage(
			`{"threadId":"thr_r30_codex_flush","turn":{"id":"rt_r30_flush","status":"completed"}}`,
		))
		close(releaseGate)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()

		var sawReasonTail, sawMsgTail, sawCompleted bool
		reasonIdx, msgIdx, completedIdx := -1, -1, -1
		for i, ev := range got {
			var p struct {
				Delta string `json:"delta"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if ev.Type == EventReasoningDelta && p.Delta == "chmp_COD" && ev.StreamSource == "reasoning_summary" {
				sawReasonTail = true
				reasonIdx = i
			}
			if ev.Type == EventMessageDelta && p.Delta == "chmp_CODEX_" && ev.StreamSource == "message" {
				sawMsgTail = true
				msgIdx = i
			}
			if ev.Type == EventTurnCompleted {
				sawCompleted = true
				completedIdx = i
			}
		}
		if !sawReasonTail || !sawMsgTail || !sawCompleted {
			t.Fatalf("missing critical flushed tails under saturated queue: reason=%v msg=%v completed=%v (events=%+v)",
				sawReasonTail, sawMsgTail, sawCompleted, got)
		}
		if !(reasonIdx < completedIdx && msgIdx < completedIdx) {
			t.Fatalf("flushed tails must precede turn.completed: reasonIdx=%d msgIdx=%d completedIdx=%d",
				reasonIdx, msgIdx, completedIdx)
		}
	})

	// Item 1 & Item 4: Codex tool lifecycle scrubs secrets strictly BEFORE
	// truncating across byte boundaries and assigns injective SSE toolCallIds.
	t.Run("codex_tool_lifecycle_scrubs_before_truncating_and_injective_ids", func(t *testing.T) {
		const secret = "chmp_CODEX_TOOL_BOUNDARY_777"
		var mu sync.Mutex
		var events []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(secret),
			sessionID:            "sess_r30_codex_tool",
			threadID:             "thr_r30_codex_tool",
			activeTurnID:         "rt_r30_tool",
			activePublicTurnID:   "pub_r30_tool",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					mu.Lock()
					events = append(events, ev)
					mu.Unlock()
				},
			},
		}

		bigID := "codex_big_" + strings.Repeat("B", 200)
		expectedBigCorr := correlateToolCallID(h.redactor, bigID)
		boundaryMsg := strings.Repeat("p", maxToolLifecycleSummaryBytes-12) + secret + "_after"
		boundaryTool := strings.Repeat("t", maxToolLifecycleNameBytes-12) + secret + "_after"

		startBig, _ := json.Marshal(map[string]any{
			"threadId": "thr_r30_codex_tool",
			"turnId":   "rt_r30_tool",
			"item": map[string]any{
				"id":     bigID,
				"type":   "mcpToolCall",
				"server": "srv",
				"tool":   boundaryTool,
			},
		})
		progBig, _ := json.Marshal(map[string]any{
			"threadId": "thr_r30_codex_tool",
			"turnId":   "rt_r30_tool",
			"itemId":   bigID,
			"message":  boundaryMsg,
		})
		// A second distinct tool whose raw ID literally equals expectedBigCorr!
		startSpoof, _ := json.Marshal(map[string]any{
			"threadId": "thr_r30_codex_tool",
			"turnId":   "rt_r30_tool",
			"item": map[string]any{
				"id":     expectedBigCorr,
				"type":   "mcpToolCall",
				"server": "srv",
				"tool":   "distinct_tool",
			},
		})

		h.handleNotification("item/started", startBig)
		h.handleNotification("item/mcpToolCall/progress", progBig)
		h.handleNotification("item/started", startSpoof)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()
		if len(got) != 3 {
			t.Fatalf("expected 3 tool events, got %d", len(got))
		}
		var bigStartID, spoofStartID string
		for i, ev := range got {
			raw := string(ev.Payload)
			if strings.Contains(raw, "chmp_CODEX_TOOL") || strings.Contains(raw, "BOUNDARY_777") {
				t.Fatalf("Codex event[%d] (%s) leaked boundary secret or fragment: %s", i, ev.Type, raw)
			}
			var p struct {
				ToolCallID string `json:"toolCallId"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if i == 0 {
				bigStartID = p.ToolCallID
			}
			if i == 2 {
				spoofStartID = p.ToolCallID
			}
		}
		if bigStartID != expectedBigCorr {
			t.Fatalf("bigStartID = %q, want %q", bigStartID, expectedBigCorr)
		}
		if spoofStartID == "" || spoofStartID == bigStartID {
			t.Fatalf("spoofed short ID matching big hash collided: big=%q spoof=%q", bigStartID, spoofStartID)
		}
	})
}

func TestCodexRound31Hardening(t *testing.T) {
	// Item 1: Short secret-bearing toolCallId MUST be hashed into tool_sha256:
	// before leaving Codex across tool.started, tool.progress, and tool.completed,
	// staying completely disjoint from a literal "call-[REDACTED]" toolCallId.
	t.Run("secret_bearing_short_tool_id_hashed_disjoint_from_redacted_literal", func(t *testing.T) {
		const secret = "chmp_CODEX_ID_SECRET_99"
		var mu sync.Mutex
		var events []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(secret),
			sessionID:            "sess_r31_codex_id",
			threadID:             "thr_r31_codex_id",
			activeTurnID:         "rt_r31_id",
			activePublicTurnID:   "pub_r31_id",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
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
				"threadId": "thr_r31_codex_id",
				"turnId":   "rt_r31_id",
				"item": map[string]any{
					"id":     rawID,
					"type":   "mcpToolCall",
					"server": "controlhub",
					"tool":   "list_targets",
				},
			})
			pJSON, _ := json.Marshal(map[string]any{
				"threadId": "thr_r31_codex_id",
				"turnId":   "rt_r31_id",
				"itemId":   rawID,
				"message":  "running",
			})
			cJSON, _ := json.Marshal(map[string]any{
				"threadId": "thr_r31_codex_id",
				"turnId":   "rt_r31_id",
				"item": map[string]any{
					"id":     rawID,
					"type":   "mcpToolCall",
					"server": "controlhub",
					"tool":   "list_targets",
					"status": "completed",
				},
			})
			h.handleNotification("item/started", sJSON)
			h.handleNotification("item/mcpToolCall/progress", pJSON)
			h.handleNotification("item/completed", cJSON)
		}

		emitLifecycle(secretID)
		emitLifecycle(literalID)
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), events...)
		mu.Unlock()
		if len(got) != 6 {
			t.Fatalf("expected 6 lifecycle events, got %d", len(got))
		}
		wantSecretCorr := correlateToolCallID(h.redactor, secretID)
		if !strings.HasPrefix(wantSecretCorr, toolCallIDHashPrefix) {
			t.Fatalf("expected hashed correlation ID for secretID, got %q", wantSecretCorr)
		}
		for i, ev := range got {
			if strings.Contains(string(ev.Payload), secret) {
				t.Fatalf("event[%d] (%s) leaked secret in adapter callback payload: %s", i, ev.Type, string(ev.Payload))
			}
			var p struct {
				ToolCallID string `json:"toolCallId"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if i < 3 {
				if p.ToolCallID != wantSecretCorr {
					t.Fatalf("secret tool event[%d] (%s) toolCallId = %q, want %q", i, ev.Type, p.ToolCallID, wantSecretCorr)
				}
			} else {
				if p.ToolCallID != literalID || p.ToolCallID == wantSecretCorr {
					t.Fatalf("literal tool event[%d] (%s) toolCallId = %q, want %q (disjoint from %q)", i, ev.Type, p.ToolCallID, literalID, wantSecretCorr)
				}
			}
		}
	})

	// Item 6: Codex item/mcpToolCall/progress MUST strictly validate exact-case
	// duplicate-free UTF-8/no-surrogate itemId (and message if present), dropping
	// malformed progress frames instead of emitting empty or corrupted toolCallIds.
	t.Run("mcp_tool_call_progress_strict_identity_validation", func(t *testing.T) {
		var mu sync.Mutex
		var progressEvents []BridgeEvent

		h := &codexSessionHandle{
			redactor:             newSecretRedactor(),
			sessionID:            "sess_r31_codex_prog",
			threadID:             "thr_r31_codex_prog",
			activeTurnID:         "rt_r31_prog",
			activePublicTurnID:   "pub_r31_prog",
			activeTurnGen:        1,
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			callbacks: CallbackFuncs{
				EmitFunc: func(ev BridgeEvent) {
					if ev.Type == EventToolProgress {
						mu.Lock()
						progressEvents = append(progressEvents, ev)
						mu.Unlock()
					}
				},
			},
		}

		badFrames := []struct {
			name string
			raw  string
		}{
			{"missing_itemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","message":"hi"}`},
			{"null_itemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":null,"message":"hi"}`},
			{"empty_itemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"   ","message":"hi"}`},
			{"case_variant_itemid", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemid":"tc_1","message":"hi"}`},
			{"case_variant_ItemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","ItemId":"tc_1","message":"hi"}`},
			{"duplicate_itemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","itemId":"tc_2","message":"hi"}`},
			{"unpaired_surrogate_itemId", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_\uD800","message":"hi"}`},
			{"missing_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1"}`},
			{"null_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","message":null}`},
			{"blank_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","message":"   "}`},
			{"case_variant_Message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","Message":"hi"}`},
			{"duplicate_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","message":"a","message":"b"}`},
			{"unpaired_surrogate_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","message":"bad_\uD800"}`},
			{"non_string_message", `{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_1","message":123}`},
		}
		for _, tc := range badFrames {
			h.handleNotification("item/mcpToolCall/progress", json.RawMessage(tc.raw))
		}
		h.emitter.WaitDrained()

		mu.Lock()
		badCount := len(progressEvents)
		mu.Unlock()
		if badCount != 0 {
			t.Fatalf("expected 0 tool.progress events for malformed frames, got %d: %+v", badCount, progressEvents)
		}

		// Valid exact-case progress frame with non-blank string message MUST emit cleanly.
		h.handleNotification("item/mcpToolCall/progress", json.RawMessage(
			`{"threadId":"thr_r31_codex_prog","turnId":"rt_r31_prog","itemId":"tc_valid_1","message":"working"}`,
		))
		h.emitter.WaitDrained()

		mu.Lock()
		got := append([]BridgeEvent(nil), progressEvents...)
		mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("expected 1 valid tool.progress event, got %d", len(got))
		}

		// Malformed progress frames arriving during turn startup buffering MUST be
		// dropped BEFORE consuming startup buffer slots (even 300 > maxCodexPreAckBuffered=256).
		hBuf := &codexSessionHandle{
			redactor:            newSecretRedactor(),
			sessionID:           "sess_r32_prog_buf",
			threadID:            "thr_r32_prog_buf",
			turnTerminalEmitted: make(map[[32]byte]struct{}),
			activeStart: &codexStartState{
				starting:     true,
				publicTurnID: "pub_r32_buf",
			},
			callbacks: CallbackFuncs{},
		}
		for i := 0; i < maxCodexPreAckBuffered+50; i++ {
			hBuf.handleNotificationWithSeq(uint64(i+1), "item/mcpToolCall/progress", json.RawMessage(
				`{"threadId":"thr_r32_prog_buf","turnId":"rt_new","itemId":"tc_bad","message":"   "}`,
			))
		}
		hBuf.mu.Lock()
		if hBuf.retiring || hBuf.closed || hBuf.activeStart == nil || hBuf.activeStart.preAckCount != 0 {
			hBuf.mu.Unlock()
			t.Fatalf("malformed progress frames consumed startup buffer or triggered overflow: retiring=%v closed=%v activeStart=%+v",
				hBuf.retiring, hBuf.closed, hBuf.activeStart)
		}
		hBuf.mu.Unlock()

		// A valid progress frame during startup buffering IS accepted cleanly.
		hBuf.handleNotificationWithSeq(999, "item/mcpToolCall/progress", json.RawMessage(
			`{"threadId":"thr_r32_prog_buf","turnId":"rt_new","itemId":"tc_ok","message":"querying"}`,
		))
		hBuf.mu.Lock()
		gotBuffered := 0
		if hBuf.activeStart != nil {
			gotBuffered = hBuf.activeStart.preAckCount
		}
		hBuf.mu.Unlock()
		if gotBuffered != 1 {
			t.Fatalf("expected 1 valid buffered progress frame, got %d", gotBuffered)
		}
	})
}

func TestDirectCloseFromApprovalCodex(t *testing.T) {
	// Round-35 Item 4: Calling handle.Close(ctx) synchronously from inside a
	// direct Codex RequestApproval callback (both commandExecution and
	// fileChange) MUST NOT deadlock on stdioRPCClient reqWG.Wait().
	cases := []struct {
		name    string
		preLine string
		reqLine string
	}{
		{
			name:    "command_approval",
			reqLine: `{"id":"codex-close-cmd","method":"item/commandExecution/requestApproval","params":{"threadId":"thr_r35_close","turnId":"rt_r35_close","itemId":"cmd_1","command":"git status","cwd":"/tmp"}}`,
		},
		{
			name:    "file_change_approval",
			preLine: `{"method":"item/started","params":{"threadId":"thr_r35_close","turnId":"rt_r35_close","item":{"id":"fc_1","type":"fileChange","status":"inProgress","changes":[{"path":"/workspace/main.go","kind":{"type":"update"},"diff":"-old\n+new"}]}}}`,
			reqLine: `{"id":"codex-close-fc","method":"item/fileChange/requestApproval","params":{"threadId":"thr_r35_close","turnId":"rt_r35_close","itemId":"fc_1"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			defer sessionCancel()
			rpcCtx, rpcCancel := context.WithCancel(context.Background())
			defer rpcCancel()

			pr, pw := io.Pipe()
			defer pr.Close()
			go func() { _, _ = io.Copy(io.Discard, pr) }()

			closeDone := make(chan error, 1)
			var h *codexSessionHandle
			h = &codexSessionHandle{
				sessionID:            "sess_r35_close_" + tc.name,
				threadID:             "thr_r35_close",
				activeTurnID:         "rt_r35_close",
				activePublicTurnID:   "pub_r35_close",
				activeTurnGen:        1,
				sessionCtx:           sessionCtx,
				sessionCancel:        sessionCancel,
				redactor:             newSecretRedactor(),
				approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
				canceledTurns:        make(map[string]bool),
				interrupts:           make(map[string]*codexInterruptState),
				turnTerminalEmitted:  make(map[[32]byte]struct{}),
				streamedMessageItems: make(map[[32]byte]struct{}),
				outboundSem:          make(chan struct{}, 1),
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
				allowOmitted:      true,
				onNotificationSeq: h.handleNotificationWithSeq,
				onRequestPrepare:  h.prepareServerRequest,
				onRequest:         h.handleServerRequest,
				onExit:            h.handleProcessExit,
			}
			rpc.initSendSlots()
			rpc.writerWG.Add(1)
			go rpc.writeLoop()
			h.rpc = rpc

			if tc.preLine != "" {
				if fatal := rpc.handleLine([]byte(tc.preLine)); fatal {
					t.Fatal("preLine unexpectedly fatal")
				}
			}
			if fatal := rpc.handleLine([]byte(tc.reqLine)); fatal {
				t.Fatal("reqLine unexpectedly fatal")
			}

			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("synchronous Close() from Codex RequestApproval returned error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("DEADLOCK: synchronous Close() inside Codex %s RequestApproval did not complete within 2s", tc.name)
			}
		})
	}
}

func TestCodexRound39DeclinesSubcommandApprovalID(t *testing.T) {
	// Round-39 Item 1: Codex 0.174.0 zsh exec-bridge subcommand approval
	// callbacks carry a non-null "approvalId" field and MUST be declined
	// fail-closed immediately without prompting the user, while ordinary
	// approvals with omitted or null "approvalId" prompt normally.
	newHandle := func(promptCount *atomic.Int32) *codexSessionHandle {
		sessionCtx, sessionCancel := context.WithCancel(context.Background())
		t.Cleanup(sessionCancel)
		return &codexSessionHandle{
			sessionID:            "sess_r39_appr_id",
			threadID:             "thr_r39_appr_id",
			activeTurnID:         "rt_r39_appr_id",
			activePublicTurnID:   "pub_r39_appr_id",
			activeTurnGen:        1,
			sessionCtx:           sessionCtx,
			sessionCancel:        sessionCancel,
			redactor:             newSecretRedactor(),
			approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
			canceledTurns:        make(map[string]bool),
			interrupts:           make(map[string]*codexInterruptState),
			turnTerminalEmitted:  make(map[[32]byte]struct{}),
			streamedMessageItems: make(map[[32]byte]struct{}),
			outboundSem:          make(chan struct{}, 1),
			callbacks: CallbackFuncs{
				RequestApprovalFunc: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
					promptCount.Add(1)
					return ApprovalDecision{Decision: ApprovalApprove}, nil
				},
			},
		}
	}

	cases := []struct {
		name         string
		params       string
		wantDecision string
		wantPrompts  int32
	}{
		{
			name:         "non_null_approvalId_declined_without_prompt",
			params:       `{"threadId":"thr_r39_appr_id","turnId":"rt_r39_appr_id","itemId":"cmd_1","command":"git status","cwd":"/tmp","approvalId":"subcmd_appr_1"}`,
			wantDecision: "decline",
			wantPrompts:  0,
		},
		{
			name:         "wrong_case_ApprovalId_declined_without_prompt",
			params:       `{"threadId":"thr_r39_appr_id","turnId":"rt_r39_appr_id","itemId":"cmd_2","command":"git status","cwd":"/tmp","ApprovalId":"subcmd_appr_2"}`,
			wantDecision: "decline",
			wantPrompts:  0,
		},
		{
			name:         "null_approvalId_prompts_normally",
			params:       `{"threadId":"thr_r39_appr_id","turnId":"rt_r39_appr_id","itemId":"cmd_3","command":"git status","cwd":"/tmp","approvalId":null}`,
			wantDecision: "accept",
			wantPrompts:  1,
		},
		{
			name:         "omitted_approvalId_prompts_normally",
			params:       `{"threadId":"thr_r39_appr_id","turnId":"rt_r39_appr_id","itemId":"cmd_4","command":"git status","cwd":"/tmp"}`,
			wantDecision: "accept",
			wantPrompts:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var prompts atomic.Int32
			h := newHandle(&prompts)
			res, rpcErr := h.handleServerRequest(context.Background(), "item/commandExecution/requestApproval", json.RawMessage(tc.params))
			if rpcErr != nil {
				t.Fatalf("unexpected rpcErr: %+v", rpcErr)
			}
			m, ok := res.(map[string]any)
			if !ok || m["decision"] != tc.wantDecision {
				t.Fatalf("decision = %#v, want %q", res, tc.wantDecision)
			}
			if got := prompts.Load(); got != tc.wantPrompts {
				t.Fatalf("RequestApproval calls = %d, want %d", got, tc.wantPrompts)
			}
		})
	}
}

// TestCodexHelperProcess is a deterministic stdio fake `codex app-server --stdio`
// subprocess executed via os.Args[0] during Codex adapter tests.
func TestCodexHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CODEX_HELPER") != "1" {
		return
	}
	os.Exit(runCodexHelperMain())
}

func runCodexHelperMain() int {
	// Extract args after "--".
	var appArgs []string
	for i, a := range os.Args {
		if a == "--" {
			appArgs = os.Args[i+1:]
			break
		}
	}

	expectMCP := os.Getenv("CODEX_EXPECT_MCP") == "1"
	expectToken := os.Getenv("CODEX_EXPECT_TOKEN")

	// Verify base flags and secret isolation in os.Args & os.Environ.
	if len(appArgs) < 2 || appArgs[0] != "app-server" || appArgs[1] != "--stdio" {
		fmt.Fprintf(os.Stderr, "expected app-server --stdio, got %v\n", appArgs)
		return 10
	}
	joinedArgs := strings.Join(appArgs, " ")
	if expectToken != "" && strings.Contains(joinedArgs, expectToken) {
		fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: personal token found in argv!\n")
		return 11
	}
	if !strings.Contains(joinedArgs, "features.hooks=false") {
		fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: missing -c features.hooks=false in %v\n", appArgs)
		return 19
	}
	if !strings.Contains(joinedArgs, "notify=[]") {
		fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: missing -c notify=[] in %v\n", appArgs)
		return 20
	}
	var expectedMCPServerName string
	if expectMCP {
		if strings.Contains(joinedArgs, "mcp_servers.controlhub.") {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: static mcp_servers.controlhub.* key used instead of isolated per-session key: %v\n", appArgs)
			return 12
		}
		// Standard CONTROLHUB_PERSONAL_TOKEN / CONTROLHUB_MCP_URL MUST NOT be in Codex's process env.
		if os.Getenv("CONTROLHUB_PERSONAL_TOKEN") != "" || os.Getenv("CONTROLHUB_MCP_URL") != "" {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: standard CONTROLHUB_PERSONAL_TOKEN/CONTROLHUB_MCP_URL leaked into codex child env\n")
			return 13
		}
		// Locate per-session isolated server key: mcp_servers.controlhub_bridge_<24hex>.command=...
		var suffix string
		for _, a := range appArgs {
			if strings.HasPrefix(a, "mcp_servers.controlhub_bridge_") && strings.Contains(a, ".command=") {
				rest := strings.TrimPrefix(a, "mcp_servers.controlhub_bridge_")
				if idx := strings.Index(rest, ".command="); idx == 24 {
					suffix = rest[:idx]
					break
				}
			}
		}
		if suffix == "" {
			fmt.Fprintf(os.Stderr, "missing per-session mcp_servers.controlhub_bridge_<24hex>.command= in %v\n", appArgs)
			return 12
		}
		srvName := "controlhub_bridge_" + suffix
		expectedMCPServerName = srvName
		tokenEnv := "CONTROLHUB_BRIDGE_TOKEN_" + suffix
		urlEnv := "CONTROLHUB_BRIDGE_SECRET_URL_" + suffix
		if strings.Contains(joinedArgs, "shell_environment_policy.exclude") {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: unexpected shell_environment_policy.exclude overwriting operator config in %v\n", appArgs)
			return 16
		}
		if !strings.Contains(joinedArgs, "shell_environment_policy.ignore_default_excludes=false") {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: missing shell_environment_policy.ignore_default_excludes=false in %v\n", appArgs)
			return 16
		}
		wantEnvVars := fmt.Sprintf(`mcp_servers.%s.env_vars=["%s","%s"]`, srvName, tokenEnv, urlEnv)
		if !strings.Contains(joinedArgs, wantEnvVars) ||
			!strings.Contains(joinedArgs, fmt.Sprintf("mcp_servers.%s.required=true", srvName)) ||
			!strings.Contains(joinedArgs, "--token-env="+tokenEnv) ||
			!strings.Contains(joinedArgs, "--url-env="+urlEnv) {
			fmt.Fprintf(os.Stderr, "missing expected isolated mcp_servers.%s.* flags in %v\n", srvName, appArgs)
			return 12
		}
		if wantTools := os.Getenv("CODEX_EXPECT_ALLOWED_TOOLS"); wantTools != "" && !strings.Contains(joinedArgs, "--allowed-tools="+wantTools) {
			fmt.Fprintf(os.Stderr, "missing --allowed-tools=%s in codex mcp args: %v\n", wantTools, appArgs)
			return 17
		}
		if os.Getenv(urlEnv) != "https://controlhub.internal" || os.Getenv(tokenEnv) != expectToken {
			fmt.Fprintf(os.Stderr, "missing expected per-session MCP env vars (%s, %s) in child env\n", urlEnv, tokenEnv)
			return 13
		}
	} else {
		if strings.Contains(joinedArgs, "shell_environment_policy") {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: unexpected shell_environment_policy flag when MCP disabled in %v\n", appArgs)
			return 16
		}
		if strings.Contains(joinedArgs, "mcp_servers.controlhub") {
			fmt.Fprintf(os.Stderr, "unexpected mcp_servers.controlhub* flag when MCP disabled: %v\n", appArgs)
			return 14
		}
		if os.Getenv("CONTROLHUB_PERSONAL_TOKEN") != "" || os.Getenv("CONTROLHUB_MCP_URL") != "" {
			fmt.Fprintf(os.Stderr, "CONTROLHUB_MCP_* env vars should be stripped when MCP disabled\n")
			return 15
		}
	}
	for _, forbidden := range []string{"DATABASE_DSN", "PGPASSWORD", "CONTROLHUB_JWT_SECRET", "AWS_SECRET_ACCESS_KEY"} {
		if os.Getenv(forbidden) != "" {
			fmt.Fprintf(os.Stderr, "SECURITY VIOLATION: host secret %s leaked into codex child env\n", forbidden)
			return 18
		}
	}

	var writeMu sync.Mutex
	sendRaw := func(v any) {
		b, _ := json.Marshal(v)
		b = append(b, '\n')
		writeMu.Lock()
		_, _ = os.Stdout.Write(b)
		writeMu.Unlock()
	}

	var respMu sync.Mutex
	serverRespCh := make(map[string]chan rpcWireMessage)
	registerServerReq := func(id string) chan rpcWireMessage {
		ch := make(chan rpcWireMessage, 1)
		respMu.Lock()
		serverRespCh[id] = ch
		respMu.Unlock()
		return ch
	}

	interruptCh := make(chan string, 4)

	br := bufio.NewReaderSize(os.Stdin, 256*1024)
	turnCounter := 0
	initializedDone := false
	threadID := "thr_codex_test_1"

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

		// Outgoing messages from our bridge MUST always include jsonrpc: "2.0".
		if string(bytes.TrimSpace(msg.JSONRPC)) != `"2.0"` {
			fmt.Fprintf(os.Stderr, "client omitted or wrong jsonrpc version: %s\n", string(msg.JSONRPC))
			return 21
		}

		// Response to a server->client request.
		if msg.Method == "" && hasRPCID(msg.ID) {
			key, _ := canonicalRPCID(msg.ID)
			respMu.Lock()
			ch, ok := serverRespCh[key]
			delete(serverRespCh, key)
			respMu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			// Intentionally OMIT "jsonrpc" to verify Codex app-server compatibility!
			initResult := map[string]any{
				"userAgent":      "codex-fake/0.174.0",
				"codexHome":      "/tmp/codex-fake",
				"platformFamily": "unix",
				"platformOs":     "darwin",
			}
			if os.Getenv("CODEX_BAD_INIT") == "1" {
				delete(initResult, "platformOs")
			}
			sendRaw(map[string]any{
				"id":     msg.ID,
				"result": initResult,
			})

		case "initialized":
			initializedDone = true

		case "thread/start":
			if !initializedDone {
				fmt.Fprintf(os.Stderr, "thread/start called before initialized notification\n")
				return 22
			}
			var p struct {
				Cwd                   string `json:"cwd"`
				Sandbox               string `json:"sandbox"`
				ApprovalPolicy        string `json:"approvalPolicy"`
				ApprovalsReviewer     string `json:"approvalsReviewer"`
				Ephemeral             bool   `json:"ephemeral"`
				DeveloperInstructions string `json:"developerInstructions"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if p.Sandbox != "read-only" || p.ApprovalPolicy != "on-request" || p.ApprovalsReviewer != "user" || !p.Ephemeral || p.Cwd == "" || p.DeveloperInstructions == "" {
				fmt.Fprintf(os.Stderr, "invalid thread/start params: %+v\n", p)
				return 23
			}
			if expectedMCPServerName != "" {
				if !strings.Contains(p.DeveloperInstructions, "'"+expectedMCPServerName+"'") || strings.Contains(p.DeveloperInstructions, "'controlhub'") {
					fmt.Fprintf(os.Stderr, "thread/start developerInstructions did not reference isolated MCP server %q: %s\n", expectedMCPServerName, p.DeveloperInstructions)
					return 24
				}
			}
			reviewer := "user"
			if os.Getenv("CODEX_BAD_REVIEWER") == "1" {
				reviewer = "guardian_subagent"
			}
			policy := "on-request"
			if os.Getenv("CODEX_BAD_POLICY") == "1" {
				policy = "never"
			}
			sandboxType := "readOnly"
			if os.Getenv("CODEX_BAD_SANDBOX_TYPE") == "1" {
				sandboxType = "dangerFullAccess"
			}
			sandboxObj := map[string]any{
				"type": sandboxType,
			}
			switch os.Getenv("CODEX_BAD_SANDBOX_NET") {
			case "1":
				sandboxObj["networkAccess"] = true
			case "missing":
				// Omit networkAccess to test fail-closed validation.
			default:
				sandboxObj["networkAccess"] = false
			}
			threadObj := map[string]any{"id": threadID}
			switch os.Getenv("CODEX_BAD_EPHEMERAL") {
			case "false":
				threadObj["ephemeral"] = false
			case "missing":
				// Omit ephemeral to test fail-closed validation.
			default:
				threadObj["ephemeral"] = true
			}
			respCwd := p.Cwd
			if os.Getenv("CODEX_BAD_CWD") == "1" {
				respCwd = os.TempDir()
			}
			if rawMode := os.Getenv("CODEX_BAD_THREAD_RAW"); rawMode != "" {
				cwdJSON, _ := json.Marshal(respCwd)
				var rawLine string
				switch rawMode {
				case "ephemeral_case":
					rawLine = fmt.Sprintf(`{"id":%s,"result":{"thread":{"id":%q,"Ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":false},"cwd":%s}}`, string(msg.ID), threadID, string(cwdJSON))
				case "ephemeral_dup":
					rawLine = fmt.Sprintf(`{"id":%s,"result":{"thread":{"id":%q,"ephemeral":false,"ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":false},"cwd":%s}}`, string(msg.ID), threadID, string(cwdJSON))
				case "net_case":
					rawLine = fmt.Sprintf(`{"id":%s,"result":{"thread":{"id":%q,"ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","NetworkAccess":false},"cwd":%s}}`, string(msg.ID), threadID, string(cwdJSON))
				case "net_dup":
					rawLine = fmt.Sprintf(`{"id":%s,"result":{"thread":{"id":%q,"ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":true,"networkAccess":false},"cwd":%s}}`, string(msg.ID), threadID, string(cwdJSON))
				}
				if rawLine != "" {
					writeMu.Lock()
					_, _ = os.Stdout.WriteString(rawLine + "\n")
					writeMu.Unlock()
					continue
				}
			}
			// Omitted "jsonrpc" again, populated with full ThreadStartResponse schema fields.
			sendRaw(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"thread":            threadObj,
					"model":             "gpt-5.3-codex",
					"modelProvider":     "openai",
					"reasoningEffort":   "medium",
					"approvalsReviewer": reviewer,
					"approvalPolicy":    policy,
					"sandbox":           sandboxObj,
					"cwd":               respCwd,
				},
			})

		case "turn/interrupt":
			var p struct {
				ThreadID string `json:"threadId"`
				TurnID   string `json:"turnId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if logPath := os.Getenv("CODEX_INTERRUPT_LOG"); logPath != "" {
				if f, fErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); fErr == nil {
					_, _ = fmt.Fprintln(f, p.TurnID)
					_ = f.Close()
				}
			}
			if slowMS := os.Getenv("CODEX_SLOW_INTERRUPT_MS"); slowMS != "" {
				var ms int
				if _, _ = fmt.Sscanf(slowMS, "%d", &ms); ms > 0 {
					time.Sleep(time.Duration(ms) * time.Millisecond)
				}
			}
			sendRaw(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{},
			})
			select {
			case interruptCh <- p.TurnID:
			default:
			}

		case "turn/start":
			turnCounter++
			turnID := fmt.Sprintf("codex_turn_%d", turnCounter)
			var p struct {
				ThreadID string `json:"threadId"`
				Input    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"input"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			promptText := ""
			if len(p.Input) > 0 {
				promptText = p.Input[0].Text
			}

			if strings.Contains(promptText, "reject-turn-start") {
				sendRaw(map[string]any{
					"id": msg.ID,
					"error": map[string]any{
						"code":    -32001,
						"message": "turn busy",
					},
				})
				continue
			}

			if strings.Contains(promptText, "sync-unusable-reply") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": ""}},
				})
				continue
			}

			if strings.Contains(promptText, "malformed-error-reply") {
				// Violates JSON-RPC 2.0 section 5.1 (missing integer code & string message).
				sendRaw(map[string]any{
					"id":    msg.ID,
					"error": map[string]any{},
				})
				continue
			}

			if strings.Contains(promptText, "case-variant-turn-id") {
				writeMu.Lock()
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"Turn":{"id":"%s"}}}`+"\n", string(msg.ID), turnID)
				writeMu.Unlock()
				continue
			}

			if strings.Contains(promptText, "duplicate-turn-id") {
				writeMu.Lock()
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"turn":{"id":"%s","id":"dup"}}}`+"\n", string(msg.ID), turnID)
				writeMu.Unlock()
				continue
			}

			if strings.Contains(promptText, "silent-turn-start") {
				// Deliberately never reply to turn/start so codexTurnStartTimeout fires.
				continue
			}

			if strings.Contains(promptText, "pre-ack-malformed-error-then-complete") {
				// Send a malformed "error" notification followed by a valid turn/completed BEFORE replying!
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "error", "params": map[string]any{"threadId": threadID, "turnId": turnID, "willRetry": "not-a-bool"}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed"}}})
				time.Sleep(25 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "pre-ack-malformed-completed") {
				// Send a malformed turn/completed (non-string status) BEFORE replying!
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": 123}}})
				time.Sleep(25 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "live-completed-missing-turn-id") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				go func() {
					time.Sleep(15 * time.Millisecond)
					// Missing turn.id on turn/completed while turn is active!
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"status": "completed"}}})
				}()
				continue
			}

			if strings.Contains(promptText, "pre-ack-valid-then-malformed-id") {
				// Emit valid turn/completed FIRST, then a malformed-ID turn/completed
				// while turn/start is still in flight; FIFO order must complete cleanly!
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed"}}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"status": "completed"}}})
				time.Sleep(25 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "live-duplicate-id-completed") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				go func(tid string) {
					time.Sleep(15 * time.Millisecond)
					// Duplicate "id" keys in turn/completed: strict extractor MUST flag unreadable!
					writeMu.Lock()
					_, _ = fmt.Fprintf(os.Stdout, `{"method":"turn/completed","params":{"threadId":"%s","turn":{"id":"%s","id":"other_turn","status":"completed"}}}`+"\n", threadID, tid)
					writeMu.Unlock()
				}(turnID)
				continue
			}

			if strings.Contains(promptText, "pre-ack-slow-complete") {
				// Emit turn/started + valid turn/completed before replying after 90ms
				// so CancelTurn arrives mid-start and turn is already done when completeStart runs.
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed"}}})
				time.Sleep(90 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "pre-ack-byte-overflow") {
				// Send only 3 frames (~300 bytes each = ~900 bytes > 512 byte test cap,
				// well under the 256 frame count limit).
				for i := 0; i < 3; i++ {
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "mbytes", "delta": strings.Repeat("B", 250)}})
				}
				time.Sleep(150 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "live-dup-thread-id-completed") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				go func(tid string) {
					time.Sleep(15 * time.Millisecond)
					// Duplicate threadId with second value foreign: MUST NOT discard as foreign!
					writeMu.Lock()
					_, _ = fmt.Fprintf(os.Stdout, `{"method":"turn/completed","params":{"threadId":"%s","threadId":"foreign_thr","turn":{"id":"%s","status":"completed"}}}`+"\n", threadID, tid)
					writeMu.Unlock()
				}(turnID)
				continue
			}

			if strings.Contains(promptText, "invalid-jsonrpc-immediate-exit") {
				sendRaw(map[string]any{
					"jsonrpc": "1.0",
					"id":      msg.ID,
					"result":  map[string]any{"turn": map[string]any{"id": turnID}},
				})
				return 0
			}

			if strings.Contains(promptText, "live-wrong-case-thread-id-completed") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				go func(tid string) {
					time.Sleep(15 * time.Millisecond)
					// Wrong-case ThreadId with foreign value: MUST NOT discard as foreign!
					writeMu.Lock()
					_, _ = fmt.Fprintf(os.Stdout, `{"method":"turn/completed","params":{"ThreadId":"foreign_thr","turn":{"id":"%s","status":"completed"}}}`+"\n", tid)
					writeMu.Unlock()
				}(turnID)
				continue
			}

			if strings.Contains(promptText, "require-initial-context") {
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					if !strings.Contains(promptText, "query_error") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "missing initial context"}}}})
						return
					}
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "completed"}}})
				}(turnID)
				continue
			}

			if strings.Contains(promptText, "pre-ack-overflow") {
				// Emit more pre-ack notifications than maxCodexPreAckBuffered before replying.
				for i := 0; i < 6; i++ {
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "movf", "delta": fmt.Sprintf("OVF_%d ", i)}})
				}
				time.Sleep(150 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "slow-pre-ack-disconnect") {
				// Emit multiple matching pre-ack notifications + terminal turn/completed,
				// then reply to turn/start AFTER the caller has disconnected!
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "md1", "delta": "DET_PREACK_1"}})
				sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "md1", "delta": "DET_PREACK_2"}})
				sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "completed"}}})
				time.Sleep(90 * time.Millisecond)
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": turnID}},
				})
				continue
			}

			if strings.Contains(promptText, "slow-unusable-reply") {
				time.Sleep(100 * time.Millisecond)
				// Unusable reply (empty turn.id) after caller disconnects!
				sendRaw(map[string]any{
					"id":     msg.ID,
					"result": map[string]any{"turn": map[string]any{"id": ""}},
				})
				continue
			}

			if strings.Contains(promptText, "pre-ack-buffer") {
				// Emit a stale prior-turn notification AND pre-ack notifications for
				// turnID BEFORE sending the turn/start JSON-RPC response!
				sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": "codex_turn_stale_old", "itemId": "ms", "delta": "STALE_PREACK_LEAK"}})
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "mp1", "delta": "PREACK_CHUNK_1"}})
				time.Sleep(25 * time.Millisecond)
				sendRaw(map[string]any{
					"id": msg.ID,
					"result": map[string]any{
						"turn": map[string]any{"id": turnID},
					},
				})
				go func(tid string) {
					time.Sleep(20 * time.Millisecond)
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "mp1", "delta": "LIVE_CHUNK_2"}})
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "completed"}}})
				}(turnID)
				continue
			}

			if strings.Contains(promptText, "slow-turn-start") {
				if readyFile := os.Getenv("CODEX_TURN_START_READY_FILE"); readyFile != "" {
					_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
					if releaseFile := os.Getenv("CODEX_TURN_START_RELEASE_FILE"); releaseFile != "" {
						deadline := time.Now().Add(5 * time.Second)
						for time.Now().Before(deadline) {
							if _, err := os.Stat(releaseFile); err == nil {
								break
							}
							time.Sleep(5 * time.Millisecond)
						}
					}
				} else {
					// Delay replying to turn/start so CancelTurn arrives while turn/start is in flight.
					time.Sleep(100 * time.Millisecond)
				}
			}

			// Reply to turn/start first (omitting "jsonrpc").
			sendRaw(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"turn": map[string]any{"id": turnID},
				},
			})

			switch {
			case strings.Contains(promptText, "slow-turn-start"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					intTurn := <-interruptCh
					if intTurn != tid {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed"}}})
						return
					}
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "interrupted"}}})
				}(turnID)

			case strings.Contains(promptText, "stream-full"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					sendRaw(map[string]any{"method": "item/reasoning/summaryTextDelta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "r1", "summaryIndex": 0, "delta": "Plan step 1. "}})
					sendRaw(map[string]any{"method": "item/reasoning/textDelta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "r1", "contentIndex": 0, "delta": "Deep thought."}})
					sendRaw(map[string]any{"method": "item/started", "params": map[string]any{"threadId": threadID, "turnId": tid, "startedAtMs": 1, "item": map[string]any{"id": "mcp1", "type": "mcpToolCall", "server": "controlhub", "tool": "describe_table", "status": "inProgress"}}})
					sendRaw(map[string]any{"method": "item/mcpToolCall/progress", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "mcp1", "message": "loading schema with token " + expectToken}})
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 2, "item": map[string]any{"id": "mcp1", "type": "mcpToolCall", "server": "controlhub", "tool": "describe_table", "status": "completed"}}})
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 2, "item": map[string]any{"id": "mcp_err1", "type": "mcpToolCall", "server": "controlhub", "tool": "describe_table", "status": "failed", "error": map[string]any{"message": "sensitive internal backend trace " + expectToken}}}})
					sendRaw(map[string]any{"method": "item/started", "params": map[string]any{"threadId": threadID, "turnId": tid, "startedAtMs": 3, "item": map[string]any{"id": "cmd1", "type": "commandExecution", "command": "ls /missing", "status": "inProgress"}}})
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 4, "item": map[string]any{"id": "cmd1", "type": "commandExecution", "command": "ls /missing", "status": "failed", "exitCode": 2}}})
					// Streamed message including 256 KiB delta (exceeds bufio.Scanner 64 KiB cap!).
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "m1", "delta": "Hello "}})
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "m1", "delta": strings.Repeat("Q", 256*1024)}})
					// Completed for already-streamed message must NOT duplicate!
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 5, "item": map[string]any{"id": "m1", "type": "agentMessage", "text": "Hello DUPLICATE"}}})
					// Non-streaming agentMessage item -> fallback delta.
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 6, "item": map[string]any{"id": "m2", "type": "agentMessage", "text": "Fallback summary."}}})
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "completed"}}})
				}(turnID)

			case strings.Contains(promptText, "approvals"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})

					callClient := func(id string, jsonrpcVer, method string, params any) rpcWireMessage {
						ch := registerServerReq("s:" + id)
						req := map[string]any{
							"id":     id,
							"method": method,
							"params": params,
						}
						if jsonrpcVer != "" {
							req["jsonrpc"] = jsonrpcVer
						}
						sendRaw(req)
						return <-ch
					}

					checkDecision := func(resp rpcWireMessage, want string) bool {
						var r struct {
							Decision string `json:"decision"`
						}
						_ = json.Unmarshal(resp.Result, &r)
						return r.Decision == want
					}

					// 1. Command approve -> accept
					if !checkDecision(callClient("a1", "", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i1", "kind": "command", "command": "echo hi", "cwd": "/tmp", "startedAtMs": 1700000001}), "accept") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "a1 mismatch"}}}})
						return
					}
					// 2. Command decline -> decline
					if !checkDecision(callClient("a2", "2.0", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i2", "kind": "command", "command": "rm -rf /", "cwd": "/tmp", "startedAtMs": 1700000002}), "decline") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "a2 mismatch"}}}})
						return
					}
					// 3. Command timeout -> decline (fail closed)
					if !checkDecision(callClient("a3", "", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i3", "kind": "command", "command": "sleep 9", "cwd": "/tmp", "startedAtMs": 1700000003}), "decline") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "a3 mismatch"}}}})
						return
					}
					// 4. File change approve -> emit correlated item/started first, then accept
					sendRaw(map[string]any{
						"method": "item/started",
						"params": map[string]any{
							"threadId": threadID,
							"turnId":   tid,
							"item": map[string]any{
								"id":     "i4",
								"type":   "fileChange",
								"status": "inProgress",
								"changes": []map[string]any{
									{
										"path": "README.md",
										"kind": map[string]any{"type": "update"},
										"diff": "@@ -1 +1 @@\n-old\n+new\n",
									},
								},
							},
						},
					})
					if !checkDecision(callClient("a4", "", "item/fileChange/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i4", "reason": "patch file"}), "accept") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "a4 mismatch"}}}})
						return
					}
					// 4a. Uncorrelated fileChange approval (no item/started) MUST auto-decline fail-closed without prompting UI!
					if !checkDecision(callClient("a4_uncorr", "", "item/fileChange/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i4_missing", "reason": "blind write"}), "decline") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "uncorrelated fileChange was not auto-declined"}}}})
						return
					}
					// 4b. Unsafe command variants (non-command kind, networkApprovalContext, mismatched threadId/turnId) MUST auto-decline WITHOUT prompting UI!
					if !checkDecision(callClient("a4_kind", "", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i4k", "kind": "subcommand", "command": "curl evil", "cwd": "/tmp"}), "decline") ||
						!checkDecision(callClient("a4_net", "", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i4n", "kind": "command", "command": "curl evil", "cwd": "/tmp", "networkApprovalContext": map[string]any{"host": "evil.example"}}), "decline") ||
						!checkDecision(callClient("a4_thr", "", "item/commandExecution/requestApproval", map[string]any{"threadId": "wrong_thread", "turnId": tid, "itemId": "i4t", "command": "echo bad", "cwd": "/tmp"}), "decline") ||
						!checkDecision(callClient("a4_trn", "", "item/commandExecution/requestApproval", map[string]any{"threadId": threadID, "turnId": "wrong_turn", "itemId": "i4u", "command": "echo bad", "cwd": "/tmp"}), "decline") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "unsafe command variant was not auto-declined"}}}})
						return
					}
					// 5. Permissions escalation -> MUST be auto-denied with {"permissions":{}}
					permResp := callClient("a5", "", "item/permissions/requestApproval", map[string]any{"threadId": threadID, "turnId": tid, "itemId": "i5", "cwd": "/", "permissions": map[string]any{"network": map[string]any{"enabled": true}}})
					var permObj struct {
						Permissions map[string]any `json:"permissions"`
					}
					if err := json.Unmarshal(permResp.Result, &permObj); err != nil || permObj.Permissions == nil || len(permObj.Permissions) != 0 {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "permissions not denied"}}}})
						return
					}
					// 6. Legacy approvals -> denied
					if !checkDecision(callClient("a6", "", "execCommandApproval", map[string]any{}), "denied") ||
						!checkDecision(callClient("a7", "", "applyPatchApproval", map[string]any{}), "denied") {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "legacy not denied"}}}})
						return
					}
					// 7. Unknown server request -> -32601
					unkResp := callClient("a8", "2.0", "item/tool/call", map[string]any{})
					if unkResp.Error == nil || unkResp.Error.Code != -32601 {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "unknown request did not return -32601"}}}})
						return
					}
					// 8. Unsupported jsonrpc "1.0" request -> -32600
					badVerResp := callClient("a9", "1.0", "item/tool/call", map[string]any{})
					if badVerResp.Error == nil || badVerResp.Error.Code != -32600 {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "bad jsonrpc version did not return -32600"}}}})
						return
					}

					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "completed"}}})
				}(turnID)

			case strings.Contains(promptText, "cancel-while-approval"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					ch := registerServerReq("s:cancel_appr")
					sendRaw(map[string]any{
						"id":     "cancel_appr",
						"method": "item/commandExecution/requestApproval",
						"params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "ic1", "command": "long-cmd", "cwd": "/tmp"},
					})
					apprResp := <-ch
					intTurn := <-interruptCh
					var r struct {
						Decision string `json:"decision"`
					}
					_ = json.Unmarshal(apprResp.Result, &r)
					if r.Decision != "cancel" || intTurn != tid {
						sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "failed", "error": map[string]any{"message": "cancel mismatch"}}}})
						return
					}
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "interrupted"}}})
				}(turnID)

			case strings.Contains(promptText, "error-fatal"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					sendRaw(map[string]any{"method": "error", "params": map[string]any{"threadId": threadID, "turnId": tid, "willRetry": true, "error": map[string]any{"message": "transient retry"}}})
					sendRaw(map[string]any{"method": "error", "params": map[string]any{"threadId": threadID, "turnId": tid, "willRetry": false, "error": map[string]any{"message": "boom with " + expectToken, "codexErrorInfo": "contextWindowExceeded"}}})
				}(turnID)

			case strings.Contains(promptText, "crash"):
				sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID}}})
				fmt.Fprintf(os.Stderr, "fatal crash exposing %s\n", expectToken)
				return 42

			case strings.Contains(promptText, "e2e-approval"):
				go func(tid string) {
					sendRaw(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid}}})
					sendRaw(map[string]any{"method": "item/started", "params": map[string]any{"threadId": threadID, "turnId": tid, "startedAtMs": 1, "item": map[string]any{"id": "t1", "type": "mcpToolCall", "server": "controlhub", "tool": "list_targets", "status": "inProgress"}}})
					sendRaw(map[string]any{"method": "item/mcpToolCall/progress", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "t1", "message": "fetching targets"}})
					ch := registerServerReq("s:e2e_cmd")
					sendRaw(map[string]any{
						"id":     "e2e_cmd",
						"method": "item/commandExecution/requestApproval",
						"params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "cmd_e2e", "command": "git status", "cwd": "/tmp"},
					})
					resp := <-ch
					var r struct {
						Decision string `json:"decision"`
					}
					_ = json.Unmarshal(resp.Result, &r)
					sendRaw(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": threadID, "turnId": tid, "completedAtMs": 2, "item": map[string]any{"id": "t1", "type": "mcpToolCall", "server": "controlhub", "tool": "list_targets", "status": "completed"}}})
					sendRaw(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": tid, "itemId": "m_e2e", "delta": "Decision=" + r.Decision + "\n```sql\nSELECT 1;\n```"}})
					sendRaw(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": tid, "status": "completed"}}})
				}(turnID)
			}
		}

		if err != nil {
			return 0
		}
	}
}
