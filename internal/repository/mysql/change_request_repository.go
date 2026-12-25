package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// ChangeRequestRepository persists governed change requests with two-person
// approval, anti-TOCTOU spec hashing, FOR SHARE change-freeze enforcement,
// audited per-change admin emergency freeze overrides, and atomic outbox writes.
type ChangeRequestRepository struct {
	db *sql.DB
}

// NewChangeRequestRepository constructs a MySQL-backed ChangeRequestRepository.
func NewChangeRequestRepository(db *sql.DB) *ChangeRequestRepository {
	return &ChangeRequestRepository{db: db}
}

const changeRequestSelectCols = `
	c.id, c.change_key, c.title, c.description, c.change_type, c.execution_kind, c.risk_level, c.status,
	c.resource_id, c.scope_environment_id, c.scope_owner_id, c.owning_team_id,
	c.planned_start_at, c.planned_end_at, c.rollback_plan, c.spec_sha256, c.approved_sql_precheck_id,
	c.approved_sql_execution_plan_id,
	c.requester_user_id, c.actor_machine_principal_id, c.approved_by_user_id, c.approved_at, c.approval_expires_at,
	c.rejected_by_user_id, c.rejection_reason,
	c.freeze_override, c.freeze_override_window_id, c.freeze_override_by_user_id,
	c.freeze_override_reason, c.freeze_override_at,
	c.linked_incident_id, c.started_at, c.completed_at, c.outcome_summary,
	c.version, c.created_at, c.updated_at,
	e.name, e.tier, t.slug, t.name,
	u_req.email, u_req.display_name,
	u_app.email, u_app.display_name,
	u_rej.email, u_rej.display_name,
	r.name, r.display_name,
	srt.rollout_run_id,
	c.schedule_status, c.scheduled_execute_at, c.scheduled_window_id, gw_sched.name,
	c.schedule_status_reason, c.scheduled_by_user_id, u_sched.display_name, c.scheduled_expected_plan_sha256
`

const changeRequestBaseFrom = `
	from change_requests c
	left join environments e on e.id = c.scope_environment_id
	left join teams t on t.id = c.owning_team_id
	left join users u_req on u_req.id = c.requester_user_id
	left join users u_app on u_app.id = c.approved_by_user_id
	left join users u_rej on u_rej.id = c.rejected_by_user_id
	left join resources r on r.id = c.resource_id
	left join sql_rollout_run_targets srt on srt.change_request_id = c.id
	left join governance_windows gw_sched on gw_sched.id = c.scheduled_window_id
	left join users u_sched on u_sched.id = c.scheduled_by_user_id
`

