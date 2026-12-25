package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type resolvedGovernanceScope struct {
	ResourceID      *uint64
	EnvironmentID   *uint64
	OwnerID         *uint64
	TeamID          *uint64
	EnvironmentTier *string
}

// resolveAndValidateGovernanceScopeTx resolves resource/team/environment/owner
// bindings, verifies cross-dimension consistency, and enforces live AccessScope
// on every supplied dimension without skipping checks when teamId or resourceId
// is present ([W1-P0-3]). Out-of-scope references return notFoundErr (404).
func resolveAndValidateGovernanceScopeTx(
	ctx context.Context,
	tx *sql.Tx,
	resourceID, envID, ownerID, teamID *uint64,
	notFoundErr error,
) (resolvedGovernanceScope, error) {
	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && scope.IsRestricted()

	resEnvID := envID
	resOwnerID := ownerID
	resTeamID := teamID

	if restricted {
		if resourceID == nil && envID == nil && ownerID == nil && teamID == nil {
			return resolvedGovernanceScope{}, service.ErrQueryCredentialForbidden
		}
		if teamID != nil && !scope.HasTeam(*teamID) {
			return resolvedGovernanceScope{}, notFoundErr
		}
		if (envID != nil || ownerID != nil) && !scope.MayAllowScopeDimensions(envID, ownerID) {
			return resolvedGovernanceScope{}, notFoundErr
		}
	}

	if resourceID != nil {
		resQuery := `select r.environment_id, r.owner_id from resources r where r.id = ? and r.archived_at is null`
		resArgs := []any{*resourceID}
		if pred, predArgs, isRestr := accessScopePredicate(ctx, "r"); isRestr {
			resQuery += " and (" + pred + ")"
			resArgs = append(resArgs, predArgs...)
		}
		var rEnv uint64
		var rOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&rEnv, &rOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return resolvedGovernanceScope{}, service.ErrResourceNotFound
			}
			return resolvedGovernanceScope{}, fmt.Errorf("resolve target resource: %w", err)
		}
		if resEnvID != nil && *resEnvID != rEnv {
			return resolvedGovernanceScope{}, fmt.Errorf("%w: scopeEnvironmentId does not match target resource environment", service.ErrValidationFailed)
		}
		resEnvID = &rEnv
		if rOwner.Valid && rOwner.V > 0 {
			if resOwnerID != nil && *resOwnerID != rOwner.V {
				return resolvedGovernanceScope{}, fmt.Errorf("%w: scopeOwnerId does not match target resource owner", service.ErrValidationFailed)
			}
			v := rOwner.V
			resOwnerID = &v
			if resTeamID == nil {
				var derivedTeam uint64
				if err := tx.QueryRowContext(ctx, `select id from teams where owner_id = ? and archived_at is null order by id asc limit 1`, v).Scan(&derivedTeam); err == nil {
					// Only auto-derive owner-bridged team for unrestricted callers or when
					// the scoped caller is an active member of that team (W2-10).
					if !restricted || scope.HasTeam(derivedTeam) {
						resTeamID = &derivedTeam
					}
				}
			}
		}
	}

	if resTeamID != nil {
		var teamOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, `select owner_id from teams where id = ? and archived_at is null`, *resTeamID).Scan(&teamOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return resolvedGovernanceScope{}, service.ErrTeamNotFound
			}
			return resolvedGovernanceScope{}, fmt.Errorf("resolve owning team: %w", err)
		}
		if teamOwner.Valid && teamOwner.V > 0 {
			if resOwnerID != nil && *resOwnerID != teamOwner.V {
				return resolvedGovernanceScope{}, fmt.Errorf("%w: scopeOwnerId does not match team owner", service.ErrValidationFailed)
			}
			if resOwnerID == nil {
				v := teamOwner.V
				resOwnerID = &v
			}
		}
	}

	var envTier *string
	if resEnvID != nil {
		var tier string
		if err := tx.QueryRowContext(ctx, `select tier from environments where id = ?`, *resEnvID).Scan(&tier); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return resolvedGovernanceScope{}, service.ErrEnvironmentNotFound
			}
			return resolvedGovernanceScope{}, fmt.Errorf("resolve scope environment: %w", err)
		}
		envTier = &tier
	}

	if resOwnerID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from owners where id = ?`, *resOwnerID)
		if err != nil {
			return resolvedGovernanceScope{}, err
		}
		if !ok {
			return resolvedGovernanceScope{}, service.ErrOwnerNotFound
		}
	}

	if restricted {
		if resTeamID != nil && !scope.HasTeam(*resTeamID) {
			return resolvedGovernanceScope{}, notFoundErr
		}
		if !scope.AllowsExplicitScopeDimensions(resEnvID, resOwnerID) {
			return resolvedGovernanceScope{}, notFoundErr
		}
	}

	return resolvedGovernanceScope{
		ResourceID:      resourceID,
		EnvironmentID:   resEnvID,
		OwnerID:         resOwnerID,
		TeamID:          resTeamID,
		EnvironmentTier: envTier,
	}, nil
}

// listActiveChangeFreezesForShareTx locks active change-blocking governance
// windows (change_freeze and maintenance_window with block_changes=1) under
// FOR SHARE using DB UTC_TIMESTAMP(6) inside a READ COMMITTED transaction so
// concurrent freeze creation/cancellation cannot race past change starts or
// runbook dispatches ([W1-P0-4], [BLOCK-P0-5]).
func listActiveChangeFreezesForShareTx(ctx context.Context, tx *sql.Tx) ([]model.GovernanceWindow, error) {
	rows, err := tx.QueryContext(ctx, `
		select id, window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
		       scope_environment_id, scope_owner_id, team_id, resource_id,
		       starts_at, ends_at, created_by_user_id, cancelled_by_user_id, cancelled_at,
		       created_at, updated_at
		from governance_windows
		where window_kind in ('change_freeze', 'maintenance_window')
		  and block_changes = 1
		  and cancelled_at is null
		  and starts_at <= utc_timestamp(6)
		  and ends_at > utc_timestamp(6)
		order by id asc
		for share
	`)
	if err != nil {
		return nil, fmt.Errorf("lock active change freezes: %w", err)
	}
	defer rows.Close()

	var out []model.GovernanceWindow
	for rows.Next() {
		w, scanErr := scanGovernanceWindowBase(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func findBlockingChangeFreezes(freezes []model.GovernanceWindow, target model.ScopeTuple) []model.GovernanceWindow {
	var blocking []model.GovernanceWindow
	for _, w := range freezes {
		if (w.WindowKind != model.GovernanceWindowKindChangeFreeze && w.WindowKind != model.GovernanceWindowKindMaintenance) || !w.BlockChanges || w.CancelledAt != nil {
			continue
		}
		if model.FreezeBlocksScope(w.Scope(), target) {
			blocking = append(blocking, w)
		}
	}
	return blocking
}

func isProdOrGlobalTier(tier *string) bool {
	return tier == nil || strings.TrimSpace(*tier) == "" || strings.EqualFold(strings.TrimSpace(*tier), model.EnvironmentTierProduction)
}

func hasVerifiedStepUpProof(proofRef string) bool {
	trimmed := strings.TrimSpace(proofRef)
	return trimmed != "" && !strings.HasPrefix(strings.ToLower(trimmed), "nonprod:")
}

func verifyScopedIncidentExistsTx(ctx context.Context, tx *sql.Tx, incidentID uint64) error {
	query := `select 1 from incidents i where i.id = ?`
	args := []any{incidentID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	var one int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrIncidentNotFound
		}
		return fmt.Errorf("verify linked incident: %w", err)
	}
	return nil
}

func insertIncidentLinkTx(ctx context.Context, tx *sql.Tx, incidentID uint64, linkType string, targetID uint64, targetVersion *uint32, actorUserID uint64, now time.Time) error {
	var verArg any
	if targetVersion != nil {
		verArg = *targetVersion
	}
	_, err := tx.ExecContext(ctx, `
		insert into incident_links (incident_id, link_type, target_id, target_version, created_by_user_id, created_at)
		values (?, ?, ?, ?, ?, ?)
		on duplicate key update id = id
	`, incidentID, linkType, targetID, verArg, actorUserID, now.UTC().Truncate(time.Microsecond))
	if err != nil {
		return fmt.Errorf("insert incident link (%s): %w", linkType, err)
	}
	return nil
}

func loadEnvironmentTierTx(ctx context.Context, q sqlQuerier, envID *uint64) (*string, error) {
	if envID == nil || *envID == 0 {
		return nil, nil
	}
	var tier string
	if err := q.QueryRowContext(ctx, `select tier from environments where id = ?`, *envID).Scan(&tier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &tier, nil
}
