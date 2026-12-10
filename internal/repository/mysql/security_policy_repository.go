package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// SecurityPolicyRepository reads and updates the singleton security_policies
// row (id = 1) directly on live MySQL (never cached in the RCU snapshot) so
// MFA enforcement tightening takes effect with 0 ms staleness across replicas.
type SecurityPolicyRepository struct {
	db *sql.DB
}

// NewSecurityPolicyRepository constructs a MySQL-backed SecurityPolicyRepository.
func NewSecurityPolicyRepository(db *sql.DB) *SecurityPolicyRepository {
	return &SecurityPolicyRepository{db: db}
}

// GetSecurityPolicy reads the live singleton security_policies row (id = 1).
func (r *SecurityPolicyRepository) GetSecurityPolicy(ctx context.Context) (model.SecurityPolicy, error) {
	if r == nil || r.db == nil {
		return model.SecurityPolicy{AppliesToLocalPasswordLogins: true}, nil
	}
	var (
		p         model.SecurityPolicy
		admins    int
		prod      int
		allUsers  int
		updatedBy sql.Null[uint64]
		updatedAt sql.NullTime
	)
	err := r.db.QueryRowContext(ctx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users,
		       updated_by_user_id, updated_at
		from security_policies
		where id = 1
	`).Scan(&admins, &prod, &allUsers, &updatedBy, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.SecurityPolicy{AppliesToLocalPasswordLogins: true}, nil
		}
		return model.SecurityPolicy{}, fmt.Errorf("get security policy: %w", err)
	}
	p.RequireMFAForAdmins = admins != 0
	p.RequireMFAForProductionAccess = prod != 0
	p.RequireMFAForAllUsers = allUsers != 0
	p.AppliesToLocalPasswordLogins = true
	if updatedBy.Valid {
		v := updatedBy.V
		p.UpdatedByUserID = &v
	}
	if updatedAt.Valid {
		t := updatedAt.Time.UTC()
		p.UpdatedAt = &t
	}
	return p, nil
}

// IsUserMFAEnrolled reads live user_mfa_totp.enabled for userID.
func (r *SecurityPolicyRepository) IsUserMFAEnrolled(ctx context.Context, userID uint64) (bool, error) {
	if r == nil || r.db == nil || userID == 0 {
		return false, nil
	}
	var enabled int
	err := r.db.QueryRowContext(ctx, `select enabled from user_mfa_totp where user_id = ?`, userID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check user mfa enrollment: %w", err)
	}
	return enabled != 0, nil
}

// UpdateSecurityPolicyWithAudit atomically updates the singleton row and writes
// a security_policy.updated audit event in one MySQL transaction.
func (r *SecurityPolicyRepository) UpdateSecurityPolicyWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.UpdateSecurityPolicyRequest,
) (model.SecurityPolicy, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.SecurityPolicy{}, fmt.Errorf("begin update security policy tx: %w", err)
	}
	defer tx.Rollback()

	var (
		prevAdmins, prevProd, prevAll int
	)
	err = tx.QueryRowContext(ctx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users
		from security_policies
		where id = 1
		for update
	`).Scan(&prevAdmins, &prevProd, &prevAll)
	if errors.Is(err, sql.ErrNoRows) {
		if _, insErr := tx.ExecContext(ctx, `
			insert into security_policies (id, require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users, updated_by_user_id)
			values (1, ?, ?, ?, ?)
		`, boolToInt(req.RequireMFAForAdmins), boolToInt(req.RequireMFAForProductionAccess), boolToInt(req.RequireMFAForAllUsers), nullableActorID(actorUserID)); insErr != nil {
			return model.SecurityPolicy{}, fmt.Errorf("insert security policy: %w", insErr)
		}
	} else if err != nil {
		return model.SecurityPolicy{}, fmt.Errorf("lock security policy: %w", err)
	} else {
		if _, updErr := tx.ExecContext(ctx, `
			update security_policies
			set require_mfa_for_admins = ?,
			    require_mfa_for_production_access = ?,
			    require_mfa_for_all_users = ?,
			    updated_by_user_id = ?,
			    updated_at = utc_timestamp()
			where id = 1
		`, boolToInt(req.RequireMFAForAdmins), boolToInt(req.RequireMFAForProductionAccess), boolToInt(req.RequireMFAForAllUsers), nullableActorID(actorUserID)); updErr != nil {
			return model.SecurityPolicy{}, fmt.Errorf("update security policy: %w", updErr)
		}
	}

	changes := []model.AuditChange{
		{Field: "securityPolicy.requireMfaForAdmins", Operation: model.AuditChangeUpdate, Before: prevAdmins != 0, After: req.RequireMFAForAdmins},
		{Field: "securityPolicy.requireMfaForProductionAccess", Operation: model.AuditChangeUpdate, Before: prevProd != 0, After: req.RequireMFAForProductionAccess},
		{Field: "securityPolicy.requireMfaForAllUsers", Operation: model.AuditChangeUpdate, Before: prevAll != 0, After: req.RequireMFAForAllUsers},
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		return model.SecurityPolicy{}, fmt.Errorf("marshal security policy audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, 'security_policy.updated', 'succeeded', ?, utc_timestamp())
	`, nullableActorID(actorUserID), string(encoded)); err != nil {
		return model.SecurityPolicy{}, fmt.Errorf("insert security_policy.updated audit event: %w", err)
	}

	var (
		saved     model.SecurityPolicy
		a, p, all int
		updatedBy sql.Null[uint64]
		updatedAt sql.NullTime
	)
	if err := tx.QueryRowContext(ctx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users,
		       updated_by_user_id, updated_at
		from security_policies
		where id = 1
	`).Scan(&a, &p, &all, &updatedBy, &updatedAt); err != nil {
		return model.SecurityPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SecurityPolicy{}, fmt.Errorf("commit update security policy tx: %w", err)
	}
	saved.RequireMFAForAdmins = a != 0
	saved.RequireMFAForProductionAccess = p != 0
	saved.RequireMFAForAllUsers = all != 0
	saved.AppliesToLocalPasswordLogins = true
	if updatedBy.Valid {
		v := updatedBy.V
		saved.UpdatedByUserID = &v
	}
	if updatedAt.Valid {
		t := updatedAt.Time.UTC()
		saved.UpdatedAt = &t
	}
	return saved, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

var _ service.SecurityPolicyRepository = (*SecurityPolicyRepository)(nil)
