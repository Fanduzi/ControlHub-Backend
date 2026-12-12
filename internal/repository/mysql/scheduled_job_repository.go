package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ScheduledJobRepository persists ops_scheduled_jobs and ops_scheduled_job_runs
// with live AccessScope filtering, optimistic concurrency, atomic audit trails,
// and HA FOR UPDATE SKIP LOCKED lease claiming (ADR-3 / ADR-4).
type ScheduledJobRepository struct {
	db *sql.DB
}

// NewScheduledJobRepository constructs a MySQL-backed ScheduledJobRepository.
func NewScheduledJobRepository(db *sql.DB) *ScheduledJobRepository {
	return &ScheduledJobRepository{db: db}
}

const scheduledJobSelectCols = `
	j.id, j.name, j.description, j.job_kind, j.cron_expr, j.timezone,
	j.enabled, j.is_global, j.scope_environment_id, j.scope_owner_id, j.owning_team_id,
	e.name, e.tier, t.name,
	j.config_json, j.status, j.next_run_at,
	j.last_run_id, j.last_run_at, j.last_run_status, j.last_run_duration_ms, j.last_error,
	j.version, j.created_by_user_id, j.updated_by_user_id, j.created_at, j.updated_at
`

const scheduledJobFrom = `
	from ops_scheduled_jobs j
	left join environments e on e.id = j.scope_environment_id
	left join teams t on t.id = j.owning_team_id
`

func scheduledJobVisibilityPredicate(ctx context.Context, actor service.AuthenticatedUser) ([]string, []any) {
	var conds []string
	var args []any
	if actor.Role != "admin" {
		// Global scheduled jobs (e.g. expiry_radar_sweep) are admin-only (ADR-4).
		conds = append(conds, "j.is_global = 0")
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "j.scope_environment_id", "j.scope_owner_id", "j.owning_team_id"); restricted {
		conds = append(conds, "("+pred+")")
		args = append(args, predArgs...)
	}
	return conds, args
}

