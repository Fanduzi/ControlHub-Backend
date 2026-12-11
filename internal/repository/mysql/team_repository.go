package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// TeamRepository persists teams, memberships, and scoped RBAC rules with
// atomic audit records. Team scopes are ALWAYS read live via indexed queries
// (never cached in the RCU snapshot) so scope revocation has 0 ms lag.
type TeamRepository struct {
	db *sql.DB
}

// NewTeamRepository constructs a MySQL-backed TeamRepository.
func NewTeamRepository(db *sql.DB) *TeamRepository {
	return &TeamRepository{db: db}
}

// loadUserAccessScope reads a scoped user's active teams and team_scopes live
// using idx_tm_user (0 ms revocation lag). Returns DenyAll when zero scope
// rules match, while preserving active non-archived TeamIDs for operational
// entity visibility checks (incidents, alert silences).
func loadUserAccessScope(ctx context.Context, db *sql.DB, userID uint64) (model.AccessScope, error) {
	if db == nil || userID == 0 {
		return model.DenyAllAccessScope(), nil
	}
	rows, err := db.QueryContext(ctx, `
		select t.id, ts.environment_id, ts.owner_id
		from team_members tm
		join teams t on t.id = tm.team_id and t.archived_at is null
		left join team_scopes ts on ts.team_id = t.id
		where tm.user_id = ?
		order by t.id asc, ts.id asc
	`, userID)
	if err != nil {
		return model.DenyAllAccessScope(), fmt.Errorf("load user access scope: %w", err)
	}
	defer rows.Close()

	teamIDs := make([]uint64, 0)
	seenTeam := make(map[uint64]struct{})
	rules := make([]model.AccessScopeRule, 0)
	for rows.Next() {
		var teamID uint64
		var envID, ownerID sql.Null[uint64]
		if err := rows.Scan(&teamID, &envID, &ownerID); err != nil {
			return model.DenyAllAccessScope(), fmt.Errorf("scan user access scope: %w", err)
		}
		if teamID > 0 {
			if _, ok := seenTeam[teamID]; !ok {
				seenTeam[teamID] = struct{}{}
				teamIDs = append(teamIDs, teamID)
			}
		}
		var rule model.AccessScopeRule
		if envID.Valid && envID.V > 0 {
			v := envID.V
			rule.EnvironmentID = &v
		}
		if ownerID.Valid && ownerID.V > 0 {
			v := ownerID.V
			rule.OwnerID = &v
		}
		if rule.EnvironmentID != nil || rule.OwnerID != nil {
			rules = append(rules, rule)
		}
	}
	if err := rows.Err(); err != nil {
		return model.DenyAllAccessScope(), fmt.Errorf("iterate user access scope: %w", err)
	}
	return model.ScopedAccessScope(rules).WithTeamIDs(teamIDs), nil
}

