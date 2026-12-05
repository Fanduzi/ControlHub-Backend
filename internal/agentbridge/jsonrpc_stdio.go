package agentbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxJSONRPCLineBytes         = 4 << 20 // 4 MiB max NDJSON line size
	maxStderrCaptureBytes       = 8 << 10 // 8 KiB bounded stderr tail
	defaultRPCInitTimeout       = 15 * time.Second
	defaultShutdownGrace        = 2 * time.Second
	maxConcurrentServerRequests = 16
)

var (
	errLineTooLong           = errors.New("jsonrpc line exceeds maximum allowed size")
	errInvalidJSONRPCVersion = errors.New("unsupported jsonrpc version")
	errTransportClosed       = errors.New("stdio json-rpc transport closed")
)

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("json-rpc error %d: %s", e.Code, e.Message)
}

type rpcWireMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcCallResult struct {
	result json.RawMessage
	err    error
}

type rpcRequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *rpcError)
type rpcNotificationHandler func(method string, params json.RawMessage)

type stdioRPCConfig struct {
	Command        string
	Args           []string
	Dir            string
	Env            []string
	Redactor       secretRedactor
	ShutdownGrace  time.Duration
	MaxLineBytes   int
	OnNotification rpcNotificationHandler
	OnRequest      rpcRequestHandler
	OnExit         func(err error)
}

// stdioRPCClient manages a single direct child subprocess speaking NDJSON
// JSON-RPC 2.0 over stdin/stdout, with bounded redacted stderr capture and
// Unix process-group termination.
type stdioRPCClient struct {
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	redactor      secretRedactor
	shutdownGrace time.Duration
	maxLineBytes  int
	stderrBuf     *redactedTailBuffer

	onNotification rpcNotificationHandler
	onRequest      rpcRequestHandler
	onExit         func(err error)

	writeMu     sync.Mutex
	stdinClosed bool

	nextID atomic.Int64

	mu      sync.Mutex
	closing bool
	closed  bool
	exitErr error
	pending map[string]chan rpcCallResult

	clientCtx    context.Context
	clientCancel context.CancelFunc
	reqSem       chan struct{}
	reqWG        sync.WaitGroup

	waitDone  chan struct{} // closed once cmd.Wait() finishes
	done      chan struct{} // closed once readLoop, stderr, and waitDone finish
	closeOnce sync.Once
}

func startStdioRPCClient(cfg stdioRPCConfig) (*stdioRPCClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("subprocess command must not be empty")
	}
	maxLine := cfg.MaxLineBytes
	if maxLine <= 0 {
		maxLine = maxJSONRPCLineBytes
	}
	grace := cfg.ShutdownGrace
	if grace <= 0 {
		grace = defaultShutdownGrace
	}

	// Launch directly without any shell invocation.
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	configureChildProcessGroup(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open child stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("open child stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, fmt.Errorf("open child stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("start subprocess: %s", cfg.Redactor.scrubString(err.Error()))
	}

	clientCtx, clientCancel := context.WithCancel(context.Background())
	c := &stdioRPCClient{
		cmd:            cmd,
		stdin:          stdinPipe,
		redactor:       cfg.Redactor,
		shutdownGrace:  grace,
		maxLineBytes:   maxLine,
		stderrBuf:      newRedactedTailBuffer(maxStderrCaptureBytes, cfg.Redactor),
		onNotification: cfg.OnNotification,
		onRequest:      cfg.OnRequest,
		onExit:         cfg.OnExit,
		pending:        make(map[string]chan rpcCallResult),
		clientCtx:      clientCtx,
		clientCancel:   clientCancel,
		reqSem:         make(chan struct{}, maxConcurrentServerRequests),
		waitDone:       make(chan struct{}),
		done:           make(chan struct{}),
	}

	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(c.stderrBuf, stderrPipe)
	}()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		c.readLoop(stdoutPipe)
	}()

	go func() {
		// Wait until stdout and stderr pipes reach EOF before calling cmd.Wait,
		// as required by os/exec.Cmd.StdoutPipe / StderrPipe documentation.
		<-readDone
		<-stderrDone
		waitErr := cmd.Wait()
		close(c.waitDone)

		c.clientCancel()
		c.reqWG.Wait()

		finalErr := c.buildExitError(waitErr)

		c.mu.Lock()
		c.closed = true
		c.exitErr = finalErr
		wasClosing := c.closing
		pending := c.pending
		c.pending = make(map[string]chan rpcCallResult)
		c.mu.Unlock()

		for _, ch := range pending {
			ch <- rpcCallResult{err: finalErr}
		}

		close(c.done)

		if !wasClosing && c.onExit != nil {
			c.onExit(finalErr)
		}
	}()

	return c, nil
}

