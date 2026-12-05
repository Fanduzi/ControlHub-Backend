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
	decision ApprovalDecision
	err      error
}

type pendingApproval struct {
	id      string
	turnID  string
	options []ApprovalOption
	resCh   chan approvalOutcome
}

type managedSession struct {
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

	mu                sync.Mutex
	closed            bool
	turnActive        bool
	turnGen           uint64
	activeTurnID      string
	turnEndedInFlight bool
	approvals         map[string]*pendingApproval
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

	mu             sync.Mutex
	sessions       map[string]*managedSession
	reservedByAuth map[string]int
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

	return &SessionManager{
		runtimes:           runtimes,
		runtimeOrder:       order,
		workspaces:         cfg.Workspaces,
		mcpConfig:          cfg.MCPConfig,
		redactor:           newSecretRedactor(cfg.MCPConfig.PersonalToken),
		maxSessionsPerAuth: maxSessions,
		eventBufferSize:    eventBuf,
		approvalTimeout:    approvalTimeout,
		now:                nowFn,
		sessions:           make(map[string]*managedSession),
		reservedByAuth:     make(map[string]int),
	}, nil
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
	if err := ValidateContextEnvelope(params.Context); err != nil {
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

	// Atomically reserve a session slot for this auth session before spawning the runtime.
	m.mu.Lock()
	activeCount := m.reservedByAuth[params.AuthSessionID]
	if activeCount >= m.maxSessionsPerAuth {
		m.mu.Unlock()
		return SessionInfo{}, ErrSessionLimitReached
	}
	m.reservedByAuth[params.AuthSessionID] = activeCount + 1
	m.mu.Unlock()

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
	cleanupWorkspace := func() {
		if ephemeralDir != "" {
			_ = os.RemoveAll(ephemeralDir)
		}
	}

	sessionID, err := randomPrefixedID("sess_", 12)
	if err != nil {
		cleanupWorkspace()
		releaseSlot()
		return SessionInfo{}, fmt.Errorf("mint session id: %w", err)
	}

	now := m.now().UTC()
	sess := &managedSession{
		id:                 sessionID,
		ownerAuthSessionID: params.AuthSessionID,
		adapterID:          params.AdapterID,
		action:             params.Action,
		workspaceID:        params.WorkspaceID,
		workspaceDir:       wsDir,
		ephemeralDir:       ephemeralDir,
		createdAt:          now,
		hub:                NewEventHub(m.eventBufferSize),
		manager:            m,
		approvals:          make(map[string]*pendingApproval),
	}

	callbacks := &sessionCallbacksAdapter{session: sess}
	startReq := SessionStartRequest{
		SessionID:             sessionID,
		WorkspaceDir:          wsDir,
		Action:                params.Action,
		Context:               append(json.RawMessage(nil), params.Context...),
		DeveloperInstructions: DeveloperInstructionsForAction(params.Action, m.mcpConfig.Configured()),
		MCPConfig:             m.mcpConfig,
	}

	handle, err := rt.StartSession(ctx, startReq, callbacks)
	if err != nil {
		sess.hub.Close()
		cleanupWorkspace()
		releaseSlot()
		return SessionInfo{}, fmt.Errorf("start %s session: %s", params.AdapterID, m.redactor.scrubString(err.Error()))
	}
	if handle == nil {
		sess.hub.Close()
		cleanupWorkspace()
		releaseSlot()
		return SessionInfo{}, errors.New("runtime returned nil session handle")
	}

	sess.handle = handle
	m.mu.Lock()
	m.sessions[sessionID] = sess
	m.mu.Unlock()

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

// StartTurn starts a single active turn on sessionID, rejecting concurrent turns
// with ErrTurnInProgress (409).
func (m *SessionManager) StartTurn(ctx context.Context, authSessionID, sessionID string, req TurnStartRequest) (string, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return "", fmt.Errorf("%w: prompt is required", ErrBadRequest)
	}
	if len(req.Context) > 0 && strings.TrimSpace(string(req.Context)) != "null" {
		if err := ValidateContextEnvelope(req.Context); err != nil {
			return "", err
		}
	}

	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return "", err
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return "", ErrSessionNotFound
	}
	if sess.turnActive {
		sess.mu.Unlock()
		return "", ErrTurnInProgress
	}
	sess.turnActive = true
	sess.turnGen++
	gen := sess.turnGen
	sess.activeTurnID = ""
	sess.turnEndedInFlight = false
	sess.mu.Unlock()

	turnID, err := sess.handle.StartTurn(ctx, req)
	if err != nil {
		sess.mu.Lock()
		if sess.turnGen == gen {
			sess.turnActive = false
			sess.activeTurnID = ""
			sess.turnEndedInFlight = false
		}
		sess.mu.Unlock()
		return "", fmt.Errorf("start turn: %s", m.redactor.scrubString(err.Error()))
	}

	if strings.TrimSpace(turnID) == "" {
		var idErr error
		turnID, idErr = randomPrefixedID("turn_", 8)
		if idErr != nil {
			turnID = fmt.Sprintf("turn_%d", gen)
		}
	}

	sess.mu.Lock()
	if sess.turnGen == gen && !sess.turnEndedInFlight {
		sess.activeTurnID = turnID
	}
	sess.mu.Unlock()

	return turnID, nil
}

