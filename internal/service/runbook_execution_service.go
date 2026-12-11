package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ClaimedRunbookExecution bundles the committed Phase 1 execution state,
// immutable runbook version, and pinned target record passed to RunbookExecutor
// outside any database transaction ([W1-P0-9]).
type ClaimedRunbookExecution struct {
	Execution      model.RunbookExecution
	RunbookVersion model.RunbookVersion
	Target         *model.RunbookTargetRecord
}

// RunbookExecutionRepository persists approval-pinned runbook executions and
// implements two-phase short-tx claim/finalize dispatch.
type RunbookExecutionRepository interface {
	ListRunbookExecutions(ctx context.Context, q model.RunbookExecutionListQuery) ([]model.RunbookExecution, int, error)
	GetRunbookExecutionByID(ctx context.Context, id uint64) (*model.RunbookExecution, error)
	CreateRunbookExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, runbookID uint64, req model.RunbookExecutionCreateRequest, now time.Time) (model.RunbookExecution, error)
	ApproveRunbookExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, ttl time.Duration, now time.Time) (model.RunbookExecution, error)
	RejectRunbookExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, reason string, now time.Time) (model.RunbookExecution, error)
	CancelRunbookExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, now time.Time) (model.RunbookExecution, error)
	ClaimExecutionForDispatch(ctx context.Context, actor AuthenticatedUser, id uint64, req model.RunbookExecutionExecuteRequest) (*ClaimedRunbookExecution, error)
	FinalizeExecutionDispatch(ctx context.Context, actorUserID, execID uint64, finalStatus string, httpStatus *int, outputSummary, errorCode string) (model.RunbookExecution, error)
}

// RunbookExecutionService orchestrates approval-pinned execution creation,
// two-person approval, and two-phase non-transactional HTTP dispatch.
type RunbookExecutionService struct {
	repo        RunbookExecutionRepository
	runbooks    RunbookRepository
	executor    *RunbookExecutor
	clock       Clock
	onExecution func(status string)
}

// NewRunbookExecutionService constructs a RunbookExecutionService.
func NewRunbookExecutionService(
	repo RunbookExecutionRepository,
	runbooks RunbookRepository,
	executor *RunbookExecutor,
	clock Clock,
) *RunbookExecutionService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &RunbookExecutionService{
		repo:     repo,
		runbooks: runbooks,
		executor: executor,
		clock:    clock,
	}
}

// WithMetricsObserver attaches a low-cardinality metric hook for runbook execution outcomes.
func (s *RunbookExecutionService) WithMetricsObserver(fn func(status string)) *RunbookExecutionService {
	if s != nil {
		s.onExecution = fn
	}
	return s
}

func (s *RunbookExecutionService) recordExecution(status string) {
	if s != nil && s.onExecution != nil {
		s.onExecution(status)
	}
}

