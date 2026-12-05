package agentbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const acpProtocolVersion = 1

// ACPRuntimeConfig configures the Agent Client Protocol v1 stdio adapter.
type ACPRuntimeConfig struct {
	Command          string
	Args             []string
	DisplayName      string
	ExtraEnv         []string // Optional env entries appended to child env (primarily for tests).
	InitTimeout      time.Duration
	ShutdownGrace    time.Duration
	AllowUnsandboxed bool
}

// ACPAdapter implements Runtime for any ACP v1 stdio agent
// (e.g. `opencode acp`, `gemini --acp`, `claude-code-acp`).
type ACPAdapter struct {
	command          string
	args             []string
	displayName      string
	extraEnv         []string
	initTimeout      time.Duration
	shutdownGrace    time.Duration
	allowUnsandboxed bool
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
		command:          cmd,
		args:             append([]string(nil), cfg.Args...),
		displayName:      display,
		extraEnv:         append([]string(nil), cfg.ExtraEnv...),
		initTimeout:      initTimeout,
		shutdownGrace:    shutdownGrace,
		allowUnsandboxed: cfg.AllowUnsandboxed,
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
	if !ok {
		return false, reason
	}
	// The bridge cannot enforce OS-level read-only isolation on an external ACP
	// CLI, so sessions require explicit opt-in to the runtime's own sandbox.
	if !a.allowUnsandboxed {
		return false, "requires --acp-allow-unsandboxed (external ACP CLI manages its own sandbox)"
	}
	return true, ""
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
	if !a.allowUnsandboxed {
		return nil, fmt.Errorf("%w: requires --acp-allow-unsandboxed (external ACP CLI manages its own sandbox)", ErrAdapterUnavailable)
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

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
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
		toolNames:             make(map[string]string),
		toolCalls:             make(map[string]acpTrackedToolCall),
		outboundSem:           make(chan struct{}, 1),
	}

	// Allowlist child env strictly so host DB/backend secrets and
	// CONTROLHUB_PERSONAL_TOKEN are never inherited by the ACP process; pass MCP
	// credentials strictly scoped inside session/new.mcpServers[0].env over stdin.
	env := buildChildEnv(os.Environ(), MCPConfig{}, false, a.extraEnv)

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:           resolvedCmd,
		Args:              append([]string(nil), a.args...),
		Dir:               req.WorkspaceDir,
		Env:               env,
		Redactor:          redactor,
		ShutdownGrace:     a.shutdownGrace,
		AllowOmitted:      false, // ACP requires strict "jsonrpc": "2.0"
		OnNotification:    handle.handleNotification,
		OnNotificationSeq: handle.handleNotificationWithSeq,
		OnRequestPrepare:  handle.prepareServerRequest,
		OnRequest:         handle.handleServerRequest,
		OnExit:            handle.handleProcessExit,
	})
	if err != nil {
		sessionCancel()
		return nil, errors.New("failed to launch acp agent")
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
		return nil, errors.New("acp initialize handshake failed")
	}
	if initResp.ProtocolVersion != acpProtocolVersion {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("unsupported ACP protocolVersion %d (expected %d)", initResp.ProtocolVersion, acpProtocolVersion)
	}

	// 2. session/new (mcpServers is ALWAYS a JSON array, never null)
	mcpServers := make([]acpMCPServerStdio, 0, 1)
	if req.MCPConfig.Configured() {
		mcpServers = append(mcpServers, acpMCPServerStdio{
			Name:    "controlhub",
			Command: req.MCPConfig.Command,
			Args:    effectiveMCPArgs(req.MCPConfig),
			Env:     acpMCPEnv(req.MCPConfig),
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
		return nil, errors.New("acp session/new failed")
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

func acpMCPEnv(cfg MCPConfig) []acpEnvVar {
	env := []acpEnvVar{
		{Name: "CONTROLHUB_MCP_URL", Value: cfg.URL},
		{Name: "CONTROLHUB_PERSONAL_TOKEN", Value: cfg.PersonalToken},
	}
	if len(cfg.AllowedTools) > 0 {
		env = append(env, acpEnvVar{Name: "CONTROLHUB_MCP_ALLOWED_TOOLS", Value: strings.Join(cfg.AllowedTools, ",")})
	}
	if cfg.AllowInsecureLoopback {
		env = append(env, acpEnvVar{Name: "CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK", Value: "1"})
	}
	return env
}

const (
	maxACPTrackedTools          = 256
	maxACPTrackedBytesPerTurn   = 256 * 1024
	maxACPTrackedEntryBytes     = 4096
	maxACPToolLocations         = 64
	maxACPPermissionTitleBytes  = 512
	maxACPPermissionDetailBytes = 3072
)

type acpToolLocation struct {
	Path    string
	Line    int
	HasLine bool
}

type acpTrackedToolCall struct {
	TurnGen       uint64
	ToolCallID    string
	Title         string
	HasTitle      bool
	Kind          string
	HasKind       bool
	RawInput      string
	HasRawInput   bool
	Locations     []acpToolLocation
	HasLocations  bool
	Content       string
	HasContent    bool
	Status        string
	Terminal      bool
	Unpreviewable bool
	Invalid       bool
	RetainedBytes int
	RecvSeq       uint64
}

type acpTurnSnapshot struct {
	turnID    string
	turnGen   uint64
	active    bool
	startedCh <-chan struct{}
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
	synthRecvSeq  atomic.Uint64

	// outboundSem serializes ACP permission-reply enqueue against session/cancel
	// enqueue + h.turnCanceled mutation using a context-cancellable 1-buffered
	// semaphore so a stalled permission reply on a saturated outCh can never
	// hold CancelTurn past its caller deadline.
	// Lock hierarchy: outboundSem is ALWAYS acquired before mu (never mu -> outboundSem).
	outboundSemOnce sync.Once
	outboundSem     chan struct{}

	mu                    sync.Mutex
	closed                bool
	exiting               bool
	retiring              bool
	userClosed            bool
	acpSessionID          string
	turnCount             int
	turnGen               uint64
	turnStarting          bool
	startingTurnID        string
	activeTurnID          string
	turnStartedCh         chan struct{}
	turnCanceled          bool
	nextApprovalKey       uint64
	approvalCancels       map[uint64]context.CancelFunc
	toolNames             map[string]string
	toolCalls             map[string]acpTrackedToolCall
	toolCallsBytes        int
	toolCallsOverflow     bool
	onTransportGone       func()
	onTurnRetire          func(publicTurnID, reason string)
	pendingTurnRetireID   string
	pendingTurnRetireWhy  string
	transportGoneFired    bool
	beforePromptClose     func()       // Optional test hook invoked right before synchronous rpcToClose.Close.
	beforeTurnStartedEmit func()       // Optional test hook invoked right before Emit(EventTurnStarted).
	onNotificationEntered func(string) // Optional test hook invoked after handleNotification snapshots active turn before awaiting startedCh.
	onExitEntered         func()       // Optional test hook invoked in handleProcessExit right before turnWG.Wait.
}

func (h *acpSessionHandle) outboundSemChan() chan struct{} {
	h.outboundSemOnce.Do(func() {
		if h.outboundSem == nil {
			h.outboundSem = make(chan struct{}, 1)
		}
	})
	return h.outboundSem
}

func (h *acpSessionHandle) acquireOutbound(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	sem := h.outboundSemChan()
	select {
	case sem <- struct{}{}:
		return true
	default:
	}
	if ctx == nil {
		sem <- struct{}{}
		return true
	}
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *acpSessionHandle) releaseOutbound() {
	<-h.outboundSemChan()
}

// prepareServerRequest runs synchronously inside the stdout reader goroutine
// BEFORE the request handler goroutine is spawned, binding permission requests
// strictly to the turn that was active when the request arrived on the wire.
func (h *acpSessionHandle) prepareServerRequest(method string) any {
	if method != "session/request_permission" {
		return nil
	}
	h.mu.Lock()
	snap := acpTurnSnapshot{
		turnID:    h.activeTurnID,
		turnGen:   h.turnGen,
		active:    !h.closed && !h.retiring && !h.turnCanceled && h.activeTurnID != "",
		startedCh: h.turnStartedCh,
	}
	h.mu.Unlock()
	return snap
}

// OnTransportClosed registers a callback fired once when the child exits
// unexpectedly so the session manager can retire the dead managed session.
func (h *acpSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onTransportGone = fn
	fire := h.closed && !h.userClosed && !h.transportGoneFired && fn != nil
	if fire {
		h.transportGoneFired = true
	}
	h.mu.Unlock()
	if fire {
		fn()
	}
}

// OnTurnTransportRetire registers a turn-scoped retirement callback invoked
// when an ACP prompt yields an ambiguous/malformed result so SessionManager
// retires the session before admitting any successor turn.
func (h *acpSessionHandle) OnTurnTransportRetire(fn func(publicTurnID, reason string)) {
	h.mu.Lock()
	h.onTurnRetire = fn
	var fireID, fireWhy string
	if h.retiring && !h.userClosed && !h.transportGoneFired && fn != nil {
		h.transportGoneFired = true
		fireID = h.pendingTurnRetireID
		fireWhy = h.pendingTurnRetireWhy
	}
	h.mu.Unlock()
	if fireWhy != "" {
		fn(fireID, fireWhy)
	}
}

func (h *acpSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", errTurnStartRejected, err)
	}
	callCtx, stopCancel := context.WithCancel(h.sessionCtx)
	stopLink := context.AfterFunc(ctx, stopCancel)
	defer func() {
		stopLink()
		stopCancel()
	}()

	h.mu.Lock()
	if h.closed || h.retiring || h.exiting {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	if h.turnStarting || h.activeTurnID != "" {
		h.mu.Unlock()
		return "", fmt.Errorf("%w: acp turn already in progress", errTurnStartRejected)
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return "", fmt.Errorf("%w: %w", errTurnStartRejected, err)
	}
	isFirstTurn := h.turnCount == 0
	acpSessID := h.acpSessionID

	turnID := strings.TrimSpace(req.TurnID)
	if turnID == "" {
		var idErr error
		turnID, idErr = GenerateSessionID("turn_", 8)
		if idErr != nil {
			h.mu.Unlock()
			return "", fmt.Errorf("mint acp turn id: %w", idErr)
		}
	}
	h.turnStarting = true
	h.startingTurnID = turnID
	h.mu.Unlock()

	startedCh := make(chan struct{})
	startedClosed := false
	closeStarted := func() {
		if !startedClosed {
			startedClosed = true
			close(startedCh)
		}
	}
	var thisGen uint64
	turnCommitted := false
	defer func() {
		if !turnCommitted {
			h.mu.Lock()
			if h.startingTurnID == turnID {
				h.turnStarting = false
				h.startingTurnID = ""
			}
			if thisGen != 0 && h.turnGen == thisGen && h.activeTurnID == turnID {
				h.activeTurnID = ""
				h.turnStartedCh = nil
				h.turnCanceled = false
				h.toolNames = make(map[string]string)
			}
			h.mu.Unlock()
			closeStarted()
		}
	}()

	var instr string
	var effectiveCtx json.RawMessage
	if isFirstTurn {
		instr = h.developerInstructions
	}
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if isFirstTurn {
		effectiveCtx = h.initialContext
	}
	fullPrompt := formatTurnPrompt(instr, h.action, effectiveCtx, req.Prompt)

	// Acquire context-cancellable h.outboundSem (NEVER holding h.mu across
	// outbound queue sends) so CancelTurn cannot overtake session/prompt on the
	// wire while concurrent CancelTurn with a short deadline never blocks on h.mu.
	if !h.acquireOutbound(callCtx) {
		if h.sessionCtx.Err() != nil {
			return "", ErrSessionClosed
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: %w", errTurnStartRejected, ctx.Err())
		}
		return "", fmt.Errorf("%w: %w", errTurnStartRejected, callCtx.Err())
	}

	// Publish activeTurnID, turnGen, and unclosed turnStartedCh under h.mu
	// BEFORE calling rpc.startCall("session/prompt") so an immediate child
	// session/update or session/request_permission is never dropped, while still
	// releasing h.mu BEFORE enqueuing onto rpc.outCh so concurrent CancelTurn
	// calls never block on h.mu.
	h.mu.Lock()
	if h.closed || h.retiring || h.exiting {
		h.turnStarting = false
		h.startingTurnID = ""
		h.mu.Unlock()
		h.releaseOutbound()
		return "", ErrSessionClosed
	}
	h.turnGen++
	thisGen = h.turnGen
	h.activeTurnID = turnID
	h.turnStartedCh = startedCh
	h.turnCanceled = false
	h.toolNames = make(map[string]string)
	h.toolCalls = make(map[string]acpTrackedToolCall)
	h.toolCallsBytes = 0
	h.toolCallsOverflow = false
	h.mu.Unlock()

	// Commit h.turnCount strictly AFTER enqueue succeeds so a pre-dispatch cancel
	// preserves first-turn developer instructions and initial context.
	_, resCh, err := h.rpc.startCall(callCtx, "session/prompt", map[string]any{
		"sessionId": acpSessID,
		"prompt": []map[string]any{
			{
				"type": "text",
				"text": fullPrompt,
			},
		},
	})
	if err != nil {
		// Roll back activeTurnID / turnStartedCh under h.mu BEFORE releasing
		// outboundSem so a waiting CancelTurn sees clean rolled-back state.
		h.mu.Lock()
		isRetiring := h.retiring
		if h.startingTurnID == turnID {
			h.turnStarting = false
			h.startingTurnID = ""
		}
		if h.turnGen == thisGen && h.activeTurnID == turnID {
			h.activeTurnID = ""
			h.turnStartedCh = nil
			h.turnCanceled = false
			h.toolNames = make(map[string]string)
			h.toolCalls = make(map[string]acpTrackedToolCall)
			h.toolCallsBytes = 0
			h.toolCallsOverflow = false
		}
		h.mu.Unlock()
		closeStarted()
		h.releaseOutbound()
		if isRetiring {
			return "", errSessionRetired
		}
		if h.sessionCtx.Err() != nil {
			return "", ErrSessionClosed
		}
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return "", fmt.Errorf("%w: %w", errTurnStartRejected, ctx.Err())
		}
		return "", errors.New("acp session/prompt failed")
	}

	h.mu.Lock()
	h.turnStarting = false
	h.startingTurnID = ""
	if h.closed || h.retiring || h.exiting {
		isRetiring := h.retiring
		if h.turnGen == thisGen && h.activeTurnID == turnID {
			h.activeTurnID = ""
			h.turnStartedCh = nil
			h.turnCanceled = false
			h.toolNames = make(map[string]string)
			h.toolCalls = make(map[string]acpTrackedToolCall)
			h.toolCallsBytes = 0
			h.toolCallsOverflow = false
		}
		h.mu.Unlock()
		closeStarted()
		h.releaseOutbound()
		if isRetiring {
			return "", errSessionRetired
		}
		return "", ErrSessionClosed
	}
	h.turnCount++
	h.turnWG.Add(1)
	turnCommitted = true
	h.mu.Unlock()
	h.releaseOutbound()

	if hook := h.beforeTurnStartedEmit; hook != nil {
		hook()
	}
	h.callbacks.Emit(BridgeEvent{
		SessionID: h.sessionID,
		TurnID:    turnID,
		Type:      EventTurnStarted,
		Payload: mustMarshalPayload(struct {
			TurnID string `json:"turnId"`
		}{TurnID: turnID}),
	})
	// Unblock inbound session/update and session/request_permission handlers
	// strictly AFTER turn.started has been published.
	closeStarted()

	go func(myGen uint64) {
		defer h.turnWG.Done()
		defer func() {
			for _, fn := range h.clearActiveTurn(turnID, myGen) {
				fn()
			}
		}()

		var raw json.RawMessage
		callErr := h.awaitCallResult(resCh, &raw)

		h.mu.Lock()
		isUserClosed := h.userClosed
		h.mu.Unlock()
		if isUserClosed {
			return
		}

		invalidPromptResp := false
		var stopReason string
		if callErr == nil {
			fields, fErr := decodeStrictJSONObjectFields(raw, []string{"stopReason"})
			if fErr != nil {
				invalidPromptResp = true
				callErr = errors.New("acp prompt response malformed")
			} else if srRaw, ok := fields["stopReason"]; !ok {
				invalidPromptResp = true
				callErr = errors.New("acp prompt response missing stopReason")
			} else if sr, srErr := decodeStrictJSONString(srRaw); srErr != nil || !isValidACPStopReason(sr) {
				invalidPromptResp = true
				callErr = errors.New("acp prompt response has invalid stopReason")
			} else {
				stopReason = sr
			}
		}

		if callErr != nil {
			// Fixed safe browser-facing messages only; never echo raw child RPC text.
			code := "acp_prompt_failed"
			msg := "acp agent turn failed"
			var rErr *rpcError
			isDefinitiveRPCRejection := errors.As(callErr, &rErr)
			if isDefinitiveRPCRejection {
				code = fmt.Sprintf("rpc_%d", rErr.Code)
				msg = "acp agent returned an error"
			} else if errors.Is(callErr, errTransportClosed) {
				code = "process_exited"
				msg = "acp agent subprocess exited unexpectedly"
			} else if invalidPromptResp {
				code = "invalid_prompt_response"
				msg = "acp agent returned an invalid prompt response (invalid or missing stopReason)"
			}

			// On any ambiguous/malformed prompt result (not a definitive valid
			// JSON-RPC 2.0 section 5.1 rejection), claim retirement AND initiate
			// transport shutdown BEFORE emitting EventTurnFailed so a slow/blocked
			// callback cannot delay teardown and SessionManager cannot admit a
			// successor turn onto a dying child. Notify SessionManager via the
			// unconditional session-wide OnTransportClosed callback (NOT a
			// turn-scoped callback) because the entire session transport is dead.
			var fireGone func()
			var rpcToClose *stdioRPCClient
			if !isDefinitiveRPCRejection {
				h.mu.Lock()
				wasClosed := h.closed
				h.retiring = true
				h.closed = true
				if h.activeTurnID == turnID && h.turnGen == myGen {
					h.activeTurnID = ""
					h.turnStartedCh = nil
					h.turnCanceled = false
					h.toolNames = make(map[string]string)
					h.toolCalls = make(map[string]acpTrackedToolCall)
					h.toolCallsBytes = 0
					h.toolCallsOverflow = false
				}
				cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
				for k, fn := range h.approvalCancels {
					delete(h.approvalCancels, k)
					cancels = append(cancels, fn)
				}
				if !wasClosed && !h.userClosed && !h.transportGoneFired && h.onTransportGone != nil {
					h.transportGoneFired = true
					fireGone = h.onTransportGone
				}
				rpcToClose = h.rpc
				h.mu.Unlock()
				for _, fn := range cancels {
					fn()
				}
				if rpcToClose != nil {
					if hook := h.beforePromptClose; hook != nil {
						hook()
					}
					rpcToClose.failTransport(errTransportClosed)
					closeCtx, cancelClose := context.WithTimeout(context.Background(), 2*time.Second)
					_ = rpcToClose.Close(closeCtx)
					cancelClose()
				}
			} else {
				// Definitive RPC rejection leaves the session healthy: clear active
				// turn state BEFORE publishing EventTurnFailed so a successor turn
				// triggered immediately upon receiving turn.failed succeeds cleanly.
				for _, fn := range h.clearActiveTurn(turnID, myGen) {
					fn()
				}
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
					Message: msg,
				}),
			})
			if fireGone != nil {
				fireGone()
			}
			return
		}

		// Verify under h.mu BEFORE publishing EventTurnCompleted that a concurrent
		// reply-enqueue/transport retirement has not already retired this session;
		// if retiring/closed (and not userClosed), publish EventTurnFailed instead!
		h.mu.Lock()
		isUserClosed = h.userClosed
		retiringOrClosed := h.retiring || h.closed
		h.mu.Unlock()
		for _, fn := range h.clearActiveTurn(turnID, myGen) {
			fn()
		}
		if isUserClosed {
			return
		}
		if retiringOrClosed {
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
					Message: "acp agent session retired due to transport failure",
				}),
			})
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID     string `json:"turnId"`
				StopReason string `json:"stopReason"`
			}{
				TurnID:     turnID,
				StopReason: stopReason,
			}),
		})
	}(thisGen)

	return turnID, nil
}

