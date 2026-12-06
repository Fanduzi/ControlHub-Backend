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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseRPCMessageVersionsAndIDValidation(t *testing.T) {
	t.Run("accepts jsonrpc 2.0 in both strict and omitted modes", func(t *testing.T) {
		for _, allowOmitted := range []bool{false, true} {
			msg, err := parseRPCMessage([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`), allowOmitted)
			if err != nil {
				t.Fatalf("allowOmitted=%v unexpected error: %v", allowOmitted, err)
			}
			if string(msg.JSONRPC) != `"2.0"` || !hasRPCID(msg.ID) {
				t.Fatalf("unexpected parsed message: %+v", msg)
			}
		}
	})

	t.Run("accepts key-absent jsonrpc ONLY when allowOmitted=true (Codex) and rejects null/empty/ACP", func(t *testing.T) {
		raw := []byte(`{"id":7,"result":{"thread":{"id":"thr_1"}}}`)
		msg, err := parseRPCMessage(raw, true)
		if err != nil {
			t.Fatalf("expected key-absent jsonrpc to be accepted for Codex, got error: %v", err)
		}
		if len(msg.JSONRPC) != 0 || !hasRPCID(msg.ID) {
			t.Fatalf("unexpected parsed message: %+v", msg)
		}

		// Explicit "jsonrpc": null or "jsonrpc": "" MUST be rejected even in Codex mode!
		for _, bad := range []string{
			`{"jsonrpc":null,"id":7,"result":{}}`,
			`{"jsonrpc":"","id":7,"result":{}}`,
			`{"jsonrpc":2.0,"id":7,"result":{}}`,
		} {
			if _, err := parseRPCMessage([]byte(bad), true); !errors.Is(err, errInvalidJSONRPCVersion) {
				t.Errorf("parseRPCMessage(%s, true) = %v, want errInvalidJSONRPCVersion", bad, err)
			}
		}

		if _, err := parseRPCMessage(raw, false); !errors.Is(err, errInvalidJSONRPCVersion) {
			t.Fatalf("expected strict ACP mode to reject omitted jsonrpc with errInvalidJSONRPCVersion, got %v", err)
		}

		notif, err := parseRPCMessage([]byte(`{"method":"turn/started","params":{"turn":{"id":"t1"}}}`), true)
		if err != nil {
			t.Fatalf("expected omitted jsonrpc notification to be accepted for Codex: %v", err)
		}
		if notif.Method != "turn/started" || hasRPCID(notif.ID) {
			t.Fatalf("unexpected parsed notification: %+v", notif)
		}
		if _, err := parseRPCMessage([]byte(`{"method":"session/update","params":{}}`), false); !errors.Is(err, errInvalidJSONRPCVersion) {
			t.Fatalf("expected strict ACP mode to reject omitted jsonrpc notification, got %v", err)
		}
	})

	t.Run("rejects unsupported jsonrpc 1.0", func(t *testing.T) {
		msg, err := parseRPCMessage([]byte(`{"jsonrpc":"1.0","id":1,"method":"ping"}`), true)
		if !errors.Is(err, errInvalidJSONRPCVersion) {
			t.Fatalf("expected errInvalidJSONRPCVersion, got (%+v, %v)", msg, err)
		}
		if msg == nil || !hasRPCID(msg.ID) {
			t.Fatalf("expected returned wire message with id for -32600 reply, got %+v", msg)
		}
	})

	t.Run("accepts explicit id:null requests and rejects id:null responses and non-string/non-number IDs", func(t *testing.T) {
		nullReq, err := parseRPCMessage([]byte(`{"jsonrpc":"2.0","id":null,"method":"session/request_permission","params":{}}`), false)
		if err != nil {
			t.Fatalf("parseRPCMessage(id:null request) failed: %v", err)
		}
		if !hasExplicitRPCID(nullReq.ID) || !isNullRPCID(nullReq.ID) {
			t.Fatalf("expected explicit null request ID, got %q", string(nullReq.ID))
		}
		if key, kErr := canonicalRequestRPCID(nullReq.ID); kErr != nil || key != "null" {
			t.Fatalf("canonicalRequestRPCID(null) = (%q, %v), want (\"null\", nil)", key, kErr)
		}

		badFrames := []string{
			`{"jsonrpc":"2.0","id":null,"result":{}}`,
			`{"jsonrpc":"2.0","id":true,"method":"ping"}`,
			`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
			`{"jsonrpc":"2.0","id":[1],"method":"ping"}`,
			`["not","an","object"]`,
		}
		for _, frame := range badFrames {
			if _, err := parseRPCMessage([]byte(frame), false); err == nil {
				t.Errorf("parseRPCMessage(%s) expected error, got nil", frame)
			}
		}
	})

	t.Run("rejects duplicate and case-folded top-level JSON-RPC envelope keys", func(t *testing.T) {
		badEnvelopes := []string{
			`{"jsonrpc":"2.0","method":"a","method":"b"}`,
			`{"jsonrpc":"2.0","method":"a","Method":"b"}`,
			`{"jsonrpc":"2.0","id":1,"ID":2,"result":{}}`,
			`{"JSONRPC":"2.0","id":1,"result":{}}`,
			`{"jsonrpc":"2.0","ID":1,"Method":"ping"}`,
			`{"jsonrpc":"2.0","id":1,"Result":{}}`,
			`{"jsonrpc":"2.0","id":1,"Error":{"code":-1,"message":"bad"}}`,
			`{"jsonrpc":"2.0","method":"ping","Params":{}}`,
			`{"jsonrpc":"2.0","id":1,"error":null}`,
			`{"jsonrpc":"2.0","id":1,"result":{}} {"extra":true}`,
		}
		for _, frame := range badEnvelopes {
			if _, err := parseRPCMessage([]byte(frame), true); err == nil {
				t.Errorf("parseRPCMessage(%s, true) expected error, got nil", frame)
			}
			if _, err := parseRPCMessage([]byte(frame), false); err == nil {
				t.Errorf("parseRPCMessage(%s, false) expected error, got nil", frame)
			}
		}
	})

	t.Run("enforces strict JSON-RPC 2.0 section 5.1 error object validation", func(t *testing.T) {
		validErrFrame := `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Invalid params","data":{"field":"x"}}}`
		msg, err := parseRPCMessage([]byte(validErrFrame), false)
		if err != nil || msg.Error == nil || msg.Error.Code != -32602 || msg.Error.Message != "Invalid params" {
			t.Fatalf("expected valid section 5.1 error parsed, got (%+v, %v)", msg, err)
		}

		badErrorFrames := []string{
			`{"jsonrpc":"2.0","id":1,"error":{}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32000}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"message":"missing code"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":"-32000","message":"string code"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":1.5,"message":"float code"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":123}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"Code":-32000,"message":"case variant code"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"Message":"case variant msg"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"code":-32001,"message":"dup code"}}`,
			`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"a","Message":"b"}}`,
		}
		for _, frame := range badErrorFrames {
			if _, err := parseRPCMessage([]byte(frame), true); err == nil {
				t.Errorf("parseRPCMessage(%s, true) expected section 5.1 error rejection, got nil", frame)
			}
			if _, err := parseRPCMessage([]byte(frame), false); err == nil {
				t.Errorf("parseRPCMessage(%s, false) expected section 5.1 error rejection, got nil", frame)
			}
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
	for _, bad := range []string{`null`, `true`, `{}`, `[]`, ``} {
		if _, err := canonicalRPCID(json.RawMessage(bad)); err == nil {
			t.Errorf("expected error for id %q", bad)
		}
	}
}

func TestReadBoundedLineLargeOversizedAndUnterminatedEOF(t *testing.T) {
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

	// 2. Oversized line beyond maxBytes must fail IMMEDIATELY without draining unbounded trailing bytes.
	oversized := strings.Repeat("x", 2048) + "\n"
	br2 := bufio.NewReaderSize(strings.NewReader(oversized), 256)
	_, err = readBoundedLine(br2, 512)
	if !errors.Is(err, errLineTooLong) {
		t.Fatalf("expected errLineTooLong, got %v", err)
	}
	// Unconsumed bytes must remain unread (proving we stopped immediately upon crossing maxBytes).
	if br2.Buffered() == 0 {
		remaining, _ := io.ReadAll(br2)
		if len(remaining) == 0 {
			t.Fatal("readBoundedLine drained the entire oversized stream instead of failing immediately")
		}
	}

	// 3. Unterminated trailing line at EOF is dropped with io.EOF.
	br3 := bufio.NewReader(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	partial, err := readBoundedLine(br3, 1024)
	if !errors.Is(err, io.EOF) || len(partial) != 0 {
		t.Fatalf("unterminated EOF = (%q, %v), want (nil, io.EOF)", string(partial), err)
	}
}

func TestStdioRPCOversizedLineFailsPendingCallsDeterministically(t *testing.T) {
	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:       os.Args[0],
		Args:          []string{"-test.run=^TestOversizedLineHelperProcess$"},
		Dir:           t.TempDir(),
		Env:           append(os.Environ(), "GO_WANT_OVERSIZED_HELPER=1"),
		MaxLineBytes:  512,
		ShutdownGrace: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}
	defer rpc.Close(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = rpc.Call(ctx, "trigger_oversized", map[string]any{}, nil)
	if !errors.Is(err, errLineTooLong) {
		t.Fatalf("expected errLineTooLong on oversized line, got %v", err)
	}
}

func TestOversizedLineHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_OVERSIZED_HELPER") != "1" {
		return
	}
	br := bufio.NewReader(os.Stdin)
	if _, err := br.ReadBytes('\n'); err != nil {
		os.Exit(1)
	}
	// Send an unrelated notification before the oversized line so pending id=1
	// is still active when the oversized response frame arrives.
	fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"heartbeat","params":{}}`)
	fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{"blob":"%s"}}`+"\n", strings.Repeat("Z", 2048))
	// Wait briefly until stdin closes.
	_, _ = io.Copy(io.Discard, br)
	os.Exit(0)
}

func TestRedactedTailBufferAcrossChunkBoundaries(t *testing.T) {
	const secret = "chmp_split_boundary_token_987654321"
	buf := newRedactedTailBuffer(64, newSecretRedactor(secret))

	// 1. Live snapshot while stream is still open MUST return committed output
	//    only — never flushing an undecided secret prefix!
	_, _ = buf.Write([]byte("prefix error: token=" + secret[:12]))
	liveSnap := buf.String()
	if strings.Contains(liveSnap, secret[:6]) {
		t.Fatalf("live stderr snapshot leaked held secret prefix: %q", liveSnap)
	}
	if liveSnap != "prefix error: token=" {
		t.Fatalf("live stderr snapshot = %q, want %q", liveSnap, "prefix error: token=")
	}

	// Complete the secret across chunk boundary.
	_, _ = buf.Write([]byte(secret[12:] + " trailing\n"))

	got := buf.String()
	if strings.Contains(got, secret) {
		t.Fatalf("stderr tail leaked secret across write boundary: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") || !strings.Contains(got, "trailing") {
		t.Fatalf("unexpected redacted stderr: %q", got)
	}

	// 2. Partial multi-byte UTF-8 rune held back in live snapshot MUST NOT leak
	//    invalid UTF-8 bytes, and bounded truncation MUST advance to a rune boundary.
	utf8Buf := newRedactedTailBuffer(10, newSecretRedactor("chmp_tok"))
	runeBytes := []byte("世") // 3-byte UTF-8 rune
	_, _ = utf8Buf.Write(append([]byte("ok:"), runeBytes[:2]...))
	if live := utf8Buf.String(); live != "ok:" || !utf8.ValidString(live) {
		t.Fatalf("live snapshot leaked partial UTF-8 rune: %q", live)
	}
	_, _ = utf8Buf.Write(runeBytes[2:])
	_, _ = utf8Buf.Write([]byte(strings.Repeat("世", 12)))
	utf8Buf.Close()
	finalTail := utf8Buf.String()
	if len(finalTail) > 10 {
		t.Fatalf("final tail len=%d exceeds maxBytes=10", len(finalTail))
	}
	if !utf8.ValidString(finalTail) {
		t.Fatalf("truncated UTF-8 tail is invalid UTF-8: %q", finalTail)
	}
	if finalTail != "世世世" {
		t.Fatalf("expected 3 complete 3-byte runes (9 bytes), got %q (%d bytes)", finalTail, len(finalTail))
	}

	// 3. Verify bounded tail truncation on ASCII + Close flushing non-secret tail.
	closeBuf := newRedactedTailBuffer(64, newSecretRedactor(secret))
	_, _ = closeBuf.Write([]byte(strings.Repeat("Z", 128) + "TAIL_END"))
	_, _ = closeBuf.Write([]byte("chmp_")) // proper prefix of secret, held while open
	if strings.Contains(closeBuf.String(), "chmp_") {
		t.Fatalf("held proper prefix should not appear before Close: %q", closeBuf.String())
	}
	closeBuf.Close()
	tail := closeBuf.String()
	if len(tail) > 64 {
		t.Fatalf("tail len = %d, exceeds maxBytes=64", len(tail))
	}
	if !strings.HasSuffix(tail, "TAIL_ENDchmp_") {
		t.Fatalf("tail did not retain flushed non-secret bytes: %q", tail)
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
		"HOME=/tmp/home",
		"LC_ALL=en_US.UTF-8",
		"XDG_CONFIG_HOME=/tmp/xdg",
		"HTTPS_PROXY=http://proxy.internal:8080",
		"OPENAI_API_KEY=sk-allowed-openai",
		"ANTHROPIC_API_KEY=sk-ant-allowed",
		"GEMINI_API_KEY=gem-allowed",
		"GOOGLE_API_KEY=goog-allowed",
		"OPENCODE_CONFIG=/tmp/opencode.json",
		// Host & backend secrets that MUST be excluded by strict allowlist:
		"CONTROLHUB_MCP_URL=https://stale.example",
		"ControlHub_Personal_Token=chmp_stale_parent_secret",
		"CONTROLHUB_MCP_ALLOWED_TOOLS=run_readonly_query",
		"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1",
		"CONTROLHUB_JWT_SECRET=super-secret-jwt",
		"DATABASE_DSN=postgres://admin:secret@db.internal:5432/prod",
		"DB_PASSWORD=db-secret",
		"PGPASSWORD=pg-secret",
		"MYSQL_PWD=mysql-secret",
		"REDIS_URL=redis://:secret@redis:6379",
		"MONGO_URI=mongodb://user:pass@mongo:27017",
		"CLICKHOUSE_PASSWORD=ch-secret",
		"CREDENTIAL_ENCRYPTION_KEY=enc-secret",
		"JWT_SIGNING_KEY=jwt-secret",
		"SESSION_SECRET=sess-secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"SSH_AUTH_SOCK=/tmp/ssh.sock",
		"GITHUB_TOKEN=ghp_secret",
		"GH_TOKEN=ghp_secret2",
		"UNRELATED_HOST_SECRET=must-not-inherit",
	}

	// 1. When includeMCPEnv=false, all forbidden & non-allowlisted vars are excluded.
	stripped := buildChildEnv(base, MCPConfig{
		Command:               "/bin/controlhub-mcp",
		URL:                   "http://127.0.0.1:8080",
		PersonalToken:         "chmp_new_secret",
		AllowedTools:          []string{"list_targets"},
		AllowInsecureLoopback: true,
	}, false, []string{"EXTRA=1"})
	joined := strings.Join(stripped, "\n")
	for _, forbidden := range []string{
		"CONTROLHUB_PERSONAL_TOKEN",
		"CONTROLHUB_MCP_URL",
		"CONTROLHUB_MCP_ALLOWED_TOOLS",
		"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK",
		"CONTROLHUB_JWT_SECRET",
		"DATABASE_DSN",
		"DB_PASSWORD",
		"PGPASSWORD",
		"MYSQL_PWD",
		"REDIS_URL",
		"MONGO_URI",
		"CLICKHOUSE_PASSWORD",
		"CREDENTIAL_ENCRYPTION_KEY",
		"JWT_SIGNING_KEY",
		"SESSION_SECRET",
		"AWS_SECRET_ACCESS_KEY",
		"SSH_AUTH_SOCK",
		"GITHUB_TOKEN",
		"GH_TOKEN",
		"UNRELATED_HOST_SECRET",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("expected %s excluded by allowlist when includeMCPEnv=false:\n%s", forbidden, joined)
		}
	}
	for _, allowed := range []string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"LC_ALL=en_US.UTF-8",
		"XDG_CONFIG_HOME=/tmp/xdg",
		"HTTPS_PROXY=http://proxy.internal:8080",
		"OPENAI_API_KEY=sk-allowed-openai",
		"ANTHROPIC_API_KEY=sk-ant-allowed",
		"GEMINI_API_KEY=gem-allowed",
		"GOOGLE_API_KEY=goog-allowed",
		"OPENCODE_CONFIG=/tmp/opencode.json",
		"EXTRA=1",
	} {
		if !strings.Contains(joined, allowed) {
			t.Fatalf("expected allowlisted env %q preserved:\n%s", allowed, joined)
		}
	}

	// 2. When includeMCPEnv=true and Configured(), fresh MCP values are injected
	//    while host secrets remain strictly excluded.
	injected := buildChildEnv(base, MCPConfig{
		Command:               "/bin/controlhub-mcp",
		BinarySHA256:          strings.Repeat("a", 64),
		URL:                   "http://127.0.0.1:8080",
		PersonalToken:         "chmp_new_secret",
		AllowedTools:          []string{"list_targets", "describe_table"},
		AllowInsecureLoopback: true,
	}, true, nil)
	joinedInj := strings.Join(injected, "\n")
	for _, forbidden := range []string{
		"chmp_stale_parent_secret",
		"run_readonly_query",
		"DATABASE_DSN",
		"PGPASSWORD",
		"CONTROLHUB_JWT_SECRET",
		"AWS_SECRET_ACCESS_KEY",
	} {
		if strings.Contains(joinedInj, forbidden) {
			t.Fatalf("forbidden env %q survived into child env:\n%s", forbidden, joinedInj)
		}
	}
	for _, want := range []string{
		"CONTROLHUB_MCP_URL=http://127.0.0.1:8080",
		"CONTROLHUB_PERSONAL_TOKEN=chmp_new_secret",
		"CONTROLHUB_MCP_ALLOWED_TOOLS=list_targets,describe_table",
		"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1",
	} {
		if !strings.Contains(joinedInj, want) {
			t.Fatalf("expected %q in child env: %s", want, joinedInj)
		}
	}
}

func TestStdioRPCImmediateChildExitNoRace(t *testing.T) {
	// Spawning a child that exits immediately (exit 0) must never race
	// teardown against watcher/WaitGroup initialization under -race.
	for i := 0; i < 8; i++ {
		exitCh := make(chan error, 1)
		rpc, err := startStdioRPCClient(stdioRPCConfig{
			Command:       os.Args[0],
			Args:          []string{"-test.run=^TestImmediateExitHelperProcess$"},
			Dir:           t.TempDir(),
			Env:           append(os.Environ(), "GO_WANT_IMMEDIATE_EXIT_HELPER=1"),
			ShutdownGrace: 200 * time.Millisecond,
			OnExit: func(err error) {
				exitCh <- err
			},
		})
		if err != nil {
			t.Fatalf("iter %d startStdioRPCClient: %v", i, err)
		}
		select {
		case <-exitCh:
		case <-time.After(3 * time.Second):
			_ = rpc.Close(context.Background())
			t.Fatalf("iter %d timed out waiting for immediate child exit OnExit", i)
		}
		if err := rpc.Close(context.Background()); err != nil {
			t.Fatalf("iter %d Close: %v", i, err)
		}
	}
}

func TestImmediateExitHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_IMMEDIATE_EXIT_HELPER") != "1" {
		return
	}
	os.Exit(0)
}

