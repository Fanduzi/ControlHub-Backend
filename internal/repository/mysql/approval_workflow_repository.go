package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ApprovalWorkflowRepository persists configurable multi-stage approval
// workflow policies and per-ticket materialized workflow steps.
type ApprovalWorkflowRepository struct {
	db *sql.DB
}

// NewApprovalWorkflowRepository constructs a MySQL-backed ApprovalWorkflowRepository.
func NewApprovalWorkflowRepository(db *sql.DB) *ApprovalWorkflowRepository {
	return &ApprovalWorkflowRepository{db: db}
}

const approvalPolicySelectCols = `
	p.id, p.name, p.description, p.ticket_kind, p.enabled, p.priority,
	p.environment_tier, p.min_risk_level, p.require_critical_sql, p.require_pii,
	p.change_type, p.auto_approve, p.stages_json, p.version,
	p.created_by_user_id, p.updated_by_user_id, p.created_at, p.updated_at
`

func (r *ApprovalWorkflowRepository) ListApprovalWorkflowPolicies(ctx context.Context, ticketKind string) ([]model.ApprovalWorkflowPolicy, error) {
	query := `SELECT ` + approvalPolicySelectCols + ` FROM approval_workflow_policies p`
	var args []any
	if ticketKind != "" {
		query += ` WHERE p.ticket_kind = ?`
		args = append(args, ticketKind)
	}
	query += ` ORDER BY p.ticket_kind ASC, p.priority ASC, p.id ASC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list approval workflow policies: %w", err)
	}
	defer rows.Close()

	items := make([]model.ApprovalWorkflowPolicy, 0)
	teamIDs := make(map[uint64]struct{})
	for rows.Next() {
		p, err := scanApprovalWorkflowPolicy(rows)
		if err != nil {
			return nil, fmt.Errorf("scan approval workflow policy: %w", err)
		}
		for _, st := range p.Stages {
			if st.ApproverTeamID != nil && *st.ApproverTeamID > 0 {
				teamIDs[*st.ApproverTeamID] = struct{}{}
			}
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := hydratePolicyStageTeamNames(ctx, r.db, items, teamIDs); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *ApprovalWorkflowRepository) GetApprovalWorkflowPolicyByID(ctx context.Context, id uint64) (model.ApprovalWorkflowPolicy, error) {
	return getApprovalWorkflowPolicyByIDQ(ctx, r.db, id)
}

func getApprovalWorkflowPolicyByIDQ(ctx context.Context, q sqlQuerier, id uint64) (model.ApprovalWorkflowPolicy, error) {
	p, err := scanApprovalWorkflowPolicy(q.QueryRowContext(ctx, `SELECT `+approvalPolicySelectCols+` FROM approval_workflow_policies p WHERE p.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ApprovalWorkflowPolicy{}, service.ErrApprovalWorkflowPolicyNotFound
		}
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("get approval workflow policy: %w", err)
	}
	teamIDs := make(map[uint64]struct{})
	for _, st := range p.Stages {
		if st.ApproverTeamID != nil && *st.ApproverTeamID > 0 {
			teamIDs[*st.ApproverTeamID] = struct{}{}
		}
	}
	slice := []model.ApprovalWorkflowPolicy{p}
	if err := hydratePolicyStageTeamNames(ctx, q, slice, teamIDs); err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	return slice[0], nil
}

