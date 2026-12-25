package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// GetRollbackContext loads non-locking scoped preflight facts (including
// admission's exact live scoped target CI & credential policy checks and active
// freezes) BEFORE burning a single-use Step-Up TOTP code.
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

	// Enforce identical live scoped target CI and pinned credential verification.
	liveRes, cred, err := verifyScopedLiveTargetAndCredTx(ctx, r.db, plan, execItem.ExecCredentialPolicyVersion, false)
	if err != nil {
		return nil, err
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
		LiveResource:          liveRes,
		ParentEnvironmentTier: parentTier,
		TargetEnvironmentTier: targetTier,
		BlockingFreezes:       blocking,
	}, nil
}

// BeginRollbackWithAudit atomically re-verifies live target/credential/scope/freeze
// invariants and transitions change_sql_executions into a lease-fenced lock-holding
// 'running' state (acquiring uk_cse_active_target_db!) strictly BEFORE opening
// PostgreSQL, while inserting a 'running' pg_local_rollback step row so any crash
// sweeps cleanly to 'unknown'.
func (r *SQLExecRepository) BeginRollbackWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	reason, stepUpProofRef string,
	leaseTTL time.Duration,
) (*service.SQLExecRollbackLock, error) {
	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		res, err := r.beginRollbackWithAuditOnce(ctx, actor, changeID, reason, stepUpProofRef, leaseTTL)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return res, err
	}
	return nil, service.ErrSQLExecTargetBusy
}

func (r *SQLExecRepository) beginRollbackWithAuditOnce(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	reason, stepUpProofRef string,
	leaseTTL time.Duration,
) (*service.SQLExecRollbackLock, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin rollback lock tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Canonical InnoDB lock order: sql_rollout_runs -> change_requests ->
	// resources ORDER BY id ASC FOR UPDATE -> db_cluster_maintenance_locks ->
	// change_sql_executions.
	if _, _, _, err := lockParentRolloutForChangeTx(ctx, tx, changeID); err != nil {
		return nil, err
	}
	curChange, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return nil, err
	}
	var peekTargetResID uint64
	if err := tx.QueryRowContext(ctx, `select target_resource_id from change_sql_executions where change_request_id = ?`, curChange.ID).Scan(&peekTargetResID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLExecNotFound
		}
		return nil, err
	}
	clusterScope, err := resolveAndLockClusterScopeTx(ctx, tx, peekTargetResID)
	if err != nil {
		if errors.Is(err, errClusterScopeChanged) {
			return nil, err
		}
		return nil, fmt.Errorf("resolve cluster maintenance scope for rollback: %w", err)
	}
	if err := checkClusterMaintenanceLockConflictTx(ctx, tx, clusterScope, 0, curChange.ID); err != nil {
		return nil, err
	}
	curExec, err := scanSQLExec(tx.QueryRowContext(ctx, `
		select `+sqlExecSelectCols+`
		from change_sql_executions e
		where e.change_request_id = ?
		for update of e
	`, curChange.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLExecNotFound
		}
		return nil, err
	}

	switch curExec.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		return nil, service.ErrSQLExecInvalidState
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ?
		for share
	`, curExec.PlanID))
	if err != nil {
		return nil, err
	}

	if curExec.Engine != model.DBExecEnginePostgreSQL ||
		curExec.ExecutionMode != model.SQLExecModeDMLBatched ||
		curExec.RecoveryCoords == nil ||
		curExec.RecoveryCoords.PGRollbackSchema != model.PGRollbackSchemaName ||
		!model.IsValidPGRollbackTableName(curExec.RecoveryCoords.PGRollbackTable) ||
		len(plan.RenderedSteps) == 0 {
		return nil, service.ErrSQLExecRollbackUnavailable
	}

	// Identical live scoped target CI & pinned credential policy verification under FOR SHARE.
	liveRes, cred, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, curExec.ExecCredentialPolicyVersion, true)
	if err != nil {
		return nil, err
	}
	if err := service.RequireMFAForProductionTier(ctx, curChange.EnvironmentTier); err != nil {
		return nil, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
		return nil, err
	}
	touchesProd := isProdOrGlobalTier(curChange.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)
	if touchesProd && !hasVerifiedStepUpProof(stepUpProofRef) {
		return nil, service.ErrSQLExecStepUpRequired
	}

	freezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return nil, err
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
		return nil, service.ErrChangeFreezeActive
	}

	leaseToken, err := generateHex32()
	if err != nil {
		return nil, err
	}
	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros < 100_000 {
		leaseMicros = 90 * time.Second.Microseconds()
	}
	nextEpoch := curExec.AttemptEpoch + 1
	workerID := fmt.Sprintf("rollback-user-%d", actor.ID)

	// Transitioning to 'running' populates active_lock_key and acquires
	// uk_cse_active_target_db atomically (mapping duplicate-key 1062 -> 409 sql_exec_target_busy).
	if _, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = 'running',
		    worker_id = ?,
		    lease_token = ?,
		    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
		    attempt_epoch = ?,
		    step_up_proof_ref = ?,
		    control_signal = 'none',
		    error_code = null,
		    error_summary = null,
		    version = version + 1,
		    updated_at = ?
		where id = ? and status in ('succeeded','cancelled','failed')
	`, workerID, leaseToken, leaseMicros, nextEpoch, stepUpProofRef, dbNowStr, curExec.ID); err != nil {
		if mapped := classifySQLExecInsertError(err); mapped != nil {
			return nil, mapped
		}
		return nil, fmt.Errorf("acquire rollback lock on change_sql_executions: %w", err)
	}
	if err := insertClusterMaintenanceLockTx(ctx, tx, clusterScope, curExec.ID, curChange.ID, curExec.TargetResourceID, curExec.ExecutionMode, dbNowStr); err != nil {
		return nil, err
	}

	var maxOrd int
	if err := tx.QueryRowContext(ctx, `select coalesce(max(step_ordinal), 0) from change_sql_execution_steps where execution_id = ?`, curExec.ID).Scan(&maxOrd); err != nil {
		return nil, fmt.Errorf("read max execution step ordinal: %w", err)
	}
	rbOrd := maxOrd + 1

	if _, err := tx.ExecContext(ctx, `
		insert into change_sql_execution_steps (
			execution_id, step_ordinal, attempt_number, step_kind, status,
			started_at, created_at, updated_at
		) values (?, ?, 1, 'pg_local_rollback', 'running', ?, ?, ?)
	`, curExec.ID, rbOrd, dbNowStr, dbNowStr, dbNowStr); err != nil {
		return nil, fmt.Errorf("insert running rollback step: %w", err)
	}

	targetResID := curExec.TargetResourceID
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curExec.Status, After: model.SQLExecStatusRunning},
		{Field: "rollback.reason", Operation: model.AuditChangeAdd, After: reason},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.rollback_started", changes); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit rollback lock tx: %w", err)
	}
	return &service.SQLExecRollbackLock{
		ExecutionID:     curExec.ID,
		ChangeRequestID: curChange.ID,
		ExecutionKey:    curExec.ExecutionKey,
		PreviousStatus:  curExec.Status,
		LeaseToken:      leaseToken,
		AttemptEpoch:    nextEpoch,
		StepOrdinal:     rbOrd,
		Plan:            plan,
		Credential:      cred,
		RecoveryCoords:  *curExec.RecoveryCoords,
	}, nil
}