func (r *ChangeRequestRepository) ListChangeRequests(ctx context.Context, q model.ChangeRequestListQuery) ([]model.ChangeRequest, int, error) {
	var conds []string
	var args []any

	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if len(q.Statuses) > 0 {
		conds = append(conds, "c.status in ("+buildInClause(len(q.Statuses))+")")
		for _, v := range q.Statuses {
			args = append(args, v)
		}
	}
	if len(q.RiskLevels) > 0 {
		conds = append(conds, "c.risk_level in ("+buildInClause(len(q.RiskLevels))+")")
		for _, v := range q.RiskLevels {
			args = append(args, v)
		}
	}
	if len(q.ChangeTypes) > 0 {
		conds = append(conds, "c.change_type in ("+buildInClause(len(q.ChangeTypes))+")")
		for _, v := range q.ChangeTypes {
			args = append(args, v)
		}
	}
	if q.TeamID != nil {
		conds = append(conds, "c.owning_team_id = ?")
		args = append(args, *q.TeamID)
	}
	if q.EnvironmentID != nil {
		conds = append(conds, "c.scope_environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.ResourceID != nil {
		conds = append(conds, "c.resource_id = ?")
		args = append(args, *q.ResourceID)
	}
	if q.IncidentID != nil {
		conds = append(conds, "c.linked_incident_id = ?")
		args = append(args, *q.IncidentID)
	}
	if q.Query != "" {
		like := "%" + escapeSQLLike(q.Query) + "%"
		if isPureASCII(q.Query) {
			conds = append(conds, "(c.change_key like ? escape '\\\\' or c.title like ? escape '\\\\')")
			args = append(args, like, like)
		} else {
			conds = append(conds, "(c.title like ? escape '\\\\')")
			args = append(args, like)
		}
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+changeRequestBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count change requests: %w", err)
	}
	if total == 0 {
		return []model.ChangeRequest{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+changeRequestSelectCols+changeRequestBaseFrom+whereClause+`
		order by c.created_at desc, c.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list change requests: %w", err)
	}
	defer rows.Close()

	items := make([]model.ChangeRequest, 0, min(q.PageSize, total))
	ids := make([]uint64, 0, min(q.PageSize, total))
	for rows.Next() {
		item, _, scanErr := scanChangeRequest(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(ids) > 0 {
		prechecksByChange, pErr := loadLatestChangeSQLPrecheckSummariesBatch(ctx, r.db, ids)
		if pErr != nil {
			return nil, 0, pErr
		}
		for i := range items {
			if sum, ok := prechecksByChange[items[i].ID]; ok {
				items[i].LatestSQLPrecheck = sum
			}
		}
		if wErr := hydrateChangeApprovalWorkflows(ctx, r.db, items); wErr != nil {
			return nil, 0, wErr
		}
	}
	return items, total, nil
}

func (r *ChangeRequestRepository) GetChangeRequestByID(ctx context.Context, id uint64) (*model.ChangeRequest, error) {
	query := `select ` + changeRequestSelectCols + changeRequestBaseFrom + ` where c.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	item, _, err := scanChangeRequest(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrChangeRequestNotFound
		}
		return nil, fmt.Errorf("get change request: %w", err)
	}
	latestPrecheck, pErr := loadLatestChangeSQLPrecheckSummary(ctx, r.db, item.ID, true)
	if pErr != nil {
		return nil, pErr
	}
	item.LatestSQLPrecheck = latestPrecheck
	latestPlan, plErr := loadLatestChangeSQLExecutionPlanSummary(ctx, r.db, item.ID)
	if plErr != nil {
		return nil, plErr
	}
	item.LatestSQLExecutionPlan = latestPlan
	slice := []model.ChangeRequest{item}
	if wErr := hydrateChangeApprovalWorkflows(ctx, r.db, slice); wErr != nil {
		return nil, wErr
	}
	item = slice[0]
	return &item, nil
}

func hydrateChangeApprovalWorkflows(ctx context.Context, q sqlQuerier, items []model.ChangeRequest) error {
	if len(items) == 0 {
		return nil
	}
	var actorPtr *service.AuthenticatedUser
	if actor, ok := service.AuthenticatedActorFromContext(ctx); ok {
		a := actor
		actorPtr = &a
	}
	metas := make([]ticketApprovalHydrationMeta, len(items))
	for i, c := range items {
		var extraSoD []uint64
		hasCritical := false
		if c.LatestSQLPrecheck != nil {
			if c.LatestSQLPrecheck.CreatedByUserID > 0 {
				extraSoD = append(extraSoD, c.LatestSQLPrecheck.CreatedByUserID)
			}
			hasCritical = c.LatestSQLPrecheck.HasCriticalFindings
		}
		if c.LatestSQLExecutionPlan != nil && c.LatestSQLExecutionPlan.CreatedByUserID > 0 {
			extraSoD = append(extraSoD, c.LatestSQLExecutionPlan.CreatedByUserID)
		}
		metas[i] = ticketApprovalHydrationMeta{
			TicketID:       c.ID,
			IsPending:      c.Status == model.ChangeStatusPendingApproval,
			RequesterID:    c.RequesterUserID,
			ExtraSoDUserID: extraSoD,
			OwningTeamID:   c.OwningTeamID,
			EnvTier:        c.EnvironmentTier,
			HasCriticalSQL: hasCritical,
		}
	}
	progressMap, err := hydrateApprovalWorkflowProgressBatch(ctx, q, model.ApprovalTicketKindChangeRequest, metas, actorPtr)
	if err != nil {
		return err
	}
	for i := range items {
		if prog, ok := progressMap[items[i].ID]; ok {
			items[i].ApprovalWorkflow = prog
		}
	}
	return nil
}

func (r *ChangeRequestRepository) CreateChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.ChangeRequestCreateRequest,
	now time.Time,
) (model.ChangeRequest, error) {
	return r.CreateChangeRequestWithPrecheckAndAudit(ctx, actor, req, nil, now)
}

func (r *ChangeRequestRepository) CreateChangeRequestWithPrecheckAndAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.ChangeRequestCreateRequest,
	precheck *service.AttachSQLPrecheckInput,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin create change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	resolved, err := resolveAndValidateGovernanceScopeTx(
		ctx, tx, req.ResourceID, req.ScopeEnvironmentID, req.ScopeOwnerID, req.OwningTeamID,
		service.ErrChangeRequestNotFound,
	)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if req.LinkedIncidentID != nil {
		if err := verifyScopedIncidentExistsTx(ctx, tx, *req.LinkedIncidentID); err != nil {
			return model.ChangeRequest{}, err
		}
	}
	if precheck != nil {
		if err := service.RequireMFAForProductionTier(ctx, resolved.EnvironmentTier); err != nil {
			return model.ChangeRequest{}, err
		}
		if precheck.TargetResourceID != nil {
			if err := validatePrecheckTargetBindingQ(ctx, tx, resolved.ResourceID, resolved.EnvironmentID, resolved.OwnerID, resolved.EnvironmentTier, *precheck.TargetResourceID); err != nil {
				return model.ChangeRequest{}, err
			}
			if err := service.RequireMFAForProductionTier(ctx, precheck.TargetEnvironmentTier); err != nil {
				return model.ChangeRequest{}, err
			}
		}
	}

	rollbackPlan := canonicalOptionalStringPtr(req.RollbackPlan)
	specHash := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
		Title:              req.Title,
		Description:        req.Description,
		ChangeType:         req.ChangeType,
		RiskLevel:          req.RiskLevel,
		ResourceID:         resolved.ResourceID,
		ScopeEnvironmentID: resolved.EnvironmentID,
		ScopeOwnerID:       resolved.OwnerID,
		OwningTeamID:       resolved.TeamID,
		PlannedStartAt:     req.PlannedStartAt,
		PlannedEndAt:       req.PlannedEndAt,
		RollbackPlan:       rollbackPlan,
		LinkedIncidentID:   req.LinkedIncidentID,
	})

	execKind := req.ExecutionKind
	if execKind == "" {
		execKind = model.ChangeExecutionKindManual
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	tmpKey := newTempEntityKey("TMPCHG")
	res, err := tx.ExecContext(ctx, `
		insert into change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			planned_start_at, planned_end_at, rollback_plan, spec_sha256,
			requester_user_id, linked_incident_id, version, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, 'draft', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, tmpKey, req.Title, req.Description, req.ChangeType, execKind, req.RiskLevel,
		nullableUint64Ptr(resolved.ResourceID), nullableUint64Ptr(resolved.EnvironmentID),
		nullableUint64Ptr(resolved.OwnerID), nullableUint64Ptr(resolved.TeamID),
		nullableTimePtr(req.PlannedStartAt), nullableTimePtr(req.PlannedEndAt),
		nullableStringPtr(rollbackPlan), specHash[:],
		actor.ID, nullableUint64Ptr(req.LinkedIncidentID), nowUTC, nowUTC)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("insert change request: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.ChangeRequest{}, err
	}
	changeID := uint64(id64)
	changeKey := fmt.Sprintf("CHG-%06d", changeID)
	if _, err := tx.ExecContext(ctx, `update change_requests set change_key = ? where id = ?`, changeKey, changeID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("assign change key: %w", err)
	}

	if req.LinkedIncidentID != nil {
		if err := insertIncidentLinkTx(ctx, tx, *req.LinkedIncidentID, model.IncidentLinkTypeChange, changeID, nil, actor.ID, nowUTC); err != nil {
			return model.ChangeRequest{}, err
		}
		actorID := actor.ID
		msg := fmt.Sprintf("Linked change request %s (%s)", changeKey, req.Title)
		if err := insertIncidentTimelineTx(ctx, tx, *req.LinkedIncidentID, model.IncidentTimelineChangeLinked, &actorID, msg, "", nowUTC); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeAdd, After: changeID},
		{Field: "change.key", Operation: model.AuditChangeAdd, After: changeKey},
		{Field: "change.type", Operation: model.AuditChangeAdd, After: req.ChangeType},
		{Field: "change.riskLevel", Operation: model.AuditChangeAdd, After: req.RiskLevel},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, resolved.ResourceID, "change.created", changes); err != nil {
		return model.ChangeRequest{}, err
	}

	if precheck != nil {
		specHex := hex.EncodeToString(specHash[:])
		storedEngine, impactArg, sErr := preparePrecheckStorage(precheck.Engine, precheck.ImpactJSON)
		if sErr != nil {
			return model.ChangeRequest{}, sErr
		}
		targetTier := precheck.TargetEnvironmentTier
		if targetTier == nil && precheck.TargetResourceID != nil && resolved.ResourceID != nil && *precheck.TargetResourceID == *resolved.ResourceID {
			targetTier = resolved.EnvironmentTier
		}
		preRes, pErr := tx.ExecContext(ctx, `
			insert into change_sql_prechecks (
				change_request_id, change_spec_sha256, engine,
				target_resource_id, target_environment_tier, database_name, schema_name,
				sql_text, sql_sha256, statement_count, risk_level,
				has_critical_findings, findings_truncated, findings_json,
				live_check_status, impact_json, created_by_user_id, actor_machine_principal_id, created_at
			) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, changeID, specHex, storedEngine,
			nullableUint64Ptr(precheck.TargetResourceID), nullableStringPtr(targetTier),
			precheck.DatabaseName, precheck.SchemaName,
			precheck.SQLText, precheck.SQLSHA256, precheck.StatementCount, precheck.RiskLevel,
			boolToTinyInt(precheck.HasCriticalFindings), boolToTinyInt(precheck.FindingsTruncated), string(precheck.FindingsJSON),
			precheck.LiveCheckStatus, impactArg, actor.ID, nullableUint64Ptr(precheck.ActorMachinePrincipalID), formatMySQLUTC(nowUTC))
		if pErr != nil {
			return model.ChangeRequest{}, fmt.Errorf("insert initial change sql precheck: %w", pErr)
		}
		preID64, pErr := preRes.LastInsertId()
		if pErr != nil {
			return model.ChangeRequest{}, pErr
		}
		auditTarget := resolved.ResourceID
		if auditTarget == nil {
			auditTarget = precheck.TargetResourceID
		}
		preAudit := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeAdd, After: changeID},
			{Field: "precheck.id", Operation: model.AuditChangeAdd, After: uint64(preID64)},
			{Field: "precheck.engine", Operation: model.AuditChangeAdd, After: precheck.Engine},
			{Field: "precheck.riskLevel", Operation: model.AuditChangeAdd, After: precheck.RiskLevel},
			{Field: "precheck.sqlSha256", Operation: model.AuditChangeAdd, After: precheck.SQLSHA256},
			{Field: "precheck.liveCheckStatus", Operation: model.AuditChangeAdd, After: precheck.LiveCheckStatus},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, auditTarget, "change.sql_precheck.attached", preAudit); err != nil {
			return model.ChangeRequest{}, err
		}
	}

	created, err := loadChangeRequestTx(ctx, tx, changeID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if precheck != nil {
		latestPre, lErr := loadLatestChangeSQLPrecheckSummary(ctx, tx, changeID, true)
		if lErr != nil {
			return model.ChangeRequest{}, lErr
		}
		created.LatestSQLPrecheck = latestPre
	}
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit create change request tx: %w", err)
	}
	return created, nil
}

