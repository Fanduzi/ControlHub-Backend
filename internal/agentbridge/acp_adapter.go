package agentbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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
		toolNames:             make(map[[32]byte]string),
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
	handle.mu.Lock()
	handle.rpc = rpc
	handle.mu.Unlock()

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
	var rawInitResp json.RawMessage
	if err := rpc.Call(initCtx, "initialize", initParams, &rawInitResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("acp initialize handshake failed")
	}
	protoVer, err := decodeACPInitProtocolVersion(rawInitResp)
	if err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("acp initialize handshake failed")
	}
	if protoVer != acpProtocolVersion {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, fmt.Errorf("unsupported ACP protocolVersion %d (expected %d)", protoVer, acpProtocolVersion)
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
	var rawSessResp json.RawMessage
	if err := rpc.Call(initCtx, "session/new", newSessParams, &rawSessResp); err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("acp session/new failed")
	}
	acpSessID, err := decodeACPNewSessionID(rawSessResp)
	if err != nil {
		sessionCancel()
		_ = rpc.Close(context.Background())
		return nil, errors.New("acp session/new returned invalid or empty sessionId")
	}

	handle.mu.Lock()
	handle.acpSessionID = acpSessID
	handle.mu.Unlock()

	return handle, nil
}

func decodeACPInitProtocolVersion(raw json.RawMessage) (int, error) {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"protocolVersion"})
	if err != nil {
		return 0, err
	}
	pvRaw, hasPV := fields["protocolVersion"]
	if !hasPV {
		return 0, errors.New("missing protocolVersion")
	}
	return decodeStrictJSONInt(pvRaw)
}

func decodeACPNewSessionID(raw json.RawMessage) (string, error) {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"sessionId"})
	if err != nil {
		return "", err
	}
	sidRaw, hasSID := fields["sessionId"]
	if !hasSID {
		return "", errors.New("missing sessionId")
	}
	sid, err := decodeStrictJSONString(sidRaw)
	if err != nil || strings.TrimSpace(sid) == "" {
		return "", errors.New("invalid or empty sessionId")
	}
	return sid, nil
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
	maxACPTrackedTools                    = 256
	maxACPTrackedBytesPerTurn             = 256 * 1024
	maxACPTrackedEntryBytes               = 4096
	maxACPToolNames                       = 256
	maxACPToolLocations                   = 64
	maxACPApprovalContentElems            = 64
	maxACPPermissionTitleBytes            = 512
	maxACPPermissionDetailBytes           = 3072
	maxACPPermissionOptions               = 64
	maxACPPermissionOptionIDBytes         = 4096
	maxACPPermissionOptionNameBytes       = 4096
	maxACPPermissionOptionsTotalNameBytes = 32 * 1024
)

type acpToolLocation struct {
	Path    string
	Line    uint32
	HasLine bool
}

