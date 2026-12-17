// Package api provides router-level handler tests for controlled query access and export approval workflows.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/testsupport/memoryuser"
)

type apiTestAccessClock struct{ now time.Time }

func (c *apiTestAccessClock) Now() time.Time { return c.now }

type apiTestAccessStore struct {
	targets  map[uint64]struct{ displayName, engine string }
	users    map[uint64]string
	requests map[uint64]model.QueryAccessRequest
	nextID   uint64
}

func newAPITestAccessStore() *apiTestAccessStore {
	return &apiTestAccessStore{
		targets: map[uint64]struct{ displayName, engine string }{
			22: {displayName: "Analytics ClickHouse", engine: "clickhouse"},
			23: {displayName: "Order MySQL Prod", engine: "mysql"},
		},
		users: map[uint64]string{
			1:  "admin@example.com",
			7:  "editor@example.com",
			42: "admin2@example.com",
		},
		requests: make(map[uint64]model.QueryAccessRequest),
		nextID:   1,
	}
}

func (s *apiTestAccessStore) HasQueryTarget(_ context.Context, targetResourceID uint64) (bool, error) {
	_, ok := s.targets[targetResourceID]
	return ok, nil
}

func (s *apiTestAccessStore) Create(_ context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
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

func (s *apiTestAccessStore) GetByID(_ context.Context, id uint64) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestNotFound
	}
	return req, nil
}

