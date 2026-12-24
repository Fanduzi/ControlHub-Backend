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

type spyForensicsAPI struct {
	getResp     model.IncidentForensicsResponse
	getErr      error
	captureResp model.IncidentForensicsCaptureResponse
	captureErr  error
	gotSnapID   *uint64
	gotActorNil bool
}

func (s *spyForensicsAPI) GetIncidentForensics(_ context.Context, actor *service.AuthenticatedUser, _ uint64, snapshotID *uint64) (model.IncidentForensicsResponse, error) {
	s.gotActorNil = actor == nil
	s.gotSnapID = snapshotID
	return s.getResp, s.getErr
}

func (s *spyForensicsAPI) CaptureManual(_ context.Context, _ service.AuthenticatedUser, _ uint64) (model.IncidentForensicsCaptureResponse, error) {
	return s.captureResp, s.captureErr
}

type spyWorkloadDBDiagAPI struct {
	stubDBDiagnosticsBoundaryAPI
	resp        model.DBWorkloadAttributionResponse
	err         error
	gotQuery    model.DBWorkloadQuery
	gotActorNil bool
}

func (s *spyWorkloadDBDiagAPI) GetWorkloadAttribution(_ context.Context, actor *service.AuthenticatedUser, _ uint64, query model.DBWorkloadQuery) (model.DBWorkloadAttributionResponse, error) {
	s.gotActorNil = actor == nil
	s.gotQuery = query
	return s.resp, s.err
}

