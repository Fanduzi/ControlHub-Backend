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

// ApproveCutoverWithAudit atomically verifies live scope, target CI, pinned
// credential, per-window freezes, awaiting_cutover state + active lease, and
// Step-Up proof before setting control_signal='approve_cutover' and incrementing
// signal_seq.
func (r *SQLExecRepository) ApproveCutoverWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin approve cutover tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Consistent InnoDB lock order: change_requests FIRST, change_sql_executions SECOND.
	curChange, storedHash, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if !verifyChangeSpecHash(curChange, storedHash) {
		return model.ChangeSQLExecution{}, service.ErrChangeSpecChanged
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
	if curExec.Status != model.SQLExecStatusAwaitingCutover || curExec.ExecutionMode != model.SQLExecModeMySQLGhost {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	// P1 #4: Reject cut-over if an unacknowledged cancel or pause signal is pending.
	if curExec.SignalSeq > curExec.AckedSignalSeq &&
		(curExec.ControlSignal == model.SQLExecSignalCancel || curExec.ControlSignal == model.SQLExecSignalPause) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	// Verify active non-expired runner lease before authorizing cut-over.
	var leaseExpRaw sql.NullString
	if err := tx.QueryRowContext(ctx, `select date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f') from change_sql_executions where id = ?`, curExec.ID).Scan(&leaseExpRaw); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if !leaseExpRaw.Valid {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	leaseExp, err := parseMySQLUTCString(leaseExpRaw.String)
	if err != nil || !leaseExp.After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, curExec.PlanID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	liveRes, _, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, curExec.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, curChange.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	touchesProd := isProdOrGlobalTier(curChange.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)
	if touchesProd && !hasVerifiedStepUpProof(stepUpProofRef) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecStepUpRequired
	}

	freezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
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
	// P1 #4: Cut-over requires ZERO active freezes (never exempt an earlier admission freeze override).
	if len(blocking) > 0 {
		return model.ChangeSQLExecution{}, service.ErrChangeFreezeActive
	}

	nextSeq := curExec.SignalSeq + 1
	cutRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set control_signal = 'approve_cutover',
		    signal_seq = ?,
		    step_up_proof_ref = ?,
		    version = version + 1,
		    updated_at = ?
		where id = ?
		  and status = 'awaiting_cutover'
		  and lease_token is not null
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, nextSeq, stepUpProofRef, dbNowStr, curExec.ID)
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("approve cutover signal: %w", err)
	}
	if n, aErr := cutRes.RowsAffected(); aErr != nil || n != 1 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	targetResID := curExec.TargetResourceID
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "execution.key", Operation: model.AuditChangeUpdate, After: curExec.ExecutionKey},
		{Field: "execution.controlSignal", Operation: model.AuditChangeUpdate, Before: curExec.ControlSignal, After: model.SQLExecSignalApproveCutover},
		{Field: "execution.signalSeq", Operation: model.AuditChangeUpdate, Before: curExec.SignalSeq, After: nextSeq},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.cutover_approved", changes); err != nil {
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
		return model.ChangeSQLExecution{}, err
	}
	return updated, nil
}

// HasActiveRunnerForTarget checks whether at least one active db_ddl_runners row
// authorizes (resourceID, envID, mode).
func (r *SQLExecRepository) HasActiveRunnerForTarget(ctx context.Context, resourceID, envID uint64, mode string) (bool, error) {
	return hasActiveRunnerForTargetTx(ctx, r.db, resourceID, envID, mode, false)
}

func hasActiveRunnerForTargetTx(ctx context.Context, q sqlQuerier, resourceID, envID uint64, mode string, forShare bool) (bool, error) {
	query := `
		select count(*)
		from db_ddl_runners
		where status = 'active'
		  and (scope_environment_id is null or scope_environment_id = ?)
		  and json_contains(allowed_resource_ids_json, cast(? as json))
		  and json_contains(allowed_modes_json, json_quote(?))
	`
	if forShare {
		query += " for share"
	}
	var count int
	if err := q.QueryRowContext(ctx, query, envID, fmt.Sprintf("%d", resourceID), mode).Scan(&count); err != nil {
		return false, fmt.Errorf("check active ddl runner: %w", err)
	}
	return count > 0, nil
}

