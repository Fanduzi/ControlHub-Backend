package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ControlExecutionWithAudit atomically applies pause, resume, cancel, or
// throttle_update operator control signals on an active or paused execution.
// Resume re-verifies live scoped target CI, credential policy_version, and
// active freezes identically to admission before transitioning paused -> queued.
func (r *SQLExecRepository) ControlExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionControlRequest,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin control sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Consistent lock order across all SQL execution TXs:
	// sql_rollout_runs FIRST (when cancelling a rollout-linked child),
	// change_requests SECOND, change_sql_executions THIRD.
	var rolloutRunID uint64
	if req.Action == model.SQLExecSignalCancel {
		rolloutRunID, _, _, err = lockParentRolloutForChangeTx(ctx, tx, changeID)
		if err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	curChange, storedHash, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	curExec, err := scanSQLExec(tx.QueryRowContext(ctx, `
		select `+sqlExecSelectCols+`
		from change_sql_executions e
		where e.change_request_id = ?
		for update of e
	`, curChange.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecution{}, service.ErrSQLExecNotFound
		}
		return model.ChangeSQLExecution{}, err
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ?
		for share
	`, curExec.PlanID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if err := service.RequireMFAForProductionTier(ctx, curChange.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	targetTier := plan.TargetEnvironmentTier
	if err := service.RequireMFAForProductionTier(ctx, &targetTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	nextSeq := curExec.SignalSeq + 1
	targetResID := curExec.TargetResourceID
	hasUnackedStop := curExec.SignalSeq > curExec.AckedSignalSeq &&
		(curExec.ControlSignal == model.SQLExecSignalCancel || curExec.ControlSignal == model.SQLExecSignalPause)

	// P1 #7: Load existing control_params_json upfront so runnerJob metadata is
	// always inspected and preserved across control updates.
	var prevParamsRaw []byte
	var existingParams model.SQLExecControlParams
	if err := tx.QueryRowContext(ctx, `select control_params_json from change_sql_executions where id = ?`, curExec.ID).Scan(&prevParamsRaw); err == nil && len(prevParamsRaw) > 0 && string(prevParamsRaw) != "null" {
		_ = json.Unmarshal(prevParamsRaw, &existingParams)
	}
	isRunnerFlashback := existingParams.RunnerJob != nil &&
		(existingParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan || existingParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackApply)
	if (isRunnerFlashback || curExec.ExecutionMode == model.SQLExecModePGRepack) &&
		(req.Action == model.SQLExecSignalPause || req.Action == model.SQLExecSignalResume || req.Action == model.SQLExecSignalThrottleUpdate) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	var rolloutTransition string
	switch req.Action {
	case model.SQLExecSignalPause:
		if curExec.SignalSeq > curExec.AckedSignalSeq && curExec.ControlSignal == model.SQLExecSignalCancel {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		switch curExec.Status {
		case model.SQLExecStatusQueued:
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set status = 'paused',
				    control_signal = 'pause',
				    signal_seq = ?,
				    acked_signal_seq = ?,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, nextSeq, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		case model.SQLExecStatusRunning, model.SQLExecStatusAwaitingCutover:
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set control_signal = 'pause',
				    signal_seq = ?,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		default:
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}

	case model.SQLExecSignalResume:
		if curExec.Status != model.SQLExecStatusPaused {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		if !verifyChangeSpecHash(curChange, storedHash) {
			return model.ChangeSQLExecution{}, service.ErrChangeSpecChanged
		}
		// Reuse admission's exact live scoped target CI + pinned credential checks.
		liveRes, _, vErr := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, curExec.ExecCredentialPolicyVersion, true)
		if vErr != nil {
			return model.ChangeSQLExecution{}, vErr
		}
		if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}

		freezes, fErr := listActiveChangeFreezesForShareTx(ctx, tx)
		if fErr != nil {
			return model.ChangeSQLExecution{}, fErr
		}
		tEnvID := liveRes.EnvironmentID
		tResID := liveRes.ResourceID
		blocking := mergeBlockingFreezes(
			findBlockingChangeFreezes(freezes, curChange.Scope()),
			findBlockingChangeFreezes(freezes, model.ScopeTuple{
				EnvironmentID: &tEnvID,
				OwnerID:       liveRes.OwnerID,
				TeamID:        liveRes.OwningTeamID,
				ResourceID:    &tResID,
			}),
		)
		for _, bw := range blocking {
			if !curChange.FreezeOverride ||
				curChange.FreezeOverrideWindowID == nil ||
				bw.ID != *curChange.FreezeOverrideWindowID ||
				!bw.AllowEmergencyOverride {
				return model.ChangeSQLExecution{}, service.ErrChangeFreezeActive
			}
		}

		// P1 #5: If a pull-mode runner holds a lease on a paused execution, deliver
		// resume in-place ONLY while the lease is still live; refuse expired runner
		// leases with 409 so the sweeper settles them to unknown!
		var leaseTokRaw, leaseExpRaw sql.NullString
		_ = tx.QueryRowContext(ctx, `select lease_token, date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f') from change_sql_executions where id = ?`, curExec.ID).Scan(&leaseTokRaw, &leaseExpRaw)
		activeRunnerLease := false
		if curExec.RunnerID != nil && leaseTokRaw.Valid && leaseTokRaw.String != "" {
			if !leaseExpRaw.Valid {
				return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
			}
			leaseExp, pErr := parseMySQLUTCString(leaseExpRaw.String)
			if pErr != nil || !leaseExp.After(dbNow) {
				return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
			}
			activeRunnerLease = true
		}
		if activeRunnerLease {
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set control_signal = 'resume',
				    signal_seq = ?,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set status = 'queued',
				    control_signal = 'resume',
				    signal_seq = ?,
				    error_code = null,
				    error_summary = null,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		}

	case model.SQLExecSignalCancel:
		liveRunnerCancel := false
		if curExec.Status == model.SQLExecStatusPaused && curExec.RunnerID != nil {
			var leaseTokRaw, leaseExpRaw sql.NullString
			_ = tx.QueryRowContext(ctx, `select lease_token, date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f') from change_sql_executions where id = ?`, curExec.ID).Scan(&leaseTokRaw, &leaseExpRaw)
			if leaseTokRaw.Valid && leaseTokRaw.String != "" {
				// P1 #5: Refuse local cancel on an expired runner-leased paused execution so
				// it cannot silently release uk_cse_active_target_db before reconciliation!
				if !leaseExpRaw.Valid {
					return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
				}
				leaseExp, pErr := parseMySQLUTCString(leaseExpRaw.String)
				if pErr != nil || !leaseExp.After(dbNow) {
					return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
				}
				liveRunnerCancel = true
			}
		}
		switch {
		case liveRunnerCancel || curExec.Status == model.SQLExecStatusRunning || curExec.Status == model.SQLExecStatusAwaitingCutover:
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set control_signal = 'cancel',
				    signal_seq = ?,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		case curExec.Status == model.SQLExecStatusQueued || curExec.Status == model.SQLExecStatusPaused:
			cancelSummary := fmt.Sprintf("Managed SQL execution %s cancelled by operator (%d rows affected prior to cancel)", curExec.ExecutionKey, curExec.RowsAffected)
			if _, err := tx.ExecContext(ctx, `
				update change_sql_executions
				set status = 'cancelled',
				    control_signal = 'cancel',
				    signal_seq = ?,
				    acked_signal_seq = ?,
				    lease_token = null,
				    lease_expires_at = null,
				    error_summary = ?,
				    finished_at = ?,
				    version = version + 1,
				    updated_at = ?
				where id = ?
			`, nextSeq, nextSeq, cancelSummary, dbNowStr, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
			if err := releaseClusterMaintenanceLockTx(ctx, tx, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = 'cancelled', finished_at = ?, updated_at = ?
				where execution_id = ? and status in ('pending','running')
			`, dbNowStr, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
			nextChangeVer := curChange.Version + 1
			if _, err := tx.ExecContext(ctx, `
				update change_requests
				set status = 'failed', outcome_summary = ?, completed_at = ?, version = ?, updated_at = ?
				where id = ?
			`, truncateUTF8Runes(cancelSummary, model.MaxChangeOutcomeSummaryRunes), dbNowStr, nextChangeVer, dbNowStr, curChange.ID); err != nil {
				return model.ChangeSQLExecution{}, err
			}
			actorID := actor.ID
			payloadJSON, pErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
				EventType:        model.WebhookEventChangeCompleted,
				OccurredAt:       dbNow,
				ActorUserID:      &actorID,
				TargetResourceID: &targetResID,
				EntityType:       "change_request",
				EntityID:         curChange.ID,
				EntityKey:        curChange.ChangeKey,
				Title:            curChange.Title,
				Status:           model.ChangeStatusFailed,
				RiskLevel:        curChange.RiskLevel,
				ConsolePath:      fmt.Sprintf("/changes/%d", curChange.ID),
			})
			if pErr != nil {
				return model.ChangeSQLExecution{}, pErr
			}
			if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:completed:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
				return model.ChangeSQLExecution{}, err
			}
			var sErr error
			rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, model.SQLExecStatusCancelled, cancelSummary, dbNow)
			if sErr != nil {
				return model.ChangeSQLExecution{}, sErr
			}
		default:
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}

	case model.SQLExecSignalThrottleUpdate:
		if curExec.Status != model.SQLExecStatusQueued && curExec.Status != model.SQLExecStatusRunning && curExec.Status != model.SQLExecStatusPaused && curExec.Status != model.SQLExecStatusAwaitingCutover {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		if curExec.ExecutionMode != model.SQLExecModeDMLBatched &&
			curExec.ExecutionMode != model.SQLExecModeTiDBNative &&
			curExec.ExecutionMode != model.SQLExecModeMySQLGhost &&
			curExec.ExecutionMode != model.SQLExecModeThrottledArchive {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		// Never overwrite a pending unacknowledged pause or cancel signal!
		if hasUnackedStop {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		// Enforce mode-specific batchSize bounds.
		if req.BatchSize != nil {
			minB := uint32(model.MinSQLExecBatchSize)
			maxB := uint32(model.MaxSQLExecBatchSize)
			if curExec.ExecutionMode == model.SQLExecModeThrottledArchive {
				minB = model.MinArchiveMinBatchSize
				maxB = model.MaxArchiveMaxBatchSize
				if plan.Bounds.ArchiveOptions != nil {
					if plan.Bounds.ArchiveOptions.MinBatchSize >= model.MinArchiveMinBatchSize {
						minB = plan.Bounds.ArchiveOptions.MinBatchSize
					}
					if plan.Bounds.ArchiveOptions.MaxBatchSize >= minB {
						maxB = plan.Bounds.ArchiveOptions.MaxBatchSize
					}
				}
			}
			if *req.BatchSize < minB || *req.BatchSize > maxB {
				return model.ChangeSQLExecution{}, fmt.Errorf("%w: batchSize must be between %d and %d", service.ErrValidationFailed, minB, maxB)
			}
		}
		// Preserve runtime invariant: lagCheckMode=required forbids maxLagMs=0!
		if plan.Bounds.LagCheckMode == model.SQLExecLagCheckRequired && req.MaxLagMs != nil && *req.MaxLagMs == 0 {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: maxLagMs must be positive when plan lagCheckMode is required", service.ErrValidationFailed)
		}

		// P1 #7: Preserve BOTH existing internal Vault-sealed opaqueCursor AND runnerJob.
		params := model.SQLExecControlParams{
			BatchSize:    req.BatchSize,
			SleepMs:      req.SleepMs,
			MaxLagMs:     req.MaxLagMs,
			OpaqueCursor: existingParams.OpaqueCursor,
			RunnerJob:    existingParams.RunnerJob,
		}
		paramsBytes, mErr := json.Marshal(params)
		if mErr != nil {
			return model.ChangeSQLExecution{}, mErr
		}

		var throttleArg any
		if curExec.Status != model.SQLExecStatusRunning {
			ts := model.SQLExecThrottleState{
				BatchNo:       curExec.CurrentBatch,
				RowsProcessed: curExec.RowsAffected,
				BatchSize:     plan.Bounds.BatchSize,
				SleepMs:       plan.Bounds.SleepMs,
				MaxLagMs:      plan.Bounds.MaxLagMs,
			}
			if curExec.ThrottleState != nil {
				ts = *curExec.ThrottleState
			}
			if req.BatchSize != nil {
				ts.BatchSize = *req.BatchSize
			}
			if req.SleepMs != nil {
				ts.SleepMs = *req.SleepMs
			}
			if req.MaxLagMs != nil {
				ts.MaxLagMs = *req.MaxLagMs
			}
			if b, err := json.Marshal(ts); err == nil {
				throttleArg = string(b)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set control_signal = 'throttle_update',
			    control_params_json = ?,
			    throttle_state_json = coalesce(?, throttle_state_json),
			    signal_seq = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?
		`, string(paramsBytes), throttleArg, nextSeq, dbNowStr, curExec.ID); err != nil {
			return model.ChangeSQLExecution{}, err
		}

	default:
		return model.ChangeSQLExecution{}, service.ErrValidationFailed
	}

	auditChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "execution.key", Operation: model.AuditChangeUpdate, After: curExec.ExecutionKey},
		{Field: "execution.controlSignal", Operation: model.AuditChangeUpdate, Before: curExec.ControlSignal, After: req.Action},
		{Field: "execution.signalSeq", Operation: model.AuditChangeUpdate, Before: curExec.SignalSeq, After: nextSeq},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.control", auditChanges); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	updated, err := scanSQLExec(tx.QueryRowContext(ctx, `select `+sqlExecSelectCols+` from change_sql_executions e where e.id = ?`, curExec.ID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	steps, err := loadSQLExecSteps(ctx, tx, curExec.ID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	updated.Steps = steps
	populateSQLExecRunnerToolVersion(ctx, tx, &updated)

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit control sql execution tx: %w", err)
	}
	r.notifyRolloutOutcome(rolloutTransition)
	return updated, nil
}