func (r *ApprovalWorkflowRepository) ActiveTeamsExist(ctx context.Context, teamIDs []uint64) (bool, error) {
	if len(teamIDs) == 0 {
		return true, nil
	}
	args := make([]any, 0, len(teamIDs))
	for _, id := range teamIDs {
		args = append(args, id)
	}
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM teams WHERE archived_at IS NULL AND id IN (`+buildInClause(len(teamIDs))+`)`, args...).Scan(&count); err != nil {
		return false, fmt.Errorf("check active teams: %w", err)
	}
	return count == len(teamIDs), nil
}

func (r *ApprovalWorkflowRepository) CreateApprovalWorkflowPolicyWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	policy model.ApprovalWorkflowPolicy,
	now time.Time,
) (model.ApprovalWorkflowPolicy, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("begin create approval policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stagesRaw, err := marshalApprovalStagesJSON(policy.Stages)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	ts := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO approval_workflow_policies (
			name, description, ticket_kind, enabled, priority,
			environment_tier, min_risk_level, require_critical_sql, require_pii,
			change_type, auto_approve, stages_json, version,
			created_by_user_id, updated_by_user_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`,
		policy.Name, policy.Description, policy.TicketKind, boolToTinyInt(policy.Enabled), policy.Priority,
		nullableStringPtr(policy.EnvironmentTier), nullableStringPtr(policy.MinRiskLevel),
		boolToTinyInt(policy.RequireCriticalSQL), boolToTinyInt(policy.RequirePII),
		nullableStringPtr(policy.ChangeType), boolToTinyInt(policy.AutoApprove), stagesRaw,
		actor.ID, actor.ID, ts, ts,
	)
	if err != nil {
		if isMySQLDuplicateKey(err) {
			return model.ApprovalWorkflowPolicy{}, service.ErrApprovalWorkflowPolicyConflict
		}
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("insert approval workflow policy: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil || id64 <= 0 {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("approval policy last insert id: %w", err)
	}
	policyID := uint64(id64)

	auditChanges := []model.AuditChange{
		{Field: "approvalWorkflowPolicy.id", Operation: model.AuditChangeAdd, After: policyID},
		{Field: "approvalWorkflowPolicy.name", Operation: model.AuditChangeAdd, After: policy.Name},
		{Field: "approvalWorkflowPolicy.ticketKind", Operation: model.AuditChangeAdd, After: policy.TicketKind},
		{Field: "approvalWorkflowPolicy.autoApprove", Operation: model.AuditChangeAdd, After: policy.AutoApprove},
		{Field: "approvalWorkflowPolicy.stageCount", Operation: model.AuditChangeAdd, After: len(policy.Stages)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "approval_workflow_policy.created", auditChanges); err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}

	saved, err := getApprovalWorkflowPolicyByIDQ(ctx, tx, policyID)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("commit create approval policy tx: %w", err)
	}
	return saved, nil
}

