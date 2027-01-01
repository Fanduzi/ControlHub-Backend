package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// IMApprovalRepository enforces ADR-7 hard non-production interactive approval
// boundaries inside short READ COMMITTED FOR UPDATE transactions against live
// MySQL rows. Production, global (NULL env), high/critical changes, export
// exceptions, freeze overrides, and execution dispatches are always refused.
type IMApprovalRepository struct {
	db *sql.DB
}

// NewIMApprovalRepository constructs a MySQL-backed IMApprovalRepository.
func NewIMApprovalRepository(db *sql.DB) *IMApprovalRepository {
	return &IMApprovalRepository{db: db}
}

func imAuditChannelChanges(auditCtx service.IMApprovalAuditContext) []model.AuditChange {
	return []model.AuditChange{
		{Field: "channel", Operation: model.AuditChangeAdd, After: "im_callback"},
		{Field: "im.provider", Operation: model.AuditChangeAdd, After: auditCtx.Provider},
		{Field: "im.callbackConfigId", Operation: model.AuditChangeAdd, After: auditCtx.CallbackConfigID},
		{Field: "im.externalUserIdHash", Operation: model.AuditChangeAdd, After: auditCtx.ExternalUserIDHash},
	}
}

// ProcessIMChangeDecision approves or rejects an eligible non-production
// low/medium risk change_request via IM callback.
func (r *IMApprovalRepository) ProcessIMChangeDecision(
	ctx context.Context,
	actor service.AuthenticatedUser,
	changeID uint64,
	expectedVersion uint64,
	action string,
	reason string,
	auditCtx service.IMApprovalAuditContext,
	now time.Time,
) (string, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin im change decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, storedHash, err := lockScopedChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return "", err
	}
	effectiveTier := cur.EnvironmentTier
	if cur.ResourceID != nil && *cur.ResourceID > 0 {
		liveRes, err := lockLiveResourceScopeAndTierForShareTx(ctx, tx, *cur.ResourceID)
		if err != nil {
			return "", err
		}
		if !liveRes.Exists || liveRes.Archived || !liveRes.InScope {
			return "", service.ErrChangeRequestNotFound
		}
		if !model.IsNonProductionEnvironmentTier(liveRes.EnvironmentTier) {
			return "", service.ErrIMCallbackProductionForbidden
		}
		effectiveTier = conservativeEffectiveTier(cur.EnvironmentTier, liveRes.EnvironmentTier)
	}
	// ADR-7 HARD NON-PRODUCTION & LOW/MEDIUM RISK BOUNDARY:
	if cur.ScopeEnvironmentID == nil || !model.IsNonProductionEnvironmentTier(effectiveTier) {
		return "", service.ErrIMCallbackProductionForbidden
	}
	if cur.RiskLevel != model.ChangeRiskLow && cur.RiskLevel != model.ChangeRiskMedium {
		return "", service.ErrIMCallbackProductionForbidden
	}
	// v1.9.0 / v1.10.0: Managed SQL execution changes and agent-origin changes
	// unconditionally require Web Console review for BOTH approve and reject.
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL || cur.ActorMachinePrincipalID != nil {
		return "", fmt.Errorf("%w: managed SQL or agent-origin changes cannot be decided via IM callback", service.ErrIMCallbackProductionForbidden)
	}
	if latestPlan, pErr := loadLatestSQLExecPlanForShareTx(ctx, tx, cur.ID); pErr != nil {
		return "", pErr
	} else if latestPlan != nil {
		return "", fmt.Errorf("%w: managed SQL execution changes cannot be decided via IM callback", service.ErrIMCallbackProductionForbidden)
	}
	if cur.Status != model.ChangeStatusPendingApproval {
		return "", service.ErrChangeInvalidTransition
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return "", service.ErrChangeSpecChanged
	}
	if cur.RequesterUserID == actor.ID {
		return "", service.ErrSelfApprovalForbidden
	}
	latestPrecheck, err := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cur.ID)
	if err != nil {
		return "", err
	}
	if latestPrecheck != nil && latestPrecheck.CreatedByUserID == actor.ID {
		return "", service.ErrSelfApprovalForbidden
	}

	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID)
	if err != nil {
		return "", err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if curStep != nil {
		if auditCtx.StepOrder > 0 && auditCtx.StepOrder != curStep.StageOrder {
			return "", service.ErrChangeSpecChanged
		}
		if action == model.IMCallbackActionApprove && curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
			return "", service.ErrSelfApprovalForbidden
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return "", err
		}
		if !checkStageApproverEligibility(actor, *curStep, cur.OwningTeamID, userTeamRoles) {
			return "", service.ErrQueryCredentialForbidden
		}
	} else if auditCtx.StepOrder > 0 {
		return "", service.ErrChangeSpecChanged
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	switch action {
	case model.IMCallbackActionApprove:
		if !verifyChangeSpecHash(cur, storedHash) {
			return "", service.ErrChangeSpecChanged
		}
		// ADR-4: Block IM one-click approval whenever critical findings exist,
		// and refuse IM approval if a new SQL precheck was attached after
		// submission / IM card dispatch.
		var approvedPrecheckID *uint64
		if latestPrecheck != nil {
			if latestPrecheck.HasCriticalFindings || latestPrecheck.CreatedAt.After(cur.UpdatedAt) {
				return "", service.ErrChangeSQLCriticalAckRequired
			}
			pid := latestPrecheck.ID
			approvedPrecheckID = &pid
		}

		// Intermediate multi-stage IM approval: advance to stage k+1, bump
		// version, and emit a fresh interactive IM card for stage k+1.
		if curStep != nil && nextStep != nil {
			tsStr := formatMySQLUTC(nowUTC)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, reason, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve workflow step: %w", err)
			}
			nextVersion := cur.Version + 1
			if _, err := tx.ExecContext(ctx, `
				update change_requests
				set version = ?, updated_at = ?
				where id = ?
			`, nextVersion, nowUTC, cur.ID); err != nil {
				return "", fmt.Errorf("im bump change version on stage approve: %w", err)
			}
			changes := append([]model.AuditChange{
				{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
				{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
				{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
				{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
			}, imAuditChannelChanges(auditCtx)...)
			if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "approval_workflow.stage_approved", changes); err != nil {
				return "", err
			}
			envTier := ""
			if effectiveTier != nil {
				envTier = *effectiveTier
			}
			actorID := actor.ID
			payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
				EventType:          model.WebhookEventChangeSubmitted,
				OccurredAt:         nowUTC,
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
				IMApprovalEligible: model.IsNonProductionEnvironmentTier(effectiveTier),
				ConsolePath:        fmt.Sprintf("/changes/%d", cur.ID),
			})
			if err != nil {
				return "", err
			}
			dedupeKey := fmt.Sprintf("change:%d:submitted:v%d:s%d", cur.ID, nextVersion, nextStep.StageOrder)
			if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", fmt.Errorf("commit im stage approve change tx: %w", err)
			}
			return model.ChangeStatusPendingApproval, nil
		}
		if curStep != nil {
			tsStr := formatMySQLUTC(nowUTC)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, reason, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve final workflow step: %w", err)
			}
		}
		ttlSeconds := int64(model.DefaultChangeApprovalTTL / time.Second)
		nextVersion := cur.Version + 1
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'approved',
			    approved_sql_precheck_id = ?,
			    approved_by_user_id = ?,
			    approved_at = utc_timestamp(6),
			    approval_expires_at = date_add(utc_timestamp(6), interval ? second),
			    version = ?,
			    updated_at = utc_timestamp(6)
			where id = ?
		`, nullableUint64Ptr(approvedPrecheckID), actor.ID, ttlSeconds, nextVersion, cur.ID); err != nil {
			return "", fmt.Errorf("im approve change request: %w", err)
		}
		updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
		if err != nil {
			return "", err
		}
		expiresAtStr := ""
		if updated.ApprovalExpiresAt != nil {
			expiresAtStr = updated.ApprovalExpiresAt.UTC().Format(time.RFC3339)
		}
		changes := append([]model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusApproved},
			{Field: "change.approvalExpiresAt", Operation: model.AuditChangeAdd, After: expiresAtStr},
		}, imAuditChannelChanges(auditCtx)...)
		if latestPrecheck != nil {
			changes = append(changes,
				model.AuditChange{Field: "change.approvedSqlPrecheckId", Operation: model.AuditChangeAdd, After: latestPrecheck.ID},
				model.AuditChange{Field: "change.approvedSqlSha256", Operation: model.AuditChangeAdd, After: latestPrecheck.SQLSHA256},
			)
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.approved", changes); err != nil {
			return "", err
		}
		actorID := actor.ID
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeApproved,
			OccurredAt:       nowUTC,
			ActorUserID:      &actorID,
			TargetResourceID: cur.ResourceID,
			EntityType:       model.IMCallbackEntityChangeRequest,
			EntityID:         cur.ID,
			EntityKey:        cur.ChangeKey,
			Title:            cur.Title,
			Status:           model.ChangeStatusApproved,
			RiskLevel:        cur.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", cur.ID),
		})
		if err != nil {
			return "", err
		}
		dedupeKey := fmt.Sprintf("change:%d:approved:v%d", cur.ID, nextVersion)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeApproved, cur.ID, nextVersion, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im approve change tx: %w", err)
		}
		return model.ChangeStatusApproved, nil

	case model.IMCallbackActionReject:
		if curStep != nil {
			tsStr := formatMySQLUTC(nowUTC)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, reason, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im reject workflow step: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
				where ticket_kind = ? and ticket_id = ? and workflow_round = ? and status = 'pending'
			`, tsStr, tsStr, model.ApprovalTicketKindChangeRequest, cur.ID, curStep.WorkflowRound); err != nil {
				return "", fmt.Errorf("im skip remaining workflow steps: %w", err)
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
			return "", fmt.Errorf("im reject change request: %w", err)
		}
		changes := append([]model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusRejected},
		}, imAuditChannelChanges(auditCtx)...)
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.rejected", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im reject change tx: %w", err)
		}
		return model.ChangeStatusRejected, nil

	default:
		return "", service.ErrIMCallbackProductionForbidden
	}
}

