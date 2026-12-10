// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/service"
)

type MachinePrincipalRepository struct {
	db        *sql.DB
	readModel *readmodel.Store
}

func NewMachinePrincipalRepository(db *sql.DB) *MachinePrincipalRepository {
	return &MachinePrincipalRepository{db: db}
}

// WithReadModel attaches the RCU control-plane store for MarkUsed write
// debouncing (avoiding per-request InnoDB write locks on last_used_at).
// FindCredential intentionally reads live unique-index SQL so external CLI/SQL
// owner deactivation or cross-replica revocation fails closed with 0 ms lag.
func (r *MachinePrincipalRepository) WithReadModel(store *readmodel.Store) *MachinePrincipalRepository {
	r.readModel = store
	return r
}

func (r *MachinePrincipalRepository) List(ctx context.Context) ([]model.MachinePrincipalListItem, error) {
	return r.list(ctx, nil)
}

func (r *MachinePrincipalRepository) ListOwned(ctx context.Context, ownerUserID uint64) ([]model.MachinePrincipalListItem, error) {
	return r.list(ctx, &ownerUserID)
}

func (r *MachinePrincipalRepository) list(ctx context.Context, ownerUserID *uint64) ([]model.MachinePrincipalListItem, error) {
	query := `SELECT p.id, p.name, p.created_by_user_id, p.owner_user_id, p.created_at,
		c.id, c.scopes, c.created_at, c.expires_at, c.last_used_at, c.revoked_at,
		p.owner_user_id IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM users u WHERE u.id=p.owner_user_id AND u.is_active=1
			AND u.authorization_version=p.owner_authorization_version
		) AS owner_invalidated
		FROM machine_principals p
		LEFT JOIN machine_principal_credentials c ON c.machine_principal_id = p.id`
	args := []any{}
	if ownerUserID != nil {
		query += ` WHERE p.owner_user_id = ?`
		args = append(args, *ownerUserID)
	}
	query += ` ORDER BY p.id, c.id`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]model.MachinePrincipalListItem, 0)
	var current *model.MachinePrincipalListItem
	for rows.Next() {
		var item model.MachinePrincipalListItem
		var owner sql.Null[uint64]
		var credentialID sql.Null[uint64]
		var scopesRaw []byte
		var credentialCreatedAt, expiresAt, lastUsedAt, revokedAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.Name, &item.CreatedByUserID, &owner, &item.CreatedAt,
			&credentialID, &scopesRaw, &credentialCreatedAt, &expiresAt, &lastUsedAt, &revokedAt, &item.OwnerInvalidated); err != nil {
			return nil, err
		}
		if owner.Valid {
			ownerID := owner.V
			item.OwnerUserID = &ownerID
		}
		if current == nil || current.ID != item.ID {
			item.Credentials = make([]model.MachineCredentialLifecycle, 0)
			items = append(items, item)
			current = &items[len(items)-1]
		}
		if credentialID.Valid {
			credential := model.MachineCredentialLifecycle{ID: credentialID.V, CreatedAt: credentialCreatedAt.Time, ExpiresAt: expiresAt.Time}
			if len(scopesRaw) > 0 {
				var scopes []model.MachineScope
				if err := json.Unmarshal(scopesRaw, &scopes); err != nil {
					return nil, fmt.Errorf("decode machine credential scopes: %w", err)
				}
				if len(scopes) > 0 {
					scopes, err = model.NormalizeMachineScopes(scopes)
					if err != nil {
						return nil, fmt.Errorf("validate stored machine credential scopes: %w", err)
					}
					credential.Scopes = scopes
				}
			}
			if lastUsedAt.Valid {
				usedAt := lastUsedAt.Time
				credential.LastUsedAt = &usedAt
			}
			if revokedAt.Valid {
				revoked := revokedAt.Time
				credential.RevokedAt = &revoked
			}
			current.Credentials = append(current.Credentials, credential)
		}
	}
	return items, rows.Err()
}

