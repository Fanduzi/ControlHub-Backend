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
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

func (r *SQLExecRepository) GetSchedulePreflight(ctx context.Context, changeID uint64) (service.SQLExecSchedulePreflight, error) {
	base, err := r.GetAdmitPreflight(ctx, changeID)
	if err != nil {
		return service.SQLExecSchedulePreflight{}, err
	}
	var (
		approvalExp    sql.NullTime
		scheduleStatus string
		rolloutCount   int
	)
	if err := r.db.QueryRowContext(ctx, `
		SELECT c.approval_expires_at, c.schedule_status,
		       (SELECT COUNT(*) FROM sql_rollout_run_targets rt WHERE rt.change_request_id = c.id)
		FROM change_requests c
		WHERE c.id = ?
	`, changeID).Scan(&approvalExp, &scheduleStatus, &rolloutCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.SQLExecSchedulePreflight{}, service.ErrChangeRequestNotFound
		}
		return service.SQLExecSchedulePreflight{}, fmt.Errorf("get schedule preflight: %w", err)
	}
	return service.SQLExecSchedulePreflight{
		SQLExecAdmitPreflight: base,
		ApprovalExpiresAt:     nullTimeToPtr(approvalExp),
		BelongsToRollout:      rolloutCount > 0,
		ScheduleStatus:        scheduleStatus,
	}, nil
}

