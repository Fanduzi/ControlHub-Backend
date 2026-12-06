package agentbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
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

type codexMCPIsolation struct {
	ServerName    string
	TokenEnv      string
	URLEnv        string
	LifecycleSock string
}

func newCodexMCPIsolation() (codexMCPIsolation, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return codexMCPIsolation{}, fmt.Errorf("generate codex mcp isolation suffix: %w", err)
	}
	suffix := hex.EncodeToString(raw[:])
	return codexMCPIsolation{
		ServerName: "controlhub_bridge_" + suffix,
		TokenEnv:   "CONTROLHUB_BRIDGE_TOKEN_" + suffix,
		URLEnv:     "CONTROLHUB_BRIDGE_SECRET_URL_" + suffix,
	}, nil
}

func (a *CodexAppServerAdapter) buildSpawnArgs(mcpCfg MCPConfig, iso codexMCPIsolation) []string {
	args := make([]string, 0, len(a.extraArgs)+16)
	args = append(args, a.extraArgs...)
	args = append(args, "app-server", "--stdio")
	// Disable Codex command hooks and clear legacy notify commands.
	// Never overwrite the operator's shell_environment_policy.exclude array:
	// standard CONTROLHUB_* vars are already stripped from cmd.Env, and when
	// MCP is configured both per-session env vars (CONTROLHUB_BRIDGE_TOKEN_*
	// and CONTROLHUB_BRIDGE_SECRET_URL_*) match Codex's built-in default
	// *KEY*/*SECRET*/*TOKEN* excludes, which we ensure stay enabled via
	// shell_environment_policy.ignore_default_excludes=false while preserving
	// all operator-configured shell_environment_policy keys.
	args = append(args,
		"-c", "features.hooks=false",
		"-c", "notify=[]",
	)

	if mcpCfg.Configured() {
		mcpArgs := append([]string(nil), effectiveMCPArgs(mcpCfg)...)
		mcpArgs = append(mcpArgs,
			"--token-env="+iso.TokenEnv,
			"--url-env="+iso.URLEnv,
		)
		if mcpCfg.AllowInsecureLoopback {
			mcpArgs = append(mcpArgs, "--allow-insecure-loopback")
		}
		if iso.LifecycleSock != "" {
			mcpArgs = append(mcpArgs, "--lifecycle-sock="+iso.LifecycleSock)
		}
		prefix := "mcp_servers." + iso.ServerName + "."
		args = append(args,
			"-c", "shell_environment_policy.ignore_default_excludes=false",
			"-c", prefix+"command="+tomlQuoteString(mcpCfg.Command),
			"-c", prefix+"args="+tomlQuoteStringArray(mcpArgs),
			"-c", prefix+"env_vars="+tomlQuoteStringArray([]string{iso.TokenEnv, iso.URLEnv}),
			"-c", prefix+"required=true",
		)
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

	var iso codexMCPIsolation
	var mcpLifecycle *mcpLifecycleCoordinator
	if req.MCPConfig.Configured() {
		var isoErr error
		iso, isoErr = newCodexMCPIsolation()
		if isoErr != nil {
			return nil, errors.New("failed to initialize isolated codex mcp configuration")
		}
		if req.MCPConfig.SupportsLifecycleSock {
			var lcErr error
			mcpLifecycle, lcErr = startMCPLifecycleCoordinator()
			if lcErr != nil {
				return nil, errors.New("failed to initialize codex mcp lifecycle coordinator")
			}
			iso.LifecycleSock = mcpLifecycle.SocketPath()
		}
	}

	redactor := newSecretRedactor(req.MCPConfig.PersonalToken, req.MCPConfig.URL)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	cleanupStart := func(rpcClient *stdioRPCClient) {
		sessionCancel()
		if rpcClient != nil {
			_ = rpcClient.Close(context.Background())
		}
		if mcpLifecycle != nil {
			mcpLifecycle.Shutdown(defaultMCPLifecycleGrace)
		}
	}
	handle := &codexSessionHandle{
		redactor:             redactor,
		callbacks:            callbacks,
		sessionID:            req.SessionID,
		workspaceDir:         immutableWorkspace,
		action:               req.Action,
		initialContext:       append(json.RawMessage(nil), req.Context...),
		sessionCtx:           sessionCtx,
		sessionCancel:        sessionCancel,
		mcpLifecycle:         mcpLifecycle,
		interrupts:           make(map[string]*codexInterruptState),
		turnTerminalEmitted:  make(map[[32]byte]struct{}),
		canceledTurns:        make(map[string]bool),
		streamedMessageItems: make(map[[32]byte]struct{}),
		approvalCancels:      make(map[string]map[uint64]context.CancelFunc),
		outboundSem:          make(chan struct{}, 1),
	}

	args := a.buildSpawnArgs(req.MCPConfig, iso)
	// Allowlist child env strictly so host DB/backend secrets AND standard
	// CONTROLHUB_PERSONAL_TOKEN / CONTROLHUB_MCP_URL are NEVER present in
	// Codex's environment. When MCP is configured, inject ONLY the unguessable
	// per-session env vars (CONTROLHUB_BRIDGE_TOKEN_* / CONTROLHUB_BRIDGE_SECRET_URL_*)
	// referenced by --token-env / --url-env and kept excluded from Codex shell
	// tools via Codex's built-in default *SECRET*/*TOKEN* excludes.
	env := buildChildEnv(os.Environ(), MCPConfig{}, false, a.extraEnv)
	if req.MCPConfig.Configured() {
		env = append(env,
			iso.URLEnv+"="+req.MCPConfig.URL,
			iso.TokenEnv+"="+req.MCPConfig.PersonalToken,
		)
	}

	rpc, err := startStdioRPCClient(stdioRPCConfig{
		Command:           resolvedBin,
		Args:              args,
		Dir:               immutableWorkspace,
		Env:               env,
		Redactor:          redactor,
		ShutdownGrace:     a.shutdownGrace,
		AllowOmitted:      true, // Codex app-server frames may omit the "jsonrpc" key
		OnNotificationSeq: handle.handleNotificationWithSeq,
		OnRequestPrepare:  handle.prepareServerRequest,
		OnRequest:         handle.handleServerRequest,
		OnExit:            handle.handleProcessExit,
	})
	if err != nil {
		cleanupStart(nil)
		return nil, errors.New("failed to launch codex app-server")
	}
	handle.mu.Lock()
	handle.rpc = rpc
	handle.mu.Unlock()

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
		cleanupStart(rpc)
		return nil, errors.New("codex initialize handshake failed")
	}
	if err := verifyCodexInitialize(initResp); err != nil {
		cleanupStart(rpc)
		return nil, err
	}

	// 2. initialized notification (bounded by initCtx so stalled stdin cannot hang handshake)
	if err := rpc.Notify(initCtx, "initialized", map[string]any{}); err != nil {
		cleanupStart(rpc)
		return nil, errors.New("codex initialized notification failed")
	}

	// 3. thread/start (strictly read-only sandbox + explicit approval policy)
	// When MCP is configured, steer Codex explicitly to the per-session isolated
	// server key (`controlhub_bridge_<hex>`) rather than any saved `controlhub` entry.
	devInstructions := req.DeveloperInstructions
	if req.MCPConfig.Configured() {
		devInstructions = BuildActionDeveloperInstructions(req.Action, iso.ServerName)
	}
	threadParams := map[string]any{
		"cwd":                   immutableWorkspace,
		"sandbox":               "read-only",
		"approvalPolicy":        "on-request",
		"approvalsReviewer":     "user",
		"ephemeral":             true,
		"developerInstructions": devInstructions,
	}
	var threadRaw json.RawMessage
	if err := rpc.Call(initCtx, "thread/start", threadParams, &threadRaw); err != nil {
		cleanupStart(rpc)
		return nil, errors.New("codex thread/start failed")
	}

	threadID, verifyErr := verifyCodexThreadStartRaw(threadRaw, immutableWorkspace)
	if verifyErr != nil {
		cleanupStart(rpc)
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

func decodeStrictJSONBool(raw json.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, nil
	}
	return false, errors.New("expected JSON boolean")
}

// verifyCodexThreadStartRaw strictly decodes the Codex thread/start response
// using exact-case duplicate-free field decoding so case-folded keys (e.g.
// "Ephemeral", "NetworkAccess") or conflicting duplicate keys fail closed.
func verifyCodexThreadStartRaw(raw json.RawMessage, canonicalWorkspace string) (string, error) {
	topFields, err := decodeStrictJSONObjectFields(raw, []string{"thread", "approvalsReviewer", "approvalPolicy", "sandbox", "cwd"})
	if err != nil {
		return "", errors.New("codex thread/start returned invalid response object")
	}
	threadRaw, hasThread := topFields["thread"]
	if !hasThread {
		return "", errors.New("codex thread/start missing thread object")
	}
	threadFields, err := decodeStrictJSONObjectFields(threadRaw, []string{"id", "ephemeral"})
	if err != nil {
		return "", errors.New("codex thread/start returned invalid thread object")
	}
	idRaw, hasID := threadFields["id"]
	if !hasID {
		return "", errors.New("codex thread/start returned empty thread.id")
	}
	threadID, err := decodeStrictJSONString(idRaw)
	if err != nil || threadID == "" {
		return "", errors.New("codex thread/start returned empty thread.id")
	}
	ephemeralRaw, hasEphemeral := threadFields["ephemeral"]
	if !hasEphemeral {
		return "", errors.New("codex thread/start did not confirm thread.ephemeral=true")
	}
	ephemeral, err := decodeStrictJSONBool(ephemeralRaw)
	if err != nil || !ephemeral {
		return "", errors.New("codex thread/start did not confirm thread.ephemeral=true")
	}

	reviewerRaw, hasReviewer := topFields["approvalsReviewer"]
	if !hasReviewer {
		return "", errors.New("codex thread/start returned unexpected approvalsReviewer (expected user)")
	}
	reviewer, err := decodeStrictJSONString(reviewerRaw)
	if err != nil || reviewer != "user" {
		return "", errors.New("codex thread/start returned unexpected approvalsReviewer (expected user)")
	}

	policyRaw, hasPolicy := topFields["approvalPolicy"]
	if !hasPolicy {
		return "", errors.New("codex thread/start returned unexpected approvalPolicy (expected on-request or untrusted)")
	}
	policy, err := decodeStrictJSONString(policyRaw)
	if err != nil || (policy != "on-request" && policy != "untrusted") {
		return "", errors.New("codex thread/start returned unexpected approvalPolicy (expected on-request or untrusted)")
	}

	sandboxRaw, hasSandbox := topFields["sandbox"]
	if !hasSandbox {
		return "", errors.New("codex thread/start missing sandbox object")
	}
	sandboxFields, err := decodeStrictJSONObjectFields(sandboxRaw, []string{"type", "networkAccess"})
	if err != nil {
		return "", errors.New("codex thread/start returned invalid sandbox object")
	}
	sandboxTypeRaw, hasSandboxType := sandboxFields["type"]
	if !hasSandboxType {
		return "", errors.New("codex thread/start returned unexpected sandbox.type (expected readOnly)")
	}
	sandboxType, err := decodeStrictJSONString(sandboxTypeRaw)
	if err != nil || sandboxType != "readOnly" {
		return "", errors.New("codex thread/start returned unexpected sandbox.type (expected readOnly)")
	}
	netAccessRaw, hasNetAccess := sandboxFields["networkAccess"]
	if !hasNetAccess {
		return "", errors.New("codex thread/start did not confirm sandbox.networkAccess=false")
	}
	netAccess, err := decodeStrictJSONBool(netAccessRaw)
	if err != nil || netAccess {
		return "", errors.New("codex thread/start did not confirm sandbox.networkAccess=false")
	}

	cwdRaw, hasCwd := topFields["cwd"]
	if !hasCwd {
		return "", errors.New("codex thread/start returned a cwd outside the authorized workspace")
	}
	cwd, err := decodeStrictJSONString(cwdRaw)
	if err != nil || !matchesCanonicalWorkspace(cwd, canonicalWorkspace) {
		return "", errors.New("codex thread/start returned a cwd outside the authorized workspace")
	}
	return threadID, nil
}

func canonicalizeExistingDir(raw string) (string, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return "", errors.New("workspace path is empty")
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", errors.New("workspace path contains control characters")
		}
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

// matchesCanonicalWorkspace resolves only respCwd verbatim (without TrimSpace)
// via EvalSymlinks and compares it directly against the immutable startup
// canonicalDir (never re-resolving the expected path, preventing dual-resolution
// agreement on a swapped symlink or trailing-space sibling mismatch).
func matchesCanonicalWorkspace(respCwd, immutableCanonicalDir string) bool {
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
	maxCodexTrackedItems = 1024
	maxCodexTrackedTurns = 256
)

var (
	maxCodexPreAckBuffered     = 256
	maxCodexPostBindQueue      = 256
	maxCodexQueueBytes         = 4 * 1024 * 1024 // 4 MiB aggregate pre-ack / post-bind byte budget
	codexTurnStartTimeout      = 30 * time.Second
	codexReconcileStartTimeout = 5 * time.Second
	codexInterruptTimeout      = 5 * time.Second

	// errTurnStartRejected indicates the runtime definitively rejected turn/start
	// (valid JSON-RPC 2.0 error object or pre-send cancellation before dispatch).
	errTurnStartRejected = errors.New("turn start rejected by runtime")
	// errTurnStartAmbiguous indicates an unusable, malformed, empty-turn-id, or
	// ambiguous turn/start failure where the bridge cannot prove no turn started.
	errTurnStartAmbiguous = errors.New("turn start outcome ambiguous")
	// errTurnInterruptAmbiguous indicates turn/interrupt was dispatched to the
	// runtime and timed out or failed ambiguously, so ownership is retained and
	// no duplicate turn/interrupt RPC will be sent for the same runtime turn ID.
	errTurnInterruptAmbiguous = errors.New("codex turn/interrupt outcome ambiguous")
	// errSessionRetired indicates the runtime transport has already claimed
	// fail-closed retirement so callers must retire rather than release turnActive.
	errSessionRetired = errors.New("agent session is retiring")
)

type codexBufferedNotif struct {
	method              string
	params              json.RawMessage
	turnID              string
	recvSeq             uint64
	unreadableCompleted bool
}

// codexStartState encapsulates all mutable state for one turn/start lifecycle
// (pre-ack buffering, post-bind FIFO flushing, and detached reconciliation) so
// stale goroutines can never corrupt a successor turn start.
type codexStartState struct {
	publicTurnID      string
	runtimeTurnID     string
	turnGen           uint64
	releaseWorkerWG   func() // Set only for detached reconcile goroutines holding h.turnWG.
	startDoneCh       chan struct{}
	startDoneOnce     sync.Once
	reconcileDone     chan struct{}
	reconcileDoneOnce sync.Once
	reconcileErr      error

	starting            bool
	flushing            bool
	detached            bool
	cancelRequested     bool
	completionCorrupted bool

	preAckNotifs  []codexBufferedNotif
	preAckCount   int
	preAckBytes   int
	postBindQueue []codexBufferedNotif
	postBindBytes int
}

func (st *codexStartState) closeStartDone() {
	st.startDoneOnce.Do(func() {
		close(st.startDoneCh)
	})
}

func (st *codexStartState) closeReconcileDone() {
	if st.reconcileDone != nil {
		st.reconcileDoneOnce.Do(func() {
			close(st.reconcileDone)
		})
	}
}

type codexInterruptState struct {
	turnGen   uint64
	done      chan struct{}
	err       error
	ambiguous bool
}

const (
	maxCodexFileChangeEntries          = 64
	maxCodexFileChangeSummaryBytes     = 3072
	maxCodexCommandSummaryBytes        = 3072
	maxCodexFileChangeMetaBytes        = 512
	minCodexFileChangeDiffPreviewBytes = 64
	codexTruncatedSuffix               = "\n...[truncated]"
	maxCodexProposalItemsPerTurn       = 256
	maxCodexProposalBytesPerTurn       = 256 * 1024
	maxCodexProposalEntryBytes         = 4096
)

type codexFileChangeSummary struct {
	Title  string
	Detail string
}

type codexCommandExecSummary struct {
	Command string
	Cwd     string
}

type codexItemKind uint8

const (
	codexItemKindUnknown codexItemKind = iota
	codexItemKindFileChange
	codexItemKindCommandExecution
	codexItemKindOther
)

func classifyCodexItemKind(itemType string) codexItemKind {
	switch itemType {
	case "fileChange":
		return codexItemKindFileChange
	case "commandExecution":
		return codexItemKindCommandExecution
	case "":
		return codexItemKindUnknown
	default:
		return codexItemKindOther
	}
}

type codexTrackedItem struct {
	Kind          codexItemKind
	RecvSeq       uint64
	Terminal      bool
	Unpreviewable bool
	FileChange    codexFileChangeSummary
	CommandExec   codexCommandExecSummary
	RetainedBytes int
}

type codexTurnItemCache struct {
	items               map[string]codexTrackedItem
	totalBytes          int
	overflow            bool // sticky per-turn cap overflow (blocks untracked/inline approvals)
	completionCorrupted bool // sticky per-turn malformed/dropped completion (blocks all approvals)
}

type codexApprovalPrepareSnapshot struct {
	captured       bool
	closed         bool
	retiring       bool
	activeStart    *codexStartState
	activeTurnID   string
	activeTurnGen  uint64
	activePublicID string
}

type codexApprovalRevalidate struct {
	kind                 codexItemKind
	itemID               string
	recvSeq              uint64
	hadTracked           bool
	capturedTurnGen      uint64
	capturedPublicTurnID string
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
	mcpLifecycle  *mcpLifecycleCoordinator
	turnWG        sync.WaitGroup

	// outboundSem serializes Codex approval reply enqueue against turn/interrupt
	// enqueue + h.canceledTurns mutation using a context-cancellable 1-buffered
	// semaphore so "accept" can never be enqueued after "turn/interrupt" while
	// CancelTurn still honors its caller deadline on a stalled outbound queue.
	// Lock hierarchy: outboundSem is ALWAYS acquired before mu (never mu -> outboundSem).
	outboundSemOnce sync.Once
	outboundSem     chan struct{}
	synthRecvSeq    atomic.Uint64
	emitter         orderedEventEmitter

	mu                      sync.Mutex
	closed                  bool
	retiring                bool
	threadID                string
	turnCount               int
	turnGen                 uint64
	activeStart             *codexStartState
	activeTurnID            string
	activePublicTurnID      string
	activeTurnGen           uint64
	interrupts              map[string]*codexInterruptState
	interruptOrder          []string
	turnTerminalEmitted     map[[32]byte]struct{}
	turnTerminalOrder       [][32]byte
	canceledTurns           map[string]bool
	canceledTurnOrder       []string
	streamedMessageItems    map[[32]byte]struct{}
	admittedTools           map[[32]byte]bool
	turnStartedEmittedGen   uint64
	streams                 *streamRedactor
	items                   map[string]*codexTurnItemCache
	itemsOverflow           bool
	nextApprovalKey         uint64
	approvalCancels         map[string]map[uint64]context.CancelFunc
	onTransportGone         func()
	onTurnRetire            func(publicTurnID, reason string)
	pendingTurnRetireID     string
	pendingTurnRetireWhy    string
	transportClosedReady    bool
	transportGoneFired      bool
	terminalEmitDone        []chan struct{}
	lastTerminalEmitDone    chan struct{}
	beforeEarlyInterrupt    func() // Optional test hook invoked right before early interruptOnce.
	onInterruptEnqueueEnter func() // Optional test hook invoked right before turn/interrupt startCall.
	afterInterruptReserve   func() // Optional test hook invoked right after ReserveSend before h.mu.Lock in interruptOnce.
	afterFlushNotifEnqueued func() // Optional test hook invoked after a pre-ack flushed notification is enqueued under h.mu.
	beforePermDenyEmitLock  func() // Optional test hook invoked after waitAndMatchActiveApproval before h.mu.Lock in permissions denial.
}

func (h *codexSessionHandle) outboundSemChan() chan struct{} {
	h.outboundSemOnce.Do(func() {
		if h.outboundSem == nil {
			h.outboundSem = make(chan struct{}, 1)
		}
	})
	return h.outboundSem
}

func (h *codexSessionHandle) acquireOutbound(ctx context.Context) bool {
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

func (h *codexSessionHandle) releaseOutbound() {
	<-h.outboundSemChan()
}

func (h *codexSessionHandle) emitTurnIDLocked() string {
	if h.activePublicTurnID != "" {
		return h.activePublicTurnID
	}
	return h.activeTurnID
}

func (h *codexSessionHandle) clearStartLocked(st *codexStartState) {
	if st == nil {
		return
	}
	st.starting = false
	st.flushing = false
	st.preAckNotifs = nil
	st.preAckCount = 0
	st.preAckBytes = 0
	st.postBindQueue = nil
	st.postBindBytes = 0
	st.closeStartDone()
	if h.activeStart == st {
		h.activeStart = nil
	}
}

// OnTransportClosed registers a callback fired once when the child exits
// unexpectedly so the session manager can retire the dead managed session.
// Immediate delivery on late registration happens ONLY after
// transportClosedReady is set (strictly AFTER any EventTurnFailed emission
// has completed), so late registration can never fire ahead of turn.failed.
func (h *codexSessionHandle) OnTransportClosed(fn func()) {
	h.mu.Lock()
	h.onTransportGone = fn
	fire := h.transportClosedReady && !h.transportGoneFired && fn != nil
	if fire {
		h.transportGoneFired = true
	}
	h.mu.Unlock()
	if fire {
		go fn()
	}
}

func (h *codexSessionHandle) markTransportClosedReadyAndFire() {
	h.mu.Lock()
	h.transportClosedReady = true
	var fn func()
	if !h.transportGoneFired && h.onTransportGone != nil {
		h.transportGoneFired = true
		fn = h.onTransportGone
	}
	h.mu.Unlock()
	if fn != nil {
		go fn()
	}
}

func (h *codexSessionHandle) finishTerminalEmit(emitDone chan struct{}) {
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

func (h *codexSessionHandle) emitStreaming(ev BridgeEvent) {
	h.emitter.EnqueueStreaming(bridgeEventSize(ev), func() {
		h.callbacks.Emit(ev)
	})
}

func (h *codexSessionHandle) emitCritical(ev BridgeEvent) {
	h.emitter.EnqueueCritical(func() {
		h.callbacks.Emit(ev)
	})
}

func (h *codexSessionHandle) redactStreamDeltaLocked(streamKind, delta string) string {
	if delta == "" {
		return ""
	}
	if h.streams == nil {
		h.streams = newStreamRedactor(h.redactor)
	}
	return h.streams.Delta(streamKind, delta)
}

func (h *codexSessionHandle) flushStreamsLocked(emitTurnID string) {
	if h.streams == nil {
		return
	}
	for _, key := range []string{"reasoning_summary", "reasoning_text"} {
		if tail := h.streams.Flush(key); tail != "" && emitTurnID != "" {
			h.emitCritical(BridgeEvent{
				SessionID:    h.sessionID,
				TurnID:       emitTurnID,
				Type:         EventReasoningDelta,
				StreamSource: key,
				Payload: mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: tail}),
			})
		}
	}
	if tail := h.streams.Flush("message"); tail != "" && emitTurnID != "" {
		h.emitCritical(BridgeEvent{
			SessionID:    h.sessionID,
			TurnID:       emitTurnID,
			Type:         EventMessageDelta,
			StreamSource: "message",
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: tail}),
		})
	}
	h.streams = nil
}

