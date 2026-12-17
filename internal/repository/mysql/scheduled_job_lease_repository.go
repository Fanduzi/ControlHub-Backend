package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ClaimDueJobs acquires up to limit due or lease-expired scheduled jobs inside
// one short READ COMMITTED transaction using FOR UPDATE SKIP LOCKED and DB
// UTC_TIMESTAMP(6) (ADR-3 / Astra P1-9). Reclaimed abandoned running jobs mark
// their prior ops_scheduled_job_runs row as lease_expired before creating a
// fresh fenced run.
func (r *ScheduledJobRepository) ClaimDueJobs(
	ctx context.Context,
	replicaID string,
	leaseTTL time.Duration,
	limit int,
) ([]model.ClaimedScheduledJob, error) {
	if limit <= 0 {
		limit = service.DefaultBuiltinSchedulerBatchSize
	}
	if limit > service.MaxBuiltinSchedulerBatchSize {
		limit = service.MaxBuiltinSchedulerBatchSize
	}
	if leaseTTL <= 0 {
		leaseTTL = service.DefaultBuiltinSchedulerLeaseDuration
	}
	leaseMicros := leaseTTL.Microseconds()

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin claim scheduled jobs tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select j.id, j.name, j.description, j.job_kind, j.cron_expr, j.timezone,
		       j.enabled, j.is_global, j.scope_environment_id, j.scope_owner_id, j.owning_team_id,
		       j.config_json, j.status, date_format(j.next_run_at, '%Y-%m-%d %H:%i:%s.%f'),
		       j.pending_trigger_by_user_id, j.last_run_id, j.version,
		       j.created_by_user_id,
		       date_format(j.created_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(j.updated_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f'),
		       (select r.summary_json
		        from ops_scheduled_job_runs r
		        where r.job_id = j.id and r.summary_json is not null
		        order by r.id desc
		        limit 1)
		from ops_scheduled_jobs j
		where j.enabled = 1
		  and j.status in ('idle', 'running')
		  and j.claimable_at <= utc_timestamp(6)
		order by j.claimable_at asc, j.id asc
		limit ?
		for update skip locked
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("select due scheduled jobs: %w", err)
	}

	type pendingClaim struct {
		job              model.ScheduledJob
		pendingTriggerBy *uint64
		priorStatus      string
		priorRunID       *uint64
		dbNow            time.Time
	}
	var candidates []pendingClaim
	for rows.Next() {
		var (
			pc               pendingClaim
			enabledInt       int
			isGlobalInt      int
			scopeEnvID       sql.Null[uint64]
			scopeOwnerID     sql.Null[uint64]
			owningTeamID     sql.Null[uint64]
			configRaw        []byte
			nextRunRaw       string
			pendingTriggerBy sql.Null[uint64]
			lastRunID        sql.Null[uint64]
			createdAtRaw     string
			updatedAtRaw     string
			dbNowRaw         string
			lastSummaryRaw   []byte
		)
		if scanErr := rows.Scan(
			&pc.job.ID, &pc.job.Name, &pc.job.Description, &pc.job.JobKind, &pc.job.CronExpr, &pc.job.Timezone,
			&enabledInt, &isGlobalInt, &scopeEnvID, &scopeOwnerID, &owningTeamID,
			&configRaw, &pc.priorStatus, &nextRunRaw,
			&pendingTriggerBy, &lastRunID, &pc.job.Version,
			&pc.job.CreatedByUserID, &createdAtRaw, &updatedAtRaw, &dbNowRaw, &lastSummaryRaw,
		); scanErr != nil {
			rows.Close()
			return nil, fmt.Errorf("scan claimed scheduled job: %w", scanErr)
		}
		var parseErr error
		if pc.job.NextRunAt, parseErr = parseMySQLUTCString(nextRunRaw); parseErr != nil {
			rows.Close()
			return nil, parseErr
		}
		if pc.job.CreatedAt, parseErr = parseMySQLUTCString(createdAtRaw); parseErr != nil {
			rows.Close()
			return nil, parseErr
		}
		if pc.job.UpdatedAt, parseErr = parseMySQLUTCString(updatedAtRaw); parseErr != nil {
			rows.Close()
			return nil, parseErr
		}
		if pc.dbNow, parseErr = parseMySQLUTCString(dbNowRaw); parseErr != nil {
			rows.Close()
			return nil, parseErr
		}
		pc.job.Enabled = enabledInt != 0
		pc.job.IsGlobal = isGlobalInt != 0
		pc.job.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
		pc.job.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
		pc.job.OwningTeamID = nullUint64ToPtr(owningTeamID)
		pc.job.Status = model.ScheduledJobStatusRunning
		if len(configRaw) == 0 {
			pc.job.ConfigJSON = json.RawMessage("{}")
		} else {
			pc.job.ConfigJSON = json.RawMessage(append([]byte(nil), configRaw...))
		}
		if len(lastSummaryRaw) > 0 {
			pc.job.LastRunSummaryJSON = json.RawMessage(append([]byte(nil), lastSummaryRaw...))
		}
		pc.pendingTriggerBy = nullUint64ToPtr(pendingTriggerBy)
		pc.priorRunID = nullUint64ToPtr(lastRunID)
		candidates = append(candidates, pc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate claimed scheduled jobs: %w", err)
	}
	rows.Close()

	if len(candidates) == 0 {
		return nil, nil
	}

	claimed := make([]model.ClaimedScheduledJob, 0, len(candidates))
	for _, pc := range candidates {
		var reclaimedPriorID *uint64
		if pc.priorStatus == model.ScheduledJobStatusRunning && pc.priorRunID != nil {
			if _, err := tx.ExecContext(ctx, `
				update ops_scheduled_job_runs
				set status = 'lease_expired',
				    completed_at = utc_timestamp(6),
				    error_code = 'scheduler_lease_expired',
				    error_summary = 'scheduler lease expired before completion'
				where id = ? and status = 'running'
			`, *pc.priorRunID); err != nil {
				return nil, fmt.Errorf("mark lease_expired prior run %d: %w", *pc.priorRunID, err)
			}
			idCopy := *pc.priorRunID
			reclaimedPriorID = &idCopy
		}

		triggerSource := model.ScheduledJobTriggerSchedule
		if pc.pendingTriggerBy != nil {
			triggerSource = model.ScheduledJobTriggerManual
		}
		runRes, err := tx.ExecContext(ctx, `
			insert into ops_scheduled_job_runs (
				job_id, job_kind, trigger_source, triggered_by_user_id, replica_id, status, started_at
			) values (?, ?, ?, ?, ?, 'running', utc_timestamp(6))
		`, pc.job.ID, pc.job.JobKind, triggerSource, nullableUint64Ptr(pc.pendingTriggerBy), replicaID)
		if err != nil {
			return nil, fmt.Errorf("insert scheduled job run for job %d: %w", pc.job.ID, err)
		}
		runID64, err := runRes.LastInsertId()
		if err != nil {
			return nil, err
		}
		runID := uint64(runID64)

		leaseToken := generateSchedulerLeaseToken()
		if _, err := tx.ExecContext(ctx, `
			update ops_scheduled_jobs
			set status = 'running',
			    lease_token = ?,
			    lease_owner = ?,
			    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
			    claimable_at = date_add(utc_timestamp(6), interval ? microsecond),
			    pending_trigger_by_user_id = null,
			    last_run_id = ?,
			    updated_at = utc_timestamp(6)
			where id = ?
		`, leaseToken, replicaID, leaseMicros, leaseMicros, runID, pc.job.ID); err != nil {
			return nil, fmt.Errorf("update claimed scheduled job %d: %w", pc.job.ID, err)
		}

		claimed = append(claimed, model.ClaimedScheduledJob{
			Job:              pc.job,
			RunID:            runID,
			LeaseToken:       leaseToken,
			TriggerSource:    triggerSource,
			ClaimedAtDBNow:   pc.dbNow,
			ReclaimedPriorID: reclaimedPriorID,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim scheduled jobs tx: %w", err)
	}
	return claimed, nil
}

// ReapExpiredDisabledLeases cleans up abandoned running leases on disabled
// (enabled = 0) jobs without launching a new execution, clearing lease_token so
// late completions from crashed workers are rejected cleanly (Astra P2-18).
func (r *ScheduledJobRepository) ReapExpiredDisabledLeases(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = service.MaxBuiltinSchedulerBatchSize
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("begin reap expired disabled leases tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select j.id, j.job_kind, j.last_run_id
		from ops_scheduled_jobs j
		where j.enabled = 0
		  and j.status = 'running'
		  and j.claimable_at <= utc_timestamp(6)
		order by j.claimable_at asc, j.id asc
		limit ?
		for update skip locked
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("select expired disabled leases: %w", err)
	}

	type staleDisabled struct {
		jobID   uint64
		jobKind string
		runID   *uint64
	}
	var stale []staleDisabled
	for rows.Next() {
		var item staleDisabled
		var lastRun sql.Null[uint64]
		if scanErr := rows.Scan(&item.jobID, &item.jobKind, &lastRun); scanErr != nil {
			rows.Close()
			return 0, fmt.Errorf("scan expired disabled lease: %w", scanErr)
		}
		item.runID = nullUint64ToPtr(lastRun)
		stale = append(stale, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(stale) == 0 {
		return 0, nil
	}

	for _, item := range stale {
		if item.runID != nil {
			if _, err := tx.ExecContext(ctx, `
				update ops_scheduled_job_runs
				set status = 'lease_expired',
				    completed_at = utc_timestamp(6),
				    error_code = 'scheduler_lease_expired',
				    error_summary = 'scheduler lease expired while job was disabled'
				where id = ? and status = 'running'
			`, *item.runID); err != nil {
				return 0, fmt.Errorf("mark disabled lease_expired run %d: %w", *item.runID, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update ops_scheduled_jobs
			set status = 'idle',
			    lease_token = null,
			    lease_owner = null,
			    lease_expires_at = null,
			    pending_trigger_by_user_id = null,
			    last_run_status = 'lease_expired',
			    last_error = 'scheduler lease expired while job was disabled',
			    updated_at = utc_timestamp(6)
			where id = ?
		`, item.jobID); err != nil {
			return 0, fmt.Errorf("clear expired disabled job %d lease: %w", item.jobID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit reap expired disabled leases tx: %w", err)
	}
	if r.onDisabledLeaseExpired != nil {
		for _, item := range stale {
			r.onDisabledLeaseExpired(item.jobKind)
		}
	}
	return len(stale), nil
}

// CompleteJobRunWithFence writes the terminal outcome of a claimed run strictly
// fenced by WHERE id = ? AND lease_token = ? (ADR-3).
//
// Inside the transaction, the job row is locked FOR UPDATE together with fresh
// DB UTC_TIMESTAMP(6) so next_run_at is computed from the locked row's CURRENT
// cron_expr and timezone (preserving in-flight PATCH edits, Astra P1-8) and
// enforces the runtime minimum cadence floor on scheduled runs (Astra P2-11).
func (r *ScheduledJobRepository) CompleteJobRunWithFence(ctx context.Context, in service.ScheduledJobCompletionInput) (bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin complete scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		jobKind        string
		cronExpr       string
		tzName         string
		pendingTrigger sql.Null[uint64]
		triggerSource  sql.NullString
		runStartedRaw  sql.NullString
		dbNowRaw       string
	)
	err = tx.QueryRowContext(ctx, `
		select j.job_kind, j.cron_expr, j.timezone, j.pending_trigger_by_user_id,
		       r.trigger_source, date_format(r.started_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f')
		from ops_scheduled_jobs j
		left join ops_scheduled_job_runs r on r.id = ?
		where j.id = ? and j.lease_token = ?
		for update of j
	`, in.RunID, in.JobID, in.LeaseToken).Scan(
		&jobKind, &cronExpr, &tzName, &pendingTrigger,
		&triggerSource, &runStartedRaw, &dbNowRaw,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock scheduled job %d for completion: %w", in.JobID, err)
	}

	dbNowUTC, err := parseMySQLUTCString(dbNowRaw)
	if err != nil {
		return false, err
	}
	runStartedPtr, err := parseNullMySQLUTCString(runStartedRaw)
	if err != nil {
		return false, err
	}
	var prevSlotUTC time.Time
	enforceMinCadence := false
	if triggerSource.Valid && triggerSource.String == model.ScheduledJobTriggerSchedule && runStartedPtr != nil {
		prevSlotUTC = runStartedPtr.UTC().Truncate(time.Minute)
		enforceMinCadence = true
	}

	nextUTC, nErr := computeCronNextUTC(cronExpr, tzName, jobKind, dbNowUTC, prevSlotUTC, enforceMinCadence)
	if nErr != nil {
		nextUTC = dbNowUTC.Add(5 * time.Minute).Truncate(time.Microsecond)
	}
	claimableUTC := nextUTC
	if pendingTrigger.Valid {
		claimableUTC = dbNowUTC
	}

	var lastErrArg, errCodeArg, summaryArg any
	if strings.TrimSpace(in.ErrorSummary) != "" {
		s := strings.TrimSpace(in.ErrorSummary)
		if len(s) > 500 {
			s = s[:500]
		}
		lastErrArg = s
	}
	if strings.TrimSpace(in.ErrorCode) != "" {
		s := strings.TrimSpace(in.ErrorCode)
		if len(s) > 64 {
			s = s[:64]
		}
		errCodeArg = s
	}
	if strings.TrimSpace(in.SummaryJSON) != "" {
		summaryArg = in.SummaryJSON
	}

	nextUTCStr := formatMySQLUTC(nextUTC)
	claimableUTCStr := formatMySQLUTC(claimableUTC)
	dbNowUTCStr := formatMySQLUTC(dbNowUTC)
	res, err := tx.ExecContext(ctx, `
		update ops_scheduled_jobs
		set status = 'idle',
		    lease_token = null,
		    lease_owner = null,
		    lease_expires_at = null,
		    next_run_at = ?,
		    claimable_at = ?,
		    last_run_at = ?,
		    last_run_status = ?,
		    last_run_duration_ms = ?,
		    last_error = ?,
		    updated_at = ?
		where id = ? and lease_token = ?
	`, nextUTCStr, claimableUTCStr, dbNowUTCStr, in.RunStatus, in.DurationMs, lastErrArg, dbNowUTCStr, in.JobID, in.LeaseToken)
	if err != nil {
		return false, fmt.Errorf("complete scheduled job %d with fence: %w", in.JobID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != 1 {
		return false, nil
	}

	if _, err := tx.ExecContext(ctx, `
		update ops_scheduled_job_runs
		set status = ?,
		    completed_at = ?,
		    duration_ms = ?,
		    summary_json = ?,
		    error_code = ?,
		    error_summary = ?
		where id = ? and status = 'running'
	`, in.RunStatus, dbNowUTCStr, in.DurationMs, summaryArg, errCodeArg, lastErrArg, in.RunID); err != nil {
		return false, fmt.Errorf("complete scheduled job run %d: %w", in.RunID, err)
	}

	if in.OutboxEvent != nil && in.RunStatus == model.ScheduledJobRunStatusSucceeded {
		dedupeKey := strings.TrimSpace(in.OutboxEvent.DedupeKey)
		if dedupeKey == "" {
			dedupeKey = fmt.Sprintf("%s:%d:run:%d", in.OutboxEvent.AggregateType, in.JobID, in.RunID)
		}
		aggID := in.OutboxEvent.AggregateID
		if aggID == 0 {
			aggID = in.JobID
		}
		evVer := in.OutboxEvent.EventVersion
		if evVer == 0 {
			evVer = 1
		}
		if err := insertOutboxEventWithTypeTx(
			ctx, tx,
			in.OutboxEvent.AggregateType,
			in.OutboxEvent.EventType,
			aggID,
			evVer,
			dedupeKey,
			in.OutboxEvent.OwningTeamID,
			in.OutboxEvent.PayloadJSON,
		); err != nil {
			return false, fmt.Errorf("enqueue fenced scheduled job outbox event for run %d: %w", in.RunID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit complete scheduled job tx: %w", err)
	}
	return true, nil
}

// ResolveJobExecutionScope derives the background execution AccessScope strictly
// from a scheduled job's immutable denormalized scope bindings — never escalating
// a non-global job to global scope (ADR-4).
func (r *ScheduledJobRepository) ResolveJobExecutionScope(ctx context.Context, job model.ScheduledJob) (model.AccessScope, error) {
	if job.IsGlobal {
		return model.UnrestrictedAccessScope(), nil
	}
	if job.ScopeEnvironmentID != nil || job.ScopeOwnerID != nil {
		scope := model.ScopedAccessScope([]model.AccessScopeRule{{
			EnvironmentID: job.ScopeEnvironmentID,
			OwnerID:       job.ScopeOwnerID,
		}})
		if job.OwningTeamID != nil && *job.OwningTeamID > 0 {
			scope = scope.WithTeamIDs([]uint64{*job.OwningTeamID})
		}
		return scope, nil
	}
	if job.OwningTeamID != nil && *job.OwningTeamID > 0 {
		rows, err := r.db.QueryContext(ctx, `
			select ts.environment_id, ts.owner_id
			from team_scopes ts
			join teams t on t.id = ts.team_id
			where ts.team_id = ? and t.archived_at is null
		`, *job.OwningTeamID)
		if err != nil {
			return model.DenyAllAccessScope(), fmt.Errorf("load team scopes for scheduled job %d: %w", job.ID, err)
		}
		defer rows.Close()
		var rules []model.AccessScopeRule
		for rows.Next() {
			var envID, ownerID sql.Null[uint64]
			if scanErr := rows.Scan(&envID, &ownerID); scanErr != nil {
				return model.DenyAllAccessScope(), scanErr
			}
			rules = append(rules, model.AccessScopeRule{
				EnvironmentID: nullUint64ToPtr(envID),
				OwnerID:       nullUint64ToPtr(ownerID),
			})
		}
		if err := rows.Err(); err != nil {
			return model.DenyAllAccessScope(), err
		}
		return model.ScopedAccessScope(rules).WithTeamIDs([]uint64{*job.OwningTeamID}), nil
	}
	return model.DenyAllAccessScope(), nil
}

// PruneScheduledJobRuns removes terminal ops_scheduled_job_runs older than
// cutoff in bounded LIMIT 5000 batches (ADR-3 / W1-P0-13).
func (r *ScheduledJobRepository) PruneScheduledJobRuns(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	for i := 0; i < 20; i++ {
		res, err := r.db.ExecContext(ctx, `
			delete from ops_scheduled_job_runs
			where started_at < ?
			  and status <> 'running'
			  and id not in (
			      select last_run_id
			      from ops_scheduled_jobs
			      where last_run_id is not null
			  )
			  and id not in (
			      select keep_id from (
			          select max(id) as keep_id
			          from ops_scheduled_job_runs
			          where summary_json is not null
			          group by job_id
			      ) as latest_summaries
			  )
			order by started_at asc, id asc
			limit 5000
		`, cutoffUTC)
		if err != nil {
			return fmt.Errorf("prune scheduled job runs: %w", err)
		}
		affected, _ := res.RowsAffected()
		if affected < 5000 {
			break
		}
	}
	return nil
}

func generateSchedulerLeaseToken() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

var _ service.ScheduledJobRepository = (*ScheduledJobRepository)(nil)
var _ service.SchedulerScopeResolver = (*ScheduledJobRepository)(nil)