func TestStdioRPCMalformedCorrelatedRepliesFailImmediately(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{name: "missing_result_and_error", reply: `{"jsonrpc":"2.0","id":1}`},
		{name: "wrong_case_result", reply: `{"jsonrpc":"2.0","id":1,"Result":{"ok":true}}`},
		{name: "duplicate_result", reply: `{"jsonrpc":"2.0","id":1,"result":{"a":1},"result":{"a":2}}`},
		{name: "empty_error_object", reply: `{"jsonrpc":"2.0","id":1,"error":{}}`},
		{name: "both_result_and_error", reply: `{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":-1,"message":"bad"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpc, err := startStdioRPCClient(stdioRPCConfig{
				Command:       os.Args[0],
				Args:          []string{"-test.run=^TestMalformedReplyHelperProcess$"},
				Dir:           t.TempDir(),
				Env:           append(os.Environ(), "GO_WANT_MALFORMED_REPLY_HELPER=1", "MALFORMED_REPLY_LINE="+tc.reply),
				ShutdownGrace: 200 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("startStdioRPCClient: %v", err)
			}
			defer rpc.Close(context.Background())

			startedAt := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = rpc.Call(ctx, "ping", map[string]any{}, nil)
			if !errors.Is(err, errMalformedRPCResponse) {
				t.Fatalf("%s: err = %v, want errMalformedRPCResponse", tc.name, err)
			}
			if elapsed := time.Since(startedAt); elapsed > 1500*time.Millisecond {
				t.Fatalf("%s: expected immediate correlated failure, took %v", tc.name, elapsed)
			}
		})
	}
}

func TestMalformedReplyHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MALFORMED_REPLY_HELPER") != "1" {
		return
	}
	br := bufio.NewReader(os.Stdin)
	if _, err := br.ReadBytes('\n'); err != nil {
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, os.Getenv("MALFORMED_REPLY_LINE"))
	_, _ = io.Copy(io.Discard, br)
	os.Exit(0)
}

func TestStdioRPCNotifyHonorsContextDeadlineWhenWriteQueueStalled(t *testing.T) {
	c := &stdioRPCClient{
		outCh:      make(chan []byte, 1),
		closingCh:  make(chan struct{}),
		writerDone: make(chan struct{}),
		done:       make(chan struct{}),
		clientCtx:  context.Background(),
	}
	// Saturate outbound frame queue so writeJSON blocks on enqueue.
	c.outCh <- []byte("{}\n")

	startedAt := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err := c.Notify(ctx, "initialized", map[string]any{})
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Notify on saturated queue err = %v, want context error", err)
	}
	if elapsed := time.Since(startedAt); elapsed > 1*time.Second {
		t.Fatalf("Notify hung past ctx deadline: %v", elapsed)
	}
}

func TestStdioRPCBrokenUncorrelatableFrameFailsTransportClosed(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{name: "truncated_json_response", reply: `{"jsonrpc":"2.0","id":1,"result":{"ok":`},
		{name: "duplicate_top_level_id", reply: `{"jsonrpc":"2.0","id":1,"id":2,"result":{"ok":true}}`},
		{name: "non_json_garbage_stdout", reply: `BROKEN STDOUT GARBAGE`},
		{name: "id_less_response", reply: `{"jsonrpc":"2.0","result":{"ok":true}}`},
		{name: "unmatched_malformed_response", reply: `{"jsonrpc":"2.0","id":999,"error":{}}`},
		{name: "trailing_garbage_after_object", reply: `{"jsonrpc":"2.0","id":1,"result":{"ok":true}} trailing`},
		{name: "unmatched_mixed_method_and_result", reply: `{"jsonrpc":"2.0","id":999,"method":"ping","result":{}}`},
		{name: "id_less_mixed_method_and_result", reply: `{"jsonrpc":"2.0","method":"ping","result":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var routed atomic.Bool
			rpc, err := startStdioRPCClient(stdioRPCConfig{
				Command:       os.Args[0],
				Args:          []string{"-test.run=^TestMalformedReplyHelperProcess$"},
				Dir:           t.TempDir(),
				Env:           append(os.Environ(), "GO_WANT_MALFORMED_REPLY_HELPER=1", "MALFORMED_REPLY_LINE="+tc.reply),
				ShutdownGrace: 200 * time.Millisecond,
				OnNotification: func(_ string, _ json.RawMessage) {
					routed.Store(true)
				},
				OnRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
					routed.Store(true)
					return map[string]any{}, nil
				},
			})
			if err != nil {
				t.Fatalf("startStdioRPCClient: %v", err)
			}
			defer rpc.Close(context.Background())

			startedAt := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = rpc.Call(ctx, "ping", map[string]any{}, nil)
			if !errors.Is(err, errMalformedRPCResponse) {
				t.Fatalf("%s: err = %v, want errMalformedRPCResponse", tc.name, err)
			}
			if elapsed := time.Since(startedAt); elapsed > 1500*time.Millisecond {
				t.Fatalf("%s: expected prompt fail-closed on broken frame, took %v", tc.name, elapsed)
			}
			if routed.Load() {
				t.Fatalf("%s: malformed frame was routed to notification/request handler", tc.name)
			}
		})
	}
}

