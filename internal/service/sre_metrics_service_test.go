package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeSRERepo struct {
	lastQuery model.SREMetricsQuery
	lastFrom  time.Time
	lastTo    time.Time
}

func (f *fakeSRERepo) GetSREMetrics(_ context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SREMetricsResponse, error) {
	f.lastQuery, f.lastFrom, f.lastTo = q, from, to
	return model.SREMetricsResponse{Window: q.Window, From: from, To: to}, nil
}

func (f *fakeSRERepo) GetSRETrends(_ context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SRETrendsResponse, error) {
	f.lastQuery, f.lastFrom, f.lastTo = q, from, to
	return model.SRETrendsResponse{Window: q.Window, From: from, To: to, Points: model.ZeroFillSRETrendDays(from, to)}, nil
}

type fakeDiscoveryRunRepo struct {
	lastQuery model.DiscoveryRunListQuery
}

func (f *fakeDiscoveryRunRepo) ListDiscoveryRuns(_ context.Context, q model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error) {
	f.lastQuery = q
	return model.DiscoveryRunListResponse{Items: []model.DiscoveryRun{}, PageInfo: model.NewPageInfo(q.Page, q.PageSize, 0)}, nil
}

type fixedSREClock struct{ now time.Time }

func (c fixedSREClock) Now() time.Time { return c.now }

func TestSREMetricsService_ValidationAndWindowBounds(t *testing.T) {
	repo := &fakeSRERepo{}
	anchor := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	svc := NewSREMetricsService(repo, fixedSREClock{now: anchor})

	// Default window -> 30d.
	resp, err := svc.GetSummary(context.Background(), model.SREMetricsQuery{})
	if err != nil {
		t.Fatalf("GetSummary default: %v", err)
	}
	if resp.Window != model.SREWindow30d || !repo.lastTo.Equal(anchor) || !repo.lastFrom.Equal(anchor.Add(-30*24*time.Hour)) {
		t.Fatalf("unexpected default window bounds: win=%q from=%v to=%v", resp.Window, repo.lastFrom, repo.lastTo)
	}

	// Sub-second timestamps truncate to microsecond (matching MySQL DATETIME(6)) with zero 1-second blind spot.
	subSecAnchor := time.Date(2026, 12, 11, 12, 0, 0, 654321999, time.UTC)
	subSecSvc := NewSREMetricsService(repo, fixedSREClock{now: subSecAnchor})
	wantMicro := time.Date(2026, 12, 11, 12, 0, 0, 654321000, time.UTC)
	if _, err := subSecSvc.GetSummary(context.Background(), model.SREMetricsQuery{Window: "7d"}); err != nil {
		t.Fatalf("GetSummary sub-second: %v", err)
	}
	if !repo.lastTo.Equal(wantMicro) {
		t.Fatalf("sub-second to = %s, want %s (microsecond precision)", repo.lastTo.Format(time.RFC3339Nano), wantMicro.Format(time.RFC3339Nano))
	}

	// Reject unsupported windows & tiers & zero IDs.
	if _, err := svc.GetSummary(context.Background(), model.SREMetricsQuery{Window: "14d"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed on window=14d, got %v", err)
	}
	if _, err := svc.GetTrends(context.Background(), model.SREMetricsQuery{Window: "7d", Tier: "invalid"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed on invalid tier, got %v", err)
	}
	zero := uint64(0)
	if _, err := svc.GetSummary(context.Background(), model.SREMetricsQuery{TeamID: &zero}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed on teamId=0, got %v", err)
	}

	// Valid trends request returns UTC zero-filled points.
	trends, err := svc.GetTrends(context.Background(), model.SREMetricsQuery{Window: "7d", Tier: "PRODUCTION"})
	if err != nil {
		t.Fatalf("GetTrends 7d: %v", err)
	}
	if repo.lastQuery.Tier != model.EnvironmentTierProduction || len(trends.Points) != 8 {
		t.Fatalf("unexpected trends response: tier=%q points=%d", repo.lastQuery.Tier, len(trends.Points))
	}
}

func TestDiscoveryRunService_Validation(t *testing.T) {
	repo := &fakeDiscoveryRunRepo{}
	svc := NewDiscoveryRunService(repo)

	if _, err := svc.List(context.Background(), model.DiscoveryRunListQuery{Source: "unknown"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed on unknown source, got %v", err)
	}
	if _, err := svc.List(context.Background(), model.DiscoveryRunListQuery{Status: "running"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("expected ErrValidationFailed on unknown status, got %v", err)
	}
	if _, err := svc.List(context.Background(), model.DiscoveryRunListQuery{Source: "K8S", Status: "PARTIAL", PageSize: 500}); err != nil {
		t.Fatalf("expected valid normalized query, got %v", err)
	}
	if repo.lastQuery.Source != "k8s" || repo.lastQuery.Status != "partial" || repo.lastQuery.PageSize != model.MaxDiscoveryRunsPageSize {
		t.Fatalf("unexpected normalized query: %+v", repo.lastQuery)
	}
}
