package mysql

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// RunbookExecutionRepository implements approval-pinned two-phase runbook
// execution persistence with anti-TOCTOU target_version verification, FOR SHARE
// change-freeze locking, stale lease reaping to unknown, and incident linking.
type RunbookExecutionRepository struct {
	db *sql.DB
}

// NewRunbookExecutionRepository constructs a MySQL-backed RunbookExecutionRepository.
func NewRunbookExecutionRepository(db *sql.DB) *RunbookExecutionRepository {
	return &RunbookExecutionRepository{db: db}
}

const runbookExecSelectCols = `
	x.id, x.execution_key, x.runbook_id, rb.slug, rb.name, rv.action_kind, x.runbook_version,
	x.target_id, x.target_version, x.resource_id, x.scope_environment_id, x.scope_owner_id, x.owning_team_id,
	x.linked_incident_id, x.linked_change_id, x.dry_run, x.params_json, x.params_sha256,
	x.status, x.requested_by_user_id, x.approved_by_user_id, x.approved_at, x.approval_expires_at,
	x.rejected_by_user_id, x.rejection_reason, x.executed_by_user_id,
	x.freeze_override, x.freeze_override_window_id, x.freeze_override_by_user_id,
	x.freeze_override_reason, x.freeze_override_at,
	x.lease_expires_at, x.http_status, x.output_summary, x.error_code,
	x.started_at, x.completed_at, x.created_at, x.updated_at,
	u_req.display_name, u_req.email,
	u_app.display_name, u_rej.display_name, u_exe.display_name,
	rt.name, rt.target_type,
	r.name, r.display_name, r.environment_id, r.owner_id,
	e.name, e.tier,
	t.name
`

const runbookExecBaseFrom = `
	from runbook_executions x
	join runbooks rb on rb.id = x.runbook_id
	join runbook_versions rv on rv.runbook_id = x.runbook_id and rv.version = x.runbook_version
	left join users u_req on u_req.id = x.requested_by_user_id
	left join users u_app on u_app.id = x.approved_by_user_id
	left join users u_rej on u_rej.id = x.rejected_by_user_id
	left join users u_exe on u_exe.id = x.executed_by_user_id
	left join runbook_targets rt on rt.id = x.target_id
	left join resources r on r.id = x.resource_id
	left join environments e on e.id = x.scope_environment_id
	left join teams t on t.id = x.owning_team_id
`

// ReapStaleRunningExecutions transitions abandoned running leases past
// lease_expires_at to status='unknown'. NEVER auto-retries mutating calls ([W1-P0-9]).
func (r *RunbookExecutionRepository) ReapStaleRunningExecutions(ctx context.Context) error {
	_, err := r.db.ExecContext(ctx, `
		update runbook_executions
		set status = 'unknown',
		    error_code = 'execution_lease_expired',
		    completed_at = utc_timestamp(6),
		    lease_expires_at = null,
		    updated_at = utc_timestamp(6)
		where status = 'running'
		  and lease_expires_at is not null
		  and lease_expires_at < utc_timestamp(6)
	`)
	return err
}