// ProcessIMRunbookExecutionDecision approves or rejects a pending non-production
// runbook_execution via IM callback, checking BOTH execution scope AND pinned
// target environment tier under FOR SHARE against live MySQL state.
func (r *IMApprovalRepository) ProcessIMRunbookExecutionDecision(
	ctx context.Context,
	actor service.AuthenticatedUser,
	execID uint64,
	action string,
	reason string,
	auditCtx service.IMApprovalAuditContext,
	now time.Time,
) (string, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin im runbook execution decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedRunbookExecutionTx(ctx, tx, execID)
	if err != nil {
		return "", err
	}
	envTier, err := loadEnvironmentTierTx(ctx, tx, cur.ScopeEnvironmentID)
	if err != nil {
		return "", err
	}
	// ADR-7 HARD NON-PRODUCTION BOUNDARY on execution scope:
	if cur.ScopeEnvironmentID == nil || !model.IsNonProductionEnvironmentTier(envTier) {
		return "", service.ErrIMCallbackProductionForbidden
	}

	// ADR-7 HARD NON-PRODUCTION BOUNDARY + anti-TOCTOU check on pinned target:
	if cur.TargetID != nil {
		var (
			enabledInt int
			tv         uint64
			tEnvNull   sql.Null[uint64]
			tTierNull  sql.NullString
		)
		if err := tx.QueryRowContext(ctx, `
			select rt.enabled, rt.version, rt.scope_environment_id, e.tier
			from runbook_targets rt
			left join environments e on e.id = rt.scope_environment_id
			where rt.id = ?
			for share of rt
		`, *cur.TargetID).Scan(&enabledInt, &tv, &tEnvNull, &tTierNull); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", service.ErrRunbookTargetNotFound
			}
			return "", err
		}
		if !tEnvNull.Valid || !model.IsNonProductionEnvironmentTier(nullStringToPtr(tTierNull)) {
			return "", service.ErrIMCallbackProductionForbidden
		}
		if action == model.IMCallbackActionApprove {
			if enabledInt == 0 {
				return "", service.ErrRunbookTargetDisabled
			}
			if cur.TargetVersion != nil && tv != *cur.TargetVersion {
				return "", service.ErrRunbookTargetVersionChanged
			}
		}
	}

	if cur.Status != model.RunbookExecStatusPendingApproval {
		return "", service.ErrRunbookExecutionInvalidState
	}
	if cur.RequestedByUserID == actor.ID {
		return "", service.ErrSelfApprovalForbidden
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	switch action {
	case model.IMCallbackActionApprove:
		ttlSeconds := int64(model.DefaultRunbookApprovalTTL / time.Second)
		if _, err := tx.ExecContext(ctx, `
			update runbook_executions
			set status = 'approved',
			    approved_by_user_id = ?,
			    approved_at = utc_timestamp(6),
			    approval_expires_at = date_add(utc_timestamp(6), interval ? second),
			    updated_at = utc_timestamp(6)
			where id = ?
		`, actor.ID, ttlSeconds, cur.ID); err != nil {
			return "", fmt.Errorf("im approve runbook execution: %w", err)
		}
		updated, err := loadRunbookExecutionTx(ctx, tx, cur.ID)
		if err != nil {
			return "", err
		}
		changes := append([]model.AuditChange{
			{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
			{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusApproved},
		}, imAuditChannelChanges(auditCtx)...)
		if updated.ApprovalExpiresAt != nil {
			changes = append(changes, model.AuditChange{
				Field:     "runbookExecution.approvalExpiresAt",
				Operation: model.AuditChangeAdd,
				After:     updated.ApprovalExpiresAt.UTC().Format(time.RFC3339),
			})
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.approved", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im approve runbook execution tx: %w", err)
		}
		return model.RunbookExecStatusApproved, nil

	case model.IMCallbackActionReject:
		var reasonPtr *string
		if reason != "" {
			reasonPtr = &reason
		}
		if _, err := tx.ExecContext(ctx, `
			update runbook_executions
			set status = 'rejected', rejected_by_user_id = ?, rejection_reason = ?, updated_at = ?
			where id = ?
		`, actor.ID, nullableStringPtr(reasonPtr), nowUTC, cur.ID); err != nil {
			return "", fmt.Errorf("im reject runbook execution: %w", err)
		}
		changes := append([]model.AuditChange{
			{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
			{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusRejected},
		}, imAuditChannelChanges(auditCtx)...)
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.rejected", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im reject runbook execution tx: %w", err)
		}
		return model.RunbookExecStatusRejected, nil

	default:
		return "", service.ErrIMCallbackProductionForbidden
	}
}

