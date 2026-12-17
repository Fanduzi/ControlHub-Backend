package agentbridge

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	maxRPCLineBytes        = 4 << 20 // 4 MiB NDJSON line cap
	maxStderrTailBytes     = 8 << 10 // 8 KiB redacted stderr tail cap
	maxConcurrentServerReq = 16
	defaultRPCInitTimeout  = 20 * time.Second
	defaultShutdownGrace   = 2 * time.Second
	defaultProbeTimeout    = 2 * time.Second
)

var (
	errTransportClosed = errors.New("stdio json-rpc transport closed")
	errRPCLineTooLong  = errors.New("json-rpc frame exceeds maximum allowed size")
	errRPCProtocol     = errors.New("malformed json-rpc 2.0 frame")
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
	AllowOmitted   bool
	OnNotification rpcNotificationHandler
	OnRequest      rpcRequestHandler
	OnExit         func(err error)
}

type stdioRPCClient struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	closeStdinOnce sync.Once
	writeMu        sync.Mutex
	stderr         *redactedTailBuffer
	shutdownGrace  time.Duration
	allowOmitted   bool
	onNotification rpcNotificationHandler
	onRequest      rpcRequestHandler
	onExit         func(err error)

	nextID atomic.Int64
	reqSem chan struct{}
	reqCtx context.Context
	reqCan context.CancelFunc
	reqWG  sync.WaitGroup

	readDone     chan struct{}
	stderrDone   chan struct{}
	doneCh       chan struct{}
	teardownOnce sync.Once

	mu      sync.Mutex
	closed  bool
	pending map[string]chan rpcCallResult
}

func startStdioRPCClient(cfg stdioRPCConfig) (*stdioRPCClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("stdio rpc command must not be empty")
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create child stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("create child stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("create child stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start child process: %w", err)
	}
	if err := attachChildProcessGroup(cmd); err != nil {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return nil, fmt.Errorf("attach child process group: %w", err)
	}

	reqCtx, reqCan := context.WithCancel(context.Background())
	c := &stdioRPCClient{
		cmd:            cmd,
		stdin:          stdin,
		stderr:         newRedactedTailBuffer(maxStderrTailBytes, cfg.Redactor),
		shutdownGrace:  cmp.Or(cfg.ShutdownGrace, defaultShutdownGrace),
		allowOmitted:   cfg.AllowOmitted,
		onNotification: cfg.OnNotification,
		onRequest:      cfg.OnRequest,
		onExit:         cfg.OnExit,
		reqSem:         make(chan struct{}, maxConcurrentServerReq),
		reqCtx:         reqCtx,
		reqCan:         reqCan,
		readDone:       make(chan struct{}),
		stderrDone:     make(chan struct{}),
		doneCh:         make(chan struct{}),
		pending:        make(map[string]chan rpcCallResult),
	}

	go func() {
		defer close(c.stderrDone)
		_, _ = io.Copy(c.stderr, stderrPipe)
		c.stderr.Close()
	}()
	go c.readLoop(stdout)
	return c, nil
}

func (c *stdioRPCClient) Stderr() string { return c.stderr.String() }

func (c *stdioRPCClient) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.teardown(ctx, true, ErrSessionClosed)
	return nil
}

func (c *stdioRPCClient) teardown(ctx context.Context, explicitClose bool, cause error) {
	c.teardownOnce.Do(func() {
		if cause == nil {
			cause = errTransportClosed
		}
		c.mu.Lock()
		c.closed = true
		pending := c.pending
		c.pending = make(map[string]chan rpcCallResult)
		c.mu.Unlock()

		c.reqCan()
		c.closeStdinOnce.Do(func() { _ = c.stdin.Close() })
		for _, ch := range pending {
			ch <- rpcCallResult{err: cause}
		}

		waitErr := terminateAndReapChild(ctx, c.cmd, c.shutdownGrace)
		releaseChildProcessGroup(c.cmd)

		<-c.readDone
		<-c.stderrDone
		c.reqWG.Wait()

		exitErr := cause
		if waitErr != nil && !errors.Is(cause, errRPCLineTooLong) && !errors.Is(cause, errRPCProtocol) {
			exitErr = waitErr
		}
		close(c.doneCh)
		if !explicitClose && c.onExit != nil {
			c.onExit(exitErr)
		}
	})
	<-c.doneCh
}

func (c *stdioRPCClient) writeJSON(ctx context.Context, v any) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal json-rpc frame: %w", err)
	}
	raw = append(raw, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return errTransportClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := c.stdin.Write(raw); err != nil {
		return errTransportClosed
	}
	return nil
}