func (r *RunbookExecutionRepository) ListRunbookExecutions(ctx context.Context, q model.RunbookExecutionListQuery) ([]model.RunbookExecution, int, error) {
	_ = r.ReapStaleRunningExecutions(ctx)

	var conds []string
	var args []any
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "x.scope_environment_id", "x.scope_owner_id", "x.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if q.RunbookID != nil {
		conds = append(conds, "x.runbook_id = ?")
		args = append(args, *q.RunbookID)
	}
	if q.IncidentID != nil {
		conds = append(conds, "x.linked_incident_id = ?")
		args = append(args, *q.IncidentID)
	}
	if q.ChangeID != nil {
		conds = append(conds, "x.linked_change_id = ?")
		args = append(args, *q.ChangeID)
	}
	if len(q.Statuses) > 0 {
		conds = append(conds, "x.status in ("+buildInClause(len(q.Statuses))+")")
		for _, v := range q.Statuses {
			args = append(args, v)
		}
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+runbookExecBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count runbook executions: %w", err)
	}
	if total == 0 {
		return []model.RunbookExecution{}, 0, nil
	}
	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+runbookExecSelectCols+runbookExecBaseFrom+whereClause+`
		order by x.created_at desc, x.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list runbook executions: %w", err)
	}
	defer rows.Close()

	items := make([]model.RunbookExecution, 0, min(q.PageSize, total))
	for rows.Next() {
		item, _, scanErr := scanRunbookExecution(ctx, rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (r *RunbookExecutionRepository) GetRunbookExecutionByID(ctx context.Context, id uint64) (*model.RunbookExecution, error) {
	_ = r.ReapStaleRunningExecutions(ctx)
	query := `select ` + runbookExecSelectCols + runbookExecBaseFrom + ` where x.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "x.scope_environment_id", "x.scope_owner_id", "x.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	item, _, err := scanRunbookExecution(ctx, r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrRunbookExecutionNotFound
		}
		return nil, fmt.Errorf("get runbook execution: %w", err)
	}
	return &item, nil
}

