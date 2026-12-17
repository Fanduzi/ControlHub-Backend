package agentbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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

func (s *managedSession) emitInternal(ev BridgeEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.manager.now().UTC()
	}
	redactor := s.manager.currentRedactor()
	ev.SessionID = s.id
	ev.TurnID = redactor.scrubString(ev.TurnID)
	ev.StreamSource = ""
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	} else {
		ev.Payload = redactor.scrubJSON(ev.Payload)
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
			if ev.Type == EventTurnFailed {
				var fp struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(ev.Payload, &fp)
				reason := "runtime_rejected"
				switch fp.Code {
				case "":
					reason = "internal_error"
				case "process_exited":
					reason = "transport_closed"
				}
				s.manager.logf("turn failed: session=%s adapter=%s turn=%s reason=%s",
					s.id, s.manager.logAdapterID(s.adapterID), publicTurnID, reason)
			}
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
	redactor := s.manager.currentRedactor()
	opts := make([]ApprovalOption, len(req.Options))
	rawOptionIDs := make(map[string]string, len(req.Options))
	for i, opt := range req.Options {
		publicOptID := fmt.Sprintf("opt-%d", i+1)
		opts[i] = ApprovalOption{OptionID: publicOptID, Name: redactor.scrubString(opt.Name), Kind: opt.Kind}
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
