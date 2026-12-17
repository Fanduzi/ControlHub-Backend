// Package service tests operator account management and self-service security rules.
package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/testsupport/memoryuser"
)

type memoryUserAdminRepo struct {
	users      map[uint64]model.ManagedUser
	hashes     map[uint64]string
	authzVer   map[uint64]uint64
	auditLog   []recordedUserAudit
	nextID     uint64
	lastFilter model.ManagedUserListFilter
}

type recordedUserAudit struct {
	actorID   uint64
	eventType string
	changes   []model.AuditChange
}

func newMemoryUserAdminRepo() *memoryUserAdminRepo {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	return &memoryUserAdminRepo{
		users: map[uint64]model.ManagedUser{
			1: {ID: 1, Email: "admin@example.com", DisplayName: "Primary Admin", Role: "admin", IsActive: true, CreatedAt: now},
			2: {ID: 2, Email: "editor@example.com", DisplayName: "Platform Editor", Role: "editor", IsActive: true, CreatedAt: now},
		},
		hashes:   map[uint64]string{},
		authzVer: map[uint64]uint64{1: 1, 2: 1},
		nextID:   3,
	}
}

func (r *memoryUserAdminRepo) ListManagedUsers(_ context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	r.lastFilter = filter
	var out []model.ManagedUser
	for _, u := range r.users {
		if filter.Role != "" && u.Role != filter.Role {
			continue
		}
		if filter.Status == "active" && !u.IsActive {
			continue
		}
		if filter.Status == "disabled" && u.IsActive {
			continue
		}
		if filter.Query != "" && !strings.Contains(strings.ToLower(u.Email), strings.ToLower(filter.Query)) && !strings.Contains(strings.ToLower(u.DisplayName), strings.ToLower(filter.Query)) {
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

func (r *memoryUserAdminRepo) FindManagedUserByID(_ context.Context, userID uint64) (*model.ManagedUser, string, error) {
	u, ok := r.users[userID]
	if !ok {
		return nil, "", nil
	}
	cp := u
	return &cp, r.hashes[userID], nil
}

func (r *memoryUserAdminRepo) CreateManagedUserWithAudit(_ context.Context, actorUserID uint64, email, displayName, roleName, accessMode, passwordHash string, changes []model.AuditChange) (model.ManagedUser, error) {
	for _, existing := range r.users {
		if strings.EqualFold(existing.Email, email) {
			return model.ManagedUser{}, ErrUserEmailConflict
		}
	}
	if accessMode == "" {
		accessMode = model.AccessModeGlobal
	}
	id := r.nextID
	r.nextID++
	created := model.ManagedUser{
		ID:          id,
		Email:       email,
		DisplayName: displayName,
		Role:        roleName,
		AccessMode:  accessMode,
		IsActive:    true,
		CreatedAt:   time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC),
	}
	r.users[id] = created
	r.hashes[id] = passwordHash
	r.authzVer[id] = 1
	r.auditLog = append(r.auditLog, recordedUserAudit{actorID: actorUserID, eventType: "user.created", changes: changes})
	return created, nil
}

func (r *memoryUserAdminRepo) UpdateManagedUserWithAudit(_ context.Context, actorUserID, targetUserID uint64, patch UserAdminUpdatePatch, changes []model.AuditChange) (model.ManagedUser, error) {
	u, ok := r.users[targetUserID]
	if !ok {
		return model.ManagedUser{}, ErrUserNotFound
	}
	nextRole := u.Role
	if patch.Role != nil {
		nextRole = *patch.Role
	}
	nextActive := u.IsActive
	if patch.IsActive != nil {
		nextActive = *patch.IsActive
	}
	if u.Role == "admin" && u.IsActive && (nextRole != "admin" || !nextActive) {
		otherActiveAdmins := 0
		for id, candidate := range r.users {
			if id != targetUserID && candidate.Role == "admin" && candidate.IsActive {
				otherActiveAdmins++
			}
		}
		if otherActiveAdmins == 0 {
			return model.ManagedUser{}, ErrLastAdminProtected
		}
	}
	rotate := nextRole != u.Role || nextActive != u.IsActive || patch.PasswordHash != nil
	if patch.DisplayName != nil {
		u.DisplayName = *patch.DisplayName
	}
	u.Role = nextRole
	if patch.AccessMode != nil {
		u.AccessMode = *patch.AccessMode
	}
	if nextRole == "admin" {
		u.AccessMode = model.AccessModeGlobal
	}
	u.IsActive = nextActive
	if patch.PasswordHash != nil {
		r.hashes[targetUserID] = *patch.PasswordHash
	}
	if rotate {
		r.authzVer[targetUserID]++
	}
	r.users[targetUserID] = u
	r.auditLog = append(r.auditLog, recordedUserAudit{actorID: actorUserID, eventType: "user.updated", changes: changes})
	return u, nil
}

func (r *memoryUserAdminRepo) RevokeUserSessionsWithAudit(_ context.Context, actorUserID, targetUserID uint64, eventType string) error {
	if _, ok := r.users[targetUserID]; !ok {
		return ErrUserNotFound
	}
	r.authzVer[targetUserID]++
	r.auditLog = append(r.auditLog, recordedUserAudit{actorID: actorUserID, eventType: eventType})
	return nil
}

func (r *memoryUserAdminRepo) UpdateOwnProfileWithAudit(_ context.Context, userID uint64, displayName, avatarKey *string, changes []model.AuditChange) (model.UserProfileResponse, error) {
	u, ok := r.users[userID]
	if !ok || !u.IsActive {
		return model.UserProfileResponse{}, ErrUserNotFound
	}
	if displayName != nil {
		u.DisplayName = *displayName
	}
	if avatarKey != nil {
		u.AvatarKey = *avatarKey
	}
	r.users[userID] = u
	if len(changes) > 0 {
		r.auditLog = append(r.auditLog, recordedUserAudit{actorID: userID, eventType: "user.profile_updated", changes: changes})
	}
	return model.UserProfileResponse{
		UserID:      u.ID,
		Email:       u.Email,
		DisplayName: u.DisplayName,
		AvatarKey:   u.AvatarKey,
		Role:        u.Role,
		MFAEnabled:  u.MFAEnabled,
	}, nil
}

func (r *memoryUserAdminRepo) ChangeOwnPasswordWithAudit(_ context.Context, userID uint64, newPasswordHash string) error {
	u, ok := r.users[userID]
	if !ok || !u.IsActive {
		return ErrInvalidCredentials
	}
	r.hashes[userID] = newPasswordHash
	r.authzVer[userID]++
	r.auditLog = append(r.auditLog, recordedUserAudit{actorID: userID, eventType: "user.password_changed"})
	return nil
}

func newTestUserAdminService(t *testing.T) (*UserAdminService, *memoryUserAdminRepo, *AuthService) {
	t.Helper()
	repo := newMemoryUserAdminRepo()
	auth := NewAuthService(memoryuser.New(), "test-secret")
	hash, err := auth.hashPasswordBounded(context.Background(), "InitialPass123!")
	if err != nil {
		t.Fatalf("hash initial password: %v", err)
	}
	repo.hashes[1] = hash
	repo.hashes[2] = hash
	return NewUserAdminService(repo, auth), repo, auth
}

func TestUserAdminServiceCreateAndAuditNeverLeaksPassword(t *testing.T) {
	svc, repo, auth := newTestUserAdminService(t)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	created, err := svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email:       "  New.Operator@Example.COM ",
		DisplayName: "  New Operator  ",
		Role:        "EDITOR",
		Password:    "SuperSecretPass99!",
	})
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}
	if created.Email != "new.operator@example.com" || created.DisplayName != "New Operator" || created.Role != "editor" || !created.IsActive {
		t.Fatalf("unexpected created user: %+v", created)
	}
	storedHash := repo.hashes[created.ID]
	if !strings.HasPrefix(storedHash, "$argon2id$") {
		t.Fatalf("expected argon2id hash, got %q", storedHash)
	}
	ok, err := auth.verifyPasswordBounded(context.Background(), "SuperSecretPass99!", storedHash)
	if err != nil || !ok {
		t.Fatalf("stored hash did not verify password: ok=%v err=%v", ok, err)
	}
	if len(repo.auditLog) != 1 || repo.auditLog[0].eventType != "user.created" {
		t.Fatalf("unexpected audit log: %+v", repo.auditLog)
	}
	for _, ch := range repo.auditLog[0].changes {
		if strings.Contains(strings.ToLower(ch.Field), "password") {
			t.Fatalf("create audit must not include password field: %+v", ch)
		}
	}

	// Duplicate email returns ErrUserEmailConflict.
	_, err = svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email:       "NEW.OPERATOR@example.com",
		DisplayName: "Dup",
		Role:        "editor",
		Password:    "AnotherSecret123!",
	})
	if !errors.Is(err, ErrUserEmailConflict) {
		t.Fatalf("duplicate create err = %v, want ErrUserEmailConflict", err)
	}
}