// FinalizeRollbackWithAudit atomically settles a lease-fenced PostgreSQL
// target-local CAS rollback outcome on change_sql_executions,
// change_sql_execution_steps, change_requests, audit_events, and outbox.
// Strictly fenced on (id, lease_token, attempt_epoch, lease_expires_at > UTC_TIMESTAMP(6))
// so an abandoned rollback lease swept to 'unknown' cannot be overwritten late.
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

	// Consistent lock order across all SQL execution TXs:
	// sql_rollout_runs FIRST (if rollout-linked), change_requests SECOND,
	// then change_sql_executions THIRD.
	rolloutRunID, _, _, err := lockParentRolloutForChangeTx(ctx, tx, in.ChangeRequestID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	curChange, _, err := scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for update of c`, in.ChangeRequestID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	var (
		curStatus      string
		curExecMode    string
		curLease       sql.NullString
		curEpoch       uint64
		curLeaseExpRaw sql.NullString
		execKey        string
		targetResID    uint64
	)
	if err := tx.QueryRowContext(ctx, `
		select status, execution_mode, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       execution_key, target_resource_id
		from change_sql_executions
		where id = ? and change_request_id = ?
		for update
	`, in.ExecutionID, in.ChangeRequestID).Scan(&curStatus, &curExecMode, &curLease, &curEpoch, &curLeaseExpRaw, &execKey, &targetResID); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if curStatus != model.SQLExecStatusRunning || !curLease.Valid || curLease.String != in.LeaseToken || curEpoch != in.AttemptEpoch || !curLeaseExpRaw.Valid {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	curLeaseExpUTC, err := parseMySQLUTCString(curLeaseExpRaw.String)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if !curLeaseExpUTC.After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	telBytes, _ := json.Marshal(in.Telemetry)
	var errCodeArg, errSumArg, stepFinArg any
	if in.ErrorCode != "" {
		errCodeArg = in.ErrorCode
	}
	if in.ErrorSummary != "" {
		errSumArg = truncateUTF8Runes(in.ErrorSummary, 500)
	}

	stepStatus := model.SQLExecStepSucceeded
	stepFinArg = dbNowStr
	if in.Outcome == model.SQLExecStatusUnknown {
		stepStatus = model.SQLExecStepUnknown
		stepFinArg = nil
	} else if in.Outcome != model.SQLExecStatusSucceeded {
		stepStatus = model.SQLExecStepFailed
	}

	if _, err := tx.ExecContext(ctx, `
		update change_sql_execution_steps
		set status = ?,
		    rows_matched = ?,
		    rows_affected = ?,
		    telemetry_json = ?,
		    error_code = ?,
		    error_summary = ?,
		    finished_at = ?,
		    updated_at = ?
		where execution_id = ? and step_ordinal = ? and attempt_number = 1
	`, stepStatus,
		in.Telemetry.RestoredRows+in.Telemetry.SkippedDriftedRows,
		in.Telemetry.RestoredRows,
		string(telBytes), errCodeArg, errSumArg, stepFinArg, dbNowStr,
		in.ExecutionID, in.StepOrdinal); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("update rollback execution step: %w", err)
	}

	var nextExecStatus string
	var finAtArg any
	switch in.Outcome {
	case model.SQLExecStatusSucceeded:
		nextExecStatus = model.SQLExecStatusRolledBack
		finAtArg = dbNowStr
	case model.SQLExecStatusUnknown:
		nextExecStatus = model.SQLExecStatusUnknown
		finAtArg = nil
	default:
		nextExecStatus = model.SQLExecStatusFailed
		if in.Telemetry.RestoredRows == 0 && (in.PreviousStatus == model.SQLExecStatusSucceeded || in.PreviousStatus == model.SQLExecStatusCancelled || in.PreviousStatus == model.SQLExecStatusFailed) {
			nextExecStatus = in.PreviousStatus
		}
		finAtArg = dbNowStr
	}

	var execErrCode, execErrSum any
	if in.Outcome != model.SQLExecStatusSucceeded {
		execErrCode = errCodeArg
		if in.ErrorSummary != "" {
			execErrSum = truncateUTF8Runes(in.ErrorSummary, 1000)
		}
	}

	finRes, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    lease_token = null,
		    lease_expires_at = null,
		    error_code = ?,
		    error_summary = ?,
		    finished_at = coalesce(?, finished_at),
		    version = version + 1,
		    updated_at = ?
		where id = ?
		  and status = 'running'
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, nextExecStatus, execErrCode, execErrSum, finAtArg, dbNowStr,
		in.ExecutionID, in.LeaseToken, in.AttemptEpoch)
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("finalize rollback change_sql_executions: %w", err)
	}
	if affected, aErr := finRes.RowsAffected(); aErr != nil {
		return model.ChangeSQLExecution{}, aErr
	} else if affected != 1 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	if nextExecStatus == model.SQLExecStatusUnknown {
		if err := markClusterMaintenanceLockUnknownTx(ctx, tx, in.ExecutionID, in.ChangeRequestID, targetResID, curExecMode, dbNowStr); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	} else {
		if err := releaseClusterMaintenanceLockTx(ctx, tx, in.ExecutionID); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}

	switch in.Outcome {
	case model.SQLExecStatusSucceeded:
		nextChangeVer := curChange.Version + 1
		summary := truncateUTF8Runes(fmt.Sprintf(
			"Rolled back PostgreSQL execution %s (restored=%d, skippedDrifted=%d, failed=%d): %s",
			execKey, in.Telemetry.RestoredRows, in.Telemetry.SkippedDriftedRows, in.Telemetry.FailedRows, in.Reason,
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
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusRolledBack},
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
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.SQLExecStatusUnknown},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: in.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.unknown", changes); err != nil {
			return model.ChangeSQLExecution{}, err
		}

	default:
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
			{Field: "execution.id", Operation: model.AuditChangeUpdate, After: in.ExecutionID},
			{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: curStatus, After: nextExecStatus},
			{Field: "execution.errorCode", Operation: model.AuditChangeAdd, After: in.ErrorCode},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.rollback_failed", changes); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}

	var rolloutTransition string
	if nextExecStatus == model.SQLExecStatusRolledBack || nextExecStatus == model.SQLExecStatusFailed || nextExecStatus == model.SQLExecStatusUnknown {
		var sErr error
		rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, nextExecStatus, in.ErrorSummary, dbNow)
		if sErr != nil {
			return model.ChangeSQLExecution{}, sErr
		}
	}

	updated, err := scanSQLExec(tx.QueryRowContext(ctx, `select `+sqlExecSelectCols+` from change_sql_executions e where e.id = ?`, in.ExecutionID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	steps, err := loadSQLExecSteps(ctx, tx, in.ExecutionID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	updated.Steps = steps
	populateSQLExecRunnerToolVersion(ctx, tx, &updated)

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit finalize rollback tx: %w", err)
	}
	r.notifyRolloutOutcome(rolloutTransition)
	return updated, nil
}
