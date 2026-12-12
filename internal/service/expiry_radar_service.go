package service

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ExpirySweepCandidateRef identifies one candidate entity discovered during an
// expiry_radar_sweep run. Eligibility, scope, and bucket classification are
// always re-evaluated from the locked row inside the per-item dispatch TX
// (Astra P1-3).
type ExpirySweepCandidateRef struct {
	ItemKind string
	ItemID   uint64
}

// ExpiryAlertOutcome reports the atomic result of processing one sweep candidate.
type ExpiryAlertOutcome struct {
	StaleSkipped     bool
	AlertDispatched  bool
	AlertDedupeHit   bool
	AlertBucket      string
	IncidentCreated  bool
	IncidentUpgraded bool
}

// ExpiryRadarPageResult carries exact SQL-computed scope-honest summary counts,
// total matching rows, and the globally ordered page slice for GET /ops/expiry-radar.
type ExpiryRadarPageResult struct {
	Summary model.ExpiryRadarSummary
	Items   []model.ExpiryRadarItem
	Total   int
}

// ExpiryRadarRepository is the consumer-owned persistence contract for
// GET /ops/expiry-radar and deduplicated expiry_radar_sweep alerting.
type ExpiryRadarRepository interface {
	ListVisibleExpiryPage(ctx context.Context, actor AuthenticatedUser, q model.ExpiryRadarListQuery, now time.Time) (ExpiryRadarPageResult, error)
	ListSweepCandidateIDs(ctx context.Context, horizonDays int, autoCreateProdTLSIncidents bool, now time.Time) ([]ExpirySweepCandidateRef, error)
	ProcessSweepCandidate(
		ctx context.Context,
		ref ExpirySweepCandidateRef,
		horizonDays int,
		autoCreateProdTLSIncidents bool,
		now time.Time,
	) (ExpiryAlertOutcome, error)
}

// ExpiryRadarService serves the unified scope-isolated expiry radar read API
// and executes deduplicated expiry_radar_sweep evaluations (ADR-6, ADR-7).
type ExpiryRadarService struct {
	repo          ExpiryRadarRepository
	clock         Clock
	onExpiryAlert func(itemKind, bucket string)
}

// NewExpiryRadarService constructs an ExpiryRadarService.
func NewExpiryRadarService(repo ExpiryRadarRepository, clock Clock) *ExpiryRadarService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ExpiryRadarService{repo: repo, clock: clock}
}

// WithMetricsObserver attaches a low-cardinality Prometheus observer fired
// strictly when a new deduplicated expiry alert is committed to outbox.
func (s *ExpiryRadarService) WithMetricsObserver(fn func(itemKind, bucket string)) *ExpiryRadarService {
	if s != nil {
		s.onExpiryAlert = fn
	}
	return s
}

// List returns scope-isolated expiring TLS certificates, machine credentials,
// and approved query access grants with exact summary counts and global urgency
// pagination (never dropping rows behind an early prefix limit).
func (s *ExpiryRadarService) List(ctx context.Context, actor AuthenticatedUser, q model.ExpiryRadarListQuery) (model.ExpiryRadarListResponse, error) {
	if actor.ID == 0 {
		return model.ExpiryRadarListResponse{}, ErrQueryCredentialForbidden
	}
	if q.ItemKind != "" {
		kind, err := model.ValidateExpiryItemKind(q.ItemKind)
		if err != nil {
			return model.ExpiryRadarListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.ItemKind = kind
	}
	if q.Bucket != "" {
		bucket, err := model.ValidateExpiryBucket(q.Bucket)
		if err != nil {
			return model.ExpiryRadarListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Bucket = bucket
	}
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return model.ExpiryRadarListResponse{}, err
	}
	if q.HorizonDays <= 0 {
		q.HorizonDays = model.DefaultExpiryHorizonDays
	}
	if q.HorizonDays > model.MaxExpiryHorizonDays {
		return model.ExpiryRadarListResponse{}, fmt.Errorf("%w: horizonDays must be between 1 and %d", ErrValidationFailed, model.MaxExpiryHorizonDays)
	}
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultExpiryRadarListPageSize
	}
	if q.PageSize > model.MaxExpiryRadarListPageSize {
		q.PageSize = model.MaxExpiryRadarListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	nowUTC := s.clock.Now().UTC().Truncate(time.Microsecond)
	res, err := s.repo.ListVisibleExpiryPage(ctx, actor, q, nowUTC)
	if err != nil {
		return model.ExpiryRadarListResponse{}, err
	}
	items := res.Items
	if items == nil {
		items = []model.ExpiryRadarItem{}
	}
	return model.ExpiryRadarListResponse{
		Summary:  res.Summary,
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, res.Total),
	}, nil
}

// ExpirySweepSummary holds strictly counts-only metadata recorded in
// ops_scheduled_job_runs.summary_json (zero secrets, emails, or hostnames).
type ExpirySweepSummary struct {
	Evaluated         int `json:"evaluated"`
	AlertsDispatched  int `json:"alertsDispatched"`
	AlertsDedupeHits  int `json:"alertsDeduplicated"`
	IncidentsCreated  int `json:"incidentsCreated"`
	IncidentsUpgraded int `json:"incidentsUpgraded"`
	Errors            int `json:"errors"`
}

// RunSweep discovers candidate IDs via keyset pagination, re-locks and
// re-evaluates each candidate inside a short TX, emits deduplicated outbox
// alerts and optional production TLS auto-incidents, and fails the run when any
// persistence error occurs while preserving per-item isolation (ADR-6, ADR-7).
func (s *ExpiryRadarService) RunSweep(ctx context.Context, cfg model.ExpiryRadarSweepJobConfig) (ExpirySweepSummary, error) {
	if cfg.HorizonDays <= 0 || cfg.HorizonDays > model.MaxExpiryHorizonDays {
		cfg.HorizonDays = model.DefaultExpiryHorizonDays
	}
	nowUTC := s.clock.Now().UTC().Truncate(time.Microsecond)
	refs, err := s.repo.ListSweepCandidateIDs(ctx, cfg.HorizonDays, cfg.AutoCreateProdTLSIncidents, nowUTC)
	if err != nil {
		return ExpirySweepSummary{}, err
	}

	var summary ExpirySweepSummary
	for _, ref := range refs {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		summary.Evaluated++
		outcome, err := s.repo.ProcessSweepCandidate(ctx, ref, cfg.HorizonDays, cfg.AutoCreateProdTLSIncidents, nowUTC)
		if err != nil {
			summary.Errors++
			continue
		}
		if outcome.AlertDispatched {
			summary.AlertsDispatched++
			if s.onExpiryAlert != nil && outcome.AlertBucket != "" {
				s.onExpiryAlert(ref.ItemKind, outcome.AlertBucket)
			}
		} else if outcome.AlertDedupeHit {
			summary.AlertsDedupeHits++
		}
		if outcome.IncidentCreated {
			summary.IncidentsCreated++
		}
		if outcome.IncidentUpgraded {
			summary.IncidentsUpgraded++
		}
	}
	if summary.Errors > 0 {
		return summary, fmt.Errorf("expiry radar sweep encountered %d persistence error(s)", summary.Errors)
	}
	return summary, nil
}