func (r *ApprovalWorkflowRepository) UpdateApprovalWorkflowPolicyWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	policy model.ApprovalWorkflowPolicy,
	expectedVersion *uint64,
	now time.Time,
) (model.ApprovalWorkflowPolicy, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("begin update approval policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curVersion uint64
	var curName string
	if err := tx.QueryRowContext(ctx, `SELECT version, name FROM approval_workflow_policies WHERE id = ? FOR UPDATE`, id).Scan(&curVersion, &curName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ApprovalWorkflowPolicy{}, service.ErrApprovalWorkflowPolicyNotFound
		}
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("lock approval workflow policy: %w", err)
	}
	if expectedVersion != nil && curVersion != *expectedVersion {
		return model.ApprovalWorkflowPolicy{}, service.ErrApprovalWorkflowPolicyConflict
	}

	stagesRaw, err := marshalApprovalStagesJSON(policy.Stages)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	ts := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		UPDATE approval_workflow_policies
		SET name = ?, description = ?, ticket_kind = ?, enabled = ?, priority = ?,
		    environment_tier = ?, min_risk_level = ?, require_critical_sql = ?, require_pii = ?,
		    change_type = ?, auto_approve = ?, stages_json = ?,
		    version = version + 1, updated_by_user_id = ?, updated_at = ?
		WHERE id = ?
	`,
		policy.Name, policy.Description, policy.TicketKind, boolToTinyInt(policy.Enabled), policy.Priority,
		nullableStringPtr(policy.EnvironmentTier), nullableStringPtr(policy.MinRiskLevel),
		boolToTinyInt(policy.RequireCriticalSQL), boolToTinyInt(policy.RequirePII),
		nullableStringPtr(policy.ChangeType), boolToTinyInt(policy.AutoApprove), stagesRaw,
		actor.ID, ts, id,
	); err != nil {
		if isMySQLDuplicateKey(err) {
			return model.ApprovalWorkflowPolicy{}, service.ErrApprovalWorkflowPolicyConflict
		}
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("update approval workflow policy: %w", err)
	}

	auditChanges := []model.AuditChange{
		{Field: "approvalWorkflowPolicy.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "approvalWorkflowPolicy.name", Operation: model.AuditChangeUpdate, Before: curName, After: policy.Name},
		{Field: "approvalWorkflowPolicy.enabled", Operation: model.AuditChangeUpdate, After: policy.Enabled},
		{Field: "approvalWorkflowPolicy.autoApprove", Operation: model.AuditChangeUpdate, After: policy.AutoApprove},
		{Field: "approvalWorkflowPolicy.stageCount", Operation: model.AuditChangeUpdate, After: len(policy.Stages)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "approval_workflow_policy.updated", auditChanges); err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}

	saved, err := getApprovalWorkflowPolicyByIDQ(ctx, tx, id)
	if err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ApprovalWorkflowPolicy{}, fmt.Errorf("commit update approval policy tx: %w", err)
	}
	return saved, nil
}

func (r *ApprovalWorkflowRepository) DeleteApprovalWorkflowPolicyWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete approval policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var name, ticketKind string
	if err := tx.QueryRowContext(ctx, `SELECT name, ticket_kind FROM approval_workflow_policies WHERE id = ? FOR UPDATE`, id).Scan(&name, &ticketKind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrApprovalWorkflowPolicyNotFound
		}
		return fmt.Errorf("lock approval workflow policy for delete: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM approval_workflow_policies WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete approval workflow policy: %w", err)
	}
	auditChanges := []model.AuditChange{
		{Field: "approvalWorkflowPolicy.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "approvalWorkflowPolicy.name", Operation: model.AuditChangeRemove, Before: name},
		{Field: "approvalWorkflowPolicy.ticketKind", Operation: model.AuditChangeRemove, Before: ticketKind},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, nil, "approval_workflow_policy.deleted", auditChanges); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete approval policy tx: %w", err)
	}
	return nil
}

// --- Shared Transactional Workflow Helpers ---

type approvalStepRow struct {
	ID                      uint64
	TicketKind              string
	TicketID                uint64
	WorkflowRound           uint32
	PolicyID                *uint64
	PolicyName              string
	StageOrder              int
	StageLabel              string
	ApproverKind            string
	ApproverTeamID          *uint64
	ApproverTeamName        *string
	AllowAdminFallback      bool
	RequireDistinctApprover bool
	Status                  string
	DecidedByUserID         *uint64
	DecidedByDisplayName    *string
	DecidedAt               *time.Time
	DecisionNote            string
}

func matchApprovalWorkflowPolicyTx(
	ctx context.Context,
	tx *sql.Tx,
	in model.ApprovalWorkflowMatchInput,
) (*model.ApprovalWorkflowPolicy, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+approvalPolicySelectCols+`
		FROM approval_workflow_policies p
		WHERE p.ticket_kind = ? AND p.enabled = 1
		ORDER BY p.priority ASC, p.id ASC
		FOR SHARE
	`, in.TicketKind)
	if err != nil {
		return nil, fmt.Errorf("query approval workflow policies for match: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		p, err := scanApprovalWorkflowPolicy(rows)
		if err != nil {
			return nil, fmt.Errorf("scan approval workflow policy during match: %w", err)
		}
		if p.Matches(in) {
			cp := p
			return &cp, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, nil
}

// materializeApprovalWorkflowStepsTx inserts the next workflow_round of steps
// for a newly submitted ticket. If autoApproved is true, inserts a single
// skipped auto_approved_by_policy step row.
func materializeApprovalWorkflowStepsTx(
	ctx context.Context,
	tx *sql.Tx,
	ticketKind string,
	ticketID uint64,
	policy *model.ApprovalWorkflowPolicy,
	autoApproved bool,
	now time.Time,
) (uint32, []model.ApprovalWorkflowStageConfig, error) {
	if policy == nil {
		return 0, nil, nil
	}
	var maxRound uint32
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(workflow_round), 0)
		FROM approval_workflow_steps
		WHERE ticket_kind = ? AND ticket_id = ?
		FOR UPDATE
	`, ticketKind, ticketID).Scan(&maxRound); err != nil {
		return 0, nil, fmt.Errorf("query max workflow round: %w", err)
	}
	nextRound := maxRound + 1
	ts := formatMySQLUTC(now.UTC().Truncate(time.Microsecond))

	if autoApproved {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO approval_workflow_steps (
				ticket_kind, ticket_id, workflow_round, policy_id, policy_name,
				stage_order, stage_label, approver_kind, approver_team_id,
				allow_admin_fallback, require_distinct_approver, status,
				decided_by_user_id, decided_at, decision_note, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 1, 'Auto-Approved', 'admin', NULL, 1, 0, 'skipped', NULL, ?, ?, ?, ?)
		`, ticketKind, ticketID, nextRound, policy.ID, policy.Name, ts, model.ApprovalAutoApprovedDecisionNote, ts, ts); err != nil {
			return 0, nil, fmt.Errorf("insert auto-approved workflow step: %w", err)
		}
		return nextRound, nil, nil
	}

	if len(policy.Stages) == 0 {
		return 0, nil, nil
	}
	for i, st := range policy.Stages {
		ord := st.StageOrder
		if ord <= 0 {
			ord = i + 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO approval_workflow_steps (
				ticket_kind, ticket_id, workflow_round, policy_id, policy_name,
				stage_order, stage_label, approver_kind, approver_team_id,
				allow_admin_fallback, require_distinct_approver, status,
				decided_by_user_id, decided_at, decision_note, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', NULL, NULL, '', ?, ?)
		`,
			ticketKind, ticketID, nextRound, policy.ID, policy.Name,
			ord, st.Label, st.ApproverKind, nullableUint64Ptr(st.ApproverTeamID),
			boolToTinyInt(st.AllowAdminFallback), boolToTinyInt(st.RequireDistinctApprover),
			ts, ts,
		); err != nil {
			return 0, nil, fmt.Errorf("insert approval workflow step %d: %w", ord, err)
		}
	}
	return nextRound, policy.Stages, nil
}