func (c *stdioRPCClient) buildExitError(waitErr error) error {
	stderrTail := strings.TrimSpace(c.stderrBuf.String())
	if waitErr == nil {
		if stderrTail != "" {
			return fmt.Errorf("%w (stderr: %s)", errTransportClosed, stderrTail)
		}
		return errTransportClosed
	}
	msg := c.redactor.scrubString(waitErr.Error())
	if stderrTail != "" {
		return fmt.Errorf("agent subprocess exited (%s): %s", msg, stderrTail)
	}
	return fmt.Errorf("agent subprocess exited: %s", msg)
}

func (c *stdioRPCClient) Stderr() string {
	return c.stderrBuf.String()
}

func (c *stdioRPCClient) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	key := "n:" + strconv.FormatInt(id, 10)
	resCh := make(chan rpcCallResult, 1)

	c.mu.Lock()
	if c.closed || c.closing {
		err := c.exitErr
		if err == nil {
			err = errTransportClosed
		}
		c.mu.Unlock()
		return err
	}
	c.pending[key] = resCh
	c.mu.Unlock()

	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	if err := c.writeJSON(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return err
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 && !bytes.Equal(bytes.TrimSpace(res.result), []byte("null")) {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.done:
		c.mu.Lock()
		err := c.exitErr
		delete(c.pending, key)
		c.mu.Unlock()
		if err == nil {
			err = errTransportClosed
		}
		return err
	}
}

func (c *stdioRPCClient) Notify(method string, params any) error {
	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return c.writeJSON(msg)
}

func (c *stdioRPCClient) replyResult(rawID json.RawMessage, result any) error {
	if result == nil {
		result = map[string]any{}
	}
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Result:  result,
	}
	return c.writeJSON(msg)
}

func (c *stdioRPCClient) replyError(rawID json.RawMessage, code int, message string) error {
	msg := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      rawID,
		Error: rpcError{
			Code:    code,
			Message: c.redactor.scrubString(message),
		},
	}
	return c.writeJSON(msg)
}

func (c *stdioRPCClient) writeJSON(v any) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal json-rpc message: %w", err)
	}
	encoded = append(encoded, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdinClosed {
		return errTransportClosed
	}
	if _, err := c.stdin.Write(encoded); err != nil {
		return fmt.Errorf("write json-rpc message: %w", err)
	}
	return nil
}

func (c *stdioRPCClient) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()

		c.clientCancel()

		// Hint clean shutdown by closing stdin first.
		c.writeMu.Lock()
		if !c.stdinClosed {
			c.stdinClosed = true
			_ = c.stdin.Close()
		}
		c.writeMu.Unlock()

		// Terminate the entire process group (SIGTERM -> grace -> SIGKILL).
		terminateChildProcessGroup(ctx, c.cmd, c.waitDone, c.shutdownGrace)

		// Wait briefly for cleanup goroutine to finish draining and failing pending RPCs.
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-c.done:
		case <-timer.C:
		}
	})
	return nil
}

func (c *stdioRPCClient) readLoop(stdout io.Reader) {
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := readBoundedLine(br, c.maxLineBytes)
		if errors.Is(err, errLineTooLong) {
			// Oversized frame already drained to newline; continue reading safely.
			continue
		}
		if len(bytes.TrimSpace(line)) > 0 {
			c.handleLine(line)
		}
		if err != nil {
			return
		}
	}
}

