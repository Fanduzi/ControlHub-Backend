package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type stubDBHealthDigestAPI struct {
	summary      model.DBHealthDigestSummary
	err          error
	lastActor    service.AuthenticatedUser
	lastLookback int
}

func (s *stubDBHealthDigestAPI) Preview(_ context.Context, actor service.AuthenticatedUser, lookbackHours int) (model.DBHealthDigestSummary, error) {
	s.lastActor = actor
	s.lastLookback = lookbackHours
	if s.err != nil {
		return model.DBHealthDigestSummary{}, s.err
	}
	return s.summary, nil
}

func TestHandlePreviewDBHealthDigest(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC)
	svc := &stubDBHealthDigestAPI{
		summary: model.DBHealthDigestSummary{
			GeneratedAt:   now,
			LookbackHours: 48,
			FleetHealth: model.DBHealthDigestFleetHealth{
				TotalTargets: 3,
				HealthyCount: 2,
				WarningCount: 1,
			},
			OpenIncidentsCount: 1,
			PendingApprovals: model.DBHealthDigestPendingApprovals{
				PendingChanges:             1,
				PendingDataExports:         1,
				PendingQueryAccessRequests: 1,
				PendingDisclosureReveals:   1,
				TotalPending:               3,
			},
			MarkdownPreview: "### ControlHub Daily Database Health Digest",
		},
	}

	h := handlePreviewDBHealthDigest(svc)

	// Valid request with lookbackHours=48.
	req := httptest.NewRequest(http.MethodGet, "/ops/db-health-digest/preview?lookbackHours=48", nil)
	req = req.WithContext(withAuthenticatedUserContext(req.Context(), &service.AuthenticatedUser{ID: 7, Role: "viewer"}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	if svc.lastLookback != 48 || svc.lastActor.ID != 7 {
		t.Fatalf("unexpected forwarded args: lookback=%d actor=%+v", svc.lastLookback, svc.lastActor)
	}
	var resp model.DBHealthDigestSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.FleetHealth.TotalTargets != 3 || resp.TopDegradedTargets == nil || resp.TopSlowQueries == nil {
		t.Fatalf("unexpected response body: %+v", resp)
	}

	// Invalid query parameters rejected strictly with 400 validation_failed.
	badQueries := []string{
		"/ops/db-health-digest/preview?lookbackHours=0",
		"/ops/db-health-digest/preview?lookbackHours=169",
		"/ops/db-health-digest/preview?lookbackHours=abc",
		"/ops/db-health-digest/preview?lookbackHours=24&lookbackHours=48",
		"/ops/db-health-digest/preview?extra=1",
	}
	for _, target := range badQueries {
		badReq := httptest.NewRequest(http.MethodGet, target, nil)
		badReq = badReq.WithContext(withAuthenticatedUserContext(badReq.Context(), &service.AuthenticatedUser{ID: 7, Role: "viewer"}))
		badRec := httptest.NewRecorder()
		h.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d %s, want 400", target, badRec.Code, badRec.Body.String())
		}
	}
}
