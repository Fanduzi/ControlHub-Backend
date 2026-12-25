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
	"unicode/utf8"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ClaimNextQueuedExecution atomically leases one queued execution using
// FOR UPDATE SKIP LOCKED with a fresh 32-hex lease_token and attempt_epoch + 1.
func (r *SQLExecRepository) ClaimNextQueuedExecution(
	ctx context.Context,
	workerID string,
	leaseTTL time.Duration,
) (*service.SQLExecClaimedRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin claim sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var run service.SQLExecClaimedRun
	err = tx.QueryRowContext(ctx, `
		select id, execution_key, change_request_id, plan_id, target_resource_id,
		       exec_credential_id, exec_credential_policy_version, engine, execution_mode, attempt_epoch
		from change_sql_executions
		where status = 'queued'
		  and execution_mode in ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','tidb_native_ddl','pg_safe_ddl','throttled_archive','ghost_orphan_cleanup')
		  and json_extract(coalesce(control_params_json, json_object()), '$.runnerJob.jobKind') is null
		order by created_at asc, id asc
		limit 1
		for update skip locked
	`).Scan(
		&run.ExecutionID, &run.ExecutionKey, &run.ChangeRequestID, &run.PlanID, &run.TargetResourceID,
		&run.ExecCredentialID, &run.ExecCredentialPolicyVersion, &run.Engine, &run.ExecutionMode, &run.AttemptEpoch,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("claim queued sql execution: %w", err)
	}

	leaseToken, err := generateHex32()
	if err != nil {
		return nil, err
	}
	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros < 100_000 {
		leaseMicros = 100_000
	}
	nextEpoch := run.AttemptEpoch + 1
	if _, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = 'running',
		    worker_id = ?,
		    lease_token = ?,
		    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
		    attempt_epoch = ?,
		    started_at = coalesce(started_at, utc_timestamp(6)),
		    version = version + 1,
		    updated_at = utc_timestamp(6)
		where id = ? and status = 'queued'
	`, workerID, leaseToken, leaseMicros, nextEpoch, run.ExecutionID); err != nil {
		return nil, fmt.Errorf("lease queued sql execution %d: %w", run.ExecutionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		update change_sql_execution_steps
		set status = 'running', started_at = coalesce(started_at, utc_timestamp(6)), updated_at = utc_timestamp(6)
		where execution_id = ? and step_ordinal = 1 and attempt_number = 1 and status in ('pending','running')
	`, run.ExecutionID); err != nil {
		return nil, fmt.Errorf("mark step running for execution %d: %w", run.ExecutionID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim sql execution tx: %w", err)
	}
	run.LeaseToken = leaseToken
	run.AttemptEpoch = nextEpoch
	return &run, nil
}

