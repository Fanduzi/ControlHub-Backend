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
	args := make([]string, 0, len(a.extraArgs)+8)
	args = append(args, a.extraArgs...)
	args = append(args, "app-server", "--stdio")

	if mcpCfg.Configured() {
		args = append(args, "-c", "mcp_servers.controlhub.command="+tomlQuoteString(mcpCfg.Command))
		if len(mcpCfg.Args) > 0 {
			args = append(args, "-c", "mcp_servers.controlhub.args="+tomlQuoteStringArray(mcpCfg.Args))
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

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken)
	handle := &codexSessionHandle{
		redactor:             redactor,
		callbacks:            callbacks,
		sessionID:            req.SessionID,
		workspaceDir:         req.WorkspaceDir,
		action:               req.Action,
		initialContext:       append(json.RawMessage(nil), req.Context...),
		turnTerminalEmitted:  make(map[string]bool),
		streamedMessageItems: make(map[string]bool),
		approvalCancels:      make(map[uint64]context.CancelFunc),
	}

	args := a.buildSpawnArgs(req.MCPConfig)
	env := buildChildEnv(os.Environ(), req.MCPConfig, true, a.extraEnv)

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:        resolvedBin,
		Args:           args,
		Dir:            req.WorkspaceDir,
		Env:            env,
		Redactor:       redactor,
		ShutdownGrace:  a.shutdownGrace,
		AllowOmitted:   true, // Codex app-server frames may omit "jsonrpc"
		OnNotification: handle.handleNotification,
		OnRequest:      handle.handleServerRequest,
		OnExit:         handle.handleProcessExit,
	})
	if err != nil {
		return nil, fmt.Errorf("launch codex app-server: %w", err)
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
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("codex initialize: %s", redactor.scrubString(err.Error()))
	}
	if err := verifyCodexInitialize(initResp); err != nil {
		_ = rpc.Close(context.Background())
		return nil, err
	}

	// 2. initialized notification
	if err := rpc.Notify("initialized", map[string]any{}); err != nil {
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("codex initialized notification: %s", redactor.scrubString(err.Error()))
	}

	// 3. thread/start (strictly read-only sandbox + explicit approval policy)
	threadParams := map[string]any{
		"cwd":                   req.WorkspaceDir,
		"sandbox":               "read-only",
		"approvalPolicy":        "on-request",
		"approvalsReviewer":     "user",
		"ephemeral":             true,
		"developerInstructions": req.DeveloperInstructions,
	}
	var threadResp codexThreadStartResponse
	if err := rpc.Call(initCtx, "thread/start", threadParams, &threadResp); err != nil {
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("codex thread/start: %s", redactor.scrubString(err.Error()))
	}

	threadID, verifyErr := verifyCodexThreadStart(threadResp, req.WorkspaceDir)
	if verifyErr != nil {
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

func verifyCodexThreadStart(resp codexThreadStartResponse, wantWorkspace string) (string, error) {
	threadID := strings.TrimSpace(resp.Thread.ID)
	if threadID == "" {
		return "", errors.New("codex thread/start returned empty thread.id")
	}
	if resp.ApprovalsReviewer != "user" {
		return "", fmt.Errorf("codex thread/start returned approvalsReviewer %q (expected \"user\")", resp.ApprovalsReviewer)
	}
	if resp.ApprovalPolicy != "on-request" && resp.ApprovalPolicy != "untrusted" {
		return "", fmt.Errorf("codex thread/start returned approvalPolicy %q (expected on-request or untrusted)", resp.ApprovalPolicy)
	}
	if resp.Sandbox.Type != "readOnly" {
		return "", fmt.Errorf("codex thread/start returned sandbox.type %q (expected readOnly)", resp.Sandbox.Type)
	}
	if resp.Sandbox.NetworkAccess {
		return "", errors.New("codex thread/start enabled sandbox.networkAccess (expected false)")
	}
	if !sameWorkspacePath(resp.Cwd, wantWorkspace) {
		return "", errors.New("codex thread/start returned a cwd outside the authorized workspace")
	}
	return threadID, nil
}

// sameWorkspacePath compares canonicalized workspace paths via EvalSymlinks.
func sameWorkspacePath(got, want string) bool {
	got = strings.TrimSpace(got)
	want = strings.TrimSpace(want)
	if got == "" || want == "" {
		return false
	}
	canon := func(p string) (string, bool) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", false
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", false
		}
		return filepath.Clean(resolved), true
	}
	cg, ok1 := canon(got)
	cw, ok2 := canon(want)
	return ok1 && ok2 && cg == cw
}

const (
	maxCodexTrackedItems = 1024
	maxCodexTrackedTurns = 256
)

