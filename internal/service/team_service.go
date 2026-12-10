package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrTeamNotFound indicates the requested team ID does not exist.
	ErrTeamNotFound = errors.New("team not found")
	// ErrTeamSlugConflict indicates a duplicate team slug.
	ErrTeamSlugConflict = errors.New("team slug already exists")
	// ErrTeamOwnerConflict indicates the requested owner is already linked to another team.
	ErrTeamOwnerConflict = errors.New("owner is already linked to another team")
	// ErrTeamArchived indicates mutations are not allowed on a soft-archived team.
	ErrTeamArchived = errors.New("team is archived")
	// ErrTeamMemberNotFound indicates the target user is not a member of the team.
	ErrTeamMemberNotFound = errors.New("team member not found")
)

// TeamRepository persists teams, team memberships, and scoped visibility rules
// alongside atomic audit events.
type TeamRepository interface {
	ListPublicTeams(ctx context.Context) ([]model.TeamSummary, error)
	ListAdminTeams(ctx context.Context, includeArchived bool) ([]model.AdminTeam, error)
	GetAdminTeamByID(ctx context.Context, id uint64) (*model.AdminTeam, error)
	CreateTeamWithAudit(ctx context.Context, actorUserID uint64, req model.CreateTeamRequest) (model.AdminTeam, error)
	UpdateTeamWithAudit(ctx context.Context, actorUserID, teamID uint64, req model.UpdateTeamRequest) (model.AdminTeam, error)
	ArchiveTeamWithAudit(ctx context.Context, actorUserID, teamID uint64) error
	ListTeamMembers(ctx context.Context, teamID uint64) ([]model.TeamMember, error)
	UpsertTeamMemberWithAudit(ctx context.Context, actorUserID, teamID, userID uint64, role, source string) (model.TeamMember, error)
	RemoveTeamMemberWithAudit(ctx context.Context, actorUserID, teamID, userID uint64) error
	ReplaceTeamScopesWithAudit(ctx context.Context, actorUserID, teamID uint64, scopes []model.TeamScope) ([]model.TeamScope, error)
	SyncOIDCTeamsByEmailWithAudit(ctx context.Context, verifiedEmail string, teamSlugs []string) (userID uint64, added, removed []uint64, err error)
}

// TeamService implements multi-team directory and scoped RBAC administration.
type TeamService struct {
	repo     TeamRepository
	webhooks GovernanceWebhookEmitter
}

