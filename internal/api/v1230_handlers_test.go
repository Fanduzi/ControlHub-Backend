package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type errApprovalWorkflowAPI struct{ err error }

func (e *errApprovalWorkflowAPI) List(context.Context, service.AuthenticatedUser, string) (model.ApprovalWorkflowPolicyListResponse, error) {
	return model.ApprovalWorkflowPolicyListResponse{}, e.err
}
func (e *errApprovalWorkflowAPI) Create(context.Context, service.AuthenticatedUser, model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	return model.ApprovalWorkflowPolicy{}, e.err
}
func (e *errApprovalWorkflowAPI) Update(context.Context, service.AuthenticatedUser, uint64, model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	return model.ApprovalWorkflowPolicy{}, e.err
}
func (e *errApprovalWorkflowAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return e.err
}

func TestV1230Handlers_ValidationHeadersAndControlledErrors(t *testing.T) {
	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	adminTok := mintToken(t, "test-secret", 1, "admin", now)
	editorTok := mintToken(t, "test-secret", 7, "editor", now)

	t.Run("preflight query validation and no-store headers", func(t *testing.T) {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.ChangePreflightService = &stubChangePreflightBoundaryAPI{}
		router := NewRouter(deps)

		for _, tc := range []struct {
			method, path, wantCode string
			wantStatus             int
		}{
			{http.MethodGet, "/changes/1/preflight?unexpected=1", "validation_failed", http.StatusBadRequest},
			{http.MethodGet, "/changes/1/preflight/history?limit=0", "validation_failed", http.StatusBadRequest},
			{http.MethodGet, "/changes/1/preflight/history?limit=21", "validation_failed", http.StatusBadRequest},
			{http.MethodGet, "/sql-rollouts/1/stages/99/preflight", "validation_failed", http.StatusBadRequest},
			{http.MethodGet, "/changes/1/preflight", "", http.StatusOK},
			{http.MethodPost, "/changes/1/preflight", "", http.StatusCreated},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+editorTok)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s = %d, want %d; body=%s", tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s missing Cache-Control: no-store", tc.method, tc.path)
			}
			if tc.wantCode != "" && !strings.Contains(rec.Body.String(), `"error":"`+tc.wantCode+`"`) {
				t.Fatalf("%s %s body=%s, want %q", tc.method, tc.path, rec.Body.String(), tc.wantCode)
			}
		}
	})

	t.Run("approval workflows error mapping reuses existing closed codes", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			method     string
			path       string
			body       string
			err        error
			wantStatus int
			wantCode   string
		}{
			{"not found", http.MethodDelete, "/admin/approval-workflows/9", "", service.ErrApprovalWorkflowPolicyNotFound, http.StatusNotFound, "not_found"},
			{"team not found", http.MethodPost, "/admin/approval-workflows", `{"name":"P","ticketKind":"change_request"}`, service.ErrTeamNotFound, http.StatusNotFound, "team_not_found"},
			{"conflict", http.MethodPut, "/admin/approval-workflows/1", `{"name":"P","ticketKind":"change_request"}`, service.ErrApprovalWorkflowPolicyConflict, http.StatusConflict, "resource_conflict"},
			{"validation", http.MethodPost, "/admin/approval-workflows", `{"name":"P","ticketKind":"change_request"}`, service.ErrValidationFailed, http.StatusBadRequest, "validation_failed"},
		} {
			server := NewTestServer()
			deps := server.deps
			deps.AuthService = newMiddlewareAuthService("test-secret")
			deps.ApprovalWorkflowService = &errApprovalWorkflowAPI{err: tc.err}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+adminTok)
			rec := httptest.NewRecorder()
			NewRouter(deps).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), `"error":"`+tc.wantCode+`"`) || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s = %d %s (cc=%q), want %d %s", tc.name, rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"), tc.wantStatus, tc.wantCode)
			}
		}
	})

	t.Run("scheduled exec error mapping reuses existing closed codes", func(t *testing.T) {
		for _, tc := range []struct {
			err        error
			wantStatus int
			wantCode   string
		}{
			{service.ErrGovernanceWindowNotFound, http.StatusNotFound, "governance_window_not_found"},
			{service.ErrGovernanceWindowAlreadyCancelled, http.StatusConflict, "governance_window_already_cancelled"},
			{service.ErrSQLExecStepUpRequired, http.StatusForbidden, "sql_exec_step_up_required"},
		} {
			server := NewTestServer()
			deps := server.deps
			deps.AuthService = newMiddlewareAuthService("test-secret")
			deps.SQLExecService = &errSQLExecAPI{err: tc.err}
			req := httptest.NewRequest(http.MethodPost, "/changes/1/execution/schedule", strings.NewReader(`{"scheduledExecuteAt":"2026-12-26T00:00:00Z","expectedPlanSha256":"`+strings.Repeat("a", 64)+`"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+editorTok)
			rec := httptest.NewRecorder()
			NewRouter(deps).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), `"error":"`+tc.wantCode+`"`) || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("schedule err %v = %d %s, want %d %s", tc.err, rec.Code, rec.Body.String(), tc.wantStatus, tc.wantCode)
			}
		}
	})
}
