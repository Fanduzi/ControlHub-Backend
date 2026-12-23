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
	"github.com/fan/controlhub/internal/service"
)

// IncidentRepository persists operational incidents, timeline events, postmortem
// updates, generic incident_links, and atomic ops_event_outbox writes while
// enforcing immutable denormalized AccessScope on every read and mutation (ADR-2).
type IncidentRepository struct {
	db *sql.DB
}

// NewIncidentRepository constructs a MySQL-backed IncidentRepository.
func NewIncidentRepository(db *sql.DB) *IncidentRepository {
	return &IncidentRepository{db: db}
}

const incidentSelectColumns = `
	i.id, i.incident_key, i.integration_id, i.title, i.summary, i.severity, i.status, i.source,
	i.rule_key, i.suppression_kind, i.suppressed_by_id,
	i.resource_id, i.scope_environment_id, i.scope_owner_id, i.owning_team_id, i.assignee_user_id,
	i.correlation_snapshot_version,
	i.postmortem_summary, i.postmortem_root_cause, i.postmortem_action_items, i.postmortem_updated_at,
	i.triggered_at, i.acknowledged_at, i.mitigated_at, i.resolved_at,
	i.created_by_user_id, i.acknowledged_by_user_id, i.resolved_by_user_id,
	i.version, i.created_at, i.updated_at,
	e.name, e.tier, t.slug, t.name,
	r.name, r.display_name, r.environment_id, r.owner_id,
	u_asg.display_name, u_asg.email,
	(select count(*) from alerts a where a.incident_id = i.id) as alert_count
`

// Notice: NO join to resources for scope filtering (ADR-2 / [W1-P0-9]).
// The optional LEFT JOIN to resources projects display names strictly when the
// resource is permitted by the caller's live AccessScope (see scanIncident).
const incidentBaseFrom = `
	from incidents i
	left join environments e on e.id = i.scope_environment_id
	left join teams t on t.id = i.owning_team_id
	left join resources r on r.id = i.resource_id
	left join users u_asg on u_asg.id = i.assignee_user_id
`