type acpApprovalContent struct {
	Fingerprint [32]byte
	Preview     string
	HasConcrete bool
	Complete    bool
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
	Content       acpApprovalContent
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
	emitter       orderedEventEmitter

	// outboundSem serializes ACP permission-reply enqueue against session/cancel
	// enqueue + h.turnCanceled mutation using a context-cancellable 1-buffered
	// semaphore so a stalled permission reply on a saturated outCh can never
	// hold CancelTurn past its caller deadline.
	// Lock hierarchy: outboundSem is ALWAYS acquired before mu (never mu -> outboundSem).
	outboundSemOnce sync.Once
	outboundSem     chan struct{}

	mu                           sync.Mutex
	closed                       bool
	exiting                      bool
	retiring                     bool
	userClosed                   bool
	acpSessionID                 string
	turnCount                    int
	turnGen                      uint64
	turnStarting                 bool
	startingTurnID               string
	activeTurnID                 string
	turnStartedCh                chan struct{}
	turnCanceled                 bool
	nextApprovalKey              uint64
	approvalCancels              map[uint64]context.CancelFunc
	toolNames                    map[[32]byte]string
	toolCalls                    map[string]acpTrackedToolCall
	toolCallsBytes               int
	toolCallsOverflow            bool
	toolCallsCompletionCorrupted bool
	admittedTools                map[[32]byte]bool
	streams                      *streamRedactor
	onTransportGone              func()
	onTurnRetire                 func(publicTurnID, reason string)
	pendingTurnRetireID          string
	pendingTurnRetireWhy         string
	transportClosedReady         bool
	transportGoneFired           bool
	terminalEmitDone             []chan struct{}
	beforePromptClose            func()       // Optional test hook invoked right before synchronous rpcToClose.Close.
	beforePromptErrClassify      func()       // Optional test hook invoked right before atomic prompt-error userClosed check+detach.
	beforePromptCompleteClassify func()       // Optional test hook invoked right before atomic prompt-completion classify+detach.
	beforeTurnStartedEmit        func()       // Optional test hook invoked right before Emit(EventTurnStarted).
	afterPromptEnqueue           func()       // Optional test hook invoked right after session/prompt startCall succeeds before worker commit.
	beforeOuterUpdateDecode      func()       // Optional test hook invoked after capturing active turnGen before decoding outer session/update routing.
	onNotificationEntered        func(string) // Optional test hook invoked after handleNotification snapshots active turn before awaiting startedCh.
	onExitEntered                func()       // Optional test hook invoked in handleProcessExit right before turnWG.Wait.
	beforeApprovalReply          func()       // Optional test hook invoked after RequestApproval returns before acquiring outboundSem for reply.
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
// Immediate delivery on late registration happens ONLY after
// transportClosedReady is set (strictly AFTER EventTurnFailed emission /
// turnWG completion), so late registration can never fire ahead of turn.failed.
func (h *acpSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onTransportGone = fn
	fire := h.transportClosedReady && !h.userClosed && !h.transportGoneFired && fn != nil
	if fire {
		h.transportGoneFired = true
	}
	h.mu.Unlock()
	if fire {
		go fn()
	}
}

func (h *acpSessionHandle) markTransportClosedReadyAndFire() {
	h.mu.Lock()
	h.transportClosedReady = true
	var fn func()
	if !h.userClosed && !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		fn = h.onTransportGone
	}
	h.mu.Unlock()
	if fn != nil {
		go fn()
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
	wgOwned := false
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
				h.resetTurnTrackingLocked()
			}
			h.mu.Unlock()
			closeStarted()
			if wgOwned {
				wgOwned = false
				h.turnWG.Done()
			}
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

	// Publish activeTurnID, turnGen, unclosed turnStartedCh, AND register on
	// turnWG under h.mu BEFORE calling rpc.startCall("session/prompt") so an
	// immediate child exit right after session/prompt enqueue waits for StartTurn
	// to publish EventTurnFailed before handleProcessExit fires OnTransportClosed.
	h.mu.Lock()
	if h.closed || h.retiring || h.exiting {
		h.turnStarting = false
		h.startingTurnID = ""
		h.mu.Unlock()
		h.releaseOutbound()
		return "", ErrSessionClosed
	}
	rpc := h.rpc
	h.turnGen++
	thisGen = h.turnGen
	h.activeTurnID = turnID
	h.turnStartedCh = startedCh
	h.turnCanceled = false
	h.resetTurnTrackingLocked()
	h.turnWG.Add(1)
	wgOwned = true
	h.mu.Unlock()

	// Commit h.turnCount strictly AFTER enqueue succeeds so a pre-dispatch cancel
	// preserves first-turn developer instructions and initial context.
	_, resCh, err := rpc.startCall(callCtx, "session/prompt", map[string]any{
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
			h.resetTurnTrackingLocked()
		}
		h.mu.Unlock()
		closeStarted()
		h.releaseOutbound()
		if wgOwned {
			wgOwned = false
			h.turnWG.Done()
		}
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

	if hook := h.afterPromptEnqueue; hook != nil {
		hook()
	}

	h.mu.Lock()
	h.turnStarting = false
	h.startingTurnID = ""
	if h.closed || h.retiring || h.exiting {
		isUserClosed := h.userClosed
		if !isUserClosed {
			h.flushStreamsLocked(turnID)
		}
		cancels := h.clearActiveTurnLocked(turnID, thisGen)
		if !isUserClosed {
			failDone := make(chan struct{})
			h.terminalEmitDone = append(h.terminalEmitDone, failDone)
			h.emitter.EnqueueCritical(func() {
				defer h.finishTerminalEmit(failDone)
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
						Message: "acp agent subprocess exited unexpectedly",
					}),
				})
			})
		}
		h.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		closeStarted()
		h.releaseOutbound()
		// Release h.turnWG and return immediately WITHOUT blocking on emitter
		// drain so a terminal Emit callback synchronously calling StartTurn on
		// a dying transport never deadlocks on h.emitter. failDone is already
		// registered in h.terminalEmitDone so handleProcessExit waits for
		// EventTurnFailed before firing OnTransportClosed.
		if wgOwned {
			wgOwned = false
			h.turnWG.Done()
		}
		if !isUserClosed {
			return "", errSessionRetired
		}
		return "", ErrSessionClosed
	}
	h.turnCount++
	wgOwned = false // Ownership of turnWG count transfers directly to prompt worker below.
	turnCommitted = true
	h.mu.Unlock()
	h.releaseOutbound()

	// Launch the prompt worker BEFORE emitting EventTurnStarted, gated on
	// startedCh / sessionCtx.Done(), so if a direct caller synchronously calls
	// handle.Close() inside Emit(EventTurnStarted), sessionCtx cancels, this
	// worker exits cleanly releasing turnWG, and Close() never deadlocks.
	go func(myGen uint64) {
		wgReleased := false
		releaseTurnWG := func() {
			if !wgReleased {
				wgReleased = true
				h.turnWG.Done()
			}
		}
		defer releaseTurnWG()
		defer func() {
			for _, fn := range h.clearActiveTurn(turnID, myGen) {
				fn()
			}
		}()

		select {
		case <-startedCh:
		default:
			select {
			case <-startedCh:
			case <-h.sessionCtx.Done():
				return
			}
		}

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

			// Sample h.userClosed AND detach active turn atomically inside ONE
			// h.mu critical section (matching the success path) so a racing
			// explicit Close() can never deliver a late EventTurnFailed to direct
			// adapter callers.
			if hook := h.beforePromptErrClassify; hook != nil {
				hook()
			}
			failEvent := BridgeEvent{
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
			}
			notifyGone := false
			var rpcToClose *stdioRPCClient
			var emitDone chan struct{}
			var qDone chan struct{}
			if !isDefinitiveRPCRejection {
				h.mu.Lock()
				if h.userClosed {
					cancels := h.clearActiveTurnLocked(turnID, myGen)
					h.mu.Unlock()
					for _, fn := range cancels {
						fn()
					}
					return
				}
				wasClosed := h.closed
				h.retiring = true
				h.closed = true
				h.flushStreamsLocked(turnID)
				cancels := h.clearActiveTurnLocked(turnID, myGen)
				for k, fn := range h.approvalCancels {
					delete(h.approvalCancels, k)
					cancels = append(cancels, fn)
				}
				notifyGone = !wasClosed
				rpcToClose = h.rpc
				emitDone = make(chan struct{})
				h.terminalEmitDone = append(h.terminalEmitDone, emitDone)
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
				releaseTurnWG()
				qDone = h.emitter.EnqueueCritical(func() {
					defer h.finishTerminalEmit(emitDone)
					h.callbacks.Emit(failEvent)
				})
				<-qDone
				if notifyGone {
					h.markTransportClosedReadyAndFire()
				}
				return
			}

			// Definitive RPC rejection leaves the session healthy: sample
			// h.userClosed, clear activeTurnID, AND enqueue EventTurnFailed
			// atomically inside ONE h.mu lock so a concurrent direct StartTurn
			// grabbing the newly released slot can NEVER enqueue successor
			// turn.started ahead of this turn.failed event!
			h.mu.Lock()
			isUserClosed = h.userClosed
			if !isUserClosed {
				h.flushStreamsLocked(turnID)
			}
			cancels := h.clearActiveTurnLocked(turnID, myGen)
			if !isUserClosed {
				emitDone = make(chan struct{})
				h.terminalEmitDone = append(h.terminalEmitDone, emitDone)
				qDone = h.emitter.EnqueueCritical(func() {
					defer h.finishTerminalEmit(emitDone)
					h.callbacks.Emit(failEvent)
				})
			}
			h.mu.Unlock()
			for _, fn := range cancels {
				fn()
			}
			if isUserClosed {
				return
			}
			// Release turnWG BEFORE waiting on qDone so a direct caller invoking
			// handle.Close() inside Emit never self-deadlocks.
			releaseTurnWG()
			<-qDone
			return
		}

		// Classify turn.completed vs turn.failed, detach activeTurnID/turnGen,
		// AND enqueue the terminal emit atomically inside ONE h.mu critical
		// section so neither reply-enqueue retirement nor a concurrent direct
		// StartTurn can slip in ahead of this turn's terminal event!
		if hook := h.beforePromptCompleteClassify; hook != nil {
			hook()
		}
		var qDone chan struct{}
		h.mu.Lock()
		isUserClosed = h.userClosed
		retiringOrClosed := h.retiring || h.closed
		if !isUserClosed {
			h.flushStreamsLocked(turnID)
		}
		cancels := h.clearActiveTurnLocked(turnID, myGen)
		if !isUserClosed {
			var terminalEvent BridgeEvent
			if retiringOrClosed {
				terminalEvent = BridgeEvent{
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
				}
			} else {
				terminalEvent = BridgeEvent{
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
				}
			}
			emitDone := make(chan struct{})
			h.terminalEmitDone = append(h.terminalEmitDone, emitDone)
			qDone = h.emitter.EnqueueCritical(func() {
				defer h.finishTerminalEmit(emitDone)
				h.callbacks.Emit(terminalEvent)
			})
		}
		h.mu.Unlock()
		for _, fn := range cancels {
			fn()
		}
		if isUserClosed {
			return
		}
		releaseTurnWG()
		<-qDone
	}(thisGen)

	if hook := h.beforeTurnStartedEmit; hook != nil {
		hook()
	}
	// Enqueue EventTurnStarted + closeStarted onto the handle's single FIFO
	// emitter without blocking StartTurn so:
	//   - turn.started is strictly ordered after any prior turn's terminal event
	//     and strictly precedes inbound session/update, permission requests, and
	//     prompt completion (all gated on startedCh), AND
	//   - synchronously calling StartTurn from inside a prior turn's terminal Emit
	//     callback never deadlocks on the single emitter goroutine.
	h.emitter.EnqueueCritical(func() {
		defer closeStarted()
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    turnID,
			Type:      EventTurnStarted,
			Payload: mustMarshalPayload(struct {
				TurnID string `json:"turnId"`
			}{TurnID: turnID}),
		})
	})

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
	rpc := h.rpc
	// Release h.mu BEFORE calling rpc.Notify so a stalled outbound queue send
	// never holds h.mu and blocks concurrent CancelTurn fast-path checks or
	// inbound stdout handlers. h.outboundSem remains held to serialize wire order.
	h.mu.Unlock()

	var notifyErr error
	if acpSessID != "" {
		// ACP v1 session/cancel is a JSON-RPC notification (no id).
		// Enqueue BEFORE flipping h.turnCanceled or canceling approvals so a
		// definite pre-enqueue context cancel/deadline preserves active turn state.
		notifyErr = rpc.Notify(sendCtx, "session/cancel", map[string]any{"sessionId": acpSessID})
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
	// Mark userClosed/closed under h.mu BEFORE cancelling sessionCtx so a
	// waking prompt worker can NEVER observe userClosed==false and emit a
	// spurious EventTurnFailed. (h.mu is never held across blocking outbound
	// sends, so acquiring h.mu here cannot deadlock with StartTurn.)
	h.mu.Lock()
	h.closed = true
	h.userClosed = true
	h.activeTurnID = ""
	h.turnStartedCh = nil
	h.resetTurnTrackingLocked()
	rpc := h.rpc
	h.mu.Unlock()

	h.sessionCancel()
	h.cancelPendingApprovals()

	var err error
	if rpc != nil {
		err = rpc.Close(ctx)
	}
	h.turnWG.Wait()
	return err
}