// NewTeamService constructs a TeamService backed by repo.
func NewTeamService(repo TeamRepository) *TeamService {
	return &TeamService{repo: repo}
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher for
// sanitized team.membership_changed notifications (IDs & enums only).
func (s *TeamService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *TeamService {
	if s != nil {
		s.webhooks = emitter
	}
	return s
}

func (s *TeamService) emitMembershipWebhook(actorID *uint64, action string, teamID, userID uint64, role, source string) {
	if s == nil || s.webhooks == nil {
		return
	}
	summary := map[string]any{
		"action": action,
		"teamId": teamID,
		"userId": userID,
	}
	if role != "" {
		summary["role"] = role
	}
	if source != "" {
		summary["source"] = source
	}
	s.webhooks.Emit(model.GovernanceWebhookEvent{
		EventType:   model.WebhookEventTeamMembershipChanged,
		ActorUserID: actorID,
		Summary:     summary,
	})
}

// ListPublic returns active teams without member emails for any authenticated operator.
func (s *TeamService) ListPublic(ctx context.Context) ([]model.TeamSummary, error) {
	items, err := s.repo.ListPublicTeams(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.TeamSummary{}, nil
	}
	return items, nil
}

// ListAdmin returns teams with member counts and scopes for administrators.
func (s *TeamService) ListAdmin(ctx context.Context, includeArchived bool) ([]model.AdminTeam, error) {
	items, err := s.repo.ListAdminTeams(ctx, includeArchived)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.AdminTeam{}, nil
	}
	return items, nil
}

// Create validates and creates a new team with an immutable slug and optional 1:1 owner link.
func (s *TeamService) Create(ctx context.Context, actor AuthenticatedUser, req model.CreateTeamRequest) (model.AdminTeam, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.AdminTeam{}, ErrQueryCredentialForbidden
	}
	slug, err := model.ValidateTeamSlug(req.Slug)
	if err != nil {
		return model.AdminTeam{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	name, err := model.ValidateTeamName(req.Name)
	if err != nil {
		return model.AdminTeam{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateTeamDescription(req.Description)
	if err != nil {
		return model.AdminTeam{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.OwnerID != nil && *req.OwnerID == 0 {
		return model.AdminTeam{}, fmt.Errorf("%w: ownerId must be a positive integer", ErrValidationFailed)
	}
	req.Slug = slug
	req.Name = name
	req.Description = desc
	return s.repo.CreateTeamWithAudit(ctx, actor.ID, req)
}

// Update mutates mutable fields (name, description, ownerId) on an active team.
func (s *TeamService) Update(ctx context.Context, actor AuthenticatedUser, teamID uint64, req model.UpdateTeamRequest) (model.AdminTeam, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.AdminTeam{}, ErrQueryCredentialForbidden
	}
	if teamID == 0 {
		return model.AdminTeam{}, fmt.Errorf("%w: team id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.Description == nil && !req.OwnerIDSet {
		return model.AdminTeam{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if req.Name != nil {
		name, err := model.ValidateTeamName(*req.Name)
		if err != nil {
			return model.AdminTeam{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &name
	}
	if req.Description != nil {
		desc, err := model.ValidateTeamDescription(*req.Description)
		if err != nil {
			return model.AdminTeam{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &desc
	}
	if req.OwnerIDSet && req.OwnerID != nil && *req.OwnerID == 0 {
		return model.AdminTeam{}, fmt.Errorf("%w: ownerId must be a positive integer", ErrValidationFailed)
	}
	return s.repo.UpdateTeamWithAudit(ctx, actor.ID, teamID, req)
}

// Archive soft-archives a team by setting archived_at and bumping version.
func (s *TeamService) Archive(ctx context.Context, actor AuthenticatedUser, teamID uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if teamID == 0 {
		return fmt.Errorf("%w: team id must be positive", ErrValidationFailed)
	}
	return s.repo.ArchiveTeamWithAudit(ctx, actor.ID, teamID)
}

// ListMembers returns team members for administrators.
func (s *TeamService) ListMembers(ctx context.Context, teamID uint64) ([]model.TeamMember, error) {
	if teamID == 0 {
		return nil, fmt.Errorf("%w: team id must be positive", ErrValidationFailed)
	}
	items, err := s.repo.ListTeamMembers(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.TeamMember{}, nil
	}
	return items, nil
}

// UpsertMember adds or updates a manual team member (role: lead | member).
func (s *TeamService) UpsertMember(ctx context.Context, actor AuthenticatedUser, teamID, userID uint64, req model.UpsertTeamMemberRequest) (model.TeamMember, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.TeamMember{}, ErrQueryCredentialForbidden
	}
	if teamID == 0 || userID == 0 {
		return model.TeamMember{}, fmt.Errorf("%w: teamId and userId must be positive integers", ErrValidationFailed)
	}
	role := model.TeamRoleMember
	if strings.TrimSpace(req.Role) != "" {
		validated, err := model.ValidateTeamRole(req.Role)
		if err != nil {
			return model.TeamMember{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		role = validated
	}
	member, err := s.repo.UpsertTeamMemberWithAudit(ctx, actor.ID, teamID, userID, role, model.TeamMemberSourceManual)
	if err != nil {
		return model.TeamMember{}, err
	}
	actorID := actor.ID
	s.emitMembershipWebhook(&actorID, "upserted", teamID, userID, member.Role, member.Source)
	return member, nil
}

// RemoveMember removes a user from a team.
func (s *TeamService) RemoveMember(ctx context.Context, actor AuthenticatedUser, teamID, userID uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if teamID == 0 || userID == 0 {
		return fmt.Errorf("%w: teamId and userId must be positive integers", ErrValidationFailed)
	}
	if err := s.repo.RemoveTeamMemberWithAudit(ctx, actor.ID, teamID, userID); err != nil {
		return err
	}
	actorID := actor.ID
	s.emitMembershipWebhook(&actorID, "removed", teamID, userID, "", "")
	return nil
}

// ReplaceScopes atomically replaces all team_scopes rows for a team.
// Within one row, (environmentId AND ownerId); across rows/teams, OR.
// Every row must specify at least one of environmentId or ownerId.
func (s *TeamService) ReplaceScopes(ctx context.Context, actor AuthenticatedUser, teamID uint64, req model.ReplaceTeamScopesRequest) (model.TeamScopeListResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.TeamScopeListResponse{}, ErrQueryCredentialForbidden
	}
	if teamID == 0 {
		return model.TeamScopeListResponse{}, fmt.Errorf("%w: team id must be positive", ErrValidationFailed)
	}
	if len(req.Scopes) > model.MaxTeamScopesPerTeam {
		return model.TeamScopeListResponse{}, fmt.Errorf("%w: at most %d scopes may be assigned per team", ErrValidationFailed, model.MaxTeamScopesPerTeam)
	}
	dedup := make([]model.TeamScope, 0, len(req.Scopes))
	type scopeKey struct {
		envID   uint64
		ownerID uint64
	}
	seen := make(map[scopeKey]struct{}, len(req.Scopes))
	for _, sc := range req.Scopes {
		var envID, ownerID uint64
		if sc.EnvironmentID != nil {
			if *sc.EnvironmentID == 0 {
				return model.TeamScopeListResponse{}, fmt.Errorf("%w: environmentId must be a positive integer when provided", ErrValidationFailed)
			}
			envID = *sc.EnvironmentID
		}
		if sc.OwnerID != nil {
			if *sc.OwnerID == 0 {
				return model.TeamScopeListResponse{}, fmt.Errorf("%w: ownerId must be a positive integer when provided", ErrValidationFailed)
			}
			ownerID = *sc.OwnerID
		}
		if envID == 0 && ownerID == 0 {
			return model.TeamScopeListResponse{}, fmt.Errorf("%w: each scope must specify at least environmentId or ownerId", ErrValidationFailed)
		}
		key := scopeKey{envID: envID, ownerID: ownerID}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		var normalized model.TeamScope
		if envID > 0 {
			v := envID
			normalized.EnvironmentID = &v
		}
		if ownerID > 0 {
			v := ownerID
			normalized.OwnerID = &v
		}
		dedup = append(dedup, normalized)
	}
	saved, err := s.repo.ReplaceTeamScopesWithAudit(ctx, actor.ID, teamID, dedup)
	if err != nil {
		return model.TeamScopeListResponse{}, err
	}
	if saved == nil {
		saved = []model.TeamScope{}
	}
	return model.TeamScopeListResponse{TeamID: teamID, Scopes: saved}, nil
}

// SyncOIDCTeamsByEmailContext reconciles source='oidc' team memberships for a
// verified active user during OIDC login without ever touching manual memberships.
func (s *TeamService) SyncOIDCTeamsByEmailContext(ctx context.Context, verifiedEmail string, teamSlugs []string) error {
	normalizedEmail := strings.TrimSpace(strings.ToLower(verifiedEmail))
	if normalizedEmail == "" {
		return ErrInvalidCredentials
	}
	userID, added, removed, err := s.repo.SyncOIDCTeamsByEmailWithAudit(ctx, normalizedEmail, teamSlugs)
	if err != nil {
		return err
	}
	for _, tid := range added {
		s.emitMembershipWebhook(&userID, "upserted", tid, userID, model.TeamRoleMember, model.TeamMemberSourceOIDC)
	}
	for _, tid := range removed {
		s.emitMembershipWebhook(&userID, "removed", tid, userID, "", model.TeamMemberSourceOIDC)
	}
	return nil
}
