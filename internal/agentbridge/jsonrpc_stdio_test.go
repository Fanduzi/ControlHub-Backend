package agentbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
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

	t.Run("rejects id:null requests and non-string/non-number IDs", func(t *testing.T) {
		badFrames := []string{
			`{"jsonrpc":"2.0","id":null,"method":"session/request_permission","params":{}}`,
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
	// Send a response with neither result nor error (ignored), then an oversized line.
	fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":1}`)
	fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":1,"result":{"blob":"%s"}}`+"\n", strings.Repeat("Z", 2048))
	// Wait briefly until stdin closes.
	_, _ = io.Copy(io.Discard, br)
	os.Exit(0)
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
		"ControlHub_Personal_Token=chmp_stale_parent_secret",
		"CONTROLHUB_MCP_ALLOWED_TOOLS=run_readonly_query",
		"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1",
		"HOME=/tmp/home",
	}

	// 1. When includeMCPEnv=false, all CONTROLHUB_MCP_* parent vars are stripped.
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
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("expected %s stripped when includeMCPEnv=false: %s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "EXTRA=1") {
		t.Fatalf("expected extraEnv present: %s", joined)
	}

	// 2. When includeMCPEnv=true and Configured(), fresh values replace stale parent values.
	injected := buildChildEnv(base, MCPConfig{
		Command:               "/bin/controlhub-mcp",
		BinarySHA256:          strings.Repeat("a", 64),
		URL:                   "http://127.0.0.1:8080",
		PersonalToken:         "chmp_new_secret",
		AllowedTools:          []string{"list_targets", "describe_table"},
		AllowInsecureLoopback: true,
	}, true, nil)
	joinedInj := strings.Join(injected, "\n")
	if strings.Contains(joinedInj, "chmp_stale_parent_secret") || strings.Contains(joinedInj, "run_readonly_query") {
		t.Fatalf("stale MCP env survived into child env: %s", joinedInj)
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