// skipPendingApprovalStepsTx marks any open pending workflow steps in the latest
// round as skipped when a ticket is withdrawn or cancelled.
func skipPendingApprovalStepsTx(ctx context.Context, tx *sql.Tx, ticketKind string, ticketID uint64, note string, now time.Time) error {
	ts := formatMySQLUTC(now.UTC().Truncate(time.Microsecond))
	if _, err := tx.ExecContext(ctx, `
		UPDATE approval_workflow_steps
		SET status = 'skipped', decision_note = ?, decided_at = ?, updated_at = ?
		WHERE ticket_kind = ? AND ticket_id = ? AND status = 'pending'
	`, note, ts, ts, ticketKind, ticketID); err != nil {
		return fmt.Errorf("skip pending approval workflow steps: %w", err)
	}
	return nil
}

// loadLatestApprovalStepsForUpdateTx locks and returns all steps in the highest
// workflow_round for (ticketKind, ticketID), ordered by stage_order ASC.
func loadLatestApprovalStepsForUpdateTx(ctx context.Context, tx *sql.Tx, ticketKind string, ticketID uint64) ([]approvalStepRow, error) {
	var maxRound sql.Null[uint32]
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(workflow_round)
		FROM approval_workflow_steps
		WHERE ticket_kind = ? AND ticket_id = ?
	`, ticketKind, ticketID).Scan(&maxRound); err != nil {
		return nil, fmt.Errorf("query latest workflow round: %w", err)
	}
	if !maxRound.Valid || maxRound.V == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.ticket_kind, s.ticket_id, s.workflow_round,
		       s.policy_id, s.policy_name, s.stage_order, s.stage_label,
		       s.approver_kind, s.approver_team_id, s.allow_admin_fallback,
		       s.require_distinct_approver, s.status,
		       s.decided_by_user_id, s.decided_at, s.decision_note
		FROM approval_workflow_steps s
		WHERE s.ticket_kind = ? AND s.ticket_id = ? AND s.workflow_round = ?
		ORDER BY s.stage_order ASC
		FOR UPDATE
	`, ticketKind, ticketID, maxRound.V)
	if err != nil {
		return nil, fmt.Errorf("lock approval workflow steps: %w", err)
	}
	defer rows.Close()

	out := make([]approvalStepRow, 0, 3)
	for rows.Next() {
		var (
			row         approvalStepRow
			policyID    sql.Null[uint64]
			teamID      sql.Null[uint64]
			decidedBy   sql.Null[uint64]
			decidedAt   sql.NullTime
			allowAdmin  int
			reqDistinct int
		)
		if err := rows.Scan(
			&row.ID, &row.TicketKind, &row.TicketID, &row.WorkflowRound,
			&policyID, &row.PolicyName, &row.StageOrder, &row.StageLabel,
			&row.ApproverKind, &teamID, &allowAdmin, &reqDistinct, &row.Status,
			&decidedBy, &decidedAt, &row.DecisionNote,
		); err != nil {
			return nil, fmt.Errorf("scan approval workflow step: %w", err)
		}
		row.PolicyID = nullUint64ToPtr(policyID)
		row.ApproverTeamID = nullUint64ToPtr(teamID)
		row.AllowAdminFallback = allowAdmin != 0
		row.RequireDistinctApprover = reqDistinct != 0
		row.DecidedByUserID = nullUint64ToPtr(decidedBy)
		row.DecidedAt = nullTimeToPtr(decidedAt)
		out = append(out, row)
	}
	return out, rows.Err()
}

// findCurrentPendingApprovalStep returns the first pending step and the next
// pending step after it (nil if current is the final stage).
func findCurrentPendingApprovalStep(steps []approvalStepRow) (current *approvalStepRow, next *approvalStepRow) {
	for i := range steps {
		if steps[i].Status == model.ApprovalStepStatusPending {
			if current == nil {
				current = &steps[i]
			} else if next == nil {
				next = &steps[i]
				break
			}
		}
	}
	return current, next
}