// LoadDispatchContext reads live parent change, pinned plan, execution
// credential, live CMDB resource/profile, and active change freezes strictly
// BEFORE the worker opens the isolated target write connection.
func (r *SQLExecRepository) LoadDispatchContext(ctx context.Context, execID uint64) (*service.SQLExecDispatchContext, error) {
	execItem, err := scanSQLExec(r.db.QueryRowContext(ctx, `select `+sqlExecSelectCols+` from change_sql_executions e where e.id = ?`, execID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLExecNotFound
		}
		return nil, err
	}
	changeID := execItem.ChangeRequestID
	planID := execItem.PlanID
	credID := execItem.ExecCredentialID
	targetResID := execItem.TargetResourceID

	changeItem, storedHash, err := scanChangeRequest(r.db.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, changeID))
	if err != nil {
		return nil, err
	}
	plan, err := scanSQLExecPlan(r.db.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ?`, planID))
	if err != nil {
		return nil, err
	}
	cred, err := scanDBExecCredRecord(r.db.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ?`, credID))
	if err != nil {
		return nil, err
	}
	liveRes, err := queryLiveDBExecResourceInfo(ctx, r.db, targetResID, false)
	if err != nil {
		return nil, err
	}
	if liveRes == nil {
		return nil, service.ErrResourceNotFound
	}

	dbNow, err := queryDBUTCNowTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	govRepo := NewGovernanceWindowRepository(r.db)
	activeFreezes, err := govRepo.ListActiveChangeFreezesAt(ctx, dbNow)
	if err != nil {
		return nil, err
	}
	targetEnvID := liveRes.EnvironmentID
	tResID := liveRes.ResourceID
	targetScope := model.ScopeTuple{
		EnvironmentID: &targetEnvID,
		OwnerID:       liveRes.OwnerID,
		TeamID:        liveRes.OwningTeamID,
		ResourceID:    &tResID,
	}
	blocking := mergeBlockingFreezes(
		findBlockingChangeFreezes(activeFreezes, changeItem.Scope()),
		findBlockingChangeFreezes(activeFreezes, targetScope),
	)

	var ctrlParamsRaw []byte
	_ = r.db.QueryRowContext(ctx, `select control_params_json from change_sql_executions where id = ?`, execID).Scan(&ctrlParamsRaw)
	var opaqueCursor string
	if len(ctrlParamsRaw) > 0 && string(ctrlParamsRaw) != "null" {
		var p model.SQLExecControlParams
		if json.Unmarshal(ctrlParamsRaw, &p) == nil {
			opaqueCursor = p.OpaqueCursor
		}
	}

	var activeGhostExecs []service.ActiveGhostExecutionRef
	if plan.ExecutionMode == model.SQLExecModeGhostOrphanCleanup {
		maintRepo := NewDBMaintenanceRepository(r.db)
		_, memberIDs, scopeErr := maintRepo.ResolveClusterMaintenanceScope(ctx, targetResID)
		if scopeErr != nil {
			return nil, scopeErr
		}
		refs, gErr := maintRepo.ListActiveGhostExecutionsOnCluster(ctx, memberIDs)
		if gErr != nil {
			return nil, gErr
		}
		activeGhostExecs = refs
	}

	return &service.SQLExecDispatchContext{
		Execution:             execItem,
		Change:                changeItem,
		ChangeSpecValid:       verifyChangeSpecHash(changeItem, storedHash),
		Plan:                  plan,
		Credential:            cred,
		LiveResource:          *liveRes,
		BlockingFreezes:       blocking,
		OpaqueCursor:          opaqueCursor,
		ActiveGhostExecutions: activeGhostExecs,
	}, nil
}

// ListActiveGhostExecutionsForTarget re-resolves the live cluster component
// and queries active/unknown ControlHub mysql_ghost executions fresh from MySQL.
func (r *SQLExecRepository) ListActiveGhostExecutionsForTarget(
	ctx context.Context,
	targetResourceID uint64,
) ([]service.ActiveGhostExecutionRef, error) {
	maintRepo := NewDBMaintenanceRepository(r.db)
	_, memberIDs, err := maintRepo.ResolveClusterMaintenanceScope(ctx, targetResourceID)
	if err != nil {
		return nil, err
	}
	return maintRepo.ListActiveGhostExecutionsOnCluster(ctx, memberIDs)
}