// PatchChangeRequestWithAudit mutates specification fields strictly while status == 'draft'.
func (r *ChangeRequestRepository) PatchChangeRequestWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	req model.ChangeRequestPatchRequest,
	now time.Time,
) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin patch change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.Status != model.ChangeStatusDraft {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}

	nextTitle := cur.Title
	if req.Title != nil {
		nextTitle = *req.Title
	}
	nextDesc := cur.Description
	if req.Description != nil {
		nextDesc = *req.Description
	}
	nextType := cur.ChangeType
	if req.ChangeType != nil {
		nextType = *req.ChangeType
	}
	nextExecKind := cur.ExecutionKind
	if nextExecKind == "" {
		nextExecKind = model.ChangeExecutionKindManual
	}
	if req.ExecutionKind != nil {
		nextExecKind = *req.ExecutionKind
	}
	if nextExecKind == model.ChangeExecutionKindManagedSQL &&
		nextType != model.ChangeTypeDatabaseDML && nextType != model.ChangeTypeDatabaseDDL {
		return model.ChangeRequest{}, fmt.Errorf("%w: managed_sql changes require changeType database_dml or database_ddl", service.ErrValidationFailed)
	}
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL && nextExecKind != model.ChangeExecutionKindManagedSQL {
		var planCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_execution_plans where change_request_id = ? for share`, cur.ID).Scan(&planCount); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("check execution plans before executionKind switch: %w", err)
		}
		if planCount > 0 {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
	}

	nextResourceID := cur.ResourceID
	nextScopeEnvID := cur.ScopeEnvironmentID
	nextScopeOwnerID := cur.ScopeOwnerID
	nextOwningTeamID := cur.OwningTeamID
	if req.ClearResourceID {
		var planCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_execution_plans where change_request_id = ? for share`, cur.ID).Scan(&planCount); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("check execution plans before clearing resourceId: %w", err)
		}
		if planCount > 0 {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
		var precheckCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_prechecks where change_request_id = ? for share`, cur.ID).Scan(&precheckCount); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("check sql prechecks before clearing resourceId: %w", err)
		}
		if precheckCount > 0 {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
		nextResourceID = nil
	} else if req.ResourceID != nil && (cur.ResourceID == nil || *cur.ResourceID != *req.ResourceID) {
		resolved, rErr := resolveAndValidateGovernanceScopeTx(ctx, tx, req.ResourceID, nil, nil, cur.OwningTeamID, service.ErrResourceNotFound)
		if rErr != nil {
			return model.ChangeRequest{}, rErr
		}
		var otherPlanCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_execution_plans where change_request_id = ? and target_resource_id <> ? for share`, cur.ID, *req.ResourceID).Scan(&otherPlanCount); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("check execution plans before changing resourceId: %w", err)
		}
		if otherPlanCount > 0 {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
		var precheckCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from change_sql_prechecks where change_request_id = ? for share`, cur.ID).Scan(&precheckCount); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("check sql prechecks before changing resourceId: %w", err)
		}
		if precheckCount > 0 {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
		nextResourceID = resolved.ResourceID
		nextScopeEnvID = resolved.EnvironmentID
		nextScopeOwnerID = resolved.OwnerID
		nextOwningTeamID = resolved.TeamID
	}

	nextRisk := cur.RiskLevel
	if req.RiskLevel != nil {
		nextRisk = *req.RiskLevel
	}
	nextStart := cur.PlannedStartAt
	if req.PlannedStartAt != nil {
		ts := req.PlannedStartAt.UTC().Truncate(time.Microsecond)
		nextStart = &ts
	}
	nextEnd := cur.PlannedEndAt
	if req.PlannedEndAt != nil {
		ts := req.PlannedEndAt.UTC().Truncate(time.Microsecond)
		nextEnd = &ts
	}
	if nextStart != nil && nextEnd != nil && !nextEnd.After(*nextStart) {
		return model.ChangeRequest{}, fmt.Errorf("%w: plannedEndAt must be after plannedStartAt", service.ErrValidationFailed)
	}
	nextRollback := cur.RollbackPlan
	if req.RollbackPlan != nil {
		nextRollback = req.RollbackPlan
	}
	nextRollback = canonicalOptionalStringPtr(nextRollback)

	specHash := model.ComputeChangeSpecSHA256(model.ChangeSpecHashInput{
		Title:              nextTitle,
		Description:        nextDesc,
		ChangeType:         nextType,
		RiskLevel:          nextRisk,
		ResourceID:         nextResourceID,
		ScopeEnvironmentID: nextScopeEnvID,
		ScopeOwnerID:       nextScopeOwnerID,
		OwningTeamID:       nextOwningTeamID,
		PlannedStartAt:     nextStart,
		PlannedEndAt:       nextEnd,
		RollbackPlan:       nextRollback,
		LinkedIncidentID:   cur.LinkedIncidentID,
	})

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update change_requests
		set title = ?, description = ?, change_type = ?, execution_kind = ?, risk_level = ?,
		    resource_id = ?, scope_environment_id = ?, scope_owner_id = ?, owning_team_id = ?,
		    planned_start_at = ?, planned_end_at = ?, rollback_plan = ?,
		    spec_sha256 = ?, version = version + 1, updated_at = ?
		where id = ?
	`, nextTitle, nextDesc, nextType, nextExecKind, nextRisk,
		nullableUint64Ptr(nextResourceID), nullableUint64Ptr(nextScopeEnvID),
		nullableUint64Ptr(nextScopeOwnerID), nullableUint64Ptr(nextOwningTeamID),
		nullableTimePtr(nextStart), nullableTimePtr(nextEnd), nullableStringPtr(nextRollback),
		specHash[:], nowUTC, cur.ID); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("patch change request: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "change.key", Operation: model.AuditChangeUpdate, After: cur.ChangeKey},
		{Field: "change.riskLevel", Operation: model.AuditChangeUpdate, Before: cur.RiskLevel, After: nextRisk},
	}
	if cur.ExecutionKind != nextExecKind {
		changes = append(changes, model.AuditChange{Field: "change.executionKind", Operation: model.AuditChangeUpdate, Before: cur.ExecutionKind, After: nextExecKind})
	}
	if req.ClearResourceID || req.ResourceID != nil {
		changes = append(changes, model.AuditChange{Field: "change.resourceId", Operation: model.AuditChangeUpdate, Before: cur.ResourceID, After: nextResourceID})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nextResourceID, "change.updated", changes); err != nil {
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
		return model.ChangeRequest{}, fmt.Errorf("commit patch change request tx: %w", err)
	}
	return updated, nil
}

