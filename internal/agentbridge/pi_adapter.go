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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxPiPreAckEvents          = 1024
	maxPiConcurrentUIResponses = 16
	piTurnStartTimeout         = 30 * time.Second
	piAbortTimeout             = 5 * time.Second
	piDesyncAbortTimeout       = 1 * time.Second
)

type PiRuntimeConfig struct {
	Binary           string
	ExtraArgs        []string
	ExtraEnv         []string
	InitTimeout      time.Duration
	ShutdownGrace    time.Duration
	ProbeTimeout     time.Duration
	TurnStartTimeout time.Duration
}

type PiRPCAdapter struct {
	binary           string
	extraArgs        []string
	extraEnv         []string
	initTimeout      time.Duration
	shutdownGrace    time.Duration
	probeTimeout     time.Duration
	turnStartTimeout time.Duration
	versionCache     versionProbeCache
	symlinkFn        func(oldname, newname string) error
}

func NewPiRuntime(cfg PiRuntimeConfig) *PiRPCAdapter {
	return &PiRPCAdapter{
		binary:           cmp.Or(strings.TrimSpace(cfg.Binary), "pi"),
		extraArgs:        append([]string(nil), cfg.ExtraArgs...),
		extraEnv:         append([]string(nil), cfg.ExtraEnv...),
		initTimeout:      cmp.Or(cfg.InitTimeout, defaultRPCInitTimeout),
		shutdownGrace:    cmp.Or(cfg.ShutdownGrace, defaultShutdownGrace),
		probeTimeout:     cmp.Or(cfg.ProbeTimeout, defaultProbeTimeout),
		turnStartTimeout: cmp.Or(cfg.TurnStartTimeout, piTurnStartTimeout),
	}
}

func (a *PiRPCAdapter) ID() string          { return "pi" }
func (a *PiRPCAdapter) DisplayName() string { return "Pi Coding Agent" }

func (a *PiRPCAdapter) Available() (bool, string) {
	_, ok, reason := checkExecutableAvailable(a.binary)
	return ok, reason
}

func (a *PiRPCAdapter) DescribeAdapter() AdapterInfo {
	resolvedBin, ok, reason := checkExecutableAvailable(a.binary)
	info := AdapterInfo{
		ID:                     a.ID(),
		DisplayName:            a.DisplayName(),
		Available:              ok,
		SupportsModelSelection: true,
		SupportsEffort:         true,
	}
	if !ok {
		a.versionCache.Reset()
		info.UnavailableReason = reason
		return info
	}
	info.CLIVersion = a.versionCache.GetOrProbe(context.Background(), resolvedBin, a.extraArgs, a.extraEnv, a.probeTimeout, false)
	return info
}

func (a *PiRPCAdapter) Rescan(ctx context.Context) {
	a.versionCache.Reset()
	resolvedBin, ok, _ := checkExecutableAvailable(a.binary)
	if !ok {
		return
	}
	a.versionCache.GetOrProbe(ctx, resolvedBin, a.extraArgs, a.extraEnv, a.probeTimeout, true)
}

const (
	piAuthUserConfigFile     = "auth.json"
	piSettingsUserConfigFile = "settings.json"
	maxPiProfileFileBytes    = 16 << 20 // 16 MiB
)

// piCopiedUserConfigFiles are always materialized as private 0600 copies inside
// the ephemeral Pi --agent-dir rather than symlinked, so Pi startup migrations
// (such as migrating legacy settings.json apiKeys into auth.json) never mutate
// or strip the operator's real profile files. settings.json is additionally
// sanitized via stagePiSanitizedSettingsFile to remove resource-package loading
// fields that would trigger npm/git installs inside the fresh temp directory.
var piCopiedUserConfigFiles = []string{
	piSettingsUserConfigFile,
	"models.json",
	"keybindings.json",
}

// piStrippedSettingsKeys are top-level Pi settings.json fields that trigger
// extension/package installation or resource discovery inside an ephemeral
// --agent-dir. Stripping them keeps provider/model/thinking/auth defaults while
// preventing startup npm install / git clone delays and stdout pollution.
var piStrippedSettingsKeys = []string{
	"packages",
	"extensions",
	"skills",
	"prompts",
	"themes",
}

func sanitizePiSettingsJSON(raw []byte) []byte {
	trimmed := bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		return raw
	}
	stripped := false
	for _, key := range piStrippedSettingsKeys {
		if _, exists := doc[key]; exists {
			delete(doc, key)
			stripped = true
		}
	}
	if !stripped {
		return raw
	}
	sanitized, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return raw
	}
	sanitized = append(sanitized, '\n')
	if int64(len(sanitized)) > maxPiProfileFileBytes {
		compact, compactErr := json.Marshal(doc)
		if compactErr != nil {
			return raw
		}
		return compact
	}
	return sanitized
}