func (c *stdioRPCClient) handleLine(line []byte) {
	msg, err := parseRPCMessage(line)
	if err != nil {
		if errors.Is(err, errInvalidJSONRPCVersion) && msg != nil && hasRPCID(msg.ID) && msg.Method != "" {
			_ = c.replyError(msg.ID, -32600, "Invalid Request: unsupported jsonrpc version")
		}
		return
	}

	hasID := hasRPCID(msg.ID)
	hasMethod := msg.Method != ""

	switch {
	case hasMethod && hasID:
		// Server/Agent Request: dispatch in a bounded goroutine so waiting on
		// interactive approvals never blocks incoming notifications or cancels.
		rawID := append(json.RawMessage(nil), bytes.TrimSpace(msg.ID)...)
		rawParams := append(json.RawMessage(nil), msg.Params...)
		method := msg.Method

		select {
		case c.reqSem <- struct{}{}:
		default:
			_ = c.replyError(rawID, -32000, "bridge busy handling concurrent server requests")
			return
		}

		c.reqWG.Add(1)
		go func() {
			defer c.reqWG.Done()
			defer func() { <-c.reqSem }()

			if c.onRequest == nil {
				_ = c.replyError(rawID, -32601, "Method not found")
				return
			}
			result, rErr := c.onRequest(c.clientCtx, method, rawParams)
			if rErr != nil {
				_ = c.replyError(rawID, rErr.Code, rErr.Message)
				return
			}
			_ = c.replyResult(rawID, result)
		}()

	case hasMethod && !hasID:
		// Notification: dispatch synchronously in arrival order so SSE events
		// (message.delta -> tool.completed -> turn.completed) stay strictly ordered.
		if c.onNotification != nil {
			c.onNotification(msg.Method, msg.Params)
		}

	case !hasMethod && hasID:
		// Response to an outbound Call.
		key, keyErr := canonicalRPCID(msg.ID)
		if keyErr != nil {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[key]
		if ok {
			delete(c.pending, key)
		}
		c.mu.Unlock()
		if !ok {
			return
		}
		if msg.Error != nil {
			sanitized := &rpcError{
				Code:    msg.Error.Code,
				Message: c.redactor.scrubString(msg.Error.Message),
				Data:    c.redactor.scrubJSON(msg.Error.Data),
			}
			ch <- rpcCallResult{err: sanitized}
			return
		}
		ch <- rpcCallResult{result: append(json.RawMessage(nil), msg.Result...)}
	}
}

// parseRPCMessage parses a single NDJSON JSON-RPC message.
// Incoming messages from Codex app-server may omit "jsonrpc"; both "2.0" and
// omitted ("") are accepted while any other version (such as "1.0") is rejected.
func parseRPCMessage(line []byte) (*rpcWireMessage, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("json-rpc frame must be a JSON object")
	}
	var msg rpcWireMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return nil, err
	}
	if msg.JSONRPC != "" && msg.JSONRPC != "2.0" {
		return &msg, fmt.Errorf("%w: %q", errInvalidJSONRPCVersion, msg.JSONRPC)
	}
	return &msg, nil
}

func hasRPCID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func canonicalRPCID(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("empty rpc id")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		return "s:" + s, nil
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return "", err
	}
	if i, err := n.Int64(); err == nil {
		return "n:" + strconv.FormatInt(i, 10), nil
	}
	return "n:" + n.String(), nil
}

// readBoundedLine reads a single '\n'-terminated NDJSON line up to maxBytes
// without bufio.Scanner's 64 KiB cap. If a line exceeds maxBytes, the rest of
// the line is drained until '\n' or EOF and errLineTooLong is returned.
func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			if len(buf)+len(frag) > maxBytes {
				return nil, errLineTooLong
			}
			buf = append(buf, frag...)
			return bytes.TrimRight(buf, "\r\n"), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(buf)+len(frag) > maxBytes {
				// Drain remainder of this oversized line until newline or EOF.
				for {
					_, drainErr := br.ReadSlice('\n')
					if !errors.Is(drainErr, bufio.ErrBufferFull) {
						return nil, errLineTooLong
					}
				}
			}
			buf = append(buf, frag...)
			continue
		}
		// EOF or other I/O error.
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				return nil, errLineTooLong
			}
			buf = append(buf, frag...)
		}
		return bytes.TrimRight(buf, "\r\n"), err
	}
}

// redactedTailBuffer captures at most maxBytes of recent stderr output while
// scrubbing secrets both on incoming writes and across chunk boundaries.
type redactedTailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	redactor secretRedactor
	buf      []byte
}

func newRedactedTailBuffer(maxBytes int, redactor secretRedactor) *redactedTailBuffer {
	if maxBytes <= 0 {
		maxBytes = maxStderrCaptureBytes
	}
	return &redactedTailBuffer{
		maxBytes: maxBytes,
		redactor: redactor,
	}
}