// verifyExpectedWorkflowStepTx enforces anti-TOCTOU stageOrder and
// workflowRound pinning under the ticket lock. If a caller supplies either
// expectation when the ticket has NO active pending workflow stage (for
// example, withdrawn and resubmitted without a matching policy), or if either
// value disagrees with the locked active pending step, conflictErr is returned.
func verifyExpectedWorkflowStepTx(ctx context.Context, curStep *approvalStepRow, conflictErr error) error {
	expStage, hasExpStage := service.ExpectedApprovalStageOrderFromContext(ctx)
	expRound, hasExpRound := service.ExpectedApprovalWorkflowRoundFromContext(ctx)
	if curStep == nil {
		if hasExpStage || hasExpRound {
			return conflictErr
		}
		return nil
	}
	if hasExpStage && expStage != curStep.StageOrder {
		return conflictErr
	}
	if hasExpRound && uint32(expRound) != curStep.WorkflowRound {
		return conflictErr
	}
	return nil
}

// resolveLiveTargetTierForChangeSubmitTx reads the live environment tier of the
// bound resource (and compiled plan's target resource for managed_sql) under
// FOR SHARE, verifies resource/plan binding consistency, and returns the
// effective conservative tier for policy matching alongside the live target
// tier so staging drafts whose bound resource moved to production can never
// auto-approve.
func resolveLiveTargetTierForChangeSubmitTx(
	ctx context.Context,
	tx *sql.Tx,
	cur model.ChangeRequest,
	latestPlan *latestSQLExecPlanRow,
) (hasTarget bool, liveTargetTier *string, effectiveMatchTier *string, err error) {
	if cur.ResourceID != nil && *cur.ResourceID > 0 && latestPlan != nil && latestPlan.TargetResourceID > 0 && *cur.ResourceID != latestPlan.TargetResourceID {
		return false, nil, nil, service.ErrSQLExecPlanMismatch
	}
	var targetResID uint64
	if latestPlan != nil && latestPlan.TargetResourceID > 0 {
		targetResID = latestPlan.TargetResourceID
	} else if cur.ResourceID != nil && *cur.ResourceID > 0 {
		targetResID = *cur.ResourceID
	}
	if targetResID > 0 {
		var (
			archivedAt sql.NullTime
			liveTier   string
		)
		if qErr := tx.QueryRowContext(ctx, `
			SELECT r.archived_at, e.tier
			FROM resources r
			JOIN environments e ON e.id = r.environment_id
			WHERE r.id = ?
			FOR SHARE OF r
		`, targetResID).Scan(&archivedAt, &liveTier); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				if latestPlan != nil {
					return false, nil, nil, service.ErrSQLExecPlanMismatch
				}
				return false, nil, nil, service.ErrResourceNotFound
			}
			return false, nil, nil, fmt.Errorf("read live target resource tier on submit: %w", qErr)
		}
		if archivedAt.Valid {
			if latestPlan != nil {
				return false, nil, nil, service.ErrSQLExecPlanMismatch
			}
			return false, nil, nil, service.ErrResourceNotFound
		}
		if latestPlan != nil && latestPlan.TargetEnvironmentTier != "" && !strings.EqualFold(strings.TrimSpace(liveTier), strings.TrimSpace(latestPlan.TargetEnvironmentTier)) {
			return false, nil, nil, service.ErrSQLExecPlanMismatch
		}
		t := strings.ToLower(strings.TrimSpace(liveTier))
		hasTarget = true
		liveTargetTier = &t
	}

	if isProdOrGlobalTier(cur.EnvironmentTier) || (hasTarget && isProdOrGlobalTier(liveTargetTier)) {
		if (liveTargetTier != nil && strings.EqualFold(*liveTargetTier, model.EnvironmentTierProduction)) ||
			(cur.EnvironmentTier != nil && strings.EqualFold(*cur.EnvironmentTier, model.EnvironmentTierProduction)) {
			prod := model.EnvironmentTierProduction
			effectiveMatchTier = &prod
		} else {
			effectiveMatchTier = nil
		}
	} else if cur.EnvironmentTier != nil {
		effectiveMatchTier = cur.EnvironmentTier
	} else {
		effectiveMatchTier = liveTargetTier
	}
	return hasTarget, liveTargetTier, effectiveMatchTier, nil
}

func actorAlreadyApprovedPriorStage(steps []approvalStepRow, actorUserID uint64, currentStageOrder int) bool {
	for _, st := range steps {
		if st.StageOrder < currentStageOrder &&
			st.Status == model.ApprovalStepStatusApproved &&
			st.DecidedByUserID != nil &&
			*st.DecidedByUserID == actorUserID {
			return true
		}
	}
	return false
}

