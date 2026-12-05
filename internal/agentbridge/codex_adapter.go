package agentbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CodexRuntimeConfig configures the local Codex app-server stdio adapter.
type CodexRuntimeConfig struct {
	Binary        string
	ExtraArgs     []string // Optional args prepended before "app-server" (primarily for tests).
	ExtraEnv      []string // Optional env entries appended to child env (primarily for tests).
	InitTimeout   time.Duration
	ShutdownGrace time.Duration
}

// CodexAppServerAdapter implements Runtime over `codex app-server --stdio`.
type CodexAppServerAdapter struct {
	binary        string
	extraArgs     []string
	extraEnv      []string
	initTimeout   time.Duration
	shutdownGrace time.Duration
}

// NewCodexRuntime constructs a CodexAppServerAdapter with safe defaults.
func NewCodexRuntime(cfg CodexRuntimeConfig) *CodexAppServerAdapter {
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = "codex"
	}
	initTimeout := cfg.InitTimeout
	if initTimeout <= 0 {
		initTimeout = defaultRPCInitTimeout
	}
	shutdownGrace := cfg.ShutdownGrace
	if shutdownGrace <= 0 {
		shutdownGrace = defaultShutdownGrace
	}
	return &CodexAppServerAdapter{
		binary:        bin,
		extraArgs:     append([]string(nil), cfg.ExtraArgs...),
		extraEnv:      append([]string(nil), cfg.ExtraEnv...),
		initTimeout:   initTimeout,
		shutdownGrace: shutdownGrace,
	}
}

func (a *CodexAppServerAdapter) ID() string {
	return "codex"
}

func (a *CodexAppServerAdapter) DisplayName() string {
	return "Codex app-server"
}

func (a *CodexAppServerAdapter) Available() (bool, string) {
	_, ok, reason := checkExecutableAvailable(a.binary)
	return ok, reason
}

func (a *CodexAppServerAdapter) buildSpawnArgs(mcpCfg MCPConfig) []string {
	args := make([]string, 0, len(a.extraArgs)+12)
	args = append(args, a.extraArgs...)
	args = append(args, "app-server", "--stdio")
	// Always exclude CONTROLHUB_* variables from Codex shell tool environments so
	// agent shell commands never inherit CONTROLHUB_PERSONAL_TOKEN, while
	// mcp_servers.controlhub.env_vars still passes them strictly to controlhub-mcp.
	args = append(args, "-c", `shell_environment_policy.exclude=["CONTROLHUB_PERSONAL_TOKEN","CONTROLHUB_MCP_URL","CONTROLHUB_MCP_ALLOWED_TOOLS","CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK"]`)

	if mcpCfg.Configured() {
		args = append(args, "-c", "mcp_servers.controlhub.command="+tomlQuoteString(mcpCfg.Command))
		if mcpArgs := effectiveMCPArgs(mcpCfg); len(mcpArgs) > 0 {
			args = append(args, "-c", "mcp_servers.controlhub.args="+tomlQuoteStringArray(mcpArgs))
		}
		envVars := []string{"CONTROLHUB_MCP_URL", "CONTROLHUB_PERSONAL_TOKEN", "CONTROLHUB_MCP_ALLOWED_TOOLS"}
		if mcpCfg.AllowInsecureLoopback {
			envVars = append(envVars, "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK")
		}
		args = append(args, "-c", "mcp_servers.controlhub.env_vars="+tomlQuoteStringArray(envVars))
	}
	return args
}

// StartSession spawns a dedicated read-only `codex app-server --stdio` child,
// runs the initialize -> initialized -> thread/start handshake, and returns a live SessionHandle.
func (a *CodexAppServerAdapter) StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error) {
	resolvedBin, ok, reason := checkExecutableAvailable(a.binary)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAdapterUnavailable, reason)
	}
	if callbacks == nil {
		callbacks = CallbackFuncs{}
	}

	if err := verifyCanonicalWorkspaceDir(req.WorkspaceDir); err != nil {
		return nil, errors.New("authorized workspace directory is invalid or inaccessible")
	}
	if err := verifyMCPConfigBeforeLaunch(req.MCPConfig); err != nil {
		return nil, err
	}
	immutableWorkspace := req.WorkspaceDir

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	handle := &codexSessionHandle{
		redactor:             redactor,
		callbacks:            callbacks,
		sessionID:            req.SessionID,
		workspaceDir:         immutableWorkspace,
		action:               req.Action,
		initialContext:       append(json.RawMessage(nil), req.Context...),
		sessionCtx:           sessionCtx,
		sessionCancel:        sessionCancel,
		turnTerminalEmitted:  make(map[string]bool),
		streamedMessageItems: make(map[string]bool),
		approvalCancels:      make(map[uint64]context.CancelFunc),
	}

	args := a.buildSpawnArgs(req.MCPConfig)
	env := buildChildEnv(os.Environ(), req.MCPConfig, true, a.extraEnv)

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:        resolvedBin,
		Args:           args,
		Dir:            immutableWorkspace,
		Env:            env,
		Redactor:       redactor,
		ShutdownGrace:  a.shutdownGrace,
		AllowOmitted:   true, // Codex app-server frames may omit the "jsonrpc" key
		OnNotification: handle.handleNotification,
		OnRequest:      handle.handleServerRequest,
		OnExit:         handle.handleProcessExit,
	})
	if err != nil {
		sessionCancel()
		return nil, errors.New("failed to launch codex app-server")
	}
	handle.rpc = rpc

	initCtx, cancel := context.WithTimeout(ctx, a.initTimeout)
	defer cancel()

	// 1. initialize
	initParams := map[string]any{
		"clientInfo": map[string]any{
			"name":    "controlhub-agent-bridge",
			"version": BridgeVersion,
		},
		"capabilities": map[string]any{},
	}
	var initResp codexInitializeResponse
	if err := rpc.Call(initCtx, "initialize", initParams, &initResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("codex initialize handshake failed")
	}
	if err := verifyCodexInitialize(initResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, err
	}

	// 2. initialized notification
	if err := rpc.Notify("initialized", map[string]any{}); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("codex initialized notification failed")
	}

	// 3. thread/start (strictly read-only sandbox + explicit approval policy)
	threadParams := map[string]any{
		"cwd":                   immutableWorkspace,
		"sandbox":               "read-only",
		"approvalPolicy":        "on-request",
		"approvalsReviewer":     "user",
		"ephemeral":             true,
		"developerInstructions": req.DeveloperInstructions,
	}
	var threadResp codexThreadStartResponse
	if err := rpc.Call(initCtx, "thread/start", threadParams, &threadResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("codex thread/start failed")
	}

	threadID, verifyErr := verifyCodexThreadStart(threadResp, immutableWorkspace)
	if verifyErr != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, verifyErr
	}

	handle.mu.Lock()
	handle.threadID = threadID
	handle.mu.Unlock()

	return handle, nil
}

