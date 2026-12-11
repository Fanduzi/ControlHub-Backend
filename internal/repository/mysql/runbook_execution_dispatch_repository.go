package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ClaimExecutionForDispatch executes Phase 1 of two-phase dispatch ([W1-P0-7],
// [W1-P0-9]): locks the execution FOR UPDATE, verifies approval freshness,
// params_sha256, target.version == pinned target_version (409 target_version_changed),
// live production MFA, and FOR SHARE change_freeze evaluation, transitions
// approved -> running with a 60s lease, and COMMITS BEFORE ANY OUTBOUND HTTP!
func (r *RunbookExecutionRepository) ClaimExecutionForDispatch(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.RunbookExecutionExecuteRequest,
) (*service.ClaimedRunbookExecution, error) {
	_ = r.ReapStaleRunningExecutions(ctx)

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin claim runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `select now(6)`).Scan(&dbNow); err != nil {
		return nil, fmt.Errorf("read db now(6): %w", err)
	}
	dbNow = dbNow.UTC()

	cur, storedParamsHash, err := lockScopedRunbookExecutionTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if cur.Status != model.RunbookExecStatusApproved {
		return nil, service.ErrRunbookExecutionInvalidState
	}
	if cur.ApprovalExpiresAt != nil && !cur.ApprovalExpiresAt.UTC().After(dbNow) {
		return nil, service.ErrRunbookApprovalExpired
	}
	_, recomputedHash, err := model.CanonicalizeParamsJSON(cur.Params)
	if err != nil || !bytes.Equal(storedParamsHash, recomputedHash[:]) {
		return nil, service.ErrRunbookExecutionInvalidState
	}

	envTier, err := loadEnvironmentTierTx(ctx, tx, cur.ScopeEnvironmentID)
	if err != nil {
		return nil, err
	}

	ver, err := scanRunbookVersion(tx.QueryRowContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ? and version = ?
	`, cur.RunbookID, cur.RunbookVersion))
	if err != nil {
		return nil, fmt.Errorf("load pinned runbook version: %w", err)
	}

	var targetRec *model.RunbookTargetRecord
	if cur.TargetID != nil {
		rec, tErr := scanRunbookTargetRecord(tx.QueryRowContext(ctx, `select `+runbookTargetSelectCols+runbookTargetFrom+` where rt.id = ? for share of rt`, *cur.TargetID))
		if tErr != nil {
			if errors.Is(tErr, sql.ErrNoRows) {
				return nil, service.ErrRunbookTargetNotFound
			}
			return nil, tErr
		}
		if !rec.Enabled {
			return nil, service.ErrRunbookTargetDisabled
		}
		if cur.TargetVersion == nil || rec.Version != *cur.TargetVersion {
			return nil, service.ErrRunbookTargetVersionChanged
		}
		targetRec = &rec
	}

	// Fail closed across BOTH execution scope and pinned target scope ([BLOCK-P0-1]).
	targetProdOrGlobal := targetRec != nil && (targetRec.ScopeEnvironmentID == nil || isProdOrGlobalTier(targetRec.EnvironmentTier))
	if isProdOrGlobalTier(envTier) || targetProdOrGlobal {
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return nil, err
		}
	}

	var (
		usedOverride   bool
		overrideWinID  *uint64
		overrideByID   *uint64
		overrideReason *string
		overrideAt     *time.Time
	)
	if ver.ActionKind != model.RunbookActionSOPOnly {
		freezes, fErr := listActiveChangeFreezesForShareTx(ctx, tx)
		if fErr != nil {
			return nil, fErr
		}
		blocking := findBlockingChangeFreezes(freezes, cur.Scope())
		if targetRec != nil && cur.ScopeEnvironmentID != nil &&
			(targetRec.ScopeEnvironmentID == nil || *targetRec.ScopeEnvironmentID != *cur.ScopeEnvironmentID) {
			seen := make(map[uint64]struct{}, len(blocking))
			for _, bw := range blocking {
				seen[bw.ID] = struct{}{}
			}
			targetScope := model.ScopeTuple{
				EnvironmentID: targetRec.ScopeEnvironmentID,
				OwnerID:       cur.ScopeOwnerID,
				TeamID:        cur.OwningTeamID,
			}
			for _, bw := range findBlockingChangeFreezes(freezes, targetScope) {
				if _, exists := seen[bw.ID]; !exists {
					seen[bw.ID] = struct{}{}
					blocking = append(blocking, bw)
				}
			}
		}
		if len(blocking) > 0 {
			if !req.FreezeOverride {
				return nil, service.ErrChangeFreezeActive
			}
			if actor.Role != "admin" {
				return nil, service.ErrQueryCredentialForbidden
			}
			if actor.ID == cur.RequestedByUserID {
				return nil, service.ErrSelfApprovalForbidden
			}
			if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
				return nil, err
			}
			for _, bw := range blocking {
				if !bw.AllowEmergencyOverride {
					return nil, service.ErrChangeFreezeOverrideDenied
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
	}

	if _, err := tx.ExecContext(ctx, `
		update runbook_executions
		set status = 'running',
		    executed_by_user_id = ?,
		    freeze_override = ?,
		    freeze_override_window_id = ?,
		    freeze_override_by_user_id = ?,
		    freeze_override_reason = ?,
		    freeze_override_at = ?,
		    started_at = ?,
		    lease_expires_at = date_add(now(6), interval ? second),
		    updated_at = ?
		where id = ? and status = 'approved'
	`, actor.ID, boolToTinyInt(usedOverride), nullableUint64Ptr(overrideWinID),
		nullableUint64Ptr(overrideByID), nullableStringPtr(overrideReason), nullableTimePtr(overrideAt),
		dbNow, model.DefaultRunbookExecutionLeaseSecs, dbNow, cur.ID); err != nil {
		return nil, fmt.Errorf("claim runbook execution for dispatch: %w", err)
	}

	actorID := actor.ID
	if usedOverride {
		ovChanges := []model.AuditChange{
			{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
			{Field: "runbookExecution.freezeOverrideWindowId", Operation: model.AuditChangeAdd, After: *overrideWinID},
			{Field: "runbookExecution.freezeOverrideReason", Operation: model.AuditChangeAdd, After: *overrideReason},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.freeze_override", ovChanges); err != nil {
			return nil, err
		}
		ovPayload, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeFreezeOverride,
			OccurredAt:       dbNow,
			ActorUserID:      &actorID,
			TargetResourceID: cur.ResourceID,
			EntityType:       "runbook_execution",
			EntityID:         cur.ID,
			EntityKey:        cur.ExecutionKey,
			Title:            cur.RunbookName,
			Status:           model.RunbookExecStatusRunning,
			FreezeOverride:   true,
			ConsolePath:      fmt.Sprintf("/runbook-executions/%d", cur.ID),
		})
		if err != nil {
			return nil, err
		}
		ovDedupe := fmt.Sprintf("runbook_execution:%d:freeze_override", cur.ID)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "runbook_execution", model.WebhookEventChangeFreezeOverride, cur.ID, 1, ovDedupe, cur.OwningTeamID, ovPayload); err != nil {
			return nil, err
		}
	}

	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
		{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusRunning},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.started", changes); err != nil {
		return nil, err
	}

	claimed, err := loadRunbookExecutionTx(ctx, tx, cur.ID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit claim runbook execution tx: %w", err)
	}
	return &service.ClaimedRunbookExecution{
		Execution:      claimed,
		RunbookVersion: ver,
		Target:         targetRec,
	}, nil
}

// FinalizeExecutionDispatch executes Phase 2 of two-phase dispatch: persists
// redacted output, status, atomic audit, outbox event, and automatic incident
// link + timeline entry when linked_incident_id is set.
func (r *RunbookExecutionRepository) FinalizeExecutionDispatch(
	ctx context.Context,
	actorUserID uint64,
	execID uint64,
	finalStatus string,
	httpStatus *int,
	outputSummary string,
	errorCode string,
) (model.RunbookExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("begin finalize runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `select now(6)`).Scan(&dbNow); err != nil {
		return model.RunbookExecution{}, err
	}
	dbNow = dbNow.UTC()

	cur, _, err := scanRunbookExecution(tx.QueryRowContext(ctx, `select `+runbookExecSelectCols+runbookExecBaseFrom+` where x.id = ? for update of x`, execID))
	if err != nil {
		return model.RunbookExecution{}, err
	}
	// If the lease was already reaped to 'unknown' (or otherwise finalized),
	// do not emit contradictory audit, outbox, or incident timeline side effects.
	if cur.Status != model.RunbookExecStatusRunning {
		return cur, nil
	}
	var httpArg, outArg, errArg any
	if httpStatus != nil {
		httpArg = *httpStatus
	}
	if outputSummary != "" {
		outArg = outputSummary
	}
	if errorCode != "" {
		errArg = errorCode
	}
	updRes, err := tx.ExecContext(ctx, `
		update runbook_executions
		set status = ?,
		    http_status = ?,
		    output_summary = ?,
		    error_code = ?,
		    lease_expires_at = null,
		    completed_at = ?,
		    updated_at = ?
		where id = ? and status = 'running'
	`, finalStatus, httpArg, outArg, errArg, dbNow, dbNow, execID)
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("finalize runbook execution: %w", err)
	}
	if affected, affErr := updRes.RowsAffected(); affErr != nil || affected != 1 {
		return cur, nil
	}

	if cur.LinkedIncidentID != nil {
		verCopy := cur.RunbookVersion
		if err := insertIncidentLinkTx(ctx, tx, *cur.LinkedIncidentID, model.IncidentLinkTypeRunbook, cur.RunbookID, &verCopy, actorUserID, dbNow); err != nil {
			return model.RunbookExecution{}, err
		}
		actorPtr := &actorUserID
		msg := fmt.Sprintf("Runbook %s v%d (%s) %s", cur.RunbookSlug, cur.RunbookVersion, cur.ExecutionKey, finalStatus)
		if err := insertIncidentTimelineTx(ctx, tx, *cur.LinkedIncidentID, model.IncidentTimelineRunbookExecuted, actorPtr, msg, "", dbNow); err != nil {
			return model.RunbookExecution{}, err
		}
	}

	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
		{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: model.RunbookExecStatusRunning, After: finalStatus},
	}
	if errorCode != "" {
		changes = append(changes, model.AuditChange{Field: "runbookExecution.errorCode", Operation: model.AuditChangeAdd, After: errorCode})
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, cur.ResourceID, "runbook.execution.completed", changes); err != nil {
		return model.RunbookExecution{}, err
	}

	actorPtr := &actorUserID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventRunbookExecuted,
		OccurredAt:       dbNow,
		ActorUserID:      actorPtr,
		TargetResourceID: cur.ResourceID,
		EntityType:       "runbook_execution",
		EntityID:         cur.ID,
		EntityKey:        cur.ExecutionKey,
		Title:            cur.RunbookName,
		Status:           finalStatus,
		FreezeOverride:   cur.FreezeOverride,
		ConsolePath:      fmt.Sprintf("/runbook-executions/%d", cur.ID),
	})
	if err != nil {
		return model.RunbookExecution{}, err
	}
	dedupeKey := fmt.Sprintf("runbook_execution:%d:executed:%s", cur.ID, finalStatus)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "runbook_execution", model.WebhookEventRunbookExecuted, cur.ID, 2, dedupeKey, cur.OwningTeamID, payloadJSON); err != nil {
		return model.RunbookExecution{}, err
	}

	finalized, err := loadRunbookExecutionTx(ctx, tx, execID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("commit finalize runbook execution tx: %w", err)
	}
	return finalized, nil
}