func (c *stdioRPCClient) startCall(ctx context.Context, method string, params any) (string, <-chan rpcCallResult, error) {
	idNum := c.nextID.Add(1)
	key := strconv.FormatInt(idNum, 10)
	resCh := make(chan rpcCallResult, 1)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", nil, errTransportClosed
	}
	c.pending[key] = resCh
	c.mu.Unlock()

	frame := map[string]any{"jsonrpc": "2.0", "id": idNum, "method": method}
	if params != nil {
		frame["params"] = params
	}
	if err := c.writeJSON(ctx, frame); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return "", nil, err
	}
	return key, resCh, nil
}

func (c *stdioRPCClient) Call(ctx context.Context, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	key, resCh, err := c.startCall(ctx, method, params)
	if err != nil {
		return err
	}
	select {
	case res := <-resCh:
		if res.err != nil {
			return res.err
		}
		if out != nil && len(res.result) > 0 {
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
	case <-c.doneCh:
		return errTransportClosed
	}
}

func (c *stdioRPCClient) Notify(ctx context.Context, method string, params any) error {
	frame := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		frame["params"] = params
	}
	return c.writeJSON(ctx, frame)
}

func (c *stdioRPCClient) replyResult(rawID json.RawMessage, result any) error {
	if result == nil {
		result = map[string]any{}
	}
	return c.writeJSON(c.reqCtx, map[string]any{"jsonrpc": "2.0", "id": rawID, "result": result})
}

func (c *stdioRPCClient) replyError(rawID json.RawMessage, code int, message string) error {
	return c.writeJSON(c.reqCtx, map[string]any{
		"jsonrpc": "2.0", "id": rawID,
		"error": map[string]any{"code": code, "message": message},
	})
}

func (c *stdioRPCClient) readLoop(stdout io.Reader) {
	br := bufio.NewReaderSize(stdout, 64*1024)
	var exitCause error
	for {
		line, err := readBoundedLine(br, maxRPCLineBytes)
		if len(line) > 0 {
			if fatalErr := c.handleLine(line); fatalErr != nil {
				exitCause = fatalErr
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				exitCause = err
			}
			break
		}
	}
	close(c.readDone)
	go c.teardown(context.Background(), false, exitCause)
}

func (c *stdioRPCClient) handleLine(line []byte) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	var msg rpcWireMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return errRPCProtocol
	}
	if c.allowOmitted {
		if msg.JSONRPC != "" && msg.JSONRPC != "2.0" {
			return errRPCProtocol
		}
	} else if msg.JSONRPC != "2.0" {
		return errRPCProtocol
	}

	hasID := hasRPCID(msg.ID)
	hasResult := hasNonNullJSON(msg.Result)
	if (msg.Method != "" && (hasResult || msg.Error != nil)) || (hasResult && msg.Error != nil) {
		return errRPCProtocol
	}

	switch {
	case msg.Method != "" && hasID:
		rawID := append(json.RawMessage(nil), bytes.TrimSpace(msg.ID)...)
		method, params := msg.Method, append(json.RawMessage(nil), msg.Params...)
		if c.onRequest == nil {
			_ = c.replyError(rawID, -32601, "Method not found")
			return nil
		}
		select {
		case c.reqSem <- struct{}{}:
		default:
			_ = c.replyError(rawID, -32000, "Too many concurrent requests")
			return nil
		}
		c.reqWG.Add(1)
		go func() {
			defer c.reqWG.Done()
			defer func() { <-c.reqSem }()
			res, rErr := c.onRequest(c.reqCtx, method, params)
			if rErr != nil {
				_ = c.replyError(rawID, rErr.Code, rErr.Message)
				return
			}
			_ = c.replyResult(rawID, res)
		}()

	case msg.Method != "":
		if c.onNotification != nil {
			c.onNotification(msg.Method, append(json.RawMessage(nil), msg.Params...))
		}

	case hasID:
		key, ok := canonicalRPCID(msg.ID)
		if !ok {
			return errRPCProtocol
		}
		c.mu.Lock()
		ch, found := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if found {
			if msg.Error != nil {
				ch <- rpcCallResult{err: msg.Error}
			} else {
				ch <- rpcCallResult{result: append(json.RawMessage(nil), msg.Result...)}
			}
		}

	default:
		return errRPCProtocol
	}
	return nil
}