// EnqueueFlashbackPlanWithAudit queues a read-only sanitized binlogviz flashback
// --plan (--conflict guard) preview job for an authorized pull-mode DDL runner.
func (r *SQLExecRepository) EnqueueFlashbackPlanWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	curChange, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	curExec, err := scanSQLExec(tx.QueryRowContext(ctx, `
		select `+sqlExecSelectCols+`
		from change_sql_executions e
		where e.change_request_id = ?
		for update of e
	`, curChange.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecutionFlashbackPlanResponse{}, service.ErrSQLExecNotFound
		}
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	switch curExec.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, service.ErrSQLExecInvalidState
	}
	if curExec.Engine != model.DBExecEngineMySQL ||
		(curExec.ExecutionMode != model.SQLExecModeDMLSingleTX && curExec.ExecutionMode != model.SQLExecModeDMLBatched) ||
		!hasVerifiedSessionExactGTIDs(curExec.RecoveryCoords) {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, service.ErrSQLExecRollbackUnavailable
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, curExec.PlanID))
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	liveRes, _, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, curExec.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}

	hasRunner, err := hasActiveRunnerForTargetTx(ctx, tx, liveRes.ResourceID, liveRes.EnvironmentID, model.DDLRunnerModeBinlogVizFlashback, true)
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	if !hasRunner {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, service.ErrSQLExecRollbackUnavailable
	}

	var paramsRaw []byte
	_ = tx.QueryRowContext(ctx, `select control_params_json from change_sql_executions where id = ?`, curExec.ID).Scan(&paramsRaw)
	var ctrlParams model.SQLExecControlParams
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		_ = json.Unmarshal(paramsRaw, &ctrlParams)
	}

	// If a preview job is already queued or running with an active lease, return its status idempotently.
	if ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan {
		if ctrlParams.RunnerJob.Status == "queued" || ctrlParams.RunnerJob.Status == "running" {
			return model.ChangeSQLExecutionFlashbackPlanResponse{
				ExecutionID:  curExec.ID,
				ExecutionKey: curExec.ExecutionKey,
				Status:       ctrlParams.RunnerJob.Status,
			}, nil
		}
	}

	var maxOrd int
	if err := tx.QueryRowContext(ctx, `select coalesce(max(step_ordinal), 0) from change_sql_execution_steps where execution_id = ?`, curExec.ID).Scan(&maxOrd); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	stepOrd := maxOrd + 1

	if _, err := tx.ExecContext(ctx, `
		insert into change_sql_execution_steps (
			execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
		) values (?, ?, 1, 'binlogviz_flashback_plan', 'pending', ?, ?)
	`, curExec.ID, stepOrd, dbNowStr, dbNowStr); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}

	jobID, err := generateHex32()
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	ctrlParams.RunnerJob = &model.SQLExecRunnerJobState{
		JobKind:           model.DDLRunnerJobKindFlashbackPlan,
		JobID:             jobID,
		Status:            "queued",
		StepOrdinal:       stepOrd,
		PreviousStatus:    curExec.Status,
		RequestedByUserID: actor.ID,
		RequestedAtUTC:    dbNow.UTC().Format(time.RFC3339Nano),
	}
	paramsBytes, _ := json.Marshal(ctrlParams)
	if _, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set control_params_json = ?, version = version + 1, updated_at = ?
		where id = ?
	`, string(paramsBytes), dbNowStr, curExec.ID); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}

	targetResID := curExec.TargetResourceID
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "flashback.jobId", Operation: model.AuditChangeAdd, After: jobID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.flashback_plan_requested", changes); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	return model.ChangeSQLExecutionFlashbackPlanResponse{
		ExecutionID:  curExec.ID,
		ExecutionKey: curExec.ExecutionKey,
		Status:       "queued",
	}, nil
}

// BeginMySQLFlashbackRollbackWithAudit atomically verifies pinned flashback plan
// SHA-256, live scope/CI/credential/freezes, Step-Up proof, and active runner,
// transitioning change_sql_executions to lock-holding 'queued' (acquiring
// uk_cse_active_target_db immediately!) for pull-mode runner execution.
func (r *SQLExecRepository) BeginMySQLFlashbackRollbackWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	expectedPlanSHA, reason, stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		res, err := r.beginMySQLFlashbackRollbackWithAuditOnce(ctx, actor, changeID, expectedPlanSHA, reason, stepUpProofRef)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return res, err
	}
	return model.ChangeSQLExecution{}, service.ErrSQLExecTargetBusy
}

func (r *SQLExecRepository) beginMySQLFlashbackRollbackWithAuditOnce(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	expectedPlanSHA, reason, stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Canonical InnoDB lock order: sql_rollout_runs -> change_requests ->
	// resources ORDER BY id ASC FOR UPDATE -> db_cluster_maintenance_locks ->
	// change_sql_executions.
	if _, _, _, err := lockParentRolloutForChangeTx(ctx, tx, changeID); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	curChange, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	var peekTargetResID uint64
	if err := tx.QueryRowContext(ctx, `select target_resource_id from change_sql_executions where change_request_id = ?`, curChange.ID).Scan(&peekTargetResID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecution{}, service.ErrSQLExecNotFound
		}
		return model.ChangeSQLExecution{}, err
	}
	clusterScope, err := resolveAndLockClusterScopeTx(ctx, tx, peekTargetResID)
	if err != nil {
		if errors.Is(err, errClusterScopeChanged) {
			return model.ChangeSQLExecution{}, err
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("resolve cluster maintenance scope for flashback rollback: %w", err)
	}
	if err := checkClusterMaintenanceLockConflictTx(ctx, tx, clusterScope, 0, curChange.ID); err != nil {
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

	switch curExec.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	if curExec.Engine != model.DBExecEngineMySQL ||
		(curExec.ExecutionMode != model.SQLExecModeDMLSingleTX && curExec.ExecutionMode != model.SQLExecModeDMLBatched) ||
		!hasVerifiedSessionExactGTIDs(curExec.RecoveryCoords) ||
		curExec.RecoveryCoords.FlashbackPlan == nil ||
		strings.TrimSpace(curExec.RecoveryCoords.FlashbackPlanSHA256) == "" ||
		curExec.RecoveryCoords.FlashbackPlan.WouldRefuse {
		return model.ChangeSQLExecution{}, service.ErrSQLExecRollbackUnavailable
	}
	if !strings.EqualFold(curExec.RecoveryCoords.FlashbackPlanSHA256, expectedPlanSHA) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, curExec.PlanID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	liveRes, _, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, curExec.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, curChange.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	touchesProd := isProdOrGlobalTier(curChange.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)
	if touchesProd && !hasVerifiedStepUpProof(stepUpProofRef) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecStepUpRequired
	}

	freezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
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
	if len(blocking) > 0 {
		return model.ChangeSQLExecution{}, service.ErrChangeFreezeActive
	}

	hasRunner, err := hasActiveRunnerForTargetTx(ctx, tx, liveRes.ResourceID, liveRes.EnvironmentID, model.DDLRunnerModeBinlogVizFlashback, true)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if !hasRunner {
		return model.ChangeSQLExecution{}, service.ErrSQLExecRollbackUnavailable
	}

	var maxOrd int
	if err := tx.QueryRowContext(ctx, `select coalesce(max(step_ordinal), 0) from change_sql_execution_steps where execution_id = ?`, curExec.ID).Scan(&maxOrd); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	rbOrd := maxOrd + 1

	var paramsRaw []byte
	_ = tx.QueryRowContext(ctx, `select control_params_json from change_sql_executions where id = ?`, curExec.ID).Scan(&paramsRaw)
	var ctrlParams model.SQLExecControlParams
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		_ = json.Unmarshal(paramsRaw, &ctrlParams)
	}
	jobID, err := generateHex32()
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	ctrlParams.RunnerJob = &model.SQLExecRunnerJobState{
		JobKind:                     model.DDLRunnerJobKindFlashbackApply,
		JobID:                       jobID,
		Status:                      "queued",
		StepOrdinal:                 rbOrd,
		PreviousStatus:              curExec.Status,
		ExpectedFlashbackPlanSHA256: expectedPlanSHA,
		Reason:                      reason,
		RequestedByUserID:           actor.ID,
		RequestedAtUTC:              dbNow.UTC().Format(time.RFC3339Nano),
	}
	paramsBytes, _ := json.Marshal(ctrlParams)

	// Transition to 'queued' populates active_lock_key and acquires uk_cse_active_target_db atomically!
	if _, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = 'queued',
		    control_signal = 'none',
		    control_params_json = ?,
		    step_up_proof_ref = ?,
		    error_code = null,
		    error_summary = null,
		    version = version + 1,
		    updated_at = ?
		where id = ? and status in ('succeeded','cancelled','failed')
	`, string(paramsBytes), stepUpProofRef, dbNowStr, curExec.ID); err != nil {
		if mapped := classifySQLExecInsertError(err); mapped != nil {
			return model.ChangeSQLExecution{}, mapped
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("queue mysql flashback rollback: %w", err)
	}
	if err := insertClusterMaintenanceLockTx(ctx, tx, clusterScope, curExec.ID, curChange.ID, curExec.TargetResourceID, curExec.ExecutionMode, dbNowStr); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		insert into change_sql_execution_steps (
			execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
		) values (?, ?, 1, 'binlogviz_flashback_apply', 'pending', ?, ?)
	`, curExec.ID, rbOrd, dbNowStr, dbNowStr); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	targetResID := curExec.TargetResourceID
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curExec.Status, After: model.SQLExecStatusQueued},
		{Field: "rollback.flashbackPlanSha256", Operation: model.AuditChangeAdd, After: expectedPlanSHA},
		{Field: "rollback.reason", Operation: model.AuditChangeAdd, After: reason},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.rollback_started", changes); err != nil {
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
		return model.ChangeSQLExecution{}, err
	}
	return updated, nil
}

// hasVerifiedSessionExactGTIDs enforces P0 #1: MySQL/Percona/MariaDB flashback
// strictly requires exact per-transaction GTIDs captured on the executing
// connection (gtidScope == "session_exact", !coordinatesIncomplete, non-empty
// committedGtids).
func hasVerifiedSessionExactGTIDs(coords *model.SQLExecRecoveryCoords) bool {
	if coords == nil || coords.CoordinatesIncomplete {
		return false
	}
	if coords.GTIDScope != model.GTIDScopeSessionExact {
		return false
	}
	if len(coords.CommittedGTIDs) == 0 {
		return false
	}
	for _, g := range coords.CommittedGTIDs {
		if strings.TrimSpace(g) == "" {
			return false
		}
	}
	return true
}

// buildSweptGhostOrphanCoordsTx populates sanitized _<table>_gho/_ghc/_del
// guidance when an expired mysql_ghost runner lease is swept to unknown (P1 #5).
func buildSweptGhostOrphanCoordsTx(ctx context.Context, tx *sql.Tx, planID uint64, execMode string, coordsRaw []byte) any {
	if execMode != model.SQLExecModeMySQLGhost {
		return nil
	}
	var coords model.SQLExecRecoveryCoords
	if len(coordsRaw) > 0 && string(coordsRaw) != "null" {
		_ = json.Unmarshal(coordsRaw, &coords)
	}
	if coords.OrphanGuidance != nil && coords.OrphanGuidance.GhostTable != "" {
		return nil
	}
	if coords.Engine == "" {
		coords.Engine = model.DBExecEngineMySQL
	}
	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, planID))
	if err != nil || len(plan.RenderedSteps) == 0 {
		return nil
	}
	tbl := strings.TrimSpace(plan.RenderedSteps[0].TableName)
	if tbl == "" {
		return nil
	}
	ghostTbl := fmt.Sprintf("_%s_gho", tbl)
	changelogTbl := fmt.Sprintf("_%s_ghc", tbl)
	oldTbl := fmt.Sprintf("_%s_del", tbl)
	coords.OrphanGuidance = &model.SQLExecOrphanTableGuidance{
		GhostTable:     ghostTbl,
		ChangelogTable: changelogTbl,
		OldTable:       oldTbl,
		InspectionHint: fmt.Sprintf("Runner lease expired; inspect SHOW TABLES LIKE '_%s_%%' and SHOW CREATE TABLE `%s` before reconciling or dropping %s / %s.", tbl, tbl, ghostTbl, changelogTbl),
	}
	b, mErr := json.Marshal(coords)
	if mErr != nil {
		return nil
	}
	return string(b)
}