func (h *codexSessionHandle) waitPriorEmits(ctx context.Context) bool {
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

// dispatchOrderedTerminalEmitLocked enqueues fn onto the handle's single FIFO
// event emitter while holding h.mu and tracks its completion channel in BOTH
// h.terminalEmitDone and h.lastTerminalEmitDone so every streaming and terminal
// event executes strictly in FIFO order off readLoop and exit/retirement waits
// for all queued emits before firing OnTransportClosed. Caller MUST hold h.mu.
func (h *codexSessionHandle) dispatchOrderedTerminalEmitLocked(fn func()) chan struct{} {
	emitDone := make(chan struct{})
	h.terminalEmitDone = append(h.terminalEmitDone, emitDone)
	h.lastTerminalEmitDone = emitDone
	h.emitter.EnqueueCritical(func() {
		defer h.finishTerminalEmit(emitDone)
		if fn != nil {
			fn()
		}
	})
	return emitDone
}

// enqueueScopedRetireLocked marks the handle retiring and schedules any
// registered scoped-retirement or transport-closed callback through
// h.emitter.EnqueueCritical while holding h.mu so a successor's retirement can
// NEVER overtake a pending prior turn's terminal callback on the single FIFO
// emitter. Caller MUST hold h.mu.
func (h *codexSessionHandle) enqueueScopedRetireLocked(pubID, reason string) {
	h.retiring = true
	if h.transportGoneFired {
		return
	}
	if h.onTurnRetire != nil {
		h.transportGoneFired = true
		fireTurn := h.onTurnRetire
		h.emitter.EnqueueCritical(func() {
			fireTurn(pubID, reason)
		})
	} else if h.onTransportGone != nil {
		h.transportGoneFired = true
		fireGone := h.onTransportGone
		h.emitter.EnqueueCritical(func() {
			h.mu.Lock()
			h.transportClosedReady = true
			h.mu.Unlock()
			go fireGone()
		})
	} else {
		h.pendingTurnRetireID = pubID
		h.pendingTurnRetireWhy = reason
	}
}

func (h *codexSessionHandle) waitTerminalEmits() {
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

func codexExitCodeAndMsg(err error) (code, msg string) {
	if errors.Is(err, errInvalidJSONRPCVersion) {
		return "protocol_error", "codex app-server returned an unsupported jsonrpc version"
	}
	if errors.Is(err, errMalformedRPCResponse) {
		return "protocol_error", "codex app-server returned a malformed json-rpc response"
	}
	if errors.Is(err, errDuplicateRPCRequestID) {
		return "protocol_error", "codex app-server sent a duplicate in-flight json-rpc request id"
	}
	return "process_exited", "codex app-server subprocess exited unexpectedly"
}

func resolveCodexTransportCause(rpc *stdioRPCClient, initial error) (code, msg string, cause error) {
	cause = initial
	if rpc != nil {
		te := rpc.TransportErr()
		if isProtocolCauseError(te) {
			cause = te
		} else if !isProtocolCauseError(cause) {
			// Allow readLoop to finish draining any already-buffered stdout
			// protocol error (e.g. invalid jsonrpc version flushed right before
			// child exit) before classifying as generic process_exited.
			rpc.WaitReadDone(500 * time.Millisecond)
			if te2 := rpc.TransportErr(); te2 != nil && (cause == nil || isProtocolCauseError(te2)) {
				cause = te2
			}
		}
	}
	code, msg = codexExitCodeAndMsg(cause)
	return code, msg, cause
}

// OnTurnTransportRetire registers a turn-scoped retirement callback invoked
// when an active turn/start requires fail-closed retirement, handing the owning
// publicTurnID to SessionManager so retirement is verified under m.mu -> sess.mu.
func (h *codexSessionHandle) OnTurnTransportRetire(fn func(publicTurnID, reason string)) {
	h.mu.Lock()
	h.onTurnRetire = fn
	if h.retiring && h.pendingTurnRetireWhy != "" && !h.transportGoneFired && fn != nil {
		h.transportGoneFired = true
		fireID := h.pendingTurnRetireID
		fireWhy := h.pendingTurnRetireWhy
		h.emitter.EnqueueCritical(func() {
			fn(fireID, fireWhy)
		})
	}
	h.mu.Unlock()
}

func decodeCodexTurnStart(res rpcCallResult) (string, error) {
	if res.err != nil {
		var rErr *rpcError
		if errors.As(res.err, &rErr) {
			return "", fmt.Errorf("%w: codex turn/start rejected", errTurnStartRejected)
		}
		return "", fmt.Errorf("%w: codex turn/start failed", errTurnStartAmbiguous)
	}
	trimmed := bytes.TrimSpace(res.result)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", fmt.Errorf("%w: codex turn/start returned invalid response", errTurnStartAmbiguous)
	}
	fields, err := decodeStrictJSONObjectFields(trimmed, []string{"turn"})
	if err != nil {
		return "", fmt.Errorf("%w: codex turn/start returned invalid response", errTurnStartAmbiguous)
	}
	turnRaw, hasTurn := fields["turn"]
	if !hasTurn {
		return "", fmt.Errorf("%w: codex turn/start missing turn object", errTurnStartAmbiguous)
	}
	turnFields, err := decodeStrictJSONObjectFields(turnRaw, []string{"id"})
	if err != nil {
		return "", fmt.Errorf("%w: codex turn/start returned invalid turn object", errTurnStartAmbiguous)
	}
	idRaw, hasID := turnFields["id"]
	if !hasID {
		return "", fmt.Errorf("%w: codex turn/start missing turn.id", errTurnStartAmbiguous)
	}
	tidRaw, err := decodeStrictJSONString(idRaw)
	if err != nil {
		return "", fmt.Errorf("%w: codex turn/start returned invalid turn.id", errTurnStartAmbiguous)
	}
	if tidRaw == "" {
		return "", fmt.Errorf("%w: codex turn/start returned empty turn.id", errTurnStartAmbiguous)
	}
	return tidRaw, nil
}

type codexTerminalKind int

const (
	codexTerminalNone codexTerminalKind = iota
	codexTerminalValid
	codexTerminalMalformed
)

func parseCodexTurnCompleted(params json.RawMessage) (status string, turnErr *codexTurnError, ok bool) {
	fields, err := decodeStrictJSONObjectFields(params, []string{"threadId", "turn"})
	if err != nil {
		return "", nil, false
	}
	turnRaw, hasTurn := fields["turn"]
	if !hasTurn {
		return "", nil, false
	}
	turnFields, err := decodeStrictJSONObjectFields(turnRaw, []string{"id", "status", "error"})
	if err != nil {
		return "", nil, false
	}
	// Per Codex TurnStatus.ts: status MUST be a non-null terminal string in
	// {"completed", "interrupted", "failed"}; missing, null, "inProgress", or
	// unknown values are malformed and fail closed.
	statusRaw, hasStatus := turnFields["status"]
	if !hasStatus {
		return "", nil, false
	}
	s, sErr := decodeStrictJSONString(statusRaw)
	if sErr != nil {
		return "", nil, false
	}
	switch s {
	case "completed", "interrupted", "failed":
		status = s
	default:
		return "", nil, false
	}
	if errRaw, hasErr := turnFields["error"]; hasErr {
		trimmed := bytes.TrimSpace(errRaw)
		if !bytes.Equal(trimmed, []byte("null")) {
			te, okErr := parseCodexTurnErrorObject(trimmed)
			if !okErr {
				return "", nil, false
			}
			turnErr = te
		}
	}
	return status, turnErr, true
}

func parseCodexTurnErrorObject(raw json.RawMessage) (*codexTurnError, bool) {
	fields, err := decodeStrictJSONObjectFields(raw, []string{"message", "codexErrorInfo", "additionalDetails"})
	if err != nil {
		return nil, false
	}
	msgRaw, hasMsg := fields["message"]
	if !hasMsg {
		return nil, false
	}
	msg, err := decodeStrictJSONString(msgRaw)
	if err != nil {
		return nil, false
	}
	te := &codexTurnError{Message: msg}
	if infoRaw, hasInfo := fields["codexErrorInfo"]; hasInfo {
		te.CodexErrorInfo = append(json.RawMessage(nil), bytes.TrimSpace(infoRaw)...)
	}
	if detailsRaw, hasDetails := fields["additionalDetails"]; hasDetails {
		trimmed := bytes.TrimSpace(detailsRaw)
		if !bytes.Equal(trimmed, []byte("null")) {
			d, dErr := decodeStrictJSONString(trimmed)
			if dErr != nil {
				return nil, false
			}
			te.AdditionalDetails = d
		}
	}
	return te, true
}

// parseCodexErrorNotification validates Codex ErrorNotification.ts strictly:
// requires an explicit boolean "willRetry" AND a non-null "error" object
// carrying a string "message". Missing or wrong-type fields are treated as
// malformed non-terminal so they never prematurely terminate a turn or discard
// queued notifications.
func parseCodexErrorNotification(params json.RawMessage) (willRetry bool, turnErr *codexTurnError, ok bool) {
	fields, err := decodeStrictJSONObjectFields(params, []string{"threadId", "turnId", "willRetry", "error"})
	if err != nil {
		return false, nil, false
	}
	wrRaw, hasWR := fields["willRetry"]
	if !hasWR {
		return false, nil, false
	}
	switch string(bytes.TrimSpace(wrRaw)) {
	case "true":
		willRetry = true
	case "false":
		willRetry = false
	default:
		return false, nil, false
	}
	errRaw, hasErr := fields["error"]
	if !hasErr {
		return false, nil, false
	}
	te, okErr := parseCodexTurnErrorObject(errRaw)
	if !okErr {
		return false, nil, false
	}
	return willRetry, te, true
}

func classifyCodexTerminalNotification(method string, params json.RawMessage) codexTerminalKind {
	switch method {
	case "turn/completed":
		if _, _, ok := parseCodexTurnCompleted(params); ok {
			return codexTerminalValid
		}
		return codexTerminalMalformed
	case "error":
		willRetry, _, ok := parseCodexErrorNotification(params)
		if ok && !willRetry {
			return codexTerminalValid
		}
		return codexTerminalNone
	default:
		return codexTerminalNone
	}
}

// bindAndFlushStart binds result.turn.id exclusively onto st, flushes ALL
// matching pre-ack notifications in strict FIFO order (committing terminal
// transitions under h.mu before releasing flush ownership so readLoop can never
// overtake a buffered terminal event), and fails closed by claiming retirement
// before emitting on any unusable reply, malformed completion, or overflow.
func (h *codexSessionHandle) bindAndFlushStart(st *codexStartState, res rpcCallResult) (turnID string, cancelEarly bool, err error) {
	turnID, decErr := decodeCodexTurnStart(res)
	if decErr != nil {
		// On an unsupported "jsonrpc" version in turn/start reply, classify as
		// protocol_error (NOT process_exited!), fail activeStart once, and tear
		// down the misbehaving child transport cleanly.
		if res.err != nil && errors.Is(res.err, errInvalidJSONRPCVersion) {
			h.mu.Lock()
			if !h.closed && !h.retiring && h.activeStart == st {
				h.failTransportExitLocked(st, "protocol_error", "codex app-server returned an unsupported jsonrpc version")
				return "", false, fmt.Errorf("%w: %w", errSessionRetired, errInvalidJSONRPCVersion)
			}
			h.clearStartLocked(st)
			h.mu.Unlock()
			return "", false, fmt.Errorf("%w: %w", errSessionRetired, errInvalidJSONRPCVersion)
		}
		// On a transport failure/EOF/child exit OR correlated fatal protocol error
		// (res.err != nil and NOT a definitive JSON-RPC error response; excluding
		// non-fatal malformed replies only when transportErr == nil), coordinate
		// atomically with handleProcessExit via failTransportExitLocked so
		// EventTurnFailed is emitted for st.publicTurnID EXACTLY ONCE before
		// OnTransportClosed!
		h.mu.Lock()
		rpc := h.rpc
		h.mu.Unlock()
		transportErr := rpc.TransportErr()
		if res.err != nil && !errors.Is(decErr, errTurnStartRejected) && (!errors.Is(res.err, errMalformedRPCResponse) || transportErr != nil) {
			initialCause := res.err
			if isProtocolCauseError(transportErr) || (!isProtocolCauseError(initialCause) && transportErr != nil) {
				initialCause = transportErr
			}
			code, msg, _ := resolveCodexTransportCause(rpc, initialCause)
			h.mu.Lock()
			if !h.closed && !h.retiring && h.activeStart == st {
				h.failTransportExitLocked(st, code, msg)
				return "", false, errSessionRetired
			}
			h.clearStartLocked(st)
			h.mu.Unlock()
			return "", false, errSessionRetired
		}
		pubID := st.publicTurnID
		h.mu.Lock()
		owns := h.activeStart == st
		alreadyRetiring := h.retiring
		alreadyClosed := h.closed
		if owns && !errors.Is(decErr, errTurnStartRejected) && !h.closed && !h.retiring {
			h.enqueueScopedRetireLocked(pubID, "turn_start_ambiguous")
		}
		h.clearStartLocked(st)
		h.mu.Unlock()
		// If reply/exit retirement already claimed this successor turn, return
		// errSessionRetired even on a definitive RPC rejection so SessionManager
		// does not clear sess.turnActive and drop the retiring turn.failed event.
		if alreadyRetiring || alreadyClosed {
			return "", false, errSessionRetired
		}
		return "", false, decErr
	}

	h.mu.Lock()
	if h.closed || h.retiring || h.activeStart != st {
		isRetiring := h.retiring
		h.clearStartLocked(st)
		h.mu.Unlock()
		if isRetiring {
			return "", false, errSessionRetired
		}
		return "", false, ErrSessionClosed
	}
	st.runtimeTurnID = turnID
	st.starting = false
	cancelEarly = st.cancelRequested
	// Unconditionally evict any prior terminal/cancel/interrupt record for
	// turnID BEFORE applying this turn's cancelEarly fence so a successor turn
	// canceled before start ack never inherits a prior turn's cached interrupt!
	h.evictTurnTerminalLocked(turnID)
	h.evictTurnCancelStateLocked(turnID)
	if cancelEarly {
		h.markTurnCanceledLocked(turnID)
	}
	h.activeTurnID = turnID
	h.activePublicTurnID = st.publicTurnID
	h.activeTurnGen = st.turnGen
	h.admittedTools = nil
	h.streams = nil
	if st.completionCorrupted {
		if cache := h.ensureTurnItemCacheLocked(turnID); cache != nil {
			cache.overflow = true
			cache.completionCorrupted = true
		}
		st.completionCorrupted = false
	}
	// Preserve strict FIFO ordering across both matching turn notifications and
	// any unreadable/duplicate-ID turn/completed notifications that arrived
	// while turn/start was in flight.
	var buffered []codexBufferedNotif
	bufferedBytes := 0
	for i, n := range st.preAckNotifs {
		st.preAckNotifs[i] = codexBufferedNotif{}
		if n.turnID == turnID || n.unreadableCompleted {
			if n.unreadableCompleted {
				n.turnID = turnID
			}
			buffered = append(buffered, n)
			bufferedBytes += len(n.params)
		}
	}
	st.preAckNotifs = nil
	st.preAckCount = 0
	st.preAckBytes = 0
	if len(buffered) > maxCodexPostBindQueue || bufferedBytes > maxCodexQueueBytes {
		emitTurnID := h.emitTurnIDLocked()
		h.failOverflowLocked(st, emitTurnID)
		return "", false, fmt.Errorf("%w: codex notification buffer overflow", errTurnStartAmbiguous)
	}
	st.postBindQueue = buffered
	st.postBindBytes = bufferedBytes
	st.flushing = len(buffered) > 0
	if !st.flushing {
		if h.activeStart == st {
			h.activeStart = nil
		}
		// Wake waiting approval handlers immediately only when there are no
		// buffered pre-ack notifications to flush first.
		st.closeStartDone()
	}
	emitTurnID := h.emitTurnIDLocked()
	h.mu.Unlock()

	// Drain ALL matching pre-ack and post-bind queued notifications for st in
	// strict FIFO order BEFORE closing st.startDoneCh to wake waiting approval
	// handlers, so turn.started, tool.started, and fileChange proposals always
	// precede approval.requested. For terminal notifications, commit
	// markTurnTerminalLocked (and claim retirement on malformed completions)
	// UNDER h.mu BEFORE clearing st.flushing / h.activeStart.
	if len(buffered) > 0 {
		for {
			h.mu.Lock()
			if h.closed || h.retiring {
				st.flushing = false
				st.postBindQueue = nil
				st.postBindBytes = 0
				if h.activeStart == st {
					h.activeStart = nil
				}
				st.closeStartDone()
				h.mu.Unlock()
				break
			}
			if len(st.postBindQueue) == 0 {
				st.flushing = false
				st.postBindQueue = nil
				st.postBindBytes = 0
				if h.activeStart == st {
					h.activeStart = nil
				}
				// Close st.startDoneCh via the single FIFO emitter without blocking
				// StartTurn so buffered turn.started/tool.started strictly precede
				// waiting approvals while synchronous StartTurn inside a prior turn's
				// terminal Emit callback can never self-deadlock on h.emitter.
				h.emitter.EnqueueCritical(func() {
					st.closeStartDone()
				})
				h.mu.Unlock()
				break
			}
			item := st.postBindQueue[0]
			st.postBindQueue[0] = codexBufferedNotif{}
			st.postBindQueue = st.postBindQueue[1:]
			if len(st.postBindQueue) == 0 {
				st.postBindQueue = nil
			}
			st.postBindBytes -= len(item.params)
			if st.postBindBytes < 0 {
				st.postBindBytes = 0
			}
			termKind := codexTerminalMalformed
			if !item.unreadableCompleted {
				termKind = classifyCodexTerminalNotification(item.method, item.params)
			}
			if termKind == codexTerminalValid {
				shouldEmit := h.markTurnTerminalLocked(item.turnID)
				st.flushing = false
				st.postBindQueue = nil
				st.postBindBytes = 0
				if h.activeStart == st {
					h.activeStart = nil
				}
				if shouldEmit {
					h.flushStreamsLocked(emitTurnID)
					methodCopy := item.method
					paramsCopy := append(json.RawMessage(nil), item.params...)
					h.dispatchOrderedTerminalEmitLocked(func() {
						defer st.closeStartDone()
						h.emitValidatedTerminalNotification(methodCopy, paramsCopy, emitTurnID)
					})
				} else {
					h.emitter.EnqueueCritical(func() {
						st.closeStartDone()
					})
				}
				h.mu.Unlock()
				if st.releaseWorkerWG != nil {
					st.releaseWorkerWG()
				}
				break
			}
			if termKind == codexTerminalMalformed {
				h.failMalformedTurnCompletedLocked(st, item.turnID, emitTurnID)
				break
			}
			// Enqueue the dequeued non-terminal notification onto h.emitter WHILE
			// STILL HOLDING h.mu so a concurrent readLoop overflow can NEVER
			// enqueue turn.failed ahead of this already-dequeued notification!
			h.dispatchNonTerminalNotificationLocked(item.method, item.params, item.turnID, emitTurnID, item.recvSeq)
			hook := h.afterFlushNotifEnqueued
			h.mu.Unlock()

			if st.releaseWorkerWG != nil {
				st.releaseWorkerWG()
			}
			if hook != nil {
				hook()
			}
		}
	}

	return turnID, cancelEarly, nil
}

// failMalformedTurnCompletedLocked atomically claims transport retirement and
// marks the turn terminal BEFORE unlocking and emitting EventTurnFailed so
// SessionManager can never admit a successor turn onto a dying transport.
// Caller MUST hold h.mu; this method unlocks h.mu.
func (h *codexSessionHandle) failMalformedTurnCompletedLocked(st *codexStartState, runtimeTurnID, emitTurnID string) {
	wasClosed := h.closed
	h.retiring = true
	h.closed = true
	if runtimeTurnID == "" {
		runtimeTurnID = h.activeTurnID
	}
	if emitTurnID == "" {
		emitTurnID = h.emitTurnIDLocked()
	}
	if emitTurnID == "" && st != nil {
		emitTurnID = st.publicTurnID
	}
	shouldEmit := !wasClosed && emitTurnID != ""
	if runtimeTurnID != "" {
		shouldEmit = shouldEmit && h.markTurnTerminalLocked(runtimeTurnID)
	}
	h.clearStartLocked(st)
	cancels := h.takeApprovalCancelsLocked()
	rpc := h.rpc
	var releaseWG func()
	if st != nil {
		releaseWG = st.releaseWorkerWG
	}
	var emitDone chan struct{}
	if shouldEmit {
		h.flushStreamsLocked(emitTurnID)
		emitDone = h.dispatchOrderedTerminalEmitLocked(func() {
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
					Code:    "invalid_turn_completed",
					Message: "codex returned an invalid turn completion notification",
				}),
			})
		})
	} else {
		emitDone = h.lastTerminalEmitDone
	}
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if releaseWG != nil {
		releaseWG()
	}
	go func() {
		if emitDone != nil {
			<-emitDone
		}
		h.waitTerminalEmits()
		if rpc != nil {
			_ = rpc.Close(context.Background())
		}
		if !wasClosed {
			h.markTransportClosedReadyAndFire()
		}
	}()
}