type codexInitializeResponse struct {
	UserAgent      string `json:"userAgent"`
	CodexHome      string `json:"codexHome"`
	PlatformFamily string `json:"platformFamily"`
	PlatformOS     string `json:"platformOs"`
}

func verifyCodexInitialize(resp codexInitializeResponse) error {
	for name, value := range map[string]string{
		"userAgent":      resp.UserAgent,
		"codexHome":      resp.CodexHome,
		"platformFamily": resp.PlatformFamily,
		"platformOs":     resp.PlatformOS,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("codex initialize response is missing %s", name)
		}
	}
	return nil
}

// codexThreadStartResponse mirrors the app-server ThreadStartResponse fields the
// bridge verifies before admitting a session.
type codexThreadStartResponse struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
	ApprovalsReviewer string `json:"approvalsReviewer"`
	ApprovalPolicy    string `json:"approvalPolicy"`
	Sandbox           struct {
		Type          string `json:"type"`
		NetworkAccess bool   `json:"networkAccess"`
	} `json:"sandbox"`
	Cwd string `json:"cwd"`
}

func verifyCodexThreadStart(resp codexThreadStartResponse, canonicalWorkspace string) (string, error) {
	threadID := strings.TrimSpace(resp.Thread.ID)
	if threadID == "" {
		return "", errors.New("codex thread/start returned empty thread.id")
	}
	if resp.ApprovalsReviewer != "user" {
		return "", errors.New("codex thread/start returned unexpected approvalsReviewer (expected user)")
	}
	if resp.ApprovalPolicy != "on-request" && resp.ApprovalPolicy != "untrusted" {
		return "", errors.New("codex thread/start returned unexpected approvalPolicy (expected on-request or untrusted)")
	}
	if resp.Sandbox.Type != "readOnly" {
		return "", errors.New("codex thread/start returned unexpected sandbox.type (expected readOnly)")
	}
	if resp.Sandbox.NetworkAccess {
		return "", errors.New("codex thread/start enabled sandbox.networkAccess (expected false)")
	}
	if !matchesCanonicalWorkspace(resp.Cwd, canonicalWorkspace) {
		return "", errors.New("codex thread/start returned a cwd outside the authorized workspace")
	}
	return threadID, nil
}

func canonicalizeExistingDir(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("workspace path is empty")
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
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", errors.New("workspace path is not a directory")
	}
	return clean, nil
}

// matchesCanonicalWorkspace resolves only respCwd via EvalSymlinks and compares
// it directly against the immutable startup canonicalDir (never re-resolving
// the expected path, preventing dual-resolution agreement on a swapped symlink).
func matchesCanonicalWorkspace(respCwd, immutableCanonicalDir string) bool {
	respCwd = strings.TrimSpace(respCwd)
	if respCwd == "" || immutableCanonicalDir == "" {
		return false
	}
	resolved, err := canonicalizeExistingDir(respCwd)
	if err != nil {
		return false
	}
	return resolved == filepath.Clean(immutableCanonicalDir)
}

const (
	maxCodexTrackedItems   = 1024
	maxCodexTrackedTurns   = 256
	maxCodexPreAckBuffered = 256
)

var (
	codexReconcileStartTimeout = 5 * time.Second
	codexInterruptTimeout      = 5 * time.Second
)

type codexBufferedNotif struct {
	method string
	params json.RawMessage
	turnID string
}

