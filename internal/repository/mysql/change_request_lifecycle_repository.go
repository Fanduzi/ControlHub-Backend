package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ApproveChangeRequestWithAudit enforces two-person separation of duties,
// risk/production approval authority + live MFA, anti-TOCTOU spec_sha256
// verification, bounded approval TTL, and atomic audit + outbox persistence.
func (r *ChangeRequestRepository) ApproveChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	ttl time.Duration,
	req model.ChangeRequestApproveRequest,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin approve change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, storedHash, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.Status != model.ChangeStatusPendingApproval {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}
	if cur.RequesterUserID == actor.ID {
		return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return model.ChangeRequest{}, service.ErrChangeSpecChanged
	}

	// Lock any materialized multi-stage workflow steps for the latest round.
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrChangeSpecChanged); err != nil {
		return model.ChangeRequest{}, err
	}
	if curStep != nil {
		if curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
			return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
		}
		if isProdOrGlobalTier(cur.EnvironmentTier) {
			if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
				return model.ChangeRequest{}, err
			}
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return model.ChangeRequest{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, cur.OwningTeamID, userTeamRoles) {
			return model.ChangeRequest{}, service.ErrQueryCredentialForbidden
		}
	} else {
		if err := authorizeChangeReviewer(ctx, actor, cur); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	// ADR-4: Check optional latest SQL change precheck under FOR SHARE.
	// Zero prechecks -> 100% unchanged v1.3.0 behavior (approved_sql_precheck_id = NULL).
	// Critical precheck -> requires admin role AND anti-TOCTOU criticalPrecheckId == latest.ID on final approval.
	latestPrecheck, err := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	var approvedPrecheckID *uint64
	if latestPrecheck != nil {
		// Separation of duties: the operator who authored/attached the latest SQL
		// precheck cannot approve their own SQL change payload at ANY stage.
		if latestPrecheck.CreatedByUserID == actor.ID {
			return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
		}
		if latestPrecheck.HasCriticalFindings && nextStep == nil {
			if actor.Role != "admin" {
				return model.ChangeRequest{}, service.ErrQueryCredentialForbidden
			}
			if !req.AcknowledgeCriticalSQL || req.CriticalPrecheckID == nil || *req.CriticalPrecheckID != latestPrecheck.ID {
				return model.ChangeRequest{}, service.ErrChangeSQLCriticalAckRequired
			}
		}
		pid := latestPrecheck.ID
		approvedPrecheckID = &pid
	}

	// v1.9.0 Wave 1: For managed_sql changes, enforce plan-author SoD at every
	// stage and require explicit anti-TOCTOU pinning on final approval.
	var (
		approvedPlanID *uint64
		latestPlan     *latestSQLExecPlanRow
	)
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL {
		lp, pErr := loadLatestSQLExecPlanForShareTx(ctx, tx, cur.ID)
		if pErr != nil {
			return model.ChangeRequest{}, pErr
		}
		if latestPrecheck == nil || lp == nil {
			return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
		}
		if lp.CreatedByUserID == actor.ID {
			return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
		}
		if lp.PrecheckID != latestPrecheck.ID || lp.ChangeSpecSHA256 != cur.SpecSHA256 {
			return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
		}
		if lp.ExternalAuditVerdict == "reject" {
			return model.ChangeRequest{}, service.ErrSQLExecPlanRejected
		}
		if nextStep == nil {
			if req.ExpectedPrecheckID == nil || *req.ExpectedPrecheckID != latestPrecheck.ID ||
				req.ExpectedPlanSHA256 == "" || !strings.EqualFold(req.ExpectedPlanSHA256, lp.PlanSHA256) {
				return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
			}
		}
		planID := lp.ID
		approvedPlanID = &planID
		latestPlan = lp
	} else if req.ExpectedPlanSHA256 != "" {
		return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
	}

	// Multi-stage intermediate advancement: mark current stage approved, bump
	// version, keep change_requests.status='pending_approval', and emit next stage card.
	if curStep != nil && nextStep != nil {
		dbNow, err := queryDBUTCNowTx(ctx, tx)
		if err != nil {
			return model.ChangeRequest{}, err
		}
		dbNowStr := formatMySQLUTC(dbNow)
		if _, err := tx.ExecContext(ctx, `
			update approval_workflow_steps
			set status = 'approved', decided_by_user_id = ?, decided_at = ?, updated_at = ?
			where id = ? and status = 'pending'
		`, actor.ID, dbNowStr, dbNowStr, curStep.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("approve workflow step %d: %w", curStep.StageOrder, err)
		}
		nextVersion := cur.Version + 1
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set version = ?, updated_at = ?
			where id = ?
		`, nextVersion, dbNowStr, cur.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("bump change version on stage approve: %w", err)
		}
		stageChanges := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
			{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
			{Field: "approvalWorkflow.stageLabel", Operation: model.AuditChangeAdd, After: curStep.StageLabel},
			{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "approval_workflow.stage_approved", stageChanges); err != nil {
			return model.ChangeRequest{}, err
		}
		envTier := ""
		if cur.EnvironmentTier != nil {
			envTier = *cur.EnvironmentTier
		}
		imEligible := cur.ScopeEnvironmentID != nil &&
			model.IsNonProductionEnvironmentTier(cur.EnvironmentTier) &&
			(cur.RiskLevel == model.ChangeRiskLow || cur.RiskLevel == model.ChangeRiskMedium) &&
			cur.ExecutionKind != model.ChangeExecutionKindManagedSQL &&
			cur.ActorMachinePrincipalID == nil &&
			(latestPrecheck == nil || !latestPrecheck.HasCriticalFindings)
		actorID := actor.ID
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:          model.WebhookEventChangeSubmitted,
			OccurredAt:         dbNow,
			ActorUserID:        &actorID,
			TargetResourceID:   cur.ResourceID,
			EntityType:         model.IMCallbackEntityChangeRequest,
			EntityID:           cur.ID,
			EntityKey:          cur.ChangeKey,
			EntityVersion:      nextVersion,
			StepOrder:          nextStep.StageOrder,
			StageLabel:         nextStep.StageLabel,
			TotalStages:        len(workflowSteps),
			Title:              cur.Title,
			Status:             model.ChangeStatusPendingApproval,
			RiskLevel:          cur.RiskLevel,
			EnvironmentTier:    envTier,
			IMApprovalEligible: imEligible,
			ConsolePath:        fmt.Sprintf("/changes/%d", cur.ID),
		})
		if err != nil {
			return model.ChangeRequest{}, err
		}
		dedupeKey := fmt.Sprintf("change:%d:submitted:v%d:s%d", cur.ID, nextVersion, nextStep.StageOrder)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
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
		if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr != nil {
			return model.ChangeRequest{}, wErr
		}
		updated = slice[0]
		if err := tx.Commit(); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("commit stage approve change request tx: %w", err)
		}
		return updated, nil
	}

	if curStep != nil {
		if _, err := tx.ExecContext(ctx, `
			update approval_workflow_steps
			set status = 'approved', decided_by_user_id = ?, decided_at = utc_timestamp(6), updated_at = utc_timestamp(6)
			where id = ? and status = 'pending'
		`, actor.ID, curStep.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("approve final workflow step %d: %w", curStep.StageOrder, err)
		}
	}

	ttlSeconds := int64(ttl / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	nextVersion := cur.Version + 1
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'approved',
		    approved_sql_precheck_id = ?,
		    approved_sql_execution_plan_id = ?,
		    approved_by_user_id = ?,
		    approved_at = utc_timestamp(6),
		    approval_expires_at = date_add(utc_timestamp(6), interval ? second),
		    version = ?,
		    updated_at = utc_timestamp(6)
		where id = ?
	`, nullableUint64Ptr(approvedPrecheckID), nullableUint64Ptr(approvedPlanID), actor.ID, ttlSeconds, nextVersion, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("approve change request: %w", err)
	}

	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	occurredAt := now.UTC().Truncate(time.Microsecond)
	if updated.ApprovedAt != nil {
		occurredAt = updated.ApprovedAt.UTC()
	}
	expiresAtStr := ""
	if updated.ApprovalExpiresAt != nil {
		expiresAtStr = updated.ApprovalExpiresAt.UTC().Format(time.RFC3339)
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusApproved},
		{Field: "change.approvalExpiresAt", Operation: model.AuditChangeAdd, After: expiresAtStr},
	}
	if latestPrecheck != nil {
		changes = append(changes,
			model.AuditChange{Field: "change.approvedSqlPrecheckId", Operation: model.AuditChangeAdd, After: latestPrecheck.ID},
			model.AuditChange{Field: "change.approvedSqlSha256", Operation: model.AuditChangeAdd, After: latestPrecheck.SQLSHA256},
		)
		if latestPrecheck.HasCriticalFindings {
			changes = append(changes,
				model.AuditChange{Field: "change.acknowledgedCriticalPrecheckId", Operation: model.AuditChangeAdd, After: latestPrecheck.ID},
				model.AuditChange{Field: "change.acknowledgedCriticalSqlSha256", Operation: model.AuditChangeAdd, After: latestPrecheck.SQLSHA256},
			)
		}
	}
	if latestPlan != nil {
		changes = append(changes,
			model.AuditChange{Field: "change.approvedSqlExecutionPlanId", Operation: model.AuditChangeAdd, After: latestPlan.ID},
			model.AuditChange{Field: "change.approvedPlanSha256", Operation: model.AuditChangeAdd, After: latestPlan.PlanSHA256},
		)
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.approved", changes); err != nil {
		return model.ChangeRequest{}, err
	}

	actorID := actor.ID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeApproved,
		OccurredAt:       occurredAt,
		ActorUserID:      &actorID,
		TargetResourceID: cur.ResourceID,
		EntityType:       "change_request",
		EntityID:         cur.ID,
		EntityKey:        cur.ChangeKey,
		Title:            cur.Title,
		Status:           model.ChangeStatusApproved,
		RiskLevel:        cur.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
	})
	if err != nil {
		return model.ChangeRequest{}, err
	}
	dedupeKey := fmt.Sprintf("change:%d:approved:v%d", cur.ID, nextVersion)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeApproved, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
		return model.ChangeRequest{}, err
	}

	slice := []model.ChangeRequest{updated}
	if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr != nil {
		return model.ChangeRequest{}, wErr
	}
	updated = slice[0]
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit approve change request tx: %w", err)
	}
	return updated, nil
}

