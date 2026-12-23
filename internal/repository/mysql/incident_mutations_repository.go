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

func (r *IncidentRepository) CreateManualIncidentWithAudit(ctx context.Context, actorUserID uint64, req model.CreateIncidentRequest, now time.Time) (model.Incident, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Incident{}, fmt.Errorf("begin create manual incident tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	scopeEnvID := req.EnvironmentID
	var scopeOwnerID *uint64
	teamID := req.OwningTeamID
	var envSlug, teamSlug, resDisplayName string

	if req.ResourceID != nil {
		resQuery := `select r.environment_id, r.owner_id, r.display_name from resources r where r.id = ? and r.archived_at is null`
		resArgs := []any{*req.ResourceID}
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			resQuery += " and (" + pred + ")"
			resArgs = append(resArgs, predArgs...)
		}
		var resEnvID, resOwnerID uint64
		if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&resEnvID, &resOwnerID, &resDisplayName); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Incident{}, service.ErrResourceNotFound
			}
			return model.Incident{}, err
		}
		if scopeEnvID != nil && *scopeEnvID != resEnvID {
			return model.Incident{}, fmt.Errorf("%w: environmentId does not match correlated resource environment", service.ErrValidationFailed)
		}
		scopeEnvID = &resEnvID
		scopeOwnerID = &resOwnerID
		if teamID == nil {
			var derivedTeamID uint64
			var derivedSlug string
			if err := tx.QueryRowContext(ctx, `select id, slug from teams where owner_id = ? and archived_at is null limit 1`, resOwnerID).Scan(&derivedTeamID, &derivedSlug); err == nil {
				teamID = &derivedTeamID
				teamSlug = derivedSlug
			}
		}
	}

	if teamID != nil {
		var teamOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, `select slug, owner_id from teams where id = ? and archived_at is null`, *teamID).Scan(&teamSlug, &teamOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Incident{}, service.ErrTeamNotFound
			}
			return model.Incident{}, err
		}
		if scopeOwnerID == nil && teamOwner.Valid {
			v := teamOwner.V
			scopeOwnerID = &v
		}
	}
	// [P1-8]: When a scoped user supplies an explicit environmentId (without a
	// correlated resource already verified under AccessScope), enforce that the
	// target environment is permitted by the caller's live AccessScope rules
	// BEFORE checking environment existence so out-of-scope IDs always return 404.
	if req.ResourceID == nil && scopeEnvID != nil {
		if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
			if !manualIncidentEnvAllowedByScope(scope, *scopeEnvID, scopeOwnerID) {
				return model.Incident{}, service.ErrIncidentNotFound
			}
		}
	}
	if scopeEnvID != nil {
		if err := tx.QueryRowContext(ctx, `select slug from environments where id = ?`, *scopeEnvID).Scan(&envSlug); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Incident{}, service.ErrEnvironmentNotFound
			}
			return model.Incident{}, err
		}
	}
	if req.AssigneeUserID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from users where id = ? and is_active = 1`, *req.AssigneeUserID)
		if err != nil {
			return model.Incident{}, err
		}
		if !ok {
			return model.Incident{}, service.ErrUserNotFound
		}
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	tmpKey := newTempIncidentKey()
	res, err := tx.ExecContext(ctx, `
		insert into incidents (
			incident_key, title, summary, severity, status, source,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id, assignee_user_id,
			triggered_at, created_by_user_id, version, created_at, updated_at
		) values (?, ?, ?, ?, 'triggered', 'manual', ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
	`, tmpKey, req.Title, req.Summary, req.Severity,
		nullableUint64Ptr(req.ResourceID), nullableUint64Ptr(scopeEnvID), nullableUint64Ptr(scopeOwnerID),
		nullableUint64Ptr(teamID), nullableUint64Ptr(req.AssigneeUserID),
		nowUTC, actorUserID, nowUTC, nowUTC)
	if err != nil {
		return model.Incident{}, fmt.Errorf("insert manual incident: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.Incident{}, err
	}
	incidentID := uint64(id64)
	incidentKey := formatIncidentKey(incidentID)
	if _, err := tx.ExecContext(ctx, `update incidents set incident_key = ? where id = ?`, incidentKey, incidentID); err != nil {
		return model.Incident{}, fmt.Errorf("assign manual incident key: %w", err)
	}
	if err := attachDefaultEscalationPolicyTx(ctx, tx, incidentID, teamID); err != nil {
		return model.Incident{}, err
	}

	actorPtr := &actorUserID
	if err := insertIncidentTimelineTx(ctx, tx, incidentID, model.IncidentTimelineTriggered, actorPtr, "Incident manually opened: "+req.Title, "", nowUTC); err != nil {
		return model.Incident{}, err
	}

	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          nowUTC,
		ActorUserID:         actorPtr,
		IncidentID:          incidentID,
		IncidentKey:         incidentKey,
		Title:               req.Title,
		Priority:            req.Severity,
		State:               model.IncidentStatusTriggered,
		StateVersion:        1,
		TeamSlug:            teamSlug,
		EnvironmentSlug:     envSlug,
		ResourceID:          req.ResourceID,
		ResourceDisplayName: resDisplayName,
	})
	if err != nil {
		return model.Incident{}, err
	}
	if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentTriggered, incidentID, 1, fmt.Sprintf("incident:%d:triggered:v1", incidentID), teamID, payloadJSON); err != nil {
		return model.Incident{}, err
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeAdd, After: incidentID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeAdd, After: incidentKey},
		{Field: "incident.severity", Operation: model.AuditChangeAdd, After: req.Severity},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, req.ResourceID, "incident.created", changes); err != nil {
		return model.Incident{}, err
	}

	created, err := loadIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.Incident{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Incident{}, fmt.Errorf("commit manual incident tx: %w", err)
	}
	return created, nil
}

func (r *IncidentRepository) TransitionIncidentWithAudit(ctx context.Context, actorUserID, incidentID uint64, targetStatus, note string, now time.Time) (model.Incident, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Incident{}, fmt.Errorf("begin transition incident tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.Incident{}, err
	}
	if err := service.ValidateIncidentTransition(locked.Status, targetStatus); err != nil {
		return model.Incident{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	nextVersion := locked.Version + 1

	var (
		updateSQL     string
		updateArgs    []any
		timelineEvent string
		outboxEvent   string
		auditEvent    string
		defaultMsg    string
	)
	switch targetStatus {
	case model.IncidentStatusAcknowledged:
		updateSQL = `
			update incidents
			set status = 'acknowledged',
			    acknowledged_at = coalesce(acknowledged_at, ?),
			    acknowledged_by_user_id = coalesce(acknowledged_by_user_id, ?),
			    assignee_user_id = coalesce(assignee_user_id, ?),
			    version = version + 1,
			    updated_at = ?
			where id = ?`
		updateArgs = []any{nowUTC, actorUserID, actorUserID, nowUTC, incidentID}
		timelineEvent = model.IncidentTimelineAcknowledged
		outboxEvent = model.WebhookEventIncidentAcknowledged
		auditEvent = "incident.acknowledged"
		defaultMsg = "Incident acknowledged"
	case model.IncidentStatusMitigated:
		updateSQL = `
			update incidents
			set status = 'mitigated',
			    mitigated_at = ?,
			    acknowledged_at = coalesce(acknowledged_at, ?),
			    acknowledged_by_user_id = coalesce(acknowledged_by_user_id, ?),
			    version = version + 1,
			    updated_at = ?
			where id = ?`
		updateArgs = []any{nowUTC, nowUTC, actorUserID, nowUTC, incidentID}
		timelineEvent = model.IncidentTimelineMitigated
		outboxEvent = model.WebhookEventIncidentMitigated
		auditEvent = "incident.mitigated"
		defaultMsg = "Incident mitigated"
	case model.IncidentStatusResolved:
		updateSQL = `
			update incidents
			set status = 'resolved',
			    resolved_at = ?,
			    resolved_by_user_id = ?,
			    version = version + 1,
			    updated_at = ?
			where id = ?`
		updateArgs = []any{nowUTC, actorUserID, nowUTC, incidentID}
		timelineEvent = model.IncidentTimelineResolved
		outboxEvent = model.WebhookEventIncidentResolved
		auditEvent = "incident.resolved"
		defaultMsg = "Incident resolved"
	case model.IncidentStatusTriggered:
		updateSQL = `
			update incidents
			set status = 'triggered',
			    mitigated_at = null,
			    resolved_at = null,
			    resolved_by_user_id = null,
			    version = version + 1,
			    updated_at = ?
			where id = ?`
		updateArgs = []any{nowUTC, incidentID}
		timelineEvent = model.IncidentTimelineReopened
		outboxEvent = model.WebhookEventIncidentTriggered
		auditEvent = "incident.reopened"
		defaultMsg = "Incident reopened"
	default:
		return model.Incident{}, service.ErrIncidentInvalidTransition
	}

	if _, err := tx.ExecContext(ctx, updateSQL, updateArgs...); err != nil {
		if targetStatus == model.IncidentStatusTriggered && isMySQLDuplicateKey(err) {
			return model.Incident{}, fmt.Errorf("%w: another open incident already exists for this group", service.ErrIncidentInvalidTransition)
		}
		return model.Incident{}, fmt.Errorf("transition incident %d: %w", incidentID, err)
	}

	// Strict lock order ([W2-P0-5]): lockScopedIncidentTx already locked incidents FIRST.
	if targetStatus == model.IncidentStatusTriggered {
		if err := resetIncidentEscalationTx(ctx, tx, incidentID, locked.OwningTeamID); err != nil {
			return model.Incident{}, err
		}
	} else {
		if err := disableIncidentEscalationTx(ctx, tx, incidentID); err != nil {
			return model.Incident{}, err
		}
	}

	msg := defaultMsg
	if note != "" {
		msg = model.CleanAlertText(defaultMsg+": "+note, model.MaxIncidentNoteRunes, true)
	}
	actorPtr := &actorUserID
	if err := insertIncidentTimelineTx(ctx, tx, incidentID, timelineEvent, actorPtr, msg, "", nowUTC); err != nil {
		return model.Incident{}, err
	}

	safeTitle := locked.Title
	if locked.Source == model.IncidentSourceAlert {
		// [P0-2] / [W1-P0-18]: Never send raw alert annotation text (stored in
		// incidents.title for alert-sourced incidents) to outbound webhooks.
		if locked.ResourceDisplayName != "" {
			safeTitle = model.CleanAlertText(locked.IncidentKey+" on "+locked.ResourceDisplayName, 160, false)
		} else {
			safeTitle = locked.IncidentKey
		}
	}
	payloadJSON, err := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
		EventType:           outboxEvent,
		OccurredAt:          nowUTC,
		ActorUserID:         actorPtr,
		IncidentID:          locked.ID,
		IncidentKey:         locked.IncidentKey,
		Title:               safeTitle,
		Priority:            locked.Severity,
		State:               targetStatus,
		StateVersion:        nextVersion,
		TeamSlug:            locked.TeamSlug,
		EnvironmentSlug:     locked.EnvSlug,
		ResourceID:          locked.ResourceID,
		ResourceDisplayName: locked.ResourceDisplayName,
	})
	if err != nil {
		return model.Incident{}, err
	}
	dedupeKey := fmt.Sprintf("incident:%d:%s:v%d", locked.ID, timelineEvent, nextVersion)
	if err := insertOutboxEventTx(ctx, tx, outboxEvent, locked.ID, nextVersion, dedupeKey, locked.OwningTeamID, payloadJSON); err != nil {
		return model.Incident{}, err
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeUpdate, After: locked.IncidentKey},
		{Field: "incident.status", Operation: model.AuditChangeUpdate, Before: locked.Status, After: targetStatus},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, locked.ResourceID, auditEvent, changes); err != nil {
		return model.Incident{}, err
	}

	updated, err := loadIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.Incident{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Incident{}, fmt.Errorf("commit transition incident tx: %w", err)
	}
	return updated, nil
}

func (r *IncidentRepository) AddIncidentNoteWithAudit(ctx context.Context, actorUserID, incidentID uint64, message string, now time.Time) (model.IncidentTimelineEvent, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.IncidentTimelineEvent{}, fmt.Errorf("begin add incident note tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.IncidentTimelineEvent{}, err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, created_at)
		values (?, 'note', ?, ?, ?)
	`, locked.ID, actorUserID, message, nowUTC)
	if err != nil {
		return model.IncidentTimelineEvent{}, fmt.Errorf("insert incident note: %w", err)
	}
	eventID64, err := res.LastInsertId()
	if err != nil {
		return model.IncidentTimelineEvent{}, err
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incident.timelineEventId", Operation: model.AuditChangeAdd, After: uint64(eventID64)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, locked.ResourceID, "incident.note_added", changes); err != nil {
		return model.IncidentTimelineEvent{}, err
	}

	ev, err := scanTimelineEvent(tx.QueryRowContext(ctx, `
		select te.id, te.incident_id, te.event_type, te.actor_user_id,
		       u.display_name, te.message, te.metadata_json, te.created_at
		from incident_timeline_events te
		left join users u on u.id = te.actor_user_id
		where te.id = ?
	`, eventID64))
	if err != nil {
		return model.IncidentTimelineEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.IncidentTimelineEvent{}, fmt.Errorf("commit add incident note tx: %w", err)
	}
	return ev, nil
}

