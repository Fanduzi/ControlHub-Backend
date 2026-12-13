package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

const dbRemSelectCols = `
	id, action_key, idempotency_key, resource_id, target_generation,
	engine, action_kind, target_session_ref, observation_handle_sha256, fingerprint_json, reason,
	actor_user_id, step_up_proof_ref, status, outcome_code, outcome_summary,
	linked_incident_id, created_at, updated_at
`

// GetRemediationByActorIdempotency fetches an existing remediation action by
// (actor_user_id, idempotency_key), returning (nil, nil) if none exists.
func (r *DBDiagnosticsRepository) GetRemediationByActorIdempotency(
	ctx context.Context,
	actorUserID uint64,
	idempotencyKey string,
) (*model.DBRemediationAction, error) {
	act, err := scanDBRemediationAction(r.db.QueryRowContext(ctx, `
		select `+dbRemSelectCols+`
		from db_remediation_actions
		where actor_user_id = ? and idempotency_key = ?
	`, actorUserID, idempotencyKey))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get db remediation by idempotency key: %w", err)
	}
	return &act, nil
}

// CommitRemediationIntent executes Phase 1 of controlled database remediation:
// locks the target binding FOR UPDATE, verifies generation/version match,
// checks idempotency ownership and single-use observation_handle_sha256, and
// commits an intent_committed row with unique action_key (REM-000001) BEFORE
// touching the target database.
//
// Returns (action, true, nil) ONLY to the single caller that inserted the row
// and owns Phase 2 dispatch. Concurrent/duplicate (actor_user_id, idempotency_key)
// requests receive (existing, false, nil) and MUST NOT dispatch a second signal.
func (r *DBDiagnosticsRepository) CommitRemediationIntent(
	ctx context.Context,
	in service.DBRemediationCommitInput,
) (model.DBRemediationAction, bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBRemediationAction{}, false, fmt.Errorf("begin commit db remediation intent tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		lockedGen     uint64
		lockedVersion uint64
		enabledInt    int
	)
	if err := tx.QueryRowContext(ctx, `
		select target_generation, version, enabled
		from db_diagnostic_targets
		where resource_id = ?
		for update
	`, in.ResourceID).Scan(&lockedGen, &lockedVersion, &enabledInt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBRemediationAction{}, false, service.ErrDBDiagTargetNotFound
		}
		return model.DBRemediationAction{}, false, fmt.Errorf("lock db diagnostic target for remediation intent: %w", err)
	}
	if enabledInt == 0 {
		return model.DBRemediationAction{}, false, service.ErrDBDiagTargetUnsupported
	}
	if lockedGen != in.ExpectedGeneration || lockedVersion != in.ExpectedTargetVersion {
		return model.DBRemediationAction{}, false, service.ErrDBRemediationHandleInvalid
	}

	// Check existing idempotency key under the target row lock first so two
	// concurrent callers on the same target with different handles resolve
	// deterministically with created=false for the loser.
	existingTx, existErr := scanDBRemediationAction(tx.QueryRowContext(ctx, `
		select `+dbRemSelectCols+`
		from db_remediation_actions
		where actor_user_id = ? and idempotency_key = ?
		for update
	`, in.ActorUserID, in.IdempotencyKey))
	if existErr == nil {
		return existingTx, false, nil
	}
	if !errors.Is(existErr, sql.ErrNoRows) {
		return model.DBRemediationAction{}, false, fmt.Errorf("check db remediation idempotency inside tx: %w", existErr)
	}

	// Single-use observationHandle check under the target row lock.
	var alreadyUsed bool
	if err := tx.QueryRowContext(ctx, `
		select exists(
			select 1
			from db_remediation_actions
			where observation_handle_sha256 = ?
			limit 1
		)
	`, in.ObservationHandleSHA256).Scan(&alreadyUsed); err != nil {
		return model.DBRemediationAction{}, false, fmt.Errorf("check observation handle reuse: %w", err)
	}
	if alreadyUsed {
		return model.DBRemediationAction{}, false, service.ErrDBRemediationHandleInvalid
	}

	nowUTC := in.Now.UTC().Truncate(time.Microsecond)
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC().Truncate(time.Microsecond)
	}
	tmpKey := newTempEntityKey("TMPREM")
	res, err := tx.ExecContext(ctx, `
		insert into db_remediation_actions (
			action_key, idempotency_key, resource_id, target_generation,
			scope_environment_id, scope_owner_id, owning_team_id,
			engine, action_kind, target_session_ref, observation_handle_sha256,
			fingerprint_json, reason, actor_user_id, step_up_proof_ref,
			status, outcome_code, outcome_summary, linked_incident_id,
			created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, null, '', ?, ?, ?)
	`, tmpKey, in.IdempotencyKey, in.ResourceID, lockedGen,
		nullableUint64Ptr(in.ScopeEnvironmentID), nullableUint64Ptr(in.ScopeOwnerID), nullableUint64Ptr(in.OwningTeamID),
		in.Engine, in.ActionKind, in.TargetSessionRef, in.ObservationHandleSHA256,
		in.FingerprintJSON, in.Reason, in.ActorUserID, in.StepUpProofRef,
		model.DBRemStatusIntentCommitted, nullableUint64Ptr(in.LinkedIncidentID),
		nowUTC, nowUTC)
	if err != nil {
		var me *mysqldriver.MySQLError
		if errors.As(err, &me) {
			if me.Number == 1062 && strings.Contains(me.Message, "uk_db_rem_actor_idem") {
				_ = tx.Rollback()
				existing, rErr := r.GetRemediationByActorIdempotency(ctx, in.ActorUserID, in.IdempotencyKey)
				if rErr != nil {
					return model.DBRemediationAction{}, false, rErr
				}
				if existing != nil {
					return *existing, false, nil
				}
				return model.DBRemediationAction{}, false, service.ErrConflict
			}
			if me.Number == 1452 && strings.Contains(me.Message, "fk_db_rem_incident") {
				return model.DBRemediationAction{}, false, fmt.Errorf("%w: linkedIncidentId does not reference an existing incident", service.ErrValidationFailed)
			}
		}
		return model.DBRemediationAction{}, false, fmt.Errorf("insert db remediation intent: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.DBRemediationAction{}, false, err
	}
	actionID := uint64(id64)
	actionKey := fmt.Sprintf("REM-%06d", actionID)
	if _, err := tx.ExecContext(ctx, `
		update db_remediation_actions
		set action_key = ?, updated_at = ?
		where id = ?
	`, actionKey, nowUTC, actionID); err != nil {
		return model.DBRemediationAction{}, false, fmt.Errorf("assign db remediation action key: %w", err)
	}

	created, err := scanDBRemediationAction(tx.QueryRowContext(ctx, `select `+dbRemSelectCols+` from db_remediation_actions where id = ?`, actionID))
	if err != nil {
		return model.DBRemediationAction{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBRemediationAction{}, false, fmt.Errorf("commit db remediation intent tx: %w", err)
	}
	return created, true, nil
}

// FinalizeRemediationWithAuditAndOutbox executes Phase 3: durably transitions
// an intent_committed row to its single terminal status/outcome and atomically
// emits sanitized audit_events and ops_event_outbox (db.remediation.executed)
// containing ONLY fixed enum codes and IDs (never raw operator reason or SQL).
func (r *DBDiagnosticsRepository) FinalizeRemediationWithAuditAndOutbox(
	ctx context.Context,
	in service.DBRemediationFinalizeInput,
) (model.DBRemediationAction, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("begin finalize db remediation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBRemediationAction(tx.QueryRowContext(ctx, `
		select `+dbRemSelectCols+`
		from db_remediation_actions
		where id = ?
		for update
	`, in.ActionID))
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("lock db remediation action for finalize: %w", err)
	}
	if cur.Status != model.DBRemStatusIntentCommitted {
		return model.DBRemediationAction{}, service.ErrDBRemediationAlreadyFinalized
	}

	nowUTC := in.Now.UTC().Truncate(time.Microsecond)
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC().Truncate(time.Microsecond)
	}
	outcomeCode := strings.TrimSpace(in.OutcomeCode)
	var outcomeCodeArg any
	if outcomeCode != "" {
		outcomeCodeArg = outcomeCode
	}
	summary := model.CleanAlertText(in.OutcomeSummary, 500, false)

	updRes, err := tx.ExecContext(ctx, `
		update db_remediation_actions
		set status = ?, outcome_code = ?, outcome_summary = ?, updated_at = ?
		where id = ? and status = ?
	`, in.Status, outcomeCodeArg, summary, nowUTC, cur.ID, model.DBRemStatusIntentCommitted)
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("update finalized db remediation action: %w", err)
	}
	affected, err := updRes.RowsAffected()
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("check finalized db remediation rows affected: %w", err)
	}
	if affected != 1 {
		return model.DBRemediationAction{}, service.ErrDBRemediationAlreadyFinalized
	}

	// Atomic audit event: fixed enum codes & IDs ONLY — NEVER copy free-form reason!
	resIDCopy := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "dbRemediation.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "dbRemediation.actionKey", Operation: model.AuditChangeUpdate, After: cur.ActionKey},
		{Field: "dbRemediation.engine", Operation: model.AuditChangeUpdate, After: cur.Engine},
		{Field: "dbRemediation.actionKind", Operation: model.AuditChangeUpdate, After: cur.ActionKind},
		{Field: "dbRemediation.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: in.Status},
		{Field: "dbRemediation.outcomeCode", Operation: model.AuditChangeUpdate, After: outcomeCode},
	}
	if err := insertOperationalAuditTx(ctx, tx, in.ActorUserID, &resIDCopy, model.WebhookEventDBRemediationExecuted, changes); err != nil {
		return model.DBRemediationAction{}, err
	}

	// Atomic outbox event: strictly sanitized payload (zero reason, SQL, or credentials).
	payloadJSON, err := outbox.MarshalSanitizedDBRemediationPayload(outbox.DBRemediationPayloadInput{
		ActionKey:   cur.ActionKey,
		ResourceID:  cur.ResourceID,
		Engine:      cur.Engine,
		ActionKind:  cur.ActionKind,
		Status:      in.Status,
		OutcomeCode: outcomeCode,
		ActorUserID: in.ActorUserID,
		OccurredAt:  nowUTC,
	})
	if err != nil {
		return model.DBRemediationAction{}, err
	}
	dedupeKey := fmt.Sprintf("db_remediation:%d:%s", cur.ID, in.Status)
	if err := insertOutboxEventWithTypeTx(
		ctx, tx,
		"db_remediation",
		model.WebhookEventDBRemediationExecuted,
		cur.ID,
		1,
		dedupeKey,
		in.OwningTeamID,
		payloadJSON,
	); err != nil {
		return model.DBRemediationAction{}, err
	}

	updated, err := scanDBRemediationAction(tx.QueryRowContext(ctx, `select `+dbRemSelectCols+` from db_remediation_actions where id = ?`, cur.ID))
	if err != nil {
		return model.DBRemediationAction{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("commit finalize db remediation tx: %w", err)
	}
	return updated, nil
}

// ListRemediations returns paginated remediation actions scoped strictly to
// (resource_id, target_generation).
func (r *DBDiagnosticsRepository) ListRemediations(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	page, pageSize int,
) ([]model.DBRemediationAction, int, error) {
	var total int
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from db_remediation_actions
		where resource_id = ? and target_generation = ?
	`, resourceID, targetGeneration).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count db remediation actions: %w", err)
	}

	offset := (page - 1) * pageSize
	rows, err := r.db.QueryContext(ctx, `
		select `+dbRemSelectCols+`
		from db_remediation_actions
		where resource_id = ? and target_generation = ?
		order by created_at desc, id desc
		limit ? offset ?
	`, resourceID, targetGeneration, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list db remediation actions: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBRemediationAction, 0)
	for rows.Next() {
		act, scanErr := scanDBRemediationAction(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, act)
	}
	return items, total, rows.Err()
}

