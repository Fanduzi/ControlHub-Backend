// Package service provides unit tests for controlled query access and export approval workflows.
package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeQueryAccessClock struct {
	now time.Time
}

func (c *fakeQueryAccessClock) Now() time.Time { return c.now }

type recordedQueryAccessAudit struct {
	actorUserID      uint64
	targetResourceID uint64
	eventType        string
	result           string
	changes          []model.AuditChange
}

type fakeQueryAccessAuditWriter struct {
	events []recordedQueryAccessAudit
	err    error
}

func (w *fakeQueryAccessAuditWriter) InsertAuditEventWithChanges(_ context.Context, actorUserID, targetResourceID uint64, eventType, result string, changes []model.AuditChange) error {
	if w.err != nil {
		return w.err
	}
	w.events = append(w.events, recordedQueryAccessAudit{
		actorUserID:      actorUserID,
		targetResourceID: targetResourceID,
		eventType:        eventType,
		result:           result,
		changes:          append([]model.AuditChange(nil), changes...),
	})
	return nil
}

type fakeQueryAccessStore struct {
	targets         map[uint64]struct{ displayName, engine string }
	users           map[uint64]string
	requests        map[uint64]model.QueryAccessRequest
	nextID          uint64
	lastListFilter  model.QueryAccessRequestListFilter
	activeGrantsErr error
	activeGrantCall int
}

func newFakeQueryAccessStore() *fakeQueryAccessStore {
	return &fakeQueryAccessStore{
		targets: map[uint64]struct{ displayName, engine string }{
			22: {displayName: "Analytics ClickHouse", engine: "clickhouse"},
			23: {displayName: "Order MySQL Prod", engine: "mysql"},
		},
		users: map[uint64]string{
			1:  "admin1@example.com",
			2:  "admin2@example.com",
			7:  "editor@example.com",
			11: "viewer@example.com",
		},
		requests: make(map[uint64]model.QueryAccessRequest),
		nextID:   1,
	}
}

func (s *fakeQueryAccessStore) HasQueryTarget(_ context.Context, targetResourceID uint64) (bool, error) {
	_, ok := s.targets[targetResourceID]
	return ok, nil
}

func (s *fakeQueryAccessStore) Create(_ context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
	id := s.nextID
	s.nextID++
	t := s.targets[input.TargetResourceID]
	req := model.QueryAccessRequest{
		ID:                       id,
		Kind:                     input.Kind,
		TargetResourceID:         input.TargetResourceID,
		TargetDisplayName:        t.displayName,
		TargetEngine:             t.engine,
		DatabaseName:             input.DatabaseName,
		RequesterUserID:          requesterUserID,
		RequesterEmail:           s.users[requesterUserID],
		Reason:                   input.Reason,
		RequestedDurationMinutes: input.RequestedDurationMinutes,
		Status:                   model.QueryAccessRequestStatusPending,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	s.requests[id] = req
	return req, nil
}

func (s *fakeQueryAccessStore) GetByID(_ context.Context, id uint64) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
	}
	return req, nil
}

func (s *fakeQueryAccessStore) List(_ context.Context, filter model.QueryAccessRequestListFilter, now time.Time) ([]model.QueryAccessRequest, error) {
	s.lastListFilter = filter
	items := make([]model.QueryAccessRequest, 0)
	for id := s.nextID - 1; id >= 1; id-- {
		req, ok := s.requests[id]
		if !ok {
			continue
		}
		if filter.RequesterUserID != nil && req.RequesterUserID != *filter.RequesterUserID {
			continue
		}
		if filter.Kind != "" && req.Kind != filter.Kind {
			continue
		}
		if filter.TargetResourceID != nil && req.TargetResourceID != *filter.TargetResourceID {
			continue
		}
		switch filter.Status {
		case "":
		case string(model.QueryAccessRequestEffectiveStatusActive):
			if req.Status != model.QueryAccessRequestStatusApproved || req.ExpiresAt == nil || !req.ExpiresAt.After(now) {
				continue
			}
		case string(model.QueryAccessRequestEffectiveStatusExpired):
			if req.Status != model.QueryAccessRequestStatusApproved || (req.ExpiresAt != nil && req.ExpiresAt.After(now)) {
				continue
			}
		default:
			if string(req.Status) != filter.Status {
				continue
			}
		}
		items = append(items, req)
	}
	return items, nil
}

