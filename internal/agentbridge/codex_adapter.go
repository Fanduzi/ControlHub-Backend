package agentbridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	maxCodexPreAckNotifs    = 256
	maxCodexFileChangeBytes = 3072
	codexTurnStartTimeout   = 30 * time.Second
	codexInterruptTimeout   = 5 * time.Second
)

type CodexRuntimeConfig struct {
	Binary        string
	ExtraArgs     []string
	ExtraEnv      []string
	InitTimeout   time.Duration
	ShutdownGrace time.Duration
	ProbeTimeout  time.Duration
}

type CodexAppServerAdapter struct {
	binary        string
	extraArgs     []string
	extraEnv      []string
	initTimeout   time.Duration
	shutdownGrace time.Duration
	probeTimeout  time.Duration
	versionCache  versionProbeCache
}

func NewCodexRuntime(cfg CodexRuntimeConfig) *CodexAppServerAdapter {
	return &CodexAppServerAdapter{
		binary:        cmp.Or(strings.TrimSpace(cfg.Binary), "codex"),
		extraArgs:     append([]string(nil), cfg.ExtraArgs...),
		extraEnv:      append([]string(nil), cfg.ExtraEnv...),
		initTimeout:   cmp.Or(cfg.InitTimeout, defaultRPCInitTimeout),
		shutdownGrace: cmp.Or(cfg.ShutdownGrace, defaultShutdownGrace),
		probeTimeout:  cmp.Or(cfg.ProbeTimeout, defaultProbeTimeout),
	}
}

func (a *CodexAppServerAdapter) ID() string          { return "codex" }
func (a *CodexAppServerAdapter) DisplayName() string { return "Codex app-server" }
func (a *CodexAppServerAdapter) Available() (bool, string) {
	_, ok, reason := checkExecutableAvailable(a.binary)
	return ok, reason
}

func (a *CodexAppServerAdapter) DescribeAdapter() AdapterInfo {
	resolvedBin, ok, reason := checkExecutableAvailable(a.binary)
	info := AdapterInfo{
		ID:                      a.ID(),
		DisplayName:             a.DisplayName(),
		Available:               ok,
		SupportsModelSelection:  true,
		SupportsEffort:          true,
		SupportsEphemeralToggle: true,
	}
	if !ok {
		a.versionCache.Reset()
		info.UnavailableReason = reason
		return info
	}
	info.CLIVersion = a.versionCache.GetOrProbe(context.Background(), resolvedBin, a.extraArgs, a.extraEnv, a.probeTimeout, false)
	return info
}

func (a *CodexAppServerAdapter) Rescan(ctx context.Context) {
	a.versionCache.Reset()
	resolvedBin, ok, _ := checkExecutableAvailable(a.binary)
	if !ok {
		return
	}
	a.versionCache.GetOrProbe(ctx, resolvedBin, a.extraArgs, a.extraEnv, a.probeTimeout, true)
}

type codexMCPIsolation struct{ ServerName, TokenEnv, URLEnv string }

func newCodexMCPIsolation() (codexMCPIsolation, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return codexMCPIsolation{}, err
	}
	s := hex.EncodeToString(raw[:])
	return codexMCPIsolation{"controlhub_bridge_" + s, "CONTROLHUB_BRIDGE_TOKEN_" + s, "CONTROLHUB_BRIDGE_SECRET_URL_" + s}, nil
}