// CreateRunbookExecutionWithAudit locks the published runbook version under
// FOR SHARE, validates parameters atomically against that exact immutable
// schema, rejects scope downgrades against pinned runbook/target scopes, and
// pins (runbook_id, published_version, target_id, target_version, params_sha256)
// ([W1-P0-7], [BLOCK-P0-1], [BLOCK-P0-2]).
func (r *RunbookExecutionRepository) CreateRunbookExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	runbookID uint64,
	req model.RunbookExecutionCreateRequest,
	now time.Time,
) (model.RunbookExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("begin create runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rbQuery := `select ` + runbookSelectCols + runbookBaseFrom + ` where r.id = ?`
	rbArgs := []any{runbookID}
	if pred, predArgs, restricted := runbookReadScopePredicate(ctx); restricted {
		rbQuery += " and (" + pred + ")"
		rbArgs = append(rbArgs, predArgs...)
	}
	rbQuery += " for share of r"
	rb, err := scanRunbook(tx.QueryRowContext(ctx, rbQuery, rbArgs...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RunbookExecution{}, service.ErrRunbookNotFound
		}
		return model.RunbookExecution{}, err
	}
	if rb.Status != model.RunbookStatusPublished || rb.PublishedVersion == nil {
		return model.RunbookExecution{}, service.ErrRunbookNotPublished
	}
	pubVer := *rb.PublishedVersion
	ver, err := scanRunbookVersion(tx.QueryRowContext(ctx, `
		select id, runbook_id, version, target_id, action_kind, sop_markdown,
		       parameters_schema_json, action_config_json, spec_sha256,
		       created_by_user_id, created_at
		from runbook_versions
		where runbook_id = ? and version = ?
	`, rb.ID, pubVer))
	if err != nil {
		return model.RunbookExecution{}, err
	}

	// Validate params atomically against the locked published version schema (no publish race).
	_, canonicalParamsJSON, paramsSHA, err := service.ValidateAndCanonicalizeRunbookParams(ver.ParametersSchema, req.Params)
	if err != nil {
		return model.RunbookExecution{}, err
	}

	// Reject any caller attempt to override scope dimensions pinned on the runbook ([BLOCK-P0-2]).
	if rb.ScopeEnvironmentID != nil && req.ScopeEnvironmentID != nil && *req.ScopeEnvironmentID != *rb.ScopeEnvironmentID {
		return model.RunbookExecution{}, fmt.Errorf("%w: scopeEnvironmentId cannot override runbook environment scope", service.ErrValidationFailed)
	}
	if rb.ScopeOwnerID != nil && req.ScopeOwnerID != nil && *req.ScopeOwnerID != *rb.ScopeOwnerID {
		return model.RunbookExecution{}, fmt.Errorf("%w: scopeOwnerId cannot override runbook owner scope", service.ErrValidationFailed)
	}
	if rb.OwningTeamID != nil && req.OwningTeamID != nil && *req.OwningTeamID != *rb.OwningTeamID {
		return model.RunbookExecution{}, fmt.Errorf("%w: owningTeamId cannot override runbook team scope", service.ErrValidationFailed)
	}

	effEnv := rb.ScopeEnvironmentID
	if effEnv == nil {
		effEnv = req.ScopeEnvironmentID
	}
	effOwner := rb.ScopeOwnerID
	if effOwner == nil {
		effOwner = req.ScopeOwnerID
	}
	effTeam := rb.OwningTeamID
	if effTeam == nil {
		effTeam = req.OwningTeamID
	}
	resolved, err := resolveAndValidateGovernanceScopeTx(
		ctx, tx, req.ResourceID, effEnv, effOwner, effTeam,
		service.ErrRunbookExecutionNotFound,
	)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if rb.ScopeEnvironmentID != nil && (resolved.EnvironmentID == nil || *resolved.EnvironmentID != *rb.ScopeEnvironmentID) {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution environment does not match runbook environment scope", service.ErrValidationFailed)
	}
	if rb.ScopeOwnerID != nil && (resolved.OwnerID == nil || *resolved.OwnerID != *rb.ScopeOwnerID) {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution owner does not match runbook owner scope", service.ErrValidationFailed)
	}
	if rb.OwningTeamID != nil && (resolved.TeamID == nil || *resolved.TeamID != *rb.OwningTeamID) {
		return model.RunbookExecution{}, fmt.Errorf("%w: execution team does not match runbook team scope", service.ErrValidationFailed)
	}

	if req.LinkedIncidentID != nil {
		if err := verifyScopedIncidentExistsTx(ctx, tx, *req.LinkedIncidentID); err != nil {
			return model.RunbookExecution{}, err
		}
	}
	if req.LinkedChangeID != nil {
		if _, _, err := lockScopedChangeRequestTx(ctx, tx, *req.LinkedChangeID); err != nil {
			return model.RunbookExecution{}, err
		}
	}

	var pinnedTargetVer *uint64
	var targetIsProdOrGlobal bool
	if ver.TargetID != nil {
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
		`, *ver.TargetID).Scan(&enabledInt, &tv, &tEnvNull, &tTierNull); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.RunbookExecution{}, service.ErrRunbookTargetNotFound
			}
			return model.RunbookExecution{}, err
		}
		if enabledInt == 0 {
			return model.RunbookExecution{}, service.ErrRunbookTargetDisabled
		}
		tEnvID := nullUint64ToPtr(tEnvNull)
		tEnvTier := nullStringToPtr(tTierNull)
		if tEnvID != nil && resolved.EnvironmentID != nil && *resolved.EnvironmentID != *tEnvID {
			return model.RunbookExecution{}, fmt.Errorf("%w: execution environment does not match pinned target environment", service.ErrValidationFailed)
		}
		targetIsProdOrGlobal = tEnvID == nil || isProdOrGlobalTier(tEnvTier)
		pinnedTargetVer = &tv
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	isProdOrGlobal := isProdOrGlobalTier(resolved.EnvironmentTier) || targetIsProdOrGlobal
	initialStatus := model.RunbookExecStatusPendingApproval
	autoApproveTTLSec := int64(0)
	if !rb.RequiresApproval && !isProdOrGlobal {
		initialStatus = model.RunbookExecStatusApproved
		autoApproveTTLSec = int64(model.DefaultRunbookApprovalTTL / time.Second)
	}

	tmpKey := newTempEntityKey("TMPRBX")
	var (
		res sql.Result
	)
	if autoApproveTTLSec > 0 {
		res, err = tx.ExecContext(ctx, `
			insert into runbook_executions (
				execution_key, runbook_id, runbook_version, target_id, target_version,
				resource_id, scope_environment_id, scope_owner_id, owning_team_id,
				linked_incident_id, linked_change_id, dry_run,
				params_json, params_sha256, status, requested_by_user_id,
				approval_expires_at, created_at, updated_at
			) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, date_add(utc_timestamp(6), interval ? second), utc_timestamp(6), utc_timestamp(6))
		`, tmpKey, rb.ID, ver.Version, nullableUint64Ptr(ver.TargetID), nullableUint64Ptr(pinnedTargetVer),
			nullableUint64Ptr(resolved.ResourceID), nullableUint64Ptr(resolved.EnvironmentID),
			nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
			nullableUint64Ptr(req.LinkedIncidentID), nullableUint64Ptr(req.LinkedChangeID),
			string(canonicalParamsJSON), paramsSHA[:], initialStatus, actor.ID,
			autoApproveTTLSec)
	} else {
		res, err = tx.ExecContext(ctx, `
			insert into runbook_executions (
				execution_key, runbook_id, runbook_version, target_id, target_version,
				resource_id, scope_environment_id, scope_owner_id, owning_team_id,
				linked_incident_id, linked_change_id, dry_run,
				params_json, params_sha256, status, requested_by_user_id,
				approval_expires_at, created_at, updated_at
			) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, NULL, ?, ?)
		`, tmpKey, rb.ID, ver.Version, nullableUint64Ptr(ver.TargetID), nullableUint64Ptr(pinnedTargetVer),
			nullableUint64Ptr(resolved.ResourceID), nullableUint64Ptr(resolved.EnvironmentID),
			nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
			nullableUint64Ptr(req.LinkedIncidentID), nullableUint64Ptr(req.LinkedChangeID),
			string(canonicalParamsJSON), paramsSHA[:], initialStatus, actor.ID,
			nowUTC, nowUTC)
	}
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("insert runbook execution: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.RunbookExecution{}, err
	}
	execID := uint64(id64)
	execKey := fmt.Sprintf("RBX-%06d", execID)
	if _, err := tx.ExecContext(ctx, `update runbook_executions set execution_key = ? where id = ?`, execKey, execID); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("assign execution key: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeAdd, After: execID},
		{Field: "runbookExecution.key", Operation: model.AuditChangeAdd, After: execKey},
		{Field: "runbookExecution.runbookId", Operation: model.AuditChangeAdd, After: rb.ID},
		{Field: "runbookExecution.runbookVersion", Operation: model.AuditChangeAdd, After: ver.Version},
		{Field: "runbookExecution.status", Operation: model.AuditChangeAdd, After: initialStatus},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, resolved.ResourceID, "runbook.execution.created", changes); err != nil {
		return model.RunbookExecution{}, err
	}

	created, err := loadRunbookExecutionTx(ctx, tx, execID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if initialStatus == model.RunbookExecStatusPendingApproval {
		envTier := ""
		if resolved.EnvironmentTier != nil {
			envTier = *resolved.EnvironmentTier
		}
		actorID := actor.ID
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:          model.WebhookEventRunbookApprovalRequested,
			OccurredAt:         nowUTC,
			ActorUserID:        &actorID,
			TargetResourceID:   resolved.ResourceID,
			EntityType:         model.IMCallbackEntityRunbookExecution,
			EntityID:           created.ID,
			EntityKey:          created.ExecutionKey,
			Title:              rb.Name,
			Status:             model.RunbookExecStatusPendingApproval,
			EnvironmentTier:    envTier,
			IMApprovalEligible: !isProdOrGlobal,
			ConsolePath:        "/runbooks",
		})
		if err != nil {
			return model.RunbookExecution{}, err
		}
		dedupeKey := fmt.Sprintf("runbook_exec:%d:approval_requested:v1", created.ID)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "runbook_execution", model.WebhookEventRunbookApprovalRequested, created.ID, 1, dedupeKey, resolved.TeamID, payloadJSON); err != nil {
			return model.RunbookExecution{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("commit create runbook execution tx: %w", err)
	}
	return created, nil
}

func (r *RunbookExecutionRepository) ApproveRunbookExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	ttl time.Duration,
	now time.Time,
) (model.RunbookExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("begin approve runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedRunbookExecutionTx(ctx, tx, id)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if cur.Status != model.RunbookExecStatusPendingApproval {
		return model.RunbookExecution{}, service.ErrRunbookExecutionInvalidState
	}
	if cur.RequestedByUserID == actor.ID {
		return model.RunbookExecution{}, service.ErrSelfApprovalForbidden
	}

	envTier, err := loadEnvironmentTierTx(ctx, tx, cur.ScopeEnvironmentID)
	if err != nil {
		return model.RunbookExecution{}, err
	}

	// Verify target hasn't drifted and check pinned target environment tier fail-closed ([BLOCK-P0-1]).
	var targetIsProdOrGlobal bool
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
				return model.RunbookExecution{}, service.ErrRunbookTargetNotFound
			}
			return model.RunbookExecution{}, err
		}
		if enabledInt == 0 {
			return model.RunbookExecution{}, service.ErrRunbookTargetDisabled
		}
		if cur.TargetVersion != nil && tv != *cur.TargetVersion {
			return model.RunbookExecution{}, service.ErrRunbookTargetVersionChanged
		}
		targetIsProdOrGlobal = !tEnvNull.Valid || isProdOrGlobalTier(nullStringToPtr(tTierNull))
	}

	isProdOrGlobal := isProdOrGlobalTier(envTier) || targetIsProdOrGlobal
	if isProdOrGlobal && actor.Role != "admin" {
		return model.RunbookExecution{}, service.ErrQueryCredentialForbidden
	}
	if isProdOrGlobal {
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.RunbookExecution{}, err
		}
	}

	_ = now
	ttlSeconds := int64(ttl / time.Second)
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	if _, err := tx.ExecContext(ctx, `
		update runbook_executions
		set status = 'approved',
		    approved_by_user_id = ?,
		    approved_at = utc_timestamp(6),
		    approval_expires_at = date_add(utc_timestamp(6), interval ? second),
		    updated_at = utc_timestamp(6)
		where id = ?
	`, actor.ID, ttlSeconds, cur.ID); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("approve runbook execution: %w", err)
	}
	updated, err := loadRunbookExecutionTx(ctx, tx, cur.ID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookExecution.key", Operation: model.AuditChangeUpdate, After: cur.ExecutionKey},
		{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusApproved},
	}
	if updated.ApprovalExpiresAt != nil {
		changes = append(changes, model.AuditChange{
			Field:     "runbookExecution.approvalExpiresAt",
			Operation: model.AuditChangeAdd,
			After:     updated.ApprovalExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.approved", changes); err != nil {
		return model.RunbookExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("commit approve runbook execution tx: %w", err)
	}
	return updated, nil
}

func (r *RunbookExecutionRepository) RejectRunbookExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	reason string,
	now time.Time,
) (model.RunbookExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("begin reject runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedRunbookExecutionTx(ctx, tx, id)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if cur.Status != model.RunbookExecStatusPendingApproval {
		return model.RunbookExecution{}, service.ErrRunbookExecutionInvalidState
	}
	if cur.RequestedByUserID == actor.ID {
		return model.RunbookExecution{}, service.ErrSelfApprovalForbidden
	}
	envTier, err := loadEnvironmentTierTx(ctx, tx, cur.ScopeEnvironmentID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	var targetIsProdOrGlobal bool
	if cur.TargetID != nil {
		var (
			tEnvNull  sql.Null[uint64]
			tTierNull sql.NullString
		)
		if err := tx.QueryRowContext(ctx, `
			select rt.scope_environment_id, e.tier
			from runbook_targets rt
			left join environments e on e.id = rt.scope_environment_id
			where rt.id = ?
		`, *cur.TargetID).Scan(&tEnvNull, &tTierNull); err == nil {
			targetIsProdOrGlobal = !tEnvNull.Valid || isProdOrGlobalTier(nullStringToPtr(tTierNull))
		} else if !errors.Is(err, sql.ErrNoRows) {
			return model.RunbookExecution{}, err
		}
	}
	isProdOrGlobal := isProdOrGlobalTier(envTier) || targetIsProdOrGlobal
	if isProdOrGlobal && actor.Role != "admin" {
		return model.RunbookExecution{}, service.ErrQueryCredentialForbidden
	}
	if isProdOrGlobal {
		if err := service.RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.RunbookExecution{}, err
		}
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	var rPtr *string
	if reason != "" {
		rPtr = &reason
	}
	if _, err := tx.ExecContext(ctx, `
		update runbook_executions
		set status = 'rejected', rejected_by_user_id = ?, rejection_reason = ?, updated_at = ?
		where id = ?
	`, actor.ID, nullableStringPtr(rPtr), nowUTC, cur.ID); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("reject runbook execution: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusRejected},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.rejected", changes); err != nil {
		return model.RunbookExecution{}, err
	}
	updated, err := loadRunbookExecutionTx(ctx, tx, cur.ID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("commit reject runbook execution tx: %w", err)
	}
	return updated, nil
}

func (r *RunbookExecutionRepository) CancelRunbookExecutionWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	now time.Time,
) (model.RunbookExecution, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookExecution{}, fmt.Errorf("begin cancel runbook execution tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedRunbookExecutionTx(ctx, tx, id)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if cur.Status != model.RunbookExecStatusPendingApproval && cur.Status != model.RunbookExecStatusApproved {
		return model.RunbookExecution{}, service.ErrRunbookExecutionInvalidState
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update runbook_executions set status = 'cancelled', updated_at = ? where id = ?
	`, nowUTC, cur.ID); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("cancel runbook execution: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "runbookExecution.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookExecution.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.RunbookExecStatusCancelled},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "runbook.execution.cancelled", changes); err != nil {
		return model.RunbookExecution{}, err
	}
	updated, err := loadRunbookExecutionTx(ctx, tx, cur.ID)
	if err != nil {
		return model.RunbookExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookExecution{}, fmt.Errorf("commit cancel runbook execution tx: %w", err)
	}
	return updated, nil
}

