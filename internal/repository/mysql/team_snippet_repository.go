package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// TeamSQLSnippetRepository persists governed cross-target read-only SQL snippets
// with live AccessScope filtering, optimistic concurrency, generated uniqueness
// enforcement, UTC_TIMESTAMP(6) clocks, and atomic audit trails (ADR-5).
type TeamSQLSnippetRepository struct {
	db *sql.DB
}

// NewTeamSQLSnippetRepository constructs a MySQL-backed TeamSQLSnippetRepository.
func NewTeamSQLSnippetRepository(db *sql.DB) *TeamSQLSnippetRepository {
	return &TeamSQLSnippetRepository{db: db}
}

const teamSnippetSelectCols = `
	s.id, s.name, s.description, s.engine_type, s.statement, s.tags_json,
	s.is_global, s.owning_team_id, s.scope_environment_id, s.scope_owner_id,
	t.name, e.name, s.version, s.created_by_user_id, s.updated_by_user_id,
	date_format(s.created_at, '%Y-%m-%d %H:%i:%s.%f'),
	date_format(s.updated_at, '%Y-%m-%d %H:%i:%s.%f')
`

const teamSnippetBaseFrom = `
	from team_sql_snippets s
	left join teams t on t.id = s.owning_team_id
	left join environments e on e.id = s.scope_environment_id
`

func teamSnippetVisibilityPredicate(ctx context.Context) (string, []any, bool) {
	pred, args, restricted := denormalizedScopePredicate(ctx, "s.scope_environment_id", "s.scope_owner_id", "s.owning_team_id")
	if !restricted {
		return "", nil, false
	}
	return "(s.is_global = 1 or (" + pred + "))", args, true
}

