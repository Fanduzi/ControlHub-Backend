package api

import (
	"bytes"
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

type stubDataExportService struct {
	submitFn   func(context.Context, service.AuthenticatedUser, model.DataExportCreateRequest) (model.DataExportTicket, error)
	listFn     func(context.Context, service.AuthenticatedUser, model.DataExportListQuery) (model.DataExportListResponse, error)
	getFn      func(context.Context, service.AuthenticatedUser, uint64) (model.DataExportTicket, error)
	approveFn  func(context.Context, service.AuthenticatedUser, uint64, model.DataExportApproveRequest) (model.DataExportTicket, error)
	rejectFn   func(context.Context, service.AuthenticatedUser, uint64, model.DataExportDecisionRequest) (model.DataExportTicket, error)
	cancelFn   func(context.Context, service.AuthenticatedUser, uint64, model.DataExportDecisionRequest) (model.DataExportTicket, error)
	revokeFn   func(context.Context, service.AuthenticatedUser, uint64, model.DataExportDecisionRequest) (model.DataExportTicket, error)
	downloadFn func(context.Context, service.AuthenticatedUser, uint64) (model.DataExportDownloadPayload, error)
}

func (s *stubDataExportService) Submit(ctx context.Context, actor service.AuthenticatedUser, req model.DataExportCreateRequest) (model.DataExportTicket, error) {
	return s.submitFn(ctx, actor, req)
}
func (s *stubDataExportService) List(ctx context.Context, actor service.AuthenticatedUser, q model.DataExportListQuery) (model.DataExportListResponse, error) {
	return s.listFn(ctx, actor, q)
}
func (s *stubDataExportService) GetByID(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportTicket, error) {
	return s.getFn(ctx, actor, id)
}
func (s *stubDataExportService) Approve(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportApproveRequest) (model.DataExportTicket, error) {
	return s.approveFn(ctx, actor, id, req)
}
func (s *stubDataExportService) Reject(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return s.rejectFn(ctx, actor, id, req)
}
func (s *stubDataExportService) Cancel(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return s.cancelFn(ctx, actor, id, req)
}
func (s *stubDataExportService) Revoke(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	return s.revokeFn(ctx, actor, id, req)
}
func (s *stubDataExportService) Download(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error) {
	return s.downloadFn(ctx, actor, id)
}

func TestDataExportHandlers_ValidationAndBinaryDownload(t *testing.T) {
	authSvc := service.NewAuthService(memoryuser.New(
		model.UserCredential{ID: 11, Email: "editor@example.com", RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 12, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		model.UserCredential{ID: 13, Email: "viewer@example.com", RoleName: "viewer", IsActive: true, AuthorizationVersion: 1},
	), "export-test-secret")

	editorTok := mintToken(t, "export-test-secret", 11, "editor", qeTestNow)
	adminTok := mintToken(t, "export-test-secret", 12, "admin", qeTestNow)
	viewerTok := mintToken(t, "export-test-secret", 13, "viewer", qeTestNow)

	zipBody := []byte("PK\x03\x04zip-bytes")
	stub := &stubDataExportService{
		submitFn: func(_ context.Context, actor service.AuthenticatedUser, req model.DataExportCreateRequest) (model.DataExportTicket, error) {
			return model.DataExportTicket{
				ID: 5, TargetResourceID: req.TargetResourceID, Engine: "mysql", DatabaseName: req.DatabaseName,
				Format: req.Format, Status: model.DataExportStatusPendingApproval, RequesterUserID: actor.ID,
				SpecSHA256: strings.Repeat("a", 64), ProjectedColumns: []string{"id"}, MaskedColumns: []string{},
			}, nil
		},
		approveFn: func(_ context.Context, actor service.AuthenticatedUser, _ uint64, _ model.DataExportApproveRequest) (model.DataExportTicket, error) {
			if actor.Role != "admin" {
				return model.DataExportTicket{}, service.ErrQueryCredentialForbidden
			}
			return model.DataExportTicket{}, service.ErrDataExportStepUpRequired
		},
		downloadFn: func(_ context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error) {
			return model.DataExportDownloadPayload{
				Ticket:   model.DataExportTicket{ID: id, RequesterUserID: actor.ID, ArtifactSHA256: strings.Repeat("b", 64)},
				Filename: "controlhub-export-5.zip",
				ZipBytes: zipBody,
			}, nil
		},
	}

	router := NewRouter(Dependencies{
		AuthService:       authSvc,
		DataExportService: stub,
		QueryExecutionAuth: QueryExecutionAuthConfig{
			Clock: func() time.Time { return qeTestNow },
		},
	})

	// Viewer rejected on POST /data-exports with 403.
	req := httptest.NewRequest(http.MethodPost, "/data-exports", strings.NewReader(`{"targetResourceId":1,"databaseName":"app","statement":"SELECT 1","format":"csv","reason":"audit check"}`))
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /data-exports = %d, want 403", rec.Code)
	}

	// Unknown JSON field rejected with 400 validation_failed.
	req = httptest.NewRequest(http.MethodPost, "/data-exports", strings.NewReader(`{"targetResourceId":1,"databaseName":"app","statement":"SELECT 1","format":"csv","reason":"audit check","extra":1}`))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field POST /data-exports = %d, want 400", rec.Code)
	}

	// Editor cannot call admin-only /approve (403).
	req = httptest.NewRequest(http.MethodPost, "/data-exports/5/approve", strings.NewReader(`{"expectedSpecSha256":"`+strings.Repeat("a", 64)+`"}`))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("editor POST /approve = %d, want 403", rec.Code)
	}

	// Admin step-up error maps to 403 data_export_step_up_required.
	req = httptest.NewRequest(http.MethodPost, "/data-exports/5/approve", strings.NewReader(`{"expectedSpecSha256":"`+strings.Repeat("a", 64)+`"}`))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin step-up POST /approve = %d, want 403", rec.Code)
	}
	var errResp struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error != "data_export_step_up_required" {
		t.Fatalf("error code = %q, want data_export_step_up_required", errResp.Error)
	}

	// Download returns application/zip with no-store and SHA-256 header.
	req = httptest.NewRequest(http.MethodGet, "/data-exports/5/download", nil)
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /download = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "application/zip" ||
		rec.Header().Get("Cache-Control") != "no-store" ||
		rec.Header().Get("X-ControlHub-Export-SHA256") != strings.Repeat("b", 64) ||
		!bytes.Equal(rec.Body.Bytes(), zipBody) {
		t.Fatalf("unexpected download response headers=%v body=%q", rec.Header(), rec.Body.String())
	}

	// Missing MFA enrollment maps to 403 mfa_enrollment_required (never mfa_required).
	stub.submitFn = func(_ context.Context, _ service.AuthenticatedUser, _ model.DataExportCreateRequest) (model.DataExportTicket, error) {
		return model.DataExportTicket{}, service.ErrMFAEnrollmentRequired
	}
	req = httptest.NewRequest(http.MethodPost, "/data-exports", strings.NewReader(`{"targetResourceId":1,"databaseName":"app","statement":"SELECT 1","format":"csv","reason":"audit check"}`))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unenrolled MFA POST /data-exports = %d, want 403", rec.Code)
	}
	errResp.Error = ""
	_ = json.NewDecoder(rec.Body).Decode(&errResp)
	if errResp.Error != "mfa_enrollment_required" {
		t.Fatalf("error code = %q, want mfa_enrollment_required", errResp.Error)
	}
}
