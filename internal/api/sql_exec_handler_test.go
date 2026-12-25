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

type errSQLExecCredAPI struct{ err error }

func (e *errSQLExecCredAPI) ListCredentials(context.Context, service.AuthenticatedUser) (model.DBExecCredentialListResponse, error) {
	return model.DBExecCredentialListResponse{}, e.err
}
func (e *errSQLExecCredAPI) ListScopedCredentials(context.Context, service.AuthenticatedUser, *uint64) (model.DBExecCredentialSummaryListResponse, error) {
	return model.DBExecCredentialSummaryListResponse{}, e.err
}
func (e *errSQLExecCredAPI) CreateCredential(context.Context, service.AuthenticatedUser, model.DBExecCredentialCreateRequest) (model.DBExecCredential, error) {
	return model.DBExecCredential{}, e.err
}
func (e *errSQLExecCredAPI) UpdateCredential(context.Context, service.AuthenticatedUser, uint64, model.DBExecCredentialUpdateRequest) (model.DBExecCredential, error) {
	return model.DBExecCredential{}, e.err
}
func (e *errSQLExecCredAPI) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return e.err
}
func (e *errSQLExecCredAPI) TestCredential(context.Context, service.AuthenticatedUser, uint64) (model.DBExecCredentialTestResult, error) {
	return model.DBExecCredentialTestResult{}, e.err
}

type errSQLExecPlanAPI struct{ err error }

func (e *errSQLExecPlanAPI) List(context.Context, uint64, int, int) (model.ChangeSQLExecutionPlanListResponse, error) {
	return model.ChangeSQLExecutionPlanListResponse{}, e.err
}
func (e *errSQLExecPlanAPI) CompileAndAttach(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionPlanCreateRequest) (model.ChangeSQLExecutionPlan, error) {
	return model.ChangeSQLExecutionPlan{}, e.err
}

type errSQLExecAPI struct{ err error }

func (e *errSQLExecAPI) GetExecution(context.Context, uint64) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.err
}
func (e *errSQLExecAPI) AdmitExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.err
}
func (e *errSQLExecAPI) ScheduleExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionScheduleRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, e.err
}
func (e *errSQLExecAPI) CancelScheduledExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionScheduleCancelRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, e.err
}
func (e *errSQLExecAPI) ReconcileExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionReconcileRequest) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.err
}
func (e *errSQLExecAPI) ControlExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.err
}
func (e *errSQLExecAPI) RollbackExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionRollbackRequest) (model.ChangeSQLExecutionRollbackResponse, error) {
	return model.ChangeSQLExecutionRollbackResponse{}, e.err
}
func (e *errSQLExecAPI) ApproveCutover(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionCutoverRequest) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.err
}
func (e *errSQLExecAPI) RequestFlashbackPlan(context.Context, service.AuthenticatedUser, uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	return model.ChangeSQLExecutionFlashbackPlanResponse{}, e.err
}