func (r *SQLExecRepository) ScheduleExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionScheduleRequest,
	stepUpProofRef string,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin schedule sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	_ = now

	var rolloutCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sql_rollout_run_targets WHERE change_request_id = ? FOR SHARE`, changeID).Scan(&rolloutCount); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("check rollout membership before schedule: %w", err)
	}
	if rolloutCount > 0 {
		return model.ChangeRequest{}, service.ErrSQLExecInvalidState
	}

	cur, storedHash, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.ExecutionKind != model.ChangeExecutionKindManagedSQL || cur.Status != model.ChangeStatusApproved {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return model.ChangeRequest{}, service.ErrChangeSpecChanged
	}
	schedAt := req.ScheduledExecuteAt.UTC().Truncate(time.Microsecond)
	if !schedAt.After(dbNow) || schedAt.After(dbNow.Add(model.MaxChangeScheduleLeadTime)) {
		return model.ChangeRequest{}, fmt.Errorf("%w: scheduledExecuteAt must be in the future and within 30 days", service.ErrValidationFailed)
	}
	if cur.ApprovalExpiresAt == nil || !schedAt.Before(cur.ApprovalExpiresAt.UTC()) {
		return model.ChangeRequest{}, service.ErrChangeApprovalExpired
	}
	if cur.ApprovedSQLPrecheckID == nil || cur.ApprovedSQLExecutionPlanID == nil {
		return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
	}

	var existingExec int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_sql_executions WHERE change_request_id = ? FOR SHARE`, cur.ID).Scan(&existingExec); err != nil {
		return model.ChangeRequest{}, err
	}
	if existingExec > 0 {
		return model.ChangeRequest{}, service.ErrSQLExecInvalidState
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ? and p.change_request_id = ?
		for share
	`, *cur.ApprovedSQLExecutionPlanID, cur.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
		}
		return model.ChangeRequest{}, err
	}
	if !strings.EqualFold(plan.PlanSHA256, req.ExpectedPlanSHA256) ||
		plan.PrecheckID != *cur.ApprovedSQLPrecheckID ||
		plan.ChangeSpecSHA256 != cur.SpecSHA256 {
		return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
	}
	if plan.ExternalAudit != nil && plan.ExternalAudit.Verdict == "reject" {
		return model.ChangeRequest{}, service.ErrSQLExecPlanRejected
	}

	liveRes, _, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, plan.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}
	if (isProdOrGlobalTier(cur.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)) && !hasVerifiedStepUpProof(stepUpProofRef) {
		return model.ChangeRequest{}, service.ErrSQLExecStepUpRequired
	}

	targetEnvID := liveRes.EnvironmentID
	targetResID := liveRes.ResourceID
	targetScope := model.ScopeTuple{
		EnvironmentID: &targetEnvID,
		OwnerID:       liveRes.OwnerID,
		TeamID:        liveRes.OwningTeamID,
		ResourceID:    &targetResID,
	}
	if req.ScheduledWindowID != nil {
		if err := verifyMaintenanceWindowForScheduleTx(ctx, tx, *req.ScheduledWindowID, schedAt, cur.Scope(), targetScope, true); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	dbNowStr := formatMySQLUTC(dbNow)
	schedAtStr := formatMySQLUTC(schedAt)
	if _, err := tx.ExecContext(ctx, `
		UPDATE change_requests
		SET scheduled_execute_at = ?,
		    scheduled_window_id = ?,
		    schedule_status = 'armed',
		    schedule_status_reason = NULL,
		    scheduled_by_user_id = ?,
		    scheduled_step_up_proof_ref = ?,
		    scheduled_expected_plan_sha256 = ?,
		    scheduled_lease_token = NULL,
		    scheduled_lease_expires_at = NULL,
		    version = version + 1,
		    updated_at = ?
		WHERE id = ?
	`, schedAtStr, nullableUint64Ptr(req.ScheduledWindowID), actor.ID, stepUpProofRef,
		strings.ToLower(req.ExpectedPlanSHA256), dbNowStr, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("arm scheduled execution: %w", err)
	}

	auditChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.scheduleStatus", Operation: model.AuditChangeUpdate, After: model.ChangeScheduleStatusArmed},
		{Field: "change.scheduledExecuteAt", Operation: model.AuditChangeAdd, After: schedAt.Format(time.RFC3339)},
		{Field: "change.scheduledPlanSha256", Operation: model.AuditChangeAdd, After: strings.ToLower(req.ExpectedPlanSHA256)},
	}
	if req.ScheduledWindowID != nil {
		auditChanges = append(auditChanges, model.AuditChange{Field: "change.scheduledWindowId", Operation: model.AuditChangeAdd, After: *req.ScheduledWindowID})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.execution_scheduled", auditChanges); err != nil {
		return model.ChangeRequest{}, err
	}

	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if lp, pErr := loadLatestChangeSQLPrecheckSummary(ctx, tx, cur.ID, true); pErr == nil {
		updated.LatestSQLPrecheck = lp
	}
	if lpl, plErr := loadLatestChangeSQLExecutionPlanSummary(ctx, tx, cur.ID); plErr == nil {
		updated.LatestSQLExecutionPlan = lpl
	}
	slice := []model.ChangeRequest{updated}
	if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr == nil {
		updated = slice[0]
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit schedule sql execution tx: %w", err)
	}
	return updated, nil
}

func (r *SQLExecRepository) CancelScheduledExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	reason string,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin cancel scheduled execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}
	if err := enforceCancelScheduledLiveTargetMFATx(ctx, tx, cur); err != nil {
		return model.ChangeRequest{}, err
	}
	curStatus := model.ChangeScheduleStatusNone
	if cur.ScheduledExecution != nil {
		curStatus = cur.ScheduledExecution.Status
	}
	switch curStatus {
	case model.ChangeScheduleStatusArmed,
		model.ChangeScheduleStatusHeldFreeze,
		model.ChangeScheduleStatusHeldLag,
		model.ChangeScheduleStatusHeldBusy:
	default:
		return model.ChangeRequest{}, service.ErrSQLExecInvalidState
	}

	if strings.TrimSpace(reason) == "" {
		reason = "cancelled_by_operator"
	}
	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	_ = now
	tsStr := formatMySQLUTC(dbNow)
	if _, err := tx.ExecContext(ctx, `
		UPDATE change_requests
		SET schedule_status = 'cancelled',
		    schedule_status_reason = ?,
		    scheduled_step_up_proof_ref = NULL,
		    scheduled_lease_token = NULL,
		    scheduled_lease_expires_at = NULL,
		    version = version + 1,
		    updated_at = ?
		WHERE id = ?
	`, reason, tsStr, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("cancel scheduled execution: %w", err)
	}

	auditChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.scheduleStatus", Operation: model.AuditChangeUpdate, Before: curStatus, After: model.ChangeScheduleStatusCancelled},
		{Field: "change.scheduleCancelReason", Operation: model.AuditChangeAdd, After: reason},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.execution_schedule_cancelled", auditChanges); err != nil {
		return model.ChangeRequest{}, err
	}

	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if lp, pErr := loadLatestChangeSQLPrecheckSummary(ctx, tx, cur.ID, true); pErr == nil {
		updated.LatestSQLPrecheck = lp
	}
	if lpl, plErr := loadLatestChangeSQLExecutionPlanSummary(ctx, tx, cur.ID); plErr == nil {
		updated.LatestSQLExecutionPlan = lpl
	}
	slice := []model.ChangeRequest{updated}
	if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr == nil {
		updated = slice[0]
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit cancel scheduled execution tx: %w", err)
	}
	return updated, nil
}

func verifyMaintenanceWindowForScheduleTx(
	ctx context.Context,
	tx *sql.Tx,
	windowID uint64,
	targetTime time.Time,
	changeScope model.ScopeTuple,
	targetScope model.ScopeTuple,
	enforceCallerScope bool,
) error {
	query := `
		SELECT id, window_kind, scope_environment_id, scope_owner_id, team_id, resource_id,
		       starts_at, ends_at, cancelled_at
		FROM governance_windows
		WHERE id = ?
	`
	args := []any{windowID}
	if enforceCallerScope {
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "scope_environment_id", "scope_owner_id", "team_id"); restricted {
			query += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
	}
	query += " FOR SHARE"

	var (
		id             uint64
		kind           string
		envID, ownerID sql.Null[uint64]
		teamID, resID  sql.Null[uint64]
		startsAt       time.Time
		endsAt         time.Time
		cancelledAt    sql.NullTime
	)
	if err := tx.QueryRowContext(ctx, query, args...).Scan(
		&id, &kind, &envID, &ownerID, &teamID, &resID,
		&startsAt, &endsAt, &cancelledAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrGovernanceWindowNotFound
		}
		return fmt.Errorf("load maintenance window %d: %w", windowID, err)
	}
	if kind != model.GovernanceWindowKindMaintenance {
		return fmt.Errorf("%w: scheduledWindowId must reference a maintenance_window", service.ErrValidationFailed)
	}
	if cancelledAt.Valid {
		return service.ErrGovernanceWindowAlreadyCancelled
	}
	ts := targetTime.UTC()
	if ts.Before(startsAt.UTC()) || !ts.Before(endsAt.UTC()) {
		return fmt.Errorf("%w: scheduledExecuteAt must fall within the bound maintenance window [startsAt, endsAt)", service.ErrValidationFailed)
	}
	winScope := model.ScopeTuple{
		EnvironmentID: nullUint64ToPtr(envID),
		OwnerID:       nullUint64ToPtr(ownerID),
		TeamID:        nullUint64ToPtr(teamID),
		ResourceID:    nullUint64ToPtr(resID),
	}
	if !model.FreezeBlocksScope(winScope, changeScope) || !model.FreezeBlocksScope(winScope, targetScope) {
		return fmt.Errorf("%w: maintenance window scope does not cover the target change scope", service.ErrValidationFailed)
	}
	return nil
}

// --- HA ScheduledChangeExecWorker Repository Methods ---

func (r *SQLExecRepository) ClaimNextDueScheduledChange(
	ctx context.Context,
	leaseToken string,
	leaseTTL time.Duration,
	now time.Time,
) (*service.ScheduledChangeCandidate, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin claim scheduled change tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_ = now

	leaseMicros := leaseTTL.Microseconds()
	if leaseMicros <= 0 {
		leaseMicros = (90 * time.Second).Microseconds()
	}

	var (
		cand        service.ScheduledChangeCandidate
		schedWinID  sql.Null[uint64]
		schedByID   sql.Null[uint64]
		proofRef    sql.NullString
		expectedSHA sql.NullString
		resID       sql.Null[uint64]
		planResID   sql.Null[uint64]
		planBounds  []byte
	)
	err = tx.QueryRowContext(ctx, `
		SELECT c.id, c.change_key, c.title, c.scheduled_execute_at, c.scheduled_window_id,
		       c.scheduled_by_user_id, c.scheduled_step_up_proof_ref, c.scheduled_expected_plan_sha256,
		       c.resource_id, p.target_resource_id, p.bounds_json
		FROM change_requests c
		LEFT JOIN change_sql_execution_plans p ON p.id = c.approved_sql_execution_plan_id
		WHERE c.schedule_status = 'armed'
		  AND c.scheduled_execute_at <= UTC_TIMESTAMP(6)
		  AND (c.scheduled_lease_expires_at IS NULL OR c.scheduled_lease_expires_at <= UTC_TIMESTAMP(6))
		ORDER BY c.scheduled_execute_at ASC, c.id ASC
		LIMIT 1
		FOR UPDATE OF c SKIP LOCKED
	`).Scan(
		&cand.ChangeID, &cand.ChangeKey, &cand.ChangeTitle, &cand.ScheduledExecuteAt, &schedWinID,
		&schedByID, &proofRef, &expectedSHA, &resID, &planResID, &planBounds,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("claim due scheduled change: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE change_requests
		SET scheduled_lease_token = ?,
		    scheduled_lease_expires_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? MICROSECOND)
		WHERE id = ? AND schedule_status = 'armed'
	`, leaseToken, leaseMicros, cand.ChangeID); err != nil {
		return nil, fmt.Errorf("lease due scheduled change %d: %w", cand.ChangeID, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim scheduled change tx: %w", err)
	}

	cand.LeaseToken = leaseToken
	cand.ScheduledExecuteAt = cand.ScheduledExecuteAt.UTC()
	cand.ScheduledWindowID = nullUint64ToPtr(schedWinID)
	cand.ScheduledByUserID = nullUint64ToPtr(schedByID)
	cand.ScheduledStepUpProofRef = proofRef.String
	cand.ScheduledExpectedPlanSHA = expectedSHA.String
	if planResID.Valid {
		v := planResID.V
		cand.TargetResourceID = &v
	} else {
		cand.TargetResourceID = nullUint64ToPtr(resID)
	}
	cand.MaxLagMs = 5000
	if len(planBounds) > 0 {
		var bounds model.SQLExecPlanBounds
		if decodeErr := unmarshalJSONStrictOrLoose(planBounds, &bounds); decodeErr == nil && bounds.MaxLagMs > 0 {
			cand.MaxLagMs = int64(bounds.MaxLagMs)
		}
	}
	return &cand, nil
}

