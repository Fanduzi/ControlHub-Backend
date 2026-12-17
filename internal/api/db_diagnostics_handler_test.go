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

type fakeDBDiagErrorAPI struct {
	stubDBDiagnosticsBoundaryAPI
	err        error
	lastCreate model.DBDiagTargetCreateRequest
	lastUpdate model.DBDiagTargetUpdateRequest
}

func (f *fakeDBDiagErrorAPI) TestCredential(context.Context, service.AuthenticatedUser, uint64) (model.DBDiagCredentialTestResult, error) {
	return model.DBDiagCredentialTestResult{}, f.err
}
func (f *fakeDBDiagErrorAPI) DeleteCredential(context.Context, service.AuthenticatedUser, uint64) error {
	return f.err
}
func (f *fakeDBDiagErrorAPI) CreateTarget(_ context.Context, _ service.AuthenticatedUser, req model.DBDiagTargetCreateRequest) (model.DBDiagTarget, error) {
	f.lastCreate = req
	if req.ThresholdsSet {
		if req.Thresholds == nil {
			return model.DBDiagTarget{}, service.ErrValidationFailed
		}
		if _, err := req.Thresholds.ToThresholds(); err != nil {
			return model.DBDiagTarget{}, service.ErrValidationFailed
		}
	}
	return model.DBDiagTarget{}, f.err
}
func (f *fakeDBDiagErrorAPI) UpdateTarget(_ context.Context, _ service.AuthenticatedUser, _ uint64, req model.DBDiagTargetUpdateRequest) (model.DBDiagTarget, error) {
	f.lastUpdate = req
	if req.ThresholdsSet {
		if req.Thresholds == nil {
			return model.DBDiagTarget{}, service.ErrValidationFailed
		}
		if _, err := req.Thresholds.ToThresholds(); err != nil {
			return model.DBDiagTarget{}, service.ErrValidationFailed
		}
	}
	return model.DBDiagTarget{}, f.err
}
func (f *fakeDBDiagErrorAPI) GetOverview(context.Context, service.AuthenticatedUser, uint64) (model.DBDiagOverviewResponse, error) {
	return model.DBDiagOverviewResponse{}, f.err
}
func (f *fakeDBDiagErrorAPI) GetSlowQueriesTop(context.Context, service.AuthenticatedUser, uint64, string, string, int, bool) (model.DBSlowQueryTopResponse, error) {
	return model.DBSlowQueryTopResponse{}, f.err
}
func (f *fakeDBDiagErrorAPI) GetSlowQueriesTrends(context.Context, service.AuthenticatedUser, uint64, int, string, string) (model.DBSlowQueryTrendsResponse, error) {
	return model.DBSlowQueryTrendsResponse{}, f.err
}
func (f *fakeDBDiagErrorAPI) CreateSlowQueryIndexDraft(context.Context, service.AuthenticatedUser, uint64, model.DBSlowQueryDraftIndexRequest) (model.DBSlowQueryDraftIndexResponse, error) {
	return model.DBSlowQueryDraftIndexResponse{}, f.err
}
func (f *fakeDBDiagErrorAPI) GetPGMaintenanceAdvisor(context.Context, service.AuthenticatedUser, uint64) (model.PGMaintenanceAdvisorResponse, error) {
	return model.PGMaintenanceAdvisorResponse{}, f.err
}
func (f *fakeDBDiagErrorAPI) ExecuteRemediation(context.Context, service.AuthenticatedUser, uint64, model.DBRemediationCreateRequest) (model.DBRemediationAction, error) {
	return model.DBRemediationAction{}, f.err
}
func (f *fakeDBDiagErrorAPI) ListRemediations(context.Context, service.AuthenticatedUser, uint64, int, int) (model.DBRemediationListResponse, error) {
	return model.DBRemediationListResponse{}, f.err
}