// CancelTurn cancels pending approvals fail-closed and interrupts any active turn.
func (m *SessionManager) CancelTurn(ctx context.Context, authSessionID, sessionID string) (bool, error) {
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
	turnID := sess.activeTurnID
	pendingList := make([]*pendingApproval, 0, len(sess.approvals))
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
		pendingList = append(pendingList, p)
	}
	sess.mu.Unlock()

	dec := ApprovalDecision{Decision: ApprovalCancel}
	for _, p := range pendingList {
		sess.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{decision: dec, err: ErrApprovalCanceled}
	}

	if !active {
		return len(pendingList) > 0, nil
	}

	if err := sess.handle.CancelTurn(ctx, turnID); err != nil {
		return false, fmt.Errorf("cancel turn: %s", m.redactor.scrubString(err.Error()))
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

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrSessionNotFound
	}
	pending, ok := sess.approvals[approvalID]
	if !ok {
		sess.mu.Unlock()
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	if decision.Decision == ApprovalApprove || decision.Decision == ApprovalDecline {
		if decision.OptionID != "" && len(pending.options) > 0 && !containsApprovalOption(pending.options, decision.OptionID) {
			sess.mu.Unlock()
			return ApprovalDecision{}, fmt.Errorf("%w: unknown optionId %q", ErrBadRequest, decision.OptionID)
		}
	} else {
		decision.OptionID = ""
	}
	delete(sess.approvals, approvalID)
	turnID := pending.turnID
	sess.mu.Unlock()

	sess.emitApprovalResolved(approvalID, turnID, decision)
	pending.resCh <- approvalOutcome{decision: decision, err: nil}
	return decision, nil
}

// SubscribeEvents attaches an SSE client to sessionID's EventHub with replay.
func (m *SessionManager) SubscribeEvents(authSessionID, sessionID string, afterSeq uint64) ([]BridgeEvent, *eventSubscription, bool, *EventHub, error) {
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return nil, nil, false, nil, err
	}
	replay, sub, closed := sess.hub.Subscribe(afterSeq)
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