func (r *SQLExecRepository) EvaluateScheduledPreDispatchSafety(
	ctx context.Context,
	cand service.ScheduledChangeCandidate,
	now time.Time,
) (service.ScheduledChangePreDispatchCheck, error) {
	unscopedCtx := model.WithAccessScope(ctx, model.UnrestrictedAccessScope())
	tx, err := r.db.BeginTx(unscopedCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, fmt.Errorf("begin scheduled pre-dispatch check tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_ = now

	dbNow, err := queryDBUTCNowTx(unscopedCtx, tx)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, err
	}

	cur, storedHash, err := scanChangeRequest(tx.QueryRowContext(unscopedCtx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, cand.ChangeID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ScheduledChangePreDispatchCheck{InvalidReason: "change_not_found"}, nil
		}
		return service.ScheduledChangePreDispatchCheck{}, err
	}
	if cur.Status != model.ChangeStatusApproved || cur.ExecutionKind != model.ChangeExecutionKindManagedSQL {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "change_no_longer_approved"}, nil
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "change_spec_changed"}, nil
	}
	if cur.ApprovalExpiresAt == nil || !cur.ApprovalExpiresAt.UTC().After(dbNow) {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "approval_expired"}, nil
	}
	if cur.ApprovedSQLPrecheckID == nil || cur.ApprovedSQLExecutionPlanID == nil {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "approved_plan_missing"}, nil
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(unscopedCtx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ? and p.change_request_id = ?
	`, *cur.ApprovedSQLExecutionPlanID, cur.ID))
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "approved_plan_missing"}, nil
	}
	if !strings.EqualFold(plan.PlanSHA256, cand.ScheduledExpectedPlanSHA) ||
		plan.PrecheckID != *cur.ApprovedSQLPrecheckID ||
		plan.ChangeSpecSHA256 != cur.SpecSHA256 {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "plan_mismatch"}, nil
	}
	if plan.ExternalAudit != nil && plan.ExternalAudit.Verdict == "reject" {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "plan_rejected"}, nil
	}
	liveRes, _, err := verifyScopedLiveTargetAndCredTx(unscopedCtx, tx, plan, plan.ExecCredentialPolicyVersion, false)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "target_or_credential_drifted"}, nil
	}
	if (isProdOrGlobalTier(cur.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)) && !hasVerifiedStepUpProof(cand.ScheduledStepUpProofRef) {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: "step_up_proof_required"}, nil
	}

	targetEnvID := liveRes.EnvironmentID
	targetResID := liveRes.ResourceID
	targetScope := model.ScopeTuple{
		EnvironmentID: &targetEnvID,
		OwnerID:       liveRes.OwnerID,
		TeamID:        liveRes.OwningTeamID,
		ResourceID:    &targetResID,
	}
	var scheduledByUserID uint64
	if cur.ScheduledExecution != nil && cur.ScheduledExecution.ScheduledByUserID != nil {
		scheduledByUserID = *cur.ScheduledExecution.ScheduledByUserID
	} else if cand.ScheduledByUserID != nil {
		scheduledByUserID = *cand.ScheduledByUserID
	}
	if invalidReason, err := verifyScheduledOperatorAuthorityTx(
		unscopedCtx,
		tx,
		scheduledByUserID,
		cur.Scope(),
		targetScope,
		cur.EnvironmentTier,
		&liveRes.EnvironmentTier,
	); err != nil {
		return service.ScheduledChangePreDispatchCheck{}, err
	} else if invalidReason != "" {
		return service.ScheduledChangePreDispatchCheck{InvalidReason: invalidReason}, nil
	}
	if cand.ScheduledWindowID != nil {
		if wErr := verifyMaintenanceWindowForScheduleTx(unscopedCtx, tx, *cand.ScheduledWindowID, dbNow, cur.Scope(), targetScope, false); wErr != nil {
			return service.ScheduledChangePreDispatchCheck{InvalidReason: "maintenance_window_expired_or_cancelled"}, nil
		}
	}

	// 1. Active blocking change freeze check.
	freezes, err := listActiveChangeFreezesForShareTx(unscopedCtx, tx)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, err
	}
	blocking := mergeBlockingFreezes(
		findBlockingChangeFreezes(freezes, cur.Scope()),
		findBlockingChangeFreezes(freezes, targetScope),
	)
	if len(blocking) > 0 {
		return service.ScheduledChangePreDispatchCheck{FreezeBlocked: true}, nil
	}

	// 2. Recent diagnostic snapshot lag / lock contention check (within 30m).
	// Fail-honest: never swallow diagnostic read errors as "healthy/unconfigured".
	diagState, err := getLatestDiagnosticStateForPreflightQ(unscopedCtx, tx, targetResID)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, fmt.Errorf("read scheduled target diagnostics state: %w", err)
	}
	if diagState.Configured && diagState.Enabled && !diagState.EndpointDrift && diagState.HasSnapshot {
		age := dbNow.Sub(diagState.CapturedAt.UTC())
		if age >= -time.Minute && age <= model.PreflightSnapshotMaxFreshness {
			maxLag := cand.MaxLagMs
			if maxLag <= 0 {
				maxLag = 5000
			}
			if diagState.ReplicationLagMs != nil && *diagState.ReplicationLagMs >= maxLag {
				return service.ScheduledChangePreDispatchCheck{
					LagBlocked: true,
					LagDetail:  fmt.Sprintf("Target replication lag (%dms) exceeded threshold (%dms)", *diagState.ReplicationLagMs, maxLag),
				}, nil
			}
			if diagState.BlockedSessions != nil && *diagState.BlockedSessions >= 5 {
				return service.ScheduledChangePreDispatchCheck{
					LagBlocked: true,
					LagDetail:  fmt.Sprintf("Target critical lock contention (%d blocked sessions) held scheduled execution", *diagState.BlockedSessions),
				}, nil
			}
			if diagState.Status == model.DBDiagStatusCritical {
				return service.ScheduledChangePreDispatchCheck{
					LagBlocked: true,
					LagDetail:  "Target diagnostic status is critical; scheduled execution held",
				}, nil
			}
		}
	}

	// 3. Active cluster maintenance lock or conflicting SQL execution on target or cluster peers.
	// Fail-honest: never discard cluster scope lookup or overflow errors.
	clusterScope, err := ResolveClusterMaintenanceScopeTx(unscopedCtx, tx, targetResID)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, fmt.Errorf("resolve scheduled cluster scope: %w", err)
	}
	lockStatus, err := queryClusterMaintenanceLockStatusQ(unscopedCtx, tx, targetResID, cur.ID)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, fmt.Errorf("read scheduled cluster maintenance lock: %w", err)
	}
	if lockStatus.Locked {
		return service.ScheduledChangePreDispatchCheck{BusyBlocked: true}, nil
	}
	conflicts, err := listActiveExecutionConflictsForResourcesQ(unscopedCtx, tx, cur.ID, clusterScope.MemberResourceIDs)
	if err != nil {
		return service.ScheduledChangePreDispatchCheck{}, err
	}
	if len(conflicts) > 0 {
		return service.ScheduledChangePreDispatchCheck{BusyBlocked: true}, nil
	}

	return service.ScheduledChangePreDispatchCheck{}, nil
}

func (r *SQLExecRepository) MarkScheduledChangeHeldOrCancelledWithAudit(
	ctx context.Context,
	cand service.ScheduledChangeCandidate,
	nextStatus, reason string,
	now time.Time,
) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin mark scheduled change held tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_ = now

	var curVersion uint64
	var curTitle, curRisk string
	var owningTeamID, resID sql.Null[uint64]
	if err := tx.QueryRowContext(ctx, `
		SELECT version, title, risk_level, owning_team_id, resource_id
		FROM change_requests
		WHERE id = ?
		  AND schedule_status = 'armed'
		  AND scheduled_lease_token = ?
		  AND scheduled_lease_expires_at > UTC_TIMESTAMP(6)
		FOR UPDATE
	`, cand.ChangeID, cand.LeaseToken).Scan(&curVersion, &curTitle, &curRisk, &owningTeamID, &resID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // lease lost, expired, or concurrently modified
		}
		return err
	}

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return err
	}
	nowStr := formatMySQLUTC(dbNow)
	nextVer := curVersion + 1
	clearProof := nextStatus == model.ChangeScheduleStatusCancelled
	if clearProof {
		if _, err := tx.ExecContext(ctx, `
			UPDATE change_requests
			SET schedule_status = ?,
			    schedule_status_reason = ?,
			    scheduled_step_up_proof_ref = NULL,
			    scheduled_lease_token = NULL,
			    scheduled_lease_expires_at = NULL,
			    version = ?,
			    updated_at = ?
			WHERE id = ? AND scheduled_lease_token = ?
		`, nextStatus, reason, nextVer, nowStr, cand.ChangeID, cand.LeaseToken); err != nil {
			return fmt.Errorf("mark scheduled change cancelled: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE change_requests
			SET schedule_status = ?,
			    schedule_status_reason = ?,
			    scheduled_lease_token = NULL,
			    scheduled_lease_expires_at = NULL,
			    version = ?,
			    updated_at = ?
			WHERE id = ? AND scheduled_lease_token = ?
		`, nextStatus, reason, nextVer, nowStr, cand.ChangeID, cand.LeaseToken); err != nil {
			return fmt.Errorf("mark scheduled change held: %w", err)
		}
	}

	var actorID uint64
	if cand.ScheduledByUserID != nil {
		actorID = *cand.ScheduledByUserID
	}
	targetResPtr := nullUint64ToPtr(resID)
	auditChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cand.ChangeID},
		{Field: "change.scheduleStatus", Operation: model.AuditChangeUpdate, Before: model.ChangeScheduleStatusArmed, After: nextStatus},
		{Field: "change.scheduleReason", Operation: model.AuditChangeAdd, After: reason},
	}
	if actorID > 0 {
		if err := insertOperationalAuditTx(ctx, tx, actorID, targetResPtr, "change.schedule_held", auditChanges); err != nil {
			return err
		}
	}
	var actorPtr *uint64
	if actorID > 0 {
		a := actorID
		actorPtr = &a
	}
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeScheduleHeld,
		OccurredAt:       dbNow,
		ActorUserID:      actorPtr,
		TargetResourceID: targetResPtr,
		EntityType:       "change_request",
		EntityID:         cand.ChangeID,
		EntityKey:        cand.ChangeKey,
		EntityVersion:    nextVer,
		Title:            curTitle,
		Status:           nextStatus,
		RiskLevel:        curRisk,
		ScheduleStatus:   nextStatus,
		ScheduleReason:   reason,
		ConsolePath:      fmt.Sprintf("/changes/%d", cand.ChangeID),
	})
	if err != nil {
		return err
	}
	dedupeKey := fmt.Sprintf("change:%d:schedule_held:v%d", cand.ChangeID, nextVer)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeScheduleHeld, cand.ChangeID, nextVer, dedupeKey, nullUint64ToPtr(owningTeamID), payloadJSON); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *SQLExecRepository) AdmitScheduledExecutionWithAudit(
	ctx context.Context,
	cand service.ScheduledChangeCandidate,
	now time.Time,
) (model.ChangeSQLExecution, error) {
	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		res, err := r.admitScheduledExecutionWithAuditOnce(ctx, cand, now)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return res, err
	}
	return model.ChangeSQLExecution{}, service.ErrSQLExecTargetBusy
}

