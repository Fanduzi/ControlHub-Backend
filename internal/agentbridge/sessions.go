package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

type approvalOutcome struct {
	dec ApprovalDecision
	err error
}

type pendingApproval struct {
	id           string
	turnID       string
	gen          uint64
	deadline     time.Time
	options      []ApprovalOption
	rawOptionIDs map[string]string
	resCh        chan approvalOutcome
}

const maxRetiredRuntimeTurnIDs = 256

type transportExitNotifier interface {
	OnTransportClosed(fn func())
}

type managedSession struct {
	authCtx            context.Context
	id                 string
	ownerAuthSessionID string
	adapterID          string
	action             Action
	workspaceID        string
	workspaceDir       string
	ephemeralDir       string
	createdAt          time.Time
	hub                *EventHub
	handle             SessionHandle
	manager            *SessionManager
	streams            *streamRedactor

	mu                    sync.Mutex
	closed                bool
	turnActive            bool
	turnStarting          bool
	turnGen               uint64
	activeTurnID          string
	activeRuntimeTurnID   string
	turnCancelRequested   bool
	retiredRuntimeTurnIDs map[string]struct{}
	retiredRuntimeOrder   []string
	approvals             map[string]*pendingApproval
}

// SessionInfo describes a newly created session returned by POST /v1/sessions.
type SessionInfo struct {
	SessionID   string    `json:"sessionId"`
	Adapter     string    `json:"adapter"`
	Action      Action    `json:"action"`
	WorkspaceID string    `json:"workspaceId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// CreateSessionParams holds validated inputs for starting an agent session.
type CreateSessionParams struct {
	AuthSessionID string
	AuthCtx       context.Context
	AdapterID     string
	WorkspaceID   string
	Action        Action
	Context       json.RawMessage
}

// SessionManagerConfig configures SessionManager behavior.
type SessionManagerConfig struct {
	Runtimes           []Runtime
	Workspaces         *WorkspaceRegistry
	MCPConfig          MCPConfig
	MaxSessionsPerAuth int
	EventBufferSize    int
	ApprovalTimeout    time.Duration
	Now                func() time.Time
	isAuthValid        func(authSessionID string) bool
}

// SessionManager coordinates runtime sessions, per-auth concurrency limits,
// single-active-turn enforcement, approval state machines, and SSE hubs.
type SessionManager struct {
	runtimes           map[string]Runtime
	runtimeOrder       []string
	workspaces         *WorkspaceRegistry
	mcpConfig          MCPConfig
	redactor           secretRedactor
	maxSessionsPerAuth int
	eventBufferSize    int
	approvalTimeout    time.Duration
	now                func() time.Time
	isAuthValid        func(authSessionID string) bool
	managerCtx         context.Context
	managerCancel      context.CancelFunc

	mu             sync.Mutex
	closed         bool
	sessions       map[string]*managedSession
	reservedByAuth map[string]int
	inFlightTotal  int
	inFlightByAuth map[string]int
	inFlightCond   *sync.Cond
}

// NewSessionManager constructs a SessionManager for the configured runtimes.
func NewSessionManager(cfg SessionManagerConfig) (*SessionManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxSessions := cfg.MaxSessionsPerAuth
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessionsPerAuth
	}
	eventBuf := cfg.EventBufferSize
	if eventBuf <= 0 {
		eventBuf = DefaultEventBufferSize
	}
	approvalTimeout := cfg.ApprovalTimeout
	if approvalTimeout <= 0 {
		approvalTimeout = DefaultApprovalTimeout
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
	m := &SessionManager{
		runtimes:           runtimes,
		runtimeOrder:       order,
		workspaces:         cfg.Workspaces,
		mcpConfig:          cfg.MCPConfig,
		redactor:           newSecretRedactor(cfg.MCPConfig.PersonalToken),
		maxSessionsPerAuth: maxSessions,
		eventBufferSize:    eventBuf,
		approvalTimeout:    approvalTimeout,
		now:                nowFn,
		isAuthValid:        cfg.isAuthValid,
		managerCtx:         managerCtx,
		managerCancel:      managerCancel,
		sessions:           make(map[string]*managedSession),
		reservedByAuth:     make(map[string]int),
		inFlightByAuth:     make(map[string]int),
	}
	m.inFlightCond = sync.NewCond(&m.mu)
	return m, nil
}

// Adapters returns the capability list of all registered runtimes in stable order.
func (m *SessionManager) Adapters() []AdapterInfo {
	out := make([]AdapterInfo, 0, len(m.runtimeOrder))
	for _, id := range m.runtimeOrder {
		rt := m.runtimes[id]
		avail, reason := rt.Available()
		info := AdapterInfo{
			ID:          id,
			DisplayName: rt.DisplayName(),
			Available:   avail,
		}
		if !avail {
			info.UnavailableReason = m.redactor.scrubString(reason)
		}
		out = append(out, info)
	}
	return out
}

// CreateSession validates inputs, enforces per-auth session limits, resolves
// the workspace, launches the runtime session, and emits session.ready.
func (m *SessionManager) CreateSession(ctx context.Context, params CreateSessionParams) (SessionInfo, error) {
	if err := ValidateAction(params.Action); err != nil {
		return SessionInfo{}, err
	}
	if err := ValidateContextEnvelope(params.Action, params.Context); err != nil {
		return SessionInfo{}, err
	}
	rt, ok := m.runtimes[params.AdapterID]
	if !ok {
		return SessionInfo{}, fmt.Errorf("%w: unknown adapter %q", ErrBadRequest, params.AdapterID)
	}
	if avail, reason := rt.Available(); !avail {
		msg := m.redactor.scrubString(strings.TrimSpace(reason))
		if msg == "" {
			msg = "adapter is not available"
		}
		return SessionInfo{}, fmt.Errorf("%w: %s", ErrAdapterUnavailable, msg)
	}
	authCtx := params.AuthCtx
	if authCtx == nil {
		authCtx = context.Background()
	}

	// Atomically verify open/valid auth + manager state, reserve a session slot,
	// and register this CreateSession call as in-flight so CloseByAuthSession and
	// CloseAll can join cleanup deterministically.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionClosed
	}
	if authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID)) {
		m.mu.Unlock()
		return SessionInfo{}, ErrUnauthorized
	}
	activeCount := m.reservedByAuth[params.AuthSessionID]
	if activeCount >= m.maxSessionsPerAuth {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionLimitReached
	}
	m.reservedByAuth[params.AuthSessionID] = activeCount + 1
	m.inFlightTotal++
	m.inFlightByAuth[params.AuthSessionID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.inFlightTotal--
		if n := m.inFlightByAuth[params.AuthSessionID]; n <= 1 {
			delete(m.inFlightByAuth, params.AuthSessionID)
		} else {
			m.inFlightByAuth[params.AuthSessionID] = n - 1
		}
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	}()

	releaseSlot := func() {
		m.mu.Lock()
		if n := m.reservedByAuth[params.AuthSessionID]; n <= 1 {
			delete(m.reservedByAuth, params.AuthSessionID)
		} else {
			m.reservedByAuth[params.AuthSessionID] = n - 1
		}
		m.mu.Unlock()
	}

	wsDir, ephemeral, err := m.workspaces.Resolve(params.WorkspaceID)
	if err != nil {
		releaseSlot()
		return SessionInfo{}, err
	}
	ephemeralDir := ""
	if ephemeral {
		ephemeralDir = wsDir
	}

	sessionID, err := GenerateSessionID("sess_", 12)
	if err != nil {
		removeSessionWorkspace(ephemeralDir)
		releaseSlot()
		return SessionInfo{}, fmt.Errorf("mint session id: %w", err)
	}

	now := m.now().UTC()
	sess := &managedSession{
		authCtx:               authCtx,
		id:                    sessionID,
		ownerAuthSessionID:    params.AuthSessionID,
		adapterID:             params.AdapterID,
		action:                params.Action,
		workspaceID:           params.WorkspaceID,
		workspaceDir:          wsDir,
		ephemeralDir:          ephemeralDir,
		createdAt:             now,
		hub:                   NewEventHub(m.eventBufferSize),
		manager:               m,
		streams:               newStreamRedactor(m.redactor),
		retiredRuntimeTurnIDs: make(map[string]struct{}),
		approvals:             make(map[string]*pendingApproval),
	}

	mcpConfig := m.mcpConfig.WithAllowedTools(MCPToolsForAction(params.Action))
	callbacks := &sessionCallbacksAdapter{session: sess}
	startReq := SessionStartRequest{
		SessionID:             sessionID,
		WorkspaceDir:          wsDir,
		Action:                params.Action,
		Context:               append(json.RawMessage(nil), params.Context...),
		DeveloperInstructions: DeveloperInstructionsForAction(params.Action, m.mcpConfig.Configured()),
		MCPConfig:             mcpConfig,
	}

	startCtx, cancelStart := context.WithCancel(authCtx)
	stopReqLink := context.AfterFunc(ctx, cancelStart)
	stopMgrLink := context.AfterFunc(m.managerCtx, cancelStart)
	handle, err := rt.StartSession(startCtx, startReq, callbacks)
	stopReqLink()
	stopMgrLink()
	cancelStart()
	if err != nil {
		sess.hub.Close()
		removeSessionWorkspace(ephemeralDir)
		releaseSlot()
		if authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID)) {
			return SessionInfo{}, ErrUnauthorized
		}
		m.mu.Lock()
		isClosed := m.closed
		m.mu.Unlock()
		if isClosed {
			return SessionInfo{}, ErrSessionClosed
		}
		if errors.Is(err, ErrAdapterUnavailable) || errors.Is(err, ErrBadRequest) {
			return SessionInfo{}, err
		}
		return SessionInfo{}, errors.New("failed to start agent session")
	}
	if handle == nil {
		sess.hub.Close()
		removeSessionWorkspace(ephemeralDir)
		releaseSlot()
		return SessionInfo{}, errors.New("failed to start agent session")
	}

	// Publish only if auth and manager are still open; otherwise close immediately
	// with a fresh bounded teardown context so child process and temp dir clean up.
	m.mu.Lock()
	authInvalid := authCtx.Err() != nil || (m.isAuthValid != nil && !m.isAuthValid(params.AuthSessionID))
	if m.closed || authInvalid {
		m.mu.Unlock()
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		closeUnpublishedSession(closeCtx, sess, handle, ephemeralDir)
		cancelClose()
		releaseSlot()
		if authInvalid {
			return SessionInfo{}, ErrUnauthorized
		}
		return SessionInfo{}, ErrSessionClosed
	}
	sess.handle = handle
	m.sessions[sessionID] = sess
	m.mu.Unlock()

	if notifier, ok := handle.(transportExitNotifier); ok {
		notifier.OnTransportClosed(func() {
			go m.closeSession(context.Background(), sess, "runtime_exited")
		})
	}

	readyPayload, _ := json.Marshal(struct {
		Adapter     string `json:"adapter"`
		WorkspaceID string `json:"workspaceId,omitempty"`
	}{
		Adapter:     sess.adapterID,
		WorkspaceID: sess.workspaceID,
	})
	sess.emitInternal(BridgeEvent{
		Timestamp: now,
		SessionID: sess.id,
		Type:      EventSessionReady,
		Payload:   readyPayload,
	})

	return SessionInfo{
		SessionID:   sess.id,
		Adapter:     sess.adapterID,
		Action:      sess.action,
		WorkspaceID: sess.workspaceID,
		CreatedAt:   sess.createdAt,
	}, nil
}

func closeUnpublishedSession(ctx context.Context, sess *managedSession, handle SessionHandle, ephemeralDir string) {
	sess.mu.Lock()
	sess.closed = true
	sess.mu.Unlock()
	sess.hub.Close()
	_ = handle.Close(ctx)
	removeSessionWorkspace(ephemeralDir)
}

func removeSessionWorkspace(dir string) {
	if dir == "" {
		return
	}
	_ = os.Chmod(dir, 0o700)
	_ = os.RemoveAll(dir)
}

// StartTurn starts a single active turn on sessionID, rejecting concurrent turns
// with ErrTurnInProgress (409).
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

	publicTurnID, idErr := GenerateSessionID("turn_", 8)
	if idErr != nil {
		return "", fmt.Errorf("mint turn id: %w", idErr)
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return "", ErrSessionNotFound
	}
	if sess.authCtx.Err() != nil {
		sess.mu.Unlock()
		return "", ErrUnauthorized
	}
	if sess.turnActive {
		sess.mu.Unlock()
		return "", ErrTurnInProgress
	}
	sess.turnActive = true
	sess.turnStarting = true
	sess.turnGen++
	gen := sess.turnGen
	sess.activeTurnID = publicTurnID
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	sess.mu.Unlock()

	turnCtx, cancelTurnCtx := context.WithCancel(ctx)
	stopAuthLink := context.AfterFunc(sess.authCtx, cancelTurnCtx)
	runtimeTurnID, err := sess.handle.StartTurn(turnCtx, req)
	stopAuthLink()
	cancelTurnCtx()

	if err != nil || strings.TrimSpace(runtimeTurnID) == "" {
		// If the caller disconnected or auth ended after StartTurn was dispatched,
		// run bounded CancelTurn cleanup BEFORE releasing the active-turn guard so
		// the child is never left running unguarded.
		if ctx.Err() != nil || sess.authCtx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = sess.handle.CancelTurn(cancelCtx, "")
			cancel()
		}
		var pendingList []*pendingApproval
		sess.mu.Lock()
		if sess.turnGen == gen {
			sess.retireRuntimeTurnLocked(sess.activeRuntimeTurnID)
			sess.turnStarting = false
			sess.turnActive = false
			sess.activeTurnID = ""
			sess.activeRuntimeTurnID = ""
			sess.turnCancelRequested = false
			for id, p := range sess.approvals {
				if p.gen == gen {
					delete(sess.approvals, id)
					p.resCh <- approvalOutcome{dec: ApprovalDecision{Decision: ApprovalCancel}, err: ErrApprovalCanceled}
					pendingList = append(pendingList, p)
				}
			}
		}
		sess.mu.Unlock()
		for _, p := range pendingList {
			sess.emitApprovalResolved(p.id, p.turnID, ApprovalDecision{Decision: ApprovalCancel})
		}
		if err != nil {
			if sess.authCtx.Err() != nil {
				return "", ErrUnauthorized
			}
			return "", errors.New("failed to start agent turn")
		}
		return "", errors.New("failed to start agent turn")
	}

	var needCancel bool
	sess.mu.Lock()
	if sess.turnGen == gen {
		sess.turnStarting = false
		if sess.turnActive {
			sess.activeRuntimeTurnID = runtimeTurnID
			needCancel = sess.turnCancelRequested || ctx.Err() != nil || sess.authCtx.Err() != nil
		} else {
			// Turn already reached a terminal event synchronously during StartTurn.
			sess.retireRuntimeTurnLocked(runtimeTurnID)
		}
	}
	sess.mu.Unlock()

	if needCancel {
		cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = sess.handle.CancelTurn(cancelCtx, runtimeTurnID)
		cancel()
	}

	return publicTurnID, nil
}

// CancelTurn cancels pending approvals fail-closed and interrupts any active turn.
func (m *SessionManager) CancelTurn(ctx context.Context, authSessionID, sessionID string) (bool, error) {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return false, err
	}

	dec := ApprovalDecision{Decision: ApprovalCancel}
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return false, ErrSessionNotFound
	}
	active := sess.turnActive
	runtimeTurnID := sess.activeRuntimeTurnID
	if active {
		sess.turnCancelRequested = true
	}
	pendingList := make([]*pendingApproval, 0, len(sess.approvals))
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		p.resCh <- approvalOutcome{dec: dec, err: ErrApprovalCanceled}
		pendingList = append(pendingList, p)
	}
	sess.mu.Unlock()

	for _, p := range pendingList {
		sess.emitApprovalResolved(p.id, p.turnID, dec)
	}

	if !active {
		return len(pendingList) > 0, nil
	}

	if err := sess.handle.CancelTurn(ctx, runtimeTurnID); err != nil {
		if errors.Is(err, errNoActiveTurn) {
			return len(pendingList) > 0, nil
		}
		return false, errors.New("failed to cancel active turn")
	}
	return true, nil
}

// ResolveApproval delivers an operator's explicit decision to a pending
// RequestApproval call and emits approval.resolved.
func (m *SessionManager) ResolveApproval(authSessionID, sessionID, approvalID string, decision ApprovalDecision) (ApprovalDecision, error) {
	switch decision.Decision {
	case ApprovalApprove, ApprovalDecline, ApprovalCancel:
	default:
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}

	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return ApprovalDecision{}, err
	}

	now := m.now().UTC()
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrSessionNotFound
	}
	if sess.authCtx.Err() != nil {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrUnauthorized
	}
	if !sess.turnActive {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	pending, ok := sess.approvals[approvalID]
	if !ok || pending.gen != sess.turnGen || sess.turnCancelRequested {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	if !now.Before(pending.deadline) {
		delete(sess.approvals, approvalID)
		timeoutDec := ApprovalDecision{Decision: ApprovalDecline}
		if len(pending.options) > 0 {
			timeoutDec = ApprovalDecision{Decision: ApprovalCancel}
		}
		pending.resCh <- approvalOutcome{dec: timeoutDec, err: ErrApprovalTimeout}
		turnID := pending.turnID
		sess.mu.Unlock()
		sess.emitApprovalResolved(approvalID, turnID, timeoutDec)
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	effectivePublic, resolveErr := resolveApprovalDecision(pending.options, decision)
	if resolveErr != nil {
		sess.mu.Unlock()
		return ApprovalDecision{}, resolveErr
	}
	delete(sess.approvals, approvalID)
	turnID := pending.turnID
	runtimeDecision := effectivePublic
	if effectivePublic.OptionID != "" {
		if rawID, mapped := pending.rawOptionIDs[effectivePublic.OptionID]; mapped {
			runtimeDecision.OptionID = rawID
		}
	}
	pending.resCh <- approvalOutcome{dec: runtimeDecision, err: nil}
	sess.mu.Unlock()

	sess.emitApprovalResolved(approvalID, turnID, effectivePublic)
	return effectivePublic, nil
}

func resolveApprovalDecision(offered []ApprovalOption, decision ApprovalDecision) (ApprovalDecision, error) {
	if decision.Decision == ApprovalCancel {
		return ApprovalDecision{Decision: ApprovalCancel}, nil
	}
	if len(offered) == 0 {
		if decision.OptionID != "" {
			return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
		}
		return ApprovalDecision{Decision: decision.Decision}, nil
	}

	switch decision.Decision {
	case ApprovalApprove:
		if decision.OptionID != "" {
			opt, ok := findApprovalOption(offered, decision.OptionID)
			if !ok {
				return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
			}
			if opt.Kind != "allow_once" && opt.Kind != "allow_always" {
				return ApprovalDecision{}, fmt.Errorf("%w: optionId %q is not an allow option", ErrBadRequest, decision.OptionID)
			}
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: opt.OptionID}, nil
		}
		if opt, ok := firstApprovalOptionByKind(offered, "allow_once"); ok {
			return ApprovalDecision{Decision: ApprovalApprove, OptionID: opt.OptionID}, nil
		}
		return ApprovalDecision{}, fmt.Errorf("%w: no default allow_once option available; specify optionId explicitly", ErrBadRequest)

	case ApprovalDecline:
		if decision.OptionID != "" {
			opt, ok := findApprovalOption(offered, decision.OptionID)
			if !ok {
				return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
			}
			if opt.Kind != "reject_once" && opt.Kind != "reject_always" {
				return ApprovalDecision{}, fmt.Errorf("%w: optionId %q is not a reject option", ErrBadRequest, decision.OptionID)
			}
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		// Prefer reject_once; NEVER silently escalate to reject_always. When no
		// reject_once option exists, transition to a single effective cancel outcome
		// so HTTP 200, SSE approval.resolved, and ACP wire reply agree 100%.
		if opt, ok := firstApprovalOptionByKind(offered, "reject_once"); ok {
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		return ApprovalDecision{Decision: ApprovalCancel}, nil

	default:
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}
}

// SubscribeEvents attaches an SSE client to sessionID's EventHub with replay.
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

// DeleteSession closes and removes a single session owned by authSessionID.
func (m *SessionManager) DeleteSession(ctx context.Context, authSessionID, sessionID string) error {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return err
	}
	m.closeSession(ctx, sess, "deleted")
	return nil
}

// CloseByAuthSession closes every active session owned by authSessionID and
// joins any in-flight CreateSession calls for that auth session (bounded by ctx).
func (m *SessionManager) CloseByAuthSession(ctx context.Context, authSessionID, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	stopWake := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	for {
		m.mu.Lock()
		var targets []*managedSession
		for _, sess := range m.sessions {
			if sess.ownerAuthSessionID == authSessionID {
				targets = append(targets, sess)
			}
		}
		if len(targets) == 0 {
			if m.inFlightByAuth[authSessionID] == 0 || ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			m.inFlightCond.Wait()
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		for _, sess := range targets {
			m.closeSession(ctx, sess, reason)
		}
	}
}

// CloseAll closes all active sessions across all auth sessions (used on shutdown),
// marks the SessionManager closed so no concurrent StartSession can publish, and
// joins all in-flight CreateSession startups (bounded by ctx).
func (m *SessionManager) CloseAll(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.closed = true
	m.managerCancel()
	m.mu.Unlock()

	stopWake := context.AfterFunc(ctx, func() {
		m.mu.Lock()
		m.inFlightCond.Broadcast()
		m.mu.Unlock()
	})
	defer stopWake()

	for {
		m.mu.Lock()
		targets := make([]*managedSession, 0, len(m.sessions))
		for _, sess := range m.sessions {
			targets = append(targets, sess)
		}
		if len(targets) == 0 {
			if m.inFlightTotal == 0 || ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			m.inFlightCond.Wait()
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		for _, sess := range targets {
			m.closeSession(ctx, sess, reason)
		}
	}
}

func (m *SessionManager) getOwnedSession(authSessionID, sessionID string) (*managedSession, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if !ok || sess.ownerAuthSessionID != authSessionID {
		return nil, ErrSessionNotFound
	}
	return sess, nil
}

func (m *SessionManager) closeSession(ctx context.Context, sess *managedSession, reason string) {
	dec := ApprovalDecision{Decision: ApprovalCancel}
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	sess.turnActive = false
	sess.activeTurnID = ""
	sess.activeRuntimeTurnID = ""
	sess.turnCancelRequested = false
	pendingList := make([]*pendingApproval, 0, len(sess.approvals))
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		p.resCh <- approvalOutcome{dec: dec, err: ErrSessionClosed}
		pendingList = append(pendingList, p)
	}
	sess.mu.Unlock()

	// Remove from SessionManager map and release auth session slot.
	m.mu.Lock()
	if _, exists := m.sessions[sess.id]; exists {
		delete(m.sessions, sess.id)
		if n := m.reservedByAuth[sess.ownerAuthSessionID]; n <= 1 {
			delete(m.reservedByAuth, sess.ownerAuthSessionID)
		} else {
			m.reservedByAuth[sess.ownerAuthSessionID] = n - 1
		}
	}
	m.mu.Unlock()

	// Emit fail-closed approval resolutions before closing the handle.
	for _, p := range pendingList {
		sess.emitApprovalResolved(p.id, p.turnID, dec)
	}

	if sess.handle != nil {
		_ = sess.handle.Close(ctx)
	}

	closedPayload, _ := json.Marshal(struct {
		Reason string `json:"reason"`
	}{
		Reason: reason,
	})
	sess.emitInternal(BridgeEvent{
		Timestamp: m.now().UTC(),
		SessionID: sess.id,
		Type:      EventSessionClosed,
		Payload:   closedPayload,
	})
	sess.hub.Close()

	removeSessionWorkspace(sess.ephemeralDir)
}

func (s *managedSession) emitInternal(ev BridgeEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.manager.now().UTC()
	}
	ev.SessionID = s.id
	ev.TurnID = s.manager.redactor.scrubString(ev.TurnID)
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	} else {
		ev.Payload = s.manager.redactor.scrubJSON(ev.Payload)
	}
	s.hub.Publish(ev)
}

type flushedDelta struct {
	kind  EventType
	delta string
}

func rewritePayloadTurnID(raw json.RawMessage, publicTurnID string) json.RawMessage {
	if len(raw) == 0 || publicTurnID == "" {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	if _, exists := obj["turnId"]; !exists {
		return raw
	}
	encodedID, err := json.Marshal(publicTurnID)
	if err != nil {
		return raw
	}
	obj["turnId"] = encodedID
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return json.RawMessage(out)
}

func (s *managedSession) retireRuntimeTurnLocked(runtimeTurnID string) {
	if runtimeTurnID == "" {
		return
	}
	if _, exists := s.retiredRuntimeTurnIDs[runtimeTurnID]; exists {
		return
	}
	if len(s.retiredRuntimeOrder) >= maxRetiredRuntimeTurnIDs {
		oldest := s.retiredRuntimeOrder[0]
		s.retiredRuntimeOrder = s.retiredRuntimeOrder[1:]
		delete(s.retiredRuntimeTurnIDs, oldest)
	}
	s.retiredRuntimeTurnIDs[runtimeTurnID] = struct{}{}
	s.retiredRuntimeOrder = append(s.retiredRuntimeOrder, runtimeTurnID)
}

func (s *managedSession) emitFromRuntime(ev BridgeEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}

	var flushed []flushedDelta
	var canceledApprovals []*pendingApproval
	if ev.Type != EventSessionReady && ev.Type != EventSessionClosed {
		if !s.turnActive || s.activeTurnID == "" {
			s.mu.Unlock()
			return
		}
		if ev.TurnID != "" {
			if _, retired := s.retiredRuntimeTurnIDs[ev.TurnID]; retired {
				s.mu.Unlock()
				return
			}
			if s.activeRuntimeTurnID == "" {
				// Only permit an unseen runtime turn ID to bind while StartTurn is
				// still in flight (e.g., Codex turn/started racing turn/start reply).
				if !s.turnStarting {
					s.mu.Unlock()
					return
				}
				s.activeRuntimeTurnID = ev.TurnID
			} else if ev.TurnID != s.activeRuntimeTurnID && ev.TurnID != s.activeTurnID {
				s.mu.Unlock()
				return
			}
		}
		publicTurnID := s.activeTurnID
		ev.TurnID = publicTurnID
		ev.Payload = rewritePayloadTurnID(ev.Payload, publicTurnID)

		switch ev.Type {
		case EventMessageDelta, EventReasoningDelta:
			streamKind := "message"
			if ev.Type == EventReasoningDelta {
				streamKind = "reasoning"
			}
			var p struct {
				Delta string `json:"delta"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil {
				safe := s.streams.Delta(publicTurnID+"|"+streamKind, p.Delta)
				if safe == "" {
					s.mu.Unlock()
					return
				}
				ev.Payload = mustMarshalPayload(struct {
					Delta string `json:"delta"`
				}{Delta: safe})
			}

		case EventTurnCompleted, EventTurnFailed:
			if tail := s.streams.Flush(publicTurnID + "|reasoning"); tail != "" {
				flushed = append(flushed, flushedDelta{kind: EventReasoningDelta, delta: tail})
			}
			if tail := s.streams.Flush(publicTurnID + "|message"); tail != "" {
				flushed = append(flushed, flushedDelta{kind: EventMessageDelta, delta: tail})
			}
			// Fail closed any pending approvals still open for this turn generation.
			cancelDec := ApprovalDecision{Decision: ApprovalCancel}
			for id, p := range s.approvals {
				if p.gen == s.turnGen {
					delete(s.approvals, id)
					p.resCh <- approvalOutcome{dec: cancelDec, err: ErrApprovalCanceled}
					canceledApprovals = append(canceledApprovals, p)
				}
			}
			s.retireRuntimeTurnLocked(s.activeRuntimeTurnID)
			s.turnActive = false
			s.turnStarting = false
			s.activeTurnID = ""
			s.activeRuntimeTurnID = ""
			s.turnCancelRequested = false
		}
	}
	s.mu.Unlock()

	for _, p := range canceledApprovals {
		s.emitApprovalResolved(p.id, p.turnID, ApprovalDecision{Decision: ApprovalCancel})
	}
	for _, item := range flushed {
		s.emitInternal(BridgeEvent{
			Timestamp: s.manager.now().UTC(),
			SessionID: s.id,
			TurnID:    ev.TurnID,
			Type:      item.kind,
			Payload: mustMarshalPayload(struct {
				Delta string `json:"delta"`
			}{Delta: item.delta}),
		})
	}
	s.emitInternal(ev)
}