func (r *ChangeRequestRepository) SubmitChangeRequestWithAudit(ctx context.Context, actor service.AuthenticatedUser, id uint64, now time.Time) (model.ChangeRequest, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("begin submit change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, _, err := lockScopedChangeRequestTx(ctx, tx, id)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if cur.Status != model.ChangeStatusDraft {
		return model.ChangeRequest{}, service.ErrChangeInvalidTransition
	}

	latestPrecheck, lErr := loadLatestChangeSQLPrecheckForShareTx(ctx, tx, cur.ID)
	if lErr != nil {
		return model.ChangeRequest{}, lErr
	}
	if cur.ChangeType == model.ChangeTypeDatabaseDDL || cur.ChangeType == model.ChangeTypeDatabaseDML {
		if latestPrecheck == nil {
			return model.ChangeRequest{}, service.ErrChangeSQLPrecheckRequired
		}
		if cur.ResourceID != nil && latestPrecheck.TargetResourceID != nil && *latestPrecheck.TargetResourceID != *cur.ResourceID {
			return model.ChangeRequest{}, service.ErrChangeInvalidTransition
		}
	}
	var latestPlan *latestSQLExecPlanRow
	if cur.ExecutionKind == model.ChangeExecutionKindManagedSQL {
		var pErr error
		latestPlan, pErr = loadLatestSQLExecPlanForShareTx(ctx, tx, cur.ID)
		if pErr != nil {
			return model.ChangeRequest{}, pErr
		}
		if latestPrecheck == nil || latestPlan == nil ||
			latestPlan.PrecheckID != latestPrecheck.ID ||
			latestPlan.ChangeSpecSHA256 != cur.SpecSHA256 {
			return model.ChangeRequest{}, service.ErrSQLExecPlanMismatch
		}
	}
	hasTarget, liveTargetTier, effectiveMatchTier, err := resolveLiveTargetTierForChangeSubmitTx(ctx, tx, cur, latestPlan)
	if err != nil {
		return model.ChangeRequest{}, err
	}

	nowUTC, err := queryDBUTCNowTx(ctx, tx)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if latestPrecheck != nil && nowUTC.Before(latestPrecheck.CreatedAt) {
		nowUTC = latestPrecheck.CreatedAt
	}

	matchIn := model.ApprovalWorkflowMatchInput{
		TicketKind:            model.ApprovalTicketKindChangeRequest,
		EnvironmentTier:       effectiveMatchTier,
		HasTargetResource:     hasTarget,
		TargetEnvironmentTier: liveTargetTier,
		RiskLevel:             cur.RiskLevel,
		HasCriticalSQL:        latestPrecheck != nil && latestPrecheck.HasCriticalFindings,
		ChangeType:            cur.ChangeType,
		ExecutionKind:         cur.ExecutionKind,
		IsAgentOrigin:         cur.ActorMachinePrincipalID != nil,
	}
	matchedPolicy, err := matchApprovalWorkflowPolicyTx(ctx, tx, matchIn)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	autoApproved := matchedPolicy != nil &&
		model.IsNonProductionEnvironmentTier(cur.EnvironmentTier) &&
		matchedPolicy.CanAutoApproveSafely(matchIn) &&
		(latestPlan == nil || latestPlan.ExternalAuditVerdict != "reject")

	var (
		firstStepOrder int
		firstStepLabel string
		totalStages    int
	)
	if autoApproved {
		if _, _, err := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID, matchedPolicy, true, nowUTC); err != nil {
			return model.ChangeRequest{}, err
		}
		var approvedPrecheckID, approvedPlanID *uint64
		if latestPrecheck != nil {
			pid := latestPrecheck.ID
			approvedPrecheckID = &pid
		}
		if latestPlan != nil {
			plid := latestPlan.ID
			approvedPlanID = &plid
		}
		ttlSeconds := int64(model.DefaultChangeApprovalTTL / time.Second)
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'approved',
			    approved_sql_precheck_id = ?,
			    approved_sql_execution_plan_id = ?,
			    approved_by_user_id = NULL,
			    approved_at = ?,
			    approval_expires_at = date_add(?, interval ? second),
			    version = version + 1,
			    updated_at = ?
			where id = ?
		`, nullableUint64Ptr(approvedPrecheckID), nullableUint64Ptr(approvedPlanID),
			formatMySQLUTC(nowUTC), formatMySQLUTC(nowUTC), ttlSeconds, formatMySQLUTC(nowUTC), cur.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("auto-approve change request: %w", err)
		}
		autoChanges := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusApproved},
			{Field: "approvalWorkflow.policyId", Operation: model.AuditChangeAdd, After: matchedPolicy.ID},
			{Field: "approvalWorkflow.policyName", Operation: model.AuditChangeAdd, After: matchedPolicy.Name},
			{Field: "approvalWorkflow.autoApproved", Operation: model.AuditChangeAdd, After: true},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "approval_workflow.auto_approved", autoChanges); err != nil {
			return model.ChangeRequest{}, err
		}
	} else {
		if matchedPolicy != nil && len(matchedPolicy.Stages) > 0 {
			_, stages, mErr := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindChangeRequest, cur.ID, matchedPolicy, false, nowUTC)
			if mErr != nil {
				return model.ChangeRequest{}, mErr
			}
			if len(stages) > 0 {
				firstStepOrder = stages[0].StageOrder
				if firstStepOrder == 0 {
					firstStepOrder = 1
				}
				firstStepLabel = stages[0].Label
				totalStages = len(stages)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update change_requests
			set status = 'pending_approval', version = version + 1, updated_at = ?
			where id = ?
		`, formatMySQLUTC(nowUTC), cur.ID); err != nil {
			return model.ChangeRequest{}, fmt.Errorf("submit change request: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "change.id", Operation: model.AuditChangeUpdate, After: cur.ID},
			{Field: "change.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.ChangeStatusPendingApproval},
		}
		if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "change.submitted", changes); err != nil {
			return model.ChangeRequest{}, err
		}
	}
	updated, err := loadChangeRequestTx(ctx, tx, cur.ID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	actorID := actor.ID
	if autoApproved {
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:        model.WebhookEventChangeApproved,
			OccurredAt:       nowUTC,
			ActorUserID:      &actorID,
			TargetResourceID: updated.ResourceID,
			EntityType:       model.IMCallbackEntityChangeRequest,
			EntityID:         updated.ID,
			EntityKey:        updated.ChangeKey,
			EntityVersion:    updated.Version,
			Title:            updated.Title,
			Status:           model.ChangeStatusApproved,
			RiskLevel:        updated.RiskLevel,
			ConsolePath:      fmt.Sprintf("/changes/%d", updated.ID),
		})
		if err != nil {
			return model.ChangeRequest{}, err
		}
		dedupeKey := fmt.Sprintf("change:%d:approved:v%d", updated.ID, updated.Version)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeApproved, updated.ID, updated.Version, dedupeKey, updated.OwningTeamID, payloadJSON); err != nil {
			return model.ChangeRequest{}, err
		}
	} else {
		envTier := ""
		if effectiveMatchTier != nil {
			envTier = *effectiveMatchTier
		} else if updated.EnvironmentTier != nil {
			envTier = *updated.EnvironmentTier
		}
		imEligible := updated.ScopeEnvironmentID != nil &&
			model.IsNonProductionEnvironmentTier(updated.EnvironmentTier) &&
			(!hasTarget || model.IsNonProductionEnvironmentTier(liveTargetTier)) &&
			(updated.RiskLevel == model.ChangeRiskLow || updated.RiskLevel == model.ChangeRiskMedium)
		if imEligible && latestPrecheck != nil && latestPrecheck.HasCriticalFindings {
			imEligible = false
		}
		// v1.9.0: Managed SQL execution changes unconditionally require Web Console
		// plan review and approval — never one-click IM approval.
		if updated.ExecutionKind == model.ChangeExecutionKindManagedSQL {
			imEligible = false
		}
		payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
			EventType:          model.WebhookEventChangeSubmitted,
			OccurredAt:         nowUTC,
			ActorUserID:        &actorID,
			TargetResourceID:   updated.ResourceID,
			EntityType:         model.IMCallbackEntityChangeRequest,
			EntityID:           updated.ID,
			EntityKey:          updated.ChangeKey,
			EntityVersion:      updated.Version,
			StepOrder:          firstStepOrder,
			StageLabel:         firstStepLabel,
			TotalStages:        totalStages,
			Title:              updated.Title,
			Status:             model.ChangeStatusPendingApproval,
			RiskLevel:          updated.RiskLevel,
			EnvironmentTier:    envTier,
			IMApprovalEligible: imEligible,
			ConsolePath:        fmt.Sprintf("/changes/%d", updated.ID),
		})
		if err != nil {
			return model.ChangeRequest{}, err
		}
		dedupeKey := fmt.Sprintf("change:%d:submitted:v%d", updated.ID, updated.Version)
		if err := insertOutboxEventWithTypeTx(ctx, tx, "change_request", model.WebhookEventChangeSubmitted, updated.ID, updated.Version, dedupeKey, updated.OwningTeamID, payloadJSON); err != nil {
			return model.ChangeRequest{}, err
		}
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
	slice := []model.ChangeRequest{updated}
	if wErr := hydrateChangeApprovalWorkflows(service.WithAuthenticatedActor(ctx, actor), tx, slice); wErr != nil {
		return model.ChangeRequest{}, wErr
	}
	updated = slice[0]
	if err := tx.Commit(); err != nil {
		return model.ChangeRequest{}, fmt.Errorf("commit submit change request tx: %w", err)
	}
	return updated, nil
}