// CloseByAuthSession closes every active session owned by authSessionID.
func (m *SessionManager) CloseByAuthSession(ctx context.Context, authSessionID, reason string) {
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

// CloseAll closes all active sessions across all auth sessions (used on shutdown).
func (m *SessionManager) CloseAll(ctx context.Context, reason string) {
	m.mu.Lock()
	targets := make([]*managedSession, 0, len(m.sessions))
	for _, sess := range m.sessions {
		targets = append(targets, sess)
	}
	m.mu.Unlock()

	for _, sess := range targets {
		m.closeSession(ctx, sess, reason)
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
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	sess.turnActive = false
	sess.activeTurnID = ""
	pendingList := make([]*pendingApproval, 0, len(sess.approvals))
	for id, p := range sess.approvals {
		delete(sess.approvals, id)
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

	// Fail-closed all pending approvals before closing the handle.
	for _, p := range pendingList {
		dec := ApprovalDecision{Decision: ApprovalCancel}
		sess.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{decision: dec, err: ErrSessionClosed}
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

	if sess.ephemeralDir != "" {
		_ = os.RemoveAll(sess.ephemeralDir)
	}
}

func (s *managedSession) emitInternal(ev BridgeEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.manager.now().UTC()
	}
	ev.SessionID = s.id
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	} else {
		ev.Payload = s.manager.redactor.scrubJSON(ev.Payload)
	}
	s.hub.Publish(ev)
}

func (s *managedSession) emitFromRuntime(ev BridgeEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	switch ev.Type {
	case EventTurnStarted:
		if ev.TurnID != "" && s.activeTurnID == "" {
			s.activeTurnID = ev.TurnID
		}
	case EventTurnCompleted, EventTurnFailed:
		if ev.TurnID == "" {
			ev.TurnID = s.activeTurnID
		}
		s.turnActive = false
		s.activeTurnID = ""
		s.turnEndedInFlight = true
	default:
		if ev.TurnID == "" && s.activeTurnID != "" && ev.Type != EventSessionReady && ev.Type != EventSessionClosed {
			ev.TurnID = s.activeTurnID
		}
	}
	s.mu.Unlock()

	s.emitInternal(ev)
}

func (s *managedSession) requestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	approvalID, err := randomPrefixedID("appr_", 8)
	if err != nil {
		return ApprovalDecision{Decision: ApprovalCancel}, fmt.Errorf("mint approval id: %w", err)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed
	}
	turnID := req.TurnID
	if turnID == "" {
		turnID = s.activeTurnID
	}
	opts := make([]ApprovalOption, len(req.Options))
	copy(opts, req.Options)

	pending := &pendingApproval{
		id:      approvalID,
		turnID:  turnID,
		options: opts,
		resCh:   make(chan approvalOutcome, 1),
	}
	s.approvals[approvalID] = pending
	s.mu.Unlock()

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
	s.emitInternal(BridgeEvent{
		Timestamp: s.manager.now().UTC(),
		SessionID: s.id,
		TurnID:    turnID,
		Type:      EventApprovalRequested,
		Payload:   payload,
	})

	timer := time.NewTimer(s.manager.approvalTimeout)
	defer timer.Stop()

	select {
	case out := <-pending.resCh:
		return out.decision, out.err
	case <-timer.C:
		s.resolvePendingInternal(approvalID, ApprovalDecision{Decision: ApprovalDecline}, ErrApprovalTimeout)
		out := <-pending.resCh
		return out.decision, out.err
	case <-ctx.Done():
		s.resolvePendingInternal(approvalID, ApprovalDecision{Decision: ApprovalCancel}, ctx.Err())
		out := <-pending.resCh
		return out.decision, out.err
	}
}

func (s *managedSession) resolvePendingInternal(approvalID string, dec ApprovalDecision, resolveErr error) {
	s.mu.Lock()
	pending, ok := s.approvals[approvalID]
	if !ok {
		s.mu.Unlock()
		return
	}
	delete(s.approvals, approvalID)
	turnID := pending.turnID
	s.mu.Unlock()

	s.emitApprovalResolved(approvalID, turnID, dec)
	pending.resCh <- approvalOutcome{decision: dec, err: resolveErr}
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

func containsApprovalOption(options []ApprovalOption, optionID string) bool {
	for _, opt := range options {
		if opt.OptionID == optionID {
			return true
		}
	}
	return false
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
