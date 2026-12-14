package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// SQLRolloutRepository persists normalized rollout pipeline templates, progressive
// rollout runs, atomic stage transitions, and shared InnoDB execution gates.
type SQLRolloutRepository struct {
	db          *sql.DB
	approvalTTL time.Duration
}

// NewSQLRolloutRepository constructs a MySQL-backed SQLRolloutRepository.
func NewSQLRolloutRepository(db *sql.DB, approvalTTL time.Duration) *SQLRolloutRepository {
	if approvalTTL <= 0 {
		approvalTTL = 24 * time.Hour
	}
	return &SQLRolloutRepository{db: db, approvalTTL: approvalTTL}
}

func (r *SQLRolloutRepository) ListPipelines(ctx context.Context, owningTeamID uint64) ([]model.SQLRolloutPipeline, error) {
	var conds []string
	var args []any
	if pred, predArgs, restricted := teamScopePredicate(ctx, "p.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if owningTeamID > 0 {
		conds = append(conds, "p.owning_team_id = ?")
		args = append(args, owningTeamID)
	}
	q := `
		select p.id, p.name, p.description, p.owning_team_id, p.enabled, p.version,
		       p.created_by_user_id, p.updated_by_user_id, p.created_at, p.updated_at
		from sql_rollout_pipelines p
	`
	if len(conds) > 0 {
		q += " where " + strings.Join(conds, " and ")
	}
	q += " order by p.updated_at desc, p.id desc"

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list sql rollout pipelines: %w", err)
	}
	defer rows.Close()

	out := make([]model.SQLRolloutPipeline, 0)
	for rows.Next() {
		p, sErr := scanRolloutPipelineHeader(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		stages, sErr := loadPipelineStages(ctx, r.db, out[i].ID)
		if sErr != nil {
			return nil, sErr
		}
		out[i].Stages = stages
	}
	return out, nil
}

func (r *SQLRolloutRepository) GetPipelineByID(ctx context.Context, id uint64) (*model.SQLRolloutPipeline, error) {
	return loadScopedPipelineByID(ctx, r.db, id, false)
}