func (s *RunbookExecutionService) List(ctx context.Context, q model.RunbookExecutionListQuery) (model.RunbookExecutionListResponse, error) {
	if q.PageSize > model.MaxRunbookListPageSize {
		q.PageSize = model.MaxRunbookListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if err := validateOptionalPositiveID("runbookId", q.RunbookID); err != nil {
		return model.RunbookExecutionListResponse{}, err
	}
	if err := validateOptionalPositiveID("incidentId", q.IncidentID); err != nil {
		return model.RunbookExecutionListResponse{}, err
	}
	if err := validateOptionalPositiveID("changeId", q.ChangeID); err != nil {
		return model.RunbookExecutionListResponse{}, err
	}
	if len(q.Statuses) > 0 {
		clean := make([]string, 0, len(q.Statuses))
		for _, raw := range q.Statuses {
			st, err := model.ValidateRunbookExecutionStatus(raw)
			if err != nil {
				return model.RunbookExecutionListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			clean = append(clean, st)
		}
		q.Statuses = model.DedupStrings(clean)
	}
	items, total, err := s.repo.ListRunbookExecutions(ctx, q)
	if err != nil {
		return model.RunbookExecutionListResponse{}, err
	}
	if items == nil {
		items = []model.RunbookExecution{}
	}
	return model.RunbookExecutionListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

func (s *RunbookExecutionService) Get(ctx context.Context, id uint64) (model.RunbookExecution, error) {
	if id == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution id must be positive", ErrValidationFailed)
	}
	exec, err := s.repo.GetRunbookExecutionByID(ctx, id)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	return *exec, nil
}

// Create validates parameters against the published immutable version schema
// and pins (runbook_id, runbook_version, target_id, target_version, params_sha256).
func (s *RunbookExecutionService) Create(ctx context.Context, actor AuthenticatedUser, runbookID uint64, req model.RunbookExecutionCreateRequest) (model.RunbookExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookExecution{}, ErrQueryCredentialForbidden
	}
	if runbookID == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := validateOptionalPositiveID("linkedIncidentId", req.LinkedIncidentID); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := validateOptionalPositiveID("linkedChangeId", req.LinkedChangeID); err != nil {
		return model.RunbookExecution{}, err
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.CreateRunbookExecutionWithAudit(ctx, actor, runbookID, req, now)
}

func (s *RunbookExecutionService) Approve(ctx context.Context, actor AuthenticatedUser, id uint64, req model.RunbookExecutionApproveRequest) (model.RunbookExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookExecution{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution id must be positive", ErrValidationFailed)
	}
	ttl := model.DefaultRunbookApprovalTTL
	if req.ApprovalTTLHours != nil {
		if *req.ApprovalTTLHours < 1 || *req.ApprovalTTLHours > int(model.MaxRunbookApprovalTTL/time.Hour) {
			return model.RunbookExecution{}, fmt.Errorf("%w: approvalTtlHours must be between 1 and %d", ErrValidationFailed, int(model.MaxRunbookApprovalTTL/time.Hour))
		}
		ttl = time.Duration(*req.ApprovalTTLHours) * time.Hour
	}
	return s.repo.ApproveRunbookExecutionWithAudit(ctx, actor, id, ttl, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *RunbookExecutionService) Reject(ctx context.Context, actor AuthenticatedUser, id uint64, req model.RunbookExecutionRejectRequest) (model.RunbookExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookExecution{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxChangeRejectionRunes, false)
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	exec, err := s.repo.RejectRunbookExecutionWithAudit(ctx, actor, id, reason, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordExecution("rejected")
	}
	return exec, err
}

func (s *RunbookExecutionService) Cancel(ctx context.Context, actor AuthenticatedUser, id uint64) (model.RunbookExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookExecution{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution id must be positive", ErrValidationFailed)
	}
	exec, err := s.repo.CancelRunbookExecutionWithAudit(ctx, actor, id, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil {
		s.recordExecution("cancelled")
	}
	return exec, err
}

// Execute runs two-phase short-TX dispatch ([W1-P0-9]):
// Phase 1 TX verifies approval, target version, MFA, and FOR SHARE change freezes
// and commits status='running' + 60s lease BEFORE outbound HTTP.
// Outbound HTTP runs completely outside any DB transaction (<= 15s, zero retries).
// Phase 2 TX records redacted outcome, atomic audit, outbox, and incident link.
func (s *RunbookExecutionService) Execute(ctx context.Context, actor AuthenticatedUser, id uint64, req model.RunbookExecutionExecuteRequest) (model.RunbookExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookExecution{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution id must be positive", ErrValidationFailed)
	}
	if req.FreezeOverride {
		reason, err := model.ValidateGovernanceText("freezeOverrideReason", req.FreezeOverrideReason, model.MinFreezeOverrideReasonRunes, model.MaxFreezeOverrideReasonRunes, false)
		if err != nil {
			return model.RunbookExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.FreezeOverrideReason = reason
	}

	claimed, err := s.repo.ClaimExecutionForDispatch(ctx, actor, id, req)
	if err != nil {
		if errors.Is(err, ErrChangeFreezeActive) || errors.Is(err, ErrChangeFreezeOverrideDenied) {
			s.recordExecution("freeze_blocked")
		}
		return model.RunbookExecution{}, err
	}

	outcome := s.executor.Execute(ctx, claimed)

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	finalized, err := s.repo.FinalizeExecutionDispatch(
		finishCtx,
		actor.ID,
		claimed.Execution.ID,
		outcome.FinalStatus,
		outcome.HTTPStatus,
		outcome.OutputSummary,
		outcome.ErrorCode,
	)
	if err == nil {
		s.recordExecution(finalized.Status)
	}
	return finalized, err
}
