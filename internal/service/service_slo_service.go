package service

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ServiceSLORepository is the consumer-owned persistence contract for Service
// SLOs and live SLI/error-budget evaluation (ADR-4, ADR-5).
type ServiceSLORepository interface {
	ListServiceSLOs(ctx context.Context, q model.ServiceSLOListQuery, now time.Time) ([]model.ServiceSLOWithEvaluation, int, error)
	GetServiceSLOByID(ctx context.Context, id uint64, now time.Time) (model.ServiceSLOWithEvaluation, error)
	CreateServiceSLOWithAudit(ctx context.Context, actorUserID uint64, req model.ServiceSLOCreateRequest, now time.Time) (model.ServiceSLOWithEvaluation, error)
	UpdateServiceSLOWithAudit(ctx context.Context, actorUserID, id uint64, req model.ServiceSLOPatchRequest, now time.Time) (model.ServiceSLOWithEvaluation, error)
	DeleteServiceSLOWithAudit(ctx context.Context, actorUserID, id uint64, now time.Time) error
}

// ServiceSLOService validates SLO bounds, enforces human-only mutations, and
// delegates live SLI/error-budget evaluation to ServiceSLORepository.
type ServiceSLOService struct {
	repo  ServiceSLORepository
	clock Clock
}

// NewServiceSLOService constructs a ServiceSLOService.
func NewServiceSLOService(repo ServiceSLORepository, clock Clock) *ServiceSLOService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ServiceSLOService{repo: repo, clock: clock}
}

// List returns paginated in-scope service SLOs with live evaluations.
func (s *ServiceSLOService) List(ctx context.Context, q model.ServiceSLOListQuery) (model.ServiceSLOListResponse, error) {
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultSLOListPageSize
	}
	if q.PageSize > model.MaxSLOListPageSize {
		q.PageSize = model.MaxSLOListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if err := validateOptionalPositiveID("resourceId", q.ResourceID); err != nil {
		return model.ServiceSLOListResponse{}, err
	}
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return model.ServiceSLOListResponse{}, err
	}
	if q.SLIKind != "" {
		kind, err := model.ValidateSLIKind(q.SLIKind)
		if err != nil {
			return model.ServiceSLOListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.SLIKind = kind
	}

	items, total, err := s.repo.ListServiceSLOs(ctx, q, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.ServiceSLOListResponse{}, err
	}
	if items == nil {
		items = []model.ServiceSLOWithEvaluation{}
	}
	return model.ServiceSLOListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Get returns one in-scope Service SLO with live evaluation (404 out-of-scope).
func (s *ServiceSLOService) Get(ctx context.Context, id uint64) (model.ServiceSLOWithEvaluation, error) {
	if id == 0 {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: slo id must be positive", ErrValidationFailed)
	}
	return s.repo.GetServiceSLOByID(ctx, id, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Create validates bounds and persists a new Service SLO bound to an active service CI.
func (s *ServiceSLOService) Create(ctx context.Context, actor AuthenticatedUser, req model.ServiceSLOCreateRequest) (model.ServiceSLOWithEvaluation, error) {
	if IsPersonalMachineContext(ctx) {
		return model.ServiceSLOWithEvaluation{}, ErrMachineScopeDenied
	}
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ServiceSLOWithEvaluation{}, ErrQueryCredentialForbidden
	}
	if req.ResourceID == 0 {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: resourceId must be a positive integer", ErrValidationFailed)
	}
	name, err := model.ValidateGovernanceText("name", req.Name, 1, model.MaxSLONameRunes, false)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateGovernanceText("description", req.Description, 0, model.MaxSLODescriptionRunes, true)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	kind, err := model.ValidateSLIKind(req.SLIKind)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := model.ValidateSLOWindowDays(req.WindowDays); err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	targetVal, err := model.ValidateSLOTargetValue(kind, req.TargetValue)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	sevFilter, err := model.ValidateSLOSeverityFilter(kind, req.SeverityFilter)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	fast := model.DefaultSLOFastBurnRate
	if req.BurnRateFastThreshold != nil {
		fast = *req.BurnRateFastThreshold
	}
	slow := model.DefaultSLOSlowBurnRate
	if req.BurnRateSlowThreshold != nil {
		slow = *req.BurnRateSlowThreshold
	}
	fast, slow, err = model.ValidateSLOBurnThresholds(fast, slow)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	req.Name = name
	req.Description = desc
	req.SLIKind = kind
	req.TargetValue = targetVal
	req.SeverityFilter = sevFilter
	req.BurnRateFastThreshold = &fast
	req.BurnRateSlowThreshold = &slow
	return s.repo.CreateServiceSLOWithAudit(ctx, actor.ID, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Update validates partial updates and modifies an existing in-scope Service SLO.
func (s *ServiceSLOService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ServiceSLOPatchRequest) (model.ServiceSLOWithEvaluation, error) {
	if IsPersonalMachineContext(ctx) {
		return model.ServiceSLOWithEvaluation{}, ErrMachineScopeDenied
	}
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ServiceSLOWithEvaluation{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: slo id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.Description == nil && req.TargetValue == nil &&
		req.SeverityFilter == nil && req.BurnRateFastThreshold == nil &&
		req.BurnRateSlowThreshold == nil && req.IsActive == nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if req.Name != nil {
		v, err := model.ValidateGovernanceText("name", *req.Name, 1, model.MaxSLONameRunes, false)
		if err != nil {
			return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &v
	}
	if req.Description != nil {
		v, err := model.ValidateGovernanceText("description", *req.Description, 0, model.MaxSLODescriptionRunes, true)
		if err != nil {
			return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &v
	}
	return s.repo.UpdateServiceSLOWithAudit(ctx, actor.ID, id, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Delete removes an existing in-scope Service SLO with atomic audit.
func (s *ServiceSLOService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if IsPersonalMachineContext(ctx) {
		return ErrMachineScopeDenied
	}
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: slo id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteServiceSLOWithAudit(ctx, actor.ID, id, s.clock.Now().UTC().Truncate(time.Microsecond))
}