func loadScopedPipelineByID(ctx context.Context, q sqlQueryer, id uint64, forUpdate bool) (*model.SQLRolloutPipeline, error) {
	stmt := `
		select p.id, p.name, p.description, p.owning_team_id, p.enabled, p.version,
		       p.created_by_user_id, p.updated_by_user_id, p.created_at, p.updated_at
		from sql_rollout_pipelines p
		where p.id = ?
	`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "p.owning_team_id"); restricted {
		stmt += " and " + pred
		args = append(args, predArgs...)
	}
	if forUpdate {
		stmt += " for update"
	}
	p, err := scanRolloutPipelineHeader(q.QueryRowContext(ctx, stmt, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLRolloutPipelineNotFound
		}
		return nil, err
	}
	stages, err := loadPipelineStages(ctx, q, p.ID)
	if err != nil {
		return nil, err
	}
	p.Stages = stages
	return &p, nil
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanRolloutPipelineHeader(row interface{ Scan(...any) error }) (model.SQLRolloutPipeline, error) {
	var (
		p          model.SQLRolloutPipeline
		enabledInt int
		updBy      sql.Null[uint64]
	)
	if err := row.Scan(
		&p.ID, &p.Name, &p.Description, &p.OwningTeamID, &enabledInt, &p.Version,
		&p.CreatedByUserID, &updBy, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	p.Enabled = enabledInt != 0
	p.UpdatedByUserID = nullUint64ToPtr(updBy)
	return p, nil
}

func loadPipelineStages(ctx context.Context, q sqlQueryer, pipelineID uint64) ([]model.SQLRolloutPipelineStage, error) {
	sRows, err := q.QueryContext(ctx, `
		select id, stage_ordinal, name, stage_mode, require_stage_approval
		from sql_rollout_pipeline_stages
		where pipeline_id = ?
		order by stage_ordinal asc
	`, pipelineID)
	if err != nil {
		return nil, err
	}
	stages := make([]model.SQLRolloutPipelineStage, 0)
	stageByID := make(map[uint64]int)
	for sRows.Next() {
		var (
			st     model.SQLRolloutPipelineStage
			reqApp int
		)
		if err := sRows.Scan(&st.ID, &st.StageOrdinal, &st.Name, &st.StageMode, &reqApp); err != nil {
			_ = sRows.Close()
			return nil, err
		}
		st.RequireStageApproval = reqApp != 0
		st.Targets = []model.SQLRolloutPipelineStageTarget{}
		stageByID[st.ID] = len(stages)
		stages = append(stages, st)
	}
	if err := sRows.Err(); err != nil {
		_ = sRows.Close()
		return nil, err
	}
	_ = sRows.Close()
	if len(stages) == 0 {
		return stages, nil
	}

	tRows, err := q.QueryContext(ctx, `
		select t.id, t.stage_id, t.target_ordinal, t.target_resource_id,
		       t.database_name, t.schema_name, t.canonical_db_key,
		       t.exec_credential_id, t.execution_mode
		from sql_rollout_pipeline_stage_targets t
		join sql_rollout_pipeline_stages s on s.id = t.stage_id
		where s.pipeline_id = ?
		order by s.stage_ordinal asc, t.target_ordinal asc
	`, pipelineID)
	if err != nil {
		return nil, err
	}
	defer tRows.Close()
	for tRows.Next() {
		var (
			tgt     model.SQLRolloutPipelineStageTarget
			stageID uint64
		)
		if err := tRows.Scan(
			&tgt.ID, &stageID, &tgt.TargetOrdinal, &tgt.TargetResourceID,
			&tgt.DatabaseName, &tgt.SchemaName, &tgt.CanonicalDBKey,
			&tgt.ExecCredentialID, &tgt.ExecutionMode,
		); err != nil {
			return nil, err
		}
		if idx, ok := stageByID[stageID]; ok {
			stages[idx].Targets = append(stages[idx].Targets, tgt)
		}
	}
	return stages, tRows.Err()
}

func validateAndInsertPipelineStagesTx(
	ctx context.Context,
	tx *sql.Tx,
	pipelineID uint64,
	stages []model.SQLRolloutPipelineStage,
	nowStr string,
) error {
	for sIdx, st := range stages {
		stageOrd := uint32(sIdx + 1)
		sRes, err := tx.ExecContext(ctx, `
			insert into sql_rollout_pipeline_stages (
				pipeline_id, stage_ordinal, name, stage_mode, require_stage_approval, created_at
			) values (?, ?, ?, ?, ?, ?)
		`, pipelineID, stageOrd, strings.TrimSpace(st.Name), st.StageMode, boolToTinyInt(st.RequireStageApproval), nowStr)
		if err != nil {
			return fmt.Errorf("insert rollout pipeline stage %d: %w", stageOrd, err)
		}
		stageID64, _ := sRes.LastInsertId()
		stageID := uint64(stageID64)

		seenKeys := make(map[string]struct{}, len(st.Targets))
		for tIdx, tgt := range st.Targets {
			tgtOrd := uint32(tIdx + 1)
			// Verify target resource exists under actor's live AccessScope and matches db_execution_credentials.
			resQuery := `select r.id, r.environment_id, env.tier from resources r join environments env on env.id = r.environment_id where r.id = ? and r.archived_at is null`
			resArgs := []any{tgt.TargetResourceID}
			if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
				resQuery += " and (" + pred + ")"
				resArgs = append(resArgs, predArgs...)
			}
			var (
				resID   uint64
				envID   uint64
				envTier string
			)
			if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&resID, &envID, &envTier); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: stage %d target resource %d not found or out of scope", service.ErrValidationFailed, stageOrd, tgt.TargetResourceID)
				}
				return err
			}
			var (
				credResID uint64
				credEng   string
				credEn    int
			)
			if err := tx.QueryRowContext(ctx, `select resource_id, engine, enabled from db_execution_credentials where id = ?`, tgt.ExecCredentialID).Scan(&credResID, &credEng, &credEn); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: stage %d execCredentialId %d not found", service.ErrValidationFailed, stageOrd, tgt.ExecCredentialID)
				}
				return err
			}
			if credResID != tgt.TargetResourceID || credEn == 0 {
				return fmt.Errorf("%w: stage %d execCredentialId %d does not match enabled targetResourceId %d", service.ErrValidationFailed, stageOrd, tgt.ExecCredentialID, tgt.TargetResourceID)
			}
			if !model.ModeCompatibleWithEngine(credEng, tgt.ExecutionMode) {
				return fmt.Errorf("%w: stage %d executionMode %q incompatible with engine %q", service.ErrValidationFailed, stageOrd, tgt.ExecutionMode, credEng)
			}
			if credEng == model.DBExecEnginePostgreSQL && strings.TrimSpace(tgt.SchemaName) == "" {
				return fmt.Errorf("%w: stage %d PostgreSQL target requires explicit schemaName", service.ErrValidationFailed, stageOrd)
			}
			canonicalKey := model.CanonicalDBLockKey(credEng, strings.TrimSpace(tgt.DatabaseName), strings.TrimSpace(tgt.SchemaName))
			slotKey := fmt.Sprintf("%d:%s", tgt.TargetResourceID, canonicalKey)
			if _, dup := seenKeys[slotKey]; dup {
				return fmt.Errorf("%w: duplicate target database slot (%d, %s) in stage %d", service.ErrSQLRolloutPipelineConflict, tgt.TargetResourceID, canonicalKey, stageOrd)
			}
			seenKeys[slotKey] = struct{}{}

			if _, err := tx.ExecContext(ctx, `
				insert into sql_rollout_pipeline_stage_targets (
					stage_id, target_ordinal, target_resource_id, database_name, schema_name,
					canonical_db_key, exec_credential_id, execution_mode, created_at
				) values (?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, stageID, tgtOrd, tgt.TargetResourceID, strings.TrimSpace(tgt.DatabaseName), strings.TrimSpace(tgt.SchemaName),
				canonicalKey, tgt.ExecCredentialID, tgt.ExecutionMode, nowStr); err != nil {
				if isDuplicateKey(err) {
					return service.ErrSQLRolloutPipelineConflict
				}
				return fmt.Errorf("insert rollout pipeline target: %w", err)
			}
		}
	}
	return nil
}

func (r *SQLRolloutRepository) CreatePipelineWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.SQLRolloutPipelineCreateRequest,
	now time.Time,
) (model.SQLRolloutPipeline, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if pred, predArgs, restricted := teamScopePredicate(ctx, "t.id"); restricted {
		var ok int
		args := append([]any{req.OwningTeamID}, predArgs...)
		if err := tx.QueryRowContext(ctx, `select 1 from teams t where t.id = ? and t.archived_at is null and `+pred, args...).Scan(&ok); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.SQLRolloutPipeline{}, service.ErrQueryCredentialForbidden
			}
			return model.SQLRolloutPipeline{}, err
		}
	} else {
		var ok int
		if err := tx.QueryRowContext(ctx, `select 1 from teams where id = ? and archived_at is null`, req.OwningTeamID).Scan(&ok); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.SQLRolloutPipeline{}, fmt.Errorf("%w: owningTeamId %d not found", service.ErrValidationFailed, req.OwningTeamID)
			}
			return model.SQLRolloutPipeline{}, err
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		insert into sql_rollout_pipelines (
			name, description, owning_team_id, enabled, version,
			created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, 1, ?, ?, ?)
	`, strings.TrimSpace(req.Name), strings.TrimSpace(req.Description), req.OwningTeamID, boolToTinyInt(enabled), actor.ID, nowStr, nowStr)
	if err != nil {
		if isDuplicateKey(err) {
			return model.SQLRolloutPipeline{}, service.ErrSQLRolloutPipelineConflict
		}
		return model.SQLRolloutPipeline{}, err
	}
	pipeID64, _ := res.LastInsertId()
	pipeID := uint64(pipeID64)

	if err := validateAndInsertPipelineStagesTx(ctx, tx, pipeID, req.Stages, nowStr); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.pipeline.created", []model.AuditChange{
		{Field: "rollout.pipelineId", Operation: model.AuditChangeAdd, After: pipeID},
		{Field: "rollout.stageCount", Operation: model.AuditChangeAdd, After: len(req.Stages)},
	}); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	created, err := loadScopedPipelineByID(ctx, tx, pipeID, false)
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	return *created, nil
}

