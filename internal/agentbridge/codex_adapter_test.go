package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperFakeCodexAppServer(t *testing.T) {
	mode := os.Getenv("GO_WANT_FAKE_CODEX")
	if mode == "" {
		return
	}
	defer os.Exit(0)

	for _, arg := range os.Args[1:] {
		if arg == "--version" {
			if ver := os.Getenv("FAKE_CODEX_VERSION"); ver != "" {
				_, _ = fmt.Fprintln(os.Stdout, ver)
			}
			return
		}
	}

	if dumpPath := os.Getenv("FAKE_CODEX_DUMP"); dumpPath != "" {
		payload, _ := json.Marshal(struct {
			Args []string `json:"args"`
			Env  []string `json:"env"`
		}{Args: os.Args[1:], Env: os.Environ()})
		_ = os.WriteFile(dumpPath, payload, 0o600)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var cwd string
	for sc.Scan() {
		var msg rpcWireMessage
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"userAgent":"fake-codex/1","codexHome":"/tmp/codex","platformFamily":"unix","platformOs":"darwin"}}`+"\n", string(msg.ID))
		case "initialized":
		case "thread/start":
			var p struct {
				Cwd       string          `json:"cwd"`
				Ephemeral *bool           `json:"ephemeral"`
				Model     string          `json:"model"`
				Config    json.RawMessage `json:"config"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			cwd = p.Cwd
			if reqDump := os.Getenv("FAKE_CODEX_THREAD_REQ"); reqDump != "" {
				_ = os.WriteFile(reqDump, msg.Params, 0o600)
			}
			switch mode {
			case "bad_sandbox":
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"thread":{"id":"thr_1","ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"workspaceWrite","networkAccess":true},"cwd":%q}}`+"\n", string(msg.ID), cwd)
			case "bad_ephemeral":
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"thread":{"id":"thr_1","ephemeral":false},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":false},"cwd":%q}}`+"\n", string(msg.ID), cwd)
			case "echo_ephemeral":
				eph := true
				if p.Ephemeral != nil {
					eph = *p.Ephemeral
				}
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"thread":{"id":"thr_1","ephemeral":%t},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":false},"cwd":%q}}`+"\n", string(msg.ID), eph, cwd)
			default:
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"thread":{"id":"thr_1","ephemeral":true},"approvalsReviewer":"user","approvalPolicy":"on-request","sandbox":{"type":"readOnly","networkAccess":false},"cwd":%q}}`+"\n", string(msg.ID), cwd)
			}

		case "turn/start":
			if turnDump := os.Getenv("FAKE_CODEX_TURN_REQ"); turnDump != "" {
				_ = os.WriteFile(turnDump, msg.Params, 0o600)
			}
			switch mode {
			case "happy", "echo_ephemeral":
				// Emit turn/started BEFORE turn/start response (tests pre-ack buffering!).
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/started","params":{"threadId":"thr_1","turn":{"id":"ct_1"}}}`)
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"turn":{"id":"ct_1"}}}`+"\n", string(msg.ID))
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/reasoning/summaryTextDelta","params":{"threadId":"thr_1","turnId":"ct_1","delta":"thinking..."}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/started","params":{"threadId":"thr_1","turnId":"ct_1","item":{"id":"tool_1","type":"mcpToolCall","server":"controlhub","tool":"explain_query"}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/mcpToolCall/progress","params":{"threadId":"thr_1","turnId":"ct_1","itemId":"tool_1","message":"running explain"}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/completed","params":{"threadId":"thr_1","turnId":"ct_1","item":{"id":"tool_1","type":"mcpToolCall","server":"controlhub","tool":"explain_query","status":"failed","error":{"message":"raw internal stacktrace"}}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"ct_1","itemId":"m1","delta":"secret=chmp_codex_"}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"ct_1","itemId":"m1","delta":"token_12345 done"}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"ct_1","status":"completed"}}}`)

			case "approvals":
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"turn":{"id":"ct_2"}}}`+"\n", string(msg.ID))
				// 1. Sandbox permission escalation -> must auto-deny {"permissions":{}}.
				_, _ = fmt.Fprintln(os.Stdout, `{"id":101,"method":"item/permissions/requestApproval","params":{"threadId":"thr_1","turnId":"ct_2","itemId":"perm_1"}}`)
				if !sc.Scan() {
					return
				}
				permReply := sc.Text()

				// 2. Legacy v1 approval -> must auto-decline {"decision":"denied"}.
				_, _ = fmt.Fprintln(os.Stdout, `{"id":102,"method":"execCommandApproval","params":{"command":"rm -rf /"}}`)
				if !sc.Scan() {
					return
				}
				legacyReply := sc.Text()

				// 3. Network escalation command variant -> must auto-decline.
				_, _ = fmt.Fprintln(os.Stdout, `{"id":103,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr_1","turnId":"ct_2","command":"curl evil","cwd":`+fmt.Sprintf("%q", cwd)+`,"networkApprovalContext":{"host":"evil"}}}`)
				if !sc.Scan() {
					return
				}
				netReply := sc.Text()

				// 4. Valid fileChange: first without item/started preview (must decline), then with preview (approved).
				_, _ = fmt.Fprintln(os.Stdout, `{"id":104,"method":"item/fileChange/requestApproval","params":{"threadId":"thr_1","turnId":"ct_2","itemId":"fc_missing"}}`)
				if !sc.Scan() {
					return
				}
				missingFCReply := sc.Text()

				_, _ = fmt.Fprintln(os.Stdout, `{"method":"item/started","params":{"threadId":"thr_1","turnId":"ct_2","item":{"id":"fc_1","type":"fileChange","changes":[{"path":"query.sql","kind":{"type":"update"},"diff":"-SELECT *\n+SELECT id"}]}}}`)
				_, _ = fmt.Fprintln(os.Stdout, `{"id":105,"method":"item/fileChange/requestApproval","params":{"threadId":"thr_1","turnId":"ct_2","itemId":"fc_1"}}`)
				if !sc.Scan() {
					return
				}
				fcReply := sc.Text()

				// 5. Valid command execution approval -> approved.
				_, _ = fmt.Fprintln(os.Stdout, `{"id":106,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr_1","turnId":"ct_2","command":"git status","cwd":`+fmt.Sprintf("%q", cwd)+`}}`)
				if !sc.Scan() {
					return
				}
				cmdReply := sc.Text()

				if summaryPath := os.Getenv("FAKE_CODEX_REPLIES"); summaryPath != "" {
					_ = os.WriteFile(summaryPath, []byte(strings.Join([]string{permReply, legacyReply, netReply, missingFCReply, fcReply, cmdReply}, "\n")), 0o600)
				}
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"ct_2","status":"completed"}}}`)

			case "crash_mid_turn":
				_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"turn":{"id":"ct_crash"}}}`+"\n", string(msg.ID))
				_, _ = fmt.Fprintln(os.Stdout, `{"method":"turn/started","params":{"threadId":"thr_1","turn":{"id":"ct_crash"}}}`)
				time.Sleep(30 * time.Millisecond)
				os.Exit(9)
			}

		case "turn/interrupt":
			_, _ = fmt.Fprintf(os.Stdout, `{"id":%s,"result":{}}`+"\n", string(msg.ID))
		}
	}
}