func (h *acpSessionHandle) resetTurnTrackingLocked() {
	h.toolNames = make(map[[32]byte]string)
	h.toolCalls = make(map[string]acpTrackedToolCall)
	h.toolCallsBytes = 0
	h.toolCallsOverflow = false
	h.toolCallsCompletionCorrupted = false
	h.admittedTools = nil
	h.streams = nil
}

func (h *acpSessionHandle) clearActiveTurnLocked(turnID string, turnGen uint64) []context.CancelFunc {
	var cancels []context.CancelFunc
	if h.activeTurnID == turnID && h.turnGen == turnGen {
		h.activeTurnID = ""
		h.turnStartedCh = nil
		h.turnCanceled = false
		h.resetTurnTrackingLocked()
		if len(h.approvalCancels) > 0 {
			cancels = make([]context.CancelFunc, 0, len(h.approvalCancels))
			for k, fn := range h.approvalCancels {
				delete(h.approvalCancels, k)
				cancels = append(cancels, fn)
			}
		}
	}
	return cancels
}

func (h *acpSessionHandle) clearActiveTurn(turnID string, turnGen uint64) []context.CancelFunc {
	h.mu.Lock()
	cancels := h.clearActiveTurnLocked(turnID, turnGen)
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

func (h *acpSessionHandle) finishTerminalEmit(emitDone chan struct{}) {
	if emitDone == nil {
		return
	}
	h.mu.Lock()
	for i, ch := range h.terminalEmitDone {
		if ch == emitDone {
			h.terminalEmitDone = append(h.terminalEmitDone[:i], h.terminalEmitDone[i+1:]...)
			break
		}
	}
	h.mu.Unlock()
	close(emitDone)
}

func (h *acpSessionHandle) emitStreaming(ev BridgeEvent) {
	h.emitter.EnqueueStreaming(bridgeEventSize(ev), func() {
		h.callbacks.Emit(ev)
	})
}

func (h *acpSessionHandle) emitCritical(ev BridgeEvent) {
	h.emitter.EnqueueCritical(func() {
		h.callbacks.Emit(ev)
	})
}

func (h *acpSessionHandle) redactStreamDeltaLocked(streamKind, delta string) string {
	if delta == "" {
		return ""
	}
	if h.streams == nil {
		h.streams = newStreamRedactor(h.redactor)
	}
	return h.streams.Delta(streamKind, delta)
}

func (h *acpSessionHandle) flushStreamsLocked(turnID string) {
	if h.streams == nil {
		return
	}
	for _, key := range []string{"reasoning_thought", "reasoning_plan"} {
		if tail := h.streams.Flush(key); tail != "" && turnID != "" {
			h.emitCritical(BridgeEvent{
				SessionID:    h.sessionID,
				TurnID:       turnID,
				Type:         EventReasoningDelta,
				StreamSource: key,
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: tail}),
			})
		}
	}
	if tail := h.streams.Flush("message"); tail != "" && turnID != "" {
		h.emitCritical(BridgeEvent{
			SessionID:    h.sessionID,
			TurnID:       turnID,
			Type:         EventMessageDelta,
			StreamSource: "message",
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: tail}),
		})
	}
	h.streams = nil
}

func (h *acpSessionHandle) waitPriorEmits(ctx context.Context) bool {
	ch := h.emitter.LastDone()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *acpSessionHandle) waitTerminalEmits() {
	for {
		h.mu.Lock()
		if len(h.terminalEmitDone) == 0 {
			h.mu.Unlock()
			break
		}
		ch := h.terminalEmitDone[0]
		h.mu.Unlock()
		<-ch
	}
	h.emitter.WaitDrained()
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
	h.waitTerminalEmits()

	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.markTransportClosedReadyAndFire()
}

// decodeStrictACPTextContentBlock strictly decodes an ACP v1 TextContent block
// ({ "type": "text", "text": "..." }) with exact-case duplicate-free keys and
// strict UTF-8 / surrogate validation.
func decodeStrictACPTextContentBlock(raw json.RawMessage) (string, error) {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"type", "text"})
	if err != nil {
		return "", err
	}
	typeRaw, hasType := fields["type"]
	textRaw, hasText := fields["text"]
	if !hasType || !hasText {
		return "", errors.New("text content block missing type or text")
	}
	blockType, err := decodeStrictJSONString(typeRaw)
	if err != nil || blockType != "text" {
		return "", errors.New("text content block must have type \"text\"")
	}
	text, err := decodeStrictJSONString(textRaw)
	if err != nil {
		return "", err
	}
	return text, nil
}

// decodeACPTextContentBlock strictly decodes an ACP v1 TextContent block
// ({ "type": "text", "text": "..." }) with exact-case duplicate-free keys
// and without recursive wrapper guessing.
func decodeACPTextContentBlock(raw json.RawMessage) string {
	text, err := decodeStrictACPTextContentBlock(raw)
	if err != nil {
		return ""
	}
	return text
}

// decodeACPToolCallContent strictly decodes ACP v1 ToolCallContent[] arrays
// for short telemetry summaries, decoding each tagged union element
// independently ("content", "diff", "terminal") with exact-case duplicate-free
// keys while rejecting invalid UTF-8 / unpaired surrogates and bare {text}
// or direct {type:"text"} entries.
func decodeACPToolCallContent(raw json.RawMessage) string {
	if err := validateStrictJSONUTF8(raw); err != nil {
		return ""
	}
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

func writeACPHashField(h interface{ Write([]byte) (int, error) }, s string) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(s))
}

func writeACPHashBool(h interface{ Write([]byte) (int, error) }, b bool) {
	if b {
		_, _ = h.Write([]byte{1})
		return
	}
	_, _ = h.Write([]byte{0})
}

