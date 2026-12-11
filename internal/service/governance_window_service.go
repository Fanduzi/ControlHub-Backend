package service

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// GovernanceWindowRepository persists scoped maintenance_window and
// change_freeze governance windows with atomic audit and outbox events.
type GovernanceWindowRepository interface {
	ListActiveMaintenanceWindowsAt(ctx context.Context, now time.Time) ([]model.GovernanceWindow, error)
	ListActiveChangeFreezesAt(ctx context.Context, now time.Time) ([]model.GovernanceWindow, error)
	ListGovernanceWindows(ctx context.Context, q model.GovernanceWindowListQuery, now time.Time) ([]model.GovernanceWindow, error)
	GetGovernanceWindowByID(ctx context.Context, id uint64) (*model.GovernanceWindow, error)
	CreateGovernanceWindowWithAudit(ctx context.Context, actor AuthenticatedUser, req model.GovernanceWindowCreateRequest, suppressAlerts, blockChanges, allowOverride bool, now time.Time) (model.GovernanceWindow, error)
	CancelGovernanceWindowWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, reason string, now time.Time) (model.GovernanceWindow, error)
}

// GovernanceWindowService validates and coordinates maintenance windows and
// change freeze policies while strictly preserving the invariant that a
// change_freeze can NEVER suppress alerts ([W1-P0-1]).
type GovernanceWindowService struct {
	repo  GovernanceWindowRepository
	clock Clock
}

// NewGovernanceWindowService constructs a GovernanceWindowService.
func NewGovernanceWindowService(repo GovernanceWindowRepository, clock Clock) *GovernanceWindowService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &GovernanceWindowService{repo: repo, clock: clock}
}

// List returns governance windows visible under the caller's live AccessScope.
func (s *GovernanceWindowService) List(ctx context.Context, q model.GovernanceWindowListQuery) ([]model.GovernanceWindow, error) {
	if q.WindowKind != "" {
		kind, err := model.ValidateGovernanceWindowKind(q.WindowKind)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.WindowKind = kind
	}
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return nil, err
	}
	if err := validateOptionalPositiveID("teamId", q.TeamID); err != nil {
		return nil, err
	}
	if err := validateOptionalPositiveID("resourceId", q.ResourceID); err != nil {
		return nil, err
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	items, err := s.repo.ListGovernanceWindows(ctx, q, now)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.GovernanceWindow{}, nil
	}
	return items, nil
}

// Get returns one visible governance window or 404 out-of-scope.
func (s *GovernanceWindowService) Get(ctx context.Context, id uint64) (model.GovernanceWindow, error) {
	if id == 0 {
		return model.GovernanceWindow{}, fmt.Errorf("%w: governance window id must be positive", ErrValidationFailed)
	}
	w, err := s.repo.GetGovernanceWindowByID(ctx, id)
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := RequirePersonalMFAForProductionTier(ctx, w.EnvironmentTier); err != nil {
		return model.GovernanceWindow{}, err
	}
	return *w, nil
}

// Create validates a maintenance_window or change_freeze request and persists it.
func (s *GovernanceWindowService) Create(ctx context.Context, actor AuthenticatedUser, req model.GovernanceWindowCreateRequest) (model.GovernanceWindow, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.GovernanceWindow{}, ErrQueryCredentialForbidden
	}
	kind, err := model.ValidateGovernanceWindowKind(req.WindowKind)
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	name, err := model.ValidateGovernanceText("name", req.Name, 1, model.MaxGovernanceWindowNameRunes, false)
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxGovernanceWindowReasonRunes, true)
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := validateOptionalPositiveID("teamId", req.TeamID); err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.GovernanceWindow{}, err
	}
	if req.StartsAt.IsZero() || req.EndsAt.IsZero() {
		return model.GovernanceWindow{}, fmt.Errorf("%w: startsAt and endsAt are required", ErrValidationFailed)
	}
	startsAt := req.StartsAt.UTC().Truncate(time.Microsecond)
	endsAt := req.EndsAt.UTC().Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return model.GovernanceWindow{}, fmt.Errorf("%w: endsAt must be after startsAt", ErrValidationFailed)
	}
	if startsAt.Year() < 2000 || endsAt.Year() > 2100 {
		return model.GovernanceWindow{}, fmt.Errorf("%w: window timestamps out of supported range", ErrValidationFailed)
	}

	var suppressAlerts, blockChanges bool
	allowOverride := true
	if req.AllowEmergencyOverride != nil {
		allowOverride = *req.AllowEmergencyOverride
	}

	switch kind {
	case model.GovernanceWindowKindChangeFreeze:
		// [W1-P0-1]: A change_freeze MUST NEVER suppress alerts!
		if req.SuppressAlerts != nil && *req.SuppressAlerts {
			return model.GovernanceWindow{}, fmt.Errorf("%w: change_freeze windows cannot suppress alerts", ErrValidationFailed)
		}
		if req.BlockChanges != nil && !*req.BlockChanges {
			return model.GovernanceWindow{}, fmt.Errorf("%w: change_freeze windows must set blockChanges=true", ErrValidationFailed)
		}
		if endsAt.Sub(startsAt) > model.MaxChangeFreezeDuration {
			return model.GovernanceWindow{}, fmt.Errorf("%w: change_freeze duration cannot exceed 90 days", ErrValidationFailed)
		}
		suppressAlerts = false
		blockChanges = true
	case model.GovernanceWindowKindMaintenance:
		if endsAt.Sub(startsAt) > model.MaxMaintenanceWindowDuration {
			return model.GovernanceWindow{}, fmt.Errorf("%w: maintenance_window duration cannot exceed 30 days", ErrValidationFailed)
		}
		if req.SuppressAlerts != nil {
			suppressAlerts = *req.SuppressAlerts
		}
		if req.BlockChanges != nil {
			blockChanges = *req.BlockChanges
		}
	}

	// [W1-P0-3]: Pre-validate scope boundaries fail-closed before touching DB.
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if req.ScopeEnvironmentID == nil && req.ScopeOwnerID == nil && req.TeamID == nil && req.ResourceID == nil {
			return model.GovernanceWindow{}, ErrQueryCredentialForbidden
		}
		if req.TeamID != nil && !scope.HasTeam(*req.TeamID) {
			return model.GovernanceWindow{}, ErrGovernanceWindowNotFound
		}
		if (req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil) && !scope.MayAllowScopeDimensions(req.ScopeEnvironmentID, req.ScopeOwnerID) {
			return model.GovernanceWindow{}, ErrGovernanceWindowNotFound
		}
	}

	req.WindowKind = kind
	req.Name = name
	req.Reason = reason
	req.StartsAt = startsAt
	req.EndsAt = endsAt

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.CreateGovernanceWindowWithAudit(ctx, actor, req, suppressAlerts, blockChanges, allowOverride, now)
}

// Cancel ends an active or scheduled governance window early.
func (s *GovernanceWindowService) Cancel(ctx context.Context, actor AuthenticatedUser, id uint64, req model.GovernanceWindowCancelRequest) (model.GovernanceWindow, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.GovernanceWindow{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.GovernanceWindow{}, fmt.Errorf("%w: governance window id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxGovernanceWindowReasonRunes, false)
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.CancelGovernanceWindowWithAudit(ctx, actor, id, reason, now)
}
