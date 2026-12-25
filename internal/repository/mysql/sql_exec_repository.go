package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// SQLExecRepository manages atomic admission, HA worker FOR UPDATE SKIP LOCKED
// leasing, lease renewal, lease-fenced finalization, expired-lease unknown
// sweeping, and audited admin reconciliation for change_sql_executions.
type SQLExecRepository struct {
	db               *sql.DB
	onSweptUnknown   func(engine, executionMode string, isRollback bool)
	onRolloutOutcome func(outcome string)
}

// NewSQLExecRepository constructs a MySQL-backed SQLExecRepository.
func NewSQLExecRepository(db *sql.DB) *SQLExecRepository {
	return &SQLExecRepository{db: db}
}

// WithSweptUnknownObserver registers a zero-DB-scrape callback invoked when
// SweepExpiredRunningExecutions reaps an expired lease strictly to 'unknown'.
func (r *SQLExecRepository) WithSweptUnknownObserver(fn func(engine, executionMode string, isRollback bool)) *SQLExecRepository {
	if r != nil {
		r.onSweptUnknown = fn
	}
	return r
}

// WithRolloutOutcomeObserver registers a zero-DB-scrape callback invoked
// post-commit whenever a child execution fail-stops or completes its parent
// progressive SQL rollout run.
func (r *SQLExecRepository) WithRolloutOutcomeObserver(fn func(outcome string)) *SQLExecRepository {
	if r != nil {
		r.onRolloutOutcome = fn
	}
	return r
}

func (r *SQLExecRepository) notifySweptUnknown(engine, executionMode string, isRollback bool) {
	if r != nil && r.onSweptUnknown != nil {
		r.onSweptUnknown(engine, executionMode, isRollback)
	}
}

func (r *SQLExecRepository) notifyRolloutOutcome(outcome string) {
	if r != nil && r.onRolloutOutcome != nil && outcome != "" {
		r.onRolloutOutcome(outcome)
	}
}

const sqlExecSelectCols = `
	e.id, e.execution_key, e.change_request_id, e.plan_id, e.precheck_id,
	e.target_resource_id, e.canonical_db_key, e.status,
	e.exec_credential_id, e.exec_credential_policy_version, e.engine, e.execution_mode,
	e.initiated_by_user_id, e.worker_id, e.runner_id, e.attempt_epoch, e.progress_percent,
	e.rows_matched, e.rows_affected, e.current_batch, e.external_job_ref,
	e.recovery_coords_json, e.throttle_state_json, e.control_signal, e.signal_seq, e.acked_signal_seq,
	e.reconciled_by_user_id, e.reconciled_at, e.reconciliation_note,
	e.error_code, e.error_summary, e.started_at, e.finished_at,
	e.version, e.created_at, e.updated_at
`

