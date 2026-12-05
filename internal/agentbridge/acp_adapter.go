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

const acpProtocolVersion = 1

// ACPRuntimeConfig configures the Agent Client Protocol v1 stdio adapter.
type ACPRuntimeConfig struct {
	Command       string
	Args          []string
	DisplayName   string
	ExtraEnv      []string // Optional env entries appended to child env (primarily for tests).
	InitTimeout   time.Duration
	ShutdownGrace time.Duration
}

// ACPAdapter implements Runtime for any ACP v1 stdio agent
// (e.g. `opencode acp`, `gemini --acp`, `claude-code-acp`).
type ACPAdapter struct {
	command       string
	args          []string
	displayName   string
	extraEnv      []string
	initTimeout   time.Duration
	shutdownGrace time.Duration
}

// NewACPRuntime constructs an ACPAdapter from CLI/runtime configuration.
func NewACPRuntime(cfg ACPRuntimeConfig) *ACPAdapter {
	cmd := strings.TrimSpace(cfg.Command)
	display := strings.TrimSpace(cfg.DisplayName)
	if display == "" {
		if cmd != "" {
			base := filepath.Base(cmd)
			if base != "" && base != "." && base != string(filepath.Separator) {
				display = fmt.Sprintf("ACP agent (%s)", base)
			}
		}
		if display == "" {
			display = "ACP agent"
		}
	}
	initTimeout := cfg.InitTimeout
	if initTimeout <= 0 {
		initTimeout = defaultRPCInitTimeout
	}
	shutdownGrace := cfg.ShutdownGrace
	if shutdownGrace <= 0 {
		shutdownGrace = defaultShutdownGrace
	}
	return &ACPAdapter{
		command:       cmd,
		args:          append([]string(nil), cfg.Args...),
		displayName:   display,
		extraEnv:      append([]string(nil), cfg.ExtraEnv...),
		initTimeout:   initTimeout,
		shutdownGrace: shutdownGrace,
	}
}

func (a *ACPAdapter) ID() string {
	return "acp"
}

func (a *ACPAdapter) DisplayName() string {
	return a.displayName
}

func (a *ACPAdapter) Available() (bool, string) {
	if a.command == "" {
		return false, "not configured (pass --acp-cmd)"
	}
	_, ok, reason := checkExecutableAvailable(a.command)
	return ok, reason
}

type acpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// acpMCPServerStdio matches ACP v1 schema/v1/schema.json McpServerStdio
// (stdio servers carry name, command, args, env with NO "type" field).
type acpMCPServerStdio struct {
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	Env     []acpEnvVar `json:"env"`
}

// StartSession spawns the configured ACP v1 agent directly without a shell,
// executes initialize (protocolVersion: 1) + session/new, and returns a live SessionHandle.
func (a *ACPAdapter) StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error) {
	if a.command == "" {
		return nil, fmt.Errorf("%w: not configured (pass --acp-cmd)", ErrAdapterUnavailable)
	}
	resolvedCmd, ok, reason := checkExecutableAvailable(a.command)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAdapterUnavailable, reason)
	}
	if callbacks == nil {
		callbacks = CallbackFuncs{}
	}

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	handle := &acpSessionHandle{
		redactor:              redactor,
		callbacks:             callbacks,
		sessionID:             req.SessionID,
		action:                req.Action,
		developerInstructions: req.DeveloperInstructions,
		initialContext:        append(json.RawMessage(nil), req.Context...),
		sessionCtx:            sessionCtx,
		sessionCancel:         sessionCancel,
		approvalCancels:       make(map[uint64]context.CancelFunc),
	}

	// Do not leak CONTROLHUB_PERSONAL_TOKEN into the ACP process's general env;
	// pass it strictly scoped inside session/new.mcpServers[0].env over stdin.
	env := buildChildEnv(os.Environ(), MCPConfig{}, false, a.extraEnv)

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:        resolvedCmd,
		Args:           append([]string(nil), a.args...),
		Dir:            req.WorkspaceDir,
		Env:            env,
		Redactor:       redactor,
		ShutdownGrace:  a.shutdownGrace,
		OnNotification: handle.handleNotification,
		OnRequest:      handle.handleServerRequest,
		OnExit:         handle.handleProcessExit,
	})
	if err != nil {
		sessionCancel()
		return nil, fmt.Errorf("launch acp agent: %w", err)
	}
	handle.rpc = rpc

	initCtx, cancel := context.WithTimeout(ctx, a.initTimeout)
	defer cancel()

	// 1. initialize (ACP v1, denying client-side fs & terminal capabilities)
	initParams := map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    "controlhub-agent-bridge",
			"version": BridgeVersion,
		},
	}
	var initResp struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := rpc.Call(initCtx, "initialize", initParams, &initResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("acp initialize: %s", redactor.scrubString(err.Error()))
	}
	if initResp.ProtocolVersion != acpProtocolVersion {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("unsupported ACP protocolVersion %d (expected %d)", initResp.ProtocolVersion, acpProtocolVersion)
	}

	// 2. session/new (mcpServers is ALWAYS a JSON array, never null)
	mcpServers := make([]acpMCPServerStdio, 0, 1)
	if req.MCPConfig.Configured() {
		mcpArgs := make([]string, len(req.MCPConfig.Args))
		copy(mcpArgs, req.MCPConfig.Args)
		mcpServers = append(mcpServers, acpMCPServerStdio{
			Name:    "controlhub",
			Command: req.MCPConfig.Command,
			Args:    mcpArgs,
			Env: []acpEnvVar{
				{Name: "CONTROLHUB_MCP_URL", Value: req.MCPConfig.URL},
				{Name: "CONTROLHUB_PERSONAL_TOKEN", Value: req.MCPConfig.PersonalToken},
			},
		})
	}
	newSessParams := map[string]any{
		"cwd":        req.WorkspaceDir,
		"mcpServers": mcpServers,
	}
	var sessResp struct {
		SessionID string `json:"sessionId"`
	}
	if err := rpc.Call(initCtx, "session/new", newSessParams, &sessResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("acp session/new: %s", redactor.scrubString(err.Error()))
	}
	if strings.TrimSpace(sessResp.SessionID) == "" {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("acp session/new returned empty sessionId")
	}

	handle.mu.Lock()
	handle.acpSessionID = sessResp.SessionID
	handle.mu.Unlock()

	return handle, nil
}

