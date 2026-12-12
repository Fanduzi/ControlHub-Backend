package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type publishedComponentMeta struct {
	componentID       uint64
	resourceID        uint64
	displayName       string
	componentGroup    string
	description       string
	displayOrder      int
	manualHealth      *model.HealthStatus
	resourceCreatedAt time.Time
	status            string
	slo30d            *model.StatusOverviewSLOSummary
}

// GetStatusOverview builds the strictly redacted company-wide status page
// projection for ALL active authenticated users (ADR-8 / W2-P0-3 & W2-P0-4).
//
// Redaction guarantee: this query path NEVER reads or projects unpublished
// components, raw incidents.title, incidents.summary, postmortem_*,
// incident_postmortem_drafts, alerts, incident_timeline_events, user emails,
// author user IDs, hostnames/IPs/ports/FQDNs, repository_url, change_freeze
// windows, or governance_windows.reason.
func (r *StatusPageRepository) GetStatusOverview(ctx context.Context) (model.StatusOverviewResponse, error) {
	// Execute all status overview reads inside a single read-only REPEATABLE READ
	// snapshot so components, health, SLOs, active/recent incidents, and
	// maintenance windows never tear across concurrent mutations (pi P2).
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return model.StatusOverviewResponse{}, fmt.Errorf("begin status overview read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	return r.getStatusOverviewTx(ctx, tx)
}

func (r *StatusPageRepository) getStatusOverviewTx(ctx context.Context, q sqlQuerier) (model.StatusOverviewResponse, error) {
	nowUTC, err := queryDBUTCNowTx(ctx, q)
	if err != nil {
		return model.StatusOverviewResponse{}, err
	}

	// 1. Load ONLY published status_page_components joined to active service CIs.
	comps, err := r.loadPublishedStatusComponents(ctx, q, nowUTC)
	if err != nil {
		return model.StatusOverviewResponse{}, err
	}

	compByResID := make(map[uint64]*publishedComponentMeta, len(comps))
	resIDs := make([]uint64, 0, len(comps))
	for i := range comps {
		c := &comps[i]
		compByResID[c.resourceID] = c
		resIDs = append(resIDs, c.resourceID)
	}

	// 2. Derive baseline health status from latest resource_health_observations.
	if len(resIDs) > 0 {
		obsByResID, err := r.loadStatusComponentHealthObservations(ctx, q, resIDs)
		if err != nil {
			return model.StatusOverviewResponse{}, err
		}
		for i := range comps {
			c := &comps[i]
			resolvedHealth, _, _, _ := model.ResolveHealth(nowUTC, model.DefaultHealthFreshnessThreshold, c.manualHealth, obsByResID[c.resourceID])
			c.status = model.StatusFromHealthObservation(resolvedHealth)
		}

		// 3. Evaluate optional 30d availability SLO summaries (honest nullable actualPercent).
		sloByResID, err := r.loadStatusComponentSLO30d(ctx, q, resIDs, compByResID, nowUTC)
		if err != nil {
			return model.StatusOverviewResponse{}, err
		}
		for i := range comps {
			c := &comps[i]
			c.slo30d = sloByResID[c.resourceID]
		}
	}

	// 4. Load active and recent (7d) curated stakeholder incidents (published updates ONLY).
	activeIncidents, recentIncidents, err := r.loadStatusOverviewIncidents(ctx, q, compByResID, nowUTC)
	if err != nil {
		return model.StatusOverviewResponse{}, err
	}

	// Propagate active curated incident impacts onto affected published components.
	compByID := make(map[uint64]*publishedComponentMeta, len(comps))
	for i := range comps {
		compByID[comps[i].componentID] = &comps[i]
	}
	overallStatus := model.StatusPageStatusOperational
	for _, inc := range activeIncidents {
		incState := model.StatusFromImpactLevel(inc.CurrentImpact)
		overallStatus = model.WorstStatusPageStatus(overallStatus, incState)
		for _, cid := range inc.AffectedComponentIDs {
			if c := compByID[cid]; c != nil {
				c.status = model.WorstStatusPageStatus(c.status, incState)
			}
		}
	}

	// 5. Load active & upcoming (14d) maintenance_window rows (NEVER change_freeze, reason stripped).
	maintWindows, err := r.loadStatusOverviewMaintenanceWindows(ctx, q, resIDs, compByResID, nowUTC)
	if err != nil {
		return model.StatusOverviewResponse{}, err
	}
	for _, mw := range maintWindows {
		if mw.Status != model.StatusMaintenanceInProgress {
			continue
		}
		overallStatus = model.WorstStatusPageStatus(overallStatus, model.StatusPageStatusMaintenance)
		for _, cid := range mw.AffectedComponentIDs {
			if c := compByID[cid]; c != nil {
				c.status = model.WorstStatusPageStatus(c.status, model.StatusPageStatusMaintenance)
			}
		}
	}

	// 6. Group published components preserving display_order ASC, id ASC order.
	groupIndex := make(map[string]int)
	groups := make([]model.StatusOverviewComponentGroup, 0)
	for _, c := range comps {
		overallStatus = model.WorstStatusPageStatus(overallStatus, c.status)
		idx, exists := groupIndex[c.componentGroup]
		if !exists {
			idx = len(groups)
			groupIndex[c.componentGroup] = idx
			groups = append(groups, model.StatusOverviewComponentGroup{
				Name:       c.componentGroup,
				Status:     model.StatusPageStatusOperational,
				Components: make([]model.StatusOverviewComponent, 0),
			})
		}
		groups[idx].Status = model.WorstStatusPageStatus(groups[idx].Status, c.status)
		groups[idx].Components = append(groups[idx].Components, model.StatusOverviewComponent{
			ID:             c.componentID,
			DisplayName:    c.displayName,
			ComponentGroup: c.componentGroup,
			Description:    c.description,
			DisplayOrder:   c.displayOrder,
			Status:         c.status,
			SLO30d:         c.slo30d,
		})
	}

	return model.StatusOverviewResponse{
		OverallStatus:      overallStatus,
		GeneratedAt:        nowUTC,
		Groups:             groups,
		ActiveIncidents:    activeIncidents,
		RecentIncidents:    recentIncidents,
		MaintenanceWindows: maintWindows,
	}, nil
}

func (r *StatusPageRepository) loadPublishedStatusComponents(ctx context.Context, q sqlQuerier, nowUTC time.Time) ([]publishedComponentMeta, error) {
	rows, err := q.QueryContext(ctx, `
		select c.id, c.resource_id, c.display_name, c.component_group, c.description, c.display_order,
		       r.health_status, `+resourceAgeSecondsSQL+`
		from status_page_components c
		join resources r on r.id = c.resource_id
		where c.is_published = 1
		  and r.archived_at is null
		  and r.resource_type = 'service'
		order by c.display_order asc, c.id asc
		limit ?
	`, model.MaxStatusPageComponents)
	if err != nil {
		return nil, fmt.Errorf("load published status components: %w", err)
	}
	defer rows.Close()

	out := make([]publishedComponentMeta, 0)
	for rows.Next() {
		var (
			c          publishedComponentMeta
			healthNull sql.NullString
			ageSec     int64
		)
		if err := rows.Scan(
			&c.componentID, &c.resourceID, &c.displayName, &c.componentGroup,
			&c.description, &c.displayOrder, &healthNull, &ageSec,
		); err != nil {
			return nil, fmt.Errorf("scan published status component: %w", err)
		}
		c.resourceCreatedAt = resourceCreatedAtUTCFromAgeSeconds(nowUTC, ageSec)
		if healthNull.Valid && healthNull.String != "" {
			hs := model.HealthStatus(healthNull.String)
			c.manualHealth = &hs
		}
		c.status = model.StatusPageStatusOperational
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *StatusPageRepository) loadStatusComponentHealthObservations(
	ctx context.Context,
	q sqlQuerier,
	resIDs []uint64,
) (map[uint64][]model.HealthObservation, error) {
	args := make([]any, 0, len(resIDs))
	for _, id := range resIDs {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `
		select resource_id, health_status, date_format(observed_at, '%Y-%m-%d %H:%i:%s.%f'), observer
		from resource_health_observations
		where resource_id in (`+buildInClause(len(resIDs))+`)
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("load status component health observations: %w", err)
	}
	defer rows.Close()

	out := make(map[uint64][]model.HealthObservation, len(resIDs))
	for rows.Next() {
		var (
			resID     uint64
			statusRaw string
			obsRaw    string
			observer  string
		)
		if err := rows.Scan(&resID, &statusRaw, &obsRaw, &observer); err != nil {
			return nil, fmt.Errorf("scan status component health observation: %w", err)
		}
		obsAt, parseErr := parseMySQLUTCString(obsRaw)
		if parseErr != nil {
			return nil, parseErr
		}
		out[resID] = append(out[resID], model.HealthObservation{
			Status:     model.HealthStatus(statusRaw),
			ObservedAt: obsAt,
			Observer:   observer,
		})
	}
	return out, rows.Err()
}

func (r *StatusPageRepository) loadStatusComponentSLO30d(
	ctx context.Context,
	q sqlQuerier,
	resIDs []uint64,
	compByResID map[uint64]*publishedComponentMeta,
	nowUTC time.Time,
) (map[uint64]*model.StatusOverviewSLOSummary, error) {
	args := make([]any, 0, len(resIDs))
	for _, id := range resIDs {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `
		select s.id, s.resource_id, s.sli_kind, s.target_value, s.window_days, s.severity_filter,
		       s.burn_rate_fast_threshold, s.burn_rate_slow_threshold
		from service_slos s
		where s.is_active = 1
		  and s.window_days = ?
		  and s.sli_kind in ('probe_availability', 'incident_availability')
		  and s.resource_id in (`+buildInClause(len(resIDs))+`)
		order by field(s.sli_kind, 'probe_availability', 'incident_availability') asc, s.id asc
	`, append([]any{model.StatusOverviewSLOWindowDays}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("load status component 30d slos: %w", err)
	}
	defer rows.Close()

	primaryByRes := make(map[uint64]model.ServiceSLO)
	for rows.Next() {
		var slo model.ServiceSLO
		if err := rows.Scan(
			&slo.ID, &slo.ResourceID, &slo.SLIKind, &slo.TargetValue, &slo.WindowDays,
			&slo.SeverityFilter, &slo.BurnRateFastThreshold, &slo.BurnRateSlowThreshold,
		); err != nil {
			return nil, fmt.Errorf("scan status component 30d slo: %w", err)
		}
		if _, exists := primaryByRes[slo.ResourceID]; !exists {
			primaryByRes[slo.ResourceID] = slo
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	winEnd := nowUTC
	winStart := winEnd.Add(-time.Duration(model.StatusOverviewSLOWindowDays) * 24 * time.Hour)

	// Batch ALL probe_availability SLO aggregates across all published components
	// into ONE conditional-SUM SQL query (P2-8 / P1-3).
	probeResIDs := make([]uint64, 0, len(primaryByRes))
	for _, resID := range resIDs {
		if slo, ok := primaryByRes[resID]; ok && slo.SLIKind == model.SLIKindProbeAvailability {
			probeResIDs = append(probeResIDs, resID)
		}
	}
	probeAggByRes, err := queryBatchedProbeSLOAggregates(ctx, q, probeResIDs, winStart, winEnd)
	if err != nil {
		return nil, err
	}

	out := make(map[uint64]*model.StatusOverviewSLOSummary, len(primaryByRes))
	for resID, slo := range primaryByRes {
		var eval model.ServiceSLOEvaluation
		switch slo.SLIKind {
		case model.SLIKindProbeAvailability:
			agg := probeAggByRes[resID]
			eval = model.EvaluateProbeAvailabilitySLO(slo, winStart, winEnd, agg.Window, agg.Last1h, agg.Last6h)
		case model.SLIKindIncidentAvailability:
			resCreated := compByResID[resID].resourceCreatedAt
			eval, err = r.evalStatusIncidentAvailabilitySLO(ctx, q, slo, winStart, winEnd, resCreated)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		out[resID] = &model.StatusOverviewSLOSummary{
			SLIKind:       slo.SLIKind,
			TargetPercent: slo.TargetValue,
			ActualPercent: eval.ActualPercent,
			BudgetStatus:  eval.BudgetStatus,
			DataStatus:    eval.DataStatus,
		}
	}
	return out, nil
}

func (r *StatusPageRepository) evalStatusIncidentAvailabilitySLO(
	ctx context.Context,
	q sqlQuerier,
	slo model.ServiceSLO,
	winStart, winEnd, resourceCreatedAt time.Time,
) (model.ServiceSLOEvaluation, error) {
	rows, err := q.QueryContext(ctx, `
		select date_format(i.triggered_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(i.resolved_at, '%Y-%m-%d %H:%i:%s.%f')
		from incidents i
		where i.resource_id = ?
		  and i.triggered_at < ?
		  and (i.resolved_at is null or i.resolved_at > ?)
	`+sloSeverityClause(slo.SeverityFilter), slo.ResourceID, formatMySQLUTC(winEnd), formatMySQLUTC(winStart))
	if err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("query status incident availability intervals: %w", err)
	}
	defer rows.Close()

	var intervals []model.TimeInterval
	for rows.Next() {
		var (
			trigRaw string
			resRaw  sql.NullString
		)
		if err := rows.Scan(&trigRaw, &resRaw); err != nil {
			return model.ServiceSLOEvaluation{}, fmt.Errorf("scan status incident interval: %w", err)
		}
		trigAt, err := parseMySQLUTCString(trigRaw)
		if err != nil {
			return model.ServiceSLOEvaluation{}, err
		}
		endAt := winEnd
		if resPtr, err := parseNullMySQLUTCString(resRaw); err != nil {
			return model.ServiceSLOEvaluation{}, err
		} else if resPtr != nil {
			endAt = *resPtr
		}
		intervals = append(intervals, model.TimeInterval{Start: trigAt, End: endAt})
	}
	if err := rows.Err(); err != nil {
		return model.ServiceSLOEvaluation{}, err
	}
	return model.EvaluateIncidentAvailabilitySLO(slo, winStart, winEnd, resourceCreatedAt, intervals), nil
}

const (
	maxStatusOverviewUpdatesPerIncident = 20
	maxStatusOverviewRecentIncidents    = 50

	// Visibility predicate (Security P0-1 / P1-1 / P1-2):
	// An incident update is visible on /status/overview ONLY when u.is_published = 1
	// AND either:
	//   (a) the incident is bound to an active, non-archived, published service
	//       status_page_component, OR
	//   (b) the incident is workspace-wide (i.resource_id IS NULL), which is
	//       strictly gated to Global Admins at write time.
	// Never couple read-time visibility to mutable users/roles state.
	statusOverviewVisibilitySQL = `
		(
			i.resource_id is null
			or exists (
				select 1
				from status_page_components spc
				join resources sr on sr.id = spc.resource_id
				where spc.resource_id = i.resource_id
				  and spc.is_published = 1
				  and sr.archived_at is null
				  and sr.resource_type = 'service'
			)
		)`
)

type statusOverviewIncidentAcc struct {
	incidentID           uint64
	incidentKey          string
	status               string
	severity             string
	resolvedAt           *time.Time
	affectedComponentIDs []uint64
	updates              []model.StatusOverviewIncidentUpdate
}

func (r *StatusPageRepository) loadStatusOverviewIncidents(
	ctx context.Context,
	q sqlQuerier,
	compByResID map[uint64]*publishedComponentMeta,
	nowUTC time.Time,
) ([]model.StatusOverviewIncident, []model.StatusOverviewIncident, error) {
	recentCutoff := nowUTC.Add(-time.Duration(model.StatusOverviewRecentIncidentDays) * 24 * time.Hour)

	accByID := make(map[uint64]*statusOverviewIncidentAcc)
	accOrder := make([]uint64, 0)
	seenUpdateIDs := make(map[uint64]struct{})

	// Pass 1: Load ALL open (status <> 'resolved') eligible incidents with their
	// newest bounded updates per incident so resolved chatter can NEVER displace
	// an ongoing outage (P1-1).
	activeRows, err := q.QueryContext(ctx, `
		with ranked as (
			select u.id, u.incident_id, i.incident_key, i.status, i.severity, i.resource_id,
			       date_format(i.resolved_at, '%Y-%m-%d %H:%i:%s.%f') as resolved_raw,
			       u.status_phase, u.impact_level, u.headline, u.message,
			       date_format(u.created_at, '%Y-%m-%d %H:%i:%s.%f') as created_raw,
			       date_format(u.updated_at, '%Y-%m-%d %H:%i:%s.%f') as updated_raw,
			       row_number() over (partition by u.incident_id order by u.created_at desc, u.id desc) as rn
			from incident_status_updates u
			join incidents i on i.id = u.incident_id
			where u.is_published = 1
			  and i.status <> 'resolved'
			  and `+statusOverviewVisibilitySQL+`
		)
		select id, incident_id, incident_key, status, severity, resource_id,
		       resolved_raw, status_phase, impact_level, headline, message,
		       created_raw, updated_raw
		from ranked
		where rn <= ?
		order by incident_id asc, rn asc
	`, maxStatusOverviewUpdatesPerIncident)
	if err != nil {
		return nil, nil, fmt.Errorf("load active status overview incidents: %w", err)
	}
	err = scanStatusOverviewIncidentRows(activeRows, compByResID, accByID, &accOrder, seenUpdateIDs)
	_ = activeRows.Close()
	if err != nil {
		return nil, nil, err
	}

	// Pass 2: Load recent 7-day resolved eligible incidents under their own
	// separate incident cap and per-incident update bound within the same
	// REPEATABLE READ snapshot.
	recentCutoffStr := formatMySQLUTC(recentCutoff)
	recentRows, err := q.QueryContext(ctx, `
		with eligible as (
			select u.id, u.incident_id, i.incident_key, i.status, i.severity, i.resource_id,
			       i.resolved_at,
			       date_format(i.resolved_at, '%Y-%m-%d %H:%i:%s.%f') as resolved_raw,
			       u.status_phase, u.impact_level, u.headline, u.message,
			       u.created_at, u.updated_at,
			       date_format(u.created_at, '%Y-%m-%d %H:%i:%s.%f') as created_raw,
			       date_format(u.updated_at, '%Y-%m-%d %H:%i:%s.%f') as updated_raw,
			       row_number() over (partition by u.incident_id order by u.created_at desc, u.id desc) as rn
			from incident_status_updates u
			join incidents i on i.id = u.incident_id
			where u.is_published = 1
			  and i.status = 'resolved'
			  and (i.resolved_at is null or i.resolved_at >= ?)
			  and `+statusOverviewVisibilitySQL+`
		),
		recent_incidents as (
			select incident_id
			from eligible
			where rn = 1
			  and coalesce(resolved_at, greatest(created_at, updated_at)) >= ?
			order by greatest(created_at, updated_at) desc, incident_id desc
			limit ?
		)
		select e.id, e.incident_id, e.incident_key, e.status, e.severity, e.resource_id,
		       e.resolved_raw, e.status_phase, e.impact_level, e.headline, e.message,
		       e.created_raw, e.updated_raw
		from eligible e
		join recent_incidents ri on ri.incident_id = e.incident_id
		where e.rn <= ?
		order by e.incident_id asc, e.rn asc
	`, recentCutoffStr, recentCutoffStr, maxStatusOverviewRecentIncidents, maxStatusOverviewUpdatesPerIncident)
	if err != nil {
		return nil, nil, fmt.Errorf("load recent resolved status overview incidents: %w", err)
	}
	err = scanStatusOverviewIncidentRows(recentRows, compByResID, accByID, &accOrder, seenUpdateIDs)
	_ = recentRows.Close()
	if err != nil {
		return nil, nil, err
	}

	active := make([]model.StatusOverviewIncident, 0)
	recent := make([]model.StatusOverviewIncident, 0)
	for _, incID := range accOrder {
		acc := accByID[incID]
		if len(acc.updates) == 0 {
			continue
		}
		latest := acc.updates[0]
		latestAt := latest.UpdatedAt
		if latest.CreatedAt.After(latestAt) {
			latestAt = latest.CreatedAt
		}
		proj := model.StatusOverviewIncident{
			IncidentID:           acc.incidentID,
			IncidentKey:          acc.incidentKey,
			Status:               acc.status,
			Severity:             acc.severity,
			CurrentPhase:         latest.StatusPhase,
			CurrentImpact:        latest.ImpactLevel,
			Headline:             latest.Headline,
			LatestUpdateAt:       latestAt,
			AffectedComponentIDs: acc.affectedComponentIDs,
			Updates:              acc.updates,
		}
		if acc.status != model.IncidentStatusResolved && latest.StatusPhase != model.StatusUpdatePhaseResolved {
			active = append(active, proj)
		} else {
			effectiveResolved := latestAt
			if acc.resolvedAt != nil {
				effectiveResolved = *acc.resolvedAt
			}
			if !effectiveResolved.Before(recentCutoff) {
				recent = append(recent, proj)
			}
		}
	}

	slices.SortFunc(active, func(a, b model.StatusOverviewIncident) int {
		if c := model.ImpactLevelRank(a.CurrentImpact) - model.ImpactLevelRank(b.CurrentImpact); c != 0 {
			return c
		}
		if a.LatestUpdateAt.After(b.LatestUpdateAt) {
			return -1
		}
		if b.LatestUpdateAt.After(a.LatestUpdateAt) {
			return 1
		}
		if a.IncidentID > b.IncidentID {
			return -1
		}
		if a.IncidentID < b.IncidentID {
			return 1
		}
		return 0
	})
	slices.SortFunc(recent, func(a, b model.StatusOverviewIncident) int {
		if a.LatestUpdateAt.After(b.LatestUpdateAt) {
			return -1
		}
		if b.LatestUpdateAt.After(a.LatestUpdateAt) {
			return 1
		}
		if a.IncidentID > b.IncidentID {
			return -1
		}
		if a.IncidentID < b.IncidentID {
			return 1
		}
		return 0
	})
	if len(recent) > maxStatusOverviewRecentIncidents {
		recent = recent[:maxStatusOverviewRecentIncidents]
	}
	return active, recent, nil
}

func scanStatusOverviewIncidentRows(
	rows *sql.Rows,
	compByResID map[uint64]*publishedComponentMeta,
	accByID map[uint64]*statusOverviewIncidentAcc,
	accOrder *[]uint64,
	seenUpdateIDs map[uint64]struct{},
) error {
	for rows.Next() {
		var (
			updID       uint64
			incID       uint64
			incKey      string
			incStatus   string
			incSeverity string
			incResID    sql.Null[uint64]
			resolvedRaw sql.NullString
			phase       string
			impact      string
			headline    string
			message     string
			createdRaw  string
			updatedRaw  string
		)
		if err := rows.Scan(
			&updID, &incID, &incKey, &incStatus, &incSeverity, &incResID, &resolvedRaw,
			&phase, &impact, &headline, &message, &createdRaw, &updatedRaw,
		); err != nil {
			return fmt.Errorf("scan status overview incident update: %w", err)
		}

		// Defense-in-depth visibility guardrail (Security P0-1 / P1-1 / P1-2):
		// Resource-bound incidents surface ONLY if bound to an active published
		// service component; workspace-wide (resource_id IS NULL) incidents are
		// strictly gated to Global Admins at write time.
		var comp *publishedComponentMeta
		if incResID.Valid {
			comp = compByResID[incResID.V]
			if comp == nil {
				continue
			}
		}
		if _, dup := seenUpdateIDs[updID]; dup {
			continue
		}
		seenUpdateIDs[updID] = struct{}{}

		createdAt, err := parseMySQLUTCString(createdRaw)
		if err != nil {
			return err
		}
		updatedAt, err := parseMySQLUTCString(updatedRaw)
		if err != nil {
			return err
		}
		resolvedAt, err := parseNullMySQLUTCString(resolvedRaw)
		if err != nil {
			return err
		}

		acc, exists := accByID[incID]
		if !exists {
			affected := []uint64{}
			if comp != nil {
				affected = []uint64{comp.componentID}
			}
			acc = &statusOverviewIncidentAcc{
				incidentID:           incID,
				incidentKey:          incKey,
				status:               incStatus,
				severity:             incSeverity,
				resolvedAt:           resolvedAt,
				affectedComponentIDs: affected,
				updates:              make([]model.StatusOverviewIncidentUpdate, 0, 4),
			}
			accByID[incID] = acc
			*accOrder = append(*accOrder, incID)
		}
		acc.updates = append(acc.updates, model.StatusOverviewIncidentUpdate{
			ID:          updID,
			StatusPhase: phase,
			ImpactLevel: impact,
			Headline:    headline,
			Message:     message,
			CreatedAt:   createdAt,
			UpdatedAt:   updatedAt,
		})
	}
	return rows.Err()
}

func (r *StatusPageRepository) loadStatusOverviewMaintenanceWindows(
	ctx context.Context,
	q sqlQuerier,
	resIDs []uint64,
	compByResID map[uint64]*publishedComponentMeta,
	nowUTC time.Time,
) ([]model.StatusOverviewMaintenanceWindow, error) {
	nowStr := formatMySQLUTC(nowUTC)
	horizonStr := formatMySQLUTC(nowUTC.Add(time.Duration(model.StatusOverviewUpcomingMaintenanceDays) * 24 * time.Hour))

	scopePred := "(w.scope_environment_id is null and w.scope_owner_id is null and w.team_id is null and w.resource_id is null)"
	args := []any{nowStr, horizonStr}
	if len(resIDs) > 0 {
		scopePred = "(" + scopePred + " or w.resource_id in (" + buildInClause(len(resIDs)) + "))"
		for _, id := range resIDs {
			args = append(args, id)
		}
	}
	args = append(args, nowStr)

	// Deliberately NEVER select w.reason or change_freeze windows (ADR-8 / W2-P0-4).
	rows, err := q.QueryContext(ctx, `
		select w.id, w.name,
		       date_format(w.starts_at, '%Y-%m-%d %H:%i:%s.%f'),
		       date_format(w.ends_at, '%Y-%m-%d %H:%i:%s.%f'),
		       w.resource_id
		from governance_windows w
		where w.window_kind = 'maintenance_window'
		  and w.cancelled_at is null
		  and w.ends_at > ?
		  and w.starts_at <= ?
		  and `+scopePred+`
		order by case when w.starts_at <= ? then 0 else 1 end asc,
		         w.starts_at asc,
		         w.id asc
		limit 100
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("load status overview maintenance windows: %w", err)
	}
	defer rows.Close()

	out := make([]model.StatusOverviewMaintenanceWindow, 0)
	for rows.Next() {
		var (
			id        uint64
			name      string
			startsRaw string
			endsRaw   string
			resID     sql.Null[uint64]
		)
		if err := rows.Scan(&id, &name, &startsRaw, &endsRaw, &resID); err != nil {
			return nil, fmt.Errorf("scan status overview maintenance window: %w", err)
		}
		startsAt, err := parseMySQLUTCString(startsRaw)
		if err != nil {
			return nil, err
		}
		endsAt, err := parseMySQLUTCString(endsRaw)
		if err != nil {
			return nil, err
		}
		status := model.StatusMaintenanceScheduled
		if !startsAt.After(nowUTC) {
			status = model.StatusMaintenanceInProgress
		}
		affected := []uint64{}
		if resID.Valid {
			if c := compByResID[resID.V]; c != nil {
				affected = []uint64{c.componentID}
			}
		}
		out = append(out, model.StatusOverviewMaintenanceWindow{
			ID:                   id,
			Name:                 sanitizeStatusMaintenanceName(name),
			Status:               status,
			StartsAt:             startsAt,
			EndsAt:               endsAt,
			AffectedComponentIDs: affected,
		})
	}
	return out, rows.Err()
}

// sanitizeStatusMaintenanceName enforces the plain-text guarantee on projected
// governance_windows.name values (Security P2-1), stripping HTML angle brackets
// and ASCII control characters without mutating stored governance records.
func sanitizeStatusMaintenanceName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '<' || r == '>' || r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return "Scheduled Maintenance"
	}
	return cleaned
}
