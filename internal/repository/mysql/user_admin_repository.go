// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ListManagedUsers returns operator accounts matching filter ordered by ID.
func (r *UserRepository) ListManagedUsers(ctx context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	var clauses []string
	var args []any

	if filter.Query != "" {
		like := "%" + escapeLike(filter.Query) + "%"
		clauses = append(clauses, `(u.email like ? escape '\\' or u.display_name like ? escape '\\')`)
		args = append(args, like, like)
	}
	if filter.Role != "" {
		clauses = append(clauses, `roles.name = ?`)
		args = append(args, filter.Role)
	}
	switch filter.Status {
	case "active":
		clauses = append(clauses, `u.is_active = 1`)
	case "disabled":
		clauses = append(clauses, `u.is_active = 0`)
	}

	query := `
		select u.id, u.email, u.display_name, u.avatar_key, roles.name, u.access_mode, u.is_active, coalesce(m.enabled, 0), u.created_at
		from users u
		join roles on roles.id = u.role_id
		left join user_mfa_totp m on m.user_id = u.id`
	if len(clauses) > 0 {
		query += " where " + strings.Join(clauses, " and ")
	}
	query += " order by u.id asc limit 500"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list managed users: %w", err)
	}
	defer rows.Close()

	items := make([]model.ManagedUser, 0)
	for rows.Next() {
		var item model.ManagedUser
		var active int
		var mfaEnabled int
		if err := rows.Scan(&item.ID, &item.Email, &item.DisplayName, &item.AvatarKey, &item.Role, &item.AccessMode, &active, &mfaEnabled, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan managed user: %w", err)
		}
		if item.AccessMode == "" {
			item.AccessMode = model.AccessModeGlobal
		}
		item.IsActive = active != 0
		item.MFAEnabled = mfaEnabled != 0
		item.CreatedAt = item.CreatedAt.UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate managed users: %w", err)
	}
	return items, nil
}

// FindManagedUserByID returns the managed user projection and stored password hash.
func (r *UserRepository) FindManagedUserByID(ctx context.Context, userID uint64) (*model.ManagedUser, string, error) {
	var item model.ManagedUser
	var hash string
	var active int
	var mfaEnabled int
	err := r.db.QueryRowContext(ctx, `
		select u.id, u.email, u.display_name, u.avatar_key, roles.name, u.access_mode, u.is_active, coalesce(m.enabled, 0), u.created_at, u.password_hash
		from users u
		join roles on roles.id = u.role_id
		left join user_mfa_totp m on m.user_id = u.id
		where u.id = ?`, userID).Scan(
		&item.ID, &item.Email, &item.DisplayName, &item.AvatarKey, &item.Role, &item.AccessMode, &active, &mfaEnabled, &item.CreatedAt, &hash,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("find managed user: %w", err)
	}
	if item.AccessMode == "" {
		item.AccessMode = model.AccessModeGlobal
	}
	item.IsActive = active != 0
	item.MFAEnabled = mfaEnabled != 0
	item.CreatedAt = item.CreatedAt.UTC()
	return &item, hash, nil
}