type acpSessionHandle struct {
	rpc                   *stdioRPCClient
	redactor              secretRedactor
	callbacks             SessionCallbacks
	sessionID             string
	action                Action
	developerInstructions string
	initialContext        json.RawMessage

	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	turnWG        sync.WaitGroup

	mu              sync.Mutex
	closed          bool
	acpSessionID    string
	turnCount       int
	activeTurnID    string
	nextApprovalKey uint64
	approvalCancels map[uint64]context.CancelFunc
}

func (h *acpSessionHandle) StartTurn(_ context.Context, req TurnStartRequest) (string, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	h.turnCount++
	turnNum := h.turnCount
	acpSessID := h.acpSessionID

	turnID, err := randomPrefixedID("turn_", 8)
	if err != nil {
		turnID = fmt.Sprintf("turn_%d", turnNum)
	}
	h.activeTurnID = turnID

	var instr string
	var effectiveCtx json.RawMessage
	if turnNum == 1 {
		instr = h.developerInstructions
	}
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if turnNum == 1 {
		effectiveCtx = h.initialContext
	}
	h.mu.Unlock()

	fullPrompt := formatTurnPrompt(instr, h.action, effectiveCtx, req.Prompt)

	h.callbacks.Emit(BridgeEvent{
		SessionID: h.sessionID,
		TurnID:    turnID,
		Type:      EventTurnStarted,
		Payload: mustMarshalPayload(struct {
			TurnID string `json:"turnId"`
		}{TurnID: turnID}),
	})

	h.turnWG.Add(1)
	go func() {
		defer h.turnWG.Done()
		defer h.clearActiveTurn(turnID)

		params := map[string]any{
			"sessionId": acpSessID,
			"prompt": []map[string]any{
				{
					"type": "text",
					"text": fullPrompt,
				},
			},
		}
		var resp struct {
			StopReason string `json:"stopReason"`
		}
		callErr := h.rpc.Call(h.sessionCtx, "session/prompt", params, &resp)

		h.mu.Lock()
		isClosed := h.closed
		h.mu.Unlock()
		if isClosed {
			return
		}

		if callErr != nil {
			code := "acp_prompt_failed"
			var rErr *rpcError
			if errors.As(callErr, &rErr) {
				code = fmt.Sprintf("rpc_%d", rErr.Code)
			}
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
					Message: h.redactor.scrubString(callErr.Error()),
				}),
			})
			return
		}

		stopReason := strings.TrimSpace(resp.StopReason)
		if stopReason == "" {
			stopReason = "end_turn"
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
	}()

	return turnID, nil
}