func (r *ChangeRequestRepository) RejectChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	reason string,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin reject change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.Status != model.ChangeStatusPendingApproval {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}
	if cur.RequesterUserID == actor.ID {
		return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
	}

	// Separation of duties: the author of the latest SQL precheck or managed SQL
	// execution plan cannot decide (approve OR reject) their own SQL payload at
	// any stage.
	latestPrecheck, err := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if latestPrecheck != nil && latestPrecheck.CreatedByUserID == actor.ID {
		return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
	}
	latestPlan, err := loadLatestSQLExecPlanForShareTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if latestPlan != nil && latestPlan.CreatedByUserID == actor.ID {
		return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
	}

	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	curStep, _ := findCurrentPendingApprovalStep(workflowSteps)
	if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrChangeSpecChanged); err != nil {
		return model.ChangeRequest{}, err
	}
	if curStep != nil {
		if isProdOrGlobalTier(cur.EnvironmentTier) {
			if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
				return model.ChangeRequest{}, err
			}
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return model.ChangeRequest{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, cur.OwningTeamID, userTeamRoles) {
			return model.ChangeRequest{}, service.ErrQueryCredentialForbidden
		}
	} else {
		if err := authorizeChangeReviewer(ctx, actor, cur); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if curStep != nil {
		tsStr := formatMySQLUTC(nowUTC)
		if _, err := tx.ExecContext(ctx, `
			update approval_workflow_steps
			set status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
			where id = ? and status = 'pending'
		`, actor.ID, tsStr, reason, tsStr, curStep.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("reject workflow step: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			update approval_workflow_steps
			set status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
			where ticket_kind = ? and ticket_id = ? and workflow_round = ? and status = 'pending'
		`, tsStr, tsStr, model.ApprovalTicketKindChangeRequest, cur.ID, curStep.WorkflowRound); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("skip remaining workflow steps after reject: %w", err)
		}
	}
	var reasonPtr *string
	if reason != "" {
		reasonPtr = &reason
	}
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'rejected', rejected_by_user_id = ?, rejection_reason = ?,
		    version = version + 1, updated_at = ?
		where id = ?
	`, actor.ID, nullableStringPtr(reasonPtr), nowUTC, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("reject change request: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusRejected},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.rejected", changes); err != nil {
		return model.ChangeRequest{}, err
	}
	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	slice := []model.ChangeRequest{updated}
	if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr != nil {
		return model.ChangeRequest{}, wErr
	}
	updated = slice[0]
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit reject change request tx: %w", err)
	}
	return updated, nil
}

// StartChangeRequestWithAudit verifies approval freshness, anti-TOCTOU spec
// digest, live production MFA, and FOR SHARE change_freeze evaluation using
// DB UTC_TIMESTAMP(6) ([W1-P0-4], [W1-P0-5], [W1-P0-6]).
func (r *ChangeRequestRepository) StartChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.ChangeRequestStartRequest,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin start change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}

	cur, storedHash, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL {
		return model.ChangeRequest{}, service.ErrChangeManagedSQLUseExecutionAPI
	}
	if cur.Status != model.ChangeStatusApproved {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}
	if !verifyChangeSpecHash(cur, storedHash) {
		return model.ChangeRequest{}, service.ErrChangeSpecChanged
	}
	if cur.ApprovalExpiresAt != nil && !cur.ApprovalExpiresAt.UTC().After(dbNow) {
		return model.ChangeRequest{}, service.ErrChangeApprovalExpired
	}
	if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}

	freezes, err := listActiveChangeFreezesForShareTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	blocking := findBlockingChangeFreezes(freezes, cur.Scope())

	var (
		usedOverride   bool
		overrideWinID  *uint64
		overrideByID   *uint64
		overrideReason *string
		overrideAt     *time.Time
	)
	if len(blocking) > 0 {
		if !req.FreezeOverride {
			return model.ChangeRequest{}, service.ErrChangeFreezeActive
		}
		if actor.Role != "admin" {
			return model.ChangeRequest{}, service.ErrQueryCredentialForbidden
		}
		if actor.ID == cur.RequesterUserID {
			return model.ChangeRequest{}, service.ErrSelfApprovalForbidden
		}
		// Emergency freeze override always enforces production MFA policy fail-closed ([W1-P0-5]).
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.ChangeRequest{}, err
		}
		for _, bw := range blocking {
			if !bw.AllowEmergencyOverride {
				return model.ChangeRequest{}, service.ErrChangeFreezeOverrideDenied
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

	nextVersion := cur.Version + 1
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'executing',
		    freeze_override = ?,
		    freeze_override_window_id = ?,
		    freeze_override_by_user_id = ?,
		    freeze_override_reason = ?,
		    freeze_override_at = ?,
		    started_at = ?,
		    version = ?,
		    updated_at = ?
		where id = ?
	`, boolToTinyInt(usedOverride), nullableUint64Ptr(overrideWinID), nullableUint64Ptr(overrideByID),
		nullableStringPtr(overrideReason), nullableTimePtr(overrideAt), dbNow, nextVersion, dbNow, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("start change request: %w", err)
	}

	actorID := actor.ID
	if usedOverride {
		ovChanges := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
			{Field: "change.freezeOverrideWindowId", Operation: model.AuditChangeAdd, After: *overrideWinID},
			{Field: "change.freezeOverrideReason", Operation: model.AuditChangeAdd, After: *overrideReason},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.freeze_override", ovChanges); err != nil {
			return model.ChangeRequest{}, err
		}
		ovPayload, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeFreezeOverride,
			OccurredAt:       dbNow,
			ActorUserID:      &actorID,
			TargetResourceID: cur.ResourceID,
			EntityType:       "change_request",
			EntityID:         cur.ID,
			EntityKey:        cur.ChangeKey,
			Title:            cur.Title,
			Status:           model.ChangeStatusExecuting,
			RiskLevel:        cur.RiskLevel,
			FreezeOverride:   true,
			ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
		})
		if err != nil {
			return model.ChangeRequest{}, err
		}
		ovDedupe := fmt.Sprintf("change:%d:freeze_override:v%d", cur.ID, nextVersion)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeFreezeOverride, cur.ID, nextVersion, ovDedupe, cur.OwningTeamID, ovPayload); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	startChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusExecuting},
		{Field: "change.freezeOverride", Operation: model.AuditChangeUpdate, After: usedOverride},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.started", startChanges); err != nil {
		return model.ChangeRequest{}, err
	}
	startPayload, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeStarted,
		OccurredAt:       dbNow,
		ActorUserID:      &actorID,
		TargetResourceID: cur.ResourceID,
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
		return model.ChangeRequest{}, err
	}
	startDedupe := fmt.Sprintf("change:%d:started:v%d", cur.ID, nextVersion)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeStarted, cur.ID, nextVersion, startDedupe, cur.OwningTeamID, startPayload); err != nil {
		return model.ChangeRequest{}, err
	}

	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit start change request tx: %w", err)
	}
	return updated, nil
}

func (r *ChangeRequestRepository) CompleteChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	outcome, summary string,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin complete change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL {
		return model.ChangeRequest{}, service.ErrChangeManagedSQLUseExecutionAPI
	}
	if cur.Status != model.ChangeStatusExecuting {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	nextVersion := cur.Version + 1
	var sumPtr *string
	if summary != "" {
		sumPtr = &summary
	}
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = ?, outcome_summary = ?, completed_at = ?, version = ?, updated_at = ?
		where id = ?
	`, outcome, nullableStringPtr(sumPtr), nowUTC, nextVersion, nowUTC, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("complete change request: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: outcome},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.completed", changes); err != nil {
		return model.ChangeRequest{}, err
	}
	actorID := actor.ID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventChangeCompleted,
		OccurredAt:       nowUTC,
		ActorUserID:      &actorID,
		TargetResourceID: cur.ResourceID,
		EntityType:       "change_request",
		EntityID:         cur.ID,
		EntityKey:        cur.ChangeKey,
		Title:            cur.Title,
		Status:           outcome,
		RiskLevel:        cur.RiskLevel,
		ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
	})
	if err != nil {
		return model.ChangeRequest{}, err
	}
	dedupeKey := fmt.Sprintf("change:%d:completed:v%d", cur.ID, nextVersion)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeCompleted, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
		return model.ChangeRequest{}, err
	}

	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit complete change request tx: %w", err)
	}
	return updated, nil
}

