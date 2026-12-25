package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrApprovalWorkflowPolicyNotFound indicates the approval workflow policy does not exist.
	ErrApprovalWorkflowPolicyNotFound = errors.New("approval workflow policy not found")
	// ErrApprovalWorkflowPolicyConflict indicates a duplicate policy name or optimistic version mismatch.
	ErrApprovalWorkflowPolicyConflict = errors.New("approval workflow policy conflict")
)

type authenticatedActorContextKey struct{}
type expectedApprovalStageOrderKey struct{}
type expectedApprovalWorkflowRoundKey struct{}

// WithExpectedApprovalStageOrder attaches an optional caller-supplied
// expectedStageOrder (1..3) to ctx for anti-TOCTOU stage approval/rejection.
func WithExpectedApprovalStageOrder(ctx context.Context, stageOrder int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedApprovalStageOrderKey{}, stageOrder)
}

// ExpectedApprovalStageOrderFromContext returns the optional expectedStageOrder
// attached to ctx, if present and positive.
func ExpectedApprovalStageOrderFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(expectedApprovalStageOrderKey{}).(int)
	return v, ok && v > 0
}

// WithExpectedApprovalWorkflowRound attaches an optional caller-supplied
// expectedWorkflowRound (>= 1) to ctx for anti-TOCTOU round verification.
func WithExpectedApprovalWorkflowRound(ctx context.Context, round int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, expectedApprovalWorkflowRoundKey{}, round)
}

// ExpectedApprovalWorkflowRoundFromContext returns the optional
// expectedWorkflowRound attached to ctx, if present and positive.
func ExpectedApprovalWorkflowRoundFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(expectedApprovalWorkflowRoundKey{}).(int)
	return v, ok && v > 0
}

// WithAuthenticatedActor stores the live authenticated human operator in ctx so
// read projections can compute server-owned per-actor approval eligibility
// (such as ApprovalWorkflowProgress.CanApproveCurrentStage) without changing
// existing method signatures.
func WithAuthenticatedActor(ctx context.Context, actor AuthenticatedUser) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authenticatedActorContextKey{}, actor)
}

// AuthenticatedActorFromContext extracts the live authenticated human operator
// stored by HTTP auth middleware or test harnesses.
func AuthenticatedActorFromContext(ctx context.Context) (AuthenticatedUser, bool) {
	if ctx == nil {
		return AuthenticatedUser{}, false
	}
	actor, ok := ctx.Value(authenticatedActorContextKey{}).(AuthenticatedUser)
	return actor, ok && actor.ID > 0
}

// ApprovalWorkflowRepository persists admin-governed multi-stage approval workflow policies.
type ApprovalWorkflowRepository interface {
	ListApprovalWorkflowPolicies(ctx context.Context, ticketKind string) ([]model.ApprovalWorkflowPolicy, error)
	GetApprovalWorkflowPolicyByID(ctx context.Context, id uint64) (model.ApprovalWorkflowPolicy, error)
	CreateApprovalWorkflowPolicyWithAudit(ctx context.Context, actor AuthenticatedUser, policy model.ApprovalWorkflowPolicy, now time.Time) (model.ApprovalWorkflowPolicy, error)
	UpdateApprovalWorkflowPolicyWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, policy model.ApprovalWorkflowPolicy, expectedVersion *uint64, now time.Time) (model.ApprovalWorkflowPolicy, error)
	DeleteApprovalWorkflowPolicyWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64) error
	ActiveTeamsExist(ctx context.Context, teamIDs []uint64) (bool, error)
}

// ApprovalWorkflowService validates and manages configurable multi-stage
// approval workflow policies.
type ApprovalWorkflowService struct {
	repo  ApprovalWorkflowRepository
	clock Clock
}

// NewApprovalWorkflowService constructs an ApprovalWorkflowService.
func NewApprovalWorkflowService(repo ApprovalWorkflowRepository, clock Clock) *ApprovalWorkflowService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ApprovalWorkflowService{repo: repo, clock: clock}
}

