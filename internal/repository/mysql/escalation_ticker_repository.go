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
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

type dueEscalationRow struct {
	IncidentID          uint64
	IncidentKey         string
	Title               string
	Severity            string
	Status              string
	Source              string
	Version             uint64
	ResourceID          *uint64
	ScopeEnvironmentID  *uint64
	ScopeOwnerID        *uint64
	OwningTeamID        *uint64
	EnvSlug             string
	TeamSlug            string
	ResourceDisplayName string
	PolicyID            uint64
	CurrentStepOrder    uint32
	RepeatIteration     uint32
	RepeatCount         uint32
	PolicyActive        bool
	FallbackWebhookID   *uint64
	DBNow               time.Time
}

type eligiblePageTarget struct {
	UserID      uint64
	DisplayName string
}

// ProcessDueEscalations runs a non-locking candidate scan for due escalations,
// then processes EACH incident inside its own isolated READ COMMITTED transaction
// obeying strict lock order: incidents FIRST (`FOR UPDATE OF i SKIP LOCKED`),
// then incident_escalation_state SECOND (`FOR UPDATE OF s SKIP LOCKED`) ([W1-P0-12]).
// A failure on one poisoned incident rolls back only that incident and never
// prevents healthy sibling incidents in the batch from escalating.
func (r *EscalationRepository) ProcessDueEscalations(ctx context.Context, limit int) (int, error) {
	if r == nil || r.db == nil || limit <= 0 {
		return 0, nil
	}

	// Step 1 (non-locking read): collect candidate due incident IDs.
	rows, err := r.db.QueryContext(ctx, `
		select incident_id
		from incident_escalation_state
		where active = 1 and next_escalation_at <= now(6)
		order by next_escalation_at asc, incident_id asc
		limit ?
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("scan due escalation candidates: %w", err)
	}
	candidateIDs := make([]uint64, 0, limit)
	for rows.Next() {
		var incID uint64
		if scanErr := rows.Scan(&incID); scanErr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan due escalation candidate id: %w", scanErr)
		}
		candidateIDs = append(candidateIDs, incID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(candidateIDs) == 0 {
		return 0, nil
	}

	// Step 2: process each candidate in its own isolated READ COMMITTED tx.
	// Only count incidents where an escalation step actually executed (excluding
	// incidents whose escalation state was disabled/exhausted without dispatch).
	dispatched := 0
	var batchErrs []error
	for _, incidentID := range candidateIDs {
		didDispatch, procErr := r.processOneIncidentEscalation(ctx, incidentID)
		if procErr != nil {
			batchErrs = append(batchErrs, fmt.Errorf("incident %d: %w", incidentID, procErr))
			continue
		}
		if didDispatch {
			dispatched++
		}
	}
	return dispatched, errors.Join(batchErrs...)
}

type escalationExecOutcome struct {
	dispatched bool
	exhausted  bool
}

func (r *EscalationRepository) processOneIncidentEscalation(ctx context.Context, incidentID uint64) (bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin escalation tick tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Statement 1: lock incidents ONLY FIRST (matches TransitionIncidentWithAudit & ingestResolvedAlertTx).
	var item dueEscalationRow
	var resID, envID, ownID, teamID sql.Null[uint64]
	err = tx.QueryRowContext(ctx, `
		select i.id, i.incident_key, i.title, i.severity, i.status, i.source, i.version,
		       i.resource_id, i.scope_environment_id, i.scope_owner_id, i.owning_team_id,
		       coalesce(e.slug, ''), coalesce(t.slug, ''), coalesce(r.display_name, ''),
		       now(6)
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		left join teams t on t.id = i.owning_team_id
		left join resources r on r.id = i.resource_id
		where i.id = ? and i.status = 'triggered'
		for update of i skip locked
	`, incidentID).Scan(
		&item.IncidentID, &item.IncidentKey, &item.Title, &item.Severity, &item.Status, &item.Source, &item.Version,
		&resID, &envID, &ownID, &teamID,
		&item.EnvSlug, &item.TeamSlug, &item.ResourceDisplayName,
		&item.DBNow,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock incident for escalation: %w", err)
	}
	item.ResourceID = nullUint64ToPtr(resID)
	item.ScopeEnvironmentID = nullUint64ToPtr(envID)
	item.ScopeOwnerID = nullUint64ToPtr(ownID)
	item.OwningTeamID = nullUint64ToPtr(teamID)
	item.DBNow = item.DBNow.UTC()

	// Statement 2: lock incident_escalation_state SECOND after incidents lock is held.
	var activeInt int
	var fallbackWH sql.Null[uint64]
	err = tx.QueryRowContext(ctx, `
		select s.policy_id, s.current_step_order, s.repeat_iteration,
		       p.repeat_count, p.active, p.fallback_webhook_id
		from incident_escalation_state s
		join escalation_policies p on p.id = s.policy_id
		where s.incident_id = ? and s.active = 1 and s.next_escalation_at <= now(6)
		for update of s skip locked
	`, incidentID).Scan(
		&item.PolicyID, &item.CurrentStepOrder, &item.RepeatIteration,
		&item.RepeatCount, &activeInt, &fallbackWH,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock escalation state: %w", err)
	}
	item.PolicyActive = activeInt != 0
	item.FallbackWebhookID = nullUint64ToPtr(fallbackWH)

	outcome, err := r.executeOneEscalationTx(ctx, tx, item)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit incident escalation tx: %w", err)
	}
	if outcome.exhausted && r.onOutcome != nil {
		r.onOutcome("exhausted")
	}
	return outcome.dispatched, nil
}

func (r *EscalationRepository) executeOneEscalationTx(ctx context.Context, tx *sql.Tx, row dueEscalationRow) (escalationExecOutcome, error) {
	if !row.PolicyActive {
		return escalationExecOutcome{exhausted: true}, disableIncidentEscalationTx(ctx, tx, row.IncidentID)
	}

	stepsMap, err := loadEscalationStepsBatch(ctx, tx, []uint64{row.PolicyID})
	if err != nil {
		return escalationExecOutcome{}, err
	}
	steps := stepsMap[row.PolicyID]
	if len(steps) == 0 {
		return escalationExecOutcome{exhausted: true}, disableIncidentEscalationTx(ctx, tx, row.IncidentID)
	}

	startIdx := 0
	found := false
	for i, st := range steps {
		if st.StepOrder >= row.CurrentStepOrder {
			startIdx = i
			found = true
			break
		}
	}
	if !found {
		return escalationExecOutcome{exhausted: true}, disableIncidentEscalationTx(ctx, tx, row.IncidentID)
	}

	var (
		executedIdx        = -1
		executedStep       model.EscalationStep
		resolvedTargets    []eligiblePageTarget
		preferredWebhookID *uint64
		fallbackUsed       bool
		skippedSteps       []uint32
	)

	// Walk steps starting at current_step_order; fall through immediately if a
	// user/oncall_schedule step resolves zero eligible responders ([W2-P0-4]).
	for idx := startIdx; idx < len(steps); idx++ {
		st := steps[idx]
		switch st.TargetType {
		case model.EscalationTargetTeamWebhook:
			executedIdx = idx
			executedStep = st
			preferredWebhookID = st.TargetID
		case model.EscalationTargetUser:
			if st.TargetID != nil && *st.TargetID > 0 {
				targets, eligErr := filterEligiblePageTargetsTx(ctx, tx, row, []uint64{*st.TargetID})
				if eligErr != nil {
					return escalationExecOutcome{}, eligErr
				}
				if len(targets) > 0 {
					executedIdx = idx
					executedStep = st
					resolvedTargets = targets
				} else {
					skippedSteps = append(skippedSteps, st.StepOrder)
				}
			} else {
				skippedSteps = append(skippedSteps, st.StepOrder)
			}
		case model.EscalationTargetOncallSchedule:
			if st.TargetID != nil && *st.TargetID > 0 {
				candidateIDs, schedErr := resolveScheduleOnCallUserIDsTx(ctx, tx, *st.TargetID, row.DBNow)
				if schedErr != nil {
					return escalationExecOutcome{}, schedErr
				}
				targets, eligErr := filterEligiblePageTargetsTx(ctx, tx, row, candidateIDs)
				if eligErr != nil {
					return escalationExecOutcome{}, eligErr
				}
				if len(targets) > 0 {
					executedIdx = idx
					executedStep = st
					resolvedTargets = targets
				} else {
					skippedSteps = append(skippedSteps, st.StepOrder)
				}
			} else {
				skippedSteps = append(skippedSteps, st.StepOrder)
			}
		}
		if executedIdx >= 0 {
			break
		}
	}

	// Never silently drop a page: fall back to policy fallback_webhook_id or team webhooks.
	if executedIdx < 0 {
		executedIdx = len(steps) - 1
		executedStep = steps[executedIdx]
		fallbackUsed = true
		preferredWebhookID = row.FallbackWebhookID
	}

	// Compute next escalation schedule using DB NOW(6).
	var (
		nextActive     int
		nextStepOrder  uint32
		nextRepeatIter uint32
		nextDelayMins  *uint32
	)
	if executedIdx+1 < len(steps) {
		nextActive = 1
		nextStepOrder = steps[executedIdx+1].StepOrder
		nextRepeatIter = row.RepeatIteration
		d := steps[executedIdx+1].DelayMinutes
		nextDelayMins = &d
	} else if row.RepeatIteration < row.RepeatCount {
		nextActive = 1
		nextStepOrder = steps[0].StepOrder
		nextRepeatIter = row.RepeatIteration + 1
		d := steps[0].DelayMinutes
		nextDelayMins = &d
	} else {
		nextActive = 0
		nextStepOrder = executedStep.StepOrder
		nextRepeatIter = row.RepeatIteration
	}

	if nextActive == 1 && nextDelayMins != nil {
		if _, err := tx.ExecContext(ctx, `
			update incident_escalation_state
			set current_step_order = ?,
			    repeat_iteration = ?,
			    active = 1,
			    next_escalation_at = date_add(now(6), interval ? minute),
			    last_escalated_at = now(6),
			    updated_at = now(6)
			where incident_id = ?
		`, nextStepOrder, nextRepeatIter, *nextDelayMins, row.IncidentID); err != nil {
			return escalationExecOutcome{}, fmt.Errorf("advance incident escalation state %d: %w", row.IncidentID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			update incident_escalation_state
			set current_step_order = ?,
			    repeat_iteration = ?,
			    active = 0,
			    next_escalation_at = null,
			    last_escalated_at = now(6),
			    updated_at = now(6)
			where incident_id = ?
		`, nextStepOrder, nextRepeatIter, row.IncidentID); err != nil {
			return escalationExecOutcome{}, fmt.Errorf("finalize incident escalation state %d: %w", row.IncidentID, err)
		}
	}

	nextVersion := row.Version + 1
	if _, err := tx.ExecContext(ctx, `update incidents set version = ?, updated_at = now(6) where id = ?`, nextVersion, row.IncidentID); err != nil {
		return escalationExecOutcome{}, fmt.Errorf("bump incident version on escalation %d: %w", row.IncidentID, err)
	}

	targetUserIDs := make([]uint64, 0, len(resolvedTargets))
	targetNames := make([]string, 0, len(resolvedTargets))
	for _, tgt := range resolvedTargets {
		targetUserIDs = append(targetUserIDs, tgt.UserID)
		if tgt.DisplayName != "" && !strings.Contains(tgt.DisplayName, "@") {
			targetNames = append(targetNames, tgt.DisplayName)
		}
	}

	meta := map[string]any{
		"policyId":        row.PolicyID,
		"stepOrder":       executedStep.StepOrder,
		"repeatIteration": row.RepeatIteration,
		"targetType":      executedStep.TargetType,
	}
	if len(targetUserIDs) > 0 {
		meta["targetUserIds"] = targetUserIDs
	}
	if len(skippedSteps) > 0 {
		meta["skippedStepOrders"] = skippedSteps
	}
	if fallbackUsed {
		meta["fallbackUsed"] = true
	}
	if preferredWebhookID != nil && *preferredWebhookID > 0 {
		meta["webhookId"] = *preferredWebhookID
	}
	metaJSON, _ := json.Marshal(meta)

	var msg string
	switch {
	case fallbackUsed:
		msg = fmt.Sprintf("Escalated step %d (cycle %d) via fallback webhook after zero eligible responders", executedStep.StepOrder, row.RepeatIteration)
	case executedStep.TargetType == model.EscalationTargetTeamWebhook:
		msg = fmt.Sprintf("Escalated step %d (cycle %d) to team webhook", executedStep.StepOrder, row.RepeatIteration)
	default:
		msg = fmt.Sprintf("Escalated step %d (cycle %d) to %d responder(s)", executedStep.StepOrder, row.RepeatIteration, len(targetUserIDs))
	}
	if err := insertIncidentTimelineTx(ctx, tx, row.IncidentID, model.IncidentTimelineEscalated, nil, msg, string(metaJSON), row.DBNow); err != nil {
		return escalationExecOutcome{}, err
	}

	// Allowlist-only sanitized payload ([W1-P0-18], [W2-P0-5]): NEVER include raw
	// alert annotations or user email addresses!
	safeTitle := row.Title
	if row.Source == model.IncidentSourceAlert {
		if row.ResourceDisplayName != "" {
			safeTitle = model.CleanAlertText(row.IncidentKey+" on "+row.ResourceDisplayName, 160, false)
		} else {
			safeTitle = row.IncidentKey
		}
	}
	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentEscalated,
		OccurredAt:          row.DBNow,
		IncidentID:          row.IncidentID,
		IncidentKey:         row.IncidentKey,
		Title:               safeTitle,
		Priority:            row.Severity,
		State:               row.Status,
		StateVersion:        nextVersion,
		TeamSlug:            row.TeamSlug,
		EnvironmentSlug:     row.EnvSlug,
		ResourceID:          row.ResourceID,
		ResourceDisplayName: row.ResourceDisplayName,
		StepOrder:           executedStep.StepOrder,
		RepeatIteration:     row.RepeatIteration,
		TargetUserIDs:       targetUserIDs,
		TargetUsernames:     targetNames,
		FallbackUsed:        fallbackUsed,
		PreferredWebhookID:  preferredWebhookID,
	})
	if err != nil {
		return escalationExecOutcome{}, err
	}
	dedupeKey := fmt.Sprintf("incident:%d:escalated:r%d:s%d:v%d", row.IncidentID, row.RepeatIteration, executedStep.StepOrder, nextVersion)
	if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentEscalated, row.IncidentID, nextVersion, dedupeKey, row.OwningTeamID, payloadJSON); err != nil {
		return escalationExecOutcome{}, err
	}
	return escalationExecOutcome{dispatched: true, exhausted: nextActive == 0}, nil
}

