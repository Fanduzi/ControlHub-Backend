// Package service provides operator account lifecycle administration and
// self-service account security workflows.
package service

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	minUserPasswordBytes  = 8
	maxUserPasswordBytes  = 128
	maxUserEmailLen       = 255
	maxUserDisplayNameLen = 120
)

var (
	// ErrUserNotFound indicates the requested managed user ID does not exist.
	ErrUserNotFound = errors.New("user not found")
	// ErrUserEmailConflict indicates a case-insensitive email collision.
	ErrUserEmailConflict = errors.New("email is already registered")
	// ErrSelfActionForbidden prevents an administrator from disabling, demoting,
	// resetting password on, or revoking sessions of their own account via /admin/users.
	ErrSelfActionForbidden = errors.New("cannot perform this administrative action on your own account")
	// ErrLastAdminProtected prevents disabling or demoting the last active admin.
	ErrLastAdminProtected = errors.New("cannot disable or demote the last active administrator")
)

// UserAdminUpdatePatch carries the validated fields to update on one managed user.
type UserAdminUpdatePatch struct {
	DisplayName  *string
	Role         *string
	AccessMode   *string
	IsActive     *bool
	PasswordHash *string
}

// UserAdminRepository persists managed user accounts and atomic audit events.
type UserAdminRepository interface {
	ListManagedUsers(ctx context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error)
	FindManagedUserByID(ctx context.Context, userID uint64) (*model.ManagedUser, string, error)
	CreateManagedUserWithAudit(
		ctx context.Context,
		actorUserID uint64,
		email, displayName, roleName, accessMode, passwordHash string,
		changes []model.AuditChange,
	) (model.ManagedUser, error)
	UpdateManagedUserWithAudit(
		ctx context.Context,
		actorUserID, targetUserID uint64,
		patch UserAdminUpdatePatch,
		changes []model.AuditChange,
	) (model.ManagedUser, error)
	RevokeUserSessionsWithAudit(ctx context.Context, actorUserID, targetUserID uint64, eventType string) error
	ChangeOwnPasswordWithAudit(ctx context.Context, userID uint64, newPasswordHash string) error
	UpdateOwnProfileWithAudit(
		ctx context.Context,
		userID uint64,
		displayName, avatarKey *string,
		changes []model.AuditChange,
	) (model.UserProfileResponse, error)
}

// UserAdminService implements operator account management and self-service
// password/session security rules.
type UserAdminService struct {
	repo     UserAdminRepository
	auth     *AuthService
	webhooks GovernanceWebhookEmitter
}

