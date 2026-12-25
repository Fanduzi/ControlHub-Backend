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
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// CompleteRunnerJobWithAudit settles a fenced runner job (mysql_ghost,
// binlogviz_flashback_plan, or binlogviz_flashback_apply) atomically in
// consistent InnoDB lock order (change_requests FIRST, change_sql_executions SECOND).
func (r *DBDDLRunnerRepository) CompleteRunnerJobWithAudit(
	ctx context.Context,
	runnerID, execID uint64,
	req model.DDLRunnerCompleteRequest,
) (model.DDLRunnerCompleteResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, fmt.Errorf("begin runner complete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	var changeID uint64
	if err := tx.QueryRowContext(ctx, `select change_request_id from change_sql_executions where id = ?`, execID).Scan(&changeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecNotFound
		}
		return model.DDLRunnerCompleteResponse{}, err
	}

	// Consistent InnoDB lock order: sql_rollout_runs FIRST (if rollout-linked),
	// change_requests SECOND, change_sql_executions THIRD.
	rolloutRunID, _, _, err := lockParentRolloutForChangeTx(ctx, tx, changeID)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	curChange, _, err := scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for update of c`, changeID))
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}

	var (
		curStatus      string
		curEngine      string
		curExecMode    string
		curStartedRaw  sql.NullString
		curRunnerID    sql.Null[uint64]
		curLease       sql.NullString
		curEpoch       uint64
		curLeaseExpRaw sql.NullString
		initiatedBy    uint64
		targetResID    uint64
		execKey        string
		paramsRaw      []byte
		coordsRaw      []byte
	)
	if err := tx.QueryRowContext(ctx, `
		select status, engine, execution_mode,
		       date_format(started_at, '%Y-%m-%d %H:%i:%s.%f'),
		       runner_id, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       initiated_by_user_id, target_resource_id, execution_key,
		       control_params_json, recovery_coords_json
		from change_sql_executions
		where id = ? and change_request_id = ?
		for update
	`, execID, changeID).Scan(
		&curStatus, &curEngine, &curExecMode, &curStartedRaw,
		&curRunnerID, &curLease, &curEpoch, &curLeaseExpRaw,
		&initiatedBy, &targetResID, &execKey, &paramsRaw, &coordsRaw,
	); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}

	if !curRunnerID.Valid || curRunnerID.V != runnerID ||
		!curLease.Valid || curLease.String != req.LeaseToken ||
		curEpoch != req.AttemptEpoch || !curLeaseExpRaw.Valid {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}
	curLeaseExp, err := parseMySQLUTCString(curLeaseExpRaw.String)
	if err != nil || !curLeaseExp.After(dbNow) {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}

	var ctrlParams model.SQLExecControlParams
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		_ = json.Unmarshal(paramsRaw, &ctrlParams)
	}
	var existingCoords model.SQLExecRecoveryCoords
	hasExistingCoords := false
	if len(coordsRaw) > 0 && string(coordsRaw) != "null" {
		if json.Unmarshal(coordsRaw, &existingCoords) == nil {
			hasExistingCoords = true
		}
	}

	jobKind := model.DDLRunnerJobKindMySQLGhost
	if curExecMode == model.SQLExecModePGRepack {
		jobKind = model.DDLRunnerJobKindPGRepack
	}
	if ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind != "" {
		jobKind = ctrlParams.RunnerJob.JobKind
	}

	runnerDur := time.Duration(-1)
	if curStartedRaw.Valid {
		if st, pErr := parseMySQLUTCString(curStartedRaw.String); pErr == nil {
			if d := dbNow.Sub(st); d >= 0 {
				runnerDur = d
			}
		}
	}

	var resp model.DDLRunnerCompleteResponse
	switch jobKind {
	case model.DDLRunnerJobKindFlashbackPlan:
		resp, err = completeFlashbackPlanTx(ctx, tx, dbNowStr, curChange, execID, execKey, curStatus, initiatedBy, targetResID, runnerID, &ctrlParams, existingCoords, hasExistingCoords, req)
		resp.Duration = -1
	case model.DDLRunnerJobKindFlashbackApply:
		resp, err = completeFlashbackApplyTx(ctx, tx, dbNow, dbNowStr, rolloutRunID, curChange, execID, execKey, curStatus, curExecMode, initiatedBy, targetResID, runnerID, &ctrlParams, req, r.notifyRolloutOutcome)
	default:
		resp, err = completeExternalDDLRunnerTx(ctx, tx, dbNow, dbNowStr, rolloutRunID, curChange, execID, execKey, curStatus, curEngine, curExecMode, initiatedBy, targetResID, runnerID, existingCoords, hasExistingCoords, req, r.notifyRolloutOutcome)
		resp.Duration = runnerDur
	}
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	resp.JobKind = jobKind
	resp.Engine = curEngine
	resp.ExecutionMode = curExecMode
	return resp, nil
}

func completeFlashbackPlanTx(
	ctx context.Context,
	tx *sql.Tx,
	dbNowStr string,
	curChange model.ChangeRequest,
	execID uint64,
	execKey, curStatus string,
	initiatedBy, targetResID, runnerID uint64,
	ctrlParams *model.SQLExecControlParams,
	existingCoords model.SQLExecRecoveryCoords,
	hasExistingCoords bool,
	req model.DDLRunnerCompleteRequest,
) (model.DDLRunnerCompleteResponse, error) {
	stepOrd := 0
	actorID := initiatedBy
	if ctrlParams.RunnerJob != nil {
		stepOrd = ctrlParams.RunnerJob.StepOrdinal
		if ctrlParams.RunnerJob.RequestedByUserID > 0 {
			actorID = ctrlParams.RunnerJob.RequestedByUserID
		}
	}

	var coordsArg any
	var stepStatus string
	var auditEvent string
	var errCodeArg, errSumArg any
	if req.Outcome == model.SQLExecStatusSucceeded && req.FlashbackPlan != nil {
		coords := existingCoords
		if !hasExistingCoords {
			coords = model.SQLExecRecoveryCoords{Engine: model.DBExecEngineMySQL}
		}
		planCopy := *req.FlashbackPlan
		coords.FlashbackPlan = &planCopy
		coords.FlashbackPlanSHA256 = planCopy.PlanSHA256
		if b, mErr := json.Marshal(coords); mErr == nil {
			coordsArg = string(b)
		}
		ctrlParams.RunnerJob.Status = "ready"
		ctrlParams.RunnerJob.ErrorSummary = ""
		stepStatus = model.SQLExecStepSucceeded
		auditEvent = "change.sql_execution.flashback_plan_ready"
	} else {
		ctrlParams.RunnerJob.Status = "failed"
		ctrlParams.RunnerJob.ErrorSummary = truncateUTF8Runes(req.ErrorSummary, 500)
		stepStatus = model.SQLExecStepFailed
		auditEvent = "change.sql_execution.flashback_plan_failed"
		if req.ErrorCode != "" {
			errCodeArg = req.ErrorCode
		}
		if req.ErrorSummary != "" {
			errSumArg = truncateUTF8Runes(req.ErrorSummary, 500)
		}
	}

	paramsBytes, _ := json.Marshal(ctrlParams)
	finRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set control_params_json = ?,
		    recovery_coords_json = coalesce(?, recovery_coords_json),
		    lease_token = null,
		    lease_expires_at = null,
		    version = version + 1,
		    updated_at = ?
		where id = ?
		  and runner_id = ?
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, string(paramsBytes), coordsArg, dbNowStr, execID, runnerID, req.LeaseToken, req.AttemptEpoch)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if n, aErr := finRes.RowsAffected(); aErr != nil || n != 1 {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}

	if stepOrd > 0 {
		var telArg any
		if req.FlashbackPlan != nil {
			if b, mErr := json.Marshal(req.FlashbackPlan); mErr == nil {
				telArg = string(b)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = ?, telemetry_json = coalesce(?, telemetry_json),
			    error_code = ?, error_summary = ?, finished_at = ?, updated_at = ?
			where execution_id = ? and step_ordinal = ? and attempt_number = 1
		`, stepStatus, telArg, errCodeArg, errSumArg, dbNowStr, dbNowStr, execID, stepOrd); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
		{Field: "execution.key", Operation: model.AuditChangeUpdate, After: execKey},
	}
	if req.FlashbackPlan != nil {
		changes = append(changes, model.AuditChange{Field: "flashback.planSha256", Operation: model.AuditChangeAdd, After: req.FlashbackPlan.PlanSHA256})
	}
	if err := insertOperationalAuditTx(ctx, tx, actorID, &targetResID, auditEvent, changes); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: curStatus}, nil
}