// PollExecutionControlAndFreeze checks lease validity, pending operator control
// signals, and any newly active governance_windows freezes between batches.
// Fails closed on ANY control-plane read error (never returning FreezeActive=false
// when governance_windows, change, or target resource queries fail).
func (r *SQLExecRepository) PollExecutionControlAndFreeze(
	ctx context.Context,
	execID uint64,
	leaseToken string,
	attemptEpoch uint64,
) (service.SQLExecControlPollResult, error) {
	var (
		status      string
		curLease    sql.NullString
		curEpoch    uint64
		leaseExpRaw sql.NullString
		sigSeq      uint64
		sig         string
		paramsRaw   []byte
		changeID    uint64
		targetResID uint64
		dbNowRaw    string
	)
	if err := r.db.QueryRowContext(ctx, `
		select status, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       signal_seq, control_signal, control_params_json,
		       change_request_id, target_resource_id,
		       date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_executions
		where id = ?
	`, execID).Scan(&status, &curLease, &curEpoch, &leaseExpRaw, &sigSeq, &sig, &paramsRaw, &changeID, &targetResID, &dbNowRaw); err != nil {
		return service.SQLExecControlPollResult{}, err
	}

	out := service.SQLExecControlPollResult{
		SignalSeq:     sigSeq,
		ControlSignal: sig,
	}
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		var p model.SQLExecControlParams
		if json.Unmarshal(paramsRaw, &p) == nil {
			out.Params = &p
		}
	}

	dbNow, err := parseMySQLUTCString(dbNowRaw)
	if err != nil {
		return out, err
	}
	if status != model.SQLExecStatusRunning || !curLease.Valid || curLease.String != leaseToken || curEpoch != attemptEpoch || !leaseExpRaw.Valid {
		out.LeaseLost = true
		return out, nil
	}
	leaseExp, err := parseMySQLUTCString(leaseExpRaw.String)
	if err != nil || !leaseExp.After(dbNow) {
		out.LeaseLost = true
		return out, nil
	}

	// Fail closed on governance_windows, change_requests, or target resource read errors.
	govRepo := NewGovernanceWindowRepository(r.db)
	activeFreezes, fErr := govRepo.ListActiveChangeFreezesAt(ctx, dbNow)
	if fErr != nil {
		return out, fmt.Errorf("poll active change freezes: %w", fErr)
	}
	if len(activeFreezes) > 0 {
		changeItem, _, cErr := scanChangeRequest(r.db.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, changeID))
		if cErr != nil {
			return out, fmt.Errorf("poll change scope for freeze check: %w", cErr)
		}
		liveRes, lErr := queryLiveDBExecResourceInfo(ctx, r.db, targetResID, false)
		if lErr != nil {
			return out, fmt.Errorf("poll target resource for freeze check: %w", lErr)
		}
		if liveRes == nil {
			return out, service.ErrResourceNotFound
		}
		tEnvID := liveRes.EnvironmentID
		tResID := liveRes.ResourceID
		blocking := mergeBlockingFreezes(
			findBlockingChangeFreezes(activeFreezes, changeItem.Scope()),
			findBlockingChangeFreezes(activeFreezes, model.ScopeTuple{
				EnvironmentID: &tEnvID,
				OwnerID:       liveRes.OwnerID,
				TeamID:        liveRes.OwningTeamID,
				ResourceID:    &tResID,
			}),
		)
		for _, bw := range blocking {
			if !changeItem.FreezeOverride ||
				changeItem.FreezeOverrideWindowID == nil ||
				bw.ID != *changeItem.FreezeOverrideWindowID ||
				!bw.AllowEmergencyOverride {
				out.FreezeActive = true
				break
			}
		}
	}
	return out, nil
}

