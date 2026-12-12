package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ClaimDueJobs acquires up to limit due or lease-expired scheduled jobs inside
// one short READ COMMITTED transaction using FOR UPDATE SKIP LOCKED (ADR-3).
// Reclaimed abandoned running jobs mark their prior ops_scheduled_job_runs row
// as lease_expired before creating a fresh fenced run.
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
		       j.config_json, j.status, j.next_run_at,
		       j.pending_trigger_by_user_id, j.last_run_id, j.version,
		       j.created_by_user_id, j.created_at, j.updated_at, now(6)
		from ops_scheduled_jobs j
		where j.enabled = 1
		  and j.status in ('idle', 'running')
		  and j.claimable_at <= now(6)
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
			pendingTriggerBy sql.Null[uint64]
			lastRunID        sql.Null[uint64]
		)
		if scanErr := rows.Scan(
			&pc.job.ID, &pc.job.Name, &pc.job.Description, &pc.job.JobKind, &pc.job.CronExpr, &pc.job.Timezone,
			&enabledInt, &isGlobalInt, &scopeEnvID, &scopeOwnerID, &owningTeamID,
			&configRaw, &pc.priorStatus, &pc.job.NextRunAt,
			&pendingTriggerBy, &lastRunID, &pc.job.Version,
			&pc.job.CreatedByUserID, &pc.job.CreatedAt, &pc.job.UpdatedAt, &pc.dbNow,
		); scanErr != nil {
			rows.Close()
			return nil, fmt.Errorf("scan claimed scheduled job: %w", scanErr)
		}
		pc.job.Enabled = enabledInt != 0
		pc.job.IsGlobal = isGlobalInt != 0
		pc.job.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
		pc.job.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
		pc.job.OwningTeamID = nullUint64ToPtr(owningTeamID)
		pc.job.Status = model.ScheduledJobStatusRunning
		pc.job.NextRunAt = pc.job.NextRunAt.UTC()
		pc.job.CreatedAt = pc.job.CreatedAt.UTC()
		pc.job.UpdatedAt = pc.job.UpdatedAt.UTC()
		if len(configRaw) == 0 {
			pc.job.ConfigJSON = json.RawMessage("{}")
		} else {
			pc.job.ConfigJSON = json.RawMessage(append([]byte(nil), configRaw...))
		}
		pc.pendingTriggerBy = nullUint64ToPtr(pendingTriggerBy)
		pc.priorRunID = nullUint64ToPtr(lastRunID)
		pc.dbNow = pc.dbNow.UTC()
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
				    completed_at = now(6),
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
			) values (?, ?, ?, ?, ?, 'running', now(6))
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
			    lease_expires_at = date_add(now(6), interval ? microsecond),
			    claimable_at = date_add(now(6), interval ? microsecond),
			    pending_trigger_by_user_id = null,
			    last_run_id = ?,
			    updated_at = now(6)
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

// CompleteJobRunWithFence writes the terminal outcome of a claimed run strictly
// fenced by WHERE id = ? AND lease_token = ? (ADR-3). Returns false cleanly if
// another replica already reclaimed the expired lease.
func (r *ScheduledJobRepository) CompleteJobRunWithFence(ctx context.Context, in service.ScheduledJobCompletionInput) (bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin complete scheduled job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nextUTC := in.NextRunAt.UTC().Truncate(time.Microsecond)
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

	res, err := tx.ExecContext(ctx, `
		update ops_scheduled_jobs
		set status = 'idle',
		    lease_token = null,
		    lease_owner = null,
		    lease_expires_at = null,
		    next_run_at = greatest(?, date_add(now(6), interval 1 second)),
		    claimable_at = if(pending_trigger_by_user_id is not null, now(6), greatest(?, date_add(now(6), interval 1 second))),
		    last_run_at = now(6),
		    last_run_status = ?,
		    last_run_duration_ms = ?,
		    last_error = ?,
		    updated_at = now(6)
		where id = ? and lease_token = ?
	`, nextUTC, nextUTC, in.RunStatus, in.DurationMs, lastErrArg, in.JobID, in.LeaseToken)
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
		    completed_at = now(6),
		    duration_ms = ?,
		    summary_json = ?,
		    error_code = ?,
		    error_summary = ?
		where id = ? and status = 'running'
	`, in.RunStatus, in.DurationMs, summaryArg, errCodeArg, lastErrArg, in.RunID); err != nil {
		return false, fmt.Errorf("complete scheduled job run %d: %w", in.RunID, err)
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
			where started_at < ? and status <> 'running'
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
