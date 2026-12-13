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

// ClaimNextRunnerJob claims at most one eligible queued job (mysql_ghost,
// binlogviz_flashback_apply, or read-only binlogviz_flashback_plan) under
// FOR UPDATE SKIP LOCKED while strictly enforcing live runner status, resource
// and mode allowlists, optional environment scope, live CMDB host/port/tier,
// pinned credential enabled + policy_version, and live governance_windows freezes.
func (r *DBDDLRunnerRepository) ClaimNextRunnerJob(
	ctx context.Context,
	runner model.DBDDLRunner,
	leaseTTL time.Duration,
) (*service.DDLRunnerClaimedRow, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin runner claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	liveRunner, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ? for share`, runner.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDDLRunnerUnauthorized
		}
		return nil, err
	}
	if liveRunner.Status != model.DDLRunnerStatusActive || len(liveRunner.AllowedResourceIDs) == 0 || len(liveRunner.AllowedModes) == 0 {
		return nil, nil
	}

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	placeholders := make([]string, len(liveRunner.AllowedResourceIDs))
	args := make([]any, 0, len(liveRunner.AllowedResourceIDs))
	for i, resID := range liveRunner.AllowedResourceIDs {
		placeholders[i] = "?"
		args = append(args, resID)
	}

	query := fmt.Sprintf(`
		select e.id, e.execution_key, e.change_request_id, e.plan_id, e.target_resource_id,
		       e.status, e.exec_credential_id, e.exec_credential_policy_version,
		       e.engine, e.execution_mode, e.attempt_epoch, e.signal_seq, e.control_signal,
		       e.control_params_json, e.recovery_coords_json
		from change_sql_executions e
		where e.target_resource_id in (%s)
		  and (
		      (e.status = 'queued' and (
		          e.execution_mode = 'mysql_ghost'
		          or json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.jobKind')) = 'binlogviz_flashback_apply'
		      ))
		      or (
		          e.status in ('succeeded','cancelled','failed')
		          and json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.jobKind')) = 'binlogviz_flashback_plan'
		          and json_unquote(json_extract(coalesce(e.control_params_json, json_object()), '$.runnerJob.status')) = 'queued'
		      )
		  )
		order by case when e.status = 'queued' then 0 else 1 end asc, e.created_at asc, e.id asc
		limit 32
		for update skip locked
	`, strings.Join(placeholders, ","))

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query runner claim candidates: %w", err)
	}

	type candidate struct {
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
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if scanErr := rows.Scan(
			&c.execID, &c.execKey, &c.changeID, &c.planID, &c.targetResID,
			&c.status, &c.credID, &c.credPolicyVer,
			&c.engine, &c.mode, &c.attemptEpoch, &c.signalSeq, &c.controlSignal,
			&c.controlParamsRaw, &c.coordsRaw,
		); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		cands = append(cands, c)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, nil
	}

	activeFreezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return nil, err
	}

	for _, c := range cands {
		var ctrlParams model.SQLExecControlParams
		if len(c.controlParamsRaw) > 0 && string(c.controlParamsRaw) != "null" {
			_ = json.Unmarshal(c.controlParamsRaw, &ctrlParams)
		}

		var jobKind, requiredMode string
		switch {
		case ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan && ctrlParams.RunnerJob.Status == "queued":
			jobKind = model.DDLRunnerJobKindFlashbackPlan
			requiredMode = model.DDLRunnerModeBinlogVizFlashback
		case ctrlParams.RunnerJob != nil && ctrlParams.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackApply && c.status == model.SQLExecStatusQueued:
			jobKind = model.DDLRunnerJobKindFlashbackApply
			requiredMode = model.DDLRunnerModeBinlogVizFlashback
		case c.mode == model.SQLExecModeMySQLGhost && c.status == model.SQLExecStatusQueued:
			jobKind = model.DDLRunnerJobKindMySQLGhost
			requiredMode = model.DDLRunnerModeMySQLGhost
		default:
			continue
		}

		if !slices.Contains(liveRunner.AllowedResourceIDs, c.targetResID) || !slices.Contains(liveRunner.AllowedModes, requiredMode) {
			continue
		}

		changeItem, storedHash, cErr := scanChangeRequest(tx.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ? for share of c`, c.changeID))
		if cErr != nil {
			continue
		}
		plan, pErr := scanSQLExecPlan(tx.QueryRowContext(ctx, `select `+sqlExecPlanSelectCols+` from change_sql_execution_plans p where p.id = ? for share`, c.planID))
		if pErr != nil || len(plan.RenderedSteps) == 0 {
			continue
		}
		liveRes, rErr := queryLiveDBExecResourceInfo(ctx, tx, c.targetResID, true)
		if rErr != nil || liveRes == nil || liveRes.Archived || liveRes.ResourceType != "database_instance" {
			continue
		}
		if liveRunner.ScopeEnvironmentID != nil && liveRes.EnvironmentID != *liveRunner.ScopeEnvironmentID {
			continue
		}
		liveTier := strings.TrimSpace(liveRes.EnvironmentTier)
		if liveTier == "" {
			liveTier = model.EnvironmentTierProduction
		}
		if !strings.EqualFold(liveTier, strings.TrimSpace(plan.TargetEnvironmentTier)) {
			continue
		}
		cred, crErr := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ? for share of c`, c.credID))
		if crErr != nil || !cred.Enabled ||
			cred.ResourceID != c.targetResID ||
			cred.PolicyVersion != c.credPolicyVer ||
			!strings.EqualFold(strings.TrimSpace(cred.BoundHost), strings.TrimSpace(liveRes.ProfileHost)) ||
			cred.BoundPort != liveRes.ProfilePort ||
			!stringSliceContainsFold(cred.AllowedDatabases, plan.DatabaseName) ||
			!slices.Contains(cred.AllowedModes, plan.ExecutionMode) {
			continue
		}

		if jobKind == model.DDLRunnerJobKindMySQLGhost {
			if changeItem.Status != model.ChangeStatusExecuting || !verifyChangeSpecHash(changeItem, storedHash) {
				continue
			}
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
			blocked := false
			for _, bw := range blocking {
				if jobKind == model.DDLRunnerJobKindFlashbackApply {
					blocked = true
					break
				}
				if !changeItem.FreezeOverride ||
					changeItem.FreezeOverrideWindowID == nil ||
					bw.ID != *changeItem.FreezeOverrideWindowID ||
					!bw.AllowEmergencyOverride {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}

		leaseToken, err := generateHex32()
		if err != nil {
			return nil, err
		}
		leaseMicros := leaseTTL.Microseconds()
		if leaseMicros < 100_000 {
			leaseMicros = 90 * time.Second.Microseconds()
		}
		nextEpoch := c.attemptEpoch + 1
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
			`, liveRunner.ID, workerID, leaseToken, leaseMicros, nextEpoch, string(newParamsBytes), dbNowStr, c.execID); err != nil {
				return nil, fmt.Errorf("lease flashback plan job %d: %w", c.execID, err)
			}
			if ctrlParams.RunnerJob.StepOrdinal > 0 {
				if _, err := tx.ExecContext(ctx, `
					update change_sql_execution_steps
					set status = 'running', started_at = coalesce(started_at, ?), updated_at = ?
					where execution_id = ? and step_ordinal = ? and attempt_number = 1
				`, dbNowStr, dbNowStr, c.execID, ctrlParams.RunnerJob.StepOrdinal); err != nil {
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
			`, liveRunner.ID, workerID, leaseToken, leaseMicros, nextEpoch, paramsArg, dbNowStr, dbNowStr, c.execID); err != nil {
				return nil, fmt.Errorf("lease runner job %d: %w", c.execID, err)
			}
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = 'running', started_at = coalesce(started_at, ?), updated_at = ?
				where execution_id = ? and step_ordinal = ? and attempt_number = 1
			`, dbNowStr, dbNowStr, c.execID, stepOrd); err != nil {
				return nil, err
			}
		}

		var leaseExp time.Time
		if err := tx.QueryRowContext(ctx, `select lease_expires_at from change_sql_executions where id = ?`, c.execID).Scan(&leaseExp); err != nil {
			return nil, err
		}

		var bsConfigRaw []byte
		_ = tx.QueryRowContext(ctx, `
			select binlog_server_config_json
			from db_diagnostic_targets
			where resource_id = ? and enabled = 1 and binlog_server_config_json is not null
			order by id asc limit 1
		`, c.targetResID).Scan(&bsConfigRaw)

		var coords *model.SQLExecRecoveryCoords
		if len(c.coordsRaw) > 0 && string(c.coordsRaw) != "null" {
			var rc model.SQLExecRecoveryCoords
			if json.Unmarshal(c.coordsRaw, &rc) == nil {
				coords = &rc
			}
		}

		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit runner claim tx: %w", err)
		}

		return &service.DDLRunnerClaimedRow{
			JobKind:                     jobKind,
			ExecutionID:                 c.execID,
			ExecutionKey:                c.execKey,
			ChangeRequestID:             c.changeID,
			LeaseToken:                  leaseToken,
			AttemptEpoch:                nextEpoch,
			LeaseExpiresAt:              leaseExp.UTC(),
			TargetResourceID:            c.targetResID,
			TargetEnvironmentTier:       plan.TargetEnvironmentTier,
			Engine:                      c.engine,
			ServerFlavor:                plan.ServerFlavor,
			DatabaseName:                plan.DatabaseName,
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
			SignalSeq:                   c.signalSeq,
			ControlSignal:               c.controlSignal,
		}, nil
	}
	return nil, nil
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
		select status, runner_id, lease_token, attempt_epoch,
		       date_format(lease_expires_at, '%Y-%m-%d %H:%i:%s.%f'),
		       signal_seq, control_signal, control_params_json,
		       change_request_id, target_resource_id,
		       date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f')
		from change_sql_executions
		where id = ?
		for update
	`, execID).Scan(
		&curStatus, &curRunnerID, &curLease, &curEpoch, &curLeaseExpRaw,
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
	if len(paramsRaw) > 0 && string(paramsRaw) != "null" {
		var p model.SQLExecControlParams
		if json.Unmarshal(paramsRaw, &p) == nil {
			if p.RunnerJob != nil && p.RunnerJob.JobKind == model.DDLRunnerJobKindFlashbackPlan && p.RunnerJob.Status == "running" {
				isFlashbackPlan = true
			}
			// Strip internal fields before returning throttle control params to runner.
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

	// Fail closed on governance_windows, change_requests, or target resource read errors.
	freezeActive, err := computeLiveFreezeActiveTx(ctx, tx, dbNow, changeID, targetResID, isFlashbackPlan)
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

func computeLiveFreezeActiveTx(ctx context.Context, q *sql.Tx, dbNow time.Time, changeID, targetResID uint64, ignoreFreeze bool) (bool, error) {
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
