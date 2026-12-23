package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// SREMetricsRepository computes Company-Level SRE Operations Dashboard KPIs and
// UTC daily trends with strict live AccessScope isolation on every aggregate
// query ([W2-P0-5], [W2-P0-6]).
type SREMetricsRepository struct {
	db               *sql.DB
	healthThresholds model.HealthFreshnessThresholds
}

// NewSREMetricsRepository constructs a MySQL-backed SREMetricsRepository.
func NewSREMetricsRepository(db *sql.DB, healthThresholds model.HealthFreshnessThresholds) *SREMetricsRepository {
	return &SREMetricsRepository{
		db:               db,
		healthThresholds: healthThresholds,
	}
}

type resolvedSREFilters struct {
	scope       model.AccessScope
	restricted  bool
	teamScope   *model.AccessScope // non-nil when q.TeamID != nil; narrows resource/deployment queries to the requested team
	teamOwnerID *uint64
}

func (r *SREMetricsRepository) validateAndResolveFilters(ctx context.Context, q model.SREMetricsQuery) (resolvedSREFilters, error) {
	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && scope.IsRestricted()
	res := resolvedSREFilters{
		scope:      scope,
		restricted: restricted,
	}

	if q.TeamID != nil {
		if restricted && !scope.HasTeam(*q.TeamID) {
			return resolvedSREFilters{}, service.ErrTeamNotFound
		}
		var teamOwner sql.Null[uint64]
		if err := r.db.QueryRowContext(ctx, `select owner_id from teams where id = ? and archived_at is null`, *q.TeamID).Scan(&teamOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return resolvedSREFilters{}, service.ErrTeamNotFound
			}
			return resolvedSREFilters{}, fmt.Errorf("resolve team filter: %w", err)
		}
		if teamOwner.Valid && teamOwner.V > 0 {
			oid := teamOwner.V
			res.teamOwnerID = &oid
		}
		rows, err := r.db.QueryContext(ctx, `select environment_id, owner_id from team_scopes where team_id = ?`, *q.TeamID)
		if err != nil {
			return resolvedSREFilters{}, fmt.Errorf("load team filter scopes: %w", err)
		}
		defer rows.Close()
		var rules []model.AccessScopeRule
		for rows.Next() {
			var eID, oID sql.Null[uint64]
			if err := rows.Scan(&eID, &oID); err != nil {
				return resolvedSREFilters{}, fmt.Errorf("scan team filter scope: %w", err)
			}
			rules = append(rules, model.AccessScopeRule{
				EnvironmentID: nullUint64ToPtr(eID),
				OwnerID:       nullUint64ToPtr(oID),
			})
		}
		if err := rows.Err(); err != nil {
			return resolvedSREFilters{}, fmt.Errorf("iterate team filter scopes: %w", err)
		}
		if len(rules) == 0 && res.teamOwnerID != nil {
			oid := *res.teamOwnerID
			rules = append(rules, model.AccessScopeRule{OwnerID: &oid})
		}
		ts := model.ScopedAccessScope(rules)
		res.teamScope = &ts
	}

	if q.EnvironmentID != nil {
		if restricted && !scope.MayAllowScopeDimensions(q.EnvironmentID, nil) {
			return resolvedSREFilters{}, service.ErrEnvironmentNotFound
		}
		var one int
		if err := r.db.QueryRowContext(ctx, `select 1 from environments where id = ?`, *q.EnvironmentID).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return resolvedSREFilters{}, service.ErrEnvironmentNotFound
			}
			return resolvedSREFilters{}, fmt.Errorf("resolve environment filter: %w", err)
		}
	}

	return res, nil
}