func (r *SQLExecRepository) GetAdmitPreflight(ctx context.Context, changeID uint64) (service.SQLExecAdmitPreflight, error) {
	query := `
		select c.id, c.status, c.execution_kind, env.tier, c.approved_sql_execution_plan_id,
		       coalesce(p.plan_sha256, ''), coalesce(p.target_environment_tier, ''),
		       coalesce(ex.status, '')
		from change_requests c
		left join environments env on env.id = c.scope_environment_id
		left join change_sql_execution_plans p on p.id = c.approved_sql_execution_plan_id
		left join change_sql_executions ex on ex.change_request_id = c.id
		where c.id = ?
	`
	args := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	var (
		out     service.SQLExecAdmitPreflight
		envTier sql.NullString
		planID  sql.Null[uint64]
	)
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&out.ChangeID, &out.ChangeStatus, &out.ExecutionKind, &envTier,
		&planID, &out.ApprovedPlanSHA256, &out.TargetEnvironmentTier, &out.ExecutionStatus,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.SQLExecAdmitPreflight{}, service.ErrChangeRequestNotFound
		}
		return service.SQLExecAdmitPreflight{}, fmt.Errorf("get sql execution admit preflight: %w", err)
	}
	out.ParentEnvironmentTier = nullStringToPtr(envTier)
	out.ApprovedPlanID = nullUint64ToPtr(planID)

	var rolloutProdCount int
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from sql_rollout_run_targets mine
		join sql_rollout_run_targets peer
		  on peer.rollout_run_id = mine.rollout_run_id
		 and peer.stage_ordinal = mine.stage_ordinal
		join change_requests pc on pc.id = peer.change_request_id
		left join environments penv on penv.id = pc.scope_environment_id
		left join resources pres on pres.id = peer.target_resource_id
		left join environments renv on renv.id = pres.environment_id
		where mine.change_request_id = ?
		  and (penv.tier is null or penv.tier = 'production' or renv.tier is null or renv.tier = 'production')
	`, changeID).Scan(&rolloutProdCount); err != nil {
		return service.SQLExecAdmitPreflight{}, fmt.Errorf("check rollout stage production tier: %w", err)
	}
	out.RolloutStageTouchesProduction = rolloutProdCount > 0
	return out, nil
}

func (r *SQLExecRepository) GetExecutionByChangeID(ctx context.Context, changeID uint64) (model.ChangeSQLExecution, *string, string, error) {
	query := `
		select ` + sqlExecSelectCols + `, env.tier, p.target_environment_tier
		from change_sql_executions e
		join change_requests c on c.id = e.change_request_id
		join change_sql_execution_plans p on p.id = e.plan_id
		left join environments env on env.id = c.scope_environment_id
		where e.change_request_id = ?
	`
	args := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	execItem, parentTier, targetTier, err := scanSQLExecWithTiers(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if _, pErr := r.GetAdmitPreflight(ctx, changeID); pErr != nil {
				return model.ChangeSQLExecution{}, nil, "", pErr
			}
			return model.ChangeSQLExecution{}, nil, "", service.ErrSQLExecNotFound
		}
		return model.ChangeSQLExecution{}, nil, "", fmt.Errorf("get sql execution: %w", err)
	}
	steps, err := loadSQLExecSteps(ctx, r.db, execItem.ID)
	if err != nil {
		return model.ChangeSQLExecution{}, nil, "", err
	}
	execItem.Steps = steps
	populateSQLExecRunnerToolVersion(ctx, r.db, &execItem)
	return execItem, parentTier, targetTier, nil
}

// AdmitExecutionWithAudit executes ALL admission guards and transitions parent
// change_requests approved -> executing + inserts change_sql_executions(queued)
// acquiring uk_cse_active_target_db inside ONE atomic READ COMMITTED TX.
func (r *SQLExecRepository) AdmitExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionAdmitRequest,
	stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		res, err := r.admitExecutionWithAuditOnce(ctx, actor, changeID, req, stepUpProofRef)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return res, err
	}
	return model.ChangeSQLExecution{}, service.ErrSQLExecTargetBusy
}

func (r *SQLExecRepository) admitExecutionWithAuditOnce(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionAdmitRequest,
	stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin admit sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	// Canonical lock order: if this change belongs to a progressive rollout run,
	// lock sql_rollout_runs FIRST and enforce stage/canary/fail-stop/whole-stage gates
	// before locking change_requests (prevents standalone POST /changes/{id}/execution bypass).
	rolloutRunID, rolloutStageOrd, rolloutLinked, err := lockParentRolloutForChangeTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	var rolloutGate rolloutGateInfo
	if rolloutLinked {
		rolloutGate, err = enforceRolloutAdmissionGateTx(ctx, tx, actor, rolloutRunID, changeID, dbNow)
		if err != nil {
			return model.ChangeSQLExecution{}, err
		}
		rolloutStageOrd = rolloutGate.StageOrd
	}

	cur, storedHash, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if cur.ExecutionKind != model.ChangeExecutionKindManagedSQL || cur.Status != model.ChangeStatusApproved {
		return model.ChangeSQLExecution{}, service.ErrChangeInvalidTransition
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return model.ChangeSQLExecution{}, service.ErrChangeSpecChanged
	}
	if cur.ApprovalExpiresAt != nil && !cur.ApprovalExpiresAt.UTC().After(dbNow) {
		return model.ChangeSQLExecution{}, service.ErrChangeApprovalExpired
	}
	if cur.ApprovedSQLPrecheckID == nil || cur.ApprovedSQLExecutionPlanID == nil {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}

	plan, err := scanSQLExecPlan(tx.QueryRowContext(ctx, `
		select `+sqlExecPlanSelectCols+`
		from change_sql_execution_plans p
		where p.id = ? and p.change_request_id = ?
		for share
	`, *cur.ApprovedSQLExecutionPlanID, cur.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
		}
		return model.ChangeSQLExecution{}, err
	}
	if !strings.EqualFold(plan.PlanSHA256, req.ExpectedPlanSHA256) ||
		plan.PrecheckID != *cur.ApprovedSQLPrecheckID ||
		plan.ChangeSpecSHA256 != cur.SpecSHA256 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}
	if rolloutLinked && !planMatchesRolloutBinding(
		rolloutGate.Binding,
		plan.OriginalSQLSHA256,
		plan.TargetResourceID,
		plan.PhysicalEngine,
		plan.DatabaseName,
		plan.SchemaName,
		plan.ExecCredentialID,
		plan.ExecutionMode,
	) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}
	if plan.ExternalAudit != nil && plan.ExternalAudit.Verdict == "reject" {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanRejected
	}

	var precheckSQLSHA string
	if err := tx.QueryRowContext(ctx, `
		select sql_sha256 from change_sql_prechecks where id = ? and change_request_id = ? for share
	`, plan.PrecheckID, cur.ID).Scan(&precheckSQLSHA); err != nil {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}
	if precheckSQLSHA != plan.OriginalSQLSHA256 {
		return model.ChangeSQLExecution{}, service.ErrSQLExecPlanMismatch
	}

	// Resolve full connected cluster component, acquire canonical InnoDB locks
	// in deterministic ascending resource ID order BEFORE FOR SHARE reads on
	// resources, and re-verify component stability under those locks.
	clusterScope, err := resolveAndLockClusterScopeTx(ctx, tx, plan.TargetResourceID)
	if err != nil {
		if errors.Is(err, errClusterScopeChanged) {
			return model.ChangeSQLExecution{}, err
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("resolve cluster maintenance scope: %w", err)
	}

	// Verify live scoped target CI and pinned execution credential under AccessScope + FOR SHARE.
	liveRes, _, err := verifyScopedLiveTargetAndCredTx(ctx, tx, plan, plan.ExecCredentialPolicyVersion, true)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	// Enforce cluster-wide maintenance mutex under locked component resources.
	if err := checkClusterMaintenanceLockConflictTx(ctx, tx, clusterScope, 0, cur.ID); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &liveRes.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if rolloutLinked && rolloutGate.StageTouchesProd {
		prodTier := model.EnvironmentTierProduction
		if err := service.RequireMFAForProductionTier(ctx, &prodTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	touchesProd := isProdOrGlobalTier(cur.EnvironmentTier) || isProdOrGlobalTier(&liveRes.EnvironmentTier) || (rolloutLinked && rolloutGate.StageTouchesProd)
	if (touchesProd || req.FreezeOverride) && !hasVerifiedStepUpProof(stepUpProofRef) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecStepUpRequired
	}

	freezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	targetEnvID := liveRes.EnvironmentID
	targetResID := liveRes.ResourceID
	targetScope := model.ScopeTuple{
		EnvironmentID: &targetEnvID,
		OwnerID:       liveRes.OwnerID,
		TeamID:        liveRes.OwningTeamID,
		ResourceID:    &targetResID,
	}
	blocking := mergeBlockingFreezes(
		findBlockingChangeFreezes(freezes, cur.Scope()),
		findBlockingChangeFreezes(freezes, targetScope),
	)

	var (
		usedOverride   bool
		overrideWinID  *uint64
		overrideByID   *uint64
		overrideReason *string
		overrideAt     *time.Time
	)
	if len(blocking) > 0 {
		if !req.FreezeOverride {
			return model.ChangeSQLExecution{}, service.ErrChangeFreezeActive
		}
		if actor.Role != "admin" {
			return model.ChangeSQLExecution{}, service.ErrQueryCredentialForbidden
		}
		if actor.ID == cur.RequesterUserID {
			return model.ChangeSQLExecution{}, service.ErrSelfApprovalForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.ChangeSQLExecution{}, err
		}
		for _, bw := range blocking {
			if !bw.AllowEmergencyOverride {
				return model.ChangeSQLExecution{}, service.ErrChangeFreezeOverrideDenied
			}
		}
		usedOverride = true
		wid := blocking[0].ID
		aid := actor.ID
		rsn := req.FreezeOverrideReason
		ts := dbNow
		overrideWinID = &wid
		overrideByID = &aid
		overrideReason = &rsn
		overrideAt = &ts
	}

	var overrideAtArg any
	if overrideAt != nil {
		overrideAtArg = formatMySQLUTC(*overrideAt)
	}
	nextVersion := cur.Version + 1
	dbNowStr := formatMySQLUTC(dbNow)
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'executing',
		    freeze_override = ?,
		    freeze_override_window_id = ?,
		    freeze_override_by_user_id = ?,
		    freeze_override_reason = ?,
		    freeze_override_at = ?,
		    schedule_status_reason = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then 'superseded_by_manual_admit' else schedule_status_reason end,
		    scheduled_step_up_proof_ref = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then NULL else scheduled_step_up_proof_ref end,
		    schedule_status = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then 'cancelled' else schedule_status end,
		    scheduled_lease_token = NULL,
		    scheduled_lease_expires_at = NULL,
		    started_at = ?,
		    version = ?,
		    updated_at = ?
		where id = ?
	`, boolToTinyInt(usedOverride), nullableUint64Ptr(overrideWinID), nullableUint64Ptr(overrideByID),
		nullableStringPtr(overrideReason), overrideAtArg, dbNowStr, nextVersion, dbNowStr, cur.ID); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("transition change request to executing: %w", err)
	}

	canonicalKey := model.CanonicalDBLockKey(plan.PhysicalEngine, plan.DatabaseName, plan.SchemaName)
	tmpKey := newTempEntityKey("TMPSQLEXEC")
	insRes, err := tx.ExecContext(ctx, `
		insert into change_sql_executions (
			execution_key, change_request_id, plan_id, precheck_id, target_resource_id,
			canonical_db_key, status, exec_credential_id, exec_credential_policy_version,
			engine, execution_mode, initiated_by_user_id, step_up_proof_ref,
			version, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, tmpKey, cur.ID, plan.ID, plan.PrecheckID, plan.TargetResourceID,
		canonicalKey, plan.ExecCredentialID, plan.ExecCredentialPolicyVersion,
		plan.PhysicalEngine, plan.ExecutionMode, actor.ID, stepUpProofRef,
		dbNowStr, dbNowStr)
	if err != nil {
		if mapped := classifySQLExecInsertError(err); mapped != nil {
			return model.ChangeSQLExecution{}, mapped
		}
		return model.ChangeSQLExecution{}, fmt.Errorf("insert change sql execution: %w", err)
	}
	execID64, err := insRes.LastInsertId()
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	execID := uint64(execID64)
	execKey := fmt.Sprintf("SQLEXEC-%06d", execID)
	if _, err := tx.ExecContext(ctx, `update change_sql_executions set execution_key = ? where id = ?`, execKey, execID); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := insertClusterMaintenanceLockTx(ctx, tx, clusterScope, execID, cur.ID, plan.TargetResourceID, plan.ExecutionMode, dbNowStr); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if len(plan.RenderedSteps) == 0 {
		if _, err := tx.ExecContext(ctx, `
			insert into change_sql_execution_steps (
				execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
			) values (?, 1, 1, ?, 'pending', ?, ?)
		`, execID, plan.ExecutionMode, dbNowStr, dbNowStr); err != nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("insert initial sql execution step: %w", err)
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
			if _, err := tx.ExecContext(ctx, `
				insert into change_sql_execution_steps (
					execution_id, step_ordinal, attempt_number, step_kind, status, created_at, updated_at
				) values (?, ?, 1, ?, 'pending', ?, ?)
			`, execID, ord, stepKind, dbNowStr, dbNowStr); err != nil {
				return model.ChangeSQLExecution{}, fmt.Errorf("insert sql execution step %d: %w", ord, err)
			}
		}
	}

	actorID := actor.ID
	if usedOverride {
		ovChanges := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
			{Field: "change.freezeOverrideWindowId", Operation: model.AuditChangeAdd, After: *overrideWinID},
			{Field: "change.freezeOverrideReason", Operation: model.AuditChangeAdd, After: *overrideReason},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.freeze_override", ovChanges); err != nil {
			return model.ChangeSQLExecution{}, err
		}
		ovPayload, pErr := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeFreezeOverride,
			OccurredAt:       dbNow,
			ActorUserID:      &actorID,
			TargetResourceID: &targetResID,
			EntityType:       "change_request",
			EntityID:         cur.ID,
			EntityKey:        cur.ChangeKey,
			Title:            cur.Title,
			Status:           model.ChangeStatusExecuting,
			RiskLevel:        cur.RiskLevel,
			FreezeOverride:   true,
			ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
		})
		if pErr != nil {
			return model.ChangeSQLExecution{}, pErr
		}
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeFreezeOverride, cur.ID, nextVersion, fmt.Sprintf("change:%d:freeze_override:v%d", cur.ID, nextVersion), cur.OwningTeamID, ovPayload); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}

	startChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusExecuting},
		{Field: "execution.id", Operation: model.AuditChangeAdd, After: execID},
		{Field: "execution.key", Operation: model.AuditChangeAdd, After: execKey},
		{Field: "execution.planId", Operation: model.AuditChangeAdd, After: plan.ID},
		{Field: "execution.mode", Operation: model.AuditChangeAdd, After: plan.ExecutionMode},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.started", startChanges); err != nil {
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
		FreezeOverride:   usedOverride,
		ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
	})
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeStarted, cur.ID, nextVersion, fmt.Sprintf("change:%d:started:v%d", cur.ID, nextVersion), cur.OwningTeamID, startPayload); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	if rolloutLinked {
		if err := markRolloutInProgressTx(ctx, tx, rolloutRunID, rolloutStageOrd, dbNow); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}

	saved, err := scanSQLExec(tx.QueryRowContext(ctx, `select `+sqlExecSelectCols+` from change_sql_executions e where e.id = ?`, execID))
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	steps, err := loadSQLExecSteps(ctx, tx, execID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	saved.Steps = steps

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit admit sql execution tx: %w", err)
	}
	if rolloutLinked {
		r.notifyRolloutOutcome("stage_executed")
	}
	return saved, nil
}

// ReconcileUnknownExecutionWithAudit settles an 'unknown' execution and its
// parent change_requests row atomically, releasing uk_cse_active_target_db and
// writing immutable audit + outbox evidence.
func (r *SQLExecRepository) ReconcileUnknownExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	finalOutcome, note, stepUpProofRef string,
) (model.ChangeSQLExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("begin reconcile sql execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	dbNowStr := formatMySQLUTC(dbNow)

	// Canonical lock order: lock parent sql_rollout_runs FIRST when linked.
	rolloutRunID, _, rolloutLinked, err := lockParentRolloutForChangeTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	curChange, _, err := lockScopedChangeRequestTx(ctx, tx, changeID)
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
	if curExec.Status != model.SQLExecStatusUnknown {
		return model.ChangeSQLExecution{}, service.ErrSQLExecInvalidState
	}

	var targetTier string
	_ = tx.QueryRowContext(ctx, `select target_environment_tier from change_sql_execution_plans where id = ?`, curExec.PlanID).Scan(&targetTier)
	if err := service.RequireMFAForProductionTier(ctx, curChange.EnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, &targetTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if (isProdOrGlobalTier(curChange.EnvironmentTier) || isProdOrGlobalTier(&targetTier)) && !hasVerifiedStepUpProof(stepUpProofRef) {
		return model.ChangeSQLExecution{}, service.ErrSQLExecStepUpRequired
	}

	progress := curExec.ProgressPercent
	rowsAffected := curExec.RowsAffected
	parentStatus := model.ChangeStatusFailed
	switch finalOutcome {
	case model.SQLExecStatusSucceeded:
		progress = 100.0
		rowsAffected = curExec.RowsAffected
		parentStatus = model.ChangeStatusCompleted
	case model.SQLExecStatusFailed:
		parentStatus = model.ChangeStatusFailed
		// Only single-tx DML guarantees 0 committed rows on failure; batched DML
		// must preserve already-committed earlier batches' rows_affected.
		if curExec.ExecutionMode == model.SQLExecModeDMLSingleTX {
			progress = 0.0
			rowsAffected = 0
		}
	case model.SQLExecStatusRolledBack:
		parentStatus = model.ChangeStatusRolledBack
		rowsAffected = curExec.RowsAffected
	}
	if _, err := tx.ExecContext(ctx, `
		update change_sql_executions
		set status = ?,
		    progress_percent = ?,
		    rows_affected = ?,
		    reconciled_by_user_id = ?,
		    reconciled_at = ?,
		    reconciliation_note = ?,
		    finished_at = ?,
		    version = version + 1,
		    updated_at = ?
		where id = ?
	`, finalOutcome, progress, rowsAffected, actor.ID, dbNowStr, note, dbNowStr, dbNowStr, curExec.ID); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("reconcile change_sql_executions: %w", err)
	}
	if err := releaseClusterMaintenanceLockTx(ctx, tx, curExec.ID); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	switch finalOutcome {
	case model.SQLExecStatusFailed:
		if curExec.ExecutionMode == model.SQLExecModeDMLSingleTX {
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = 'failed', rows_affected = 0, finished_at = ?, updated_at = ?
				where execution_id = ? and status = 'unknown'
			`, dbNowStr, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, fmt.Errorf("reconcile change_sql_execution_steps: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				update change_sql_execution_steps
				set status = 'failed', finished_at = ?, updated_at = ?
				where execution_id = ? and status = 'unknown'
			`, dbNowStr, dbNowStr, curExec.ID); err != nil {
				return model.ChangeSQLExecution{}, fmt.Errorf("reconcile change_sql_execution_steps: %w", err)
			}
		}
	case model.SQLExecStatusRolledBack:
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = case when step_kind = 'pg_local_rollback' then 'succeeded' else 'failed' end,
			    finished_at = ?,
			    updated_at = ?
			where execution_id = ? and status = 'unknown'
		`, dbNowStr, dbNowStr, curExec.ID); err != nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("reconcile change_sql_execution_steps: %w", err)
		}
	default:
		if _, err := tx.ExecContext(ctx, `
			update change_sql_execution_steps
			set status = ?, finished_at = ?, updated_at = ?
			where execution_id = ? and status = 'unknown'
		`, finalOutcome, dbNowStr, dbNowStr, curExec.ID); err != nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("reconcile change_sql_execution_steps: %w", err)
		}
	}

	nextChangeVer := curChange.Version + 1
	outcomeSummary := truncateUTF8Runes(
		fmt.Sprintf("Reconciled unknown execution %s as %s: %s", curExec.ExecutionKey, finalOutcome, note),
		model.MaxChangeOutcomeSummaryRunes,
	)
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = ?, outcome_summary = ?, completed_at = ?, version = ?, updated_at = ?
		where id = ?
	`, parentStatus, outcomeSummary, dbNowStr, nextChangeVer, dbNowStr, curChange.ID); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("reconcile parent change_requests: %w", err)
	}

	targetResID := curExec.TargetResourceID
	recChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "execution.id", Operation: model.AuditChangeUpdate, After: curExec.ID},
		{Field: "execution.key", Operation: model.AuditChangeUpdate, After: curExec.ExecutionKey},
		{Field: "execution.status", Operation: model.AuditChangeUpdate, Before: model.SQLExecStatusUnknown, After: finalOutcome},
		{Field: "execution.reconciliationNote", Operation: model.AuditChangeAdd, After: note},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.sql_execution.reconciled", recChanges); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	compChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: curChange.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: curChange.Status, After: parentStatus},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, &targetResID, "change.completed", compChanges); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	actorID := actor.ID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeCompleted,
		OccurredAt:       dbNow,
		ActorUserID:      &actorID,
		TargetResourceID: &targetResID,
		EntityType:       "change_request",
		EntityID:         curChange.ID,
		EntityKey:        curChange.ChangeKey,
		Title:            curChange.Title,
		Status:           parentStatus,
		RiskLevel:        curChange.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", curChange.ID),
	})
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, curChange.ID, nextChangeVer, fmt.Sprintf("change:%d:completed:v%d", curChange.ID, nextChangeVer), curChange.OwningTeamID, payloadJSON); err != nil {
		return model.ChangeSQLExecution{}, err
	}

	var rolloutTransition string
	if rolloutLinked {
		var sErr error
		rolloutTransition, sErr = syncParentRolloutAfterChildOutcomeTx(ctx, tx, rolloutRunID, finalOutcome, note, dbNow)
		if sErr != nil {
			return model.ChangeSQLExecution{}, sErr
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
	populateSQLExecRunnerToolVersion(ctx, tx, &updated)

	if err := tx.Commit(); err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("commit reconcile sql execution tx: %w", err)
	}
	r.notifyRolloutOutcome(rolloutTransition)
	return updated, nil
}

// verifyScopedLiveTargetAndCredTx executes the exact live scoped CMDB resource
// lookup (under AccessScope) and pinned execution credential validation shared
// identically across admission, resume, and rollback.
func verifyScopedLiveTargetAndCredTx(
	ctx context.Context,
	q sqlQuerier,
	plan model.ChangeSQLExecutionPlan,
	expectedPolicyVersion uint64,
	forShare bool,
) (service.DBExecLiveResourceInfo, model.DBExecCredentialRecord, error) {
	targetQuery := `
		select r.id, r.name, r.resource_type, r.archived_at,
		       r.environment_id, e.name, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1),
		       p.engine, p.host, p.port
		from resources r
		join environments e on e.id = r.environment_id
		left join resource_profiles_database_instance p on p.resource_id = r.id
		where r.id = ?
	`
	targetArgs := []any{plan.TargetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		targetQuery += " and (" + pred + ")"
		targetArgs = append(targetArgs, predArgs...)
	}
	if forShare {
		targetQuery += " for share of r"
	}
	var (
		liveRes    service.DBExecLiveResourceInfo
		archivedAt sql.NullTime
		tOwnerID   sql.Null[uint64]
		tTeamID    sql.Null[uint64]
		profEng    sql.NullString
		profHost   sql.NullString
		profPort   sql.NullInt64
	)
	if err := q.QueryRowContext(ctx, targetQuery, targetArgs...).Scan(
		&liveRes.ResourceID, &liveRes.ResourceName, &liveRes.ResourceType, &archivedAt,
		&liveRes.EnvironmentID, &liveRes.EnvironmentName, &liveRes.EnvironmentTier, &tOwnerID, &tTeamID,
		&profEng, &profHost, &profPort,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, service.ErrResourceNotFound
		}
		return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, err
	}
	liveRes.Archived = archivedAt.Valid
	liveRes.OwnerID = nullUint64ToPtr(tOwnerID)
	liveRes.OwningTeamID = nullUint64ToPtr(tTeamID)
	liveRes.ProfileEngine = profEng.String
	liveRes.ProfileHost = profHost.String
	liveRes.ProfilePort = int(profPort.Int64)

	if liveRes.Archived || liveRes.ResourceType != "database_instance" ||
		liveRes.EnvironmentTier != plan.TargetEnvironmentTier {
		return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, service.ErrSQLExecPlanMismatch
	}

	credQuery := `select ` + dbExecCredSelectCols + dbExecCredFrom + ` where c.id = ?`
	if forShare {
		credQuery += ` for share of c`
	}
	cred, err := scanDBExecCredRecord(q.QueryRowContext(ctx, credQuery, plan.ExecCredentialID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, service.ErrDBExecCredentialNotFound
		}
		return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, err
	}
	if !cred.Enabled ||
		cred.ResourceID != plan.TargetResourceID ||
		cred.Engine != plan.PhysicalEngine ||
		cred.PolicyVersion != expectedPolicyVersion ||
		!strings.EqualFold(cred.BoundHost, strings.TrimSpace(liveRes.ProfileHost)) ||
		cred.BoundPort != liveRes.ProfilePort ||
		!stringSliceContainsFold(cred.AllowedDatabases, plan.DatabaseName) ||
		!slices.Contains(cred.AllowedModes, plan.ExecutionMode) {
		return service.DBExecLiveResourceInfo{}, model.DBExecCredentialRecord{}, service.ErrSQLExecPlanMismatch
	}
	return liveRes, cred, nil
}

func mergeBlockingFreezes(a, b []model.GovernanceWindow) []model.GovernanceWindow {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[uint64]struct{}, len(a)+len(b))
	out := make([]model.GovernanceWindow, 0, len(a)+len(b))
	for _, w := range a {
		if _, dup := seen[w.ID]; !dup {
			seen[w.ID] = struct{}{}
			out = append(out, w)
		}
	}
	for _, w := range b {
		if _, dup := seen[w.ID]; !dup {
			seen[w.ID] = struct{}{}
			out = append(out, w)
		}
	}
	return out
}

func stringSliceContainsFold(items []string, target string) bool {
	for _, s := range items {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

var _ service.SQLExecRepository = (*SQLExecRepository)(nil)