func newFakeCodexRuntime(t *testing.T, mode string, extraEnv ...string) *CodexAppServerAdapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return NewCodexRuntime(CodexRuntimeConfig{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=^TestHelperFakeCodexAppServer$", "--"},
		ExtraEnv:  append([]string{"GO_WANT_FAKE_CODEX=" + mode}, extraEnv...),
	})
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(dir)
}

func TestCodexAdapterSpawnIsolationAndHappyTurn(t *testing.T) {
	wsDir := canonicalTempDir(t)
	dumpPath := filepath.Join(t.TempDir(), "codex-spawn.json")
	const secretTok = "chmp_codex_token_12345"

	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", secretTok)
	t.Setenv("DATABASE_DSN", "mysql://root:pw@localhost/ch")

	rt := newFakeCodexRuntime(t, "happy", "FAKE_CODEX_DUMP="+dumpPath)
	var mu sync.Mutex
	var events []BridgeEvent
	doneCh := make(chan struct{})

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_codex_1",
		WorkspaceDir: wsDir,
		Action:       ActionQueryAssist,
		Context:      json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		MCPConfig: MCPConfig{
			Command:               "/usr/local/bin/controlhub-mcp",
			URL:                   "http://127.0.0.1:8080",
			PersonalToken:         secretTok,
			AllowInsecureLoopback: true,
		}.WithAllowedTools(MCPToolsForAction(ActionQueryAssist)),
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

	// Inspect spawned argv and env for Codex isolation invariants.
	rawDump, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatalf("read spawn dump: %v", err)
	}
	var dump struct {
		Args []string `json:"args"`
		Env  []string `json:"env"`
	}
	if err := json.Unmarshal(rawDump, &dump); err != nil {
		t.Fatal(err)
	}
	joinedArgs := strings.Join(dump.Args, " ")
	for _, want := range []string{
		"app-server --stdio",
		"features.hooks=false",
		"notify=[]",
		"shell_environment_policy.ignore_default_excludes=false",
		"mcp_servers.controlhub_bridge_",
		"--token-env=CONTROLHUB_BRIDGE_TOKEN_",
		"--url-env=CONTROLHUB_BRIDGE_SECRET_URL_",
		"--allow-insecure-loopback",
		"--allowed-tools=list_targets,describe_table,explain_query,get_pg_lock_evidence",
		"required=true",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Errorf("spawn args missing %q:\n%s", want, joinedArgs)
		}
	}
	if strings.Contains(joinedArgs, secretTok) {
		t.Fatalf("spawn args leaked secret token!")
	}

	var sawBridgeTokenEnv, sawBridgeURLEnv bool
	for _, e := range dump.Env {
		if strings.HasPrefix(e, "CONTROLHUB_PERSONAL_TOKEN=") || strings.HasPrefix(e, "DATABASE_DSN=") {
			t.Fatalf("forbidden env leaked to codex: %s", e)
		}
		if strings.HasPrefix(e, "CONTROLHUB_BRIDGE_TOKEN_") && strings.HasSuffix(e, "="+secretTok) {
			sawBridgeTokenEnv = true
		}
		if strings.HasPrefix(e, "CONTROLHUB_BRIDGE_SECRET_URL_") {
			sawBridgeURLEnv = true
		}
	}
	if !sawBridgeTokenEnv || !sawBridgeURLEnv {
		t.Fatalf("missing per-session bridge env vars: token=%v url=%v", sawBridgeTokenEnv, sawBridgeURLEnv)
	}

	// Execute turn and verify pre-ack turn.started, redaction, safe tool failure summary, and completion.
	turnID, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_pub_1", Prompt: "help"})
	if err != nil || turnID != "ct_1" {
		t.Fatalf("StartTurn = (%q, %v)", turnID, err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn.completed")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) == 0 || events[0].Type != EventTurnStarted {
		t.Fatalf("expected pre-ack turn.started first, got %+v", events)
	}
	var msgText strings.Builder
	var sawSafeToolFailure bool
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), secretTok) {
			t.Fatalf("event leaked secret token: %s", string(ev.Payload))
		}
		if ev.Type == EventMessageDelta {
			var dp deltaPayload
			_ = json.Unmarshal(ev.Payload, &dp)
			msgText.WriteString(dp.Delta)
		}
		if ev.Type == EventToolCompleted {
			if strings.Contains(string(ev.Payload), "raw internal stacktrace") {
				t.Fatalf("tool.completed leaked raw runtime error: %s", string(ev.Payload))
			}
			if strings.Contains(string(ev.Payload), "tool call failed") {
				sawSafeToolFailure = true
			}
		}
	}
	if !sawSafeToolFailure {
		t.Fatal("expected fixed safe tool failure summary")
	}
	if got := msgText.String(); got != "secret=[REDACTED] done" {
		t.Fatalf("redacted message = %q, want %q", got, "secret=[REDACTED] done")
	}
}

