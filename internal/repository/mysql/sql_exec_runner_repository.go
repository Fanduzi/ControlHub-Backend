package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type runnerClaimCandidateRef struct {
	execID   uint64
	changeID uint64
}

// ClaimNextRunnerJob claims at most one eligible queued job (mysql_ghost,
// binlogviz_flashback_apply, or read-only binlogviz_flashback_plan) while
// preserving consistent InnoDB lock order (change_requests FIRST,
// change_sql_executions SECOND via FOR UPDATE SKIP LOCKED) and strictly
// enforcing live runner status, resource/mode allowlists, environment scope,
// live CMDB identity, credential policy_version, and governance freezes.
func (r *DBDDLRunnerRepository) ClaimNextRunnerJob(
	ctx context.Context,
	runner model.DBDDLRunner,
	leaseTTL time.Duration,
) (*service.DDLRunnerClaimedRow, error) {
	liveRunner, err := scanDBDDLRunnerRecord(r.db.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ?`, runner.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDDLRunnerUnauthorized
		}
		return nil, err
	}
	if liveRunner.Status != model.DDLRunnerStatusActive || len(liveRunner.AllowedResourceIDs) == 0 || len(liveRunner.AllowedModes) == 0 {
		return nil, nil
	}

	// Build mode-eligible SQL predicates BEFORE LIMIT 32 so older jobs for modes
	// this runner does not serve (e.g. 32 mysql_ghost jobs) can never starve an
	// eligible pg_repack or flashback runner. For pg_repack, also require a
	// confirmed non-empty pgRepackVersion reported via runner heartbeat.
	hasPGRepackTool := runnerHasConfirmedPGRepackTool(liveRunner.DBDDLRunner)
	modePredicates := make([]string, 0, 4)
	if slices.Contains(liveRunner.AllowedModes, model.DDLRunnerModeMySQLGhost) {
		modePredicates = append(modePredicates, `(e.status = 'queued' and e.execution_mode = 'mysql_ghost')`)
	}
	if slices.Contains(liveRunner.AllowedModes, model.DDLRunnerModePGRepack) && hasPGRepackTool {
		modePredicates = append(modePredicates, `(e.status = 'queued' and e.execution_mode = 'pg_repack')`)
	}
	if slices.Contains(liveRunner.AllowedModes, model.DDLRunnerModeBinlogVizFlashback) {
		modePredicates = append(modePredicates,
			`(e.status = 'queued' and json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.jobKind')) = 'binlogviz_flashback_apply')`,
			`(e.status in ('succeeded','cancelled','failed') and json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.jobKind')) = 'binlogviz_flashback_plan' and json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.status')) = 'queued')`,
		)
	}
	if len(modePredicates) == 0 {
		return nil, nil
	}

	// Phase 1 (P1 #12): Select candidate (execution_id, change_request_id) pairs
	// read-only so we NEVER lock change_sql_executions before change_requests.
	placeholders := make([]string, len(liveRunner.AllowedResourceIDs))
	args := make([]any, 0, len(liveRunner.AllowedResourceIDs))
	for i, resID := range liveRunner.AllowedResourceIDs {
		placeholders[i] = "?"
		args = append(args, resID)
	}
	candQuery := fmt.Sprintf(`
		select e.id, e.change_request_id
		from change_sql_executions e
		where e.target_resource_id in (%s)
		  and (%s)
		order by case when e.status = 'queued' then 0 else 1 end asc, e.created_at asc, e.id asc
		limit 32
	`, strings.Join(placeholders, ","), strings.Join(modePredicates, " or "))

	rows, err := r.db.QueryContext(ctx, candQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query runner claim candidates: %w", err)
	}
	var refs []runnerClaimCandidateRef
	for rows.Next() {
		var ref runnerClaimCandidateRef
		if scanErr := rows.Scan(&ref.execID, &ref.changeID); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		refs = append(refs, ref)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}

	// Phase 2 (P1 #12): For each candidate, open a short transaction locking
	// change_requests FIRST and change_sql_executions SECOND (FOR UPDATE SKIP LOCKED).
	for _, ref := range refs {
		claimed, err := r.tryClaimRunnerCandidateTx(ctx, runner.ID, ref, leaseTTL)
		if err != nil {
			return nil, err
		}
		if claimed != nil {
			return claimed, nil
		}
	}
	return nil, nil
}

