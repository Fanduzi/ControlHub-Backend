package service

import (
	"context"
	"errors"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrActorMFAEnrollmentRequired prevents an unenrolled admin from turning on
	// an MFA enforcement policy that would immediately lock them out (HTTP 409).
	ErrActorMFAEnrollmentRequired = errors.New("enroll in two-factor authentication before enabling this policy")
	// ErrMFAEnrollmentRequired indicates the caller must enroll in TOTP MFA
	// before accessing protected routes or production query targets (HTTP 403).
	ErrMFAEnrollmentRequired = errors.New("two-factor authentication enrollment is required by workspace security policy")
	// ErrMFARequiredByPolicy prevents disabling TOTP MFA while an active
	// workspace security policy requires it for the caller (HTTP 409).
	ErrMFARequiredByPolicy = errors.New("two-factor authentication cannot be disabled while required by workspace security policy")
)

type actorMFAStateContextKey struct{}

// ActorMFAState carries the live MFA enrollment and production-access policy
// state resolved in auth middleware so the query execution chokepoint can
// enforce require_mfa_for_production_access uniformly across all 5 engines.
type ActorMFAState struct {
	Enrolled                   bool
	RequireForProductionAccess bool
}

// WithActorMFAState attaches the live MFA state for an operator or personal
// machine credential owner onto ctx.
func WithActorMFAState(ctx context.Context, enrolled, requireForProductionAccess bool) context.Context {
	return context.WithValue(ctx, actorMFAStateContextKey{}, ActorMFAState{
		Enrolled:                   enrolled,
		RequireForProductionAccess: requireForProductionAccess,
	})
}

// ActorMFAStateFromContext retrieves the live MFA state attached by auth
// middleware.
func ActorMFAStateFromContext(ctx context.Context) (ActorMFAState, bool) {
	if ctx == nil {
		return ActorMFAState{}, false
	}
	state, ok := ctx.Value(actorMFAStateContextKey{}).(ActorMFAState)
	return state, ok
}

// requireMFAForProductionTarget enforces require_mfa_for_production_access at
// the query execution chokepoint using the canonical Environment.Tier model.
func requireMFAForProductionTarget(ctx context.Context, target model.QueryTarget) error {
	state, ok := ActorMFAStateFromContext(ctx)
	if !ok || !state.RequireForProductionAccess || state.Enrolled {
		return nil
	}
	if target.IsProductionEnvironment() {
		return ErrMFAEnrollmentRequired
	}
	return nil
}

// RequireMFAForProductionTier enforces require_mfa_for_production_access for
// change governance, change freezes, emergency overrides, and runbook actions.
// Fail-closed: an empty or nil environmentTier (global/all-environments scope)
// is treated as production-impacting and requires MFA enrollment when policy
// enforces production MFA.
func RequireMFAForProductionTier(ctx context.Context, environmentTier *string) error {
	state, ok := ActorMFAStateFromContext(ctx)
	if !ok || !state.RequireForProductionAccess || state.Enrolled {
		return nil
	}
	if environmentTier == nil || *environmentTier == "" || *environmentTier == model.EnvironmentTierProduction {
		return ErrMFAEnrollmentRequired
	}
	return nil
}

// SecurityPolicyRepository persists the singleton security_policies row (id=1)
// and records atomic security_policy.updated audits.
type SecurityPolicyRepository interface {
	GetSecurityPolicy(ctx context.Context) (model.SecurityPolicy, error)
	UpdateSecurityPolicyWithAudit(ctx context.Context, actorUserID uint64, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error)
	IsUserMFAEnrolled(ctx context.Context, userID uint64) (bool, error)
}

// SecurityPolicyService manages the singleton workspace MFA security policy.
type SecurityPolicyService struct {
	repo     SecurityPolicyRepository
	webhooks GovernanceWebhookEmitter
}

// NewSecurityPolicyService constructs a SecurityPolicyService.
func NewSecurityPolicyService(repo SecurityPolicyRepository) *SecurityPolicyService {
	return &SecurityPolicyService{repo: repo}
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher for
// sanitized security_policy.updated notifications (booleans & actor ID only).
func (s *SecurityPolicyService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *SecurityPolicyService {
	if s != nil {
		s.webhooks = emitter
	}
	return s
}

// Get returns the current singleton security policy for administrators.
func (s *SecurityPolicyService) Get(ctx context.Context) (model.SecurityPolicy, error) {
	policy, err := s.repo.GetSecurityPolicy(ctx)
	if err != nil {
		return model.SecurityPolicy{}, err
	}
	policy.AppliesToLocalPasswordLogins = true
	return policy, nil
}

// GetForActor returns the operator-facing security policy and MFA compliance
// summary (allowMFAPending route GET /security-policy/me).
func (s *SecurityPolicyService) GetForActor(ctx context.Context, actor AuthenticatedUser) (model.SecurityPolicyMeResponse, error) {
	policy, err := s.repo.GetSecurityPolicy(ctx)
	if err != nil {
		return model.SecurityPolicyMeResponse{}, err
	}
	enrolled := actor.MFAEnrolled
	if s.repo != nil && actor.ID > 0 {
		if liveEnrolled, err := s.repo.IsUserMFAEnrolled(ctx, actor.ID); err == nil {
			enrolled = liveEnrolled
		}
	}
	return model.SecurityPolicyMeResponse{
		RequireMFAForAdmins:           policy.RequireMFAForAdmins,
		RequireMFAForProductionAccess: policy.RequireMFAForProductionAccess,
		RequireMFAForAllUsers:         policy.RequireMFAForAllUsers,
		AppliesToLocalPasswordLogins:  true,
		MFAEnrolled:                   enrolled,
		MFARequiredForActor:           policy.RequiresMFAForRole(actor.Role),
		ProductionAccessRequiresMFA:   policy.RequireMFAForProductionAccess,
	}, nil
}

// Update validates the anti-lockout invariant (M1: the calling admin must
// already have TOTP enrolled before enabling requireMfaForAdmins or
// requireMfaForAllUsers), updates the singleton row with an atomic audit, and
// emits a sanitized security_policy.updated webhook.
func (s *SecurityPolicyService) Update(ctx context.Context, actor AuthenticatedUser, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.SecurityPolicy{}, ErrQueryCredentialForbidden
	}
	if req.RequireMFAForAdmins || req.RequireMFAForAllUsers {
		enrolled, err := s.repo.IsUserMFAEnrolled(ctx, actor.ID)
		if err != nil {
			return model.SecurityPolicy{}, err
		}
		if !enrolled {
			return model.SecurityPolicy{}, ErrActorMFAEnrollmentRequired
		}
	}
	saved, err := s.repo.UpdateSecurityPolicyWithAudit(ctx, actor.ID, req)
	if err != nil {
		return model.SecurityPolicy{}, err
	}
	saved.AppliesToLocalPasswordLogins = true
	if s.webhooks != nil {
		actorID := actor.ID
		s.webhooks.Emit(model.GovernanceWebhookEvent{
			EventType:   model.WebhookEventSecurityPolicyUpdated,
			ActorUserID: &actorID,
			Summary: map[string]any{
				"requireMfaForAdmins":           saved.RequireMFAForAdmins,
				"requireMfaForProductionAccess": saved.RequireMFAForProductionAccess,
				"requireMfaForAllUsers":         saved.RequireMFAForAllUsers,
			},
		})
	}
	return saved, nil
}