func TestUserAdminServiceSafeguards(t *testing.T) {
	svc, repo, _ := newTestUserAdminService(t)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	editorRole := "editor"
	inactive := false
	resetPass := "ResetPassword99!"

	// Self demotion, self disable, self password reset, and self revoke are forbidden.
	if _, err := svc.UpdateUser(context.Background(), admin, 1, model.UpdateUserRequest{Role: &editorRole}); !errors.Is(err, ErrSelfActionForbidden) {
		t.Fatalf("self demote err = %v, want ErrSelfActionForbidden", err)
	}
	if _, err := svc.UpdateUser(context.Background(), admin, 1, model.UpdateUserRequest{IsActive: &inactive}); !errors.Is(err, ErrSelfActionForbidden) {
		t.Fatalf("self disable err = %v, want ErrSelfActionForbidden", err)
	}
	if _, err := svc.UpdateUser(context.Background(), admin, 1, model.UpdateUserRequest{Password: &resetPass}); !errors.Is(err, ErrSelfActionForbidden) {
		t.Fatalf("self password reset err = %v, want ErrSelfActionForbidden", err)
	}
	if _, err := svc.RevokeUserSessions(context.Background(), admin, 1); !errors.Is(err, ErrSelfActionForbidden) {
		t.Fatalf("self revoke err = %v, want ErrSelfActionForbidden", err)
	}

	// Self displayName update IS allowed and does not rotate authorization_version.
	newName := "Updated Admin"
	updated, err := svc.UpdateUser(context.Background(), admin, 1, model.UpdateUserRequest{DisplayName: &newName})
	if err != nil || updated.DisplayName != "Updated Admin" || repo.authzVer[1] != 1 {
		t.Fatalf("self displayName update failed: updated=%+v authzVer=%d err=%v", updated, repo.authzVer[1], err)
	}

	// Admin resetting editor password rotates authorization_version and audits non-secret marker only.
	if _, err := svc.UpdateUser(context.Background(), admin, 2, model.UpdateUserRequest{Password: &resetPass}); err != nil {
		t.Fatalf("admin password reset failed: %v", err)
	}
	if repo.authzVer[2] != 2 {
		t.Fatalf("editor authzVer = %d, want 2", repo.authzVer[2])
	}
	lastAudit := repo.auditLog[len(repo.auditLog)-1]
	for _, ch := range lastAudit.changes {
		if ch.After == resetPass || ch.Before == resetPass {
			t.Fatal("password plaintext leaked into audit changes")
		}
	}

	// Last active admin protection: simulate a second caller trying to disable/demote the sole active admin.
	otherAdmin := AuthenticatedUser{ID: 99, Role: "admin"}
	if _, err := svc.UpdateUser(context.Background(), otherAdmin, 1, model.UpdateUserRequest{IsActive: &inactive}); !errors.Is(err, ErrLastAdminProtected) {
		t.Fatalf("disable last active admin err = %v, want ErrLastAdminProtected", err)
	}
	if _, err := svc.UpdateUser(context.Background(), otherAdmin, 1, model.UpdateUserRequest{Role: &editorRole}); !errors.Is(err, ErrLastAdminProtected) {
		t.Fatalf("demote last active admin err = %v, want ErrLastAdminProtected", err)
	}
}