// decodeACPApprovalContent losslessly fingerprints and renders ACP v1
// ToolCallContent[] arrays for permission approvals. Unlike telemetry
// summaries, approval content fails closed on any malformed/unsupported entry,
// redaction alteration, empty/path-only diff lacking concrete oldText/newText,
// or preview exceeding maxACPPermissionDetailBytes.
func decodeACPApprovalContent(raw json.RawMessage, redactor secretRedactor) (acpApprovalContent, error) {
	if err := validateStrictJSONUTF8(raw); err != nil {
		return acpApprovalContent{}, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return acpApprovalContent{}, errors.New("approval content must be a JSON array")
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return acpApprovalContent{}, err
	}
	if len(rawItems) == 0 {
		return acpApprovalContent{Complete: true}, nil
	}
	if len(rawItems) > maxACPApprovalContentElems {
		return acpApprovalContent{}, errors.New("approval content exceeds maximum entry count")
	}

	hasher := sha256.New()
	var countBuf [8]byte
	binary.BigEndian.PutUint64(countBuf[:], uint64(len(rawItems)))
	_, _ = hasher.Write(countBuf[:])

	previews := make([]string, 0, len(rawItems))
	for _, elem := range rawItems {
		fields, err := decodeStrictJSONObjectFields(elem, []string{"type", "content", "path", "newText", "oldText", "terminalId"})
		if err != nil {
			return acpApprovalContent{}, err
		}
		typeRaw, hasType := fields["type"]
		if !hasType {
			return acpApprovalContent{}, errors.New("approval content entry missing type")
		}
		discType, err := decodeStrictJSONString(typeRaw)
		if err != nil {
			return acpApprovalContent{}, err
		}
		switch discType {
		case "diff":
			pathRaw, hasPath := fields["path"]
			newTextRaw, hasNewText := fields["newText"]
			if !hasPath || !hasNewText {
				return acpApprovalContent{}, errors.New("approval diff entry missing path or newText")
			}
			pathVal, err := decodeStrictJSONString(pathRaw)
			if err != nil || !isValidACPDiffPath(pathVal) {
				return acpApprovalContent{}, errors.New("approval diff entry has invalid path")
			}
			newText, err := decodeStrictJSONString(newTextRaw)
			if err != nil {
				return acpApprovalContent{}, errors.New("approval diff entry has invalid newText")
			}
			var oldText string
			hasOldText := false
			if oldTextRaw, ok := fields["oldText"]; ok && hasNonNullJSON(oldTextRaw) {
				oldVal, err := decodeStrictJSONString(oldTextRaw)
				if err != nil {
					return acpApprovalContent{}, errors.New("approval diff entry has invalid oldText")
				}
				oldText = oldVal
				hasOldText = true
			}
			if (!hasOldText || oldText == "") && newText == "" {
				return acpApprovalContent{}, errors.New("approval diff entry lacks concrete oldText/newText change")
			}
			if hasOldText && oldText == newText {
				return acpApprovalContent{}, errors.New("approval diff entry has identical oldText and newText")
			}
			if redactor.scrubString(pathVal) != pathVal || redactor.scrubString(newText) != newText || (hasOldText && redactor.scrubString(oldText) != oldText) {
				return acpApprovalContent{}, errors.New("approval diff entry altered by secret redaction")
			}
			writeACPHashField(hasher, "diff")
			writeACPHashField(hasher, pathVal)
			writeACPHashBool(hasher, hasOldText)
			writeACPHashField(hasher, oldText)
			writeACPHashField(hasher, newText)

			oldPreview := "<none>"
			if hasOldText {
				oldPreview = strconv.Quote(oldText)
			}
			previews = append(previews, fmt.Sprintf("  - diff %s\n    old: %s\n    new: %s", formatExactFilePath(pathVal), oldPreview, strconv.Quote(newText)))

		case "content":
			contentRaw, ok := fields["content"]
			if !ok {
				return acpApprovalContent{}, errors.New("approval content entry missing content block")
			}
			text, err := decodeStrictACPTextContentBlock(contentRaw)
			if err != nil || strings.TrimSpace(text) == "" {
				return acpApprovalContent{}, errors.New("approval content text block is invalid or empty")
			}
			if redactor.scrubString(text) != text {
				return acpApprovalContent{}, errors.New("approval content text altered by secret redaction")
			}
			writeACPHashField(hasher, "content")
			writeACPHashField(hasher, text)
			previews = append(previews, "  - text: "+formatExactCommandText(text))

		case "terminal":
			termRaw, ok := fields["terminalId"]
			if !ok {
				return acpApprovalContent{}, errors.New("approval terminal entry missing terminalId")
			}
			termID, err := decodeStrictJSONString(termRaw)
			if err != nil || strings.TrimSpace(termID) == "" {
				return acpApprovalContent{}, errors.New("approval terminal entry has invalid terminalId")
			}
			if redactor.scrubString(termID) != termID {
				return acpApprovalContent{}, errors.New("approval terminalId altered by secret redaction")
			}
			writeACPHashField(hasher, "terminal")
			writeACPHashField(hasher, termID)
			previews = append(previews, "  - terminal: "+formatExactCommandText(termID))

		default:
			return acpApprovalContent{}, errors.New("approval content entry has unsupported type")
		}
	}

	preview := strings.Join(previews, "\n")
	if len(preview) > maxACPPermissionDetailBytes {
		return acpApprovalContent{}, errors.New("approval content preview exceeds detail budget")
	}
	var fp [32]byte
	copy(fp[:], hasher.Sum(nil))
	return acpApprovalContent{
		Fingerprint: fp,
		Preview:     strings.Clone(preview),
		HasConcrete: true,
		Complete:    true,
	}, nil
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
	h.emitter.WaitDrained()
}