// ListScheduledJobs returns paginated scheduled jobs visible to actor.
func (r *ScheduledJobRepository) ListScheduledJobs(ctx context.Context, actor service.AuthenticatedUser, q model.ScheduledJobListQuery) ([]model.ScheduledJob, int, error) {
	conds, args := scheduledJobVisibilityPredicate(ctx, actor)
	if q.JobKind != "" {
		conds = append(conds, "j.job_kind = ?")
		args = append(args, q.JobKind)
	}
	if q.Enabled != nil {
		conds = append(conds, "j.enabled = ?")
		args = append(args, boolToTinyInt(*q.Enabled))
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+scheduledJobFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count scheduled jobs: %w", err)
	}
	if total == 0 {
		return []model.ScheduledJob{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+scheduledJobSelectCols+scheduledJobFrom+whereClause+`
		order by j.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list scheduled jobs: %w", err)
	}
	defer rows.Close()

	items := make([]model.ScheduledJob, 0)
	for rows.Next() {
		item, scanErr := scanScheduledJob(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// GetScheduledJobByID loads one visible scheduled job or returns ErrScheduledJobNotFound.
func (r *ScheduledJobRepository) GetScheduledJobByID(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.ScheduledJob, error) {
	conds, args := scheduledJobVisibilityPredicate(ctx, actor)
	conds = append(conds, "j.id = ?")
	args = append(args, id)

	item, err := scanScheduledJob(r.db.QueryRowContext(ctx, `
		select `+scheduledJobSelectCols+scheduledJobFrom+`
		where `+strings.Join(conds, " and "), args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ScheduledJob{}, service.ErrScheduledJobNotFound
		}
		return model.ScheduledJob{}, fmt.Errorf("get scheduled job %d: %w", id, err)
	}
	return item, nil
}

// ListScheduledJobRuns loads paginated run history for a visible scheduled job.
func (r *ScheduledJobRepository) ListScheduledJobRuns(ctx context.Context, actor service.AuthenticatedUser, jobID uint64, q model.ScheduledJobRunListQuery) ([]model.ScheduledJobRun, int, error) {
	if _, err := r.GetScheduledJobByID(ctx, actor, jobID); err != nil {
		return nil, 0, err
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) from ops_scheduled_job_runs where job_id = ?`, jobID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count scheduled job runs: %w", err)
	}
	if total == 0 {
		return []model.ScheduledJobRun{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	rows, err := r.db.QueryContext(ctx, `
		select id, job_id, job_kind, trigger_source, triggered_by_user_id, replica_id,
		       status, started_at, completed_at, duration_ms, summary_json, error_code, error_summary
		from ops_scheduled_job_runs
		where job_id = ?
		order by started_at desc, id desc
		limit ? offset ?
	`, jobID, q.PageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list scheduled job runs: %w", err)
	}
	defer rows.Close()

	items := make([]model.ScheduledJobRun, 0)
	for rows.Next() {
		item, scanErr := scanScheduledJobRun(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// CreateScheduledJobWithAudit enforces workspace cap, scope/RBAC/MFA, runbook
// published checks, persists ops_scheduled_jobs, and records atomic audit.
func (r *ScheduledJobRepository) CreateScheduledJobWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.ScheduledJobCreateRequest,
	canonicalConfig string,
	nextRunAt time.Time,
	now time.Time,
) (model.ScheduledJob, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("begin create scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentCount int
	if err := tx.QueryRowContext(ctx, `select count(*) from ops_scheduled_jobs for update`).Scan(&currentCount); err != nil {
		return model.ScheduledJob{}, fmt.Errorf("count scheduled jobs for cap: %w", err)
	}
	if currentCount >= model.MaxScheduledJobsWorkspace {
		return model.ScheduledJob{}, fmt.Errorf("%w: workspace limit of %d scheduled jobs reached", service.ErrScheduledJobConflict, model.MaxScheduledJobsWorkspace)
	}

	var resolved resolvedGovernanceScope
	if req.IsGlobal {
		if actor.Role != "admin" {
			return model.ScheduledJob{}, service.ErrQueryCredentialForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.ScheduledJob{}, err
		}
	} else {
		var err error
		resolved, err = resolveAndValidateGovernanceScopeTx(
			ctx, tx, nil, req.ScopeEnvironmentID, req.ScopeOwnerID, req.OwningTeamID,
			service.ErrScheduledJobNotFound,
		)
		if err != nil {
			return model.ScheduledJob{}, err
		}
		if isProdOrGlobalTier(resolved.EnvironmentTier) {
			if actor.Role != "admin" {
				return model.ScheduledJob{}, service.ErrQueryCredentialForbidden
			}
			if err := service.RequireMFAForProductionTier(ctx, resolved.EnvironmentTier); err != nil {
				return model.ScheduledJob{}, err
			}
		}
	}

	if req.JobKind == model.ScheduledJobKindRunbookDryRun {
		if err := validateRunbookDryRunConfigTx(ctx, tx, actor, canonicalConfig, req.IsGlobal, resolved); err != nil {
			return model.ScheduledJob{}, err
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	nextUTC := nextRunAt.UTC().Truncate(time.Microsecond)

	res, err := tx.ExecContext(ctx, `
		insert into ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			scope_environment_id, scope_owner_id, owning_team_id, config_json,
			status, next_run_at, claimable_at, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'idle', ?, ?, 1, ?, ?, ?)
	`, req.Name, req.Description, req.JobKind, req.CronExpr, req.Timezone,
		boolToTinyInt(enabled), boolToTinyInt(req.IsGlobal),
		nullableUint64Ptr(resolved.EnvironmentID), nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
		canonicalConfig, nextUTC, nextUTC, actor.ID, nowUTC, nowUTC)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.ScheduledJob{}, fmt.Errorf("%w: scheduled job name already exists", service.ErrScheduledJobConflict)
		}
		return model.ScheduledJob{}, fmt.Errorf("insert scheduled job: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.ScheduledJob{}, err
	}
	jobID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "scheduledJob.id", Operation: model.AuditChangeAdd, After: jobID},
		{Field: "scheduledJob.name", Operation: model.AuditChangeAdd, After: req.Name},
		{Field: "scheduledJob.jobKind", Operation: model.AuditChangeAdd, After: req.JobKind},
		{Field: "scheduledJob.cronExpr", Operation: model.AuditChangeAdd, After: req.CronExpr},
		{Field: "scheduledJob.timezone", Operation: model.AuditChangeAdd, After: req.Timezone},
		{Field: "scheduledJob.enabled", Operation: model.AuditChangeAdd, After: enabled},
		{Field: "scheduledJob.isGlobal", Operation: model.AuditChangeAdd, After: req.IsGlobal},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "scheduled_job.created", changes); err != nil {
		return model.ScheduledJob{}, err
	}

	created, err := scanScheduledJob(tx.QueryRowContext(ctx, `select `+scheduledJobSelectCols+scheduledJobFrom+` where j.id = ?`, jobID))
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("reload created scheduled job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ScheduledJob{}, fmt.Errorf("commit create scheduled job tx: %w", err)
	}
	return created, nil
}

// UpdateScheduledJobWithAudit mutates editable fields with optimistic version
// check, RBAC/MFA validation, and atomic audit logging.
func (r *ScheduledJobRepository) UpdateScheduledJobWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.ScheduledJobPatchRequest,
	canonicalConfig *string,
	nextRunAt *time.Time,
	now time.Time,
) (model.ScheduledJob, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("begin update scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleScheduledJobTx(ctx, tx, actor, id)
	if err != nil {
		return model.ScheduledJob{}, err
	}
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur); err != nil {
		return model.ScheduledJob{}, err
	}
	if cur.Version != req.Version {
		return model.ScheduledJob{}, fmt.Errorf("%w: version mismatch (current %d)", service.ErrScheduledJobConflict, cur.Version)
	}

	if canonicalConfig != nil && cur.JobKind == model.ScheduledJobKindRunbookDryRun {
		resolved := resolvedGovernanceScope{
			EnvironmentID:   cur.ScopeEnvironmentID,
			OwnerID:         cur.ScopeOwnerID,
			TeamID:          cur.OwningTeamID,
			EnvironmentTier: cur.EnvironmentTier,
		}
		if err := validateRunbookDryRunConfigTx(ctx, tx, actor, *canonicalConfig, cur.IsGlobal, resolved); err != nil {
			return model.ScheduledJob{}, err
		}
	}

	setClauses := []string{"version = version + 1", "updated_by_user_id = ?", "updated_at = ?"}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	args := []any{actor.ID, nowUTC}
	changes := []model.AuditChange{
		{Field: "scheduledJob.id", Operation: model.AuditChangeUpdate, After: id},
	}

	if req.Name != nil {
		setClauses = append(setClauses, "name = ?")
		args = append(args, *req.Name)
		changes = append(changes, model.AuditChange{Field: "scheduledJob.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: *req.Name})
	}
	if req.Description != nil {
		setClauses = append(setClauses, "description = ?")
		args = append(args, *req.Description)
		changes = append(changes, model.AuditChange{Field: "scheduledJob.description", Operation: model.AuditChangeUpdate, Before: cur.Description, After: *req.Description})
	}
	if req.CronExpr != nil {
		setClauses = append(setClauses, "cron_expr = ?")
		args = append(args, *req.CronExpr)
		changes = append(changes, model.AuditChange{Field: "scheduledJob.cronExpr", Operation: model.AuditChangeUpdate, Before: cur.CronExpr, After: *req.CronExpr})
	}
	if req.Timezone != nil {
		setClauses = append(setClauses, "timezone = ?")
		args = append(args, *req.Timezone)
		changes = append(changes, model.AuditChange{Field: "scheduledJob.timezone", Operation: model.AuditChangeUpdate, Before: cur.Timezone, After: *req.Timezone})
	}
	if req.Enabled != nil {
		setClauses = append(setClauses, "enabled = ?")
		args = append(args, boolToTinyInt(*req.Enabled))
		changes = append(changes, model.AuditChange{Field: "scheduledJob.enabled", Operation: model.AuditChangeUpdate, Before: cur.Enabled, After: *req.Enabled})
	}
	if canonicalConfig != nil {
		setClauses = append(setClauses, "config_json = ?")
		args = append(args, *canonicalConfig)
		changes = append(changes, model.AuditChange{Field: "scheduledJob.configJson", Operation: model.AuditChangeUpdate, After: "updated"})
	}
	if nextRunAt != nil {
		nextUTC := nextRunAt.UTC().Truncate(time.Microsecond)
		setClauses = append(setClauses, "next_run_at = ?")
		args = append(args, nextUTC)
		if cur.Status == model.ScheduledJobStatusIdle {
			setClauses = append(setClauses, "claimable_at = ?")
			args = append(args, nextUTC)
		}
	}

	args = append(args, id, req.Version)
	res, err := tx.ExecContext(ctx, `update ops_scheduled_jobs set `+strings.Join(setClauses, ", ")+` where id = ? and version = ?`, args...)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.ScheduledJob{}, fmt.Errorf("%w: scheduled job name already exists", service.ErrScheduledJobConflict)
		}
		return model.ScheduledJob{}, fmt.Errorf("update scheduled job %d: %w", id, err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return model.ScheduledJob{}, fmt.Errorf("%w: concurrent modification detected", service.ErrScheduledJobConflict)
	}

	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "scheduled_job.updated", changes); err != nil {
		return model.ScheduledJob{}, err
	}

	updated, err := scanScheduledJob(tx.QueryRowContext(ctx, `select `+scheduledJobSelectCols+scheduledJobFrom+` where j.id = ?`, id))
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("reload updated scheduled job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ScheduledJob{}, fmt.Errorf("commit update scheduled job tx: %w", err)
	}
	return updated, nil
}

// DeleteScheduledJobWithAudit removes one visible scheduled job atomically with audit.
func (r *ScheduledJobRepository) DeleteScheduledJobWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleScheduledJobTx(ctx, tx, actor, id)
	if err != nil {
		return err
	}
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `delete from ops_scheduled_jobs where id = ?`, id); err != nil {
		return fmt.Errorf("delete scheduled job %d: %w", id, err)
	}

	changes := []model.AuditChange{
		{Field: "scheduledJob.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "scheduledJob.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "scheduledJob.jobKind", Operation: model.AuditChangeRemove, Before: cur.JobKind},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "scheduled_job.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// TriggerScheduledJobWithAudit atomically queues an immediate HA execution by
// setting claimable_at = NOW(6) and pending_trigger_by_user_id = actor.ID.
// Rejects running jobs or jobs within the 15s cooldown with ErrScheduledJobAlreadyRunning.
func (r *ScheduledJobRepository) TriggerScheduledJobWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	cooldown time.Duration,
	_ time.Time,
) (model.ScheduledJobTriggerResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("begin trigger scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleScheduledJobTx(ctx, tx, actor, id)
	if err != nil {
		return model.ScheduledJobTriggerResponse{}, err
	}
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur); err != nil {
		return model.ScheduledJobTriggerResponse{}, err
	}
	if !cur.Enabled {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("%w: disabled scheduled job cannot be triggered", service.ErrScheduledJobConflict)
	}
	if cur.Status == model.ScheduledJobStatusRunning {
		return model.ScheduledJobTriggerResponse{}, service.ErrScheduledJobAlreadyRunning
	}

	var dbNow time.Time
	var inCooldown int
	cooldownMicros := cooldown.Microseconds()
	if cooldownMicros <= 0 {
		cooldownMicros = model.ManualScheduledJobTriggerCooldown.Microseconds()
	}
	if err := tx.QueryRowContext(ctx, `
		select now(6),
		       case when last_run_at is not null and last_run_at > date_sub(now(6), interval ? microsecond) then 1 else 0 end
		from ops_scheduled_jobs
		where id = ?
	`, cooldownMicros, id).Scan(&dbNow, &inCooldown); err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("check trigger cooldown: %w", err)
	}
	if inCooldown != 0 {
		return model.ScheduledJobTriggerResponse{}, service.ErrScheduledJobAlreadyRunning
	}

	if _, err := tx.ExecContext(ctx, `
		update ops_scheduled_jobs
		set claimable_at = now(6),
		    pending_trigger_by_user_id = ?,
		    updated_at = now(6)
		where id = ? and status = 'idle'
	`, actor.ID, id); err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("queue manual scheduled job trigger: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "scheduledJob.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "scheduledJob.name", Operation: model.AuditChangeUpdate, After: cur.Name},
		{Field: "scheduledJob.trigger", Operation: model.AuditChangeUpdate, After: "manual"},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "scheduled_job.triggered", changes); err != nil {
		return model.ScheduledJobTriggerResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("commit trigger scheduled job tx: %w", err)
	}
	return model.ScheduledJobTriggerResponse{
		JobID:       id,
		Queued:      true,
		ClaimableAt: dbNow.UTC().Truncate(time.Microsecond),
	}, nil
}

func lockVisibleScheduledJobTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, id uint64) (model.ScheduledJob, error) {
	conds, args := scheduledJobVisibilityPredicate(ctx, actor)
	conds = append(conds, "j.id = ?")
	args = append(args, id)

	item, err := scanScheduledJob(tx.QueryRowContext(ctx, `
		select `+scheduledJobSelectCols+scheduledJobFrom+`
		where `+strings.Join(conds, " and ")+`
		for update of j
	`, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ScheduledJob{}, service.ErrScheduledJobNotFound
		}
		return model.ScheduledJob{}, fmt.Errorf("lock scheduled job %d: %w", id, err)
	}
	return item, nil
}

func enforceScheduledJobMutationAuthTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, job model.ScheduledJob) error {
	if job.IsGlobal || job.JobKind == model.ScheduledJobKindExpiryRadarSweep {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		return service.RequireMFAForProductionTier(ctx, nil)
	}
	tier := job.EnvironmentTier
	if tier == nil && job.ScopeEnvironmentID != nil {
		var err error
		tier, err = loadEnvironmentTierTx(ctx, tx, job.ScopeEnvironmentID)
		if err != nil {
			return err
		}
	}
	if isProdOrGlobalTier(tier) {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		return service.RequireMFAForProductionTier(ctx, tier)
	}
	return nil
}

func validateRunbookDryRunConfigTx(
	ctx context.Context,
	tx *sql.Tx,
	actor service.AuthenticatedUser,
	canonicalConfig string,
	isGlobal bool,
	resolved resolvedGovernanceScope,
) error {
	var cfg model.RunbookDryRunJobConfig
	if err := json.Unmarshal([]byte(canonicalConfig), &cfg); err != nil {
		return fmt.Errorf("%w: invalid runbook_dry_run configJson", service.ErrValidationFailed)
	}
	rbQuery := `
		select rb.status, rb.published_version, rb.scope_environment_id, rb.scope_owner_id, rb.owning_team_id, e.tier
		from runbooks rb
		left join environments e on e.id = rb.scope_environment_id
		where rb.id = ?
	`
	rbArgs := []any{cfg.RunbookID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "rb.scope_environment_id", "rb.scope_owner_id", "rb.owning_team_id"); restricted {
		rbQuery += " and (" + pred + ")"
		rbArgs = append(rbArgs, predArgs...)
	}
	var (
		status    string
		pubVer    sql.NullInt64
		rbEnvID   sql.Null[uint64]
		rbOwnerID sql.Null[uint64]
		rbTeamID  sql.Null[uint64]
		rbEnvTier sql.NullString
	)
	if err := tx.QueryRowContext(ctx, rbQuery, rbArgs...).Scan(&status, &pubVer, &rbEnvID, &rbOwnerID, &rbTeamID, &rbEnvTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrRunbookNotFound
		}
		return fmt.Errorf("validate runbook_dry_run runbook: %w", err)
	}
	if status != model.RunbookStatusPublished || !pubVer.Valid {
		return service.ErrRunbookNotPublished
	}
	var tierPtr *string
	if rbEnvTier.Valid {
		v := rbEnvTier.String
		tierPtr = &v
	}
	if isProdOrGlobalTier(tierPtr) {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, tierPtr); err != nil {
			return err
		}
	}
	// Ensure non-global job scope does not conflict with pinned runbook scope.
	if !isGlobal {
		if rbEnvID.Valid && resolved.EnvironmentID != nil && rbEnvID.V != *resolved.EnvironmentID {
			return fmt.Errorf("%w: job scopeEnvironmentId conflicts with runbook scope", service.ErrValidationFailed)
		}
		if rbOwnerID.Valid && resolved.OwnerID != nil && rbOwnerID.V != *resolved.OwnerID {
			return fmt.Errorf("%w: job scopeOwnerId conflicts with runbook scope", service.ErrValidationFailed)
		}
		if rbTeamID.Valid && resolved.TeamID != nil && rbTeamID.V != *resolved.TeamID {
			return fmt.Errorf("%w: job owningTeamId conflicts with runbook scope", service.ErrValidationFailed)
		}
	}
	if cfg.ResourceID != nil {
		resQuery := `select r.environment_id, r.owner_id from resources r where r.id = ? and r.archived_at is null`
		resArgs := []any{*cfg.ResourceID}
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			resQuery += " and (" + pred + ")"
			resArgs = append(resArgs, predArgs...)
		}
		var rEnv uint64
		var rOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&rEnv, &rOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return service.ErrResourceNotFound
			}
			return fmt.Errorf("validate runbook_dry_run resource: %w", err)
		}
		if !isGlobal {
			if resolved.EnvironmentID != nil && *resolved.EnvironmentID != rEnv {
				return fmt.Errorf("%w: configJson.resourceId is outside job environment scope", service.ErrValidationFailed)
			}
			if resolved.OwnerID != nil && (!rOwner.Valid || rOwner.V != *resolved.OwnerID) {
				return fmt.Errorf("%w: configJson.resourceId is outside job owner scope", service.ErrValidationFailed)
			}
		}
	}
	return nil
}