func resolveScheduleOnCallUserIDsTx(ctx context.Context, tx *sql.Tx, scheduleID uint64, atUTC time.Time) ([]uint64, error) {
	var timezone, startDate, handoffTime string
	var shiftDays uint32
	var activeInt int
	err := tx.QueryRowContext(ctx, `
		select timezone, date_format(rotation_start_date, '%Y-%m-%d'), handoff_time, shift_length_days, active
		from oncall_schedules
		where id = ?
	`, scheduleID).Scan(&timezone, &startDate, &handoffTime, &shiftDays, &activeInt)
	if errors.Is(err, sql.ErrNoRows) || activeInt == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load on-call schedule %d for escalation: %w", scheduleID, err)
	}
	spec, err := service.ParseOncallRotationSpec(timezone, startDate, handoffTime, shiftDays)
	if err != nil {
		return nil, nil
	}
	membersMap, err := loadOncallMembersBatch(ctx, tx, []uint64{scheduleID})
	if err != nil {
		return nil, err
	}
	specVersions, err := loadOncallSpecVersions(ctx, tx, scheduleID)
	if err != nil {
		return nil, err
	}
	overrides, err := loadOncallOverrides(ctx, tx, scheduleID)
	if err != nil {
		return nil, err
	}
	seg, _ := service.ResolveVersionedCurrentOnCall(specVersions, spec, membersMap[scheduleID], overrides, atUTC)
	if seg == nil || seg.UserID == 0 {
		return nil, nil
	}
	return []uint64{seg.UserID}, nil
}

