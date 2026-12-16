package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ChangeRequestRepository persists governed change requests and enforces
// transactional approval, spec-hash, MFA, and change-freeze checks.
type ChangeRequestRepository interface {
	ListChangeRequests(ctx context.Context, q model.ChangeRequestListQuery) ([]model.ChangeRequest, int, error)
	GetChangeRequestByID(ctx context.Context, id uint64) (*model.ChangeRequest, error)
	CreateChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, req model.ChangeRequestCreateRequest, now time.Time) (model.ChangeRequest, error)
	PatchChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestPatchRequest, now time.Time) (model.ChangeRequest, error)
	SubmitChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, now time.Time) (model.ChangeRequest, error)
	ApproveChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, ttl time.Duration, req model.ChangeRequestApproveRequest, now time.Time) (model.ChangeRequest, error)
	RejectChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, reason string, now time.Time) (model.ChangeRequest, error)
	StartChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestStartRequest) (model.ChangeRequest, error)
	CompleteChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, outcome, summary string, now time.Time) (model.ChangeRequest, error)
	CancelChangeRequestWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, reason string, now time.Time) (model.ChangeRequest, error)
}

// ChangeRequestService orchestrates governed change lifecycle validation and transitions.
type ChangeRequestService struct {
	repo     ChangeRequestRepository
	clock    Clock
	onChange func(action string)
}

// NewChangeRequestService constructs a ChangeRequestService.
func NewChangeRequestService(repo ChangeRequestRepository, clock Clock) *ChangeRequestService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ChangeRequestService{repo: repo, clock: clock}
}

// WithMetricsObserver attaches a low-cardinality metric hook for change lifecycle actions.
func (s *ChangeRequestService) WithMetricsObserver(fn func(action string)) *ChangeRequestService {
	if s != nil {
		s.onChange = fn
	}
	return s
}

func (s *ChangeRequestService) recordChange(action string) {
	if s != nil && s.onChange != nil {
		s.onChange(action)
	}
}