func TestStdioRPCMixedMethodAndResponseEnvelopeRejectedAndCorrelated(t *testing.T) {
	// 1. parseRPCMessage rejects mixed envelopes carrying BOTH method and result/error.
	for _, raw := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","error":{"code":-1,"message":"x"}}`,
		`{"jsonrpc":"2.0","method":"ping","result":{}}`,
		`{"jsonrpc":"2.0","method":"ping","error":{"code":-1,"message":"x"}}`,
	} {
		if _, err := parseRPCMessage([]byte(raw), false); !errors.Is(err, errMalformedRPCResponse) {
			t.Fatalf("parseRPCMessage(%s) err = %v, want errMalformedRPCResponse", raw, err)
		}
	}

	// 2. Live transport: mixed frames carrying the pending call's id fail the
	//    pending waiter immediately and are NEVER routed to onRequest/onNotification.
	cases := []struct {
		name  string
		reply string
	}{
		{name: "mixed_method_and_result", reply: `{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`},
		{name: "mixed_method_and_error", reply: `{"jsonrpc":"2.0","id":1,"method":"ping","error":{"code":-1,"message":"x"}}`},
		{name: "mixed_method_and_wrong_case_result", reply: `{"jsonrpc":"2.0","id":1,"method":"ping","Result":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var routed atomic.Bool
			rpc, err := startStdioRPCClient(stdioRPCConfig{
				Command:       os.Args[0],
				Args:          []string{"-test.run=^TestMalformedReplyHelperProcess$"},
				Dir:           t.TempDir(),
				Env:           append(os.Environ(), "GO_WANT_MALFORMED_REPLY_HELPER=1", "MALFORMED_REPLY_LINE="+tc.reply),
				ShutdownGrace: 200 * time.Millisecond,
				OnNotification: func(_ string, _ json.RawMessage) {
					routed.Store(true)
				},
				OnRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
					routed.Store(true)
					return map[string]any{}, nil
				},
			})
			if err != nil {
				t.Fatalf("startStdioRPCClient: %v", err)
			}
			defer rpc.Close(context.Background())

			startedAt := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = rpc.Call(ctx, "ping", map[string]any{}, nil)
			if !errors.Is(err, errMalformedRPCResponse) {
				t.Fatalf("%s: err = %v, want errMalformedRPCResponse", tc.name, err)
			}
			if elapsed := time.Since(startedAt); elapsed > 1500*time.Millisecond {
				t.Fatalf("%s: expected immediate correlated failure, took %v", tc.name, elapsed)
			}
			if routed.Load() {
				t.Fatalf("%s: mixed envelope was erroneously routed to request/notification handler", tc.name)
			}
		})
	}
}

func TestStdioRPCFailedFallbackAndConcurrencyLimitTriggerOnExitAndReclaimQuota(t *testing.T) {
	newManagedRPC := func(t *testing.T, authID string) (*SessionManager, *stdioRPCClient, func()) {
		t.Helper()
		sessionCtx, sessionCancel := context.WithCancel(context.Background())

		var rpcRef *stdioRPCClient
		var handleRef *acpSessionHandle
		rt := &acpReplyFailureTestRuntime{
			id: "acp",
			onStart: func(req SessionStartRequest, cb SessionCallbacks) (*acpReplyFailureHandleWrap, error) {
				handleRef = &acpSessionHandle{
					redactor:        newSecretRedactor(),
					callbacks:       cb,
					sessionID:       req.SessionID,
					acpSessionID:    "acp_rpc_exit_1",
					activeTurnID:    "turn_rpc_exit_1",
					turnGen:         1,
					sessionCtx:      sessionCtx,
					sessionCancel:   sessionCancel,
					approvalCancels: make(map[uint64]context.CancelFunc),
					outboundSem:     make(chan struct{}, 1),
				}
				rpcRef = &stdioRPCClient{
					outCh:            make(chan []byte, 1),
					closingCh:        make(chan struct{}),
					writerDone:       make(chan struct{}),
					done:             make(chan struct{}),
					clientCtx:        sessionCtx,
					clientCancel:     sessionCancel,
					redactor:         newSecretRedactor(),
					pending:          make(map[string]chan rpcCallResult),
					reqSem:           make(chan struct{}, 1),
					onRequestPrepare: handleRef.prepareServerRequest,
					onRequest:        handleRef.handleServerRequest,
					onExit:           handleRef.handleProcessExit,
				}
				handleRef.rpc = rpcRef
				return &acpReplyFailureHandleWrap{h: handleRef}, nil
			},
		}

		mgr, err := NewSessionManager(SessionManagerConfig{
			Runtimes:           []Runtime{rt},
			MaxSessionsPerAuth: 1,
		})
		if err != nil {
			sessionCancel()
			t.Fatal(err)
		}
		if _, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: authID,
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		}); err != nil {
			mgr.CloseAll(context.Background(), "cleanup")
			sessionCancel()
			t.Fatal(err)
		}
		// Quota slot is now full (1/1): creating another session MUST fail with ErrSessionLimitReached.
		if _, err := mgr.CreateSession(context.Background(), CreateSessionParams{
			AuthSessionID: authID,
			AdapterID:     "acp",
			Action:        ActionQueryAssist,
			Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
		}); !errors.Is(err, ErrSessionLimitReached) {
			mgr.CloseAll(context.Background(), "cleanup")
			sessionCancel()
			t.Fatalf("expected ErrSessionLimitReached before teardown, got %v", err)
		}
		return mgr, rpcRef, func() {
			mgr.CloseAll(context.Background(), "done")
			sessionCancel()
		}
	}

	assertQuotaReclaimed := func(t *testing.T, mgr *SessionManager, authID string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			s2, err := mgr.CreateSession(context.Background(), CreateSessionParams{
				AuthSessionID: authID,
				AdapterID:     "acp",
				Action:        ActionQueryAssist,
				Context:       json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"query_error"}`),
			})
			if err == nil {
				_ = mgr.DeleteSession(context.Background(), authID, s2.SessionID)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("SessionManager did not fire onExit / reclaim session quota slot: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// 1. Fallback auto-decline reply (onRequest returns without calling respond)
	//    failing to enqueue on saturated outCh MUST invoke non-explicit teardown
	//    so onExit fires and SessionManager reclaims the session & quota slot!
	t.Run("fallback_reply_enqueue_timeout_triggers_onExit_and_reclaims_quota", func(t *testing.T) {
		origTimeout := approvalReplyEnqueueTimeout
		approvalReplyEnqueueTimeout = 50 * time.Millisecond
		defer func() { approvalReplyEnqueueTimeout = origTimeout }()

		mgr, rpc, cleanup := newManagedRPC(t, "auth_fallback_exit")
		defer cleanup()

		// Saturate outCh so the fallback auto-decline reply times out.
		rpc.outCh <- []byte("{}\n")

		// Malformed session/request_permission (empty options) returns
		// acpCancelledPermissionOutcome() directly without calling respond,
		// exercising jsonrpc_stdio.go's fallback !replied.Load() path.
		rawReq, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "fallback_1",
			"method":  "session/request_permission",
			"params": map[string]any{
				"sessionId": "acp_rpc_exit_1",
				"toolCall":  map[string]any{"toolCallId": "tc1", "title": "Run", "kind": "execute"},
				"options":   []any{},
			},
		})
		if fatal := rpc.handleLine(rawReq); fatal {
			t.Fatal("handleLine returned fatal=true unexpectedly")
		}

		assertQuotaReclaimed(t, mgr, "auth_fallback_exit")
	})

	// 2. Concurrency-limit rejection (-32000) failing to enqueue on saturated
	//    outCh MUST fail the transport, return fatal=true, fire onExit, and
	//    reclaim the session & quota slot!
	t.Run("concurrency_limit_rejection_on_full_outCh_triggers_onExit_and_reclaims_quota", func(t *testing.T) {
		mgr, rpc, cleanup := newManagedRPC(t, "auth_conclimit_exit")
		defer cleanup()

		// Saturate BOTH outCh and reqSem so concurrency-limit rejection cannot enqueue.
		rpc.outCh <- []byte("{}\n")
		rpc.reqSem <- struct{}{}

		rawReq, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "conclimit_1",
			"method":  "session/request_permission",
			"params":  map[string]any{},
		})
		if fatal := rpc.handleLine(rawReq); !fatal {
			t.Fatal("expected handleLine to return fatal=true when concurrency-limit error cannot enqueue")
		}

		assertQuotaReclaimed(t, mgr, "auth_conclimit_exit")
	})
}