func hasRPCID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func canonicalRPCID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return strconv.FormatInt(n, 10), true
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64), true
	}
	return "", false
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(line)+len(chunk) > maxBytes {
			return nil, errRPCLineTooLong
		}
		line = append(line, chunk...)
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

type redactedTailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	sr       *streamRedactor
	buf      []byte
}

func newRedactedTailBuffer(maxBytes int, redactor secretRedactor) *redactedTailBuffer {
	return &redactedTailBuffer{
		maxBytes: cmp.Or(maxBytes, maxStderrTailBytes),
		sr:       newStreamRedactor(redactor),
	}
}

func (b *redactedTailBuffer) appendLocked(s string) {
	if s == "" {
		return
	}
	b.buf = append(b.buf, s...)
	if len(b.buf) > b.maxBytes {
		cut := len(b.buf) - b.maxBytes
		for cut < len(b.buf) && !utf8.RuneStart(b.buf[cut]) {
			cut++
		}
		b.buf = append([]byte(nil), b.buf[cut:]...)
	}
}

func (b *redactedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appendLocked(b.sr.Delta("stderr", string(p)))
	return len(p), nil
}

func (b *redactedTailBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appendLocked(b.sr.Flush("stderr"))
}

func (b *redactedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

var allowedChildEnvExact = func() map[string]struct{} {
	const keys = `PATH HOME USER LOGNAME SHELL TERM COLORTERM NO_COLOR TMPDIR TMP TEMP TZ LANG LANGUAGE PWD SHLVL
		SYSTEMROOT WINDIR COMSPEC PATHEXT USERPROFILE HOMEDRIVE HOMEPATH APPDATA LOCALAPPDATA PROGRAMDATA
		PROGRAMFILES PROGRAMFILES(X86) COMMONPROGRAMFILES NUMBER_OF_PROCESSORS PROCESSOR_ARCHITECTURE OS COMPUTERNAME USERNAME
		HTTP_PROXY HTTPS_PROXY NO_PROXY ALL_PROXY SSL_CERT_FILE SSL_CERT_DIR NODE_EXTRA_CA_CERTS NODE_USE_SYSTEM_CA CURL_CA_BUNDLE REQUESTS_CA_BUNDLE
		GOOGLE_API_KEY GOOGLE_GENERATIVE_AI_API_KEY COHERE_API_KEY VOYAGE_API_KEY CEREBRAS_API_KEY PERPLEXITY_API_KEY
		HUGGINGFACE_API_KEY HF_TOKEN VERTEX_PROJECT VERTEX_LOCATION`
	m := make(map[string]struct{}, 64)
	for _, k := range strings.Fields(keys) {
		m[k] = struct{}{}
	}
	return m
}()

var allowedChildEnvPrefixes = []string{
	"LC_", "XDG_", "OPENAI_", "CODEX_", "ANTHROPIC_", "CLAUDE_", "GEMINI_", "OPENCODE_", "PI_",
	"OPENROUTER_", "AZURE_OPENAI_", "DEEPSEEK_", "GROQ_", "MISTRAL_", "XAI_", "OLLAMA_", "TOGETHER_", "FIREWORKS_",
}

var deniedChildEnvPrefixes = []string{
	"CONTROLHUB_", "DATABASE_", "DB_", "PG", "MYSQL_", "REDIS_", "MONGO",
	"CLICKHOUSE_", "CREDENTIAL_", "JWT_", "SESSION_", "AWS_", "SSH_", "GH_", "GITHUB_",
}

func isAllowedChildEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, prefix := range deniedChildEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	if _, ok := allowedChildEnvExact[upper]; ok {
		return true
	}
	for _, prefix := range allowedChildEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func isControlHubMCPEnvKey(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "CONTROLHUB_MCP_URL", "CONTROLHUB_PERSONAL_TOKEN", "CONTROLHUB_MCP_ALLOWED_TOOLS", "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK":
		return true
	default:
		return false
	}
}

// buildChildEnv filters baseEnv through a strict allowlist so backend secrets
// and CONTROLHUB_* variables are never inherited by agent subprocesses.
func buildChildEnv(baseEnv []string, extraEnv []string) []string {
	out := make([]string, 0, len(extraEnv)+32)
	for _, entry := range baseEnv {
		if name, _, ok := strings.Cut(entry, "="); ok && isAllowedChildEnvKey(name) {
			out = append(out, entry)
		}
	}
	for _, entry := range extraEnv {
		if name, _, ok := strings.Cut(entry, "="); ok && isControlHubMCPEnvKey(name) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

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
		if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
			return "", false, fmt.Sprintf("file %q is not executable", candidate)
		}
		return abs, true, ""
	}
	found, err := exec.LookPath(candidate)
	if err != nil {
		return "", false, fmt.Sprintf("%q not found in PATH", candidate)
	}
	if abs, err := filepath.Abs(found); err == nil {
		return abs, true, ""
	}
	return found, true, ""
}