type codexSessionHandle struct {
	rpc            *stdioRPCClient
	redactor       secretRedactor
	callbacks      SessionCallbacks
	sessionID      string
	workspaceDir   string
	action         Action
	initialContext json.RawMessage

	mu                   sync.Mutex
	closed               bool
	threadID             string
	turnCount            int
	activeTurnID         string
	pendingTurn          bool
	cancelRequested      bool
	turnTerminalEmitted  map[string]bool
	turnTerminalOrder    []string
	streamedMessageItems map[string]bool
	nextApprovalKey      uint64
	approvalCancels      map[uint64]context.CancelFunc
	onTransportGone      func()
	transportGoneFired   bool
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
	h.pendingTurn = true
	h.cancelRequested = false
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

	var resp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	callErr := h.rpc.Call(ctx, "turn/start", params, &resp)

	h.mu.Lock()
	h.pendingTurn = false
	cancelEarly := h.cancelRequested
	h.cancelRequested = false
	h.mu.Unlock()

	if callErr != nil {
		return "", fmt.Errorf("codex turn/start: %s", h.redactor.scrubString(callErr.Error()))
	}
	turnID := strings.TrimSpace(resp.Turn.ID)
	if turnID == "" {
		return "", errors.New("codex turn/start returned empty turn.id")
	}

	h.mu.Lock()
	if !h.turnTerminalEmitted[turnID] {
		h.activeTurnID = turnID
	}
	h.mu.Unlock()

	if cancelEarly {
		// A cancel arrived while turn/start was in flight: interrupt the turn that
		// just became addressable using a fresh bounded context instead of a
		// potentially canceled HTTP request context.
		if err := h.interrupt(context.Background(), turnID); err != nil {
			return turnID, err
		}
	}

	return turnID, nil
}

func (h *codexSessionHandle) interrupt(ctx context.Context, turnID string) error {
	h.mu.Lock()
	threadID := h.threadID
	h.mu.Unlock()

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	params := map[string]any{
		"threadId": threadID,
		"turnId":   turnID,
	}
	if err := h.rpc.Call(callCtx, "turn/interrupt", params, nil); err != nil {
		return fmt.Errorf("codex turn/interrupt: %s", h.redactor.scrubString(err.Error()))
	}
	return nil
}

func (h *codexSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	h.cancelPendingApprovals()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	reqTurnID := strings.TrimSpace(turnID)
	var effectiveTurnID string
	if h.activeTurnID != "" {
		if reqTurnID != "" && reqTurnID != h.activeTurnID {
			h.mu.Unlock()
			return errNoActiveTurn
		}
		effectiveTurnID = h.activeTurnID
	} else {
		if h.pendingTurn && reqTurnID == "" {
			// turn/start has not returned yet: interrupt as soon as it does.
			h.cancelRequested = true
			h.mu.Unlock()
			return nil
		}
		h.mu.Unlock()
		return errNoActiveTurn
	}
	h.mu.Unlock()

	return h.interrupt(ctx, effectiveTurnID)
}

func (h *codexSessionHandle) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.activeTurnID = ""
	h.mu.Unlock()

	h.cancelPendingApprovals()
	if h.rpc != nil {
		return h.rpc.Close(ctx)
	}
	return nil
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
	}
	// Clear per-turn item tracking so long-lived sessions stay bounded in memory.
	h.streamedMessageItems = make(map[string]bool)
	return true
}

func (h *codexSessionHandle) markTurnTerminal(turnID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	key := turnID
	if key == "" {
		key = h.activeTurnID
	}
	return h.markTurnTerminalLocked(key)
}

func (h *codexSessionHandle) currentTurnID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeTurnID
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

func (h *codexSessionHandle) matchesActiveApproval(threadID, turnID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.threadID == "" || threadID != h.threadID {
		return false
	}
	if turnID == "" || h.turnTerminalEmitted[turnID] {
		return false
	}
	if h.activeTurnID != "" {
		return turnID == h.activeTurnID
	}
	return h.pendingTurn
}