func (r *SQLExecRepository) RenewExecutionLease(
	ctx context.Context,
	execID uint64,
	leaseToken string,
	attemptEpoch uint64,
	leaseTTL time.Duration,
) (bool, error) {
	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros < 100_000 {
		leaseMicros = 100_000
	}
	res, err := r.db.ExecContext(ctx, `
		update change_sql_executions
		set lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond), updated_at = utc_timestamp(6)
		where id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, leaseMicros, execID, leaseToken, attemptEpoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// FinalizeExecutionWithAudit atomically settles a leased execution and its
// parent change_requests row in ONE READ COMMITTED TX.
//   - succeeded -> execution=succeeded, parent=completed, DB lock released
//   - failed    -> execution=failed,    parent=failed,    DB lock released
//   - unknown   -> execution=unknown,   parent STAYS executing, DB lock HELD!
func (r *SQLExecRepository) FinalizeExecutionWithAudit(ctx context.Context, in service.SQLExecFinalizeInput) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin finalize sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Enforce consistent acyclic InnoDB lock order across all SQL execution TXs:
	// ALWAYS lock parent sql_rollout_runs FIRST (when linked), change_requests SECOND,
	// and change_sql_executions THIRD.
	rolloutRunID, _, rolloutLinked, err := lockParentRolloutForChangeTx(ctx, tx, in.ChangeRequestID)
	if err != nil {
		return err
	}
	curChange, _, err := scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for update of c`, in.ChangeRequestID))
	if err != nil {
		return err
	}

	var (
		curStatus      string
		curExecMode    string
		curLease       sql.NullString
		curEpoch       uint64
		curLeaseExpRaw sql.NullString
		initiatedBy    uint64
		targetResID    uint64
		execKey        string
	)
	if err := tx.QueryRowContext(ctx, `
		select status, execution_mode, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       initiated_by_user_id, target_resource_id, execution_key
		from change_sql_executions
		where id = ? and change_request_id = ?
		for update
	`, in.ExecutionID, in.ChangeRequestID).Scan(&curStatus, &curExecMode, &curLease, &curEpoch, &curLeaseExpRaw, &initiatedBy, &targetResID, &execKey); err != nil {
		return err
	}
	if curStatus != model.SQLExecStatusRunning || !curLease.Valid || curLease.String != in.LeaseToken || curEpoch != in.AttemptEpoch || !curLeaseExpRaw.Valid {
		return service.ErrSQLExecInvalidState
	}
	curLeaseExpUTC, err := parseMySQLUTCString(curLeaseExpRaw.String)
	if err != nil {
		return err
	}
	if !curLeaseExpUTC.After(dbNow) {
		return service.ErrSQLExecInvalidState
	}

	var coordsArg, throttleArg, telemetryArg, errCodeArg, errSummaryArg, finishedAtArg, extRefArg, cursorArg any
	if len(in.RecoveryCoordsJSON) > 0 {
		coordsArg = string(in.RecoveryCoordsJSON)
	}
	if len(in.ThrottleStateJSON) > 0 {
		throttleArg = string(in.ThrottleStateJSON)
	}
	if len(in.TelemetryJSON) > 0 {
		telemetryArg = string(in.TelemetryJSON)
	}
	if in.ExternalJobRef != "" {
		extRefArg = in.ExternalJobRef
	}
	if in.OpaqueCursor != "" {
		cursorArg = in.OpaqueCursor
	}
	if in.ErrorCode != "" {
		errCodeArg = in.ErrorCode
	}
	if in.ErrorSummary != "" {
		errSummaryArg = truncateUTF8Runes(in.ErrorSummary, 1000)
	}
	progress := 0.0
	switch in.Outcome {
	case model.SQLExecStatusSucceeded:
		progress = 100.0
		finishedAtArg = dbNowStr
	case model.SQLExecStatusFailed, model.SQLExecStatusCancelled:
		finishedAtArg = dbNowStr
	}

	finRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    progress_percent = case when ? = 'succeeded' then 100.00 else progress_percent end,
		    rows_matched = greatest(rows_matched, ?),
		    rows_affected = greatest(rows_affected, ?),
		    current_batch = greatest(current_batch, ?),
		    acked_signal_seq = greatest(acked_signal_seq, ?),
		    external_job_ref = coalesce(?, external_job_ref),
		    control_params_json = case when ? is not null then json_set(coalesce(control_params_json, json_object()), '$.opaqueCursor', ?) else control_params_json end,
		    recovery_coords_json = coalesce(?, recovery_coords_json),
		    throttle_state_json = coalesce(?, throttle_state_json),
		    error_code = ?,
		    error_summary = ?,
		    lease_token = null,
		    lease_expires_at = null,
		    finished_at = ?,
		    version = version + 1,
		    updated_at = ?
		where id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, in.Outcome, in.Outcome, in.RowsMatched, in.RowsAffected, in.BatchCount,
		in.AckedSignalSeq, extRefArg, cursorArg, cursorArg, coordsArg, throttleArg, errCodeArg, errSummaryArg, finishedAtArg, dbNowStr,
		in.ExecutionID, in.LeaseToken, in.AttemptEpoch)
	if err != nil {
		return fmt.Errorf("finalize change_sql_executions: %w", err)
	}
	if affected, aErr := finRes.RowsAffected(); aErr != nil {
		return fmt.Errorf("finalize change_sql_executions rows affected: %w", aErr)
	} else if affected != 1 {
		return service.ErrSQLExecInvalidState
	}

	if len(in.StepResults) > 0 {
		for _, sr := range in.StepResults {
			var sTel, sCode, sSum, sFin any
			if len(sr.TelemetryJSON) > 0 {
				sTel = string(sr.TelemetryJSON)
			}
			if sr.ErrorCode != "" {
				sCode = sr.ErrorCode
			}
			if sr.ErrorSummary != "" {
				sSum = truncateUTF8Runes(sr.ErrorSummary, 500)
			}
			if sr.Status != model.SQLExecStepRunning && sr.Status != model.SQLExecStepPending && sr.Status != model.SQLExecStepUnknown {
				sFin = dbNowStr
			}
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = ?,
				    rows_matched = greatest(rows_matched, ?),
				    rows_affected = greatest(rows_affected, ?),
				    telemetry_json = coalesce(?, telemetry_json),
				    error_code = ?,
				    error_summary = ?,
				    finished_at = coalesce(?, finished_at),
				    updated_at = ?
				where execution_id = ? and step_ordinal = ? and attempt_number = 1
			`, sr.Status, sr.RowsMatched, sr.RowsAffected, sTel, sCode, sSum, sFin, dbNowStr, in.ExecutionID, sr.StepOrdinal); err != nil {
				return fmt.Errorf("finalize sql execution step %d: %w", sr.StepOrdinal, err)
			}
		}
	} else if in.Outcome != model.SQLExecStatusPaused {
		stepErrSummary := truncateUTF8Runes(in.ErrorSummary, 500)
		var stepErrArg any
		if stepErrSummary != "" {
			stepErrArg = stepErrSummary
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = ?,
			    rows_matched = ?,
			    rows_affected = ?,
			    telemetry_json = coalesce(?, telemetry_json),
			    error_code = ?,
			    error_summary = ?,
			    finished_at = ?,
			    updated_at = ?
			where execution_id = ? and step_ordinal = 1 and attempt_number = 1
		`, in.Outcome, in.RowsMatched, in.RowsAffected, telemetryArg, errCodeArg, stepErrArg, finishedAtArg, dbNowStr, in.ExecutionID); err != nil {
			return fmt.Errorf("finalize change_sql_execution_steps: %w", err)
		}
	}
	_ = progress

	if in.Outcome == model.SQLExecStatusPaused {
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
			{Field: "execution.key", Operation: model.AuditChangeUpdate, After: execKey},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusPaused},
			{Field: "execution.rowsAffected", Operation: model.AuditChangeUpdate, After: in.RowsAffected},
		}
		if err := insertOperationalAuditTx(ctx, tx, initiatedBy, &targetResID, "change.sql_execution.paused", changes); err != nil {
			return err
		}
		return tx.Commit()
	}

	if in.Outcome == model.SQLExecStatusUnknown {
		if err := markClusterMaintenanceLockUnknownTx(ctx, tx, in.ExecutionID, in.ChangeRequestID, targetResID, curExecMode, dbNowStr); err != nil {
			return err
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
			{Field: "execution.key", Operation: model.AuditChangeUpdate, After: execKey},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: in.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, initiatedBy, &targetResID, "change.sql_execution.unknown", changes); err != nil {
			return err
		}
		var rolloutTransition string
		if rolloutLinked {
			var sErr error
			rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, model.SQLExecStatusUnknown, in.ErrorSummary, dbNow)
			if sErr != nil {
				return sErr
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		r.notifyRolloutOutcome(rolloutTransition)
		return nil
	}

	if err := releaseClusterMaintenanceLockTx(ctx, tx, in.ExecutionID); err != nil {
		return err
	}
	parentOutcome := model.ChangeStatusCompleted
	outcomeSummary := fmt.Sprintf("Managed SQL execution %s succeeded (%d rows affected)", execKey, in.RowsAffected)
	if in.Outcome == model.SQLExecStatusFailed {
		parentOutcome = model.ChangeStatusFailed
		outcomeSummary = truncateUTF8Runes(
			fmt.Sprintf("Managed SQL execution %s failed (%s): %s", execKey, in.ErrorCode, in.ErrorSummary),
			model.MaxChangeOutcomeSummaryRunes,
		)
	} else if in.Outcome == model.SQLExecStatusCancelled {
		parentOutcome = model.ChangeStatusFailed
		outcomeSummary = truncateUTF8Runes(
			fmt.Sprintf("Managed SQL execution %s cancelled (%d rows affected): %s", execKey, in.RowsAffected, in.ErrorSummary),
			model.MaxChangeOutcomeSummaryRunes,
		)
	}
	nextChangeVer := curChange.Version + 1
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = ?, outcome_summary = ?, completed_at = ?, version = ?, updated_at = ?
		where id = ?
	`, parentOutcome, outcomeSummary, dbNowStr, nextChangeVer, dbNowStr, curChange.ID); err != nil {
		return fmt.Errorf("finalize parent change_requests: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: curChange.Status, After: parentOutcome},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
		{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: in.Outcome},
		{Field: "execution.rowsAffected", Operation: model.AuditChangeUpdate, After: in.RowsAffected},
	}
	if err := insertOperationalAuditTx(ctx, tx, initiatedBy, &targetResID, "change.completed", changes); err != nil {
		return err
	}
	actorID := initiatedBy
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeCompleted,
		OccurredAt:       dbNow,
		ActorUserID:      &actorID,
		TargetResourceID: &targetResID,
		EntityType:       "change_request",
		EntityID:         curChange.ID,
		EntityKey:        curChange.ChangeKey,
		Title:            curChange.Title,
		Status:           parentOutcome,
		RiskLevel:        curChange.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", curChange.ID),
	})
	if err != nil {
		return err
	}
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:completed:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
		return err
	}
	var rolloutTransition string
	if rolloutLinked {
		var sErr error
		rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, in.Outcome, in.ErrorSummary, dbNow)
		if sErr != nil {
			return sErr
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyRolloutOutcome(rolloutTransition)
	return nil
}

// SweepExpiredRunningExecutions moves any running execution whose lease has
// expired strictly to 'unknown' (NEVER replaying!), preserving parent
// change_requests.status='executing' and holding uk_cse_active_target_db.
func (r *SQLExecRepository) SweepExpiredRunningExecutions(ctx context.Context) (int, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select id, change_request_id, plan_id, execution_key, target_resource_id, initiated_by_user_id, engine, status, execution_mode, recovery_coords_json,
		       case
		           when coalesce(json_unquote(json_extract(coalesce(control_params_json, json_object()), '$.runnerJob.jobKind')), '') = 'binlogviz_flashback_apply'
		             or exists (
		               select 1 from change_sql_execution_steps s
		               where s.execution_id = change_sql_executions.id
		                 and s.step_kind = 'pg_local_rollback'
		                 and s.status = 'running'
		           ) then 1 else 0 end
		from change_sql_executions
		where (
		    status in ('running', 'awaiting_cutover')
		    or (status = 'paused' and runner_id is not null)
		)
		  and lease_token is not null
		  and lease_expires_at is not null
		  and lease_expires_at <= utc_timestamp(6)
		order by id asc
		limit 32
		for update skip locked
	`)
	if err != nil {
		return 0, err
	}
	type expiredRow struct {
		id, changeID, planID, targetResID, initiatedBy uint64
		execKey, engine, status, execMode              string
		coordsRaw                                      []byte
		isRollback                                     int
	}
	var expired []expiredRow
	for rows.Next() {
		var er expiredRow
		if scanErr := rows.Scan(&er.id, &er.changeID, &er.planID, &er.execKey, &er.targetResID, &er.initiatedBy, &er.engine, &er.status, &er.execMode, &er.coordsRaw, &er.isRollback); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		expired = append(expired, er)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Also sweep any expired read-only runner flashback-plan preview leases cleanly to failed.
	_, _ = tx.ExecContext(ctx, `
		update change_sql_executions
		set control_params_json = json_set(control_params_json, '$.runnerJob.status', 'failed', '$.runnerJob.errorSummary', 'runner lease expired during flashback plan preview'),
		    lease_token = null,
		    lease_expires_at = null,
		    version = version + 1,
		    updated_at = utc_timestamp(6)
		where status in ('succeeded','cancelled','failed')
		  and json_unquote(json_extract(coalesce(control_params_json, json_object()), '$.runnerJob.jobKind')) = 'binlogviz_flashback_plan'
		  and json_unquote(json_extract(coalesce(control_params_json, json_object()), '$.runnerJob.status')) = 'running'
		  and lease_expires_at is not null
		  and lease_expires_at <= utc_timestamp(6)
	`)
	if len(expired) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, r.reconcileStaleRolloutFailStops(ctx)
	}

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	const msg = "worker lease expired after dispatch; manual reconciliation required"
	for _, er := range expired {
		coordsArg := buildSweptGhostOrphanCoordsTx(ctx, tx, er.planID, er.execMode, er.coordsRaw)
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set status = 'unknown',
			    lease_token = null,
			    lease_expires_at = null,
			    recovery_coords_json = coalesce(?, recovery_coords_json),
			    error_code = ?,
			    error_summary = ?,
			    version = version + 1,
			    updated_at = utc_timestamp(6)
			where id = ? and (status in ('running', 'awaiting_cutover') or (status = 'paused' and runner_id is not null))
		`, coordsArg, model.SQLExecErrLeaseExpired, msg, er.id); err != nil {
			return 0, err
		}
		if err := markClusterMaintenanceLockUnknownTx(ctx, tx, er.id, er.changeID, er.targetResID, er.execMode, dbNowStr); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = 'unknown', error_code = ?, error_summary = ?, updated_at = utc_timestamp(6)
			where execution_id = ? and status = 'running'
		`, model.SQLExecErrLeaseExpired, msg, er.id); err != nil {
			return 0, err
		}
		resID := er.targetResID
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: er.changeID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: er.id},
			{Field: "execution.key", Operation: model.AuditChangeUpdate, After: er.execKey},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: er.status, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: model.SQLExecErrLeaseExpired},
		}
		if err := insertOperationalAuditTx(ctx, tx, er.initiatedBy, &resID, "change.sql_execution.unknown", changes); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, er := range expired {
		r.notifySweptUnknown(er.engine, er.execMode, er.isRollback != 0)
	}
	// Durably propagate any child fail-stop (including lease-expired unknown rows
	// committed above or left behind by a prior transient error) to open parent
	// rollout runs in separate short transactions so SKIP LOCKED never inverts
	// the rollout->change lock order.
	return len(expired), r.reconcileStaleRolloutFailStops(ctx)
}