type codexSessionHandle struct {
	rpc            *stdioRPCClient
	redactor       secretRedactor
	callbacks      SessionCallbacks
	sessionID      string
	workspaceDir   string
	action         Action
	initialContext json.RawMessage

	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	turnWG        sync.WaitGroup

	mu                    sync.Mutex
	closed                bool
	threadID              string
	turnCount             int
	activeTurnID          string
	activePublicTurnID    string
	startingTurn          bool
	flushingPreAck        bool
	startDoneCh           chan struct{}
	preAckNotifs          map[string][]codexBufferedNotif
	preAckBufferedCount   int
	preAckQueue           []codexBufferedNotif
	pendingPublicTurnID   string
	cancelRequested       bool
	reconcileDone         chan struct{}
	reconcilePublicTurnID string
	reconcileErr          error
	turnTerminalEmitted   map[string]bool
	turnTerminalOrder     []string
	streamedMessageItems  map[string]bool
	nextApprovalKey       uint64
	approvalCancels       map[uint64]context.CancelFunc
	onTransportGone       func()
	transportGoneFired    bool
}

func (h *codexSessionHandle) emitTurnIDLocked() string {
	if h.activePublicTurnID != "" {
		return h.activePublicTurnID
	}
	return h.activeTurnID
}

func (h *codexSessionHandle) finishStartFailureLocked() {
	h.startingTurn = false
	h.flushingPreAck = false
	h.pendingPublicTurnID = ""
	h.cancelRequested = false
	h.preAckNotifs = nil
	h.preAckBufferedCount = 0
	h.preAckQueue = nil
	if h.startDoneCh != nil {
		close(h.startDoneCh)
		h.startDoneCh = nil
	}
}

// OnTransportClosed registers a callback fired once when the child exits
// unexpectedly so the session manager can retire the dead managed session.
func (h *codexSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onTransportGone = fn
	fire := h.closed && !h.transportGoneFired && fn != nil
	if fire {
		h.transportGoneFired = true
	}
	h.mu.Unlock()
	if fire {
		fn()
	}
}