// awaitCallResult decodes a pending call result, honoring session cancellation.
func (h *acpSessionHandle) awaitCallResult(resCh <-chan rpcCallResult, out *json.RawMessage) error {
	select {
	case res := <-resCh:
		if res.err != nil {
			return res.err
		}
		*out = res.result
		return nil
	case <-h.sessionCtx.Done():
		return h.sessionCtx.Err()
	}
}

func (h *acpSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := ctx
	var cancelTimeout context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		baseCtx, cancelTimeout = context.WithTimeout(ctx, 5*time.Second)
		defer cancelTimeout()
	}

	// Fast pre-check under h.mu so invalid/closed/retiring/pre-canceled calls
	// return immediately without contending on h.outboundSem.
	reqTurnID := strings.TrimSpace(turnID)
	h.mu.Lock()
	if h.retiring {
		h.mu.Unlock()
		return errSessionRetired
	}
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	if reqTurnID == "" {
		h.mu.Unlock()
		return errNoActiveTurn
	}
	matchesActive := h.activeTurnID != "" && reqTurnID == h.activeTurnID
	matchesStarting := h.turnStarting && reqTurnID == h.startingTurnID
	if !matchesActive && !matchesStarting {
		h.mu.Unlock()
		return errNoActiveTurn
	}
	if err := baseCtx.Err(); err != nil {
		h.mu.Unlock()
		return err
	}
	sessionCtx := h.sessionCtx
	if sessionCtx == nil {
		sessionCtx = context.Background()
	}
	h.mu.Unlock()

	sendCtx, stopCancel := context.WithCancel(sessionCtx)
	stopLink := context.AfterFunc(baseCtx, stopCancel)
	defer func() {
		stopLink()
		stopCancel()
	}()

	// Acquire context-cancellable h.outboundSem before h.mu so CancelTurn
	// honors its caller deadline even if StartTurn, another CancelTurn, or a
	// permission reply is stalled on a saturated outbound queue, while preserving
	// strict wire ordering between session/prompt, session/cancel, and replies.
	if !h.acquireOutbound(sendCtx) {
		if sessionCtx.Err() != nil {
			h.mu.Lock()
			retiring := h.retiring
			closed := h.closed
			h.mu.Unlock()
			if retiring {
				return errSessionRetired
			}
			if closed {
				return nil
			}
			return errTurnInterruptAmbiguous
		}
		if err := baseCtx.Err(); err != nil {
			return err
		}
		return sendCtx.Err()
	}
	defer h.releaseOutbound()

	h.mu.Lock()
	if h.retiring {
		h.mu.Unlock()
		return errSessionRetired
	}
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	if h.activeTurnID == "" || reqTurnID != h.activeTurnID {
		h.mu.Unlock()
		return errNoActiveTurn
	}
	if err := baseCtx.Err(); err != nil {
		h.mu.Unlock()
		return err
	}
	acpSessID := h.acpSessionID
	targetGen := h.turnGen
	// Release h.mu BEFORE calling h.rpc.Notify so a stalled outbound queue send
	// never holds h.mu and blocks concurrent CancelTurn fast-path checks or
	// inbound stdout handlers. h.outboundSem remains held to serialize wire order.
	h.mu.Unlock()

	var notifyErr error
	if acpSessID != "" {
		// ACP v1 session/cancel is a JSON-RPC notification (no id).
		// Enqueue BEFORE flipping h.turnCanceled or canceling approvals so a
		// definite pre-enqueue context cancel/deadline preserves active turn state.
		notifyErr = h.rpc.Notify(sendCtx, "session/cancel", map[string]any{"sessionId": acpSessID})
	}

	h.mu.Lock()
	if notifyErr != nil {
		preEnqueueCancel := sessionCtx.Err() == nil && baseCtx.Err() != nil &&
			(errors.Is(notifyErr, context.Canceled) || errors.Is(notifyErr, context.DeadlineExceeded))
		alreadyRetiring := h.retiring
		if !preEnqueueCancel {
			h.retiring = true
		}
		h.mu.Unlock()
		if preEnqueueCancel {
			return baseCtx.Err()
		}
		if alreadyRetiring {
			return errSessionRetired
		}
		return errTurnInterruptAmbiguous
	}
	if h.retiring {
		h.mu.Unlock()
		return errSessionRetired
	}
	if h.closed || h.activeTurnID != reqTurnID || h.turnGen != targetGen {
		h.mu.Unlock()
		return nil
	}

	h.turnCanceled = true
	cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
	for k, fn := range h.approvalCancels {
		delete(h.approvalCancels, k)
		cancels = append(cancels, fn)
	}
	h.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return nil
}