func (a *CodexAppServerAdapter) buildSpawnArgs(mcpCfg MCPConfig, iso codexMCPIsolation) []string {
	args := append(append([]string(nil), a.extraArgs...), "app-server", "--stdio", "-c", "features.hooks=false", "-c", "notify=[]")
	if mcpCfg.Configured() {
		mcpArgs := append(effectiveMCPArgs(mcpCfg), "--token-env="+iso.TokenEnv, "--url-env="+iso.URLEnv)
		if mcpCfg.AllowInsecureLoopback {
			mcpArgs = append(mcpArgs, "--allow-insecure-loopback")
		}
		p := "mcp_servers." + iso.ServerName + "."
		args = append(args,
			"-c", "shell_environment_policy.ignore_default_excludes=false",
			"-c", p+"command="+tomlQuoteString(mcpCfg.Command),
			"-c", p+"args="+tomlQuoteStringArray(mcpArgs),
			"-c", p+"env_vars="+tomlQuoteStringArray([]string{iso.TokenEnv, iso.URLEnv}),
			"-c", p+"required=true",
		)
	}
	return args
}

func (a *CodexAppServerAdapter) StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error) {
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
	ephemeral := true
	if req.Ephemeral != nil {
		ephemeral = *req.Ephemeral
	}
	if callbacks == nil {
		callbacks = CallbackFuncs{}
	}
	workspaceDir, err := canonicalizeDir(req.WorkspaceDir)
	if err != nil {
		return nil, errors.New("authorized workspace directory is invalid or inaccessible")
	}

	var iso codexMCPIsolation
	if req.MCPConfig.Configured() {
		if iso, err = newCodexMCPIsolation(); err != nil {
			return nil, errors.New("failed to initialize isolated codex mcp configuration")
		}
	}

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	handle := &codexSessionHandle{
		redactor: redactor, streams: newStreamRedactor(redactor), callbacks: callbacks,
		sessionID: req.SessionID, workspaceDir: workspaceDir, action: req.Action,
		model: model, effort: effort,
		initialContext: append(json.RawMessage(nil), req.Context...),
		sessionCtx:     sessionCtx, sessionCancel: sessionCancel,
		fileChanges: make(map[string]codexFileChangePreview), streamedMessageItems: make(map[string]bool),
	}

	env := buildChildEnv(os.Environ(), a.extraEnv)
	if req.MCPConfig.Configured() {
		env = append(env, iso.URLEnv+"="+req.MCPConfig.URL, iso.TokenEnv+"="+req.MCPConfig.PersonalToken)
	}
	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command: resolvedBin, Args: a.buildSpawnArgs(req.MCPConfig, iso),
		Dir: workspaceDir, Env: env, Redactor: redactor, ShutdownGrace: a.shutdownGrace,
		AllowOmitted: true, OnNotification: handle.handleNotification,
		OnRequest: handle.handleServerRequest, OnExit: handle.handleProcessExit,
	})
	if err != nil {
		sessionCancel()
		return nil, errors.New("failed to launch codex app-server")
	}
	handle.rpc = rpc
	cleanup := func() { sessionCancel(); _ = rpc.Close(context.Background()) }

	initCtx, cancel := context.WithTimeout(ctx, a.initTimeout)
	defer cancel()

	var initResp struct {
		UserAgent      string `json:"userAgent"`
		CodexHome      string `json:"codexHome"`
		PlatformFamily string `json:"platformFamily"`
		PlatformOS     string `json:"platformOs"`
	}
	if err := rpc.Call(initCtx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "controlhub-agent-bridge", "version": BridgeVersion},
		"capabilities": map[string]any{},
	}, &initResp); err != nil || strings.TrimSpace(initResp.UserAgent) == "" ||
		strings.TrimSpace(initResp.CodexHome) == "" || strings.TrimSpace(initResp.PlatformFamily) == "" || strings.TrimSpace(initResp.PlatformOS) == "" {
		cleanup()
		return nil, errors.New("codex initialize handshake failed")
	}
	if err := rpc.Notify(initCtx, "initialized", map[string]any{}); err != nil {
		cleanup()
		return nil, errors.New("codex initialized notification failed")
	}

	devInstr := req.DeveloperInstructions
	if req.MCPConfig.Configured() {
		devInstr = BuildActionDeveloperInstructions(req.Action, iso.ServerName)
	}
	var tr struct {
		Thread struct {
			ID        string `json:"id"`
			Ephemeral *bool  `json:"ephemeral"`
		} `json:"thread"`
		ApprovalsReviewer string `json:"approvalsReviewer"`
		ApprovalPolicy    string `json:"approvalPolicy"`
		Sandbox           struct {
			Type          string `json:"type"`
			NetworkAccess *bool  `json:"networkAccess"`
		} `json:"sandbox"`
		Cwd string `json:"cwd"`
	}
	threadParams := map[string]any{
		"cwd":                   workspaceDir,
		"sandbox":               "read-only",
		"approvalPolicy":        "on-request",
		"approvalsReviewer":     "user",
		"ephemeral":             ephemeral,
		"developerInstructions": devInstr,
	}
	if model != "" {
		threadParams["model"] = model
	}
	if effort != "" {
		threadParams["config"] = map[string]any{"model_reasoning_effort": effort}
	}
	if err := rpc.Call(initCtx, "thread/start", threadParams, &tr); err != nil {
		cleanup()
		return nil, errors.New("codex thread/start failed")
	}
	resolvedCwd, cwdErr := canonicalizeDir(tr.Cwd)
	if strings.TrimSpace(tr.Thread.ID) == "" || tr.Thread.Ephemeral == nil || *tr.Thread.Ephemeral != ephemeral ||
		tr.ApprovalsReviewer != "user" || (tr.ApprovalPolicy != "on-request" && tr.ApprovalPolicy != "untrusted") ||
		tr.Sandbox.Type != "readOnly" || tr.Sandbox.NetworkAccess == nil || *tr.Sandbox.NetworkAccess ||
		cwdErr != nil || resolvedCwd != workspaceDir {
		cleanup()
		return nil, errors.New("codex thread/start failed read-only sandbox or workspace verification")
	}

	handle.mu.Lock()
	handle.threadID = tr.Thread.ID
	handle.mu.Unlock()
	return handle, nil
}