// ProcessIMQueryAccessDecision approves or rejects a pending non-production
// query_access_request (target_access, export_exception, or disclosure_reveal)
// strictly for an admin operator. Production targets and agent/MCP-origin
// requests remain hard-blocked (ADR-7 & v1.10.0 P0-6).
func (r *IMApprovalRepository) ProcessIMQueryAccessDecision(
	ctx context.Context,
	actor service.AuthenticatedUser,
	reqID uint64,
	expectedVersion uint64,
	action string,
	reason string,
	auditCtx service.IMApprovalAuditContext,
	now time.Time,
) (string, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin im query access decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order: 1) query_access_requests (FOR UPDATE), 2) resources (FOR UPDATE),
	// 3) environments (FOR SHARE). This serializes any concurrent resource
	// environment reassignment or archive edit against the IM approval commit
	// under READ COMMITTED without risking a lock-order cycle with resource edits.
	var (
		id              uint64
		kind            string
		targetResID     uint64
		databaseName    string
		schemaName      string
		objectName      string
		columnName      string
		requesterID     uint64
		actorMachineID  sql.Null[uint64]
		durationMinutes int
		status          string
	)
	if err := tx.QueryRowContext(ctx, `
		select qar.id, qar.kind, qar.target_resource_id, qar.database_name,
		       qar.schema_name, qar.object_name, qar.column_name,
		       qar.requester_user_id, qar.actor_machine_principal_id,
		       qar.requested_duration_minutes, qar.status
		from query_access_requests qar
		where qar.id = ?
		for update
	`, reqID).Scan(
		&id, &kind, &targetResID, &databaseName, &schemaName, &objectName, &columnName,
		&requesterID, &actorMachineID, &durationMinutes, &status,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrQueryAccessRequestNotFound
		}
		return "", fmt.Errorf("lock query access request for im decision: %w", err)
	}

	resQuery := `
		select r.environment_id, r.archived_at, coalesce(nullif(r.display_name, ''), r.name)
		from resources r
		where r.id = ?
	`
	resArgs := []any{targetResID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		resQuery += " and (" + pred + ")"
		resArgs = append(resArgs, predArgs...)
	}
	resQuery += " for update"

	var (
		envID      sql.Null[uint64]
		archivedAt sql.NullTime
		targetName sql.NullString
	)
	if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&envID, &archivedAt, &targetName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrQueryAccessRequestNotFound
		}
		return "", fmt.Errorf("lock target resource for im query access decision: %w", err)
	}
	if archivedAt.Valid {
		return "", service.ErrQueryAccessRequestNotFound
	}
	var envTierNull sql.NullString
	if envID.Valid {
		if err := tx.QueryRowContext(ctx, `select tier from environments where id = ? for share`, envID.V).Scan(&envTierNull); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("read target environment tier for im query access decision: %w", err)
		}
	}
	// ADR-7 & v1.10.0 P0-6 HARD BOUNDARY: blocks production targets AND
	// agent/MCP-origin JIT requests from IM one-click approval; admits
	// non-production target_access, export_exception, and disclosure_reveal.
	allowedKind := kind == string(model.QueryAccessRequestKindTargetAccess) ||
		kind == string(model.QueryAccessRequestKindExportException) ||
		kind == string(model.QueryAccessRequestKindDisclosureReveal)
	if !model.IsNonProductionEnvironmentTier(nullStringToPtr(envTierNull)) || !allowedKind || actorMachineID.Valid {
		return "", service.ErrIMCallbackProductionForbidden
	}

	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, targetResID)
	if err != nil {
		return "", err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindQueryAccess, id)
	if err != nil {
		return "", err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		// Preserve legacy no-policy error ordering: admin role check precedes
		// self-approval and conflict checks.
		if actor.Role != "admin" {
			return "", service.ErrQueryAccessForbidden
		}
		if requesterID == actor.ID {
			return "", service.ErrSelfApprovalForbidden
		}
		if status != string(model.QueryAccessRequestStatusPending) {
			return "", service.ErrQueryAccessRequestConflict
		}
		if auditCtx.StepOrder > 0 || (expectedVersion > 0 && expectedVersion != 1) {
			return "", service.ErrChangeSpecChanged
		}
	} else {
		if status != string(model.QueryAccessRequestStatusPending) {
			return "", service.ErrQueryAccessRequestConflict
		}
		curRev := model.ComputeQueryAccessRevision(curStep.WorkflowRound, curStep.StageOrder)
		if expectedVersion > 0 && expectedVersion != curRev {
			return "", service.ErrChangeSpecChanged
		}
		if auditCtx.StepOrder > 0 && auditCtx.StepOrder != curStep.StageOrder {
			return "", service.ErrChangeSpecChanged
		}
		if requesterID == actor.ID {
			return "", service.ErrSelfApprovalForbidden
		}
		if action == model.IMCallbackActionApprove && curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
			return "", service.ErrSelfApprovalForbidden
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return "", err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return "", service.ErrQueryAccessForbidden
		}
	}

	appendRevealScopeChanges := func(changes []model.AuditChange) []model.AuditChange {
		if databaseName != "" {
			changes = append(changes, model.AuditChange{Field: "databaseName", Operation: model.AuditChangeAdd, After: databaseName})
		}
		if kind == string(model.QueryAccessRequestKindDisclosureReveal) {
			if schemaName != "" {
				changes = append(changes, model.AuditChange{Field: "schemaName", Operation: model.AuditChangeAdd, After: schemaName})
			}
			if objectName != "" {
				changes = append(changes, model.AuditChange{Field: "objectName", Operation: model.AuditChangeAdd, After: objectName})
			}
			if columnName != "" {
				changes = append(changes, model.AuditChange{Field: "columnName", Operation: model.AuditChangeAdd, After: columnName})
			}
		}
		return changes
	}

	nowMS := now.UTC().Truncate(time.Millisecond)
	switch action {
	case model.IMCallbackActionApprove:
		expiresAt := nowMS.Add(time.Duration(durationMinutes) * time.Minute)
		note := reason
		if note == "" {
			note = "Approved via IM callback"
		}
		if curStep != nil && nextStep != nil {
			tsStr := formatMySQLUTC(nowMS)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve query access workflow step: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `update query_access_requests set updated_at = ? where id = ?`, nowMS, id); err != nil {
				return "", fmt.Errorf("im touch query access request: %w", err)
			}
			changes := append([]model.AuditChange{
				{Field: "requestId", Operation: model.AuditChangeUpdate, After: id},
				{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
				{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
			}, imAuditChannelChanges(auditCtx)...)
			if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "approval_workflow.stage_approved", "approved", changes); err != nil {
				return "", err
			}
			nextRev := model.ComputeQueryAccessRevision(nextStep.WorkflowRound, nextStep.StageOrder)
			envTierStr := ""
			if envTierNull.Valid {
				envTierStr = envTierNull.String
			}
			actorID := actor.ID
			payloadJSON, err := outbox.MarshalSanitizedQueryAccessPayload(outbox.QueryAccessPayloadInput{
				OccurredAt:               nowMS,
				ActorUserID:              &actorID,
				RequestID:                id,
				EntityVersion:            nextRev,
				StepOrder:                nextStep.StageOrder,
				StageLabel:               nextStep.StageLabel,
				TotalStages:              len(workflowSteps),
				Kind:                     kind,
				Status:                   string(model.QueryAccessRequestStatusPending),
				TargetResourceID:         targetResID,
				TargetName:               targetName.String,
				DatabaseName:             databaseName,
				SchemaName:               schemaName,
				ObjectName:               objectName,
				ColumnName:               columnName,
				RequesterUserID:          requesterID,
				RequestedDurationMinutes: durationMinutes,
				EnvironmentTier:          envTierStr,
				IMApprovalEligible:       true,
			})
			if err != nil {
				return "", err
			}
			dedupeKey := fmt.Sprintf("query_access_request:%d:submitted:r%d:s%d", id, nextStep.WorkflowRound, nextStep.StageOrder)
			if err := insertOutboxEventWithTypeTx(
				ctx, tx,
				model.IMCallbackEntityQueryAccessRequest,
				model.WebhookEventQueryAccessSubmitted,
				id,
				nextRev,
				dedupeKey,
				owningTeamID,
				payloadJSON,
			); err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", fmt.Errorf("commit im stage approve query access tx: %w", err)
			}
			return string(model.QueryAccessRequestStatusPending), nil
		}
		if curStep != nil {
			tsStr := formatMySQLUTC(nowMS)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve final query access workflow step: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update query_access_requests
			set status = 'approved',
			    reviewer_user_id = ?,
			    decision_note = ?,
			    approved_duration_minutes = ?,
			    approved_at = ?,
			    expires_at = ?,
			    updated_at = ?
			where id = ? and status = 'pending' and requester_user_id <> ?
		`, actor.ID, note, durationMinutes, nowMS, expiresAt, nowMS, id, actor.ID); err != nil {
			return "", fmt.Errorf("im approve query access request: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "requestId", Operation: model.AuditChangeAdd, After: id},
			{Field: "kind", Operation: model.AuditChangeAdd, After: kind},
			{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: requesterID},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusApproved)},
			{Field: "approvedDurationMinutes", Operation: model.AuditChangeAdd, After: durationMinutes},
			{Field: "expiresAt", Operation: model.AuditChangeAdd, After: expiresAt.UTC().Format(time.RFC3339)},
		}
		changes = appendRevealScopeChanges(changes)
		changes = append(changes, imAuditChannelChanges(auditCtx)...)
		if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "query_access_request.approved", "approved", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im approve query access tx: %w", err)
		}
		return string(model.QueryAccessRequestStatusApproved), nil

	case model.IMCallbackActionReject:
		note := reason
		if note == "" {
			note = "Rejected via IM callback"
		}
		if curStep != nil {
			tsStr := formatMySQLUTC(nowMS)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im reject query access workflow step: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
				where ticket_kind = ? and ticket_id = ? and workflow_round = ? and status = 'pending'
			`, tsStr, tsStr, model.ApprovalTicketKindQueryAccess, id, curStep.WorkflowRound); err != nil {
				return "", fmt.Errorf("im skip remaining query access workflow steps: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update query_access_requests
			set status = 'rejected',
			    reviewer_user_id = ?,
			    decision_note = ?,
			    updated_at = ?
			where id = ? and status = 'pending' and requester_user_id <> ?
		`, actor.ID, note, nowMS, id, actor.ID); err != nil {
			return "", fmt.Errorf("im reject query access request: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "requestId", Operation: model.AuditChangeAdd, After: id},
			{Field: "kind", Operation: model.AuditChangeAdd, After: kind},
			{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: requesterID},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusRejected)},
			{Field: "decisionNote", Operation: model.AuditChangeAdd, After: note},
		}
		changes = appendRevealScopeChanges(changes)
		changes = append(changes, imAuditChannelChanges(auditCtx)...)
		if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "query_access_request.rejected", "rejected", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im reject query access tx: %w", err)
		}
		return string(model.QueryAccessRequestStatusRejected), nil

	default:
		return "", service.ErrIMCallbackProductionForbidden
	}
}

// ProcessIMDataExportDecision approves or rejects a pending non-production
// governed data_export_requests ticket strictly for an admin operator.
// Production targets and unknown tiers are hard-blocked (ADR-7).
func (r *IMApprovalRepository) ProcessIMDataExportDecision(
	ctx context.Context,
	actor service.AuthenticatedUser,
	ticketID uint64,
	expectedVersion uint64,
	action string,
	reason string,
	auditCtx service.IMApprovalAuditContext,
	now time.Time,
) (string, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin im data export decision tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order: 1) data_export_requests (FOR UPDATE), 2) resources (FOR UPDATE),
	// 3) environments (FOR SHARE). Serializes concurrent inventory environment
	// reassignment or archival against the IM approval commit under READ COMMITTED.
	var (
		id           uint64
		targetResID  uint64
		requesterID  uint64
		specSHA256   string
		status       string
		curVer       uint64
		engine       string
		dbName       string
		schemaName   string
		format       string
		maxRows      int
		maskMode     string
		ticketReason string
	)
	if err := tx.QueryRowContext(ctx, `
		select d.id, d.target_resource_id, d.requester_user_id, d.spec_sha256, d.status, d.version,
		       d.engine, d.database_name, d.schema_name, d.format, d.max_rows, d.masking_mode, d.reason
		from data_export_requests d
		where d.id = ?
		for update
	`, ticketID).Scan(
		&id, &targetResID, &requesterID, &specSHA256, &status, &curVer,
		&engine, &dbName, &schemaName, &format, &maxRows, &maskMode, &ticketReason,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrDataExportNotFound
		}
		return "", fmt.Errorf("lock data export ticket for im decision: %w", err)
	}

	resQuery := `
		select r.environment_id, r.archived_at, coalesce(nullif(r.display_name, ''), r.name)
		from resources r
		where r.id = ?
	`
	resArgs := []any{targetResID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		resQuery += " and (" + pred + ")"
		resArgs = append(resArgs, predArgs...)
	}
	resQuery += " for update"

	var (
		envID      sql.Null[uint64]
		archivedAt sql.NullTime
		targetName sql.NullString
	)
	if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&envID, &archivedAt, &targetName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrDataExportNotFound
		}
		return "", fmt.Errorf("lock target resource for im data export decision: %w", err)
	}
	if archivedAt.Valid {
		return "", service.ErrDataExportNotFound
	}
	var envTierNull sql.NullString
	if envID.Valid {
		if err := tx.QueryRowContext(ctx, `select tier from environments where id = ? for share`, envID.V).Scan(&envTierNull); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("read target environment tier for im data export decision: %w", err)
		}
	}
	// ADR-7 HARD NON-PRODUCTION BOUNDARY: production or unknown tiers require Console Step-Up TOTP.
	if !model.IsNonProductionEnvironmentTier(nullStringToPtr(envTierNull)) {
		return "", service.ErrIMCallbackProductionForbidden
	}

	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, targetResID)
	if err != nil {
		return "", err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindDataExport, id)
	if err != nil {
		return "", err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		// Preserve legacy no-policy error ordering: admin role check precedes
		// self-approval and conflict checks.
		if actor.Role != "admin" {
			return "", service.ErrQueryCredentialForbidden
		}
		if requesterID == actor.ID {
			return "", service.ErrDataExportSelfApprovalForbidden
		}
		if status != model.DataExportStatusPendingApproval {
			return "", service.ErrDataExportConflict
		}
		if expectedVersion > 0 && curVer != expectedVersion {
			return "", service.ErrChangeSpecChanged
		}
		if auditCtx.StepOrder > 0 {
			return "", service.ErrChangeSpecChanged
		}
	} else {
		if status != model.DataExportStatusPendingApproval {
			return "", service.ErrDataExportConflict
		}
		if expectedVersion > 0 && curVer != expectedVersion {
			return "", service.ErrChangeSpecChanged
		}
		if auditCtx.StepOrder > 0 && auditCtx.StepOrder != curStep.StageOrder {
			return "", service.ErrChangeSpecChanged
		}
		if requesterID == actor.ID {
			return "", service.ErrDataExportSelfApprovalForbidden
		}
		if action == model.IMCallbackActionApprove && curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, actor.ID, curStep.StageOrder) {
			return "", service.ErrDataExportSelfApprovalForbidden
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, actor.ID)
		if err != nil {
			return "", err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return "", service.ErrQueryCredentialForbidden
		}
	}

	ts := now.UTC().Truncate(time.Microsecond)
	switch action {
	case model.IMCallbackActionApprove:
		note := reason
		if note == "" {
			note = "Approved via IM callback"
		}
		if curStep != nil && nextStep != nil {
			tsStr := formatMySQLUTC(ts)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve data export workflow step: %w", err)
			}
			nextVer := curVer + 1
			if _, err := tx.ExecContext(ctx, `
				update data_export_requests
				set version = ?, updated_at = ?
				where id = ? and status = 'pending_approval'
			`, nextVer, ts, id); err != nil {
				return "", fmt.Errorf("im bump data export version: %w", err)
			}
			changes := append([]model.AuditChange{
				{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
				{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
				{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
			}, imAuditChannelChanges(auditCtx)...)
			if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "approval_workflow.stage_approved", "succeeded", changes); err != nil {
				return "", err
			}
			envTierStr := ""
			if envTierNull.Valid {
				envTierStr = envTierNull.String
			}
			payloadJSON, err := outbox.MarshalSanitizedDataExportPayload(outbox.DataExportPayloadInput{
				OccurredAt:         ts,
				TicketID:           id,
				EntityVersion:      nextVer,
				StepOrder:          nextStep.StageOrder,
				StageLabel:         nextStep.StageLabel,
				TotalStages:        len(workflowSteps),
				TargetResourceID:   targetResID,
				TargetName:         targetName.String,
				Engine:             engine,
				DatabaseName:       dbName,
				SchemaName:         schemaName,
				Format:             format,
				MaxRows:            maxRows,
				MaskingMode:        maskMode,
				Reason:             ticketReason,
				Status:             model.DataExportStatusPendingApproval,
				RequesterUserID:    requesterID,
				EnvironmentTier:    envTierStr,
				IMApprovalEligible: true,
			})
			if err != nil {
				return "", err
			}
			dedupeKey := fmt.Sprintf("data_export:%d:submitted:v%d:s%d", id, nextVer, nextStep.StageOrder)
			if err := insertOutboxEventWithTypeTx(
				ctx, tx,
				model.IMCallbackEntityDataExportTicket,
				model.WebhookEventDataExportSubmitted,
				id,
				nextVer,
				dedupeKey,
				owningTeamID,
				payloadJSON,
			); err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", fmt.Errorf("commit im stage approve data export tx: %w", err)
			}
			return model.DataExportStatusPendingApproval, nil
		}
		if curStep != nil {
			tsStr := formatMySQLUTC(ts)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im approve final data export workflow step: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx, `
			update data_export_requests
			set status = 'approved',
			    reviewer_user_id = ?,
			    decision_note = ?,
			    approved_at = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?
			  and status = 'pending_approval'
			  and requester_user_id <> ?
		`, actor.ID, note, ts, ts, id, actor.ID)
		if err != nil {
			return "", fmt.Errorf("im approve data export ticket: %w", err)
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			return "", service.ErrDataExportConflict
		}
		changes := append([]model.AuditChange{
			{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusPendingApproval, After: model.DataExportStatusApproved},
			{Field: "specSha256", Operation: model.AuditChangeUpdate, After: specSHA256},
		}, imAuditChannelChanges(auditCtx)...)
		if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "data_export.approved", "succeeded", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im approve data export tx: %w", err)
		}
		return model.DataExportStatusApproved, nil

	case model.IMCallbackActionReject:
		note := reason
		if note == "" {
			note = "Rejected via IM callback"
		}
		if curStep != nil {
			tsStr := formatMySQLUTC(ts)
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
				where id = ? and status = 'pending'
			`, actor.ID, tsStr, note, tsStr, curStep.ID); err != nil {
				return "", fmt.Errorf("im reject data export workflow step: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				update approval_workflow_steps
				set status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
				where ticket_kind = ? and ticket_id = ? and workflow_round = ? and status = 'pending'
			`, tsStr, tsStr, model.ApprovalTicketKindDataExport, id, curStep.WorkflowRound); err != nil {
				return "", fmt.Errorf("im skip remaining data export workflow steps: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx, `
			update data_export_requests
			set status = 'rejected',
			    reviewer_user_id = ?,
			    decision_note = ?,
			    rejected_at = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?
			  and status = 'pending_approval'
			  and requester_user_id <> ?
		`, actor.ID, note, ts, ts, id, actor.ID)
		if err != nil {
			return "", fmt.Errorf("im reject data export ticket: %w", err)
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			return "", service.ErrDataExportConflict
		}
		changes := append([]model.AuditChange{
			{Field: "exportId", Operation: model.AuditChangeUpdate, After: id},
			{Field: "status", Operation: model.AuditChangeUpdate, Before: model.DataExportStatusPendingApproval, After: model.DataExportStatusRejected},
			{Field: "decisionNote", Operation: model.AuditChangeAdd, After: note},
		}, imAuditChannelChanges(auditCtx)...)
		if err := insertAuditEventWithChanges(ctx, tx, actor.ID, targetResID, "data_export.rejected", "succeeded", changes); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", fmt.Errorf("commit im reject data export tx: %w", err)
		}
		return model.DataExportStatusRejected, nil

	default:
		return "", service.ErrIMCallbackProductionForbidden
	}
}

var _ service.IMApprovalRepository = (*IMApprovalRepository)(nil)