// ListPublicTeams returns non-archived teams without member emails for any
// authenticated operator.
func (r *TeamRepository) ListPublicTeams(ctx context.Context) ([]model.TeamSummary, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, slug, name, description, owner_id, version
		from teams
		where archived_at is null
		order by name asc, id asc
	`)
	if err != nil {
		return nil, fmt.Errorf("list public teams: %w", err)
	}
	defer rows.Close()

	items := make([]model.TeamSummary, 0)
	for rows.Next() {
		var item model.TeamSummary
		var ownerID sql.Null[uint64]
		if err := rows.Scan(&item.ID, &item.Slug, &item.Name, &item.Description, &ownerID, &item.Version); err != nil {
			return nil, fmt.Errorf("scan public team: %w", err)
		}
		if ownerID.Valid {
			v := ownerID.V
			item.OwnerID = &v
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// ListAdminTeams returns teams with member counts and scopes for administrators.
func (r *TeamRepository) ListAdminTeams(ctx context.Context, includeArchived bool) ([]model.AdminTeam, error) {
	where := ""
	if !includeArchived {
		where = " where t.archived_at is null"
	}
	rows, err := r.db.QueryContext(ctx, `
		select t.id, t.slug, t.name, t.description, t.owner_id,
		       (select count(*) from team_members tm where tm.team_id = t.id) as member_count,
		       t.archived_at, t.version, t.created_at, t.updated_at
		from teams t`+where+`
		order by t.archived_at is not null asc, t.name asc, t.id asc
	`)
	if err != nil {
		return nil, fmt.Errorf("list admin teams: %w", err)
	}
	defer rows.Close()

	items := make([]model.AdminTeam, 0)
	teamIDs := make([]uint64, 0)
	for rows.Next() {
		item, err := scanAdminTeam(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		teamIDs = append(teamIDs, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(teamIDs) == 0 {
		return items, nil
	}
	scopesByTeam, err := r.loadTeamScopesBatch(ctx, teamIDs)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if sc := scopesByTeam[items[i].ID]; len(sc) > 0 {
			items[i].Scopes = sc
		}
	}
	return items, nil
}

// GetAdminTeamByID loads one team with its member count and scopes.
func (r *TeamRepository) GetAdminTeamByID(ctx context.Context, id uint64) (*model.AdminTeam, error) {
	row := r.db.QueryRowContext(ctx, `
		select t.id, t.slug, t.name, t.description, t.owner_id,
		       (select count(*) from team_members tm where tm.team_id = t.id) as member_count,
		       t.archived_at, t.version, t.created_at, t.updated_at
		from teams t
		where t.id = ?
	`, id)
	item, err := scanAdminTeam(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrTeamNotFound
		}
		return nil, err
	}
	scopesByTeam, err := r.loadTeamScopesBatch(ctx, []uint64{item.ID})
	if err != nil {
		return nil, err
	}
	if sc := scopesByTeam[item.ID]; len(sc) > 0 {
		item.Scopes = sc
	}
	return &item, nil
}

// CreateTeamWithAudit creates a team and records a team.created audit event in one TX.
func (r *TeamRepository) CreateTeamWithAudit(ctx context.Context, actorUserID uint64, req model.CreateTeamRequest) (model.AdminTeam, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AdminTeam{}, fmt.Errorf("begin create team tx: %w", err)
	}
	defer tx.Rollback()

	var ownerArg any
	if req.OwnerID != nil {
		exists, err := rowExistsByID(ctx, tx, `select 1 from owners where id = ?`, *req.OwnerID)
		if err != nil {
			return model.AdminTeam{}, err
		}
		if !exists {
			return model.AdminTeam{}, service.ErrOwnerNotFound
		}
		ownerArg = *req.OwnerID
	}

	res, err := tx.ExecContext(ctx, `
		insert into teams (slug, name, description, owner_id, version)
		values (?, ?, ?, ?, 1)
	`, req.Slug, req.Name, req.Description, ownerArg)
	if err != nil {
		if classified := classifyTeamConflict(err); classified != nil {
			return model.AdminTeam{}, classified
		}
		return model.AdminTeam{}, fmt.Errorf("insert team: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		return model.AdminTeam{}, err
	}
	teamID := uint64(insertedID)

	changes := []model.AuditChange{
		{Field: "team.id", Operation: model.AuditChangeAdd, After: teamID},
		{Field: "team.slug", Operation: model.AuditChangeAdd, After: req.Slug},
		{Field: "team.name", Operation: model.AuditChangeAdd, After: req.Name},
	}
	if req.OwnerID != nil {
		changes = append(changes, model.AuditChange{Field: "team.ownerId", Operation: model.AuditChangeAdd, After: *req.OwnerID})
	}
	if err := insertTeamAuditTx(ctx, tx, actorUserID, "team.created", changes); err != nil {
		return model.AdminTeam{}, err
	}

	created, err := loadAdminTeamTx(ctx, tx, teamID)
	if err != nil {
		return model.AdminTeam{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AdminTeam{}, fmt.Errorf("commit create team tx: %w", err)
	}
	return created, nil
}

// UpdateTeamWithAudit updates name/description/owner_id on an active team and bumps version.
func (r *TeamRepository) UpdateTeamWithAudit(ctx context.Context, actorUserID, teamID uint64, req model.UpdateTeamRequest) (model.AdminTeam, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AdminTeam{}, fmt.Errorf("begin update team tx: %w", err)
	}
	defer tx.Rollback()

	var (
		curSlug, curName, curDesc string
		curOwner                  sql.Null[uint64]
		archivedAt                sql.NullTime
	)
	err = tx.QueryRowContext(ctx, `
		select slug, name, description, owner_id, archived_at
		from teams
		where id = ?
		for update
	`, teamID).Scan(&curSlug, &curName, &curDesc, &curOwner, &archivedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.AdminTeam{}, service.ErrTeamNotFound
		}
		return model.AdminTeam{}, err
	}
	if archivedAt.Valid {
		return model.AdminTeam{}, service.ErrTeamArchived
	}

	nextName := curName
	nextDesc := curDesc
	var nextOwnerArg any
	if curOwner.Valid {
		nextOwnerArg = curOwner.V
	}
	changes := []model.AuditChange{
		{Field: "team.id", Operation: model.AuditChangeUpdate, Before: teamID, After: teamID},
		{Field: "team.slug", Operation: model.AuditChangeUpdate, Before: curSlug, After: curSlug},
	}
	if req.Name != nil {
		nextName = *req.Name
		if nextName != curName {
			changes = append(changes, model.AuditChange{Field: "team.name", Operation: model.AuditChangeUpdate, Before: curName, After: nextName})
		}
	}
	if req.Description != nil {
		nextDesc = *req.Description
		if nextDesc != curDesc {
			changes = append(changes, model.AuditChange{Field: "team.description", Operation: model.AuditChangeUpdate, Before: curDesc, After: nextDesc})
		}
	}
	if req.OwnerIDSet {
		if req.OwnerID == nil {
			nextOwnerArg = nil
			if curOwner.Valid {
				changes = append(changes, model.AuditChange{Field: "team.ownerId", Operation: model.AuditChangeRemove, Before: curOwner.V})
			}
		} else {
			exists, err := rowExistsByID(ctx, tx, `select 1 from owners where id = ?`, *req.OwnerID)
			if err != nil {
				return model.AdminTeam{}, err
			}
			if !exists {
				return model.AdminTeam{}, service.ErrOwnerNotFound
			}
			nextOwnerArg = *req.OwnerID
			if !curOwner.Valid {
				changes = append(changes, model.AuditChange{Field: "team.ownerId", Operation: model.AuditChangeAdd, After: *req.OwnerID})
			} else if curOwner.V != *req.OwnerID {
				changes = append(changes, model.AuditChange{Field: "team.ownerId", Operation: model.AuditChangeUpdate, Before: curOwner.V, After: *req.OwnerID})
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		update teams
		set name = ?, description = ?, owner_id = ?, version = version + 1
		where id = ?
	`, nextName, nextDesc, nextOwnerArg, teamID); err != nil {
		if classified := classifyTeamConflict(err); classified != nil {
			return model.AdminTeam{}, classified
		}
		return model.AdminTeam{}, fmt.Errorf("update team: %w", err)
	}

	if err := insertTeamAuditTx(ctx, tx, actorUserID, "team.updated", changes); err != nil {
		return model.AdminTeam{}, err
	}
	updated, err := loadAdminTeamTx(ctx, tx, teamID)
	if err != nil {
		return model.AdminTeam{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AdminTeam{}, fmt.Errorf("commit update team tx: %w", err)
	}
	return updated, nil
}