func (r *SQLRolloutRepository) UpdatePipelineWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.SQLRolloutPipelineUpdateRequest,
	now time.Time,
) (model.SQLRolloutPipeline, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadScopedPipelineByID(ctx, tx, id, true)
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if cur.Version != req.ExpectedVersion {
		return model.SQLRolloutPipeline{}, service.ErrSQLRolloutPipelineConflict
	}
	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		update sql_rollout_pipelines
		set name = ?, description = ?, enabled = ?,
		    updated_by_user_id = ?, version = version + 1, updated_at = ?
		where id = ? and version = ?
	`, strings.TrimSpace(req.Name), strings.TrimSpace(req.Description), boolToTinyInt(req.Enabled), actor.ID, nowStr, id, req.ExpectedVersion)
	if err != nil {
		if isDuplicateKey(err) {
			return model.SQLRolloutPipeline{}, service.ErrSQLRolloutPipelineConflict
		}
		return model.SQLRolloutPipeline{}, err
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		return model.SQLRolloutPipeline{}, service.ErrSQLRolloutPipelineConflict
	}

	// Replace normalized stages & targets cleanly (existing runs keep their own snapshotted targets!).
	if _, err := tx.ExecContext(ctx, `
		delete t from sql_rollout_pipeline_stage_targets t
		join sql_rollout_pipeline_stages s on s.id = t.stage_id
		where s.pipeline_id = ?
	`, id); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if _, err := tx.ExecContext(ctx, `delete from sql_rollout_pipeline_stages where pipeline_id = ?`, id); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if err := validateAndInsertPipelineStagesTx(ctx, tx, id, req.Stages, nowStr); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.pipeline.updated", []model.AuditChange{
		{Field: "rollout.pipelineId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "rollout.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: cur.Version + 1},
	}); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	updated, err := loadScopedPipelineByID(ctx, tx, id, false)
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	return *updated, nil
}

func (r *SQLRolloutRepository) DeletePipelineWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := loadScopedPipelineByID(ctx, tx, id, true); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		delete t from sql_rollout_pipeline_stage_targets t
		join sql_rollout_pipeline_stages s on s.id = t.stage_id
		where s.pipeline_id = ?
	`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from sql_rollout_pipeline_stages where pipeline_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from sql_rollout_pipelines where id = ?`, id); err != nil {
		if isMySQLForeignKeyError(err) {
			return service.ErrSQLRolloutPipelineInUse
		}
		return err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.pipeline.deleted", []model.AuditChange{
		{Field: "rollout.pipelineId", Operation: model.AuditChangeRemove, Before: id},
	}); err != nil {
		return err
	}
	return tx.Commit()
}

type rolloutCreateParams struct {
	PipelineID       uint64
	RequiredTeamID   *uint64
	Title            string
	Description      string
	ChangeType       string
	RiskLevel        string
	RollbackPlan     *string
	SQLText          string
	SQLSHA256        string
	SourceKind       string
	GitOpsRevisionID *uint64
	GitRepo          *string
	GitBranch        *string
	GitCommitSHA     *string
	GitPRNumber      *uint32
	GitPRURL         *string
	GitFilePath      *string
	Now              time.Time
}

func (r *SQLRolloutRepository) CreateRunWithChildrenTx(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.SQLRolloutCreateRequest,
	sqlSHA256 string,
	now time.Time,
) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	risk := strings.TrimSpace(req.RiskLevel)
	if risk == "" {
		risk = model.ChangeRiskMedium
	}
	run, err := createRolloutRunWithChildrenInTx(ctx, tx, actor, rolloutCreateParams{
		PipelineID:   req.PipelineID,
		Title:        strings.TrimSpace(req.Title),
		Description:  strings.TrimSpace(req.Description),
		ChangeType:   req.ChangeType,
		RiskLevel:    risk,
		RollbackPlan: req.RollbackPlan,
		SQLText:      req.SQL,
		SQLSHA256:    sqlSHA256,
		SourceKind:   model.SQLRolloutSourceManual,
		Now:          now,
	})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return run, nil
}

// createRolloutRunWithChildrenInTx atomically snapshots a pipeline's stages/targets,
// creates the parent sql_rollout_runs row, creates 1:1 first-class managed_sql
// draft ChangeRequests for every target, and binds them in sql_rollout_run_targets.
func createRolloutRunWithChildrenInTx(
	ctx context.Context,
	tx *sql.Tx,
	actor service.AuthenticatedUser,
	p rolloutCreateParams,
) (model.SQLRolloutRun, error) {
	pipe, err := loadScopedPipelineByID(ctx, tx, p.PipelineID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if !pipe.Enabled || len(pipe.Stages) == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: pipeline %d is disabled or has no stages", service.ErrValidationFailed, pipe.ID)
	}
	if p.RequiredTeamID != nil && pipe.OwningTeamID != *p.RequiredTeamID {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: selected pipeline does not belong to revision team", service.ErrValidationFailed)
	}

	nowStr := formatMySQLUTC(p.Now)
	var prNumArg any
	if p.GitPRNumber != nil {
		prNumArg = *p.GitPRNumber
	}
	tmpRunKey := newTempEntityKey("TMPROL")
	runRes, err := tx.ExecContext(ctx, `
		insert into sql_rollout_runs (
			run_key, pipeline_id, owning_team_id, title, description,
			change_type, risk_level, sql_text, sql_sha256, source_kind,
			gitops_revision_id, git_repo, git_branch, git_commit_sha,
			git_pr_number, git_pr_url, git_file_path,
			status, current_stage_ordinal, stage_count,
			created_by_user_id, version, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'draft', 1, ?, ?, 1, ?, ?)
	`, tmpRunKey, pipe.ID, pipe.OwningTeamID, p.Title, p.Description,
		p.ChangeType, p.RiskLevel, p.SQLText, p.SQLSHA256, p.SourceKind,
		nullableUint64Ptr(p.GitOpsRevisionID), nullableStringPtr(p.GitRepo), nullableStringPtr(p.GitBranch), nullableStringPtr(p.GitCommitSHA),
		prNumArg, nullableStringPtr(p.GitPRURL), nullableStringPtr(p.GitFilePath),
		len(pipe.Stages), actor.ID, nowStr, nowStr)
	if err != nil {
		if isDuplicateKey(err) {
			return model.SQLRolloutRun{}, service.ErrGitOpsRevisionInvalidTransition
		}
		return model.SQLRolloutRun{}, fmt.Errorf("insert sql_rollout_runs: %w", err)
	}
	runID64, _ := runRes.LastInsertId()
	runID := uint64(runID64)
	runKey := fmt.Sprintf("ROL-%06d", runID)
	if _, err := tx.ExecContext(ctx, `update sql_rollout_runs set run_key = ? where id = ?`, runKey, runID); err != nil {
		return model.SQLRolloutRun{}, err
	}

	teamID := pipe.OwningTeamID
	for _, st := range pipe.Stages {
		for _, tgt := range st.Targets {
			resID := tgt.TargetResourceID
			resolved, sErr := resolveAndValidateGovernanceScopeTx(ctx, tx, &resID, nil, nil, &teamID, service.ErrResourceNotFound)
			if sErr != nil {
				return model.SQLRolloutRun{}, sErr
			}
			if resolved.ResourceID == nil || resolved.EnvironmentID == nil {
				return model.SQLRolloutRun{}, service.ErrResourceNotFound
			}
			var tierStr sql.NullString
			if err := tx.QueryRowContext(ctx, `select tier from environments where id = ?`, *resolved.EnvironmentID).Scan(&tierStr); err != nil {
				return model.SQLRolloutRun{}, err
			}
			if err := service.RequireMFAForProductionTier(ctx, nullStringToPtr(tierStr)); err != nil {
				return model.SQLRolloutRun{}, err
			}

			childTitle := truncateRunes(fmt.Sprintf("[%s S%d.%d] %s", runKey, st.StageOrdinal, tgt.TargetOrdinal, p.Title), model.MaxChangeTitleRunes)
			childDesc := truncateRunes(fmt.Sprintf("Progressive rollout %s stage %d (%s) target %d (%s): %s", runKey, st.StageOrdinal, st.Name, tgt.TargetOrdinal, tgt.DatabaseName, p.Description), model.MaxChangeDescriptionRunes)
			specHash := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
				Title:              childTitle,
				Description:        childDesc,
				ChangeType:         p.ChangeType,
				RiskLevel:          p.RiskLevel,
				ResourceID:         resolved.ResourceID,
				ScopeEnvironmentID: resolved.EnvironmentID,
				ScopeOwnerID:       resolved.OwnerID,
				OwningTeamID:       resolved.TeamID,
				RollbackPlan:       p.RollbackPlan,
			})

			tmpChgKey := newTempEntityKey("TMPCHG")
			chgRes, cErr := tx.ExecContext(ctx, `
				insert into change_requests (
					change_key, title, description, change_type, execution_kind, risk_level, status,
					resource_id, scope_environment_id, scope_owner_id, owning_team_id,
					rollback_plan, spec_sha256, requester_user_id, version, created_at, updated_at
				) values (?, ?, ?, ?, 'managed_sql', ?, 'draft', ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			`, tmpChgKey, childTitle, childDesc, p.ChangeType, p.RiskLevel,
				nullableUint64Ptr(resolved.ResourceID), nullableUint64Ptr(resolved.EnvironmentID),
				nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
				nullableStringPtr(p.RollbackPlan), specHash[:],
				actor.ID, nowStr, nowStr)
			if cErr != nil {
				return model.SQLRolloutRun{}, fmt.Errorf("insert rollout child change request: %w", cErr)
			}
			chgID64, _ := chgRes.LastInsertId()
			chgID := uint64(chgID64)
			chgKey := fmt.Sprintf("CHG-%06d", chgID)
			if _, err := tx.ExecContext(ctx, `update change_requests set change_key = ? where id = ?`, chgKey, chgID); err != nil {
				return model.SQLRolloutRun{}, err
			}

			if _, err := tx.ExecContext(ctx, `
				insert into sql_rollout_run_targets (
					rollout_run_id, stage_ordinal, stage_name, stage_mode, target_ordinal,
					target_resource_id, database_name, schema_name, canonical_db_key,
					exec_credential_id, execution_mode, change_request_id, created_at, updated_at
				) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, runID, st.StageOrdinal, st.Name, st.StageMode, tgt.TargetOrdinal,
				tgt.TargetResourceID, tgt.DatabaseName, tgt.SchemaName, tgt.CanonicalDBKey,
				tgt.ExecCredentialID, tgt.ExecutionMode, chgID, nowStr, nowStr); err != nil {
				return model.SQLRolloutRun{}, fmt.Errorf("insert sql_rollout_run_targets: %w", err)
			}
		}
	}

	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.run.created", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: runID},
		{Field: "rollout.runKey", Operation: model.AuditChangeAdd, After: runKey},
		{Field: "rollout.sourceKind", Operation: model.AuditChangeAdd, After: p.SourceKind},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *run, nil
}

