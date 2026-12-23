package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// EscalationRepository persists team-owned escalation policies and steps, and
// provides transaction-scoped helpers that manage incident_escalation_state
// strictly AFTER incidents is locked ([W2-P0-5]).
type EscalationRepository struct {
	db        *sql.DB
	onOutcome func(result string)
}

// NewEscalationRepository constructs a MySQL-backed EscalationRepository.
func NewEscalationRepository(db *sql.DB) *EscalationRepository {
	return &EscalationRepository{db: db}
}

// WithMetricsObserver attaches an optional callback for escalation outcomes (e.g. exhausted).
func (r *EscalationRepository) WithMetricsObserver(fn func(result string)) *EscalationRepository {
	if r != nil {
		r.onOutcome = fn
	}
	return r
}

func (r *EscalationRepository) ListEscalationPolicies(ctx context.Context, teamID *uint64) ([]model.EscalationPolicy, error) {
	var conds []string
	var args []any
	if pred, predArgs, restricted := teamScopePredicate(ctx, "p.team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if teamID != nil && *teamID > 0 {
		conds = append(conds, "p.team_id = ?")
		args = append(args, *teamID)
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	rows, err := r.db.QueryContext(ctx, `
		select p.id, p.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       p.name, p.repeat_count, p.is_default, p.active, p.fallback_webhook_id, fw.name,
		       p.created_by, p.created_at, p.updated_at
		from escalation_policies p
		left join teams t on t.id = p.team_id
		left join governance_webhooks fw on fw.id = p.fallback_webhook_id
	`+whereClause+`
		order by p.team_id asc, p.is_default desc, p.name asc, p.id asc
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list escalation policies: %w", err)
	}
	defer rows.Close()

	items := make([]model.EscalationPolicy, 0)
	ids := make([]uint64, 0)
	for rows.Next() {
		item, err := scanEscalationPolicy(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		ids = append(ids, item.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return items, nil
	}

	stepsByPolicy, err := loadEscalationStepsBatch(ctx, r.db, ids)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if steps := stepsByPolicy[items[i].ID]; steps != nil {
			items[i].Steps = steps
		}
	}
	return items, nil
}

func (r *EscalationRepository) GetEscalationPolicyByID(ctx context.Context, id uint64) (*model.EscalationPolicy, error) {
	query := `
		select p.id, p.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       p.name, p.repeat_count, p.is_default, p.active, p.fallback_webhook_id, fw.name,
		       p.created_by, p.created_at, p.updated_at
		from escalation_policies p
		left join teams t on t.id = p.team_id
		left join governance_webhooks fw on fw.id = p.fallback_webhook_id
		where p.id = ?
	`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "p.team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	policy, err := scanEscalationPolicy(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrEscalationPolicyNotFound
		}
		return nil, err
	}
	stepsByPolicy, err := loadEscalationStepsBatch(ctx, r.db, []uint64{policy.ID})
	if err != nil {
		return nil, err
	}
	if steps := stepsByPolicy[policy.ID]; steps != nil {
		policy.Steps = steps
	}
	return &policy, nil
}

func (r *EscalationRepository) CreateEscalationPolicyWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.EscalationPolicyCreateRequest,
	now time.Time,
) (model.EscalationPolicy, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("begin create escalation policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureActiveTeamTx(ctx, tx, req.TeamID); err != nil {
		return model.EscalationPolicy{}, err
	}
	if err := validateEscalationFallbackWebhookTx(ctx, tx, req.TeamID, req.FallbackWebhookID); err != nil {
		return model.EscalationPolicy{}, err
	}
	if err := validateEscalationStepTargetsTx(ctx, tx, req.TeamID, req.Steps); err != nil {
		return model.EscalationPolicy{}, err
	}

	isDefault := 0
	if req.IsDefault != nil && *req.IsDefault {
		isDefault = 1
		if _, err := tx.ExecContext(ctx, `update escalation_policies set is_default = 0 where team_id = ? and is_default = 1`, req.TeamID); err != nil {
			return model.EscalationPolicy{}, fmt.Errorf("clear prior default escalation policy: %w", err)
		}
	}
	activeInt := 1
	if req.Active != nil && !*req.Active {
		activeInt = 0
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	res, err := tx.ExecContext(ctx, `
		insert into escalation_policies (
			team_id, name, repeat_count, is_default, active, fallback_webhook_id,
			created_by, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.TeamID, req.Name, req.RepeatCount, isDefault, activeInt, nullableUint64Ptr(req.FallbackWebhookID), actorUserID, nowUTC, nowUTC)
	if err != nil {
		if conflict := classifyEscalationConflict(err); conflict != nil {
			return model.EscalationPolicy{}, conflict
		}
		return model.EscalationPolicy{}, fmt.Errorf("insert escalation policy: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	policyID := uint64(id64)

	for _, st := range req.Steps {
		if _, err := tx.ExecContext(ctx, `
			insert into escalation_steps (policy_id, step_order, delay_minutes, target_type, target_id)
			values (?, ?, ?, ?, ?)
		`, policyID, st.StepOrder, st.DelayMinutes, st.TargetType, nullableUint64Ptr(st.TargetID)); err != nil {
			return model.EscalationPolicy{}, fmt.Errorf("insert escalation step: %w", err)
		}
	}

	changes := []model.AuditChange{
		{Field: "escalationPolicy.id", Operation: model.AuditChangeAdd, After: policyID},
		{Field: "escalationPolicy.teamId", Operation: model.AuditChangeAdd, After: req.TeamID},
		{Field: "escalationPolicy.name", Operation: model.AuditChangeAdd, After: req.Name},
		{Field: "escalationPolicy.stepCount", Operation: model.AuditChangeAdd, After: len(req.Steps)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "escalation.policy.created", changes); err != nil {
		return model.EscalationPolicy{}, err
	}

	created, err := loadPolicyWithStepsTx(ctx, tx, policyID)
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("commit create escalation policy tx: %w", err)
	}
	return created, nil
}

func (r *EscalationRepository) UpdateEscalationPolicyWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	req model.EscalationPolicyUpdateRequest,
	now time.Time,
) (model.EscalationPolicy, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("begin update escalation policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	teamID, prevName, err := lockScopedEscalationPolicyTx(ctx, tx, id)
	if err != nil {
		return model.EscalationPolicy{}, err
	}

	if req.FallbackWebhookIDSet {
		if err := validateEscalationFallbackWebhookTx(ctx, tx, teamID, req.FallbackWebhookID); err != nil {
			return model.EscalationPolicy{}, err
		}
	}
	if req.Steps != nil {
		if err := validateEscalationStepTargetsTx(ctx, tx, teamID, *req.Steps); err != nil {
			return model.EscalationPolicy{}, err
		}
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	setClauses := []string{"updated_at = ?"}
	args := []any{nowUTC}
	changes := []model.AuditChange{
		{Field: "escalationPolicy.id", Operation: model.AuditChangeUpdate, After: id},
	}

	if req.Name != nil {
		setClauses = append(setClauses, "name = ?")
		args = append(args, *req.Name)
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.name", Operation: model.AuditChangeUpdate, Before: prevName, After: *req.Name})
	}
	if req.RepeatCount != nil {
		setClauses = append(setClauses, "repeat_count = ?")
		args = append(args, *req.RepeatCount)
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.repeatCount", Operation: model.AuditChangeUpdate, After: *req.RepeatCount})
	}
	if req.IsDefault != nil {
		val := 0
		if *req.IsDefault {
			val = 1
			if _, err := tx.ExecContext(ctx, `update escalation_policies set is_default = 0 where team_id = ? and id <> ? and is_default = 1`, teamID, id); err != nil {
				return model.EscalationPolicy{}, fmt.Errorf("clear prior default escalation policy: %w", err)
			}
		}
		setClauses = append(setClauses, "is_default = ?")
		args = append(args, val)
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.isDefault", Operation: model.AuditChangeUpdate, After: *req.IsDefault})
	}
	if req.Active != nil {
		val := 0
		if *req.Active {
			val = 1
		}
		setClauses = append(setClauses, "active = ?")
		args = append(args, val)
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.active", Operation: model.AuditChangeUpdate, After: *req.Active})
	}
	if req.FallbackWebhookIDSet {
		setClauses = append(setClauses, "fallback_webhook_id = ?")
		args = append(args, nullableUint64Ptr(req.FallbackWebhookID))
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.fallbackWebhookId", Operation: model.AuditChangeUpdate, After: req.FallbackWebhookID})
	}

	args = append(args, id)
	if _, err := tx.ExecContext(ctx, `update escalation_policies set `+strings.Join(setClauses, ", ")+` where id = ?`, args...); err != nil {
		if conflict := classifyEscalationConflict(err); conflict != nil {
			return model.EscalationPolicy{}, conflict
		}
		return model.EscalationPolicy{}, fmt.Errorf("update escalation policy: %w", err)
	}

	if req.Steps != nil {
		if _, err := tx.ExecContext(ctx, `delete from escalation_steps where policy_id = ?`, id); err != nil {
			return model.EscalationPolicy{}, fmt.Errorf("clear escalation steps: %w", err)
		}
		for _, st := range *req.Steps {
			if _, err := tx.ExecContext(ctx, `
				insert into escalation_steps (policy_id, step_order, delay_minutes, target_type, target_id)
				values (?, ?, ?, ?, ?)
			`, id, st.StepOrder, st.DelayMinutes, st.TargetType, nullableUint64Ptr(st.TargetID)); err != nil {
				return model.EscalationPolicy{}, fmt.Errorf("insert updated escalation step: %w", err)
			}
		}
		changes = append(changes, model.AuditChange{Field: "escalationPolicy.stepCount", Operation: model.AuditChangeUpdate, After: len(*req.Steps)})
	}

	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "escalation.policy.updated", changes); err != nil {
		return model.EscalationPolicy{}, err
	}

	updated, err := loadPolicyWithStepsTx(ctx, tx, id)
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("commit update escalation policy tx: %w", err)
	}
	return updated, nil
}

func (r *EscalationRepository) DeleteEscalationPolicyWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete escalation policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, prevName, err := lockScopedEscalationPolicyTx(ctx, tx, id)
	if err != nil {
		return err
	}

	var refCount int
	if err := tx.QueryRowContext(ctx, `select count(*) from incident_escalation_state where policy_id = ?`, id).Scan(&refCount); err != nil {
		return fmt.Errorf("check incident escalation references: %w", err)
	}
	if refCount > 0 {
		return service.ErrEscalationPolicyInUse
	}

	if _, err := tx.ExecContext(ctx, `delete from escalation_policies where id = ?`, id); err != nil {
		return fmt.Errorf("delete escalation policy: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "escalationPolicy.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "escalationPolicy.name", Operation: model.AuditChangeRemove, Before: prevName},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "escalation.policy.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// attachDefaultEscalationPolicyTx attaches the owning team's active default
// escalation policy to incidentID in the SAME tx after incidents is inserted/locked.
// Next escalation timestamp is computed strictly from DB NOW(6) ([W2-P1-1]).
func attachDefaultEscalationPolicyTx(ctx context.Context, tx *sql.Tx, incidentID uint64, owningTeamID *uint64) error {
	if incidentID == 0 || owningTeamID == nil || *owningTeamID == 0 {
		return nil
	}
	var policyID uint64
	err := tx.QueryRowContext(ctx, `
		select id from escalation_policies
		where team_id = ? and is_default = 1 and active = 1
		order by id asc limit 1
	`, *owningTeamID).Scan(&policyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup default escalation policy for team %d: %w", *owningTeamID, err)
	}
	return attachPolicyToIncidentTx(ctx, tx, incidentID, policyID)
}

func attachPolicyToIncidentTx(ctx context.Context, tx *sql.Tx, incidentID, policyID uint64) error {
	var firstStepOrder uint32
	var firstDelayMins uint32
	err := tx.QueryRowContext(ctx, `
		select step_order, delay_minutes
		from escalation_steps
		where policy_id = ?
		order by step_order asc limit 1
	`, policyID).Scan(&firstStepOrder, &firstDelayMins)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup first escalation step for policy %d: %w", policyID, err)
	}
	_, err = tx.ExecContext(ctx, `
		insert into incident_escalation_state (
			incident_id, policy_id, current_step_order, repeat_iteration,
			active, next_escalation_at, last_escalated_at, updated_at
		) values (?, ?, ?, 0, 1, date_add(now(6), interval ? minute), null, now(6))
		on duplicate key update
			policy_id = values(policy_id),
			current_step_order = values(current_step_order),
			repeat_iteration = 0,
			active = 1,
			next_escalation_at = values(next_escalation_at),
			last_escalated_at = null,
			updated_at = now(6)
	`, incidentID, policyID, firstStepOrder, firstDelayMins)
	if err != nil {
		return fmt.Errorf("upsert incident escalation state for incident %d: %w", incidentID, err)
	}
	return nil
}

// disableIncidentEscalationTx deactivates escalation inside a transaction that
// has ALREADY locked the incidents row FOR UPDATE ([W2-P0-5] lock order).
func disableIncidentEscalationTx(ctx context.Context, tx *sql.Tx, incidentID uint64) error {
	if incidentID == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		update incident_escalation_state
		set active = 0, next_escalation_at = null, updated_at = now(6)
		where incident_id = ?
	`, incidentID); err != nil {
		return fmt.Errorf("disable incident escalation state %d: %w", incidentID, err)
	}
	return nil
}

// resetIncidentEscalationTx resets escalation upon incident reopen inside a tx
// that has ALREADY locked incidents FOR UPDATE ([W2-P0-5] lock order).
func resetIncidentEscalationTx(ctx context.Context, tx *sql.Tx, incidentID uint64, owningTeamID *uint64) error {
	var existingPolicyID uint64
	var policyActive int
	err := tx.QueryRowContext(ctx, `
		select s.policy_id, p.active
		from incident_escalation_state s
		join escalation_policies p on p.id = s.policy_id
		where s.incident_id = ?
		for update of s
	`, incidentID).Scan(&existingPolicyID, &policyActive)
	if err == nil && policyActive != 0 {
		return attachPolicyToIncidentTx(ctx, tx, incidentID, existingPolicyID)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return attachDefaultEscalationPolicyTx(ctx, tx, incidentID, owningTeamID)
}

func lockScopedEscalationPolicyTx(ctx context.Context, tx *sql.Tx, id uint64) (uint64, string, error) {
	query := `select p.team_id, p.name from escalation_policies p where p.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "p.team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update"
	var teamID uint64
	var name string
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&teamID, &name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", service.ErrEscalationPolicyNotFound
		}
		return 0, "", err
	}
	return teamID, name, nil
}

func validateEscalationFallbackWebhookTx(ctx context.Context, tx *sql.Tx, teamID uint64, webhookID *uint64) error {
	if webhookID == nil || *webhookID == 0 {
		return nil
	}
	var whTeamID sql.Null[uint64]
	if err := tx.QueryRowContext(ctx, `select team_id from governance_webhooks where id = ?`, *webhookID).Scan(&whTeamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrWebhookNotFound
		}
		return err
	}
	if whTeamID.Valid && whTeamID.V != teamID {
		return fmt.Errorf("%w: fallbackWebhookId must belong to team %d or be global", service.ErrValidationFailed, teamID)
	}
	return nil
}

