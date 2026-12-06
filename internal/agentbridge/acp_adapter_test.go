package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperFakeACPAgent(t *testing.T) {
	mode := os.Getenv("GO_WANT_FAKE_ACP")
	if mode == "" {
		return
	}
	defer os.Exit(0)

	dumpPath := os.Getenv("FAKE_ACP_DUMP")
	var initParams, newParams json.RawMessage
	var sawCancel bool

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var msg rpcWireMessage
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			initParams = append(json.RawMessage(nil), msg.Params...)
			ver := 1
			if mode == "bad_version" {
				ver = 99
			}
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%d}}`+"\n", string(msg.ID), ver)

		case "session/new":
			newParams = append(json.RawMessage(nil), msg.Params...)
			if dumpPath != "" {
				payload, _ := json.Marshal(struct {
					Env        []string        `json:"env"`
					InitParams json.RawMessage `json:"initParams"`
					NewParams  json.RawMessage `json:"newParams"`
				}{Env: os.Environ(), InitParams: initParams, NewParams: newParams})
				_ = os.WriteFile(dumpPath, payload, 0o600)
			}
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp_sess_1"}}`+"\n", string(msg.ID))

		case "session/prompt":
			switch mode {
			case "happy":
				// Foreign session update must be ignored.
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other_sess","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"LEAK"}}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_sess_1","update":{"sessionUpdate":"plan","entries":[{"content":"Inspect topology"}]}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_sess_1","update":{"sessionUpdate":"tool_call","toolCallId":"tc_1","name":"traverse_topology","title":"Traverse","kind":"read"}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_sess_1","update":{"sessionUpdate":"tool_call_update","toolCallId":"tc_1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"3 nodes"}}]}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_sess_1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Answer with chmp_acp_"}}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_sess_1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"secret_888 done"}}}}`)
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", string(msg.ID))

			case "permissions":
				// 1. Permission with allow_once & reject_once -> approve defaults to allow_once (raw_allow_1).
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":201,"method":"session/request_permission","params":{"sessionId":"acp_sess_1","toolCall":{"toolCallId":"tc_p1","title":"Edit SQL","kind":"edit","locations":[{"path":"a.sql","line":10}]},"options":[{"optionId":"raw_always","name":"Allow always","kind":"allow_always"},{"optionId":"raw_allow_1","name":"Allow once","kind":"allow_once"},{"optionId":"raw_reject_1","name":"Reject once","kind":"reject_once"}]}}`)
				if !sc.Scan() {
					return
				}
				r1 := sc.Text()

				// 2. Permission with ONLY reject_always + allow_once -> decline MUST NOT escalate to reject_always, must return cancelled!
				_, _ = fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":202,"method":"session/request_permission","params":{"sessionId":"acp_sess_1","toolCall":{"toolCallId":"tc_p2","title":"Run tool"},"options":[{"optionId":"raw_allow","name":"Allow once","kind":"allow_once"},{"optionId":"raw_reject_always","name":"Never allow","kind":"reject_always"}]}}`)
				if !sc.Scan() {
					return
				}
				r2 := sc.Text()

				if repPath := os.Getenv("FAKE_ACP_REPLIES"); repPath != "" {
					_ = os.WriteFile(repPath, []byte(r1+"\n"+r2), 0o600)
				}
				_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", string(msg.ID))

			case "cancel":
				// Wait for session/cancel notification then finish cancelled.
				promptID := string(msg.ID)
				for sc.Scan() {
					var inner rpcWireMessage
					if json.Unmarshal(sc.Bytes(), &inner) == nil && inner.Method == "session/cancel" {
						sawCancel = true
						break
					}
				}
				if sawCancel {
					_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}`+"\n", promptID)
				}

			case "crash":
				time.Sleep(30 * time.Millisecond)
				os.Exit(13)
			}
		}
	}
}

func newFakeACPRuntime(t *testing.T, mode string, allowUnsandboxed bool, extraEnv ...string) *ACPAdapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return NewACPRuntime(ACPRuntimeConfig{
		Command:          exe,
		Args:             []string{"-test.run=^TestHelperFakeACPAgent$"},
		ExtraEnv:         append([]string{"GO_WANT_FAKE_ACP=" + mode}, extraEnv...),
		AllowUnsandboxed: allowUnsandboxed,
	})
}

func TestACPAdapterRequiresUnsandboxedOptInAndStrictHandshake(t *testing.T) {
	wsDir := canonicalTempDir(t)

	// Without --acp-allow-unsandboxed, ACP reports unavailable and fails closed.
	rtLocked := newFakeACPRuntime(t, "happy", false)
	if avail, reason := rtLocked.Available(); avail || !strings.Contains(reason, "--acp-allow-unsandboxed") {
		t.Fatalf("expected unavailable without opt-in, got (%v, %q)", avail, reason)
	}
	if _, err := rtLocked.StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_locked", WorkspaceDir: wsDir, Action: ActionTopologyQA,
	}, CallbackFuncs{}); !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("expected ErrAdapterUnavailable, got %v", err)
	}

	// Unsupported protocolVersion rejected.
	if _, err := newFakeACPRuntime(t, "bad_version", true).StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_badver", WorkspaceDir: wsDir, Action: ActionTopologyQA,
	}, CallbackFuncs{}); err == nil {
		t.Fatal("expected mismatched ACP protocolVersion rejected")
	}
}

func TestACPAdapterHandshakeMCPInjectionAndHappyTurn(t *testing.T) {
	wsDir := canonicalTempDir(t)
	dumpPath := filepath.Join(t.TempDir(), "acp-dump.json")
	const secretTok = "chmp_acp_secret_888"

	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", secretTok)
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws_should_strip")

	rt := newFakeACPRuntime(t, "happy", true, "FAKE_ACP_DUMP="+dumpPath)
	var mu sync.Mutex
	var events []BridgeEvent
	doneCh := make(chan struct{})

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_acp_1",
		WorkspaceDir:          wsDir,
		Action:                ActionTopologyQA,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"topology"}`),
		DeveloperInstructions: DeveloperInstructionsForAction(ActionTopologyQA, true),
		MCPConfig: MCPConfig{
			Command:       "/usr/local/bin/controlhub-mcp",
			URL:           "https://controlhub.internal",
			PersonalToken: secretTok,
		}.WithAllowedTools(MCPToolsForAction(ActionTopologyQA)),
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.Type == EventTurnCompleted {
				close(doneCh)
			}
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	rawDump, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}
	var dump struct {
		Env        []string        `json:"env"`
		InitParams json.RawMessage `json:"initParams"`
		NewParams  json.RawMessage `json:"newParams"`
	}
	if err := json.Unmarshal(rawDump, &dump); err != nil {
		t.Fatal(err)
	}

	// ACP process env must NOT inherit CONTROLHUB_PERSONAL_TOKEN or AWS_SECRET_ACCESS_KEY.
	for _, e := range dump.Env {
		if strings.HasPrefix(e, "CONTROLHUB_PERSONAL_TOKEN=") || strings.HasPrefix(e, "AWS_SECRET_ACCESS_KEY=") {
			t.Fatalf("forbidden env leaked into ACP process: %s", e)
		}
	}
	// clientCapabilities must deny fs and terminal.
	if !strings.Contains(string(dump.InitParams), `"readTextFile":false`) ||
		!strings.Contains(string(dump.InitParams), `"writeTextFile":false`) ||
		!strings.Contains(string(dump.InitParams), `"terminal":false`) {
		t.Fatalf("unexpected ACP initialize clientCapabilities: %s", string(dump.InitParams))
	}
	// session/new mcpServers is a JSON array with NO "type" field and carries --allowed-tools & scoped env.
	if strings.Contains(string(dump.NewParams), `"type":`) ||
		!strings.Contains(string(dump.NewParams), `"mcpServers":[{`) ||
		!strings.Contains(string(dump.NewParams), `--allowed-tools=list_resources,`) ||
		!strings.Contains(string(dump.NewParams), `"CONTROLHUB_PERSONAL_TOKEN"`) {
		t.Fatalf("unexpected ACP session/new params: %s", string(dump.NewParams))
	}

	// Run turn and check ordering, foreign-session filtering, and split-secret redaction.
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_acp_1", Prompt: "blast radius?"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP turn.completed")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) == 0 || events[0].Type != EventTurnStarted {
		t.Fatalf("expected turn.started first, got %+v", events)
	}
	var msg strings.Builder
	var sawToolStarted, sawToolCompleted bool
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), secretTok) || strings.Contains(string(ev.Payload), "LEAK") {
			t.Fatalf("ACP event leaked secret or foreign session data: %s", string(ev.Payload))
		}
		switch ev.Type {
		case EventMessageDelta:
			var dp deltaPayload
			_ = json.Unmarshal(ev.Payload, &dp)
			msg.WriteString(dp.Delta)
		case EventToolStarted:
			sawToolStarted = true
		case EventToolCompleted:
			sawToolCompleted = true
		}
	}
	if !sawToolStarted || !sawToolCompleted {
		t.Fatalf("missing tool lifecycle events: started=%v completed=%v", sawToolStarted, sawToolCompleted)
	}
	if got := msg.String(); got != "Answer with [REDACTED] done" {
		t.Fatalf("redacted ACP message = %q, want %q", got, "Answer with [REDACTED] done")
	}
}