func (s *fakeQueryAccessStore) Cancel(_ context.Context, id, requesterUserID uint64, now time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.RequesterUserID != requesterUserID || req.Status != model.QueryAccessRequestStatusPending {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	req.Status = model.QueryAccessRequestStatusCanceled
	req.UpdatedAt = now
	s.requests[id] = req
	return req, nil
}

func (s *fakeQueryAccessStore) Approve(_ context.Context, id, reviewerUserID uint64, durationMinutes int, decisionNote string, approvedAt, expiresAt time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusPending || req.RequesterUserID == reviewerUserID {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	revID := reviewerUserID
	revEmail := s.users[reviewerUserID]
	dur := durationMinutes
	app := approvedAt
	exp := expiresAt
	req.Status = model.QueryAccessRequestStatusApproved
	req.ReviewerUserID = &revID
	if revEmail != "" {
		req.ReviewerEmail = &revEmail
	}
	req.DecisionNote = decisionNote
	req.ApprovedDurationMinutes = &dur
	req.ApprovedAt = &app
	req.ExpiresAt = &exp
	req.UpdatedAt = approvedAt
	s.requests[id] = req
	return req, nil
}

func (s *fakeQueryAccessStore) Reject(_ context.Context, id, reviewerUserID uint64, decisionNote string, now time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusPending || req.RequesterUserID == reviewerUserID {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	revID := reviewerUserID
	revEmail := s.users[reviewerUserID]
	req.Status = model.QueryAccessRequestStatusRejected
	req.ReviewerUserID = &revID
	if revEmail != "" {
		req.ReviewerEmail = &revEmail
	}
	req.DecisionNote = decisionNote
	req.UpdatedAt = now
	s.requests[id] = req
	return req, nil
}

func (s *fakeQueryAccessStore) Revoke(_ context.Context, id, reviewerUserID uint64, decisionNote string, revokedAt time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusApproved || req.ExpiresAt == nil || !req.ExpiresAt.After(revokedAt) {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	revID := reviewerUserID
	revEmail := s.users[reviewerUserID]
	rev := revokedAt
	req.Status = model.QueryAccessRequestStatusRevoked
	req.ReviewerUserID = &revID
	if revEmail != "" {
		req.ReviewerEmail = &revEmail
	}
	req.DecisionNote = decisionNote
	req.RevokedAt = &rev
	req.UpdatedAt = revokedAt
	s.requests[id] = req
	return req, nil
}

func (s *fakeQueryAccessStore) ListActiveGrantsForTargets(_ context.Context, requesterUserID uint64, targetResourceIDs []uint64, now time.Time) (map[uint64][]model.QueryAccessGrantSummary, error) {
	s.activeGrantCall++
	if s.activeGrantsErr != nil {
		return nil, s.activeGrantsErr
	}
	wanted := make(map[uint64]struct{}, len(targetResourceIDs))
	for _, id := range targetResourceIDs {
		wanted[id] = struct{}{}
	}
	best := make(map[uint64]map[model.QueryAccessRequestKind]model.QueryAccessGrantSummary)
	for _, req := range s.requests {
		if req.RequesterUserID != requesterUserID || req.Status != model.QueryAccessRequestStatusApproved {
			continue
		}
		if _, ok := wanted[req.TargetResourceID]; !ok {
			continue
		}
		if req.ApprovedAt == nil || req.ExpiresAt == nil || !req.ExpiresAt.After(now) {
			continue
		}
		byKind := best[req.TargetResourceID]
		if byKind == nil {
			byKind = make(map[model.QueryAccessRequestKind]model.QueryAccessGrantSummary)
			best[req.TargetResourceID] = byKind
		}
		cur, exists := byKind[req.Kind]
		if !exists || req.ExpiresAt.After(cur.ExpiresAt) || (req.ExpiresAt.Equal(cur.ExpiresAt) && req.ID > cur.RequestID) {
			byKind[req.Kind] = model.QueryAccessGrantSummary{
				RequestID:    req.ID,
				Kind:         req.Kind,
				DatabaseName: req.DatabaseName,
				ApprovedAt:   *req.ApprovedAt,
				ExpiresAt:    *req.ExpiresAt,
			}
		}
	}
	out := make(map[uint64][]model.QueryAccessGrantSummary, len(best))
	for targetID, byKind := range best {
		for _, g := range byKind {
			out[targetID] = append(out[targetID], g)
		}
	}
	return out, nil
}

func TestQueryAccessRequestService_SubmitAndValidation(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	store := newFakeQueryAccessStore()
	audit := &fakeQueryAccessAuditWriter{}
	svc := NewQueryAccessRequestService(store, audit, clock)
	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}

	created, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         23,
		DatabaseName:             "  orders  ",
		Reason:                   "  Investigate checkout spike #402  ",
		RequestedDurationMinutes: 240,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if created.Status != model.QueryAccessRequestStatusPending || created.EffectiveStatus != model.QueryAccessRequestEffectiveStatusPending {
		t.Fatalf("status/effective = %s/%s, want pending/pending", created.Status, created.EffectiveStatus)
	}
	if created.DatabaseName != "orders" || created.Reason != "Investigate checkout spike #402" {
		t.Fatalf("trimmed fields = (%q, %q)", created.DatabaseName, created.Reason)
	}
	if len(audit.events) != 1 || audit.events[0].eventType != auditEventQueryAccessSubmitted || audit.events[0].result != "submitted" || audit.events[0].actorUserID != 7 || audit.events[0].targetResourceID != 23 {
		t.Fatalf("unexpected audit events: %+v", audit.events)
	}

	// Missing target returns ErrQueryTargetNotFound.
	_, err = svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         999,
		Reason:                   "Need access",
		RequestedDurationMinutes: 60,
	})
	if !errors.Is(err, ErrQueryTargetNotFound) {
		t.Fatalf("missing target err = %v, want ErrQueryTargetNotFound", err)
	}

	// Validation failure matrix.
	badInputs := []model.QueryAccessRequestCreateInput{
		{Kind: "bad_kind", TargetResourceID: 23, Reason: "ok", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 0, Reason: "ok", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, Reason: "   ", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, Reason: strings.Repeat("a", 501), RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, Reason: "bad\x00nul", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, Reason: string([]byte{0xff, 0xfe}), RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, DatabaseName: strings.Repeat("d", 129), Reason: "ok", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, DatabaseName: "db\x00", Reason: "ok", RequestedDurationMinutes: 60},
		{Kind: model.QueryAccessRequestKindTargetAccess, TargetResourceID: 23, Reason: "ok", RequestedDurationMinutes: 120},
	}
	for i, in := range badInputs {
		if _, err := svc.Submit(context.Background(), editor, in); !errors.Is(err, ErrValidationFailed) {
			t.Errorf("badInputs[%d]: err = %v, want ErrValidationFailed", i, err)
		}
	}
}

func TestQueryAccessRequestService_RBACScopingAndLifecycle(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	store := newFakeQueryAccessStore()
	audit := &fakeQueryAccessAuditWriter{}
	svc := NewQueryAccessRequestService(store, audit, clock)

	admin1 := AuthenticatedUser{ID: 1, Role: "admin", Email: "admin1@example.com"}
	admin2 := AuthenticatedUser{ID: 2, Role: "admin", Email: "admin2@example.com"}
	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}
	viewer := AuthenticatedUser{ID: 11, Role: "viewer", Email: "viewer@example.com"}

	reqEditor, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		Reason:                   "Inspect order lag",
		RequestedDurationMinutes: 240,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqAdmin, err := svc.Submit(context.Background(), admin1, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindExportException,
		TargetResourceID:         23,
		Reason:                   "Export incident report",
		RequestedDurationMinutes: 60,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-admin List ALWAYS scopes to caller.ID even if scope=all is requested.
	editorItems, err := svc.List(context.Background(), editor, model.QueryAccessRequestListFilter{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(editorItems) != 1 || editorItems[0].ID != reqEditor.ID {
		t.Fatalf("editor List(scope=all) = %+v, want only editor's request", editorItems)
	}

	// Admin sees all by default and own with scope=mine.
	allItems, err := svc.List(context.Background(), admin1, model.QueryAccessRequestListFilter{})
	if err != nil || len(allItems) != 2 {
		t.Fatalf("admin List() = %d err=%v, want 2", len(allItems), err)
	}
	mineItems, err := svc.List(context.Background(), admin1, model.QueryAccessRequestListFilter{Scope: "mine"})
	if err != nil || len(mineItems) != 1 || mineItems[0].ID != reqAdmin.ID {
		t.Fatalf("admin List(scope=mine) = %+v err=%v, want only admin1 request", mineItems, err)
	}

	// Anti-self-approval: admin1 cannot approve or reject their own request.
	if _, err := svc.Approve(context.Background(), admin1, reqAdmin.ID, model.QueryAccessRequestApproveInput{}); !errors.Is(err, ErrQueryAccessSelfApprovalForbidden) {
		t.Fatalf("self approve err = %v, want ErrQueryAccessSelfApprovalForbidden", err)
	}
	if _, err := svc.Reject(context.Background(), admin1, reqAdmin.ID, model.QueryAccessRequestRejectInput{DecisionNote: "self reject"}); !errors.Is(err, ErrQueryAccessSelfApprovalForbidden) {
		t.Fatalf("self reject err = %v, want ErrQueryAccessSelfApprovalForbidden", err)
	}

	// Non-admin cannot approve, reject, or revoke.
	if _, err := svc.Approve(context.Background(), editor, reqAdmin.ID, model.QueryAccessRequestApproveInput{}); !errors.Is(err, ErrQueryAccessForbidden) {
		t.Fatalf("editor approve err = %v, want ErrQueryAccessForbidden", err)
	}
	if _, err := svc.Reject(context.Background(), viewer, reqAdmin.ID, model.QueryAccessRequestRejectInput{DecisionNote: "no"}); !errors.Is(err, ErrQueryAccessForbidden) {
		t.Fatalf("viewer reject err = %v, want ErrQueryAccessForbidden", err)
	}
	if _, err := svc.Revoke(context.Background(), editor, reqEditor.ID, model.QueryAccessRequestRevokeInput{}); !errors.Is(err, ErrQueryAccessForbidden) {
		t.Fatalf("editor revoke err = %v, want ErrQueryAccessForbidden", err)
	}

	// Foreign cancel resolves to 404 isolation (even for an admin).
	if _, err := svc.Cancel(context.Background(), viewer, reqEditor.ID); !errors.Is(err, ErrQueryAccessRequestNotFound) {
		t.Fatalf("viewer cancel foreign err = %v, want ErrQueryAccessRequestNotFound", err)
	}
	if _, err := svc.Cancel(context.Background(), admin1, reqEditor.ID); !errors.Is(err, ErrQueryAccessRequestNotFound) {
		t.Fatalf("admin cancel foreign err = %v, want ErrQueryAccessRequestNotFound", err)
	}

	// Admin1 approves editor's request with shortened duration (60m instead of 240m).
	override := 60
	approved, err := svc.Approve(context.Background(), admin1, reqEditor.ID, model.QueryAccessRequestApproveInput{
		ApprovedDurationMinutes: &override,
		DecisionNote:            "Approved for 1 hour",
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if approved.Status != model.QueryAccessRequestStatusApproved || approved.EffectiveStatus != model.QueryAccessRequestEffectiveStatusActive {
		t.Fatalf("approved status/effective = %s/%s, want approved/active", approved.Status, approved.EffectiveStatus)
	}
	if approved.ApprovedDurationMinutes == nil || *approved.ApprovedDurationMinutes != 60 {
		t.Fatalf("approvedDurationMinutes = %v, want 60", approved.ApprovedDurationMinutes)
	}
	if approved.ExpiresAt == nil || !approved.ExpiresAt.Equal(clock.now.Add(60*time.Minute)) {
		t.Fatalf("expiresAt = %v, want +60m", approved.ExpiresAt)
	}

	// Cannot approve, reject, or cancel an already-approved request.
	if _, err := svc.Approve(context.Background(), admin2, reqEditor.ID, model.QueryAccessRequestApproveInput{}); !errors.Is(err, ErrQueryAccessRequestConflict) {
		t.Fatalf("double approve err = %v, want ErrQueryAccessRequestConflict", err)
	}
	if _, err := svc.Cancel(context.Background(), editor, reqEditor.ID); !errors.Is(err, ErrQueryAccessRequestConflict) {
		t.Fatalf("cancel approved err = %v, want ErrQueryAccessRequestConflict", err)
	}

	// Admin2 rejects admin1's request (missing note rejected with validation error first).
	if _, err := svc.Reject(context.Background(), admin2, reqAdmin.ID, model.QueryAccessRequestRejectInput{DecisionNote: "   "}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("empty reject note err = %v, want ErrValidationFailed", err)
	}
	rejected, err := svc.Reject(context.Background(), admin2, reqAdmin.ID, model.QueryAccessRequestRejectInput{DecisionNote: "Use masked view instead"})
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if rejected.Status != model.QueryAccessRequestStatusRejected || rejected.EffectiveStatus != model.QueryAccessRequestEffectiveStatusRejected {
		t.Fatalf("rejected status/effective = %s/%s", rejected.Status, rejected.EffectiveStatus)
	}

	// Admin1 CAN revoke the active grant they previously approved.
	revoked, err := svc.Revoke(context.Background(), admin1, reqEditor.ID, model.QueryAccessRequestRevokeInput{DecisionNote: "Incident mitigated"})
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if revoked.Status != model.QueryAccessRequestStatusRevoked || revoked.EffectiveStatus != model.QueryAccessRequestEffectiveStatusRevoked || revoked.RevokedAt == nil {
		t.Fatalf("revoked = %+v", revoked)
	}
	// Revoking an already-revoked grant conflicts.
	if _, err := svc.Revoke(context.Background(), admin1, reqEditor.ID, model.QueryAccessRequestRevokeInput{}); !errors.Is(err, ErrQueryAccessRequestConflict) {
		t.Fatalf("double revoke err = %v, want ErrQueryAccessRequestConflict", err)
	}

	// Requester cancels their own pending request.
	reqToCancel, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         22,
		Reason:                   "No longer needed",
		RequestedDurationMinutes: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	canceled, err := svc.Cancel(context.Background(), editor, reqToCancel.ID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if canceled.Status != model.QueryAccessRequestStatusCanceled || canceled.EffectiveStatus != model.QueryAccessRequestEffectiveStatusCanceled {
		t.Fatalf("canceled = %+v", canceled)
	}

	// Verify all 5 audit transition types were recorded.
	wantEvents := []string{
		auditEventQueryAccessSubmitted,
		auditEventQueryAccessSubmitted,
		auditEventQueryAccessApproved,
		auditEventQueryAccessRejected,
		auditEventQueryAccessRevoked,
		auditEventQueryAccessSubmitted,
		auditEventQueryAccessCanceled,
	}
	if len(audit.events) != len(wantEvents) {
		t.Fatalf("audit count = %d, want %d: %+v", len(audit.events), len(wantEvents), audit.events)
	}
	for i, want := range wantEvents {
		if audit.events[i].eventType != want {
			t.Errorf("audit[%d].eventType = %q, want %q", i, audit.events[i].eventType, want)
		}
	}
}

func TestQueryAccessRequestService_ExpirationAndApplyActiveGrants(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	store := newFakeQueryAccessStore()
	svc := NewQueryAccessRequestService(store, &fakeQueryAccessAuditWriter{}, clock)

	admin := AuthenticatedUser{ID: 1, Role: "admin", Email: "admin1@example.com"}
	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}

	// Submit and approve both target_access (60m) and export_exception (240m) on target 23.
	accessReq, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		Reason:                   "Run diagnostics",
		RequestedDurationMinutes: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	exportReq, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindExportException,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		Reason:                   "Export CSV sample",
		RequestedDurationMinutes: 240,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Approve with default duration (omitted approvedDurationMinutes).
	if _, err := svc.Approve(context.Background(), admin, accessReq.ID, model.QueryAccessRequestApproveInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Approve(context.Background(), admin, exportReq.ID, model.QueryAccessRequestApproveInput{}); err != nil {
		t.Fatal(err)
	}

	// Both active right now.
	targets := []model.QueryTarget{
		{
			ResourceID: 23,
			Governance: model.QueryTargetGovernance{ExecutionEnabled: false, SafetyState: model.SafetyStateCredentialMissing},
		},
		{
			ResourceID: 22,
			Governance: model.QueryTargetGovernance{ExecutionEnabled: false, SafetyState: model.SafetyStateCredentialMissing},
		},
	}
	svc.ApplyActiveGrants(context.Background(), targets, editor.ID)
	if targets[0].Governance.ActiveAccessGrant == nil || targets[0].Governance.ActiveAccessGrant.RequestID != accessReq.ID {
		t.Fatalf("ActiveAccessGrant = %+v, want request %d", targets[0].Governance.ActiveAccessGrant, accessReq.ID)
	}
	if targets[0].Governance.ActiveExportGrant == nil || targets[0].Governance.ActiveExportGrant.RequestID != exportReq.ID {
		t.Fatalf("ActiveExportGrant = %+v, want request %d", targets[0].Governance.ActiveExportGrant, exportReq.ID)
	}
	if targets[0].Governance.ExecutionEnabled || targets[0].AvailableActions.Run || targets[0].AvailableActions.Export || targets[0].AvailableActions.RequestAccess {
		t.Fatal("ApplyActiveGrants must never widen ExecutionEnabled or AvailableActions")
	}
	if targets[1].Governance.ActiveAccessGrant != nil || targets[1].Governance.ActiveExportGrant != nil {
		t.Fatalf("target 22 should have no active grants, got %+v", targets[1].Governance)
	}
	if store.activeGrantCall != 1 {
		t.Fatalf("expected 1 batched ListActiveGrantsForTargets call, got %d", store.activeGrantCall)
	}

	// Advance clock by 60 minutes: accessReq is now expired, exportReq is still active.
	clock.now = clock.now.Add(60 * time.Minute)
	activeList, err := svc.List(context.Background(), editor, model.QueryAccessRequestListFilter{Status: "active"})
	if err != nil || len(activeList) != 1 || activeList[0].ID != exportReq.ID || activeList[0].EffectiveStatus != model.QueryAccessRequestEffectiveStatusActive {
		t.Fatalf("active list after 60m = %+v err=%v", activeList, err)
	}
	expiredList, err := svc.List(context.Background(), editor, model.QueryAccessRequestListFilter{Status: "expired"})
	if err != nil || len(expiredList) != 1 || expiredList[0].ID != accessReq.ID || expiredList[0].EffectiveStatus != model.QueryAccessRequestEffectiveStatusExpired {
		t.Fatalf("expired list after 60m = %+v err=%v", expiredList, err)
	}

	// Revoking an expired grant conflicts (409).
	if _, err := svc.Revoke(context.Background(), admin, accessReq.ID, model.QueryAccessRequestRevokeInput{}); !errors.Is(err, ErrQueryAccessRequestConflict) {
		t.Fatalf("revoke expired err = %v, want ErrQueryAccessRequestConflict", err)
	}

	// Re-applying grants now surfaces only the live export grant.
	targets2 := []model.QueryTarget{{ResourceID: 23}}
	svc.ApplyActiveGrants(context.Background(), targets2, editor.ID)
	if targets2[0].Governance.ActiveAccessGrant != nil {
		t.Fatalf("expired access grant must not attach: %+v", targets2[0].Governance.ActiveAccessGrant)
	}
	if targets2[0].Governance.ActiveExportGrant == nil || targets2[0].Governance.ActiveExportGrant.RequestID != exportReq.ID {
		t.Fatalf("active export grant missing: %+v", targets2[0].Governance.ActiveExportGrant)
	}

	// Graceful no-ops on nil receiver / empty slice / store error.
	var nilSvc *QueryAccessRequestService
	nilSvc.ApplyActiveGrants(context.Background(), targets2, editor.ID)
	svc.ApplyActiveGrants(context.Background(), nil, editor.ID)
	store.activeGrantsErr = errors.New("transient db error")
	targets3 := []model.QueryTarget{{ResourceID: 23}}
	svc.ApplyActiveGrants(context.Background(), targets3, editor.ID)
	if targets3[0].Governance.ActiveAccessGrant != nil || targets3[0].Governance.ActiveExportGrant != nil {
		t.Fatal("error path must leave grants nil without panicking")
	}
}
