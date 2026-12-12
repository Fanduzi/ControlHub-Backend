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

// ScheduledJobRepository persists ops_scheduled_jobs and ops_scheduled_job_runs
// with live AccessScope filtering, explicit mutation write-scope containment,
// UTC DB clock scheduling, optimistic concurrency, atomic audit trails, and HA
// FOR UPDATE SKIP LOCKED lease claiming (ADR-3 / ADR-4).
type ScheduledJobRepository struct {
	db                     *sql.DB
	onDisabledLeaseExpired func(jobKind string)
}

// NewScheduledJobRepository constructs a MySQL-backed ScheduledJobRepository.
func NewScheduledJobRepository(db *sql.DB) *ScheduledJobRepository {
	return &ScheduledJobRepository{db: db}
}

// WithLeaseExpiredObserver attaches an optional callback invoked after a
// disabled job's expired lease is durably reaped.
func (r *ScheduledJobRepository) WithLeaseExpiredObserver(fn func(jobKind string)) *ScheduledJobRepository {
	if r != nil {
		r.onDisabledLeaseExpired = fn
	}
	return r
}

const scheduledJobSelectCols = `
	j.id, j.name, j.description, j.job_kind, j.cron_expr, j.timezone,
	j.enabled, j.is_global, j.scope_environment_id, j.scope_owner_id, j.owning_team_id,
	e.name, e.tier, t.name,
	j.config_json, j.status, date_format(j.next_run_at, '%Y-%m-%d %H:%i:%s.%f'),
	j.last_run_id, date_format(j.last_run_at, '%Y-%m-%d %H:%i:%s.%f'), j.last_run_status, j.last_run_duration_ms, j.last_error,
	j.version, j.created_by_user_id, j.updated_by_user_id,
	date_format(j.created_at, '%Y-%m-%d %H:%i:%s.%f'), date_format(j.updated_at, '%Y-%m-%d %H:%i:%s.%f')
`

