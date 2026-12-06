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

type approvalOutcome struct {
	dec ApprovalDecision
	err error
}

type pendingApproval struct {
	id           string
	turnID       string
	deadline     time.Time
	options      []ApprovalOption
	rawOptionIDs map[string]string
	resCh        chan approvalOutcome
}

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
}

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
	wg             sync.WaitGroup
}

func NewSessionManager(cfg SessionManagerConfig) (*SessionManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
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
	return &SessionManager{
		runtimes:           runtimes,
		runtimeOrder:       order,
		workspaces:         cfg.Workspaces,
		mcpConfig:          cfg.MCPConfig,
		redactor:           newSecretRedactor(cfg.MCPConfig.PersonalToken, cfg.MCPConfig.URL),
		maxSessionsPerAuth: cmp.Or(cfg.MaxSessionsPerAuth, DefaultMaxSessionsPerAuth),
		eventBufferSize:    cmp.Or(cfg.EventBufferSize, DefaultEventBufferSize),
		approvalTimeout:    cmp.Or(cfg.ApprovalTimeout, DefaultApprovalTimeout),
		now:                nowFn,
		isAuthValid:        cfg.isAuthValid,
		managerCtx:         managerCtx,
		managerCancel:      managerCancel,
		sessions:           make(map[string]*managedSession),
		reservedByAuth:     make(map[string]int),
	}, nil
}

