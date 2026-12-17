package agentbridge

import (
	"bytes"
	"cmp"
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

const (
	acpProtocolVersion      = 1
	maxACPPermissionOptions = 64
	maxACPPermissionDetail  = 3072
)

type ACPRuntimeConfig struct {
	Command          string
	Args             []string
	DisplayName      string
	ExtraEnv         []string
	InitTimeout      time.Duration
	ShutdownGrace    time.Duration
	AllowUnsandboxed bool
}

type ACPAdapter struct {
	command          string
	args             []string
	displayName      string
	extraEnv         []string
	initTimeout      time.Duration
	shutdownGrace    time.Duration
	allowUnsandboxed bool
}

func NewACPRuntime(cfg ACPRuntimeConfig) *ACPAdapter {
	cmd := strings.TrimSpace(cfg.Command)
	display := strings.TrimSpace(cfg.DisplayName)
	if display == "" {
		if base := filepath.Base(cmd); cmd != "" && base != "" && base != "." && base != string(filepath.Separator) {
			display = fmt.Sprintf("ACP agent (%s)", base)
		} else {
			display = "ACP agent"
		}
	}
	return &ACPAdapter{
		command: cmd, args: append([]string(nil), cfg.Args...), displayName: display,
		extraEnv: append([]string(nil), cfg.ExtraEnv...), initTimeout: cmp.Or(cfg.InitTimeout, defaultRPCInitTimeout),
		shutdownGrace: cmp.Or(cfg.ShutdownGrace, defaultShutdownGrace), allowUnsandboxed: cfg.AllowUnsandboxed,
	}
}

func (a *ACPAdapter) ID() string          { return "acp" }
func (a *ACPAdapter) DisplayName() string { return a.displayName }

func (a *ACPAdapter) Available() (bool, string) {
	if a.command == "" {
		return false, "not configured (pass --acp-cmd)"
	}
	if _, ok, reason := checkExecutableAvailable(a.command); !ok {
		return false, reason
	}
	if !a.allowUnsandboxed {
		return false, "requires --acp-allow-unsandboxed (external ACP CLI manages its own sandbox)"
	}
	return true, ""
}

func (a *ACPAdapter) DescribeAdapter() AdapterInfo {
	avail, reason := a.Available()
	info := AdapterInfo{
		ID:          a.ID(),
		DisplayName: a.DisplayName(),
		Available:   avail,
	}
	if !avail {
		info.UnavailableReason = reason
	}
	return info
}

func (a *ACPAdapter) Rescan(_ context.Context) {}

type acpEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// acpMCPServerStdio matches ACP v1 McpServerStdio (no "type" field on stdio).
type acpMCPServerStdio struct {
	Name    string      `json:"name"`
	Command string      `json:"command"`
	Args    []string    `json:"args"`
	Env     []acpEnvVar `json:"env"`
}

func acpMCPEnv(cfg MCPConfig) []acpEnvVar {
	env := []acpEnvVar{
		{"CONTROLHUB_MCP_URL", cfg.URL},
		{"CONTROLHUB_PERSONAL_TOKEN", cfg.PersonalToken},
	}
	if len(cfg.AllowedTools) > 0 {
		env = append(env, acpEnvVar{"CONTROLHUB_MCP_ALLOWED_TOOLS", strings.Join(cfg.AllowedTools, ",")})
	}
	if cfg.AllowInsecureLoopback {
		env = append(env, acpEnvVar{"CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK", "1"})
	}
	return env
}

func (a *ACPAdapter) StartSession(ctx context.Context, req SessionStartRequest, callbacks SessionCallbacks) (SessionHandle, error) {
	if avail, reason := a.Available(); !avail {
		return nil, fmt.Errorf("%w: %s", ErrAdapterUnavailable, reason)
	}
	resolvedCmd, _, _ := checkExecutableAvailable(a.command)
	if callbacks == nil {
		callbacks = CallbackFuncs{}
	}
	workspaceDir, err := canonicalizeDir(req.WorkspaceDir)
	if err != nil {
		return nil, errors.New("authorized workspace directory is invalid or inaccessible")
	}

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	handle := &acpSessionHandle{
		redactor: redactor, streams: newStreamRedactor(redactor), callbacks: callbacks,
		sessionID: req.SessionID, action: req.Action, developerInstructions: req.DeveloperInstructions,
		initialContext: append(json.RawMessage(nil), req.Context...),
		sessionCtx:     sessionCtx, sessionCancel: sessionCancel, toolNames: make(map[string]string),
	}

	// Never inject CONTROLHUB_* into ACP's process env; pass MCP credentials via session/new.
	env := buildChildEnv(os.Environ(), a.extraEnv)
	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command: resolvedCmd, Args: append([]string(nil), a.args...),
		Dir: workspaceDir, Env: env, Redactor: redactor, ShutdownGrace: a.shutdownGrace,
		AllowOmitted: false, OnNotification: handle.handleNotification,
		OnRequest: handle.handleServerRequest, OnExit: handle.handleProcessExit,
	})
	if err != nil {
		sessionCancel()
		return nil, errors.New("failed to launch acp agent")
	}
	handle.rpc = rpc
	cleanup := func() { sessionCancel(); _ = rpc.Close(context.Background()) }

	initCtx, cancel := context.WithTimeout(ctx, a.initTimeout)
	defer cancel()

	var initResp struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := rpc.Call(initCtx, "initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": "controlhub-agent-bridge", "version": BridgeVersion},
	}, &initResp); err != nil {
		cleanup()
		return nil, errors.New("acp initialize handshake failed")
	}
	if initResp.ProtocolVersion != acpProtocolVersion {
		cleanup()
		return nil, fmt.Errorf("unsupported ACP protocolVersion %d (expected %d)", initResp.ProtocolVersion, acpProtocolVersion)
	}

	mcpServers := make([]acpMCPServerStdio, 0, 1)
	if req.MCPConfig.Configured() {
		mcpServers = append(mcpServers, acpMCPServerStdio{
			Name: "controlhub", Command: req.MCPConfig.Command,
			Args: effectiveMCPArgs(req.MCPConfig), Env: acpMCPEnv(req.MCPConfig),
		})
	}
	var sessResp struct {
		SessionID string `json:"sessionId"`
	}
	if err := rpc.Call(initCtx, "session/new", map[string]any{"cwd": workspaceDir, "mcpServers": mcpServers}, &sessResp); err != nil || strings.TrimSpace(sessResp.SessionID) == "" {
		cleanup()
		return nil, errors.New("acp session/new failed")
	}

	handle.mu.Lock()
	handle.acpSessionID = sessResp.SessionID
	handle.mu.Unlock()
	return handle, nil
}