func scanScheduledJob(s interface{ Scan(...any) error }) (model.ScheduledJob, error) {
	var (
		j             model.ScheduledJob
		enabledInt    int
		isGlobalInt   int
		scopeEnvID    sql.Null[uint64]
		scopeOwnerID  sql.Null[uint64]
		owningTeamID  sql.Null[uint64]
		envName       sql.NullString
		envTier       sql.NullString
		teamName      sql.NullString
		configRaw     []byte
		lastRunID     sql.Null[uint64]
		lastRunAt     sql.NullTime
		lastRunStatus sql.NullString
		lastRunDurMs  sql.NullInt64
		lastErr       sql.NullString
		updatedBy     sql.Null[uint64]
	)
	if err := s.Scan(
		&j.ID, &j.Name, &j.Description, &j.JobKind, &j.CronExpr, &j.Timezone,
		&enabledInt, &isGlobalInt, &scopeEnvID, &scopeOwnerID, &owningTeamID,
		&envName, &envTier, &teamName,
		&configRaw, &j.Status, &j.NextRunAt,
		&lastRunID, &lastRunAt, &lastRunStatus, &lastRunDurMs, &lastErr,
		&j.Version, &j.CreatedByUserID, &updatedBy, &j.CreatedAt, &j.UpdatedAt,
	); err != nil {
		return model.ScheduledJob{}, err
	}
	j.Enabled = enabledInt != 0
	j.IsGlobal = isGlobalInt != 0
	j.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
	j.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
	j.OwningTeamID = nullUint64ToPtr(owningTeamID)
	if envName.Valid {
		v := envName.String
		j.EnvironmentName = &v
	}
	if envTier.Valid {
		v := envTier.String
		j.EnvironmentTier = &v
	}
	if teamName.Valid {
		v := teamName.String
		j.TeamName = &v
	}
	if len(configRaw) == 0 {
		j.ConfigJSON = json.RawMessage("{}")
	} else {
		j.ConfigJSON = json.RawMessage(append([]byte(nil), configRaw...))
	}
	j.NextRunAt = j.NextRunAt.UTC()
	j.LastRunID = nullUint64ToPtr(lastRunID)
	if lastRunAt.Valid {
		t := lastRunAt.Time.UTC()
		j.LastRunAt = &t
	}
	if lastRunStatus.Valid {
		v := lastRunStatus.String
		j.LastRunStatus = &v
	}
	if lastRunDurMs.Valid && lastRunDurMs.Int64 >= 0 {
		v := uint32(lastRunDurMs.Int64)
		j.LastRunDurationMs = &v
	}
	if lastErr.Valid {
		v := lastErr.String
		j.LastError = &v
	}
	j.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	j.CreatedAt = j.CreatedAt.UTC()
	j.UpdatedAt = j.UpdatedAt.UTC()
	return j, nil
}