func stagePiSanitizedSettingsFile(baseDir, dstDir string) error {
	src := filepath.Join(baseDir, piSettingsUserConfigFile)
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("pi profile file %s must be a regular file", piSettingsUserConfigFile)
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	defer func() { _ = in.Close() }()

	finfo, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	if !finfo.Mode().IsRegular() {
		return fmt.Errorf("pi profile file %s must be a regular file", piSettingsUserConfigFile)
	}

	raw, err := io.ReadAll(io.LimitReader(in, maxPiProfileFileBytes+1))
	if err != nil {
		return fmt.Errorf("read pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	if int64(len(raw)) > maxPiProfileFileBytes {
		return fmt.Errorf("pi profile file %s exceeds maximum allowed size", piSettingsUserConfigFile)
	}

	staged := sanitizePiSettingsJSON(raw)
	dst := filepath.Join(dstDir, piSettingsUserConfigFile)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create staged pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dst)
		}
	}()
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return fmt.Errorf("chmod staged pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	if _, err := out.Write(staged); err != nil {
		_ = out.Close()
		return fmt.Errorf("write staged pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close staged pi profile file %s: %w", piSettingsUserConfigFile, err)
	}
	cleanup = false
	return nil
}

func copyPrivateRegularFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open pi profile file %s: %w", filepath.Base(src), err)
	}
	defer func() { _ = in.Close() }()

	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat pi profile file %s: %w", filepath.Base(src), err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("pi profile file %s must be a regular file", filepath.Base(src))
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create staged pi profile file %s: %w", filepath.Base(dst), err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dst)
		}
	}()
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return fmt.Errorf("chmod staged pi profile file %s: %w", filepath.Base(dst), err)
	}

	n, err := io.Copy(out, io.LimitReader(in, maxPiProfileFileBytes+1))
	if err != nil {
		_ = out.Close()
		return fmt.Errorf("copy pi profile file %s: %w", filepath.Base(src), err)
	}
	if n > maxPiProfileFileBytes {
		_ = out.Close()
		return fmt.Errorf("pi profile file %s exceeds maximum allowed size", filepath.Base(src))
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close staged pi profile file %s: %w", filepath.Base(dst), err)
	}
	cleanup = false
	return nil
}

func stagePiUserConfigFile(baseDir, dstDir, name string, preferSymlink bool, symlinkFn func(oldname, newname string) error) error {
	src := filepath.Join(baseDir, name)
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat pi profile file %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("pi profile file %s must be a regular file", name)
	}

	dst := filepath.Join(dstDir, name)
	if preferSymlink {
		absSrc, err := filepath.Abs(src)
		if err != nil {
			return fmt.Errorf("resolve pi profile file %s: %w", name, err)
		}
		if symlinkFn == nil {
			symlinkFn = os.Symlink
		}
		if symErr := symlinkFn(absSrc, dst); symErr == nil {
			return nil
		}
		_ = os.Remove(dst)
		return copyPrivateRegularFile(absSrc, dst)
	}

	return copyPrivateRegularFile(src, dst)
}

func resolvePiBaseAgentDir(extraEnv []string) string {
	var override string
	for _, entry := range extraEnv {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "PI_CODING_AGENT_DIR" {
			override = strings.TrimSpace(v)
		}
	}
	if override != "" {
		return filepath.Clean(override)
	}
	if envDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); envDir != "" {
		return filepath.Clean(envDir)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(home), ".pi", "agent")
}

func preparePiEphemeralAgentDir(baseDir string, mcpCfg MCPConfig, iso mcpIsolation) (string, error) {
	return preparePiEphemeralAgentDirWith(baseDir, mcpCfg, iso, os.Symlink)
}