type acpSessionHandle struct {
	rpc                   *stdioRPCClient
	redactor              secretRedactor
	streams               *streamRedactor
	callbacks             SessionCallbacks
	sessionID             string
	action                Action
	developerInstructions string
	initialContext        json.RawMessage
	sessionCtx            context.Context
	sessionCancel         context.CancelFunc

	mu                sync.Mutex
	acpSessionID      string
	closed            bool
	userClosed        bool
	transportClosed   bool
	onTransportClosed func()
	turnCount         int
	activeTurnID      string
	turnCtx           context.Context
	turnCancel        context.CancelFunc
	turnStartedCh     chan struct{}
	turnCanceled      bool
	toolNames         map[string]string
	turnWG            sync.WaitGroup
}

func (h *acpSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	already := h.transportClosed
	h.onTransportClosed = fn
	h.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

func (h *acpSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	if h.activeTurnID != "" {
		h.mu.Unlock()
		return "", ErrTurnInProgress
	}
	turnID := strings.TrimSpace(req.TurnID)
	if turnID == "" {
		var err error
		if turnID, err = GenerateSessionID("turn_", 8); err != nil {
			h.mu.Unlock()
			return "", fmt.Errorf("mint acp turn id: %w", err)
		}
	}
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
	acpSessID, startedCh := h.acpSessionID, make(chan struct{})
	turnCtx, turnCancel := context.WithCancel(h.sessionCtx)
	h.activeTurnID, h.turnCtx, h.turnCancel, h.turnStartedCh, h.turnCanceled = turnID, turnCtx, turnCancel, startedCh, false
	clear(h.toolNames)
	h.streams.Reset()
	h.turnWG.Add(1)
	h.mu.Unlock()

	_, resCh, err := h.rpc.startCall(ctx, "session/prompt", map[string]any{
		"sessionId": acpSessID,
		"prompt":    []map[string]any{{"type": "text", "text": formatTurnPrompt(instr, h.action, effectiveCtx, req.Prompt)}},
	})
	if err != nil {
		h.mu.Lock()
		if h.activeTurnID == turnID {
			h.activeTurnID, h.turnCtx, h.turnCancel, h.turnStartedCh = "", nil, nil, nil
		}
		h.mu.Unlock()
		turnCancel()
		close(startedCh)
		h.turnWG.Done()
		return "", errors.New("acp session/prompt failed")
	}

	h.mu.Lock()
	h.turnCount++
	h.mu.Unlock()

	emitTurnStarted(h.callbacks, h.sessionID, turnID)
	close(startedCh)
	go h.awaitPromptCompletion(turnID, resCh)
	return turnID, nil
}

func (h *acpSessionHandle) awaitPromptCompletion(turnID string, resCh <-chan rpcCallResult) {
	defer h.turnWG.Done()
	var res rpcCallResult
	select {
	case res = <-resCh:
	case <-h.sessionCtx.Done():
		res = rpcCallResult{err: ErrSessionClosed}
	}

	h.mu.Lock()
	userClosed := h.userClosed
	var flushed []BridgeEvent
	if !userClosed {
		flushed = flushStreamEvents(h.sessionID, turnID, h.streams)
	}
	var cancelTurn context.CancelFunc
	if h.activeTurnID == turnID {
		cancelTurn = h.turnCancel
		h.activeTurnID, h.turnCtx, h.turnCancel, h.turnStartedCh, h.turnCanceled = "", nil, nil, nil, false
		clear(h.toolNames)
	}
	h.mu.Unlock()

	if cancelTurn != nil {
		cancelTurn()
	}
	if userClosed {
		return
	}
	for _, ev := range flushed {
		h.callbacks.Emit(ev)
	}
	if res.err != nil {
		var rErr *rpcError
		if errors.As(res.err, &rErr) {
			emitTurnFailed(h.callbacks, h.sessionID, turnID, "acp_rpc_error", "acp prompt failed")
		} else {
			emitTurnFailed(h.callbacks, h.sessionID, turnID, "process_exited", "acp agent subprocess exited unexpectedly")
		}
		return
	}
	var promptResp struct {
		StopReason string `json:"stopReason"`
	}
	if json.Unmarshal(res.result, &promptResp) != nil || !isValidACPStopReason(promptResp.StopReason) {
		emitTurnFailed(h.callbacks, h.sessionID, turnID, "acp_error", "acp prompt returned an invalid stopReason")
		return
	}
	emitTurnCompleted(h.callbacks, h.sessionID, turnID, promptResp.StopReason)
}

func isValidACPStopReason(r string) bool {
	return r == "end_turn" || r == "max_tokens" || r == "max_turn_requests" || r == "refusal" || r == "cancelled"
}

func (h *acpSessionHandle) CancelTurn(ctx context.Context, _ string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	if h.closed || h.activeTurnID == "" {
		h.mu.Unlock()
		return nil
	}
	h.turnCanceled = true
	acpSessID, cancelTurn := h.acpSessionID, h.turnCancel
	h.mu.Unlock()
	if cancelTurn != nil {
		cancelTurn()
	}
	if acpSessID == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return h.rpc.Notify(callCtx, "session/cancel", map[string]any{"sessionId": acpSessID})
}

func (h *acpSessionHandle) Close(ctx context.Context) error {
	h.mu.Lock()
	h.userClosed, h.closed, h.activeTurnID, h.turnCanceled = true, true, "", false
	cancelTurn := h.turnCancel
	h.turnCtx, h.turnCancel = nil, nil
	h.mu.Unlock()
	h.sessionCancel()
	if cancelTurn != nil {
		cancelTurn()
	}
	var closeErr error
	if h.rpc != nil {
		closeErr = h.rpc.Close(ctx)
	}
	h.turnWG.Wait()
	return closeErr
}

func (h *acpSessionHandle) handleProcessExit(_ error) {
	h.mu.Lock()
	userClosed := h.userClosed
	h.closed = true
	cancelTurn := h.turnCancel
	h.mu.Unlock()
	if cancelTurn != nil {
		cancelTurn()
	}
	h.turnWG.Wait()
	h.sessionCancel()
	if userClosed {
		return
	}
	h.mu.Lock()
	h.transportClosed = true
	onClosed := h.onTransportClosed
	h.mu.Unlock()
	if onClosed != nil {
		onClosed()
	}
}

func (h *acpSessionHandle) handleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	h.mu.Lock()
	if h.closed || h.activeTurnID == "" {
		h.mu.Unlock()
		return
	}
	expectedSession, turnID, startedCh := h.acpSessionID, h.activeTurnID, h.turnStartedCh
	h.mu.Unlock()
	if startedCh != nil {
		select {
		case <-startedCh:
		case <-h.sessionCtx.Done():
			return
		}
	}

	var env struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Kind          string          `json:"kind"`
			Name          string          `json:"name"`
			Status        string          `json:"status"`
			Entries       []struct {
				Content string `json:"content"`
			} `json:"entries"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &env) != nil || env.SessionID == "" || env.SessionID != expectedSession {
		return
	}
	upd := env.Update

	switch upd.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		text := decodeACPTextContentBlock(upd.Content)
		if text == "" {
			return
		}
		typ, source := EventMessageDelta, "message"
		if upd.SessionUpdate == "agent_thought_chunk" {
			typ, source = EventReasoningDelta, "reasoning_thought"
		}
		h.mu.Lock()
		if h.closed || h.activeTurnID != turnID {
			h.mu.Unlock()
			return
		}
		safe := h.streams.Delta(source, text)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, turnID, typ, source, safe)

	case "plan":
		var parts []string
		for _, e := range upd.Entries {
			if t := strings.TrimSpace(e.Content); t != "" {
				parts = append(parts, t)
			}
		}
		if plan := truncateText(h.redactor.scrubString(strings.Join(parts, "; ")), 400); plan != "" {
			emitDelta(h.callbacks, h.sessionID, turnID, EventReasoningDelta, "reasoning_plan", "Plan: "+plan)
		}

	case "tool_call", "tool_call_update":
		status := strings.ToLower(strings.TrimSpace(upd.Status))
		title := h.redactor.scrubString(strings.TrimSpace(upd.Title))
		summary := truncateText(h.redactor.scrubString(decodeACPToolCallContent(upd.Content)), 240)
		kindStr := h.redactor.scrubString(strings.TrimSpace(upd.Kind))

		h.mu.Lock()
		if h.closed || h.activeTurnID != turnID {
			h.mu.Unlock()
			return
		}
		name := cmp.Or(h.redactor.scrubString(strings.TrimSpace(upd.Name)), h.toolNames[upd.ToolCallID], title, kindStr, "tool")
		if upd.ToolCallID != "" && len(h.toolNames) < 256 {
			h.toolNames[upd.ToolCallID] = truncateText(name, 128)
		}
		h.mu.Unlock()

		if upd.SessionUpdate == "tool_call" {
			emitToolStarted(h.callbacks, h.redactor, h.sessionID, turnID, upd.ToolCallID, name, title, kindStr)
		}
		switch {
		case status == "completed":
			emitToolCompleted(h.callbacks, h.redactor, h.sessionID, turnID, upd.ToolCallID, name, "completed", summary)
		case status == "failed" || status == "cancelled" || status == "canceled" || status == "error":
			emitToolCompleted(h.callbacks, h.redactor, h.sessionID, turnID, upd.ToolCallID, name, "failed", summary)
		case upd.SessionUpdate == "tool_call_update":
			emitToolProgress(h.callbacks, h.redactor, h.sessionID, turnID, upd.ToolCallID, cmp.Or(summary, title, status))
		}
	}
}

func (h *acpSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	if method != "session/request_permission" {
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
	var req struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			Title     string          `json:"title"`
			Kind      string          `json:"kind"`
			RawInput  json.RawMessage `json:"rawInput"`
			Content   json.RawMessage `json:"content"`
			Locations []struct {
				Path string `json:"path"`
				Line int    `json:"line,omitempty"`
			} `json:"locations"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &req) != nil {
		return acpCancelledPermissionOutcome(), nil
	}

	h.mu.Lock()
	expectedSession, turnID, startedCh, closed := h.acpSessionID, h.activeTurnID, h.turnStartedCh, h.closed || h.turnCanceled
	h.mu.Unlock()
	if closed || expectedSession == "" || req.SessionID != expectedSession || turnID == "" ||
		len(req.Options) == 0 || len(req.Options) > maxACPPermissionOptions {
		return acpCancelledPermissionOutcome(), nil
	}
	if startedCh != nil {
		select {
		case <-startedCh:
		case <-ctx.Done():
			return acpCancelledPermissionOutcome(), nil
		case <-h.sessionCtx.Done():
			return acpCancelledPermissionOutcome(), nil
		}
	}

	options := make([]ApprovalOption, 0, len(req.Options))
	rawByPublic := make(map[string]string, len(req.Options))
	seenRaw := make(map[string]struct{}, len(req.Options))
	for _, opt := range req.Options {
		if strings.TrimSpace(opt.OptionID) == "" || strings.TrimSpace(opt.Name) == "" || !isValidACPPermissionKind(opt.Kind) {
			return acpCancelledPermissionOutcome(), nil
		}
		if _, dup := seenRaw[opt.OptionID]; dup {
			return acpCancelledPermissionOutcome(), nil
		}
		seenRaw[opt.OptionID] = struct{}{}
		publicID := fmt.Sprintf("opt-%d", len(options)+1)
		options = append(options, ApprovalOption{publicID, truncateText(h.redactor.scrubString(opt.Name), 256), opt.Kind})
		rawByPublic[publicID] = opt.OptionID
	}

	title := truncateText(cmp.Or(
		h.redactor.scrubString(strings.TrimSpace(req.ToolCall.Title)),
		h.redactor.scrubString(strings.TrimSpace(req.ToolCall.Kind)),
		"Agent permission request",
	), 160)

	var detailParts []string
	if len(req.ToolCall.Locations) > 0 {
		var locs []string
		for _, loc := range req.ToolCall.Locations {
			if loc.Path == "" {
				continue
			}
			entry := h.redactor.scrubString(loc.Path)
			if loc.Line > 0 {
				entry = fmt.Sprintf("%s:%d", entry, loc.Line)
			}
			locs = append(locs, entry)
		}
		if len(locs) > 0 {
			detailParts = append(detailParts, "Locations:\n- "+strings.Join(locs, "\n- "))
		}
	}
	if summary := h.redactor.scrubString(decodeACPToolCallContent(req.ToolCall.Content)); summary != "" {
		detailParts = append(detailParts, summary)
	}
	if hasNonNullJSON(req.ToolCall.RawInput) {
		var compacted bytes.Buffer
		if json.Compact(&compacted, req.ToolCall.RawInput) == nil {
			detailParts = append(detailParts, "Input: "+h.redactor.scrubString(compacted.String()))
		}
	}

	h.mu.Lock()
	if h.closed || h.turnCanceled || h.activeTurnID != turnID || h.turnCtx == nil {
		h.mu.Unlock()
		return acpCancelledPermissionOutcome(), nil
	}
	turnCtx := h.turnCtx
	h.mu.Unlock()

	apprCtx, cancel := context.WithCancel(turnCtx)
	stop := context.AfterFunc(ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	dec, err := invokeApprovalCallback(apprCtx, h.callbacks, ApprovalRequest{
		TurnID: turnID, Kind: ApprovalKindPermission, Title: title,
		Detail: truncateText(strings.Join(detailParts, "\n\n"), maxACPPermissionDetail), Options: options,
	})

	h.mu.Lock()
	stillActive := !h.closed && !h.turnCanceled && h.activeTurnID == turnID
	h.mu.Unlock()
	if !stillActive {
		return acpCancelledPermissionOutcome(), nil
	}
	return mapACPPermissionOutcome(options, rawByPublic, dec, err), nil
}