func lookupResourceOwningTeamIDTx(ctx context.Context, q sqlQuerier, resourceID uint64) (*uint64, error) {
	if resourceID == 0 {
		return nil, nil
	}
	var teamID sql.Null[uint64]
	err := q.QueryRowContext(ctx, `
		SELECT tm.id
		FROM resources r
		JOIN teams tm ON tm.owner_id = r.owner_id AND tm.archived_at IS NULL
		WHERE r.id = ?
		ORDER BY tm.id ASC
		LIMIT 1
	`, resourceID).Scan(&teamID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("lookup resource owning team: %w", err)
	}
	return nullUint64ToPtr(teamID), nil
}

func lookupUserTeamRolesQ(ctx context.Context, q sqlQuerier, userID uint64) (map[uint64]string, error) {
	if userID == 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT tm.team_id, tm.role
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id AND t.archived_at IS NULL
		WHERE tm.user_id = ?
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("lookup user team memberships: %w", err)
	}
	defer rows.Close()

	roles := make(map[uint64]string)
	for rows.Next() {
		var tid uint64
		var role string
		if err := rows.Scan(&tid, &role); err != nil {
			return nil, err
		}
		roles[tid] = role
	}
	return roles, rows.Err()
}

// checkStageApproverEligibility evaluates whether actor satisfies step's
// approver authority (team_lead / team_member / admin + allowAdminFallback).
func checkStageApproverEligibility(
	actor service.AuthenticatedUser,
	step approvalStepRow,
	ticketOwningTeamID *uint64,
	userTeamRoles map[uint64]string,
) bool {
	if actor.ID == 0 || actor.Role == "viewer" {
		return false
	}
	effectiveTeamID := step.ApproverTeamID
	if effectiveTeamID == nil {
		effectiveTeamID = ticketOwningTeamID
	}
	switch step.ApproverKind {
	case model.ApprovalApproverKindAdmin:
		return actor.Role == "admin"
	case model.ApprovalApproverKindTeamLead:
		if actor.Role == "admin" && step.AllowAdminFallback {
			return true
		}
		if effectiveTeamID != nil && userTeamRoles[*effectiveTeamID] == "lead" {
			return true
		}
		return false
	case model.ApprovalApproverKindTeamMember:
		if actor.Role == "admin" && step.AllowAdminFallback {
			return true
		}
		if effectiveTeamID != nil {
			role, ok := userTeamRoles[*effectiveTeamID]
			return ok && (role == "lead" || role == "member")
		}
		return false
	default:
		return false
	}
}

type ticketApprovalHydrationMeta struct {
	TicketID       uint64
	IsPending      bool
	RequesterID    uint64
	ExtraSoDUserID []uint64
	OwningTeamID   *uint64
	EnvTier        *string
	HasCriticalSQL bool
}