func (h *acpSessionHandle) handleNotificationWithSeq(recvSeq uint64, method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	// Snapshot expectedSession and active turn generation BEFORE decoding outer
	// routing so a malformed routing frame belonging to Turn 1 can NEVER
	// corrupt successor Turn 2 after handoff.
	h.mu.Lock()
	if h.closed || h.retiring {
		h.mu.Unlock()
		return
	}
	expectedSession := h.acpSessionID
	turnID := h.activeTurnID
	turnGen := h.turnGen
	startedCh := h.turnStartedCh
	hookBeforeOuter := h.beforeOuterUpdateDecode
	h.mu.Unlock()
	if expectedSession == "" || turnID == "" {
		return
	}
	if hookBeforeOuter != nil {
		hookBeforeOuter()
	}

	// Strictly distinguish a verified foreign session (exact duplicate-free
	// "sessionId" key present, valid strict UTF-8 non-empty string, and
	// != expectedSession -> safely ignore) from malformed/missing/case-variant/
	// duplicate outer routing (mark captured turnGen completionCorrupted!).
	topFields, err := decodeStrictJSONObjectEnvelope(params, []string{"sessionId", "update"})
	if err != nil {
		h.markToolCallsCompletionCorrupted(turnGen)
		return
	}
	sessRaw, hasSess := topFields["sessionId"]
	if !hasSess {
		h.markToolCallsCompletionCorrupted(turnGen)
		return
	}
	notifSessionID, err := decodeStrictJSONString(sessRaw)
	if err != nil || strings.TrimSpace(notifSessionID) == "" {
		h.markToolCallsCompletionCorrupted(turnGen)
		return
	}
	if notifSessionID != expectedSession {
		return
	}
	updateRaw, hasUpdate := topFields["update"]
	if !hasUpdate {
		h.markToolCallsCompletionCorrupted(turnGen)
		return
	}
	if startedCh != nil {
		if hook := h.onNotificationEntered; hook != nil {
			hook(method)
		}
		select {
		case <-startedCh:
		default:
			select {
			case <-startedCh:
			case <-h.sessionCtx.Done():
				return
			}
		}
		h.mu.Lock()
		stillActive := !h.closed && !h.retiring && h.activeTurnID == turnID && h.turnGen == turnGen
		h.mu.Unlock()
		if !stillActive {
			return
		}
	}

	// Use ONE strict exact-case identity & completion-status decoder across
	// BOTH proposal tracking AND telemetry so tracking and telemetry can never
	// disagree via case-folded keys ("ToolCallId"/"Status") or duplicate
	// "sessionUpdate" discriminators. Any malformed update envelope or duplicate
	// top-level key unconditionally corrupts the captured active turn fail-closed.
	meta, metaErr := decodeStrictACPSessionUpdateMeta(updateRaw)
	if metaErr != nil {
		h.markToolCallsCompletionCorrupted(turnGen)
		return
	}
	if meta.SessionUpdate == "tool_call" || meta.SessionUpdate == "tool_call_update" {
		// Pre-telemetry tracking runs FIRST using strict exact-case identity so
		// unrelated malformed telemetry fields (e.g. entries/name) can NEVER
		// leave a tracked toolCall revision un-invalidated.
		h.trackToolCallUpdate(turnGen, recvSeq, meta.SessionUpdate, meta.ToolCallID, meta.Status, updateRaw)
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
	// Always stamp strict exact-case identity & status onto telemetry.
	upd.SessionUpdate = meta.SessionUpdate
	upd.ToolCallID = meta.ToolCallID
	upd.Status = meta.Status

	resolveToolNameLocked := func() string {
		name := h.redactor.scrubString(strings.TrimSpace(upd.Name))
		if name == "" && upd.ToolCallID != "" {
			name = h.lookupToolNameLocked(upd.ToolCallID)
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
		return name
	}

	switch upd.SessionUpdate {
	case "agent_message_chunk":
		text := decodeACPTextContentBlock(upd.Content)
		if text == "" {
			return
		}
		h.mu.Lock()
		if h.closed || h.retiring || h.activeTurnID != turnID || h.turnGen != turnGen {
			h.mu.Unlock()
			return
		}
		// Run cross-chunk streaming redaction strictly BEFORE EnqueueStreaming
		// admission so a dropped continuation chunk can never leak a withheld
		// secret prefix on a later delta or turn flush.
		safe := h.redactStreamDeltaLocked("message", text)
		if safe != "" {
			h.emitStreaming(BridgeEvent{
				SessionID:    h.sessionID,
				TurnID:       turnID,
				Type:         EventMessageDelta,
				StreamSource: "message",
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: safe}),
			})
		}
		h.mu.Unlock()

	case "agent_thought_chunk":
		text := decodeACPTextContentBlock(upd.Content)
		if text == "" {
			return
		}
		h.mu.Lock()
		if h.closed || h.retiring || h.activeTurnID != turnID || h.turnGen != turnGen {
			h.mu.Unlock()
			return
		}
		safe := h.redactStreamDeltaLocked("reasoning_thought", text)
		if safe != "" {
			h.emitStreaming(BridgeEvent{
				SessionID:    h.sessionID,
				TurnID:       turnID,
				Type:         EventReasoningDelta,
				StreamSource: "reasoning_thought",
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: safe}),
			})
		}
		h.mu.Unlock()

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
		h.mu.Lock()
		if h.closed || h.retiring || h.activeTurnID != turnID || h.turnGen != turnGen {
			h.mu.Unlock()
			return
		}
		safe := h.redactStreamDeltaLocked("reasoning_plan", "Plan: "+plan)
		if safe != "" {
			h.emitStreaming(BridgeEvent{
				SessionID:    h.sessionID,
				TurnID:       turnID,
				Type:         EventReasoningDelta,
				StreamSource: "reasoning_plan",
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: safe}),
			})
		}
		h.mu.Unlock()

	case "tool_call", "tool_call_update":
		status := strings.ToLower(strings.TrimSpace(upd.Status))
		title := h.redactor.scrubString(strings.TrimSpace(upd.Title))
		// Always redact BEFORE truncating.
		summary := truncateText(h.redactor.scrubString(decodeACPToolCallContent(upd.Content)), 240)
		kindStr := h.redactor.scrubString(strings.TrimSpace(upd.Kind))

		h.mu.Lock()
		if h.closed || h.retiring || h.activeTurnID != turnID || h.turnGen != turnGen {
			h.mu.Unlock()
			return
		}
		// Resolve tool name strictly AFTER verifying turnGen ownership, and ONLY
		// cache in h.toolNames for lifecycle-admitted tools (present in
		// h.admittedTools) so unadmitted progress-only updates can never exhaust
		// h.toolNames capacity for later admitted tools.
		name := resolveToolNameLocked()
		if upd.SessionUpdate == "tool_call" {
			if admitToolStartLocked(&h.admittedTools, upd.ToolCallID) {
				h.storeToolNameLocked(upd.ToolCallID, name)
				sanitized := sanitizeToolLifecyclePayload(h.redactor, upd.ToolCallID, name, title, kindStr, "", "")
				h.emitCritical(BridgeEvent{
					SessionID: h.sessionID,
					TurnID:    turnID,
					Type:      EventToolStarted,
					Payload: mustMarshalPayload(struct {
						ToolCallID string `json:"toolCallId"`
						Name       string `json:"name"`
						Title      string `json:"title,omitempty"`
						Kind       string `json:"kind,omitempty"`
					}{
						ToolCallID: sanitized.ToolCallID,
						Name:       sanitized.Name,
						Title:      sanitized.Title,
						Kind:       sanitized.Kind,
					}),
				})
			}
		}

		switch {
		case status == "completed":
			if admitToolCompleteLocked(&h.admittedTools, upd.ToolCallID) {
				h.storeToolNameLocked(upd.ToolCallID, name)
				sanitized := sanitizeToolLifecyclePayload(h.redactor, upd.ToolCallID, name, "", "", "completed", summary)
				h.emitCritical(BridgeEvent{
					SessionID: h.sessionID,
					TurnID:    turnID,
					Type:      EventToolCompleted,
					Payload: mustMarshalPayload(struct {
						ToolCallID string `json:"toolCallId"`
						Name       string `json:"name,omitempty"`
						Status     string `json:"status"`
						Summary    string `json:"summary,omitempty"`
					}{
						ToolCallID: sanitized.ToolCallID,
						Name:       sanitized.Name,
						Status:     sanitized.Status,
						Summary:    sanitized.Summary,
					}),
				})
			}
		case status == "failed" || status == "cancelled" || status == "canceled" || status == "error":
			if admitToolCompleteLocked(&h.admittedTools, upd.ToolCallID) {
				h.storeToolNameLocked(upd.ToolCallID, name)
				sanitized := sanitizeToolLifecyclePayload(h.redactor, upd.ToolCallID, name, "", "", "failed", summary)
				h.emitCritical(BridgeEvent{
					SessionID: h.sessionID,
					TurnID:    turnID,
					Type:      EventToolCompleted,
					Payload: mustMarshalPayload(struct {
						ToolCallID string `json:"toolCallId"`
						Name       string `json:"name,omitempty"`
						Status     string `json:"status"`
						Summary    string `json:"summary,omitempty"`
					}{
						ToolCallID: sanitized.ToolCallID,
						Name:       sanitized.Name,
						Status:     sanitized.Status,
						Summary:    sanitized.Summary,
					}),
				})
			}
		case upd.SessionUpdate == "tool_call_update":
			if isToolAdmittedLocked(h.admittedTools, upd.ToolCallID) {
				h.storeToolNameLocked(upd.ToolCallID, name)
			}
			msg := summary
			if msg == "" {
				msg = title
			}
			if msg == "" {
				msg = safeACPProgressStatus(status)
			}
			sanitized := sanitizeToolLifecyclePayload(h.redactor, upd.ToolCallID, "", "", "", "", msg)
			h.emitStreaming(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    turnID,
				Type:      EventToolProgress,
				Payload: mustMarshalPayload(struct {
					ToolCallID string `json:"toolCallId"`
					Message    string `json:"message"`
				}{
					ToolCallID: sanitized.ToolCallID,
					Message:    sanitized.Summary,
				}),
			})
		}
		h.mu.Unlock()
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
		tcContent     acpApprovalContent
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
		decodedContent, cErr := decodeACPApprovalContent(rawContent, h.redactor)
		if cErr != nil || !decodedContent.Complete {
			return acpCancelledPermissionOutcome(), nil
		}
		tcContent = decodedContent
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
	if err := json.Unmarshal(trimmedOpts, &rawOptionElems); err != nil || len(rawOptionElems) == 0 || len(rawOptionElems) > maxACPPermissionOptions {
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
	// corrupted completion tracking, a tracked toolCallId that is already
	// invalid/terminal/unpreviewable/mutated, or an untracked toolCallId after
	// sticky per-turn tracking overflow.
	h.mu.Lock()
	expectedSession := h.acpSessionID
	tracked, existsTracked := h.toolCalls[tcID]
	overflow := h.toolCallsOverflow
	completionCorrupted := h.toolCallsCompletionCorrupted && h.turnGen == snap.turnGen
	h.mu.Unlock()
	if expectedSession == "" || reqSessionID != expectedSession || completionCorrupted {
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
	rawTotalNameBytes := 0
	scrubbedTotalNameBytes := 0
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
		if len(rawOptID) > maxACPPermissionOptionIDBytes || len(optName) > maxACPPermissionOptionNameBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		rawTotalNameBytes += len(optName)
		if rawTotalNameBytes > maxACPPermissionOptionsTotalNameBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		scrubbedName := h.redactor.scrubString(optName)
		if len(scrubbedName) > maxACPPermissionOptionNameBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		scrubbedTotalNameBytes += len(scrubbedName)
		if scrubbedTotalNameBytes > maxACPPermissionOptionsTotalNameBytes {
			return acpCancelledPermissionOutcome(), nil
		}
		if _, dup := seenRawIDs[rawOptID]; dup {
			return acpCancelledPermissionOutcome(), nil
		}
		seenRawIDs[rawOptID] = struct{}{}
		publicID := fmt.Sprintf("opt-%d", len(options)+1)
		options = append(options, ApprovalOption{
			OptionID: publicID,
			Name:     scrubbedName,
			Kind:     optKind,
		})
		rawByPublic[publicID] = rawOptID
	}

	apprCtx, cleanup, ok := h.registerApprovalCancel(ctx, snap.turnID, snap.turnGen)
	if !ok {
		return acpCancelledPermissionOutcome(), nil
	}
	defer cleanup()
	if !h.waitPriorEmits(apprCtx) {
		return acpCancelledPermissionOutcome(), nil
	}

	dec, err := invokeApprovalCallback(apprCtx, h.callbacks, ApprovalRequest{
		TurnID:  snap.turnID,
		Kind:    ApprovalKindPermission,
		Title:   title,
		Detail:  detail,
		Options: options,
	})
	if hook := h.beforeApprovalReply; hook != nil {
		hook()
	}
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
		cancels, rpcToClose, notifyGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
		h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, notifyGone)
		return outcome, nil
	}
	computeOutcomeLocked := func() map[string]any {
		canceledOrInactive := h.turnCanceled || h.closed || h.retiring || h.activeTurnID != snap.turnID || h.turnGen != snap.turnGen
		toolCallMutated := false
		if !canceledOrInactive {
			if h.toolCallsCompletionCorrupted {
				toolCallMutated = true
			} else {
				cur, exists := h.toolCalls[tcID]
				if hasTracked {
					if !exists || cur.TurnGen != snap.turnGen || cur.RecvSeq != expectedRecvSeq || cur.Invalid || cur.Terminal || cur.Unpreviewable || isTerminalACPToolStatus(cur.Status) {
						toolCallMutated = true
					}
				} else if h.toolCallsOverflow || (exists && cur.TurnGen == snap.turnGen) {
					toolCallMutated = true
				}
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
			cancels, rpcToClose, notifyGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
			h.releaseOutbound()
			h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, notifyGone)
			return outcome, nil
		}
		// Step 2: Revalidate turn & exact toolCallId revision AND enqueue reply
		// non-blockingly WHILE STILL HOLDING h.mu!
		h.mu.Lock()
		outcome = computeOutcomeLocked()
		respErr = replyHandle.SendReserved(replyCtx, res, outcome, nil)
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
		cancels, rpcToClose, notifyGone := h.beginReplyEnqueueFailureRetirement(snap.turnID)
		h.releaseOutbound()
		h.finishReplyEnqueueFailureRetirement(cancels, rpcToClose, notifyGone)
		return outcome, nil
	}
	h.releaseOutbound()
	return outcome, nil
}