// GetSREMetrics aggregates strictly scoped incident, change/deployment, runbook,
// governance window, and fleet posture KPIs for [from, to].
func (r *SREMetricsRepository) GetSREMetrics(ctx context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SREMetricsResponse, error) {
	filters, err := r.validateAndResolveFilters(ctx, q)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}

	incMetrics, err := r.queryIncidentMetrics(ctx, q, filters, from, to)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}
	chgMetrics, err := r.queryChangeAndDeploymentMetrics(ctx, q, filters, from, to)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}
	rbMetrics, err := r.queryRunbookMetrics(ctx, q, filters, from, to)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}
	fleetMetrics, err := r.queryFleetMetrics(ctx, q, filters, to)
	if err != nil {
		return model.SREMetricsResponse{}, err
	}

	return model.SREMetricsResponse{
		Window:          q.Window,
		From:            from.UTC(),
		To:              to.UTC(),
		ScopeRestricted: filters.restricted,
		Incidents:       incMetrics,
		Changes:         chgMetrics,
		Runbooks:        rbMetrics,
		Fleet:           fleetMetrics,
	}, nil
}

// GetSRETrends computes strictly UTC daily buckets zero-filled across [from, to].
func (r *SREMetricsRepository) GetSRETrends(ctx context.Context, q model.SREMetricsQuery, from, to time.Time) (model.SRETrendsResponse, error) {
	filters, err := r.validateAndResolveFilters(ctx, q)
	if err != nil {
		return model.SRETrendsResponse{}, err
	}

	points := model.ZeroFillSRETrendDays(from, to)
	indexByDate := make(map[string]int, len(points))
	for i, pt := range points {
		indexByDate[pt.Date] = i
	}
	mttrSamplesByDay := make(map[string][]float64)

	// 1. Incidents opened per UTC day (triggered_at).
	if err := r.fillIncidentOpenedTrends(ctx, q, filters, from, to, points, indexByDate); err != nil {
		return model.SRETrendsResponse{}, err
	}
	// 2. Incidents resolved + daily MTTR samples per UTC day (resolved_at).
	if err := r.fillIncidentResolvedTrends(ctx, q, filters, from, to, points, indexByDate, mttrSamplesByDay); err != nil {
		return model.SRETrendsResponse{}, err
	}
	for day, samples := range mttrSamplesByDay {
		if idx, ok := indexByDate[day]; ok {
			points[idx].MTTRMedianSeconds = model.ComputePercentileSeconds(samples, 50)
		}
	}
	// 3. Changes completed & failed/rolled_back per UTC day (completed_at).
	if err := r.fillChangeTrends(ctx, q, filters, from, to, points, indexByDate); err != nil {
		return model.SRETrendsResponse{}, err
	}
	// 4. Deployments per UTC day (deployed_at).
	if err := r.fillDeploymentTrends(ctx, q, filters, from, to, points, indexByDate); err != nil {
		return model.SRETrendsResponse{}, err
	}
	// 5. Runbook executions per UTC day (created_at, non-dry-run).
	if err := r.fillRunbookTrends(ctx, q, filters, from, to, points, indexByDate); err != nil {
		return model.SRETrendsResponse{}, err
	}

	return model.SRETrendsResponse{
		Window: q.Window,
		From:   from.UTC(),
		To:     to.UTC(),
		Points: points,
	}, nil
}