func decodeACPTextContentBlock(raw json.RawMessage) string {
	var b struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

func decodeACPToolCallContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '[' {
		return ""
	}
	var items []struct {
		Type       string          `json:"type"`
		Content    json.RawMessage `json:"content"`
		Path       string          `json:"path"`
		NewText    string          `json:"newText"`
		TerminalID string          `json:"terminalId"`
	}
	if json.Unmarshal(trimmed, &items) != nil {
		return ""
	}
	var parts []string
	for _, item := range items {
		switch item.Type {
		case "content":
			if text := decodeACPTextContentBlock(item.Content); text != "" {
				parts = append(parts, text)
			}
		case "diff":
			if item.Path != "" && item.NewText != "" {
				parts = append(parts, fmt.Sprintf("Diff %s:\n%s", item.Path, item.NewText))
			} else if item.Path != "" {
				parts = append(parts, "Diff "+item.Path)
			}
		case "terminal":
			if item.TerminalID != "" {
				parts = append(parts, "Terminal: "+item.TerminalID)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func isValidACPPermissionKind(k string) bool {
	return k == "allow_once" || k == "allow_always" || k == "reject_once" || k == "reject_always"
}

func acpCancelledPermissionOutcome() map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

func mapACPPermissionOutcome(offered []ApprovalOption, rawByPublic map[string]string, dec ApprovalDecision, err error) map[string]any {
	if err != nil {
		return acpCancelledPermissionOutcome()
	}
	resolved, resolveErr := resolveApprovalDecision(offered, dec)
	if resolveErr != nil || resolved.Decision == ApprovalCancel {
		return acpCancelledPermissionOutcome()
	}
	if raw := rawByPublic[resolved.OptionID]; raw != "" {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": raw}}
	}
	return acpCancelledPermissionOutcome()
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