func preparePiEphemeralAgentDirWith(baseDir string, mcpCfg MCPConfig, iso mcpIsolation, symlinkFn func(oldname, newname string) error) (string, error) {
	dir, err := os.MkdirTemp("", "controlhub-pi-agent-*")
	if err != nil {
		return "", fmt.Errorf("create ephemeral pi agent dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("chmod ephemeral pi agent dir: %w", err)
	}

	if baseDir != "" {
		if err := stagePiUserConfigFile(baseDir, dir, piAuthUserConfigFile, true, symlinkFn); err != nil {
			return "", err
		}
		for _, name := range piCopiedUserConfigFiles {
			if name == piSettingsUserConfigFile {
				if err := stagePiSanitizedSettingsFile(baseDir, dir); err != nil {
					return "", err
				}
				continue
			}
			if err := stagePiUserConfigFile(baseDir, dir, name, false, symlinkFn); err != nil {
				return "", err
			}
		}
	}

	mcpArgs := append(effectiveMCPArgs(mcpCfg), "--token-env="+iso.TokenEnv, "--url-env="+iso.URLEnv)
	if mcpCfg.AllowInsecureLoopback {
		mcpArgs = append(mcpArgs, "--allow-insecure-loopback")
	}
	mcpDoc := map[string]any{
		"mcpServers": map[string]any{
			iso.ServerName: map[string]any{
				"command": mcpCfg.Command,
				"args":    mcpArgs,
				"env": map[string]string{
					iso.TokenEnv: "${" + iso.TokenEnv + "}",
					iso.URLEnv:   "${" + iso.URLEnv + "}",
				},
				"exposure": "direct",
			},
		},
	}
	raw, err := json.MarshalIndent(mcpDoc, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal pi mcp.json: %w", err)
	}
	raw = append(raw, '\n')
	mcpPath := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(mcpPath, raw, 0o600); err != nil {
		return "", fmt.Errorf("write pi mcp.json: %w", err)
	}
	if err := os.Chmod(mcpPath, 0o600); err != nil {
		return "", fmt.Errorf("chmod pi mcp.json: %w", err)
	}

	cleanup = false
	return dir, nil
}

func (a *PiRPCAdapter) buildSpawnArgs(ephemeralWorkspace bool, agentDir, model, effort string) []string {
	args := make([]string, 0, len(a.extraArgs)+16)
	args = append(args, a.extraArgs...)
	args = append(args, "--mode", "rpc", "--no-session")
	if agentDir != "" {
		args = append(args, "--agent-dir", agentDir)
	}
	if agentDir != "" || ephemeralWorkspace {
		args = append(args, "--no-extensions")
		if agentDir != "" {
			// Pi implements native mcp.json loading via the built-in "mcp" extension,
			// which --no-extensions disables unless explicitly re-enabled here.
			args = append(args, "--extension", "builtin:mcp")
		}
		args = append(args, "--no-skills", "--no-prompt-templates", "--no-themes")
	}
	if ephemeralWorkspace {
		args = append(args, "--no-builtin-tools")
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--thinking", effort)
	}
	return args
}

func (a *PiRPCAdapter) StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error) {
	resolvedBin, ok, reason := checkExecutableAvailable(a.binary)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAdapterUnavailable, reason)
	}
	model, err := ValidateModel(req.Model)
	if err != nil {
		return nil, err
	}
	effort, err := ValidateEffort(req.Effort)
	if err != nil {
		return nil, err
	}
	if callbacks == nil {
		callbacks = CallbackFuncs{}
	}
	workspaceDir, err := canonicalizeDir(req.WorkspaceDir)
	if err != nil {
		return nil, errors.New("authorized workspace directory is invalid or inaccessible")
	}

	var iso mcpIsolation
	var ephemeralAgentDir string
	if req.MCPConfig.Configured() {
		if iso, err = newMCPIsolation(); err != nil {
			return nil, errors.New("failed to initialize isolated pi mcp configuration")
		}
		if ephemeralAgentDir, err = preparePiEphemeralAgentDirWith(resolvePiBaseAgentDir(a.extraEnv), req.MCPConfig, iso, a.symlinkFn); err != nil {
			return nil, errors.New("failed to prepare ephemeral pi agent directory")
		}
	}
	cleanupAgentDir := func() {
		if ephemeralAgentDir != "" {
			_ = os.RemoveAll(ephemeralAgentDir)
		}
	}

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
	cmd := exec.Command(resolvedBin, a.buildSpawnArgs(req.EphemeralWorkspace, ephemeralAgentDir, model, effort)...)
	cmd.Dir = workspaceDir
	env := buildChildEnv(os.Environ(), a.extraEnv)
	if req.MCPConfig.Configured() {
		env = append(env, iso.URLEnv+"="+req.MCPConfig.URL, iso.TokenEnv+"="+req.MCPConfig.PersonalToken)
	}
	cmd.Env = env
	configureChildProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupAgentDir()
		return nil, errors.New("failed to open pi stdin pipe")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cleanupAgentDir()
		return nil, errors.New("failed to open pi stdout pipe")
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cleanupAgentDir()
		return nil, errors.New("failed to open pi stderr pipe")
	}
	if err := cmd.Start(); err != nil {
		cleanupAgentDir()
		return nil, errors.New("failed to launch pi rpc subprocess")
	}
	if err := attachChildProcessGroup(cmd); err != nil {
		_ = stdin.Close()
		killChildProcessGroup(cmd)
		_ = cmd.Wait()
		cleanupAgentDir()
		return nil, errors.New("failed to attach pi subprocess group")
	}

	devInstr := req.DeveloperInstructions
	if req.MCPConfig.Configured() {
		devInstr = BuildActionDeveloperInstructions(req.Action, iso.ServerName)
	}

	uiCtx, uiCancel := context.WithCancel(context.Background())
	handle := &piSessionHandle{
		cmd:                   cmd,
		stdin:                 stdin,
		stderr:                newRedactedTailBuffer(maxStderrTailBytes, redactor),
		shutdownGrace:         a.shutdownGrace,
		turnStartTimeout:      a.turnStartTimeout,
		redactor:              redactor,
		streams:               newStreamRedactor(redactor),
		callbacks:             callbacks,
		sessionID:             req.SessionID,
		action:                req.Action,
		developerInstructions: devInstr,
		initialContext:        append(json.RawMessage(nil), req.Context...),
		ephemeralAgentDir:     ephemeralAgentDir,
		pending:               make(map[string]chan piCallResult),
		toolNames:             make(map[string]string),
		uiSem:                 make(chan struct{}, maxPiConcurrentUIResponses),
		uiCtx:                 uiCtx,
		uiCancel:              uiCancel,
		readDone:              make(chan struct{}),
		stderrDone:            make(chan struct{}),
		doneCh:                make(chan struct{}),
	}

	go func() {
		defer close(handle.stderrDone)
		_, _ = io.Copy(handle.stderr, stderrPipe)
		handle.stderr.Close()
	}()
	go handle.readLoop(stdout)

	initCtx, cancel := context.WithTimeout(ctx, a.initTimeout)
	defer cancel()

	resp, callErr := handle.call(initCtx, "init-1", map[string]any{
		"id":   "init-1",
		"type": "get_state",
	})
	if callErr != nil {
		_ = handle.Close(context.Background())
		return nil, fmt.Errorf("pi get_state handshake failed: %w", callErr)
	}
	if !resp.Success || resp.Command != "get_state" {
		_ = handle.Close(context.Background())
		if msg := strings.TrimSpace(redactor.scrubString(resp.Error)); msg != "" {
			return nil, fmt.Errorf("pi get_state handshake failed: %s", truncateText(msg, 160))
		}
		return nil, errors.New("pi get_state handshake failed")
	}
	return handle, nil
}