func canonicalizeDir(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("directory path is empty")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(resolved)
	if info, err := os.Stat(clean); err != nil || !info.IsDir() {
		return "", errors.New("path is not a directory")
	}
	return clean, nil
}

type codexFileChangePreview struct{ Title, Detail string }
type codexBufferedNotif struct {
	method string
	params json.RawMessage
}

type codexSessionHandle struct {
	rpc            *stdioRPCClient
	redactor       secretRedactor
	streams        *streamRedactor
	callbacks      SessionCallbacks
	sessionID      string
	workspaceDir   string
	action         Action
	model          string
	effort         string
	initialContext json.RawMessage
	sessionCtx     context.Context
	sessionCancel  context.CancelFunc

	mu                   sync.Mutex
	notifMu              sync.Mutex
	threadID             string
	closed               bool
	transportClosed      bool
	onTransportClosed    func()
	turnCount            int
	starting             bool
	startDoneCh          chan struct{}
	preAckNotifs         []codexBufferedNotif
	activeTurnID         string
	activePublicTurnID   string
	turnCtx              context.Context
	turnCancel           context.CancelFunc
	turnStartedEmitted   bool
	fileChanges          map[string]codexFileChangePreview
	streamedMessageItems map[string]bool
}

func (h *codexSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	already := h.transportClosed
	h.onTransportClosed = fn
	h.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

func (h *codexSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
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
	var effectiveCtx json.RawMessage
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if h.turnCount == 0 {
		effectiveCtx = h.initialContext
	}
	startDone := make(chan struct{})
	turnCtx, turnCancel := context.WithCancel(h.sessionCtx)
	h.starting, h.startDoneCh = true, startDone
	h.activePublicTurnID = strings.TrimSpace(req.TurnID)
	h.turnCtx, h.turnCancel = turnCtx, turnCancel
	h.preAckNotifs, h.turnStartedEmitted = nil, false
	clear(h.fileChanges)
	clear(h.streamedMessageItems)
	h.streams.Reset()
	threadID := h.threadID
	h.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, codexTurnStartTimeout)
	defer cancel()
	var resp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	turnParams := map[string]any{
		"threadId": threadID, "cwd": h.workspaceDir, "approvalPolicy": "on-request",
		"input": []map[string]any{{"type": "text", "text": formatTurnPrompt("", h.action, effectiveCtx, req.Prompt)}},
	}
	if h.model != "" {
		turnParams["model"] = h.model
	}
	if h.effort != "" {
		turnParams["effort"] = h.effort
	}
	err := h.rpc.Call(callCtx, "turn/start", turnParams, &resp)

	h.notifMu.Lock()
	defer h.notifMu.Unlock()

	h.mu.Lock()
	h.starting = false
	if h.startDoneCh == startDone {
		close(startDone)
		h.startDoneCh = nil
	}
	if err != nil || strings.TrimSpace(resp.Turn.ID) == "" {
		cancelTurn := h.turnCancel
		h.activePublicTurnID, h.preAckNotifs, h.turnCtx, h.turnCancel = "", nil, nil, nil
		h.mu.Unlock()
		if cancelTurn != nil {
			cancelTurn()
		}
		if err != nil {
			return "", fmt.Errorf("codex turn/start failed: %w", err)
		}
		return "", errors.New("codex turn/start returned empty turn.id")
	}
	h.activeTurnID = resp.Turn.ID
	h.turnCount++
	pending := h.preAckNotifs
	h.preAckNotifs = nil
	h.mu.Unlock()

	for _, n := range pending {
		h.dispatchNotification(n.method, n.params)
	}
	return resp.Turn.ID, nil
}