func (s *managedSession) requestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	approvalID, err := GenerateSessionID("appr_", 8)
	if err != nil {
		return ApprovalDecision{Decision: ApprovalCancel}, fmt.Errorf("mint approval id: %w", err)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed
	}
	if !s.turnActive || s.turnCancelRequested || ctx.Err() != nil || s.authCtx.Err() != nil {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}
	if req.TurnID != "" {
		if _, retired := s.retiredRuntimeTurnIDs[req.TurnID]; retired {
			s.mu.Unlock()
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
		if s.activeRuntimeTurnID == "" {
			if !s.turnStarting {
				s.mu.Unlock()
				return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
			}
			s.activeRuntimeTurnID = req.TurnID
		} else if req.TurnID != s.activeRuntimeTurnID && req.TurnID != s.activeTurnID {
			s.mu.Unlock()
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
	}
	turnID := s.activeTurnID
	gen := s.turnGen
	opts := make([]ApprovalOption, len(req.Options))
	rawOptionIDs := make(map[string]string, len(req.Options))
	for i, opt := range req.Options {
		publicOptID := fmt.Sprintf("opt-%d", i+1)
		opts[i] = ApprovalOption{
			OptionID: publicOptID,
			Name:     s.manager.redactor.scrubString(opt.Name),
			Kind:     opt.Kind,
		}
		rawOptionIDs[publicOptID] = opt.OptionID
	}

	now := s.manager.now().UTC()
	pending := &pendingApproval{
		id:           approvalID,
		turnID:       turnID,
		gen:          gen,
		deadline:     now.Add(s.manager.approvalTimeout),
		options:      opts,
		rawOptionIDs: rawOptionIDs,
		resCh:        make(chan approvalOutcome, 1),
	}
	s.approvals[approvalID] = pending

	payload, _ := json.Marshal(struct {
		ApprovalID string           `json:"approvalId"`
		Kind       ApprovalKind     `json:"kind"`
		Title      string           `json:"title"`
		Detail     string           `json:"detail,omitempty"`
		Command    string           `json:"command,omitempty"`
		Cwd        string           `json:"cwd,omitempty"`
		Options    []ApprovalOption `json:"options,omitempty"`
	}{
		ApprovalID: approvalID,
		Kind:       req.Kind,
		Title:      req.Title,
		Detail:     req.Detail,
		Command:    req.Command,
		Cwd:        req.Cwd,
		Options:    opts,
	})
	// Publish approval.requested BEFORE releasing s.mu (hub.mu is strictly below
	// s.mu in lock order) so approval.requested always precedes approval.resolved.
	s.emitInternal(BridgeEvent{
		Timestamp: now,
		SessionID: s.id,
		TurnID:    turnID,
		Type:      EventApprovalRequested,
		Payload:   payload,
	})
	s.mu.Unlock()

	timer := time.NewTimer(s.manager.approvalTimeout)
	defer timer.Stop()

	timeoutDec := ApprovalDecision{Decision: ApprovalDecline}
	if len(opts) > 0 {
		timeoutDec = ApprovalDecision{Decision: ApprovalCancel}
	}

	select {
	case out := <-pending.resCh:
		return out.dec, out.err
	case <-timer.C:
		return s.resolvePendingInternal(pending, gen, timeoutDec, ErrApprovalTimeout)
	case <-ctx.Done():
		return s.resolvePendingInternal(pending, gen, ApprovalDecision{Decision: ApprovalCancel}, ctx.Err())
	case <-s.authCtx.Done():
		return s.resolvePendingInternal(pending, gen, ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed)
	}
}

func (s *managedSession) resolvePendingInternal(pending *pendingApproval, gen uint64, dec ApprovalDecision, resolveErr error) (ApprovalDecision, error) {
	s.mu.Lock()
	cur, ok := s.approvals[pending.id]
	if !ok || cur != pending || s.turnGen != gen || !s.turnActive {
		s.mu.Unlock()
		// Another resolver (ResolveApproval, CancelTurn, or closeSession) won the
		// mutex first and already delivered the single winning outcome to resCh.
		select {
		case out := <-pending.resCh:
			return out.dec, out.err
		default:
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
	}
	delete(s.approvals, pending.id)
	turnID := pending.turnID
	s.mu.Unlock()

	s.emitApprovalResolved(pending.id, turnID, dec)
	return dec, resolveErr
}

func (s *managedSession) emitApprovalResolved(approvalID, turnID string, dec ApprovalDecision) {
	payload, _ := json.Marshal(struct {
		ApprovalID string               `json:"approvalId"`
		Decision   ApprovalDecisionKind `json:"decision"`
		OptionID   string               `json:"optionId,omitempty"`
	}{
		ApprovalID: approvalID,
		Decision:   dec.Decision,
		OptionID:   dec.OptionID,
	})
	s.emitInternal(BridgeEvent{
		Timestamp: s.manager.now().UTC(),
		SessionID: s.id,
		TurnID:    turnID,
		Type:      EventApprovalResolved,
		Payload:   payload,
	})
}

type sessionCallbacksAdapter struct {
	session *managedSession
}

func (a *sessionCallbacksAdapter) Emit(event BridgeEvent) {
	a.session.emitFromRuntime(event)
}

func (a *sessionCallbacksAdapter) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return a.session.requestApproval(ctx, req)
}