func isValidACPStopReason(reason string) bool {
	switch reason {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
		return true
	default:
		return false
	}
}

func (h *acpSessionHandle) Close(ctx context.Context) error {
	// Cancel sessionCtx BEFORE locking h.mu so any StartTurn blocked on a full
	// outbound queue unblocks immediately without AB-BA deadlock.
	h.sessionCancel()

	h.mu.Lock()
	h.closed = true
	h.userClosed = true
	h.activeTurnID = ""
	h.toolNames = make(map[string]string)
	h.toolCalls = make(map[string]acpTrackedToolCall)
	h.toolCallsBytes = 0
	h.toolCallsOverflow = false
	h.mu.Unlock()

	h.cancelPendingApprovals()

	var err error
	if h.rpc != nil {
		err = h.rpc.Close(ctx)
	}
	h.turnWG.Wait()
	return err
}

func (h *acpSessionHandle) clearActiveTurn(turnID string, turnGen uint64) []context.CancelFunc {
	h.mu.Lock()
	var cancels []context.CancelFunc
	if h.activeTurnID == turnID && h.turnGen == turnGen {
		h.activeTurnID = ""
		h.turnStartedCh = nil
		h.turnCanceled = false
		h.toolNames = make(map[string]string)
		h.toolCalls = make(map[string]acpTrackedToolCall)
		h.toolCallsBytes = 0
		h.toolCallsOverflow = false
		if len(h.approvalCancels) > 0 {
			cancels = make([]context.CancelFunc, 0, len(h.approvalCancels))
			for k, fn := range h.approvalCancels {
				delete(h.approvalCancels, k)
				cancels = append(cancels, fn)
			}
		}
	}
	h.mu.Unlock()
	return cancels
}