func TestSQLExecErrorMappingsAndHeaders(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		token      string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"cred conflict", http.MethodPost, "/admin/db-execution-credentials", `{"name":"c","resourceId":1,"engine":"mysql","allowedDatabases":["app"],"allowedModes":["dml_single_tx"],"dsn":"u:p@tcp(10.0.0.1:3306)/app"}`, adminToken, service.ErrDBExecCredentialConflict, http.StatusConflict, "db_exec_credential_conflict"},
		{"cred in use", http.MethodDelete, "/admin/db-execution-credentials/1", "", adminToken, service.ErrDBExecCredentialInUse, http.StatusConflict, "db_exec_credential_in_use"},
		{"cred not found", http.MethodPut, "/admin/db-execution-credentials/9", `{"name":"c2"}`, adminToken, service.ErrDBExecCredentialNotFound, http.StatusNotFound, "db_exec_credential_not_found"},
		{"cred unreachable", http.MethodPost, "/admin/db-execution-credentials/1/test", `{}`, adminToken, service.ErrDBExecCredentialUnreachable, http.StatusBadGateway, "db_exec_credential_unreachable"},
		{"plan rejected", http.MethodPost, "/changes/1/execution-plans", `{"sql":"UPDATE t SET a=1 WHERE id=1","execCredentialId":1,"databaseName":"app"}`, editorToken, service.ErrSQLExecPlanRejected, http.StatusUnprocessableEntity, "sql_exec_plan_rejected"},
		{"plan mismatch", http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"` + strings.Repeat("a", 64) + `"}`, editorToken, service.ErrSQLExecPlanMismatch, http.StatusConflict, "sql_exec_plan_mismatch"},
		{"step up required", http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"` + strings.Repeat("a", 64) + `"}`, editorToken, service.ErrSQLExecStepUpRequired, http.StatusForbidden, "sql_exec_step_up_required"},
		{"target busy", http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"` + strings.Repeat("a", 64) + `"}`, editorToken, service.ErrSQLExecTargetBusy, http.StatusConflict, "sql_exec_target_busy"},
		{"self approval forbidden", http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"` + strings.Repeat("a", 64) + `"}`, adminToken, service.ErrSelfApprovalForbidden, http.StatusForbidden, "self_approval_forbidden"},
		{"resource not found", http.MethodPost, "/changes/1/execution", `{"expectedPlanSha256":"` + strings.Repeat("a", 64) + `"}`, editorToken, service.ErrResourceNotFound, http.StatusNotFound, "resource_not_found"},
		{"exec not found", http.MethodGet, "/changes/1/execution", "", editorToken, service.ErrSQLExecNotFound, http.StatusNotFound, "sql_exec_not_found"},
		{"exec invalid state", http.MethodPost, "/changes/1/execution/reconcile", `{"finalOutcome":"succeeded","note":"Verified committed on primary"}`, adminToken, service.ErrSQLExecInvalidState, http.StatusConflict, "sql_exec_invalid_state"},
		{"ddl algo unsupported", http.MethodPost, "/changes/1/execution-plans", `{"sql":"ALTER TABLE t ADD COLUMN c INT","execCredentialId":1,"databaseName":"app","executionMode":"mysql_instant"}`, editorToken, service.ErrSQLExecDDLAlgorithmUnsupported, http.StatusUnprocessableEntity, "sql_exec_ddl_algorithm_unsupported"},
		{"lag timeout", http.MethodPost, "/changes/1/execution/control", `{"action":"pause"}`, editorToken, service.ErrSQLExecLagTimeout, http.StatusGatewayTimeout, "sql_exec_lag_timeout"},
		{"rollback unavailable", http.MethodPost, "/changes/1/execution/rollback", `{"reason":"Revert failed batch"}`, editorToken, service.ErrSQLExecRollbackUnavailable, http.StatusConflict, "sql_exec_rollback_unavailable"},
		{"control invalid state", http.MethodPost, "/changes/1/execution/control", `{"action":"resume"}`, editorToken, service.ErrSQLExecInvalidState, http.StatusConflict, "sql_exec_invalid_state"},
		{"rollback step up required", http.MethodPost, "/changes/1/execution/rollback", `{"reason":"Revert production update"}`, adminToken, service.ErrSQLExecStepUpRequired, http.StatusForbidden, "sql_exec_step_up_required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := NewTestServer()
			deps := server.deps
			deps.AuthService = newMiddlewareAuthService("test-secret")
			deps.DBExecCredentialService = &errSQLExecCredAPI{err: tc.err}
			deps.SQLExecPlanService = &errSQLExecPlanAPI{err: tc.err}
			deps.SQLExecService = &errSQLExecAPI{err: tc.err}

			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			NewRouter(deps).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"error":"`+tc.wantCode+`"`) {
				t.Fatalf("body = %s, want error code %q", rec.Body.String(), tc.wantCode)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
		})
	}

	// Unknown JSON field rejected strictly on plan compilation.
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.SQLExecPlanService = &stubSQLExecPlanBoundaryAPI{}
	req := httptest.NewRequest(http.MethodPost, "/changes/1/execution-plans", strings.NewReader(`{"sql":"UPDATE t SET a=1 WHERE id=1","execCredentialId":1,"databaseName":"app","extraField":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+editorToken)
	rec := httptest.NewRecorder()
	NewRouter(deps).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("unknown field should return 400 validation_failed, got %d %s", rec.Code, rec.Body.String())
	}
}