func TestACPAdapterPermissionsCancelAndUnexpectedExit(t *testing.T) {
	wsDir := canonicalTempDir(t)
	repliesPath := filepath.Join(t.TempDir(), "acp-replies.txt")
	rt := newFakeACPRuntime(t, "permissions", true, "FAKE_ACP_REPLIES="+repliesPath)

	callCount := 0
	doneCh := make(chan struct{})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID: "sess_acp_p", WorkspaceDir: wsDir, Action: ActionTopologyQA,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnCompleted {
				close(doneCh)
			}
		},
		RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			callCount++
			if callCount == 1 {
				// Approve without optionId -> selects allow_once (opt-2 -> raw_allow_1), never allow_always.
				if len(req.Options) != 3 || req.Options[0].OptionID != "opt-1" || req.Options[1].OptionID != "opt-2" {
					t.Errorf("expected opaque opt-N IDs, got %+v", req.Options)
				}
				return ApprovalDecision{Decision: ApprovalApprove}, nil
			}
			// Decline when only reject_always is offered -> must NOT escalate, replies cancelled.
			return ApprovalDecision{Decision: ApprovalDecline}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close(context.Background())

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_p", Prompt: "go"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for permissions turn")
	}

	raw, err := os.ReadFile(repliesPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 ACP permission replies, got %d:\n%s", len(lines), string(raw))
	}
	if !strings.Contains(lines[0], `"optionId":"raw_allow_1"`) {
		t.Errorf("first permission reply should select raw_allow_1, got %s", lines[0])
	}
	if !strings.Contains(lines[1], `"outcome":"cancelled"`) {
		t.Errorf("decline without reject_once must reply cancelled, got %s", lines[1])
	}

	// CancelTurn sends session/cancel and resolves stopReason=cancelled.
	cancelDone := make(chan string, 1)
	rtCancel := newFakeACPRuntime(t, "cancel", true)
	hCancel, err := rtCancel.StartSession(context.Background(), SessionStartRequest{
		SessionID: "sess_acp_c", WorkspaceDir: wsDir, Action: ActionTopologyQA,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnCompleted {
				cancelDone <- string(ev.Payload)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hCancel.Close(context.Background())
	tid, err := hCancel.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_cancel", Prompt: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := hCancel.CancelTurn(context.Background(), tid); err != nil {
		t.Fatalf("CancelTurn: %v", err)
	}
	select {
	case payload := <-cancelDone:
		if !strings.Contains(payload, `"stopReason":"cancelled"`) {
			t.Fatalf("expected stopReason=cancelled, got %s", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled ACP turn")
	}

	// Unexpected crash emits turn.failed before OnTransportClosed.
	var order []string
	var orderMu sync.Mutex
	closedCh := make(chan struct{}, 1)
	rtCrash := newFakeACPRuntime(t, "crash", true)
	hCrash, err := rtCrash.StartSession(context.Background(), SessionStartRequest{
		SessionID: "sess_acp_crash", WorkspaceDir: wsDir, Action: ActionTopologyQA,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnFailed {
				orderMu.Lock()
				order = append(order, "turn.failed")
				orderMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hCrash.Close(context.Background())
	hCrash.(transportExitNotifier).OnTransportClosed(func() {
		orderMu.Lock()
		order = append(order, "transport.closed")
		orderMu.Unlock()
		closedCh <- struct{}{}
	})
	if _, err := hCrash.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_crash", Prompt: "boom"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ACP crash teardown")
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	if len(order) != 2 || order[0] != "turn.failed" || order[1] != "transport.closed" {
		t.Fatalf("unexpected crash event order: %v", order)
	}
}