func TestUserAdminServiceSelfSecurity(t *testing.T) {
	svc, repo, auth := newTestUserAdminService(t)
	editor := AuthenticatedUser{ID: 2, Role: "editor"}

	// Wrong current password rejected with ErrInvalidCredentials.
	if _, err := svc.ChangeOwnPassword(context.Background(), editor, model.ChangeOwnPasswordRequest{
		CurrentPassword: "WrongPassword123!",
		NewPassword:     "FreshPassword456!",
	}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong current password err = %v, want ErrInvalidCredentials", err)
	}

	// Same password rejected with ErrValidationFailed.
	if _, err := svc.ChangeOwnPassword(context.Background(), editor, model.ChangeOwnPasswordRequest{
		CurrentPassword: "InitialPass123!",
		NewPassword:     "InitialPass123!",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("same password err = %v, want ErrValidationFailed", err)
	}

	// Valid password change updates hash and bumps authorization_version.
	resp, err := svc.ChangeOwnPassword(context.Background(), editor, model.ChangeOwnPasswordRequest{
		CurrentPassword: "InitialPass123!",
		NewPassword:     "FreshPassword456!",
	})
	if err != nil || resp.Status != "password_changed" || !resp.SessionsRevoked {
		t.Fatalf("ChangeOwnPassword failed: resp=%+v err=%v", resp, err)
	}
	if repo.authzVer[2] != 2 {
		t.Fatalf("authzVer = %d, want 2", repo.authzVer[2])
	}
	ok, err := auth.verifyPasswordBounded(context.Background(), "FreshPassword456!", repo.hashes[2])
	if err != nil || !ok {
		t.Fatalf("new password hash did not verify: ok=%v err=%v", ok, err)
	}

	// RevokeOwnSessions requires the NEW password and bumps authorization_version again.
	if _, err := svc.RevokeOwnSessions(context.Background(), editor, model.RevokeOwnSessionsRequest{
		CurrentPassword: "InitialPass123!",
	}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("revoke with old password err = %v, want ErrInvalidCredentials", err)
	}
	revResp, err := svc.RevokeOwnSessions(context.Background(), editor, model.RevokeOwnSessionsRequest{
		CurrentPassword: "FreshPassword456!",
	})
	if err != nil || revResp.Status != "revoked" || !revResp.SessionsRevoked || repo.authzVer[2] != 3 {
		t.Fatalf("RevokeOwnSessions failed: resp=%+v authzVer=%d err=%v", revResp, repo.authzVer[2], err)
	}
}

func TestUserAdminServiceValidation(t *testing.T) {
	svc, _, _ := newTestUserAdminService(t)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	if _, err := svc.ListUsers(context.Background(), model.ManagedUserListFilter{Role: "superadmin"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid role filter err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.ListUsers(context.Background(), model.ManagedUserListFilter{Status: "deleted"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid status filter err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.ListUsers(context.Background(), model.ManagedUserListFilter{Query: "bad\x00query"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("control char query err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email: "not-an-email", DisplayName: "Valid", Role: "editor", Password: "longenoughpassword",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid email err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email: "valid@example.com", DisplayName: "Valid", Role: "superadmin", Password: "longenoughpassword",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("unsupported role err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email: "valid@example.com", DisplayName: "Valid", Role: "editor", Password: "short",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("short password err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.UpdateUser(context.Background(), admin, 2, model.UpdateUserRequest{}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("empty update err = %v, want ErrValidationFailed", err)
	}
}

func TestUserAdminServiceViewerRoleLifecycle(t *testing.T) {
	svc, repo, _ := newTestUserAdminService(t)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	created, err := svc.CreateUser(context.Background(), admin, model.CreateUserRequest{
		Email:       "observer@example.com",
		DisplayName: "Read Only Observer",
		Role:        "viewer",
		Password:    "ObserverPass123!",
	})
	if err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}
	if created.Role != "viewer" || !created.IsActive {
		t.Fatalf("unexpected viewer user: %+v", created)
	}

	listed, err := svc.ListUsers(context.Background(), model.ManagedUserListFilter{Role: "viewer"})
	if err != nil {
		t.Fatalf("ListUsers viewer: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID || listed[0].Role != "viewer" {
		t.Fatalf("ListUsers viewer = %+v", listed)
	}

	// Promote viewer -> editor, then demote editor -> viewer.
	editorRole := "editor"
	promoted, err := svc.UpdateUser(context.Background(), admin, created.ID, model.UpdateUserRequest{Role: &editorRole})
	if err != nil || promoted.Role != "editor" {
		t.Fatalf("promote viewer -> editor: got=%+v err=%v", promoted, err)
	}
	viewerRole := "viewer"
	demoted, err := svc.UpdateUser(context.Background(), admin, created.ID, model.UpdateUserRequest{Role: &viewerRole})
	if err != nil || demoted.Role != "viewer" {
		t.Fatalf("demote editor -> viewer: got=%+v err=%v", demoted, err)
	}
	if repo.authzVer[created.ID] < 3 {
		t.Fatalf("expected authorization_version bumps on role transitions, got %d", repo.authzVer[created.ID])
	}
}