func (h *codexSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	threadID := h.threadID
	h.turnCount++
	turnNum := h.turnCount
	h.startingTurn = true
	h.flushingPreAck = false
	h.pendingPublicTurnID = strings.TrimSpace(req.TurnID)
	h.cancelRequested = false
	h.preAckNotifs = make(map[string][]codexBufferedNotif)
	h.preAckBufferedCount = 0
	h.preAckQueue = nil
	h.startDoneCh = make(chan struct{})
	var effectiveCtx json.RawMessage
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if turnNum == 1 {
		effectiveCtx = h.initialContext
	}
	h.mu.Unlock()

	formattedPrompt := formatTurnPrompt("", h.action, effectiveCtx, req.Prompt)

	params := map[string]any{
		"threadId": threadID,
		"input": []map[string]any{
			{
				"type": "text",
				"text": formattedPrompt,
			},
		},
		"cwd":            h.workspaceDir,
		"approvalPolicy": "on-request",
	}

	_, resCh, startErr := h.rpc.startCall(ctx, "turn/start", params)
	if startErr != nil {
		h.mu.Lock()
		h.finishStartFailureLocked()
		h.mu.Unlock()
		return "", errors.New("codex turn/start failed")
	}

	decodeTurnStart := func(res rpcCallResult) (string, error) {
		if res.err != nil {
			return "", errors.New("codex turn/start failed")
		}
		var resp struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if len(bytes.TrimSpace(res.result)) == 0 || json.Unmarshal(res.result, &resp) != nil {
			return "", errors.New("codex turn/start returned invalid response")
		}
		tid := strings.TrimSpace(resp.Turn.ID)
		if tid == "" {
			return "", errors.New("codex turn/start returned empty turn.id")
		}
		return tid, nil
	}

	completeStart := func(res rpcCallResult) (string, error) {
		turnID, err := decodeTurnStart(res)
		if err != nil {
			h.mu.Lock()
			h.finishStartFailureLocked()
			h.mu.Unlock()
			return "", err
		}

		h.mu.Lock()
		if h.closed {
			h.finishStartFailureLocked()
			h.mu.Unlock()
			return "", ErrSessionClosed
		}
		cancelEarly := h.cancelRequested
		publicTurnID := h.pendingPublicTurnID
		h.startingTurn = false
		h.cancelRequested = false
		h.pendingPublicTurnID = ""
		h.activeTurnID = turnID
		h.activePublicTurnID = publicTurnID
		buffered := h.preAckNotifs[turnID]
		h.preAckNotifs = nil
		h.preAckBufferedCount = 0
		h.flushingPreAck = len(buffered) > 0
		h.preAckQueue = buffered
		if h.startDoneCh != nil {
			close(h.startDoneCh)
			h.startDoneCh = nil
		}
		emitTurnID := h.emitTurnIDLocked()
		h.mu.Unlock()

		// Drain ONLY buffered pre-ack notifications belonging to the exact
		// authoritative result.turn.id in strict FIFO order (discarding all others).
		if len(buffered) > 0 {
			for {
				h.mu.Lock()
				if len(h.preAckQueue) == 0 || h.closed {
					h.flushingPreAck = false
					h.preAckQueue = nil
					h.mu.Unlock()
					break
				}
				batch := h.preAckQueue
				h.preAckQueue = nil
				h.mu.Unlock()
				for _, item := range batch {
					h.dispatchNotification(item.method, item.params, item.turnID, emitTurnID)
				}
			}
		}

		if cancelEarly {
			h.mu.Lock()
			stillActive := !h.closed && h.activeTurnID == turnID && !h.turnTerminalEmitted[turnID]
			h.mu.Unlock()
			if stillActive {
				if err := h.interrupt(context.Background(), turnID); err != nil {
					h.retireTransport()
					return turnID, err
				}
			}
		}
		return turnID, nil
	}

	select {
	case res := <-resCh:
		return completeStart(res)

	case <-ctx.Done():
		// Do NOT discard the in-flight turn/start RPC result when the caller
		// disconnects mid-request. Keep waiting in a bounded detached reconciler
		// so we immediately turn/interrupt the returned runtimeTurnID (or retire
		// the session if the reply is unusable, times out, or interrupt fails).
		h.mu.Lock()
		if h.closed {
			h.finishStartFailureLocked()
			h.mu.Unlock()
			return "", ctx.Err()
		}
		h.cancelRequested = true
		doneCh := make(chan struct{})
		h.reconcileDone = doneCh
		h.reconcilePublicTurnID = h.pendingPublicTurnID
		h.reconcileErr = nil
		h.turnWG.Add(1)
		h.mu.Unlock()

		go func() {
			defer h.turnWG.Done()
			var recErr error
			defer func() {
				h.mu.Lock()
				if h.startingTurn || h.startDoneCh != nil {
					h.finishStartFailureLocked()
				}
				h.reconcileErr = recErr
				h.reconcilePublicTurnID = ""
				if h.reconcileDone == doneCh {
					h.reconcileDone = nil
				}
				h.mu.Unlock()
				close(doneCh)
			}()

			timer := time.NewTimer(codexReconcileStartTimeout)
			defer timer.Stop()
			select {
			case res := <-resCh:
				turnID, err := decodeTurnStart(res)
				if err != nil {
					var rErr *rpcError
					if errors.As(res.err, &rErr) {
						// Explicit JSON-RPC error: Codex rejected turn/start and never started a turn.
						return
					}
					// Unusable/malformed/empty reply or transport error: cannot prove no
					// turn started on the child, so retire the session fail-closed.
					recErr = err
					h.retireTransport()
					return
				}
				h.mu.Lock()
				alreadyTerminal := h.turnTerminalEmitted[turnID]
				isClosed := h.closed
				buffered := h.preAckNotifs[turnID]
				h.startingTurn = false
				h.flushingPreAck = false
				h.pendingPublicTurnID = ""
				h.cancelRequested = false
				h.preAckNotifs = nil
				h.preAckBufferedCount = 0
				h.preAckQueue = nil
				if h.startDoneCh != nil {
					close(h.startDoneCh)
					h.startDoneCh = nil
				}
				if !alreadyTerminal && !isClosed {
					h.activeTurnID = turnID
					h.activePublicTurnID = h.reconcilePublicTurnID
				}
				emitTurnID := h.emitTurnIDLocked()
				h.mu.Unlock()

				// If a terminal notification already arrived pre-ack, dispatch it so
				// we don't drop terminal state or send a redundant turn/interrupt.
				for _, item := range buffered {
					if item.method == "turn/completed" || item.method == "error" {
						h.dispatchNotification(item.method, item.params, item.turnID, emitTurnID)
					}
				}

				h.mu.Lock()
				stillActive := !h.closed && h.activeTurnID == turnID && !h.turnTerminalEmitted[turnID]
				h.mu.Unlock()
				if !stillActive {
					return
				}
				if err := h.interrupt(context.Background(), turnID); err != nil {
					recErr = err
					h.retireTransport()
					return
				}
			case <-h.sessionCtx.Done():
				recErr = ErrSessionClosed
			case <-timer.C:
				// turn/start never replied after disconnect: retire the session so
				// an uninterruptible child turn can never remain stranded.
				recErr = errors.New("codex turn/start reconciliation timed out")
				h.retireTransport()
			}
		}()

		return "", ctx.Err()

	case <-h.rpc.done:
		select {
		case res := <-resCh:
			return completeStart(res)
		default:
		}
		h.mu.Lock()
		h.finishStartFailureLocked()
		h.mu.Unlock()
		return "", errors.New("codex turn/start failed")
	}
}

func (h *codexSessionHandle) retireTransport() {
	h.mu.Lock()
	var onGone func()
	if !h.closed && !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		onGone = h.onTransportGone
	}
	h.mu.Unlock()
	if onGone != nil {
		onGone()
	}
}

func (h *codexSessionHandle) interrupt(ctx context.Context, turnID string) error {
	h.mu.Lock()
	threadID := h.threadID
	h.mu.Unlock()

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, codexInterruptTimeout)
		defer cancel()
	}
	params := map[string]any{
		"threadId": threadID,
		"turnId":   turnID,
	}
	if err := h.rpc.Call(callCtx, "turn/interrupt", params, nil); err != nil {
		return errors.New("codex turn/interrupt failed")
	}
	return nil
}

