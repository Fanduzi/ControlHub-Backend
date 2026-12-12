package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ExpirySweepCandidate is one active expiring entity evaluated during an
// expiry_radar_sweep background run.
type ExpirySweepCandidate struct {
	ItemKind                string
	ItemID                  uint64
	DisplayName             string
	ExpiresAt               time.Time
	ResourceID              *uint64
	EnvironmentID           *uint64
	EnvironmentSlug         string
	EnvironmentTier         string
	OwnerID                 *uint64
	TeamID                  *uint64
	ChainVerified           bool
	ApprovedDurationMinutes int
}

// ExpiryAlertOutcome reports the atomic result of processing one sweep candidate.
type ExpiryAlertOutcome struct {
	AlertDispatched  bool
	IncidentCreated  bool
	IncidentUpgraded bool
}

// ExpiryRadarRepository is the consumer-owned persistence contract for
// GET /ops/expiry-radar and deduplicated expiry_radar_sweep alerting.
type ExpiryRadarRepository interface {
	ListVisibleExpiryItems(ctx context.Context, actor AuthenticatedUser, q model.ExpiryRadarListQuery, now time.Time) ([]model.ExpiryRadarItem, error)
	ListSweepCandidates(ctx context.Context, horizonDays int, now time.Time) ([]ExpirySweepCandidate, error)
	DispatchExpiryAlertAndIncident(
		ctx context.Context,
		cand ExpirySweepCandidate,
		bucket string,
		eventType string,
		shouldAlert bool,
		autoCreateProdTLSIncidents bool,
		now time.Time,
	) (ExpiryAlertOutcome, error)
}

// ExpiryRadarService serves the unified scope-isolated expiry radar read API
// and executes deduplicated expiry_radar_sweep evaluations (ADR-6, ADR-7).
type ExpiryRadarService struct {
	repo  ExpiryRadarRepository
	clock Clock
}

// NewExpiryRadarService constructs an ExpiryRadarService.
func NewExpiryRadarService(repo ExpiryRadarRepository, clock Clock) *ExpiryRadarService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ExpiryRadarService{repo: repo, clock: clock}
}

// List returns scope-isolated expiring TLS certificates, machine credentials,
// and approved query access grants with dynamic countdowns and urgency summary.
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
	allItems, err := s.repo.ListVisibleExpiryItems(ctx, actor, q, nowUTC)
	if err != nil {
		return model.ExpiryRadarListResponse{}, err
	}

	summary := model.ExpiryRadarSummary{}
	filtered := make([]model.ExpiryRadarItem, 0, len(allItems))
	for _, item := range allItems {
		if q.Bucket != "" && item.Bucket != q.Bucket {
			continue
		}
		filtered = append(filtered, item)
		summary.Total++
		switch item.Bucket {
		case model.ExpiryBucketExpired:
			summary.Expired++
		case model.ExpiryBucket1d, model.ExpiryBucket7d:
			summary.Critical++
		case model.ExpiryBucket14d, model.ExpiryBucket30d, model.ExpiryBucketExpiring1h:
			summary.Warning++
		default:
			summary.Healthy++
		}
		switch item.ItemKind {
		case model.ExpiryItemKindTLSCert:
			summary.TLSCerts++
		case model.ExpiryItemKindMachineCredential:
			summary.MachineCredentials++
		case model.ExpiryItemKindQueryAccessGrant:
			summary.QueryAccessGrants++
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		ri := model.ExpiryBucketRank(filtered[i].Bucket)
		rj := model.ExpiryBucketRank(filtered[j].Bucket)
		if ri != rj {
			return ri < rj
		}
		if !filtered[i].ExpiresAt.Equal(filtered[j].ExpiresAt) {
			return filtered[i].ExpiresAt.Before(filtered[j].ExpiresAt)
		}
		if filtered[i].ItemKind != filtered[j].ItemKind {
			return filtered[i].ItemKind < filtered[j].ItemKind
		}
		return filtered[i].ItemID < filtered[j].ItemID
	})

	total := len(filtered)
	start := (page - 1) * pageSize
	if start >= total {
		return model.ExpiryRadarListResponse{
			Summary:  summary,
			Items:    []model.ExpiryRadarItem{},
			PageInfo: model.NewPageInfo(page, pageSize, total),
		}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	return model.ExpiryRadarListResponse{
		Summary:  summary,
		Items:    filtered[start:end],
		PageInfo: model.NewPageInfo(page, pageSize, total),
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

// RunSweep evaluates active expiring TLS certs, machine credentials, and
// approved query access grants, emitting deduplicated outbox alerts and
// optional race-free production TLS expiry incidents (ADR-6, ADR-7).
func (s *ExpiryRadarService) RunSweep(ctx context.Context, cfg model.ExpiryRadarSweepJobConfig) (ExpirySweepSummary, error) {
	if cfg.HorizonDays <= 0 || cfg.HorizonDays > model.MaxExpiryHorizonDays {
		cfg.HorizonDays = model.DefaultExpiryHorizonDays
	}
	nowUTC := s.clock.Now().UTC().Truncate(time.Microsecond)
	candidates, err := s.repo.ListSweepCandidates(ctx, cfg.HorizonDays, nowUTC)
	if err != nil {
		return ExpirySweepSummary{}, err
	}

	var summary ExpirySweepSummary
	summary.Evaluated = len(candidates)

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		bucket, eventType, shouldAlert := model.ClassifyExpiryBucket(
			cand.ItemKind,
			cand.ExpiresAt,
			nowUTC,
			cand.ApprovedDurationMinutes,
		)
		needsProdIncident := cfg.AutoCreateProdTLSIncidents &&
			cand.ItemKind == model.ExpiryItemKindTLSCert &&
			cand.EnvironmentTier == model.EnvironmentTierProduction &&
			(bucket == model.ExpiryBucketExpired ||
				bucket == model.ExpiryBucket1d ||
				bucket == model.ExpiryBucket7d ||
				!cand.ChainVerified)

		if !shouldAlert && !needsProdIncident {
			continue
		}

		outcome, err := s.repo.DispatchExpiryAlertAndIncident(
			ctx, cand, bucket, eventType, shouldAlert, needsProdIncident, nowUTC,
		)
		if err != nil {
			summary.Errors++
			continue
		}
		if shouldAlert {
			if outcome.AlertDispatched {
				summary.AlertsDispatched++
			} else {
				summary.AlertsDedupeHits++
			}
		}
		if outcome.IncidentCreated {
			summary.IncidentsCreated++
		}
		if outcome.IncidentUpgraded {
			summary.IncidentsUpgraded++
		}
	}
	return summary, nil
}