type failingStdinRacingClose struct {
	onClose func()
}

func (f *failingStdinRacingClose) Write(_ []byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func (f *failingStdinRacingClose) Close() error {
	if f.onClose != nil {
		f.onClose()
	}
	return nil
}

// TestStdioRPCWriteErrorRacingCloseStillFiresOnExit verifies that writeLoop
// records transportFailed=true atomically under c.mu alongside writeErr so a
// racing Close() arriving right after c.mu.Unlock() (inside stdin.Close) can
// NEVER flip explicitClose=true and suppress onExit.
func TestStdioRPCWriteErrorRacingCloseStillFiresOnExit(t *testing.T) {
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()

	onExitCh := make(chan error, 1)
	var closeOnce sync.Once
	var rpc *stdioRPCClient
	closeDone := make(chan struct{})

	stdin := &failingStdinRacingClose{
		onClose: func() {
			closeOnce.Do(func() {
				// Simulate Close() racing right after writeLoop releases c.mu
				// and BEFORE writeLoop reaches c.failTransport(wErr).
				go func() {
					defer close(closeDone)
					_ = rpc.Close(context.Background())
				}()
				// Wait briefly until Close has entered c.mu / teardownOnce.
				deadline := time.Now().Add(time.Second)
				for time.Now().Before(deadline) {
					rpc.mu.Lock()
					closing := rpc.closing
					rpc.mu.Unlock()
					if closing {
						break
					}
					time.Sleep(1 * time.Millisecond)
				}
			})
		},
	}

	rpc = &stdioRPCClient{
		stdin:        stdin,
		outCh:        make(chan []byte, 4),
		closingCh:    make(chan struct{}),
		writerDone:   make(chan struct{}),
		done:         make(chan struct{}),
		clientCtx:    clientCtx,
		clientCancel: clientCancel,
		redactor:     newSecretRedactor(),
		pending:      make(map[string]chan rpcCallResult),
		reqSem:       make(chan struct{}, 2),
		onExit: func(err error) {
			onExitCh <- err
		},
	}
	rpc.writerWG.Add(1)
	go rpc.writeLoop()

	// Trigger write failure in writeLoop.
	rpc.outCh <- []byte(`{"jsonrpc":"2.0","method":"ping"}` + "\n")

	select {
	case exitErr := <-onExitCh:
		if exitErr == nil || !strings.Contains(exitErr.Error(), "broken pipe") {
			t.Fatalf("expected onExit with preserved write error, got %v", exitErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("onExit was suppressed by racing Close() after unexpected write error")
	}

	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for racing Close() to finish")
	}
}

func TestStdioRPCRound19Hardening(t *testing.T) {
	// Item 5: EnqueueReserved holds c.mu across closed-check AND non-blocking
	// outCh send, so once teardown marks closing=true it NEVER returns nil.
	t.Run("enqueue_reserved_never_returns_nil_after_teardown_closes_transport", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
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
			}
			rpc.initSendSlots()

			res, err := rpc.ReserveSend(context.Background())
			if err != nil {
				clientCancel()
				t.Fatalf("iter %d ReserveSend: %v", iter, err)
			}

			// Start teardown concurrently with EnqueueReserved.
			start := make(chan struct{})
			var enqErr error
			enqDone := make(chan struct{})
			go func() {
				defer close(enqDone)
				<-start
				enqErr = rpc.EnqueueReserved(context.Background(), res, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`+"\n"))
			}()
			teardownDone := make(chan struct{})
			go func() {
				defer close(teardownDone)
				<-start
				rpc.teardown(context.Background(), false, errTransportClosed)
			}()
			close(start)
			<-enqDone
			<-teardownDone

			// After teardown completes, any subsequent ReserveSend or EnqueueReserved MUST fail.
			if _, rErr := rpc.ReserveSend(context.Background()); rErr == nil {
				clientCancel()
				t.Fatalf("iter %d: ReserveSend succeeded after teardown", iter)
			}
			if enqErr == nil {
				// If EnqueueReserved won the c.mu race BEFORE teardown set closing=true,
				// the frame MUST actually be present in outCh (never silently dropped).
				if len(rpc.outCh) != 1 {
					clientCancel()
					t.Fatalf("iter %d: EnqueueReserved returned nil without placing frame in outCh", iter)
				}
			} else {
				// If EnqueueReserved lost the race, outCh MUST remain empty.
				if len(rpc.outCh) != 0 {
					clientCancel()
					t.Fatalf("iter %d: EnqueueReserved returned err=%v yet placed frame in outCh", iter, enqErr)
				}
			}

			// Sequential check: reserve BEFORE teardown, enqueue AFTER teardown -> MUST return error!
			clientCtx2, clientCancel2 := context.WithCancel(context.Background())
			rpc2 := &stdioRPCClient{
				outCh:        make(chan []byte, 2),
				closingCh:    make(chan struct{}),
				writerDone:   make(chan struct{}),
				done:         make(chan struct{}),
				clientCtx:    clientCtx2,
				clientCancel: clientCancel2,
				redactor:     newSecretRedactor(),
				pending:      make(map[string]chan rpcCallResult),
				reqSem:       make(chan struct{}, 2),
			}
			rpc2.initSendSlots()
			res2, err := rpc2.ReserveSend(context.Background())
			if err != nil {
				clientCancel()
				clientCancel2()
				t.Fatalf("iter %d ReserveSend2: %v", iter, err)
			}
			rpc2.teardown(context.Background(), false, errTransportClosed)
			if err := rpc2.EnqueueReserved(context.Background(), res2, []byte(`{"jsonrpc":"2.0","id":2,"result":{}}`+"\n")); err == nil {
				clientCancel()
				clientCancel2()
				t.Fatalf("iter %d: EnqueueReserved returned nil AFTER teardown closed transport", iter)
			}
			clientCancel()
			clientCancel2()
		}
	})

	// Item 7: validateStrictJSONUTF8 / strict JSON decoding rejects malformed
	// UTF-8 bytes and unpaired UTF-16 surrogates while accepting valid pairs.
	t.Run("validate_strict_json_utf8_rejects_unpaired_surrogates_and_invalid_utf8", func(t *testing.T) {
		badCases := []struct {
			name string
			raw  json.RawMessage
		}{
			{"raw_invalid_utf8", json.RawMessage([]byte("\"bad\xffutf8\""))},
			{"lone_high_surrogate", json.RawMessage(`"\uD800"`)},
			{"lone_low_surrogate", json.RawMessage(`"\uDC00"`)},
			{"high_followed_by_ascii_escape", json.RawMessage(`"\uD800\u0041"`)},
			{"reversed_surrogate_pair", json.RawMessage(`"\uDC00\uD800"`)},
			{"truncated_unicode_escape", json.RawMessage(`"\uD80"`)},
			{"surrogate_inside_object_value", json.RawMessage(`{"cmd":"echo \uD83D"}`)},
		}
		for _, tc := range badCases {
			if err := validateStrictJSONUTF8(tc.raw); err == nil {
				t.Errorf("%s: validateStrictJSONUTF8 unexpectedly succeeded for %s", tc.name, string(tc.raw))
			}
		}
		if _, err := decodeStrictJSONString(json.RawMessage(`"\uD800"`)); err == nil {
			t.Fatal("decodeStrictJSONString accepted lone high surrogate")
		}
		if _, err := decodeStrictJSONObjectFields(json.RawMessage(`{"a":"ok","b":"\uDC00"}`), []string{"a", "b"}); err == nil {
			t.Fatal("decodeStrictJSONObjectFields accepted lone low surrogate")
		}

		goodCases := []struct {
			name string
			raw  json.RawMessage
			want string
		}{
			{"valid_surrogate_pair_emoji", json.RawMessage(`"\uD83D\uDE00"`), "😀"},
			{"escaped_backslash_literal_surrogate", json.RawMessage(`"\\uD800"`), `\uD800`},
			{"valid_multibyte_utf8", json.RawMessage(`"你好世界"`), "你好世界"},
		}
		for _, tc := range goodCases {
			if err := validateStrictJSONUTF8(tc.raw); err != nil {
				t.Errorf("%s: validateStrictJSONUTF8 failed: %v", tc.name, err)
			}
			got, err := decodeStrictJSONString(tc.raw)
			if err != nil || got != tc.want {
				t.Errorf("%s: decodeStrictJSONString = (%q, %v), want (%q, nil)", tc.name, got, err, tc.want)
			}
		}
	})
}

func TestStdioRPCRound20IngressUTF8Hardening(t *testing.T) {
	// Item 6: RPC method, string id, and jsonrpc version reject unpaired surrogates
	// and invalid UTF-8 while keeping params raw for adapter-level classification.
	badFrames := []struct {
		name string
		line []byte
	}{
		{"surrogate_method", []byte(`{"jsonrpc":"2.0","method":"foo\uD800"}`)},
		{"invalid_utf8_method", []byte("{\"jsonrpc\":\"2.0\",\"method\":\"foo\xff\"}")},
		{"surrogate_string_id", []byte(`{"jsonrpc":"2.0","id":"id_\uDC00","result":{}}`)},
		{"invalid_utf8_string_id", []byte("{\"jsonrpc\":\"2.0\",\"id\":\"id_\xff\",\"result\":{}}")},
		{"surrogate_jsonrpc_version", []byte(`{"jsonrpc":"2.\uD800","method":"ping"}`)},
		{"surrogate_unknown_envelope_key", []byte(`{"jsonrpc":"2.0","method":"ping","extra\uD800":1}`)},
		{"invalid_utf8_unknown_envelope_key", []byte("{\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"extra\xff\":1}")},
	}
	for _, tc := range badFrames {
		if _, err := parseRPCMessage(tc.line, false); err == nil {
			t.Errorf("%s: parseRPCMessage unexpectedly succeeded", tc.name)
		}
	}
	// Params stays raw so adapters can still classify & mark completionCorrupted.
	msg, err := parseRPCMessage([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"x":"\uD800"}}`), false)
	if err != nil || msg == nil || msg.Method != "session/update" {
		t.Fatalf("expected raw params to pass RPC envelope intact, got (%+v, %v)", msg, err)
	}

	// Item 6: HTTP JSON ingress (decodeStrictJSONObject) returns 400 Bad Request
	// on unpaired UTF-16 surrogates and invalid UTF-8 bytes.
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"http_unpaired_surrogate", []byte(`{"code":"CHB-\uD800"}`)},
		{"http_invalid_utf8", []byte("{\"code\":\"CHB-\xff\"}")},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/pair", bytes.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		var dst struct {
			Code string `json:"code"`
		}
		status, code, _ := decodeStrictJSONObject(rec, req, MaxPairBodyBytes, &dst, "code")
		if status != http.StatusBadRequest || code != "bad_request" {
			t.Fatalf("%s: decodeStrictJSONObject = (%d, %q), want (400, bad_request)", tc.name, status, code)
		}
	}
}

