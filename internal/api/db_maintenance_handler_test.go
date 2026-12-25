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
)

type fakeDBMaintenanceHandlerSvc struct {
	lockResp   model.DBClusterMaintenanceLockResponse
	lockErr    error
	estResp    model.DBArchiveEstimateResponse
	estErr     error
	orphanResp model.DBGhostOrphanScanResponse
	orphanErr  error
	gotCool    int
}

func (f *fakeDBMaintenanceHandlerSvc) GetMaintenanceLockStatus(context.Context, uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return f.lockResp, f.lockErr
}
func (f *fakeDBMaintenanceHandlerSvc) EstimateArchive(context.Context, service.AuthenticatedUser, uint64, model.DBArchiveEstimateRequest) (model.DBArchiveEstimateResponse, error) {
	return f.estResp, f.estErr
}
func (f *fakeDBMaintenanceHandlerSvc) ScanGhostOrphans(_ context.Context, _ service.AuthenticatedUser, _ uint64, cooldownHours int) (model.DBGhostOrphanScanResponse, error) {
	f.gotCool = cooldownHours
	return f.orphanResp, f.orphanErr
}

func TestDBMaintenanceHandlers_ValidationErrorsAndNoStore(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	svc := &fakeDBMaintenanceHandlerSvc{
		lockResp: model.DBClusterMaintenanceLockResponse{
			ResourceID:        22,
			ClusterLockKey:    "cluster:10",
			ClusterKeySource:  model.ClusterKeySourceDatabaseCluster,
			MemberResourceIDs: []uint64{22, 23},
			Locked:            false,
		},
		estResp: model.DBArchiveEstimateResponse{
			ResourceID: 22, Engine: model.DBDiagEngineMySQL, DatabaseName: "shop_demo", TableName: "orders",
			ArchiveAction: model.ArchiveActionPurge, Safe: true,
		},
		orphanResp: model.DBGhostOrphanScanResponse{
			ResourceID: 22, Engine: model.DBDiagEngineMySQL, ClusterLockKey: "cluster:10",
			MinCooldownHours: 48, ScannedAt: now,
		},
	}

	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.DBMaintenanceService = svc
	router := NewRouter(server.deps)

	editorTok := mintToken(t, "test-secret", 7, "editor", now)
	viewerTok := mintToken(t, "test-secret", 43, "viewer", now)

	// 1. GET /databases/22/maintenance-lock rejects unsupported query parameters.
	req := httptest.NewRequest(http.MethodGet, "/databases/22/maintenance-lock?extra=1", nil)
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("extra query param = %d %s, want 400 validation_failed", rec.Code, rec.Body.String())
	}

	// 2. GET /databases/22/maintenance-lock succeeds with Cache-Control: no-store and explicit lock:null.
	req = httptest.NewRequest(http.MethodGet, "/databases/22/maintenance-lock", nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"lock":null`) {
		t.Fatalf("maintenance-lock = %d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// 3. GET /databases/22/maintenance/ghost-orphans rejects cooldownHours < 24 or > 720.
	for _, q := range []string{"cooldownHours=12", "cooldownHours=721", "cooldownHours=abc", "unknown=1"} {
		req = httptest.NewRequest(http.MethodGet, "/databases/22/maintenance/ghost-orphans?"+q, nil)
		req.Header.Set("Authorization", "Bearer "+editorTok)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("ghost-orphans ?%s = %d %s, want 400 validation_failed", q, rec.Code, rec.Body.String())
		}
	}

	// 4. Valid cooldownHours=48 forwarded cleanly.
	req = httptest.NewRequest(http.MethodGet, "/databases/22/maintenance/ghost-orphans?cooldownHours=48", nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || svc.gotCool != 48 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ghost-orphans valid = %d cool=%d cc=%q body=%s", rec.Code, svc.gotCool, rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// 5. Viewer is blocked (403 forbidden) on POST /databases/22/maintenance/archive-estimate.
	body := `{"execCredentialId":1,"databaseName":"shop_demo","tableName":"orders","wherePredicate":"created_at < '2025-01-01'","archiveAction":"purge"}`
	req = httptest.NewRequest(http.MethodPost, "/databases/22/maintenance/archive-estimate", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"forbidden"`) {
		t.Fatalf("viewer archive-estimate = %d %s, want 403 forbidden", rec.Code, rec.Body.String())
	}

	// 6. Controlled error code mapping verification.
	errCases := []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{service.ErrDBDiagTargetDrift, http.StatusConflict, "db_diag_target_drift"},
		{service.ErrDBDiagTargetUnsupported, http.StatusBadRequest, "db_diag_target_unsupported"},
		{service.ErrDBExecCredentialNotFound, http.StatusNotFound, "db_exec_credential_not_found"},
		{service.ErrSQLExecPlanMismatch, http.StatusConflict, "sql_exec_plan_mismatch"},
		{service.ErrSQLExecPlanRejected, http.StatusUnprocessableEntity, "sql_exec_plan_rejected"},
		{service.ErrSQLExecTargetBusy, http.StatusConflict, "sql_exec_target_busy"},
	}
	for _, tc := range errCases {
		svc.estErr = tc.err
		req = httptest.NewRequest(http.MethodPost, "/databases/22/maintenance/archive-estimate", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+editorTok)
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var er struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &er)
		if rec.Code != tc.wantStatus || er.Error != tc.wantCode {
			t.Fatalf("err %v -> status=%d code=%q, want %d %q", tc.err, rec.Code, er.Error, tc.wantStatus, tc.wantCode)
		}
	}
}
