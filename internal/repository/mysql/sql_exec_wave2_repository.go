package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ControlExecutionWithAudit atomically applies pause, resume, cancel, or
// throttle_update operator control signals on an active or paused execution.
// Resume re-verifies active freezes, credential policy_version, and live CMDB
// endpoint drift before transitioning paused -> queued.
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

	switch req.Action {
	case model.SQLExecSignalPause:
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
		case model.SQLExecStatusRunning:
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
		// Re-verify live CMDB resource + credential policy_version + active freezes before resume!
		liveRes, lErr := queryLiveDBExecResourceInfo(ctx, tx, plan.TargetResourceID, true)
		if lErr != nil {
			return model.ChangeSQLExecution{}, lErr
		}
		if liveRes == nil || liveRes.Archived || liveRes.ResourceType != "database_instance" ||
			liveRes.EnvironmentTier != plan.TargetEnvironmentTier {
			return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
		}
		cred, cErr := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ? for share of c`, plan.ExecCredentialID))
		if cErr != nil {
			if errors.Is(cErr, sql.ErrNoRows) {
				return model.ChangeSQLExecution{}, service.ErrDBExecCredentialNotFound
			}
			return model.ChangeSQLExecution{}, cErr
		}
		if !cred.Enabled ||
			cred.ResourceID != plan.TargetResourceID ||
			cred.PolicyVersion != curExec.ExecCredentialPolicyVersion ||
			!strings.EqualFold(cred.BoundHost, strings.TrimSpace(liveRes.ProfileHost)) ||
			cred.BoundPort != liveRes.ProfilePort ||
			!stringSliceContainsFold(cred.AllowedDatabases, plan.DatabaseName) ||
			!slices.Contains(cred.AllowedModes, plan.ExecutionMode) {
			return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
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

	case model.SQLExecSignalCancel:
		switch curExec.Status {
		case model.SQLExecStatusQueued, model.SQLExecStatusPaused:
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

		case model.SQLExecStatusRunning:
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
		default:
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}

	case model.SQLExecSignalThrottleUpdate:
		if curExec.Status != model.SQLExecStatusQueued && curExec.Status != model.SQLExecStatusRunning && curExec.Status != model.SQLExecStatusPaused {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		if curExec.ExecutionMode != model.SQLExecModeDMLBatched && curExec.ExecutionMode != model.SQLExecModeTiDBNative {
			return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
		}
		params := model.SQLExecControlParams{
			BatchSize: req.BatchSize,
			SleepMs:   req.SleepMs,
			MaxLagMs:  req.MaxLagMs,
		}
		paramsBytes, mErr := json.Marshal(params)
		if mErr != nil {
			return model.ChangeSQLExecution{}, mErr
		}
		var throttleArg any
		if curExec.Status != model.SQLExecStatusRunning {
			ts := model.SQLExecThrottleState{
				BatchSize: plan.Bounds.BatchSize,
				SleepMs:   plan.Bounds.SleepMs,
				MaxLagMs:  plan.Bounds.MaxLagMs,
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

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit control sql execution tx: %w", err)
	}
	return updated, nil
}

// PollExecutionControlAndFreeze checks lease validity, pending operator control
// signals, and any newly active governance_windows freezes between batches.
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

	// Check for newly active change freezes covering either change scope or target CI scope.
	govRepo := NewGovernanceWindowRepository(r.db)
	activeFreezes, fErr := govRepo.ListActiveChangeFreezesAt(ctx, dbNow)
	if fErr == nil && len(activeFreezes) > 0 {
		changeItem, _, cErr := scanChangeRequest(r.db.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, changeID))
		liveRes, lErr := queryLiveDBExecResourceInfo(ctx, r.db, targetResID, false)
		if cErr == nil && liveRes != nil && lErr == nil {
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
	}
	return out, nil
}

// UpdateExecutionProgress writes lease-fenced batch progress, throttle state,
// external job reference, and recovery coordinates while running.
func (r *SQLExecRepository) UpdateExecutionProgress(ctx context.Context, in service.SQLExecProgressInput) error {
	var throttleArg, coordsArg, extRefArg any
	if len(in.ThrottleStateJSON) > 0 {
		throttleArg = string(in.ThrottleStateJSON)
	}
	if len(in.RecoveryCoordsJSON) > 0 {
		coordsArg = string(in.RecoveryCoordsJSON)
	}
	if in.ExternalJobRef != "" {
		extRefArg = in.ExternalJobRef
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
		    throttle_state_json = coalesce(?, throttle_state_json),
		    recovery_coords_json = coalesce(?, recovery_coords_json),
		    updated_at = utc_timestamp(6)
		where id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
	`, in.CurrentBatch, in.RowsMatched, in.RowsAffected, pct, in.AckedSignalSeq,
		extRefArg, throttleArg, coordsArg, in.ExecutionID, in.LeaseToken, in.AttemptEpoch)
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