func (h *acpSessionHandle) currentTurnID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeTurnID
}

func (h *acpSessionHandle) registerApprovalCancel(parent context.Context, wantTurnID string, wantGen uint64) (context.Context, func(), bool) {
	apprCtx, cancel := context.WithCancel(parent)
	h.mu.Lock()
	if h.closed || h.retiring || h.turnCanceled || h.activeTurnID == "" || h.activeTurnID != wantTurnID || h.turnGen != wantGen {
		h.mu.Unlock()
		cancel()
		return apprCtx, func() {}, false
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
	}, true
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
	// Prevent any concurrent StartTurn from calling turnWG.Add(1) while Wait runs.
	h.mu.Lock()
	h.exiting = true
	h.mu.Unlock()

	// Cancel pending permissions first, then wait for any in-flight prompt worker
	// to observe the transport error and emit turn.failed before retiring the
	// managed session and closing its event hub.
	h.cancelPendingApprovals()
	if hook := h.onExitEntered; hook != nil {
		hook()
	}
	h.turnWG.Wait()

	h.mu.Lock()
	h.closed = true
	var onGone func()
	if !h.userClosed && !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		onGone = h.onTransportGone
	}
	h.mu.Unlock()
	if onGone != nil {
		onGone()
	}
}

// decodeACPTextContentBlock strictly decodes an ACP v1 TextContent block
// ({ "type": "text", "text": "..." }) with exact-case duplicate-free keys
// and without recursive wrapper guessing.
func decodeACPTextContentBlock(raw json.RawMessage) string {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"type", "text"})
	if err != nil {
		return ""
	}
	typeRaw, hasType := fields["type"]
	textRaw, hasText := fields["text"]
	if !hasType || !hasText {
		return ""
	}
	blockType, err := decodeStrictJSONString(typeRaw)
	if err != nil || blockType != "text" {
		return ""
	}
	text, err := decodeStrictJSONString(textRaw)
	if err != nil {
		return ""
	}
	return text
}

// decodeACPToolCallContent strictly decodes ACP v1 ToolCallContent[] arrays,
// decoding each tagged union element independently ("content", "diff",
// "terminal") with exact-case duplicate-free keys so one malformed entry is
// skipped without discarding valid siblings, while rejecting bare {text} or
// direct {type:"text"} entries.
func decodeACPToolCallContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '[' {
		return ""
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return ""
	}
	var parts []string
	for _, elem := range rawItems {
		if text := decodeACPToolCallContentEntry(elem); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func decodeACPToolCallContentEntry(raw json.RawMessage) string {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"type", "content", "path", "newText", "oldText", "terminalId"})
	if err != nil {
		return ""
	}
	typeRaw, hasType := fields["type"]
	if !hasType {
		return ""
	}
	discType, err := decodeStrictJSONString(typeRaw)
	if err != nil {
		return ""
	}
	switch discType {
	case "content":
		contentRaw, ok := fields["content"]
		if !ok {
			return ""
		}
		return decodeACPTextContentBlock(contentRaw)
	case "diff":
		pathRaw, hasPath := fields["path"]
		newTextRaw, hasNewText := fields["newText"]
		if !hasPath || !hasNewText {
			return ""
		}
		pathVal, err := decodeStrictJSONString(pathRaw)
		if err != nil || !isValidACPDiffPath(pathVal) {
			return ""
		}
		if _, err := decodeStrictJSONString(newTextRaw); err != nil {
			return ""
		}
		if oldTextRaw, hasOldText := fields["oldText"]; hasOldText {
			trimmedOld := bytes.TrimSpace(oldTextRaw)
			if !bytes.Equal(trimmedOld, []byte("null")) {
				if _, err := decodeStrictJSONString(trimmedOld); err != nil {
					return ""
				}
			}
		}
		return "diff: " + pathVal
	case "terminal":
		termRaw, hasTerm := fields["terminalId"]
		if !hasTerm {
			return ""
		}
		termID, err := decodeStrictJSONString(termRaw)
		if err != nil || strings.TrimSpace(termID) == "" {
			return ""
		}
		return "terminal: " + strings.TrimSpace(termID)
	default:
		return ""
	}
}

func isValidACPDiffPath(path string) bool {
	return isValidACPDiffPathForOS(runtime.GOOS, path)
}

func isValidACPDiffPathForOS(goos, path string) bool {
	if path == "" || !utf8.ValidString(path) {
		return false
	}
	for _, r := range path {
		if unicode.IsControl(r) {
			return false
		}
	}
	// Reject leading whitespace without trimming so relative paths like
	// " /etc/passwd" are rejected while trailing spaces like "/tmp/file " are
	// preserved verbatim.
	if first, _ := utf8.DecodeRuneInString(path); unicode.IsSpace(first) {
		return false
	}
	if goos == "windows" {
		return isWindowsAbsPath(path)
	}
	return strings.HasPrefix(path, "/")
}

func isWindowsAbsPath(path string) bool {
	if len(path) >= 3 && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) &&
		path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		return true
	}
	if len(path) >= 5 && path[0] == '\\' && path[1] == '\\' {
		rest := path[2:]
		sep := strings.IndexByte(rest, '\\')
		if sep > 0 && sep+1 < len(rest) && rest[sep+1] != '\\' {
			return true
		}
	}
	return false
}

func (h *acpSessionHandle) handleNotification(method string, params json.RawMessage) {
	h.handleNotificationWithSeq(h.synthRecvSeq.Add(1), method, params)
}

