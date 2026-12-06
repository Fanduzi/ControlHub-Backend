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
}

type CodexAppServerAdapter struct {
	binary        string
	extraArgs     []string
	extraEnv      []string
	initTimeout   time.Duration
	shutdownGrace time.Duration
}

func NewCodexRuntime(cfg CodexRuntimeConfig) *CodexAppServerAdapter {
	return &CodexAppServerAdapter{
		binary:        cmp.Or(strings.TrimSpace(cfg.Binary), "codex"),
		extraArgs:     append([]string(nil), cfg.ExtraArgs...),
		extraEnv:      append([]string(nil), cfg.ExtraEnv...),
		initTimeout:   cmp.Or(cfg.InitTimeout, defaultRPCInitTimeout),
		shutdownGrace: cmp.Or(cfg.ShutdownGrace, defaultShutdownGrace),
	}
}

func (a *CodexAppServerAdapter) ID() string          { return "codex" }
func (a *CodexAppServerAdapter) DisplayName() string { return "Codex app-server" }
func (a *CodexAppServerAdapter) Available() (bool, string) {
	_, ok, reason := checkExecutableAvailable(a.binary)
	return ok, reason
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
	if err := rpc.Call(initCtx, "thread/start", map[string]any{
		"cwd": workspaceDir, "sandbox": "read-only", "approvalPolicy": "on-request",
		"approvalsReviewer": "user", "ephemeral": true, "developerInstructions": devInstr,
	}, &tr); err != nil {
		cleanup()
		return nil, errors.New("codex thread/start failed")
	}
	resolvedCwd, cwdErr := canonicalizeDir(tr.Cwd)
	if strings.TrimSpace(tr.Thread.ID) == "" || tr.Thread.Ephemeral == nil || !*tr.Thread.Ephemeral ||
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
	err := h.rpc.Call(callCtx, "turn/start", map[string]any{
		"threadId": threadID, "cwd": h.workspaceDir, "approvalPolicy": "on-request",
		"input": []map[string]any{{"type": "text", "text": formatTurnPrompt("", h.action, effectiveCtx, req.Prompt)}},
	}, &resp)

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

func (h *codexSessionHandle) handleNotification(method string, params json.RawMessage) {
	h.notifMu.Lock()
	defer h.notifMu.Unlock()
	h.dispatchNotification(method, params)
}

func (h *codexSessionHandle) dispatchNotification(method string, params json.RawMessage) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if h.starting {
		if len(h.preAckNotifs) < maxCodexPreAckNotifs {
			h.preAckNotifs = append(h.preAckNotifs, codexBufferedNotif{method, append(json.RawMessage(nil), params...)})
		}
		h.mu.Unlock()
		return
	}
	activeTurn, threadID, emitTurnID := h.activeTurnID, h.threadID, cmp.Or(h.activePublicTurnID, h.activeTurnID)
	h.mu.Unlock()
	if activeTurn == "" {
		return
	}

	var meta struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(params, &meta)
	if (meta.ThreadID != "" && threadID != "" && meta.ThreadID != threadID) ||
		(cmp.Or(meta.TurnID, meta.Turn.ID) != "" && cmp.Or(meta.TurnID, meta.Turn.ID) != activeTurn) {
		return
	}

	switch method {
	case "turn/started":
		h.mu.Lock()
		dup := h.turnStartedEmitted
		h.turnStartedEmitted = true
		h.mu.Unlock()
		if !dup {
			emitTurnStarted(h.callbacks, h.sessionID, emitTurnID)
		}

	case "item/agentMessage/delta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if json.Unmarshal(params, &p) != nil || p.Delta == "" {
			return
		}
		h.mu.Lock()
		if p.ItemID != "" {
			h.streamedMessageItems[p.ItemID] = true
		}
		safe := h.streams.Delta("message", p.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, emitTurnID, EventMessageDelta, "message", safe)

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p deltaPayload
		if json.Unmarshal(params, &p) != nil || p.Delta == "" {
			return
		}
		source := "reasoning_text"
		if method == "item/reasoning/summaryTextDelta" {
			source = "reasoning_summary"
		}
		h.mu.Lock()
		safe := h.streams.Delta(source, p.Delta)
		h.mu.Unlock()
		emitDelta(h.callbacks, h.sessionID, emitTurnID, EventReasoningDelta, source, safe)

	case "item/started":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil || p.Item.ID == "" {
			return
		}
		if p.Item.Type == "fileChange" {
			if preview, ok := buildCodexFileChangePreview(p.Item.Changes, h.redactor); ok {
				h.mu.Lock()
				h.fileChanges[p.Item.ID] = preview
				h.mu.Unlock()
			}
		}
		if name, title, kind, ok := h.describeToolItem(p.Item); ok {
			emitToolStarted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.Item.ID, name, title, kind)
		}

	case "item/mcpToolCall/progress":
		var p struct {
			ItemID  string `json:"itemId"`
			Message string `json:"message"`
		}
		if json.Unmarshal(params, &p) == nil && p.ItemID != "" && strings.TrimSpace(p.Message) != "" {
			emitToolProgress(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.ItemID, p.Message)
		}

	case "item/completed":
		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if json.Unmarshal(params, &p) != nil || p.Item.ID == "" {
			return
		}
		if p.Item.Type == "fileChange" {
			h.mu.Lock()
			delete(h.fileChanges, p.Item.ID)
			h.mu.Unlock()
		}
		if p.Item.Type == "agentMessage" {
			h.mu.Lock()
			already := h.streamedMessageItems[p.Item.ID]
			delete(h.streamedMessageItems, p.Item.ID)
			var safe string
			if !already && p.Item.Text != "" {
				safe = h.streams.Delta("message", p.Item.Text)
			}
			h.mu.Unlock()
			emitDelta(h.callbacks, h.sessionID, emitTurnID, EventMessageDelta, "message", safe)
			return
		}
		if name, _, _, ok := h.describeToolItem(p.Item); ok {
			status, summary := h.codexToolCompletion(p.Item)
			emitToolCompleted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.Item.ID, name, status, summary)
		}

	case "turn/completed":
		var p struct {
			Turn struct {
				Status string          `json:"status"`
				Error  *codexTurnError `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &p) != nil {
			return
		}
		status := p.Turn.Status
		if status != "completed" && status != "interrupted" && status != "failed" {
			status = "failed"
		}
		h.finishTurn(emitTurnID, status == "failed", status, p.Turn.Error, "turn_failed", "turn failed")

	case "error":
		var p struct {
			WillRetry bool            `json:"willRetry"`
			Error     *codexTurnError `json:"error"`
		}
		if json.Unmarshal(params, &p) == nil && !p.WillRetry {
			h.finishTurn(emitTurnID, true, "", p.Error, "codex_error", "agent reported an error")
		}
	}
}

func (h *codexSessionHandle) finishTurn(emitTurnID string, failed bool, stopReason string, errObj *codexTurnError, fallbackCode, fallbackMsg string) {
	h.mu.Lock()
	if h.activeTurnID == "" {
		h.mu.Unlock()
		return
	}
	flushed := flushStreamEvents(h.sessionID, emitTurnID, h.streams)
	h.activeTurnID, h.activePublicTurnID = "", ""
	clear(h.fileChanges)
	clear(h.streamedMessageItems)
	cancelTurn := h.turnCancel
	h.turnCtx, h.turnCancel = nil, nil
	h.mu.Unlock()

	if cancelTurn != nil {
		cancelTurn()
	}
	for _, ev := range flushed {
		h.callbacks.Emit(ev)
	}
	if failed {
		code := fallbackCode
		if errObj != nil {
			if extracted := extractCodexErrorCode(errObj.CodexErrorInfo); isSafeErrorCode(extracted) {
				code = extracted
			}
		}
		emitTurnFailed(h.callbacks, h.sessionID, emitTurnID, code, fallbackMsg)
		return
	}
	emitTurnCompleted(h.callbacks, h.sessionID, emitTurnID, stopReason)
}

func (h *codexSessionHandle) waitForActiveApprovalTurn(ctx context.Context, threadID, turnID string) (string, bool) {
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return "", false
		}
		if h.starting && h.startDoneCh != nil {
			ch := h.startDoneCh
			h.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return "", false
			case <-h.sessionCtx.Done():
				return "", false
			}
		}
		matched := threadID != "" && turnID != "" && threadID == h.threadID && turnID == h.activeTurnID
		emitTurnID := cmp.Or(h.activePublicTurnID, h.activeTurnID)
		h.mu.Unlock()
		return emitTurnID, matched
	}
}

func (h *codexSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "item/commandExecution/requestApproval":
		var p struct {
			ThreadID               string          `json:"threadId"`
			TurnID                 string          `json:"turnId"`
			Kind                   string          `json:"kind"`
			Command                string          `json:"command"`
			Cwd                    string          `json:"cwd"`
			Reason                 string          `json:"reason"`
			NetworkApprovalContext json.RawMessage `json:"networkApprovalContext"`
			ApprovalID             json.RawMessage `json:"approvalId"`
		}
		if json.Unmarshal(params, &p) != nil || (p.Kind != "" && p.Kind != "command") ||
			hasNonNullJSON(p.NetworkApprovalContext) || hasNonNullJSON(p.ApprovalID) {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID)
		if !ok || strings.TrimSpace(p.Command) == "" || strings.TrimSpace(p.Cwd) == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		cmdText, cwdText := h.redactor.scrubString(p.Command), h.redactor.scrubString(p.Cwd)
		detail := "Command: " + cmdText + "\nCwd: " + cwdText
		if reason := h.redactor.scrubString(strings.TrimSpace(p.Reason)); reason != "" {
			detail += "\n\nReason: " + truncateText(reason, 512)
		}
		return h.runApproval(ctx, ApprovalRequest{
			TurnID: emitTurnID, Kind: ApprovalKindCommand,
			Title: "Run command: " + truncateText(cmdText, 80), Detail: detail, Command: cmdText, Cwd: cwdText,
		}), nil

	case "item/fileChange/requestApproval":
		var p struct {
			ThreadID  string `json:"threadId"`
			TurnID    string `json:"turnId"`
			ItemID    string `json:"itemId"`
			Reason    string `json:"reason"`
			GrantRoot string `json:"grantRoot"`
		}
		if json.Unmarshal(params, &p) != nil || p.ItemID == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID)
		if !ok {
			return map[string]any{"decision": "decline"}, nil
		}
		h.mu.Lock()
		preview, hasPreview := h.fileChanges[p.ItemID]
		h.mu.Unlock()
		if !hasPreview || strings.TrimSpace(preview.Detail) == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		detail := preview.Detail
		if reason := h.redactor.scrubString(strings.TrimSpace(p.Reason)); reason != "" {
			detail += "\n\nReason: " + truncateText(reason, 512)
		}
		if root := h.redactor.scrubString(strings.TrimSpace(p.GrantRoot)); root != "" {
			detail += "\n\nRequested write root: " + truncateText(root, 512)
		}
		return h.runApproval(ctx, ApprovalRequest{
			TurnID: emitTurnID, Kind: ApprovalKindFileChange, Title: preview.Title, Detail: detail,
		}), nil

	case "item/permissions/requestApproval":
		var p struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
		}
		if json.Unmarshal(params, &p) == nil && p.ItemID != "" {
			if emitTurnID, ok := h.waitForActiveApprovalTurn(ctx, p.ThreadID, p.TurnID); ok {
				emitToolCompleted(h.callbacks, h.redactor, h.sessionID, emitTurnID, p.ItemID, "permissions", "failed", "Denied sandbox permission escalation (read-only policy enforced)")
			}
		}
		return map[string]any{"permissions": map[string]any{}}, nil

	case "execCommandApproval", "applyPatchApproval":
		return map[string]any{"decision": "denied"}, nil

	default:
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
}

func (h *codexSessionHandle) runApproval(ctx context.Context, req ApprovalRequest) map[string]any {
	h.mu.Lock()
	if h.closed || h.activeTurnID == "" || h.turnCtx == nil {
		h.mu.Unlock()
		return map[string]any{"decision": "decline"}
	}
	turnCtx := h.turnCtx
	h.mu.Unlock()

	apprCtx, cancel := context.WithCancel(turnCtx)
	stop := context.AfterFunc(ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	dec, err := invokeApprovalCallback(apprCtx, h.callbacks, req)
	return map[string]any{"decision": mapCodexApprovalDecision(dec, err)}
}

type codexFileChangeEntry struct {
	Path string `json:"path"`
	Kind struct {
		Type     string `json:"type"`
		MovePath string `json:"move_path"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

func buildCodexFileChangePreview(changes []codexFileChangeEntry, redactor secretRedactor) (codexFileChangePreview, bool) {
	if len(changes) == 0 {
		return codexFileChangePreview{}, false
	}
	var b strings.Builder
	b.WriteString("Files:\n")
	var first string
	for _, c := range changes {
		if c.Path == "" {
			continue
		}
		label := cmp.Or(c.Kind.Type, "update") + " " + redactor.scrubString(c.Path)
		if c.Kind.MovePath != "" {
			label += " -> " + redactor.scrubString(c.Kind.MovePath)
		}
		if first == "" {
			first = label
		}
		b.WriteString("- " + label + "\n")
		if diff := redactor.scrubString(strings.TrimSpace(c.Diff)); diff != "" {
			b.WriteString(diff + "\n")
		}
	}
	if first == "" {
		return codexFileChangePreview{}, false
	}
	title := "Apply file changes: " + truncateText(first, 80)
	if len(changes) > 1 {
		title = fmt.Sprintf("Apply file changes (%d files): %s", len(changes), truncateText(first, 60))
	}
	return codexFileChangePreview{title, truncateText(strings.TrimSpace(b.String()), maxCodexFileChangeBytes)}, true
}

func hasNonNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func mapCodexApprovalDecision(dec ApprovalDecision, err error) string {
	if err != nil {
		if dec.Decision == ApprovalCancel || errors.Is(err, ErrApprovalCanceled) ||
			errors.Is(err, ErrSessionClosed) || errors.Is(err, context.Canceled) {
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
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Text      string                 `json:"text"`
	Status    string                 `json:"status"`
	Server    string                 `json:"server"`
	Tool      string                 `json:"tool"`
	Namespace string                 `json:"namespace"`
	Command   string                 `json:"command"`
	Query     string                 `json:"query"`
	ExitCode  *int                   `json:"exitCode"`
	Success   *bool                  `json:"success"`
	Error     json.RawMessage        `json:"error"`
	Changes   []codexFileChangeEntry `json:"changes"`
}

type codexTurnError struct {
	Message        string          `json:"message"`
	CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
}

func (h *codexSessionHandle) describeToolItem(item codexThreadItem) (name, title, kind string, ok bool) {
	join := func(a, b, fb string) string {
		if a != "" && b != "" {
			return a + "." + b
		}
		return cmp.Or(a, b, fb)
	}
	switch item.Type {
	case "mcpToolCall":
		name = join(strings.TrimSpace(item.Server), strings.TrimSpace(item.Tool), "mcpToolCall")
		return name, name, "mcp", true
	case "commandExecution":
		return "commandExecution", cmp.Or(truncateText(h.redactor.scrubString(strings.TrimSpace(item.Command)), 160), "Command execution"), "command", true
	case "fileChange":
		return "fileChange", "File change", "file_change", true
	case "webSearch":
		return "webSearch", cmp.Or(truncateText(h.redactor.scrubString(strings.TrimSpace(item.Query)), 160), "Web search"), "web_search", true
	case "dynamicToolCall":
		name = join(strings.TrimSpace(item.Namespace), strings.TrimSpace(item.Tool), "dynamicToolCall")
		return name, name, "tool", true
	default:
		return "", "", "", false
	}
}

func (h *codexSessionHandle) codexToolCompletion(item codexThreadItem) (status, summary string) {
	hasErr := hasNonNullJSON(item.Error)
	status = "completed"
	if item.Status == "failed" || item.Status == "declined" || hasErr ||
		(item.Type == "dynamicToolCall" && item.Success != nil && !*item.Success) ||
		(item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0) {
		status = "failed"
	}
	switch {
	case hasErr:
		summary = "tool call failed"
	case item.Status == "declined":
		summary = "Declined"
	case item.Type == "commandExecution" && item.ExitCode != nil && *item.ExitCode != 0:
		summary = fmt.Sprintf("Exited with status %d", *item.ExitCode)
	}
	return status, summary
}

func isSafeErrorCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		if c := code[i]; !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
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
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	if trimmed[0] == '{' {
		var m map[string]json.RawMessage
		if json.Unmarshal(trimmed, &m) == nil {
			for k := range m {
				return strings.TrimSpace(k)
			}
		}
	}
	return ""
}