func validateEscalationStepTargetsTx(ctx context.Context, tx *sql.Tx, teamID uint64, steps []model.EscalationStepInput) error {
	for _, st := range steps {
		switch st.TargetType {
		case model.EscalationTargetOncallSchedule:
			var schedTeamID uint64
			if err := tx.QueryRowContext(ctx, `select team_id from oncall_schedules where id = ?`, *st.TargetID).Scan(&schedTeamID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return service.ErrOncallScheduleNotFound
				}
				return err
			}
			if schedTeamID != teamID {
				return fmt.Errorf("%w: on-call schedule %d does not belong to team %d", service.ErrValidationFailed, *st.TargetID, teamID)
			}
		case model.EscalationTargetUser:
			if err := ensureActiveTeamMembersTx(ctx, tx, teamID, []uint64{*st.TargetID}); err != nil {
				return err
			}
		case model.EscalationTargetTeamWebhook:
			if st.TargetID != nil && *st.TargetID > 0 {
				if err := validateEscalationFallbackWebhookTx(ctx, tx, teamID, st.TargetID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func loadEscalationStepsBatch(ctx context.Context, q sqlQuerier, policyIDs []uint64) (map[uint64][]model.EscalationStep, error) {
	out := make(map[uint64][]model.EscalationStep, len(policyIDs))
	if len(policyIDs) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `
		select s.id, s.policy_id, s.step_order, s.delay_minutes, s.target_type, s.target_id,
		       case s.target_type
		           when 'user' then coalesce(nullif(u.display_name, ''), u.email)
		           when 'oncall_schedule' then os.name
		           when 'team_webhook' then w.name
		           else null
		       end as target_display_name
		from escalation_steps s
		left join users u on s.target_type = 'user' and u.id = s.target_id
		left join oncall_schedules os on s.target_type = 'oncall_schedule' and os.id = s.target_id
		left join governance_webhooks w on s.target_type = 'team_webhook' and w.id = s.target_id
		where s.policy_id in (`+buildInClause(len(policyIDs))+`)
		order by s.policy_id asc, s.step_order asc, s.id asc
	`, uint64Args(policyIDs)...)
	if err != nil {
		return nil, fmt.Errorf("load escalation steps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st model.EscalationStep
		var targetID sql.Null[uint64]
		var targetDisplayName sql.NullString
		if err := rows.Scan(&st.ID, &st.PolicyID, &st.StepOrder, &st.DelayMinutes, &st.TargetType, &targetID, &targetDisplayName); err != nil {
			return nil, err
		}
		st.TargetID = nullUint64ToPtr(targetID)
		st.TargetDisplayName = nullStringToPtr(targetDisplayName)
		out[st.PolicyID] = append(out[st.PolicyID], st)
	}
	return out, rows.Err()
}

func loadPolicyWithStepsTx(ctx context.Context, tx *sql.Tx, policyID uint64) (model.EscalationPolicy, error) {
	policy, err := scanEscalationPolicy(tx.QueryRowContext(ctx, `
		select p.id, p.team_id, coalesce(t.slug, ''), coalesce(t.name, ''),
		       p.name, p.repeat_count, p.is_default, p.active, p.fallback_webhook_id, fw.name,
		       p.created_by, p.created_at, p.updated_at
		from escalation_policies p
		left join teams t on t.id = p.team_id
		left join governance_webhooks fw on fw.id = p.fallback_webhook_id
		where p.id = ?
	`, policyID))
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	stepsMap, err := loadEscalationStepsBatch(ctx, tx, []uint64{policyID})
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	if steps := stepsMap[policyID]; steps != nil {
		policy.Steps = steps
	}
	return policy, nil
}

func scanEscalationPolicy(s teamRowScanner) (model.EscalationPolicy, error) {
	var item model.EscalationPolicy
	var isDefInt, activeInt int
	var fallbackWH sql.Null[uint64]
	var fallbackWHName sql.NullString
	if err := s.Scan(
		&item.ID, &item.TeamID, &item.TeamSlug, &item.TeamName,
		&item.Name, &item.RepeatCount, &isDefInt, &activeInt, &fallbackWH, &fallbackWHName,
		&item.CreatedBy, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return model.EscalationPolicy{}, err
	}
	item.IsDefault = isDefInt != 0
	item.Active = activeInt != 0
	item.FallbackWebhookID = nullUint64ToPtr(fallbackWH)
	item.FallbackWebhookName = nullStringToPtr(fallbackWHName)
	item.Steps = []model.EscalationStep{}
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}

func classifyEscalationConflict(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		return nil
	}
	if strings.Contains(me.Message, "uk_escalation_policies_team_name") {
		return service.ErrEscalationPolicyConflict
	}
	return service.ErrConflict
}

var _ service.EscalationPolicyRepository = (*EscalationRepository)(nil)