// failOverflowLocked transitions the session to closed/retired fail-closed when
// pre-ack or post-bind notification queues reach capacity so a terminal
// notification can never be silently dropped leaving the session wedged.
// Caller MUST hold h.mu; this method unlocks h.mu before emitting/retiring.
func (h *codexSessionHandle) failOverflowLocked(st *codexStartState, emitTurnID string) {
	wasClosed := h.closed
	h.retiring = true
	h.closed = true
	turnID := h.activeTurnID
	if emitTurnID == "" {
		emitTurnID = h.emitTurnIDLocked()
	}
	if emitTurnID == "" && st != nil {
		emitTurnID = st.publicTurnID
	}
	shouldEmit := !wasClosed && emitTurnID != ""
	if turnID != "" {
		shouldEmit = shouldEmit && h.markTurnTerminalLocked(turnID)
	}
	h.clearStartLocked(st)
	cancels := h.takeApprovalCancelsLocked()
	rpc := h.rpc
	var releaseWG func()
	if st != nil {
		releaseWG = st.releaseWorkerWG
	}
	var emitDone chan struct{}
	if shouldEmit {
		h.flushStreamsLocked(emitTurnID)
		emitDone = h.dispatchOrderedTerminalEmitLocked(func() {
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
					Code:    "notification_buffer_overflow",
					Message: "codex notification buffer exceeded capacity",
				}),
			})
		})
	} else {
		emitDone = h.lastTerminalEmitDone
	}
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if releaseWG != nil {
		releaseWG()
	}
	go func() {
		if emitDone != nil {
			<-emitDone
		}
		h.waitTerminalEmits()
		if rpc != nil {
			_ = rpc.Close(context.Background())
		}
		if !wasClosed {
			h.markTransportClosedReadyAndFire()
		}
	}()
}