func appendDenormalizedFilters(
	where []string,
	args []any,
	filters resolvedSREFilters,
	q model.SREMetricsQuery,
	envCol, ownerCol, teamCol, envTierAlias string,
) ([]string, []any) {
	if filters.restricted {
		pred, predArgs, applied := filters.scope.DenormalizedScopeSQLPredicate(envCol, ownerCol, teamCol)
		if applied {
			where = append(where, "("+pred+")")
			args = append(args, predArgs...)
		}
	}
	if q.TeamID != nil {
		where = append(where, teamCol+" = ?")
		args = append(args, *q.TeamID)
	}
	if q.EnvironmentID != nil {
		where = append(where, envCol+" = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.Tier != "" {
		where = append(where, envTierAlias+".tier = ?")
		args = append(args, q.Tier)
	}
	return where, args
}

func appendResourceFilters(
	where []string,
	args []any,
	filters resolvedSREFilters,
	q model.SREMetricsQuery,
	resAlias, envCol, envTierAlias string,
) ([]string, []any) {
	if filters.restricted {
		pred, predArgs, applied := filters.scope.ResourceSQLPredicate(resAlias)
		if applied {
			where = append(where, "("+pred+")")
			args = append(args, predArgs...)
		}
	}
	if filters.teamScope != nil {
		pred, predArgs, applied := filters.teamScope.ResourceSQLPredicate(resAlias)
		if applied {
			where = append(where, "("+pred+")")
			args = append(args, predArgs...)
		}
	}
	if q.EnvironmentID != nil {
		where = append(where, envCol+" = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.Tier != "" {
		where = append(where, envTierAlias+".tier = ?")
		args = append(args, q.Tier)
	}
	return where, args
}

func (r *SREMetricsRepository) queryIncidentMetrics(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
) (model.SREIncidentMetrics, error) {
	where := []string{"i.triggered_at >= ?", "i.triggered_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id", "e")

	query := `
		select i.severity, i.status, i.triggered_at, i.acknowledged_at, i.resolved_at,
		       (i.postmortem_updated_at is not null or (i.postmortem_summary is not null and trim(i.postmortem_summary) <> ''))
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		where ` + strings.Join(where, " and ")

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return model.SREIncidentMetrics{}, fmt.Errorf("sre incident metrics: %w", err)
	}
	defer rows.Close()

	var (
		out                model.SREIncidentMetrics
		mttaSamples        []float64
		mttrSamples        []float64
		p1p2Resolved       int
		p1p2WithPostmortem int
	)
	for rows.Next() {
		var (
			sev, status string
			triggeredAt time.Time
			ackAt       sql.NullTime
			resAt       sql.NullTime
			hasPM       int
		)
		if err := rows.Scan(&sev, &status, &triggeredAt, &ackAt, &resAt, &hasPM); err != nil {
			return model.SREIncidentMetrics{}, fmt.Errorf("scan sre incident row: %w", err)
		}
		out.Total++
		if status == model.IncidentStatusResolved {
			out.Resolved++
		} else {
			out.Open++
		}
		switch sev {
		case model.IncidentSeverityP1:
			out.BySeverity.P1++
		case model.IncidentSeverityP2:
			out.BySeverity.P2++
		case model.IncidentSeverityP3:
			out.BySeverity.P3++
		case model.IncidentSeverityP4:
			out.BySeverity.P4++
		}
		if ackAt.Valid {
			d := ackAt.Time.UTC().Sub(triggeredAt.UTC()).Seconds()
			if d < 0 {
				d = 0
			}
			mttaSamples = append(mttaSamples, d)
		}
		if status == model.IncidentStatusResolved && resAt.Valid {
			d := resAt.Time.UTC().Sub(triggeredAt.UTC()).Seconds()
			if d < 0 {
				d = 0
			}
			mttrSamples = append(mttrSamples, d)
		}
		if status == model.IncidentStatusResolved && (sev == model.IncidentSeverityP1 || sev == model.IncidentSeverityP2) {
			p1p2Resolved++
			if hasPM != 0 {
				p1p2WithPostmortem++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return model.SREIncidentMetrics{}, fmt.Errorf("iterate sre incident rows: %w", err)
	}

	out.MTTAMedianSeconds = model.ComputePercentileSeconds(mttaSamples, 50)
	out.MTTAP95Seconds = model.ComputePercentileSeconds(mttaSamples, 95)
	out.MTTRMedianSeconds = model.ComputePercentileSeconds(mttrSamples, 50)
	out.MTTRP95Seconds = model.ComputePercentileSeconds(mttrSamples, 95)
	out.P1P2PostmortemCompletionRate = model.ComputeRatioPtr(p1p2WithPostmortem, p1p2Resolved)
	return out, nil
}

func (r *SREMetricsRepository) queryChangeAndDeploymentMetrics(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
) (model.SREChangeMetrics, error) {
	var out model.SREChangeMetrics

	// 1. Total changes created in window.
	cWhere := []string{"c.created_at >= ?", "c.created_at <= ?"}
	cArgs := []any{from.UTC(), to.UTC()}
	cWhere, cArgs = appendDenormalizedFilters(cWhere, cArgs, filters, q, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id", "e")
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from change_requests c
		left join environments e on e.id = c.scope_environment_id
		where `+strings.Join(cWhere, " and "), cArgs...).Scan(&out.Total); err != nil {
		return model.SREChangeMetrics{}, fmt.Errorf("sre changes total: %w", err)
	}

	// 2. Terminal executed changes completed in window & deduplicated failure rate.
	tWhere := []string{
		"c.completed_at >= ?",
		"c.completed_at <= ?",
		"c.status in ('completed', 'failed', 'rolled_back')",
	}
	tArgs := []any{from.UTC(), to.UTC()}
	tWhere, tArgs = appendDenormalizedFilters(tWhere, tArgs, filters, q, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id", "e")
	var terminalTotal, failedOrIncidentLinked int
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when c.status = 'completed' then 1 else 0 end), 0),
			coalesce(sum(case when c.status in ('failed', 'rolled_back') then 1 else 0 end), 0),
			count(distinct case
				when c.status in ('failed', 'rolled_back')
				  or c.linked_incident_id is not null
				  or exists (select 1 from incident_links il where il.link_type = 'change' and il.target_id = c.id)
				then c.id else null end)
		from change_requests c
		left join environments e on e.id = c.scope_environment_id
		where `+strings.Join(tWhere, " and "), tArgs...).Scan(&terminalTotal, &out.Completed, &out.FailedOrRolledBack, &failedOrIncidentLinked); err != nil {
		return model.SREChangeMetrics{}, fmt.Errorf("sre terminal changes: %w", err)
	}
	out.ChangeFailureRate = model.ComputeRatioPtr(failedOrIncidentLinked, terminalTotal)

	// 3. Deployments in window (JOIN resources r, strictly ResourceSQLPredicate).
	dWhere := []string{"sd.deployed_at >= ?", "sd.deployed_at <= ?"}
	dArgs := []any{from.UTC(), to.UTC()}
	dWhere, dArgs = appendResourceFilters(dWhere, dArgs, filters, q, "r", "sd.environment_id", "e")
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from service_deployments sd
		join resources r on r.id = sd.service_resource_id
		join environments e on e.id = sd.environment_id
		where `+strings.Join(dWhere, " and "), dArgs...).Scan(&out.DeploymentsTotal); err != nil {
		return model.SREChangeMetrics{}, fmt.Errorf("sre deployments total: %w", err)
	}

	// 4. Active governance windows at `to` (visible in scope + global freezes).
	gwWhere := []string{
		"gw.cancelled_at is null",
		"gw.starts_at <= ?",
		"gw.ends_at > ?",
	}
	gwArgs := []any{to.UTC(), to.UTC()}
	globalClause := "(gw.scope_environment_id is null and gw.scope_owner_id is null and gw.team_id is null and gw.resource_id is null)"
	if filters.restricted {
		pred, predArgs, applied := filters.scope.DenormalizedScopeSQLPredicate("gw.scope_environment_id", "gw.scope_owner_id", "gw.team_id")
		if applied {
			if pred == "1 = 0" {
				gwWhere = append(gwWhere, "1 = 0")
			} else {
				gwWhere = append(gwWhere, "(("+pred+") or ("+globalClause+" and gw.window_kind = 'change_freeze'))")
				gwArgs = append(gwArgs, predArgs...)
			}
		}
	}
	if q.TeamID != nil {
		gwWhere = append(gwWhere, "(gw.team_id = ? or ("+globalClause+" and gw.window_kind = 'change_freeze'))")
		gwArgs = append(gwArgs, *q.TeamID)
	}
	if q.EnvironmentID != nil {
		gwWhere = append(gwWhere, "(gw.scope_environment_id = ? or ("+globalClause+" and gw.window_kind = 'change_freeze'))")
		gwArgs = append(gwArgs, *q.EnvironmentID)
	}
	if q.Tier != "" {
		gwWhere = append(gwWhere, "(e.tier = ? or ("+globalClause+" and gw.window_kind = 'change_freeze'))")
		gwArgs = append(gwArgs, q.Tier)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			coalesce(sum(case when gw.window_kind = 'change_freeze' then 1 else 0 end), 0),
			coalesce(sum(case when gw.window_kind = 'maintenance_window' then 1 else 0 end), 0)
		from governance_windows gw
		left join environments e on e.id = gw.scope_environment_id
		where `+strings.Join(gwWhere, " and "), gwArgs...).Scan(&out.ActiveChangeFreezes, &out.ActiveMaintenanceWindows); err != nil {
		return model.SREChangeMetrics{}, fmt.Errorf("sre active governance windows: %w", err)
	}

	return out, nil
}

func (r *SREMetricsRepository) queryRunbookMetrics(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
) (model.SRERunbookMetrics, error) {
	where := []string{"re.dry_run = 0", "re.created_at >= ?", "re.created_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "re.scope_environment_id", "re.scope_owner_id", "re.owning_team_id", "e")

	var out model.SRERunbookMetrics
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when re.status = 'succeeded' then 1 else 0 end), 0),
			coalesce(sum(case when re.status in ('failed', 'unknown') then 1 else 0 end), 0)
		from runbook_executions re
		left join environments e on e.id = re.scope_environment_id
		where `+strings.Join(where, " and "), args...).Scan(&out.ExecutionsTotal, &out.Succeeded, &out.Failed); err != nil {
		return model.SRERunbookMetrics{}, fmt.Errorf("sre runbook metrics: %w", err)
	}
	out.SuccessRate = model.ComputeRatioPtr(out.Succeeded, out.Succeeded+out.Failed)
	return out, nil
}

func (r *SREMetricsRepository) queryFleetMetrics(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	now time.Time,
) (model.SREFleetMetrics, error) {
	where := []string{"r.archived_at IS NULL"}
	args := []any{}
	where, args = appendResourceFilters(where, args, filters, q, "r", "r.environment_id", "e")
	whereSQL := strings.Join(where, " and ")

	// LEFT JOIN owners (handles discovered CIs with owner_id = 0) and probe configs in 1 bounded query.
	rows, err := r.db.QueryContext(ctx, `
		select r.id, r.resource_type, r.name, r.display_name, r.environment_id, r.owner_id, r.origin, r.health_status,
		       (pc.resource_id is not null and pc.enabled = 1) as probe_enabled
		from resources r
		left join owners o on o.id = r.owner_id
		left join environments e on e.id = r.environment_id
		left join resource_probe_configs pc on pc.resource_id = r.id
		where `+whereSQL, args...)
	if err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("sre fleet resources: %w", err)
	}
	defer rows.Close()

	var (
		resources       []model.Resource
		ids             []uint64
		manualOverrides []*model.HealthStatus
		probeEnabled    []bool
	)
	for rows.Next() {
		var (
			res          model.Resource
			manualHealth sql.NullString
			probeInt     int
		)
		if err := rows.Scan(
			&res.ID, &res.ResourceType, &res.Name, &res.DisplayName,
			&res.EnvironmentID, &res.OwnerID, &res.Origin, &manualHealth, &probeInt,
		); err != nil {
			return model.SREFleetMetrics{}, fmt.Errorf("scan sre fleet row: %w", err)
		}
		var override *model.HealthStatus
		if manualHealth.Valid && manualHealth.String != "" {
			hs := model.HealthStatus(manualHealth.String)
			override = &hs
		}
		resources = append(resources, res)
		ids = append(ids, res.ID)
		manualOverrides = append(manualOverrides, override)
		probeEnabled = append(probeEnabled, probeInt != 0)
	}
	if err := rows.Err(); err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("iterate sre fleet rows: %w", err)
	}

	var out model.SREFleetMetrics
	out.ActiveResourcesTotal = len(resources)
	if len(resources) == 0 {
		return out, nil
	}

	obsByID := make(map[uint64][]model.HealthObservation, len(resources))
	obsRows, err := r.db.QueryContext(ctx, `
		select obs.resource_id, obs.health_status, obs.observed_at, obs.observer
		from resource_health_observations obs
		join resources r on r.id = obs.resource_id
		left join environments e on e.id = r.environment_id
		where `+whereSQL, args...)
	if err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("sre fleet health observations: %w", err)
	}
	defer obsRows.Close()
	for obsRows.Next() {
		var resID uint64
		var obs model.HealthObservation
		if err := obsRows.Scan(&resID, &obs.Status, &obs.ObservedAt, &obs.Observer); err != nil {
			return model.SREFleetMetrics{}, fmt.Errorf("scan sre fleet observation: %w", err)
		}
		obsByID[resID] = append(obsByID[resID], obs)
	}
	if err := obsRows.Err(); err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("iterate sre fleet observations: %w", err)
	}

	// Align CMDB completeness with service.DeriveCompleteness (7 equally weighted
	// CMDB attributes; health freshness is tracked separately in HealthBreakdown).
	if err := attachResourceIdentities(ctx, r.db, resources); err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("sre fleet resource identities: %w", err)
	}
	profiles, err := NewResourceRepository(r.db).GetResourceProfiles(ctx, ids)
	if err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("sre fleet resource profiles: %w", err)
	}
	relsByID, err := loadStructuralRelationsBatch(ctx, r.db, ids)
	if err != nil {
		return model.SREFleetMetrics{}, fmt.Errorf("sre fleet structural relations: %w", err)
	}

	totalCompletenessScore := 0
	for i, res := range resources {
		if probeEnabled[i] {
			out.ProbeConfiguredCount++
		}
		status, _, _, _ := model.ResolveHealth(
			now,
			r.healthThresholds.For(res.ResourceType),
			manualOverrides[i],
			obsByID[res.ID],
		)
		switch status {
		case model.HealthStatusHealthy:
			out.HealthBreakdown.Healthy++
		case model.HealthStatusWarning:
			out.HealthBreakdown.Warning++
		case model.HealthStatusCritical:
			out.HealthBreakdown.Critical++
		default:
			out.HealthBreakdown.Unknown++
		}
		comp := service.DeriveCompleteness(res, profiles[res.ID], relsByID[res.ID])
		totalCompletenessScore += comp.Score
	}
	out.CICompletenessRate = model.ComputeRatioPtr(totalCompletenessScore, out.ActiveResourcesTotal*100)
	return out, nil
}

const resourceIDLookupBatchSize = 4000

func loadStructuralRelationsBatch(ctx context.Context, db *sql.DB, ids []uint64) (map[uint64][]model.ResourceRelationView, error) {
	out := make(map[uint64][]model.ResourceRelationView, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	idSet := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		idSet[id] = struct{}{}
	}
	type relKey struct {
		fromID  uint64
		toID    uint64
		relType model.RelationType
	}
	seen := make(map[relKey]struct{})

	scanRelRows := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var fromID, toID uint64
			var relType model.RelationType
			if err := rows.Scan(&fromID, &toID, &relType); err != nil {
				return err
			}
			key := relKey{fromID: fromID, toID: toID, relType: relType}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			view := model.ResourceRelationView{
				FromResourceID: fromID,
				ToResourceID:   toID,
				RelationType:   relType,
			}
			if _, ok := idSet[fromID]; ok {
				out[fromID] = append(out[fromID], view)
			}
			if toID != fromID {
				if _, ok := idSet[toID]; ok {
					out[toID] = append(out[toID], view)
				}
			}
		}
		return rows.Err()
	}

	for start := 0; start < len(ids); start += resourceIDLookupBatchSize {
		end := min(start+resourceIDLookupBatchSize, len(ids))
		chunk := ids[start:end]
		inClause := buildInClause(len(chunk))
		chunkArgs := uint64Args(chunk)

		fromRows, err := db.QueryContext(ctx, `
			select from_resource_id, to_resource_id, relation_type
			from resource_relations
			where relation_type in ('member_of', 'runs_on', 'fronts', 'replicates_to')
			  and from_resource_id in (`+inClause+`)
		`, chunkArgs...)
		if err != nil {
			return nil, err
		}
		if err := scanRelRows(fromRows); err != nil {
			return nil, err
		}

		toRows, err := db.QueryContext(ctx, `
			select from_resource_id, to_resource_id, relation_type
			from resource_relations
			where relation_type in ('member_of', 'runs_on', 'fronts', 'replicates_to')
			  and to_resource_id in (`+inClause+`)
		`, chunkArgs...)
		if err != nil {
			return nil, err
		}
		if err := scanRelRows(toRows); err != nil {
			return nil, err
		}
	}
	return out, nil
}