// beginReplyEnqueueFailureRetirement synchronously marks the ACP handle
// retiring/closed and fails the transport closed. OnTransportClosed is armed
// ONLY after h.turnWG.Wait() completes inside finishReplyEnqueueFailureRetirement
// so late registration can never fire ahead of in-flight turn.failed.
func (h *acpSessionHandle) beginReplyEnqueueFailureRetirement(_ string) ([]context.CancelFunc, *stdioRPCClient, bool) {
	h.mu.Lock()
	wasClosed := h.closed
	activeTurn := h.activeTurnID
	if !wasClosed && !h.userClosed && activeTurn != "" {
		// Flush any buffered non-secret trailing text held by streamRedactor
		// strictly BEFORE clearing activeTurnID and resetting h.streams so
		// ordinary trailing text is emitted ahead of the retiring turn.failed.
		h.flushStreamsLocked(activeTurn)
	}
	h.retiring = true
	h.closed = true
	h.activeTurnID = ""
	h.turnStartedCh = nil
	h.turnCanceled = false
	h.resetTurnTrackingLocked()
	cancels := make([]context.CancelFunc, 0, len(h.approvalCancels))
	for k, fn := range h.approvalCancels {
		delete(h.approvalCancels, k)
		cancels = append(cancels, fn)
	}
	rpcToClose := h.rpc
	h.mu.Unlock()

	if rpcToClose != nil {
		rpcToClose.failTransport(errTransportClosed)
	}
	return cancels, rpcToClose, !wasClosed
}

// finishReplyEnqueueFailureRetirement cancels pending approvals, closes the
// failed transport, waits for any active prompt worker to finish publishing
// turn.failed (h.turnWG.Wait), and ONLY THEN marks transportClosedReady and
// invokes unconditional OnTransportClosed asynchronously so the server-request
// goroutine can return and unblock stdioRPCClient.reqWG without discarding
// in-flight turn.failed events.
func (h *acpSessionHandle) finishReplyEnqueueFailureRetirement(cancels []context.CancelFunc, rpcToClose *stdioRPCClient, notifyGone bool) {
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
		h.waitTerminalEmits()
		if notifyGone {
			h.markTransportClosedReadyAndFire()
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
	if err := validateStrictJSONUTF8(raw); err != nil {
		return "", err
	}
	if err := rejectDuplicateExactJSONKeys(raw, maxJSONNestingDepth); err != nil {
		return "", err
	}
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
	return strings.Clone(strings.TrimSuffix(buf.String(), "\n")), nil
}

func isConcreteACPRawInput(canon string) bool {
	switch strings.TrimSpace(canon) {
	case "", "null", "{}", "[]", `""`:
		return false
	default:
		return true
	}
}

func isACPLocationPathSep(c byte) bool {
	return c == '/' || c == '\\'
}

func splitACPLocationPathSeps(s string) []string {
	var segs []string
	start := 0
	for i := 0; i < len(s); i++ {
		if isACPLocationPathSep(s[i]) {
			segs = append(segs, s[start:i])
			start = i + 1
		}
	}
	segs = append(segs, s[start:])
	return segs
}

func isAbsoluteACPLocationPath(p string) bool {
	if p == "" || strings.TrimSpace(p) == "" || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	// Any two-separator prefix (\\, //, \/, /\) is validated strictly as a UNC
	// path so //server/share and /\server\share never bypass UNC rules via the
	// single-slash POSIX branch.
	if len(p) >= 2 && isACPLocationPathSep(p[0]) && isACPLocationPathSep(p[1]) {
		for _, r := range p {
			if unicode.IsControl(r) {
				return false
			}
		}
		rest := p[2:]
		if rest == "" {
			return false
		}
		rawSegs := splitACPLocationPathSeps(rest)
		if len(rawSegs) < 2 {
			return false
		}
		// Allow at most a single trailing separator (e.g. \\server\share\).
		if rawSegs[len(rawSegs)-1] == "" {
			rawSegs = rawSegs[:len(rawSegs)-1]
		}
		if len(rawSegs) < 2 {
			return false
		}
		for _, seg := range rawSegs {
			if seg == "" || seg == "." || seg == ".." {
				return false
			}
		}
		return true
	}
	// Single-leading-slash POSIX absolute path.
	if p[0] == '/' {
		return true
	}
	// Windows drive-letter absolute path (C:\... or C:/...).
	if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && isACPLocationPathSep(p[2]) {
		return true
	}
	return false
}

func decodeStrictPositiveUint32JSON(raw json.RawMessage) (uint32, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] < '1' || trimmed[0] > '9' {
		return 0, errors.New("location line must be an unquoted positive integer")
	}
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, errors.New("location line must be an unquoted positive integer")
		}
	}
	n, err := strconv.ParseUint(string(trimmed), 10, 32)
	if err != nil || n < 1 {
		return 0, errors.New("location line must be an integer between 1 and 4294967295")
	}
	return uint32(n), nil
}

func decodeACPToolLocations(raw json.RawMessage) ([]acpToolLocation, error) {
	if err := validateStrictJSONUTF8(raw); err != nil {
		return nil, err
	}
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
		if err != nil || !isAbsoluteACPLocationPath(pathVal) {
			return nil, errors.New("location path must be an absolute path")
		}
		loc := acpToolLocation{Path: strings.Clone(pathVal)}
		if lineRaw, hasLine := fields["line"]; hasLine && hasNonNullJSON(lineRaw) {
			n, err := decodeStrictPositiveUint32JSON(lineRaw)
			if err != nil {
				return nil, err
			}
			loc.Line = n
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

type acpStrictUpdateMeta struct {
	SessionUpdate string
	ToolCallID    string
	Status        string
	HasStatus     bool
}

// decodeStrictACPSessionUpdateMeta strictly decodes the identity and status
// fields of an ACP session/update object with exact-case duplicate-free keys
// and strict UTF-8 / surrogate validation. Both proposal tracking and
// telemetry use this exact result so they can never disagree.
func decodeStrictACPSessionUpdateMeta(updateRaw json.RawMessage) (acpStrictUpdateMeta, error) {
	fields, err := decodeStrictJSONObjectEnvelope(updateRaw, []string{"sessionUpdate", "toolCallId", "status"})
	if err != nil {
		return acpStrictUpdateMeta{}, err
	}
	updRaw, hasUpd := fields["sessionUpdate"]
	if !hasUpd {
		return acpStrictUpdateMeta{}, errors.New("session/update missing sessionUpdate")
	}
	updType, err := decodeStrictJSONString(updRaw)
	if err != nil || strings.TrimSpace(updType) == "" {
		return acpStrictUpdateMeta{}, errors.New("session/update has invalid sessionUpdate")
	}
	meta := acpStrictUpdateMeta{
		SessionUpdate: strings.Clone(updType),
	}
	if updType == "tool_call" || updType == "tool_call_update" {
		idRaw, hasID := fields["toolCallId"]
		if !hasID {
			return acpStrictUpdateMeta{}, errors.New("tool update missing toolCallId")
		}
		tcID, err := decodeStrictJSONString(idRaw)
		if err != nil || strings.TrimSpace(tcID) == "" {
			return acpStrictUpdateMeta{}, errors.New("tool update has invalid toolCallId")
		}
		meta.ToolCallID = strings.Clone(tcID)
		if statusRaw, hasStatus := fields["status"]; hasStatus && hasNonNullJSON(statusRaw) {
			statusStr, err := decodeStrictJSONString(statusRaw)
			if err != nil {
				return acpStrictUpdateMeta{}, errors.New("tool update has invalid status")
			}
			meta.Status = strings.Clone(strings.ToLower(strings.TrimSpace(statusStr)))
			meta.HasStatus = true
		}
	}
	return meta, nil
}

func (h *acpSessionHandle) markToolCallsCompletionCorrupted(turnGen uint64) {
	h.mu.Lock()
	if !h.closed && !h.retiring && h.turnGen == turnGen && h.activeTurnID != "" {
		h.toolCallsOverflow = true
		h.toolCallsCompletionCorrupted = true
	}
	h.mu.Unlock()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return strings.Clone(s)
	}
	n := 0
	for idx := range s {
		if idx > maxBytes {
			break
		}
		n = idx
	}
	return strings.Clone(s[:n])
}

func safeACPProgressStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "in_progress", "running", "waiting", "queued":
		return strings.ToLower(strings.TrimSpace(status))
	default:
		return ""
	}
}