// reconcileStaleRolloutFailStops durably heals any open rollout run whose child
// execution already settled into a fail-stop state (failed/unknown/cancelled/rolled_back)
// in case a prior post-commit sweep notification encountered a transient error.
func (r *SQLExecRepository) reconcileStaleRolloutFailStops(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `
		select distinct r.id, ex.status, coalesce(ex.error_summary, '')
		from sql_rollout_runs r
		join sql_rollout_run_targets t on t.rollout_run_id = r.id
		join change_sql_executions ex on ex.change_request_id = t.change_request_id
		where r.status in ('draft', 'in_progress', 'paused')
		  and ex.status in ('failed', 'unknown', 'cancelled', 'rolled_back')
		order by r.id asc
		limit 32
	`)
	if err != nil {
		return err
	}
	type staleItem struct {
		runID  uint64
		status string
		reason string
	}
	var items []staleItem
	seen := make(map[uint64]struct{})
	for rows.Next() {
		var it staleItem
		if scanErr := rows.Scan(&it.runID, &it.status, &it.reason); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if _, dup := seen[it.runID]; dup {
			continue
		}
		seen[it.runID] = struct{}{}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var firstErr error
	for _, it := range items {
		tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var runStatus string
		if err := tx.QueryRowContext(ctx, `select status from sql_rollout_runs where id = ? for update`, it.runID).Scan(&runStatus); err != nil {
			_ = tx.Rollback()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if runStatus != model.SQLRolloutStatusDraft && runStatus != model.SQLRolloutStatusInProgress && runStatus != model.SQLRolloutStatusPaused {
			_ = tx.Rollback()
			continue
		}
		var childStatus, childReason string
		if err := tx.QueryRowContext(ctx, `
			select ex.status, coalesce(ex.error_summary, '')
			from sql_rollout_run_targets t
			join change_sql_executions ex on ex.change_request_id = t.change_request_id
			where t.rollout_run_id = ?
			  and ex.status in ('failed', 'unknown', 'cancelled', 'rolled_back')
			order by t.stage_ordinal asc, t.target_ordinal asc
			limit 1
		`, it.runID).Scan(&childStatus, &childReason); err != nil {
			_ = tx.Rollback()
			if !errors.Is(err, sql.ErrNoRows) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		dbNow, err := queryDBUTCNowTx(ctx, tx)
		if err != nil {
			_ = tx.Rollback()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		rolloutTransition, err := syncParentRolloutAfterChildOutcomeTx(ctx, tx, it.runID, childStatus, childReason, dbNow)
		if err != nil {
			_ = tx.Rollback()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := tx.Commit(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		r.notifyRolloutOutcome(rolloutTransition)
	}
	return firstErr
}

func loadSQLExecSteps(ctx context.Context, q sqlQuerier, execID uint64) ([]model.ChangeSQLExecutionStep, error) {
	rows, err := q.QueryContext(ctx, `
		select id, execution_id, step_ordinal, attempt_number, step_kind, status,
		       rows_matched, rows_affected, telemetry_json, error_code, error_summary,
		       started_at, finished_at, created_at, updated_at
		from change_sql_execution_steps
		where execution_id = ?
		order by step_ordinal asc, attempt_number asc
	`, execID)
	if err != nil {
		return nil, fmt.Errorf("load sql execution steps: %w", err)
	}
	defer rows.Close()

	steps := make([]model.ChangeSQLExecutionStep, 0)
	for rows.Next() {
		var (
			st        model.ChangeSQLExecutionStep
			telRaw    []byte
			errCode   sql.NullString
			errSum    sql.NullString
			startedAt sql.NullTime
			finAt     sql.NullTime
		)
		if err := rows.Scan(
			&st.ID, &st.ExecutionID, &st.StepOrdinal, &st.AttemptNumber, &st.StepKind, &st.Status,
			&st.RowsMatched, &st.RowsAffected, &telRaw, &errCode, &errSum,
			&startedAt, &finAt, &st.CreatedAt, &st.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if len(telRaw) > 0 && string(telRaw) != "null" {
			var m map[string]any
			if json.Unmarshal(telRaw, &m) == nil {
				st.Telemetry = m
			}
		}
		st.ErrorCode = nullStringToPtr(errCode)
		st.ErrorSummary = nullStringToPtr(errSum)
		st.StartedAt = nullTimeToPtr(startedAt)
		st.FinishedAt = nullTimeToPtr(finAt)
		st.CreatedAt = st.CreatedAt.UTC()
		st.UpdatedAt = st.UpdatedAt.UTC()
		steps = append(steps, st)
	}
	return steps, rows.Err()
}

func scanSQLExec(s alertRowScanner) (model.ChangeSQLExecution, error) {
	var (
		e            model.ChangeSQLExecution
		workerID     sql.NullString
		runnerID     sql.Null[uint64]
		extRef       sql.NullString
		coordsRaw    []byte
		throttleRaw  []byte
		reconciledBy sql.Null[uint64]
		reconciledAt sql.NullTime
		recNote      sql.NullString
		errCode      sql.NullString
		errSum       sql.NullString
		startedAt    sql.NullTime
		finishedAt   sql.NullTime
	)
	if err := s.Scan(
		&e.ID, &e.ExecutionKey, &e.ChangeRequestID, &e.PlanID, &e.PrecheckID,
		&e.TargetResourceID, &e.CanonicalDBKey, &e.Status,
		&e.ExecCredentialID, &e.ExecCredentialPolicyVersion, &e.Engine, &e.ExecutionMode,
		&e.InitiatedByUserID, &workerID, &runnerID, &e.AttemptEpoch, &e.ProgressPercent,
		&e.RowsMatched, &e.RowsAffected, &e.CurrentBatch, &extRef,
		&coordsRaw, &throttleRaw, &e.ControlSignal, &e.SignalSeq, &e.AckedSignalSeq,
		&reconciledBy, &reconciledAt, &recNote,
		&errCode, &errSum, &startedAt, &finishedAt,
		&e.Version, &e.CreatedAt, &e.UpdatedAt,
	); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	populateSQLExec(&e, workerID, runnerID, extRef, coordsRaw, throttleRaw, reconciledBy, reconciledAt, recNote, errCode, errSum, startedAt, finishedAt)
	return e, nil
}

func scanSQLExecWithTiers(s alertRowScanner) (model.ChangeSQLExecution, *string, string, error) {
	var (
		e            model.ChangeSQLExecution
		workerID     sql.NullString
		runnerID     sql.Null[uint64]
		extRef       sql.NullString
		coordsRaw    []byte
		throttleRaw  []byte
		reconciledBy sql.Null[uint64]
		reconciledAt sql.NullTime
		recNote      sql.NullString
		errCode      sql.NullString
		errSum       sql.NullString
		startedAt    sql.NullTime
		finishedAt   sql.NullTime
		parentTier   sql.NullString
		targetTier   string
	)
	if err := s.Scan(
		&e.ID, &e.ExecutionKey, &e.ChangeRequestID, &e.PlanID, &e.PrecheckID,
		&e.TargetResourceID, &e.CanonicalDBKey, &e.Status,
		&e.ExecCredentialID, &e.ExecCredentialPolicyVersion, &e.Engine, &e.ExecutionMode,
		&e.InitiatedByUserID, &workerID, &runnerID, &e.AttemptEpoch, &e.ProgressPercent,
		&e.RowsMatched, &e.RowsAffected, &e.CurrentBatch, &extRef,
		&coordsRaw, &throttleRaw, &e.ControlSignal, &e.SignalSeq, &e.AckedSignalSeq,
		&reconciledBy, &reconciledAt, &recNote,
		&errCode, &errSum, &startedAt, &finishedAt,
		&e.Version, &e.CreatedAt, &e.UpdatedAt,
		&parentTier, &targetTier,
	); err != nil {
		return model.ChangeSQLExecution{}, nil, "", err
	}
	populateSQLExec(&e, workerID, runnerID, extRef, coordsRaw, throttleRaw, reconciledBy, reconciledAt, recNote, errCode, errSum, startedAt, finishedAt)
	return e, nullStringToPtr(parentTier), targetTier, nil
}

func populateSQLExec(
	e *model.ChangeSQLExecution,
	workerID sql.NullString,
	runnerID sql.Null[uint64],
	extRef sql.NullString,
	coordsRaw, throttleRaw []byte,
	reconciledBy sql.Null[uint64],
	reconciledAt sql.NullTime,
	recNote, errCode, errSum sql.NullString,
	startedAt, finishedAt sql.NullTime,
) {
	e.WorkerID = nullStringToPtr(workerID)
	e.RunnerID = nullUint64ToPtr(runnerID)
	e.ExternalJobRef = nullStringToPtr(extRef)
	if len(coordsRaw) > 0 && string(coordsRaw) != "null" {
		var rc model.SQLExecRecoveryCoords
		if json.Unmarshal(coordsRaw, &rc) == nil {
			e.RecoveryCoords = &rc
		}
	}
	if len(throttleRaw) > 0 && string(throttleRaw) != "null" {
		var ts model.SQLExecThrottleState
		if json.Unmarshal(throttleRaw, &ts) == nil {
			e.ThrottleState = &ts
		}
	}
	e.ReconciledByUserID = nullUint64ToPtr(reconciledBy)
	e.ReconciledAt = nullTimeToPtr(reconciledAt)
	e.ReconciliationNote = nullStringToPtr(recNote)
	e.ErrorCode = nullStringToPtr(errCode)
	e.ErrorSummary = nullStringToPtr(errSum)
	e.StartedAt = nullTimeToPtr(startedAt)
	e.FinishedAt = nullTimeToPtr(finishedAt)
	e.CreatedAt = e.CreatedAt.UTC()
	e.UpdatedAt = e.UpdatedAt.UTC()
	e.Steps = []model.ChangeSQLExecutionStep{}
}

// populateSQLExecRunnerToolVersion resolves the assigned runner's live tool
// version (pgRepackVersion for pg_repack, ghOstVersion for mysql_ghost, or
// binlogvizVersion for flashback) from db_ddl_runners.tool_versions_json with
// a fallback to step telemetry so non-admin operators see the real live runner
// tool version in the Execution Console without requiring admin runner list access.
func populateSQLExecRunnerToolVersion(ctx context.Context, q sqlQuerier, execItem *model.ChangeSQLExecution) {
	if execItem == nil {
		return
	}
	if execItem.RunnerID != nil && *execItem.RunnerID > 0 {
		var raw []byte
		if err := q.QueryRowContext(ctx, `select tool_versions_json from db_ddl_runners where id = ?`, *execItem.RunnerID).Scan(&raw); err == nil {
			if ver := resolveRunnerToolVersionForMode(execItem.ExecutionMode, raw); ver != "" {
				execItem.RunnerToolVersion = ver
				return
			}
		}
	}
	for _, st := range execItem.Steps {
		if st.Telemetry == nil {
			continue
		}
		if rawVer, ok := st.Telemetry["runnerToolVersion"].(string); ok && strings.TrimSpace(rawVer) != "" {
			execItem.RunnerToolVersion = strings.TrimSpace(rawVer)
			return
		}
	}
}

func resolveRunnerToolVersionForMode(executionMode string, toolVersionsJSON []byte) string {
	if len(toolVersionsJSON) == 0 || string(toolVersionsJSON) == "null" {
		return ""
	}
	var tv model.DBDDLRunnerToolVersions
	if err := json.Unmarshal(toolVersionsJSON, &tv); err != nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(executionMode)) {
	case model.SQLExecModePGRepack:
		return strings.TrimSpace(tv.PgRepackVersion)
	case model.SQLExecModeMySQLGhost:
		return strings.TrimSpace(tv.GhOstVersion)
	default:
		return strings.TrimSpace(tv.BinlogVizVersion)
	}
}

func classifySQLExecInsertError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	if me.Number == 1062 {
		switch {
		case strings.Contains(me.Message, "uk_cse_active_target_db"),
			strings.Contains(me.Message, "uk_dcml_cluster_lock_key"),
			strings.Contains(me.Message, "uk_dcml_holder_execution"):
			return service.ErrSQLExecTargetBusy
		case strings.Contains(me.Message, "uk_cse_change_request"):
			return service.ErrSQLExecInvalidState
		}
	}
	return nil
}

func generateHex32() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// truncateUTF8Runes caps s to at most maxRunes Unicode code points without ever
// slicing mid-rune (preserving valid utf8mb4 strings for MySQL storage).
func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}