func scanDBRemediationAction(s alertRowScanner) (model.DBRemediationAction, error) {
	var act model.DBRemediationAction
	var fpRaw []byte
	var outcomeCode sql.NullString
	var linkedInc sql.Null[uint64]
	if err := s.Scan(
		&act.ID, &act.ActionKey, &act.IdempotencyKey, &act.ResourceID, &act.TargetGeneration,
		&act.Engine, &act.ActionKind, &act.TargetSessionRef, &act.ObservationHandleSHA256, &fpRaw, &act.Reason,
		&act.ActorUserID, &act.StepUpProofRef, &act.Status, &outcomeCode, &act.OutcomeSummary,
		&linkedInc, &act.CreatedAt, &act.UpdatedAt,
	); err != nil {
		return model.DBRemediationAction{}, err
	}
	if len(fpRaw) > 0 {
		act.FingerprintJSON = json.RawMessage(append([]byte(nil), fpRaw...))
	} else {
		act.FingerprintJSON = json.RawMessage("{}")
	}
	act.OutcomeCode = nullStringToPtr(outcomeCode)
	act.LinkedIncidentID = nullUint64ToPtr(linkedInc)
	act.CreatedAt = act.CreatedAt.UTC()
	act.UpdatedAt = act.UpdatedAt.UTC()
	return act, nil
}

var _ service.DBRemediationRepository = (*DBDiagnosticsRepository)(nil)