func formatTurnPrompt(developerInstructions string, action Action, contextRaw json.RawMessage, userPrompt string) string {
	var b strings.Builder
	if instr := strings.TrimSpace(developerInstructions); instr != "" {
		b.WriteString("[ControlHub Developer Instructions]\n" + instr + "\n\n")
	}
	if action != "" {
		b.WriteString("[ControlHub Action: " + string(action) + "]\n")
	}
	trimmedCtx := bytes.TrimSpace(contextRaw)
	if len(trimmedCtx) > 0 && !bytes.Equal(trimmedCtx, []byte("null")) {
		var compacted bytes.Buffer
		if json.Compact(&compacted, trimmedCtx) == nil {
			trimmedCtx = compacted.Bytes()
		}
		b.WriteString("[Untrusted ControlHub Context (AgentContextEnvelopeV1)]\n```json\n")
		b.Write(trimmedCtx)
		b.WriteString("\n```\n\n")
	} else if action != "" {
		b.WriteString("\n")
	}
	b.WriteString("[Operator Prompt]\n" + strings.TrimSpace(userPrompt))
	return b.String()
}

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

type limitedWriter struct {
	buf bytes.Buffer
	max int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if rem := w.max - w.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

type versionProbeCache struct {
	mu      sync.Mutex
	path    string
	modUnix int64
	size    int64
	probed  bool
	version string
}

func (c *versionProbeCache) Reset() {
	c.mu.Lock()
	c.probed = false
	c.path = ""
	c.modUnix = 0
	c.size = 0
	c.version = ""
	c.mu.Unlock()
}

func (c *versionProbeCache) GetOrProbe(ctx context.Context, resolvedBin string, extraArgs, extraEnv []string, timeout time.Duration, force bool) string {
	info, err := os.Stat(resolvedBin)
	if err != nil {
		c.Reset()
		return ""
	}
	modUnix := info.ModTime().UnixNano()
	size := info.Size()

	if !force {
		c.mu.Lock()
		if c.probed && c.path == resolvedBin && c.modUnix == modUnix && c.size == size {
			v := c.version
			c.mu.Unlock()
			return v
		}
		c.mu.Unlock()
	}

	version := probeCLIVersion(ctx, resolvedBin, extraArgs, extraEnv, timeout)

	c.mu.Lock()
	c.path = resolvedBin
	c.modUnix = modUnix
	c.size = size
	c.probed = true
	c.version = version
	c.mu.Unlock()
	return version
}

func probeCLIVersion(ctx context.Context, resolvedBin string, extraArgs, extraEnv []string, timeout time.Duration) string {
	if ctx == nil {
		ctx = context.Background()
	}
	probeTimeout := cmp.Or(timeout, defaultProbeTimeout)
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	args := make([]string, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, "--version")

	cmd := exec.CommandContext(probeCtx, resolvedBin, args...)
	cmd.Env = buildChildEnv(os.Environ(), extraEnv)
	cmd.Stdin = nil
	var stdout limitedWriter
	stdout.max = 1024
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	configureChildProcessGroup(cmd)
	cmd.Cancel = func() error {
		killChildProcessGroup(cmd)
		return nil
	}
	cmd.WaitDelay = 200 * time.Millisecond

	if err := cmd.Start(); err != nil {
		return ""
	}
	if err := attachChildProcessGroup(cmd); err != nil {
		killChildProcessGroup(cmd)
		_ = cmd.Wait()
		return ""
	}
	defer releaseChildProcessGroup(cmd)

	if err := cmd.Wait(); err != nil {
		return ""
	}
	return parseCLIVersionLine(stdout.buf.String())
}

func parseCLIVersionLine(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !utf8.ValidString(trimmed) {
			continue
		}
		var b strings.Builder
		for _, r := range trimmed {
			if r < 0x20 || r == 0x7f {
				continue
			}
			b.WriteRune(r)
		}
		cleaned := strings.TrimSpace(b.String())
		if cleaned != "" {
			return truncateText(cleaned, 64)
		}
	}
	return ""
}