// hydrateApprovalWorkflowProgressBatch fetches the latest workflow_round steps
// for a batch of tickets in 1 query and computes CanApproveCurrentStage &
// CannotApproveReason for the authenticated human actor (if present).
func hydrateApprovalWorkflowProgressBatch(
	ctx context.Context,
	q sqlQuerier,
	ticketKind string,
	metas []ticketApprovalHydrationMeta,
	actor *service.AuthenticatedUser,
) (map[uint64]*model.ApprovalWorkflowProgress, error) {
	if len(metas) == 0 {
		return nil, nil
	}
	ids := make([]uint64, 0, len(metas))
	metaByID := make(map[uint64]ticketApprovalHydrationMeta, len(metas))
	for _, m := range metas {
		if m.TicketID == 0 {
			continue
		}
		if _, dup := metaByID[m.TicketID]; !dup {
			ids = append(ids, m.TicketID)
			metaByID[m.TicketID] = m
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}

	args := make([]any, 0, len(ids)+2)
	args = append(args, ticketKind)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `
		SELECT s.id, s.ticket_id, s.workflow_round, s.policy_id, s.policy_name,
		       s.stage_order, s.stage_label, s.approver_kind, s.approver_team_id,
		       t.name, s.allow_admin_fallback, s.require_distinct_approver, s.status,
		       s.decided_by_user_id, u.display_name, s.decided_at, s.decision_note
		FROM approval_workflow_steps s
		JOIN (
			SELECT ticket_id, MAX(workflow_round) AS max_round
			FROM approval_workflow_steps
			WHERE ticket_kind = ? AND ticket_id IN (`+buildInClause(len(ids))+`)
			GROUP BY ticket_id
		) latest ON latest.ticket_id = s.ticket_id AND latest.max_round = s.workflow_round
		LEFT JOIN teams t ON t.id = s.approver_team_id
		LEFT JOIN users u ON u.id = s.decided_by_user_id
		WHERE s.ticket_kind = ?
		ORDER BY s.ticket_id ASC, s.stage_order ASC
	`, append(args, ticketKind)...)
	if err != nil {
		return nil, fmt.Errorf("batch load approval workflow steps: %w", err)
	}
	defer rows.Close()

	grouped := make(map[uint64][]approvalStepRow)
	for rows.Next() {
		var (
			row         approvalStepRow
			policyID    sql.Null[uint64]
			teamID      sql.Null[uint64]
			teamName    sql.NullString
			decidedBy   sql.Null[uint64]
			decidedName sql.NullString
			decidedAt   sql.NullTime
			allowAdmin  int
			reqDistinct int
		)
		if err := rows.Scan(
			&row.ID, &row.TicketID, &row.WorkflowRound, &policyID, &row.PolicyName,
			&row.StageOrder, &row.StageLabel, &row.ApproverKind, &teamID,
			&teamName, &allowAdmin, &reqDistinct, &row.Status,
			&decidedBy, &decidedName, &decidedAt, &row.DecisionNote,
		); err != nil {
			return nil, fmt.Errorf("scan batch approval workflow step: %w", err)
		}
		row.TicketKind = ticketKind
		row.PolicyID = nullUint64ToPtr(policyID)
		row.ApproverTeamID = nullUint64ToPtr(teamID)
		row.ApproverTeamName = nullStringToPtr(teamName)
		row.AllowAdminFallback = allowAdmin != 0
		row.RequireDistinctApprover = reqDistinct != 0
		row.DecidedByUserID = nullUint64ToPtr(decidedBy)
		row.DecidedByDisplayName = nullStringToPtr(decidedName)
		row.DecidedAt = nullTimeToPtr(decidedAt)
		grouped[row.TicketID] = append(grouped[row.TicketID], row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(grouped) == 0 {
		return nil, nil
	}

	var userTeamRoles map[uint64]string
	if actor != nil && actor.ID > 0 {
		var roleErr error
		userTeamRoles, roleErr = lookupUserTeamRolesQ(ctx, q, actor.ID)
		if roleErr != nil {
			return nil, roleErr
		}
	}

	result := make(map[uint64]*model.ApprovalWorkflowProgress, len(grouped))
	for tid, stepRows := range grouped {
		meta := metaByID[tid]
		// If the ticket is currently pending (e.g. withdrawn and resubmitted
		// after policies were disabled) and the latest historical round has
		// zero pending steps, omit WorkflowProgress so legacy admin fallback
		// controls work cleanly while preserving the historical step rows.
		if meta.IsPending {
			curStep, _ := findCurrentPendingApprovalStep(stepRows)
			if curStep == nil {
				continue
			}
		}
		prog := buildApprovalWorkflowProgress(ctx, stepRows, meta, actor, userTeamRoles)
		result[tid] = &prog
	}
	return result, nil
}

func buildApprovalWorkflowProgress(
	ctx context.Context,
	stepRows []approvalStepRow,
	meta ticketApprovalHydrationMeta,
	actor *service.AuthenticatedUser,
	userTeamRoles map[uint64]string,
) model.ApprovalWorkflowProgress {
	first := stepRows[0]
	autoApproved := len(stepRows) == 1 &&
		stepRows[0].Status == model.ApprovalStepStatusSkipped &&
		stepRows[0].DecisionNote == model.ApprovalAutoApprovedDecisionNote

	steps := make([]model.ApprovalWorkflowStep, 0, len(stepRows))
	for _, sr := range stepRows {
		steps = append(steps, model.ApprovalWorkflowStep{
			ID:                      sr.ID,
			WorkflowRound:           sr.WorkflowRound,
			StageOrder:              sr.StageOrder,
			StageLabel:              sr.StageLabel,
			ApproverKind:            sr.ApproverKind,
			ApproverTeamID:          sr.ApproverTeamID,
			ApproverTeamName:        sr.ApproverTeamName,
			AllowAdminFallback:      sr.AllowAdminFallback,
			RequireDistinctApprover: sr.RequireDistinctApprover,
			Status:                  sr.Status,
			DecidedByUserID:         sr.DecidedByUserID,
			DecidedByDisplayName:    sr.DecidedByDisplayName,
			DecidedAt:               sr.DecidedAt,
			DecisionNote:            sr.DecisionNote,
		})
	}

	curStep, nextStep := findCurrentPendingApprovalStep(stepRows)
	var currentOrder *int
	if curStep != nil {
		ord := curStep.StageOrder
		currentOrder = &ord
	}

	canApprove := false
	reason := ""
	switch {
	case !meta.IsPending || curStep == nil:
		reason = "not_pending"
	case actor == nil || actor.ID == 0:
		reason = "not_stage_approver"
	case actor.Role == "viewer":
		reason = "viewer_read_only"
	case actor.ID == meta.RequesterID || containsUint64(meta.ExtraSoDUserID, actor.ID):
		reason = "self_approval_forbidden"
	case curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(stepRows, actor.ID, curStep.StageOrder):
		reason = "already_approved_prior_stage"
	case service.RequireMFAForProductionTier(ctx, meta.EnvTier) != nil:
		reason = "mfa_required"
	case nextStep == nil && meta.HasCriticalSQL && actor.Role != "admin":
		reason = "critical_sql_admin_required"
	case !checkStageApproverEligibility(*actor, *curStep, meta.OwningTeamID, userTeamRoles):
		reason = "not_stage_approver"
	default:
		canApprove = true
	}

	return model.ApprovalWorkflowProgress{
		PolicyID:               first.PolicyID,
		PolicyName:             first.PolicyName,
		WorkflowRound:          first.WorkflowRound,
		TotalStages:            len(stepRows),
		CurrentStageOrder:      currentOrder,
		AutoApproved:           autoApproved,
		CanApproveCurrentStage: canApprove,
		CannotApproveReason:    reason,
		Steps:                  steps,
	}
}

func containsUint64(list []uint64, target uint64) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func scanApprovalWorkflowPolicy(s alertRowScanner) (model.ApprovalWorkflowPolicy, error) {
	var (
		p                                     model.ApprovalWorkflowPolicy
		enabledInt, reqCritInt, reqPIIInt, aa int
		envTier, minRisk, changeType          sql.NullString
		createdBy, updatedBy                  sql.Null[uint64]
		stagesRaw                             []byte
	)
	if err := s.Scan(
		&p.ID, &p.Name, &p.Description, &p.TicketKind, &enabledInt, &p.Priority,
		&envTier, &minRisk, &reqCritInt, &reqPIIInt,
		&changeType, &aa, &stagesRaw, &p.Version,
		&createdBy, &updatedBy, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return model.ApprovalWorkflowPolicy{}, err
	}
	p.Enabled = enabledInt != 0
	p.EnvironmentTier = nullStringToPtr(envTier)
	p.MinRiskLevel = nullStringToPtr(minRisk)
	p.RequireCriticalSQL = reqCritInt != 0
	p.RequirePII = reqPIIInt != 0
	p.ChangeType = nullStringToPtr(changeType)
	p.AutoApprove = aa != 0
	p.CreatedByUserID = nullUint64ToPtr(createdBy)
	p.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()

	if len(stagesRaw) > 0 {
		if err := json.Unmarshal(stagesRaw, &p.Stages); err != nil {
			return model.ApprovalWorkflowPolicy{}, fmt.Errorf("unmarshal approval stages_json: %w", err)
		}
	}
	if p.Stages == nil {
		p.Stages = []model.ApprovalWorkflowStageConfig{}
	}
	return p, nil
}

func marshalApprovalStagesJSON(stages []model.ApprovalWorkflowStageConfig) (string, error) {
	if stages == nil {
		stages = []model.ApprovalWorkflowStageConfig{}
	}
	// Strip transient display name before persisting.
	clean := make([]model.ApprovalWorkflowStageConfig, len(stages))
	for i, st := range stages {
		clean[i] = model.ApprovalWorkflowStageConfig{
			StageOrder:              st.StageOrder,
			Label:                   st.Label,
			ApproverKind:            st.ApproverKind,
			ApproverTeamID:          st.ApproverTeamID,
			AllowAdminFallback:      st.AllowAdminFallback,
			RequireDistinctApprover: st.RequireDistinctApprover,
		}
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", fmt.Errorf("marshal approval stages_json: %w", err)
	}
	return string(raw), nil
}

func hydratePolicyStageTeamNames(ctx context.Context, q sqlQuerier, policies []model.ApprovalWorkflowPolicy, teamIDSet map[uint64]struct{}) error {
	if len(teamIDSet) == 0 || len(policies) == 0 {
		return nil
	}
	args := make([]any, 0, len(teamIDSet))
	for id := range teamIDSet {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `SELECT id, name FROM teams WHERE id IN (`+buildInClause(len(args))+`)`, args...)
	if err != nil {
		return fmt.Errorf("lookup approval policy team names: %w", err)
	}
	defer rows.Close()
	names := make(map[uint64]string, len(args))
	for rows.Next() {
		var id uint64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		names[id] = name
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range policies {
		for j := range policies[i].Stages {
			tid := policies[i].Stages[j].ApproverTeamID
			if tid != nil {
				if n, ok := names[*tid]; ok && strings.TrimSpace(n) != "" {
					cp := n
					policies[i].Stages[j].ApproverTeamName = &cp
				}
			}
		}
	}
	return nil
}

var _ service.ApprovalWorkflowRepository = (*ApprovalWorkflowRepository)(nil)