func (r *IncidentRepository) UpdateIncidentPostmortemWithAudit(ctx context.Context, actorUserID, incidentID uint64, req model.IncidentPostmortemRequest, now time.Time) (model.Incident, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Incident{}, fmt.Errorf("begin update postmortem tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.Incident{}, err
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	setClauses := []string{"postmortem_updated_at = ?", "version = version + 1", "updated_at = ?"}
	args := []any{nowUTC, nowUTC}
	if req.Summary != nil {
		setClauses = append(setClauses, "postmortem_summary = ?")
		args = append(args, *req.Summary)
	}
	if req.RootCause != nil {
		setClauses = append(setClauses, "postmortem_root_cause = ?")
		args = append(args, *req.RootCause)
	}
	if req.ActionItems != nil {
		setClauses = append(setClauses, "postmortem_action_items = ?")
		args = append(args, *req.ActionItems)
	}
	args = append(args, locked.ID)

	if _, err := tx.ExecContext(ctx, `update incidents set `+strings.Join(setClauses, ", ")+` where id = ?`, args...); err != nil {
		return model.Incident{}, fmt.Errorf("update incident postmortem: %w", err)
	}

	actorPtr := &actorUserID
	if err := insertIncidentTimelineTx(ctx, tx, locked.ID, model.IncidentTimelinePostmortemUpdated, actorPtr, "Postmortem updated", "", nowUTC); err != nil {
		return model.Incident{}, err
	}
	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeUpdate, After: locked.IncidentKey},
		{Field: "incident.postmortemUpdated", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, locked.ResourceID, "incident.postmortem_updated", changes); err != nil {
		return model.Incident{}, err
	}

	updated, err := loadIncidentTx(ctx, tx, locked.ID)
	if err != nil {
		return model.Incident{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Incident{}, fmt.Errorf("commit update postmortem tx: %w", err)
	}
	return updated, nil
}

// LinkIncidentInvestigationWithAudit verifies the target incident is in scope,
// resolves the investigation run via GetVisibleInvestigationRun (enforcing
// visibility + resource AccessScope), requires visibility == 'shared' ([W1-P0-12]),
// and records the link in the generic incident_links table (§3 #3).
func (r *IncidentRepository) LinkIncidentInvestigationWithAudit(ctx context.Context, actorUserID, incidentID, runID uint64, now time.Time) (model.Incident, error) {
	if _, err := r.GetIncidentByID(ctx, incidentID); err != nil {
		return model.Incident{}, err
	}

	invRepo := NewInvestigationRunRepository(r.db)
	run, err := invRepo.GetVisibleInvestigationRun(ctx, actorUserID, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Incident{}, service.ErrResourceNotFound
		}
		return model.Incident{}, err
	}
	if run.Visibility != model.InvestigationVisibilityShared {
		return model.Incident{}, fmt.Errorf("%w: only shared investigation runs may be linked to an incident", service.ErrValidationFailed)
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Incident{}, fmt.Errorf("begin link investigation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := lockScopedIncidentTx(ctx, tx, incidentID)
	if err != nil {
		return model.Incident{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		insert ignore into incident_links (incident_id, link_type, target_id, target_version, created_by_user_id, created_at)
		values (?, ?, ?, null, ?, ?)
	`, locked.ID, model.IncidentLinkTypeInvestigation, run.ID, actorUserID, nowUTC); err != nil {
		return model.Incident{}, fmt.Errorf("insert incident investigation link: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `update incidents set version = version + 1, updated_at = ? where id = ?`, nowUTC, locked.ID); err != nil {
		return model.Incident{}, err
	}

	metaJSON, _ := json.Marshal(map[string]any{"investigationRunId": run.ID})
	actorPtr := &actorUserID
	if err := insertIncidentTimelineTx(ctx, tx, locked.ID, model.IncidentTimelineInvestigationLinked, actorPtr, fmt.Sprintf("Linked shared investigation run #%d", run.ID), string(metaJSON), nowUTC); err != nil {
		return model.Incident{}, err
	}
	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: locked.ID},
		{Field: "incident.linkedInvestigationRunId", Operation: model.AuditChangeAdd, After: run.ID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, locked.ResourceID, "incident.investigation_linked", changes); err != nil {
		return model.Incident{}, err
	}

	updated, err := loadIncidentTx(ctx, tx, locked.ID)
	if err != nil {
		return model.Incident{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Incident{}, fmt.Errorf("commit link investigation tx: %w", err)
	}
	return updated, nil
}

type lockedIncidentState struct {
	ID                  uint64
	IncidentKey         string
	Title               string
	Severity            string
	Status              string
	Source              string
	Version             uint64
	ResourceID          *uint64
	OwningTeamID        *uint64
	EnvSlug             string
	TeamSlug            string
	ResourceDisplayName string
}

func lockScopedIncidentTx(ctx context.Context, tx *sql.Tx, incidentID uint64) (lockedIncidentState, error) {
	query := `
		select i.id, i.incident_key, i.title, i.severity, i.status, i.source, i.version,
		       i.resource_id, i.owning_team_id,
		       coalesce(e.slug, ''), coalesce(t.slug, ''), coalesce(r.display_name, '')
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		left join teams t on t.id = i.owning_team_id
		left join resources r on r.id = i.resource_id
		where i.id = ?
	`
	args := []any{incidentID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update of i"

	var st lockedIncidentState
	var resID, teamID sql.Null[uint64]
	if err := tx.QueryRowContext(ctx, query, args...).Scan(
		&st.ID, &st.IncidentKey, &st.Title, &st.Severity, &st.Status, &st.Source, &st.Version,
		&resID, &teamID, &st.EnvSlug, &st.TeamSlug, &st.ResourceDisplayName,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lockedIncidentState{}, service.ErrIncidentNotFound
		}
		return lockedIncidentState{}, err
	}
	st.ResourceID = nullUint64ToPtr(resID)
	st.OwningTeamID = nullUint64ToPtr(teamID)
	return st, nil
}

func loadIncidentTx(ctx context.Context, tx *sql.Tx, incidentID uint64) (model.Incident, error) {
	return scanIncident(ctx, tx.QueryRowContext(ctx, `select `+incidentSelectColumns+incidentBaseFrom+` where i.id = ?`, incidentID))
}

func manualIncidentEnvAllowedByScope(scope model.AccessScope, envID uint64, ownerID *uint64) bool {
	if scope.Unrestricted {
		return true
	}
	if scope.DenyAll || len(scope.Rules) == 0 {
		return false
	}
	if ownerID != nil && *ownerID > 0 {
		return scope.Allows(envID, *ownerID)
	}
	// When the team has no owner_id, only an explicit environment-only scope rule
	// (owner_id IS NULL) permits setting environmentId. Owner-only rules require
	// a matching owner_id and must not accept arbitrary environments.
	for _, r := range scope.Rules {
		if r.EnvironmentID != nil && *r.EnvironmentID == envID && r.OwnerID == nil {
			return true
		}
	}
	return false
}