const rolloutRunSelectCols = `
	r.id, r.run_key, r.pipeline_id, r.owning_team_id, r.title, r.description,
	r.change_type, r.risk_level, r.sql_text, r.sql_sha256, r.source_kind,
	r.gitops_revision_id, r.git_repo, r.git_branch, r.git_commit_sha,
	r.git_pr_number, r.git_pr_url, r.git_file_path,
	r.status, r.current_stage_ordinal, r.stage_count, r.paused_reason,
	r.created_by_user_id, r.version, r.created_at, r.updated_at
`

func scanRolloutRunHeader(row interface{ Scan(...any) error }, includeSQL bool) (model.SQLRolloutRun, error) {
	var (
		run                                                         model.SQLRolloutRun
		sqlText                                                     string
		revID                                                       sql.Null[uint64]
		gitRepo, gitBranch, gitSHA, gitPRURL, gitPath, pausedReason sql.NullString
		gitPRNum                                                    sql.Null[uint32]
	)
	if err := row.Scan(
		&run.ID, &run.RunKey, &run.PipelineID, &run.OwningTeamID, &run.Title, &run.Description,
		&run.ChangeType, &run.RiskLevel, &sqlText, &run.SQLSHA256, &run.SourceKind,
		&revID, &gitRepo, &gitBranch, &gitSHA,
		&gitPRNum, &gitPRURL, &gitPath,
		&run.Status, &run.CurrentStageOrdinal, &run.StageCount, &pausedReason,
		&run.CreatedByUserID, &run.Version, &run.CreatedAt, &run.UpdatedAt,
	); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if includeSQL {
		run.SQLText = sqlText
	}
	run.GitOpsRevisionID = nullUint64ToPtr(revID)
	run.GitRepo = nullStringToPtr(gitRepo)
	run.GitBranch = nullStringToPtr(gitBranch)
	run.GitCommitSHA = nullStringToPtr(gitSHA)
	if gitPRNum.Valid {
		v := gitPRNum.V
		run.GitPRNumber = &v
	}
	run.GitPRURL = nullStringToPtr(gitPRURL)
	run.GitFilePath = nullStringToPtr(gitPath)
	run.PausedReason = nullStringToPtr(pausedReason)
	return run, nil
}