// GetRollbackContext loads scoped live execution, plan, credential, CMDB
// endpoint, and active freeze facts needed for PostgreSQL local CAS rollback.
func (r *SQLExecRepository) GetRollbackContext(ctx context.Context, changeID uint64) (*service.SQLExecRollbackContext, error) {
	execItem, parentTier, targetTier, err := r.GetExecutionByChangeID(ctx, changeID)
	if err != nil {
		return nil, err
	}
	changeItem, _, err := scanChangeRequest(r.db.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, changeID))
	if err != nil {
		return nil, err
	}
	plan, err := scanSQLExecPlan(r.db.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ?`, execItem.PlanID))
	if err != nil {
		return nil, err
	}
	cred, err := scanDBExecCredRecord(r.db.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ?`, execItem.ExecCredentialID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDBExecCredentialNotFound
		}
		return nil, err
	}
	liveRes, err := queryLiveDBExecResourceInfo(ctx, r.db, execItem.TargetResourceID, false)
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

	return &service.SQLExecRollbackContext{
		Change:                changeItem,
		Execution:             execItem,
		Plan:                  plan,
		Credential:            cred,
		LiveResource:          *liveRes,
		ParentEnvironmentTier: parentTier,
		TargetEnvironmentTier: targetTier,
		BlockingFreezes:       blocking,
	}, nil
}

// FinalizeRollbackWithAudit atomically settles a PostgreSQL target-local CAS
// rollback outcome on change_sql_executions, change_sql_execution_steps,
// change_requests, audit_events, and outbox.
func (r *SQLExecRepository) FinalizeRollbackWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	in service.SQLExecRollbackFinalizeInput,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin finalize rollback tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	curChange, _, err := lockScopedChangeRequestTx(ctx, tx, in.ChangeRequestID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	curExec, err := scanSQLExec(tx.QueryRowContext(ctx, `
		select `+sqlExecSelectCols+`
		from change_sql_executions e
		where e.id = ?
		for update of e
	`, in.ExecutionID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	var maxOrd int
	_ = tx.QueryRowContext(ctx, `select coalesce(max(step_ordinal), 0) from change_sql_execution_steps where execution_id = ?`, curExec.ID).Scan(&maxOrd)
	rbOrd := maxOrd + 1

	telBytes, _ := json.Marshal(in.Telemetry)
	var errCodeArg, errSumArg any
	if in.ErrorCode != "" {
		errCodeArg = in.ErrorCode
	}
	if in.ErrorSummary != "" {
		errSumArg = truncateUTF8Runes(in.ErrorSummary, 500)
	}

	stepStatus := model.SQLExecStepSucceeded
	if in.Outcome == model.SQLExecStatusUnknown {
		stepStatus = model.SQLExecStepUnknown
	} else if in.Outcome != model.SQLExecStatusSucceeded {
		stepStatus = model.SQLExecStepFailed
	}

	if _, err := tx.ExecContext(ctx, `
		insert into change_sql_execution_steps (
			execution_id, step_ordinal, attempt_number, step_kind, status,
			rows_matched, rows_affected, telemetry_json, error_code, error_summary,
			started_at, finished_at, created_at, updated_at
		) values (?, ?, 1, 'pg_local_rollback', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, curExec.ID, rbOrd, stepStatus,
		in.Telemetry.RestoredRows+in.Telemetry.SkippedDriftedRows,
		in.Telemetry.RestoredRows,
		string(telBytes), errCodeArg, errSumArg,
		dbNowStr, dbNowStr, dbNowStr, dbNowStr); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("insert rollback execution step: %w", err)
	}

	targetResID := curExec.TargetResourceID
	switch in.Outcome {
	case model.SQLExecStatusSucceeded:
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set status = 'rolled_back',
			    version = version + 1,
			    updated_at = ?
			where id = ?
		`, dbNowStr, curExec.ID); err != nil {
			return model.ChangeSQLExecution{}, err
		}
		nextChangeVer := curChange.Version + 1
		summary := truncateUTF8Runes(fmt.Sprintf(
			"Rolled back PostgreSQL execution %s (restored=%d, skippedDrifted=%d, failed=%d): %s",
			curExec.ExecutionKey, in.Telemetry.RestoredRows, in.Telemetry.SkippedDriftedRows, in.Telemetry.FailedRows, in.Reason,
		), model.MaxChangeOutcomeSummaryRunes)
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'rolled_back', outcome_summary = ?, version = ?, updated_at = ?
			where id = ?
		`, summary, nextChangeVer, dbNowStr, curChange.ID); err != nil {
			return model.ChangeSQLExecution{}, err
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: curChange.Status, After: model.ChangeStatusRolledBack},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curExec.Status, After: model.SQLExecStatusRolledBack},
			{Field: "rollback.restoredRows", Operation: model.AuditChangeAdd, After: in.Telemetry.RestoredRows},
			{Field: "rollback.skippedDriftedRows", Operation: model.AuditChangeAdd, After: in.Telemetry.SkippedDriftedRows},
			{Field: "rollback.reason", Operation: model.AuditChangeAdd, After: in.Reason},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.rolled_back", changes); err != nil {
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
			Status:           model.ChangeStatusRolledBack,
			RiskLevel:        curChange.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", curChange.ID),
		})
		if pErr != nil {
			return model.ChangeSQLExecution{}, pErr
		}
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:rolled_back:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
			return model.ChangeSQLExecution{}, err
		}

	case model.SQLExecStatusUnknown:
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set status = 'unknown',
			    error_code = ?,
			    error_summary = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?
		`, errCodeArg, errSumArg, dbNowStr, curExec.ID); err != nil {
			if mapped := classifySQLExecInsertError(err); mapped != nil {
				return model.ChangeSQLExecution{}, mapped
			}
			return model.ChangeSQLExecution{}, err
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curExec.Status, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: in.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.unknown", changes); err != nil {
			return model.ChangeSQLExecution{}, err
		}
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

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit finalize rollback tx: %w", err)
	}
	return updated, nil
}