func (h *codexSessionHandle) handleProcessExit(_ error) {
	h.cancelPendingApprovals()

	h.mu.Lock()
	wasClosed := h.closed
	h.closed = true
	turnID := h.activeTurnID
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
			TurnID:    turnID,
			Type:      EventTurnFailed,
			Payload: mustMarshalPayload(struct {
				TurnID  string `json:"turnId"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				TurnID:  turnID,
				Code:    "process_exited",
				Message: "codex app-server subprocess exited unexpectedly",
			}),
		})
	}
	if onGone != nil {
		onGone()
	}
}

func (h *codexSessionHandle) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "turn/started":
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
			return
		}
		turnID := strings.TrimSpace(p.Turn.ID)
		if turnID == "" {
			return
		}
		h.mu.Lock()
		if !h.turnTerminalEmitted[turnID] {
			h.activeTurnID = turnID
		}
		h.mu.Unlock()
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventTurnStarted,
			Payload: mustMarshalPayload(struct {
				TurnID string `json:"turnId"`
			}{TurnID: turnID}),
		})

	case "item/agentMessage/delta":
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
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
			TurnID:    p.TurnID,
			Type:      EventMessageDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: p.Delta}),
		})

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) || p.Delta == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    p.TurnID,
			Type:      EventReasoningDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: p.Delta}),
		})

	case "item/started":
		var p struct {
			ThreadID string          `json:"threadId"`
			TurnID   string          `json:"turnId"`
			Item     codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
			return
		}
		name, title, kind, isTool := h.describeToolItem(p.Item)
		if !isTool {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    p.TurnID,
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
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
			Message  string `json:"message"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    p.TurnID,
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
			ThreadID string          `json:"threadId"`
			TurnID   string          `json:"turnId"`
			Item     codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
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
					TurnID:    p.TurnID,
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
			TurnID:    p.TurnID,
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
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string          `json:"id"`
				Status string          `json:"status"`
				Error  *codexTurnError `json:"error"`
			} `json:"turn"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
			return
		}
		turnID := strings.TrimSpace(p.Turn.ID)
		if turnID == "" {
			turnID = h.currentTurnID()
		}
		if !h.markTurnTerminal(turnID) {
			return
		}
		if p.Turn.Status == "failed" {
			code, msg := h.extractTurnError(p.Turn.Error, "turn_failed", "turn failed")
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    turnID,
				Type:      EventTurnFailed,
				Payload: mustMarshalPayload(struct {
					TurnID  string `json:"turnId"`
					Code    string `json:"code"`
					Message string `json:"message"`
				}{
					TurnID:  turnID,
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
			TurnID:    turnID,
			Type:      EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID     string `json:"turnId"`
				StopReason string `json:"stopReason,omitempty"`
			}{
				TurnID:     turnID,
				StopReason: stopReason,
			}),
		})

	case "error":
		var p struct {
			ThreadID  string          `json:"threadId"`
			TurnID    string          `json:"turnId"`
			WillRetry bool            `json:"willRetry"`
			Error     *codexTurnError `json:"error"`
		}
		if err := json.Unmarshal(params, &p); err != nil || !h.matchesThread(p.ThreadID) {
			return
		}
		if p.WillRetry {
			return
		}
		turnID := strings.TrimSpace(p.TurnID)
		if turnID == "" {
			turnID = h.currentTurnID()
		}
		if !h.markTurnTerminal(turnID) {
			return
		}
		code, msg := h.extractTurnError(p.Error, "codex_error", "agent reported an error")
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventTurnFailed,
			Payload: mustMarshalPayload(struct {
				TurnID  string `json:"turnId"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{
				TurnID:  turnID,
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
		if !h.matchesActiveApproval(p.ThreadID, p.TurnID) {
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
			TurnID:  p.TurnID,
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
		if !h.matchesActiveApproval(p.ThreadID, p.TurnID) {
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
			TurnID: p.TurnID,
			Kind:   ApprovalKindFileChange,
			Title:  "Apply file changes",
			Detail: h.redactor.scrubString(detail),
		})
		return map[string]any{"decision": mapCodexApprovalDecision(dec, err)}, nil

	case "item/permissions/requestApproval":
		// Fail closed immediately: never grant additional sandbox/filesystem/network
		// permission escalations beyond the session's read-only sandbox policy.
		var p struct {
			TurnID string `json:"turnId"`
			ItemID string `json:"itemId"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ItemID != "" {
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    p.TurnID,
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
		summary = h.redactor.scrubString(truncateText(errMsg, 240))
	} else if item.Status == "declined" {
		summary = "Declined"
	} else if item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0 {
		summary = fmt.Sprintf("Exited with status %d", *item.ExitCode)
	}
	return status, summary
}

func (h *codexSessionHandle) extractTurnError(errObj *codexTurnError, fallbackCode, fallbackMsg string) (string, string) {
	code := fallbackCode
	msg := fallbackMsg
	if errObj == nil {
		return code, msg
	}
	if extracted := extractCodexErrorCode(errObj.CodexErrorInfo); extracted != "" {
		code = extracted
	}
	if m := strings.TrimSpace(errObj.Message); m != "" {
		msg = m
		if details := strings.TrimSpace(errObj.AdditionalDetails); details != "" && !strings.Contains(m, details) {
			msg += ": " + details
		}
	}
	return h.redactor.scrubString(code), h.redactor.scrubString(msg)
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
