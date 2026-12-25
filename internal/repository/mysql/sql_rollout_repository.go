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
	return loadScopedPipelineByID(ctx, r.db, id, "")
}

func loadScopedPipelineByID(ctx context.Context, q sqlQueryer, id uint64, lockMode string) (*model.SQLRolloutPipeline, error) {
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
	if lockMode != "" {
		stmt += " " + lockMode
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
		       coalesce(nullif(res.display_name, ''), res.name, ''),
		       res.environment_id, res.owner_id,
		       t.database_name, t.schema_name, t.canonical_db_key,
		       t.exec_credential_id, t.execution_mode
		from sql_rollout_pipeline_stage_targets t
		join sql_rollout_pipeline_stages s on s.id = t.stage_id
		left join resources res on res.id = t.target_resource_id
		where s.pipeline_id = ?
		order by s.stage_ordinal asc, t.target_ordinal asc
	`, pipelineID)
	if err != nil {
		return nil, err
	}
	defer tRows.Close()
	for tRows.Next() {
		var (
			tgt           model.SQLRolloutPipelineStageTarget
			stageID       uint64
			targetDisplay string
			resEnvID      sql.Null[uint64]
			resOwnerID    sql.Null[uint64]
		)
		if err := tRows.Scan(
			&tgt.ID, &stageID, &tgt.TargetOrdinal, &tgt.TargetResourceID,
			&targetDisplay, &resEnvID, &resOwnerID,
			&tgt.DatabaseName, &tgt.SchemaName, &tgt.CanonicalDBKey,
			&tgt.ExecCredentialID, &tgt.ExecutionMode,
		); err != nil {
			return nil, err
		}
		if liveResourceNameVisible(ctx, resEnvID, resOwnerID) {
			tgt.TargetDisplayName = targetDisplay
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
	created, err := loadScopedPipelineByID(ctx, tx, pipeID, "")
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

	cur, err := loadScopedPipelineByID(ctx, tx, id, "for update")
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
	updated, err := loadScopedPipelineByID(ctx, tx, id, "")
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

	if _, err := loadScopedPipelineByID(ctx, tx, id, "for update"); err != nil {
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
	// Lock the pipeline header FOR SHARE so concurrent UpdatePipelineWithAudit
	// cannot replace stage IDs between reading stages and reading targets.
	pipe, err := loadScopedPipelineByID(ctx, tx, p.PipelineID, "for share")
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if !pipe.Enabled || len(pipe.Stages) == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: pipeline %d is disabled or has no stages", service.ErrValidationFailed, pipe.ID)
	}
	for _, st := range pipe.Stages {
		if len(st.Targets) == 0 {
			return model.SQLRolloutRun{}, fmt.Errorf("%w: pipeline %d stage %d has no targets", service.ErrValidationFailed, pipe.ID, st.StageOrdinal)
		}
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
	r.id, r.run_key, r.pipeline_id, coalesce(p.name, ''),
	r.owning_team_id, coalesce(tm.name, ''),
	r.title, r.description,
	(
		select c.rollback_plan
		from sql_rollout_run_targets rt
		join change_requests c on c.id = rt.change_request_id
		where rt.rollout_run_id = r.id and c.rollback_plan is not null and c.rollback_plan <> ''
		order by rt.stage_ordinal asc, rt.target_ordinal asc
		limit 1
	),
	r.change_type, r.risk_level, r.sql_text, r.sql_sha256, r.source_kind,
	r.gitops_revision_id, r.git_repo, r.git_branch, r.git_commit_sha,
	r.git_pr_number, r.git_pr_url, r.git_file_path,
	r.status, r.current_stage_ordinal, r.stage_count, r.paused_reason,
	r.created_by_user_id, coalesce(nullif(u.display_name, ''), u.email, ''),
	r.version, r.created_at, r.updated_at
`

const rolloutRunFromSQL = `
	from sql_rollout_runs r
	left join sql_rollout_pipelines p on p.id = r.pipeline_id
	left join teams tm on tm.id = r.owning_team_id
	left join users u on u.id = r.created_by_user_id
`

func scanRolloutRunHeader(row interface{ Scan(...any) error }, includeSQL bool) (model.SQLRolloutRun, error) {
	var (
		run                                                                       model.SQLRolloutRun
		sqlText                                                                   string
		revID                                                                     sql.Null[uint64]
		rollbackPlan, gitRepo, gitBranch, gitSHA, gitPRURL, gitPath, pausedReason sql.NullString
		gitPRNum                                                                  sql.Null[uint32]
	)
	if err := row.Scan(
		&run.ID, &run.RunKey, &run.PipelineID, &run.PipelineName,
		&run.OwningTeamID, &run.OwningTeamName,
		&run.Title, &run.Description, &rollbackPlan,
		&run.ChangeType, &run.RiskLevel, &sqlText, &run.SQLSHA256, &run.SourceKind,
		&revID, &gitRepo, &gitBranch, &gitSHA,
		&gitPRNum, &gitPRURL, &gitPath,
		&run.Status, &run.CurrentStageOrdinal, &run.StageCount, &pausedReason,
		&run.CreatedByUserID, &run.CreatedByDisplayName,
		&run.Version, &run.CreatedAt, &run.UpdatedAt,
	); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if includeSQL {
		run.SQLText = sqlText
	}
	run.RollbackPlan = nullStringToPtr(rollbackPlan)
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
	q := `select ` + rolloutRunSelectCols + rolloutRunFromSQL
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
	stmt := `select ` + rolloutRunSelectCols + rolloutRunFromSQL + ` where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		stmt += " and " + pred
		args = append(args, predArgs...)
	}
	if forUpdate {
		stmt += " for update of r"
	}
	run, err := scanRolloutRunHeader(q.QueryRowContext(ctx, stmt, args...), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLRolloutRunNotFound
		}
		return nil, err
	}
	stages, err := loadRolloutRunStages(ctx, q, run.ID, run.SQLSHA256)
	if err != nil {
		return nil, err
	}
	run.Stages = stages
	return &run, nil
}

type rolloutTargetBinding struct {
	RunSQLSHA256     string
	TargetResourceID uint64
	DatabaseName     string
	SchemaName       string
	CanonicalDBKey   string
	ExecCredentialID uint64
	ExecutionMode    string
}

func bindingFromTargetView(runSQLSHA256 string, tv model.SQLRolloutRunTargetView) rolloutTargetBinding {
	return rolloutTargetBinding{
		RunSQLSHA256:     runSQLSHA256,
		TargetResourceID: tv.TargetResourceID,
		DatabaseName:     tv.DatabaseName,
		SchemaName:       tv.SchemaName,
		CanonicalDBKey:   tv.CanonicalDBKey,
		ExecCredentialID: tv.ExecCredentialID,
		ExecutionMode:    tv.ExecutionMode,
	}
}

func planMatchesRolloutBinding(
	bind rolloutTargetBinding,
	originalSQLSHA256 string,
	targetResID uint64,
	physicalEngine, dbName, schemaName string,
	execCredID uint64,
	execMode string,
) bool {
	if !strings.EqualFold(strings.TrimSpace(originalSQLSHA256), strings.TrimSpace(bind.RunSQLSHA256)) {
		return false
	}
	if targetResID != bind.TargetResourceID || execCredID != bind.ExecCredentialID || execMode != bind.ExecutionMode {
		return false
	}
	if strings.TrimSpace(dbName) != strings.TrimSpace(bind.DatabaseName) || strings.TrimSpace(schemaName) != strings.TrimSpace(bind.SchemaName) {
		return false
	}
	if model.CanonicalDBLockKey(physicalEngine, dbName, schemaName) != bind.CanonicalDBKey {
		return false
	}
	return true
}

func loadRolloutRunStages(ctx context.Context, q sqlQueryer, runID uint64, runSQLSHA256 string) ([]model.SQLRolloutStageView, error) {
	rows, err := q.QueryContext(ctx, `
		select t.id, t.stage_ordinal, t.stage_name, t.stage_mode, t.target_ordinal,
		       t.target_resource_id, coalesce(nullif(res.display_name, ''), res.name, ''),
		       res.environment_id, res.owner_id, env.tier,
		       t.database_name, t.schema_name, t.canonical_db_key,
		       t.exec_credential_id, t.execution_mode,
		       t.change_request_id, c.change_key, c.status, lower(hex(c.spec_sha256)),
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

	type targetWithSpec struct {
		stageIdx int
		tgtIdx   int
		specSHA  string
	}
	stages := make([]model.SQLRolloutStageView, 0)
	stageIdx := make(map[uint32]int)
	changeIDs := make([]uint64, 0)
	byChange := make(map[uint64]targetWithSpec)
	for rows.Next() {
		var (
			tv             model.SQLRolloutRunTargetView
			stName, stMode string
			targetDisplay  string
			resEnvID       sql.Null[uint64]
			resOwnerID     sql.Null[uint64]
			specSHA        string
			envTier        sql.NullString
			appPlID        sql.Null[uint64]
			exID, canaryBy sql.Null[uint64]
			canaryAt       sql.NullTime
		)
		if err := rows.Scan(
			&tv.ID, &tv.StageOrdinal, &stName, &stMode, &tv.TargetOrdinal,
			&tv.TargetResourceID, &targetDisplay, &resEnvID, &resOwnerID, &envTier,
			&tv.DatabaseName, &tv.SchemaName, &tv.CanonicalDBKey,
			&tv.ExecCredentialID, &tv.ExecutionMode,
			&tv.ChangeRequestID, &tv.ChangeKey, &tv.ChangeStatus, &specSHA,
			&appPlID,
			&exID, &tv.ExecutionKey, &tv.ExecutionStatus,
			&canaryBy, &canaryAt,
		); err != nil {
			return nil, err
		}
		if liveResourceNameVisible(ctx, resEnvID, resOwnerID) {
			tv.TargetDisplayName = targetDisplay
		}
		tv.EnvironmentTier = nullStringToPtr(envTier)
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
		tIdx := len(stages[idx].Targets)
		stages[idx].Targets = append(stages[idx].Targets, tv)
		changeIDs = append(changeIDs, tv.ChangeRequestID)
		byChange[tv.ChangeRequestID] = targetWithSpec{stageIdx: idx, tgtIdx: tIdx, specSHA: specSHA}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(changeIDs) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(changeIDs)), ",")
		inArgs := make([]any, len(changeIDs))
		for i, id := range changeIDs {
			inArgs[i] = id
		}

		// Load latest prechecks and verify SQL digest matches immutable run SQL.
		type latestPreInfo struct {
			id        uint64
			sqlSHA256 string
		}
		preByChange := make(map[uint64]latestPreInfo, len(changeIDs))
		preRows, err := q.QueryContext(ctx, `
			select change_request_id, id, sql_sha256
			from change_sql_prechecks
			where id in (
				select max(id) from change_sql_prechecks where change_request_id in (`+placeholders+`) group by change_request_id
			)
		`, inArgs...)
		if err != nil {
			return nil, fmt.Errorf("load latest rollout prechecks: %w", err)
		}
		for preRows.Next() {
			var cid uint64
			var pi latestPreInfo
			if err := preRows.Scan(&cid, &pi.id, &pi.sqlSHA256); err != nil {
				_ = preRows.Close()
				return nil, err
			}
			preByChange[cid] = pi
		}
		if err := preRows.Err(); err != nil {
			_ = preRows.Close()
			return nil, err
		}
		_ = preRows.Close()

		// Load latest plans and ONLY bind plans matching the rollout's immutable SQL + target binding.
		plRows, err := q.QueryContext(ctx, `
			select change_request_id, id, precheck_id, change_spec_sha256, original_sql_sha256, plan_sha256,
			       physical_engine, target_resource_id, database_name, schema_name, exec_credential_id, execution_mode
			from change_sql_execution_plans
			where id in (
				select max(id) from change_sql_execution_plans where change_request_id in (`+placeholders+`) group by change_request_id
			)
		`, inArgs...)
		if err != nil {
			return nil, fmt.Errorf("load latest rollout plans: %w", err)
		}
		for plRows.Next() {
			var (
				cid, plID, preID, tgtResID, credID                                uint64
				specSHA, origSQLSHA, planSHA, engine, dbName, schemaName, modeStr string
			)
			if err := plRows.Scan(
				&cid, &plID, &preID, &specSHA, &origSQLSHA, &planSHA,
				&engine, &tgtResID, &dbName, &schemaName, &credID, &modeStr,
			); err != nil {
				_ = plRows.Close()
				return nil, err
			}
			loc, ok := byChange[cid]
			if !ok {
				continue
			}
			tv := &stages[loc.stageIdx].Targets[loc.tgtIdx]
			pre, hasPre := preByChange[cid]
			if hasPre && strings.EqualFold(pre.sqlSHA256, runSQLSHA256) {
				pid := pre.id
				tv.LatestPrecheckID = &pid
				if preID == pre.id &&
					strings.EqualFold(specSHA, loc.specSHA) &&
					planMatchesRolloutBinding(bindingFromTargetView(runSQLSHA256, *tv), origSQLSHA, tgtResID, engine, dbName, schemaName, credID, modeStr) {
					idCopy := plID
					tv.LatestPlanID = &idCopy
					tv.LatestPlanSHA256 = planSHA
				}
			}
		}
		if err := plRows.Err(); err != nil {
			_ = plRows.Close()
			return nil, err
		}
		_ = plRows.Close()
		for cid, pre := range preByChange {
			loc, ok := byChange[cid]
			if !ok {
				continue
			}
			tv := &stages[loc.stageIdx].Targets[loc.tgtIdx]
			if tv.LatestPrecheckID == nil && strings.EqualFold(pre.sqlSHA256, runSQLSHA256) {
				pid := pre.id
				tv.LatestPrecheckID = &pid
			}
		}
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

	byChildID := make(map[uint64]model.SQLRolloutRunTargetView, len(stageTargets))
	childIDs := make([]uint64, len(stageTargets))
	for i, t := range stageTargets {
		byChildID[t.ChangeRequestID] = t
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
		if !strings.EqualFold(pre.SQLSHA256, run.SQLSHA256) ||
			!planMatchesRolloutBinding(
				bindingFromTargetView(run.SQLSHA256, byChildID[cid]),
				pl.OriginalSQLSHA256,
				pl.TargetResourceID,
				pl.PhysicalEngine,
				pl.DatabaseName,
				pl.SchemaName,
				pl.ExecCredentialID,
				pl.ExecutionMode,
			) {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanMismatch
		}
		hasTarget, liveTargetTier, effectiveMatchTier, tErr := resolveLiveTargetTierForChangeSubmitTx(ctx, tx, cur, pl)
		if tErr != nil {
			return model.SQLRolloutRun{}, tErr
		}
		ts := nowUTC
		if ts.Before(pre.CreatedAt) {
			ts = pre.CreatedAt
		}
		matchIn := model.ApprovalWorkflowMatchInput{
			TicketKind:            model.ApprovalTicketKindChangeRequest,
			EnvironmentTier:       effectiveMatchTier,
			HasTargetResource:     hasTarget,
			TargetEnvironmentTier: liveTargetTier,
			RiskLevel:             cur.RiskLevel,
			HasCriticalSQL:        pre.HasCriticalFindings,
			ChangeType:            cur.ChangeType,
			ExecutionKind:         cur.ExecutionKind,
			IsAgentOrigin:         cur.ActorMachinePrincipalID != nil,
		}
		matchedPolicy, mPolErr := matchApprovalWorkflowPolicyTx(ctx, tx, matchIn)
		if mPolErr != nil {
			return model.SQLRolloutRun{}, mPolErr
		}
		autoApproved := matchedPolicy != nil &&
			model.IsNonProductionEnvironmentTier(cur.EnvironmentTier) &&
			matchedPolicy.CanAutoApproveSafely(matchIn) &&
			pl.ExternalAuditVerdict != "reject"

		nextVer := cur.Version + 1
		if autoApproved {
			if _, _, err := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cid, matchedPolicy, true, ts); err != nil {
				return model.SQLRolloutRun{}, err
			}
			ttlSeconds := int64(r.approvalTTL / time.Second)
			if ttlSeconds < 1 {
				ttlSeconds = int64(model.DefaultChangeApprovalTTL / time.Second)
			}
			tsStr := formatMySQLUTC(ts)
			if _, err := tx.ExecContext(ctx, `
				update change_requests
				set status = 'approved',
				    approved_sql_precheck_id = ?,
				    approved_sql_execution_plan_id = ?,
				    approved_by_user_id = NULL,
				    approved_at = ?,
				    approval_expires_at = date_add(?, interval ? second),
				    version = ?,
				    updated_at = ?
				where id = ?
			`, pre.ID, pl.ID, tsStr, tsStr, ttlSeconds, nextVer, tsStr, cid); err != nil {
				return model.SQLRolloutRun{}, err
			}
			if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "approval_workflow.auto_approved", []model.AuditChange{
				{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
				{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusApproved},
				{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
				{Field: "approvalWorkflow.policyId", Operation: model.AuditChangeAdd, After: matchedPolicy.ID},
				{Field: "approvalWorkflow.policyName", Operation: model.AuditChangeAdd, After: matchedPolicy.Name},
				{Field: "approvalWorkflow.autoApproved", Operation: model.AuditChangeAdd, After: true},
			}); err != nil {
				return model.SQLRolloutRun{}, err
			}
			actorID := actor.ID
			payloadJSON, mErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
				EventType:        model.WebhookEventChangeApproved,
				OccurredAt:       ts,
				ActorUserID:      &actorID,
				TargetResourceID: cur.ResourceID,
				EntityType:       model.IMCallbackEntityChangeRequest,
				EntityID:         cur.ID,
				EntityKey:        cur.ChangeKey,
				EntityVersion:    nextVer,
				Title:            cur.Title,
				Status:           model.ChangeStatusApproved,
				RiskLevel:        cur.RiskLevel,
				ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
			})
			if mErr != nil {
				return model.SQLRolloutRun{}, mErr
			}
			dedupeKey := fmt.Sprintf("change:%d:approved:v%d", cur.ID, nextVer)
			if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeApproved, cur.ID, nextVer, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
				return model.SQLRolloutRun{}, err
			}
		} else {
			var (
				firstStepOrder int
				firstStepLabel string
				totalStages    int
			)
			if matchedPolicy != nil && len(matchedPolicy.Stages) > 0 {
				_, stages, mErr := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cid, matchedPolicy, false, ts)
				if mErr != nil {
					return model.SQLRolloutRun{}, mErr
				}
				if len(stages) > 0 {
					firstStepOrder = stages[0].StageOrder
					if firstStepOrder == 0 {
						firstStepOrder = 1
					}
					firstStepLabel = stages[0].Label
					totalStages = len(stages)
				}
			}
			if _, err := tx.ExecContext(ctx, `
				update change_requests
				set status = 'pending_approval', version = ?, updated_at = ?
				where id = ?
			`, nextVer, formatMySQLUTC(ts), cid); err != nil {
				return model.SQLRolloutRun{}, err
			}
			if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.submitted", []model.AuditChange{
				{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
				{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusPendingApproval},
				{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
			}); err != nil {
				return model.SQLRolloutRun{}, err
			}
			envTier := ""
			if effectiveMatchTier != nil {
				envTier = *effectiveMatchTier
			} else if cur.EnvironmentTier != nil {
				envTier = *cur.EnvironmentTier
			}
			actorID := actor.ID
			payloadJSON, mErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
				EventType:          model.WebhookEventChangeSubmitted,
				OccurredAt:         ts,
				ActorUserID:        &actorID,
				TargetResourceID:   cur.ResourceID,
				EntityType:         model.IMCallbackEntityChangeRequest,
				EntityID:           cur.ID,
				EntityKey:          cur.ChangeKey,
				EntityVersion:      nextVer,
				StepOrder:          firstStepOrder,
				StageLabel:         firstStepLabel,
				TotalStages:        totalStages,
				Title:              cur.Title,
				Status:             model.ChangeStatusPendingApproval,
				RiskLevel:          cur.RiskLevel,
				EnvironmentTier:    envTier,
				IMApprovalEligible: false,
				ConsolePath:        fmt.Sprintf("/changes/%d", cur.ID),
			})
			if mErr != nil {
				return model.SQLRolloutRun{}, mErr
			}
			dedupeKey := fmt.Sprintf("change:%d:submitted:v%d", cur.ID, nextVer)
			if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, cur.ID, nextVer, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
				return model.SQLRolloutRun{}, err
			}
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
		cur           model.ChangeRequest
		precheck      *latestChangeSQLPrecheckRow
		plan          *latestSQLExecPlanRow
		workflowSteps []approvalStepRow
		curStep       *approvalStepRow
		nextStep      *approvalStepRow
	}
	lockedMap := make(map[uint64]lockedApprovalTarget, len(childIDs))
	var (
		userTeamRoles       map[uint64]string
		loadedUserTeamRoles bool
	)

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
		if !verifyChangeSpecHash(cur, storedHash) {
			return model.SQLRolloutRun{}, service.ErrChangeSpecChanged
		}
		workflowSteps, wErr := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cid)
		if wErr != nil {
			return model.SQLRolloutRun{}, wErr
		}
		curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
		if curStep != nil {
			if curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
				return model.SQLRolloutRun{}, service.ErrSelfApprovalForbidden
			}
			if isProdOrGlobalTier(cur.EnvironmentTier) {
				if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
					return model.SQLRolloutRun{}, err
				}
			}
			if !loadedUserTeamRoles {
				var rErr error
				userTeamRoles, rErr = lookupUserTeamRolesQ(ctx, tx, actor.ID)
				if rErr != nil {
					return model.SQLRolloutRun{}, rErr
				}
				loadedUserTeamRoles = true
			}
			if !checkStageApproverEligibility(actor, *curStep, cur.OwningTeamID, userTeamRoles) {
				return model.SQLRolloutRun{}, service.ErrQueryCredentialForbidden
			}
		} else {
			if err := authorizeChangeReviewer(ctx, actor, cur); err != nil {
				return model.SQLRolloutRun{}, err
			}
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
		if !strings.EqualFold(pre.SQLSHA256, run.SQLSHA256) ||
			!planMatchesRolloutBinding(
				bindingFromTargetView(run.SQLSHA256, byChildID[cid]),
				pl.OriginalSQLSHA256,
				pl.TargetResourceID,
				pl.PhysicalEngine,
				pl.DatabaseName,
				pl.SchemaName,
				pl.ExecCredentialID,
				pl.ExecutionMode,
			) {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanMismatch
		}
		if pre.CreatedByUserID == actor.ID || pl.CreatedByUserID == actor.ID {
			return model.SQLRolloutRun{}, service.ErrSelfApprovalForbidden
		}
		if pl.ExternalAuditVerdict == "reject" {
			return model.SQLRolloutRun{}, service.ErrSQLExecPlanRejected
		}
		if pre.HasCriticalFindings && nextStep == nil {
			if actor.Role != "admin" {
				return model.SQLRolloutRun{}, service.ErrQueryCredentialForbidden
			}
			if !req.AcknowledgeCriticalRisk {
				return model.SQLRolloutRun{}, service.ErrChangeSQLCriticalAckRequired
			}
		}
		lockedMap[cid] = lockedApprovalTarget{
			cur:           cur,
			precheck:      pre,
			plan:          pl,
			workflowSteps: workflowSteps,
			curStep:       curStep,
			nextStep:      nextStep,
		}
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
	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Commit staged workflow advances or final approvals for EVERY child change atomically.
	for _, cid := range childIDs {
		lt := lockedMap[cid]
		nextVer := lt.cur.Version + 1
		if lt.curStep != nil && lt.nextStep != nil {
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, dbNowStr, dbNowStr, lt.curStep.ID); err != nil {
				return model.SQLRolloutRun{}, fmt.Errorf("approve rollout child workflow step %d: %w", lt.curStep.StageOrder, err)
			}
			if _, err := tx.ExecContext(ctx, `
				update change_requests
				set version = ?, updated_at = ?
				where id = ?
			`, nextVer, dbNowStr, cid); err != nil {
				return model.SQLRolloutRun{}, err
			}
			if err := insertOperationalAuditTx(ctx, tx, actor.ID, lt.cur.ResourceID, "approval_workflow.stage_approved", []model.AuditChange{
				{Field: "change.id", Operation: model.AuditChangeUpdate, After: lt.cur.ID},
				{Field: "change.key", Operation: model.AuditChangeUpdate, After: lt.cur.ChangeKey},
				{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
				{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: lt.curStep.StageOrder},
				{Field: "approvalWorkflow.stageLabel", Operation: model.AuditChangeAdd, After: lt.curStep.StageLabel},
				{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: lt.nextStep.StageOrder},
			}); err != nil {
				return model.SQLRolloutRun{}, err
			}
			envTier := ""
			if lt.cur.EnvironmentTier != nil {
				envTier = *lt.cur.EnvironmentTier
			}
			actorID := actor.ID
			payloadJSON, mErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
				EventType:          model.WebhookEventChangeSubmitted,
				OccurredAt:         dbNow,
				ActorUserID:        &actorID,
				TargetResourceID:   lt.cur.ResourceID,
				EntityType:         model.IMCallbackEntityChangeRequest,
				EntityID:           lt.cur.ID,
				EntityKey:          lt.cur.ChangeKey,
				EntityVersion:      nextVer,
				StepOrder:          lt.nextStep.StageOrder,
				StageLabel:         lt.nextStep.StageLabel,
				TotalStages:        len(lt.workflowSteps),
				Title:              lt.cur.Title,
				Status:             model.ChangeStatusPendingApproval,
				RiskLevel:          lt.cur.RiskLevel,
				EnvironmentTier:    envTier,
				IMApprovalEligible: false,
				ConsolePath:        fmt.Sprintf("/changes/%d", lt.cur.ID),
			})
			if mErr != nil {
				return model.SQLRolloutRun{}, mErr
			}
			dedupeKey := fmt.Sprintf("change:%d:submitted:v%d:s%d", lt.cur.ID, nextVer, lt.nextStep.StageOrder)
			if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, lt.cur.ID, nextVer, dedupeKey, lt.cur.OwningTeamID, payloadJSON); err != nil {
				return model.SQLRolloutRun{}, err
			}
			continue
		}

		if lt.curStep != nil {
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, dbNowStr, dbNowStr, lt.curStep.ID); err != nil {
				return model.SQLRolloutRun{}, fmt.Errorf("approve final rollout child workflow step %d: %w", lt.curStep.StageOrder, err)
			}
		}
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

	stageAuditChanges := []model.AuditChange{
		{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: run.ID},
		{Field: "rollout.stageOrdinal", Operation: model.AuditChangeAdd, After: stageOrdinal},
		{Field: "rollout.stagePlansDigestSha256", Operation: model.AuditChangeAdd, After: liveDigest},
	}
	if comment := strings.TrimSpace(req.Comment); comment != "" {
		stageAuditChanges = append(stageAuditChanges, model.AuditChange{
			Field:     "rollout.approvalComment",
			Operation: model.AuditChangeAdd,
			After:     comment,
		})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.stage.approved", stageAuditChanges); err != nil {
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
	totalTargets := 0
	allSucceeded := true
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			totalTargets++
			if t.ExecutionStatus != "" {
				nextStatus = model.SQLRolloutStatusInProgress
			}
			if t.ExecutionStatus != model.SQLExecStatusSucceeded {
				allSucceeded = false
			}
		}
	}
	if totalTargets > 0 && allSucceeded {
		nextStatus = model.SQLRolloutStatusCompleted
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
	if run.Status == model.SQLRolloutStatusCompleted || run.Status == model.SQLRolloutStatusCancelled || run.Status == model.SQLRolloutStatusFailed {
		return model.SQLRolloutRun{}, service.ErrSQLRolloutInvalidState
	}
	// Do not cancel while any child execution is active or paused (paused still holds uk_cse_active_target_db).
	cancelChildIDs := make([]uint64, 0)
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			if t.ExecutionStatus == model.SQLExecStatusQueued || t.ExecutionStatus == model.SQLExecStatusRunning ||
				t.ExecutionStatus == model.SQLExecStatusPaused || t.ExecutionStatus == model.SQLExecStatusAwaitingCutover {
				return model.SQLRolloutRun{}, service.ErrSQLRolloutStageGateBlocked
			}
			if t.ExecutionStatus == "" && (t.ChangeStatus == model.ChangeStatusDraft || t.ChangeStatus == model.ChangeStatusPendingApproval || t.ChangeStatus == model.ChangeStatusApproved) {
				cancelChildIDs = append(cancelChildIDs, t.ChangeRequestID)
			}
		}
	}
	slices.Sort(cancelChildIDs)
	nowStr := formatMySQLUTC(now)
	// Canonical lock order: sql_rollout_runs is already locked FOR UPDATE; now lock unstarted child change_requests ASC.
	for _, cid := range cancelChildIDs {
		cur, _, lErr := lockScopedChangeRequestTx(ctx, tx, cid)
		if lErr != nil {
			return model.SQLRolloutRun{}, lErr
		}
		var execCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_executions where change_request_id = ? for share`, cid).Scan(&execCount); err != nil {
			return model.SQLRolloutRun{}, err
		}
		if execCount > 0 {
			return model.SQLRolloutRun{}, service.ErrSQLRolloutStageGateBlocked
		}
		if cur.Status != model.ChangeStatusDraft && cur.Status != model.ChangeStatusPendingApproval && cur.Status != model.ChangeStatusApproved {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'cancelled', version = version + 1, updated_at = ?
			where id = ?
		`, nowStr, cid); err != nil {
			return model.SQLRolloutRun{}, fmt.Errorf("cancel rollout child change %d: %w", cid, err)
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.cancelled", []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusCancelled},
			{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: runID},
		}); err != nil {
			return model.SQLRolloutRun{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		update sql_rollout_runs
		set status = 'cancelled', version = version + 1, updated_at = ?
		where id = ?
	`, nowStr, runID); err != nil {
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

type rolloutGateInfo struct {
	StageOrd         uint32
	StageTouchesProd bool
	Binding          rolloutTargetBinding
}

// enforceRolloutAdmissionGateTx enforces stage ordering, whole-stage approval,
// fail-stop, paused/cancelled state, sequential single-slot execution, target
// binding integrity, mixed-tier production MFA parity, and atomic canary
// confirmation for ANY rollout-linked child change request (blocking bypass
// via standalone POST /changes/{id}/execution!).
func enforceRolloutAdmissionGateTx(
	ctx context.Context,
	tx *sql.Tx,
	actor service.AuthenticatedUser,
	runID, changeID uint64,
	dbNow time.Time,
) (rolloutGateInfo, error) {
	var runStatus, runSQLSHA string
	if err := tx.QueryRowContext(ctx, `select status, sql_sha256 from sql_rollout_runs where id = ?`, runID).Scan(&runStatus, &runSQLSHA); err != nil {
		return rolloutGateInfo{}, err
	}
	if runStatus == model.SQLRolloutStatusPaused || runStatus == model.SQLRolloutStatusFailed ||
		runStatus == model.SQLRolloutStatusCancelled || runStatus == model.SQLRolloutStatusCompleted {
		return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
	}

	rows, err := tx.QueryContext(ctx, `
		select t.id, t.stage_ordinal, t.stage_mode, t.target_ordinal,
		       t.target_resource_id, t.database_name, t.schema_name, t.canonical_db_key,
		       t.exec_credential_id, t.execution_mode,
		       t.change_request_id, c.status,
		       c.approved_sql_precheck_id, c.approved_sql_execution_plan_id,
		       coalesce(apl.plan_sha256, ''),
		       cenv.tier, renv.tier,
		       t.canary_confirmed_at, coalesce(ex.status, '')
		from sql_rollout_run_targets t
		join change_requests c on c.id = t.change_request_id
		left join environments cenv on cenv.id = c.scope_environment_id
		left join resources res on res.id = t.target_resource_id
		left join environments renv on renv.id = res.environment_id
		left join change_sql_execution_plans apl on apl.id = c.approved_sql_execution_plan_id
		left join change_sql_executions ex on ex.change_request_id = t.change_request_id
		where t.rollout_run_id = ?
		order by t.stage_ordinal asc, t.target_ordinal asc
	`, runID)
	if err != nil {
		return rolloutGateInfo{}, err
	}
	defer rows.Close()

	type slot struct {
		targetRowID     uint64
		stageOrd        uint32
		stageMode       string
		targetOrd       uint32
		targetResID     uint64
		databaseName    string
		schemaName      string
		canonicalDBKey  string
		execCredID      uint64
		execMode        string
		changeID        uint64
		changeStatus    string
		appPrecheckID   sql.Null[uint64]
		appPlanID       sql.Null[uint64]
		appPlanSHA256   string
		changeEnvTier   sql.NullString
		resourceEnvTier sql.NullString
		canaryConfAt    sql.NullTime
		execStatus      string
	}
	var all []slot
	var mine *slot
	for rows.Next() {
		var s slot
		if err := rows.Scan(
			&s.targetRowID, &s.stageOrd, &s.stageMode, &s.targetOrd,
			&s.targetResID, &s.databaseName, &s.schemaName, &s.canonicalDBKey,
			&s.execCredID, &s.execMode,
			&s.changeID, &s.changeStatus,
			&s.appPrecheckID, &s.appPlanID,
			&s.appPlanSHA256,
			&s.changeEnvTier, &s.resourceEnvTier,
			&s.canaryConfAt, &s.execStatus,
		); err != nil {
			return rolloutGateInfo{}, err
		}
		all = append(all, s)
		if s.changeID == changeID {
			cp := s
			mine = &cp
		}
	}
	if err := rows.Err(); err != nil {
		return rolloutGateInfo{}, err
	}
	if mine == nil {
		return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
	}

	var (
		stageTouchesProd bool
		canarySlot       *slot
		stageDigestViews []model.SQLRolloutRunTargetView
	)
	for i := range all {
		s := all[i]
		// Global fail-stop across the entire rollout run.
		if s.execStatus == model.SQLExecStatusFailed || s.execStatus == model.SQLExecStatusUnknown ||
			s.execStatus == model.SQLExecStatusCancelled || s.execStatus == model.SQLExecStatusRolledBack {
			return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
		}
		// Earlier stages must be 100% succeeded.
		if s.stageOrd < mine.stageOrd && s.execStatus != model.SQLExecStatusSucceeded {
			return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
		}
		if s.stageOrd == mine.stageOrd {
			// Whole-stage approval parity: every target in this stage must be approved/executing/completed with pinned plan.
			if !s.appPlanID.Valid || !s.appPrecheckID.Valid || s.appPlanSHA256 == "" ||
				(s.changeStatus != model.ChangeStatusApproved && s.changeStatus != model.ChangeStatusExecuting && s.changeStatus != model.ChangeStatusCompleted) {
				return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
			}
			if isProdOrGlobalTier(nullStringToPtr(s.changeEnvTier)) || isProdOrGlobalTier(nullStringToPtr(s.resourceEnvTier)) {
				stageTouchesProd = true
			}
			// No other target in the same stage may currently be active or paused.
			if s.changeID != mine.changeID && (s.execStatus == model.SQLExecStatusQueued || s.execStatus == model.SQLExecStatusRunning ||
				s.execStatus == model.SQLExecStatusPaused || s.execStatus == model.SQLExecStatusAwaitingCutover) {
				return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
			}
			// Prior targets within the same stage must already be succeeded.
			if s.targetOrd < mine.targetOrd && s.execStatus != model.SQLExecStatusSucceeded {
				return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
			}
			if s.targetOrd == 1 {
				cp := s
				canarySlot = &cp
			}
			preID := s.appPrecheckID.V
			plID := s.appPlanID.V
			stageDigestViews = append(stageDigestViews, model.SQLRolloutRunTargetView{
				TargetOrdinal:    s.targetOrd,
				ChangeRequestID:  s.changeID,
				LatestPrecheckID: &preID,
				LatestPlanID:     &plID,
				LatestPlanSHA256: s.appPlanSHA256,
			})
		}
	}

	// Canary confirmation required before target #2+ in canary_then_rest stages;
	// commit atomically INSIDE this admission tx so rejected admissions leave no orphan confirmation.
	if mine.stageMode == model.SQLRolloutStageModeCanaryThenRest && mine.targetOrd > 1 {
		if canarySlot == nil || canarySlot.execStatus != model.SQLExecStatusSucceeded {
			return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
		}
		if !canarySlot.canaryConfAt.Valid {
			confirm, ok := service.RolloutCanaryConfirmFromContext(ctx)
			if !ok || confirm.RunID != runID || confirm.StageOrdinal != mine.stageOrd {
				return rolloutGateInfo{}, service.ErrSQLRolloutStageGateBlocked
			}
			liveDigest := service.ComputeStagePlansDigest(stageDigestViews)
			if liveDigest == "" || !strings.EqualFold(liveDigest, confirm.ExpectedDigest) {
				return rolloutGateInfo{}, service.ErrSQLRolloutStageDigestStale
			}
			nowStr := formatMySQLUTC(dbNow)
			if _, err := tx.ExecContext(ctx, `
				update sql_rollout_run_targets
				set canary_confirmed_by_user_id = ?, canary_confirmed_at = ?, updated_at = ?
				where id = ? and canary_confirmed_at is null
			`, actor.ID, nowStr, nowStr, canarySlot.targetRowID); err != nil {
				return rolloutGateInfo{}, err
			}
			if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "sql_rollout.canary.confirmed", []model.AuditChange{
				{Field: "rollout.runId", Operation: model.AuditChangeUpdate, After: runID},
				{Field: "rollout.stageOrdinal", Operation: model.AuditChangeAdd, After: mine.stageOrd},
			}); err != nil {
				return rolloutGateInfo{}, err
			}
		}
	}

	return rolloutGateInfo{
		StageOrd:         mine.stageOrd,
		StageTouchesProd: stageTouchesProd,
		Binding: rolloutTargetBinding{
			RunSQLSHA256:     runSQLSHA,
			TargetResourceID: mine.targetResID,
			DatabaseName:     mine.databaseName,
			SchemaName:       mine.schemaName,
			CanonicalDBKey:   mine.canonicalDBKey,
			ExecCredentialID: mine.execCredID,
			ExecutionMode:    mine.execMode,
		},
	}, nil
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
// Returns the terminal rollout status ("failed" or "completed") only when the
// parent row actually transitioned into that state, so callers can record
// post-commit Prometheus counters accurately.
func syncParentRolloutAfterChildOutcomeTx(ctx context.Context, tx *sql.Tx, runID uint64, childOutcome, reason string, dbNow time.Time) (string, error) {
	if runID == 0 {
		return "", nil
	}
	nowStr := formatMySQLUTC(dbNow)
	if childOutcome == model.SQLExecStatusFailed || childOutcome == model.SQLExecStatusUnknown ||
		childOutcome == model.SQLExecStatusCancelled || childOutcome == model.SQLExecStatusRolledBack {
		if strings.TrimSpace(reason) == "" {
			reason = fmt.Sprintf("fail-stop triggered by child execution status %s", childOutcome)
		}
		res, err := tx.ExecContext(ctx, `
			update sql_rollout_runs
			set status = 'failed',
			    paused_reason = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ? and status not in ('cancelled','completed','failed')
		`, truncateUTF8Runes(reason, 500), nowStr, runID)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return model.SQLRolloutStatusFailed, nil
		}
		return "", nil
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
			return "", err
		}
		if pendingCount == 0 {
			res, err := tx.ExecContext(ctx, `
				update sql_rollout_runs
				set status = 'completed',
				    paused_reason = null,
				    version = version + 1,
				    updated_at = ?
				where id = ? and status in ('draft','in_progress')
			`, nowStr, runID)
			if err != nil {
				return "", err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				return model.SQLRolloutStatusCompleted, nil
			}
		}
	}
	return "", nil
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