func (r *DBDDLRunnerRepository) tryClaimRunnerCandidateTx(
	ctx context.Context,
	runnerID uint64,
	ref runnerClaimCandidateRef,
	leaseTTL time.Duration,
) (*service.DDLRunnerClaimedRow, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin runner claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	liveRunner, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ? for share`, runnerID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDDLRunnerUnauthorized
		}
		return nil, err
	}
	if liveRunner.Status != model.DDLRunnerStatusActive || len(liveRunner.AllowedResourceIDs) == 0 || len(liveRunner.AllowedModes) == 0 {
		return nil, nil
	}

	// Consistent InnoDB lock order: change_requests FIRST, change_sql_executions SECOND.
	changeItem, storedHash, cErr := scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for update of c`, ref.changeID))
	if cErr != nil {
		if errors.Is(cErr, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, cErr
	}

	var (
		execID           uint64
		execKey          string
		changeID         uint64
		planID           uint64
		targetResID      uint64
		status           string
		credID           uint64
		credPolicyVer    uint64
		engine           string
		mode             string
		attemptEpoch     uint64
		signalSeq        uint64
		controlSignal    string
		controlParamsRaw []byte
		coordsRaw        []byte
	)
	if err := tx.QueryRowContext(ctx, `
		select e.id, e.execution_key, e.change_request_id, e.plan_id, e.target_resource_id,
		       e.status, e.exec_credential_id, e.exec_credential_policy_version,
		       e.engine, e.execution_mode, e.attempt_epoch, e.signal_seq, e.control_signal,
		       e.control_params_json, e.recovery_coords_json
		from change_sql_executions e
		where e.id = ? and e.change_request_id = ?
		for update skip locked
	`, ref.execID, ref.changeID).Scan(
		&execID, &execKey, &changeID, &planID, &targetResID,
		&status, &credID, &credPolicyVer,
		&engine, &mode, &attemptEpoch, &signalSeq, &controlSignal,
		&controlParamsRaw, &coordsRaw,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	var ctrlParams model.SQLExecControlParams
	if len(controlParamsRaw) > 0 && string(controlParamsRaw) != "null" {
		_ = json.Unmarshal(controlParamsRaw, &ctrlParams)
	}

	var jobKind, requiredMode string
	switch {
	case ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan && ctrlParams.RunnerJob.Status == "queued" &&
		(status == model.SQLExecStatusSucceeded || status == model.SQLExecStatusCancelled || status == model.SQLExecStatusFailed):
		jobKind = model.DDLRunnerJobKindFlashbackPlan
		requiredMode = model.DDLRunnerModeBinlogVizFlashback
	case ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackApply && status == model.SQLExecStatusQueued:
		jobKind = model.DDLRunnerJobKindFlashbackApply
		requiredMode = model.DDLRunnerModeBinlogVizFlashback
	case mode == model.SQLExecModeMySQLGhost && status == model.SQLExecStatusQueued:
		jobKind = model.DDLRunnerJobKindMySQLGhost
		requiredMode = model.DDLRunnerModeMySQLGhost
	case mode == model.SQLExecModePGRepack && status == model.SQLExecStatusQueued:
		jobKind = model.DDLRunnerJobKindPGRepack
		requiredMode = model.DDLRunnerModePGRepack
	default:
		return nil, nil
	}

	if !slices.Contains(liveRunner.AllowedResourceIDs, targetResID) || !slices.Contains(liveRunner.AllowedModes, requiredMode) {
		return nil, nil
	}
	if requiredMode == model.DDLRunnerModePGRepack && !runnerHasConfirmedPGRepackTool(liveRunner.DBDDLRunner) {
		return nil, nil
	}

	plan, pErr := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, planID))
	if pErr != nil || len(plan.RenderedSteps) == 0 {
		return nil, nil
	}
	liveRes, rErr := queryLiveDBExecResourceInfo(ctx, tx, targetResID, true)
	if rErr != nil || liveRes == nil || liveRes.Archived || liveRes.ResourceType != "database_instance" {
		return nil, nil
	}
	if liveRunner.ScopeEnvironmentID != nil && liveRes.EnvironmentID != *liveRunner.ScopeEnvironmentID {
		return nil, nil
	}
	liveTier := strings.TrimSpace(liveRes.EnvironmentTier)
	if liveTier == "" {
		liveTier = model.EnvironmentTierProduction
	}
	if !strings.EqualFold(liveTier, strings.TrimSpace(plan.TargetEnvironmentTier)) {
		return nil, nil
	}
	cred, crErr := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ? for share of c`, credID))
	if crErr != nil || !cred.Enabled ||
		cred.ResourceID != targetResID ||
		cred.PolicyVersion != credPolicyVer ||
		!strings.EqualFold(strings.TrimSpace(cred.BoundHost), strings.TrimSpace(liveRes.ProfileHost)) ||
		cred.BoundPort != liveRes.ProfilePort ||
		!stringSliceContainsFold(cred.AllowedDatabases, plan.DatabaseName) ||
		!slices.Contains(cred.AllowedModes, plan.ExecutionMode) {
		return nil, nil
	}

	if jobKind == model.DDLRunnerJobKindMySQLGhost || jobKind == model.DDLRunnerJobKindPGRepack {
		if changeItem.Status != model.ChangeStatusExecuting || !verifyChangeSpecHash(changeItem, storedHash) {
			return nil, nil
		}
	}

	activeFreezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if jobKind != model.DDLRunnerJobKindFlashbackPlan {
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
			if jobKind == model.DDLRunnerJobKindFlashbackApply {
				return nil, nil
			}
			if !changeItem.FreezeOverride ||
				changeItem.FreezeOverrideWindowID == nil ||
				bw.ID != *changeItem.FreezeOverrideWindowID ||
				!bw.AllowEmergencyOverride {
				return nil, nil
			}
		}
	}

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	leaseToken, err := generateHex32()
	if err != nil {
		return nil, err
	}
	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros < 100_000 {
		leaseMicros = 90 * time.Second.Microseconds()
	}
	nextEpoch := attemptEpoch + 1
	workerID := "runner:" + liveRunner.RunnerKey

	var expectedPlanSHA string
	if jobKind == model.DDLRunnerJobKindFlashbackPlan {
		ctrlParams.RunnerJob.Status = "running"
		newParamsBytes, _ := json.Marshal(ctrlParams)
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set runner_id = ?,
			    worker_id = ?,
			    lease_token = ?,
			    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
			    attempt_epoch = ?,
			    control_params_json = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?
		`, liveRunner.ID, workerID, leaseToken, leaseMicros, nextEpoch, string(newParamsBytes), dbNowStr, execID); err != nil {
			return nil, fmt.Errorf("lease flashback plan job %d: %w", execID, err)
		}
		if ctrlParams.RunnerJob.StepOrdinal > 0 {
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = 'running', started_at = coalesce(started_at, ?), updated_at = ?
				where execution_id = ? and step_ordinal = ? and attempt_number = 1
			`, dbNowStr, dbNowStr, execID, ctrlParams.RunnerJob.StepOrdinal); err != nil {
				return nil, err
			}
		}
	} else {
		var paramsArg any
		stepOrd := 1
		if jobKind == model.DDLRunnerJobKindFlashbackApply && ctrlParams.RunnerJob != nil {
			ctrlParams.RunnerJob.Status = "running"
			expectedPlanSHA = ctrlParams.RunnerJob.ExpectedFlashbackPlanSHA256
			if ctrlParams.RunnerJob.StepOrdinal > 0 {
				stepOrd = ctrlParams.RunnerJob.StepOrdinal
			}
			if b, mErr := json.Marshal(ctrlParams); mErr == nil {
				paramsArg = string(b)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_executions
			set status = 'running',
			    runner_id = ?,
			    worker_id = ?,
			    lease_token = ?,
			    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
			    attempt_epoch = ?,
			    control_params_json = coalesce(?, control_params_json),
			    started_at = coalesce(started_at, ?),
			    version = version + 1,
			    updated_at = ?
			where id = ? and status = 'queued'
		`, liveRunner.ID, workerID, leaseToken, leaseMicros, nextEpoch, paramsArg, dbNowStr, dbNowStr, execID); err != nil {
			return nil, fmt.Errorf("lease runner job %d: %w", execID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = 'running', started_at = coalesce(started_at, ?), updated_at = ?
			where execution_id = ? and step_ordinal = ? and attempt_number = 1
		`, dbNowStr, dbNowStr, execID, stepOrd); err != nil {
			return nil, err
		}
	}

	var leaseExp time.Time
	if err := tx.QueryRowContext(ctx, `select lease_expires_at from change_sql_executions where id = ?`, execID).Scan(&leaseExp); err != nil {
		return nil, err
	}

	// P1 #10: Attach BinlogServer archive config ONLY for flashback jobs (NEVER mysql_ghost).
	var bsConfigRaw []byte
	if jobKind == model.DDLRunnerJobKindFlashbackPlan || jobKind == model.DDLRunnerJobKindFlashbackApply {
		_ = tx.QueryRowContext(ctx, `
			select binlog_server_config_json
			from db_diagnostic_targets
			where resource_id = ? and enabled = 1 and binlog_server_config_json is not null
			order by id asc limit 1
		`, targetResID).Scan(&bsConfigRaw)
	}

	var coords *model.SQLExecRecoveryCoords
	if len(coordsRaw) > 0 && string(coordsRaw) != "null" {
		var rc model.SQLExecRecoveryCoords
		if json.Unmarshal(coordsRaw, &rc) == nil {
			coords = &rc
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit runner claim tx: %w", err)
	}

	stepSchemaName := plan.RenderedSteps[0].SchemaName
	if stepSchemaName == "" {
		stepSchemaName = plan.SchemaName
	}

	return &service.DDLRunnerClaimedRow{
		JobKind:                     jobKind,
		ExecutionID:                 execID,
		ExecutionKey:                execKey,
		ChangeRequestID:             changeID,
		LeaseToken:                  leaseToken,
		AttemptEpoch:                nextEpoch,
		LeaseExpiresAt:              leaseExp.UTC(),
		TargetResourceID:            targetResID,
		TargetEnvironmentTier:       plan.TargetEnvironmentTier,
		Engine:                      engine,
		ServerFlavor:                plan.ServerFlavor,
		DatabaseName:                plan.DatabaseName,
		SchemaName:                  stepSchemaName,
		TableName:                   plan.RenderedSteps[0].TableName,
		TargetHost:                  cred.BoundHost,
		TargetPort:                  cred.BoundPort,
		CredentialSecretRef:         cred.SecretRef,
		CredentialDSNCiphertext:     cred.DSNCiphertext,
		Step:                        plan.RenderedSteps[0],
		Bounds:                      plan.Bounds,
		RecoveryCoords:              coords,
		ExpectedFlashbackPlanSHA256: expectedPlanSHA,
		BinlogServerConfigJSON:      json.RawMessage(append([]byte(nil), bsConfigRaw...)),
		SignalSeq:                   signalSeq,
		ControlSignal:               controlSignal,
	}, nil
}

// RenewRunnerLeaseAndPoll renews a runner's lease under strict fencing on
// (id, runner_id, lease_token, attempt_epoch, lease_expires_at > UTC_TIMESTAMP(6)),
// updates progress/status/throttle telemetry, and returns pending control signals
// and live freeze posture (failing closed on governance/target read errors).
func (r *DBDDLRunnerRepository) RenewRunnerLeaseAndPoll(
	ctx context.Context,
	runnerID, execID uint64,
	req model.DDLRunnerLeaseRequest,
	leaseTTL time.Duration,
) (model.DDLRunnerLeaseResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curStatus      string
		execMode       string
		curRunnerID    sql.Null[uint64]
		curLease       sql.NullString
		curEpoch       uint64
		curLeaseExpRaw sql.NullString
		sigSeq         uint64
		sig            string
		paramsRaw      []byte
		changeID       uint64
		targetResID    uint64
		dbNowRaw       string
	)
	if err := tx.QueryRowContext(ctx, `
		select status, execution_mode, runner_id, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       signal_seq, control_signal, control_params_json,
		       change_request_id, target_resource_id,
		       date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_executions
		where id = ?
		for update
	`, execID).Scan(
		&curStatus, &execMode, &curRunnerID, &curLease, &curEpoch, &curLeaseExpRaw,
		&sigSeq, &sig, &paramsRaw, &changeID, &targetResID, &dbNowRaw,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecNotFound
		}
		return model.DDLRunnerLeaseResponse{}, err
	}

	dbNow, err := parseMySQLUTCString(dbNowRaw)
	if err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}
	if !curRunnerID.Valid || curRunnerID.V != runnerID ||
		!curLease.Valid || curLease.String != req.LeaseToken ||
		curEpoch != req.AttemptEpoch || !curLeaseExpRaw.Valid {
		return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecInvalidState
	}
	curLeaseExp, err := parseMySQLUTCString(curLeaseExpRaw.String)
	if err != nil || !curLeaseExp.After(dbNow) {
		return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecInvalidState
	}

	var ctrlParams *model.SQLExecControlParams
	var isFlashbackPlan bool
	var isFlashbackApply bool
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		var p model.SQLExecControlParams
		if json.Unmarshal(paramsRaw, &p) == nil {
			if p.RunnerJob != nil && p.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan && p.RunnerJob.Status == "running" {
				isFlashbackPlan = true
			}
			if p.RunnerJob != nil && p.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackApply {
				isFlashbackApply = true
			}
			if p.BatchSize != nil || p.SleepMs != nil || p.MaxLagMs != nil {
				ctrlParams = &model.SQLExecControlParams{
					BatchSize: p.BatchSize,
					SleepMs:   p.SleepMs,
					MaxLagMs:  p.MaxLagMs,
				}
			}
		}
	}

	nextStatus := curStatus
	if !isFlashbackPlan {
		if curStatus != model.SQLExecStatusRunning && curStatus != model.SQLExecStatusAwaitingCutover && curStatus != model.SQLExecStatusPaused {
			return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecInvalidState
		}
		if req.Status != "" {
			if !isAllowedRunnerLeaseStatusTransition(curStatus, req.Status) {
				return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecInvalidState
			}
			nextStatus = req.Status
		}
	}

	var pctArg, throttleArg, extRefArg any
	if req.ProgressPercent != nil {
		pctArg = *req.ProgressPercent
	}
	if req.ThrottleState != nil {
		if b, mErr := json.Marshal(req.ThrottleState); mErr == nil {
			throttleArg = string(b)
		}
	}
	if req.ExternalJobRef != "" {
		extRefArg = req.ExternalJobRef
	}

	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros < 100_000 {
		leaseMicros = 90 * time.Second.Microseconds()
	}
	res, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    lease_expires_at = date_add(utc_timestamp(6), interval ? microsecond),
		    progress_percent = coalesce(?, progress_percent),
		    throttle_state_json = coalesce(?, throttle_state_json),
		    external_job_ref = coalesce(?, external_job_ref),
		    acked_signal_seq = greatest(acked_signal_seq, ?),
		    updated_at = utc_timestamp(6)
		where id = ?
		  and runner_id = ?
		  and lease_token = ?
		  and attempt_epoch = ?
		  and lease_expires_at is not null
		  and lease_expires_at > utc_timestamp(6)
	`, nextStatus, leaseMicros, pctArg, throttleArg, extRefArg, req.AckedSignalSeq,
		execID, runnerID, req.LeaseToken, req.AttemptEpoch)
	if err != nil {
		return model.DDLRunnerLeaseResponse{}, fmt.Errorf("renew runner lease: %w", err)
	}
	if affected, aErr := res.RowsAffected(); aErr != nil || affected != 1 {
		return model.DDLRunnerLeaseResponse{}, service.ErrSQLExecInvalidState
	}

	var newLeaseExp time.Time
	if err := tx.QueryRowContext(ctx, `select lease_expires_at from change_sql_executions where id = ?`, execID).Scan(&newLeaseExp); err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}

	// P1 #4 & #6: Fail closed on governance_windows, change_requests, or target
	// resource read errors. For mysql_ghost cut-over, pg_repack, and flashback_apply,
	// require ZERO active freezes without exempting an earlier admission override!
	strictZeroFreeze := isFlashbackApply || execMode == model.SQLExecModeMySQLGhost || execMode == model.SQLExecModePGRepack
	freezeActive, err := computeLiveFreezeActiveTx(ctx, tx, dbNow, changeID, targetResID, isFlashbackPlan, strictZeroFreeze)
	if err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return model.DDLRunnerLeaseResponse{}, err
	}
	return model.DDLRunnerLeaseResponse{
		Renewed:        true,
		LeaseExpiresAt: newLeaseExp.UTC(),
		SignalSeq:      sigSeq,
		ControlSignal:  sig,
		ControlParams:  ctrlParams,
		FreezeActive:   freezeActive,
	}, nil
}