// List returns configured approval workflow policies ordered by priority ASC, id ASC.
func (s *ApprovalWorkflowService) List(ctx context.Context, actor AuthenticatedUser, ticketKind string) (model.ApprovalWorkflowPolicyListResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.ApprovalWorkflowPolicyListResponse{}, ErrQueryCredentialForbidden
	}
	cleanKind := ""
	if strings.TrimSpace(ticketKind) != "" {
		k, err := model.ValidateApprovalTicketKind(ticketKind)
		if err != nil {
			return model.ApprovalWorkflowPolicyListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		cleanKind = k
	}
	items, err := s.repo.ListApprovalWorkflowPolicies(ctx, cleanKind)
	if err != nil {
		return model.ApprovalWorkflowPolicyListResponse{}, err
	}
	if items == nil {
		items = []model.ApprovalWorkflowPolicy{}
	}
	return model.ApprovalWorkflowPolicyListResponse{Items: items}, nil
}

// Create validates and creates a new approval workflow policy.
func (s *ApprovalWorkflowService) Create(ctx context.Context, actor AuthenticatedUser, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.ApprovalWorkflowPolicy{}, ErrQueryCredentialForbidden
	}
	policy, teamIDs, err := normalizeAndValidateApprovalPolicy(req)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	if len(teamIDs) > 0 {
		ok, err := s.repo.ActiveTeamsExist(ctx, teamIDs)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, err
		}
		if !ok {
			return model.ApprovalWorkflowPolicy{}, ErrTeamNotFound
		}
	}
	return s.repo.CreateApprovalWorkflowPolicyWithAudit(ctx, actor, policy, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Update validates and replaces an existing approval workflow policy.
func (s *ApprovalWorkflowService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.ApprovalWorkflowPolicy{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("%w: policy id must be positive", ErrValidationFailed)
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion == 0 {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("%w: expectedVersion must be positive", ErrValidationFailed)
	}
	policy, teamIDs, err := normalizeAndValidateApprovalPolicy(req)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	if len(teamIDs) > 0 {
		ok, err := s.repo.ActiveTeamsExist(ctx, teamIDs)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, err
		}
		if !ok {
			return model.ApprovalWorkflowPolicy{}, ErrTeamNotFound
		}
	}
	return s.repo.UpdateApprovalWorkflowPolicyWithAudit(ctx, actor, id, policy, req.ExpectedVersion, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Delete removes an approval workflow policy while preserving historical step snapshots.
func (s *ApprovalWorkflowService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: policy id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteApprovalWorkflowPolicyWithAudit(ctx, actor, id)
}

func normalizeAndValidateApprovalPolicy(req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, []uint64, error) {
	name, err := model.ValidatePlainTextInput("name", req.Name, 1, model.MaxApprovalWorkflowNameRunes, false)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc := ""
	if strings.TrimSpace(req.Description) != "" {
		desc, err = model.ValidatePlainTextInput("description", req.Description, 1, model.MaxApprovalWorkflowDescRunes, true)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}
	ticketKind, err := model.ValidateApprovalTicketKind(req.TicketKind)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	priority := uint32(model.DefaultApprovalWorkflowPriority)
	if req.Priority != nil {
		if *req.Priority == 0 || *req.Priority > model.MaxApprovalWorkflowPriority {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: priority must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowPriority)
		}
		priority = *req.Priority
	}

	var envTier *string
	if req.EnvironmentTier != nil && strings.TrimSpace(*req.EnvironmentTier) != "" {
		t, err := model.ValidateApprovalEnvironmentTier(*req.EnvironmentTier)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		envTier = &t
	}

	var minRisk *string
	if req.MinRiskLevel != nil && strings.TrimSpace(*req.MinRiskLevel) != "" {
		if ticketKind != model.ApprovalTicketKindChangeRequest {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: minRiskLevel is only allowed for change_request policies", ErrValidationFailed)
		}
		rl, err := model.ValidateChangeRiskLevel(*req.MinRiskLevel)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		minRisk = &rl
	}

	var changeType *string
	if req.ChangeType != nil && strings.TrimSpace(*req.ChangeType) != "" {
		if ticketKind != model.ApprovalTicketKindChangeRequest {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: changeType is only allowed for change_request policies", ErrValidationFailed)
		}
		ct, err := model.ValidateChangeType(*req.ChangeType)
		if err != nil {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		changeType = &ct
	}

	if req.RequireCriticalSQL && ticketKind != model.ApprovalTicketKindChangeRequest {
		return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: requireCriticalSql is only allowed for change_request policies", ErrValidationFailed)
	}
	if req.RequirePII && ticketKind == model.ApprovalTicketKindChangeRequest {
		return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: requirePii is only allowed for data_export and query_access policies", ErrValidationFailed)
	}

	var (
		cleanStages = make([]model.ApprovalWorkflowStageConfig, 0, len(req.Stages))
		teamIDSet   = make(map[uint64]struct{})
		teamIDs     = make([]uint64, 0)
	)
	if req.AutoApprove {
		if len(req.Stages) != 0 {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: autoApprove policies must define 0 stages", ErrValidationFailed)
		}
		if envTier == nil || !model.IsNonProductionEnvironmentTier(envTier) {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: autoApprove is strictly restricted to non-production tiers (staging, development, test)", ErrValidationFailed)
		}
		if req.RequireCriticalSQL || req.RequirePII {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: autoApprove cannot be enabled for critical SQL or PII policies", ErrValidationFailed)
		}
		if minRisk != nil && *minRisk != model.ChangeRiskLow {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: autoApprove change policies must restrict minRiskLevel to low or omitted", ErrValidationFailed)
		}
	} else {
		if len(req.Stages) < 1 || len(req.Stages) > model.MaxApprovalWorkflowStages {
			return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stages must contain between 1 and %d stages when autoApprove is false", ErrValidationFailed, model.MaxApprovalWorkflowStages)
		}
		for i, st := range req.Stages {
			if st.StageOrder != 0 && st.StageOrder != i+1 {
				return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d stageOrder must be %d", ErrValidationFailed, i+1, i+1)
			}
			label, err := model.ValidatePlainTextInput("stages[].label", st.Label, 1, model.MaxApprovalWorkflowNameRunes, false)
			if err != nil {
				return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d: %v", ErrValidationFailed, i+1, err)
			}
			kind, err := model.ValidateApprovalApproverKind(st.ApproverKind)
			if err != nil {
				return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d: %v", ErrValidationFailed, i+1, err)
			}
			var teamID *uint64
			if st.ApproverTeamID != nil {
				if *st.ApproverTeamID == 0 {
					return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d approverTeamId must be positive", ErrValidationFailed, i+1)
				}
				if kind == model.ApprovalApproverKindAdmin {
					return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d approverTeamId must be null when approverKind is admin", ErrValidationFailed, i+1)
				}
				v := *st.ApproverTeamID
				teamID = &v
				if _, dup := teamIDSet[v]; !dup {
					teamIDSet[v] = struct{}{}
					teamIDs = append(teamIDs, v)
				}
			} else if kind == model.ApprovalApproverKindTeamMember {
				return model.ApprovalWorkflowPolicy{}, nil, fmt.Errorf("%w: stage %d approverTeamId is required when approverKind is team_member", ErrValidationFailed, i+1)
			}
			cleanStages = append(cleanStages, model.ApprovalWorkflowStageConfig{
				StageOrder:              i + 1,
				Label:                   label,
				ApproverKind:            kind,
				ApproverTeamID:          teamID,
				AllowAdminFallback:      st.AllowAdminFallback,
				RequireDistinctApprover: st.RequireDistinctApprover,
			})
		}
	}

	return model.ApprovalWorkflowPolicy{
		Name:               name,
		Description:        desc,
		TicketKind:         ticketKind,
		Enabled:            enabled,
		Priority:           priority,
		EnvironmentTier:    envTier,
		MinRiskLevel:       minRisk,
		RequireCriticalSQL: req.RequireCriticalSQL,
		RequirePII:         req.RequirePII,
		ChangeType:         changeType,
		AutoApprove:        req.AutoApprove,
		Stages:             cleanStages,
	}, teamIDs, nil
}