const scheduledJobFrom = `
	from ops_scheduled_jobs j
	left join environments e on e.id = j.scope_environment_id
	left join teams t on t.id = j.owning_team_id
`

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
		       status, date_format(started_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(completed_at, '%Y-%m-%d %H:%i:%s.%f'),
		       duration_ms, summary_json, error_code, error_summary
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
// published/version-pin checks, computes authoritative next_run_at from DB
// UTC_TIMESTAMP(6), persists ops_scheduled_jobs, and records atomic audit.
func (r *ScheduledJobRepository) CreateScheduledJobWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.ScheduledJobCreateRequest,
	canonicalConfig string,
	_ time.Time,
	_ time.Time,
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
		pinnedCfg, vErr := validateAndPinRunbookDryRunConfigTx(ctx, tx, actor, canonicalConfig, req.IsGlobal, resolved)
		if vErr != nil {
			return model.ScheduledJob{}, vErr
		}
		canonicalConfig = pinnedCfg
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ScheduledJob{}, err
	}
	nextUTC, err := computeCronNextUTC(req.CronExpr, req.Timezone, req.JobKind, dbNowUTC, time.Time{}, false)
	if err != nil {
		return model.ScheduledJob{}, err
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	nextUTCStr := formatMySQLUTC(nextUTC)
	dbNowUTCStr := formatMySQLUTC(dbNowUTC)
	res, err := tx.ExecContext(ctx, `
		insert into ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			scope_environment_id, scope_owner_id, owning_team_id, config_json,
			status, next_run_at, claimable_at, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'idle', ?, ?, 1, ?, ?, ?)
	`, req.Name, req.Description, req.JobKind, req.CronExpr, req.Timezone,
		boolToTinyInt(enabled), boolToTinyInt(req.IsGlobal),
		nullableUint64Ptr(resolved.EnvironmentID), nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
		canonicalConfig, nextUTCStr, nextUTCStr, actor.ID, dbNowUTCStr, dbNowUTCStr)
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
// check, explicit write-scope containment, UTC DB clock next_run_at recomputation,
// pending trigger preservation/clearing, abandoned disabled lease reaping on
// re-enable, and atomic audit logging.
func (r *ScheduledJobRepository) UpdateScheduledJobWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.ScheduledJobPatchRequest,
	canonicalConfig *string,
	_ *time.Time,
	_ time.Time,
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
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur.ScheduledJob); err != nil {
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
		pinnedCfg, vErr := validateAndPinRunbookDryRunConfigTx(ctx, tx, actor, *canonicalConfig, cur.IsGlobal, resolved)
		if vErr != nil {
			return model.ScheduledJob{}, vErr
		}
		canonicalConfig = &pinnedCfg
	}

	dbNowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ScheduledJob{}, err
	}

	effectiveCron := cur.CronExpr
	effectiveTZ := cur.Timezone
	effectiveEnabled := cur.Enabled
	effectiveStatus := cur.Status
	recomputeNext := false

	if req.CronExpr != nil {
		effectiveCron = *req.CronExpr
		recomputeNext = true
	}
	if req.Timezone != nil {
		effectiveTZ = *req.Timezone
		recomputeNext = true
	}
	if req.Enabled != nil {
		effectiveEnabled = *req.Enabled
		if effectiveEnabled && !cur.Enabled {
			recomputeNext = true
		}
	}

	dbNowUTCStr := formatMySQLUTC(dbNowUTC)
	setClauses := []string{"version = version + 1", "updated_by_user_id = ?", "updated_at = ?"}
	args := []any{actor.ID, dbNowUTCStr}
	changes := []model.AuditChange{
		{Field: "scheduledJob.id", Operation: model.AuditChangeUpdate, After: id},
	}

	// If a disabled job still holds an already-expired abandoned lease when re-enabled,
	// reap that expired run atomically so re-enabling schedules strictly from the next
	// future slot and rejects late old-token completions (Astra P2-18).
	if effectiveStatus == model.ScheduledJobStatusRunning && !cur.Enabled && effectiveEnabled &&
		cur.LeaseExpiresAt != nil && !cur.LeaseExpiresAt.After(dbNowUTC) {
		if cur.LastRunID != nil {
			if _, rErr := tx.ExecContext(ctx, `
				update ops_scheduled_job_runs
				set status = 'lease_expired',
				    completed_at = ?,
				    error_code = 'scheduler_lease_expired',
				    error_summary = 'scheduler lease expired while job was disabled'
				where id = ? and status = 'running'
			`, dbNowUTCStr, *cur.LastRunID); rErr != nil {
				return model.ScheduledJob{}, fmt.Errorf("reap abandoned paused run %d: %w", *cur.LastRunID, rErr)
			}
		}
		setClauses = append(setClauses,
			"status = 'idle'",
			"lease_token = null",
			"lease_owner = null",
			"lease_expires_at = null",
			"last_run_status = 'lease_expired'",
			"last_error = 'scheduler lease expired while job was disabled'",
		)
		effectiveStatus = model.ScheduledJobStatusIdle
		recomputeNext = true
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

	var computedNext *time.Time
	if recomputeNext {
		nextUTC, nErr := computeCronNextUTC(effectiveCron, effectiveTZ, cur.JobKind, dbNowUTC, time.Time{}, false)
		if nErr != nil {
			return model.ScheduledJob{}, nErr
		}
		computedNext = &nextUTC
		setClauses = append(setClauses, "next_run_at = ?")
		args = append(args, formatMySQLUTC(nextUTC))
	}

	// Pending manual trigger & claimable_at handling (Astra P1-10 / Internal P2-4 / Astra P2-18):
	// - Disabling clears any un-claimed manual trigger.
	// - Keeping enabled on an idle job with a pending manual trigger preserves
	//   immediate claimable_at = UTC_TIMESTAMP(6) eligibility through schedule edits.
	// - Otherwise, an idle job's claimable_at follows its freshly computed next_run_at.
	if req.Enabled != nil && !*req.Enabled {
		setClauses = append(setClauses, "pending_trigger_by_user_id = null")
		if effectiveStatus == model.ScheduledJobStatusIdle && computedNext != nil {
			setClauses = append(setClauses, "claimable_at = ?")
			args = append(args, formatMySQLUTC(*computedNext))
		}
	} else if effectiveStatus == model.ScheduledJobStatusIdle {
		if cur.Enabled && effectiveEnabled && cur.PendingTriggerByUserID != nil {
			setClauses = append(setClauses, "claimable_at = ?")
			args = append(args, dbNowUTCStr)
		} else if computedNext != nil {
			setClauses = append(setClauses, "claimable_at = ?")
			args = append(args, formatMySQLUTC(*computedNext))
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

// DeleteScheduledJobWithAudit removes one visible scheduled job atomically with
// explicit write-scope containment and audit.
func (r *ScheduledJobRepository) DeleteScheduledJobWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, _ time.Time) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := lockVisibleScheduledJobTx(ctx, tx, actor, id)
	if err != nil {
		return err
	}
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur.ScheduledJob); err != nil {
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
// setting claimable_at = UTC_TIMESTAMP(6) and pending_trigger_by_user_id = actor.ID.
// Rejects running jobs, jobs with an un-claimed pending trigger, or jobs within
// the 15s cooldown with ErrScheduledJobAlreadyRunning and zero audit rows.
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
	if err := enforceScheduledJobMutationAuthTx(ctx, tx, actor, cur.ScheduledJob); err != nil {
		return model.ScheduledJobTriggerResponse{}, err
	}
	if !cur.Enabled {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("%w: disabled scheduled job cannot be triggered", service.ErrScheduledJobConflict)
	}
	if cur.Status == model.ScheduledJobStatusRunning || cur.PendingTriggerByUserID != nil {
		return model.ScheduledJobTriggerResponse{}, service.ErrScheduledJobAlreadyRunning
	}

	var dbNowRaw string
	var inCooldown int
	cooldownMicros := cooldown.Microseconds()
	if cooldownMicros <= 0 {
		cooldownMicros = model.ManualScheduledJobTriggerCooldown.Microseconds()
	}
	if err := tx.QueryRowContext(ctx, `
		select date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f'),
		       case when last_run_at is not null and last_run_at > date_sub(utc_timestamp(6), interval ? microsecond) then 1 else 0 end
		from ops_scheduled_jobs
		where id = ?
	`, cooldownMicros, id).Scan(&dbNowRaw, &inCooldown); err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("check trigger cooldown: %w", err)
	}
	if inCooldown != 0 {
		return model.ScheduledJobTriggerResponse{}, service.ErrScheduledJobAlreadyRunning
	}

	dbNowUTC, err := parseMySQLUTCString(dbNowRaw)
	if err != nil {
		return model.ScheduledJobTriggerResponse{}, err
	}
	dbNowUTCStr := formatMySQLUTC(dbNowUTC)
	res, err := tx.ExecContext(ctx, `
		update ops_scheduled_jobs
		set claimable_at = ?,
		    pending_trigger_by_user_id = ?,
		    updated_at = ?
		where id = ? and status = 'idle' and pending_trigger_by_user_id is null
	`, dbNowUTCStr, actor.ID, dbNowUTCStr, id)
	if err != nil {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("queue manual scheduled job trigger: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		return model.ScheduledJobTriggerResponse{}, service.ErrScheduledJobAlreadyRunning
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
		ClaimableAt: dbNowUTC,
	}, nil
}