func (r *MachinePrincipalRepository) Create(ctx context.Context, actorID uint64, name string, credential service.MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	return r.create(ctx, actorID, nil, name, credential)
}

// CreateOwned records a credential whose principal belongs to one person.
func (r *MachinePrincipalRepository) CreateOwned(ctx context.Context, ownerUserID uint64, name string, credential service.MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	return r.create(ctx, ownerUserID, &ownerUserID, name, credential)
}

func (r *MachinePrincipalRepository) create(ctx context.Context, actorID uint64, ownerUserID *uint64, name string, credential service.MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("begin machine principal create: %w", err)
	}
	defer tx.Rollback()

	var ownerArg, ownerVersionArg any
	if ownerUserID != nil {
		// A personal token is issued only for a currently active owner; the
		// captured version is what kills it after deactivation or role change.
		var version uint64
		if err := tx.QueryRowContext(ctx, `SELECT authorization_version FROM users WHERE id = ? AND is_active = 1`, *ownerUserID).Scan(&version); err != nil {
			return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("personal token owner is not active: %w", err)
		}
		ownerArg, ownerVersionArg = *ownerUserID, version
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO machine_principals (name, created_by_user_id, owner_user_id, owner_authorization_version, created_at) VALUES (?, ?, ?, ?, ?)`, name, actorID, ownerArg, ownerVersionArg, credential.CreatedAt)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("insert machine principal: %w", err)
	}
	principalID, err := result.LastInsertId()
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("machine principal last insert id: %w", err)
	}
	stored, err := insertMachineCredential(ctx, tx, uint64(principalID), actorID, credential)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, err
	}
	if err := insertMachinePrincipalAudit(ctx, tx, actorID, "machine_principal.created", []model.AuditChange{
		{Field: "machine_principal_id", Operation: model.AuditChangeAdd, After: uint64(principalID)},
		{Field: "credential_id", Operation: model.AuditChangeAdd, After: stored.ID},
		{Field: "scopes", Operation: model.AuditChangeAdd, After: stored.Scopes},
		{Field: "expires_at", Operation: model.AuditChangeAdd, After: stored.ExpiresAt},
	}); err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("commit machine principal create: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	principal := model.MachinePrincipal{ID: uint64(principalID), Name: name, CreatedByUserID: actorID, OwnerUserID: ownerUserID, CreatedAt: credential.CreatedAt}
	if ownerVersionArg != nil {
		version := ownerVersionArg.(uint64)
		principal.OwnerAuthorizationVersion = &version
	}
	return principal, stored, nil
}

func (r *MachinePrincipalRepository) Rotate(ctx context.Context, actorID, oldCredentialID uint64, credential service.MachineCredentialInsert) (model.MachinePrincipal, model.MachineCredential, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("begin machine credential rotation: %w", err)
	}
	defer tx.Rollback()

	var principal model.MachinePrincipal
	var ownerID sql.Null[uint64]
	var ownerVersion sql.Null[uint64]
	var catalogCredential bool
	err = tx.QueryRowContext(ctx, `SELECT p.id, p.name, p.created_by_user_id, p.owner_user_id, p.owner_authorization_version, p.created_at,
		JSON_CONTAINS(c.scopes, JSON_QUOTE(?))
		FROM machine_principal_credentials c
		JOIN machine_principals p ON p.id = c.machine_principal_id
		WHERE c.id = ? FOR UPDATE`, model.MachineScopeCatalogSync, oldCredentialID).
		Scan(&principal.ID, &principal.Name, &principal.CreatedByUserID, &ownerID, &ownerVersion, &principal.CreatedAt, &catalogCredential)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("find machine credential for rotation: %w", err)
	}
	// An overlapping credential must preserve the source that owns this principal's scan state.
	if catalogCredential != slices.Contains(credential.Scopes, model.MachineScopeCatalogSync) {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("%w: rotation must preserve catalog sync scope", service.ErrMachinePrincipalValidation)
	}
	if ownerID.Valid {
		owner := ownerID.V
		principal.OwnerUserID = &owner
	}
	if ownerVersion.Valid {
		version := ownerVersion.V
		principal.OwnerAuthorizationVersion = &version
	}
	stored, err := insertMachineCredential(ctx, tx, principal.ID, actorID, credential)
	if err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, err
	}
	if err := insertMachinePrincipalAudit(ctx, tx, actorID, "machine_credential.rotated", []model.AuditChange{
		{Field: "machine_principal_id", Operation: model.AuditChangeUpdate, Before: principal.ID, After: principal.ID},
		{Field: "credential_id", Operation: model.AuditChangeAdd, After: stored.ID},
		{Field: "rotated_from_credential_id", Operation: model.AuditChangeAdd, After: oldCredentialID},
		{Field: "scopes", Operation: model.AuditChangeAdd, After: stored.Scopes},
		{Field: "expires_at", Operation: model.AuditChangeAdd, After: stored.ExpiresAt},
	}); err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.MachinePrincipal{}, model.MachineCredential{}, fmt.Errorf("commit machine credential rotation: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return principal, stored, nil
}

func (r *MachinePrincipalRepository) Revoke(ctx context.Context, actorID, credentialID uint64, revokedAt time.Time) error {
	return r.revoke(ctx, actorID, credentialID, revokedAt)
}

// RevokeOwned revokes only a credential whose principal is owned by ownerUserID.
func (r *MachinePrincipalRepository) RevokeOwned(ctx context.Context, ownerUserID, credentialID uint64, revokedAt time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin machine credential revoke: %w", err)
	}
	defer tx.Rollback()
	var owned uint64
	if err := tx.QueryRowContext(ctx, `SELECT p.id FROM machine_principal_credentials c
		JOIN machine_principals p ON p.id = c.machine_principal_id
		WHERE c.id = ? AND p.owner_user_id = ? FOR UPDATE`, credentialID, ownerUserID).Scan(&owned); err != nil {
		return err
	}
	return r.applyRevoke(ctx, tx, ownerUserID, credentialID, revokedAt)
}

func (r *MachinePrincipalRepository) revoke(ctx context.Context, actorID, credentialID uint64, revokedAt time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin machine credential revoke: %w", err)
	}
	defer tx.Rollback()
	return r.applyRevoke(ctx, tx, actorID, credentialID, revokedAt)
}

// applyRevoke flips the credential, writes the audit row and commits. Both the
// administrator path and the ownership-checked path share it so their evidence
// cannot drift.
func (r *MachinePrincipalRepository) applyRevoke(ctx context.Context, tx *sql.Tx, actorID, credentialID uint64, revokedAt time.Time) error {
	result, err := tx.ExecContext(ctx, `UPDATE machine_principal_credentials SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, revokedAt, credentialID)
	if err := requireMachineCredentialRow(result, err); err != nil {
		return err
	}
	if err := insertMachinePrincipalAudit(ctx, tx, actorID, "machine_credential.revoked", []model.AuditChange{
		{Field: "credential_id", Operation: model.AuditChangeUpdate, Before: credentialID, After: credentialID},
		{Field: "revoked_at", Operation: model.AuditChangeAdd, After: revokedAt},
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit machine credential revoke: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

func (r *MachinePrincipalRepository) FindCredential(ctx context.Context, lookupID string) (service.MachineCredentialAuthentication, error) {
	var auth service.MachineCredentialAuthentication
	var scopes, hash []byte
	var ownerID, ownerVersion, ownerCurrentVersion sql.Null[uint64]
	var ownerActive sql.NullBool
	var ownerRole, ownerAccessMode sql.NullString
	var ownerMFAEnabled, reqAdmins, reqProd, reqAll sql.NullInt64
	err := r.db.QueryRowContext(ctx, `SELECT p.id, p.name, p.created_by_user_id, p.created_at,
		p.owner_user_id, p.owner_authorization_version, u.is_active, u.authorization_version,
		r.name, u.access_mode, coalesce(m.enabled, 0),
		coalesce(sp.require_mfa_for_admins, 0),
		coalesce(sp.require_mfa_for_production_access, 0),
		coalesce(sp.require_mfa_for_all_users, 0),
		c.id, c.machine_principal_id, c.lookup_id, c.scopes, c.expires_at,
		c.last_used_at, c.revoked_at, c.rotated_from_credential_id, c.created_at, c.secret_hash
		FROM machine_principal_credentials c
		JOIN machine_principals p ON p.id = c.machine_principal_id
		LEFT JOIN users u ON u.id = p.owner_user_id
		LEFT JOIN roles r ON r.id = u.role_id
		LEFT JOIN user_mfa_totp m ON m.user_id = u.id
		LEFT JOIN security_policies sp ON sp.id = 1
		WHERE c.lookup_id = ?`, lookupID).Scan(
		&auth.Principal.ID, &auth.Principal.Name, &auth.Principal.CreatedByUserID, &auth.Principal.CreatedAt,
		&ownerID, &ownerVersion, &ownerActive, &ownerCurrentVersion,
		&ownerRole, &ownerAccessMode, &ownerMFAEnabled,
		&reqAdmins, &reqProd, &reqAll,
		&auth.Credential.ID, &auth.Credential.MachinePrincipalID, &auth.Credential.LookupID, &scopes, &auth.Credential.ExpiresAt,
		&auth.Credential.LastUsedAt, &auth.Credential.RevokedAt, &auth.Credential.RotatedFromCredentialID, &auth.Credential.CreatedAt, &hash,
	)
	if err != nil {
		return service.MachineCredentialAuthentication{}, err
	}
	auth.OwnerSecurityPolicy = model.SecurityPolicy{
		RequireMFAForAdmins:           reqAdmins.Valid && reqAdmins.Int64 != 0,
		RequireMFAForProductionAccess: reqProd.Valid && reqProd.Int64 != 0,
		RequireMFAForAllUsers:         reqAll.Valid && reqAll.Int64 != 0,
		AppliesToLocalPasswordLogins:  true,
	}
	if ownerID.Valid {
		owner := ownerID.V
		auth.Principal.OwnerUserID = &owner
		if ownerVersion.Valid {
			version := ownerVersion.V
			auth.Principal.OwnerAuthorizationVersion = &version
		}
		// A missing user row (deleted owner) is inactive by construction.
		auth.OwnerActive = ownerActive.Valid && ownerActive.Bool
		if ownerCurrentVersion.Valid {
			auth.OwnerCurrentAuthorizationVersion = ownerCurrentVersion.V
		}
		auth.OwnerRole = ownerRole.String
		auth.OwnerAccessMode = ownerAccessMode.String
		if auth.OwnerAccessMode == "" {
			auth.OwnerAccessMode = model.AccessModeGlobal
		}
		auth.OwnerMFAEnrolled = ownerMFAEnabled.Valid && ownerMFAEnabled.Int64 != 0
		if auth.OwnerRole == "admin" || auth.OwnerAccessMode != model.AccessModeScoped {
			auth.OwnerAccessScope = model.UnrestrictedAccessScope()
		} else {
			scope, scopeErr := loadUserAccessScope(ctx, r.db, owner)
			if scopeErr != nil {
				return service.MachineCredentialAuthentication{}, scopeErr
			}
			auth.OwnerAccessScope = scope
		}
	} else {
		auth.OwnerAccessScope = model.UnrestrictedAccessScope()
	}
	if len(hash) != sha256.Size {
		return service.MachineCredentialAuthentication{}, fmt.Errorf("invalid stored machine credential hash")
	}
	copy(auth.SecretHash[:], hash)
	if err := json.Unmarshal(scopes, &auth.Credential.Scopes); err != nil {
		return service.MachineCredentialAuthentication{}, fmt.Errorf("decode machine credential scopes: %w", err)
	}
	auth.Credential.Scopes, err = model.NormalizeMachineScopes(auth.Credential.Scopes)
	if err != nil {
		return service.MachineCredentialAuthentication{}, fmt.Errorf("validate stored machine credential scopes: %w", err)
	}
	return auth, nil
}

// OwnerOfCredential reports the personal owner of a credential, or nil for an
// administrator service principal. A missing credential returns sql.ErrNoRows.
func (r *MachinePrincipalRepository) OwnerOfCredential(ctx context.Context, credentialID uint64) (*uint64, error) {
	var owner sql.Null[uint64]
	if err := r.db.QueryRowContext(ctx, `SELECT p.owner_user_id
		FROM machine_principal_credentials c
		JOIN machine_principals p ON p.id = c.machine_principal_id
		WHERE c.id = ?`, credentialID).Scan(&owner); err != nil {
		return nil, err
	}
	if !owner.Valid {
		return nil, nil
	}
	value := owner.V
	return &value, nil
}

func (r *MachinePrincipalRepository) MarkUsed(ctx context.Context, credentialID uint64, usedAt time.Time) error {
	if r.readModel != nil && !r.readModel.ShouldPersistMarkUsed(credentialID, usedAt) {
		return nil
	}
	result, err := r.db.ExecContext(ctx, `UPDATE machine_principal_credentials SET last_used_at = ?
		WHERE id = ? AND revoked_at IS NULL AND expires_at > ?`, usedAt, credentialID, usedAt)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 0 {
		if r.readModel != nil {
			r.readModel.RecordMarkUsed(credentialID, usedAt)
		}
		return nil
	}
	var active bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM machine_principal_credentials
		WHERE id = ? AND revoked_at IS NULL AND expires_at > ?)`, credentialID, usedAt).Scan(&active); err != nil {
		return err
	}
	if !active {
		return sql.ErrNoRows
	}
	if r.readModel != nil {
		r.readModel.RecordMarkUsed(credentialID, usedAt)
	}
	return nil
}

func insertMachineCredential(ctx context.Context, tx *sql.Tx, principalID, actorID uint64, credential service.MachineCredentialInsert) (model.MachineCredential, error) {
	scopes, err := json.Marshal(credential.Scopes)
	if err != nil {
		return model.MachineCredential{}, fmt.Errorf("marshal machine credential scopes: %w", err)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO machine_principal_credentials
		(machine_principal_id, lookup_id, secret_hash, scopes, expires_at, rotated_from_credential_id, created_by_user_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, principalID, credential.LookupID, credential.SecretHash[:], string(scopes), credential.ExpiresAt, credential.RotatedFromCredentialID, actorID, credential.CreatedAt)
	if err != nil {
		return model.MachineCredential{}, fmt.Errorf("insert machine credential: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.MachineCredential{}, fmt.Errorf("machine credential last insert id: %w", err)
	}
	return model.MachineCredential{
		ID: uint64(id), MachinePrincipalID: principalID, LookupID: credential.LookupID,
		Scopes: append([]model.MachineScope(nil), credential.Scopes...), ExpiresAt: credential.ExpiresAt,
		RotatedFromCredentialID: credential.RotatedFromCredentialID, CreatedAt: credential.CreatedAt,
	}, nil
}

func insertMachinePrincipalAudit(ctx context.Context, tx *sql.Tx, actorID uint64, eventType string, changes []model.AuditChange) error {
	raw, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal machine principal audit changes: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events (actor_user_id, target_resource_id, event_type, result, changes)
		VALUES (?, NULL, ?, ?, ?)`, actorID, eventType, "success", string(raw))
	if err != nil {
		return fmt.Errorf("insert machine principal audit: %w", err)
	}
	return nil
}

func requireMachineCredentialRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

var _ service.MachinePrincipalRepository = (*MachinePrincipalRepository)(nil)