type gatedPipeWriter struct {
	mu           sync.Mutex
	closed       bool
	blockMatch   string
	blockEntered chan struct{}
	releaseBlock chan struct{}
	blockOnce    sync.Once
	out          io.WriteCloser
}

func (g *gatedPipeWriter) Write(p []byte) (int, error) {
	if g.blockMatch != "" && strings.Contains(string(p), g.blockMatch) {
		g.blockOnce.Do(func() {
			close(g.blockEntered)
			<-g.releaseBlock
		})
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return g.out.Write(p)
}

func (g *gatedPipeWriter) Close() error {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	return g.out.Close()
}

func TestStdioRPCRound31DuplicateInFlightRequestID(t *testing.T) {
	// Subtest 1: Concurrent duplicate in-flight server request IDs (numeric,
	// whitespace-equivalent numeric, and string) MUST NOT invoke onRequest twice,
	// MUST NOT emit a colliding reply on the shared ID, and MUST fail the
	// transport closed with errDuplicateRPCRequestID while cancelling the first
	// in-flight handler's context.
	dupCases := []struct {
		name  string
		line1 string
		line2 string
		cap   int
	}{
		{
			name:  "duplicate_numeric_id",
			line1: `{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{"n":1}}`,
			line2: `{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{"n":2}}`,
			cap:   4,
		},
		{
			name:  "duplicate_string_id",
			line1: `{"jsonrpc":"2.0","id":"req-1","method":"session/request_permission","params":{"n":1}}`,
			line2: `{"jsonrpc":"2.0","id":"req-1","method":"session/request_permission","params":{"n":2}}`,
			cap:   4,
		},
		{
			name:  "duplicate_canonical_id_even_when_reqSem_full",
			line1: `{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{"n":1}}`,
			line2: `{"jsonrpc":"2.0","id": 1 ,"method":"session/request_permission","params":{"n":2}}`,
			cap:   1,
		},
	}

	for _, tc := range dupCases {
		t.Run(tc.name, func(t *testing.T) {
			clientCtx, clientCancel := context.WithCancel(context.Background())
			defer clientCancel()

			reqEntered := make(chan struct{})
			firstCtxCanceled := make(chan struct{})
			exitCh := make(chan error, 1)
			var calls atomic.Int32

			c := &stdioRPCClient{
				writeCh:        make(chan rpcWriteFrame, 4),
				closingCh:      make(chan struct{}),
				writerDone:     make(chan struct{}),
				done:           make(chan struct{}),
				clientCtx:      clientCtx,
				clientCancel:   clientCancel,
				redactor:       newSecretRedactor(),
				pending:        make(map[string]chan rpcCallResult),
				inFlightReqIDs: make(map[string]*inFlightReqEntry),
				reqSem:         make(chan struct{}, tc.cap),
				onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
					if calls.Add(1) == 1 {
						close(reqEntered)
					}
					<-ctx.Done()
					close(firstCtxCanceled)
					return nil, &rpcError{Code: -32000, Message: "canceled"}
				},
				onExit: func(err error) {
					select {
					case exitCh <- err:
					default:
					}
				},
			}
			c.initSendSlots()
			close(c.writerDone)

			if fatal := c.handleLine([]byte(tc.line1)); fatal {
				t.Fatal("first request unexpectedly marked fatal")
			}
			select {
			case <-reqEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for first request handler")
			}

			// Second concurrent request with the same canonical ID MUST fail closed
			// immediately without dispatching a second handler or sending a colliding reply.
			if fatal := c.handleLine([]byte(tc.line2)); !fatal {
				t.Fatal("duplicate in-flight server request ID was not rejected as fatal")
			}
			select {
			case <-firstCtxCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for first in-flight handler context cancellation")
			}
			select {
			case exitErr := <-exitCh:
				if !errors.Is(exitErr, errDuplicateRPCRequestID) {
					t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for onExit after duplicate in-flight request ID")
			}
			if gotCalls := calls.Load(); gotCalls != 1 {
				t.Fatalf("onRequest invoked %d times for duplicate in-flight ID, want 1", gotCalls)
			}
			if !errors.Is(c.TransportErr(), errDuplicateRPCRequestID) {
				t.Fatalf("TransportErr() = %v, want %v", c.TransportErr(), errDuplicateRPCRequestID)
			}
			select {
			case frame := <-c.writeCh:
				t.Fatalf("unexpected colliding reply written to writeCh on duplicate in-flight ID: %s", string(frame.data))
			default:
			}
		})
	}

	// Subtest 2 (Round 32): Backpressure duplicate rejection — even AFTER the
	// first handler goroutine has returned, while its reply is STILL queued in
	// writeCh behind a backpressured writeLoop, a duplicate request with the
	// same ID MUST be rejected with errDuplicateRPCRequestID!
	t.Run("backpressure_duplicate_rejected_while_reply_queued_in_writeCh", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		pr, pw := io.Pipe()
		defer pr.Close()
		blockerEntered := make(chan struct{})
		releaseBlocker := make(chan struct{})
		gw := &gatedPipeWriter{
			blockMatch:   "blocker_frame",
			blockEntered: blockerEntered,
			releaseBlock: releaseBlocker,
			out:          pw,
		}
		go func() {
			_, _ = io.Copy(io.Discard, pr)
		}()

		var calls atomic.Int32
		exitCh := make(chan error, 1)
		c := &stdioRPCClient{
			stdin:          gw,
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
				calls.Add(1)
				return map[string]any{"ok": true}, nil
			},
			onExit: func(err error) {
				select {
				case exitCh <- err:
				default:
				}
			},
		}
		c.initSendSlots()
		c.writerWG.Add(1)
		go c.writeLoop()

		// 1. Stall writeLoop on a blocker notification frame.
		if err := c.Notify(context.Background(), "blocker_frame", nil); err != nil {
			t.Fatalf("Notify blocker: %v", err)
		}
		select {
		case <-blockerEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for writeLoop to stall on blocker_frame")
		}

		// 2. Dispatch Request 1 ("bp-1"); wait until its handler goroutine finishes
		//    and returns completely, while its reply sits queued inside c.writeCh!
		line := []byte(`{"jsonrpc":"2.0","id":"bp-1","method":"session/request_permission","params":{}}`)
		if fatal := c.handleLine(line); fatal {
			close(releaseBlocker)
			t.Fatal("first request unexpectedly marked fatal")
		}
		c.reqWG.Wait()
		if len(c.writeCh) != 1 {
			close(releaseBlocker)
			t.Fatalf("expected 1 queued reply in writeCh under backpressure, got %d", len(c.writeCh))
		}

		// 3. Duplicate Request 2 ("bp-1") arrives while reply 1 is STILL queued in
		//    writeCh -> MUST fail closed with errDuplicateRPCRequestID!
		fatal := c.handleLine(line)
		close(releaseBlocker)
		if !fatal {
			t.Fatal("duplicate request while reply queued under backpressure was NOT rejected as fatal")
		}
		select {
		case exitErr := <-exitCh:
			if !errors.Is(exitErr, errDuplicateRPCRequestID) {
				t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for onExit")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("onRequest invoked %d times under backpressure duplicate, want 1", got)
		}
	})

	// Subtest 3 (Round 32): Immediate wire-order sequential reuse — the peer
	// reads reply 1 from the pipe and IMMEDIATELY reuses the exact same ID even
	// while Handler 1 is STILL blocked inside onRequest after calling respond!
	// MUST succeed with zero false protocol error and Handler 1's later return
	// MUST NOT delete Handler 2's inFlightReqIDs entry.
	t.Run("immediate_wire_order_sequential_reuse_while_first_handler_still_blocked", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close()

		holdHandler1 := make(chan struct{})
		handler1Replied := make(chan struct{})
		var calls atomic.Int32

		c := &stdioRPCClient{
			stdin:          pw,
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
				n := calls.Add(1)
				if n == 1 {
					if respond := rpcResponder(ctx); respond != nil {
						_ = respond(ctx, map[string]any{"ok": 1}, nil)
					}
					close(handler1Replied)
					// Stay blocked inside onRequest long after sending reply 1!
					<-holdHandler1
					return nil, nil
				}
				return map[string]any{"ok": n}, nil
			},
		}
		c.initSendSlots()
		c.writerWG.Add(1)
		go c.writeLoop()
		defer func() {
			close(holdHandler1)
			_ = c.Close(context.Background())
		}()

		br := bufio.NewReader(pr)
		line := []byte(`{"jsonrpc":"2.0","id":"reuse-1","method":"session/request_permission","params":{}}`)

		// 1. Send Request 1; wait for reply 1 to arrive on the wire (peer pipe).
		if fatal := c.handleLine(line); fatal {
			t.Fatal("request 1 unexpectedly failed")
		}
		<-handler1Replied
		reply1, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read reply 1: %v", err)
		}
		if !strings.Contains(reply1, `"ok":1`) {
			t.Fatalf("reply 1 = %q, want ok:1", reply1)
		}

		// 2. Handler 1 is STILL blocked on holdHandler1! Immediately send Request 2
		//    with the EXACT same ID ("reuse-1") -> MUST succeed with zero false error!
		if fatal := c.handleLine(line); fatal {
			t.Fatalf("immediate sequential reuse after wire reply falsely failed (TransportErr=%v)", c.TransportErr())
		}
		reply2, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read reply 2: %v", err)
		}
		if !strings.Contains(reply2, `"ok":2`) {
			t.Fatalf("reply 2 = %q, want ok:2", reply2)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls = %d, want 2", got)
		}
	})

	// Subtest 4 (Round 32): Duplicate detection on busy (-32000) and
	// unsupported-version (-32600) reply paths!
	t.Run("duplicate_detection_on_busy_and_unsupported_version_paths", func(t *testing.T) {
		// Case A: Duplicate while busy (-32000) reply is queued behind backpressure.
		t.Run("busy_32000_backpressured_duplicate", func(t *testing.T) {
			clientCtx, clientCancel := context.WithCancel(context.Background())
			defer clientCancel()

			pr, pw := io.Pipe()
			defer pr.Close()
			blockerEntered := make(chan struct{})
			releaseBlocker := make(chan struct{})
			gw := &gatedPipeWriter{
				blockMatch:   "blocker_busy",
				blockEntered: blockerEntered,
				releaseBlock: releaseBlocker,
				out:          pw,
			}
			go func() { _, _ = io.Copy(io.Discard, pr) }()

			reqEntered := make(chan struct{})
			exitCh := make(chan error, 1)
			c := &stdioRPCClient{
				stdin:          gw,
				writeCh:        make(chan rpcWriteFrame, 8),
				closingCh:      make(chan struct{}),
				writerDone:     make(chan struct{}),
				done:           make(chan struct{}),
				clientCtx:      clientCtx,
				clientCancel:   clientCancel,
				redactor:       newSecretRedactor(),
				pending:        make(map[string]chan rpcCallResult),
				inFlightReqIDs: make(map[string]*inFlightReqEntry),
				reqSem:         make(chan struct{}, 1), // cap=1 so second distinct ID hits -32000 busy
				onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
					close(reqEntered)
					<-ctx.Done()
					return nil, &rpcError{Code: -32000, Message: "canceled"}
				},
				onExit: func(err error) {
					select {
					case exitCh <- err:
					default:
					}
				},
			}
			c.initSendSlots()
			c.writerWG.Add(1)
			go c.writeLoop()

			if err := c.Notify(context.Background(), "blocker_busy", nil); err != nil {
				t.Fatalf("Notify blocker: %v", err)
			}
			<-blockerEntered

			// Fill the sole reqSem slot with "hold-1".
			if fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":"hold-1","method":"m","params":{}}`)); fatal {
				close(releaseBlocker)
				t.Fatal("hold-1 failed")
			}
			<-reqEntered

			// First "busy-id" hits reqSem full -> queues -32000 in writeCh and reserves "s:busy-id".
			busyLine := []byte(`{"jsonrpc":"2.0","id":"busy-id","method":"m","params":{}}`)
			if fatal := c.handleLine(busyLine); fatal {
				close(releaseBlocker)
				t.Fatal("first busy-id unexpectedly marked fatal")
			}

			// Second "busy-id" while the first -32000 reply is still queued -> MUST fail with errDuplicateRPCRequestID!
			fatal := c.handleLine(busyLine)
			close(releaseBlocker)
			if !fatal {
				t.Fatal("duplicate busy-id while -32000 reply queued was NOT rejected")
			}
			select {
			case exitErr := <-exitCh:
				if !errors.Is(exitErr, errDuplicateRPCRequestID) {
					t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for onExit")
			}
		})

		// Case B: Unsupported jsonrpc version (-32600) colliding with an in-flight ID.
		t.Run("unsupported_version_32600_colliding_with_in_flight_id", func(t *testing.T) {
			clientCtx, clientCancel := context.WithCancel(context.Background())
			defer clientCancel()

			reqEntered := make(chan struct{})
			exitCh := make(chan error, 1)
			c := &stdioRPCClient{
				writeCh:        make(chan rpcWriteFrame, 8),
				closingCh:      make(chan struct{}),
				writerDone:     make(chan struct{}),
				done:           make(chan struct{}),
				clientCtx:      clientCtx,
				clientCancel:   clientCancel,
				redactor:       newSecretRedactor(),
				pending:        make(map[string]chan rpcCallResult),
				inFlightReqIDs: make(map[string]*inFlightReqEntry),
				reqSem:         make(chan struct{}, 4),
				onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
					close(reqEntered)
					<-ctx.Done()
					return nil, &rpcError{Code: -32000, Message: "canceled"}
				},
				onExit: func(err error) {
					select {
					case exitCh <- err:
					default:
					}
				},
			}
			c.initSendSlots()
			close(c.writerDone)

			if fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":"ver-1","method":"m","params":{}}`)); fatal {
				t.Fatal("first request failed")
			}
			<-reqEntered

			// Unsupported jsonrpc version ("1.0") reusing in-flight ID "ver-1" MUST fail
			// closed with errDuplicateRPCRequestID and NEVER enqueue a colliding -32600 reply!
			if fatal := c.handleLine([]byte(`{"jsonrpc":"1.0","id":"ver-1","method":"m","params":{}}`)); !fatal {
				t.Fatal("unsupported-version request colliding with in-flight ID was NOT rejected")
			}
			select {
			case exitErr := <-exitCh:
				if !errors.Is(exitErr, errDuplicateRPCRequestID) {
					t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for onExit")
			}
			select {
			case frame := <-c.writeCh:
				t.Fatalf("unexpected colliding -32600 reply enqueued on in-flight ID: %s", string(frame.data))
			default:
			}
		})

		// Case C: Duplicate while unsupported-version (-32600) reply is queued behind backpressure.
		t.Run("unsupported_version_32600_backpressured_duplicate", func(t *testing.T) {
			clientCtx, clientCancel := context.WithCancel(context.Background())
			defer clientCancel()

			pr, pw := io.Pipe()
			defer pr.Close()
			blockerEntered := make(chan struct{})
			releaseBlocker := make(chan struct{})
			gw := &gatedPipeWriter{
				blockMatch:   "blocker_ver",
				blockEntered: blockerEntered,
				releaseBlock: releaseBlocker,
				out:          pw,
			}
			go func() { _, _ = io.Copy(io.Discard, pr) }()

			exitCh := make(chan error, 1)
			c := &stdioRPCClient{
				stdin:          gw,
				writeCh:        make(chan rpcWriteFrame, 8),
				closingCh:      make(chan struct{}),
				writerDone:     make(chan struct{}),
				done:           make(chan struct{}),
				clientCtx:      clientCtx,
				clientCancel:   clientCancel,
				redactor:       newSecretRedactor(),
				pending:        make(map[string]chan rpcCallResult),
				inFlightReqIDs: make(map[string]*inFlightReqEntry),
				reqSem:         make(chan struct{}, 4),
				onExit: func(err error) {
					select {
					case exitCh <- err:
					default:
					}
				},
			}
			c.initSendSlots()
			c.writerWG.Add(1)
			go c.writeLoop()

			if err := c.Notify(context.Background(), "blocker_ver", nil); err != nil {
				t.Fatalf("Notify blocker: %v", err)
			}
			<-blockerEntered

			verLine := []byte(`{"jsonrpc":"1.0","id":"ver-bp","method":"m","params":{}}`)
			if fatal := c.handleLine(verLine); fatal {
				close(releaseBlocker)
				t.Fatal("first unsupported-version request unexpectedly marked fatal")
			}
			fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":"ver-bp","method":"m","params":{}}`))
			close(releaseBlocker)
			if !fatal {
				t.Fatal("duplicate request while -32600 reply queued behind backpressure was NOT rejected")
			}
			select {
			case exitErr := <-exitCh:
				if !errors.Is(exitErr, errDuplicateRPCRequestID) {
					t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for onExit")
			}
		})
	})
}