func (b *redactedTailBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	cleaned := []byte(b.redactor.scrubString(string(p)))
	b.buf = append(b.buf, cleaned...)
	// Re-scrub the combined buffer so secrets split across adjacent writes are
	// redacted immediately before storage/truncation.
	if b.redactor.raw != "" {
		b.buf = []byte(b.redactor.scrubString(string(b.buf)))
	}
	if len(b.buf) > b.maxBytes {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.maxBytes:]...)
	}
	return origLen, nil
}

func (b *redactedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.redactor.scrubString(string(b.buf))
}

// buildChildEnv returns an environment slice copied from baseEnv with any
// pre-existing CONTROLHUB_MCP_URL / CONTROLHUB_PERSONAL_TOKEN stripped.
// When includeMCPEnv is true and mcpCfg.Configured(), those two variables are
// appended strictly via cmd.Env (never argv).
func buildChildEnv(baseEnv []string, mcpCfg MCPConfig, includeMCPEnv bool, extraEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+len(extraEnv)+2)
	for _, entry := range baseEnv {
		if strings.HasPrefix(entry, "CONTROLHUB_MCP_URL=") || strings.HasPrefix(entry, "CONTROLHUB_PERSONAL_TOKEN=") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, extraEnv...)
	if includeMCPEnv && mcpCfg.Configured() {
		out = append(out,
			"CONTROLHUB_MCP_URL="+mcpCfg.URL,
			"CONTROLHUB_PERSONAL_TOKEN="+mcpCfg.PersonalToken,
		)
	}
	return out
}

// checkExecutableAvailable verifies that bin resolves to an executable file
// (either an explicit path or a binary found on PATH).
func checkExecutableAvailable(bin string) (string, bool, string) {
	candidate := strings.TrimSpace(bin)
	if candidate == "" {
		return "", false, "binary path is empty"
	}
	if strings.ContainsRune(candidate, os.PathSeparator) || strings.Contains(candidate, "/") {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			return "", false, fmt.Sprintf("invalid executable path %q", candidate)
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			return "", false, fmt.Sprintf("executable %q not found", candidate)
		}
		if info.Mode()&0o111 == 0 {
			return "", false, fmt.Sprintf("file %q is not executable", candidate)
		}
		return abs, true, ""
	}
	found, err := exec.LookPath(candidate)
	if err != nil {
		return "", false, fmt.Sprintf("%q not found in PATH", candidate)
	}
	abs, err := filepath.Abs(found)
	if err != nil {
		return found, true, ""
	}
	return abs, true, ""
}

// formatTurnPrompt deterministically composes the prompt text sent to a local
// agent runtime from optional developer instructions, scoped action, optional
// AgentContextEnvelopeV1 JSON, and the operator's prompt.
func formatTurnPrompt(developerInstructions string, action Action, contextRaw json.RawMessage, userPrompt string) string {
	var b strings.Builder

	if instr := strings.TrimSpace(developerInstructions); instr != "" {
		b.WriteString("[ControlHub Developer Instructions]\n")
		b.WriteString(instr)
		b.WriteString("\n\n")
	}

	if action != "" {
		b.WriteString("[ControlHub Action: ")
		b.WriteString(string(action))
		b.WriteString("]\n")
	}

	trimmedCtx := bytes.TrimSpace(contextRaw)
	if len(trimmedCtx) > 0 && !bytes.Equal(trimmedCtx, []byte("null")) {
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmedCtx); err == nil {
			trimmedCtx = compacted.Bytes()
		}
		b.WriteString("[Untrusted ControlHub Context (AgentContextEnvelopeV1)]\n```json\n")
		b.Write(trimmedCtx)
		b.WriteString("\n```\n\n")
	} else if action != "" {
		b.WriteString("\n")
	}

	b.WriteString("[Operator Prompt]\n")
	b.WriteString(strings.TrimSpace(userPrompt))
	return b.String()
}

// tomlQuoteString formats s as a TOML basic string without HTML escaping.
func tomlQuoteString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlQuoteStringArray(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(tomlQuoteString(item))
	}
	b.WriteByte(']')
	return b.String()
}

func truncateText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func mustMarshalPayload(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(raw)
}