func completeFlashbackApplyTx(
	ctx context.Context,
	tx *sql.Tx,
	dbNow time.Time,
	dbNowStr string,
	rolloutRunID uint64,
	curChange model.ChangeRequest,
	execID uint64,
	execKey, curStatus, curExecMode string,
	initiatedBy, targetResID, runnerID uint64,
	ctrlParams *model.SQLExecControlParams,
	req model.DDLRunnerCompleteRequest,
	notifyRollout func(string),
) (model.DDLRunnerCompleteResponse, error) {
	if curStatus != model.SQLExecStatusRunning || ctrlParams.RunnerJob == nil || ctrlParams.RunnerJob.JobKind != model.DDLRunnerJobKindFlashbackApply {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}
	job := ctrlParams.RunnerJob
	stepOrd := job.StepOrdinal
	applyDur := time.Duration(-1)
	if stepOrd > 0 {
		var stepStartRaw sql.NullString
		if sErr := tx.QueryRowContext(ctx, `
			select date_format(started_at, '%Y-%m-%d %H:%i:%s.%f')
			from change_sql_execution_steps
			where execution_id = ? and step_ordinal = ? and attempt_number = 1
		`, execID, stepOrd).Scan(&stepStartRaw); sErr == nil && stepStartRaw.Valid {
			if st, pErr := parseMySQLUTCString(stepStartRaw.String); pErr == nil {
				if d := dbNow.Sub(st); d >= 0 {
					applyDur = d
				}
			}
		}
	}
	actorID := initiatedBy
	if job.RequestedByUserID > 0 {
		actorID = job.RequestedByUserID
	}

	var tel model.SQLExecRollbackTelemetry
	if req.RollbackTelemetry != nil {
		tel = *req.RollbackTelemetry
	}
	if tel.RolledBackAtUTC == "" {
		tel.RolledBackAtUTC = dbNow.UTC().Format(time.RFC3339Nano)
	}
	telBytes, _ := json.Marshal(tel)

	var nextExecStatus, stepStatus string
	var finAtArg, stepFinArg, errCodeArg, errSumArg any
	if req.ErrorCode != "" {
		errCodeArg = req.ErrorCode
	}
	if req.ErrorSummary != "" {
		errSumArg = truncateUTF8Runes(req.ErrorSummary, 1000)
	}

	switch req.Outcome {
	case model.SQLExecStatusRolledBack, model.SQLExecStatusSucceeded:
		// P1 #7: Require verified rollback telemetry matching the pinned flashback plan digest.
		if req.RollbackTelemetry == nil || !req.RollbackTelemetry.Verified ||
			strings.TrimSpace(job.ExpectedFlashbackPlanSHA256) == "" ||
			!strings.EqualFold(strings.TrimSpace(req.RollbackTelemetry.FlashbackPlanSHA256), strings.TrimSpace(job.ExpectedFlashbackPlanSHA256)) {
			return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
		}
		nextExecStatus = model.SQLExecStatusRolledBack
		stepStatus = model.SQLExecStepSucceeded
		finAtArg = dbNowStr
		stepFinArg = dbNowStr
		errCodeArg = nil
		errSumArg = nil
	case model.SQLExecStatusUnknown:
		nextExecStatus = model.SQLExecStatusUnknown
		stepStatus = model.SQLExecStepUnknown
	default:
		stepStatus = model.SQLExecStepFailed
		stepFinArg = dbNowStr
		finAtArg = dbNowStr
		nextExecStatus = model.SQLExecStatusFailed
		if tel.RestoredRows == 0 && (job.PreviousStatus == model.SQLExecStatusSucceeded || job.PreviousStatus == model.SQLExecStatusCancelled || job.PreviousStatus == model.SQLExecStatusFailed) {
			nextExecStatus = job.PreviousStatus
		}
	}

	ctrlParams.RunnerJob = nil
	paramsBytes, _ := json.Marshal(ctrlParams)

	finRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    control_params_json = ?,
		    lease_token = null,
		    lease_expires_at = null,
		    error_code = ?,
		    error_summary = ?,
		    finished_at = coalesce(?, finished_at),
		    version = version + 1,
		    updated_at = ?
		where id = ?
		  and runner_id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, nextExecStatus, string(paramsBytes), errCodeArg, errSumArg, finAtArg, dbNowStr,
		execID, runnerID, req.LeaseToken, req.AttemptEpoch)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if n, aErr := finRes.RowsAffected(); aErr != nil || n != 1 {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}
	if nextExecStatus == model.SQLExecStatusUnknown {
		if err := markClusterMaintenanceLockUnknownTx(ctx, tx, execID, curChange.ID, targetResID, curExecMode, dbNowStr); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
	} else {
		if err := releaseClusterMaintenanceLockTx(ctx, tx, execID); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
	}

	if stepOrd > 0 {
		var stepErrSum any
		if req.ErrorSummary != "" && nextExecStatus != model.SQLExecStatusRolledBack {
			stepErrSum = truncateUTF8Runes(req.ErrorSummary, 500)
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = ?, rows_matched = ?, rows_affected = ?,
			    telemetry_json = ?, error_code = ?, error_summary = ?,
			    finished_at = ?, updated_at = ?
			where execution_id = ? and step_ordinal = ? and attempt_number = 1
		`, stepStatus, tel.RestoredRows+tel.SkippedDriftedRows, tel.RestoredRows,
			string(telBytes), errCodeArg, stepErrSum, stepFinArg, dbNowStr, execID, stepOrd); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
	}

	switch nextExecStatus {
	case model.SQLExecStatusRolledBack:
		nextChangeVer := curChange.Version + 1
		summary := truncateUTF8Runes(fmt.Sprintf(
			"Rolled back MySQL execution %s via binlogviz flashback (restored=%d, skippedDrifted=%d, verified=%t): %s",
			execKey, tel.RestoredRows, tel.SkippedDriftedRows, tel.Verified, job.Reason,
		), model.MaxChangeOutcomeSummaryRunes)
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'rolled_back', outcome_summary = ?, version = ?, updated_at = ?
			where id = ?
		`, summary, nextChangeVer, dbNowStr, curChange.ID); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: curChange.Status, After: model.ChangeStatusRolledBack},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusRolledBack},
			{Field: "rollback.restoredRows", Operation: model.AuditChangeAdd, After: tel.RestoredRows},
			{Field: "rollback.skippedDriftedRows", Operation: model.AuditChangeAdd, After: tel.SkippedDriftedRows},
			{Field: "rollback.verified", Operation: model.AuditChangeAdd, After: tel.Verified},
		}
		if err := insertOperationalAuditTx(ctx, tx, actorID, &targetResID, "change.sql_execution.rolled_back", changes); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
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
			return model.DDLRunnerCompleteResponse{}, pErr
		}
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:rolled_back:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}

	case model.SQLExecStatusUnknown:
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: req.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, actorID, &targetResID, "change.sql_execution.unknown", changes); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}

	default:
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: nextExecStatus},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: req.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, actorID, &targetResID, "change.sql_execution.rollback_failed", changes); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
	}

	var rolloutTransition string
	if nextExecStatus == model.SQLExecStatusRolledBack || nextExecStatus == model.SQLExecStatusFailed || nextExecStatus == model.SQLExecStatusUnknown {
		var sErr error
		rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, nextExecStatus, req.ErrorSummary, dbNow)
		if sErr != nil {
			return model.DDLRunnerCompleteResponse{}, sErr
		}
	}

	if err := tx.Commit(); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if notifyRollout != nil {
		notifyRollout(rolloutTransition)
	}
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: nextExecStatus, Duration: applyDur}, nil
}