func (h *acpSessionHandle) lookupToolNameLocked(id string) string {
	if id == "" || h.toolNames == nil {
		return ""
	}
	return h.toolNames[sha256.Sum256([]byte(id))]
}

func (h *acpSessionHandle) storeToolNameLocked(id, name string) {
	if id == "" || name == "" {
		return
	}
	name = truncateUTF8Bytes(h.redactor.scrubString(name), maxToolLifecycleNameBytes)
	if name == "" {
		return
	}
	digest := sha256.Sum256([]byte(id))
	if h.toolNames == nil {
		h.toolNames = make(map[[32]byte]string)
	}
	if _, exists := h.toolNames[digest]; !exists && len(h.toolNames) >= maxACPToolNames {
		return
	}
	h.toolNames[digest] = name
}

func acpToolCallRetainedBytes(rec acpTrackedToolCall) int {
	if rec.Terminal || rec.Unpreviewable || rec.Invalid {
		return len(rec.ToolCallID)
	}
	n := len(rec.ToolCallID) + len(rec.Title) + len(rec.Kind) + len(rec.RawInput) + len(rec.Status)
	if rec.HasContent {
		n += len(rec.Content.Preview) + len(rec.Content.Fingerprint)
	}
	for _, loc := range rec.Locations {
		n += len(loc.Path) + 8
	}
	return n
}

func collapseACPToTombstone(rec acpTrackedToolCall, terminal bool) acpTrackedToolCall {
	id := strings.Clone(rec.ToolCallID)
	return acpTrackedToolCall{
		TurnGen:       rec.TurnGen,
		ToolCallID:    id,
		RecvSeq:       rec.RecvSeq,
		Terminal:      terminal,
		Unpreviewable: !terminal,
		RetainedBytes: len(id),
	}
}