func (r *SQLExecRepository) admitScheduledExecutionWithAuditOnce(
	ctx context.Context,
	cand service.ScheduledChangeCandidate,
	now time.Time,
) (model.ChangeSQLExecution, error) {
	unscopedCtx := model.WithAccessScope(ctx, model.UnrestrictedAccessScope())
	tx, err := r.db.BeginTx(unscopedCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin admit scheduled execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_ = now

	var (
		schedStatus     string
		schedExecuteAt  sql.NullTime
		schedWindowID   sql.Null[uint64]
		leaseTokenNull  sql.NullString
		leaseExpiresAt  sql.NullTime
		schedByID       sql.Null[uint64]
		proofRef        sql.NullString
		expectedPlanSHA sql.NullString
	)
	if err := tx.QueryRowContext(unscopedCtx, `
		SELECT schedule_status, scheduled_execute_at, scheduled_window_id,
		       scheduled_lease_token, scheduled_lease_expires_at,
		       scheduled_by_user_id, scheduled_step_up_proof_ref, scheduled_expected_plan_sha256
		FROM change_requests
		WHERE id = ?
		FOR UPDATE
	`, cand.ChangeID).Scan(
		&schedStatus, &schedExecuteAt, &schedWindowID,
		&leaseTokenNull, &leaseExpiresAt,
		&schedByID, &proofRef, &expectedPlanSHA,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecution{}, service.ErrChangeRequestNotFound
		}
		return model.ChangeSQLExecution{}, err
	}
	if schedStatus != model.ChangeScheduleStatusArmed || !leaseTokenNull.Valid || leaseTokenNull.String != cand.LeaseToken {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	if !schedByID.Valid || schedByID.V == 0 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	cur, storedHash, err := scanChangeRequest(tx.QueryRowContext(unscopedCtx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, cand.ChangeID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if cur.ExecutionKind != model.ChangeExecutionKindManagedSQL || cur.Status != model.ChangeStatusApproved {
		return model.ChangeSQLExecution{}, service.ErrChangeInvalidTransition
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return model.ChangeSQLExecution{}, service.ErrChangeSpecChanged
	}
	if cur.ApprovedSQLPrecheckID == nil || cur.ApprovedSQLExecutionPlanID == nil {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(unscopedCtx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ? and p.change_request_id = ?
		for share
	`, *cur.ApprovedSQLExecutionPlanID, cur.ID))
	if err != nil {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}
	if !strings.EqualFold(plan.PlanSHA256, expectedPlanSHA.String) ||
		plan.PrecheckID != *cur.ApprovedSQLPrecheckID ||
		plan.ChangeSpecSHA256 != cur.SpecSHA256 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}
	if plan.ExternalAudit != nil && plan.ExternalAudit.Verdict == "reject" {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanRejected
	}

	// Discover target + full connected cluster component, lock all resource
	// rows in deterministic ascending ID order, and re-verify component
	// stability under those locks before reading live target state or checking
	// cluster maintenance locks.
	clusterScope, err := resolveAndLockClusterScopeTx(unscopedCtx, tx, plan.TargetResourceID)
	if err != nil {
		if errors.Is(err, errClusterScopeChanged) {
			return model.ChangeSQLExecution{}, err
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("resolve cluster maintenance scope in scheduled admission tx: %w", err)
	}

	// Sample fresh DB UTC clock AFTER acquiring FOR UPDATE locks on
	// change_requests and all cluster resource rows so wait delays cannot
	// allow dispatch after lease expiry, approval expiry, or window close.
	dbNow, err := queryDBUTCNowTx(unscopedCtx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if !leaseExpiresAt.Valid || !leaseExpiresAt.Time.UTC().After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	if !schedExecuteAt.Valid || schedExecuteAt.Time.UTC().After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}
	if cur.ApprovalExpiresAt == nil || !cur.ApprovalExpiresAt.UTC().After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrChangeApprovalExpired
	}

	liveRes, _, err := verifyScopedLiveTargetAndCredTx(unscopedCtx, tx, plan, plan.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if (isProdOrGlobalTier(cur.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier)) && !hasVerifiedStepUpProof(proofRef.String) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecStepUpRequired
	}

	targetEnvID := liveRes.EnvironmentID
	targetResID := liveRes.ResourceID
	targetScope := model.ScopeTuple{
		EnvironmentID: &targetEnvID,
		OwnerID:       liveRes.OwnerID,
		TeamID:        liveRes.OwningTeamID,
		ResourceID:    &targetResID,
	}
	if invalidReason, err := verifyScheduledOperatorAuthorityTx(
		unscopedCtx,
		tx,
		schedByID.V,
		cur.Scope(),
		targetScope,
		cur.EnvironmentTier,
		&liveRes.EnvironmentTier,
	); err != nil {
		return model.ChangeSQLExecution{}, err
	} else if invalidReason != "" {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w (%s)", service.ErrScheduledOperatorRevoked, invalidReason)
	}

	// Re-validate bound maintenance window against fresh dbNow under FOR SHARE.
	if cand.ScheduledWindowID != nil && (!schedWindowID.Valid || schedWindowID.V != *cand.ScheduledWindowID) {
		return model.ChangeSQLExecution{}, service.ErrScheduledWindowInvalid
	}
	if schedWindowID.Valid && schedWindowID.V > 0 {
		if wErr := verifyMaintenanceWindowForScheduleTx(unscopedCtx, tx, schedWindowID.V, dbNow, cur.Scope(), targetScope, false); wErr != nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: %v", service.ErrScheduledWindowInvalid, wErr)
		}
	}

	freezes, err := listActiveChangeFreezesForShareTx(unscopedCtx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if len(mergeBlockingFreezes(findBlockingChangeFreezes(freezes, cur.Scope()), findBlockingChangeFreezes(freezes, targetScope))) > 0 {
		return model.ChangeSQLExecution{}, service.ErrChangeFreezeActive
	}

	// Serialized cluster-wide maintenance mutex + active execution re-check under locked resource rows.
	if err := checkClusterMaintenanceLockConflictTx(unscopedCtx, tx, clusterScope, 0, cur.ID); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	nextVersion := cur.Version + 1
	dbNowStr := formatMySQLUTC(dbNow)
	if _, err := tx.ExecContext(unscopedCtx, `
		UPDATE change_requests
		SET status = 'executing',
		    schedule_status = 'dispatched',
		    schedule_status_reason = NULL,
		    scheduled_lease_token = NULL,
		    scheduled_lease_expires_at = NULL,
		    started_at = ?,
		    version = ?,
		    updated_at = ?
		WHERE id = ?
	`, dbNowStr, nextVersion, dbNowStr, cur.ID); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("transition scheduled change to executing: %w", err)
	}

	canonicalKey := model.CanonicalDBLockKey(plan.PhysicalEngine, plan.DatabaseName, plan.SchemaName)
	tmpKey := newTempEntityKey("TMPSQLEXEC")
	insRes, err := tx.ExecContext(unscopedCtx, `
		insert into change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, step_up_proof_ref,
			version, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, tmpKey, cur.ID, plan.ID, plan.PrecheckID, plan.TargetResourceID,
		canonicalKey, plan.ExecCredentialID, plan.ExecCredentialPolicyVersion,
		plan.PhysicalEngine, plan.ExecutionMode, schedByID.V, proofRef.String,
		dbNowStr, dbNowStr)
	if err != nil {
		if mapped := classifySQLExecInsertError(err); mapped != nil {
			return model.ChangeSQLExecution{}, mapped
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("insert scheduled sql execution: %w", err)
	}
	execID64, err := insRes.LastInsertId()
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	execID := uint64(execID64)
	execKey := fmt.Sprintf("SQLEXEC-%06d", execID)
	if _, err := tx.ExecContext(unscopedCtx, `update change_sql_executions set execution_key = ? where id = ?`, execKey, execID); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := insertClusterMaintenanceLockTx(unscopedCtx, tx, clusterScope, execID, cur.ID, plan.TargetResourceID, plan.ExecutionMode, dbNowStr); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if len(plan.RenderedSteps) == 0 {
		if _, err := tx.ExecContext(unscopedCtx, `
			insert into change_sql_execution_steps (
				execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
			) values (?, 1, 1, ?, 'pending', ?, ?)
		`, execID, plan.ExecutionMode, dbNowStr, dbNowStr); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	} else {
		for i, st := range plan.RenderedSteps {
			ord := st.Ordinal
			if ord <= 0 {
				ord = i + 1
			}
			stepKind := st.DDLSubKind
			if stepKind == "" {
				stepKind = st.Kind
			}
			if stepKind == "" {
				stepKind = plan.ExecutionMode
			}
			if len(stepKind) > 32 {
				stepKind = stepKind[:32]
			}
			if _, err := tx.ExecContext(unscopedCtx, `
				insert into change_sql_execution_steps (
					execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
				) values (?, ?, 1, ?, 'pending', ?, ?)
			`, execID, ord, stepKind, dbNowStr, dbNowStr); err != nil {
				return model.ChangeSQLExecution{}, err
			}
		}
	}

	actorID := schedByID.V
	dispChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.scheduleStatus", Operation: model.AuditChangeUpdate, Before: model.ChangeScheduleStatusArmed, After: model.ChangeScheduleStatusDispatched},
		{Field: "execution.id", Operation: model.AuditChangeAdd, After: execID},
		{Field: "execution.key", Operation: model.AuditChangeAdd, After: execKey},
	}
	if err := insertOperationalAuditTx(unscopedCtx, tx, actorID, &targetResID, "change.scheduled_dispatched", dispChanges); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	startChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusExecuting},
		{Field: "execution.id", Operation: model.AuditChangeAdd, After: execID},
		{Field: "execution.key", Operation: model.AuditChangeAdd, After: execKey},
	}
	if err := insertOperationalAuditTx(unscopedCtx, tx, actorID, &targetResID, "change.started", startChanges); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	startPayload, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeStarted,
		OccurredAt:       dbNow,
		ActorUserID:      &actorID,
		TargetResourceID: &targetResID,
		EntityType:       "change_request",
		EntityID:         cur.ID,
		EntityKey:        cur.ChangeKey,
		Title:            cur.Title,
		Status:           model.ChangeStatusExecuting,
		RiskLevel:        cur.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
	})
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := insertOutboxEventWithTypeTx(unscopedCtx, tx, "change_request", model.WebhookEventChangeStarted, cur.ID, nextVersion, fmt.Sprintf("change:%d:started:v%d", cur.ID, nextVersion), cur.OwningTeamID, startPayload); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	saved, err := scanSQLExec(tx.QueryRowContext(unscopedCtx, `select `+sqlExecSelectCols+` from change_sql_executions e where e.id = ?`, execID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	steps, err := loadSQLExecSteps(unscopedCtx, tx, execID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	saved.Steps = steps
	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit admit scheduled execution tx: %w", err)
	}
	return saved, nil
}

func deduplicateAndSortResourceIDs(targetID uint64, peers []uint64) []uint64 {
	seen := make(map[uint64]struct{}, len(peers)+1)
	out := make([]uint64, 0, len(peers)+1)
	if targetID > 0 {
		seen[targetID] = struct{}{}
		out = append(out, targetID)
	}
	for _, id := range peers {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func lockResourcesAscendingForUpdateTx(ctx context.Context, tx *sql.Tx, resourceIDs []uint64) error {
	if len(resourceIDs) == 0 {
		return nil
	}
	args := make([]any, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM resources
		WHERE id IN (`+buildInClause(len(resourceIDs))+`)
		ORDER BY id ASC
		FOR UPDATE
	`, args...)
	if err != nil {
		return fmt.Errorf("lock cluster resources for update: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func enforceCancelScheduledLiveTargetMFATx(ctx context.Context, tx *sql.Tx, cur model.ChangeRequest) error {
	var (
		liveTier sql.NullString
		qErr     error
	)
	switch {
	case cur.ResourceID != nil && *cur.ResourceID > 0:
		qErr = tx.QueryRowContext(ctx, `
			SELECT e.tier
			FROM resources r
			JOIN environments e ON e.id = r.environment_id
			WHERE r.id = ?
			FOR SHARE OF r
		`, *cur.ResourceID).Scan(&liveTier)
	case cur.ApprovedSQLExecutionPlanID != nil && *cur.ApprovedSQLExecutionPlanID > 0:
		qErr = tx.QueryRowContext(ctx, `
			SELECT e.tier
			FROM change_sql_execution_plans p
			JOIN resources r ON r.id = p.target_resource_id
			JOIN environments e ON e.id = r.environment_id
			WHERE p.id = ? AND p.change_request_id = ?
			FOR SHARE OF r
		`, *cur.ApprovedSQLExecutionPlanID, cur.ID).Scan(&liveTier)
	default:
		return nil
	}
	if qErr != nil {
		if errors.Is(qErr, sql.ErrNoRows) {
			return service.RequireMFAForProductionTier(ctx, nil)
		}
		return fmt.Errorf("read live target tier before cancel scheduled execution: %w", qErr)
	}
	var liveTierPtr *string
	if liveTier.Valid {
		if trimmed := strings.ToLower(strings.TrimSpace(liveTier.String)); trimmed != "" {
			liveTierPtr = &trimmed
		}
	}
	return service.RequireMFAForProductionTier(ctx, liveTierPtr)
}

func verifyScheduledOperatorAuthorityTx(
	ctx context.Context,
	tx *sql.Tx,
	userID uint64,
	changeScope model.ScopeTuple,
	targetScope model.ScopeTuple,
	changeEnvTier *string,
	liveTargetEnvTier *string,
) (string, error) {
	if userID == 0 {
		return "scheduler_revoked", nil
	}
	var (
		isActiveInt int
		roleName    string
		accessMode  string
		mfaInt      int
		reqAdmins   int
		reqProd     int
		reqAll      int
	)
	err := tx.QueryRowContext(ctx, `
		SELECT u.is_active, r.name, u.access_mode,
		       COALESCE(m.enabled, 0),
		       COALESCE(sp.require_mfa_for_admins, 0),
		       COALESCE(sp.require_mfa_for_production_access, 0),
		       COALESCE(sp.require_mfa_for_all_users, 0)
		FROM users u
		JOIN roles r ON r.id = u.role_id
		LEFT JOIN user_mfa_totp m ON m.user_id = u.id
		LEFT JOIN security_policies sp ON sp.id = 1
		WHERE u.id = ?
		FOR SHARE OF u
	`, userID).Scan(
		&isActiveInt,
		&roleName,
		&accessMode,
		&mfaInt,
		&reqAdmins,
		&reqProd,
		&reqAll,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "scheduler_revoked", nil
		}
		return "", fmt.Errorf("read scheduled operator authority: %w", err)
	}

	roleName = strings.ToLower(strings.TrimSpace(roleName))
	if isActiveInt == 0 || (roleName != "admin" && roleName != "editor") {
		return "scheduler_revoked", nil
	}

	mfaEnabled := mfaInt != 0
	if !mfaEnabled {
		if reqAll != 0 || (reqAdmins != 0 && roleName == "admin") {
			return "scheduler_mfa_required", nil
		}
		if reqProd != 0 && (isProdOrGlobalTier(changeEnvTier) || isProdOrGlobalTier(liveTargetEnvTier)) {
			return "scheduler_mfa_required", nil
		}
	}

	if roleName != "admin" && !strings.EqualFold(strings.TrimSpace(accessMode), model.AccessModeGlobal) {
		scope, sErr := loadUserAccessScopeTx(ctx, tx, userID)
		if sErr != nil {
			return "", sErr
		}
		// Change requests authorize via denormalized (env, owner, owning_team),
		// matching lockScopedChangeRequestTx; live target resources authorize
		// strictly via ResourceSQLPredicate over (environment_id, owner_id)
		// without granting access by owning team membership alone.
		if !scope.AllowsDenormalizedScope(changeScope.EnvironmentID, changeScope.OwnerID, changeScope.TeamID) ||
			!scope.AllowsDenormalizedScope(targetScope.EnvironmentID, targetScope.OwnerID, nil) {
			return "scheduler_scope_revoked", nil
		}
	}

	return "", nil
}

func unmarshalJSONStrictOrLoose(raw []byte, dst any) error {
	return json.Unmarshal(raw, dst)
}

var (
	_ service.SQLExecScheduleRepository     = (*SQLExecRepository)(nil)
	_ service.ScheduledChangeExecRepository = (*SQLExecRepository)(nil)
)
