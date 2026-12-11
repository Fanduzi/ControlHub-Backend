package mysql

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// RunbookRepository persists governed operational runbooks, immutable version
// snapshots, publication lifecycle state, and strictly AccessScope-filtered
// incident Suggested SOP lookups ([W1-P0-10]).
type RunbookRepository struct {
	db *sql.DB
}

// NewRunbookRepository constructs a MySQL-backed RunbookRepository.
func NewRunbookRepository(db *sql.DB) *RunbookRepository {
	return &RunbookRepository{db: db}
}

const runbookSelectCols = `
	r.id, r.slug, r.name, r.description,
	r.owning_team_id, r.scope_environment_id, r.scope_owner_id, r.is_global,
	r.target_id, r.action_kind, r.requires_approval, r.rule_key, r.resource_type,
	r.latest_version, r.published_version, r.status,
	r.created_by_user_id, r.updated_by_user_id, r.created_at, r.updated_at,
	rt.name, rt.target_type, e.name, e.tier, t.name
`

const runbookBaseFrom = `
	from runbooks r
	left join runbook_targets rt on rt.id = r.target_id
	left join environments e on e.id = r.scope_environment_id
	left join teams t on t.id = r.owning_team_id
`

func runbookReadScopePredicate(ctx context.Context) (string, []any, bool) {
	pred, args, restricted := denormalizedScopePredicate(ctx, "r.scope_environment_id", "r.scope_owner_id", "r.owning_team_id")
	if !restricted {
		return "", nil, false
	}
	return "(r.is_global = 1 or " + pred + ")", args, true
}