func completeExternalDDLRunnerTx(
	ctx context.Context,
	tx *sql.Tx,
	dbNow time.Time,
	dbNowStr string,
	rolloutRunID uint64,
	curChange model.ChangeRequest,
	execID uint64,
	execKey, curStatus, curEngine, curExecMode string,
	initiatedBy, targetResID, runnerID uint64,
	existingCoords model.SQLExecRecoveryCoords,
	hasExistingCoords bool,
	req model.DDLRunnerCompleteRequest,
	notifyRollout func(string),
) (model.DDLRunnerCompleteResponse, error) {
	if curStatus != model.SQLExecStatusRunning && curStatus != model.SQLExecStatusAwaitingCutover && curStatus != model.SQLExecStatusPaused {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}

	outcome := req.Outcome
	if outcome == model.SQLExecStatusRolledBack {
		// P1 #7: rolled_back is strictly forbidden for non-flashback runner DDL/reorg runs.
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}
	if curExecMode == "" {
		curExecMode = model.SQLExecModeMySQLGhost
	}
	if curEngine == "" {
		if curExecMode == model.SQLExecModePGRepack {
			curEngine = model.DBExecEnginePostgreSQL
		} else {
			curEngine = model.DBExecEngineMySQL
		}
	}

	var coordsArg, throttleArg, extRefArg, errCodeArg, errSumArg, finAtArg any
	if req.RecoveryCoords != nil || req.OrphanGuidance != nil {
		coords := existingCoords
		if !hasExistingCoords {
			coords = model.SQLExecRecoveryCoords{Engine: curEngine}
		}
		if req.RecoveryCoords != nil {
			if req.RecoveryCoords.ServerFlavor != "" {
				coords.ServerFlavor = req.RecoveryCoords.ServerFlavor
			}
			if req.RecoveryCoords.MySQLGTID != "" {
				coords.MySQLGTID = req.RecoveryCoords.MySQLGTID
			}
			if req.RecoveryCoords.BinlogFile != "" {
				coords.BinlogFile = req.RecoveryCoords.BinlogFile
				coords.BinlogPos = req.RecoveryCoords.BinlogPos
			}
			if req.RecoveryCoords.PrePGWALLSN != "" {
				coords.PrePGWALLSN = req.RecoveryCoords.PrePGWALLSN
			}
			if req.RecoveryCoords.PGWALLSN != "" {
				coords.PGWALLSN = req.RecoveryCoords.PGWALLSN
			}
			if req.RecoveryCoords.CapturedAtUTC != "" {
				coords.CapturedAtUTC = req.RecoveryCoords.CapturedAtUTC
			}
		}
		if req.OrphanGuidance != nil {
			g := *req.OrphanGuidance
			coords.OrphanGuidance = &g
		}
		if b, mErr := json.Marshal(coords); mErr == nil {
			coordsArg = string(b)
		}
	}
	if req.ThrottleState != nil {
		if b, mErr := json.Marshal(req.ThrottleState); mErr == nil {
			throttleArg = string(b)
		}
	}
	if req.ExternalJobRef != "" {
		extRefArg = req.ExternalJobRef
	}
	if req.ErrorCode != "" {
		errCodeArg = req.ErrorCode
	}
	if req.ErrorSummary != "" {
		errSumArg = truncateUTF8Runes(req.ErrorSummary, 1000)
	}
	if outcome == model.SQLExecStatusSucceeded || outcome == model.SQLExecStatusFailed || outcome == model.SQLExecStatusCancelled {
		finAtArg = dbNowStr
	}

	finRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    progress_percent = case when ? = 'succeeded' then 100.00 else progress_percent end,
		    rows_matched = greatest(rows_matched, ?),
		    rows_affected = greatest(rows_affected, ?),
		    acked_signal_seq = greatest(acked_signal_seq, ?),
		    external_job_ref = coalesce(?, external_job_ref),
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
		  and runner_id = ?
		  and status in ('running','awaiting_cutover','paused')
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, outcome, outcome, req.RowsMatched, req.RowsAffected, req.AckedSignalSeq,
		extRefArg, coordsArg, throttleArg, errCodeArg, errSumArg, finAtArg, dbNowStr,
		execID, runnerID, req.LeaseToken, req.AttemptEpoch)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if n, aErr := finRes.RowsAffected(); aErr != nil || n != 1 {
		return model.DDLRunnerCompleteResponse{}, service.ErrSQLExecInvalidState
	}

	var stepErrSum any
	if req.ErrorSummary != "" {
		stepErrSum = truncateUTF8Runes(req.ErrorSummary, 500)
	}
	telMap := map[string]any{"runnerId": runnerID, "executionMode": curExecMode}
	var runnerToolsRaw []byte
	if err := tx.QueryRowContext(ctx, `select tool_versions_json from db_ddl_runners where id = ?`, runnerID).Scan(&runnerToolsRaw); err == nil {
		if ver := resolveRunnerToolVersionForMode(curExecMode, runnerToolsRaw); ver != "" {
			telMap["runnerToolVersion"] = ver
		}
	}
	if req.OrphanGuidance != nil {
		telMap["orphanGuidance"] = req.OrphanGuidance
	}
	telBytes, _ := json.Marshal(telMap)
	if _, err := tx.ExecContext(ctx, `
		update change_sql_execution_steps
		set status = ?, rows_matched = greatest(rows_matched, ?), rows_affected = greatest(rows_affected, ?),
		    telemetry_json = ?, error_code = ?, error_summary = ?, finished_at = ?, updated_at = ?
		where execution_id = ? and step_ordinal = 1 and attempt_number = 1
	`, outcome, req.RowsMatched, req.RowsAffected, string(telBytes), errCodeArg, stepErrSum, finAtArg, dbNowStr, execID); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}

	if outcome == model.SQLExecStatusUnknown {
		if err := markClusterMaintenanceLockUnknownTx(ctx, tx, execID, curChange.ID, targetResID, curExecMode, dbNowStr); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
			{Field: "execution.key", Operation: model.AuditChangeUpdate, After: execKey},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: req.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, initiatedBy, &targetResID, "change.sql_execution.unknown", changes); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
		rolloutTransition, err := syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, model.SQLExecStatusUnknown, req.ErrorSummary, dbNow)
		if err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
		if err := tx.Commit(); err != nil {
			return model.DDLRunnerCompleteResponse{}, err
		}
		if notifyRollout != nil {
			notifyRollout(rolloutTransition)
		}
		return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: model.SQLExecStatusUnknown}, nil
	}

	if err := releaseClusterMaintenanceLockTx(ctx, tx, execID); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	parentOutcome := model.ChangeStatusCompleted
	toolLabel := "gh-ost online DDL"
	toolShort := "gh-ost"
	if curExecMode == model.SQLExecModePGRepack {
		toolLabel = "pg_repack online reorganization"
		toolShort = "pg_repack"
	}
	outcomeSummary := fmt.Sprintf("Managed %s execution %s succeeded", toolLabel, execKey)
	if outcome == model.SQLExecStatusFailed {
		parentOutcome = model.ChangeStatusFailed
		outcomeSummary = truncateUTF8Runes(fmt.Sprintf("Managed %s execution %s failed (%s): %s", toolShort, execKey, req.ErrorCode, req.ErrorSummary), model.MaxChangeOutcomeSummaryRunes)
	} else if outcome == model.SQLExecStatusCancelled {
		parentOutcome = model.ChangeStatusFailed
		outcomeSummary = truncateUTF8Runes(fmt.Sprintf("Managed %s execution %s cancelled: %s", toolShort, execKey, req.ErrorSummary), model.MaxChangeOutcomeSummaryRunes)
	}
	nextChangeVer := curChange.Version + 1
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = ?, outcome_summary = ?, completed_at = ?, version = ?, updated_at = ?
		where id = ?
	`, parentOutcome, outcomeSummary, dbNowStr, nextChangeVer, dbNowStr, curChange.ID); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: curChange.Status, After: parentOutcome},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: execID},
		{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: outcome},
	}
	if err := insertOperationalAuditTx(ctx, tx, initiatedBy, &targetResID, "change.completed", changes); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	actorID := initiatedBy
	payloadJSON, pErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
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
	if pErr != nil {
		return model.DDLRunnerCompleteResponse{}, pErr
	}
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:completed:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	rolloutTransition, err := syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, outcome, outcomeSummary, dbNow)
	if err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DDLRunnerCompleteResponse{}, err
	}
	if notifyRollout != nil {
		notifyRollout(rolloutTransition)
	}
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: outcome}, nil
}