type piWireRecord struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Command string          `json:"command,omitempty"`
	Success bool            `json:"success,omitempty"`
	Error   string          `json:"error,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`

	// extension_ui_request
	Method string `json:"method,omitempty"`

	// message_update / message_end / agent_end
	AssistantMessageEvent json.RawMessage `json:"assistantMessageEvent,omitempty"`
	Message               json.RawMessage `json:"message,omitempty"`
	Messages              json.RawMessage `json:"messages,omitempty"`
	WillRetry             bool            `json:"willRetry,omitempty"`
	Aborted               bool            `json:"aborted,omitempty"`

	// tool_execution_*
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Args          json.RawMessage `json:"args,omitempty"`
	PartialResult json.RawMessage `json:"partialResult,omitempty"`
	Result        json.RawMessage `json:"result,omitempty"`
	IsError       bool            `json:"isError,omitempty"`
}

type piCallResult struct {
	rec piWireRecord
	err error
}

type piSessionHandle struct {
	cmd                   *exec.Cmd
	stdin                 io.WriteCloser
	closeStdinOnce        sync.Once
	writeMu               sync.Mutex
	stderr                *redactedTailBuffer
	shutdownGrace         time.Duration
	turnStartTimeout      time.Duration
	redactor              secretRedactor
	streams               *streamRedactor
	callbacks             SessionCallbacks
	sessionID             string
	action                Action
	developerInstructions string
	initialContext        json.RawMessage
	ephemeralAgentDir     string

	turnSeq  atomic.Int64
	abortSeq atomic.Int64

	uiSem        chan struct{}
	uiCtx        context.Context
	uiCancel     context.CancelFunc
	uiWG         sync.WaitGroup
	readDone     chan struct{}
	stderrDone   chan struct{}
	doneCh       chan struct{}
	teardownOnce sync.Once

	eventMu           sync.Mutex
	mu                sync.Mutex
	closed            bool
	userClosed        bool
	transportClosed   bool
	onTransportClosed func()
	pending           map[string]chan piCallResult

	turnCount         int
	starting          bool
	activeTurnID      string
	preAckEvents      []piWireRecord
	sawTextDelta      bool
	sawAgentEnd       bool
	agentEndWillRetry bool
	lastStopReason    string
	lastErrorMessage  string
	toolNames         map[string]string
}

func (h *piSessionHandle) Stderr() string { return h.stderr.String() }

func (h *piSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	already := h.transportClosed
	h.onTransportClosed = fn
	h.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

func (h *piSessionHandle) writeJSONL(ctx context.Context, v any) error {
	_, err := h.writeJSONLTracked(ctx, v)
	return err
}

func (h *piSessionHandle) writeJSONLTracked(ctx context.Context, v any) (bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return false, fmt.Errorf("marshal pi rpc frame: %w", err)
	}
	raw = append(raw, '\n')

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return false, errTransportClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	n, err := h.stdin.Write(raw)
	if err != nil {
		return n > 0, errTransportClosed
	}
	return true, nil
}