func TestCodexAdapterPolicyVerificationAndApprovals(t *testing.T) {
	wsDir := canonicalTempDir(t)

	// Fail closed when Codex returns non-readOnly sandbox or ephemeral=false.
	if _, err := newFakeCodexRuntime(t, "bad_sandbox").StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_bad1", WorkspaceDir: wsDir, Action: ActionQueryAssist,
	}, CallbackFuncs{}); err == nil {
		t.Fatal("expected bad_sandbox rejected")
	}
	if _, err := newFakeCodexRuntime(t, "bad_ephemeral").StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_bad2", WorkspaceDir: wsDir, Action: ActionQueryAssist,
	}, CallbackFuncs{}); err == nil {
		t.Fatal("expected bad_ephemeral rejected")
	}

	// Approvals round-trip: permissions auto-denied, legacy auto-denied, network auto-declined,
	// missing-preview fileChange declined, previewed fileChange + command approved.
	repliesPath := filepath.Join(t.TempDir(), "replies.txt")
	rt := newFakeCodexRuntime(t, "approvals", "FAKE_CODEX_REPLIES="+repliesPath)

	var seenRequests []ApprovalRequest
	doneCh := make(chan struct{})
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_appr", WorkspaceDir: wsDir, Action: ActionQueryAssist,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnCompleted {
				close(doneCh)
			}
		},
		RequestApprovalFunc: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			seenRequests = append(seenRequests, req)
			return ApprovalDecision{Decision: ApprovalApprove}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartSession approvals: %v", err)
	}
	defer handle.Close(context.Background())

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_a", Prompt: "edit"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approvals turn")
	}

	if len(seenRequests) != 2 {
		t.Fatalf("expected exactly 2 interactive approval prompts (fileChange + command), got %d: %+v", len(seenRequests), seenRequests)
	}
	if seenRequests[0].Kind != ApprovalKindFileChange || !strings.Contains(seenRequests[0].Detail, "query.sql") {
		t.Fatalf("fileChange approval missing diff preview: %+v", seenRequests[0])
	}
	if seenRequests[1].Kind != ApprovalKindCommand || seenRequests[1].Command != "git status" {
		t.Fatalf("command approval unexpected: %+v", seenRequests[1])
	}

	rawReplies, err := os.ReadFile(repliesPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawReplies)), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 replies, got %d:\n%s", len(lines), string(rawReplies))
	}
	if !strings.Contains(lines[0], `"permissions":{}`) {
		t.Errorf("permissions escalation not auto-denied: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"decision":"denied"`) {
		t.Errorf("legacy approval not auto-denied: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"decision":"decline"`) {
		t.Errorf("network escalation not auto-declined: %s", lines[2])
	}
	if !strings.Contains(lines[3], `"decision":"decline"`) {
		t.Errorf("unpreviewed fileChange not auto-declined: %s", lines[3])
	}
	if !strings.Contains(lines[4], `"decision":"accept"`) || !strings.Contains(lines[5], `"decision":"accept"`) {
		t.Errorf("expected approved fileChange and command accepted: %s / %s", lines[4], lines[5])
	}
}

func TestCodexAdapterUnexpectedExitEmitsTurnFailed(t *testing.T) {
	wsDir := canonicalTempDir(t)
	rt := newFakeCodexRuntime(t, "crash_mid_turn")
	failedCh := make(chan BridgeEvent, 1)
	closedCh := make(chan struct{}, 1)

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID: "s_crash", WorkspaceDir: wsDir, Action: ActionQueryAssist,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnFailed {
				failedCh <- ev
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close(context.Background())

	handle.(transportExitNotifier).OnTransportClosed(func() { closedCh <- struct{}{} })

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_c", Prompt: "go"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-failedCh:
		if !strings.Contains(string(ev.Payload), `"code":"process_exited"`) {
			t.Fatalf("unexpected turn.failed payload: %s", string(ev.Payload))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected turn.failed on unexpected crash")
	}
	select {
	case <-closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("expected OnTransportClosed after crash")
	}
}

func TestCodexAdapterModelEffortEphemeralFalseAndVersionProbe(t *testing.T) {
	wsDir := canonicalTempDir(t)
	threadReqPath := filepath.Join(t.TempDir(), "thread-start.json")
	turnReqPath := filepath.Join(t.TempDir(), "turn-start.json")

	rt := newFakeCodexRuntime(t, "echo_ephemeral",
		"FAKE_CODEX_VERSION=codex-cli 0.177.3",
		"FAKE_CODEX_THREAD_REQ="+threadReqPath,
		"FAKE_CODEX_TURN_REQ="+turnReqPath,
	)

	info := rt.DescribeAdapter()
	if !info.Available || info.CLIVersion != "codex-cli 0.177.3" {
		t.Fatalf("unexpected Codex DescribeAdapter: %+v", info)
	}
	if !info.SupportsModelSelection || !info.SupportsEffort || !info.SupportsEphemeralToggle {
		t.Fatalf("unexpected Codex capability flags: %+v", info)
	}

	ephemeralFalse := false
	doneCh := make(chan struct{}, 1)
	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:    "sess_codex_sidebar",
		WorkspaceDir: wsDir,
		Action:       ActionQueryAssist,
		Model:        "gpt-5.4",
		Effort:       "xhigh",
		Ephemeral:    &ephemeralFalse,
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			if ev.Type == EventTurnCompleted {
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("StartSession ephemeral=false: %v", err)
	}
	defer handle.Close(context.Background())

	rawThread, err := os.ReadFile(threadReqPath)
	if err != nil {
		t.Fatal(err)
	}
	var threadReq struct {
		Ephemeral         *bool          `json:"ephemeral"`
		Model             string         `json:"model"`
		Sandbox           string         `json:"sandbox"`
		ApprovalsReviewer string         `json:"approvalsReviewer"`
		Config            map[string]any `json:"config"`
	}
	if err := json.Unmarshal(rawThread, &threadReq); err != nil {
		t.Fatal(err)
	}
	if threadReq.Ephemeral == nil || *threadReq.Ephemeral != false {
		t.Fatalf("thread/start ephemeral = %v, want false", threadReq.Ephemeral)
	}
	if threadReq.Model != "gpt-5.4" || threadReq.Sandbox != "read-only" || threadReq.ApprovalsReviewer != "user" {
		t.Fatalf("unexpected thread/start params: %+v", threadReq)
	}
	if threadReq.Config["model_reasoning_effort"] != "xhigh" {
		t.Fatalf("thread/start config.model_reasoning_effort = %v, want xhigh", threadReq.Config["model_reasoning_effort"])
	}

	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_1", Prompt: "check"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn.completed")
	}

	rawTurn, err := os.ReadFile(turnReqPath)
	if err != nil {
		t.Fatal(err)
	}
	var turnReq struct {
		Model  string `json:"model"`
		Effort string `json:"effort"`
	}
	if err := json.Unmarshal(rawTurn, &turnReq); err != nil {
		t.Fatal(err)
	}
	if turnReq.Model != "gpt-5.4" || turnReq.Effort != "xhigh" {
		t.Fatalf("turn/start params = %+v, want model=gpt-5.4 effort=xhigh", turnReq)
	}
}