func (r *RunbookRepository) ListRunbooks(ctx context.Context, q model.RunbookListQuery) ([]model.Runbook, int, error) {
	var conds []string
	var args []any

	if pred, predArgs, restricted := runbookReadScopePredicate(ctx); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if q.Status != "" {
		conds = append(conds, "r.status = ?")
		args = append(args, q.Status)
	}
	if q.ActionKind != "" {
		conds = append(conds, "r.action_kind = ?")
		args = append(args, q.ActionKind)
	}
	if q.RuleKey != "" {
		if len(q.RuleKey) > 64 {
			return []model.Runbook{}, 0, nil
		}
		conds = append(conds, "r.rule_key = ?")
		args = append(args, []byte(q.RuleKey))
	}
	if q.ResourceType != "" {
		if !isPureASCII(q.ResourceType) || len(q.ResourceType) > 64 {
			return []model.Runbook{}, 0, nil
		}
		conds = append(conds, "r.resource_type = ?")
		args = append(args, q.ResourceType)
	}
	if q.TeamID != nil {
		conds = append(conds, "r.owning_team_id = ?")
		args = append(args, *q.TeamID)
	}
	if q.EnvironmentID != nil {
		conds = append(conds, "r.scope_environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.Query != "" {
		like := "%" + escapeSQLLike(q.Query) + "%"
		if isPureASCII(q.Query) {
			conds = append(conds, "(r.slug like ? escape '\\\\' or r.name like ? escape '\\\\')")
			args = append(args, like, like)
		} else {
			conds = append(conds, "(r.name like ? escape '\\\\')")
			args = append(args, like)
		}
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+runbookBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count runbooks: %w", err)
	}
	if total == 0 {
		return []model.Runbook{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+runbookSelectCols+runbookBaseFrom+whereClause+`
		order by r.updated_at desc, r.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list runbooks: %w", err)
	}
	defer rows.Close()

	items := make([]model.Runbook, 0, min(q.PageSize, total))
	for rows.Next() {
		item, scanErr := scanRunbook(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (r *RunbookRepository) GetRunbookDetail(ctx context.Context, id uint64) (*model.RunbookDetail, error) {
	query := `select ` + runbookSelectCols + runbookBaseFrom + ` where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := runbookReadScopePredicate(ctx); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	rb, err := scanRunbook(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrRunbookNotFound
		}
		return nil, fmt.Errorf("get runbook: %w", err)
	}
	versions, err := listRunbookVersionsTx(ctx, r.db, rb.ID)
	if err != nil {
		return nil, err
	}
	return &model.RunbookDetail{Runbook: rb, Versions: versions}, nil
}

func (r *RunbookRepository) GetRunbookVersion(ctx context.Context, runbookID uint64, version uint32) (*model.RunbookVersion, error) {
	v, err := scanRunbookVersion(r.db.QueryRowContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ? and version = ?
	`, runbookID, version))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrRunbookNotFound
		}
		return nil, err
	}
	return &v, nil
}

func (r *RunbookRepository) CreateRunbookWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.RunbookCreateRequest,
	requiresApproval bool,
	now time.Time,
) (model.RunbookDetail, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("begin create runbook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var resolved resolvedGovernanceScope
	if req.IsGlobal {
		if actor.Role != "admin" {
			return model.RunbookDetail{}, service.ErrQueryCredentialForbidden
		}
		if req.OwningTeamID != nil || req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil {
			return model.RunbookDetail{}, fmt.Errorf("%w: global runbooks must not set team/environment/owner scope fields", service.ErrValidationFailed)
		}
	} else {
		resolved, err = resolveAndValidateGovernanceScopeTx(
			ctx, tx, nil, req.ScopeEnvironmentID, req.ScopeOwnerID, req.OwningTeamID,
			service.ErrRunbookNotFound,
		)
		if err != nil {
			return model.RunbookDetail{}, err
		}
	}

	if err := verifyRunbookActionTargetTx(ctx, tx, actor, req.ActionKind, req.TargetID, resolved.EnvironmentID); err != nil {
		return model.RunbookDetail{}, err
	}

	schemaRaw, err := json.Marshal(nonNilParamSchema(req.ParametersSchema))
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("marshal parameters schema: %w", err)
	}
	cfgRaw, err := json.Marshal(req.ActionConfig)
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("marshal action config: %w", err)
	}
	specHash := model.ComputeRunbookVersionSpecSHA256(req.TargetID, req.ActionKind, req.SOPMarkdown, nonNilParamSchema(req.ParametersSchema), req.ActionConfig)

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into runbooks (
			slug, name, description, owning_team_id, scope_environment_id, scope_owner_id, is_global,
			target_id, action_kind, requires_approval, rule_key, resource_type,
			latest_version, published_version, status, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, null, 'draft', ?, ?, ?)
	`, req.Slug, req.Name, req.Description,
		nullableUint64Ptr(resolved.TeamID), nullableUint64Ptr(resolved.EnvironmentID), nullableUint64Ptr(resolved.OwnerID),
		boolToTinyInt(req.IsGlobal), nullableUint64Ptr(req.TargetID), req.ActionKind, boolToTinyInt(requiresApproval),
		nullableBytesPtr(req.RuleKey), nullableStringPtr(req.ResourceType),
		actor.ID, nowUTC, nowUTC)
	if err != nil {
		if conflict := classifyRunbookError(err); conflict != nil {
			return model.RunbookDetail{}, conflict
		}
		return model.RunbookDetail{}, fmt.Errorf("insert runbook: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.RunbookDetail{}, err
	}
	rbID := uint64(id64)

	if _, err := tx.ExecContext(ctx, `
		insert into runbook_versions (
			runbook_id, version, target_id, action_kind, sop_markdown,
			parameters_schema_json, action_config_json, spec_sha256,
			created_by_user_id, created_at
		) values (?, 1, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rbID, nullableUint64Ptr(req.TargetID), req.ActionKind, req.SOPMarkdown,
		string(schemaRaw), string(cfgRaw), specHash[:], actor.ID, nowUTC); err != nil {
		return model.RunbookDetail{}, fmt.Errorf("insert runbook v1: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runbook.id", Operation: model.AuditChangeAdd, After: rbID},
		{Field: "runbook.slug", Operation: model.AuditChangeAdd, After: req.Slug},
		{Field: "runbook.actionKind", Operation: model.AuditChangeAdd, After: req.ActionKind},
		{Field: "runbook.isGlobal", Operation: model.AuditChangeAdd, After: req.IsGlobal},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "runbook.created", changes); err != nil {
		return model.RunbookDetail{}, err
	}

	rb, err := scanRunbook(tx.QueryRowContext(ctx, `select `+runbookSelectCols+runbookBaseFrom+` where r.id = ?`, rbID))
	if err != nil {
		return model.RunbookDetail{}, err
	}
	versions, err := listRunbookVersionsTx(ctx, tx, rbID)
	if err != nil {
		return model.RunbookDetail{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookDetail{}, fmt.Errorf("commit create runbook tx: %w", err)
	}
	return model.RunbookDetail{Runbook: rb, Versions: versions}, nil
}

// CreateRunbookVersionWithAudit appends a write-once immutable version snapshot
// (`latest_version + 1`) without mutating existing published versions.
func (r *RunbookRepository) CreateRunbookVersionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runbookID uint64,
	req model.RunbookVersionCreateRequest,
	now time.Time,
) (model.RunbookVersion, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookVersion{}, fmt.Errorf("begin create runbook version tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rb, err := lockMutableRunbookTx(ctx, tx, actor, runbookID)
	if err != nil {
		return model.RunbookVersion{}, err
	}
	if rb.Status == model.RunbookStatusArchived {
		return model.RunbookVersion{}, fmt.Errorf("%w: archived runbooks cannot receive new versions", service.ErrConflict)
	}

	actionKind := rb.ActionKind
	if req.ActionKind != nil {
		actionKind = *req.ActionKind
	}
	targetID := rb.TargetID
	if req.TargetID != nil {
		targetID = req.TargetID
	}
	if actionKind == model.RunbookActionSOPOnly {
		targetID = nil
	}
	if err := verifyRunbookActionTargetTx(ctx, tx, actor, actionKind, targetID, rb.ScopeEnvironmentID); err != nil {
		return model.RunbookVersion{}, err
	}

	schema := nonNilParamSchema(req.ParametersSchema)
	schemaRaw, err := json.Marshal(schema)
	if err != nil {
		return model.RunbookVersion{}, err
	}
	cfgRaw, err := json.Marshal(req.ActionConfig)
	if err != nil {
		return model.RunbookVersion{}, err
	}
	specHash := model.ComputeRunbookVersionSpecSHA256(targetID, actionKind, req.SOPMarkdown, schema, req.ActionConfig)

	nextVer := rb.LatestVersion + 1
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		insert into runbook_versions (
			runbook_id, version, target_id, action_kind, sop_markdown,
			parameters_schema_json, action_config_json, spec_sha256,
			created_by_user_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rb.ID, nextVer, nullableUint64Ptr(targetID), actionKind, req.SOPMarkdown,
		string(schemaRaw), string(cfgRaw), specHash[:], actor.ID, nowUTC); err != nil {
		return model.RunbookVersion{}, fmt.Errorf("insert runbook version: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		update runbooks
		set latest_version = ?, target_id = ?, action_kind = ?, updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, nextVer, nullableUint64Ptr(targetID), actionKind, actor.ID, nowUTC, rb.ID); err != nil {
		return model.RunbookVersion{}, fmt.Errorf("update runbook latest version: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runbook.id", Operation: model.AuditChangeUpdate, After: rb.ID},
		{Field: "runbook.version", Operation: model.AuditChangeAdd, After: nextVer},
		{Field: "runbook.actionKind", Operation: model.AuditChangeUpdate, After: actionKind},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "runbook.version_created", changes); err != nil {
		return model.RunbookVersion{}, err
	}

	created, err := scanRunbookVersion(tx.QueryRowContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ? and version = ?
	`, rb.ID, nextVer))
	if err != nil {
		return model.RunbookVersion{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookVersion{}, fmt.Errorf("commit create runbook version tx: %w", err)
	}
	return created, nil
}

func (r *RunbookRepository) PublishRunbookWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runbookID uint64,
	targetVersion *uint32,
	now time.Time,
) (model.Runbook, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.Runbook{}, fmt.Errorf("begin publish runbook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rb, err := lockMutableRunbookTx(ctx, tx, actor, runbookID)
	if err != nil {
		return model.Runbook{}, err
	}
	if rb.Status == model.RunbookStatusArchived {
		return model.Runbook{}, fmt.Errorf("%w: archived runbook cannot be published", service.ErrConflict)
	}
	verNum := rb.LatestVersion
	if targetVersion != nil {
		verNum = *targetVersion
	}
	ver, err := scanRunbookVersion(tx.QueryRowContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ? and version = ?
	`, rb.ID, verNum))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Runbook{}, fmt.Errorf("%w: runbook version %d does not exist", service.ErrValidationFailed, verNum)
		}
		return model.Runbook{}, err
	}
	if err := verifyRunbookActionTargetTx(ctx, tx, actor, ver.ActionKind, ver.TargetID, rb.ScopeEnvironmentID); err != nil {
		return model.Runbook{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update runbooks
		set published_version = ?, target_id = ?, action_kind = ?, status = 'published',
		    updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, ver.Version, nullableUint64Ptr(ver.TargetID), ver.ActionKind, actor.ID, nowUTC, rb.ID); err != nil {
		return model.Runbook{}, fmt.Errorf("publish runbook: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "runbook.id", Operation: model.AuditChangeUpdate, After: rb.ID},
		{Field: "runbook.publishedVersion", Operation: model.AuditChangeUpdate, After: ver.Version},
		{Field: "runbook.status", Operation: model.AuditChangeUpdate, Before: rb.Status, After: model.RunbookStatusPublished},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "runbook.published", changes); err != nil {
		return model.Runbook{}, err
	}
	updated, err := scanRunbook(tx.QueryRowContext(ctx, `select `+runbookSelectCols+runbookBaseFrom+` where r.id = ?`, rb.ID))
	if err != nil {
		return model.Runbook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runbook{}, fmt.Errorf("commit publish runbook tx: %w", err)
	}
	return updated, nil
}

func (r *RunbookRepository) ArchiveRunbookWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runbookID uint64,
	now time.Time,
) (model.Runbook, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.Runbook{}, fmt.Errorf("begin archive runbook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rb, err := lockMutableRunbookTx(ctx, tx, actor, runbookID)
	if err != nil {
		return model.Runbook{}, err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update runbooks set status = 'archived', updated_by_user_id = ?, updated_at = ? where id = ?
	`, actor.ID, nowUTC, rb.ID); err != nil {
		return model.Runbook{}, fmt.Errorf("archive runbook: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "runbook.id", Operation: model.AuditChangeUpdate, After: rb.ID},
		{Field: "runbook.status", Operation: model.AuditChangeUpdate, Before: rb.Status, After: model.RunbookStatusArchived},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "runbook.archived", changes); err != nil {
		return model.Runbook{}, err
	}
	updated, err := scanRunbook(tx.QueryRowContext(ctx, `select `+runbookSelectCols+runbookBaseFrom+` where r.id = ?`, rb.ID))
	if err != nil {
		return model.Runbook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runbook{}, fmt.Errorf("commit archive runbook tx: %w", err)
	}
	return updated, nil
}

// ListSuggestedRunbooksForIncident returns published runbooks matching ruleKey
// and/or resourceType strictly filtered by live AccessScope OR is_global=1 ([W1-P0-10]).
func (r *RunbookRepository) ListSuggestedRunbooksForIncident(ctx context.Context, ruleKey *string, resourceType string, limit int) ([]model.SuggestedRunbookSummary, error) {
	ruleKeyStr := ""
	if ruleKey != nil {
		ruleKeyStr = strings.TrimSpace(*ruleKey)
	}
	resTypeStr := strings.TrimSpace(resourceType)
	hasRule := ruleKeyStr != "" && len(ruleKeyStr) <= 64
	hasResType := resTypeStr != "" && len(resTypeStr) <= 64 && isPureASCII(resTypeStr)
	if !hasRule && !hasResType {
		return []model.SuggestedRunbookSummary{}, nil
	}
	if limit <= 0 || limit > 25 {
		limit = 10
	}

	var conds []string
	var args []any
	joinClause := ""
	conds = append(conds, "r.status = 'published'", "r.published_version is not null")
	if pred, predArgs, restricted := runbookReadScopePredicate(ctx); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if service.RequirePersonalMFAForProductionTier(ctx, nil) != nil {
		joinClause = "join environments e on e.id = r.scope_environment_id"
		conds = append(conds, "r.is_global = 0", "r.scope_environment_id is not null", "e.tier in ('staging', 'development', 'test')")
	}

	var matchBranches []string
	if hasRule {
		matchBranches = append(matchBranches, "r.rule_key = ?")
		args = append(args, []byte(strings.TrimSpace(*ruleKey)))
	}
	if hasResType {
		matchBranches = append(matchBranches, "r.resource_type = ?")
		args = append(args, strings.TrimSpace(resourceType))
	}
	conds = append(conds, "("+strings.Join(matchBranches, " or ")+")")
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, `
		select r.id, r.slug, r.name, r.action_kind, r.requires_approval, r.published_version, r.rule_key, r.resource_type
		from runbooks r
		`+joinClause+`
		where `+strings.Join(conds, " and ")+`
		order by (r.rule_key is not null) desc, r.id asc
		limit ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list suggested runbooks: %w", err)
	}
	defer rows.Close()

	out := make([]model.SuggestedRunbookSummary, 0)
	for rows.Next() {
		var s model.SuggestedRunbookSummary
		var reqAppInt int
		var ruleBytes []byte
		var resType sql.NullString
		if scanErr := rows.Scan(&s.ID, &s.Slug, &s.Name, &s.ActionKind, &reqAppInt, &s.PublishedVersion, &ruleBytes, &resType); scanErr != nil {
			return nil, scanErr
		}
		s.RequiresApproval = reqAppInt != 0
		if len(ruleBytes) > 0 {
			v := string(ruleBytes)
			s.RuleKey = &v
		}
		s.ResourceType = nullStringToPtr(resType)
		switch {
		case hasRule && s.RuleKey != nil && *s.RuleKey == strings.TrimSpace(*ruleKey):
			s.MatchReason = "rule_key"
		default:
			s.MatchReason = "resource_type"
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func lockMutableRunbookTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, id uint64) (model.Runbook, error) {
	query := `select ` + runbookSelectCols + runbookBaseFrom + ` where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := runbookReadScopePredicate(ctx); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update of r"
	rb, err := scanRunbook(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Runbook{}, service.ErrRunbookNotFound
		}
		return model.Runbook{}, err
	}
	if rb.IsGlobal && actor.Role != "admin" {
		return model.Runbook{}, service.ErrQueryCredentialForbidden
	}
	return rb, nil
}

func verifyRunbookActionTargetTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, actionKind string, targetID *uint64, runbookEnvID *uint64) error {
	wantType := model.RequiredTargetTypeForAction(actionKind)
	if wantType == "" {
		if targetID != nil {
			return fmt.Errorf("%w: sop_only runbook must not reference a targetId", service.ErrValidationFailed)
		}
		return nil
	}
	if targetID == nil || *targetID == 0 {
		return fmt.Errorf("%w: actionKind %s requires a configured targetId", service.ErrValidationFailed, actionKind)
	}
	var (
		gotType    string
		enabledInt int
		tEnvNull   sql.Null[uint64]
		tTierNull  sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `
		select rt.target_type, rt.enabled, rt.scope_environment_id, e.tier
		from runbook_targets rt
		left join environments e on e.id = rt.scope_environment_id
		where rt.id = ?
		for share of rt
	`, *targetID).Scan(&gotType, &enabledInt, &tEnvNull, &tTierNull); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrRunbookTargetNotFound
		}
		return fmt.Errorf("verify runbook target: %w", err)
	}

	tEnvID := nullUint64ToPtr(tEnvNull)
	tEnvTier := nullStringToPtr(tTierNull)
	targetIsProdOrGlobal := tEnvID == nil || isProdOrGlobalTier(tEnvTier)

	// Enforce live scope visibility BEFORE revealing target_type or enabled state
	// so scoped non-admins cannot probe foreign or production target IDs ([BLOCK-P0-1]).
	scope, hasScope := model.AccessScopeFromContext(ctx)
	if hasScope && scope.IsRestricted() {
		if targetIsProdOrGlobal {
			if actor.Role != "admin" {
				return service.ErrRunbookTargetNotFound
			}
		} else if !scope.MayAllowScopeDimensions(tEnvID, nil) {
			return service.ErrRunbookTargetNotFound
		}
	}

	if targetIsProdOrGlobal {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, tEnvTier); err != nil {
			return err
		}
		if tEnvID != nil && runbookEnvID != nil && *runbookEnvID != *tEnvID {
			return fmt.Errorf("%w: runbook scopeEnvironmentId does not match target scopeEnvironmentId", service.ErrValidationFailed)
		}
	} else if runbookEnvID == nil || *runbookEnvID != *tEnvID {
		return fmt.Errorf("%w: non-production runbook target requires matching runbook scopeEnvironmentId", service.ErrValidationFailed)
	}

	if enabledInt == 0 {
		return service.ErrRunbookTargetDisabled
	}
	if gotType != wantType {
		return fmt.Errorf("%w: actionKind %s requires targetType %s, got %s", service.ErrValidationFailed, actionKind, wantType, gotType)
	}
	return nil
}

