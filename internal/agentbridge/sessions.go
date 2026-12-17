package agentbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

type transportExitNotifier interface {
	OnTransportClosed(fn func())
}

type capabilityDescriber interface {
	DescribeAdapter() AdapterInfo
}

type rescanableRuntime interface {
	Rescan(ctx context.Context)
}

type managedSession struct {
	authCtx            context.Context
	id                 string
	ownerAuthSessionID string
	adapterID          string
	action             Action
	workspaceID        string
	workspaceDir       string
	ephemeralWorkspace bool
	createdAt          time.Time
	hub                *EventHub
	handle             SessionHandle
	manager            *SessionManager
	streams            *streamRedactor

	mu                  sync.Mutex
	closed              bool
	turnActive          bool
	activeTurnID        string
	activeRuntimeTurnID string
	approvals           map[string]*pendingApproval
}

type SessionInfo struct {
	SessionID   string    `json:"sessionId"`
	Adapter     string    `json:"adapter"`
	Action      Action    `json:"action"`
	WorkspaceID string    `json:"workspaceId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

type CreateSessionParams struct {
	AuthSessionID string
	AuthCtx       context.Context
	AdapterID     string
	WorkspaceID   string
	Action        Action
	Context       json.RawMessage
	Model         string
	Effort        string
	Ephemeral     *bool
}

type SessionManagerConfig struct {
	Runtimes           []Runtime
	Workspaces         *WorkspaceRegistry
	MCPConfig          MCPConfig
	MaxSessionsPerAuth int
	EventBufferSize    int
	ApprovalTimeout    time.Duration
	Now                func() time.Time
	Logf               func(format string, args ...any)
	isAuthValid        func(authSessionID string) bool
}

type SessionManager struct {
	runtimes           map[string]Runtime
	runtimeOrder       []string
	workspaces         *WorkspaceRegistry
	mcpMu              sync.RWMutex
	mcpConfig          MCPConfig
	redactor           secretRedactor
	redactedSecrets    []string
	maxSessionsPerAuth int
	eventBufferSize    int
	approvalTimeout    time.Duration
	now                func() time.Time
	logFn              func(format string, args ...any)
	isAuthValid        func(authSessionID string) bool
	managerCtx         context.Context
	managerCancel      context.CancelFunc

	mu             sync.Mutex
	closed         bool
	sessions       map[string]*managedSession
	reservedByAuth map[string]int
	wg             sync.WaitGroup
}

func appendUniqueSecrets(existing []string, secrets ...string) []string {
	out := append([]string(nil), existing...)
	for _, s := range secrets {
		if s == "" {
			continue
		}
		dup := false
		for _, cur := range out {
			if cur == s {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, s)
		}
	}
	const maxRetainedSecrets = 64
	if len(out) > maxRetainedSecrets {
		out = append([]string(nil), out[len(out)-maxRetainedSecrets:]...)
	}
	return out
}

func (m *SessionManager) currentMCP() (MCPConfig, secretRedactor) {
	m.mcpMu.RLock()
	cfg := m.mcpConfig
	red := m.redactor
	m.mcpMu.RUnlock()
	return cfg, red
}

func (m *SessionManager) currentRedactor() secretRedactor {
	m.mcpMu.RLock()
	red := m.redactor
	m.mcpMu.RUnlock()
	return red
}

// SetMCPConfig atomically updates the live MCPConfig used by subsequent sessions
// while retaining previously configured secrets in the redactor so in-flight
// sessions never leak rotated or cleared credentials.
func (m *SessionManager) SetMCPConfig(cfg MCPConfig) {
	m.mcpMu.Lock()
	m.mcpConfig = cfg
	if cfg.PersonalToken != "" || cfg.URL != "" {
		m.redactedSecrets = appendUniqueSecrets(m.redactedSecrets, cfg.PersonalToken, cfg.URL)
		m.redactor = newSecretRedactor(m.redactedSecrets...)
	}
	m.mcpMu.Unlock()
}

func NewSessionManager(cfg SessionManagerConfig) (*SessionManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logFn := cfg.Logf
	if logFn == nil {
		logFn = log.Printf
	}
	runtimes := make(map[string]Runtime, len(cfg.Runtimes))
	order := make([]string, 0, len(cfg.Runtimes))
	for _, rt := range cfg.Runtimes {
		if rt == nil {
			continue
		}
		id := strings.TrimSpace(rt.ID())
		if id == "" {
			return nil, errors.New("runtime adapter ID must not be empty")
		}
		if _, dup := runtimes[id]; dup {
			return nil, fmt.Errorf("duplicate runtime adapter ID %q", id)
		}
		runtimes[id] = rt
		order = append(order, id)
	}
	managerCtx, managerCancel := context.WithCancel(context.Background())
	initialSecrets := appendUniqueSecrets(nil, cfg.MCPConfig.PersonalToken, cfg.MCPConfig.URL)
	return &SessionManager{
		runtimes:           runtimes,
		runtimeOrder:       order,
		workspaces:         cfg.Workspaces,
		mcpConfig:          cfg.MCPConfig,
		redactor:           newSecretRedactor(initialSecrets...),
		redactedSecrets:    initialSecrets,
		maxSessionsPerAuth: cmp.Or(cfg.MaxSessionsPerAuth, DefaultMaxSessionsPerAuth),
		eventBufferSize:    cmp.Or(cfg.EventBufferSize, DefaultEventBufferSize),
		approvalTimeout:    cmp.Or(cfg.ApprovalTimeout, DefaultApprovalTimeout),
		now:                nowFn,
		logFn:              logFn,
		isAuthValid:        cfg.isAuthValid,
		managerCtx:         managerCtx,
		managerCancel:      managerCancel,
		sessions:           make(map[string]*managedSession),
		reservedByAuth:     make(map[string]int),
	}, nil
}

func (m *SessionManager) Adapters() []AdapterInfo {
	redactor := m.currentRedactor()
	out := make([]AdapterInfo, 0, len(m.runtimeOrder))
	for _, id := range m.runtimeOrder {
		rt := m.runtimes[id]
		var info AdapterInfo
		if desc, ok := rt.(capabilityDescriber); ok {
			info = desc.DescribeAdapter()
			info.ID = id
			info.DisplayName = cmp.Or(info.DisplayName, rt.DisplayName())
		} else {
			avail, reason := rt.Available()
			info = AdapterInfo{ID: id, DisplayName: rt.DisplayName(), Available: avail}
			if !avail {
				info.UnavailableReason = reason
			}
		}
		if info.Available {
			info.UnavailableReason = ""
		} else {
			info.UnavailableReason = redactor.scrubString(info.UnavailableReason)
		}
		info.CLIVersion = redactor.scrubString(info.CLIVersion)
		info.DefaultModel = redactor.scrubString(info.DefaultModel)
		if len(info.AvailableModels) > 0 {
			scrubbed := make([]string, len(info.AvailableModels))
			for i, mod := range info.AvailableModels {
				scrubbed[i] = redactor.scrubString(mod)
			}
			info.AvailableModels = scrubbed
		}
		out = append(out, info)
	}
	return out
}

func (m *SessionManager) RescanAdapters(ctx context.Context) []AdapterInfo {
	if ctx == nil {
		ctx = context.Background()
	}
	rescanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for _, id := range m.runtimeOrder {
		rt := m.runtimes[id]
		if rr, ok := rt.(rescanableRuntime); ok {
			wg.Add(1)
			go func(r rescanableRuntime) {
				defer wg.Done()
				r.Rescan(rescanCtx)
			}(rr)
		}
	}
	wg.Wait()
	return m.Adapters()
}

func (m *SessionManager) releaseSlot(authSessionID string) {
	m.mu.Lock()
	if n := m.reservedByAuth[authSessionID]; n <= 1 {
		delete(m.reservedByAuth, authSessionID)
	} else {
		m.reservedByAuth[authSessionID] = n - 1
	}
	m.mu.Unlock()
}

var errRuntimeRejected = errors.New("runtime rejected request")

func classifyRuntimeLogReason(err error) string {
	if err == nil {
		return "internal_error"
	}
	var rErr *rpcError
	var syntaxErr *json.SyntaxError
	var unmarshalTypeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errTransportClosed), errors.Is(err, ErrSessionClosed):
		return "transport_closed"
	case errors.Is(err, ErrAdapterUnavailable):
		return "adapter_unavailable"
	case errors.Is(err, errRPCProtocol), errors.Is(err, errRPCLineTooLong),
		errors.As(err, &syntaxErr), errors.As(err, &unmarshalTypeErr):
		return "protocol_error"
	case errors.Is(err, ErrBadRequest):
		return "invalid_request"
	case errors.Is(err, errRuntimeRejected), errors.As(err, &rErr):
		return "runtime_rejected"
	default:
		return "internal_error"
	}
}

func (m *SessionManager) logAdapterID(adapterID string) string {
	if m != nil {
		if _, ok := m.runtimes[adapterID]; ok {
			return sanitizeLogValue(adapterID, 64)
		}
	}
	return "unknown"
}

func (m *SessionManager) logf(format string, args ...any) {
	if m == nil || m.logFn == nil {
		return
	}
	msg := m.currentRedactor().scrubString(fmt.Sprintf(format, args...))
	m.logFn("agentbridge: %s", sanitizeLogValue(msg, 512))
}

func (m *SessionManager) removeEphemeralWorkspace(dir string) {
	if dir == "" {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		m.logf("warning: failed to remove ephemeral workspace: reason=%s", classifyRuntimeLogReason(err))
	}
}

func (m *SessionManager) authExpired(authCtx context.Context, authSessionID string) bool {
	return authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(authSessionID))
}

func (m *SessionManager) CreateSession(ctx context.Context, params CreateSessionParams) (SessionInfo, error) {
	if err := ValidateAction(params.Action); err != nil {
		return SessionInfo{}, err
	}
	if err := ValidateContextEnvelope(params.Action, params.Context); err != nil {
		return SessionInfo{}, err
	}
	model, err := ValidateModel(params.Model)
	if err != nil {
		return SessionInfo{}, err
	}
	effort, err := ValidateEffort(params.Effort)
	if err != nil {
		return SessionInfo{}, err
	}
	rt, ok := m.runtimes[params.AdapterID]
	if !ok {
		m.logf("session start failed: adapter=unknown action=%s code=bad_request reason=invalid_request", string(params.Action))
		return SessionInfo{}, fmt.Errorf("%w: unknown adapter %q", ErrBadRequest, params.AdapterID)
	}
	if avail, reason := rt.Available(); !avail {
		msg := cmp.Or(m.currentRedactor().scrubString(strings.TrimSpace(reason)), "adapter is not available")
		m.logf("session start failed: adapter=%s action=%s code=adapter_unavailable reason=adapter_unavailable",
			m.logAdapterID(params.AdapterID), string(params.Action))
		return SessionInfo{}, fmt.Errorf("%w: %s", ErrAdapterUnavailable, msg)
	}
	authCtx := params.AuthCtx
	if authCtx == nil {
		authCtx = context.Background()
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionClosed
	}
	if m.authExpired(authCtx, params.AuthSessionID) {
		m.mu.Unlock()
		return SessionInfo{}, ErrUnauthorized
	}
	if m.reservedByAuth[params.AuthSessionID] >= m.maxSessionsPerAuth {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionLimitReached
	}
	m.reservedByAuth[params.AuthSessionID]++
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	var (
		committed bool
		wsDir     string
		ephemeral bool
		sess      *managedSession
		handle    SessionHandle
	)
	defer func() {
		if committed {
			return
		}
		if sess != nil {
			sess.mu.Lock()
			sess.closed = true
			sess.mu.Unlock()
			sess.hub.Close()
		}
		if handle != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = handle.Close(closeCtx)
			cancel()
		}
		if ephemeral {
			m.removeEphemeralWorkspace(wsDir)
		}
		m.releaseSlot(params.AuthSessionID)
	}()

	wsDir, ephemeral, err = m.workspaces.Resolve(params.WorkspaceID)
	if err != nil {
		return SessionInfo{}, err
	}
	sessionID, err := GenerateSessionID("sess_", 12)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("mint session id: %w", err)
	}

	mcpCfg, redactor := m.currentMCP()
	now := m.now().UTC()
	sess = &managedSession{
		authCtx: authCtx, id: sessionID, ownerAuthSessionID: params.AuthSessionID,
		adapterID: params.AdapterID, action: params.Action, workspaceID: params.WorkspaceID,
		workspaceDir: wsDir, ephemeralWorkspace: ephemeral, createdAt: now,
		hub: NewEventHub(m.eventBufferSize), manager: m,
		streams: newStreamRedactor(redactor), approvals: make(map[string]*pendingApproval),
	}

	startCtx, cancelStart := context.WithCancel(authCtx)
	stopReq := context.AfterFunc(ctx, cancelStart)
	stopMgr := context.AfterFunc(m.managerCtx, cancelStart)
	handle, err = rt.StartSession(startCtx, SessionStartRequest{
		SessionID:             sessionID,
		WorkspaceDir:          wsDir,
		EphemeralWorkspace:    ephemeral,
		Action:                params.Action,
		Context:               append(json.RawMessage(nil), params.Context...),
		DeveloperInstructions: DeveloperInstructionsForAction(params.Action, mcpCfg.Configured()),
		MCPConfig:             mcpCfg.WithAllowedTools(MCPToolsForAction(params.Action)),
		Model:                 model,
		Effort:                effort,
		Ephemeral:             params.Ephemeral,
	}, &sessionCallbacksAdapter{session: sess})
	stopReq()
	stopMgr()
	cancelStart()

	if err != nil || handle == nil {
		reason := classifyRuntimeLogReason(err)
		adapterName := m.logAdapterID(params.AdapterID)
		if m.authExpired(authCtx, params.AuthSessionID) {
			m.logf("session start failed: session=%s adapter=%s action=%s mcp=%t code=unauthorized reason=%s",
				sessionID, adapterName, string(params.Action), mcpCfg.Configured(), reason)
			return SessionInfo{}, ErrUnauthorized
		}
		m.mu.Lock()
		isClosed := m.closed
		m.mu.Unlock()
		if isClosed {
			m.logf("session start failed: session=%s adapter=%s action=%s mcp=%t code=session_closed reason=%s",
				sessionID, adapterName, string(params.Action), mcpCfg.Configured(), reason)
			return SessionInfo{}, ErrSessionClosed
		}
		if errors.Is(err, ErrAdapterUnavailable) {
			m.logf("session start failed: session=%s adapter=%s action=%s mcp=%t code=adapter_unavailable reason=%s",
				sessionID, adapterName, string(params.Action), mcpCfg.Configured(), reason)
			return SessionInfo{}, err
		}
		if errors.Is(err, ErrBadRequest) {
			m.logf("session start failed: session=%s adapter=%s action=%s mcp=%t code=bad_request reason=%s",
				sessionID, adapterName, string(params.Action), mcpCfg.Configured(), reason)
			return SessionInfo{}, err
		}
		m.logf("session start failed: session=%s adapter=%s action=%s mcp=%t code=internal_error reason=%s",
			sessionID, adapterName, string(params.Action), mcpCfg.Configured(), reason)
		return SessionInfo{}, errors.New("failed to start agent session")
	}

	m.mu.Lock()
	if m.closed || m.authExpired(authCtx, params.AuthSessionID) || ctx.Err() != nil {
		wasClosed := m.closed
		m.mu.Unlock()
		if m.authExpired(authCtx, params.AuthSessionID) {
			return SessionInfo{}, ErrUnauthorized
		}
		if wasClosed {
			return SessionInfo{}, ErrSessionClosed
		}
		return SessionInfo{}, ctx.Err()
	}

	sess.handle = handle
	sess.emitInternal(BridgeEvent{
		Timestamp: now, SessionID: sess.id, Type: EventSessionReady,
		Payload: mustMarshalPayload(struct {
			Adapter      string `json:"adapter"`
			WorkspaceID  string `json:"workspaceId,omitempty"`
			MCPAvailable bool   `json:"mcpAvailable"`
		}{Adapter: sess.adapterID, WorkspaceID: sess.workspaceID, MCPAvailable: mcpCfg.Configured()}),
	})
	m.sessions[sessionID] = sess
	committed = true
	m.mu.Unlock()

	if notifier, ok := handle.(transportExitNotifier); ok {
		notifier.OnTransportClosed(func() {
			go m.closeSession(context.Background(), sess, "runtime_exited")
		})
	}
	return SessionInfo{
		SessionID: sess.id, Adapter: sess.adapterID, Action: sess.action,
		WorkspaceID: sess.workspaceID, CreatedAt: sess.createdAt,
	}, nil
}

func (m *SessionManager) StartTurn(ctx context.Context, authSessionID, sessionID string, req TurnStartRequest) (string, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return "", fmt.Errorf("%w: prompt is required", ErrBadRequest)
	}
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return "", err
	}
	if len(req.Context) > 0 && strings.TrimSpace(string(req.Context)) != "null" {
		if err := ValidateContextEnvelope(sess.action, req.Context); err != nil {
			return "", err
		}
	}
	publicTurnID, err := GenerateSessionID("turn_", 8)
	if err != nil {
		return "", fmt.Errorf("mint turn id: %w", err)
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return "", ErrSessionNotFound
	}
	if m.authExpired(sess.authCtx, authSessionID) {
		sess.mu.Unlock()
		return "", ErrUnauthorized
	}
	if sess.turnActive {
		sess.mu.Unlock()
		return "", ErrTurnInProgress
	}
	sess.turnActive = true
	sess.activeTurnID = publicTurnID
	sess.activeRuntimeTurnID = ""
	sess.streams.Reset()
	sess.mu.Unlock()

	req.TurnID = publicTurnID
	turnCtx, cancelTurn := context.WithCancel(ctx)
	stopAuth := context.AfterFunc(sess.authCtx, cancelTurn)
	runtimeTurnID, startErr := sess.handle.StartTurn(turnCtx, req)
	stopAuth()
	cancelTurn()

	if startErr != nil || runtimeTurnID == "" {
		sess.mu.Lock()
		if sess.activeTurnID == publicTurnID {
			sess.turnActive = false
			sess.activeTurnID = ""
			sess.activeRuntimeTurnID = ""
			sess.streams.Reset()
			sess.cancelPendingApprovalsLocked(ApprovalCancel, ErrApprovalCanceled)
		}
		sess.mu.Unlock()
		reason := classifyRuntimeLogReason(startErr)
		adapterName := m.logAdapterID(sess.adapterID)
		if m.authExpired(sess.authCtx, authSessionID) {
			m.logf("turn start failed: session=%s adapter=%s turn=%s code=unauthorized reason=%s",
				sess.id, adapterName, publicTurnID, reason)
			return "", ErrUnauthorized
		}
		if errors.Is(startErr, ErrSessionClosed) {
			m.logf("turn start failed: session=%s adapter=%s turn=%s code=not_found reason=%s",
				sess.id, adapterName, publicTurnID, reason)
			return "", ErrSessionNotFound
		}
		m.logf("turn start failed: session=%s adapter=%s turn=%s code=internal_error reason=%s",
			sess.id, adapterName, publicTurnID, reason)
		return "", errors.New("failed to start agent turn")
	}

	sess.mu.Lock()
	if sess.turnActive && sess.activeTurnID == publicTurnID {
		sess.activeRuntimeTurnID = runtimeTurnID
	}
	sess.mu.Unlock()
	return publicTurnID, nil
}

func (m *SessionManager) CancelTurn(ctx context.Context, authSessionID, sessionID string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return false, err
	}
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return false, ErrSessionNotFound
	}
	active := sess.turnActive
	targetID := cmp.Or(sess.activeRuntimeTurnID, sess.activeTurnID)
	canceledApprovals := sess.cancelPendingApprovalsLocked(ApprovalCancel, ErrApprovalCanceled)
	handle := sess.handle
	sess.mu.Unlock()

	if !active || targetID == "" {
		return canceledApprovals > 0, nil
	}
	if err := handle.CancelTurn(ctx, targetID); err != nil {
		return false, errors.New("failed to cancel active turn")
	}
	return true, nil
}

func (m *SessionManager) SubscribeEvents(authSessionID, sessionID string, afterSeq uint64) ([]BridgeEvent, *eventSubscription, bool, *EventHub, error) {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return nil, nil, false, nil, err
	}
	replay, sub, closed, subErr := sess.hub.Subscribe(afterSeq)
	if subErr != nil {
		return nil, nil, false, nil, subErr
	}
	return replay, sub, closed, sess.hub, nil
}

func (m *SessionManager) DeleteSession(ctx context.Context, authSessionID, sessionID string) error {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return err
	}
	m.closeSession(ctx, sess, "deleted")
	return nil
}

func (m *SessionManager) CloseByAuthSession(ctx context.Context, authSessionID, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	var targets []*managedSession
	for _, sess := range m.sessions {
		if sess.ownerAuthSessionID == authSessionID {
			targets = append(targets, sess)
		}
	}
	m.mu.Unlock()
	for _, sess := range targets {
		m.closeSession(ctx, sess, reason)
	}
}

func (m *SessionManager) CloseAll(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.closed = true
	m.managerCancel()
	targets := make([]*managedSession, 0, len(m.sessions))
	for _, sess := range m.sessions {
		targets = append(targets, sess)
	}
	m.mu.Unlock()

	for _, sess := range targets {
		m.closeSession(ctx, sess, reason)
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (m *SessionManager) getOwnedSession(authSessionID, sessionID string) (*managedSession, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if ok && sess.ownerAuthSessionID != authSessionID {
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	return sess, nil
}

func (m *SessionManager) closeSession(ctx context.Context, sess *managedSession, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if cur, ok := m.sessions[sess.id]; !ok || cur != sess {
		m.mu.Unlock()
		return
	}
	delete(m.sessions, sess.id)
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	if reason == "runtime_exited" {
		m.logf("runtime process exited unexpectedly: session=%s adapter=%s reason=transport_closed",
			sess.id, m.logAdapterID(sess.adapterID))
	}

	sess.mu.Lock()
	sess.closed = true
	sess.turnActive = false
	sess.activeTurnID = ""
	sess.activeRuntimeTurnID = ""
	sess.streams.Reset()
	sess.cancelPendingApprovalsLocked(ApprovalCancel, ErrSessionClosed)
	handle := sess.handle
	ephemeralDir := ""
	if sess.ephemeralWorkspace {
		ephemeralDir = sess.workspaceDir
		sess.ephemeralWorkspace = false
	}
	sess.mu.Unlock()

	if handle != nil {
		_ = handle.Close(ctx)
	}
	m.removeEphemeralWorkspace(ephemeralDir)
	m.releaseSlot(sess.ownerAuthSessionID)

	sess.emitInternal(BridgeEvent{
		Timestamp: m.now().UTC(), SessionID: sess.id, Type: EventSessionClosed,
		Payload: mustMarshalPayload(struct {
			Reason string `json:"reason"`
		}{Reason: reason}),
	})
	sess.hub.Close()
}