func (m *SessionManager) Adapters() []AdapterInfo {
	out := make([]AdapterInfo, 0, len(m.runtimeOrder))
	for _, id := range m.runtimeOrder {
		rt := m.runtimes[id]
		avail, reason := rt.Available()
		info := AdapterInfo{ID: id, DisplayName: rt.DisplayName(), Available: avail}
		if !avail {
			info.UnavailableReason = m.redactor.scrubString(reason)
		}
		out = append(out, info)
	}
	return out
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

func (m *SessionManager) removeEphemeralWorkspace(dir string) {
	if dir == "" {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("agentbridge: warning: failed to remove ephemeral workspace: %s", m.redactor.scrubString(err.Error()))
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
	rt, ok := m.runtimes[params.AdapterID]
	if !ok {
		return SessionInfo{}, fmt.Errorf("%w: unknown adapter %q", ErrBadRequest, params.AdapterID)
	}
	if avail, reason := rt.Available(); !avail {
		msg := cmp.Or(m.redactor.scrubString(strings.TrimSpace(reason)), "adapter is not available")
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

	var err error
	wsDir, ephemeral, err = m.workspaces.Resolve(params.WorkspaceID)
	if err != nil {
		return SessionInfo{}, err
	}
	sessionID, err := GenerateSessionID("sess_", 12)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("mint session id: %w", err)
	}

	now := m.now().UTC()
	sess = &managedSession{
		authCtx: authCtx, id: sessionID, ownerAuthSessionID: params.AuthSessionID,
		adapterID: params.AdapterID, action: params.Action, workspaceID: params.WorkspaceID,
		workspaceDir: wsDir, ephemeralWorkspace: ephemeral, createdAt: now,
		hub: NewEventHub(m.eventBufferSize), manager: m,
		streams: newStreamRedactor(m.redactor), approvals: make(map[string]*pendingApproval),
	}

	startCtx, cancelStart := context.WithCancel(authCtx)
	stopReq := context.AfterFunc(ctx, cancelStart)
	stopMgr := context.AfterFunc(m.managerCtx, cancelStart)
	handle, err = rt.StartSession(startCtx, SessionStartRequest{
		SessionID:             sessionID,
		WorkspaceDir:          wsDir,
		Action:                params.Action,
		Context:               append(json.RawMessage(nil), params.Context...),
		DeveloperInstructions: DeveloperInstructionsForAction(params.Action, m.mcpConfig.Configured()),
		MCPConfig:             m.mcpConfig.WithAllowedTools(MCPToolsForAction(params.Action)),
	}, &sessionCallbacksAdapter{session: sess})
	stopReq()
	stopMgr()
	cancelStart()

	if err != nil || handle == nil {
		if m.authExpired(authCtx, params.AuthSessionID) {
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
			Adapter     string `json:"adapter"`
			WorkspaceID string `json:"workspaceId,omitempty"`
		}{Adapter: sess.adapterID, WorkspaceID: sess.workspaceID}),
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
		if m.authExpired(sess.authCtx, authSessionID) {
			return "", ErrUnauthorized
		}
		if errors.Is(startErr, ErrSessionClosed) {
			return "", ErrSessionNotFound
		}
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

func (s *managedSession) cancelPendingApprovalsLocked(kind ApprovalDecisionKind, resolveErr error) int {
	dec := ApprovalDecision{Decision: kind}
	canceled := 0
	for id, p := range s.approvals {
		delete(s.approvals, id)
		s.emitApprovalResolved(p.id, p.turnID, dec)
		p.resCh <- approvalOutcome{dec: dec, err: resolveErr}
		canceled++
	}
	return canceled
}

func (m *SessionManager) ResolveApproval(authSessionID, sessionID, approvalID string, decision ApprovalDecision) (ApprovalDecision, error) {
	if decision.Decision != ApprovalApprove && decision.Decision != ApprovalDecline && decision.Decision != ApprovalCancel {
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}
	sess, err := m.getOwnedSession(authSessionID, sessionID)
	if err != nil {
		return ApprovalDecision{}, err
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.closed {
		return ApprovalDecision{}, ErrSessionNotFound
	}
	if m.authExpired(sess.authCtx, authSessionID) {
		return ApprovalDecision{}, ErrUnauthorized
	}
	pending, ok := sess.approvals[approvalID]
	if !ok || !sess.turnActive {
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	if !m.now().UTC().Before(pending.deadline) {
		delete(sess.approvals, approvalID)
		timeoutDec := ApprovalDecision{Decision: ApprovalDecline}
		if len(pending.options) > 0 {
			timeoutDec = ApprovalDecision{Decision: ApprovalCancel}
		}
		sess.emitApprovalResolved(approvalID, pending.turnID, timeoutDec)
		pending.resCh <- approvalOutcome{dec: timeoutDec, err: ErrApprovalTimeout}
		return ApprovalDecision{}, ErrApprovalNotFound
	}
	effectivePublic, resolveErr := resolveApprovalDecision(pending.options, decision)
	if resolveErr != nil {
		return ApprovalDecision{}, resolveErr
	}
	delete(sess.approvals, approvalID)
	runtimeDecision := effectivePublic
	if rawID, mapped := pending.rawOptionIDs[effectivePublic.OptionID]; mapped && effectivePublic.OptionID != "" {
		runtimeDecision.OptionID = rawID
	}
	sess.emitApprovalResolved(approvalID, pending.turnID, effectivePublic)
	pending.resCh <- approvalOutcome{dec: runtimeDecision, err: nil}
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
			if !ok || (opt.Kind != "allow_once" && opt.Kind != "allow_always") {
				return ApprovalDecision{}, fmt.Errorf("%w: invalid allow optionId %q", ErrBadRequest, decision.OptionID)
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
			if !ok || (opt.Kind != "reject_once" && opt.Kind != "reject_always") {
				return ApprovalDecision{}, fmt.Errorf("%w: invalid reject optionId %q", ErrBadRequest, decision.OptionID)
			}
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		if opt, ok := firstApprovalOptionByKind(offered, "reject_once"); ok {
			return ApprovalDecision{Decision: ApprovalDecline, OptionID: opt.OptionID}, nil
		}
		return ApprovalDecision{Decision: ApprovalCancel}, nil
	default:
		return ApprovalDecision{}, fmt.Errorf("%w: unsupported approval decision %q", ErrBadRequest, string(decision.Decision))
	}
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

func (s *managedSession) emitInternal(ev BridgeEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.manager.now().UTC()
	}
	ev.SessionID = s.id
	ev.TurnID = s.manager.redactor.scrubString(ev.TurnID)
	ev.StreamSource = ""
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	} else {
		ev.Payload = s.manager.redactor.scrubJSON(ev.Payload)
	}
	s.hub.Publish(ev)
}

func rewritePayloadTurnID(raw json.RawMessage, publicTurnID string) json.RawMessage {
	if len(raw) == 0 || publicTurnID == "" {
		return raw
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	if _, exists := obj["turnId"]; !exists {
		return raw
	}
	if encodedID, err := json.Marshal(publicTurnID); err == nil {
		obj["turnId"] = encodedID
		if out, err := json.Marshal(obj); err == nil {
			return json.RawMessage(out)
		}
	}
	return raw
}

func (s *managedSession) emitFromRuntime(ev BridgeEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}

	var flushed []BridgeEvent
	if ev.Type != EventSessionReady && ev.Type != EventSessionClosed {
		if !s.turnActive || s.activeTurnID == "" {
			return
		}
		if ev.TurnID != "" && ev.TurnID != s.activeTurnID && (s.activeRuntimeTurnID == "" || ev.TurnID != s.activeRuntimeTurnID) {
			return
		}
		publicTurnID := s.activeTurnID
		ev.TurnID = publicTurnID
		ev.Payload = rewritePayloadTurnID(ev.Payload, publicTurnID)

		switch ev.Type {
		case EventMessageDelta, EventReasoningDelta:
			streamKey := "message"
			if ev.Type == EventReasoningDelta {
				streamKey = "reasoning|" + cmp.Or(ev.StreamSource, "default")
			}
			var p deltaPayload
			if json.Unmarshal(ev.Payload, &p) == nil {
				safe := s.streams.Delta(streamKey, p.Delta)
				if safe == "" {
					return
				}
				ev.Payload = mustMarshalPayload(deltaPayload{Delta: safe})
			}
		case EventTurnCompleted, EventTurnFailed:
			flushed = flushStreamEvents(s.id, publicTurnID, s.streams)
			s.cancelPendingApprovalsLocked(ApprovalCancel, ErrApprovalCanceled)
			s.turnActive = false
			s.activeTurnID = ""
			s.activeRuntimeTurnID = ""
		}
	}

	for _, item := range flushed {
		s.emitInternal(item)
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
	if !s.turnActive || ctx.Err() != nil || s.manager.authExpired(s.authCtx, s.ownerAuthSessionID) {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}
	if req.TurnID != "" && req.TurnID != s.activeTurnID && (s.activeRuntimeTurnID == "" || req.TurnID != s.activeRuntimeTurnID) {
		s.mu.Unlock()
		return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
	}
	turnID := s.activeTurnID
	opts := make([]ApprovalOption, len(req.Options))
	rawOptionIDs := make(map[string]string, len(req.Options))
	for i, opt := range req.Options {
		publicOptID := fmt.Sprintf("opt-%d", i+1)
		opts[i] = ApprovalOption{OptionID: publicOptID, Name: s.manager.redactor.scrubString(opt.Name), Kind: opt.Kind}
		rawOptionIDs[publicOptID] = opt.OptionID
	}

	now := s.manager.now().UTC()
	pending := &pendingApproval{
		id: approvalID, turnID: turnID, deadline: now.Add(s.manager.approvalTimeout),
		options: opts, rawOptionIDs: rawOptionIDs, resCh: make(chan approvalOutcome, 1),
	}
	s.approvals[approvalID] = pending
	s.emitInternal(BridgeEvent{
		Timestamp: now, SessionID: s.id, TurnID: turnID, Type: EventApprovalRequested,
		Payload: mustMarshalPayload(struct {
			ApprovalID string           `json:"approvalId"`
			Kind       ApprovalKind     `json:"kind"`
			Title      string           `json:"title"`
			Detail     string           `json:"detail,omitempty"`
			Command    string           `json:"command,omitempty"`
			Cwd        string           `json:"cwd,omitempty"`
			Options    []ApprovalOption `json:"options,omitempty"`
		}{approvalID, req.Kind, req.Title, req.Detail, req.Command, req.Cwd, opts}),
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
		return s.resolvePendingInternal(pending, timeoutDec, ErrApprovalTimeout)
	case <-ctx.Done():
		return s.resolvePendingInternal(pending, ApprovalDecision{Decision: ApprovalCancel}, ctx.Err())
	case <-s.authCtx.Done():
		return s.resolvePendingInternal(pending, ApprovalDecision{Decision: ApprovalCancel}, ErrSessionClosed)
	}
}

func (s *managedSession) resolvePendingInternal(pending *pendingApproval, dec ApprovalDecision, resolveErr error) (ApprovalDecision, error) {
	s.mu.Lock()
	if cur, ok := s.approvals[pending.id]; !ok || cur != pending {
		s.mu.Unlock()
		select {
		case out := <-pending.resCh:
			return out.dec, out.err
		default:
			return ApprovalDecision{Decision: ApprovalCancel}, ErrApprovalCanceled
		}
	}
	delete(s.approvals, pending.id)
	s.emitApprovalResolved(pending.id, pending.turnID, dec)
	s.mu.Unlock()
	return dec, resolveErr
}

func (s *managedSession) emitApprovalResolved(approvalID, turnID string, dec ApprovalDecision) {
	s.emitInternal(BridgeEvent{
		Timestamp: s.manager.now().UTC(), SessionID: s.id, TurnID: turnID, Type: EventApprovalResolved,
		Payload: mustMarshalPayload(struct {
			ApprovalID string               `json:"approvalId"`
			Decision   ApprovalDecisionKind `json:"decision"`
			OptionID   string               `json:"optionId,omitempty"`
		}{approvalID, dec.Decision, dec.OptionID}),
	})
}

type sessionCallbacksAdapter struct{ session *managedSession }

func (a *sessionCallbacksAdapter) Emit(event BridgeEvent) { a.session.emitFromRuntime(event) }
func (a *sessionCallbacksAdapter) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return a.session.requestApproval(ctx, req)
}