func (h *piSessionHandle) call(ctx context.Context, id string, frame any) (piWireRecord, error) {
	rec, _, err := h.callTracked(ctx, id, frame)
	return rec, err
}

func (h *piSessionHandle) callTracked(ctx context.Context, id string, frame any) (piWireRecord, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	resCh := make(chan piCallResult, 1)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return piWireRecord{}, false, errTransportClosed
	}
	h.pending[id] = resCh
	h.mu.Unlock()

	written, err := h.writeJSONLTracked(ctx, frame)
	if err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return piWireRecord{}, written, err
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			return piWireRecord{}, true, res.err
		}
		return res.rec, true, nil
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return piWireRecord{}, true, ctx.Err()
	case <-h.doneCh:
		return piWireRecord{}, true, errTransportClosed
	}
}

func (h *piSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	if h.starting || h.activeTurnID != "" {
		h.mu.Unlock()
		return "", ErrTurnInProgress
	}
	cmdID := fmt.Sprintf("turn-%d", h.turnSeq.Add(1))
	publicTurnID := cmp.Or(strings.TrimSpace(req.TurnID), cmdID)

	var instr string
	var effectiveCtx json.RawMessage
	if h.turnCount == 0 {
		instr = h.developerInstructions
	}
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if h.turnCount == 0 {
		effectiveCtx = h.initialContext
	}

	h.starting = true
	h.activeTurnID = publicTurnID
	h.preAckEvents = nil
	h.sawTextDelta = false
	h.sawAgentEnd = false
	h.agentEndWillRetry = false
	h.lastStopReason = ""
	h.lastErrorMessage = ""
	clear(h.toolNames)
	h.streams.Reset()
	h.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, h.turnStartTimeout)
	defer cancel()

	resp, sent, err := h.callTracked(callCtx, cmdID, map[string]any{
		"id":      cmdID,
		"type":    "prompt",
		"message": formatTurnPrompt(instr, h.action, effectiveCtx, req.Prompt),
	})

	if err != nil {
		h.eventMu.Lock()
		h.mu.Lock()
		h.starting = false
		h.activeTurnID = ""
		h.preAckEvents = nil
		h.mu.Unlock()
		h.eventMu.Unlock()

		if sent || errors.Is(err, errTransportClosed) {
			h.abortAndTeardownDesync(err)
		}
		return "", fmt.Errorf("pi prompt failed: %w", err)
	}

	h.eventMu.Lock()
	defer h.eventMu.Unlock()

	h.mu.Lock()
	h.starting = false
	if !resp.Success || (resp.Command != "" && resp.Command != "prompt") {
		h.activeTurnID = ""
		h.preAckEvents = nil
		h.mu.Unlock()
		return "", fmt.Errorf("pi prompt rejected: %s", cmp.Or(h.redactor.scrubString(strings.TrimSpace(resp.Error)), "unknown error"))
	}
	h.turnCount++

	var promptData struct {
		Disposition string `json:"disposition"`
	}
	if len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &promptData)
	}
	if promptData.Disposition == "handled" {
		h.activeTurnID = ""
		h.preAckEvents = nil
		h.streams.Reset()
		clear(h.toolNames)
		h.mu.Unlock()
		emitTurnStarted(h.callbacks, h.sessionID, publicTurnID)
		emitTurnCompleted(h.callbacks, h.sessionID, publicTurnID, "handled")
		return cmdID, nil
	}

	pending := h.preAckEvents
	h.preAckEvents = nil
	h.mu.Unlock()

	emitTurnStarted(h.callbacks, h.sessionID, publicTurnID)
	for _, rec := range pending {
		h.dispatchSessionEvent(rec)
	}
	return cmdID, nil
}

func (h *piSessionHandle) abortAndTeardownDesync(cause error) {
	if !errors.Is(cause, errTransportClosed) {
		abortID := fmt.Sprintf("abort-%d", h.abortSeq.Add(1))
		abortCtx, abortCancel := context.WithTimeout(context.Background(), piDesyncAbortTimeout)
		_, _ = h.call(abortCtx, abortID, map[string]any{
			"id":   abortID,
			"type": "abort",
		})
		abortCancel()
	}
	teardownCtx, teardownCancel := context.WithTimeout(context.Background(), h.shutdownGrace+time.Second)
	defer teardownCancel()
	h.teardown(teardownCtx, false, cause)
}