func lockScopedChangeRequestTx(ctx context.Context, tx *sql.Tx, id uint64) (model.ChangeRequest, []byte, error) {
	query := `select ` + changeRequestSelectCols + changeRequestBaseFrom + ` where c.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update of c"
	item, hash, err := scanChangeRequest(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ChangeRequest{}, nil, service.ErrChangeRequestNotFound
		}
		return model.ChangeRequest{}, nil, err
	}
	return item, hash, nil
}

func loadChangeRequestTx(ctx context.Context, q sqlQuerier, id uint64) (model.ChangeRequest, error) {
	item, _, err := scanChangeRequest(q.QueryRowContext(ctx, `select `+changeRequestSelectCols+changeRequestBaseFrom+` where c.id = ?`, id))
	return item, err
}

func scanChangeRequest(s alertRowScanner) (model.ChangeRequest, []byte, error) {
	var c model.ChangeRequest
	var (
		resID, envID, ownerID, teamID                  sql.Null[uint64]
		approvedSQLPrecheckID                          sql.Null[uint64]
		approvedSQLExecPlanID                          sql.Null[uint64]
		actorMachinePrincipalID                        sql.Null[uint64]
		approvedBy, rejectedBy, freezeWinID, freezeBy  sql.Null[uint64]
		linkedIncID                                    sql.Null[uint64]
		plannedStart, plannedEnd, approvedAt           sql.NullTime
		approvalExp, freezeAt, startedAt, completedAt  sql.NullTime
		rollbackPlan, rejReason, freezeReason, outcome sql.NullString
		envName, envTier, teamSlug, teamName           sql.NullString
		reqEmail, reqDisplayName                       sql.NullString
		appEmail, appDisplayName                       sql.NullString
		rejEmail, rejDisplayName                       sql.NullString
		resName, resDisplayName                        sql.NullString
		rolloutRunID                                   sql.Null[uint64]
		specHash                                       []byte
		freezeOverrideInt                              int
		schedStatus                                    string
		schedExecuteAt                                 sql.NullTime
		schedWindowID, schedByUserID                   sql.Null[uint64]
		schedWindowName, schedReason, schedByName      sql.NullString
		schedExpectedPlanSHA                           sql.NullString
	)
	if err := s.Scan(
		&c.ID, &c.ChangeKey, &c.Title, &c.Description, &c.ChangeType, &c.ExecutionKind, &c.RiskLevel, &c.Status,
		&resID, &envID, &ownerID, &teamID,
		&plannedStart, &plannedEnd, &rollbackPlan, &specHash, &approvedSQLPrecheckID,
		&approvedSQLExecPlanID,
		&c.RequesterUserID, &actorMachinePrincipalID, &approvedBy, &approvedAt, &approvalExp,
		&rejectedBy, &rejReason,
		&freezeOverrideInt, &freezeWinID, &freezeBy,
		&freezeReason, &freezeAt,
		&linkedIncID, &startedAt, &completedAt, &outcome,
		&c.Version, &c.CreatedAt, &c.UpdatedAt,
		&envName, &envTier, &teamSlug, &teamName,
		&reqEmail, &reqDisplayName,
		&appEmail, &appDisplayName,
		&rejEmail, &rejDisplayName,
		&resName, &resDisplayName,
		&rolloutRunID,
		&schedStatus, &schedExecuteAt, &schedWindowID, &schedWindowName,
		&schedReason, &schedByUserID, &schedByName, &schedExpectedPlanSHA,
	); err != nil {
		return model.ChangeRequest{}, nil, err
	}
	c.ResourceID = nullUint64ToPtr(resID)
	c.ScopeEnvironmentID = nullUint64ToPtr(envID)
	c.ScopeOwnerID = nullUint64ToPtr(ownerID)
	c.OwningTeamID = nullUint64ToPtr(teamID)
	c.PlannedStartAt = nullTimeToPtr(plannedStart)
	c.PlannedEndAt = nullTimeToPtr(plannedEnd)
	c.RollbackPlan = nullStringToPtr(rollbackPlan)
	c.SpecSHA256 = hex.EncodeToString(specHash)
	c.ApprovedSQLPrecheckID = nullUint64ToPtr(approvedSQLPrecheckID)
	c.ApprovedSQLExecutionPlanID = nullUint64ToPtr(approvedSQLExecPlanID)
	c.ActorMachinePrincipalID = nullUint64ToPtr(actorMachinePrincipalID)
	c.ApprovedByUserID = nullUint64ToPtr(approvedBy)
	c.ApprovedAt = nullTimeToPtr(approvedAt)
	c.ApprovalExpiresAt = nullTimeToPtr(approvalExp)
	c.RejectedByUserID = nullUint64ToPtr(rejectedBy)
	c.RejectionReason = nullStringToPtr(rejReason)
	c.FreezeOverride = freezeOverrideInt != 0
	c.FreezeOverrideWindowID = nullUint64ToPtr(freezeWinID)
	c.FreezeOverrideByUserID = nullUint64ToPtr(freezeBy)
	c.FreezeOverrideReason = nullStringToPtr(freezeReason)
	c.FreezeOverrideAt = nullTimeToPtr(freezeAt)
	c.LinkedIncidentID = nullUint64ToPtr(linkedIncID)
	c.StartedAt = nullTimeToPtr(startedAt)
	c.CompletedAt = nullTimeToPtr(completedAt)
	c.OutcomeSummary = nullStringToPtr(outcome)
	c.EnvironmentName = nullStringToPtr(envName)
	c.EnvironmentTier = nullStringToPtr(envTier)
	c.OwningTeamSlug = nullStringToPtr(teamSlug)
	c.OwningTeamName = nullStringToPtr(teamName)
	c.RequesterEmail = nullStringToPtr(reqEmail)
	c.RequesterDisplayName = nullStringToPtr(reqDisplayName)
	c.ApproverEmail = nullStringToPtr(appEmail)
	c.ApproverDisplayName = nullStringToPtr(appDisplayName)
	c.RejectedByEmail = nullStringToPtr(rejEmail)
	c.RejectedByDisplayName = nullStringToPtr(rejDisplayName)
	c.ResourceName = nullStringToPtr(resName)
	c.ResourceDisplayName = nullStringToPtr(resDisplayName)
	c.RolloutRunID = nullUint64ToPtr(rolloutRunID)
	if schedStatus != "" && schedStatus != model.ChangeScheduleStatusNone {
		c.ScheduledExecution = &model.ChangeScheduledExecutionSummary{
			Status:                 schedStatus,
			ScheduledExecuteAt:     nullTimeToPtr(schedExecuteAt),
			ScheduledWindowID:      nullUint64ToPtr(schedWindowID),
			ScheduledWindowName:    nullStringToPtr(schedWindowName),
			StatusReason:           nullStringToPtr(schedReason),
			ScheduledByUserID:      nullUint64ToPtr(schedByUserID),
			ScheduledByDisplayName: nullStringToPtr(schedByName),
			ExpectedPlanSHA256:     nullStringToPtr(schedExpectedPlanSHA),
		}
	}
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, specHash, nil
}

func canonicalOptionalStringPtr(v *string) *string {
	if v == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*v)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func nullableTimePtr(v *time.Time) any {
	if v == nil || v.IsZero() {
		return nil
	}
	return v.UTC().Truncate(time.Microsecond)
}

func newTempEntityKey(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}