// UpdateExecutionProgress writes lease-fenced batch progress, sanitized throttle
// telemetry, internal Vault-sealed cursor, external job ref, and recovery coords.
func (r *SQLExecRepository) UpdateExecutionProgress(ctx context.Context, in service.SQLExecProgressInput) error {
	var throttleArg, coordsArg, extRefArg, cursorArg any
	if len(in.ThrottleStateJSON) > 0 {
		throttleArg = string(in.ThrottleStateJSON)
	}
	if len(in.RecoveryCoordsJSON) > 0 {
		coordsArg = string(in.RecoveryCoordsJSON)
	}
	if in.ExternalJobRef != "" {
		extRefArg = in.ExternalJobRef
	}
	if in.OpaqueCursor != "" {
		cursorArg = in.OpaqueCursor
	}
	pct := in.ProgressPercent
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	_, err := r.db.ExecContext(ctx, `
		update change_sql_executions
		set current_batch = greatest(current_batch, ?),
		    rows_matched = greatest(rows_matched, ?),
		    rows_affected = greatest(rows_affected, ?),
		    progress_percent = greatest(progress_percent, ?),
		    acked_signal_seq = greatest(acked_signal_seq, ?),
		    external_job_ref = coalesce(?, external_job_ref),
		    control_params_json = case when ? is not null then json_set(coalesce(control_params_json, json_object()), '$.opaqueCursor', ?) else control_params_json end,
		    throttle_state_json = coalesce(?, throttle_state_json),
		    recovery_coords_json = coalesce(?, recovery_coords_json),
		    updated_at = utc_timestamp(6)
		where id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
	`, in.CurrentBatch, in.RowsMatched, in.RowsAffected, pct, in.AckedSignalSeq,
		extRefArg, cursorArg, cursorArg, throttleArg, coordsArg, in.ExecutionID, in.LeaseToken, in.AttemptEpoch)
	return err
}

