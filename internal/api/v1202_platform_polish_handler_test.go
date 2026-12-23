package api

import (
	"context"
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

type stubV1202ChangeHandlerAPI struct {
	stubChangeRequestBoundaryAPI
	submitErr   error
	withdrawErr error
}

func (s *stubV1202ChangeHandlerAPI) Submit(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	if s.submitErr != nil {
		return model.ChangeRequest{}, s.submitErr
	}
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusPendingApproval}, nil
}

func (s *stubV1202ChangeHandlerAPI) Withdraw(_ context.Context, _ service.AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	if s.withdrawErr != nil {
		return model.ChangeRequest{}, s.withdrawErr
	}
	return model.ChangeRequest{ID: id, ChangeKey: "CHG-000001", Status: model.ChangeStatusDraft}, nil
}

func TestV1202Handlers_ChangeWithdrawPrecheckRequiredAndGetQueryAccessRequest(t *testing.T) {
	clock := &apiTestAccessClock{now: qeTestNow}
	store := newAPITestAccessStore()
	accessSvc := service.NewQueryAccessRequestService(store, nil, clock)
	chgStub := &stubV1202ChangeHandlerAPI{}
	authSvc := service.NewAuthService(memoryuser.New(
		model.UserCredential{ID: 1, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 7, Email: "editor@example.com", RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 9, Email: "other@example.com", RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 11, Email: "viewer@example.com", RoleName: "viewer", IsActive: true, AuthorizationVersion: 1},
	), "v1202-secret")

	router := NewRouter(Dependencies{
		AuthService:               authSvc,
		QueryExecutionAuth:        QueryExecutionAuthConfig{Clock: func() time.Time { return clock.now }},
		ChangeRequestService:      chgStub,
		QueryAccessRequestService: accessSvc,
	})

	adminToken := mintToken(t, "v1202-secret", 1, "admin", qeTestNow)
	editorToken := mintToken(t, "v1202-secret", 7, "editor", qeTestNow)
	otherToken := mintToken(t, "v1202-secret", 9, "editor", qeTestNow)
	viewerToken := mintToken(t, "v1202-secret", 11, "viewer", qeTestNow)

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

	// 1. POST /changes/{id}/submit maps ErrChangeSQLPrecheckRequired -> 409 change_sql_precheck_required.
	chgStub.submitErr = service.ErrChangeSQLPrecheckRequired
	assertAPIError(t, doReq(http.MethodPost, "/changes/1/submit", editorToken, ""), http.StatusConflict, "change_sql_precheck_required")
	chgStub.submitErr = nil

	// 2. POST /changes/{id}/withdraw succeeds for editor, rejects viewer with 403, maps invalid transition to 409.
	rec := doReq(http.MethodPost, "/changes/1/withdraw", editorToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("withdraw status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var withdrawn model.ChangeRequest
	if err := json.NewDecoder(rec.Body).Decode(&withdrawn); err != nil {
		t.Fatal(err)
	}
	if withdrawn.Status != model.ChangeStatusDraft {
		t.Fatalf("withdrawn status = %q, want draft", withdrawn.Status)
	}
	assertAPIError(t, doReq(http.MethodPost, "/changes/1/withdraw", viewerToken, ""), http.StatusForbidden, "forbidden")
	chgStub.withdrawErr = service.ErrChangeInvalidTransition
	assertAPIError(t, doReq(http.MethodPost, "/changes/1/withdraw", editorToken, ""), http.StatusConflict, "change_invalid_transition")
	chgStub.withdrawErr = nil

	// 3. GET /query-access-requests/{id} returns 200 for requester & admin, 404 for foreign editor.
	createRec := doReq(http.MethodPost, "/query-access-requests", editorToken, `{"kind":"target_access","targetResourceId":23,"databaseName":"orders","reason":"Check single GET","requestedDurationMinutes":60}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create QAR status = %d body=%s, want 201", createRec.Code, createRec.Body.String())
	}
	getOwn := doReq(http.MethodGet, "/query-access-requests/1", editorToken, "")
	if getOwn.Code != http.StatusOK {
		t.Fatalf("owner GET /query-access-requests/1 = %d body=%s, want 200", getOwn.Code, getOwn.Body.String())
	}
	getAdmin := doReq(http.MethodGet, "/query-access-requests/1", adminToken, "")
	if getAdmin.Code != http.StatusOK {
		t.Fatalf("admin GET /query-access-requests/1 = %d body=%s, want 200", getAdmin.Code, getAdmin.Body.String())
	}
	assertAPIError(t, doReq(http.MethodGet, "/query-access-requests/1", otherToken, ""), http.StatusNotFound, "not_found")
}