func (h *acpSessionHandle) trackToolCallUpdate(turnGen, recvSeq uint64, sessionUpdate, strictID, strictStatus string, updateRaw json.RawMessage) {
	tcID := strings.Clone(strictID)
	if strings.TrimSpace(tcID) == "" {
		return
	}
	// Terminal status always collapses immediately into a permanently
	// non-revivable tombstone even if unrelated sibling fields are malformed.
	if isTerminalACPToolStatus(strictStatus) {
		h.storeTrackedToolCall(turnGen, sessionUpdate, collapseACPToTombstone(acpTrackedToolCall{
			TurnGen:    turnGen,
			ToolCallID: tcID,
			RecvSeq:    recvSeq,
		}, true))
		return
	}
	fields, err := decodeStrictJSONObjectFields(updateRaw, []string{"sessionUpdate", "toolCallId", "title", "kind", "rawInput", "locations", "content", "status"})
	if err != nil {
		h.storeTrackedToolCall(turnGen, sessionUpdate, collapseACPToTombstone(acpTrackedToolCall{
			TurnGen:       turnGen,
			ToolCallID:    tcID,
			Unpreviewable: true,
			Invalid:       true,
			RecvSeq:       recvSeq,
		}, false))
		return
	}
	rec := acpTrackedToolCall{
		TurnGen:    turnGen,
		ToolCallID: tcID,
		Status:     strings.Clone(strictStatus),
		RecvSeq:    recvSeq,
	}
	if rawTitle, ok := fields["title"]; ok && hasNonNullJSON(rawTitle) {
		if s, sErr := decodeStrictJSONString(rawTitle); sErr != nil {
			rec.Invalid = true
		} else if len(s) > maxACPPermissionTitleBytes {
			rec.Unpreviewable = true
		} else {
			rec.Title = strings.Clone(s)
			rec.HasTitle = true
		}
	}
	if rawKind, ok := fields["kind"]; ok && hasNonNullJSON(rawKind) {
		if s, sErr := decodeStrictJSONString(rawKind); sErr != nil {
			rec.Invalid = true
		} else if len(s) > maxACPPermissionTitleBytes {
			rec.Unpreviewable = true
		} else {
			rec.Kind = strings.Clone(s)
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
			rec.RawInput = strings.Clone(canon)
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
		} else if decoded, cErr := decodeACPApprovalContent(rawContent, h.redactor); cErr != nil || !decoded.Complete {
			rec.Unpreviewable = true
		} else {
			rec.Content = decoded
			rec.HasContent = true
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
		// Terminal tombstones are permanently non-revivable within the same
		// turn: even a repeated "tool_call" MUST NEVER clear Terminal == true.
		if cur.Terminal || rec.Terminal {
			next = collapseACPToTombstone(cur, true)
			if rec.RecvSeq > next.RecvSeq {
				next.RecvSeq = rec.RecvSeq
			}
		} else if sessionUpdate == "tool_call_update" {
			if cur.Invalid || cur.Unpreviewable || rec.Invalid || rec.Unpreviewable {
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
	// If a terminal tombstone cannot be stored, also mark the turn
	// completion-corrupted so no approval can ever pass even if later completions
	// free bytes and a repeated start arrives for this toolCallId.
	if len(rec.ToolCallID) > maxACPTrackedEntryBytes {
		h.toolCallsOverflow = true
		if rec.Terminal {
			h.toolCallsCompletionCorrupted = true
		}
		return
	}
	rec.RetainedBytes = acpToolCallRetainedBytes(rec)
	if len(h.toolCalls) >= maxACPTrackedTools || h.toolCallsBytes+rec.RetainedBytes > maxACPTrackedBytesPerTurn {
		h.toolCallsOverflow = true
		if rec.Terminal {
			h.toolCallsCompletionCorrupted = true
		}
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
	reqContent acpApprovalContent, reqHasContent bool,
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
		if !isCompatibleOpenCodeEditRawInput(effKind, tracked.RawInput, reqRawInput) {
			return "", "", false
		}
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

	reqConcreteContent := reqHasContent && reqContent.HasConcrete && reqContent.Complete
	trackedConcreteContent := hasTracked && tracked.HasContent && tracked.Content.HasConcrete && tracked.Content.Complete
	if trackedConcreteContent && reqHasContent && (!reqConcreteContent || reqContent.Fingerprint != tracked.Content.Fingerprint) {
		return "", "", false
	}
	var effContent acpApprovalContent
	if reqConcreteContent {
		effContent = reqContent
	} else if trackedConcreteContent {
		effContent = tracked.Content
	}

	// Require concrete, displayable operation details BEYOND a bare title:
	// at least one of rawInput, locations, or concrete previewable content MUST
	// be non-empty.
	if effRawInput == "" && len(effLocations) == 0 && !effContent.HasConcrete {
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
	if effContent.HasConcrete && (!effContent.Complete || effContent.Preview == "" || h.redactor.scrubString(effContent.Preview) != effContent.Preview) {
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
			locBuf.WriteString(strconv.Quote(loc.Path))
			if loc.HasLine {
				fmt.Fprintf(&locBuf, " (line %d)", loc.Line)
			}
		}
		detailLines = append(detailLines, locBuf.String())
	}
	if effRawInput != "" {
		detailLines = append(detailLines, "Input: "+formatExactCommandText(effRawInput))
	}
	if effContent.HasConcrete {
		detailLines = append(detailLines, "Content:\n"+effContent.Preview)
	}
	detail := strings.Join(detailLines, "\n")
	if len(detail) > maxACPPermissionDetailBytes {
		return "", "", false
	}
	return title, detail, true
}

// isCompatibleOpenCodeEditRawInput reconciles OpenCode's standard edit
// lifecycle where tool_call_update carries the edit tool arguments
// {"filePath","oldString","newString",["replaceAll"]} while
// session/request_permission carries permission metadata
// {"filepath","diff",["filediff"]}. It strictly verifies matching file path
// and unified diff hunk changes consistent with oldString/newString, failing
// closed on any mismatch or extra unexpected keys.
func isCompatibleOpenCodeEditRawInput(effKind, trackedRawInput, reqRawInput string) bool {
	trimmedKind := strings.TrimSpace(effKind)
	if trimmedKind != "" && !strings.EqualFold(trimmedKind, "edit") {
		return false
	}

	trackedFields, err := decodeStrictJSONObjectFields(json.RawMessage(trackedRawInput), []string{"filePath", "oldString", "newString", "replaceAll"})
	if err != nil {
		return false
	}
	for k := range trackedFields {
		switch k {
		case "filePath", "oldString", "newString", "replaceAll":
		default:
			return false
		}
	}
	filePathRaw, okFP := trackedFields["filePath"]
	oldRaw, okOld := trackedFields["oldString"]
	newRaw, okNew := trackedFields["newString"]
	if !okFP || !okOld || !okNew {
		return false
	}
	filePath, errFP := decodeStrictJSONString(filePathRaw)
	oldStr, errOld := decodeStrictJSONString(oldRaw)
	newStr, errNew := decodeStrictJSONString(newRaw)
	if errFP != nil || errOld != nil || errNew != nil || strings.TrimSpace(filePath) == "" || oldStr == newStr {
		return false
	}
	replaceAll := false
	if raRaw, okRA := trackedFields["replaceAll"]; okRA && hasNonNullJSON(raRaw) {
		val, bErr := decodeStrictJSONBool(raRaw)
		if bErr != nil {
			return false
		}
		replaceAll = val
	}

	reqFields, err := decodeStrictJSONObjectFields(json.RawMessage(reqRawInput), []string{"filepath", "diff", "filediff"})
	if err != nil {
		return false
	}
	for k := range reqFields {
		switch k {
		case "filepath", "diff", "filediff":
		default:
			return false
		}
	}
	reqFPRaw, okReqFP := reqFields["filepath"]
	diffRaw, okDiff := reqFields["diff"]
	if !okReqFP || !okDiff {
		return false
	}
	reqFilepath, errReqFP := decodeStrictJSONString(reqFPRaw)
	diffText, errDiff := decodeStrictJSONString(diffRaw)
	if errReqFP != nil || errDiff != nil || reqFilepath != filePath || strings.TrimSpace(diffText) == "" {
		return false
	}

	if fdRaw, okFD := reqFields["filediff"]; okFD && hasNonNullJSON(fdRaw) {
		fdFields, fdErr := decodeStrictJSONObjectFields(fdRaw, []string{"file", "before", "after", "additions", "deletions"})
		if fdErr != nil {
			return false
		}
		fRaw, okF := fdFields["file"]
		if !okF || !hasNonNullJSON(fRaw) {
			return false
		}
		fdFile, fErr := decodeStrictJSONString(fRaw)
		if fErr != nil || fdFile != filePath {
			return false
		}
		bRaw, hasBefore := fdFields["before"]
		aRaw, hasAfter := fdFields["after"]
		hasBefore = hasBefore && hasNonNullJSON(bRaw)
		hasAfter = hasAfter && hasNonNullJSON(aRaw)
		if hasBefore != hasAfter {
			return false
		}
		if hasBefore && hasAfter {
			beforeStr, bErr := decodeStrictJSONString(bRaw)
			afterStr, aErr := decodeStrictJSONString(aRaw)
			if bErr != nil || aErr != nil {
				return false
			}
			normBefore := strings.ReplaceAll(beforeStr, "\r\n", "\n")
			normAfter := strings.ReplaceAll(afterStr, "\r\n", "\n")
			normOld := strings.ReplaceAll(oldStr, "\r\n", "\n")
			normNew := strings.ReplaceAll(newStr, "\r\n", "\n")
			if !editReplaceMatches(normBefore, normAfter, normOld, normNew, replaceAll) {
				return false
			}
		}
	}

	return unifiedDiffMatchesEditStrings(diffText, oldStr, newStr, replaceAll)
}

// editReplaceMatches reports whether transforming before via oldStr -> newStr
// (exact single occurrence when !replaceAll, or 1..N non-overlapping occurrences
// when replaceAll) yields after byte-for-byte.
func editReplaceMatches(before, after, oldStr, newStr string, replaceAll bool) bool {
	if before == after {
		return false
	}
	if oldStr == "" {
		// Pure insertion into an empty target block.
		return before == "" && after == newStr
	}
	if !replaceAll {
		offset := 0
		for {
			idx := strings.Index(before[offset:], oldStr)
			if idx < 0 {
				return false
			}
			pos := offset + idx
			if before[:pos]+newStr+before[pos+len(oldStr):] == after {
				return true
			}
			offset = pos + 1
		}
	}
	// replaceAll: every changed occurrence inside this hunk/document must map
	// oldStr -> newStr with zero unrelated edits.
	return strings.Contains(before, oldStr) && strings.ReplaceAll(before, oldStr, newStr) == after
}

func unifiedDiffMatchesEditStrings(diffText, oldStr, newStr string, replaceAll bool) bool {
	normDiff := strings.ReplaceAll(diffText, "\r\n", "\n")
	normOld := strings.ReplaceAll(oldStr, "\r\n", "\n")
	normNew := strings.ReplaceAll(newStr, "\r\n", "\n")

	type diffHunk struct {
		before     []string
		after      []string
		hasChanges bool
	}

	var hunks []diffHunk
	var cur *diffHunk
	inHunk := false
	for _, line := range strings.Split(normDiff, "\n") {
		if strings.HasPrefix(line, "@@") {
			if cur != nil && cur.hasChanges {
				hunks = append(hunks, *cur)
			}
			cur = &diffHunk{}
			inHunk = true
			continue
		}
		if !inHunk {
			// Accept unified diff headers (Index:, ===, ---, +++); reject raw stray +/- outside hunks.
			if strings.HasPrefix(line, "Index:") || strings.HasPrefix(line, "=====") ||
				strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") ||
				strings.HasPrefix(line, "diff ") || line == "" {
				continue
			}
			return false
		}
		if strings.HasPrefix(line, "\\ No newline at end of file") {
			continue
		}
		if line == "" {
			// Trailing newline after final split element.
			continue
		}
		switch line[0] {
		case ' ':
			cur.before = append(cur.before, line[1:])
			cur.after = append(cur.after, line[1:])
		case '-':
			cur.before = append(cur.before, line[1:])
			cur.hasChanges = true
		case '+':
			cur.after = append(cur.after, line[1:])
			cur.hasChanges = true
		default:
			return false
		}
	}
	if cur != nil && cur.hasChanges {
		hunks = append(hunks, *cur)
	}
	if len(hunks) == 0 {
		return false
	}
	if !replaceAll && len(hunks) != 1 {
		return false
	}
	for _, h := range hunks {
		beforeBlock := strings.Join(h.before, "\n")
		afterBlock := strings.Join(h.after, "\n")
		if !editReplaceMatches(beforeBlock, afterBlock, normOld, normNew, replaceAll) {
			return false
		}
	}
	return true
}