func isAllowedRunnerLeaseStatusTransition(cur, next string) bool {
	if cur == next {
		return true
	}
	switch cur {
	case model.SQLExecStatusRunning:
		return next == model.SQLExecStatusAwaitingCutover || next == model.SQLExecStatusPaused
	case model.SQLExecStatusAwaitingCutover:
		return next == model.SQLExecStatusRunning || next == model.SQLExecStatusPaused
	case model.SQLExecStatusPaused:
		return next == model.SQLExecStatusRunning || next == model.SQLExecStatusAwaitingCutover
	default:
		return false
	}
}

func computeLiveFreezeActiveTx(ctx context.Context, q *sql.Tx, dbNow time.Time, changeID, targetResID uint64, ignoreFreeze, strictZeroFreeze bool) (bool, error) {
	if ignoreFreeze {
		return false, nil
	}
	activeFreezes, err := listActiveChangeFreezesForShareTx(ctx, q)
	if err != nil {
		return true, fmt.Errorf("poll active change freezes: %w", err)
	}
	if len(activeFreezes) == 0 {
		return false, nil
	}
	changeItem, _, cErr := scanChangeRequest(q.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, changeID))
	if cErr != nil {
		return true, fmt.Errorf("poll change scope for freeze check: %w", cErr)
	}
	liveRes, lErr := queryLiveDBExecResourceInfo(ctx, q, targetResID, false)
	if lErr != nil {
		return true, fmt.Errorf("poll target resource for freeze check: %w", lErr)
	}
	if liveRes == nil {
		return true, service.ErrResourceNotFound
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
	if strictZeroFreeze {
		return len(blocking) > 0, nil
	}
	for _, bw := range blocking {
		if !changeItem.FreezeOverride ||
			changeItem.FreezeOverrideWindowID == nil ||
			bw.ID != *changeItem.FreezeOverrideWindowID ||
			!bw.AllowEmergencyOverride {
			return true, nil
		}
	}
	return false, nil
}

func runnerHasConfirmedPGRepackTool(runner model.DBDDLRunner) bool {
	return runner.ToolVersions != nil && strings.TrimSpace(runner.ToolVersions.PgRepackVersion) != ""
}