func (r *ChangeRequestRepository) CancelChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	reason string,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin cancel change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	switch cur.Status {
	case model.ChangeStatusDraft, model.ChangeStatusPendingApproval, model.ChangeStatusApproved:
	default:
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if err := skipPendingApprovalStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID, "change_cancelled", nowUTC); err != nil {
		return model.ChangeRequest{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'cancelled',
		    schedule_status_reason = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then 'change_cancelled' else schedule_status_reason end,
		    scheduled_step_up_proof_ref = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then NULL else scheduled_step_up_proof_ref end,
		    schedule_status = case when schedule_status in ('armed','held_freeze','held_lag','held_busy') then 'cancelled' else schedule_status end,
		    scheduled_lease_token = NULL,
		    scheduled_lease_expires_at = NULL,
		    version = version + 1, updated_at = ?
		where id = ?
	`, nowUTC, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("cancel change request: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusCancelled},
	}
	if reason != "" {
		changes = append(changes, model.AuditChange{Field: "change.cancelReason", Operation: model.AuditChangeAdd, After: reason})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.cancelled", changes); err != nil {
		return model.ChangeRequest{}, err
	}
	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit cancel change request tx: %w", err)
	}
	return updated, nil
}

// WithdrawChangeRequestWithAudit transitions pending_approval -> draft so the
// requester (or a global admin) can revise SQL/precheck/plan without cancelling.
func (r *ChangeRequestRepository) WithdrawChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	now time.Time,
) (model.ChangeRequest, error) {
	_ = now
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin withdraw change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	scope, hasScope := model.AccessScopeFromContext(ctx)
	isGlobalAdmin := actor.Role == "admin" && (!hasScope || scope.Unrestricted)
	if cur.RequesterUserID != actor.ID && !isGlobalAdmin {
		return model.ChangeRequest{}, service.ErrQueryCredentialForbidden
	}
	if cur.Status != model.ChangeStatusPendingApproval {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}

	dbNow, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := skipPendingApprovalStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID, "change_withdrawn", dbNow); err != nil {
		return model.ChangeRequest{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set status = 'draft', version = version + 1, updated_at = utc_timestamp(6)
		where id = ?
	`, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("withdraw change request: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
		{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusDraft},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.withdrawn", changes); err != nil {
		return model.ChangeRequest{}, err
	}
	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if lp, pErr := loadLatestChangeSQLPrecheckSummary(ctx, tx, cur.ID, true); pErr != nil {
		return model.ChangeRequest{}, pErr
	} else {
		updated.LatestSQLPrecheck = lp
	}
	if lpl, plErr := loadLatestChangeSQLExecutionPlanSummary(ctx, tx, cur.ID); plErr != nil {
		return model.ChangeRequest{}, plErr
	} else {
		updated.LatestSQLExecutionPlan = lpl
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit withdraw change request tx: %w", err)
	}
	return updated, nil
}

func authorizeChangeReviewer(ctx context.Context, actor service.AuthenticatedUser, cur model.ChangeRequest) error {
	isProdOrGlobal := cur.EnvironmentTier == nil || *cur.EnvironmentTier == "" || *cur.EnvironmentTier == model.EnvironmentTierProduction
	isHighRisk := cur.RiskLevel == model.ChangeRiskHigh || cur.RiskLevel == model.ChangeRiskCritical
	if (isProdOrGlobal || isHighRisk) && actor.Role != "admin" {
		return service.ErrQueryCredentialForbidden
	}
	if isProdOrGlobal {
		if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
			return err
		}
	}
	return nil
}

func verifyChangeSpecHash(cur model.ChangeRequest, storedHash []byte) bool {
	want := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
		Title:              cur.Title,
		Description:        cur.Description,
		ChangeType:         cur.ChangeType,
		RiskLevel:          cur.RiskLevel,
		ResourceID:         cur.ResourceID,
		ScopeEnvironmentID: cur.ScopeEnvironmentID,
		ScopeOwnerID:       cur.ScopeOwnerID,
		OwningTeamID:       cur.OwningTeamID,
		PlannedStartAt:     cur.PlannedStartAt,
		PlannedEndAt:       cur.PlannedEndAt,
		RollbackPlan:       cur.RollbackPlan,
		LinkedIncidentID:   cur.LinkedIncidentID,
	})
	return bytes.Equal(storedHash, want[:])
}