func TestForensicsAndWorkloadHandlers_AuthValidationStatusCodesAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	personal := &scopeMatrixMachineService{granted: model.MachineScopeOpsRead, personalOwnerID: 7}
	budget := &stubPersonalSREBudget{}
	deps.MachineCredentialService = personal
	deps.PersonalQueryBudget = budget

	forensicsSpy := &spyForensicsAPI{}
	workloadSpy := &spyWorkloadDBDiagAPI{}
	deps.IncidentForensicsService = forensicsSpy
	deps.DBDiagnosticsService = workloadSpy
	router := NewRouter(deps)

	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	t.Run("GET /databases/{id}/workload parses params and sets Cache-Control no-store", func(t *testing.T) {
		workloadSpy.resp = model.DBWorkloadAttributionResponse{
			ResourceID: 42, ResourceName: "Shop Demo MySQL", Engine: "mysql", TargetGeneration: 1,
			Window: "custom", From: now.Add(-2 * time.Hour), To: now, Op: "write", Metric: "latency_ms",
			CapabilityStatus: model.DBWorkloadCapAvailable,
		}
		req := httptest.NewRequest(http.MethodGet, "/databases/42/workload?window=custom&from=2026-12-23T23:00:00Z&to=2026-12-24T01:00:00Z&op=write&metric=latency_ms&table=shop_demo.orders&limit=5&refresh=true", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
		}
		if workloadSpy.gotQuery.Window != "custom" || workloadSpy.gotQuery.Op != "write" || workloadSpy.gotQuery.Metric != "latency_ms" ||
			workloadSpy.gotQuery.Table != "shop_demo.orders" || workloadSpy.gotQuery.Limit != 5 || !workloadSpy.gotQuery.Refresh || workloadSpy.gotActorNil {
			t.Fatalf("unexpected parsed query: %+v actorNil=%v", workloadSpy.gotQuery, workloadSpy.gotActorNil)
		}
	})

	t.Run("GET /databases/{id}/workload rejects unknown query params and invalid limit", func(t *testing.T) {
		for _, path := range []string{
			"/databases/42/workload?bogus=1",
			"/databases/42/workload?limit=51",
			"/databases/42/workload?from=not-a-time",
			"/databases/42/workload?refresh=maybe",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+editorToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("%s => %d %s, want 400 validation_failed", path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("GET /databases/{id}/workload maps MFA and drift errors cleanly", func(t *testing.T) {
		workloadSpy.err = service.ErrMFAEnrollmentRequired
		req := httptest.NewRequest(http.MethodGet, "/databases/42/workload", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"mfa_enrollment_required"`) {
			t.Fatalf("mfa error => %d %s, want 403 mfa_enrollment_required", rec.Code, rec.Body.String())
		}

		workloadSpy.err = service.ErrDBDiagTargetDrift
		rec2 := httptest.NewRecorder()
		router.ServeHTTP(rec2, req)
		if rec2.Code != http.StatusConflict || !strings.Contains(rec2.Body.String(), `"error":"db_diag_target_drift"`) {
			t.Fatalf("drift error => %d %s, want 409 db_diag_target_drift", rec2.Code, rec2.Body.String())
		}
		workloadSpy.err = nil
	})

	t.Run("GET /incidents/{id}/forensics supports snapshotId and personal ops:read token", func(t *testing.T) {
		forensicsSpy.getResp = model.IncidentForensicsResponse{IncidentID: 12}
		req := httptest.NewRequest(http.MethodGet, "/incidents/12/forensics?snapshotId=101", nil)
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if forensicsSpy.gotSnapID == nil || *forensicsSpy.gotSnapID != 101 || !forensicsSpy.gotActorNil {
			t.Fatalf("expected snapshotId=101 and personal token actor=nil, got snap=%v actorNil=%v", forensicsSpy.gotSnapID, forensicsSpy.gotActorNil)
		}

		forensicsSpy.getErr = service.ErrForensicsSnapshotNotFound
		rec404 := httptest.NewRecorder()
		router.ServeHTTP(rec404, req)
		if rec404.Code != http.StatusNotFound || !strings.Contains(rec404.Body.String(), `"error":"not_found"`) {
			t.Fatalf("foreign snapshotId => %d %s, want 404 not_found", rec404.Code, rec404.Body.String())
		}
		forensicsSpy.getErr = nil
	})

	t.Run("POST /incidents/{id}/forensics/capture returns 201 on fresh capture and 200 on cooldown reuse", func(t *testing.T) {
		forensicsSpy.captureResp = model.IncidentForensicsCaptureResponse{
			Snapshot:             model.IncidentForensicsSnapshot{ID: 201, IncidentID: 12, CaptureStatus: model.ForensicsStatusSucceeded},
			ReusedExisting:       false,
			CooldownRemainingSec: 90,
		}
		req := httptest.NewRequest(http.MethodPost, "/incidents/12/forensics/capture", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+editorToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("fresh capture => %d %s, want 201", rec.Code, rec.Body.String())
		}

		forensicsSpy.captureResp.ReusedExisting = true
		forensicsSpy.captureResp.CooldownRemainingSec = 65
		req2 := httptest.NewRequest(http.MethodPost, "/incidents/12/forensics/capture", nil)
		req2.Header.Set("Authorization", "Bearer "+editorToken)
		rec2 := httptest.NewRecorder()
		router.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("cooldown capture => %d %s, want 200", rec2.Code, rec2.Body.String())
		}
		var body model.IncidentForensicsCaptureResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &body); err != nil || !body.ReusedExisting || body.CooldownRemainingSec != 65 {
			t.Fatalf("unexpected cooldown body: %s (err=%v)", rec2.Body.String(), err)
		}

		// Reject unknown body fields.
		reqBad := httptest.NewRequest(http.MethodPost, "/incidents/12/forensics/capture", strings.NewReader(`{"force":true}`))
		reqBad.Header.Set("Authorization", "Bearer "+editorToken)
		reqBad.Header.Set("Content-Type", "application/json")
		recBad := httptest.NewRecorder()
		router.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest || !strings.Contains(recBad.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("unknown field => %d %s, want 400 validation_failed", recBad.Code, recBad.Body.String())
		}

		// Reject viewer role with 403 forbidden.
		reqViewer := httptest.NewRequest(http.MethodPost, "/incidents/12/forensics/capture", strings.NewReader(`{}`))
		reqViewer.Header.Set("Authorization", "Bearer "+viewerToken)
		reqViewer.Header.Set("Content-Type", "application/json")
		recViewer := httptest.NewRecorder()
		router.ServeHTTP(recViewer, reqViewer)
		if recViewer.Code != http.StatusForbidden || !strings.Contains(recViewer.Body.String(), `"error":"forbidden"`) {
			t.Fatalf("viewer capture => %d %s, want 403 forbidden", recViewer.Code, recViewer.Body.String())
		}
	})
}