func (h *acpSessionHandle) CancelTurn(_ context.Context, _ string) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	acpSessID := h.acpSessionID
	h.mu.Unlock()

	var notifyErr error
	if acpSessID != "" {
		// ACP v1 session/cancel is a JSON-RPC notification (no id).
		notifyErr = h.rpc.Notify("session/cancel", map[string]any{
			"sessionId": acpSessID,
		})
	}
	// Per ACP v1 spec, immediately cancel all pending session/request_permission
	// requests so the bridge replies { outcome: { outcome: "cancelled" } }.
	h.cancelPendingApprovals()

	if notifyErr != nil {
		return fmt.Errorf("acp session/cancel: %s", h.redactor.scrubString(notifyErr.Error()))
	}
	return nil
}

func (h *acpSessionHandle) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.activeTurnID = ""
	h.mu.Unlock()

	h.sessionCancel()
	h.cancelPendingApprovals()

	var err error
	if h.rpc != nil {
		err = h.rpc.Close(ctx)
	}
	h.turnWG.Wait()
	return err
}

func (h *acpSessionHandle) clearActiveTurn(turnID string) {
	h.mu.Lock()
	if h.activeTurnID == turnID {
		h.activeTurnID = ""
	}
	h.mu.Unlock()
}

func (h *acpSessionHandle) currentTurnID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeTurnID
}

func (h *acpSessionHandle) registerApprovalCancel(parent context.Context) (context.Context, func()) {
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

func (h *acpSessionHandle) cancelPendingApprovals() {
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

func (h *acpSessionHandle) handleProcessExit(_ error) {
	// Any in-flight session/prompt RPC call immediately wakes up with exitErr
	// and emits EventTurnFailed; also cancel any waiting approvals.
	h.cancelPendingApprovals()
}

func (h *acpSessionHandle) handleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var notif struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(params, &notif); err != nil {
		return
	}

	h.mu.Lock()
	expectedSession := h.acpSessionID
	turnID := h.activeTurnID
	h.mu.Unlock()
	if notif.SessionID != "" && expectedSession != "" && notif.SessionID != expectedSession {
		return
	}

	var upd struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		ToolCallID    string          `json:"toolCallId"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
	}
	if err := json.Unmarshal(notif.Update, &upd); err != nil {
		return
	}

	switch upd.SessionUpdate {
	case "agent_message_chunk":
		text := extractACPContentText(upd.Content)
		if text == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventMessageDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: text}),
		})

	case "agent_thought_chunk":
		text := extractACPContentText(upd.Content)
		if text == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventReasoningDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: text}),
		})

	case "tool_call":
		title := h.redactor.scrubString(strings.TrimSpace(upd.Title))
		kind := h.redactor.scrubString(strings.TrimSpace(upd.Kind))
		name := title
		if name == "" {
			name = kind
		}
		if name == "" {
			name = "tool"
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventToolStarted,
			Payload: mustMarshalPayload(struct {
				ToolCallID string `json:"toolCallId"`
				Name       string `json:"name"`
				Title      string `json:"title,omitempty"`
				Kind       string `json:"kind,omitempty"`
			}{
				ToolCallID: upd.ToolCallID,
				Name:       name,
				Title:      title,
				Kind:       kind,
			}),
		})

	case "tool_call_update":
		status := strings.ToLower(strings.TrimSpace(upd.Status))
		title := h.redactor.scrubString(strings.TrimSpace(upd.Title))
		summary := h.redactor.scrubString(truncateText(extractACPContentText(upd.Content), 240))

		switch status {
		case "completed":
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    turnID,
				Type:      EventToolCompleted,
				Payload: mustMarshalPayload(struct {
					ToolCallID string `json:"toolCallId"`
					Name       string `json:"name,omitempty"`
					Status     string `json:"status"`
					Summary    string `json:"summary,omitempty"`
				}{
					ToolCallID: upd.ToolCallID,
					Name:       title,
					Status:     "completed",
					Summary:    summary,
				}),
			})
		case "failed", "cancelled", "canceled", "error":
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    turnID,
				Type:      EventToolCompleted,
				Payload: mustMarshalPayload(struct {
					ToolCallID string `json:"toolCallId"`
					Name       string `json:"name,omitempty"`
					Status     string `json:"status"`
					Summary    string `json:"summary,omitempty"`
				}{
					ToolCallID: upd.ToolCallID,
					Name:       title,
					Status:     "failed",
					Summary:    summary,
				}),
			})
		default:
			msg := summary
			if msg == "" {
				msg = title
			}
			if msg == "" {
				msg = status
			}
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    turnID,
				Type:      EventToolProgress,
				Payload: mustMarshalPayload(struct {
					ToolCallID string `json:"toolCallId"`
					Message    string `json:"message"`
				}{
					ToolCallID: upd.ToolCallID,
					Message:    msg,
				}),
			})
		}
	}
}

func (h *acpSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	if method != "session/request_permission" {
		return nil, &rpcError{
			Code:    -32601,
			Message: "Method not found",
		}
	}

	var req struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string `json:"toolCallId"`
			Title      string `json:"title"`
			Kind       string `json:"kind"`
		} `json:"toolCall"`
		Options []ApprovalOption `json:"options"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return acpCancelledPermissionOutcome(), nil
	}

	title := h.redactor.scrubString(strings.TrimSpace(req.ToolCall.Title))
	if title == "" {
		title = "Permission request"
	}
	detail := h.redactor.scrubString(strings.TrimSpace(req.ToolCall.Kind))

	options := make([]ApprovalOption, len(req.Options))
	for i, opt := range req.Options {
		options[i] = ApprovalOption{
			OptionID: opt.OptionID,
			Name:     h.redactor.scrubString(opt.Name),
			Kind:     opt.Kind,
		}
	}

	apprCtx, cleanup := h.registerApprovalCancel(ctx)
	defer cleanup()

	dec, err := h.callbacks.RequestApproval(apprCtx, ApprovalRequest{
		TurnID:  h.currentTurnID(),
		Kind:    ApprovalKindPermission,
		Title:   title,
		Detail:  detail,
		Options: options,
	})
	return mapACPPermissionOutcome(options, dec, err), nil
}