func scanScheduledJobRun(s interface{ Scan(...any) error }) (model.ScheduledJobRun, error) {
	var (
		run          model.ScheduledJobRun
		triggeredBy  sql.Null[uint64]
		completedAt  sql.NullTime
		durationMs   sql.NullInt64
		summaryRaw   []byte
		errorCode    sql.NullString
		errorSummary sql.NullString
	)
	if err := s.Scan(
		&run.ID, &run.JobID, &run.JobKind, &run.TriggerSource, &triggeredBy, &run.ReplicaID,
		&run.Status, &run.StartedAt, &completedAt, &durationMs, &summaryRaw, &errorCode, &errorSummary,
	); err != nil {
		return model.ScheduledJobRun{}, err
	}
	run.TriggeredByUserID = nullUint64ToPtr(triggeredBy)
	run.StartedAt = run.StartedAt.UTC()
	if completedAt.Valid {
		t := completedAt.Time.UTC()
		run.CompletedAt = &t
	}
	if durationMs.Valid && durationMs.Int64 >= 0 {
		v := uint32(durationMs.Int64)
		run.DurationMs = &v
	}
	if len(summaryRaw) > 0 {
		run.SummaryJSON = json.RawMessage(append([]byte(nil), summaryRaw...))
	}
	if errorCode.Valid {
		v := errorCode.String
		run.ErrorCode = &v
	}
	if errorSummary.Valid {
		v := errorSummary.String
		run.ErrorSummary = &v
	}
	return run, nil
}