func (s *apiTestAccessStore) List(_ context.Context, filter model.QueryAccessRequestListFilter, now time.Time) ([]model.QueryAccessRequest, error) {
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
		case "active":
			if req.Status != model.QueryAccessRequestStatusApproved || req.ExpiresAt == nil || !req.ExpiresAt.After(now) {
				continue
			}
		case "expired":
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

func (s *apiTestAccessStore) Cancel(_ context.Context, id, requesterUserID uint64, now time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.RequesterUserID != requesterUserID || req.Status != model.QueryAccessRequestStatusPending {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
	}
	req.Status = model.QueryAccessRequestStatusCanceled
	req.UpdatedAt = now
	s.requests[id] = req
	return req, nil
}

func (s *apiTestAccessStore) Approve(_ context.Context, id, reviewerUserID uint64, durationMinutes int, decisionNote string, approvedAt, expiresAt time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusPending || req.RequesterUserID == reviewerUserID {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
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

func (s *apiTestAccessStore) Reject(_ context.Context, id, reviewerUserID uint64, decisionNote string, now time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusPending || req.RequesterUserID == reviewerUserID {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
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

func (s *apiTestAccessStore) Revoke(_ context.Context, id, reviewerUserID uint64, decisionNote string, revokedAt time.Time) (model.QueryAccessRequest, error) {
	req, ok := s.requests[id]
	if !ok || req.Status != model.QueryAccessRequestStatusApproved || req.ExpiresAt == nil || !req.ExpiresAt.After(revokedAt) {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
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

func (s *apiTestAccessStore) ListActiveGrantsForTargets(_ context.Context, requesterUserID uint64, targetResourceIDs []uint64, now time.Time) (map[uint64][]model.QueryAccessGrantSummary, error) {
	want := make(map[uint64]struct{}, len(targetResourceIDs))
	for _, id := range targetResourceIDs {
		want[id] = struct{}{}
	}
	out := make(map[uint64][]model.QueryAccessGrantSummary)
	for _, req := range s.requests {
		if req.RequesterUserID != requesterUserID || req.Status != model.QueryAccessRequestStatusApproved {
			continue
		}
		if _, ok := want[req.TargetResourceID]; !ok {
			continue
		}
		if req.ApprovedAt == nil || req.ExpiresAt == nil || !req.ExpiresAt.After(now) {
			continue
		}
		out[req.TargetResourceID] = append(out[req.TargetResourceID], model.QueryAccessGrantSummary{
			RequestID:    req.ID,
			Kind:         req.Kind,
			DatabaseName: req.DatabaseName,
			ApprovedAt:   *req.ApprovedAt,
			ExpiresAt:    *req.ExpiresAt,
		})
	}
	return out, nil
}

func TestQueryAccessRequestHandlers_AuthRBACAndLifecycle(t *testing.T) {
	clock := &apiTestAccessClock{now: qeTestNow}
	store := newAPITestAccessStore()
	accessSvc := service.NewQueryAccessRequestService(store, nil, clock)
	machine := &scopeMatrixMachineService{granted: model.MachineScopeGovernedSelect, personalOwnerID: 7}
	authSvc := service.NewAuthService(memoryuser.New(
		model.UserCredential{ID: 1, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 7, Email: "editor@example.com", RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 42, Email: "admin2@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
	), "access-secret")

	router := NewRouter(Dependencies{
		AuthService:               authSvc,
		QueryExecutionAuth:        QueryExecutionAuthConfig{Clock: func() time.Time { return clock.now }},
		MachineCredentialService:  machine,
		PersonalQueryBudget:       &stubPersonalSREBudget{},
		QueryAccessRequestService: accessSvc,
		QueryTargetService:        service.NewQueryTargetService(fakeQueryTargetRepo{targets: queryTargetSeed()}),
	})

	admin1Token := mintToken(t, "access-secret", 1, "admin", qeTestNow)
	admin2Token := mintToken(t, "access-secret", 42, "admin", qeTestNow)
	editorToken := mintToken(t, "access-secret", 7, "editor", qeTestNow)
	staleToken := mintToken(t, "access-secret", 7, "editor", qeTestNow.Add(-MaxQueryTokenAge))

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	t.Run("unauthenticated and stale tokens rejected with 401", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/query-access-requests"},
			{http.MethodGet, "/query-access-requests"},
			{http.MethodPost, "/query-access-requests/1/cancel"},
			{http.MethodPost, "/query-access-requests/1/approve"},
			{http.MethodPost, "/query-access-requests/1/reject"},
			{http.MethodPost, "/query-access-requests/1/revoke"},
		} {
			if rec := doReq(tc.method, tc.path, "", ""); rec.Code != http.StatusUnauthorized {
				t.Fatalf("anon %s %s = %d, want 401", tc.method, tc.path, rec.Code)
			}
			if rec := doReq(tc.method, tc.path, staleToken, ""); rec.Code != http.StatusUnauthorized {
				t.Fatalf("stale %s %s = %d, want 401", tc.method, tc.path, rec.Code)
			}
		}
	})

	t.Run("machine bearer rejected with 403 machine_scope_denied on all 6 routes", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/query-access-requests"},
			{http.MethodGet, "/query-access-requests"},
			{http.MethodPost, "/query-access-requests/1/cancel"},
			{http.MethodPost, "/query-access-requests/1/approve"},
			{http.MethodPost, "/query-access-requests/1/reject"},
			{http.MethodPost, "/query-access-requests/1/revoke"},
		} {
			rec := doReq(tc.method, tc.path, "chmp_personal.secret", "")
			assertAPIError(t, rec, http.StatusForbidden, "machine_scope_denied")
		}
	})

	t.Run("non-admin gets 403 forbidden on approve reject revoke", func(t *testing.T) {
		for _, path := range []string{
			"/query-access-requests/1/approve",
			"/query-access-requests/1/reject",
			"/query-access-requests/1/revoke",
		} {
			rec := doReq(http.MethodPost, path, editorToken, `{"decisionNote":"nope"}`)
			assertAPIError(t, rec, http.StatusForbidden, "forbidden")
		}
	})

	t.Run("strict JSON, invalid ID, and invalid query param validation returns 400", func(t *testing.T) {
		for _, badBody := range []string{
			"",
			"null",
			"[]",
			"{bad json",
			`{"kind":"target_access","targetResourceId":23,"reason":"ok","requestedDurationMinutes":60}{}`,
			`{"kind":"target_access","targetResourceId":23,"reason":"ok","requestedDurationMinutes":60,"extra":1}`,
			`{"kind":"target_access","targetResourceId":23,"reason":"ok","reason":"dup","requestedDurationMinutes":60}`,
			`{"kind":null,"targetResourceId":23,"reason":"ok","requestedDurationMinutes":60}`,
			`{"kind":"target_access","targetResourceId":23,"reason":"` + strings.Repeat("a", 8200) + `","requestedDurationMinutes":60}`,
		} {
			rec := doReq(http.MethodPost, "/query-access-requests", editorToken, badBody)
			assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		}

		for _, badID := range []string{"0", "-1", "abc", "99999999999999999999999999"} {
			rec := doReq(http.MethodPost, "/query-access-requests/"+badID+"/cancel", editorToken, "")
			assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		}

		for _, badQuery := range []string{
			"?scope=invalid",
			"?scope=",
			"?scope=mine&scope=all",
			"?status=bogus",
			"?status=",
			"?kind=other",
			"?targetResourceId=0",
			"?targetResourceId=-5",
			"?targetResourceId=abc",
		} {
			rec := doReq(http.MethodGet, "/query-access-requests"+badQuery, admin1Token, "")
			assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		}

		// Unknown field on cancel body rejected.
		rec := doReq(http.MethodPost, "/query-access-requests/1/cancel", editorToken, `{"reason":"extra"}`)
		assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")

		// Reject requires non-empty JSON body with decisionNote.
		rec = doReq(http.MethodPost, "/query-access-requests/1/reject", admin1Token, "")
		assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
		rec = doReq(http.MethodPost, "/query-access-requests/1/reject", admin1Token, `{}`)
		assertAPIError(t, rec, http.StatusBadRequest, "validation_failed")
	})

	// Full happy-path + conflict + self-approval + target grant attachment.
	rec := doReq(http.MethodGet, "/query-access-requests", editorToken, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
		t.Fatalf("empty list = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}

	// Missing target -> 404 query_target_not_found.
	rec = doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"target_access","targetResourceId":999,"reason":"Need access","requestedDurationMinutes":60}`)
	assertAPIError(t, rec, http.StatusNotFound, "query_target_not_found")

	// Editor submits target_access + export_exception on target 23.
	rec = doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"target_access","targetResourceId":23,"databaseName":"orders","reason":"Triage order latency","requestedDurationMinutes":240}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create target_access = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var accessReq model.QueryAccessRequest
	if err := json.NewDecoder(rec.Body).Decode(&accessReq); err != nil {
		t.Fatal(err)
	}
	if accessReq.Status != model.QueryAccessRequestStatusPending || accessReq.EffectiveStatus != model.QueryAccessRequestEffectiveStatusPending {
		t.Fatalf("created = %+v", accessReq)
	}

	rec = doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"export_exception","targetResourceId":23,"databaseName":"orders","reason":"Audit export","requestedDurationMinutes":60}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create export_exception = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var exportReq model.QueryAccessRequest
	if err := json.NewDecoder(rec.Body).Decode(&exportReq); err != nil {
		t.Fatal(err)
	}

	// Admin1 submits their own request -> self-approve and self-reject return 403 self_approval_forbidden.
	rec = doReq(http.MethodPost, "/query-access-requests", admin1Token, `{"kind":"target_access","targetResourceId":22,"reason":"Admin check","requestedDurationMinutes":60}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin1 create = %d %s", rec.Code, rec.Body.String())
	}
	var adminReq model.QueryAccessRequest
	if err := json.NewDecoder(rec.Body).Decode(&adminReq); err != nil {
		t.Fatal(err)
	}
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/3/approve", admin1Token, ""), http.StatusForbidden, "self_approval_forbidden")
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/3/reject", admin1Token, `{"decisionNote":"self"}`), http.StatusForbidden, "self_approval_forbidden")

	// Foreign cancel returns 404 not_found.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/1/cancel", admin1Token, ""), http.StatusNotFound, "not_found")

	// Admin1 approves editor's two requests (empty body uses requestedDurationMinutes; explicit body overrides).
	rec = doReq(http.MethodPost, "/query-access-requests/1/approve", admin1Token, `{"approvedDurationMinutes":60,"decisionNote":"Approved 1h"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve #1 = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/query-access-requests/2/approve", admin1Token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("approve #2 empty body = %d %s", rec.Code, rec.Body.String())
	}

	// Double approve conflicts with 409 resource_conflict.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/1/approve", admin2Token, `{}`), http.StatusConflict, "resource_conflict")

	// GET /query-targets attaches both active grants to target 23 for editor, not for admin1, without changing requestAccess.
	rec = doReq(http.MethodGet, "/query-targets?targetId=23", editorToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /query-targets editor = %d %s", rec.Code, rec.Body.String())
	}
	var editorTargets model.QueryTargetListResponse
	if err := json.NewDecoder(rec.Body).Decode(&editorTargets); err != nil {
		t.Fatal(err)
	}
	if len(editorTargets.Items) != 1 {
		t.Fatalf("editor targets len = %d, want 1", len(editorTargets.Items))
	}
	gov := editorTargets.Items[0].Governance
	if gov.ActiveAccessGrant == nil || gov.ActiveAccessGrant.RequestID != accessReq.ID {
		t.Fatalf("ActiveAccessGrant = %+v, want #%d", gov.ActiveAccessGrant, accessReq.ID)
	}
	if gov.ActiveExportGrant == nil || gov.ActiveExportGrant.RequestID != exportReq.ID {
		t.Fatalf("ActiveExportGrant = %+v, want #%d", gov.ActiveExportGrant, exportReq.ID)
	}
	if editorTargets.Items[0].AvailableActions.RequestAccess {
		t.Fatal("availableActions.requestAccess must remain false")
	}

	rec = doReq(http.MethodGet, "/query-targets?targetId=23", admin1Token, "")
	var adminTargets model.QueryTargetListResponse
	if err := json.NewDecoder(rec.Body).Decode(&adminTargets); err != nil {
		t.Fatal(err)
	}
	if adminTargets.Items[0].Governance.ActiveAccessGrant != nil || adminTargets.Items[0].Governance.ActiveExportGrant != nil {
		t.Fatalf("admin1 must not see editor's active grants: %+v", adminTargets.Items[0].Governance)
	}

	// Admin2 rejects admin1's request; Admin1 revokes editor's grant #1 with empty body.
	rec = doReq(http.MethodPost, "/query-access-requests/3/reject", admin2Token, `{"decisionNote":"Not justified"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reject #3 = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/query-access-requests/1/revoke", admin1Token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke #1 = %d %s", rec.Code, rec.Body.String())
	}
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/1/revoke", admin1Token, `{}`), http.StatusConflict, "resource_conflict")
}

type apiRevealTestStore struct {
	*apiTestAccessStore
	tiers map[uint64]*string
}

func (s *apiRevealTestStore) GetQueryTargetTier(_ context.Context, targetResourceID uint64) (bool, *string, error) {
	if _, ok := s.targets[targetResourceID]; !ok {
		return false, nil, nil
	}
	return true, s.tiers[targetResourceID], nil
}

func (s *apiRevealTestStore) GetQueryTargetInfo(_ context.Context, targetResourceID uint64) (bool, string, *string, error) {
	t, ok := s.targets[targetResourceID]
	if !ok {
		return false, "", nil, nil
	}
	return true, t.engine, s.tiers[targetResourceID], nil
}

func (s *apiRevealTestStore) Create(_ context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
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
		SchemaName:               input.SchemaName,
		ObjectName:               input.ObjectName,
		ColumnName:               input.ColumnName,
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

type apiRevealPolicyLookup struct {
	modes map[string]model.ResultDisclosureMode
}

func (p *apiRevealPolicyLookup) ListByTarget(_ context.Context, _ uint64) ([]model.ResultDisclosurePolicy, error) {
	return nil, nil
}

func (p *apiRevealPolicyLookup) GetByScope(_ context.Context, targetID uint64, db, schema, obj, col string) (model.ResultDisclosurePolicy, error) {
	mode, ok := p.modes[db+"."+schema+"."+obj+"."+col]
	if !ok {
		return model.ResultDisclosurePolicy{}, sql.ErrNoRows
	}
	return model.ResultDisclosurePolicy{TargetResourceID: targetID, DatabaseName: db, SchemaName: schema, ObjectName: obj, ColumnName: col, Mode: mode}, nil
}

func TestQueryAccessRequestHandlers_DisclosureRevealValidationConflictAndMFA(t *testing.T) {
	clock := &apiTestAccessClock{now: qeTestNow}
	prod := model.EnvironmentTierProduction
	store := &apiRevealTestStore{
		apiTestAccessStore: newAPITestAccessStore(),
		tiers:              map[uint64]*string{23: &prod},
	}
	policies := &apiRevealPolicyLookup{
		modes: map[string]model.ResultDisclosureMode{
			"orders..customers.email": model.ResultDisclosureMaskedNoCopy,
			"orders..customers.id":    model.ResultDisclosureRawCopyAllowed,
		},
	}
	accessSvc := service.NewQueryAccessRequestService(store, nil, clock).WithDisclosurePolicyReader(policies)
	machine := &scopeMatrixMachineService{granted: model.MachineScopeQueryAccessRequest, personalOwnerID: 7}
	authSvc := service.NewAuthService(memoryuser.New(
		model.UserCredential{ID: 1, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 7, Email: "editor@example.com", RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
	), "access-secret")

	router := NewRouter(Dependencies{
		AuthService:               authSvc,
		QueryExecutionAuth:        QueryExecutionAuthConfig{Clock: func() time.Time { return clock.now }},
		MachineCredentialService:  machine,
		PersonalQueryBudget:       &stubPersonalSREBudget{},
		QueryAccessRequestService: accessSvc,
		QueryTargetService:        service.NewQueryTargetService(fakeQueryTargetRepo{targets: queryTargetSeed()}),
	})

	adminToken := mintToken(t, "access-secret", 1, "admin", qeTestNow)
	editorToken := mintToken(t, "access-secret", 7, "editor", qeTestNow)

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Null scalar on objectName rejected with 400 validation_failed.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":null,"columnName":"email","reason":"test","requestedDurationMinutes":15}`), http.StatusBadRequest, "validation_failed")
	// 1440m rejected on disclosure_reveal.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"email","reason":"test","requestedDurationMinutes":1440}`), http.StatusBadRequest, "validation_failed")
	// Unconfigured/blocked and already-raw columns rejected with 400 validation_failed.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"secret_note","reason":"test","requestedDurationMinutes":15}`), http.StatusBadRequest, "validation_failed")
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"id","reason":"test","requestedDurationMinutes":15}`), http.StatusBadRequest, "validation_failed")
	// Personal machine token with query_access:request scope strictly rejected on disclosure_reveal.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", "chmp_personal.secret", `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"email","reason":"test","requestedDurationMinutes":15}`), http.StatusForbidden, "machine_scope_denied")
	// Valid submit returns 201 with schemaName/objectName/columnName.
	rec := doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"email","reason":"Customer support escalation","requestedDurationMinutes":30}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("submit reveal = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var created model.QueryAccessRequest
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.Kind != model.QueryAccessRequestKindDisclosureReveal || created.ObjectName != "customers" || created.ColumnName != "email" || created.SchemaName != "" {
		t.Fatalf("created reveal = %+v", created)
	}
	// Duplicate pending request returns 409 resource_conflict.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"disclosure_reveal","targetResourceId":23,"databaseName":"orders","objectName":"customers","columnName":"email","reason":"Duplicate","requestedDurationMinutes":15}`), http.StatusConflict, "resource_conflict")
	// Approve exceeding requestedDurationMinutes returns 400 validation_failed.
	assertAPIError(t, doReq(http.MethodPost, "/query-access-requests/1/approve", adminToken, `{"approvedDurationMinutes":60}`), http.StatusBadRequest, "validation_failed")
	// Approve within requestedDurationMinutes succeeds with 200 OK.
	rec = doReq(http.MethodPost, "/query-access-requests/1/approve", adminToken, `{"approvedDurationMinutes":15,"decisionNote":"Approved 15m"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve reveal = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// Personal machine token listing must never expose disclosure_reveal or export_exception requests.
	// Seed an older target_access and a newer export_exception + disclosure_reveal for editor (user 7).
	if r := doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"target_access","targetResourceId":23,"databaseName":"orders","reason":"target access","requestedDurationMinutes":60}`); r.Code != http.StatusCreated {
		t.Fatalf("seed target_access = %d %s", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"export_exception","targetResourceId":23,"databaseName":"orders","reason":"export exc","requestedDurationMinutes":60}`); r.Code != http.StatusCreated {
		t.Fatalf("seed export_exception = %d %s", r.Code, r.Body.String())
	}
	// Explicit disallowed kinds -> 403 machine_scope_denied.
	assertAPIError(t, doReq(http.MethodGet, "/query-access-requests?kind=disclosure_reveal", "chmp_personal.secret", ""), http.StatusForbidden, "machine_scope_denied")
	assertAPIError(t, doReq(http.MethodGet, "/query-access-requests?kind=export_exception", "chmp_personal.secret", ""), http.StatusForbidden, "machine_scope_denied")
	// Unfiltered personal GET returns ONLY target_access items.
	personalListRec := doReq(http.MethodGet, "/query-access-requests", "chmp_personal.secret", "")
	if personalListRec.Code != http.StatusOK {
		t.Fatalf("personal GET /query-access-requests = %d %s, want 200", personalListRec.Code, personalListRec.Body.String())
	}
	var personalList model.QueryAccessRequestListResponse
	if err := json.NewDecoder(personalListRec.Body).Decode(&personalList); err != nil {
		t.Fatal(err)
	}
	if len(personalList.Items) != 1 || personalList.Items[0].Kind != model.QueryAccessRequestKindTargetAccess {
		t.Fatalf("personal GET /query-access-requests leaked non-target_access rows: %+v", personalList.Items)
	}
	// Explicit kind=target_access succeeds.
	personalTargetRec := doReq(http.MethodGet, "/query-access-requests?kind=target_access", "chmp_personal.secret", "")
	if personalTargetRec.Code != http.StatusOK {
		t.Fatalf("personal GET /query-access-requests?kind=target_access = %d %s, want 200", personalTargetRec.Code, personalTargetRec.Body.String())
	}
}