func (h *codexSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	targetTurnID, threadID := cmp.Or(h.activeTurnID, strings.TrimSpace(turnID)), h.threadID
	cancelTurn := h.turnCancel
	h.mu.Unlock()

	if cancelTurn != nil {
		cancelTurn()
	}
	if targetTurnID == "" || threadID == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, codexInterruptTimeout)
	defer cancel()
	return h.rpc.Call(callCtx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": targetTurnID}, nil)
}

func (h *codexSessionHandle) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed, h.starting, h.activeTurnID, h.activePublicTurnID, h.preAckNotifs = true, false, "", "", nil
	if h.startDoneCh != nil {
		close(h.startDoneCh)
		h.startDoneCh = nil
	}
	cancelTurn := h.turnCancel
	h.turnCtx, h.turnCancel = nil, nil
	h.mu.Unlock()

	h.sessionCancel()
	if cancelTurn != nil {
		cancelTurn()
	}
	if h.rpc != nil {
		return h.rpc.Close(ctx)
	}
	return nil
}

func (h *codexSessionHandle) handleProcessExit(_ error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed, h.transportClosed = true, true
	if h.startDoneCh != nil {
		close(h.startDoneCh)
		h.startDoneCh = nil
	}
	activeTurn := cmp.Or(h.activePublicTurnID, h.activeTurnID)
	hadTurn := h.starting || h.activeTurnID != ""
	var flushed []BridgeEvent
	if hadTurn {
		flushed = flushStreamEvents(h.sessionID, activeTurn, h.streams)
	}
	h.starting, h.activeTurnID, h.activePublicTurnID, h.preAckNotifs = false, "", "", nil
	cancelTurn := h.turnCancel
	h.turnCtx, h.turnCancel = nil, nil
	onClosed := h.onTransportClosed
	h.mu.Unlock()

	h.sessionCancel()
	if cancelTurn != nil {
		cancelTurn()
	}
	for _, ev := range flushed {
		h.callbacks.Emit(ev)
	}
	if hadTurn {
		emitTurnFailed(h.callbacks, h.sessionID, activeTurn, "process_exited", "codex subprocess exited unexpectedly")
	}
	if onClosed != nil {
		onClosed()
	}
}