func (h *acpSessionHandle) handleNotificationWithSeq(recvSeq uint64, method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	topFields, err := decodeStrictJSONObjectFields(params, []string{"sessionId", "update"})
	if err != nil {
		return
	}
	sessRaw, hasSess := topFields["sessionId"]
	updateRaw, hasUpdate := topFields["update"]
	if !hasSess || !hasUpdate {
		return
	}
	notifSessionID, err := decodeStrictJSONString(sessRaw)
	if err != nil || strings.TrimSpace(notifSessionID) == "" {
		return
	}

	h.mu.Lock()
	if h.closed || h.retiring {
		h.mu.Unlock()
		return
	}
	expectedSession := h.acpSessionID
	turnID := h.activeTurnID
	turnGen := h.turnGen
	startedCh := h.turnStartedCh
	h.mu.Unlock()
	if expectedSession == "" || notifSessionID != expectedSession {
		return
	}
	if turnID == "" {
		return
	}
	if startedCh != nil {
		if hook := h.onNotificationEntered; hook != nil {
			hook(method)
		}
		select {
		case <-startedCh:
		case <-h.sessionCtx.Done():
			return
		}
		h.mu.Lock()
		stillActive := !h.closed && !h.retiring && h.activeTurnID == turnID && h.turnGen == turnGen
		h.mu.Unlock()
		if !stillActive {
			return
		}
	}

	// Pre-telemetry tracking runs FIRST using only (sessionUpdate, toolCallId)
	// so unrelated malformed telemetry fields (e.g. entries/name) can NEVER
	// leave a tracked toolCall revision un-invalidated.
	if metaUpd, metaTCID := extractACPToolUpdateMeta(updateRaw); metaUpd == "tool_call" || metaUpd == "tool_call_update" {
		h.trackToolCallUpdate(turnGen, recvSeq, metaUpd, metaTCID, updateRaw)
	}

	var upd struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		ToolCallID    string          `json:"toolCallId"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Name          string          `json:"name"`
		Status        string          `json:"status"`
		Entries       []struct {
			Content  string `json:"content"`
			Status   string `json:"status"`
			Priority string `json:"priority"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(updateRaw, &upd); err != nil {
		return
	}

	resolveToolName := func() string {
		name := h.redactor.scrubString(strings.TrimSpace(upd.Name))
		if name == "" && upd.ToolCallID != "" {
			h.mu.Lock()
			name = h.toolNames[upd.ToolCallID]
			h.mu.Unlock()
		}
		if name == "" {
			name = h.redactor.scrubString(strings.TrimSpace(upd.Title))
		}
		if name == "" {
			name = h.redactor.scrubString(strings.TrimSpace(upd.Kind))
		}
		if name == "" {
			name = "tool"
		}
		if upd.ToolCallID != "" {
			h.mu.Lock()
			if len(h.toolNames) < maxACPTrackedTools {
				h.toolNames[upd.ToolCallID] = name
			}
			h.mu.Unlock()
		}
		return name
	}

	switch upd.SessionUpdate {
	case "agent_message_chunk":
		text := decodeACPTextContentBlock(upd.Content)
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
		text := decodeACPTextContentBlock(upd.Content)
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

	case "plan":
		var parts []string
		for _, entry := range upd.Entries {
			if text := strings.TrimSpace(entry.Content); text != "" {
				parts = append(parts, text)
			}
		}
		// Always redact BEFORE truncating so secrets are never sliced into unredacted prefixes.
		plan := truncateText(h.redactor.scrubString(strings.Join(parts, "; ")), 400)
		if plan == "" {
			return
		}
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventReasoningDelta,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: "Plan: " + plan}),
		})

	case "tool_call", "tool_call_update":
		status := strings.ToLower(strings.TrimSpace(upd.Status))
		title := h.redactor.scrubString(strings.TrimSpace(upd.Title))
		// Always redact BEFORE truncating.
		summary := truncateText(h.redactor.scrubString(decodeACPToolCallContent(upd.Content)), 240)
		name := resolveToolName()

		if upd.SessionUpdate == "tool_call" {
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
					Kind:       h.redactor.scrubString(strings.TrimSpace(upd.Kind)),
				}),
			})
		}

		switch {
		case status == "completed":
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
					Name:       name,
					Status:     "completed",
					Summary:    summary,
				}),
			})
		case status == "failed" || status == "cancelled" || status == "canceled" || status == "error":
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
					Name:       name,
					Status:     "failed",
					Summary:    summary,
				}),
			})
		case upd.SessionUpdate == "tool_call_update":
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

	topFields, err := decodeStrictJSONObjectFields(params, []string{"sessionId", "toolCall", "options"})
	if err != nil {
		return acpCancelledPermissionOutcome(), nil
	}
	sessRaw, hasSess := topFields["sessionId"]
	if !hasSess {
		return acpCancelledPermissionOutcome(), nil
	}
	reqSessionID, sErr := decodeStrictJSONString(sessRaw)
	if sErr != nil || strings.TrimSpace(reqSessionID) == "" {
		return acpCancelledPermissionOutcome(), nil
	}
	toolCallRaw, hasToolCall := topFields["toolCall"]
	optionsRaw, hasOptions := topFields["options"]
	if !hasToolCall || !hasOptions {
		return acpCancelledPermissionOutcome(), nil
	}
	tcFields, err := decodeStrictJSONObjectFields(toolCallRaw, []string{"toolCallId", "title", "kind", "rawInput", "locations", "content", "status"})
	if err != nil {
		return acpCancelledPermissionOutcome(), nil
	}
	tcIDRaw, hasTCID := tcFields["toolCallId"]
	if !hasTCID {
		return acpCancelledPermissionOutcome(), nil
	}
	tcID, err := decodeStrictJSONString(tcIDRaw)
	if err != nil || strings.TrimSpace(tcID) == "" {
		return acpCancelledPermissionOutcome(), nil
	}
	var (
		tcTitle       string
		reqHasTitle   bool
		tcKind        string
		reqHasKind    bool
		tcRawInput    string
		reqHasInput   bool
		tcLocations   []acpToolLocation
		reqHasLocs    bool
		tcContent     string
		reqHasContent bool
		tcStatus      string
	)
	if rawTitle, ok := tcFields["title"]; ok && hasNonNullJSON(rawTitle) {
		s, sErr := decodeStrictJSONString(rawTitle)
		if sErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcTitle = s
		reqHasTitle = true
	}
	if rawKind, ok := tcFields["kind"]; ok && hasNonNullJSON(rawKind) {
		s, sErr := decodeStrictJSONString(rawKind)
		if sErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcKind = s
		reqHasKind = true
	}
	if rawInput, ok := tcFields["rawInput"]; ok && hasNonNullJSON(rawInput) {
		if len(bytes.TrimSpace(rawInput)) > maxACPTrackedEntryBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		canon, cErr := canonicalizeACPJSON(rawInput)
		if cErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcRawInput = canon
		reqHasInput = true
	}
	if rawLocs, ok := tcFields["locations"]; ok && hasNonNullJSON(rawLocs) {
		locs, lErr := decodeACPToolLocations(rawLocs)
		if lErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcLocations = locs
		reqHasLocs = true
	}
	if rawContent, ok := tcFields["content"]; ok && hasNonNullJSON(rawContent) {
		trimmedContent := bytes.TrimSpace(rawContent)
		if len(trimmedContent) == 0 || trimmedContent[0] != '[' || len(trimmedContent) > maxACPTrackedEntryBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmedContent, &elems); err != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcContent = decodeACPToolCallContent(rawContent)
		reqHasContent = true
	}
	if rawStatus, ok := tcFields["status"]; ok && hasNonNullJSON(rawStatus) {
		s, sErr := decodeStrictJSONString(rawStatus)
		if sErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		tcStatus = strings.ToLower(strings.TrimSpace(s))
		if isTerminalACPToolStatus(tcStatus) {
			return acpCancelledPermissionOutcome(), nil
		}
	}
	trimmedOpts := bytes.TrimSpace(optionsRaw)
	if len(trimmedOpts) == 0 || trimmedOpts[0] != '[' {
		return acpCancelledPermissionOutcome(), nil
	}
	var rawOptionElems []json.RawMessage
	if err := json.Unmarshal(trimmedOpts, &rawOptionElems); err != nil || len(rawOptionElems) == 0 {
		return acpCancelledPermissionOutcome(), nil
	}

	// Verify the turn snapshot captured synchronously inside the stdout reader.
	snap, hasSnap := rpcRequestMeta(ctx).(acpTurnSnapshot)
	if !hasSnap || !snap.active {
		return acpCancelledPermissionOutcome(), nil
	}
	// Guarantee turn.started is visible in SSE before any approval.requested.
	if snap.startedCh != nil {
		select {
		case <-snap.startedCh:
		case <-ctx.Done():
			return acpCancelledPermissionOutcome(), nil
		case <-h.sessionCtx.Done():
			return acpCancelledPermissionOutcome(), nil
		}
	}

	reqSeq, hasReqSeq := rpcRequestSeq(ctx)
	if !hasReqSeq {
		reqSeq = h.synthRecvSeq.Add(1)
	}

	// Fail closed on a permission request for a missing or different ACP session,
	// a tracked toolCallId that is already invalid/terminal/unpreviewable/mutated,
	// or an untracked toolCallId after sticky per-turn tracking overflow.
	h.mu.Lock()
	expectedSession := h.acpSessionID
	tracked, existsTracked := h.toolCalls[tcID]
	overflow := h.toolCallsOverflow
	h.mu.Unlock()
	if expectedSession == "" || reqSessionID != expectedSession {
		return acpCancelledPermissionOutcome(), nil
	}
	hasTracked := false
	var expectedRecvSeq uint64
	if existsTracked && tracked.TurnGen == snap.turnGen {
		if tracked.RecvSeq >= reqSeq || tracked.Invalid || tracked.Terminal || tracked.Unpreviewable || isTerminalACPToolStatus(tracked.Status) {
			return acpCancelledPermissionOutcome(), nil
		}
		hasTracked = true
		expectedRecvSeq = tracked.RecvSeq
	} else if overflow {
		return acpCancelledPermissionOutcome(), nil
	}

	title, detail, okDetails := h.resolveACPPermissionDetails(
		tcID,
		tcTitle, reqHasTitle,
		tcKind, reqHasKind,
		tcRawInput, reqHasInput,
		tcLocations, reqHasLocs,
		tcContent, reqHasContent,
		tracked, hasTracked,
	)
	if !okDetails {
		return acpCancelledPermissionOutcome(), nil
	}

	// Strictly decode every offered option with exact-case duplicate-free keys
	// BEFORE publishing approval.requested. Any blank name, blank optionId,
	// invalid kind, or duplicate raw optionId fails closed. Preserve exact raw
	// optionId verbatim (never TrimSpace) when replying.
	options := make([]ApprovalOption, 0, len(rawOptionElems))
	rawByPublic := make(map[string]string, len(rawOptionElems))
	seenRawIDs := make(map[string]struct{}, len(rawOptionElems))
	for _, optRaw := range rawOptionElems {
		optFields, optErr := decodeStrictJSONObjectFields(optRaw, []string{"optionId", "name", "kind"})
		if optErr != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		optIDRaw, okID := optFields["optionId"]
		optNameRaw, okName := optFields["name"]
		optKindRaw, okKind := optFields["kind"]
		if !okID || !okName || !okKind {
			return acpCancelledPermissionOutcome(), nil
		}
		rawOptID, errID := decodeStrictJSONString(optIDRaw)
		optName, errName := decodeStrictJSONString(optNameRaw)
		optKind, errKind := decodeStrictJSONString(optKindRaw)
		if errID != nil || errName != nil || errKind != nil {
			return acpCancelledPermissionOutcome(), nil
		}
		if strings.TrimSpace(rawOptID) == "" || strings.TrimSpace(optName) == "" || !isValidACPPermissionKind(optKind) {
			return acpCancelledPermissionOutcome(), nil
		}
		if _, dup := seenRawIDs[rawOptID]; dup {
			return acpCancelledPermissionOutcome(), nil
		}
		seenRawIDs[rawOptID] = struct{}{}
		publicID := fmt.Sprintf("opt-%d", len(options)+1)
		options = append(options, ApprovalOption{
			OptionID: publicID,
			Name:     h.redactor.scrubString(optName),
			Kind:     optKind,
		})
		rawByPublic[publicID] = rawOptID
	}

	apprCtx, cleanup, ok := h.registerApprovalCancel(ctx, snap.turnID, snap.turnGen)
	if !ok {
		return acpCancelledPermissionOutcome(), nil
	}
	defer cleanup()

	dec, err := h.callbacks.RequestApproval(apprCtx, ApprovalRequest{
		TurnID:  snap.turnID,
		Kind:    ApprovalKindPermission,
		Title:   title,
		Detail:  detail,
		Options: options,
	})
	// Serialize final h.turnCanceled recheck + bounded outbound reply enqueue
	// under h.outboundSem so a "selected" response is either enqueued strictly
	// BEFORE session/cancel, or CancelTurn enqueued session/cancel first and
	// flipped h.turnCanceled=true so we reply "cancelled", while bounding write
	// enqueue so a stalled child stdin can never hold outboundSem indefinitely.
	sessionCtx := h.sessionCtx
	if sessionCtx == nil {
		sessionCtx = context.Background()
	}
	replyCtx, cancelReply := context.WithTimeout(sessionCtx, approvalReplyEnqueueTimeout)
	defer cancelReply()

	if !h.acquireOutbound(replyCtx) {
		outcome := acpCancelledPermissionOutcome()
		if respond := rpcResponder(ctx); respond != nil {
			_ = respond(replyCtx, outcome, nil)
		}
		cancels, rpcToClose, fireGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
		h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, fireGone)
		return outcome, nil
	}
	computeOutcomeLocked := func() map[string]any {
		canceledOrInactive := h.turnCanceled || h.closed || h.retiring || h.activeTurnID != snap.turnID || h.turnGen != snap.turnGen
		toolCallMutated := false
		if !canceledOrInactive {
			cur, exists := h.toolCalls[tcID]
			if hasTracked {
				if !exists || cur.TurnGen != snap.turnGen || cur.RecvSeq != expectedRecvSeq || cur.Invalid || cur.Terminal || cur.Unpreviewable || isTerminalACPToolStatus(cur.Status) {
					toolCallMutated = true
				}
			} else if h.toolCallsOverflow || (exists && cur.TurnGen == snap.turnGen) {
				toolCallMutated = true
			}
		}
		if canceledOrInactive || toolCallMutated {
			return acpCancelledPermissionOutcome()
		}
		return mapACPPermissionOutcome(options, rawByPublic, dec, err)
	}

	var outcome map[string]any
	var respErr error
	if replyHandle := rpcReplyHandleFromCtx(ctx); replyHandle != nil {
		// Step 1: Reserve send capacity BEFORE acquiring h.mu so readLoop can
		// deliver superseding tool_call_update while outCh is full (zero deadlock).
		res, resErr := replyHandle.Reserve(replyCtx)
		if resErr != nil {
			outcome = acpCancelledPermissionOutcome()
			cancels, rpcToClose, fireGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
			h.releaseOutbound()
			h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, fireGone)
			return outcome, nil
		}
		// Step 2: Revalidate turn & exact toolCallId revision AND enqueue reply
		// non-blockingly WHILE STILL HOLDING h.mu!
		h.mu.Lock()
		outcome = computeOutcomeLocked()
		respErr = replyHandle.SendReserved(res, outcome, nil)
		h.mu.Unlock()
	} else {
		h.mu.Lock()
		outcome = computeOutcomeLocked()
		h.mu.Unlock()
		if respond := rpcResponder(ctx); respond != nil {
			respErr = respond(replyCtx, outcome, nil)
		}
	}
	if respErr != nil {
		// Fence retirement (h.retiring/h.closed) and fail the transport
		// synchronously BEFORE releasing h.outboundSem so a second waiting
		// permission handler can never acquire outboundSem and enqueue "selected".
		cancels, rpcToClose, fireGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
		h.releaseOutbound()
		h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, fireGone)
		return outcome, nil
	}
	h.releaseOutbound()
	return outcome, nil
}