func (h *piSessionHandle) CancelTurn(ctx context.Context, _ string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	if h.closed || (!h.starting && h.activeTurnID == "") {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()

	cmdID := fmt.Sprintf("abort-%d", h.abortSeq.Add(1))
	callCtx, cancel := context.WithTimeout(ctx, piAbortTimeout)
	defer cancel()
	resp, err := h.call(callCtx, cmdID, map[string]any{
		"id":   cmdID,
		"type": "abort",
	})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("pi abort rejected: %s", cmp.Or(h.redactor.scrubString(strings.TrimSpace(resp.Error)), "unknown error"))
	}
	return nil
}

func (h *piSessionHandle) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	h.userClosed = true
	h.mu.Unlock()
	h.teardown(ctx, true, ErrSessionClosed)
	return nil
}

func (h *piSessionHandle) teardown(ctx context.Context, explicitClose bool, cause error) {
	h.teardownOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		pending := h.pending
		h.pending = make(map[string]chan piCallResult)
		hadTurn := h.starting || h.activeTurnID != ""
		activeTurn := h.activeTurnID
		sawAgentEnd := h.sawAgentEnd
		agentEndWillRetry := h.agentEndWillRetry
		lastStopReason := h.lastStopReason
		lastErrMsg := h.lastErrorMessage
		userClosed := h.userClosed
		var flushed []BridgeEvent
		if !explicitClose && !userClosed && hadTurn {
			flushed = flushStreamEvents(h.sessionID, activeTurn, h.streams)
		}
		h.starting = false
		h.activeTurnID = ""
		h.preAckEvents = nil
		clear(h.toolNames)
		h.mu.Unlock()

		h.uiCancel()
		h.closeStdinOnce.Do(func() { _ = h.stdin.Close() })
		failErr := cmp.Or(cause, errTransportClosed)
		for _, ch := range pending {
			ch <- piCallResult{err: failErr}
		}

		waitErr := terminateAndReapChild(ctx, h.cmd, h.shutdownGrace)
		releaseChildProcessGroup(h.cmd)

		<-h.readDone
		<-h.stderrDone
		h.uiWG.Wait()

		if h.ephemeralAgentDir != "" {
			_ = os.RemoveAll(h.ephemeralAgentDir)
		}

		close(h.doneCh)
		if explicitClose || userClosed {
			return
		}

		for _, ev := range flushed {
			h.callbacks.Emit(ev)
		}
		if hadTurn {
			if sawAgentEnd && !agentEndWillRetry && cause == nil && waitErr == nil {
				if lastStopReason == "error" {
					emitTurnFailed(h.callbacks, h.sessionID, activeTurn, "pi_error", cmp.Or(h.redactor.scrubString(lastErrMsg), "agent turn failed"))
				} else {
					stopReason := "completed"
					if lastStopReason == "aborted" {
						stopReason = "aborted"
					}
					emitTurnCompleted(h.callbacks, h.sessionID, activeTurn, stopReason)
				}
			} else {
				emitTurnFailed(h.callbacks, h.sessionID, activeTurn, "process_exited", "pi subprocess exited unexpectedly")
			}
		}

		h.mu.Lock()
		h.transportClosed = true
		onClosed := h.onTransportClosed
		h.mu.Unlock()
		if onClosed != nil {
			onClosed()
		}
	})
	<-h.doneCh
}