func (h *codexSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Never accept an empty wildcard turnID: callers must identify the exact
	// active runtime or public turn ID to cancel.
	reqTurnID := strings.TrimSpace(turnID)
	if reqTurnID == "" {
		return errNoActiveTurn
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	if h.reconcileDone != nil {
		matchesReconcile := (h.reconcilePublicTurnID != "" && reqTurnID == h.reconcilePublicTurnID) ||
			(h.activeTurnID != "" && reqTurnID == h.activeTurnID)
		if !matchesReconcile {
			h.mu.Unlock()
			return errNoActiveTurn
		}
		reconcileCh := h.reconcileDone
		cancels := h.takeApprovalCancelsLocked()
		h.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		select {
		case <-reconcileCh:
			h.mu.Lock()
			recErr := h.reconcileErr
			h.mu.Unlock()
			return recErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var effectiveTurnID string
	var pendingOnly bool
	if h.activeTurnID != "" {
		matchesActive := reqTurnID == h.activeTurnID || (h.activePublicTurnID != "" && reqTurnID == h.activePublicTurnID)
		if !matchesActive {
			h.mu.Unlock()
			return errNoActiveTurn
		}
		effectiveTurnID = h.activeTurnID
	} else if h.startingTurn && h.pendingPublicTurnID != "" && reqTurnID == h.pendingPublicTurnID {
		// turn/start has not returned yet: interrupt as soon as it does.
		h.cancelRequested = true
		pendingOnly = true
	} else {
		h.mu.Unlock()
		return errNoActiveTurn
	}
	// Only cancel pending approvals AFTER confirming targetTurn matches.
	cancels := h.takeApprovalCancelsLocked()
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if pendingOnly {
		return nil
	}

	return h.interrupt(ctx, effectiveTurnID)
}

func (h *codexSessionHandle) Close(ctx context.Context) error {
	h.sessionCancel()

	h.mu.Lock()
	h.closed = true
	h.activeTurnID = ""
	h.activePublicTurnID = ""
	h.finishStartFailureLocked()
	cancels := h.takeApprovalCancelsLocked()
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	var err error
	if h.rpc != nil {
		err = h.rpc.Close(ctx)
	}
	h.turnWG.Wait()
	return err
}

func (h *codexSessionHandle) takeApprovalCancelsLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
	for k, fn := range h.approvalCancels {
		delete(h.approvalCancels, k)
		cancels = append(cancels, fn)
	}
	return cancels
}

func (h *codexSessionHandle) registerApprovalCancel(parent context.Context) (context.Context, func()) {
	apprCtx, cancel := context.WithCancel(parent)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return apprCtx, func() {}
	}
	h.nextApprovalKey++
	key := h.nextApprovalKey
	h.approvalCancels[key] = cancel
	h.mu.Unlock()

	return apprCtx, func() {
		cancel()
		h.mu.Lock()
		delete(h.approvalCancels, key)
		h.mu.Unlock()
	}
}

func (h *codexSessionHandle) cancelPendingApprovals() {
	h.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
	for k, fn := range h.approvalCancels {
		delete(h.approvalCancels, k)
		cancels = append(cancels, fn)
	}
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

func (h *codexSessionHandle) markTurnTerminalLocked(key string) bool {
	if key != "" && h.turnTerminalEmitted[key] {
		return false
	}
	if key != "" {
		if len(h.turnTerminalOrder) >= maxCodexTrackedTurns {
			oldest := h.turnTerminalOrder[0]
			h.turnTerminalOrder = h.turnTerminalOrder[1:]
			delete(h.turnTerminalEmitted, oldest)
		}
		h.turnTerminalEmitted[key] = true
		h.turnTerminalOrder = append(h.turnTerminalOrder, key)
	}
	if h.activeTurnID == key {
		h.activeTurnID = ""
		h.activePublicTurnID = ""
	}
	// Clear per-turn item tracking so long-lived sessions stay bounded in memory.
	h.streamedMessageItems = make(map[string]bool)
	return true
}

func (h *codexSessionHandle) markTurnTerminal(turnID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || turnID == "" {
		return false
	}
	return h.markTurnTerminalLocked(turnID)
}

func (h *codexSessionHandle) matchesThread(threadID string) bool {
	if threadID == "" {
		return true
	}
	h.mu.Lock()
	expected := h.threadID
	h.mu.Unlock()
	return expected == "" || threadID == expected
}

// waitAndMatchActiveApproval waits if turn/start is still awaiting its
// authoritative result.turn.id, then verifies threadID and turnID strictly match
// the active Codex turn and returns the turn ID to emit to callbacks.
func (h *codexSessionHandle) waitAndMatchActiveApproval(ctx context.Context, threadID, turnID string) (string, bool) {
	if turnID == "" {
		return "", false
	}
	h.mu.Lock()
	startDone := h.startDoneCh
	starting := h.startingTurn
	h.mu.Unlock()
	if starting && startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return "", false
		case <-h.sessionCtx.Done():
			return "", false
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.threadID == "" || threadID != h.threadID {
		return "", false
	}
	if h.activeTurnID == "" || turnID != h.activeTurnID || h.turnTerminalEmitted[turnID] {
		return "", false
	}
	return h.emitTurnIDLocked(), true
}

func (h *codexSessionHandle) handleProcessExit(_ error) {
	h.cancelPendingApprovals()

	h.mu.Lock()
	wasClosed := h.closed
	h.closed = true
	turnID := h.activeTurnID
	emitTurnID := h.emitTurnIDLocked()
	h.finishStartFailureLocked()
	emitFailed := !wasClosed && turnID != "" && h.markTurnTerminalLocked(turnID)
	var onGone func()
	if !wasClosed && !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		onGone = h.onTransportGone
	}
	h.mu.Unlock()

	if emitFailed {
		// Fixed safe browser-facing message; never expose raw child stderr.
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventTurnFailed,
			Payload: mustMarshalPayload(struct {
				TurnID  string `json:"turnId"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				TurnID:  emitTurnID,
				Code:    "process_exited",
				Message: "codex app-server subprocess exited unexpectedly",
			}),
		})
	}
	if onGone != nil {
		onGone()
	}
}

func extractCodexNotificationMeta(method string, params json.RawMessage) (threadID, turnID string, ok bool) {
	switch method {
	case "turn/started", "turn/completed":
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return "", "", false
		}
		return p.ThreadID, strings.TrimSpace(p.Turn.ID), true
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta",
		"item/started", "item/mcpToolCall/progress", "item/completed", "error":
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return "", "", false
		}
		return p.ThreadID, strings.TrimSpace(p.TurnID), true
	default:
		return "", "", false
	}
}

func (h *codexSessionHandle) handleNotification(method string, params json.RawMessage) {
	threadID, turnID, ok := extractCodexNotificationMeta(method, params)
	if !ok || !h.matchesThread(threadID) || turnID == "" {
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.startingTurn {
		// Buffer pre-ack notifications keyed by turnId until turn/start returns
		// the authoritative result.turn.id; all non-matching turnIds are discarded.
		if h.preAckBufferedCount < maxCodexPreAckBuffered {
			h.preAckNotifs[turnID] = append(h.preAckNotifs[turnID], codexBufferedNotif{
				method: method,
				params: append(json.RawMessage(nil), params...),
				turnID: turnID,
			})
			h.preAckBufferedCount++
		}
		h.mu.Unlock()
		return
	}
	if h.flushingPreAck {
		if turnID != h.activeTurnID {
			h.mu.Unlock()
			return
		}
		h.preAckQueue = append(h.preAckQueue, codexBufferedNotif{
			method: method,
			params: append(json.RawMessage(nil), params...),
			turnID: turnID,
		})
		h.mu.Unlock()
		return
	}
	if h.activeTurnID == "" || turnID != h.activeTurnID {
		h.mu.Unlock()
		return
	}
	emitTurnID := h.emitTurnIDLocked()
	h.mu.Unlock()

	h.dispatchNotification(method, params, turnID, emitTurnID)
}

func (h *codexSessionHandle) dispatchNotification(method string, params json.RawMessage, runtimeTurnID, emitTurnID string) {
	switch method {
	case "turn/started":
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventTurnStarted,
			Payload: mustMarshalPayload(struct {
				TurnID string `json:"turnId"`
			}{TurnID: emitTurnID}),
		})

	case "item/agentMessage/delta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		if p.ItemID != "" {
			h.mu.Lock()
			if len(h.streamedMessageItems) < maxCodexTrackedItems {
				h.streamedMessageItems[p.ItemID] = true
			}
			h.mu.Unlock()
		}
		if p.Delta == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventMessageDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: p.Delta}),
		})

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(params, &p); err != nil || p.Delta == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventReasoningDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: p.Delta}),
		})

	case "item/started":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		name, title, kind, isTool := h.describeToolItem(p.Item)
		if !isTool {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventToolStarted,
			Payload: mustMarshalPayload(struct {
				ToolCallID string `json:"toolCallId"`
				Name       string `json:"name"`
				Title      string `json:"title,omitempty"`
				Kind       string `json:"kind,omitempty"`
			}{
				ToolCallID: p.Item.ID,
				Name:       name,
				Title:      title,
				Kind:       kind,
			}),
		})

	case "item/mcpToolCall/progress":
		var p struct {
			ItemID  string `json:"itemId"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventToolProgress,
			Payload: mustMarshalPayload(struct {
				ToolCallID string `json:"toolCallId"`
				Message    string `json:"message"`
			}{
				ToolCallID: p.ItemID,
				Message:    h.redactor.scrubString(p.Message),
			}),
		})

	case "item/completed":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		if p.Item.Type == "agentMessage" {
			h.mu.Lock()
			alreadyStreamed := h.streamedMessageItems[p.Item.ID]
			delete(h.streamedMessageItems, p.Item.ID)
			h.mu.Unlock()
			if !alreadyStreamed && p.Item.Text != "" {
				h.callbacks.Emit(BridgeEvent{
					SessionID: h.sessionID,
					TurnID:    emitTurnID,
					Type:      EventMessageDelta,
					Payload: mustMarshalPayload(struct {
						Delta string `json:"delta"`
					}{Delta: p.Item.Text}),
				})
			}
			return
		}
		name, _, _, isTool := h.describeToolItem(p.Item)
		if !isTool {
			return
		}
		status, summary := h.codexToolCompletion(p.Item)
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventToolCompleted,
			Payload: mustMarshalPayload(struct {
				ToolCallID string `json:"toolCallId"`
				Name       string `json:"name,omitempty"`
				Status     string `json:"status"`
				Summary    string `json:"summary,omitempty"`
			}{
				ToolCallID: p.Item.ID,
				Name:       name,
				Status:     status,
				Summary:    summary,
			}),
		})

	case "turn/completed":
		var p struct {
			Turn struct {
				Status string          `json:"status"`
				Error  *codexTurnError `json:"error"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		if !h.markTurnTerminal(runtimeTurnID) {
			return
		}
		if p.Turn.Status == "failed" {
			code, msg := h.extractTurnError(p.Turn.Error, "turn_failed", "turn failed")
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    emitTurnID,
				Type:      EventTurnFailed,
				Payload: mustMarshalPayload(struct {
					TurnID  string `json:"turnId"`
					Code    string `json:"code"`
					Message string `json:"message"`
				}{
					TurnID:  emitTurnID,
					Code:    code,
					Message: msg,
				}),
			})
			return
		}
		stopReason := strings.TrimSpace(p.Turn.Status)
		if stopReason == "" {
			stopReason = "completed"
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID     string `json:"turnId"`
				StopReason string `json:"stopReason,omitempty"`
			}{
				TurnID:     emitTurnID,
				StopReason: stopReason,
			}),
		})

	case "error":
		var p struct {
			WillRetry bool            `json:"willRetry"`
			Error     *codexTurnError `json:"error"`
		}
		if err := json.Unmarshal(params, &p); err != nil || p.WillRetry {
			return
		}
		if !h.markTurnTerminal(runtimeTurnID) {
			return
		}
		code, msg := h.extractTurnError(p.Error, "codex_error", "agent reported an error")
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventTurnFailed,
			Payload: mustMarshalPayload(struct {
				TurnID  string `json:"turnId"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				TurnID:  emitTurnID,
				Code:    code,
				Message: msg,
			}),
		})
	}
}