// NewUserAdminService constructs a UserAdminService backed by repo and sharing
// auth's bounded Argon2id concurrency semaphore.
func NewUserAdminService(repo UserAdminRepository, auth *AuthService) *UserAdminService {
	return &UserAdminService{repo: repo, auth: auth}
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher.
func (s *UserAdminService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *UserAdminService {
	s.webhooks = emitter
	return s
}

func (s *UserAdminService) emitWebhook(eventType string, actorID uint64, summary map[string]any) {
	if s == nil || s.webhooks == nil {
		return
	}
	s.webhooks.Emit(model.GovernanceWebhookEvent{
		EventType:   eventType,
		ActorUserID: &actorID,
		Summary:     summary,
	})
}

// ListUsers returns managed operator accounts filtered by optional search/role/status.
func (s *UserAdminService) ListUsers(ctx context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	normalized, err := normalizeUserListFilter(filter)
	if err != nil {
		return nil, err
	}
	items, err := s.repo.ListManagedUsers(ctx, normalized)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.ManagedUser{}, nil
	}
	return items, nil
}

// CreateUser validates inputs, hashes the password using Argon2id, creates the
// account, and records an atomic non-secret audit event.
func (s *UserAdminService) CreateUser(ctx context.Context, actor AuthenticatedUser, req model.CreateUserRequest) (model.ManagedUser, error) {
	email, err := validateManagedEmail(req.Email)
	if err != nil {
		return model.ManagedUser{}, err
	}
	displayName, err := validateDisplayName(req.DisplayName)
	if err != nil {
		return model.ManagedUser{}, err
	}
	roleName, err := validateManagedRole(req.Role)
	if err != nil {
		return model.ManagedUser{}, err
	}
	accessMode := model.AccessModeGlobal
	if req.AccessMode != nil {
		am, err := model.ValidateAccessMode(*req.AccessMode)
		if err != nil {
			return model.ManagedUser{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		accessMode = am
	}
	if roleName == "admin" && accessMode == model.AccessModeScoped {
		return model.ManagedUser{}, fmt.Errorf("%w: admin accounts must use global accessMode", ErrValidationFailed)
	}
	if err := validatePasswordBytes(req.Password, "password"); err != nil {
		return model.ManagedUser{}, err
	}

	hash, err := s.auth.hashPasswordBounded(ctx, req.Password)
	if err != nil {
		return model.ManagedUser{}, err
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeAdd, After: email},
		{Field: "user.displayName", Operation: model.AuditChangeAdd, After: displayName},
		{Field: "user.role", Operation: model.AuditChangeAdd, After: roleName},
		{Field: "user.accessMode", Operation: model.AuditChangeAdd, After: accessMode},
		{Field: "user.isActive", Operation: model.AuditChangeAdd, After: true},
	}
	created, err := s.repo.CreateManagedUserWithAudit(ctx, actor.ID, email, displayName, roleName, accessMode, hash, changes)
	if err != nil {
		return model.ManagedUser{}, err
	}
	s.emitWebhook(model.WebhookEventUserCreated, actor.ID, map[string]any{
		"userId": created.ID,
		"role":   created.Role,
	})
	return created, nil
}

// UpdateUser updates an existing managed user's profile, role, active state,
// or password. Role/active/password changes rotate authorization_version so
// existing sessions are invalidated immediately. Self-disable, self-demotion,
// self-password-reset, and removing the last active administrator are rejected.
func (s *UserAdminService) UpdateUser(ctx context.Context, actor AuthenticatedUser, targetUserID uint64, req model.UpdateUserRequest) (model.ManagedUser, error) {
	if targetUserID == 0 {
		return model.ManagedUser{}, fmt.Errorf("%w: user id must be positive", ErrValidationFailed)
	}
	if req.DisplayName == nil && req.Role == nil && req.AccessMode == nil && req.IsActive == nil && req.Password == nil {
		return model.ManagedUser{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}

	var patch UserAdminUpdatePatch
	if req.DisplayName != nil {
		dn, err := validateDisplayName(*req.DisplayName)
		if err != nil {
			return model.ManagedUser{}, err
		}
		patch.DisplayName = &dn
	}
	if req.Role != nil {
		roleName, err := validateManagedRole(*req.Role)
		if err != nil {
			return model.ManagedUser{}, err
		}
		if actor.ID == targetUserID && roleName != "admin" {
			return model.ManagedUser{}, fmt.Errorf("%w: cannot demote your own administrator role", ErrSelfActionForbidden)
		}
		patch.Role = &roleName
	}
	if req.AccessMode != nil {
		am, err := model.ValidateAccessMode(*req.AccessMode)
		if err != nil {
			return model.ManagedUser{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		patch.AccessMode = &am
	}
	if req.IsActive != nil {
		if actor.ID == targetUserID && !*req.IsActive {
			return model.ManagedUser{}, fmt.Errorf("%w: cannot disable your own account", ErrSelfActionForbidden)
		}
		v := *req.IsActive
		patch.IsActive = &v
	}
	if req.Password != nil {
		if actor.ID == targetUserID {
			return model.ManagedUser{}, fmt.Errorf("%w: use POST /me/password to change your own password", ErrSelfActionForbidden)
		}
		if err := validatePasswordBytes(*req.Password, "password"); err != nil {
			return model.ManagedUser{}, err
		}
	}

	existing, _, err := s.repo.FindManagedUserByID(ctx, targetUserID)
	if err != nil {
		return model.ManagedUser{}, err
	}
	if existing == nil {
		return model.ManagedUser{}, ErrUserNotFound
	}
	effectiveRole := existing.Role
	if patch.Role != nil {
		effectiveRole = *patch.Role
	}
	if effectiveRole == "admin" && patch.AccessMode != nil && *patch.AccessMode == model.AccessModeScoped {
		return model.ManagedUser{}, fmt.Errorf("%w: admin accounts must use global accessMode", ErrValidationFailed)
	}

	if req.Password != nil {
		hash, err := s.auth.hashPasswordBounded(ctx, *req.Password)
		if err != nil {
			return model.ManagedUser{}, err
		}
		patch.PasswordHash = &hash
	}

	changes := buildUserUpdateAuditChanges(*existing, patch)
	updated, err := s.repo.UpdateManagedUserWithAudit(ctx, actor.ID, targetUserID, patch, changes)
	if err != nil {
		return model.ManagedUser{}, err
	}
	s.emitWebhook(model.WebhookEventUserUpdated, actor.ID, map[string]any{
		"userId":   updated.ID,
		"role":     updated.Role,
		"isActive": updated.IsActive,
	})
	return updated, nil
}

// RevokeUserSessions rotates targetUserID's authorization_version so all active
// sessions and bearer credentials fail immediately. Administrators must use
// POST /me/sessions/revoke-all for their own account.
func (s *UserAdminService) RevokeUserSessions(ctx context.Context, actor AuthenticatedUser, targetUserID uint64) (model.SessionMutationResponse, error) {
	if targetUserID == 0 {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: user id must be positive", ErrValidationFailed)
	}
	if actor.ID == targetUserID {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: use POST /me/sessions/revoke-all to sign out your own sessions", ErrSelfActionForbidden)
	}
	if err := s.repo.RevokeUserSessionsWithAudit(ctx, actor.ID, targetUserID, "user.sessions_revoked"); err != nil {
		return model.SessionMutationResponse{}, err
	}
	s.emitWebhook(model.WebhookEventUserSessionsRevoked, actor.ID, map[string]any{
		"userId": targetUserID,
	})
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

// ChangeOwnPassword verifies the caller's current password, validates the new
// password, replaces the stored Argon2id hash, and bumps authorization_version
// so all prior sessions must re-authenticate.
func (s *UserAdminService) ChangeOwnPassword(ctx context.Context, actor AuthenticatedUser, req model.ChangeOwnPasswordRequest) (model.SessionMutationResponse, error) {
	if strings.TrimSpace(req.CurrentPassword) == "" {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: currentPassword is required", ErrValidationFailed)
	}
	if len(req.CurrentPassword) > maxUserPasswordBytes {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: currentPassword exceeds maximum length", ErrValidationFailed)
	}
	if err := validatePasswordBytes(req.NewPassword, "newPassword"); err != nil {
		return model.SessionMutationResponse{}, err
	}
	if req.NewPassword == req.CurrentPassword {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: newPassword must differ from currentPassword", ErrValidationFailed)
	}

	existing, storedHash, err := s.repo.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.SessionMutationResponse{}, err
	}
	if existing == nil || !existing.IsActive {
		return model.SessionMutationResponse{}, ErrInvalidCredentials
	}

	verified, err := s.auth.verifyPasswordBounded(ctx, req.CurrentPassword, storedHash)
	if err != nil {
		return model.SessionMutationResponse{}, err
	}
	if !verified {
		return model.SessionMutationResponse{}, ErrInvalidCredentials
	}

	newHash, err := s.auth.hashPasswordBounded(ctx, req.NewPassword)
	if err != nil {
		return model.SessionMutationResponse{}, err
	}
	if err := s.repo.ChangeOwnPasswordWithAudit(ctx, actor.ID, newHash); err != nil {
		return model.SessionMutationResponse{}, err
	}
	return model.SessionMutationResponse{Status: "password_changed", SessionsRevoked: true}, nil
}

// RevokeOwnSessions verifies the caller's current password and rotates
// authorization_version to invalidate all active sessions across devices.
func (s *UserAdminService) RevokeOwnSessions(ctx context.Context, actor AuthenticatedUser, req model.RevokeOwnSessionsRequest) (model.SessionMutationResponse, error) {
	if strings.TrimSpace(req.CurrentPassword) == "" {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: currentPassword is required", ErrValidationFailed)
	}
	if len(req.CurrentPassword) > maxUserPasswordBytes {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: currentPassword exceeds maximum length", ErrValidationFailed)
	}

	existing, storedHash, err := s.repo.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.SessionMutationResponse{}, err
	}
	if existing == nil || !existing.IsActive {
		return model.SessionMutationResponse{}, ErrInvalidCredentials
	}

	verified, err := s.auth.verifyPasswordBounded(ctx, req.CurrentPassword, storedHash)
	if err != nil {
		return model.SessionMutationResponse{}, err
	}
	if !verified {
		return model.SessionMutationResponse{}, ErrInvalidCredentials
	}

	if err := s.repo.RevokeUserSessionsWithAudit(ctx, actor.ID, actor.ID, "user.sessions_revoked"); err != nil {
		return model.SessionMutationResponse{}, err
	}
	return model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true}, nil
}

// GetOwnProfile returns the authenticated operator's current profile projection
// including curated avatarKey and live MFA status.
func (s *UserAdminService) GetOwnProfile(ctx context.Context, actor AuthenticatedUser) (model.UserProfileResponse, error) {
	if actor.ID == 0 {
		return model.UserProfileResponse{}, ErrUserNotFound
	}
	existing, _, err := s.repo.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.UserProfileResponse{}, err
	}
	if existing == nil || !existing.IsActive {
		return model.UserProfileResponse{}, ErrUserNotFound
	}
	return model.UserProfileResponse{
		UserID:      existing.ID,
		Email:       existing.Email,
		DisplayName: existing.DisplayName,
		AvatarKey:   existing.AvatarKey,
		Role:        existing.Role,
		MFAEnabled:  existing.MFAEnabled,
	}, nil
}

// UpdateOwnProfile validates and updates the authenticated operator's own
// displayName and/or curated allowlisted avatarKey without rotating sessions.
func (s *UserAdminService) UpdateOwnProfile(ctx context.Context, actor AuthenticatedUser, req model.UpdateOwnProfileRequest) (model.UserProfileResponse, error) {
	if actor.ID == 0 {
		return model.UserProfileResponse{}, ErrUserNotFound
	}
	var nextDisplayName *string
	if req.DisplayName != nil {
		dn, err := validateDisplayName(*req.DisplayName)
		if err != nil {
			return model.UserProfileResponse{}, err
		}
		nextDisplayName = &dn
	}
	var nextAvatarKey *string
	if req.AvatarKey != nil {
		if !model.IsValidAvatarKey(*req.AvatarKey) {
			return model.UserProfileResponse{}, fmt.Errorf("%w: avatarKey must be empty or one of the 40 curated avatar keys", ErrValidationFailed)
		}
		ak := *req.AvatarKey
		nextAvatarKey = &ak
	}

	existing, _, err := s.repo.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.UserProfileResponse{}, err
	}
	if existing == nil || !existing.IsActive {
		return model.UserProfileResponse{}, ErrUserNotFound
	}

	if nextDisplayName == nil && nextAvatarKey == nil {
		return model.UserProfileResponse{
			UserID:      existing.ID,
			Email:       existing.Email,
			DisplayName: existing.DisplayName,
			AvatarKey:   existing.AvatarKey,
			Role:        existing.Role,
			MFAEnabled:  existing.MFAEnabled,
		}, nil
	}

	changes := make([]model.AuditChange, 0, 2)
	if nextDisplayName != nil && *nextDisplayName != existing.DisplayName {
		changes = append(changes, model.AuditChange{
			Field:     "user.displayName",
			Operation: model.AuditChangeUpdate,
			Before:    existing.DisplayName,
			After:     *nextDisplayName,
		})
	}
	if nextAvatarKey != nil && *nextAvatarKey != existing.AvatarKey {
		changes = append(changes, model.AuditChange{
			Field:     "user.avatarKey",
			Operation: model.AuditChangeUpdate,
			Before:    existing.AvatarKey,
			After:     *nextAvatarKey,
		})
	}
	if len(changes) == 0 {
		return model.UserProfileResponse{
			UserID:      existing.ID,
			Email:       existing.Email,
			DisplayName: existing.DisplayName,
			AvatarKey:   existing.AvatarKey,
			Role:        existing.Role,
			MFAEnabled:  existing.MFAEnabled,
		}, nil
	}
	return s.repo.UpdateOwnProfileWithAudit(ctx, actor.ID, nextDisplayName, nextAvatarKey, changes)
}

func normalizeUserListFilter(filter model.ManagedUserListFilter) (model.ManagedUserListFilter, error) {
	if !utf8.ValidString(filter.Query) {
		return model.ManagedUserListFilter{}, fmt.Errorf("%w: q must be valid UTF-8", ErrValidationFailed)
	}
	q := strings.TrimSpace(filter.Query)
	if utf8.RuneCountInString(q) > 120 {
		return model.ManagedUserListFilter{}, fmt.Errorf("%w: q exceeds maximum length of 120 characters", ErrValidationFailed)
	}
	if hasControlChar(q) {
		return model.ManagedUserListFilter{}, fmt.Errorf("%w: q must not contain control characters", ErrValidationFailed)
	}
	role := strings.TrimSpace(strings.ToLower(filter.Role))
	if role != "" && role != "admin" && role != "editor" && role != "viewer" {
		return model.ManagedUserListFilter{}, fmt.Errorf("%w: role must be admin, editor, or viewer", ErrValidationFailed)
	}
	status := strings.TrimSpace(strings.ToLower(filter.Status))
	if status != "" && status != "all" && status != "active" && status != "disabled" {
		return model.ManagedUserListFilter{}, fmt.Errorf("%w: status must be all, active, or disabled", ErrValidationFailed)
	}
	return model.ManagedUserListFilter{Query: q, Role: role, Status: status}, nil
}

func validateManagedEmail(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: email must be valid UTF-8", ErrValidationFailed)
	}
	normalized := strings.TrimSpace(strings.ToLower(raw))
	if normalized == "" || len(normalized) > maxUserEmailLen {
		return "", fmt.Errorf("%w: email is required and must be at most %d characters", ErrValidationFailed, maxUserEmailLen)
	}
	if strings.ContainsAny(normalized, " \t\r\n") || hasControlChar(normalized) {
		return "", fmt.Errorf("%w: email must not contain whitespace or control characters", ErrValidationFailed)
	}
	addr, err := mail.ParseAddress(normalized)
	if err != nil || addr.Name != "" || addr.Address != normalized {
		return "", fmt.Errorf("%w: email must be a valid address", ErrValidationFailed)
	}
	local, domain, ok := strings.Cut(normalized, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", fmt.Errorf("%w: email must include a valid domain", ErrValidationFailed)
	}
	return normalized, nil
}

func validateDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: displayName must be valid UTF-8", ErrValidationFailed)
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 || n > maxUserDisplayNameLen {
		return "", fmt.Errorf("%w: displayName must be between 1 and %d characters", ErrValidationFailed, maxUserDisplayNameLen)
	}
	if hasControlChar(trimmed) {
		return "", fmt.Errorf("%w: displayName must not contain control characters", ErrValidationFailed)
	}
	return trimmed, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validateManagedRole(raw string) (string, error) {
	role := strings.TrimSpace(strings.ToLower(raw))
	if role != "admin" && role != "editor" && role != "viewer" {
		return "", fmt.Errorf("%w: role must be admin, editor, or viewer", ErrValidationFailed)
	}
	return role, nil
}

func validatePasswordBytes(raw, field string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%w: %s is required", ErrValidationFailed, field)
	}
	if len(raw) < minUserPasswordBytes || len(raw) > maxUserPasswordBytes {
		return fmt.Errorf("%w: %s must be between %d and %d bytes", ErrValidationFailed, field, minUserPasswordBytes, maxUserPasswordBytes)
	}
	return nil
}

func buildUserUpdateAuditChanges(before model.ManagedUser, patch UserAdminUpdatePatch) []model.AuditChange {
	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: before.Email, After: before.Email},
	}
	if patch.DisplayName != nil && *patch.DisplayName != before.DisplayName {
		changes = append(changes, model.AuditChange{
			Field:     "user.displayName",
			Operation: model.AuditChangeUpdate,
			Before:    before.DisplayName,
			After:     *patch.DisplayName,
		})
	}
	if patch.Role != nil && *patch.Role != before.Role {
		changes = append(changes, model.AuditChange{
			Field:     "user.role",
			Operation: model.AuditChangeUpdate,
			Before:    before.Role,
			After:     *patch.Role,
		})
	}
	if patch.AccessMode != nil && *patch.AccessMode != before.AccessMode {
		changes = append(changes, model.AuditChange{
			Field:     "user.accessMode",
			Operation: model.AuditChangeUpdate,
			Before:    before.AccessMode,
			After:     *patch.AccessMode,
		})
	}
	if patch.IsActive != nil && *patch.IsActive != before.IsActive {
		changes = append(changes, model.AuditChange{
			Field:     "user.isActive",
			Operation: model.AuditChangeUpdate,
			Before:    before.IsActive,
			After:     *patch.IsActive,
		})
	}
	if patch.PasswordHash != nil {
		// Record only that a password reset occurred — never record plaintext or hash.
		changes = append(changes, model.AuditChange{
			Field:     "user.passwordReset",
			Operation: model.AuditChangeUpdate,
			After:     true,
		})
	}
	return changes
}