// beginReplyEnqueueFailureRetirement synchronously marks the ACP handle
// retiring/closed, claims the unconditional session-wide OnTransportClosed
// callback (never turn-scoped retirement, because the entire child transport is
// being destroyed), and fails the transport closed.
func (h *acpSessionHandle) beginReplyEnqueueFailureRetirement(_ string) ([]context.CancelFunc, *stdioRPCClient, func()) {
	h.mu.Lock()
	wasClosed := h.closed
	h.retiring = true
	h.closed = true
	h.activeTurnID = ""
	h.turnStartedCh = nil
	h.turnCanceled = false
	h.toolNames = make(map[string]string)
	h.toolCalls = make(map[string]acpTrackedToolCall)
	h.toolCallsBytes = 0
	h.toolCallsOverflow = false
	cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
	for k, fn := range h.approvalCancels {
		delete(h.approvalCancels, k)
		cancels = append(cancels, fn)
	}
	var fireGone func()
	if !wasClosed && !h.userClosed && !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		fireGone = h.onTransportGone
	}
	rpcToClose := h.rpc
	h.mu.Unlock()

	if rpcToClose != nil {
		rpcToClose.failTransport(errTransportClosed)
	}
	return cancels, rpcToClose, fireGone
}

// finishReplyEnqueueFailureRetirement cancels pending approvals, closes the
// failed transport, waits for any active prompt worker to finish publishing
// turn.failed (h.turnWG.Wait), and then invokes unconditional OnTransportClosed
// asynchronously so the server-request goroutine can return and unblock
// stdioRPCClient.reqWG without discarding in-flight turn.failed events.
func (h *acpSessionHandle) finishReplyEnqueueFailureRetirement(cancels []context.CancelFunc, rpcToClose *stdioRPCClient, fireGone func()) {
	for _, fn := range cancels {
		fn()
	}
	go func() {
		if rpcToClose != nil {
			closeCtx, cancelClose := context.WithTimeout(context.Background(), defaultShutdownGrace)
			_ = rpcToClose.Close(closeCtx)
			cancelClose()
		}
		h.turnWG.Wait()
		if fireGone != nil {
			fireGone()
		}
	}()
}