func TestDBDiagnosticsHandlers_ErrorMappingAndStrictDecoding(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	server := NewTestServer()
	errSvc := &fakeDBDiagErrorAPI{}
	server.deps.DBDiagnosticsService = errSvc
	server.deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	router := NewRouter(server.deps)
	token := mintToken(t, "test-secret", 1, "admin", now)

	// Strict JSON decoding rejects unknown fields.
	req := httptest.NewRequest(http.MethodPost, "/admin/db-diagnostic-credentials", strings.NewReader(`{"name":"a","engine":"mysql","credentialKind":"diagnostic_ro","dsn":"u:p@tcp(10.0.0.1:3306)/?tls=true","extraField":1}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unknown field create = %d cc=%q body=%s, want 400 no-store", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// Verify all 9 controlled db_diag_* error codes + MFA 403 + rate-limit 429.
	cases := []struct {
		name     string
		method   string
		path     string
		body     string
		svcErr   error
		wantCode int
		wantErr  string
	}{
		{"cred not found", http.MethodPost, "/admin/db-diagnostic-credentials/1/test", `{}`, service.ErrDBDiagCredentialNotFound, http.StatusNotFound, "db_diag_credential_not_found"},
		{"cred conflict", http.MethodPost, "/admin/db-diagnostic-credentials/1/test", `{}`, service.ErrDBDiagCredentialConflict, http.StatusConflict, "db_diag_credential_conflict"},
		{"cred in use", http.MethodDelete, "/admin/db-diagnostic-credentials/1", "", service.ErrDBDiagCredentialInUse, http.StatusConflict, "db_diag_credential_in_use"},
		{"cred overprivileged", http.MethodPost, "/admin/db-diagnostic-credentials/1/test", `{}`, service.ErrDBDiagCredentialOverprivileged, http.StatusUnprocessableEntity, "db_diag_credential_overprivileged"},
		{"target not found", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrDBDiagTargetNotFound, http.StatusNotFound, "db_diag_target_not_found"},
		{"target conflict", http.MethodPost, "/admin/db-diagnostic-targets", `{"resourceId":22,"engine":"mysql","diagCredentialId":1}`, service.ErrDBDiagTargetConflict, http.StatusConflict, "db_diag_target_conflict"},
		{"target drift", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrDBDiagTargetDrift, http.StatusConflict, "db_diag_target_drift"},
		{"target unsupported", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrDBDiagTargetUnsupported, http.StatusBadRequest, "db_diag_target_unsupported"},
		{"unreachable", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrDBDiagUnreachable, http.StatusBadGateway, "db_diag_unreachable"},
		{"mfa required", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrMFAEnrollmentRequired, http.StatusForbidden, "mfa_enrollment_required"},
		{"rate limited", http.MethodGet, "/databases/22/diagnostics/overview", "", service.ErrQueryRateLimited, http.StatusTooManyRequests, "query_rate_limited"},
		{"rem step up required", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1"}`, service.ErrDBRemediationStepUpRequired, http.StatusForbidden, "db_remediation_step_up_required"},
		{"rem invalid mfa", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1","totpCode":"123456"}`, service.ErrInvalidMFACode, http.StatusUnauthorized, "invalid_mfa_code"},
		{"rem hard terminate disabled", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_terminate_backend","observationHandle":"h","reason":"terminate stuck reporting session","idempotencyKey":"k1"}`, service.ErrDBRemediationActionDisabled, http.StatusForbidden, "db_remediation_action_disabled"},
		{"rem handle invalid", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1"}`, service.ErrDBRemediationHandleInvalid, http.StatusBadRequest, "db_remediation_handle_invalid"},
		{"rem not found", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1"}`, service.ErrDBRemediationNotFound, http.StatusNotFound, "db_remediation_not_found"},
		{"rem session changed", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1"}`, service.ErrDBSessionChanged, http.StatusConflict, "db_session_changed"},
		{"rem forbidden", http.MethodPost, "/databases/22/remediations", `{"actionKind":"pg_cancel_backend","observationHandle":"h","reason":"cancel stuck reporting query","idempotencyKey":"k1"}`, service.ErrDBRemediationForbidden, http.StatusForbidden, "forbidden"},
		{"rem list not found", http.MethodGet, "/databases/22/remediations", "", service.ErrDBDiagTargetNotFound, http.StatusNotFound, "db_diag_target_not_found"},
		{"slow top target drift", http.MethodGet, "/databases/22/slow-queries/top", "", service.ErrDBDiagTargetDrift, http.StatusConflict, "db_diag_target_drift"},
		{"slow trends target not found", http.MethodGet, "/databases/22/slow-queries/trends", "", service.ErrDBDiagTargetNotFound, http.StatusNotFound, "db_diag_target_not_found"},
		{"pg advisor non-pg validation", http.MethodGet, "/databases/22/pg-maintenance-advisor", "", service.ErrValidationFailed, http.StatusBadRequest, "validation_failed"},
		{"pg advisor target not found", http.MethodGet, "/databases/22/pg-maintenance-advisor", "", service.ErrDBDiagTargetNotFound, http.StatusNotFound, "db_diag_target_not_found"},
		{"pg advisor unreachable", http.MethodGet, "/databases/22/pg-maintenance-advisor", "", service.ErrDBDiagUnreachable, http.StatusBadGateway, "db_diag_unreachable"},
		{"pg advisor mfa required", http.MethodGet, "/databases/22/pg-maintenance-advisor", "", service.ErrMFAEnrollmentRequired, http.StatusForbidden, "mfa_enrollment_required"},
		{"pg advisor drift", http.MethodGet, "/databases/22/pg-maintenance-advisor", "", service.ErrDBDiagTargetDrift, http.StatusConflict, "db_diag_target_drift"},
		{"slow draft forbidden viewer", http.MethodPost, "/databases/22/slow-queries/draft-index-change", `{"databaseName":"appdb","sql":"ALTER TABLE orders ADD INDEX idx_s (status)"}`, service.ErrDBRemediationForbidden, http.StatusForbidden, "forbidden"},
		{"slow draft validation failed", http.MethodPost, "/databases/22/slow-queries/draft-index-change", `{"databaseName":"appdb","sql":"DROP TABLE orders"}`, service.ErrValidationFailed, http.StatusBadRequest, "validation_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errSvc.err = tc.svcErr
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+token)
			if tc.body != "" {
				r.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), `"error":"`+tc.wantErr+`"`) {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), tc.wantCode, tc.wantErr)
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("missing Cache-Control: no-store, got %q", w.Header().Get("Cache-Control"))
			}
		})
	}

	// P1-13 HTTP decoding: partial and null thresholds return 400 validation_failed,
	// while complete 10-field object with explicit 0 decodes cleanly.
	errSvc.err = nil
	for _, tc := range []struct {
		name     string
		method   string
		path     string
		body     string
		wantCode int
	}{
		{"create partial thresholds", http.MethodPost, "/admin/db-diagnostic-targets", `{"resourceId":22,"engine":"mysql","diagCredentialId":1,"thresholds":{"lockWaitWarningMs":1000}}`, http.StatusBadRequest},
		{"create null thresholds", http.MethodPost, "/admin/db-diagnostic-targets", `{"resourceId":22,"engine":"mysql","diagCredentialId":1,"thresholds":null}`, http.StatusBadRequest},
		{"update partial thresholds", http.MethodPut, "/admin/db-diagnostic-targets/1", `{"thresholds":{"lockWaitWarningMs":1000}}`, http.StatusBadRequest},
		{"update complete thresholds with zero", http.MethodPut, "/admin/db-diagnostic-targets/1", `{"thresholds":{"lockWaitWarningMs":0,"lockWaitCriticalMs":0,"trxAgeWarningSec":60,"trxAgeCriticalSec":300,"replicationLagWarningMs":5000,"replicationLagCriticalMs":30000,"blockedSessionsWarning":1,"blockedSessionsCritical":5,"deadlockDeltaWarning":1,"deadlockDeltaCritical":10}}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("%s: got %d %s, want %d", tc.name, w.Code, w.Body.String(), tc.wantCode)
			}
		})
	}
}

func TestPGMaintenanceAdvisorHandler_EmptyArraysAndInvalidID(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	server := NewTestServer()
	errSvc := &fakeDBDiagErrorAPI{}
	server.deps.DBDiagnosticsService = errSvc
	server.deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	router := NewRouter(server.deps)
	token := mintToken(t, "test-secret", 1, "admin", now)

	// Invalid IDs return 400 validation_failed.
	for _, path := range []string{"/databases/abc/pg-maintenance-advisor", "/databases/0/pg-maintenance-advisor"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s = %d cc=%q body=%s, want 400 validation_failed no-store", path, rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
		}
	}

	// Nil slices returned by service must serialize as [] (never null).
	req := httptest.NewRequest(http.MethodGet, "/databases/22/pg-maintenance-advisor", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /databases/22/pg-maintenance-advisor = %d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"tables":[]`, `"unusedIndexes":[]`, `"seqScanHotspots":[]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("response missing %s: %s", want, body)
		}
	}
}
