package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// accessScopePredicate returns the SQL WHERE fragment and bound args when ctx
// carries a restricted AccessScope. Returns applied=false when unrestricted or
// when no AccessScope is attached (direct repository tests).
func accessScopePredicate(ctx context.Context, alias string) (string, []any, bool) {
	scope, ok := model.AccessScopeFromContext(ctx)
	if !ok || scope.Unrestricted {
		return "", nil, false
	}
	return scope.ResourceSQLPredicate(alias)
}

// ReplaceTeamScopesWithAudit atomically replaces a team's scope bindings,
// validates all environment/owner references, bumps team version, and writes
// an atomic rbac.scope.updated audit event.
func (r *TeamRepository) ReplaceTeamScopesWithAudit(ctx context.Context, actorUserID, teamID uint64, scopes []model.TeamScope) ([]model.TeamScope, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin replace team scopes tx: %w", err)
	}
	defer tx.Rollback()

	var archivedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `select archived_at from teams where id = ? for update`, teamID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, err
	}
	if archivedAt.Valid {
		return nil, service.ErrTeamArchived
	}

	for _, sc := range scopes {
		if sc.EnvironmentID != nil {
			ok, err := rowExistsByID(ctx, tx, `select 1 from environments where id = ?`, *sc.EnvironmentID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, service.ErrEnvironmentNotFound
			}
		}
		if sc.OwnerID != nil {
			ok, err := rowExistsByID(ctx, tx, `select 1 from owners where id = ?`, *sc.OwnerID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, service.ErrOwnerNotFound
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `delete from team_scopes where team_id = ?`, teamID); err != nil {
		return nil, fmt.Errorf("clear team scopes: %w", err)
	}
	for _, sc := range scopes {
		var envArg, ownerArg any
		if sc.EnvironmentID != nil {
			envArg = *sc.EnvironmentID
		}
		if sc.OwnerID != nil {
			ownerArg = *sc.OwnerID
		}
		if _, err := tx.ExecContext(ctx, `
			insert into team_scopes (team_id, environment_id, owner_id)
			values (?, ?, ?)
		`, teamID, envArg, ownerArg); err != nil {
			return nil, fmt.Errorf("insert team scope: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `update teams set version = version + 1 where id = ?`, teamID); err != nil {
		return nil, fmt.Errorf("bump team version on scope replace: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "team.id", Operation: model.AuditChangeUpdate, After: teamID},
		{Field: "team.scopeCount", Operation: model.AuditChangeUpdate, After: len(scopes)},
	}
	if err := insertTeamAuditTx(ctx, tx, actorUserID, "rbac.scope.updated", changes); err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `
		select id, environment_id, owner_id
		from team_scopes
		where team_id = ?
		order by id asc
	`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	saved := make([]model.TeamScope, 0, len(scopes))
	for rows.Next() {
		var sc model.TeamScope
		var envID, ownerID sql.Null[uint64]
		if err := rows.Scan(&sc.ID, &envID, &ownerID); err != nil {
			return nil, err
		}
		if envID.Valid {
			v := envID.V
			sc.EnvironmentID = &v
		}
		if ownerID.Valid {
			v := ownerID.V
			sc.OwnerID = &v
		}
		saved = append(saved, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit replace team scopes tx: %w", err)
	}
	return saved, nil
}

// SyncOIDCTeamsByEmailWithAudit reconciles ONLY source='oidc' rows in
// team_members for a pre-provisioned active user. Manual rows (source='manual')
// are never modified or deleted.
func (r *TeamRepository) SyncOIDCTeamsByEmailWithAudit(ctx context.Context, verifiedEmail string, teamSlugs []string) (uint64, []uint64, []uint64, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("begin oidc team sync tx: %w", err)
	}
	defer tx.Rollback()

	var userID uint64
	var activeInt int
	if err := tx.QueryRowContext(ctx, `
		select id, is_active from users where lower(email) = lower(?) for update
	`, verifiedEmail).Scan(&userID, &activeInt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, nil, service.ErrInvalidCredentials
		}
		return 0, nil, nil, err
	}
	if activeInt == 0 {
		return 0, nil, nil, service.ErrInvalidCredentials
	}

	desiredIDs := make(map[uint64]bool)
	if len(teamSlugs) > 0 {
		args := make([]any, len(teamSlugs))
		for i, slug := range teamSlugs {
			args[i] = slug
		}
		rows, err := tx.QueryContext(ctx, `
			select id from teams where archived_at is null and slug in (`+buildInClause(len(teamSlugs))+`)
		`, args...)
		if err != nil {
			return 0, nil, nil, err
		}
		for rows.Next() {
			var tid uint64
			if err := rows.Scan(&tid); err != nil {
				rows.Close()
				return 0, nil, nil, err
			}
			desiredIDs[tid] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, nil, nil, err
		}
		rows.Close()
	}

	existingOIDC := make(map[uint64]bool)
	existingManual := make(map[uint64]bool)
	memRows, err := tx.QueryContext(ctx, `
		select team_id, source from team_members where user_id = ? for update
	`, userID)
	if err != nil {
		return 0, nil, nil, err
	}
	for memRows.Next() {
		var tid uint64
		var src string
		if err := memRows.Scan(&tid, &src); err != nil {
			memRows.Close()
			return 0, nil, nil, err
		}
		if src == model.TeamMemberSourceOIDC {
			existingOIDC[tid] = true
		} else {
			existingManual[tid] = true
		}
	}
	if err := memRows.Err(); err != nil {
		memRows.Close()
		return 0, nil, nil, err
	}
	memRows.Close()

	var added, removed []uint64
	for tid := range existingOIDC {
		if !desiredIDs[tid] {
			if _, err := tx.ExecContext(ctx, `
				delete from team_members where team_id = ? and user_id = ? and source = 'oidc'
			`, tid, userID); err != nil {
				return 0, nil, nil, err
			}
			removed = append(removed, tid)
		}
	}
	for tid := range desiredIDs {
		if existingOIDC[tid] || existingManual[tid] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			insert ignore into team_members (team_id, user_id, role, source)
			values (?, ?, 'member', 'oidc')
		`, tid, userID); err != nil {
			return 0, nil, nil, err
		}
		added = append(added, tid)
	}

	if len(added) > 0 || len(removed) > 0 {
		changes := []model.AuditChange{
			{Field: "team.oidcAddedCount", Operation: model.AuditChangeUpdate, After: len(added)},
			{Field: "team.oidcRemovedCount", Operation: model.AuditChangeUpdate, After: len(removed)},
		}
		if err := insertTeamAuditTx(ctx, tx, userID, "auth.oidc.teams_synced", changes); err != nil {
			return 0, nil, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, nil, nil, fmt.Errorf("commit oidc team sync tx: %w", err)
	}
	return userID, added, removed, nil
}

func (r *TeamRepository) loadTeamScopesBatch(ctx context.Context, teamIDs []uint64) (map[uint64][]model.TeamScope, error) {
	out := make(map[uint64][]model.TeamScope, len(teamIDs))
	if len(teamIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, team_id, environment_id, owner_id
		from team_scopes
		where team_id in (`+buildInClause(len(teamIDs))+`)
		order by id asc
	`, uint64Args(teamIDs)...)
	if err != nil {
		return nil, fmt.Errorf("load team scopes batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sc model.TeamScope
		var teamID uint64
		var envID, ownerID sql.Null[uint64]
		if err := rows.Scan(&sc.ID, &teamID, &envID, &ownerID); err != nil {
			return nil, err
		}
		if envID.Valid {
			v := envID.V
			sc.EnvironmentID = &v
		}
		if ownerID.Valid {
			v := ownerID.V
			sc.OwnerID = &v
		}
		out[teamID] = append(out[teamID], sc)
	}
	return out, rows.Err()
}

func loadAdminTeamTx(ctx context.Context, tx *sql.Tx, teamID uint64) (model.AdminTeam, error) {
	row := tx.QueryRowContext(ctx, `
		select t.id, t.slug, t.name, t.description, t.owner_id,
		       (select count(*) from team_members tm where tm.team_id = t.id) as member_count,
		       t.archived_at, t.version, t.created_at, t.updated_at
		from teams t
		where t.id = ?
	`, teamID)
	team, err := scanAdminTeam(row)
	if err != nil {
		return model.AdminTeam{}, err
	}
	rows, err := tx.QueryContext(ctx, `select id, environment_id, owner_id from team_scopes where team_id = ? order by id asc`, teamID)
	if err != nil {
		return model.AdminTeam{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sc model.TeamScope
		var envID, ownerID sql.Null[uint64]
		if err := rows.Scan(&sc.ID, &envID, &ownerID); err != nil {
			return model.AdminTeam{}, err
		}
		if envID.Valid {
			v := envID.V
			sc.EnvironmentID = &v
		}
		if ownerID.Valid {
			v := ownerID.V
			sc.OwnerID = &v
		}
		team.Scopes = append(team.Scopes, sc)
	}
	return team, rows.Err()
}

type teamRowScanner interface {
	Scan(dest ...any) error
}

func scanAdminTeam(s teamRowScanner) (model.AdminTeam, error) {
	var item model.AdminTeam
	var ownerID sql.Null[uint64]
	var archivedAt sql.NullTime
	if err := s.Scan(
		&item.ID, &item.Slug, &item.Name, &item.Description, &ownerID,
		&item.MemberCount, &archivedAt, &item.Version, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return model.AdminTeam{}, err
	}
	if ownerID.Valid {
		v := ownerID.V
		item.OwnerID = &v
	}
	if archivedAt.Valid {
		t := archivedAt.Time.UTC()
		item.ArchivedAt = &t
	}
	item.Scopes = []model.TeamScope{}
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}

func classifyTeamConflict(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		return nil
	}
	switch {
	case strings.Contains(me.Message, "uk_teams_slug"):
		return service.ErrTeamSlugConflict
	case strings.Contains(me.Message, "uk_teams_owner"):
		return service.ErrTeamOwnerConflict
	default:
		return service.ErrConflict
	}
}

func insertTeamAuditTx(ctx context.Context, tx *sql.Tx, actorUserID uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal team audit changes: %w", err)
		}
		encoded = string(raw)
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, nullableActorID(actorUserID), eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

var _ service.TeamRepository = (*TeamRepository)(nil)