func isValidACPPermissionKind(kind string) bool {
	switch kind {
	case "allow_once", "allow_always", "reject_once", "reject_always":
		return true
	default:
		return false
	}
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

// mapACPPermissionOutcome returns the single ACP wire reply that matches the
// bridge's effective decision, translating public option ids back to raw ACP ids.
func mapACPPermissionOutcome(offered []ApprovalOption, rawByPublic map[string]string, dec ApprovalDecision, err error) map[string]any {
	if err != nil || dec.Decision == ApprovalCancel {
		return acpCancelledPermissionOutcome()
	}

	selectRaw := func(opt ApprovalOption) map[string]any {
		if raw, ok := rawByPublic[opt.OptionID]; ok && raw != "" {
			return acpSelectedPermissionOutcome(raw)
		}
		return acpCancelledPermissionOutcome()
	}

	switch dec.Decision {
	case ApprovalApprove:
		if dec.OptionID != "" {
			if opt, ok := findApprovalOption(offered, dec.OptionID); ok && (opt.Kind == "allow_once" || opt.Kind == "allow_always") {
				return selectRaw(opt)
			}
			return acpCancelledPermissionOutcome()
		}
		if opt, ok := firstApprovalOptionByKind(offered, "allow_once"); ok {
			return selectRaw(opt)
		}
		return acpCancelledPermissionOutcome()

	case ApprovalDecline:
		if dec.OptionID != "" {
			if opt, ok := findApprovalOption(offered, dec.OptionID); ok && (opt.Kind == "reject_once" || opt.Kind == "reject_always") {
				return selectRaw(opt)
			}
			return acpCancelledPermissionOutcome()
		}
		// Decline prefers reject_once; escalating to reject_always requires the
		// operator to select that option explicitly.
		if opt, ok := firstApprovalOptionByKind(offered, "reject_once"); ok {
			return selectRaw(opt)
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

func isTerminalACPToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "failed", "cancelled", "canceled", "error":
		return true
	default:
		return false
	}
}

func canonicalizeACPJSON(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return "", err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return "", errors.New("trailing JSON data")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(val); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func isConcreteACPRawInput(canon string) bool {
	switch strings.TrimSpace(canon) {
	case "", "null", "{}", "[]", `""`:
		return false
	default:
		return true
	}
}

func decodeACPToolLocations(raw json.RawMessage) ([]acpToolLocation, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("locations must be an array")
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return nil, err
	}
	if len(elems) > maxACPToolLocations {
		return nil, errors.New("locations exceed maximum count")
	}
	out := make([]acpToolLocation, 0, len(elems))
	for _, elem := range elems {
		fields, err := decodeStrictJSONObjectFields(elem, []string{"path", "line"})
		if err != nil {
			return nil, err
		}
		pathRaw, hasPath := fields["path"]
		if !hasPath {
			return nil, errors.New("location missing path")
		}
		pathVal, err := decodeStrictJSONString(pathRaw)
		if err != nil || strings.TrimSpace(pathVal) == "" {
			return nil, errors.New("location has empty path")
		}
		loc := acpToolLocation{Path: pathVal}
		if lineRaw, hasLine := fields["line"]; hasLine && hasNonNullJSON(lineRaw) {
			var num json.Number
			dec := json.NewDecoder(bytes.NewReader(lineRaw))
			dec.UseNumber()
			if err := dec.Decode(&num); err != nil {
				return nil, errors.New("location has invalid line")
			}
			n, err := num.Int64()
			if err != nil || n < 0 || n > int64(^uint(0)>>1) {
				return nil, errors.New("location line must be a non-negative integer")
			}
			loc.Line = int(n)
			loc.HasLine = true
		}
		out = append(out, loc)
	}
	return out, nil
}

func equalACPToolLocations(a, b []acpToolLocation) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func extractACPToolUpdateMeta(updateRaw json.RawMessage) (sessionUpdate, toolCallID string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(updateRaw, &fields); err != nil {
		return "", ""
	}
	if rawUpd, ok := fields["sessionUpdate"]; ok {
		if s, err := decodeStrictJSONString(rawUpd); err == nil {
			sessionUpdate = s
		}
	}
	if rawID, ok := fields["toolCallId"]; ok {
		if s, err := decodeStrictJSONString(rawID); err == nil {
			toolCallID = s
		}
	}
	return sessionUpdate, toolCallID
}

func acpToolCallRetainedBytes(rec acpTrackedToolCall) int {
	if rec.Terminal || rec.Unpreviewable || rec.Invalid {
		return len(rec.ToolCallID)
	}
	n := len(rec.ToolCallID) + len(rec.Title) + len(rec.Kind) + len(rec.RawInput) + len(rec.Content) + len(rec.Status)
	for _, loc := range rec.Locations {
		n += len(loc.Path) + 8
	}
	return n
}

func collapseACPToTombstone(rec acpTrackedToolCall, terminal bool) acpTrackedToolCall {
	return acpTrackedToolCall{
		TurnGen:       rec.TurnGen,
		ToolCallID:    rec.ToolCallID,
		RecvSeq:       rec.RecvSeq,
		Terminal:      terminal,
		Unpreviewable: !terminal,
		RetainedBytes: len(rec.ToolCallID),
	}
}

func (h *acpSessionHandle) trackToolCallUpdate(turnGen, recvSeq uint64, sessionUpdate, fallbackID string, updateRaw json.RawMessage) {
	fields, err := decodeStrictJSONObjectFields(updateRaw, []string{"sessionUpdate", "toolCallId", "title", "kind", "rawInput", "locations", "content", "status"})
	if err != nil {
		if strings.TrimSpace(fallbackID) != "" {
			h.storeTrackedToolCall(turnGen, sessionUpdate, acpTrackedToolCall{
				TurnGen:       turnGen,
				ToolCallID:    fallbackID,
				Unpreviewable: true,
				Invalid:       true,
				RecvSeq:       recvSeq,
			})
		}
		return
	}
	tcIDRaw, hasID := fields["toolCallId"]
	if !hasID {
		return
	}
	tcID, err := decodeStrictJSONString(tcIDRaw)
	if err != nil || strings.TrimSpace(tcID) == "" {
		return
	}
	rec := acpTrackedToolCall{
		TurnGen:    turnGen,
		ToolCallID: tcID,
		RecvSeq:    recvSeq,
	}
	if rawStatus, ok := fields["status"]; ok && hasNonNullJSON(rawStatus) {
		if s, sErr := decodeStrictJSONString(rawStatus); sErr != nil {
			rec.Invalid = true
		} else {
			rec.Status = strings.ToLower(strings.TrimSpace(s))
			if isTerminalACPToolStatus(rec.Status) {
				// Terminal tombstones drop all variable payload bytes immediately.
				h.storeTrackedToolCall(turnGen, sessionUpdate, collapseACPToTombstone(rec, true))
				return
			}
		}
	}
	if rawTitle, ok := fields["title"]; ok && hasNonNullJSON(rawTitle) {
		if s, sErr := decodeStrictJSONString(rawTitle); sErr != nil {
			rec.Invalid = true
		} else if len(s) > maxACPPermissionTitleBytes {
			rec.Unpreviewable = true
		} else {
			rec.Title = s
			rec.HasTitle = true
		}
	}
	if rawKind, ok := fields["kind"]; ok && hasNonNullJSON(rawKind) {
		if s, sErr := decodeStrictJSONString(rawKind); sErr != nil {
			rec.Invalid = true
		} else if len(s) > maxACPPermissionTitleBytes {
			rec.Unpreviewable = true
		} else {
			rec.Kind = s
			rec.HasKind = true
		}
	}
	if rawInput, ok := fields["rawInput"]; ok && hasNonNullJSON(rawInput) {
		if len(bytes.TrimSpace(rawInput)) > maxACPTrackedEntryBytes {
			rec.Unpreviewable = true
		} else if canon, cErr := canonicalizeACPJSON(rawInput); cErr != nil {
			rec.Invalid = true
		} else if len(canon) > maxACPTrackedEntryBytes {
			rec.Unpreviewable = true
		} else {
			rec.RawInput = canon
			rec.HasRawInput = true
		}
	}
	if rawLocs, ok := fields["locations"]; ok && hasNonNullJSON(rawLocs) {
		if len(bytes.TrimSpace(rawLocs)) > maxACPTrackedEntryBytes {
			rec.Unpreviewable = true
		} else if locs, lErr := decodeACPToolLocations(rawLocs); lErr != nil {
			rec.Invalid = true
		} else {
			rec.Locations = locs
			rec.HasLocations = true
		}
	}
	if rawContent, ok := fields["content"]; ok && hasNonNullJSON(rawContent) {
		trimmed := bytes.TrimSpace(rawContent)
		if len(trimmed) > maxACPTrackedEntryBytes {
			rec.Unpreviewable = true
		} else if len(trimmed) == 0 || trimmed[0] != '[' {
			rec.Invalid = true
		} else {
			var elems []json.RawMessage
			if err := json.Unmarshal(trimmed, &elems); err != nil {
				rec.Invalid = true
			} else {
				rec.Content = decodeACPToolCallContent(rawContent)
				rec.HasContent = true
			}
		}
	}
	if rec.Invalid || rec.Unpreviewable || acpToolCallRetainedBytes(rec) > maxACPTrackedEntryBytes {
		rec = collapseACPToTombstone(rec, false)
	} else {
		rec.RetainedBytes = acpToolCallRetainedBytes(rec)
	}
	h.storeTrackedToolCall(turnGen, sessionUpdate, rec)
}

func (h *acpSessionHandle) storeTrackedToolCall(turnGen uint64, sessionUpdate string, rec acpTrackedToolCall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.retiring || h.turnGen != turnGen {
		return
	}
	if h.toolCalls == nil {
		h.toolCalls = make(map[string]acpTrackedToolCall)
	}
	if cur, exists := h.toolCalls[rec.ToolCallID]; exists && cur.TurnGen == turnGen {
		var next acpTrackedToolCall
		if sessionUpdate == "tool_call_update" {
			if cur.Terminal || rec.Terminal {
				next = collapseACPToTombstone(rec, true)
			} else if cur.Invalid || cur.Unpreviewable || rec.Invalid || rec.Unpreviewable {
				next = collapseACPToTombstone(rec, false)
			} else {
				next = cur
				if rec.HasTitle {
					next.Title = rec.Title
					next.HasTitle = true
				}
				if rec.HasKind {
					next.Kind = rec.Kind
					next.HasKind = true
				}
				if rec.HasRawInput {
					next.RawInput = rec.RawInput
					next.HasRawInput = true
				}
				if rec.HasLocations {
					next.Locations = rec.Locations
					next.HasLocations = true
				}
				if rec.HasContent {
					next.Content = rec.Content
					next.HasContent = true
				}
				if rec.Status != "" {
					next.Status = rec.Status
				}
				next.RecvSeq = rec.RecvSeq
				if b := acpToolCallRetainedBytes(next); b > maxACPTrackedEntryBytes {
					next = collapseACPToTombstone(next, false)
				} else {
					next.RetainedBytes = b
				}
			}
		} else {
			next = rec
			next.RetainedBytes = acpToolCallRetainedBytes(next)
		}

		delta := next.RetainedBytes - cur.RetainedBytes
		if next.Terminal || next.Unpreviewable || next.Invalid || h.toolCallsBytes+delta <= maxACPTrackedBytesPerTurn {
			h.toolCallsBytes += delta
			h.toolCalls[rec.ToolCallID] = next
		} else {
			tomb := collapseACPToTombstone(next, false)
			h.toolCallsBytes += tomb.RetainedBytes - cur.RetainedBytes
			h.toolCalls[rec.ToolCallID] = tomb
			h.toolCallsOverflow = true
		}
		return
	}

	// Never retain oversized keys or exceed strict count/byte caps: enforce a
	// sticky fail-closed per-turn overflow flag without evicting existing records.
	if len(rec.ToolCallID) > maxACPTrackedEntryBytes {
		h.toolCallsOverflow = true
		return
	}
	rec.RetainedBytes = acpToolCallRetainedBytes(rec)
	if len(h.toolCalls) >= maxACPTrackedTools || h.toolCallsBytes+rec.RetainedBytes > maxACPTrackedBytesPerTurn {
		h.toolCallsOverflow = true
		return
	}
	h.toolCallsBytes += rec.RetainedBytes
	h.toolCalls[rec.ToolCallID] = rec
}

func (h *acpSessionHandle) resolveACPPermissionDetails(
	tcID string,
	reqTitle string, reqHasTitle bool,
	reqKind string, reqHasKind bool,
	reqRawInput string, reqHasInput bool,
	reqLocations []acpToolLocation, reqHasLocs bool,
	reqContent string, reqHasContent bool,
	tracked acpTrackedToolCall, hasTracked bool,
) (string, string, bool) {
	reqHasConcreteTitle := reqHasTitle && strings.TrimSpace(reqTitle) != ""
	trackedHasConcreteTitle := hasTracked && tracked.HasTitle && strings.TrimSpace(tracked.Title) != ""
	// Reject conflicting titles fail-closed immediately (never display two
	// contradictory titles and offer an Allow button).
	if reqHasConcreteTitle && trackedHasConcreteTitle && reqTitle != tracked.Title {
		return "", "", false
	}
	var effTitle string
	if reqHasConcreteTitle {
		effTitle = reqTitle
	} else if trackedHasConcreteTitle {
		effTitle = tracked.Title
	}

	reqHasConcreteKind := reqHasKind && strings.TrimSpace(reqKind) != ""
	trackedHasConcreteKind := hasTracked && tracked.HasKind && strings.TrimSpace(tracked.Kind) != ""
	if reqHasConcreteKind && trackedHasConcreteKind && reqKind != tracked.Kind {
		return "", "", false
	}
	var effKind string
	if reqHasConcreteKind {
		effKind = reqKind
	} else if trackedHasConcreteKind {
		effKind = tracked.Kind
	}

	reqConcreteInput := reqHasInput && isConcreteACPRawInput(reqRawInput)
	trackedConcreteInput := hasTracked && tracked.HasRawInput && isConcreteACPRawInput(tracked.RawInput)
	if trackedConcreteInput && reqHasInput && reqRawInput != tracked.RawInput {
		return "", "", false
	}
	var effRawInput string
	if reqConcreteInput {
		effRawInput = reqRawInput
	} else if trackedConcreteInput {
		effRawInput = tracked.RawInput
	}

	reqConcreteLocs := reqHasLocs && len(reqLocations) > 0
	trackedConcreteLocs := hasTracked && tracked.HasLocations && len(tracked.Locations) > 0
	if trackedConcreteLocs && reqHasLocs && !equalACPToolLocations(reqLocations, tracked.Locations) {
		return "", "", false
	}
	var effLocations []acpToolLocation
	if reqConcreteLocs {
		effLocations = reqLocations
	} else if trackedConcreteLocs {
		effLocations = tracked.Locations
	}

	reqConcreteContent := reqHasContent && strings.TrimSpace(reqContent) != ""
	trackedConcreteContent := hasTracked && tracked.HasContent && strings.TrimSpace(tracked.Content) != ""
	if trackedConcreteContent && reqHasContent && reqContent != tracked.Content {
		return "", "", false
	}
	var effContent string
	if reqConcreteContent {
		effContent = reqContent
	} else if trackedConcreteContent {
		effContent = tracked.Content
	}

	// Require concrete, displayable operation details BEYOND a bare title:
	// at least one of rawInput, locations, or content MUST be non-empty.
	if effRawInput == "" && len(effLocations) == 0 && effContent == "" {
		return "", "", false
	}

	// Fail closed if redaction would obscure any critical operation identity field.
	if effTitle != "" && h.redactor.scrubString(effTitle) != effTitle {
		return "", "", false
	}
	if effKind != "" && h.redactor.scrubString(effKind) != effKind {
		return "", "", false
	}
	if effRawInput != "" && h.redactor.scrubString(effRawInput) != effRawInput {
		return "", "", false
	}
	if effContent != "" && h.redactor.scrubString(effContent) != effContent {
		return "", "", false
	}
	for _, loc := range effLocations {
		if h.redactor.scrubString(loc.Path) != loc.Path {
			return "", "", false
		}
	}

	var title string
	switch {
	case effTitle != "":
		title = formatExactCommandText(effTitle)
	case effKind != "":
		title = formatExactCommandText(effKind)
	case len(effLocations) > 0:
		title = "Tool access: " + formatExactFilePath(effLocations[0].Path)
	default:
		if h.redactor.scrubString(tcID) != tcID {
			return "", "", false
		}
		title = "Tool call " + formatExactCommandText(tcID)
	}
	if len(title) > maxACPPermissionTitleBytes {
		return "", "", false
	}

	var detailLines []string
	if effKind != "" {
		detailLines = append(detailLines, "Kind: "+formatExactCommandText(effKind))
	}
	if len(effLocations) > 0 {
		var locBuf strings.Builder
		locBuf.WriteString("Locations:")
		for _, loc := range effLocations {
			locBuf.WriteString("\n  - ")
			locBuf.WriteString(formatExactFilePath(loc.Path))
			if loc.HasLine {
				fmt.Fprintf(&locBuf, ":%d", loc.Line)
			}
		}
		detailLines = append(detailLines, locBuf.String())
	}
	if effRawInput != "" {
		detailLines = append(detailLines, "Input: "+formatExactCommandText(effRawInput))
	}
	if effContent != "" {
		detailLines = append(detailLines, "Content: "+formatExactCommandText(effContent))
	}
	detail := strings.Join(detailLines, "\n")
	if len(detail) > maxACPPermissionDetailBytes {
		return "", "", false
	}
	return title, detail, true
}
