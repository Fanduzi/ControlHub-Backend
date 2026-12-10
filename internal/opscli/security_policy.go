package opscli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/fan/controlhub/internal/model"
)

const securityPolicyAuditEventType = "security_policy.updated"

// ResetSecurityPolicyResult summarizes one break-glass `controlhub security-policy reset` run.
type ResetSecurityPolicyResult struct {
	PreviousRequireMFAForAdmins           bool
	PreviousRequireMFAForProductionAccess bool
	PreviousRequireMFAForAllUsers         bool
}

// RunResetSecurityPolicy executes a single-transaction break-glass reset of the
// singleton security_policies row (id=1), setting all three MFA enforcement
// flags to false and recording an attributed CLI security_policy.updated audit.
func RunResetSecurityPolicy(ctx context.Context, db *sql.DB) (ResetSecurityPolicyResult, error) {
	if db == nil {
		return ResetSecurityPolicyResult{}, errors.New("database handle is required")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ResetSecurityPolicyResult{}, fmt.Errorf("begin security-policy reset tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevAdmins, prevProd, prevAll int
	err = tx.QueryRowContext(ctx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users
		from security_policies
		where id = 1
		for update
	`).Scan(&prevAdmins, &prevProd, &prevAll)
	if errors.Is(err, sql.ErrNoRows) {
		if _, insErr := tx.ExecContext(ctx, `
			insert into security_policies (id, require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users)
			values (1, 0, 0, 0)
		`); insErr != nil {
			return ResetSecurityPolicyResult{}, fmt.Errorf("seed singleton security policy: %w", insErr)
		}
	} else if err != nil {
		return ResetSecurityPolicyResult{}, fmt.Errorf("read security policy for reset: %w", err)
	} else {
		if _, err := tx.ExecContext(ctx, `
			update security_policies
			set require_mfa_for_admins = 0,
			    require_mfa_for_production_access = 0,
			    require_mfa_for_all_users = 0,
			    updated_by_user_id = null
			where id = 1
		`); err != nil {
			return ResetSecurityPolicyResult{}, fmt.Errorf("reset security policy flags: %w", err)
		}
	}

	changes := []model.AuditChange{
		{Field: "securityPolicy.requireMfaForAdmins", Operation: model.AuditChangeUpdate, Before: prevAdmins != 0, After: false},
		{Field: "securityPolicy.requireMfaForProductionAccess", Operation: model.AuditChangeUpdate, Before: prevProd != 0, After: false},
		{Field: "securityPolicy.requireMfaForAllUsers", Operation: model.AuditChangeUpdate, Before: prevAll != 0, After: false},
		{Field: "source", Operation: model.AuditChangeAdd, After: "cli"},
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		return ResetSecurityPolicyResult{}, fmt.Errorf("marshal security-policy reset audit: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (null, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, securityPolicyAuditEventType, string(encoded)); err != nil {
		return ResetSecurityPolicyResult{}, fmt.Errorf("insert security_policy.updated audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return ResetSecurityPolicyResult{}, fmt.Errorf("commit security-policy reset tx: %w", err)
	}

	return ResetSecurityPolicyResult{
		PreviousRequireMFAForAdmins:           prevAdmins != 0,
		PreviousRequireMFAForProductionAccess: prevProd != 0,
		PreviousRequireMFAForAllUsers:         prevAll != 0,
	}, nil
}

// PrintSecurityPolicyResetReport writes a secret-free summary of a break-glass reset.
func PrintSecurityPolicyResetReport(w io.Writer, res ResetSecurityPolicyResult) {
	fmt.Fprintln(w, "security-policy reset")
	fmt.Fprintf(w, "  requireMfaForAdmins:           %t -> false\n", res.PreviousRequireMFAForAdmins)
	fmt.Fprintf(w, "  requireMfaForProductionAccess: %t -> false\n", res.PreviousRequireMFAForProductionAccess)
	fmt.Fprintf(w, "  requireMfaForAllUsers:         %t -> false\n", res.PreviousRequireMFAForAllUsers)
}