// CreateManagedUserWithAudit inserts a new operator account and its audit event
// in a single MySQL transaction.
func (r *UserRepository) CreateManagedUserWithAudit(
	ctx context.Context,
	actorUserID uint64,
	email, displayName, roleName, accessMode, passwordHash string,
	changes []model.AuditChange,
) (model.ManagedUser, error) {
	if accessMode == "" {
		accessMode = model.AccessModeGlobal
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ManagedUser{}, fmt.Errorf("begin create user tx: %w", err)
	}
	defer tx.Rollback()

	var roleID uint64
	if err := tx.QueryRowContext(ctx, `select id from roles where name = ? limit 1`, roleName).Scan(&roleID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ManagedUser{}, fmt.Errorf("%w: unknown role %q", service.ErrValidationFailed, roleName)
		}
		return model.ManagedUser{}, fmt.Errorf("lookup role: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		insert into users (email, password_hash, display_name, role_id, is_active, access_mode, authorization_version)
		values (?, ?, ?, ?, 1, ?, 1)`,
		email, passwordHash, displayName, roleID, accessMode,
	)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.ManagedUser{}, service.ErrUserEmailConflict
		}
		return model.ManagedUser{}, fmt.Errorf("insert user: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return model.ManagedUser{}, fmt.Errorf("read inserted user id: %w", err)
	}

	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, 0, "user.created", "success", changes); err != nil {
		return model.ManagedUser{}, err
	}

	var created model.ManagedUser
	var active int
	if err := tx.QueryRowContext(ctx, `
		select u.id, u.email, u.display_name, u.avatar_key, roles.name, u.access_mode, u.is_active, u.created_at
		from users u
		join roles on roles.id = u.role_id
		where u.id = ?`, uint64(id)).Scan(
		&created.ID, &created.Email, &created.DisplayName, &created.AvatarKey, &created.Role, &created.AccessMode, &active, &created.CreatedAt,
	); err != nil {
		return model.ManagedUser{}, fmt.Errorf("reload created user: %w", err)
	}
	created.IsActive = active != 0
	created.CreatedAt = created.CreatedAt.UTC()

	if err := tx.Commit(); err != nil {
		return model.ManagedUser{}, fmt.Errorf("commit create user tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return created, nil
}

// UpdateManagedUserWithAudit atomically enforces the last-active-admin invariant
// under row locks, applies partial updates, bumps authorization_version when
// security-relevant fields change, and records an audit event.
func (r *UserRepository) UpdateManagedUserWithAudit(
	ctx context.Context,
	actorUserID, targetUserID uint64,
	patch service.UserAdminUpdatePatch,
	changes []model.AuditChange,
) (model.ManagedUser, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ManagedUser{}, fmt.Errorf("begin update user tx: %w", err)
	}
	defer tx.Rollback()

	var (
		currentEmail       string
		currentDisplayName string
		currentAvatarKey   string
		currentRoleID      uint64
		currentRoleName    string
		currentAccessMode  string
		currentActiveInt   int
		createdAt          time.Time
	)
	err = tx.QueryRowContext(ctx, `
		select u.email, u.display_name, u.avatar_key, u.role_id, roles.name, u.access_mode, u.is_active, u.created_at
		from users u
		join roles on roles.id = u.role_id
		where u.id = ?
		for update`, targetUserID).Scan(
		&currentEmail, &currentDisplayName, &currentAvatarKey, &currentRoleID, &currentRoleName, &currentAccessMode, &currentActiveInt, &createdAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ManagedUser{}, service.ErrUserNotFound
		}
		return model.ManagedUser{}, fmt.Errorf("lock managed user: %w", err)
	}
	currentActive := currentActiveInt != 0
	if currentAccessMode == "" {
		currentAccessMode = model.AccessModeGlobal
	}

	nextDisplayName := currentDisplayName
	if patch.DisplayName != nil {
		nextDisplayName = *patch.DisplayName
	}
	nextRoleName := currentRoleName
	nextRoleID := currentRoleID
	if patch.Role != nil && *patch.Role != currentRoleName {
		if err := tx.QueryRowContext(ctx, `select id from roles where name = ? limit 1`, *patch.Role).Scan(&nextRoleID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.ManagedUser{}, fmt.Errorf("%w: unknown role %q", service.ErrValidationFailed, *patch.Role)
			}
			return model.ManagedUser{}, fmt.Errorf("lookup target role: %w", err)
		}
		nextRoleName = *patch.Role
	}
	nextAccessMode := currentAccessMode
	if patch.AccessMode != nil {
		nextAccessMode = *patch.AccessMode
	}
	if nextRoleName == "admin" {
		if patch.AccessMode != nil && *patch.AccessMode == model.AccessModeScoped {
			return model.ManagedUser{}, fmt.Errorf("%w: admin accounts must use global accessMode", service.ErrValidationFailed)
		}
		nextAccessMode = model.AccessModeGlobal
	}
	nextActive := currentActive
	if patch.IsActive != nil {
		nextActive = *patch.IsActive
	}

	// Enforce last-active-admin protection atomically inside the transaction.
	losingActiveAdmin := currentRoleName == "admin" && currentActive && (nextRoleName != "admin" || !nextActive)
	if losingActiveAdmin {
		var otherAdminID uint64
		err := tx.QueryRowContext(ctx, `
			select u.id
			from users u
			join roles r on r.id = u.role_id
			where r.name = 'admin' and u.is_active = 1 and u.id <> ?
			order by u.id asc
			limit 1
			for update`, targetUserID).Scan(&otherAdminID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.ManagedUser{}, service.ErrLastAdminProtected
			}
			return model.ManagedUser{}, fmt.Errorf("lock other active admin: %w", err)
		}
	}

	rotateAuthVersion := nextRoleID != currentRoleID || nextActive != currentActive || patch.PasswordHash != nil

	setClauses := []string{"display_name = ?", "role_id = ?", "access_mode = ?", "is_active = ?"}
	activeFlag := 0
	if nextActive {
		activeFlag = 1
	}
	args := []any{nextDisplayName, nextRoleID, nextAccessMode, activeFlag}
	if patch.PasswordHash != nil {
		setClauses = append(setClauses, "password_hash = ?")
		args = append(args, *patch.PasswordHash)
	}
	if rotateAuthVersion {
		setClauses = append(setClauses, "authorization_version = authorization_version + 1")
	}
	args = append(args, targetUserID)

	if _, err := tx.ExecContext(ctx, "update users set "+strings.Join(setClauses, ", ")+" where id = ?", args...); err != nil {
		return model.ManagedUser{}, fmt.Errorf("update managed user: %w", err)
	}

	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, 0, "user.updated", "success", changes); err != nil {
		return model.ManagedUser{}, err
	}

	var mfaEnabledInt int
	if err := tx.QueryRowContext(ctx, `select coalesce((select enabled from user_mfa_totp where user_id = ?), 0)`, targetUserID).Scan(&mfaEnabledInt); err != nil {
		return model.ManagedUser{}, fmt.Errorf("query target user mfa enabled: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.ManagedUser{}, fmt.Errorf("commit update user tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)

	return model.ManagedUser{
		ID:          targetUserID,
		Email:       currentEmail,
		DisplayName: nextDisplayName,
		AvatarKey:   currentAvatarKey,
		Role:        nextRoleName,
		AccessMode:  nextAccessMode,
		IsActive:    nextActive,
		MFAEnabled:  mfaEnabledInt != 0,
		CreatedAt:   createdAt.UTC(),
	}, nil
}

// UpdateOwnProfileWithAudit updates the operator's own display_name and/or
// avatar_key inside a transaction and records a non-secret user.profile_updated
// audit event without bumping authorization_version.
func (r *UserRepository) UpdateOwnProfileWithAudit(
	ctx context.Context,
	userID uint64,
	displayName, avatarKey *string,
	changes []model.AuditChange,
) (model.UserProfileResponse, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.UserProfileResponse{}, fmt.Errorf("begin update own profile tx: %w", err)
	}
	defer tx.Rollback()

	var (
		email       string
		curName     string
		curAvatar   string
		roleName    string
		mfaEnabledI int
	)
	err = tx.QueryRowContext(ctx, `
		select u.email, u.display_name, u.avatar_key, roles.name, coalesce(m.enabled, 0)
		from users u
		join roles on roles.id = u.role_id
		left join user_mfa_totp m on m.user_id = u.id
		where u.id = ? and u.is_active = 1
		for update`, userID).Scan(&email, &curName, &curAvatar, &roleName, &mfaEnabledI)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.UserProfileResponse{}, service.ErrUserNotFound
		}
		return model.UserProfileResponse{}, fmt.Errorf("lock user for profile update: %w", err)
	}

	nextName := curName
	if displayName != nil {
		nextName = *displayName
	}
	nextAvatar := curAvatar
	if avatarKey != nil {
		nextAvatar = *avatarKey
	}

	if nextName != curName || nextAvatar != curAvatar {
		if _, err := tx.ExecContext(ctx, `
			update users
			set display_name = ?, avatar_key = ?
			where id = ?`, nextName, nextAvatar, userID); err != nil {
			return model.UserProfileResponse{}, fmt.Errorf("update own profile: %w", err)
		}
		if len(changes) > 0 {
			if err := insertAuditEventWithChanges(ctx, tx, userID, 0, "user.profile_updated", "success", changes); err != nil {
				return model.UserProfileResponse{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return model.UserProfileResponse{}, fmt.Errorf("commit update own profile tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)

	return model.UserProfileResponse{
		UserID:      userID,
		Email:       email,
		DisplayName: nextName,
		AvatarKey:   nextAvatar,
		Role:        roleName,
		MFAEnabled:  mfaEnabledI != 0,
	}, nil
}

// RevokeUserSessionsWithAudit bumps authorization_version and writes an atomic audit event.
func (r *UserRepository) RevokeUserSessionsWithAudit(ctx context.Context, actorUserID, targetUserID uint64, eventType string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin revoke sessions tx: %w", err)
	}
	defer tx.Rollback()

	var email string
	if err := tx.QueryRowContext(ctx, `select email from users where id = ? for update`, targetUserID).Scan(&email); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrUserNotFound
		}
		return fmt.Errorf("lock user for session revocation: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		update users
		set authorization_version = authorization_version + 1
		where id = ?`, targetUserID); err != nil {
		return fmt.Errorf("bump authorization version: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: email, After: email},
		{Field: "user.sessionsRevoked", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, 0, eventType, "success", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit revoke sessions tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

// ChangeOwnPasswordWithAudit replaces password_hash, bumps authorization_version,
// and records a non-secret audit event in one transaction.
func (r *UserRepository) ChangeOwnPasswordWithAudit(ctx context.Context, userID uint64, newPasswordHash string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin change password tx: %w", err)
	}
	defer tx.Rollback()

	var email string
	if err := tx.QueryRowContext(ctx, `select email from users where id = ? and is_active = 1 for update`, userID).Scan(&email); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrInvalidCredentials
		}
		return fmt.Errorf("lock user for password change: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		update users
		set password_hash = ?, authorization_version = authorization_version + 1
		where id = ?`, newPasswordHash, userID); err != nil {
		return fmt.Errorf("update password hash: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: email, After: email},
		{Field: "user.passwordChanged", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertAuditEventWithChanges(ctx, tx, userID, 0, "user.password_changed", "success", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit change password tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

// SyncOIDCUserRoleWithAudit updates a pre-provisioned active user's role when
// OIDC group-to-role sync resolves a different role. It enforces the
// last-active-admin safeguard atomically under row locks, bumps
// authorization_version, and records an atomic auth.oidc.role_synced audit event.
// Missing or disabled users fail closed with ErrInvalidCredentials.
func (r *UserRepository) SyncOIDCUserRoleWithAudit(
	ctx context.Context,
	email, desiredRole string,
) (bool, string, uint64, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", 0, fmt.Errorf("begin oidc role sync tx: %w", err)
	}
	defer tx.Rollback()

	var (
		userID          uint64
		canonicalEmail  string
		currentRoleID   uint64
		currentRoleName string
		activeInt       int
	)
	err = tx.QueryRowContext(ctx, `
		select u.id, u.email, u.role_id, roles.name, u.is_active
		from users u
		join roles on roles.id = u.role_id
		where lower(u.email) = lower(?)
		for update`, email).Scan(
		&userID, &canonicalEmail, &currentRoleID, &currentRoleName, &activeInt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, "", 0, service.ErrInvalidCredentials
		}
		return false, "", 0, fmt.Errorf("lock user for oidc role sync: %w", err)
	}
	if activeInt == 0 {
		return false, "", 0, service.ErrInvalidCredentials
	}
	if currentRoleName == desiredRole {
		return false, currentRoleName, userID, nil
	}

	var nextRoleID uint64
	if err := tx.QueryRowContext(ctx, `select id from roles where name = ? limit 1`, desiredRole).Scan(&nextRoleID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, currentRoleName, userID, fmt.Errorf("%w: unknown role %q", service.ErrValidationFailed, desiredRole)
		}
		return false, currentRoleName, userID, fmt.Errorf("lookup target role: %w", err)
	}

	if currentRoleName == "admin" && desiredRole != "admin" {
		var otherAdminID uint64
		err := tx.QueryRowContext(ctx, `
			select u.id
			from users u
			join roles r on r.id = u.role_id
			where r.name = 'admin' and u.is_active = 1 and u.id <> ?
			order by u.id asc
			limit 1
			for update`, userID).Scan(&otherAdminID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, currentRoleName, userID, service.ErrLastAdminProtected
			}
			return false, currentRoleName, userID, fmt.Errorf("lock other active admin: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		update users
		set role_id = ?, authorization_version = authorization_version + 1
		where id = ?`, nextRoleID, userID); err != nil {
		return false, currentRoleName, userID, fmt.Errorf("update user role via oidc sync: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "user.email", Operation: model.AuditChangeUpdate, Before: canonicalEmail, After: canonicalEmail},
		{Field: "user.role", Operation: model.AuditChangeUpdate, Before: currentRoleName, After: desiredRole},
	}
	if err := insertAuditEventWithChanges(ctx, tx, userID, 0, "auth.oidc.role_synced", "succeeded", changes); err != nil {
		return false, currentRoleName, userID, err
	}

	if err := tx.Commit(); err != nil {
		return false, currentRoleName, userID, fmt.Errorf("commit oidc role sync tx: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return true, desiredRole, userID, nil
}

// ReadinessChecker verifies live control-plane MySQL connectivity and ensures
// applied goose schema migrations match the embedded migration head.
type ReadinessChecker struct {
	db              *sql.DB
	expectedVersion int64
}

// NewReadinessChecker creates a readiness checker bound to db and expectedVersion.
func NewReadinessChecker(db *sql.DB, expectedVersion int64) *ReadinessChecker {
	return &ReadinessChecker{db: db, expectedVersion: expectedVersion}
}

// Check verifies MySQL ping and schema version without leaking DSNs or raw SQL errors.
func (c *ReadinessChecker) Check(ctx context.Context) (model.ReadinessResponse, bool) {
	if c == nil || c.db == nil {
		return model.ReadinessResponse{
			Status: "ready",
		}, true
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if err := c.db.PingContext(checkCtx); err != nil {
		return model.ReadinessResponse{
			Status:                "not_ready",
			Reason:                "database_unavailable",
			ExpectedSchemaVersion: c.expectedVersion,
		}, false
	}

	var currentVersion int64
	if err := c.db.QueryRowContext(checkCtx, `select coalesce(max(version_id), 0) from goose_db_version where is_applied = 1`).Scan(&currentVersion); err != nil {
		return model.ReadinessResponse{
			Status:                "not_ready",
			Reason:                "schema_check_failed",
			ExpectedSchemaVersion: c.expectedVersion,
		}, false
	}

	if c.expectedVersion > 0 && currentVersion < c.expectedVersion {
		return model.ReadinessResponse{
			Status:                "not_ready",
			Reason:                "schema_outdated",
			SchemaVersion:         currentVersion,
			ExpectedSchemaVersion: c.expectedVersion,
		}, false
	}

	return model.ReadinessResponse{
		Status:                "ready",
		SchemaVersion:         currentVersion,
		ExpectedSchemaVersion: c.expectedVersion,
	}, true
}

func isMySQLDuplicateKey(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}
