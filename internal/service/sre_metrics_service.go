package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// SREMetricsRepository executes strictly live-AccessScope-filtered aggregates
// backing GET /ops/metrics/sre and GET /ops/metrics/sre/trends.
type SREMetricsRepository interface {
	GetSREMetrics(ctx context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SREMetricsResponse, error)
	GetSRETrends(ctx context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SRETrendsResponse, error)
}

// SREMetricsService validates dashboard parameters and delegates scoped
// aggregation to SREMetricsRepository.
type SREMetricsService struct {
	repo  SREMetricsRepository
	clock Clock
}

// NewSREMetricsService constructs a SREMetricsService.
func NewSREMetricsService(repo SREMetricsRepository, clock Clock) *SREMetricsService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SREMetricsService{repo: repo, clock: clock}
}

// GetSummary returns scoped Company SRE Operations Dashboard metrics for the requested window.
func (s *SREMetricsService) GetSummary(ctx context.Context, raw model.SREMetricsQuery) (model.SREMetricsResponse, error) {
	q, from, to, err := s.normalizeQuery(raw)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}
	return s.repo.GetSREMetrics(ctx, q, from, to)
}

// GetTrends returns strictly UTC daily zero-filled trend points for the requested window.
func (s *SREMetricsService) GetTrends(ctx context.Context, raw model.SREMetricsQuery) (model.SRETrendsResponse, error) {
	q, from, to, err := s.normalizeQuery(raw)
	if err != nil {
		return model.SRETrendsResponse{}, err
	}
	resp, err := s.repo.GetSRETrends(ctx, q, from, to)
	if err != nil {
		return model.SRETrendsResponse{}, err
	}
	if resp.Points == nil {
		resp.Points = []model.SRETrendPoint{}
	}
	return resp, nil
}

func (s *SREMetricsService) normalizeQuery(raw model.SREMetricsQuery) (model.SREMetricsQuery, time.Time, time.Time, error) {
	win, days, err := model.ParseSREWindow(raw.Window)
	if err != nil {
		return model.SREMetricsQuery{}, time.Time{}, time.Time{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("teamId", raw.TeamID); err != nil {
		return model.SREMetricsQuery{}, time.Time{}, time.Time{}, err
	}
	if err := validateOptionalPositiveID("environmentId", raw.EnvironmentID); err != nil {
		return model.SREMetricsQuery{}, time.Time{}, time.Time{}, err
	}
	tier := strings.TrimSpace(raw.Tier)
	if tier != "" {
		normalized := model.NormalizeEnvironmentTier(tier)
		if normalized == "" {
			return model.SREMetricsQuery{}, time.Time{}, time.Time{}, fmt.Errorf("%w: tier must be one of production, staging, development, or test", ErrValidationFailed)
		}
		tier = normalized
	}
	to := s.clock.Now().UTC().Truncate(time.Microsecond)
	from := to.Add(-time.Duration(days) * 24 * time.Hour)
	q := model.SREMetricsQuery{
		Window:        win,
		WindowDays:    days,
		TeamID:        raw.TeamID,
		EnvironmentID: raw.EnvironmentID,
		Tier:          tier,
	}
	return q, from, to, nil
}