func (h *codexSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "item/commandExecution/requestApproval":
		var p struct {
			ThreadID               string          `json:"threadId"`
			TurnID                 string          `json:"turnId"`
			ItemID                 string          `json:"itemId"`
			Kind                   string          `json:"kind"`
			Command                string          `json:"command"`
			Cwd                    string          `json:"cwd"`
			Reason                 string          `json:"reason"`
			NetworkApprovalContext json.RawMessage `json:"networkApprovalContext"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitAndMatchActiveApproval(ctx, p.ThreadID, p.TurnID)
		if !ok {
			return map[string]any{"decision": "decline"}, nil
		}
		// Auto-decline non-command (stdin/subcommand) or network-policy escalation
		// variants that the bridge UI cannot faithfully represent.
		if (p.Kind != "" && p.Kind != "command") || hasNonNullJSON(p.NetworkApprovalContext) {
			return map[string]any{"decision": "decline"}, nil
		}
		cmdText := h.redactor.scrubString(strings.TrimSpace(p.Command))
		title := "Run command"
		if cmdText != "" {
			title = "Run command: " + truncateText(cmdText, 80)
		}
		apprCtx, cleanup := h.registerApprovalCancel(ctx)
		defer cleanup()

		dec, err := h.callbacks.RequestApproval(apprCtx, ApprovalRequest{
			TurnID:  emitTurnID,
			Kind:    ApprovalKindCommand,
			Title:   title,
			Detail:  h.redactor.scrubString(strings.TrimSpace(p.Reason)),
			Command: cmdText,
			Cwd:     h.redactor.scrubString(strings.TrimSpace(p.Cwd)),
		})
		return map[string]any{"decision": mapCodexApprovalDecision(dec, err)}, nil

	case "item/fileChange/requestApproval":
		var p struct {
			ThreadID  string `json:"threadId"`
			TurnID    string `json:"turnId"`
			ItemID    string `json:"itemId"`
			Reason    string `json:"reason"`
			GrantRoot string `json:"grantRoot"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitAndMatchActiveApproval(ctx, p.ThreadID, p.TurnID)
		if !ok {
			return map[string]any{"decision": "decline"}, nil
		}
		detail := strings.TrimSpace(p.Reason)
		if root := strings.TrimSpace(p.GrantRoot); root != "" {
			if detail != "" {
				detail += " (root: " + root + ")"
			} else {
				detail = "Requested write root: " + root
			}
		}
		apprCtx, cleanup := h.registerApprovalCancel(ctx)
		defer cleanup()

		dec, err := h.callbacks.RequestApproval(apprCtx, ApprovalRequest{
			TurnID: emitTurnID,
			Kind:   ApprovalKindFileChange,
			Title:  "Apply file changes",
			Detail: h.redactor.scrubString(detail),
		})
		return map[string]any{"decision": mapCodexApprovalDecision(dec, err)}, nil

	case "item/permissions/requestApproval":
		// Fail closed immediately: never grant additional sandbox/filesystem/network
		// permission escalations beyond the session's read-only sandbox policy.
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ItemID != "" {
			if emitTurnID, ok := h.waitAndMatchActiveApproval(ctx, p.ThreadID, p.TurnID); ok {
				h.callbacks.Emit(BridgeEvent{
					SessionID: h.sessionID,
					TurnID:    emitTurnID,
					Type:      EventToolCompleted,
					Payload: mustMarshalPayload(struct {
						ToolCallID string `json:"toolCallId"`
						Name       string `json:"name"`
						Status     string `json:"status"`
						Summary    string `json:"summary"`
					}{
						ToolCallID: p.ItemID,
						Name:       "permissions",
						Status:     "failed",
						Summary:    "Denied sandbox permission escalation (read-only policy enforced)",
					}),
				})
			}
		}
		return map[string]any{"permissions": map[string]any{}}, nil

	case "execCommandApproval", "applyPatchApproval":
		// Legacy v1 approval requests fail closed.
		return map[string]any{"decision": "denied"}, nil

	default:
		return nil, &rpcError{
			Code:    -32601,
			Message: "Method not found",
		}
	}
}

func hasNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func mapCodexApprovalDecision(dec ApprovalDecision, err error) string {
	if err != nil {
		if dec.Decision == ApprovalCancel ||
			errors.Is(err, ErrApprovalCanceled) ||
			errors.Is(err, ErrSessionClosed) ||
			errors.Is(err, context.Canceled) {
			return "cancel"
		}
		return "decline"
	}
	switch dec.Decision {
	case ApprovalApprove:
		return "accept"
	case ApprovalCancel:
		return "cancel"
	default:
		return "decline"
	}
}

type codexThreadItem struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Status    string          `json:"status"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Namespace string          `json:"namespace"`
	Command   string          `json:"command"`
	Query     string          `json:"query"`
	ExitCode  *int            `json:"exitCode"`
	Success   *bool           `json:"success"`
	Error     json.RawMessage `json:"error"`
}

type codexTurnError struct {
	Message           string          `json:"message"`
	AdditionalDetails string          `json:"additionalDetails"`
	CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
}

func (h *codexSessionHandle) describeToolItem(item codexThreadItem) (name, title, kind string, ok bool) {
	switch item.Type {
	case "mcpToolCall":
		name = strings.TrimSpace(item.Tool)
		if srv := strings.TrimSpace(item.Server); srv != "" {
			if name != "" {
				name = srv + "." + name
			} else {
				name = srv
			}
		}
		if name == "" {
			name = "mcpToolCall"
		}
		name = h.redactor.scrubString(name)
		return name, name, "mcp", true

	case "commandExecution":
		cmdText := h.redactor.scrubString(strings.TrimSpace(item.Command))
		title = "Command execution"
		if cmdText != "" {
			title = truncateText(cmdText, 160)
		}
		return "commandExecution", title, "command", true

	case "fileChange":
		return "fileChange", "File change", "file_change", true

	case "webSearch":
		q := h.redactor.scrubString(strings.TrimSpace(item.Query))
		title = "Web search"
		if q != "" {
			title = truncateText(q, 160)
		}
		return "webSearch", title, "web_search", true

	case "dynamicToolCall":
		name = strings.TrimSpace(item.Tool)
		if ns := strings.TrimSpace(item.Namespace); ns != "" {
			if name != "" {
				name = ns + "." + name
			} else {
				name = ns
			}
		}
		if name == "" {
			name = "dynamicToolCall"
		}
		name = h.redactor.scrubString(name)
		return name, name, "tool", true

	default:
		return "", "", "", false
	}
}

func (h *codexSessionHandle) codexToolCompletion(item codexThreadItem) (status, summary string) {
	errMsg := extractErrorMessage(item.Error)
	status = "completed"
	if item.Status == "failed" || item.Status == "declined" || errMsg != "" {
		status = "failed"
	} else if item.Type == "dynamicToolCall" && item.Success != nil && !*item.Success {
		status = "failed"
	} else if item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0 {
		status = "failed"
	}

	if errMsg != "" {
		// Fixed safe browser-facing summary; never leak free-form runtime diagnostics.
		summary = "tool call failed"
	} else if item.Status == "declined" {
		summary = "Declined"
	} else if item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0 {
		summary = fmt.Sprintf("Exited with status %d", *item.ExitCode)
	}
	return status, summary
}

// extractTurnError returns a safe controlled error code and fixed browser-facing
// message without exposing arbitrary free-form runtime diagnostic text.
func (h *codexSessionHandle) extractTurnError(errObj *codexTurnError, fallbackCode, fallbackMsg string) (string, string) {
	code := fallbackCode
	if errObj != nil {
		if extracted := extractCodexErrorCode(errObj.CodexErrorInfo); isSafeErrorCode(extracted) {
			code = extracted
		}
	}
	return code, fallbackMsg
}

func isSafeErrorCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func extractCodexErrorCode(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
	}
	if trimmed[0] == '{' {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &m); err == nil {
			for k := range m {
				return strings.TrimSpace(k)
			}
		}
	}
	return ""
}

func extractErrorMessage(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
	}
	if trimmed[0] == '{' {
		var obj struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil && strings.TrimSpace(obj.Message) != "" {
			return strings.TrimSpace(obj.Message)
		}
	}
	return string(trimmed)
}