func lockScopedRunbookExecutionTx(ctx context.Context, tx *sql.Tx, id uint64) (model.RunbookExecution, []byte, error) {
	query := `select ` + runbookExecSelectCols + runbookExecBaseFrom + ` where x.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "x.scope_environment_id", "x.scope_owner_id", "x.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update of x"
	item, hash, err := scanRunbookExecution(ctx, tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RunbookExecution{}, nil, service.ErrRunbookExecutionNotFound
		}
		return model.RunbookExecution{}, nil, err
	}
	return item, hash, nil
}

func loadRunbookExecutionTx(ctx context.Context, q sqlQuerier, id uint64) (model.RunbookExecution, error) {
	item, _, err := scanRunbookExecution(ctx, q.QueryRowContext(ctx, `select `+runbookExecSelectCols+runbookExecBaseFrom+` where x.id = ?`, id))
	return item, err
}

func scanRunbookExecution(ctx context.Context, s alertRowScanner) (model.RunbookExecution, []byte, error) {
	var x model.RunbookExecution
	var (
		targetID, targetVer, resID, envID, ownerID, teamID sql.Null[uint64]
		incID, chgID, appBy, rejBy, execBy                 sql.Null[uint64]
		freezeWinID, freezeBy                              sql.Null[uint64]
		dryRunInt, freezeOvInt                             int
		paramsRaw, paramsHash                              []byte
		appAt, appExp, freezeAt, leaseExp                  sql.NullTime
		startedAt, completedAt                             sql.NullTime
		rejReason, freezeReason, outSum, errCode           sql.NullString
		httpStatus                                         sql.NullInt64
		reqName, reqEmail                                  sql.NullString
		appName, rejName, exeName                          sql.NullString
		tgtName, tgtType                                   sql.NullString
		resName, resDisplayName                            sql.NullString
		resEnvID, resOwnerID                               sql.Null[uint64]
		envName, envTier, teamName                         sql.NullString
	)
	if err := s.Scan(
		&x.ID, &x.ExecutionKey, &x.RunbookID, &x.RunbookSlug, &x.RunbookName, &x.ActionKind, &x.RunbookVersion,
		&targetID, &targetVer, &resID, &envID, &ownerID, &teamID,
		&incID, &chgID, &dryRunInt, &paramsRaw, &paramsHash,
		&x.Status, &x.RequestedByUserID, &appBy, &appAt, &appExp,
		&rejBy, &rejReason, &execBy,
		&freezeOvInt, &freezeWinID, &freezeBy,
		&freezeReason, &freezeAt,
		&leaseExp, &httpStatus, &outSum, &errCode,
		&startedAt, &completedAt, &x.CreatedAt, &x.UpdatedAt,
		&reqName, &reqEmail,
		&appName, &rejName, &exeName,
		&tgtName, &tgtType,
		&resName, &resDisplayName, &resEnvID, &resOwnerID,
		&envName, &envTier,
		&teamName,
	); err != nil {
		return model.RunbookExecution{}, nil, err
	}
	x.TargetID = nullUint64ToPtr(targetID)
	x.TargetVersion = nullUint64ToPtr(targetVer)
	x.ResourceID = nullUint64ToPtr(resID)
	x.ScopeEnvironmentID = nullUint64ToPtr(envID)
	x.ScopeOwnerID = nullUint64ToPtr(ownerID)
	x.OwningTeamID = nullUint64ToPtr(teamID)
	x.LinkedIncidentID = nullUint64ToPtr(incID)
	x.LinkedChangeID = nullUint64ToPtr(chgID)
	x.DryRun = dryRunInt != 0
	x.Params = map[string]any{}
	if len(paramsRaw) > 0 {
		_ = json.Unmarshal(paramsRaw, &x.Params)
	}
	x.ParamsSHA256 = hex.EncodeToString(paramsHash)
	x.ApprovedByUserID = nullUint64ToPtr(appBy)
	x.ApprovedAt = nullTimeToPtr(appAt)
	x.ApprovalExpiresAt = nullTimeToPtr(appExp)
	x.RejectedByUserID = nullUint64ToPtr(rejBy)
	x.RejectionReason = nullStringToPtr(rejReason)
	x.ExecutedByUserID = nullUint64ToPtr(execBy)
	x.FreezeOverride = freezeOvInt != 0
	x.FreezeOverrideWindowID = nullUint64ToPtr(freezeWinID)
	x.FreezeOverrideByUserID = nullUint64ToPtr(freezeBy)
	x.FreezeOverrideReason = nullStringToPtr(freezeReason)
	x.FreezeOverrideAt = nullTimeToPtr(freezeAt)
	x.LeaseExpiresAt = nullTimeToPtr(leaseExp)
	if httpStatus.Valid {
		v := int(httpStatus.Int64)
		x.HTTPStatus = &v
	}
	x.OutputSummary = nullStringToPtr(outSum)
	x.ErrorCode = nullStringToPtr(errCode)
	x.StartedAt = nullTimeToPtr(startedAt)
	x.CompletedAt = nullTimeToPtr(completedAt)
	x.CreatedAt = x.CreatedAt.UTC()
	x.UpdatedAt = x.UpdatedAt.UTC()
	x.RequestedByDisplayName = nullStringToPtr(reqName)
	x.RequestedByEmail = nullStringToPtr(reqEmail)
	x.ApprovedByDisplayName = nullStringToPtr(appName)
	x.RejectedByDisplayName = nullStringToPtr(rejName)
	x.ExecutedByDisplayName = nullStringToPtr(exeName)
	x.TargetName = nullStringToPtr(tgtName)
	x.TargetType = nullStringToPtr(tgtType)
	if liveResourceNameVisible(ctx, resEnvID, resOwnerID) {
		x.ResourceName = nullStringToPtr(resName)
		x.ResourceDisplayName = nullStringToPtr(resDisplayName)
	}
	x.EnvironmentName = nullStringToPtr(envName)
	x.EnvironmentTier = nullStringToPtr(envTier)
	x.OwningTeamName = nullStringToPtr(teamName)
	return x, paramsHash, nil
}