func listRunbookVersionsTx(ctx context.Context, q sqlQuerier, runbookID uint64) ([]model.RunbookVersion, error) {
	rows, err := q.QueryContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ?
		order by version desc
	`, runbookID)
	if err != nil {
		return nil, fmt.Errorf("list runbook versions: %w", err)
	}
	defer rows.Close()
	out := make([]model.RunbookVersion, 0)
	for rows.Next() {
		v, scanErr := scanRunbookVersion(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanRunbook(s alertRowScanner) (model.Runbook, error) {
	var rb model.Runbook
	var (
		teamID, envID, ownerID, targetID, updatedBy sql.Null[uint64]
		pubVer                                      sql.Null[uint32]
		isGlobalInt, reqAppInt                      int
		ruleBytes                                   []byte
		resType, targetName, targetType             sql.NullString
		envName, envTier, teamName                  sql.NullString
	)
	if err := s.Scan(
		&rb.ID, &rb.Slug, &rb.Name, &rb.Description,
		&teamID, &envID, &ownerID, &isGlobalInt,
		&targetID, &rb.ActionKind, &reqAppInt, &ruleBytes, &resType,
		&rb.LatestVersion, &pubVer, &rb.Status,
		&rb.CreatedByUserID, &updatedBy, &rb.CreatedAt, &rb.UpdatedAt,
		&targetName, &targetType, &envName, &envTier, &teamName,
	); err != nil {
		return model.Runbook{}, err
	}
	rb.OwningTeamID = nullUint64ToPtr(teamID)
	rb.ScopeEnvironmentID = nullUint64ToPtr(envID)
	rb.ScopeOwnerID = nullUint64ToPtr(ownerID)
	rb.IsGlobal = isGlobalInt != 0
	rb.TargetID = nullUint64ToPtr(targetID)
	rb.RequiresApproval = reqAppInt != 0
	if len(ruleBytes) > 0 {
		v := string(ruleBytes)
		rb.RuleKey = &v
	}
	rb.ResourceType = nullStringToPtr(resType)
	if pubVer.Valid {
		v := pubVer.V
		rb.PublishedVersion = &v
	}
	rb.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rb.TargetName = nullStringToPtr(targetName)
	rb.TargetType = nullStringToPtr(targetType)
	rb.EnvironmentName = nullStringToPtr(envName)
	rb.EnvironmentTier = nullStringToPtr(envTier)
	rb.OwningTeamName = nullStringToPtr(teamName)
	rb.CreatedAt = rb.CreatedAt.UTC()
	rb.UpdatedAt = rb.UpdatedAt.UTC()
	return rb, nil
}

func scanRunbookVersion(s alertRowScanner) (model.RunbookVersion, error) {
	var v model.RunbookVersion
	var targetID sql.Null[uint64]
	var schemaRaw, cfgRaw, specHash []byte
	if err := s.Scan(
		&v.ID, &v.RunbookID, &v.Version, &targetID, &v.ActionKind, &v.SOPMarkdown,
		&schemaRaw, &cfgRaw, &specHash, &v.CreatedByUserID, &v.CreatedAt,
	); err != nil {
		return model.RunbookVersion{}, err
	}
	v.TargetID = nullUint64ToPtr(targetID)
	v.ParametersSchema = []model.RunbookParamSchema{}
	if len(schemaRaw) > 0 {
		_ = json.Unmarshal(schemaRaw, &v.ParametersSchema)
	}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &v.ActionConfig)
	}
	v.SpecSHA256 = hex.EncodeToString(specHash)
	v.CreatedAt = v.CreatedAt.UTC()
	return v, nil
}

func nonNilParamSchema(in []model.RunbookParamSchema) []model.RunbookParamSchema {
	if in == nil {
		return []model.RunbookParamSchema{}
	}
	return in
}

func nullableBytesPtr(s *string) any {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return []byte(strings.TrimSpace(*s))
}

func classifyRunbookError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		return nil
	}
	if strings.Contains(me.Message, "uk_runbooks_slug") {
		return service.ErrRunbookSlugConflict
	}
	return service.ErrConflict
}

var _ service.IncidentRunbookSuggester = (*RunbookRepository)(nil)