// ListTeamSQLSnippets returns paginated global and in-scope team SQL snippets.
func (r *TeamSQLSnippetRepository) ListTeamSQLSnippets(ctx context.Context, q model.TeamSQLSnippetListQuery) ([]model.TeamSQLSnippet, int, error) {
	var conds []string
	var args []any

	if pred, predArgs, restricted := teamSnippetVisibilityPredicate(ctx); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if q.EngineType != "" {
		conds = append(conds, "s.engine_type = ?")
		args = append(args, q.EngineType)
	}
	if q.TeamID != nil {
		conds = append(conds, "s.owning_team_id = ?")
		args = append(args, *q.TeamID)
	}
	if q.Tag != "" {
		conds = append(conds, "json_contains(s.tags_json, json_quote(?))")
		args = append(args, q.Tag)
	}
	if q.Query != "" {
		like := "%" + escapeSQLLike(q.Query) + "%"
		conds = append(conds, "(s.name like ? escape '\\\\' or s.description like ? escape '\\\\')")
		args = append(args, like, like)
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+teamSnippetBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count team sql snippets: %w", err)
	}
	if total == 0 {
		return []model.TeamSQLSnippet{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+teamSnippetSelectCols+teamSnippetBaseFrom+whereClause+`
		order by s.updated_at desc, s.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list team sql snippets: %w", err)
	}
	defer rows.Close()

	items := make([]model.TeamSQLSnippet, 0, min(q.PageSize, total))
	for rows.Next() {
		item, scanErr := scanTeamSQLSnippet(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// GetTeamSQLSnippetByID loads one visible team or global snippet.
func (r *TeamSQLSnippetRepository) GetTeamSQLSnippetByID(ctx context.Context, id uint64) (model.TeamSQLSnippet, error) {
	query := `select ` + teamSnippetSelectCols + teamSnippetBaseFrom + ` where s.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamSnippetVisibilityPredicate(ctx); restricted {
		query += " and " + pred
		args = append(args, predArgs...)
	}
	item, err := scanTeamSQLSnippet(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.TeamSQLSnippet{}, service.ErrTeamSnippetNotFound
		}
		return model.TeamSQLSnippet{}, fmt.Errorf("get team sql snippet %d: %w", id, err)
	}
	return item, nil
}

// CreateTeamSQLSnippetWithAudit persists one new governed snippet and writes an
// atomic team_snippet.created audit event (metadata only, zero raw SQL).
func (r *TeamSQLSnippetRepository) CreateTeamSQLSnippetWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.TeamSQLSnippetCreateRequest,
) (model.TeamSQLSnippet, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("begin create team snippet tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var resolved resolvedGovernanceScope
	if req.IsGlobal {
		if err := enforceGlobalAdminOnly(ctx, actor); err != nil {
			return model.TeamSQLSnippet{}, err
		}
	} else {
		resolved, err = resolveAndValidateGovernanceScopeTx(
			ctx, tx, nil, req.ScopeEnvironmentID, req.ScopeOwnerID, req.OwningTeamID,
			service.ErrTeamSnippetNotFound,
		)
		if err != nil {
			return model.TeamSQLSnippet{}, err
		}
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	dbNowStr := formatMySQLUTC(dbNowUTC)

	tagsBytes, err := json.Marshal(req.Tags)
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("marshal snippet tags: %w", err)
	}
	desc := ""
	if req.Description != nil {
		desc = *req.Description
	}

	res, err := tx.ExecContext(ctx, `
		insert into team_sql_snippets (
			name, description, engine_type, statement, tags_json, is_global,
			owning_team_id, scope_environment_id, scope_owner_id,
			version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, req.Name, desc, req.EngineType, req.Statement, string(tagsBytes), boolToTinyInt(req.IsGlobal),
		nullableUint64Ptr(resolved.TeamID), nullableUint64Ptr(resolved.EnvironmentID), nullableUint64Ptr(resolved.OwnerID),
		actor.ID, dbNowStr, dbNowStr)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: snippet name already exists for this scope and engine", service.ErrTeamSnippetConflict)
		}
		return model.TeamSQLSnippet{}, fmt.Errorf("insert team sql snippet: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	snippetID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "snippet.id", Operation: model.AuditChangeAdd, After: snippetID},
		{Field: "snippet.name", Operation: model.AuditChangeAdd, After: req.Name},
		{Field: "snippet.engineType", Operation: model.AuditChangeAdd, After: req.EngineType},
		{Field: "snippet.isGlobal", Operation: model.AuditChangeAdd, After: req.IsGlobal},
	}
	if resolved.TeamID != nil {
		changes = append(changes, model.AuditChange{Field: "snippet.owningTeamId", Operation: model.AuditChangeAdd, After: *resolved.TeamID})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "team_snippet.created", changes); err != nil {
		return model.TeamSQLSnippet{}, err
	}

	created, err := loadTeamSQLSnippetTx(ctx, tx, snippetID)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("commit create team snippet tx: %w", err)
	}
	return created, nil
}

// UpdateTeamSQLSnippetWithAudit locks the target snippet FOR UPDATE, verifies
// write authorization and explicit scope containment, checks expectedVersion,
// re-validates read-only SQL AST on the effective (engineType, statement) pair,
// and persists atomically with team_snippet.updated audit.
func (r *TeamSQLSnippetRepository) UpdateTeamSQLSnippetWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.TeamSQLSnippetPatchRequest,
	validateSQL func(engineType, statement string) error,
) (model.TeamSQLSnippet, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("begin update team snippet tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleTeamSQLSnippetTx(ctx, tx, id)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	if err := enforceTeamSnippetMutationAuth(ctx, actor, cur); err != nil {
		return model.TeamSQLSnippet{}, err
	}
	if cur.Version != req.ExpectedVersion {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: expectedVersion %d does not match current version %d", service.ErrTeamSnippetConflict, req.ExpectedVersion, cur.Version)
	}

	nextName := cur.Name
	if req.Name != nil {
		nextName = *req.Name
	}
	nextDesc := cur.Description
	if req.Description != nil {
		nextDesc = *req.Description
	}
	nextEngine := cur.EngineType
	if req.EngineType != nil {
		nextEngine = *req.EngineType
	}
	nextStmt := cur.Statement
	if req.Statement != nil {
		nextStmt = *req.Statement
	}
	nextTags := cur.Tags
	if req.Tags != nil {
		nextTags = *req.Tags
	}

	if (req.EngineType != nil || req.Statement != nil) && validateSQL != nil {
		if err := validateSQL(nextEngine, nextStmt); err != nil {
			return model.TeamSQLSnippet{}, err
		}
	}

	tagsBytes, err := json.Marshal(nextTags)
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("marshal snippet tags: %w", err)
	}
	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	dbNowStr := formatMySQLUTC(dbNowUTC)

	if _, err := tx.ExecContext(ctx, `
		update team_sql_snippets
		set name = ?, description = ?, engine_type = ?, statement = ?, tags_json = ?,
		    version = version + 1, updated_by_user_id = ?, updated_at = ?
		where id = ? and version = ?
	`, nextName, nextDesc, nextEngine, nextStmt, string(tagsBytes), actor.ID, dbNowStr, cur.ID, cur.Version); err != nil {
		if isMySQLDuplicateKey(err) {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: snippet name already exists for this scope and engine", service.ErrTeamSnippetConflict)
		}
		return model.TeamSQLSnippet{}, fmt.Errorf("update team sql snippet %d: %w", id, err)
	}

	changes := []model.AuditChange{
		{Field: "snippet.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "snippet.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: nextName},
		{Field: "snippet.engineType", Operation: model.AuditChangeUpdate, Before: cur.EngineType, After: nextEngine},
		{Field: "snippet.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: cur.Version + 1},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "team_snippet.updated", changes); err != nil {
		return model.TeamSQLSnippet{}, err
	}

	updated, err := loadTeamSQLSnippetTx(ctx, tx, cur.ID)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("commit update team snippet tx: %w", err)
	}
	return updated, nil
}

// DeleteTeamSQLSnippetWithAudit removes one snippet under write authorization
// and records an atomic team_snippet.deleted audit event.
func (r *TeamSQLSnippetRepository) DeleteTeamSQLSnippetWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
) (string, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin delete team snippet tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleTeamSQLSnippetTx(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if err := enforceTeamSnippetMutationAuth(ctx, actor, cur); err != nil {
		return "", err
	}

	if _, err := tx.ExecContext(ctx, `delete from team_sql_snippets where id = ?`, cur.ID); err != nil {
		return "", fmt.Errorf("delete team sql snippet %d: %w", id, err)
	}
	changes := []model.AuditChange{
		{Field: "snippet.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "snippet.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "snippet.engineType", Operation: model.AuditChangeRemove, Before: cur.EngineType},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "team_snippet.deleted", changes); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit delete team snippet tx: %w", err)
	}
	return cur.EngineType, nil
}

func lockVisibleTeamSQLSnippetTx(ctx context.Context, tx *sql.Tx, id uint64) (model.TeamSQLSnippet, error) {
	query := `select ` + teamSnippetSelectCols + teamSnippetBaseFrom + ` where s.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamSnippetVisibilityPredicate(ctx); restricted {
		query += " and " + pred
		args = append(args, predArgs...)
	}
	query += " for update of s"
	item, err := scanTeamSQLSnippet(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.TeamSQLSnippet{}, service.ErrTeamSnippetNotFound
		}
		return model.TeamSQLSnippet{}, fmt.Errorf("lock team sql snippet %d: %w", id, err)
	}
	return item, nil
}

func loadTeamSQLSnippetTx(ctx context.Context, q sqlQuerier, id uint64) (model.TeamSQLSnippet, error) {
	return scanTeamSQLSnippet(q.QueryRowContext(ctx, `select `+teamSnippetSelectCols+teamSnippetBaseFrom+` where s.id = ?`, id))
}

func enforceGlobalAdminOnly(ctx context.Context, actor service.AuthenticatedUser) error {
	if actor.Role != "admin" || actor.AccessMode == model.AccessModeScoped {
		return service.ErrQueryCredentialForbidden
	}
	if actor.AccessScope.IsRestricted() {
		return service.ErrQueryCredentialForbidden
	}
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() {
		return service.ErrQueryCredentialForbidden
	}
	return nil
}

func enforceTeamSnippetMutationAuth(ctx context.Context, actor service.AuthenticatedUser, cur model.TeamSQLSnippet) error {
	if cur.IsGlobal {
		return enforceGlobalAdminOnly(ctx, actor)
	}
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() {
		if cur.OwningTeamID == nil || !scope.HasTeam(*cur.OwningTeamID) {
			return service.ErrQueryCredentialForbidden
		}
		if !scope.AllowsExplicitScopeDimensions(cur.ScopeEnvironmentID, cur.ScopeOwnerID) {
			return service.ErrQueryCredentialForbidden
		}
	}
	return nil
}

func scanTeamSQLSnippet(s interface{ Scan(...any) error }) (model.TeamSQLSnippet, error) {
	var (
		sn           model.TeamSQLSnippet
		tagsRaw      []byte
		isGlobalInt  int
		owningTeamID sql.Null[uint64]
		scopeEnvID   sql.Null[uint64]
		scopeOwnerID sql.Null[uint64]
		teamName     sql.NullString
		envName      sql.NullString
		updatedBy    sql.Null[uint64]
		createdRaw   string
		updatedRaw   string
	)
	if err := s.Scan(
		&sn.ID, &sn.Name, &sn.Description, &sn.EngineType, &sn.Statement, &tagsRaw,
		&isGlobalInt, &owningTeamID, &scopeEnvID, &scopeOwnerID,
		&teamName, &envName, &sn.Version, &sn.CreatedByUserID, &updatedBy,
		&createdRaw, &updatedRaw,
	); err != nil {
		return model.TeamSQLSnippet{}, err
	}
	createdAt, err := parseMySQLUTCString(createdRaw)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	updatedAt, err := parseMySQLUTCString(updatedRaw)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	sn.IsGlobal = isGlobalInt != 0
	sn.OwningTeamID = nullUint64ToPtr(owningTeamID)
	sn.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
	sn.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
	sn.TeamName = nullStringToPtr(teamName)
	sn.EnvironmentName = nullStringToPtr(envName)
	sn.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	sn.CreatedAt = createdAt
	sn.UpdatedAt = updatedAt
	sn.Tags = []string{}
	if len(tagsRaw) > 0 {
		if err := json.Unmarshal(tagsRaw, &sn.Tags); err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("unmarshal team snippet tags: %w", err)
		}
	}
	return sn, nil
}

var _ service.TeamSQLSnippetRepository = (*TeamSQLSnippetRepository)(nil)