func (h *piSessionHandle) readLoop(stdout io.Reader) {
	br := bufio.NewReaderSize(stdout, 64*1024)
	var exitCause error
	for {
		line, err := readBoundedLine(br, maxRPCLineBytes)
		if len(line) > 0 {
			if fatalErr := h.handleLine(line); fatalErr != nil {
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
	close(h.readDone)
	go h.teardown(context.Background(), false, exitCause)
}

func (h *piSessionHandle) handleLine(raw []byte) error {
	// Strict JSONL framing per Pi RPC spec: split only on LF (already guaranteed by
	// readBoundedLine using ReadSlice('\n')), strip LF and at most one optional CR.
	line := bytes.TrimSuffix(raw, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	var rec piWireRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return errRPCProtocol
	}
	switch rec.Type {
	case "response":
		if rec.ID == "" {
			return nil
		}
		h.mu.Lock()
		ch, ok := h.pending[rec.ID]
		delete(h.pending, rec.ID)
		h.mu.Unlock()
		if ok {
			ch <- piCallResult{rec: rec}
		}
		return nil

	case "extension_ui_request":
		h.handleExtensionUIRequest(rec)
		return nil

	default:
		h.eventMu.Lock()
		h.dispatchSessionEvent(rec)
		h.eventMu.Unlock()
		return nil
	}
}

func isPiFireAndForgetUIMethod(method string) bool {
	switch method {
	case "notify", "setStatus", "setWidget", "setTitle", "set_editor_text":
		return true
	default:
		return false
	}
}

func (h *piSessionHandle) handleExtensionUIRequest(rec piWireRecord) {
	if rec.ID == "" || isPiFireAndForgetUIMethod(rec.Method) {
		return
	}
	// Fail-closed: cancel any interactive dialog request (select, confirm, input, editor,
	// or any unknown dialog method) so Pi never deadlocks waiting for TUI input.
	select {
	case h.uiSem <- struct{}{}:
	default:
		return
	}
	id := rec.ID
	h.uiWG.Add(1)
	go func() {
		defer h.uiWG.Done()
		defer func() { <-h.uiSem }()
		_ = h.writeJSONL(h.uiCtx, map[string]any{
			"type":      "extension_ui_response",
			"id":        id,
			"cancelled": true,
		})
	}()
}

func (h *piSessionHandle) dispatchSessionEvent(rec piWireRecord) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.starting {
		if len(h.preAckEvents) < maxPiPreAckEvents {
			h.preAckEvents = append(h.preAckEvents, rec)
		}
		h.mu.Unlock()
		return
	}
	turnID := h.activeTurnID
	h.mu.Unlock()
	if turnID == "" {
		return
	}

	switch rec.Type {
	case "agent_start", "auto_retry_start":
		h.mu.Lock()
		h.sawAgentEnd = false
		h.agentEndWillRetry = false
		h.lastStopReason = ""
		h.lastErrorMessage = ""
		h.mu.Unlock()

	case "turn_start", "message_start", "compaction_start",
		"summarization_retry_scheduled", "summarization_retry_attempt_start":
		h.mu.Lock()
		h.sawAgentEnd = false
		h.agentEndWillRetry = false
		h.mu.Unlock()

	case "message_update":
		h.handleMessageUpdate(turnID, rec.AssistantMessageEvent)

	case "message_end":
		h.handleMessageEnd(turnID, rec.Message)

	case "tool_execution_start":
		name := cmp.Or(strings.TrimSpace(rec.ToolName), "tool")
		title := buildPiToolTitle(name, rec.Args, h.redactor)
		kind := classifyPiToolKind(name)
		h.mu.Lock()
		if rec.ToolCallID != "" && len(h.toolNames) < 256 {
			h.toolNames[rec.ToolCallID] = name
		}
		h.mu.Unlock()
		emitToolStarted(h.callbacks, h.redactor, h.sessionID, turnID, rec.ToolCallID, name, title, kind)

	case "tool_execution_update":
		if summary := extractPiToolContentText(rec.PartialResult); summary != "" {
			emitToolProgress(h.callbacks, h.redactor, h.sessionID, turnID, rec.ToolCallID, summary)
		}

	case "tool_execution_end":
		h.mu.Lock()
		remembered := h.toolNames[rec.ToolCallID]
		delete(h.toolNames, rec.ToolCallID)
		h.mu.Unlock()
		name := cmp.Or(strings.TrimSpace(rec.ToolName), remembered, "tool")
		status := "completed"
		summary := extractPiToolContentText(rec.Result)
		if rec.IsError {
			status = "failed"
			if summary == "" {
				summary = "tool call failed"
			}
		}
		emitToolCompleted(h.callbacks, h.redactor, h.sessionID, turnID, rec.ToolCallID, name, status, summary)

	case "agent_end":
		// Record the latest assistant stop reason/error, but do NOT release turn
		// ownership yet: Pi 1.10.0 may run agent_before_settle hooks or continue
		// execution before emitting the terminal agent_settled event (or clean EOF).
		stopReason, errMsg := extractPiLastAssistantStatus(rec.Messages)
		h.mu.Lock()
		if h.closed || h.activeTurnID != turnID {
			h.mu.Unlock()
			return
		}
		if stopReason != "" {
			h.lastStopReason = stopReason
		}
		if errMsg != "" {
			h.lastErrorMessage = errMsg
		}
		h.sawAgentEnd = true
		h.agentEndWillRetry = rec.WillRetry
		h.mu.Unlock()

	case "agent_settled":
		h.mu.Lock()
		stopReason := h.lastStopReason
		errMsg := h.lastErrorMessage
		h.mu.Unlock()

		switch {
		case rec.Aborted || stopReason == "aborted":
			h.finishTurn(turnID, false, "aborted", "", "")
		case stopReason == "error":
			h.finishTurn(turnID, true, "", "pi_error", cmp.Or(h.redactor.scrubString(strings.TrimSpace(errMsg)), "agent turn failed"))
		default:
			h.finishTurn(turnID, false, "completed", "", "")
		}
	}
}

func (h *piSessionHandle) handleMessageUpdate(turnID string, raw json.RawMessage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var ev struct {
		Type   string `json:"type"`
		Delta  string `json:"delta"`
		Reason string `json:"reason"`
		Error  struct {
			ErrorMessage string `json:"errorMessage"`
			Message      string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	switch ev.Type {
	case "text_delta":
		if ev.Delta == "" {
			return
		}
		h.mu.Lock()
		if h.closed || h.activeTurnID != turnID {
			h.mu.Unlock()
			return
		}
		h.sawTextDelta = true
		safe := h.streams.Delta("message", ev.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, turnID, EventMessageDelta, "message", safe)

	case "thinking_delta":
		if ev.Delta == "" {
			return
		}
		h.mu.Lock()
		if h.closed || h.activeTurnID != turnID {
			h.mu.Unlock()
			return
		}
		safe := h.streams.Delta("reasoning_thinking", ev.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, turnID, EventReasoningDelta, "reasoning_thinking", safe)

	case "error":
		h.mu.Lock()
		if h.activeTurnID == turnID {
			if ev.Reason == "aborted" {
				h.lastStopReason = "aborted"
			} else {
				h.lastStopReason = "error"
			}
			if msg := cmp.Or(strings.TrimSpace(ev.Error.ErrorMessage), strings.TrimSpace(ev.Error.Message)); msg != "" {
				h.lastErrorMessage = msg
			}
		}
		h.mu.Unlock()
	}
}

func (h *piSessionHandle) handleMessageEnd(turnID string, raw json.RawMessage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var msg struct {
		Role         string          `json:"role"`
		Content      json.RawMessage `json:"content"`
		StopReason   string          `json:"stopReason"`
		ErrorMessage string          `json:"errorMessage"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Role != "assistant" {
		return
	}
	h.mu.Lock()
	if h.closed || h.activeTurnID != turnID {
		h.mu.Unlock()
		return
	}
	sawDelta := h.sawTextDelta
	h.sawTextDelta = false
	if msg.StopReason != "" {
		h.lastStopReason = msg.StopReason
	}
	if strings.TrimSpace(msg.ErrorMessage) != "" {
		h.lastErrorMessage = strings.TrimSpace(msg.ErrorMessage)
	}
	var safe string
	if !sawDelta {
		if text := extractPiMessageText(msg.Content); text != "" {
			safe = h.streams.Delta("message", text)
		}
	}
	h.mu.Unlock()
	emitDelta(h.callbacks, h.sessionID, turnID, EventMessageDelta, "message", safe)
}

func (h *piSessionHandle) finishTurn(turnID string, failed bool, stopReason, errCode, errMsg string) {
	h.mu.Lock()
	if h.closed || h.activeTurnID != turnID {
		h.mu.Unlock()
		return
	}
	flushed := flushStreamEvents(h.sessionID, turnID, h.streams)
	h.activeTurnID = ""
	h.sawTextDelta = false
	h.sawAgentEnd = false
	h.agentEndWillRetry = false
	h.lastStopReason = ""
	h.lastErrorMessage = ""
	clear(h.toolNames)
	h.mu.Unlock()

	for _, ev := range flushed {
		h.callbacks.Emit(ev)
	}
	if failed {
		emitTurnFailed(h.callbacks, h.sessionID, turnID, errCode, errMsg)
		return
	}
	emitTurnCompleted(h.callbacks, h.sessionID, turnID, stopReason)
}

func extractPiMessageText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
		return ""
	}
	if trimmed[0] != '[' {
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type == "text" && blk.Text != "" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func extractPiToolContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var obj struct {
		Content json.RawMessage `json:"content"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(trimmed, &obj) != nil {
		return ""
	}
	if text := strings.TrimSpace(extractPiMessageText(obj.Content)); text != "" {
		return text
	}
	return strings.TrimSpace(obj.Text)
}

func extractPiLastAssistantStatus(raw json.RawMessage) (stopReason, errorMessage string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return "", ""
	}
	var msgs []struct {
		Role         string `json:"role"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal(trimmed, &msgs) != nil {
		return "", ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return msgs[i].StopReason, strings.TrimSpace(msgs[i].ErrorMessage)
		}
	}
	return "", ""
}

func buildPiToolTitle(name string, rawArgs json.RawMessage, redactor secretRedactor) string {
	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var args map[string]any
		if json.Unmarshal(trimmed, &args) == nil {
			for _, key := range []string{"command", "path", "file_path", "query", "pattern", "sql"} {
				if val, ok := args[key].(string); ok && strings.TrimSpace(val) != "" {
					return truncateText(name+": "+redactor.scrubString(strings.TrimSpace(val)), 160)
				}
			}
		}
	}
	return name
}

func classifyPiToolKind(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case lower == "bash":
		return "command"
	case lower == "read", lower == "grep", lower == "find", lower == "ls":
		return "read"
	case lower == "edit", lower == "write":
		return "file_change"
	case strings.HasPrefix(lower, "mcp__") || strings.HasPrefix(lower, "controlhub_bridge_"):
		return "mcp"
	default:
		return "tool"
	}
}