// List returns paginated change requests visible under the caller's live AccessScope.
func (s *ChangeRequestService) List(ctx context.Context, q model.ChangeRequestListQuery) (model.ChangeRequestListResponse, error) {
	if q.PageSize > model.MaxChangeListPageSize {
		q.PageSize = model.MaxChangeListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if len(q.Statuses) > 0 {
		clean := make([]string, 0, len(q.Statuses))
		for _, raw := range q.Statuses {
			st, err := model.ValidateChangeStatus(raw)
			if err != nil {
				return model.ChangeRequestListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			clean = append(clean, st)
		}
		q.Statuses = model.DedupStrings(clean)
	}
	if len(q.RiskLevels) > 0 {
		clean := make([]string, 0, len(q.RiskLevels))
		for _, raw := range q.RiskLevels {
			rl, err := model.ValidateChangeRiskLevel(raw)
			if err != nil {
				return model.ChangeRequestListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			clean = append(clean, rl)
		}
		q.RiskLevels = model.DedupStrings(clean)
	}
	if len(q.ChangeTypes) > 0 {
		clean := make([]string, 0, len(q.ChangeTypes))
		for _, raw := range q.ChangeTypes {
			ct, err := model.ValidateChangeType(raw)
			if err != nil {
				return model.ChangeRequestListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			clean = append(clean, ct)
		}
		q.ChangeTypes = model.DedupStrings(clean)
	}
	if err := validateOptionalPositiveID("teamId", q.TeamID); err != nil {
		return model.ChangeRequestListResponse{}, err
	}
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return model.ChangeRequestListResponse{}, err
	}
	if err := validateOptionalPositiveID("resourceId", q.ResourceID); err != nil {
		return model.ChangeRequestListResponse{}, err
	}
	if err := validateOptionalPositiveID("incidentId", q.IncidentID); err != nil {
		return model.ChangeRequestListResponse{}, err
	}
	if q.Query != "" {
		cleanQ, err := model.ValidateGovernanceText("q", q.Query, 0, model.MaxChangeSearchQueryLen, false)
		if err != nil {
			return model.ChangeRequestListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Query = cleanQ
	}
	items, total, err := s.repo.ListChangeRequests(ctx, q)
	if err != nil {
		return model.ChangeRequestListResponse{}, err
	}
	if items == nil {
		items = []model.ChangeRequest{}
	}
	return model.ChangeRequestListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Get returns one visible change request or 404 out-of-scope.
func (s *ChangeRequestService) Get(ctx context.Context, id uint64) (model.ChangeRequest, error) {
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	cr, err := s.repo.GetChangeRequestByID(ctx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := RequirePersonalMFAForProductionTier(ctx, cr.EnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}
	return *cr, nil
}

// Create validates and creates a draft change request.
func (s *ChangeRequestService) Create(ctx context.Context, actor AuthenticatedUser, req model.ChangeRequestCreateRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	title, err := model.ValidateGovernanceText("title", req.Title, 1, model.MaxChangeTitleRunes, false)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateGovernanceText("description", req.Description, 1, model.MaxChangeDescriptionRunes, true)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	ct, err := model.ValidateChangeType(req.ChangeType)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	execKind, err := model.ValidateChangeExecutionKind(req.ExecutionKind)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if execKind == model.ChangeExecutionKindManagedSQL &&
		ct != model.ChangeTypeDatabaseDML && ct != model.ChangeTypeDatabaseDDL {
		return model.ChangeRequest{}, fmt.Errorf("%w: executionKind managed_sql is only allowed for database_dml or database_ddl changes", ErrValidationFailed)
	}
	rl, err := model.ValidateChangeRiskLevel(req.RiskLevel)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := validateOptionalPositiveID("linkedIncidentId", req.LinkedIncidentID); err != nil {
		return model.ChangeRequest{}, err
	}
	if req.PlannedStartAt != nil && req.PlannedEndAt != nil && !req.PlannedEndAt.After(*req.PlannedStartAt) {
		return model.ChangeRequest{}, fmt.Errorf("%w: plannedEndAt must be after plannedStartAt", ErrValidationFailed)
	}
	if req.RollbackPlan != nil {
		rp, vErr := model.ValidateGovernanceText("rollbackPlan", *req.RollbackPlan, 0, model.MaxChangeRollbackPlanRunes, true)
		if vErr != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		if rp == "" {
			req.RollbackPlan = nil
		} else {
			req.RollbackPlan = &rp
		}
	}

	req.Title = title
	req.Description = desc
	req.ChangeType = ct
	req.ExecutionKind = execKind
	req.RiskLevel = rl

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.CreateChangeRequestWithAudit(ctx, actor, req, now)
}

// Patch updates fields strictly while the change request is in draft state.
func (s *ChangeRequestService) Patch(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestPatchRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if req.Title == nil && req.Description == nil && req.ChangeType == nil && req.RiskLevel == nil &&
		req.PlannedStartAt == nil && req.PlannedEndAt == nil && req.RollbackPlan == nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if req.Title != nil {
		v, err := model.ValidateGovernanceText("title", *req.Title, 1, model.MaxChangeTitleRunes, false)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Title = &v
	}
	if req.Description != nil {
		v, err := model.ValidateGovernanceText("description", *req.Description, 1, model.MaxChangeDescriptionRunes, true)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &v
	}
	if req.ChangeType != nil {
		v, err := model.ValidateChangeType(*req.ChangeType)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.ChangeType = &v
	}
	if req.RiskLevel != nil {
		v, err := model.ValidateChangeRiskLevel(*req.RiskLevel)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.RiskLevel = &v
	}
	if req.RollbackPlan != nil {
		v, err := model.ValidateGovernanceText("rollbackPlan", *req.RollbackPlan, 0, model.MaxChangeRollbackPlanRunes, true)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.RollbackPlan = &v
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.PatchChangeRequestWithAudit(ctx, actor, id, req, now)
}

// Submit transitions a draft change request to pending_approval.
func (s *ChangeRequestService) Submit(ctx context.Context, actor AuthenticatedUser, id uint64) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	cr, err := s.repo.SubmitChangeRequestWithAudit(ctx, actor, id, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordChange("submitted")
	}
	return cr, err
}

// Approve validates bounded approval TTL and records two-person approval.
func (s *ChangeRequestService) Approve(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestApproveRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	ttl := model.DefaultChangeApprovalTTL
	if req.ApprovalTTLHours != nil {
		if *req.ApprovalTTLHours < 1 || *req.ApprovalTTLHours > int(model.MaxChangeApprovalTTL/time.Hour) {
			return model.ChangeRequest{}, fmt.Errorf("%w: approvalTtlHours must be between 1 and %d", ErrValidationFailed, int(model.MaxChangeApprovalTTL/time.Hour))
		}
		ttl = time.Duration(*req.ApprovalTTLHours) * time.Hour
	}
	if req.CriticalPrecheckID != nil && *req.CriticalPrecheckID == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: criticalPrecheckId must be positive", ErrValidationFailed)
	}
	if req.ExpectedPrecheckID != nil && *req.ExpectedPrecheckID == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: expectedPrecheckId must be positive", ErrValidationFailed)
	}
	if req.ExpectedPlanSHA256 != "" {
		normSHA := strings.ToLower(strings.TrimSpace(req.ExpectedPlanSHA256))
		if !model.IsValidLowerHex64(normSHA) {
			return model.ChangeRequest{}, fmt.Errorf("%w: expectedPlanSha256 must be a 64-character lowercase hex SHA-256 digest", ErrValidationFailed)
		}
		req.ExpectedPlanSHA256 = normSHA
	}
	cr, err := s.repo.ApproveChangeRequestWithAudit(ctx, actor, id, ttl, req, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordChange("approved")
	}
	return cr, err
}

// Reject transitions pending_approval -> rejected.
func (s *ChangeRequestService) Reject(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestRejectRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxChangeRejectionRunes, false)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	cr, err := s.repo.RejectChangeRequestWithAudit(ctx, actor, id, reason, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordChange("rejected")
	}
	return cr, err
}

// Start validates emergency override justification (when requested) and starts execution.
func (s *ChangeRequestService) Start(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestStartRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if req.FreezeOverride {
		reason, err := model.ValidateGovernanceText("freezeOverrideReason", req.FreezeOverrideReason, model.MinFreezeOverrideReasonRunes, model.MaxFreezeOverrideReasonRunes, false)
		if err != nil {
			return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.FreezeOverrideReason = reason
	}
	cr, err := s.repo.StartChangeRequestWithAudit(ctx, actor, id, req)
	if err != nil {
		if errors.Is(err, ErrChangeFreezeActive) || errors.Is(err, ErrChangeFreezeOverrideDenied) {
			s.recordChange("freeze_blocked")
		}
		return model.ChangeRequest{}, err
	}
	s.recordChange("started")
	if cr.FreezeOverride {
		s.recordChange("freeze_overridden")
	}
	return cr, nil
}

// Complete transitions executing -> completed|failed|rolled_back.
func (s *ChangeRequestService) Complete(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestCompleteRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	outcome, err := model.ValidateChangeCompletionOutcome(req.Outcome)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	summary, err := model.ValidateGovernanceText("outcomeSummary", req.OutcomeSummary, 0, model.MaxChangeOutcomeSummaryRunes, true)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	cr, err := s.repo.CompleteChangeRequestWithAudit(ctx, actor, id, outcome, summary, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordChange(outcome)
	}
	return cr, err
}

// Cancel transitions draft|pending_approval|approved -> cancelled.
func (s *ChangeRequestService) Cancel(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ChangeRequestCancelRequest) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxChangeRejectionRunes, false)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.CancelChangeRequestWithAudit(ctx, actor, id, reason, s.clock.Now().UTC().Truncate(time.Microsecond))
}