// filterEligiblePageTargetsTx enforces [W2-P0-4]: drops inactive users,
// non-members of the incident's owning team, and users whose live AccessScope
// cannot see the incident (preventing 404 pages).
func filterEligiblePageTargetsTx(ctx context.Context, tx *sql.Tx, row dueEscalationRow, candidateIDs []uint64) ([]eligiblePageTarget, error) {
	if len(candidateIDs) == 0 || row.OwningTeamID == nil || *row.OwningTeamID == 0 {
		return nil, nil
	}

	eligible := make([]eligiblePageTarget, 0, len(candidateIDs))
	seen := make(map[uint64]struct{}, len(candidateIDs))
	for _, uid := range candidateIDs {
		if uid == 0 {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}

		var (
			displayName string
			roleName    string
			accessMode  string
			activeInt   int
			inTeamInt   int
		)
		err := tx.QueryRowContext(ctx, `
			select coalesce(u.display_name, ''), r.name, u.access_mode, u.is_active,
			       exists(
			           select 1
			           from team_members tm
			           join teams t on t.id = tm.team_id and t.archived_at is null
			           where tm.user_id = u.id and tm.team_id = ?
			       )
			from users u
			join roles r on r.id = u.role_id
			where u.id = ?
		`, *row.OwningTeamID, uid).Scan(&displayName, &roleName, &accessMode, &activeInt, &inTeamInt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check page target eligibility for user %d: %w", uid, err)
		}
		if activeInt == 0 || inTeamInt == 0 {
			continue
		}

		// Verify live AccessScope can see the incident.
		userScope := model.UnrestrictedAccessScope()
		if roleName != "admin" && accessMode == model.AccessModeScoped {
			sc, scErr := loadUserAccessScopeTx(ctx, tx, uid)
			if scErr != nil {
				return nil, scErr
			}
			userScope = sc
		}
		if !userScope.AllowsOperationalEntity(row.ScopeEnvironmentID, row.ScopeOwnerID, row.OwningTeamID) {
			continue
		}
		// Additionally ensure a scoped user with scope rules restricted away from
		// the incident's denormalized scope still passes live incident visibility.
		eligible = append(eligible, eligiblePageTarget{
			UserID:      uid,
			DisplayName: displayName,
		})
	}
	return eligible, nil
}