func (r *SQLRolloutRepository) ListRuns(ctx context.Context, status string, pipelineID uint64, limit int) ([]model.SQLRolloutRun, error) {
	var conds []string
	var args []any
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if status != "" {
		conds = append(conds, "r.status = ?")
		args = append(args, status)
	}
	if pipelineID > 0 {
		conds = append(conds, "r.pipeline_id = ?")
		args = append(args, pipelineID)
	}
	q := `select ` + rolloutRunSelectCols + ` from sql_rollout_runs r`
	if len(conds) > 0 {
		q += " where " + strings.Join(conds, " and ")
	}
	q += " order by r.updated_at desc, r.id desc limit ?"
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list sql rollout runs: %w", err)
	}
	defer rows.Close()
	out := make([]model.SQLRolloutRun, 0)
	for rows.Next() {
		run, sErr := scanRolloutRunHeader(rows, false)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (r *SQLRolloutRepository) GetRunDetail(ctx context.Context, id uint64) (*model.SQLRolloutRun, error) {
	return loadScopedRolloutRunDetail(ctx, r.db, id, false)
}

func loadScopedRolloutRunDetail(ctx context.Context, q sqlQueryer, id uint64, forUpdate bool) (*model.SQLRolloutRun, error) {
	stmt := `select ` + rolloutRunSelectCols + ` from sql_rollout_runs r where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		stmt += " and " + pred
		args = append(args, predArgs...)
	}
	if forUpdate {
		stmt += " for update"
	}
	run, err := scanRolloutRunHeader(q.QueryRowContext(ctx, stmt, args...), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLRolloutRunNotFound
		}
		return nil, err
	}
	stages, err := loadRolloutRunStages(ctx, q, run.ID)
	if err != nil {
		return nil, err
	}
	run.Stages = stages
	return &run, nil
}

func loadRolloutRunStages(ctx context.Context, q sqlQueryer, runID uint64) ([]model.SQLRolloutStageView, error) {
	rows, err := q.QueryContext(ctx, `
		select t.id, t.stage_ordinal, t.stage_name, t.stage_mode, t.target_ordinal,
		       t.target_resource_id, coalesce(res.display_name, res.name, ''), env.tier,
		       t.database_name, t.schema_name, t.canonical_db_key,
		       t.exec_credential_id, t.execution_mode,
		       t.change_request_id, c.change_key, c.status,
		       (select p.id from change_sql_prechecks p where p.change_request_id = c.id order by p.id desc limit 1),
		       (select pl.id from change_sql_execution_plans pl where pl.change_request_id = c.id order by pl.id desc limit 1),
		       coalesce((select pl.plan_sha256 from change_sql_execution_plans pl where pl.change_request_id = c.id order by pl.id desc limit 1), ''),
		       c.approved_sql_execution_plan_id,
		       ex.id, coalesce(ex.execution_key, ''), coalesce(ex.status, ''),
		       t.canary_confirmed_by_user_id, t.canary_confirmed_at
		from sql_rollout_run_targets t
		join change_requests c on c.id = t.change_request_id
		left join resources res on res.id = t.target_resource_id
		left join environments env on env.id = res.environment_id
		left join change_sql_executions ex on ex.change_request_id = c.id
		where t.rollout_run_id = ?
		order by t.stage_ordinal asc, t.target_ordinal asc
	`, runID)
	if err != nil {
		return nil, fmt.Errorf("load rollout run targets: %w", err)
	}
	defer rows.Close()

	stages := make([]model.SQLRolloutStageView, 0)
	stageIdx := make(map[uint32]int)
	for rows.Next() {
		var (
			tv                   model.SQLRolloutRunTargetView
			stName, stMode       string
			envTier              sql.NullString
			preID, plID, appPlID sql.Null[uint64]
			exID, canaryBy       sql.Null[uint64]
			canaryAt             sql.NullTime
		)
		if err := rows.Scan(
			&tv.ID, &tv.StageOrdinal, &stName, &stMode, &tv.TargetOrdinal,
			&tv.TargetResourceID, &tv.TargetDisplayName, &envTier,
			&tv.DatabaseName, &tv.SchemaName, &tv.CanonicalDBKey,
			&tv.ExecCredentialID, &tv.ExecutionMode,
			&tv.ChangeRequestID, &tv.ChangeKey, &tv.ChangeStatus,
			&preID, &plID, &tv.LatestPlanSHA256,
			&appPlID,
			&exID, &tv.ExecutionKey, &tv.ExecutionStatus,
			&canaryBy, &canaryAt,
		); err != nil {
			return nil, err
		}
		tv.EnvironmentTier = nullStringToPtr(envTier)
		tv.LatestPrecheckID = nullUint64ToPtr(preID)
		tv.LatestPlanID = nullUint64ToPtr(plID)
		tv.ApprovedPlanID = nullUint64ToPtr(appPlID)
		tv.ExecutionID = nullUint64ToPtr(exID)
		tv.CanaryConfirmedByID = nullUint64ToPtr(canaryBy)
		if canaryAt.Valid {
			tm := canaryAt.Time.UTC()
			tv.CanaryConfirmedAt = &tm
		}
		idx, ok := stageIdx[tv.StageOrdinal]
		if !ok {
			idx = len(stages)
			stageIdx[tv.StageOrdinal] = idx
			stages = append(stages, model.SQLRolloutStageView{
				StageOrdinal: tv.StageOrdinal,
				StageName:    stName,
				StageMode:    stMode,
				Targets:      []model.SQLRolloutRunTargetView{},
			})
		}
		stages[idx].Targets = append(stages[idx].Targets, tv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range stages {
		st := &stages[i]
		st.AllCompiled = len(st.Targets) > 0
		st.AllApproved = len(st.Targets) > 0
		st.AllSucceeded = len(st.Targets) > 0
		for _, tv := range st.Targets {
			if tv.EnvironmentTier != nil && *tv.EnvironmentTier == model.EnvironmentTierProduction {
				st.TouchesProduction = true
			}
			if tv.LatestPlanID == nil || tv.LatestPrecheckID == nil || tv.LatestPlanSHA256 == "" {
				st.AllCompiled = false
			}
			if tv.ApprovedPlanID == nil || tv.ChangeStatus == model.ChangeStatusDraft || tv.ChangeStatus == model.ChangeStatusPendingApproval || tv.ChangeStatus == model.ChangeStatusRejected || tv.ChangeStatus == model.ChangeStatusCancelled {
				st.AllApproved = false
			}
			if tv.ExecutionStatus != model.SQLExecStatusSucceeded {
				st.AllSucceeded = false
			}
		}
		if st.AllCompiled {
			st.StagePlansDigestSHA256 = service.ComputeStagePlansDigest(st.Targets)
		}
		if st.StageMode == model.SQLRolloutStageModeCanaryThenRest && len(st.Targets) > 1 {
			if st.Targets[0].ExecutionStatus == model.SQLExecStatusSucceeded && st.Targets[0].CanaryConfirmedAt == nil && st.Targets[1].ExecutionStatus == "" {
				st.AwaitingCanaryConfirm = true
			}
		}
	}
	return stages, nil
}

func (r *SQLRolloutRepository) SubmitStageTx(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	now time.Time,
) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Canonical lock order: sql_rollout_runs FIRST, then child change_requests ASC.
	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status == model.SQLRolloutStatusCancelled || run.Status == model.SQLRolloutStatusFailed || run.Status == model.SQLRolloutStatusCompleted || run.Status == model.SQLRolloutStatusPaused {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}
	var stageTargets []model.SQLRolloutRunTargetView
	for _, st := range run.Stages {
		if st.StageOrdinal == stageOrdinal {
			stageTargets = st.Targets
			break
		}
	}
	if len(stageTargets) == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: stage %d not found", service.ErrValidationFailed, stageOrdinal)
	}

	childIDs := make([]uint64, len(stageTargets))
	for i, t := range stageTargets {
		childIDs[i] = t.ChangeRequestID
	}
	slices.Sort(childIDs)

	nowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	for _, cid := range childIDs {
		cur, storedHash, lErr := lockScopedChangeRequestTx(ctx, tx, cid)
		if lErr != nil {
			return model.SQLRolloutRun{}, lErr
		}
		if cur.Status != model.ChangeStatusDraft || cur.ExecutionKind != model.ChangeExecutionKindManagedSQL {
			return model.SQLRolloutRun{}, service.ErrChangeInvalidTransition
		}
		if !verifyChangeSpecHash(cur, storedHash) {
			return model.SQLRolloutRun{}, service.ErrChangeSpecChanged
		}
		pre, pErr := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cid)
		if pErr != nil {
			return model.SQLRolloutRun{}, pErr
		}
		pl, plErr := loadLatestSQLExecPlanForShareTx(ctx, tx, cid)
		if plErr != nil {
			return model.SQLRolloutRun{}, plErr
		}
		if pre == nil || pl == nil || pl.PrecheckID != pre.ID || pl.ChangeSpecSHA256 != cur.SpecSHA256 {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanMismatch
		}
		if pre.SQLSHA256 != run.SQLSHA256 {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanMismatch
		}
		ts := nowUTC
		if ts.Before(pre.CreatedAt) {
			ts = pre.CreatedAt
		}
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'pending_approval', version = version + 1, updated_at = ?
			where id = ?
		`, formatMySQLUTC(ts), cid); err != nil {
			return model.SQLRolloutRun{}, err
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.submitted", []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusPendingApproval},
			{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
		}); err != nil {
			return model.SQLRolloutRun{}, err
		}
		actorID := actor.ID
		payloadJSON, mErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeSubmitted,
			OccurredAt:       ts,
			ActorUserID:      &actorID,
			TargetResourceID: cur.ResourceID,
			EntityType:       "change_request",
			EntityID:         cur.ID,
			EntityKey:        cur.ChangeKey,
			Title:            cur.Title,
			Status:           model.ChangeStatusPendingApproval,
			RiskLevel:        cur.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
		})
		if mErr != nil {
			return model.SQLRolloutRun{}, mErr
		}
		dedupeKey := fmt.Sprintf("change:%d:submitted:v%d", cur.ID, cur.Version+1)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, cur.ID, cur.Version+1, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
			return model.SQLRolloutRun{}, err
		}
	}

	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.stage.submitted", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: run.ID},
		{Field: "rollout.stageOrdinal", Operation: model.AuditChangeAdd, After: stageOrdinal},
		{Field: "rollout.targetCount", Operation: model.AuditChangeAdd, After: len(childIDs)},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	updated, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