func (r *IncidentRepository) ListIncidents(ctx context.Context, q model.IncidentListQuery) ([]model.Incident, int, error) {
	var conds []string
	var args []any

	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if len(q.Statuses) > 0 {
		conds = append(conds, "i.status in ("+buildInClause(len(q.Statuses))+")")
		for _, v := range q.Statuses {
			args = append(args, v)
		}
	}
	if len(q.Severities) > 0 {
		conds = append(conds, "i.severity in ("+buildInClause(len(q.Severities))+")")
		for _, v := range q.Severities {
			args = append(args, v)
		}
	}
	if q.TeamID != nil {
		conds = append(conds, "i.owning_team_id = ?")
		args = append(args, *q.TeamID)
	}
	if q.EnvironmentID != nil {
		conds = append(conds, "i.scope_environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.ResourceID != nil {
		conds = append(conds, "i.resource_id = ?")
		args = append(args, *q.ResourceID)
	}
	if q.Query != "" {
		like := "%" + escapeSQLLike(q.Query) + "%"
		if isPureASCII(q.Query) {
			conds = append(conds, "(i.incident_key like ? escape '\\\\' or i.title like ? escape '\\\\' or i.summary like ? escape '\\\\')")
			args = append(args, like, like, like)
		} else {
			conds = append(conds, "(i.title like ? escape '\\\\' or i.summary like ? escape '\\\\')")
			args = append(args, like, like)
		}
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}

	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+incidentBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count incidents: %w", err)
	}
	if total == 0 {
		return []model.Incident{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+incidentSelectColumns+incidentBaseFrom+whereClause+`
		order by field(i.status, 'triggered', 'acknowledged', 'mitigated', 'resolved') asc,
		         field(i.severity, 'p1', 'p2', 'p3', 'p4') asc,
		         i.triggered_at desc, i.id desc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list incidents: %w", err)
	}
	defer rows.Close()

	items := make([]model.Incident, 0, min(q.PageSize, total))
	for rows.Next() {
		item, err := scanIncident(ctx, rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func (r *IncidentRepository) GetIncidentByID(ctx context.Context, id uint64) (*model.Incident, error) {
	query := `select ` + incidentSelectColumns + incidentBaseFrom + ` where i.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	item, err := scanIncident(ctx, r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrIncidentNotFound
		}
		return nil, err
	}
	return &item, nil
}

func (r *IncidentRepository) ListIncidentAlerts(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentAlert, error) {
	query := `
		select a.id, a.integration_id, a.fingerprint_sha256, a.rule_key, a.provider, a.status, a.severity,
		       a.title, a.summary, a.labels_json, a.generator_url, a.runbook_url,
		       a.resource_id, a.scope_environment_id, a.scope_owner_id, a.owning_team_id,
		       a.incident_id, a.suppression_kind, a.suppressed_by_id,
		       a.fired_count, a.first_seen_at, a.last_seen_at, a.resolved_at
		from alerts a
		where a.incident_id = ?
	`
	args := []any{incidentID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "a.scope_environment_id", "a.scope_owner_id", "a.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " order by a.last_seen_at desc, a.id desc limit ?"
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list incident alerts: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentAlert, 0)
	for rows.Next() {
		var a model.IncidentAlert
		var fpBytes, ruleBytes []byte
		var labelsRaw string
		var genURL, rbURL, suppKind sql.NullString
		var resID, scopeEnv, scopeOwner, teamID, incID, suppBy sql.Null[uint64]
		var resolvedAt sql.NullTime
		if err := rows.Scan(
			&a.ID, &a.IntegrationID, &fpBytes, &ruleBytes, &a.Provider, &a.Status, &a.Severity,
			&a.Title, &a.Summary, &labelsRaw, &genURL, &rbURL,
			&resID, &scopeEnv, &scopeOwner, &teamID, &incID, &suppKind, &suppBy,
			&a.FiredCount, &a.FirstSeenAt, &a.LastSeenAt, &resolvedAt,
		); err != nil {
			return nil, err
		}
		a.Fingerprint = hex.EncodeToString(fpBytes)
		if len(ruleBytes) > 0 {
			rk := string(ruleBytes)
			a.RuleKey = &rk
		}
		a.Labels = map[string]string{}
		if strings.TrimSpace(labelsRaw) != "" {
			_ = json.Unmarshal([]byte(labelsRaw), &a.Labels)
			if a.Labels == nil {
				a.Labels = map[string]string{}
			}
		}
		a.GeneratorURL = nullStringToPtr(genURL)
		a.RunbookURL = nullStringToPtr(rbURL)
		a.ResourceID = nullUint64ToPtr(resID)
		a.ScopeEnvironmentID = nullUint64ToPtr(scopeEnv)
		a.ScopeOwnerID = nullUint64ToPtr(scopeOwner)
		a.OwningTeamID = nullUint64ToPtr(teamID)
		a.IncidentID = nullUint64ToPtr(incID)
		a.SuppressionKind = nullStringToPtr(suppKind)
		a.SuppressedByID = nullUint64ToPtr(suppBy)
		a.FirstSeenAt = a.FirstSeenAt.UTC()
		a.LastSeenAt = a.LastSeenAt.UTC()
		a.ResolvedAt = nullTimeToPtr(resolvedAt)
		items = append(items, a)
	}
	return items, rows.Err()
}

func (r *IncidentRepository) ListIncidentTimeline(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentTimelineEvent, error) {
	rows, err := r.db.QueryContext(ctx, `
		select te.id, te.incident_id, te.event_type, te.actor_user_id,
		       u.display_name, te.message, te.metadata_json, te.created_at
		from incident_timeline_events te
		left join users u on u.id = te.actor_user_id
		where te.incident_id = ?
		order by te.id asc
		limit ?
	`, incidentID, limit)
	if err != nil {
		return nil, fmt.Errorf("list incident timeline: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentTimelineEvent, 0)
	for rows.Next() {
		item, err := scanTimelineEvent(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *IncidentRepository) ListIncidentLinks(ctx context.Context, incidentID uint64) ([]model.IncidentLink, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, link_type, target_id, target_version, created_by_user_id, created_at
		from incident_links
		where incident_id = ?
		order by id desc
		limit 100
	`, incidentID)
	if err != nil {
		return nil, fmt.Errorf("list incident links: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentLink, 0)
	for rows.Next() {
		var lk model.IncidentLink
		var ver sql.Null[uint32]
		if err := rows.Scan(&lk.ID, &lk.LinkType, &lk.TargetID, &ver, &lk.CreatedByUserID, &lk.CreatedAt); err != nil {
			return nil, err
		}
		if ver.Valid {
			v := ver.V
			lk.TargetVersion = &v
		}
		lk.CreatedAt = lk.CreatedAt.UTC()
		items = append(items, lk)
	}
	return items, rows.Err()
}

// GetIncidentResourceSummary loads non-secret CMDB resource context ONLY if the
// viewer's live AccessScope allows that resource ([W1-P0-11]).
func (r *IncidentRepository) GetIncidentResourceSummary(ctx context.Context, resourceID uint64) (*model.IncidentResourceSummary, error) {
	query := `
		select r.id, r.name, r.display_name, r.resource_type, r.resource_subtype,
		       r.environment_id, e.name, e.tier, coalesce(r.owner_id, 0), coalesce(o.name, ''),
		       coalesce(r.health_status, 'unknown'), r.lifecycle_status
		from resources r
		join environments e on e.id = r.environment_id
		left join owners o on o.id = r.owner_id
		where r.id = ? and r.archived_at is null
	`
	args := []any{resourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	var out model.IncidentResourceSummary
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(
		&out.ID, &out.Name, &out.DisplayName, &out.ResourceType, &out.ResourceSubtype,
		&out.EnvironmentID, &out.EnvironmentName, &out.EnvironmentTier,
		&out.OwnerID, &out.OwnerName, &out.HealthStatus, &out.LifecycleStatus,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

func (r *IncidentRepository) GetIncidentTeamSummary(ctx context.Context, teamID uint64) (*model.TeamSummary, error) {
	var out model.TeamSummary
	var ownerID sql.Null[uint64]
	if err := r.db.QueryRowContext(ctx, `
		select id, slug, name, description, owner_id, version
		from teams
		where id = ?
	`, teamID).Scan(&out.ID, &out.Slug, &out.Name, &out.Description, &ownerID, &out.Version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	out.OwnerID = nullUint64ToPtr(ownerID)
	return &out, nil
}

// GetVisibleSharedInvestigation resolves one investigation run through the
// viewer-visible query (`owner_user_id = caller OR visibility = 'shared'`) +
// live resource AccessScope ([W1-P0-12]).
func (r *IncidentRepository) GetVisibleSharedInvestigation(ctx context.Context, callerUserID, runID uint64) (*model.IncidentInvestigationSummary, bool, error) {
	invRepo := NewInvestigationRunRepository(r.db)
	run, err := invRepo.GetVisibleInvestigationRun(ctx, callerUserID, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if run.Visibility != model.InvestigationVisibilityShared {
		return nil, true, nil
	}
	ts := run.CapturedAt.UTC()
	return &model.IncidentInvestigationSummary{
		ID:            run.ID,
		Restricted:    false,
		ServiceID:     run.ServiceID,
		EnvironmentID: run.EnvironmentID,
		Visibility:    run.Visibility,
		AuthorLabel:   run.AuthorLabel,
		Conclusion:    run.Conclusion,
		CapturedAt:    &ts,
	}, true, nil
}

func scanIncident(ctx context.Context, s alertRowScanner) (model.Incident, error) {
	var item model.Incident
	var (
		integrationID, suppByID, resID, scopeEnvID, scopeOwnerID, teamID, assigneeID sql.Null[uint64]
		createdBy, ackBy, resolvedBy                                                 sql.Null[uint64]
		ruleBytes                                                                    []byte
		suppKind, pmSummary, pmRoot, pmAction                                        sql.NullString
		pmUpdated, ackAt, mitAt, resAt                                               sql.NullTime
		envName, envTier, tSlug, tName                                               sql.NullString
		resName, resDisplayName                                                      sql.NullString
		resEnvID, resOwnerID                                                         sql.Null[uint64]
		assigneeName, assigneeEmail                                                  sql.NullString
	)
	if err := s.Scan(
		&item.ID, &item.IncidentKey, &integrationID, &item.Title, &item.Summary, &item.Severity, &item.Status, &item.Source,
		&ruleBytes, &suppKind, &suppByID,
		&resID, &scopeEnvID, &scopeOwnerID, &teamID, &assigneeID,
		&item.CorrelationSnapshotVersion,
		&pmSummary, &pmRoot, &pmAction, &pmUpdated,
		&item.TriggeredAt, &ackAt, &mitAt, &resAt,
		&createdBy, &ackBy, &resolvedBy,
		&item.Version, &item.CreatedAt, &item.UpdatedAt,
		&envName, &envTier, &tSlug, &tName,
		&resName, &resDisplayName, &resEnvID, &resOwnerID,
		&assigneeName, &assigneeEmail,
		&item.AlertCount,
	); err != nil {
		return model.Incident{}, err
	}
	item.IntegrationID = nullUint64ToPtr(integrationID)
	if len(ruleBytes) > 0 {
		rk := string(ruleBytes)
		item.RuleKey = &rk
	}
	item.SuppressionKind = nullStringToPtr(suppKind)
	item.SuppressedByID = nullUint64ToPtr(suppByID)
	item.ResourceID = nullUint64ToPtr(resID)
	item.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
	item.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
	item.OwningTeamID = nullUint64ToPtr(teamID)
	item.AssigneeUserID = nullUint64ToPtr(assigneeID)
	item.CreatedByUserID = nullUint64ToPtr(createdBy)
	item.AcknowledgedByUserID = nullUint64ToPtr(ackBy)
	item.ResolvedByUserID = nullUint64ToPtr(resolvedBy)
	item.PostmortemSummary = nullStringToPtr(pmSummary)
	item.PostmortemRootCause = nullStringToPtr(pmRoot)
	item.PostmortemActionItems = nullStringToPtr(pmAction)
	item.PostmortemUpdatedAt = nullTimeToPtr(pmUpdated)
	item.AcknowledgedAt = nullTimeToPtr(ackAt)
	item.MitigatedAt = nullTimeToPtr(mitAt)
	item.ResolvedAt = nullTimeToPtr(resAt)
	item.EnvironmentName = nullStringToPtr(envName)
	item.EnvironmentTier = nullStringToPtr(envTier)
	item.OwningTeamSlug = nullStringToPtr(tSlug)
	item.OwningTeamName = nullStringToPtr(tName)
	if liveResourceNameVisible(ctx, resEnvID, resOwnerID) {
		item.ResourceName = nullStringToPtr(resName)
		item.ResourceDisplayName = nullStringToPtr(resDisplayName)
	}
	item.AssigneeDisplayName = nullStringToPtr(assigneeName)
	item.AssigneeEmail = nullStringToPtr(assigneeEmail)
	item.TriggeredAt = item.TriggeredAt.UTC()
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}

// liveResourceNameVisible reports whether the caller's live AccessScope allows
// projecting current resource names joined from the resources table.
func liveResourceNameVisible(ctx context.Context, resEnvID, resOwnerID sql.Null[uint64]) bool {
	scope, hasScope := model.AccessScopeFromContext(ctx)
	if !hasScope || !scope.IsRestricted() {
		return true
	}
	if !resEnvID.Valid {
		return false
	}
	var ownerVal uint64
	if resOwnerID.Valid {
		ownerVal = resOwnerID.V
	}
	return scope.Allows(resEnvID.V, ownerVal)
}

func scanTimelineEvent(s alertRowScanner) (model.IncidentTimelineEvent, error) {
	var ev model.IncidentTimelineEvent
	var actorID sql.Null[uint64]
	var actorName, metaRaw sql.NullString
	if err := s.Scan(&ev.ID, &ev.IncidentID, &ev.EventType, &actorID, &actorName, &ev.Message, &metaRaw, &ev.CreatedAt); err != nil {
		return model.IncidentTimelineEvent{}, err
	}
	ev.ActorUserID = nullUint64ToPtr(actorID)
	if actorName.Valid && strings.TrimSpace(actorName.String) != "" {
		v := strings.TrimSpace(actorName.String)
		ev.ActorLabel = &v
	}
	if metaRaw.Valid && strings.TrimSpace(metaRaw.String) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(metaRaw.String), &m) == nil && len(m) > 0 {
			ev.Metadata = m
		}
	}
	ev.CreatedAt = ev.CreatedAt.UTC()
	return ev, nil
}

func nullUint64ToPtr(n sql.Null[uint64]) *uint64 {
	if !n.Valid {
		return nil
	}
	v := n.V
	return &v
}

func nullStringToPtr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

func nullTimeToPtr(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	ts := n.Time.UTC()
	return &ts
}

func escapeSQLLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

var _ service.IncidentRepository = (*IncidentRepository)(nil)
