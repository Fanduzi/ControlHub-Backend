package mysql

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func (r *SREMetricsRepository) fillIncidentOpenedTrends(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
	points []model.SRETrendPoint,
	indexByDate map[string]int,
) error {
	where := []string{"i.triggered_at >= ?", "i.triggered_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id", "e")
	rows, err := r.db.QueryContext(ctx, `
		select date_format(i.triggered_at, '%Y-%m-%d') as d, count(*)
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		where `+strings.Join(where, " and ")+`
		group by d
	`, args...)
	if err != nil {
		return fmt.Errorf("sre trend incidents opened: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var cnt int
		if err := rows.Scan(&day, &cnt); err != nil {
			return err
		}
		if idx, ok := indexByDate[day]; ok {
			points[idx].IncidentsOpened = cnt
		}
	}
	return rows.Err()
}

func (r *SREMetricsRepository) fillIncidentResolvedTrends(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
	points []model.SRETrendPoint,
	indexByDate map[string]int,
	mttrSamplesByDay map[string][]float64,
) error {
	where := []string{"i.status = 'resolved'", "i.resolved_at is not null", "i.resolved_at >= ?", "i.resolved_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id", "e")
	rows, err := r.db.QueryContext(ctx, `
		select i.triggered_at, i.resolved_at
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		where `+strings.Join(where, " and "), args...)
	if err != nil {
		return fmt.Errorf("sre trend incidents resolved: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var triggeredAt, resolvedAt time.Time
		if err := rows.Scan(&triggeredAt, &resolvedAt); err != nil {
			return err
		}
		day := resolvedAt.UTC().Format("2006-01-02")
		if idx, ok := indexByDate[day]; ok {
			points[idx].IncidentsResolved++
			d := resolvedAt.UTC().Sub(triggeredAt.UTC()).Seconds()
			if d < 0 {
				d = 0
			}
			mttrSamplesByDay[day] = append(mttrSamplesByDay[day], d)
		}
	}
	return rows.Err()
}

func (r *SREMetricsRepository) fillChangeTrends(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
	points []model.SRETrendPoint,
	indexByDate map[string]int,
) error {
	where := []string{"c.completed_at >= ?", "c.completed_at <= ?", "c.status in ('completed', 'failed', 'rolled_back')"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id", "e")
	rows, err := r.db.QueryContext(ctx, `
		select date_format(c.completed_at, '%Y-%m-%d') as d,
		       coalesce(sum(case when c.status = 'completed' then 1 else 0 end), 0),
		       coalesce(sum(case when c.status in ('failed', 'rolled_back') then 1 else 0 end), 0)
		from change_requests c
		left join environments e on e.id = c.scope_environment_id
		where `+strings.Join(where, " and ")+`
		group by d
	`, args...)
	if err != nil {
		return fmt.Errorf("sre trend changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var completed, failed int
		if err := rows.Scan(&day, &completed, &failed); err != nil {
			return err
		}
		if idx, ok := indexByDate[day]; ok {
			points[idx].ChangesCompleted = completed
			points[idx].ChangesFailed = failed
		}
	}
	return rows.Err()
}

func (r *SREMetricsRepository) fillDeploymentTrends(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
	points []model.SRETrendPoint,
	indexByDate map[string]int,
) error {
	where := []string{"sd.deployed_at >= ?", "sd.deployed_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendResourceFilters(where, args, filters, q, "r", "sd.environment_id", "e")
	rows, err := r.db.QueryContext(ctx, `
		select date_format(sd.deployed_at, '%Y-%m-%d') as d, count(*)
		from service_deployments sd
		join resources r on r.id = sd.service_resource_id
		join environments e on e.id = sd.environment_id
		where `+strings.Join(where, " and ")+`
		group by d
	`, args...)
	if err != nil {
		return fmt.Errorf("sre trend deployments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var cnt int
		if err := rows.Scan(&day, &cnt); err != nil {
			return err
		}
		if idx, ok := indexByDate[day]; ok {
			points[idx].DeploymentsCount = cnt
		}
	}
	return rows.Err()
}

func (r *SREMetricsRepository) fillRunbookTrends(
	ctx context.Context,
	q model.SREMetricsQuery,
	filters resolvedSREFilters,
	from, to time.Time,
	points []model.SRETrendPoint,
	indexByDate map[string]int,
) error {
	where := []string{"re.dry_run = 0", "re.created_at >= ?", "re.created_at <= ?"}
	args := []any{from.UTC(), to.UTC()}
	where, args = appendDenormalizedFilters(where, args, filters, q, "re.scope_environment_id", "re.scope_owner_id", "re.owning_team_id", "e")
	rows, err := r.db.QueryContext(ctx, `
		select date_format(re.created_at, '%Y-%m-%d') as d, count(*)
		from runbook_executions re
		left join environments e on e.id = re.scope_environment_id
		where `+strings.Join(where, " and ")+`
		group by d
	`, args...)
	if err != nil {
		return fmt.Errorf("sre trend runbook executions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var cnt int
		if err := rows.Scan(&day, &cnt); err != nil {
			return err
		}
		if idx, ok := indexByDate[day]; ok {
			points[idx].RunbookExecutions = cnt
		}
	}
	return rows.Err()
}