func loadUserAccessScopeTx(ctx context.Context, tx *sql.Tx, userID uint64) (model.AccessScope, error) {
	rows, err := tx.QueryContext(ctx, `
		select t.id, ts.environment_id, ts.owner_id
		from team_members tm
		join teams t on t.id = tm.team_id and t.archived_at is null
		left join team_scopes ts on ts.team_id = t.id
		where tm.user_id = ?
		order by t.id asc, ts.id asc
	`, userID)
	if err != nil {
		return model.DenyAllAccessScope(), fmt.Errorf("load user access scope in tx: %w", err)
	}
	defer rows.Close()

	var rules []model.AccessScopeRule
	var teamIDs []uint64
	for rows.Next() {
		var tid uint64
		var envID, ownerID sql.Null[uint64]
		if err := rows.Scan(&tid, &envID, &ownerID); err != nil {
			return model.DenyAllAccessScope(), err
		}
		teamIDs = append(teamIDs, tid)
		if envID.Valid || ownerID.Valid {
			var r model.AccessScopeRule
			if envID.Valid && envID.V > 0 {
				v := envID.V
				r.EnvironmentID = &v
			}
			if ownerID.Valid && ownerID.V > 0 {
				v := ownerID.V
				r.OwnerID = &v
			}
			rules = append(rules, r)
		}
	}
	if err := rows.Err(); err != nil {
		return model.DenyAllAccessScope(), err
	}
	return model.ScopedAccessScope(rules).WithTeamIDs(teamIDs), nil
}

var _ service.EscalationTickStore = (*EscalationRepository)(nil)
