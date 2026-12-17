package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperFakePiRPC(t *testing.T) {
	mode := os.Getenv("GO_WANT_FAKE_PI")
	if mode == "" {
		return
	}
	defer os.Exit(0)

	for _, arg := range os.Args[1:] {
		if arg == "--version" {
			ver := os.Getenv("FAKE_PI_VERSION")
			if ver == "" {
				ver = "1.10.0-fake"
			}
			_, _ = fmt.Fprintln(os.Stdout, ver)
			return
		}
	}

	if dumpPath := os.Getenv("FAKE_PI_DUMP"); dumpPath != "" {
		var agentDir string
		for i := 0; i < len(os.Args)-1; i++ {
			if os.Args[i] == "--agent-dir" {
				agentDir = os.Args[i+1]
				break
			}
		}
		var mcpJSON string
		var agentDirPerm uint32
		var mcpJSONPerm uint32
		symlinks := map[string]string{}
		if agentDir != "" {
			if info, err := os.Stat(agentDir); err == nil {
				agentDirPerm = uint32(info.Mode().Perm())
			}
			mcpFile := filepath.Join(agentDir, "mcp.json")
			if raw, err := os.ReadFile(mcpFile); err == nil {
				mcpJSON = string(raw)
			}
			if info, err := os.Stat(mcpFile); err == nil {
				mcpJSONPerm = uint32(info.Mode().Perm())
			}
			for _, name := range piSymlinkedUserConfigFiles {
				if target, err := os.Readlink(filepath.Join(agentDir, name)); err == nil {
					symlinks[name] = target
				}
			}
		}
		payload, _ := json.Marshal(struct {
			Args         []string          `json:"args"`
			Env          []string          `json:"env"`
			AgentDir     string            `json:"agentDir,omitempty"`
			AgentDirPerm uint32            `json:"agentDirPerm,omitempty"`
			MCPJSON      string            `json:"mcpJson,omitempty"`
			MCPJSONPerm  uint32            `json:"mcpJsonPerm,omitempty"`
			Symlinks     map[string]string `json:"symlinks,omitempty"`
		}{
			Args:         os.Args[1:],
			Env:          os.Environ(),
			AgentDir:     agentDir,
			AgentDirPerm: agentDirPerm,
			MCPJSON:      mcpJSON,
			MCPJSONPerm:  mcpJSONPerm,
			Symlinks:     symlinks,
		})
		_ = os.WriteFile(dumpPath, payload, 0o600)
	}

	if secretStderr := os.Getenv("FAKE_PI_STDERR_SECRET"); secretStderr != "" {
		_, _ = fmt.Fprintf(os.Stderr, "diagnostic: leaked token %s on stderr\n", secretStderr)
	}

	if mode == "ui_before_init" || mode == "happy" {
		// Emit fire-and-forget extension_ui_request before get_state response (like real Pi).
		_, _ = fmt.Fprintln(os.Stdout, `{"type":"extension_ui_request","id":"ui-status-1","method":"setStatus","statusKey":"mcp","statusText":"connecting..."}`)
	}

	br := bufio.NewReader(os.Stdin)
	var prompts []string
	var uiReplies []string
	var aborts []string

	recordFile := func(path string, lines []string) {
		if path != "" {
			_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600)
		}
	}

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var cmd struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				Message   string `json:"message"`
				Cancelled bool   `json:"cancelled"`
			}
			if json.Unmarshal(line, &cmd) == nil {
				switch cmd.Type {
				case "get_state":
					if mode == "bad_init" {
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"get_state","success":false,"error":"init failed"}`+"\n", cmd.ID)
						continue
					}
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"get_state","success":true,"data":{"isStreaming":false,"sessionId":"pi-sess-1"}}`+"\n", cmd.ID)

				case "extension_ui_response":
					uiReplies = append(uiReplies, strings.TrimSpace(string(line)))
					recordFile(os.Getenv("FAKE_PI_UI_REPLIES"), uiReplies)

				case "prompt":
					prompts = append(prompts, cmd.Message)
					recordFile(os.Getenv("FAKE_PI_PROMPTS"), prompts)

					switch mode {
					case "happy":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"turn_start"}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","contentIndex":0,"delta":"inspecting query..."}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"tool_execution_start","toolCallId":"tc_1","toolName":"bash","args":{"command":"psql -c 'EXPLAIN SELECT 1'"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"tool_execution_update","toolCallId":"tc_1","toolName":"bash","partialResult":{"content":[{"type":"text","text":"running explain"}]}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"tool_execution_end","toolCallId":"tc_1","toolName":"bash","result":{"content":[{"type":"text","text":"Seq Scan ok"}]},"isError":false}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"tool_execution_start","toolCallId":"tc_2","toolName":"read","args":{"path":"query.sql"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"tool_execution_end","toolCallId":"tc_2","toolName":"read","result":{"content":[{"type":"text","text":"permission denied"}]},"isError":true}`)
						// CRLF-terminated record + literal UTF-8 U+2028 and U+2029 inside JSON string!
						rawU2028 := []byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"line1` + "\u2028" + `line2` + "\u2029" + `secret=chmp_pi_"}}` + "\r\n")
						_, _ = os.Stdout.Write(rawU2028)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"secret_999 done"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"ignored duplicate"}],"stopReason":"stop"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[],"willRetry":false}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":false}`)

					case "handled":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"handled"}}`+"\n", cmd.ID)

					case "agent_end_only":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"fallback ok"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`)
						return

					case "delayed_continuation":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						if len(prompts) == 1 {
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"part1 "}}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`)
							// Simulate slow agent_before_settle extension hook continuing run well past 150ms.
							time.Sleep(260 * time.Millisecond)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"part2-after-hook"}}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":false}`)
						} else {
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"turn2-only"}}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`)
							_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":false}`)
						}

					case "delayed_ack":
						// Do not immediately acknowledge prompt (simulates slow preflight/compaction);
						// keep reading stdin so abort can still be observed and logged.
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"compaction_start"}`)

					case "retry_then_settled":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[],"willRetry":true}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":10,"errorMessage":"529"}`)
						time.Sleep(40 * time.Millisecond)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"recovered"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_end","messages":[],"willRetry":false}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":false}`)

					case "extension_ui_cancel":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						// Emit blocking confirm dialog AND fire-and-forget notify; wait for confirm reply!
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"extension_ui_request","id":"dlg-notify","method":"notify","message":"info"}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"extension_ui_request","id":"dlg-confirm-1","method":"confirm","title":"Delete?","message":"Confirm?"}`)
						replyLine, rErr := br.ReadBytes('\n')
						if rErr != nil {
							return
						}
						uiReplies = append(uiReplies, strings.TrimSpace(string(replyLine)))
						recordFile(os.Getenv("FAKE_PI_UI_REPLIES"), uiReplies)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"dialog cancelled safely"}}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":false}`)

					case "abort":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_start"}`)
						_, _ = fmt.Fprintln(os.Stdout, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"partial..."}}`)

					case "crash_mid_turn":
						_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n", cmd.ID)
						time.Sleep(25 * time.Millisecond)
						os.Exit(7)
					}

				case "abort":
					aborts = append(aborts, cmd.ID)
					recordFile(os.Getenv("FAKE_PI_ABORTS"), aborts)
					_, _ = fmt.Fprintf(os.Stdout, `{"id":%q,"type":"response","command":"abort","success":true}`+"\n", cmd.ID)
					_, _ = fmt.Fprintln(os.Stdout, `{"type":"agent_settled","aborted":true}`)
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return
			}
			return
		}
	}
}

func newFakePiRuntime(t *testing.T, mode string, extraEnv ...string) *PiRPCAdapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return NewPiRuntime(PiRuntimeConfig{
		Binary:    exe,
		ExtraArgs: []string{"-test.run=^TestHelperFakePiRPC$", "--"},
		ExtraEnv:  append([]string{"GO_WANT_FAKE_PI=" + mode}, extraEnv...),
	})
}

func TestPiAdapterHappyStreamingToolsRedactionFramingAndArgs(t *testing.T) {
	wsDir := canonicalTempDir(t)
	dumpPath := filepath.Join(t.TempDir(), "pi-spawn.json")
	promptsPath := filepath.Join(t.TempDir(), "pi-prompts.txt")
	const secretTok = "chmp_pi_secret_999"

	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", secretTok)
	t.Setenv("DATABASE_DSN", "mysql://root:pw@localhost/ch")
	t.Setenv("PI_OFFLINE", "1")

	rt := newFakePiRuntime(t, "happy",
		"FAKE_PI_DUMP="+dumpPath,
		"FAKE_PI_PROMPTS="+promptsPath,
		"FAKE_PI_STDERR_SECRET="+secretTok,
		"FAKE_PI_VERSION=1.10.0-test",
	)

	// Verify capability metadata and cached version probe.
	info := rt.DescribeAdapter()
	if info.ID != "pi" || info.DisplayName != "Pi Coding Agent" || !info.Available || info.CLIVersion != "1.10.0-test" {
		t.Fatalf("unexpected Pi DescribeAdapter: %+v", info)
	}
	if !info.SupportsModelSelection || !info.SupportsEffort || info.SupportsEphemeralToggle {
		t.Fatalf("unexpected Pi capability flags: %+v", info)
	}

	var mu sync.Mutex
	var events []BridgeEvent
	doneCh := make(chan struct{}, 2)

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:             "sess_pi_1",
		WorkspaceDir:          wsDir,
		EphemeralWorkspace:    true,
		Action:                ActionQueryAssist,
		Context:               json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		DeveloperInstructions: "DEV-INSTR-FIRST-TURN",
		Model:                 "openai/gpt-5.4",
		Effort:                "high",
		MCPConfig: MCPConfig{
			URL:           "https://controlhub.internal",
			PersonalToken: secretTok,
		},
	}, CallbackFuncs{
		EmitFunc: func(ev BridgeEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.Type == EventTurnCompleted {
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	// Inspect spawn args and env isolation.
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
	for _, want := range []string{"--mode", "rpc", "--no-session", "--no-builtin-tools", "--model", "openai/gpt-5.4", "--thinking", "high"} {
		if !slices.Contains(dump.Args, want) {
			t.Errorf("spawn args missing %q: %v", want, dump.Args)
		}
	}
	var sawPiOffline bool
	for _, e := range dump.Env {
		if strings.HasPrefix(e, "CONTROLHUB_PERSONAL_TOKEN=") || strings.HasPrefix(e, "DATABASE_DSN=") {
			t.Fatalf("forbidden env leaked to pi: %s", e)
		}
		if e == "PI_OFFLINE=1" {
			sawPiOffline = true
		}
	}
	if !sawPiOffline {
		t.Error("expected PI_OFFLINE=1 preserved in child env")
	}

	// Turn 1
	turnID, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_pub_1", Prompt: "optimize query"})
	if err != nil || turnID == "" {
		t.Fatalf("StartTurn 1 = (%q, %v)", turnID, err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Pi turn 1 completion")
	}

	// Turn 2 (developer instructions must NOT be repeated!)
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "turn_pub_2", Prompt: "follow up"}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Pi turn 2 completion")
	}

	// Close cleanly and verify stderr was drained and redacted (including flushed holdback tail).
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	piHandle := handle.(*piSessionHandle)
	if stderr := piHandle.Stderr(); strings.Contains(stderr, secretTok) || !strings.Contains(stderr, "[REDACTED]") {
		t.Fatalf("stderr redaction failed: %q", stderr)
	}

	rawPrompts, err := os.ReadFile(promptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(rawPrompts), "DEV-INSTR-FIRST-TURN") != 1 {
		t.Fatalf("expected developer instructions prepended ONLY on first turn, got:\n%s", string(rawPrompts))
	}

	mu.Lock()
	defer mu.Unlock()
	var msgBuf strings.Builder
	var sawReasoning, sawToolStart, sawToolProgress, sawToolOK, sawToolFail bool
	for _, ev := range events {
		if ev.TurnID != "turn_pub_1" {
			continue
		}
		if strings.Contains(string(ev.Payload), secretTok) {
			t.Fatalf("event leaked secret token: %s", string(ev.Payload))
		}
		switch ev.Type {
		case EventReasoningDelta:
			sawReasoning = true
		case EventMessageDelta:
			var dp deltaPayload
			_ = json.Unmarshal(ev.Payload, &dp)
			msgBuf.WriteString(dp.Delta)
		case EventToolStarted:
			sawToolStart = true
		case EventToolProgress:
			sawToolProgress = true
		case EventToolCompleted:
			if strings.Contains(string(ev.Payload), `"status":"completed"`) {
				sawToolOK = true
			}
			if strings.Contains(string(ev.Payload), `"status":"failed"`) {
				sawToolFail = true
			}
		}
	}
	wantMsg := "line1\u2028line2\u2029secret=[REDACTED] done"
	if got := msgBuf.String(); got != wantMsg {
		t.Fatalf("message text = %q, want %q", got, wantMsg)
	}
	if !sawReasoning || !sawToolStart || !sawToolProgress || !sawToolOK || !sawToolFail {
		t.Fatalf("missing expected events: reasoning=%v toolStart=%v toolProgress=%v toolOK=%v toolFail=%v",
			sawReasoning, sawToolStart, sawToolProgress, sawToolOK, sawToolFail)
	}
}

func TestPiAdapterAuthorizedWorkspaceOmitsNoBuiltinTools(t *testing.T) {
	wsDir := canonicalTempDir(t)
	dumpPath := filepath.Join(t.TempDir(), "pi-ws-spawn.json")
	rt := newFakePiRuntime(t, "handled", "FAKE_PI_DUMP="+dumpPath)

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:          "sess_pi_ws",
		WorkspaceDir:       wsDir,
		EphemeralWorkspace: false,
		Action:             ActionTopologyQA,
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer handle.Close(context.Background())

	rawDump, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}
	var dump struct {
		Args []string `json:"args"`
	}
	_ = json.Unmarshal(rawDump, &dump)
	if slices.Contains(dump.Args, "--no-builtin-tools") {
		t.Fatalf("explicit authorized workspace must not pass --no-builtin-tools: %v", dump.Args)
	}
}

func TestPiAdapterDispositionHandledAndFallbacksAndAbortAndExtensionUI(t *testing.T) {
	wsDir := canonicalTempDir(t)

	t.Run("disposition_handled_completes_without_hanging", func(t *testing.T) {
		rt := newFakePiRuntime(t, "handled")
		var completed []BridgeEvent
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_handled", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted {
					completed = append(completed, ev)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t1", Prompt: "/status"}); err != nil {
			t.Fatalf("StartTurn handled: %v", err)
		}
		if len(completed) != 1 || !strings.Contains(string(completed[0].Payload), `"stopReason":"handled"`) {
			t.Fatalf("expected immediate turn.completed(handled), got %+v", completed)
		}
		// Subsequent turn immediately allowed (not stuck in turnActive).
		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t2", Prompt: "/status"}); err != nil {
			t.Fatalf("second StartTurn after handled failed: %v", err)
		}
	})

	t.Run("agent_end_then_clean_eof_completes_without_settled", func(t *testing.T) {
		rt := newFakePiRuntime(t, "agent_end_only")
		doneCh := make(chan BridgeEvent, 1)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_endonly", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted {
					doneCh <- ev
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_end", Prompt: "hi"}); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-doneCh:
			if !strings.Contains(string(ev.Payload), `"stopReason":"completed"`) {
				t.Fatalf("unexpected EOF completion payload: %s", string(ev.Payload))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for agent_end clean EOF completion")
		}
	})

	t.Run("delayed_continuation_between_agent_end_and_settled_keeps_turn_ownership", func(t *testing.T) {
		rt := newFakePiRuntime(t, "delayed_continuation")
		var mu sync.Mutex
		var events []BridgeEvent
		turn1Done := make(chan BridgeEvent, 4)
		turn2Done := make(chan BridgeEvent, 4)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_cont", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
				if ev.Type == EventTurnCompleted || ev.Type == EventTurnFailed {
					switch ev.TurnID {
					case "t_cont_1":
						turn1Done <- ev
					case "t_cont_2":
						turn2Done <- ev
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_cont_1", Prompt: "run hook"}); err != nil {
			t.Fatalf("StartTurn 1: %v", err)
		}
		// After 180ms (past the old 150ms agent_end fallback timer), turn 1 MUST still own the session.
		time.Sleep(180 * time.Millisecond)
		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_early", Prompt: "too early"}); !errors.Is(err, ErrTurnInProgress) {
			t.Fatalf("StartTurn during delayed continuation err = %v, want ErrTurnInProgress", err)
		}

		select {
		case ev := <-turn1Done:
			if ev.Type != EventTurnCompleted {
				t.Fatalf("turn 1 terminal event = %s, want turn.completed", ev.Type)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for delayed continuation turn 1 settlement")
		}

		// Turn 2 now starts cleanly and gets its own attributed output.
		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_cont_2", Prompt: "second turn"}); err != nil {
			t.Fatalf("StartTurn 2: %v", err)
		}
		select {
		case ev := <-turn2Done:
			if ev.Type != EventTurnCompleted {
				t.Fatalf("turn 2 terminal event = %s, want turn.completed", ev.Type)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn 2 settlement")
		}

		mu.Lock()
		defer mu.Unlock()
		var t1Msg, t2Msg strings.Builder
		var t1Terminals, t2Terminals int
		for _, ev := range events {
			switch ev.Type {
			case EventMessageDelta:
				var dp deltaPayload
				_ = json.Unmarshal(ev.Payload, &dp)
				switch ev.TurnID {
				case "t_cont_1":
					t1Msg.WriteString(dp.Delta)
				case "t_cont_2":
					t2Msg.WriteString(dp.Delta)
				}
			case EventTurnCompleted, EventTurnFailed:
				switch ev.TurnID {
				case "t_cont_1":
					t1Terminals++
				case "t_cont_2":
					t2Terminals++
				}
			}
		}
		if got := t1Msg.String(); got != "part1 part2-after-hook" {
			t.Fatalf("turn 1 message = %q, want %q", got, "part1 part2-after-hook")
		}
		if got := t2Msg.String(); got != "turn2-only" {
			t.Fatalf("turn 2 message = %q, want %q", got, "turn2-only")
		}
		if t1Terminals != 1 || t2Terminals != 1 {
			t.Fatalf("terminal event counts: turn1=%d turn2=%d, want 1 and 1", t1Terminals, t2Terminals)
		}
	})

	t.Run("delayed_ack_cancel_and_timeout_abort_and_close_desync_session", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			useTimeout  bool
			wantErrType error
		}{
			{name: "context_canceled", useTimeout: false, wantErrType: context.Canceled},
			{name: "ack_timeout", useTimeout: true, wantErrType: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				abortsPath := filepath.Join(t.TempDir(), "pi-aborts.txt")
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				cfg := PiRuntimeConfig{
					Binary:    exe,
					ExtraArgs: []string{"-test.run=^TestHelperFakePiRPC$", "--"},
					ExtraEnv:  []string{"GO_WANT_FAKE_PI=delayed_ack", "FAKE_PI_ABORTS=" + abortsPath},
				}
				if tc.useTimeout {
					cfg.TurnStartTimeout = 100 * time.Millisecond
				}
				rt := NewPiRuntime(cfg)

				var mu sync.Mutex
				var emitted []BridgeEvent
				closedCh := make(chan struct{}, 1)
				handle, err := rt.StartSession(context.Background(), SessionStartRequest{
					SessionID: "sess_pi_desync_" + tc.name, WorkspaceDir: wsDir, Action: ActionQueryAssist,
				}, CallbackFuncs{
					EmitFunc: func(ev BridgeEvent) {
						mu.Lock()
						emitted = append(emitted, ev)
						mu.Unlock()
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer handle.Close(context.Background())
				handle.(transportExitNotifier).OnTransportClosed(func() { closedCh <- struct{}{} })

				startCtx := context.Background()
				if !tc.useTimeout {
					var cancel context.CancelFunc
					startCtx, cancel = context.WithCancel(context.Background())
					time.AfterFunc(80*time.Millisecond, cancel)
				}

				_, err = handle.StartTurn(startCtx, TurnStartRequest{TurnID: "t_desync", Prompt: "slow preflight"})
				if !errors.Is(err, tc.wantErrType) {
					t.Fatalf("StartTurn err = %v, want %v", err, tc.wantErrType)
				}

				// Desynchronized session must notify transport closed and refuse reuse.
				select {
				case <-closedCh:
				case <-time.After(3 * time.Second):
					t.Fatal("expected OnTransportClosed after desynchronized StartTurn failure")
				}
				if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_reuse", Prompt: "reuse"}); !errors.Is(err, ErrSessionClosed) {
					t.Fatalf("StartTurn on desynced session err = %v, want ErrSessionClosed", err)
				}

				// Best-effort abort command must have been delivered to Pi before termination.
				rawAborts, readErr := os.ReadFile(abortsPath)
				if readErr != nil || !strings.Contains(string(rawAborts), "abort-") {
					t.Fatalf("expected abort RPC written to Pi before teardown, err=%v content=%q", readErr, string(rawAborts))
				}

				mu.Lock()
				evCount := len(emitted)
				mu.Unlock()
				if evCount != 0 {
					t.Fatalf("expected 0 emitted turn events for unacknowledged aborted turn, got %d", evCount)
				}
			})
		}
	})

	t.Run("retry_waits_for_agent_settled", func(t *testing.T) {
		rt := newFakePiRuntime(t, "retry_then_settled")
		var mu sync.Mutex
		var msg strings.Builder
		doneCh := make(chan struct{}, 1)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_retry", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventMessageDelta {
					var dp deltaPayload
					_ = json.Unmarshal(ev.Payload, &dp)
					mu.Lock()
					msg.WriteString(dp.Delta)
					mu.Unlock()
				}
				if ev.Type == EventTurnCompleted {
					doneCh <- struct{}{}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_retry", Prompt: "go"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for retry completion")
		}
		mu.Lock()
		got := msg.String()
		mu.Unlock()
		if got != "recovered" {
			t.Fatalf("retry message = %q, want %q", got, "recovered")
		}
	})

	t.Run("extension_ui_request_cancelled_fail_closed", func(t *testing.T) {
		repliesPath := filepath.Join(t.TempDir(), "ui-replies.txt")
		rt := newFakePiRuntime(t, "extension_ui_cancel", "FAKE_PI_UI_REPLIES="+repliesPath)
		doneCh := make(chan struct{}, 1)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_ui", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted {
					doneCh <- struct{}{}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_ui", Prompt: "go"}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Pi deadlocked on extension_ui_request instead of receiving cancelled response")
		}
		raw, err := os.ReadFile(repliesPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"type":"extension_ui_response"`) ||
			!strings.Contains(string(raw), `"id":"dlg-confirm-1"`) ||
			!strings.Contains(string(raw), `"cancelled":true`) {
			t.Fatalf("unexpected extension_ui_response: %s", string(raw))
		}
		if strings.Contains(string(raw), `"dlg-notify"`) {
			t.Fatalf("must not reply to fire-and-forget notify: %s", string(raw))
		}
	})

	t.Run("abort_cancels_active_turn", func(t *testing.T) {
		rt := newFakePiRuntime(t, "abort")
		doneCh := make(chan BridgeEvent, 1)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_abort", WorkspaceDir: wsDir, Action: ActionQueryAssist,
		}, CallbackFuncs{
			EmitFunc: func(ev BridgeEvent) {
				if ev.Type == EventTurnCompleted {
					doneCh <- ev
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close(context.Background())

		turnID, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_abort", Prompt: "slow"})
		if err != nil {
			t.Fatal(err)
		}
		if err := handle.CancelTurn(context.Background(), turnID); err != nil {
			t.Fatalf("CancelTurn: %v", err)
		}
		select {
		case ev := <-doneCh:
			if !strings.Contains(string(ev.Payload), `"stopReason":"aborted"`) {
				t.Fatalf("unexpected abort completion payload: %s", string(ev.Payload))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for aborted turn completion")
		}
	})

	t.Run("unexpected_exit_emits_turn_failed_and_notifies_closed", func(t *testing.T) {
		rt := newFakePiRuntime(t, "crash_mid_turn")
		failedCh := make(chan BridgeEvent, 1)
		closedCh := make(chan struct{}, 1)
		handle, err := rt.StartSession(context.Background(), SessionStartRequest{
			SessionID: "sess_pi_crash", WorkspaceDir: wsDir, Action: ActionQueryAssist,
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

		if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t_crash", Prompt: "boom"}); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-failedCh:
			if !strings.Contains(string(ev.Payload), `"code":"process_exited"`) {
				t.Fatalf("unexpected turn.failed payload: %s", string(ev.Payload))
			}
		case <-time.After(5 * time.Second):
			t.Fatal("expected turn.failed on unexpected Pi crash")
		}
		select {
		case <-closedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("expected OnTransportClosed on unexpected Pi crash")
		}
	})
}

func TestPiAdapterNativeMCPIsolatedAgentDirAndCleanup(t *testing.T) {
	wsDir := canonicalTempDir(t)
	baseAgentDir := t.TempDir()
	for name, content := range map[string]string{
		"auth.json":        `{"provider":"openai"}`,
		"settings.json":    `{"theme":"dark"}`,
		"models.json":      `{"default":"gpt-5.4"}`,
		"keybindings.json": `{}`,
		"mcp.json":         `{"mcpServers":{"user_existing":{"command":"echo"}}}`,
	} {
		if err := os.WriteFile(filepath.Join(baseAgentDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dumpPath := filepath.Join(t.TempDir(), "pi-mcp-spawn.json")
	promptsPath := filepath.Join(t.TempDir(), "pi-mcp-prompts.txt")
	const secretTok = "chmp_pi_native_mcp_secret_987654321"
	const mcpURL = "http://127.0.0.1:18780"

	t.Setenv("PI_CODING_AGENT_DIR", baseAgentDir)
	t.Setenv("CONTROLHUB_PERSONAL_TOKEN", secretTok)

	rt := newFakePiRuntime(t, "handled",
		"FAKE_PI_DUMP="+dumpPath,
		"FAKE_PI_PROMPTS="+promptsPath,
	)

	handle, err := rt.StartSession(context.Background(), SessionStartRequest{
		SessionID:          "sess_pi_mcp_1",
		WorkspaceDir:       wsDir,
		EphemeralWorkspace: true,
		Action:             ActionConsoleAssistant,
		Context:            json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"page_assistant","subject":{"pageTitle":"Query Workbench"}}`),
		MCPConfig: MCPConfig{
			Command:               "/usr/local/bin/controlhub-mcp",
			URL:                   mcpURL,
			PersonalToken:         secretTok,
			AllowInsecureLoopback: true,
		}.WithAllowedTools(MCPToolsForAction(ActionConsoleAssistant)),
	}, CallbackFuncs{})
	if err != nil {
		t.Fatalf("StartSession with MCP: %v", err)
	}

	// Execute one turn so we can also assert the isolated MCP server name in developer instructions.
	if _, err := handle.StartTurn(context.Background(), TurnStartRequest{TurnID: "t1", Prompt: "inspect tables"}); err != nil {
		_ = handle.Close(context.Background())
		t.Fatalf("StartTurn: %v", err)
	}

	rawDump, err := os.ReadFile(dumpPath)
	if err != nil {
		_ = handle.Close(context.Background())
		t.Fatalf("read spawn dump: %v", err)
	}
	var dump struct {
		Args         []string          `json:"args"`
		Env          []string          `json:"env"`
		AgentDir     string            `json:"agentDir"`
		AgentDirPerm uint32            `json:"agentDirPerm"`
		MCPJSON      string            `json:"mcpJson"`
		MCPJSONPerm  uint32            `json:"mcpJsonPerm"`
		Symlinks     map[string]string `json:"symlinks"`
	}
	if err := json.Unmarshal(rawDump, &dump); err != nil {
		_ = handle.Close(context.Background())
		t.Fatal(err)
	}

	if dump.AgentDir == "" || dump.AgentDir == baseAgentDir || !strings.Contains(filepath.Base(dump.AgentDir), "controlhub-pi-agent-") {
		_ = handle.Close(context.Background())
		t.Fatalf("expected ephemeral controlhub-pi-agent-* --agent-dir, got %q", dump.AgentDir)
	}
	if !slices.Contains(dump.Args, "--no-builtin-tools") {
		_ = handle.Close(context.Background())
		t.Fatalf("ephemeral workspace with MCP must keep --no-builtin-tools: %v", dump.Args)
	}
	if dump.AgentDirPerm != 0o700 {
		_ = handle.Close(context.Background())
		t.Fatalf("ephemeral --agent-dir perm = %o, want 0700", dump.AgentDirPerm)
	}
	if dump.MCPJSONPerm != 0o600 {
		_ = handle.Close(context.Background())
		t.Fatalf("ephemeral mcp.json perm = %o, want 0600", dump.MCPJSONPerm)
	}

	// Verify symlinks for read-only user config files exist and point to baseAgentDir.
	for _, name := range piSymlinkedUserConfigFiles {
		wantTarget, _ := filepath.Abs(filepath.Join(baseAgentDir, name))
		if dump.Symlinks[name] != wantTarget {
			_ = handle.Close(context.Background())
			t.Fatalf("symlink %s = %q, want %q", name, dump.Symlinks[name], wantTarget)
		}
	}

	// ZERO raw secrets or URLs written to mcp.json!
	if strings.Contains(dump.MCPJSON, secretTok) || strings.Contains(dump.MCPJSON, mcpURL) {
		_ = handle.Close(context.Background())
		t.Fatalf("mcp.json leaked raw token or URL:\n%s", dump.MCPJSON)
	}
	var parsedMCP struct {
		MCPServers map[string]struct {
			Command  string            `json:"command"`
			Args     []string          `json:"args"`
			Env      map[string]string `json:"env"`
			Exposure string            `json:"exposure"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(dump.MCPJSON), &parsedMCP); err != nil {
		_ = handle.Close(context.Background())
		t.Fatalf("parse mcp.json: %v\n%s", err, dump.MCPJSON)
	}
	if len(parsedMCP.MCPServers) != 1 {
		_ = handle.Close(context.Background())
		t.Fatalf("expected exactly 1 MCP server entry, got %+v", parsedMCP.MCPServers)
	}
	var serverName, tokenEnvName, urlEnvName string
	for name, srv := range parsedMCP.MCPServers {
		serverName = name
		if !strings.HasPrefix(name, "controlhub_bridge_") {
			t.Fatalf("unexpected MCP server name %q", name)
		}
		if srv.Command != "/usr/local/bin/controlhub-mcp" || srv.Exposure != "direct" {
			t.Fatalf("unexpected MCP server config: %+v", srv)
		}
		if !slices.Contains(srv.Args, "--allow-insecure-loopback") {
			t.Fatalf("expected --allow-insecure-loopback in args: %v", srv.Args)
		}
		for _, a := range srv.Args {
			if strings.HasPrefix(a, "--allowed-tools") {
				t.Fatalf("console_assistant must not restrict --allowed-tools: %v", srv.Args)
			}
			if strings.HasPrefix(a, "--token-env=") {
				tokenEnvName = strings.TrimPrefix(a, "--token-env=")
			}
			if strings.HasPrefix(a, "--url-env=") {
				urlEnvName = strings.TrimPrefix(a, "--url-env=")
			}
		}
		if tokenEnvName == "" || urlEnvName == "" {
			t.Fatalf("missing --token-env/--url-env in args: %v", srv.Args)
		}
		if srv.Env[tokenEnvName] != "${"+tokenEnvName+"}" || srv.Env[urlEnvName] != "${"+urlEnvName+"}" {
			t.Fatalf("expected ${ENV} interpolation in mcp.json env, got %+v", srv.Env)
		}
	}

	// Real secret values passed ONLY through isolated child env vars.
	var sawTokenEnv, sawURLEnv bool
	for _, e := range dump.Env {
		if strings.HasPrefix(e, "CONTROLHUB_PERSONAL_TOKEN=") {
			t.Fatalf("raw CONTROLHUB_PERSONAL_TOKEN leaked into Pi env: %s", e)
		}
		if e == tokenEnvName+"="+secretTok {
			sawTokenEnv = true
		}
		if e == urlEnvName+"="+mcpURL {
			sawURLEnv = true
		}
	}
	if !sawTokenEnv || !sawURLEnv {
		t.Fatalf("missing isolated env vars in child env: token=%v url=%v", sawTokenEnv, sawURLEnv)
	}

	// Developer instructions on first turn reference the exact isolated server name.
	rawPrompts, err := os.ReadFile(promptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawPrompts), serverName) || !strings.Contains(string(rawPrompts), "console_assistant") {
		t.Fatalf("expected developer instructions with %q and console_assistant, got:\n%s", serverName, string(rawPrompts))
	}

	// Close() must clean up the ephemeral --agent-dir while leaving baseAgentDir untouched.
	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dump.AgentDir); !os.IsNotExist(err) {
		t.Fatalf("ephemeral --agent-dir %q was not cleaned up on Close(), stat err=%v", dump.AgentDir, err)
	}
	origMCP, err := os.ReadFile(filepath.Join(baseAgentDir, "mcp.json"))
	if err != nil || !strings.Contains(string(origMCP), "user_existing") {
		t.Fatalf("base Pi agent dir mcp.json was mutated or removed: err=%v content=%q", err, string(origMCP))
	}
	if _, err := os.Stat(filepath.Join(baseAgentDir, "auth.json")); err != nil {
		t.Fatalf("base Pi agent dir auth.json missing after cleanup: %v", err)
	}
}
