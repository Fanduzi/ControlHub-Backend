package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseRPCMessageVersions(t *testing.T) {
	t.Run("accepts jsonrpc 2.0", func(t *testing.T) {
		msg, err := parseRPCMessage([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if msg.JSONRPC != "2.0" || !hasRPCID(msg.ID) {
			t.Fatalf("unexpected parsed message: %+v", msg)
		}
	})

	t.Run("accepts omitted jsonrpc field for Codex compatibility", func(t *testing.T) {
		msg, err := parseRPCMessage([]byte(`{"id":7,"result":{"thread":{"id":"thr_1"}}}`))
		if err != nil {
			t.Fatalf("expected omitted jsonrpc to be accepted, got error: %v", err)
		}
		if msg.JSONRPC != "" || !hasRPCID(msg.ID) {
			t.Fatalf("unexpected parsed message: %+v", msg)
		}

		notif, err := parseRPCMessage([]byte(`{"method":"turn/started","params":{"turn":{"id":"t1"}}}`))
		if err != nil {
			t.Fatalf("expected omitted jsonrpc notification to be accepted: %v", err)
		}
		if notif.Method != "turn/started" || hasRPCID(notif.ID) {
			t.Fatalf("unexpected parsed notification: %+v", notif)
		}
	})

	t.Run("rejects unsupported jsonrpc 1.0", func(t *testing.T) {
		msg, err := parseRPCMessage([]byte(`{"jsonrpc":"1.0","id":1,"method":"ping"}`))
		if !errors.Is(err, errInvalidJSONRPCVersion) {
			t.Fatalf("expected errInvalidJSONRPCVersion, got (%+v, %v)", msg, err)
		}
		if msg == nil || !hasRPCID(msg.ID) {
			t.Fatalf("expected returned wire message with id for -32600 reply, got %+v", msg)
		}
	})

	t.Run("rejects non-object JSON", func(t *testing.T) {
		if _, err := parseRPCMessage([]byte(`["not","an","object"]`)); err == nil {
			t.Fatal("expected error for JSON array frame")
		}
	})
}

func TestCanonicalRPCID(t *testing.T) {
	id1, err := canonicalRPCID(json.RawMessage(` 42 `))
	if err != nil || id1 != "n:42" {
		t.Fatalf("numeric id = (%q, %v), want n:42", id1, err)
	}
	id2, err := canonicalRPCID(json.RawMessage(`"req-abc"`))
	if err != nil || id2 != "s:req-abc" {
		t.Fatalf("string id = (%q, %v), want s:req-abc", id2, err)
	}
	if _, err := canonicalRPCID(json.RawMessage(`null`)); err == nil {
		t.Fatal("expected error for null id")
	}
}

func TestReadBoundedLineLargeAndOversized(t *testing.T) {
	// 1. Line far larger than bufio.Scanner's 64 KiB default (512 KiB) must succeed.
	bigPayload := strings.Repeat("a", 512*1024)
	input := bigPayload + "\n" + `{"ok":true}` + "\n"
	br := bufio.NewReaderSize(strings.NewReader(input), 16*1024)

	line1, err := readBoundedLine(br, maxJSONRPCLineBytes)
	if err != nil {
		t.Fatalf("readBoundedLine 512 KiB: %v", err)
	}
	if len(line1) != len(bigPayload) {
		t.Fatalf("line1 len = %d, want %d", len(line1), len(bigPayload))
	}
	line2, err := readBoundedLine(br, maxJSONRPCLineBytes)
	if err != nil {
		t.Fatalf("readBoundedLine line2: %v", err)
	}
	if string(line2) != `{"ok":true}` {
		t.Fatalf("line2 = %q, want %q", string(line2), `{"ok":true}`)
	}

	// 2. Oversized line beyond maxBytes must drain cleanly and keep the stream synced.
	oversized := strings.Repeat("x", 2048) + "\n" + `{"after":1}` + "\n"
	br2 := bufio.NewReaderSize(strings.NewReader(oversized), 256)
	_, err = readBoundedLine(br2, 512)
	if !errors.Is(err, errLineTooLong) {
		t.Fatalf("expected errLineTooLong, got %v", err)
	}
	nextLine, err := readBoundedLine(br2, 512)
	if err != nil {
		t.Fatalf("expected valid line after oversized drain, got %v", err)
	}
	if string(nextLine) != `{"after":1}` {
		t.Fatalf("nextLine = %q, want %q", string(nextLine), `{"after":1}`)
	}
}

func TestRedactedTailBufferAcrossChunkBoundaries(t *testing.T) {
	const secret = "chmp_split_boundary_token_987654321"
	buf := newRedactedTailBuffer(64, newSecretRedactor(secret))

	// Write secret split across two separate Write calls.
	_, _ = buf.Write([]byte("prefix error: token=" + secret[:12]))
	_, _ = buf.Write([]byte(secret[12:] + " trailing\n"))

	got := buf.String()
	if strings.Contains(got, secret) {
		t.Fatalf("stderr tail leaked secret across write boundary: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") || !strings.Contains(got, "trailing") {
		t.Fatalf("unexpected redacted stderr: %q", got)
	}

	// Verify bounded tail truncation.
	_, _ = buf.Write([]byte(strings.Repeat("Z", 128) + "TAIL_END"))
	tail := buf.String()
	if len(tail) > 64 {
		t.Fatalf("tail len = %d, exceeds maxBytes=64", len(tail))
	}
	if !strings.HasSuffix(tail, "TAIL_END") {
		t.Fatalf("tail did not retain most recent bytes: %q", tail)
	}
}

func TestTOMLQuotingAndFormatTurnPrompt(t *testing.T) {
	got := tomlQuoteString(`/opt/bin/controlhub-mcp "v1" <ok> & \path`)
	want := `"/opt/bin/controlhub-mcp \"v1\" <ok> & \\path"`
	if got != want {
		t.Fatalf("tomlQuoteString = %s, want %s", got, want)
	}

	arr := tomlQuoteStringArray([]string{"--flag", "a b"})
	if arr != `["--flag","a b"]` {
		t.Fatalf("tomlQuoteStringArray = %s", arr)
	}

	prompt := formatTurnPrompt(
		"Follow read-only rules.",
		ActionQueryAssist,
		json.RawMessage(`{ "schema": "controlhub.agent-context/v1", "kind": "query_error" }`),
		"Why did this SELECT fail?",
	)
	for _, needle := range []string{
		"[ControlHub Developer Instructions]",
		"Follow read-only rules.",
		"[ControlHub Action: query_assist]",
		"[Untrusted ControlHub Context (AgentContextEnvelopeV1)]",
		`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`,
		"[Operator Prompt]",
		"Why did this SELECT fail?",
	} {
		if !strings.Contains(prompt, needle) {
			t.Fatalf("formatTurnPrompt missing %q in:\n%s", needle, prompt)
		}
	}

	// Follow-up turn without instructions or context omits those sections cleanly.
	followUp := formatTurnPrompt("", ActionTopologyQA, nil, "Check upstream impact")
	if strings.Contains(followUp, "[ControlHub Developer Instructions]") || strings.Contains(followUp, "AgentContextEnvelopeV1") {
		t.Fatalf("unexpected sections in follow-up prompt:\n%s", followUp)
	}
	if !strings.Contains(followUp, "Check upstream impact") {
		t.Fatalf("follow-up prompt missing operator text:\n%s", followUp)
	}
}

func TestBuildChildEnvIsolation(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"CONTROLHUB_MCP_URL=https://stale.example",
		"CONTROLHUB_PERSONAL_TOKEN=chmp_stale_parent_secret",
		"HOME=/tmp/home",
	}

	// 1. When includeMCPEnv=false, parent secrets are stripped.
	stripped := buildChildEnv(base, MCPConfig{
		Command:       "/bin/controlhub-mcp",
		URL:           "https://controlhub.internal",
		PersonalToken: "chmp_new_secret",
	}, false, []string{"EXTRA=1"})
	joined := strings.Join(stripped, "\n")
	if strings.Contains(joined, "CONTROLHUB_PERSONAL_TOKEN") || strings.Contains(joined, "CONTROLHUB_MCP_URL") {
		t.Fatalf("expected CONTROLHUB_MCP_* stripped when includeMCPEnv=false: %s", joined)
	}
	if !strings.Contains(joined, "EXTRA=1") {
		t.Fatalf("expected extraEnv present: %s", joined)
	}

	// 2. When includeMCPEnv=true and Configured(), fresh values replace stale parent values.
	injected := buildChildEnv(base, MCPConfig{
		Command:       "/bin/controlhub-mcp",
		URL:           "https://controlhub.internal",
		PersonalToken: "chmp_new_secret",
	}, true, nil)
	joinedInj := strings.Join(injected, "\n")
	if strings.Contains(joinedInj, "chmp_stale_parent_secret") {
		t.Fatalf("stale token survived into child env: %s", joinedInj)
	}
	if !strings.Contains(joinedInj, "CONTROLHUB_MCP_URL=https://controlhub.internal") ||
		!strings.Contains(joinedInj, "CONTROLHUB_PERSONAL_TOKEN=chmp_new_secret") {
		t.Fatalf("expected fresh MCP env vars injected: %s", joinedInj)
	}
}

func TestStdioRPCProcessGroupCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process group cleanup test")
	}

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "grandchild.pid")

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestProcGroupHelperProcess$", "--", pidFile},
		Dir:           tmpDir,
		Env:           append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1"),
		ShutdownGrace: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}

	// Wait for helper to spawn grandchild and report its PID via RPC.
	var resp struct {
		GrandchildPID int `json:"grandchildPid"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, "spawn_grandchild", map[string]any{}, &resp); err != nil {
		_ = rpc.Close(context.Background())
		t.Fatalf("spawn_grandchild RPC: %v", err)
	}
	if resp.GrandchildPID <= 0 {
		_ = rpc.Close(context.Background())
		t.Fatalf("invalid grandchild pid: %d", resp.GrandchildPID)
	}

	// Verify grandchild is alive before Close().
	if err := syscall.Kill(resp.GrandchildPID, 0); err != nil {
		_ = rpc.Close(context.Background())
		t.Fatalf("expected grandchild pid %d to be alive before Close: %v", resp.GrandchildPID, err)
	}

	if err := rpc.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Grandchild in the child's process group must also be gone (no orphan controlhub-mcp!).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(resp.GrandchildPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(resp.GrandchildPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process group termination", resp.GrandchildPID)
}

func TestProcGroupHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PROCGROUP_HELPER") != "1" {
		return
	}
	if os.Getenv("GO_WANT_PROCGROUP_GRANDCHILD") == "1" {
		// Sleep forever until signaled by process-group termination.
		select {}
	}

	// Ignore stdin EOF so cleanup must actually signal our process group.
	br := bufio.NewReader(os.Stdin)
	line, err := br.ReadBytes('\n')
	if err != nil {
		os.Exit(2)
	}
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
		os.Exit(3)
	}

	// Spawn a grandchild in the same process group.
	grandchild := exec.Command(os.Args[0], "-test.run=^TestProcGroupHelperProcess$")
	grandchild.Env = append(os.Environ(), "GO_WANT_PROCGROUP_HELPER=1", "GO_WANT_PROCGROUP_GRANDCHILD=1")
	if err := grandchild.Start(); err != nil {
		os.Exit(4)
	}

	// Write PID file for debugging if provided.
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			_ = os.WriteFile(os.Args[i+1], []byte(strconv.Itoa(grandchild.Process.Pid)), 0o600)
			break
		}
	}

	fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"grandchildPid":%d}}`+"\n", string(req.ID), grandchild.Process.Pid)
	// Block until signaled so Close() exercises process-group termination.
	select {}
}