func (r *SQLRolloutRepository) ApproveStageTx(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	req model.SQLRolloutStageApproveRequest,
	now time.Time,
) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Canonical lock order: sql_rollout_runs FIRST, then child change_requests ASC.
	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status == model.SQLRolloutStatusCancelled || run.Status == model.SQLRolloutStatusFailed || run.Status == model.SQLRolloutStatusCompleted || run.Status == model.SQLRolloutStatusPaused {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}

	var stage *model.SQLRolloutStageView
	for i := range run.Stages {
		if run.Stages[i].StageOrdinal == stageOrdinal {
			stage = &run.Stages[i]
			break
		}
	}
	if stage == nil || len(stage.Targets) == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: stage %d not found", service.ErrValidationFailed, stageOrdinal)
	}

	// Lock all stage child change_requests in ascending ID order BEFORE verifying digest & approving.
	byChildID := make(map[uint64]model.SQLRolloutRunTargetView, len(stage.Targets))
	childIDs := make([]uint64, len(stage.Targets))
	for i, t := range stage.Targets {
		byChildID[t.ChangeRequestID] = t
		childIDs[i] = t.ChangeRequestID
	}
	slices.Sort(childIDs)

	type lockedApprovalTarget struct {
		cur      model.ChangeRequest
		precheck *latestChangeSQLPrecheckRow
		plan     *latestSQLExecPlanRow
	}
	lockedMap := make(map[uint64]lockedApprovalTarget, len(childIDs))

	for _, cid := range childIDs {
		cur, storedHash, lErr := lockScopedChangeRequestTx(ctx, tx, cid)
		if lErr != nil {
			return model.SQLRolloutRun{}, lErr
		}
		if cur.Status != model.ChangeStatusPendingApproval || cur.ExecutionKind != model.ChangeExecutionKindManagedSQL {
			return model.SQLRolloutRun{}, service.ErrChangeInvalidTransition
		}
		if cur.RequesterUserID == actor.ID {
			return model.SQLRolloutRun{}, service.ErrSelfApprovalForbidden
		}
		if err := authorizeChangeReviewer(ctx, actor, cur); err != nil {
			return model.SQLRolloutRun{}, err
		}
		if !verifyChangeSpecHash(cur, storedHash) {
			return model.SQLRolloutRun{}, service.ErrChangeSpecChanged
		}
		pre, pErr := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cid)
		if pErr != nil {
			return model.SQLRolloutRun{}, pErr
		}
		pl, plErr := loadLatestSQLExecPlanForShareTx(ctx, tx, cid)
		if plErr != nil {
			return model.SQLRolloutRun{}, plErr
		}
		if pre == nil || pl == nil || pl.PrecheckID != pre.ID || pl.ChangeSpecSHA256 != cur.SpecSHA256 {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanMismatch
		}
		if pre.CreatedByUserID == actor.ID || pl.CreatedByUserID == actor.ID {
			return model.SQLRolloutRun{}, service.ErrSelfApprovalForbidden
		}
		if pl.ExternalAuditVerdict == "reject" {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanRejected
		}
		if pre.HasCriticalFindings {
			if actor.Role != "admin" {
				return model.SQLRolloutRun{}, service.ErrQueryCredentialForbidden
			}
			if !req.AcknowledgeCriticalRisk {
				return model.SQLRolloutRun{}, service.ErrChangeSQLCriticalAckRequired
			}
		}
		lockedMap[cid] = lockedApprovalTarget{cur: cur, precheck: pre, plan: pl}
	}

	// Recompute canonical stagePlansDigestSha256 from LOCKED precheck/plan rows (anti-TOCTOU).
	lockedTargets := make([]model.SQLRolloutRunTargetView, len(stage.Targets))
	for i, t := range stage.Targets {
		lt := lockedMap[t.ChangeRequestID]
		preID := lt.precheck.ID
		plID := lt.plan.ID
		t.LatestPrecheckID = &preID
		t.LatestPlanID = &plID
		t.LatestPlanSHA256 = lt.plan.PlanSHA256
		lockedTargets[i] = t
	}
	liveDigest := service.ComputeStagePlansDigest(lockedTargets)
	if liveDigest == "" || !strings.EqualFold(liveDigest, req.ExpectedStagePlansDigestSHA256) {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutStageDigestStale
	}

	ttlSeconds := int64(r.approvalTTL / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = 3600
	}

	// Commit approvals for EVERY child change atomically in this single transaction.
	for _, cid := range childIDs {
		lt := lockedMap[cid]
		nextVer := lt.cur.Version + 1
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'approved',
			    approved_sql_precheck_id = ?,
			    approved_sql_execution_plan_id = ?,
			    approved_by_user_id = ?,
			    approved_at = utc_timestamp(6),
			    approval_expires_at = date_add(utc_timestamp(6), interval ? second),
			    version = ?,
			    updated_at = utc_timestamp(6)
			where id = ?
		`, lt.precheck.ID, lt.plan.ID, actor.ID, ttlSeconds, nextVer, cid); err != nil {
			return model.SQLRolloutRun{}, err
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, lt.cur.ResourceID, "change.approved", []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: lt.cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: lt.cur.Status, After: model.ChangeStatusApproved},
			{Field: "change.approvedPlanSha256", Operation: model.AuditChangeAdd, After: lt.plan.PlanSHA256},
			{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
			{Field: "rollout.stagePlansDigestSha256", Operation: model.AuditChangeAdd, After: liveDigest},
		}); err != nil {
			return model.SQLRolloutRun{}, err
		}
		actorID := actor.ID
		payloadJSON, mErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeApproved,
			OccurredAt:       now,
			ActorUserID:      &actorID,
			TargetResourceID: lt.cur.ResourceID,
			EntityType:       "change_request",
			EntityID:         lt.cur.ID,
			EntityKey:        lt.cur.ChangeKey,
			Title:            lt.cur.Title,
			Status:           model.ChangeStatusApproved,
			RiskLevel:        lt.cur.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", lt.cur.ID),
		})
		if mErr != nil {
			return model.SQLRolloutRun{}, mErr
		}
		dedupeKey := fmt.Sprintf("change:%d:approved:v%d", lt.cur.ID, nextVer)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeApproved, lt.cur.ID, nextVer, dedupeKey, lt.cur.OwningTeamID, payloadJSON); err != nil {
			return model.SQLRolloutRun{}, err
		}
	}

	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.stage.approved", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: run.ID},
		{Field: "rollout.stageOrdinal", Operation: model.AuditChangeAdd, After: stageOrdinal},
		{Field: "rollout.stagePlansDigestSha256", Operation: model.AuditChangeAdd, After: liveDigest},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	updated, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

func (r *SQLRolloutRepository) ConfirmStageCanaryTx(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	expectedDigest string,
	now time.Time,
) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return err
	}
	var stage *model.SQLRolloutStageView
	for i := range run.Stages {
		if run.Stages[i].StageOrdinal == stageOrdinal {
			stage = &run.Stages[i]
			break
		}
	}
	if stage == nil || stage.StageMode != model.SQLRolloutStageModeCanaryThenRest || len(stage.Targets) < 2 {
		return service.ErrSQLRolloutInvalidState
	}
	if !strings.EqualFold(stage.StagePlansDigestSHA256, expectedDigest) {
		return service.ErrSQLRolloutStageDigestStale
	}
	canary := stage.Targets[0]
	if canary.ExecutionStatus != model.SQLExecStatusSucceeded {
		return service.ErrSQLRolloutStageGateBlocked
	}
	nowStr := formatMySQLUTC(now)
	if _, err := tx.ExecContext(ctx, `
		update sql_rollout_run_targets
		set canary_confirmed_by_user_id = ?, canary_confirmed_at = ?, updated_at = ?
		where id = ? and canary_confirmed_at is null
	`, actor.ID, nowStr, nowStr, canary.ID); err != nil {
		return err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.canary.confirmed", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: runID},
		{Field: "rollout.stageOrdinal", Operation: model.AuditChangeAdd, After: stageOrdinal},
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *SQLRolloutRepository) PauseRunTx(ctx context.Context, actor service.AuthenticatedUser, runID uint64, reason string, now time.Time) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status != model.SQLRolloutStatusDraft && run.Status != model.SQLRolloutStatusInProgress {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}
	var reasonArg any
	if reason != "" {
		reasonArg = reason
	}
	if _, err := tx.ExecContext(ctx, `
		update sql_rollout_runs
		set status = 'paused', paused_reason = ?, version = version + 1, updated_at = ?
		where id = ?
	`, reasonArg, formatMySQLUTC(now), runID); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.run.paused", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: runID},
		{Field: "rollout.status", Operation: model.AuditChangeUpdate, Before: run.Status, After: model.SQLRolloutStatusPaused},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	updated, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

func (r *SQLRolloutRepository) ResumeRunTx(ctx context.Context, actor service.AuthenticatedUser, runID uint64, now time.Time) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status != model.SQLRolloutStatusPaused {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}
	// Refuse resume if any child target is in a fail-stop state (must stay failed/reconciled first).
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			if t.ExecutionStatus == model.SQLExecStatusFailed || t.ExecutionStatus == model.SQLExecStatusUnknown ||
				t.ExecutionStatus == model.SQLExecStatusCancelled || t.ExecutionStatus == model.SQLExecStatusRolledBack {
				return model.SQLRolloutRun{}, service.ErrSQLRolloutStageGateBlocked
			}
		}
	}
	nextStatus := model.SQLRolloutStatusDraft
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			if t.ExecutionStatus != "" {
				nextStatus = model.SQLRolloutStatusInProgress
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		update sql_rollout_runs
		set status = ?, paused_reason = null, version = version + 1, updated_at = ?
		where id = ?
	`, nextStatus, formatMySQLUTC(now), runID); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.run.resumed", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: runID},
		{Field: "rollout.status", Operation: model.AuditChangeUpdate, Before: run.Status, After: nextStatus},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	updated, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