func acpCancelledPermissionOutcome() map[string]any {
	return map[string]any{
		"outcome": map[string]any{
			"outcome": "cancelled",
		},
	}
}

func acpSelectedPermissionOutcome(optionID string) map[string]any {
	return map[string]any{
		"outcome": map[string]any{
			"outcome":  "selected",
			"optionId": optionID,
		},
	}
}

func mapACPPermissionOutcome(offered []ApprovalOption, dec ApprovalDecision, err error) map[string]any {
	if err != nil || dec.Decision == ApprovalCancel {
		return acpCancelledPermissionOutcome()
	}

	switch dec.Decision {
	case ApprovalApprove:
		if dec.OptionID != "" {
			if opt, ok := findApprovalOption(offered, dec.OptionID); ok && (opt.Kind == "allow_once" || opt.Kind == "allow_always") {
				return acpSelectedPermissionOutcome(opt.OptionID)
			}
			// Explicit optionId did not match an offered allow option: fail closed.
			return acpCancelledPermissionOutcome()
		}
		if opt, ok := firstApprovalOptionByKind(offered, "allow_once"); ok {
			return acpSelectedPermissionOutcome(opt.OptionID)
		}
		return acpCancelledPermissionOutcome()

	case ApprovalDecline:
		if dec.OptionID != "" {
			if opt, ok := findApprovalOption(offered, dec.OptionID); ok && (opt.Kind == "reject_once" || opt.Kind == "reject_always") {
				return acpSelectedPermissionOutcome(opt.OptionID)
			}
		}
		if opt, ok := firstApprovalOptionByKind(offered, "reject_once"); ok {
			return acpSelectedPermissionOutcome(opt.OptionID)
		}
		if opt, ok := firstApprovalOptionByKind(offered, "reject_always"); ok {
			return acpSelectedPermissionOutcome(opt.OptionID)
		}
		return acpCancelledPermissionOutcome()

	default:
		return acpCancelledPermissionOutcome()
	}
}

func findApprovalOption(options []ApprovalOption, optionID string) (ApprovalOption, bool) {
	for _, opt := range options {
		if opt.OptionID == optionID {
			return opt, true
		}
	}
	return ApprovalOption{}, false
}

func firstApprovalOptionByKind(options []ApprovalOption, kind string) (ApprovalOption, bool) {
	for _, opt := range options {
		if opt.Kind == kind {
			return opt, true
		}
	}
	return ApprovalOption{}, false
}

// extractACPContentText extracts plain text from ACP v1 ContentBlock objects
// ({ "type": "text", "text": "..." }) as well as ToolCallContent arrays
// ([{ "type": "content", "content": { "type": "text", "text": "..." } }]).
func extractACPContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '{' {
		var block struct {
			Type    string          `json:"type"`
			Text    string          `json:"text"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(trimmed, &block); err != nil {
			return ""
		}
		if block.Type == "text" {
			return block.Text
		}
		if block.Type == "content" && len(block.Content) > 0 {
			return extractACPContentText(block.Content)
		}
		return ""
	}
	if trimmed[0] == '[' {
		var blocks []json.RawMessage
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return ""
		}
		var parts []string
		for _, item := range blocks {
			if t := extractACPContentText(item); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "")
	}
	return ""
}