func (h *codexSessionHandle) StartTurn(ctx context.Context, req TurnStartRequest) (string, error) {
	st := &codexStartState{
		publicTurnID: strings.TrimSpace(req.TurnID),
		startDoneCh:  make(chan struct{}),
		starting:     true,
	}

	h.mu.Lock()
	if h.closed || h.retiring {
		h.mu.Unlock()
		return "", ErrSessionClosed
	}
	if h.activeStart != nil || h.activeTurnID != "" {
		h.mu.Unlock()
		return "", ErrTurnInProgress
	}
	threadID := h.threadID
	rpc := h.rpc
	isFirstTurn := h.turnCount == 0
	h.turnGen++
	st.turnGen = h.turnGen
	h.activeStart = st
	var effectiveCtx json.RawMessage
	if len(bytes.TrimSpace(req.Context)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Context), []byte("null")) {
		effectiveCtx = req.Context
	} else if isFirstTurn {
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

	// Bound BOTH outbound stdin enqueue and awaiting the turn/start RPC reply
	// under codexTurnStartTimeout so a child that stops reading stdin cannot
	// hang a connected StartTurn indefinitely. Keep startTimeoutTimer separate
	// from ctx.Done() so caller disconnects deterministically enter detached
	// reconciliation without racing a derived context in select.
	startTimer := time.NewTimer(codexTurnStartTimeout)
	defer startTimer.Stop()

	enqueueCtx, cancelEnqueue := context.WithTimeout(ctx, codexTurnStartTimeout)
	rpcKey, resCh, startErr := rpc.startCall(enqueueCtx, "turn/start", params)
	cancelEnqueue()
	if startErr != nil {
		callerCanceledBeforeDispatch := ctx.Err() != nil && (errors.Is(startErr, context.Canceled) || errors.Is(startErr, context.DeadlineExceeded))
		transportErr := rpc.TransportErr()
		if errors.Is(startErr, errTransportClosed) || transportErr != nil {
			cause := startErr
			if transportErr != nil {
				cause = transportErr
			}
			code, msg, _ := resolveCodexTransportCause(rpc, cause)
			h.mu.Lock()
			if !h.closed && !h.retiring && h.activeStart == st {
				h.failTransportExitLocked(st, code, msg)
				return "", errSessionRetired
			}
			h.clearStartLocked(st)
			h.mu.Unlock()
			return "", errSessionRetired
		}
		h.mu.Lock()
		alreadyRetiring := h.retiring || h.closed
		h.mu.Unlock()
		if !callerCanceledBeforeDispatch && !alreadyRetiring {
			h.retireTransportIfStartOwns(st, "turn_start_failed")
		}
		h.mu.Lock()
		h.clearStartLocked(st)
		h.mu.Unlock()
		if alreadyRetiring {
			return "", errSessionRetired
		}
		if callerCanceledBeforeDispatch {
			return "", fmt.Errorf("%w: codex turn/start canceled before dispatch", errTurnStartRejected)
		}
		return "", fmt.Errorf("%w: codex turn/start failed", errTurnStartAmbiguous)
	}
	// Commit first-turn counter strictly AFTER prompt enqueue succeeded so a
	// pre-dispatch cancel preserves initialContext for the next turn.
	h.mu.Lock()
	h.turnCount++
	h.mu.Unlock()

	completeStart := func(res rpcCallResult) (string, error) {
		turnID, cancelEarly, err := h.bindAndFlushStart(st, res)
		if err != nil {
			return "", err
		}
		if cancelEarly {
			h.mu.Lock()
			stillActive := !h.closed && !h.retiring && h.activeTurnID == turnID && h.activeTurnGen == st.turnGen && !h.isTurnTerminalLocked(turnID)
			hook := h.beforeEarlyInterrupt
			h.mu.Unlock()
			if stillActive {
				if hook != nil {
					hook()
				}
				earlyCtx := h.sessionCtx
				if earlyCtx == nil {
					earlyCtx = context.Background()
				}
				if err := h.interruptOnce(earlyCtx, turnID, st.turnGen, st.publicTurnID); err != nil {
					if errors.Is(err, errNoActiveTurn) {
						// Turn completed cleanly before interruptOnce acquired h.mu;
						// cancel arrived too late for an already-completed turn.
						return turnID, nil
					}
					h.retireTransportIfTurnOwns(turnID, st.turnGen, st.publicTurnID, "turn_cancel_failed")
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
		// disconnects mid-request. Attach detached reconciliation strictly to
		// this start state `st` so it can never touch a successor turn start.
		h.mu.Lock()
		if h.closed || h.retiring || h.activeStart != st {
			isRetiring := h.retiring
			h.clearStartLocked(st)
			h.mu.Unlock()
			if isRetiring {
				return "", errSessionRetired
			}
			return "", ctx.Err()
		}
		var releaseOnce sync.Once
		releaseTurnWG := func() {
			releaseOnce.Do(func() {
				h.turnWG.Done()
			})
		}
		st.cancelRequested = true
		st.detached = true
		st.reconcileDone = make(chan struct{})
		st.releaseWorkerWG = releaseTurnWG
		h.turnWG.Add(1)
		h.mu.Unlock()

		go func(st *codexStartState) {
			defer releaseTurnWG()
			var recErr error
			defer func() {
				h.mu.Lock()
				st.reconcileErr = recErr
				h.clearStartLocked(st)
				h.mu.Unlock()
				st.closeReconcileDone()
			}()

			timer := time.NewTimer(codexReconcileStartTimeout)
			defer timer.Stop()
			select {
			case res := <-resCh:
				turnID, _, bindErr := h.bindAndFlushStart(st, res)
				if bindErr != nil {
					if errors.Is(bindErr, errTurnStartRejected) {
						// Valid JSON-RPC 2.0 error: Codex definitively refused to launch a turn.
						return
					}
					// Unusable/malformed/empty/ambiguous reply: bindAndFlushStart already retired transport if owned.
					recErr = bindErr
					return
				}

				h.mu.Lock()
				stillActive := !h.closed && !h.retiring && h.activeTurnID == turnID && h.activeTurnGen == st.turnGen && !h.isTurnTerminalLocked(turnID)
				h.mu.Unlock()
				if !stillActive {
					return
				}
				reconcileCtx := h.sessionCtx
				if reconcileCtx == nil {
					reconcileCtx = context.Background()
				}
				if err := h.interruptOnceWithRelease(reconcileCtx, turnID, st.turnGen, st.publicTurnID, releaseTurnWG); err != nil {
					if errors.Is(err, errNoActiveTurn) {
						// Turn completed cleanly between stillActive check and interruptOnce.
						return
					}
					recErr = err
					// Retire transport ONLY if this exact (turnID, turnGen, publicTurnID)
					// still owns the session (never killing a successor turn that reused turnID).
					h.retireTransportIfTurnOwns(turnID, st.turnGen, st.publicTurnID, "turn_cancel_failed")
					return
				}
			case <-h.sessionCtx.Done():
				recErr = ErrSessionClosed
			case <-timer.C:
				rpc.cancelPending(rpcKey)
				recErr = errors.New("codex turn/start reconciliation timed out")
				h.retireTransportIfStartOwns(st, "turn_start_reconcile_timeout")
			}
		}(st)

		return "", ctx.Err()

	case <-startTimer.C:
		// Check resCh non-blockingly AND check recorded transport failure first so
		// an already-delivered EOF/transport failure is handled cleanly via
		// failTransportExitLocked instead of silently clearing activeStart on a
		// deadline tie!
		select {
		case res := <-resCh:
			return completeStart(res)
		default:
		}
		if transportErr := rpc.TransportErr(); transportErr != nil {
			rpc.cancelPending(rpcKey)
			code, msg, _ := resolveCodexTransportCause(rpc, transportErr)
			h.mu.Lock()
			if !h.closed && !h.retiring && h.activeStart == st {
				h.failTransportExitLocked(st, code, msg)
				return "", errSessionRetired
			}
			h.clearStartLocked(st)
			h.mu.Unlock()
			return "", errSessionRetired
		}
		// codexTurnStartTimeout expired while caller ctx was still connected.
		rpc.cancelPending(rpcKey)
		h.retireTransportIfStartOwns(st, "turn_start_timeout")
		h.mu.Lock()
		h.clearStartLocked(st)
		h.mu.Unlock()
		return "", fmt.Errorf("%w: codex turn/start timed out", errTurnStartAmbiguous)

	case <-rpc.done:
		select {
		case res := <-resCh:
			return completeStart(res)
		default:
		}
		code, msg, _ := resolveCodexTransportCause(rpc, rpc.TransportErr())
		h.mu.Lock()
		if !h.closed && !h.retiring && h.activeStart == st {
			h.failTransportExitLocked(st, code, msg)
			return "", errSessionRetired
		}
		h.clearStartLocked(st)
		h.mu.Unlock()
		return "", errSessionRetired
	}
}

func (h *codexSessionHandle) retireTransportIfTurnOwns(turnID string, expectedGen uint64, expectedPublicTurnID, reason string) {
	h.mu.Lock()
	if !h.closed && !h.retiring &&
		h.activeStart == nil &&
		h.activeTurnID == turnID &&
		h.activeTurnGen == expectedGen &&
		h.activePublicTurnID == expectedPublicTurnID &&
		!h.isTurnTerminalLocked(turnID) {
		h.enqueueScopedRetireLocked(h.activePublicTurnID, reason)
	}
	h.mu.Unlock()
}

func (h *codexSessionHandle) retireTransportIfStartOwns(st *codexStartState, reason string) {
	h.mu.Lock()
	if !h.closed && !h.retiring && h.activeStart == st {
		h.enqueueScopedRetireLocked(st.publicTurnID, reason)
	}
	h.mu.Unlock()
}

// interruptOnce sends at most one turn/interrupt RPC per exact runtimeTurnID.
// Concurrent or subsequent callers for the same runtimeTurnID join the single
// in-flight/completed interrupt result. Before creating a new entry, it verifies
// under h.mu that turnID still owns h.activeTurnID so a stale cancel after cache
// eviction can never send a stale turn/interrupt. Once dispatched, even on
// timeout or ambiguous error, ownership is retained (recorded as ambiguous) so
// no second turn/interrupt RPC can ever be sent for the same turn ID.
func (h *codexSessionHandle) interruptOnce(ctx context.Context, turnID string, targetGen uint64, targetPublicTurnID string) error {
	return h.interruptOnceWithRelease(ctx, turnID, targetGen, targetPublicTurnID, nil)
}

func (h *codexSessionHandle) interruptOnceWithRelease(ctx context.Context, turnID string, targetGen uint64, targetPublicTurnID string, releaseWG func()) error {
	h.mu.Lock()
	if existing, ok := h.interrupts[turnID]; ok && existing.turnGen == targetGen {
		h.mu.Unlock()
		select {
		case <-existing.done:
			return existing.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if h.closed || h.retiring || h.activeTurnID != turnID || h.activeTurnGen != targetGen ||
		(targetPublicTurnID != "" && h.activePublicTurnID != targetPublicTurnID) || h.isTurnTerminalLocked(turnID) {
		h.mu.Unlock()
		return errNoActiveTurn
	}
	if len(h.interruptOrder) >= maxCodexTrackedTurns {
		oldest := h.interruptOrder[0]
		h.interruptOrder = h.interruptOrder[1:]
		delete(h.interrupts, oldest)
	}
	is := &codexInterruptState{turnGen: targetGen, done: make(chan struct{})}
	h.interrupts[turnID] = is
	h.interruptOrder = append(h.interruptOrder, turnID)
	threadID := h.threadID
	rpc := h.rpc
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

	// Acquire context-cancellable outboundSem around turn/interrupt enqueue +
	// h.canceledTurns[turnID] mutation so no concurrent Codex approval handler
	// can enqueue "accept" on rpc.outCh after "turn/interrupt" is enqueued.
	if !h.acquireOutbound(callCtx) {
		retErr := callCtx.Err()
		h.mu.Lock()
		is.err = retErr
		if h.interrupts[turnID] == is {
			delete(h.interrupts, turnID)
		}
		h.mu.Unlock()
		close(is.done)
		return retErr
	}
	if hook := h.onInterruptEnqueueEnter; hook != nil {
		hook()
	}

	// Reserve send capacity BEFORE acquiring h.mu so we can atomically revalidate
	// exact turn ownership (runtimeTurnID + turnGen + publicTurnID), enqueue
	// turn/interrupt non-blockingly, and fence h.canceledTurns inside ONE h.mu lock!
	res, resErr := rpc.ReserveSend(callCtx)
	if resErr != nil {
		preDispatchCancel := errors.Is(resErr, context.Canceled) || errors.Is(resErr, context.DeadlineExceeded)
		retErr := errTurnInterruptAmbiguous
		if preDispatchCancel {
			retErr = resErr
		}
		h.mu.Lock()
		stale := h.closed || h.retiring || h.activeTurnID != turnID || h.activeTurnGen != targetGen ||
			(targetPublicTurnID != "" && h.activePublicTurnID != targetPublicTurnID) || h.isTurnTerminalLocked(turnID)
		if stale && !preDispatchCancel {
			retErr = errNoActiveTurn
		}
		is.err = retErr
		var cancels []context.CancelFunc
		if preDispatchCancel || stale {
			if h.interrupts[turnID] == is {
				delete(h.interrupts, turnID)
			}
		} else {
			is.ambiguous = true
			h.markTurnCanceledLocked(turnID)
			cancels = h.takeTurnApprovalCancelsLocked(turnID)
		}
		h.mu.Unlock()
		h.releaseOutbound()
		for _, fn := range cancels {
			fn()
		}
		close(is.done)
		return retErr
	}

	if hook := h.afterInterruptReserve; hook != nil {
		hook()
	}

	h.mu.Lock()
	// Recheck caller cancellation/deadline right under h.mu immediately before
	// committing startCallReserved so an expired cancel request NEVER enqueues
	// turn/interrupt or retires a healthy session as ambiguous.
	if err := ctx.Err(); err != nil {
		res.Release()
		is.err = err
		if h.interrupts[turnID] == is {
			delete(h.interrupts, turnID)
		}
		h.mu.Unlock()
		h.releaseOutbound()
		close(is.done)
		return err
	}
	if err := callCtx.Err(); err != nil {
		res.Release()
		is.err = err
		if h.interrupts[turnID] == is {
			delete(h.interrupts, turnID)
		}
		h.mu.Unlock()
		h.releaseOutbound()
		close(is.done)
		return err
	}
	if h.closed || h.retiring || h.activeTurnID != turnID || h.activeTurnGen != targetGen ||
		(targetPublicTurnID != "" && h.activePublicTurnID != targetPublicTurnID) || h.isTurnTerminalLocked(turnID) {
		res.Release()
		is.err = errNoActiveTurn
		if h.interrupts[turnID] == is {
			delete(h.interrupts, turnID)
		}
		h.mu.Unlock()
		h.releaseOutbound()
		close(is.done)
		return errNoActiveTurn
	}

	rpcKey, resCh, startErr := rpc.startCallReserved(callCtx, res, "turn/interrupt", params)
	if startErr != nil {
		preDispatchCancel := errors.Is(startErr, context.Canceled) || errors.Is(startErr, context.DeadlineExceeded)
		retErr := errTurnInterruptAmbiguous
		if preDispatchCancel {
			retErr = startErr
		}
		is.err = retErr
		var cancels []context.CancelFunc
		if preDispatchCancel {
			if h.interrupts[turnID] == is {
				delete(h.interrupts, turnID)
			}
		} else {
			is.ambiguous = true
			h.markTurnCanceledLocked(turnID)
			cancels = h.takeTurnApprovalCancelsLocked(turnID)
		}
		h.mu.Unlock()
		h.releaseOutbound()
		for _, fn := range cancels {
			fn()
		}
		close(is.done)
		return retErr
	}

	// turn/interrupt has been enqueued on the wire inside the exact same h.mu
	// lock that verified turnGen/publicTurnID ownership: atomically fence this
	// turnID BEFORE unlocking and releasing outboundSem!
	h.markTurnCanceledLocked(turnID)
	cancels := h.takeTurnApprovalCancelsLocked(turnID)
	h.mu.Unlock()
	h.releaseOutbound()
	for _, fn := range cancels {
		fn()
	}

	var retErr error
	var ambiguous bool
	select {
	case res := <-resCh:
		if res.err != nil {
			ambiguous = true
			retErr = errTurnInterruptAmbiguous
		}
	case <-callCtx.Done():
		rpc.cancelPending(rpcKey)
		ambiguous = true
		retErr = errTurnInterruptAmbiguous
	case <-rpc.done:
		select {
		case res := <-resCh:
			if res.err != nil {
				ambiguous = true
				retErr = errTurnInterruptAmbiguous
			}
		default:
			ambiguous = true
			retErr = errTurnInterruptAmbiguous
		}
	}

	// Retain ownership in h.interrupts unconditionally after dispatch (both on
	// success and on ambiguous/timeout outcomes) so concurrent cleanup or later
	// cancel calls never dispatch a duplicate turn/interrupt for the same turn.
	// Before returning errTurnInterruptAmbiguous, recheck whether the target turn
	// already completed cleanly on stdout while turn/interrupt was timing out or
	// failing; if so, wait for its scheduled terminal emit and return nil so
	// SessionManager preserves turn.completed and does NOT retire a healthy session.
	var waitEmit chan struct{}
	h.mu.Lock()
	if ambiguous && !h.closed && !h.retiring && (h.activeTurnID != turnID || h.activeTurnGen != targetGen) {
		waitEmit = h.lastTerminalEmitDone
		ambiguous = false
		retErr = nil
	}
	if waitEmit == nil {
		is.err = retErr
		is.ambiguous = ambiguous
		h.mu.Unlock()
		close(is.done)
		return retErr
	}
	h.mu.Unlock()

	// Release any detached worker WaitGroup BEFORE waiting on waitEmit and
	// select on h.sessionCtx.Done() so a terminal Emit callback synchronously
	// invoking handle.Close() (which cancels sessionCtx and waits on h.turnWG)
	// wakes interruptOnce immediately with zero deadlock.
	if releaseWG != nil {
		releaseWG()
	}
	if h.sessionCtx != nil {
		select {
		case <-waitEmit:
		case <-h.sessionCtx.Done():
		}
	} else {
		<-waitEmit
	}

	h.mu.Lock()
	is.err = nil
	is.ambiguous = false
	h.mu.Unlock()
	close(is.done)
	return nil
}

func (h *codexSessionHandle) CancelTurn(ctx context.Context, turnID string) error {
	return h.cancelTurnScoped(ctx, turnID, "")
}

// CancelTurnScoped scopes cancellation by BOTH runtimeTurnID (when known) and
// bridge-minted publicTurnID so a delayed cancellation for Turn 1 can never
// interrupt a successor Turn 2 that reused the same runtimeTurnID.
func (h *codexSessionHandle) CancelTurnScoped(ctx context.Context, runtimeTurnID, publicTurnID string) error {
	reqTurnID := runtimeTurnID
	if reqTurnID == "" {
		reqTurnID = publicTurnID
	}
	return h.cancelTurnScoped(ctx, reqTurnID, publicTurnID)
}

func (h *codexSessionHandle) cancelTurnScoped(ctx context.Context, turnID, requirePublicTurnID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Never accept an empty wildcard turnID: callers must identify the exact
	// active runtime or public turn ID to cancel (opaque IDs compared verbatim).
	reqTurnID := turnID
	if reqTurnID == "" {
		return errNoActiveTurn
	}

	h.mu.Lock()
	if h.retiring {
		h.mu.Unlock()
		return errSessionRetired
	}
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	if st := h.activeStart; st != nil {
		matchesStart := (st.publicTurnID != "" && reqTurnID == st.publicTurnID) ||
			(st.runtimeTurnID != "" && reqTurnID == st.runtimeTurnID)
		if requirePublicTurnID != "" && st.publicTurnID != "" && st.publicTurnID != requirePublicTurnID {
			matchesStart = false
		}
		if st.detached && st.reconcileDone != nil {
			if !matchesStart {
				h.mu.Unlock()
				return errNoActiveTurn
			}
			if err := ctx.Err(); err != nil {
				h.mu.Unlock()
				return err
			}
			reconcileCh := st.reconcileDone
			h.mu.Unlock()
			select {
			case <-reconcileCh:
				h.mu.Lock()
				recErr := st.reconcileErr
				h.mu.Unlock()
				return recErr
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if st.starting {
			if !matchesStart {
				h.mu.Unlock()
				return errNoActiveTurn
			}
			if err := ctx.Err(); err != nil {
				h.mu.Unlock()
				return err
			}
			st.cancelRequested = true
			h.mu.Unlock()
			return nil
		}
		if st.flushing && matchesStart && st.runtimeTurnID != "" {
			effectiveTurnID := st.runtimeTurnID
			capturedGen := st.turnGen
			capturedPub := st.publicTurnID
			if requirePublicTurnID != "" {
				capturedPub = requirePublicTurnID
			}
			h.mu.Unlock()
			err := h.interruptOnce(ctx, effectiveTurnID, capturedGen, capturedPub)
			if err == nil || errors.Is(err, errTurnInterruptAmbiguous) || errors.Is(err, errSessionRetired) {
				h.mu.Lock()
				st.cancelRequested = true
				h.mu.Unlock()
			}
			return err
		}
	}

	if h.activeTurnID != "" {
		matchesActive := reqTurnID == h.activeTurnID || (h.activePublicTurnID != "" && reqTurnID == h.activePublicTurnID)
		if requirePublicTurnID != "" && h.activePublicTurnID != "" && h.activePublicTurnID != requirePublicTurnID {
			matchesActive = false
		}
		if !matchesActive {
			h.mu.Unlock()
			return errNoActiveTurn
		}
		effectiveTurnID := h.activeTurnID
		capturedGen := h.activeTurnGen
		capturedPub := h.activePublicTurnID
		if requirePublicTurnID != "" {
			capturedPub = requirePublicTurnID
		}
		h.mu.Unlock()
		return h.interruptOnce(ctx, effectiveTurnID, capturedGen, capturedPub)
	}

	// Idempotent CancelTurn for an exact runtimeTurnID that was ALREADY
	// interrupted so a follow-up cancel never fails or retires a healthy session.
	if requirePublicTurnID == "" {
		if existing, ok := h.interrupts[reqTurnID]; ok {
			h.mu.Unlock()
			select {
			case <-existing.done:
				return existing.err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	h.mu.Unlock()
	return errNoActiveTurn
}

func (h *codexSessionHandle) Close(ctx context.Context) error {
	h.sessionCancel()

	h.mu.Lock()
	h.closed = true
	h.activeTurnID = ""
	h.activePublicTurnID = ""
	h.activeTurnGen = 0
	h.items = nil
	h.itemsOverflow = false
	h.admittedTools = nil
	h.streams = nil
	h.clearStartLocked(h.activeStart)
	cancels := h.takeApprovalCancelsLocked()
	rpc := h.rpc
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	var err error
	if rpc != nil {
		err = rpc.Close(ctx)
	}
	h.turnWG.Wait()
	h.shutdownMCPLifecycle()
	return err
}

func (h *codexSessionHandle) shutdownMCPLifecycle() {
	if h.mcpLifecycle != nil {
		h.mcpLifecycle.Shutdown(defaultMCPLifecycleGrace)
	}
}

func (h *codexSessionHandle) markTurnCanceledLocked(turnID string) {
	if turnID == "" || h.canceledTurns[turnID] {
		return
	}
	if h.canceledTurns == nil {
		h.canceledTurns = make(map[string]bool)
	}
	if len(h.canceledTurnOrder) >= maxCodexTrackedTurns {
		oldest := h.canceledTurnOrder[0]
		h.canceledTurnOrder = h.canceledTurnOrder[1:]
		delete(h.canceledTurns, oldest)
	}
	h.canceledTurns[turnID] = true
	h.canceledTurnOrder = append(h.canceledTurnOrder, turnID)
}

func (h *codexSessionHandle) isTurnCanceled(turnID string) bool {
	if turnID == "" {
		return false
	}
	h.mu.Lock()
	canceled := h.canceledTurns[turnID]
	h.mu.Unlock()
	return canceled
}

func (h *codexSessionHandle) takeApprovalCancelsLocked() []context.CancelFunc {
	var cancels []context.CancelFunc
	for tid, byKey := range h.approvalCancels {
		for _, fn := range byKey {
			cancels = append(cancels, fn)
		}
		delete(h.approvalCancels, tid)
	}
	return cancels
}

func (h *codexSessionHandle) takeTurnApprovalCancelsLocked(turnID string) []context.CancelFunc {
	if turnID == "" || h.approvalCancels == nil {
		return nil
	}
	byKey := h.approvalCancels[turnID]
	if len(byKey) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(byKey))
	for _, fn := range byKey {
		cancels = append(cancels, fn)
	}
	delete(h.approvalCancels, turnID)
	return cancels
}

func (h *codexSessionHandle) registerApprovalCancel(parent context.Context, turnID string, expectedGen uint64, expectedPublicTurnID string) (context.Context, func(), bool) {
	h.mu.Lock()
	if h.closed || h.retiring || turnID == "" || h.activeTurnID != turnID ||
		h.activeTurnGen != expectedGen ||
		(expectedPublicTurnID != "" && h.activePublicTurnID != expectedPublicTurnID) ||
		h.isTurnTerminalLocked(turnID) || h.canceledTurns[turnID] {
		h.mu.Unlock()
		return nil, func() {}, false
	}
	apprCtx, cancel := context.WithCancel(parent)
	h.nextApprovalKey++
	key := h.nextApprovalKey
	if h.approvalCancels == nil {
		h.approvalCancels = make(map[string]map[uint64]context.CancelFunc)
	}
	byKey := h.approvalCancels[turnID]
	if byKey == nil {
		byKey = make(map[uint64]context.CancelFunc)
		h.approvalCancels[turnID] = byKey
	}
	byKey[key] = cancel
	h.mu.Unlock()

	return apprCtx, func() {
		cancel()
		h.mu.Lock()
		if m := h.approvalCancels[turnID]; m != nil {
			delete(m, key)
			if len(m) == 0 {
				delete(h.approvalCancels, turnID)
			}
		}
		h.mu.Unlock()
	}, true
}

func (h *codexSessionHandle) cancelTurnApprovals(turnID string) {
	h.mu.Lock()
	h.markTurnCanceledLocked(turnID)
	cancels := h.takeTurnApprovalCancelsLocked(turnID)
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

func (h *codexSessionHandle) cancelPendingApprovals() {
	h.mu.Lock()
	cancels := h.takeApprovalCancelsLocked()
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

func (h *codexSessionHandle) evictTurnCancelStateLocked(turnID string) {
	if turnID == "" {
		return
	}
	delete(h.canceledTurns, turnID)
	for i := 0; i < len(h.canceledTurnOrder); i++ {
		if h.canceledTurnOrder[i] == turnID {
			h.canceledTurnOrder = append(h.canceledTurnOrder[:i], h.canceledTurnOrder[i+1:]...)
			i--
		}
	}
	delete(h.interrupts, turnID)
	for i := 0; i < len(h.interruptOrder); i++ {
		if h.interruptOrder[i] == turnID {
			h.interruptOrder = append(h.interruptOrder[:i], h.interruptOrder[i+1:]...)
			i--
		}
	}
}

func (h *codexSessionHandle) evictTurnTerminalLocked(key string) {
	if key == "" {
		return
	}
	digest := sha256.Sum256([]byte(key))
	delete(h.turnTerminalEmitted, digest)
	for i := 0; i < len(h.turnTerminalOrder); i++ {
		if h.turnTerminalOrder[i] == digest {
			h.turnTerminalOrder = append(h.turnTerminalOrder[:i], h.turnTerminalOrder[i+1:]...)
			i--
		}
	}
}

func (h *codexSessionHandle) isTurnTerminalLocked(key string) bool {
	if key == "" || len(h.turnTerminalEmitted) == 0 {
		return false
	}
	_, ok := h.turnTerminalEmitted[sha256.Sum256([]byte(key))]
	return ok
}

func (h *codexSessionHandle) markTurnTerminalLocked(key string) bool {
	if key != "" {
		digest := sha256.Sum256([]byte(key))
		if _, exists := h.turnTerminalEmitted[digest]; exists {
			return false
		}
		if h.turnTerminalEmitted == nil {
			h.turnTerminalEmitted = make(map[[32]byte]struct{})
		}
		if len(h.turnTerminalOrder) >= maxCodexTrackedTurns {
			oldest := h.turnTerminalOrder[0]
			h.turnTerminalOrder = h.turnTerminalOrder[1:]
			delete(h.turnTerminalEmitted, oldest)
		}
		h.turnTerminalEmitted[digest] = struct{}{}
		h.turnTerminalOrder = append(h.turnTerminalOrder, digest)
	}
	if h.activeTurnID == key {
		if h.activeTurnGen == 0 {
			h.turnStartedEmittedGen = 0
		}
		h.activeTurnID = ""
		h.activePublicTurnID = ""
		h.activeTurnGen = 0
	}
	// Clear per-turn item tracking so long-lived sessions stay bounded in memory.
	h.streamedMessageItems = make(map[[32]byte]struct{})
	h.admittedTools = nil
	if key != "" && h.items != nil {
		delete(h.items, key)
	}
	return true
}

func (h *codexSessionHandle) ensureTurnItemCacheLocked(turnID string) *codexTurnItemCache {
	if h.items == nil {
		h.items = make(map[string]*codexTurnItemCache)
	}
	cache := h.items[turnID]
	if cache != nil {
		return cache
	}
	if len(h.items) >= maxCodexTrackedTurns {
		h.itemsOverflow = true
		return nil
	}
	cache = &codexTurnItemCache{
		items: make(map[string]codexTrackedItem),
	}
	h.items[turnID] = cache
	return cache
}

// upsertTurnItem atomically updates the unified per-turn item table under ONE
// h.mu.Lock(). Terminal tombstones are permanently non-revivable within the
// same turn, cross-type itemID reuse atomically supersedes the prior entry,
// oversized keys/payloads collapse fail-closed, and count/byte caps trigger a
// sticky per-turn overflow flag without evicting existing records.
func (h *codexSessionHandle) upsertTurnItem(turnID, itemID string, item codexTrackedItem) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.upsertTurnItemLocked(turnID, itemID, item)
}

func (h *codexSessionHandle) upsertTurnItemLocked(turnID, itemID string, item codexTrackedItem) {
	if turnID == "" || itemID == "" {
		return
	}
	itemID = strings.Clone(itemID)
	if len(itemID) > maxCodexProposalEntryBytes {
		if cache := h.ensureTurnItemCacheLocked(turnID); cache != nil {
			cache.overflow = true
			if item.Terminal {
				cache.completionCorrupted = true
			}
		}
		return
	}
	if !item.Terminal && !item.Unpreviewable {
		switch item.Kind {
		case codexItemKindFileChange:
			item.FileChange.Title = strings.Clone(item.FileChange.Title)
			item.FileChange.Detail = strings.Clone(item.FileChange.Detail)
			if len(itemID)+len(item.FileChange.Title)+len(item.FileChange.Detail) > maxCodexProposalEntryBytes {
				item.Unpreviewable = true
			}
		case codexItemKindCommandExecution:
			item.CommandExec.Command = strings.Clone(item.CommandExec.Command)
			item.CommandExec.Cwd = strings.Clone(item.CommandExec.Cwd)
			if len(itemID)+len(item.CommandExec.Command)+len(item.CommandExec.Cwd) > maxCodexProposalEntryBytes {
				item.Unpreviewable = true
			}
		default:
			item.Unpreviewable = true
		}
	}
	if item.Terminal || item.Unpreviewable {
		item.FileChange = codexFileChangeSummary{}
		item.CommandExec = codexCommandExecSummary{}
		item.RetainedBytes = len(itemID)
	} else if item.Kind == codexItemKindFileChange {
		item.CommandExec = codexCommandExecSummary{}
		item.RetainedBytes = len(itemID) + len(item.FileChange.Title) + len(item.FileChange.Detail)
	} else {
		item.FileChange = codexFileChangeSummary{}
		item.RetainedBytes = len(itemID) + len(item.CommandExec.Command) + len(item.CommandExec.Cwd)
	}

	cache := h.ensureTurnItemCacheLocked(turnID)
	if cache == nil {
		return
	}
	if old, exists := cache.items[itemID]; exists {
		// Terminal tombstones are permanently non-revivable within the same turn.
		if old.Terminal {
			if item.RecvSeq > old.RecvSeq {
				old.RecvSeq = item.RecvSeq
				cache.items[itemID] = old
			}
			return
		}
		delta := item.RetainedBytes - old.RetainedBytes
		if item.Terminal || item.Unpreviewable || cache.totalBytes+delta <= maxCodexProposalBytesPerTurn {
			cache.totalBytes += delta
			cache.items[itemID] = item
		} else {
			cache.totalBytes += len(itemID) - old.RetainedBytes
			cache.items[itemID] = codexTrackedItem{
				Kind:          item.Kind,
				RecvSeq:       item.RecvSeq,
				Unpreviewable: true,
				RetainedBytes: len(itemID),
			}
			cache.overflow = true
		}
		return
	}
	if len(cache.items) >= maxCodexProposalItemsPerTurn || cache.totalBytes+item.RetainedBytes > maxCodexProposalBytesPerTurn {
		cache.overflow = true
		// If a terminal tombstone could not be stored at cap, mark the entire
		// turn completion-corrupted so no approval can ever pass even if later
		// completions free bytes and a repeated start arrives for itemID.
		if item.Terminal {
			cache.completionCorrupted = true
		}
		return
	}
	cache.totalBytes += item.RetainedBytes
	cache.items[itemID] = item
}

func (h *codexSessionHandle) markItemTerminal(turnID, itemID string, kind codexItemKind, recvSeq uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.markItemTerminalLocked(turnID, itemID, kind, recvSeq)
}

func (h *codexSessionHandle) markItemTerminalLocked(turnID, itemID string, kind codexItemKind, recvSeq uint64) {
	if turnID == "" || itemID == "" {
		return
	}
	h.upsertTurnItemLocked(turnID, itemID, codexTrackedItem{
		Kind:     kind,
		RecvSeq:  recvSeq,
		Terminal: true,
	})
}

func (h *codexSessionHandle) markTurnCompletionCorrupted(turnID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.markTurnCompletionCorruptedLocked(turnID)
}

func (h *codexSessionHandle) markTurnCompletionCorruptedLocked(turnID string) {
	if turnID == "" {
		return
	}
	if cache := h.ensureTurnItemCacheLocked(turnID); cache != nil {
		cache.overflow = true
		cache.completionCorrupted = true
	}
}

func (h *codexSessionHandle) lookupCommandExecItem(turnID, itemID string, reqSeq uint64) (item codexTrackedItem, found bool, blocked bool) {
	if turnID == "" || itemID == "" || reqSeq == 0 {
		return codexTrackedItem{}, false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.itemsOverflow {
		return codexTrackedItem{}, false, true
	}
	cache := h.items[turnID]
	if cache == nil {
		return codexTrackedItem{}, false, false
	}
	if cache.completionCorrupted {
		return codexTrackedItem{}, false, true
	}
	cur, ok := cache.items[itemID]
	if !ok {
		if cache.overflow {
			return codexTrackedItem{}, false, true
		}
		return codexTrackedItem{}, false, false
	}
	if cur.Kind != codexItemKindCommandExecution || cur.Terminal || cur.Unpreviewable || cur.RecvSeq == 0 || cur.RecvSeq >= reqSeq {
		return codexTrackedItem{}, false, true
	}
	return cur, true, false
}

func (h *codexSessionHandle) lookupFileChangeItem(turnID, itemID string, reqSeq uint64) (codexTrackedItem, bool) {
	if turnID == "" || itemID == "" || reqSeq == 0 {
		return codexTrackedItem{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.itemsOverflow {
		return codexTrackedItem{}, false
	}
	cache := h.items[turnID]
	if cache == nil || cache.completionCorrupted {
		return codexTrackedItem{}, false
	}
	cur, ok := cache.items[itemID]
	if !ok || cur.Kind != codexItemKindFileChange || cur.Terminal || cur.Unpreviewable || cur.RecvSeq == 0 || cur.RecvSeq >= reqSeq || strings.TrimSpace(cur.FileChange.Detail) == "" {
		return codexTrackedItem{}, false
	}
	return cur, true
}

// extractStrictCodexItemIdentity strictly decodes ONLY params.item.{id, type}
// with exact-case, duplicate-free, valid-UTF-8/no-surrogate JSON checking,
// ignoring optional telemetry fields (exitCode, success, status, error, etc.).
func validateCodexMCPToolCallProgress(params json.RawMessage) (itemID, message string, ok bool) {
	fields, err := decodeStrictJSONObjectEnvelope(params, []string{"itemId", "message"})
	if err != nil {
		return "", "", false
	}
	itemIDRaw, hasItemID := fields["itemId"]
	msgRaw, hasMsg := fields["message"]
	if !hasItemID || !hasMsg {
		return "", "", false
	}
	itemID, err = decodeStrictJSONString(itemIDRaw)
	if err != nil || strings.TrimSpace(itemID) == "" {
		return "", "", false
	}
	message, err = decodeStrictJSONString(msgRaw)
	if err != nil || strings.TrimSpace(message) == "" {
		return "", "", false
	}
	return itemID, message, true
}

func extractStrictCodexItemIdentity(params json.RawMessage) (itemID, itemType string, ok bool) {
	topFields, err := decodeStrictJSONObjectEnvelope(params, []string{"item"})
	if err != nil {
		return "", "", false
	}
	itemRaw, hasItem := topFields["item"]
	if !hasItem {
		return "", "", false
	}
	itemFields, err := decodeStrictJSONObjectEnvelope(itemRaw, []string{"id", "type"})
	if err != nil {
		return "", "", false
	}
	idRaw, hasID := itemFields["id"]
	typeRaw, hasType := itemFields["type"]
	if !hasID || !hasType {
		return "", "", false
	}
	itemID, err = decodeStrictJSONString(idRaw)
	if err != nil || itemID == "" {
		return "", "", false
	}
	itemType, err = decodeStrictJSONString(typeRaw)
	if err != nil || itemType == "" {
		return "", "", false
	}
	return strings.Clone(itemID), strings.Clone(itemType), true
}

func (h *codexSessionHandle) markTurnTerminal(turnID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.retiring || turnID == "" {
		return false
	}
	return h.markTurnTerminalLocked(turnID)
}

func (h *codexSessionHandle) matchesThread(threadID string) bool {
	if threadID == "" {
		return false
	}
	h.mu.Lock()
	expected := h.threadID
	h.mu.Unlock()
	return expected != "" && threadID == expected
}

func (h *codexSessionHandle) isForeignThread(threadID string) bool {
	if threadID == "" {
		return false
	}
	h.mu.Lock()
	expected := h.threadID
	h.mu.Unlock()
	return expected != "" && threadID != expected
}

// prepareServerRequest runs synchronously on the stdout reader goroutine in
// exact wire receive order BEFORE any subsequent turn/completed or successor
// turn/start can be processed, pinning each approval request to the exact turn
// generation active (or starting) when it arrived on stdout.
func (h *codexSessionHandle) prepareServerRequest(method string) any {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
	default:
		return nil
	}
	h.mu.Lock()
	snap := codexApprovalPrepareSnapshot{
		captured:       true,
		closed:         h.closed,
		retiring:       h.retiring,
		activeStart:    h.activeStart,
		activeTurnID:   h.activeTurnID,
		activeTurnGen:  h.activeTurnGen,
		activePublicID: h.activePublicTurnID,
	}
	h.mu.Unlock()
	return snap
}

func (h *codexSessionHandle) isPreparedTurnCanceled(ctx context.Context, turnID string) bool {
	if snap, hasSnap := rpcRequestMeta(ctx).(codexApprovalPrepareSnapshot); hasSnap && snap.captured {
		h.mu.Lock()
		defer h.mu.Unlock()
		if snap.activeStart != nil {
			if h.activeTurnID == turnID && h.activeTurnGen == snap.activeStart.turnGen {
				return h.canceledTurns[turnID]
			}
			return snap.activeStart.cancelRequested && h.activeTurnGen == snap.activeStart.turnGen
		}
		if snap.activeTurnID != "" {
			if snap.activeTurnID == turnID && h.activeTurnID == turnID && h.activeTurnGen == snap.activeTurnGen {
				return h.canceledTurns[turnID]
			}
			return false
		}
		return false
	}
	return h.isTurnCanceled(turnID)
}

// waitAndMatchActiveApproval waits while turn/start is awaiting its
// authoritative result.turn.id or flushing buffered pre-ack notifications, then
// verifies threadID, turnID, and (when captured synchronously on readLoop via
// OnRequestPrepare) exact monotonic turn generation / publicTurnID ownership so
// a stale Turn 1 approval can never bind to a successor Turn 2 that reused turnID.
func (h *codexSessionHandle) waitAndMatchActiveApproval(ctx context.Context, threadID, turnID string) (emitTurnID string, turnGen uint64, publicTurnID string, ok bool) {
	if turnID == "" {
		return "", 0, "", false
	}
	if snap, hasSnap := rpcRequestMeta(ctx).(codexApprovalPrepareSnapshot); hasSnap && snap.captured {
		if snap.closed || snap.retiring {
			return "", 0, "", false
		}
		if snap.activeStart != nil {
			select {
			case <-snap.activeStart.startDoneCh:
			case <-ctx.Done():
				return "", 0, "", false
			case <-h.sessionCtx.Done():
				return "", 0, "", false
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.closed || h.retiring || h.threadID == "" || threadID != h.threadID {
				return "", 0, "", false
			}
			if h.activeTurnID == "" || turnID != h.activeTurnID ||
				h.activeTurnGen != snap.activeStart.turnGen ||
				(snap.activeStart.publicTurnID != "" && h.activePublicTurnID != snap.activeStart.publicTurnID) ||
				h.isTurnTerminalLocked(turnID) || h.canceledTurns[turnID] {
				return "", 0, "", false
			}
			return h.emitTurnIDLocked(), h.activeTurnGen, h.activePublicTurnID, true
		}
		if snap.activeTurnID == "" || snap.activeTurnID != turnID {
			return "", 0, "", false
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.closed || h.retiring || h.threadID == "" || threadID != h.threadID {
			return "", 0, "", false
		}
		if h.activeTurnID == "" || turnID != h.activeTurnID ||
			h.activeTurnGen != snap.activeTurnGen ||
			(snap.activePublicID != "" && h.activePublicTurnID != snap.activePublicID) ||
			h.isTurnTerminalLocked(turnID) || h.canceledTurns[turnID] {
			return "", 0, "", false
		}
		return h.emitTurnIDLocked(), h.activeTurnGen, h.activePublicTurnID, true
	}

	h.mu.Lock()
	var startDone chan struct{}
	if st := h.activeStart; st != nil && (st.starting || st.flushing) {
		startDone = st.startDoneCh
	}
	h.mu.Unlock()
	if startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return "", 0, "", false
		case <-h.sessionCtx.Done():
			return "", 0, "", false
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.threadID == "" || threadID != h.threadID {
		return "", 0, "", false
	}
	if h.activeTurnID == "" || turnID != h.activeTurnID || h.isTurnTerminalLocked(turnID) || h.canceledTurns[turnID] {
		return "", 0, "", false
	}
	return h.emitTurnIDLocked(), h.activeTurnGen, h.activePublicTurnID, true
}

// failTransportExitLocked atomically marks the handle retiring/closed, claims
// at-most-once EventTurnFailed for the active turn or pending activeStart
// (shared between StartTurn/bindAndFlushStart transport/protocol failures and
// handleProcessExit), cancels pending approvals, emits EventTurnFailed, and
// ONLY AFTER EventTurnFailed completes marks transportClosedReady and invokes
// OnTransportClosed. Caller MUST hold h.mu; this method unlocks h.mu.
func (h *codexSessionHandle) failTransportExitLocked(expectStart *codexStartState, code, msg string) {
	if code == "" {
		code = "process_exited"
		msg = "codex app-server subprocess exited unexpectedly"
	}
	wasClosed := h.closed
	h.retiring = true
	h.closed = true
	turnID := h.activeTurnID
	emitTurnID := h.emitTurnIDLocked()
	st := h.activeStart
	if turnID == "" && st != nil && (expectStart == nil || st == expectStart) {
		turnID = st.runtimeTurnID
		emitTurnID = st.publicTurnID
	}
	if expectStart != nil {
		h.clearStartLocked(expectStart)
	} else {
		h.clearStartLocked(h.activeStart)
	}
	var emitFailed bool
	if !wasClosed && emitTurnID != "" {
		if turnID != "" {
			emitFailed = h.markTurnTerminalLocked(turnID)
		} else {
			emitFailed = h.markTurnTerminalLocked(emitTurnID)
		}
	}
	cancels := h.takeApprovalCancelsLocked()
	rpc := h.rpc
	var emitDone chan struct{}
	if emitFailed {
		h.flushStreamsLocked(emitTurnID)
		emitDone = h.dispatchOrderedTerminalEmitLocked(func() {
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
					Code:    code,
					Message: msg,
				}),
			})
		})
	}
	h.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	if expectStart != nil && expectStart.releaseWorkerWG != nil {
		expectStart.releaseWorkerWG()
	}
	finishExit := func() {
		if emitDone != nil {
			<-emitDone
		}
		if code == "protocol_error" && rpc != nil {
			rpc.failTransport(errMalformedRPCResponse)
			_ = rpc.Close(context.Background())
		}
		h.shutdownMCPLifecycle()
		if !wasClosed {
			h.waitTerminalEmits()
			h.markTransportClosedReadyAndFire()
		}
	}
	if expectStart != nil {
		// StartTurn / bindAndFlushStart path: NEVER block synchronously on
		// <-emitDone so a terminal Emit callback synchronously calling
		// StartTurn on a failing transport can never self-deadlock on h.emitter.
		// emitDone is already registered in h.terminalEmitDone so
		// handleProcessExit and finishExit both wait for EventTurnFailed before
		// firing OnTransportClosed.
		go finishExit()
		return
	}
	finishExit()
}

func (h *codexSessionHandle) handleProcessExit(exitErr error) {
	h.mu.Lock()
	rpc := h.rpc
	h.mu.Unlock()
	code, msg, _ := resolveCodexTransportCause(rpc, exitErr)
	h.mu.Lock()
	h.failTransportExitLocked(nil, code, msg)
}

func extractCodexNotificationMeta(method string, params json.RawMessage) (threadID, turnID string, ok bool) {
	switch method {
	case "turn/started", "turn/completed":
		// Use strict exact-case duplicate-free decoding and REQUIRE a present
		// non-empty exact-case "threadId" (per Codex TurnCompletedNotification)
		// so absent, null, empty, duplicate, or wrong-case "threadId" is NEVER
		// attributed to the active turn or falsely discarded as foreign.
		fields, err := decodeStrictJSONObjectEnvelope(params, []string{"threadId", "turn"})
		if err != nil {
			return "", "", false
		}
		rawThread, hasThread := fields["threadId"]
		if !hasThread {
			return "", "", false
		}
		tidThread, tErr := decodeStrictJSONString(rawThread)
		if tErr != nil || tidThread == "" {
			return "", "", false
		}
		threadID = tidThread
		turnRaw, hasTurn := fields["turn"]
		if !hasTurn {
			return threadID, "", false
		}
		turnFields, err := decodeStrictJSONObjectEnvelope(turnRaw, []string{"id"})
		if err != nil {
			return threadID, "", false
		}
		idRaw, hasID := turnFields["id"]
		if !hasID {
			return threadID, "", false
		}
		tid, err := decodeStrictJSONString(idRaw)
		if err != nil || tid == "" {
			return threadID, "", false
		}
		return threadID, tid, true
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta",
		"item/started", "item/mcpToolCall/progress", "item/completed", "error":
		fields, err := decodeStrictJSONObjectEnvelope(params, []string{"threadId", "turnId"})
		if err != nil {
			return "", "", false
		}
		rawThread, hasThread := fields["threadId"]
		if !hasThread {
			return "", "", false
		}
		tidThread, tErr := decodeStrictJSONString(rawThread)
		if tErr != nil || tidThread == "" {
			return "", "", false
		}
		threadID = tidThread
		rawTurn, hasTurn := fields["turnId"]
		if !hasTurn {
			return threadID, "", false
		}
		tidTurn, tErr := decodeStrictJSONString(rawTurn)
		if tErr != nil || tidTurn == "" {
			return threadID, "", false
		}
		return threadID, tidTurn, true
	default:
		return "", "", false
	}
}

func (h *codexSessionHandle) handleNotification(method string, params json.RawMessage) {
	h.handleNotificationWithSeq(h.synthRecvSeq.Add(1), method, params)
	h.emitter.WaitDrained()
}

func (h *codexSessionHandle) handleNotificationWithSeq(recvSeq uint64, method string, params json.RawMessage) {
	threadID, turnID, ok := extractCodexNotificationMeta(method, params)
	if !ok || turnID == "" || threadID == "" {
		// If a turn/completed notification has missing/null/empty/duplicate/
		// wrong-case threadId or unreadable turn.id (and is NOT unambiguously
		// addressed to a different thread via a single exact-case threadId),
		// route it in FIFO order through activeStart queues when buffering/
		// flushing, or fail closed immediately if a live turn is active.
		if method == "turn/completed" && !h.isForeignThread(threadID) {
			h.mu.Lock()
			if h.closed || h.retiring {
				h.mu.Unlock()
				return
			}
			if st := h.activeStart; st != nil {
				if st.starting {
					if st.preAckCount >= maxCodexPreAckBuffered || st.preAckBytes+len(params) > maxCodexQueueBytes {
						h.failOverflowLocked(st, st.publicTurnID)
						return
					}
					st.preAckNotifs = append(st.preAckNotifs, codexBufferedNotif{
						method:              method,
						params:              append(json.RawMessage(nil), params...),
						unreadableCompleted: true,
					})
					st.preAckCount++
					st.preAckBytes += len(params)
					h.mu.Unlock()
					return
				}
				if st.flushing {
					if len(st.postBindQueue) >= maxCodexPostBindQueue || st.postBindBytes+len(params) > maxCodexQueueBytes {
						h.failOverflowLocked(st, h.emitTurnIDLocked())
						return
					}
					st.postBindQueue = append(st.postBindQueue, codexBufferedNotif{
						method:              method,
						params:              append(json.RawMessage(nil), params...),
						turnID:              h.activeTurnID,
						unreadableCompleted: true,
					})
					st.postBindBytes += len(params)
					h.mu.Unlock()
					return
				}
			}
			if h.activeTurnID != "" {
				h.failMalformedTurnCompletedLocked(nil, h.activeTurnID, h.emitTurnIDLocked())
				return
			}
			h.mu.Unlock()
		} else if method == "item/completed" && !h.isForeignThread(threadID) {
			h.mu.Lock()
			if !h.closed && !h.retiring {
				if h.activeTurnID != "" {
					if cache := h.ensureTurnItemCacheLocked(h.activeTurnID); cache != nil {
						cache.overflow = true
						cache.completionCorrupted = true
					}
				} else if h.activeStart != nil {
					h.activeStart.completionCorrupted = true
				}
			}
			h.mu.Unlock()
		}
		return
	}
	if !h.matchesThread(threadID) {
		return
	}
	// Validate item/mcpToolCall/progress strictly BEFORE startup buffering so
	// malformed progress frames (missing/null/blank/surrogate itemId or message)
	// are dropped immediately and can never consume startup buffer slots.
	if method == "item/mcpToolCall/progress" {
		if _, _, ok := validateCodexMCPToolCallProgress(params); !ok {
			return
		}
	}

	h.mu.Lock()
	if h.closed || h.retiring {
		h.mu.Unlock()
		return
	}
	if st := h.activeStart; st != nil {
		if st.starting {
			// Buffer pre-ack notifications in strict FIFO order bounded by BOTH
			// frame count (maxCodexPreAckBuffered) and aggregate bytes (maxCodexQueueBytes).
			if st.preAckCount >= maxCodexPreAckBuffered || st.preAckBytes+len(params) > maxCodexQueueBytes {
				emitTurnID := st.publicTurnID
				if emitTurnID == "" {
					emitTurnID = turnID
				}
				h.failOverflowLocked(st, emitTurnID)
				return
			}
			st.preAckNotifs = append(st.preAckNotifs, codexBufferedNotif{
				method:  method,
				params:  append(json.RawMessage(nil), params...),
				turnID:  turnID,
				recvSeq: recvSeq,
			})
			st.preAckCount++
			st.preAckBytes += len(params)
			h.mu.Unlock()
			return
		}
		if st.flushing {
			if turnID != h.activeTurnID {
				h.mu.Unlock()
				return
			}
			if len(st.postBindQueue) >= maxCodexPostBindQueue || st.postBindBytes+len(params) > maxCodexQueueBytes {
				h.failOverflowLocked(st, h.emitTurnIDLocked())
				return
			}
			st.postBindQueue = append(st.postBindQueue, codexBufferedNotif{
				method:  method,
				params:  append(json.RawMessage(nil), params...),
				turnID:  turnID,
				recvSeq: recvSeq,
			})
			st.postBindBytes += len(params)
			h.mu.Unlock()
			return
		}
	}
	if h.activeTurnID == "" || turnID != h.activeTurnID {
		h.mu.Unlock()
		return
	}
	emitTurnID := h.emitTurnIDLocked()
	switch method {
	case "turn/completed":
		if _, _, ok := parseCodexTurnCompleted(params); !ok {
			// Malformed turn/completed notification: atomically claim retirement
			// under h.mu BEFORE emitting EventTurnFailed so SessionManager cannot
			// admit a successor turn onto a dying transport.
			h.failMalformedTurnCompletedLocked(nil, turnID, emitTurnID)
			return
		}
		if !h.markTurnTerminalLocked(turnID) {
			h.mu.Unlock()
			return
		}
		h.flushStreamsLocked(emitTurnID)
		paramsCopy := append(json.RawMessage(nil), params...)
		h.dispatchOrderedTerminalEmitLocked(func() {
			h.emitValidatedTerminalNotification(method, paramsCopy, emitTurnID)
		})
		h.mu.Unlock()
		return
	case "error":
		willRetry, _, ok := parseCodexErrorNotification(params)
		if !ok || willRetry {
			h.mu.Unlock()
			return
		}
		if !h.markTurnTerminalLocked(turnID) {
			h.mu.Unlock()
			return
		}
		h.flushStreamsLocked(emitTurnID)
		paramsCopy := append(json.RawMessage(nil), params...)
		h.dispatchOrderedTerminalEmitLocked(func() {
			h.emitValidatedTerminalNotification(method, paramsCopy, emitTurnID)
		})
		h.mu.Unlock()
		return
	default:
		h.dispatchNonTerminalNotificationLocked(method, params, turnID, emitTurnID, recvSeq)
		h.mu.Unlock()
		return
	}
}

// dispatchNonTerminalNotificationLocked updates per-turn item/stream state and
// enqueues the corresponding BridgeEvent onto h.emitter WHILE STILL HOLDING
// h.mu (non-blocking O(1) leaf lock) so neither pre-ack flushing nor live
// notification handling can ever race with concurrent overflow/retirement.
// Caller MUST hold h.mu.
func (h *codexSessionHandle) dispatchNonTerminalNotificationLocked(method string, params json.RawMessage, runtimeTurnID, emitTurnID string, recvSeq uint64) {
	switch method {
	case "turn/started":
		// Deduplicate EventTurnStarted per turnGen so duplicate turn/started
		// notifications cannot accumulate an unbounded critical backlog.
		gen := h.activeTurnGen
		if gen != 0 {
			if h.turnStartedEmittedGen == gen {
				return
			}
			h.turnStartedEmittedGen = gen
		} else {
			if h.turnStartedEmittedGen != 0 {
				return
			}
			h.turnStartedEmittedGen = 1
		}
		h.emitCritical(BridgeEvent{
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
		if p.Delta == "" {
			return
		}
		if p.ItemID != "" {
			digest := sha256.Sum256([]byte(p.ItemID))
			if h.streamedMessageItems == nil {
				h.streamedMessageItems = make(map[[32]byte]struct{})
			}
			if len(h.streamedMessageItems) < maxCodexTrackedItems {
				h.streamedMessageItems[digest] = struct{}{}
			}
		}
		// Run cross-chunk streaming redaction strictly BEFORE EnqueueStreaming
		// admission so a dropped continuation chunk can never leak a withheld
		// secret prefix on a later delta or turn flush.
		safe := h.redactStreamDeltaLocked("message", p.Delta)
		if safe == "" {
			return
		}
		h.emitStreaming(BridgeEvent{
			SessionID:    h.sessionID,
			TurnID:       emitTurnID,
			Type:         EventMessageDelta,
			StreamSource: "message",
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: safe}),
		})

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(params, &p); err != nil || p.Delta == "" {
			return
		}
		streamKey := "reasoning_text"
		if method == "item/reasoning/summaryTextDelta" {
			streamKey = "reasoning_summary"
		}
		safe := h.redactStreamDeltaLocked(streamKey, p.Delta)
		if safe == "" {
			return
		}
		h.emitStreaming(BridgeEvent{
			SessionID:    h.sessionID,
			TurnID:       emitTurnID,
			Type:         EventReasoningDelta,
			StreamSource: streamKey,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: safe}),
		})

	case "item/started":
		// Use ONE strict exact-case, duplicate-free, valid-UTF-8 identity decoder
		// across BOTH tracking and telemetry; drop malformed/case-variant items.
		metaItemID, metaItemType, idOK := extractStrictCodexItemIdentity(params)
		if !idOK {
			return
		}
		// Pre-telemetry unified item tracking runs FIRST under ONE h.mu lock so
		// unrelated malformed telemetry fields (e.g. exitCode/status/error) can
		// NEVER leave a stale proposal revision valid.
		metaKind := classifyCodexItemKind(metaItemType)
		switch metaKind {
		case codexItemKindFileChange:
			if itemID, summary, ok := decodeCodexFileChangeProposal(params, h.redactor); ok {
				h.upsertTurnItemLocked(runtimeTurnID, itemID, codexTrackedItem{
					Kind:       codexItemKindFileChange,
					RecvSeq:    recvSeq,
					FileChange: summary,
				})
			} else {
				h.upsertTurnItemLocked(runtimeTurnID, metaItemID, codexTrackedItem{
					Kind:          codexItemKindFileChange,
					RecvSeq:       recvSeq,
					Unpreviewable: true,
				})
			}
		case codexItemKindCommandExecution:
			if itemID, summary, ok := decodeCodexCommandExecProposal(params); ok {
				h.upsertTurnItemLocked(runtimeTurnID, itemID, codexTrackedItem{
					Kind:        codexItemKindCommandExecution,
					RecvSeq:     recvSeq,
					CommandExec: summary,
				})
			} else {
				h.upsertTurnItemLocked(runtimeTurnID, metaItemID, codexTrackedItem{
					Kind:          codexItemKindCommandExecution,
					RecvSeq:       recvSeq,
					Unpreviewable: true,
				})
			}
		default:
			h.upsertTurnItemLocked(runtimeTurnID, metaItemID, codexTrackedItem{
				Kind:          metaKind,
				RecvSeq:       recvSeq,
				Unpreviewable: true,
			})
		}

		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		p.Item.ID = metaItemID
		p.Item.Type = metaItemType
		name, title, kind, isTool := h.describeToolItem(p.Item)
		if !isTool {
			return
		}
		if !admitToolStartLocked(&h.admittedTools, p.Item.ID) {
			return
		}
		sanitized := sanitizeToolLifecyclePayload(h.redactor, p.Item.ID, name, title, kind, "", "")
		h.emitCritical(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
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

	case "item/mcpToolCall/progress":
		itemID, message, ok := validateCodexMCPToolCallProgress(params)
		if !ok {
			return
		}
		sanitized := sanitizeToolLifecyclePayload(h.redactor, itemID, "", "", "", "", message)
		h.emitStreaming(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventToolProgress,
			Payload: mustMarshalPayload(struct {
				ToolCallID string `json:"toolCallId"`
				Message    string `json:"message"`
			}{
				ToolCallID: sanitized.ToolCallID,
				Message:    sanitized.Summary,
			}),
		})

	case "item/completed":
		// Strict exact-case identity decoding across BOTH tracking and telemetry.
		// Any ambiguous/missing/case-variant identity on item/completed fails
		// closed for the turn (sticky overflow + completionCorrupted) and drops
		// the malformed telemetry.
		metaItemID, metaItemType, idOK := extractStrictCodexItemIdentity(params)
		if !idOK {
			h.markTurnCompletionCorruptedLocked(runtimeTurnID)
			return
		}
		// Pre-telemetry non-revivable terminal tombstoning runs FIRST under ONE h.mu lock.
		h.markItemTerminalLocked(runtimeTurnID, metaItemID, classifyCodexItemKind(metaItemType), recvSeq)

		var p struct {
			Item codexThreadItem `json:"item"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		p.Item.ID = metaItemID
		p.Item.Type = metaItemType
		if p.Item.Type == "agentMessage" {
			digest := sha256.Sum256([]byte(p.Item.ID))
			_, alreadyStreamed := h.streamedMessageItems[digest]
			delete(h.streamedMessageItems, digest)
			if !alreadyStreamed && p.Item.Text != "" {
				safe := h.redactStreamDeltaLocked("message", p.Item.Text)
				if safe != "" {
					h.emitStreaming(BridgeEvent{
						SessionID:    h.sessionID,
						TurnID:       emitTurnID,
						Type:         EventMessageDelta,
						StreamSource: "message",
						Payload: mustMarshalPayload(struct {
							Delta string `json:"delta"`
						}{Delta: safe}),
					})
				}
			}
			return
		}
		name, _, _, isTool := h.describeToolItem(p.Item)
		if !isTool {
			return
		}
		if !admitToolCompleteLocked(&h.admittedTools, p.Item.ID) {
			return
		}
		status, summary := h.codexToolCompletion(p.Item)
		sanitized := sanitizeToolLifecyclePayload(h.redactor, p.Item.ID, name, "", "", status, summary)
		h.emitCritical(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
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
}

func (h *codexSessionHandle) emitValidatedTerminalNotification(method string, params json.RawMessage, emitTurnID string) {
	switch method {
	case "turn/completed":
		status, turnErr, ok := parseCodexTurnCompleted(params)
		if !ok {
			return
		}
		if status == "failed" {
			code, msg := h.extractTurnError(turnErr, "turn_failed", "turn failed")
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
		h.callbacks.Emit(BridgeEvent{
			SessionID: h.sessionID,
			TurnID:    emitTurnID,
			Type:      EventTurnCompleted,
			Payload: mustMarshalPayload(struct {
				TurnID     string `json:"turnId"`
				StopReason string `json:"stopReason,omitempty"`
			}{
				TurnID:     emitTurnID,
				StopReason: status,
			}),
		})

	case "error":
		willRetry, turnErr, ok := parseCodexErrorNotification(params)
		if !ok || willRetry {
			return
		}
		code, msg := h.extractTurnError(turnErr, "codex_error", "agent reported an error")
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

func extractStrictCodexApprovalIDs(params json.RawMessage) (threadID, turnID string, ok bool) {
	fields, err := decodeStrictJSONObjectFields(params, []string{"threadId", "turnId"})
	if err != nil {
		return "", "", false
	}
	rawThread, hasThread := fields["threadId"]
	rawTurn, hasTurn := fields["turnId"]
	if !hasThread || !hasTurn {
		return "", "", false
	}
	threadID, err = decodeStrictJSONString(rawThread)
	if err != nil || threadID == "" {
		return "", "", false
	}
	turnID, err = decodeStrictJSONString(rawTurn)
	if err != nil || turnID == "" {
		return "", "", false
	}
	return threadID, turnID, true
}

func (h *codexSessionHandle) handleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "item/commandExecution/requestApproval":
		reqThreadID, reqTurnID, idsOK := extractStrictCodexApprovalIDs(params)
		if !idsOK {
			return map[string]any{"decision": "decline"}, nil
		}
		reqItemID, reqKind, reqCmd, hasReqCmd, reqCwd, hasReqCwd, reqReason, reqActions, hasNetEsc, hasSubcmdApprID, fieldsOK := decodeStrictCodexCommandApprovalParams(params)
		if !fieldsOK {
			return map[string]any{"decision": "decline"}, nil
		}
		// Auto-decline non-command (stdin/subcommand), Codex zsh exec-bridge
		// subcommand callbacks (non-null approvalId), or network-policy escalation
		// variants BEFORE awaiting turn ownership so unsupported callbacks always
		// return decline immediately.
		if (reqKind != "" && reqKind != "command") || hasNetEsc || hasSubcmdApprID {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, capturedGen, capturedPub, ok := h.waitAndMatchActiveApproval(ctx, reqThreadID, reqTurnID)
		if !ok {
			if h.isPreparedTurnCanceled(ctx, reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}
		reqSeq, hasSeq := rpcRequestSeq(ctx)
		if !hasSeq {
			reqSeq = h.synthRecvSeq.Add(1)
		}
		tracked, hasTracked, blocked := h.lookupCommandExecItem(reqTurnID, reqItemID, reqSeq)
		if blocked {
			return map[string]any{"decision": "decline"}, nil
		}
		// If BOTH the approval request and prior item/started supply command or
		// cwd and they disagree, fail closed immediately.
		if hasTracked {
			if hasReqCmd && reqCmd != "" && tracked.CommandExec.Command != "" && reqCmd != tracked.CommandExec.Command {
				return map[string]any{"decision": "decline"}, nil
			}
			if hasReqCwd && reqCwd != "" && tracked.CommandExec.Cwd != "" && reqCwd != tracked.CommandExec.Cwd {
				return map[string]any{"decision": "decline"}, nil
			}
		}
		effectiveCmd := reqCmd
		if effectiveCmd == "" && hasTracked {
			effectiveCmd = tracked.CommandExec.Command
		}
		effectiveCwd := reqCwd
		if effectiveCwd == "" && hasTracked {
			effectiveCwd = tracked.CommandExec.Cwd
		}
		// Require exact, non-empty, unredacted command AND cwd (never fall back
		// to a generic "Run command" prompt without exact execution identity).
		if effectiveCmd == "" || effectiveCwd == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		if h.redactor.scrubString(effectiveCmd) != effectiveCmd || h.redactor.scrubString(effectiveCwd) != effectiveCwd {
			return map[string]any{"decision": "decline"}, nil
		}
		// Always use unconditional strconv.Quote for Command and Cwd so the
		// approval preview is strictly injective (distinct raw values can never
		// render to identical previews).
		displayCmd := strconv.Quote(effectiveCmd)
		displayCwd := strconv.Quote(effectiveCwd)
		cmdProposal := "Command: " + displayCmd + "\nCwd: " + displayCwd
		if len(cmdProposal) > maxCodexCommandSummaryBytes {
			return map[string]any{"decision": "decline"}, nil
		}
		detailParts := []string{cmdProposal}
		if reason := h.redactor.scrubString(strings.TrimSpace(reqReason)); reason != "" {
			detailParts = append(detailParts, boundUTF8Bytes("Reason: "+reason, maxCodexFileChangeMetaBytes))
		}
		if actions := h.redactor.scrubString(strings.TrimSpace(reqActions)); actions != "" {
			detailParts = append(detailParts, boundUTF8Bytes("Actions: "+actions, maxCodexFileChangeMetaBytes))
		}
		title := "Run command: " + truncateText(displayCmd, 80)
		apprCtx, cleanup, regOK := h.registerApprovalCancel(ctx, reqTurnID, capturedGen, capturedPub)
		if !regOK {
			if h.isTurnCanceled(reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}
		defer cleanup()
		if !h.waitPriorEmits(apprCtx) {
			if h.isTurnCanceled(reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}

		dec, err := invokeApprovalCallback(apprCtx, h.callbacks, ApprovalRequest{
			TurnID:  emitTurnID,
			Kind:    ApprovalKindCommand,
			Title:   title,
			Detail:  strings.Join(detailParts, "\n\n"),
			Command: displayCmd,
			Cwd:     displayCwd,
		})
		reval := codexApprovalRevalidate{
			kind:                 codexItemKindCommandExecution,
			itemID:               reqItemID,
			recvSeq:              tracked.RecvSeq,
			hadTracked:           hasTracked,
			capturedTurnGen:      capturedGen,
			capturedPublicTurnID: capturedPub,
		}
		return h.sendApprovalDecision(ctx, reqTurnID, emitTurnID, reval, dec, err), nil

	case "item/fileChange/requestApproval":
		reqThreadID, reqTurnID, idsOK := extractStrictCodexApprovalIDs(params)
		if !idsOK {
			return map[string]any{"decision": "decline"}, nil
		}
		reqItemID, reqReason, reqGrantRoot, fieldsOK := decodeStrictCodexFileChangeApprovalParams(params)
		if !fieldsOK {
			return map[string]any{"decision": "decline"}, nil
		}
		emitTurnID, capturedGen, capturedPub, ok := h.waitAndMatchActiveApproval(ctx, reqThreadID, reqTurnID)
		if !ok {
			if h.isPreparedTurnCanceled(ctx, reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}
		// Fail closed unless item/started supplied validated, non-empty proposed
		// file paths/kinds/diffs for this exact (turnID, itemID) strictly BEFORE
		// this approval request arrived on stdout — never prompt blind file writes.
		reqSeq, hasSeq := rpcRequestSeq(ctx)
		if !hasSeq {
			reqSeq = h.synthRecvSeq.Add(1)
		}
		trackedFC, hasSummary := h.lookupFileChangeItem(reqTurnID, reqItemID, reqSeq)
		if !hasSummary || strings.TrimSpace(trackedFC.FileChange.Detail) == "" {
			return map[string]any{"decision": "decline"}, nil
		}
		// Place the file-change proposal (affected paths/kinds/move_path + diff
		// preview, bounded within its dedicated 3072-byte budget) FIRST so long
		// optional reason/grantRoot metadata can never hide or truncate it.
		detailParts := []string{trackedFC.FileChange.Detail}
		if reason := h.redactor.scrubString(strings.TrimSpace(reqReason)); reason != "" {
			detailParts = append(detailParts, boundUTF8Bytes("Reason: "+reason, maxCodexFileChangeMetaBytes))
		}
		if root := h.redactor.scrubString(strings.TrimSpace(reqGrantRoot)); root != "" {
			detailParts = append(detailParts, boundUTF8Bytes("Requested write root: "+root, maxCodexFileChangeMetaBytes))
		}
		detail := strings.Join(detailParts, "\n\n")
		apprCtx, cleanup, regOK := h.registerApprovalCancel(ctx, reqTurnID, capturedGen, capturedPub)
		if !regOK {
			if h.isTurnCanceled(reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}
		defer cleanup()
		if !h.waitPriorEmits(apprCtx) {
			if h.isTurnCanceled(reqTurnID) {
				return map[string]any{"decision": "cancel"}, nil
			}
			return map[string]any{"decision": "decline"}, nil
		}

		dec, err := invokeApprovalCallback(apprCtx, h.callbacks, ApprovalRequest{
			TurnID: emitTurnID,
			Kind:   ApprovalKindFileChange,
			Title:  trackedFC.FileChange.Title,
			Detail: detail,
		})
		reval := codexApprovalRevalidate{
			kind:                 codexItemKindFileChange,
			itemID:               reqItemID,
			recvSeq:              trackedFC.RecvSeq,
			capturedTurnGen:      capturedGen,
			capturedPublicTurnID: capturedPub,
		}
		return h.sendApprovalDecision(ctx, reqTurnID, emitTurnID, reval, dec, err), nil

	case "item/permissions/requestApproval":
		// Fail closed immediately: never grant additional sandbox/filesystem/network
		// permission escalations beyond the session's read-only sandbox policy.
		if reqThreadID, reqTurnID, idsOK := extractStrictCodexApprovalIDs(params); idsOK {
			var p struct {
				ItemID string `json:"itemId"`
			}
			_ = json.Unmarshal(params, &p)
			if p.ItemID != "" {
				if emitTurnID, matchedGen, matchedPub, ok := h.waitAndMatchActiveApproval(ctx, reqThreadID, reqTurnID); ok {
					if hook := h.beforePermDenyEmitLock; hook != nil {
						hook()
					}
					h.mu.Lock()
					stillOwns := !h.closed && !h.retiring &&
						h.activeTurnID == reqTurnID &&
						h.activeTurnGen == matchedGen &&
						h.activePublicTurnID == matchedPub
					if stillOwns && admitToolCompleteLocked(&h.admittedTools, p.ItemID) {
						sanitized := sanitizeToolLifecyclePayload(
							h.redactor,
							p.ItemID,
							"permissions",
							"",
							"",
							"failed",
							"Denied sandbox permission escalation (read-only policy enforced)",
						)
						h.emitCritical(BridgeEvent{
							SessionID: h.sessionID,
							TurnID:    emitTurnID,
							Type:      EventToolCompleted,
							Payload: mustMarshalPayload(struct {
								ToolCallID string `json:"toolCallId"`
								Name       string `json:"name"`
								Status     string `json:"status"`
								Summary    string `json:"summary"`
							}{
								ToolCallID: sanitized.ToolCallID,
								Name:       sanitized.Name,
								Status:     sanitized.Status,
								Summary:    sanitized.Summary,
							}),
						})
					}
					h.mu.Unlock()
				}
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

// sendApprovalDecision atomically rechecks turn cancellation/closure and
// proposal revision invariance, then enqueues the Codex approval reply onto
// rpc.outCh under h.outboundSem AND h.mu (using a pre-reserved non-blocking
// send slot) so no "accept" reply can ever be enqueued after a "turn/interrupt"
// for turnID or after the displayed proposal was superseded/completed/overflowed.
// If reserving or enqueueing the reply times out or fails, the transport is
// retired fail-closed so the child can never resume waiting on a dropped reply.
func (h *codexSessionHandle) sendApprovalDecision(ctx context.Context, turnID, emitTurnID string, reval codexApprovalRevalidate, dec ApprovalDecision, err error) map[string]any {
	sessionCtx := h.sessionCtx
	if sessionCtx == nil {
		sessionCtx = context.Background()
	}
	replyCtx, cancelReply := context.WithTimeout(sessionCtx, approvalReplyEnqueueTimeout)
	defer cancelReply()

	if !h.acquireOutbound(replyCtx) {
		outcome := map[string]any{"decision": "cancel"}
		if respond := rpcResponder(ctx); respond != nil {
			_ = respond(replyCtx, outcome, nil)
		}
		emitDone, notifyGone, cancels, rpcToClose := h.beginReplyEnqueueFailureRetirement(turnID, emitTurnID)
		h.finishReplyEnqueueFailureRetirement(emitDone, notifyGone, cancels, rpcToClose)
		return outcome
	}

	computeOutcomeLocked := func() map[string]any {
		fenced := h.canceledTurns[turnID] || h.closed || h.retiring || h.isTurnTerminalLocked(turnID)
		staleTurn := h.activeTurnID != turnID ||
			h.activeTurnGen != reval.capturedTurnGen ||
			(reval.capturedPublicTurnID != "" && h.activePublicTurnID != reval.capturedPublicTurnID)
		staleProposal := false
		if !fenced && !staleTurn && reval.itemID != "" {
			cache := h.items[turnID]
			switch reval.kind {
			case codexItemKindFileChange:
				if h.itemsOverflow || cache == nil || cache.completionCorrupted {
					staleProposal = true
				} else {
					cur, ok := cache.items[reval.itemID]
					if !ok || cur.Kind != codexItemKindFileChange || cur.Terminal || cur.Unpreviewable || reval.recvSeq == 0 || cur.RecvSeq != reval.recvSeq {
						staleProposal = true
					}
				}
			case codexItemKindCommandExecution:
				if h.itemsOverflow || (cache != nil && cache.completionCorrupted) {
					staleProposal = true
				} else if reval.hadTracked {
					if cache == nil {
						staleProposal = true
					} else {
						cur, ok := cache.items[reval.itemID]
						if !ok || cur.Kind != codexItemKindCommandExecution || cur.Terminal || cur.Unpreviewable || reval.recvSeq == 0 || cur.RecvSeq != reval.recvSeq {
							staleProposal = true
						}
					}
				} else if cache != nil {
					if cache.overflow {
						staleProposal = true
					} else if _, exists := cache.items[reval.itemID]; exists {
						staleProposal = true
					}
				}
			}
		}
		decision := mapCodexApprovalDecision(dec, err)
		if decision == "accept" {
			if fenced {
				decision = "cancel"
			} else if staleTurn || staleProposal {
				decision = "decline"
			}
		}
		return map[string]any{"decision": decision}
	}

	var outcome map[string]any
	var respErr error
	if replyHandle := rpcReplyHandleFromCtx(ctx); replyHandle != nil {
		// Step 1: Reserve send capacity BEFORE acquiring h.mu so readLoop can
		// freely deliver superseding item/started or item/completed while outCh
		// is backpressured (zero deadlock risk).
		res, resErr := replyHandle.Reserve(replyCtx)
		if resErr != nil {
			outcome = map[string]any{"decision": "cancel"}
			emitDone, notifyGone, cancels, rpcToClose := h.beginReplyEnqueueFailureRetirement(turnID, emitTurnID)
			h.releaseOutbound()
			h.finishReplyEnqueueFailureRetirement(emitDone, notifyGone, cancels, rpcToClose)
			return outcome
		}
		// Step 2: Revalidate turn & exact proposal revision AND enqueue the
		// reply non-blockingly WHILE STILL HOLDING h.mu!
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
		// Fence retirement (h.retiring/h.closed) and fail transport synchronously
		// BEFORE releasing h.outboundSem so a second waiting approval handler can
		// never acquire outboundSem and enqueue "accept".
		emitDone, notifyGone, cancels, rpcToClose := h.beginReplyEnqueueFailureRetirement(turnID, emitTurnID)
		h.releaseOutbound()
		h.finishReplyEnqueueFailureRetirement(emitDone, notifyGone, cancels, rpcToClose)
		return outcome
	}
	h.releaseOutbound()
	return outcome
}

// beginReplyEnqueueFailureRetirement synchronously marks the Codex session
// retiring/closed, captures the currently active turn (including a successor
// turn in activeStart awaiting its runtime ID) so it receives turn.failed,
// enqueues EventTurnFailed onto the handle's single FIFO emitter under h.mu,
// and fails the transport closed. OnTransportClosed is armed ONLY after
// EventTurnFailed emission completes inside finishReplyEnqueueFailureRetirement.
func (h *codexSessionHandle) beginReplyEnqueueFailureRetirement(runtimeTurnID, emitTurnID string) (chan struct{}, bool, []context.CancelFunc, *stdioRPCClient) {
	h.mu.Lock()
	wasClosed := h.closed
	h.retiring = true
	h.closed = true
	// Always prefer failing the CURRENTLY active turn (including a successor
	// turn in activeStart awaiting runtime ID) over a stale approval's turn.
	targetRuntime := h.activeTurnID
	targetEmit := h.emitTurnIDLocked()
	if targetRuntime == "" && h.activeStart != nil {
		targetRuntime = h.activeStart.runtimeTurnID
		targetEmit = h.activeStart.publicTurnID
	}
	if targetRuntime == "" && targetEmit == "" {
		targetRuntime = runtimeTurnID
		targetEmit = emitTurnID
	}
	var shouldEmit bool
	if !wasClosed && targetEmit != "" {
		if targetRuntime != "" {
			shouldEmit = h.markTurnTerminalLocked(targetRuntime)
		} else {
			shouldEmit = h.markTurnTerminalLocked(targetEmit)
		}
	}
	h.clearStartLocked(h.activeStart)
	cancels := h.takeApprovalCancelsLocked()
	rpcToClose := h.rpc
	var emitDone chan struct{}
	if shouldEmit {
		h.flushStreamsLocked(targetEmit)
		finalEmitTurnID := targetEmit
		emitDone = h.dispatchOrderedTerminalEmitLocked(func() {
			h.callbacks.Emit(BridgeEvent{
				SessionID: h.sessionID,
				TurnID:    finalEmitTurnID,
				Type:      EventTurnFailed,
				Payload: mustMarshalPayload(struct {
					TurnID  string `json:"turnId"`
					Code    string `json:"code"`
					Message string `json:"message"`
				}{
					TurnID:  finalEmitTurnID,
					Code:    "approval_reply_failed",
					Message: "agent approval reply failed to send",
				}),
			})
		})
	}
	h.mu.Unlock()

	if rpcToClose != nil {
		rpcToClose.failTransport(errTransportClosed)
	}
	return emitDone, !wasClosed, cancels, rpcToClose
}

// finishReplyEnqueueFailureRetirement cancels pending approvals, waits for the
// queued turn.failed emit when applicable, closes the child process, and ONLY
// THEN marks transportClosedReady and invokes OnTransportClosed asynchronously
// so the server-request goroutine can return and unblock stdioRPCClient.reqWG.
func (h *codexSessionHandle) finishReplyEnqueueFailureRetirement(emitDone chan struct{}, notifyGone bool, cancels []context.CancelFunc, rpcToClose *stdioRPCClient) {
	for _, fn := range cancels {
		fn()
	}
	go func() {
		if emitDone != nil {
			<-emitDone
		}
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

// decodeStrictCodexFileChangeApprovalParams strictly decodes itemId and
// optional reason/grantRoot from item/fileChange/requestApproval params.
func decodeStrictCodexFileChangeApprovalParams(params json.RawMessage) (itemID, reason, grantRoot string, ok bool) {
	fields, err := decodeStrictJSONObjectFields(params, []string{"itemId", "reason", "grantRoot"})
	if err != nil {
		return "", "", "", false
	}
	itemRaw, hasItem := fields["itemId"]
	if !hasItem {
		return "", "", "", false
	}
	itemID, err = decodeStrictJSONString(itemRaw)
	if err != nil || itemID == "" {
		return "", "", "", false
	}
	if reasonRaw, hasReason := fields["reason"]; hasReason && hasNonNullJSON(reasonRaw) {
		reason, err = decodeStrictJSONString(reasonRaw)
		if err != nil {
			return "", "", "", false
		}
	}
	if rootRaw, hasRoot := fields["grantRoot"]; hasRoot && hasNonNullJSON(rootRaw) {
		grantRoot, err = decodeStrictJSONString(rootRaw)
		if err != nil {
			return "", "", "", false
		}
	}
	return itemID, reason, grantRoot, true
}

// decodeCodexFileChangeProposal strictly decodes a Codex FileChangeThreadItem
// from item/started params, validates every proposed change entry, redacts
// secrets BEFORE bounding, and builds an operator-visible Title and Detail.
func decodeCodexFileChangeProposal(params json.RawMessage, redactor secretRedactor) (string, codexFileChangeSummary, bool) {
	paramsFields, err := decodeStrictJSONObjectFields(params, []string{"item"})
	if err != nil {
		return "", codexFileChangeSummary{}, false
	}
	itemRaw, hasItem := paramsFields["item"]
	if !hasItem {
		return "", codexFileChangeSummary{}, false
	}
	itemFields, err := decodeStrictJSONObjectFields(itemRaw, []string{"id", "type", "changes"})
	if err != nil {
		return "", codexFileChangeSummary{}, false
	}
	typeRaw, hasType := itemFields["type"]
	idRaw, hasID := itemFields["id"]
	changesRaw, hasChanges := itemFields["changes"]
	if !hasType || !hasID || !hasChanges {
		return "", codexFileChangeSummary{}, false
	}
	itemType, err := decodeStrictJSONString(typeRaw)
	if err != nil || itemType != "fileChange" {
		return "", codexFileChangeSummary{}, false
	}
	itemID, err := decodeStrictJSONString(idRaw)
	if err != nil || itemID == "" {
		return "", codexFileChangeSummary{}, false
	}
	trimmedChanges := bytes.TrimSpace(changesRaw)
	if len(trimmedChanges) == 0 || trimmedChanges[0] != '[' {
		return "", codexFileChangeSummary{}, false
	}
	var rawChanges []json.RawMessage
	if err := json.Unmarshal(trimmedChanges, &rawChanges); err != nil || len(rawChanges) == 0 || len(rawChanges) > maxCodexFileChangeEntries {
		return "", codexFileChangeSummary{}, false
	}

	type parsedChange struct {
		displayPath     string
		kind            string
		displayMovePath string
		diff            string
	}
	entries := make([]parsedChange, 0, len(rawChanges))
	for _, rawElem := range rawChanges {
		cFields, cErr := decodeStrictJSONObjectFields(rawElem, []string{"path", "kind", "diff"})
		if cErr != nil {
			return "", codexFileChangeSummary{}, false
		}
		pathRaw, okPath := cFields["path"]
		kindRaw, okKind := cFields["kind"]
		diffRaw, okDiff := cFields["diff"]
		if !okPath || !okKind || !okDiff {
			return "", codexFileChangeSummary{}, false
		}
		pathVal, errPath := decodeStrictJSONString(pathRaw)
		diffVal, errDiff := decodeStrictJSONString(diffRaw)
		if errPath != nil || errDiff != nil || pathVal == "" {
			return "", codexFileChangeSummary{}, false
		}
		kindFields, kErr := decodeStrictJSONObjectFields(kindRaw, []string{"type", "move_path"})
		if kErr != nil {
			return "", codexFileChangeSummary{}, false
		}
		kindTypeRaw, okKindType := kindFields["type"]
		if !okKindType {
			return "", codexFileChangeSummary{}, false
		}
		kindType, errKindType := decodeStrictJSONString(kindTypeRaw)
		if errKindType != nil || (kindType != "add" && kindType != "delete" && kindType != "update") {
			return "", codexFileChangeSummary{}, false
		}
		scrubbedPath := redactor.scrubString(pathVal)
		if scrubbedPath != pathVal {
			// Never ask the operator to approve a file whose exact path cannot be
			// displayed safely without redaction.
			return "", codexFileChangeSummary{}, false
		}
		var displayMovePath string
		if moveRaw, hasMove := kindFields["move_path"]; hasMove && hasNonNullJSON(moveRaw) {
			mp, errMove := decodeStrictJSONString(moveRaw)
			if errMove != nil || mp == "" {
				return "", codexFileChangeSummary{}, false
			}
			scrubbedMove := redactor.scrubString(mp)
			if scrubbedMove != mp {
				return "", codexFileChangeSummary{}, false
			}
			displayMovePath = formatExactFilePath(scrubbedMove)
		}
		entries = append(entries, parsedChange{
			displayPath:     formatExactFilePath(scrubbedPath),
			kind:            kindType,
			displayMovePath: displayMovePath,
			diff:            redactor.scrubString(diffVal),
		})
	}

	var title string
	if len(entries) == 1 {
		first := entries[0]
		label := first.kind + " " + first.displayPath
		if first.displayMovePath != "" {
			label += " -> " + first.displayMovePath
		}
		title = "Apply file changes: " + truncateText(label, 80)
	} else {
		title = fmt.Sprintf("Apply file changes (%d files): %s", len(entries), truncateText(entries[0].displayPath, 60))
	}

	var headerBuf strings.Builder
	headerBuf.WriteString("Files:\n")
	for _, e := range entries {
		headerBuf.WriteString("- ")
		headerBuf.WriteString(e.kind)
		headerBuf.WriteByte(' ')
		headerBuf.WriteString(e.displayPath)
		if e.displayMovePath != "" {
			headerBuf.WriteString(" -> ")
			headerBuf.WriteString(e.displayMovePath)
		}
		headerBuf.WriteByte('\n')
	}
	if headerBuf.Len() > maxCodexFileChangeSummaryBytes {
		// Cannot fit every affected file's complete identity inside the reserved
		// proposal budget -> decline fail-closed rather than hiding paths.
		return "", codexFileChangeSummary{}, false
	}

	type diffSpec struct {
		displayPath string
		normDiff    string
		minReq      int
		overhead    int
	}
	var diffs []diffSpec
	for _, e := range entries {
		if e.diff == "" {
			continue
		}
		norm := strings.TrimRight(e.diff, "\n")
		if norm == "" {
			norm = strconv.Quote(e.diff)
		}
		minReq := len(norm)
		if minReq > minCodexFileChangeDiffPreviewBytes+len(codexTruncatedSuffix) {
			minReq = minCodexFileChangeDiffPreviewBytes + len(codexTruncatedSuffix)
		}
		diffs = append(diffs, diffSpec{
			displayPath: e.displayPath,
			normDiff:    norm,
			minReq:      minReq,
		})
	}

	if len(diffs) == 0 {
		detail := strings.TrimRight(headerBuf.String(), "\n")
		if strings.TrimSpace(detail) == "" || len(detail) > maxCodexFileChangeSummaryBytes {
			return "", codexFileChangeSummary{}, false
		}
		return itemID, codexFileChangeSummary{
			Title:  title,
			Detail: detail,
		}, true
	}

	const diffBanner = "\nDiff:\n"
	totalOverhead := len(diffBanner)
	totalMinDiff := 0
	for i := range diffs {
		oh := len("--- ") + len(diffs[i].displayPath) + 1
		if i < len(diffs)-1 {
			oh++ // newline separating consecutive diff blocks
		}
		diffs[i].overhead = oh
		totalOverhead += oh
		totalMinDiff += diffs[i].minReq
	}
	availForDiffs := maxCodexFileChangeSummaryBytes - headerBuf.Len() - totalOverhead
	if availForDiffs < totalMinDiff {
		// Budget cannot hold all file headers plus a meaningful diff preview for
		// EVERY diff-bearing entry -> decline fail-closed.
		return "", codexFileChangeSummary{}, false
	}

	// Fair water-filling budget allocation across diff-bearing entries so short
	// diffs render in full and longer diffs split remaining space fairly while
	// every entry receives at least its minimum meaningful threshold.
	alloc := make([]int, len(diffs))
	settled := make([]bool, len(diffs))
	remBudget := availForDiffs
	remCount := len(diffs)
	for remCount > 0 {
		share := remBudget / remCount
		progressed := false
		for i, ds := range diffs {
			if settled[i] {
				continue
			}
			if len(ds.normDiff) <= share {
				alloc[i] = len(ds.normDiff)
				settled[i] = true
				remBudget -= alloc[i]
				remCount--
				progressed = true
			}
		}
		if !progressed {
			base := remBudget / remCount
			extra := remBudget % remCount
			for i := range diffs {
				if settled[i] {
					continue
				}
				a := base
				if extra > 0 {
					a++
					extra--
				}
				alloc[i] = a
				settled[i] = true
			}
			break
		}
	}

	var b strings.Builder
	b.Grow(maxCodexFileChangeSummaryBytes)
	b.WriteString(headerBuf.String())
	b.WriteString(diffBanner)
	for i, ds := range diffs {
		if alloc[i] < ds.minReq {
			return "", codexFileChangeSummary{}, false
		}
		preview := ds.normDiff
		if len(preview) > alloc[i] {
			preview = boundUTF8Bytes(preview, alloc[i])
			body := strings.TrimSuffix(preview, codexTruncatedSuffix)
			if len(body) < minCodexFileChangeDiffPreviewBytes || (strings.TrimSpace(ds.normDiff) != "" && strings.TrimSpace(body) == "") {
				return "", codexFileChangeSummary{}, false
			}
		} else if len(preview) == 0 {
			return "", codexFileChangeSummary{}, false
		}
		b.WriteString("--- ")
		b.WriteString(ds.displayPath)
		b.WriteByte('\n')
		b.WriteString(preview)
		if i < len(diffs)-1 {
			b.WriteByte('\n')
		}
	}

	detail := b.String()
	if strings.TrimSpace(detail) == "" || len(detail) > maxCodexFileChangeSummaryBytes {
		return "", codexFileChangeSummary{}, false
	}
	return itemID, codexFileChangeSummary{
		Title:  title,
		Detail: detail,
	}, true
}

// formatExactCommandText preserves exact command text without trimming spaces;
// commands with leading/trailing whitespace, tabs/newlines/control/non-graphic/
// format runes, or non-ASCII whitespace are quoted unambiguously via
// strconv.Quote while ordinary single-line commands remain human-readable.
func formatExactCommandText(cmd string) string {
	if strings.TrimSpace(cmd) != cmd {
		return strconv.Quote(cmd)
	}
	for _, r := range cmd {
		if r == ' ' {
			continue
		}
		if unicode.IsSpace(r) || !unicode.IsGraphic(r) || unicode.Is(unicode.Cf, r) {
			return strconv.Quote(cmd)
		}
	}
	return cmd
}

// decodeCodexCommandExecProposal strictly decodes a commandExecution item from
// item/started params, preserving opaque itemId, command, and cwd verbatim.
func decodeCodexCommandExecProposal(params json.RawMessage) (string, codexCommandExecSummary, bool) {
	paramsFields, err := decodeStrictJSONObjectFields(params, []string{"item"})
	if err != nil {
		return "", codexCommandExecSummary{}, false
	}
	itemRaw, hasItem := paramsFields["item"]
	if !hasItem {
		return "", codexCommandExecSummary{}, false
	}
	itemFields, err := decodeStrictJSONObjectFields(itemRaw, []string{"id", "type", "command", "cwd"})
	if err != nil {
		return "", codexCommandExecSummary{}, false
	}
	typeRaw, hasType := itemFields["type"]
	idRaw, hasID := itemFields["id"]
	if !hasType || !hasID {
		return "", codexCommandExecSummary{}, false
	}
	itemType, err := decodeStrictJSONString(typeRaw)
	if err != nil || itemType != "commandExecution" {
		return "", codexCommandExecSummary{}, false
	}
	itemID, err := decodeStrictJSONString(idRaw)
	if err != nil || itemID == "" {
		return "", codexCommandExecSummary{}, false
	}
	var cmdVal, cwdVal string
	if cmdRaw, hasCmd := itemFields["command"]; hasCmd && hasNonNullJSON(cmdRaw) {
		cmdVal, err = decodeStrictJSONString(cmdRaw)
		if err != nil {
			return "", codexCommandExecSummary{}, false
		}
	}
	if cwdRaw, hasCwd := itemFields["cwd"]; hasCwd && hasNonNullJSON(cwdRaw) {
		cwdVal, err = decodeStrictJSONString(cwdRaw)
		if err != nil {
			return "", codexCommandExecSummary{}, false
		}
	}
	return itemID, codexCommandExecSummary{
		Command: cmdVal,
		Cwd:     cwdVal,
	}, true
}

// decodeStrictCodexCommandApprovalParams strictly decodes item/commandExecution/
// requestApproval params, preserving exact verbatim itemId, command, and cwd.
func decodeStrictCodexCommandApprovalParams(params json.RawMessage) (
	itemID, kind, command string, hasCommand bool, cwd string, hasCwd bool,
	reason, actions string, hasNetworkEscalation, hasSubcommandApprovalID, ok bool,
) {
	fields, err := decodeStrictJSONObjectFields(params, []string{"itemId", "kind", "command", "cwd", "reason", "commandActions", "networkApprovalContext", "approvalId"})
	if err != nil {
		return "", "", "", false, "", false, "", "", false, false, false
	}
	itemRaw, hasItem := fields["itemId"]
	if !hasItem {
		return "", "", "", false, "", false, "", "", false, false, false
	}
	itemID, err = decodeStrictJSONString(itemRaw)
	if err != nil || itemID == "" {
		return "", "", "", false, "", false, "", "", false, false, false
	}
	if kindRaw, hasKind := fields["kind"]; hasKind && hasNonNullJSON(kindRaw) {
		kind, err = decodeStrictJSONString(kindRaw)
		if err != nil {
			return "", "", "", false, "", false, "", "", false, false, false
		}
	}
	if cmdRaw, okCmd := fields["command"]; okCmd && hasNonNullJSON(cmdRaw) {
		command, err = decodeStrictJSONString(cmdRaw)
		if err != nil {
			return "", "", "", false, "", false, "", "", false, false, false
		}
		hasCommand = true
	}
	if cwdRaw, okCwd := fields["cwd"]; okCwd && hasNonNullJSON(cwdRaw) {
		cwd, err = decodeStrictJSONString(cwdRaw)
		if err != nil {
			return "", "", "", false, "", false, "", "", false, false, false
		}
		hasCwd = true
	}
	if reasonRaw, okReason := fields["reason"]; okReason && hasNonNullJSON(reasonRaw) {
		reason, err = decodeStrictJSONString(reasonRaw)
		if err != nil {
			return "", "", "", false, "", false, "", "", false, false, false
		}
	}
	if actRaw, okAct := fields["commandActions"]; okAct && hasNonNullJSON(actRaw) {
		var compact bytes.Buffer
		if cErr := json.Compact(&compact, actRaw); cErr == nil {
			actions = compact.String()
		}
	}
	if netRaw, okNet := fields["networkApprovalContext"]; okNet && hasNonNullJSON(netRaw) {
		hasNetworkEscalation = true
	}
	if apprIDRaw, okApprID := fields["approvalId"]; okApprID && hasNonNullJSON(apprIDRaw) {
		hasSubcommandApprovalID = true
	}
	return itemID, kind, command, hasCommand, cwd, hasCwd, reason, actions, hasNetworkEscalation, hasSubcommandApprovalID, true
}

// formatExactFilePath preserves exact path identity without trimming whitespace;
// paths containing any whitespace (leading, trailing, interior, or Unicode
// whitespace/line separators), control/non-graphic/format runes, quotes,
// backslashes, or "->" are rendered unambiguously with strconv.Quote so they
// cannot spoof paths or inject lines into the approval preview.
func formatExactFilePath(p string) string {
	if strings.Contains(p, "->") {
		return strconv.Quote(p)
	}
	for _, r := range p {
		if unicode.IsSpace(r) || !unicode.IsGraphic(r) || unicode.Is(unicode.Cf, r) || r == '"' || r == '\'' || r == '\\' {
			return strconv.Quote(p)
		}
	}
	return p
}

func boundUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(codexTruncatedSuffix) {
		return s[:maxBytes]
	}
	limit := maxBytes - len(codexTruncatedSuffix)
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return strings.TrimRight(s[:cut], "\n") + codexTruncatedSuffix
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