func TestStdioRPCRound33BlockedOwnReplyWriteKeepsIDReserved(t *testing.T) {
	// Round-33 Item 3: Even AFTER writeLoop pops a reply frame from writeCh,
	// if c.stdin.Write blocks on the reply's OWN JSON body (before '\n'),
	// the request ID MUST stay reserved in c.inFlightReqIDs so a duplicate
	// request with the same ID fails the transport closed with
	// errDuplicateRPCRequestID without invoking onRequest a second time!
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()

	pr, pw := io.Pipe()
	defer pr.Close()
	ownReplyBlocked := make(chan struct{})
	releaseOwnReply := make(chan struct{})
	gw := &gatedPipeWriter{
		blockMatch:   "own_reply_body_sentinel",
		blockEntered: ownReplyBlocked,
		releaseBlock: releaseOwnReply,
		out:          pw,
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()

	var calls atomic.Int32
	exitCh := make(chan error, 1)
	c := &stdioRPCClient{
		stdin:          gw,
		writeCh:        make(chan rpcWriteFrame, 8),
		closingCh:      make(chan struct{}),
		writerDone:     make(chan struct{}),
		done:           make(chan struct{}),
		clientCtx:      clientCtx,
		clientCancel:   clientCancel,
		redactor:       newSecretRedactor(),
		pending:        make(map[string]chan rpcCallResult),
		inFlightReqIDs: make(map[string]*inFlightReqEntry),
		reqSem:         make(chan struct{}, 4),
		onRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
			calls.Add(1)
			return map[string]any{"marker": "own_reply_body_sentinel"}, nil
		},
		onExit: func(err error) {
			select {
			case exitCh <- err:
			default:
			}
		},
	}
	c.initSendSlots()
	c.writerWG.Add(1)
	go c.writeLoop()

	line := []byte(`{"jsonrpc":"2.0","id":"own-1","method":"session/request_permission","params":{}}`)
	if fatal := c.handleLine(line); fatal {
		close(releaseOwnReply)
		t.Fatal("first request unexpectedly marked fatal")
	}
	// Wait until writeLoop has popped the reply frame from writeCh AND entered
	// c.stdin.Write on the reply's OWN JSON body (before '\n').
	select {
	case <-ownReplyBlocked:
	case <-time.After(2 * time.Second):
		close(releaseOwnReply)
		t.Fatal("timed out waiting for writeLoop to block inside reply's own stdin.Write")
	}
	// Confirm writeCh is empty (reply frame was already popped by writeLoop).
	if len(c.writeCh) != 0 {
		close(releaseOwnReply)
		t.Fatalf("expected writeCh empty while blocked in own stdin.Write, got len=%d", len(c.writeCh))
	}

	// Duplicate request arriving while reply 1's OWN body write is blocked MUST
	// be rejected as errDuplicateRPCRequestID!
	fatal := c.handleLine(line)
	close(releaseOwnReply)
	if !fatal {
		t.Fatal("duplicate request during blocked own-reply stdin.Write was NOT rejected")
	}
	select {
	case exitErr := <-exitCh:
		if !errors.Is(exitErr, errDuplicateRPCRequestID) {
			t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onExit")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("onRequest invoked %d times during blocked own-reply write, want 1", got)
	}
}

func TestStdioRPCRound33NullRequestID(t *testing.T) {
	// Round-33 Item 5: Explicit "id": null on incoming requests (valid in ACP v1)
	// MUST be dispatched as a request echoing "id": null without terminating an
	// active pending outbound Call, while concurrent duplicate "id": null
	// requests still fail closed with errDuplicateRPCRequestID.
	t.Run("explicit_null_request_handled_without_breaking_pending_call", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		pr, pw := io.Pipe()
		defer pr.Close()
		defer pw.Close()

		var reqCount atomic.Int32
		c := &stdioRPCClient{
			stdin:          pw,
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(_ context.Context, method string, _ json.RawMessage) (any, *rpcError) {
				n := reqCount.Add(1)
				return map[string]any{"method": method, "seq": n}, nil
			},
		}
		c.initSendSlots()
		c.writerWG.Add(1)
		go c.writeLoop()
		defer func() { _ = c.Close(context.Background()) }()

		br := bufio.NewReader(pr)

		// Register an active pending outbound call (simulating ACP session/prompt).
		callKey, resCh, err := c.startCall(context.Background(), "session/prompt", map[string]any{"prompt": "hi"})
		if err != nil {
			t.Fatalf("startCall: %v", err)
		}
		promptWire, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read prompt wire: %v", err)
		}
		var promptFrame struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal([]byte(promptWire), &promptFrame)

		// Send two sequential requests with explicit "id": null while prompt is pending.
		for seq := 1; seq <= 2; seq++ {
			if fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":null,"method":"acp/ping","params":{}}`)); fatal {
				t.Fatalf("explicit id:null request #%d unexpectedly killed transport (TransportErr=%v)", seq, c.TransportErr())
			}
			replyWire, rErr := br.ReadString('\n')
			if rErr != nil {
				t.Fatalf("read id:null reply #%d: %v", seq, rErr)
			}
			var resp struct {
				ID     json.RawMessage `json:"id"`
				Result struct {
					Method string `json:"method"`
					Seq    int    `json:"seq"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(replyWire), &resp); err != nil {
				t.Fatalf("unmarshal id:null reply #%d (%q): %v", seq, replyWire, err)
			}
			if string(bytes.TrimSpace(resp.ID)) != "null" {
				t.Fatalf("reply #%d id = %q, want literal null (wire=%q)", seq, string(resp.ID), replyWire)
			}
			if resp.Result.Method != "acp/ping" || resp.Result.Seq != seq {
				t.Fatalf("reply #%d result = %+v, want acp/ping seq=%d", seq, resp.Result, seq)
			}
		}

		// Verify the pending outbound call is STILL alive and completes cleanly!
		promptReply, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      promptFrame.ID,
			"result":  map[string]any{"stopReason": "end_turn"},
		})
		if fatal := c.handleLine(promptReply); fatal {
			t.Fatalf("prompt completion unexpectedly fatal for key %s", callKey)
		}
		select {
		case res := <-resCh:
			if res.err != nil {
				t.Fatalf("pending prompt failed after id:null requests: %v", res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for pending prompt result")
		}
	})

	t.Run("duplicate_concurrent_null_request_ids_fail_closed", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		reqEntered := make(chan struct{})
		exitCh := make(chan error, 1)
		var calls atomic.Int32
		c := &stdioRPCClient{
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
				if calls.Add(1) == 1 {
					close(reqEntered)
				}
				<-ctx.Done()
				return nil, &rpcError{Code: -32000, Message: "canceled"}
			},
			onExit: func(err error) {
				select {
				case exitCh <- err:
				default:
				}
			},
		}
		c.initSendSlots()
		close(c.writerDone)

		line := []byte(`{"jsonrpc":"2.0","id":null,"method":"session/request_permission","params":{}}`)
		if fatal := c.handleLine(line); fatal {
			t.Fatal("first id:null request unexpectedly fatal")
		}
		<-reqEntered

		if fatal := c.handleLine(line); !fatal {
			t.Fatal("duplicate concurrent id:null request was NOT rejected")
		}
		select {
		case exitErr := <-exitCh:
			if !errors.Is(exitErr, errDuplicateRPCRequestID) {
				t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for onExit")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("onRequest invoked %d times for duplicate id:null, want 1", got)
		}
	})
}

type blockingCloseWriteCloser struct {
	writeEntered chan struct{}
	closeEntered chan struct{}
	unblockIO    chan struct{}
	writeOnce    sync.Once
	closeOnce    sync.Once
}

func (b *blockingCloseWriteCloser) Write(_ []byte) (int, error) {
	b.writeOnce.Do(func() { close(b.writeEntered) })
	<-b.unblockIO
	return 0, io.ErrClosedPipe
}

func (b *blockingCloseWriteCloser) Close() error {
	b.closeOnce.Do(func() { close(b.closeEntered) })
	<-b.unblockIO
	return nil
}

func TestStdioRPCRound34StalledStdinCloseDoesNotDeadlockTeardown(t *testing.T) {
	// Round-34 Item 2: Simulate Go 1.26 Windows anonymous pipe behavior
	// (golang/go#64482) where stdin.Close() blocks indefinitely while writeLoop
	// is blocked inside stdin.Write() until child/Job Object termination closes
	// the remote pipe end. Neither failTransport nor teardown may deadlock ahead
	// of child termination!
	for _, explicit := range []bool{false, true} {
		name := "non_explicit_failTransport_and_teardown"
		if explicit {
			name = "explicit_close"
		}
		t.Run(name, func(t *testing.T) {
			clientCtx, clientCancel := context.WithCancel(context.Background())
			defer clientCancel()

			mockStdin := &blockingCloseWriteCloser{
				writeEntered: make(chan struct{}),
				closeEntered: make(chan struct{}),
				unblockIO:    make(chan struct{}),
			}
			terminateReached := make(chan struct{})
			var termOnce sync.Once

			c := &stdioRPCClient{
				stdin:          mockStdin,
				writeCh:        make(chan rpcWriteFrame, 4),
				closingCh:      make(chan struct{}),
				stdinCloseDone: make(chan struct{}),
				writerDone:     make(chan struct{}),
				done:           make(chan struct{}),
				clientCtx:      clientCtx,
				clientCancel:   clientCancel,
				redactor:       newSecretRedactor(),
				pending:        make(map[string]chan rpcCallResult),
				inFlightReqIDs: make(map[string]*inFlightReqEntry),
				reqSem:         make(chan struct{}, 2),
				beforeTerminateChild: func() {
					termOnce.Do(func() {
						close(terminateReached)
						// Simulate TerminateJobObject killing child and unblocking pipe I/O.
						close(mockStdin.unblockIO)
					})
				},
			}
			c.initSendSlots()
			c.writerWG.Add(1)
			go c.writeLoop()

			// Stall writeLoop inside mockStdin.Write.
			if err := c.Notify(context.Background(), "stall", nil); err != nil {
				t.Fatalf("Notify: %v", err)
			}
			select {
			case <-mockStdin.writeEntered:
			case <-time.After(2 * time.Second):
				close(mockStdin.unblockIO)
				t.Fatal("timed out waiting for writeLoop to block inside stdin.Write")
			}

			if !explicit {
				// failTransport MUST return immediately without deadlocking on stdin.Close().
				failDone := make(chan struct{})
				go func() {
					c.failTransport(errTransportClosed)
					close(failDone)
				}()
				select {
				case <-failDone:
				case <-time.After(500 * time.Millisecond):
					close(mockStdin.unblockIO)
					t.Fatal("failTransport deadlocked on stalled stdin.Close()")
				}
				select {
				case <-mockStdin.closeEntered:
				case <-time.After(500 * time.Millisecond):
					close(mockStdin.unblockIO)
					t.Fatal("expected closeStdinNonBlocking goroutine to invoke stdin.Close()")
				}

				teardownDone := make(chan struct{})
				go func() {
					c.teardown(context.Background(), false, errTransportClosed)
					close(teardownDone)
				}()
				select {
				case <-terminateReached:
				case <-time.After(500 * time.Millisecond):
					close(mockStdin.unblockIO)
					t.Fatal("teardown deadlocked on stalled stdin.Close() ahead of child termination")
				}
				select {
				case <-teardownDone:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for teardown completion after child termination unblocked pipe")
				}
			} else {
				closeDone := make(chan struct{})
				go func() {
					_ = c.Close(context.Background())
					close(closeDone)
				}()
				select {
				case <-terminateReached:
				case <-time.After(1 * time.Second):
					close(mockStdin.unblockIO)
					t.Fatal("explicit Close deadlocked on stalled stdin.Close() ahead of child termination")
				}
				select {
				case <-closeDone:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for Close completion after child termination unblocked pipe")
				}
			}

			select {
			case <-c.stdinCloseDone:
			case <-time.After(1 * time.Second):
				t.Fatal("expected stdinCloseDone closed after pipe unblocked")
			}
		})
	}
}

func TestStdioRPCRound34NumericRPCIDCanonicalization(t *testing.T) {
	t.Run("canonical_numeric_equivalences_and_dos_bounds", func(t *testing.T) {
		groups := []struct {
			want   string
			inputs []string
		}{
			{"n:1", []string{`1`, `1.0`, `1e0`, `1E+0`, `1.00e0`, ` 1 `}},
			{"n:100", []string{`100`, `100.0`, `1e2`, `1E+2`, `1000e-1`}},
			{"n:0", []string{`0`, `-0`, `0.0`, `-0.0`, `-0e5`, `0e+10`}},
			{"n:3/2", []string{`1.5`, `15e-1`, `1.500`, `0.15e1`}},
			{"n:-42", []string{`-42`, `-42.0`, `-4.2e1`}},
		}
		for _, g := range groups {
			for _, raw := range g.inputs {
				got, err := canonicalRPCID(json.RawMessage(raw))
				if err != nil || got != g.want {
					t.Fatalf("canonicalRPCID(%s) = (%q, %v), want (%q, nil)", raw, got, err, g.want)
				}
			}
		}

		// Extreme exponents, oversized numeric tokens, and invalid RFC 8259 numbers
		// MUST be rejected cleanly without big.Rat CPU/memory DoS.
		badNums := []string{
			`1e9999999`,
			`1e1025`,
			`1e-1025`,
			`01`,
			`+1`,
			`1.`,
			`.5`,
			`1e`,
			`1e+`,
			strings.Repeat("9", maxRPCNumericIDLen+1),
		}
		for _, bad := range badNums {
			if got, err := canonicalRPCID(json.RawMessage(bad)); err == nil {
				t.Fatalf("canonicalRPCID(%q) unexpectedly succeeded with %q, want error", bad, got)
			}
		}
	})

	t.Run("equivalent_numeric_duplicate_in_flight_requests_rejected", func(t *testing.T) {
		pairs := []struct {
			name string
			id1  string
			id2  string
		}{
			{"1_vs_1.0", `1`, `1.0`},
			{"1_vs_1e0", `1`, `1e0`},
			{"100_vs_1e2", `100`, `1e2`},
			{"0_vs_-0.0", `0`, `-0.0`},
		}
		for _, tc := range pairs {
			t.Run(tc.name, func(t *testing.T) {
				clientCtx, clientCancel := context.WithCancel(context.Background())
				defer clientCancel()

				reqEntered := make(chan struct{})
				exitCh := make(chan error, 1)
				var calls atomic.Int32

				c := &stdioRPCClient{
					writeCh:        make(chan rpcWriteFrame, 4),
					closingCh:      make(chan struct{}),
					writerDone:     make(chan struct{}),
					done:           make(chan struct{}),
					clientCtx:      clientCtx,
					clientCancel:   clientCancel,
					redactor:       newSecretRedactor(),
					pending:        make(map[string]chan rpcCallResult),
					inFlightReqIDs: make(map[string]*inFlightReqEntry),
					reqSem:         make(chan struct{}, 4),
					onRequest: func(ctx context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
						if calls.Add(1) == 1 {
							close(reqEntered)
						}
						<-ctx.Done()
						return nil, &rpcError{Code: -32000, Message: "canceled"}
					},
					onExit: func(err error) {
						select {
						case exitCh <- err:
						default:
						}
					},
				}
				c.initSendSlots()
				close(c.writerDone)

				l1 := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"m","params":{}}`, tc.id1)
				l2 := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"m","params":{}}`, tc.id2)
				if fatal := c.handleLine([]byte(l1)); fatal {
					t.Fatalf("first request (%s) unexpectedly fatal", tc.id1)
				}
				<-reqEntered
				if fatal := c.handleLine([]byte(l2)); !fatal {
					t.Fatalf("equivalent numeric duplicate (%s vs %s) was NOT rejected", tc.id1, tc.id2)
				}
				select {
				case exitErr := <-exitCh:
					if !errors.Is(exitErr, errDuplicateRPCRequestID) {
						t.Fatalf("onExit err = %v, want %v", exitErr, errDuplicateRPCRequestID)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for onExit")
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("onRequest invoked %d times for equivalent numeric duplicate, want 1", got)
				}
			})
		}
	})

	t.Run("equivalent_numeric_response_correlates_outbound_call", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		c := &stdioRPCClient{
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
		}
		c.initSendSlots()

		// Outbound Call 1 -> id: 1, reply arrives with "id": 1.0.
		_, resCh1, err := c.startCall(context.Background(), "ping", nil)
		if err != nil {
			t.Fatalf("startCall 1: %v", err)
		}
		<-c.writeCh
		c.returnSendSlot()
		if fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":1.0,"result":{"pong":1}}`)); fatal {
			t.Fatal("response with id:1.0 unexpectedly fatal")
		}
		select {
		case res := <-resCh1:
			if res.err != nil || !strings.Contains(string(res.result), `"pong":1`) {
				t.Fatalf("call 1 result = (%s, %v), want pong:1", string(res.result), res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for call 1 response correlated via id:1.0")
		}

		// Outbound Call 2 -> id: 2, reply arrives with "id": 2e0.
		_, resCh2, err := c.startCall(context.Background(), "ping", nil)
		if err != nil {
			t.Fatalf("startCall 2: %v", err)
		}
		<-c.writeCh
		c.returnSendSlot()
		if fatal := c.handleLine([]byte(`{"jsonrpc":"2.0","id":2e0,"result":{"pong":2}}`)); fatal {
			t.Fatal("response with id:2e0 unexpectedly fatal")
		}
		select {
		case res := <-resCh2:
			if res.err != nil || !strings.Contains(string(res.result), `"pong":2`) {
				t.Fatalf("call 2 result = (%s, %v), want pong:2", string(res.result), res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for call 2 response correlated via id:2e0")
		}
	})
}

type newlineGatedPipeWriter struct {
	mu             sync.Mutex
	closed         bool
	sawBody        bool
	bodyMatch      string
	newlineBlocked chan struct{}
	releaseNewline chan struct{}
	blockOnce      sync.Once
	out            io.WriteCloser
}

func (g *newlineGatedPipeWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	if g.bodyMatch != "" && strings.Contains(string(p), g.bodyMatch) {
		g.sawBody = true
	}
	shouldBlock := g.sawBody && len(p) == 1 && p[0] == '\n'
	g.mu.Unlock()

	if shouldBlock {
		g.blockOnce.Do(func() {
			close(g.newlineBlocked)
			<-g.releaseNewline
		})
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return g.out.Write(p)
}

func (g *newlineGatedPipeWriter) Close() error {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	return g.out.Close()
}

func TestStdioRPCRound35BlockedFinalNewlinePreventsDuplicateDispatch(t *testing.T) {
	// Round-35 Item 2: If writeLoop wrote the JSON body of Reply #1 and stalls
	// specifically on the final 1-byte '\n', Request #2 with the same canonical
	// ID MUST NOT dispatch while '\n' is unwritten. Once '\n' succeeds, Request
	// #2 dispatches cleanly; if the transport fails/closes instead, Request #2
	// is NEVER dispatched.
	t.Run("dispatches_only_after_final_newline_completes", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		pr, pw := io.Pipe()
		defer pr.Close()
		nlBlocked := make(chan struct{})
		releaseNL := make(chan struct{})
		gw := &newlineGatedPipeWriter{
			bodyMatch:      "nl_reply_1",
			newlineBlocked: nlBlocked,
			releaseNewline: releaseNL,
			out:            pw,
		}
		replyLines := make(chan string, 4)
		go func() {
			br := bufio.NewReader(pr)
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				replyLines <- line
			}
		}()

		var calls atomic.Int32
		c := &stdioRPCClient{
			stdin:          gw,
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
				n := calls.Add(1)
				return map[string]any{"seq": n, "marker": fmt.Sprintf("nl_reply_%d", n)}, nil
			},
		}
		c.initSendSlots()
		c.writerWG.Add(1)
		go c.writeLoop()
		defer func() {
			_ = c.Close(context.Background())
		}()

		line := []byte(`{"jsonrpc":"2.0","id":"nl-same","method":"session/request_permission","params":{}}`)
		if fatal := c.handleLine(line); fatal {
			close(releaseNL)
			t.Fatal("first request unexpectedly fatal")
		}
		select {
		case <-nlBlocked:
		case <-time.After(2 * time.Second):
			close(releaseNL)
			t.Fatal("timed out waiting for writeLoop to block on final newline")
		}

		// Send Request #2 with the SAME ID while Reply #1's final '\n' is stalled.
		handle2Done := make(chan bool, 1)
		go func() {
			handle2Done <- c.handleLine(line)
		}()

		// Give goroutine time to reach the flushing wait; Request #2 MUST NOT run yet.
		select {
		case fatal := <-handle2Done:
			close(releaseNL)
			t.Fatalf("handleLine for duplicate ID returned early while '\\n' blocked (fatal=%v, calls=%d)", fatal, calls.Load())
		case <-time.After(80 * time.Millisecond):
		}
		if got := calls.Load(); got != 1 {
			close(releaseNL)
			t.Fatalf("onRequest invoked %d times while Reply #1 '\\n' was blocked, want 1", got)
		}

		// Now unblock Reply #1's final '\n': Reply #1 completes, THEN Request #2 dispatches!
		close(releaseNL)

		select {
		case fatal := <-handle2Done:
			if fatal {
				t.Fatal("second request unexpectedly fatal after Reply #1 newline completed")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for second request to dispatch after newline unblocked")
		}

		var got1, got2 string
		select {
		case got1 = <-replyLines:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out reading reply 1")
		}
		select {
		case got2 = <-replyLines:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out reading reply 2")
		}
		if !strings.Contains(got1, `"nl_reply_1"`) || !strings.Contains(got2, `"nl_reply_2"`) {
			t.Fatalf("unexpected reply ordering: got1=%q got2=%q", got1, got2)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("onRequest calls = %d, want 2", got)
		}
	})

	t.Run("write_error_on_final_newline_never_dispatches_waiting_duplicate", func(t *testing.T) {
		clientCtx, clientCancel := context.WithCancel(context.Background())
		defer clientCancel()

		pr, pw := io.Pipe()
		defer pr.Close()
		nlBlocked := make(chan struct{})
		releaseNL := make(chan struct{})
		gw := &newlineGatedPipeWriter{
			bodyMatch:      "nl_err_reply",
			newlineBlocked: nlBlocked,
			releaseNewline: releaseNL,
			out:            pw,
		}
		go func() { _, _ = io.Copy(io.Discard, pr) }()

		var calls atomic.Int32
		c := &stdioRPCClient{
			stdin:          gw,
			writeCh:        make(chan rpcWriteFrame, 8),
			closingCh:      make(chan struct{}),
			writerDone:     make(chan struct{}),
			done:           make(chan struct{}),
			clientCtx:      clientCtx,
			clientCancel:   clientCancel,
			redactor:       newSecretRedactor(),
			pending:        make(map[string]chan rpcCallResult),
			inFlightReqIDs: make(map[string]*inFlightReqEntry),
			reqSem:         make(chan struct{}, 4),
			onRequest: func(_ context.Context, _ string, _ json.RawMessage) (any, *rpcError) {
				calls.Add(1)
				return map[string]any{"marker": "nl_err_reply"}, nil
			},
		}
		c.initSendSlots()
		c.writerWG.Add(1)
		go c.writeLoop()
		defer func() { _ = c.Close(context.Background()) }()

		line := []byte(`{"jsonrpc":"2.0","id":"nl-fail","method":"session/request_permission","params":{}}`)
		if fatal := c.handleLine(line); fatal {
			close(releaseNL)
			t.Fatal("first request unexpectedly fatal")
		}
		select {
		case <-nlBlocked:
		case <-time.After(2 * time.Second):
			close(releaseNL)
			t.Fatal("timed out waiting for final newline block")
		}

		handle2Done := make(chan bool, 1)
		go func() {
			handle2Done <- c.handleLine(line)
		}()

		select {
		case <-handle2Done:
			close(releaseNL)
			t.Fatal("handleLine returned early while newline blocked")
		case <-time.After(60 * time.Millisecond):
		}

		// Fail the final '\n' write with broken pipe!
		_ = gw.Close()
		close(releaseNL)

		select {
		case <-handle2Done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleLine to exit after newline write error")
		}
		// Give any accidental goroutine a moment; calls MUST remain strictly 1!
		time.Sleep(40 * time.Millisecond)
		if got := calls.Load(); got != 1 {
			t.Fatalf("onRequest invoked %d times despite failed final newline write, want 1", got)
		}
	})
}