func (r *SQLRolloutRepository) CancelRunTx(ctx context.Context, actor service.AuthenticatedUser, runID uint64, now time.Time) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	run, err := loadScopedRolloutRunDetail(ctx, tx, runID, true)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status == model.SQLRolloutStatusCompleted || run.Status == model.SQLRolloutStatusCancelled {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}
	// Do not cancel while a child execution is actively running/queued/awaiting_cutover.
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			if t.ExecutionStatus == model.SQLExecStatusQueued || t.ExecutionStatus == model.SQLExecStatusRunning || t.ExecutionStatus == model.SQLExecStatusAwaitingCutover {
				return model.SQLRolloutRun{}, service.ErrSQLRolloutStageGateBlocked
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		update sql_rollout_runs
		set status = 'cancelled', version = version + 1, updated_at = ?
		where id = ?
	`, formatMySQLUTC(now), runID); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.run.cancelled", []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: runID},
		{Field: "rollout.status", Operation: model.AuditChangeUpdate, Before: run.Status, After: model.SQLRolloutStatusCancelled},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	updated, err := loadScopedRolloutRunDetail(ctx, tx, runID, false)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

// ============================================================================
// Shared InnoDB Rollout Admission & Finalization Gates (Acyclic Lock Order:
// sql_rollout_runs FIRST -> change_requests SECOND -> change_sql_executions THIRD)
// ============================================================================

// lockParentRolloutForChangeTx checks the immutable 1:1 sql_rollout_run_targets
// link for changeID and locks parent sql_rollout_runs FOR UPDATE BEFORE locking
// change_requests. Returns (0, 0, false, nil) if changeID is standalone.
func lockParentRolloutForChangeTx(ctx context.Context, tx *sql.Tx, changeID uint64) (runID uint64, stageOrd uint32, linked bool, err error) {
	var (
		rID uint64
		sOd uint32
	)
	err = tx.QueryRowContext(ctx, `
		select rollout_run_id, stage_ordinal
		from sql_rollout_run_targets
		where change_request_id = ?
	`, changeID).Scan(&rID, &sOd)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, nil
		}
		return 0, 0, false, fmt.Errorf("lookup rollout link for change %d: %w", changeID, err)
	}
	var dummy uint64
	if err := tx.QueryRowContext(ctx, `select id from sql_rollout_runs where id = ? for update`, rID).Scan(&dummy); err != nil {
		return 0, 0, false, fmt.Errorf("lock parent rollout run %d: %w", rID, err)
	}
	return rID, sOd, true, nil
}

// enforceRolloutAdmissionGateTx enforces stage ordering, fail-stop, paused/cancelled
// state, sequential single-slot execution, and canary confirmation for ANY rollout-linked
// child change request (blocking bypass via standalone POST /changes/{id}/execution!).
func enforceRolloutAdmissionGateTx(ctx context.Context, tx *sql.Tx, runID, changeID uint64) (uint32, error) {
	var runStatus string
	if err := tx.QueryRowContext(ctx, `select status from sql_rollout_runs where id = ?`, runID).Scan(&runStatus); err != nil {
		return 0, err
	}
	if runStatus == model.SQLRolloutStatusPaused || runStatus == model.SQLRolloutStatusFailed ||
		runStatus == model.SQLRolloutStatusCancelled || runStatus == model.SQLRolloutStatusCompleted {
		return 0, service.ErrSQLRolloutStageGateBlocked
	}

	rows, err := tx.QueryContext(ctx, `
		select t.stage_ordinal, t.stage_mode, t.target_ordinal, t.change_request_id,
		       t.canary_confirmed_at, coalesce(ex.status, '')
		from sql_rollout_run_targets t
		left join change_sql_executions ex on ex.change_request_id = t.change_request_id
		where t.rollout_run_id = ?
		order by t.stage_ordinal asc, t.target_ordinal asc
	`, runID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type slot struct {
		stageOrd     uint32
		stageMode    string
		targetOrd    uint32
		changeID     uint64
		canaryConfAt sql.NullTime
		execStatus   string
	}
	var all []slot
	var mine *slot
	for rows.Next() {
		var s slot
		if err := rows.Scan(&s.stageOrd, &s.stageMode, &s.targetOrd, &s.changeID, &s.canaryConfAt, &s.execStatus); err != nil {
			return 0, err
		}
		all = append(all, s)
		if s.changeID == changeID {
			cp := s
			mine = &cp
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if mine == nil {
		return 0, service.ErrSQLRolloutStageGateBlocked
	}

	for _, s := range all {
		// Global fail-stop across the entire rollout run.
		if s.execStatus == model.SQLExecStatusFailed || s.execStatus == model.SQLExecStatusUnknown ||
			s.execStatus == model.SQLExecStatusCancelled || s.execStatus == model.SQLExecStatusRolledBack {
			return 0, service.ErrSQLRolloutStageGateBlocked
		}
		// Earlier stages must be 100% succeeded.
		if s.stageOrd < mine.stageOrd && s.execStatus != model.SQLExecStatusSucceeded {
			return 0, service.ErrSQLRolloutStageGateBlocked
		}
		if s.stageOrd == mine.stageOrd {
			// No other target in the same stage may currently be active.
			if s.changeID != mine.changeID && (s.execStatus == model.SQLExecStatusQueued || s.execStatus == model.SQLExecStatusRunning || s.execStatus == model.SQLExecStatusAwaitingCutover) {
				return 0, service.ErrSQLRolloutStageGateBlocked
			}
			// Prior targets within the same stage must already be succeeded.
			if s.targetOrd < mine.targetOrd && s.execStatus != model.SQLExecStatusSucceeded {
				return 0, service.ErrSQLRolloutStageGateBlocked
			}
			// Canary confirmation required before target #2+ in canary_then_rest stages.
			if mine.stageMode == model.SQLRolloutStageModeCanaryThenRest && mine.targetOrd > 1 && s.targetOrd == 1 && !s.canaryConfAt.Valid {
				return 0, service.ErrSQLRolloutStageGateBlocked
			}
		}
	}
	return mine.stageOrd, nil
}

// markRolloutInProgressTx advances parent sql_rollout_runs to in_progress on child admission.
func markRolloutInProgressTx(ctx context.Context, tx *sql.Tx, runID uint64, stageOrd uint32, dbNow time.Time) error {
	_, err := tx.ExecContext(ctx, `
		update sql_rollout_runs
		set status = case when status = 'draft' then 'in_progress' else status end,
		    current_stage_ordinal = greatest(current_stage_ordinal, ?),
		    version = version + 1,
		    updated_at = ?
		where id = ?
	`, stageOrd, formatMySQLUTC(dbNow), runID)
	return err
}

// syncParentRolloutAfterChildOutcomeTx atomically propagates fail-stop or full
// completion from a child execution back to its locked parent sql_rollout_runs row.
func syncParentRolloutAfterChildOutcomeTx(ctx context.Context, tx *sql.Tx, runID uint64, childOutcome, reason string, dbNow time.Time) error {
	if runID == 0 {
		return nil
	}
	nowStr := formatMySQLUTC(dbNow)
	if childOutcome == model.SQLExecStatusFailed || childOutcome == model.SQLExecStatusUnknown ||
		childOutcome == model.SQLExecStatusCancelled || childOutcome == model.SQLExecStatusRolledBack {
		if strings.TrimSpace(reason) == "" {
			reason = fmt.Sprintf("fail-stop triggered by child execution status %s", childOutcome)
		}
		_, err := tx.ExecContext(ctx, `
			update sql_rollout_runs
			set status = 'failed',
			    paused_reason = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ? and status not in ('cancelled','completed')
		`, truncateUTF8Runes(reason, 500), nowStr, runID)
		return err
	}
	if childOutcome == model.SQLExecStatusSucceeded {
		var pendingCount int
		if err := tx.QueryRowContext(ctx, `
			select count(*)
			from sql_rollout_run_targets t
			left join change_sql_executions ex on ex.change_request_id = t.change_request_id
			where t.rollout_run_id = ?
			  and coalesce(ex.status, '') <> 'succeeded'
		`, runID).Scan(&pendingCount); err != nil {
			return err
		}
		if pendingCount == 0 {
			_, err := tx.ExecContext(ctx, `
				update sql_rollout_runs
				set status = 'completed',
				    paused_reason = null,
				    version = version + 1,
				    updated_at = ?
				where id = ? and status in ('draft','in_progress')
			`, nowStr, runID)
			return err
		}
	}
	return nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes])
}

var _ service.SQLRolloutRepository = (*SQLRolloutRepository)(nil)