// UpdateStepStatus updates one step ordinal row during multi-step execution.
func (r *SQLExecRepository) UpdateStepStatus(ctx context.Context, in service.SQLExecStepUpdateInput) error {
	var telArg, codeArg, sumArg any
	if len(in.TelemetryJSON) > 0 {
		telArg = string(in.TelemetryJSON)
	}
	if in.ErrorCode != "" {
		codeArg = in.ErrorCode
	}
	if in.ErrorSummary != "" {
		sumArg = truncateUTF8Runes(in.ErrorSummary, 500)
	}
	isTerminal := in.Status == model.SQLExecStepSucceeded ||
		in.Status == model.SQLExecStepFailed ||
		in.Status == model.SQLExecStepCancelled ||
		in.Status == model.SQLExecStepSkipped
	if isTerminal {
		_, err := r.db.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = ?,
			    rows_matched = greatest(rows_matched, ?),
			    rows_affected = greatest(rows_affected, ?),
			    telemetry_json = coalesce(?, telemetry_json),
			    error_code = ?,
			    error_summary = ?,
			    started_at = coalesce(started_at, utc_timestamp(6)),
			    finished_at = coalesce(finished_at, utc_timestamp(6)),
			    updated_at = utc_timestamp(6)
			where execution_id = ? and step_ordinal = ? and attempt_number = 1
		`, in.Status, in.RowsMatched, in.RowsAffected, telArg, codeArg, sumArg, in.ExecutionID, in.StepOrdinal)
		return err
	}
	_, err := r.db.ExecContext(ctx, `
		update change_sql_execution_steps
		set status = ?,
		    rows_matched = greatest(rows_matched, ?),
		    rows_affected = greatest(rows_affected, ?),
		    telemetry_json = coalesce(?, telemetry_json),
		    error_code = ?,
		    error_summary = ?,
		    started_at = coalesce(started_at, utc_timestamp(6)),
		    updated_at = utc_timestamp(6)
		where execution_id = ? and step_ordinal = ? and attempt_number = 1
	`, in.Status, in.RowsMatched, in.RowsAffected, telArg, codeArg, sumArg, in.ExecutionID, in.StepOrdinal)
	return err
}