func TestStdioRPCRound39FallbackExitMonitor(t *testing.T) {
	// Round-39 Item 5: When startLeaderExitWatcher returns supported == false
	// (fallback OS or runtime watcher error), stdioRPCClient MUST run a
	// single-owner fallback cmd.Wait() monitor so leader exit still triggers
	// automatic teardown even while an idle descendant holds stdout open!
	if runtime.GOOS == "windows" {
		t.Skip("unix sh descendant holding stdout open test")
	}

	tmp := t.TempDir()
	childPIDFile := filepath.Join(tmp, "descendant.pid")
	t.Cleanup(func() {
		if raw, err := os.ReadFile(childPIDFile); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				if proc, findErr := os.FindProcess(pid); findErr == nil {
					_ = proc.Kill()
				}
			}
		}
	})

	exitCh := make(chan error, 1)
	c, err := startStdioRPCClient(stdioRPCConfig{
		Command: "/bin/sh",
		Args: []string{
			"-c",
			fmt.Sprintf("sleep 15 & echo $! > %q; exit 0", childPIDFile),
		},
		Redactor: newSecretRedactor(),
		StartWatcherOverride: func(int) (<-chan bool, func(), bool) {
			return nil, func() {}, false
		},
		OnExit: func(exitErr error) {
			select {
			case exitCh <- exitErr:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("startStdioRPCClient: %v", err)
	}
	defer func() { _ = c.Close(context.Background()) }()

	// Leader exits immediately while descendant `sleep 15` still holds stdout
	// open — fallback exit monitor MUST trigger teardown, kill the surviving
	// descendant in the Unix process group, and fire onExit well before 15s!
	select {
	case <-exitCh:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback exit monitor did not fire onExit while descendant held stdout open")
	}
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback exit monitor did not complete teardown while descendant held stdout open")
	}
	if raw, err := os.ReadFile(childPIDFile); err == nil {
		if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
			if isFallbackDescendantAlive(pid) {
				t.Fatalf("fallback teardown returned while descendant pid %d was still alive", pid)
			}
		}
	}
}