// ArchiveTeamWithAudit soft-archives a team and writes a team.archived audit event.
func (r *TeamRepository) ArchiveTeamWithAudit(ctx context.Context, actorUserID, teamID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin archive team tx: %w", err)
	}
	defer tx.Rollback()

	var slug string
	var archivedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `select slug, archived_at from teams where id = ? for update`, teamID).Scan(&slug, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrTeamNotFound
		}
		return err
	}
	if !archivedAt.Valid {
		if _, err := tx.ExecContext(ctx, `update teams set archived_at = utc_timestamp(6), version = version + 1 where id = ?`, teamID); err != nil {
			return fmt.Errorf("archive team: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "team.id", Operation: model.AuditChangeUpdate, Before: teamID, After: teamID},
			{Field: "team.slug", Operation: model.AuditChangeUpdate, Before: slug, After: slug},
			{Field: "team.archived", Operation: model.AuditChangeUpdate, Before: false, After: true},
		}
		if err := insertTeamAuditTx(ctx, tx, actorUserID, "team.archived", changes); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit archive team tx: %w", err)
	}
	return nil
}

// ListTeamMembers returns members for a team (admin-only surface).
func (r *TeamRepository) ListTeamMembers(ctx context.Context, teamID uint64) ([]model.TeamMember, error) {
	exists, err := rowExistsByID(ctx, r.db, `select 1 from teams where id = ?`, teamID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, service.ErrTeamNotFound
	}
	rows, err := r.db.QueryContext(ctx, `
		select tm.team_id, tm.user_id, u.email, u.display_name, roles.name, tm.role, tm.source, tm.created_at
		from team_members tm
		join users u on u.id = tm.user_id
		join roles on roles.id = u.role_id
		where tm.team_id = ?
		order by tm.role asc, u.display_name asc, tm.user_id asc
	`, teamID)
	if err != nil {
		return nil, fmt.Errorf("list team members: %w", err)
	}
	defer rows.Close()

	items := make([]model.TeamMember, 0)
	for rows.Next() {
		var m model.TeamMember
		if err := rows.Scan(&m.TeamID, &m.UserID, &m.Email, &m.DisplayName, &m.UserRole, &m.Role, &m.Source, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.CreatedAt = m.CreatedAt.UTC()
		items = append(items, m)
	}
	return items, rows.Err()
}

// UpsertTeamMemberWithAudit adds or updates a member on an active team with atomic audit.
func (r *TeamRepository) UpsertTeamMemberWithAudit(ctx context.Context, actorUserID, teamID, userID uint64, role, source string) (model.TeamMember, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.TeamMember{}, fmt.Errorf("begin upsert team member tx: %w", err)
	}
	defer tx.Rollback()

	var archivedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `select archived_at from teams where id = ? for update`, teamID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.TeamMember{}, service.ErrTeamNotFound
		}
		return model.TeamMember{}, err
	}
	if archivedAt.Valid {
		return model.TeamMember{}, service.ErrTeamArchived
	}

	userExists, err := rowExistsByID(ctx, tx, `select 1 from users where id = ?`, userID)
	if err != nil {
		return model.TeamMember{}, err
	}
	if !userExists {
		return model.TeamMember{}, service.ErrUserNotFound
	}

	if _, err := tx.ExecContext(ctx, `
		insert into team_members (team_id, user_id, role, source)
		values (?, ?, ?, ?)
		on duplicate key update role = values(role), source = values(source)
	`, teamID, userID, role, source); err != nil {
		return model.TeamMember{}, fmt.Errorf("upsert team member: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "team.id", Operation: model.AuditChangeUpdate, After: teamID},
		{Field: "team.memberUserId", Operation: model.AuditChangeAdd, After: userID},
		{Field: "team.memberRole", Operation: model.AuditChangeUpdate, After: role},
		{Field: "team.memberSource", Operation: model.AuditChangeUpdate, After: source},
	}
	if err := insertTeamAuditTx(ctx, tx, actorUserID, "team.member_upserted", changes); err != nil {
		return model.TeamMember{}, err
	}

	var member model.TeamMember
	if err := tx.QueryRowContext(ctx, `
		select tm.team_id, tm.user_id, u.email, u.display_name, roles.name, tm.role, tm.source, tm.created_at
		from team_members tm
		join users u on u.id = tm.user_id
		join roles on roles.id = u.role_id
		where tm.team_id = ? and tm.user_id = ?
	`, teamID, userID).Scan(&member.TeamID, &member.UserID, &member.Email, &member.DisplayName, &member.UserRole, &member.Role, &member.Source, &member.CreatedAt); err != nil {
		return model.TeamMember{}, err
	}
	member.CreatedAt = member.CreatedAt.UTC()

	if err := tx.Commit(); err != nil {
		return model.TeamMember{}, fmt.Errorf("commit upsert team member tx: %w", err)
	}
	return member, nil
}

// RemoveTeamMemberWithAudit deletes a team_members row and records an atomic audit.
func (r *TeamRepository) RemoveTeamMemberWithAudit(ctx context.Context, actorUserID, teamID, userID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remove team member tx: %w", err)
	}
	defer tx.Rollback()

	exists, err := rowExistsByID(ctx, tx, `select 1 from teams where id = ?`, teamID)
	if err != nil {
		return err
	}
	if !exists {
		return service.ErrTeamNotFound
	}

	res, err := tx.ExecContext(ctx, `delete from team_members where team_id = ? and user_id = ?`, teamID, userID)
	if err != nil {
		return fmt.Errorf("delete team member: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return service.ErrTeamMemberNotFound
	}

	changes := []model.AuditChange{
		{Field: "team.id", Operation: model.AuditChangeUpdate, After: teamID},
		{Field: "team.memberUserId", Operation: model.AuditChangeRemove, Before: userID},
	}
	if err := insertTeamAuditTx(ctx, tx, actorUserID, "team.member_removed", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit remove team member tx: %w", err)
	}
	return nil
}
