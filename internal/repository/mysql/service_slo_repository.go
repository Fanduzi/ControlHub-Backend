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

// ServiceSLORepository persists Service SLO definitions bound to active service
// CIs and evaluates live probe_availability, incident_availability, incident_mttr,
// and change_failure_rate SLIs with strict AccessScope and MFA isolation (ADR-4, ADR-5).
type ServiceSLORepository struct {
	db *sql.DB
}

// NewServiceSLORepository constructs a MySQL-backed ServiceSLORepository.
func NewServiceSLORepository(db *sql.DB) *ServiceSLORepository {
	return &ServiceSLORepository{db: db}
}

const serviceSLOSelectCols = `
	s.id, s.resource_id, r.name, r.display_name,
	r.environment_id, e.slug, e.name, e.tier, r.owner_id,
	s.name, s.description, s.sli_kind, s.target_value, s.window_days, s.severity_filter,
	s.burn_rate_fast_threshold, s.burn_rate_slow_threshold, s.is_active, s.version,
	s.created_by_user_id, s.updated_by_user_id, s.created_at, s.updated_at,
	r.created_at
`

const serviceSLOBaseFrom = `
	from service_slos s
	join resources r on r.id = s.resource_id
	join environments e on e.id = r.environment_id
`

type serviceSLORow struct {
	slo               model.ServiceSLO
	resourceCreatedAt time.Time
}

func scanServiceSLORow(s interface{ Scan(dest ...any) error }) (serviceSLORow, error) {
	var (
		row      serviceSLORow
		isActive int
	)
	if err := s.Scan(
		&row.slo.ID, &row.slo.ResourceID, &row.slo.ResourceName, &row.slo.ResourceDisplayName,
		&row.slo.EnvironmentID, &row.slo.EnvironmentSlug, &row.slo.EnvironmentName, &row.slo.EnvironmentTier, &row.slo.OwnerID,
		&row.slo.Name, &row.slo.Description, &row.slo.SLIKind, &row.slo.TargetValue, &row.slo.WindowDays, &row.slo.SeverityFilter,
		&row.slo.BurnRateFastThreshold, &row.slo.BurnRateSlowThreshold, &isActive, &row.slo.Version,
		&row.slo.CreatedByUserID, &row.slo.UpdatedByUserID, &row.slo.CreatedAt, &row.slo.UpdatedAt,
		&row.resourceCreatedAt,
	); err != nil {
		return serviceSLORow{}, err
	}
	row.slo.IsActive = isActive != 0
	row.slo.CreatedAt = row.slo.CreatedAt.UTC()
	row.slo.UpdatedAt = row.slo.UpdatedAt.UTC()
	row.resourceCreatedAt = row.resourceCreatedAt.UTC()
	return row, nil
}

func (r *ServiceSLORepository) ListServiceSLOs(ctx context.Context, q model.ServiceSLOListQuery, now time.Time) ([]model.ServiceSLOWithEvaluation, int, error) {
	conds := []string{"r.archived_at is null"}
	var args []any

	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		pred, predArgs, applied := scope.ResourceSQLPredicate("r")
		if applied {
			conds = append(conds, "("+pred+")")
			args = append(args, predArgs...)
		}
	}
	if q.ResourceID != nil {
		conds = append(conds, "s.resource_id = ?")
		args = append(args, *q.ResourceID)
	}
	if q.EnvironmentID != nil {
		conds = append(conds, "r.environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.SLIKind != "" {
		conds = append(conds, "s.sli_kind = ?")
		args = append(args, q.SLIKind)
	}
	if q.IsActive != nil {
		if *q.IsActive {
			conds = append(conds, "s.is_active = 1")
		} else {
			conds = append(conds, "s.is_active = 0")
		}
	}

	whereClause := " where " + strings.Join(conds, " and ")
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) `+serviceSLOBaseFrom+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count service slos: %w", err)
	}
	if total == 0 {
		return []model.ServiceSLOWithEvaluation{}, 0, nil
	}

	offset := (q.Page - 1) * q.PageSize
	listArgs := append(append([]any{}, args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+whereClause+`
		order by s.is_active desc, r.name asc, s.sli_kind asc, s.window_days asc, s.id asc
		limit ? offset ?
	`, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list service slos: %w", err)
	}
	defer rows.Close()

	baseRows := make([]serviceSLORow, 0, min(q.PageSize, total))
	for rows.Next() {
		row, scanErr := scanServiceSLORow(rows)
		if scanErr != nil {
			return nil, 0, fmt.Errorf("scan service slo: %w", scanErr)
		}
		baseRows = append(baseRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate service slos: %w", err)
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	items := make([]model.ServiceSLOWithEvaluation, 0, len(baseRows))
	for _, row := range baseRows {
		eval, evalErr := r.evaluateSLO(ctx, row.slo, row.resourceCreatedAt, nowUTC)
		if evalErr != nil {
			return nil, 0, evalErr
		}
		items = append(items, model.ServiceSLOWithEvaluation{
			ServiceSLO: row.slo,
			Evaluation: eval,
		})
	}
	return items, total, nil
}

func (r *ServiceSLORepository) GetServiceSLOByID(ctx context.Context, id uint64, now time.Time) (model.ServiceSLOWithEvaluation, error) {
	conds := []string{"s.id = ?", "r.archived_at is null"}
	args := []any{id}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		pred, predArgs, applied := scope.ResourceSQLPredicate("r")
		if applied {
			conds = append(conds, "("+pred+")")
			args = append(args, predArgs...)
		}
	}

	row, err := scanServiceSLORow(r.db.QueryRowContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+`
		where `+strings.Join(conds, " and "), args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServiceSLOWithEvaluation{}, service.ErrSLONotFound
		}
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("get service slo: %w", err)
	}
	tier := row.slo.EnvironmentTier
	if err := service.RequirePersonalMFAForProductionTier(ctx, &tier); err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}
	eval, err := r.evaluateSLO(ctx, row.slo, row.resourceCreatedAt, now.UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: row.slo,
		Evaluation: eval,
	}, nil
}

func (r *ServiceSLORepository) CreateServiceSLOWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.ServiceSLOCreateRequest,
	now time.Time,
) (model.ServiceSLOWithEvaluation, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("begin create service slo tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	resConds := []string{"r.id = ?", "r.archived_at is null"}
	resArgs := []any{req.ResourceID}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		pred, predArgs, applied := scope.ResourceSQLPredicate("r")
		if applied {
			resConds = append(resConds, "("+pred+")")
			resArgs = append(resArgs, predArgs...)
		}
	}

	var resType, envTier string
	if err := tx.QueryRowContext(ctx, `
		select r.resource_type, e.tier
		from resources r
		join environments e on e.id = r.environment_id
		where `+strings.Join(resConds, " and ")+`
		for share of r
	`, resArgs...).Scan(&resType, &envTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServiceSLOWithEvaluation{}, service.ErrResourceNotFound
		}
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("verify slo target resource: %w", err)
	}
	if resType != string(model.ResourceTypeService) {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: SLOs can only be attached to active service resources", service.ErrValidationFailed)
	}
	if err := service.RequireMFAForProductionTier(ctx, &envTier); err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}

	isActiveInt := 1
	if req.IsActive != nil && !*req.IsActive {
		isActiveInt = 0
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into service_slos (
			resource_id, name, description, sli_kind, target_value, window_days,
			severity_filter, burn_rate_fast_threshold, burn_rate_slow_threshold,
			is_active, version, created_by_user_id, updated_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, req.ResourceID, req.Name, req.Description, req.SLIKind, req.TargetValue, req.WindowDays,
		req.SeverityFilter, *req.BurnRateFastThreshold, *req.BurnRateSlowThreshold,
		isActiveInt, actorUserID, actorUserID, nowUTC, nowUTC)
	if err != nil {
		if isMySQLDuplicateKeyErr(err) {
			return model.ServiceSLOWithEvaluation{}, service.ErrSLOConflict
		}
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("insert service slo: %w", err)
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("service slo insert id: %w", err)
	}
	sloID := uint64(newID)
	resID := req.ResourceID
	changes := []model.AuditChange{
		{Field: "slo.id", Operation: model.AuditChangeAdd, After: sloID},
		{Field: "slo.resourceId", Operation: model.AuditChangeAdd, After: resID},
		{Field: "slo.sliKind", Operation: model.AuditChangeAdd, After: req.SLIKind},
		{Field: "slo.targetValue", Operation: model.AuditChangeAdd, After: req.TargetValue},
		{Field: "slo.windowDays", Operation: model.AuditChangeAdd, After: req.WindowDays},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "slo.created", changes); err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}

	row, err := scanServiceSLORow(tx.QueryRowContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+` where s.id = ?
	`, sloID))
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("load created service slo: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("commit create service slo tx: %w", err)
	}
	eval, err := r.evaluateSLO(ctx, row.slo, row.resourceCreatedAt, nowUTC)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: row.slo,
		Evaluation: eval,
	}, nil
}

func (r *ServiceSLORepository) UpdateServiceSLOWithAudit(
	ctx context.Context,
	actorUserID uint64,
	id uint64,
	req model.ServiceSLOPatchRequest,
	now time.Time,
) (model.ServiceSLOWithEvaluation, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("begin update service slo tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	conds := []string{"s.id = ?", "r.archived_at is null"}
	args := []any{id}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		pred, predArgs, applied := scope.ResourceSQLPredicate("r")
		if applied {
			conds = append(conds, "("+pred+")")
			args = append(args, predArgs...)
		}
	}

	cur, err := scanServiceSLORow(tx.QueryRowContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+`
		where `+strings.Join(conds, " and ")+`
		for update of s
	`, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServiceSLOWithEvaluation{}, service.ErrSLONotFound
		}
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("lock service slo: %w", err)
	}
	tier := cur.slo.EnvironmentTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}

	nextName := cur.slo.Name
	if req.Name != nil {
		nextName = *req.Name
	}
	nextDesc := cur.slo.Description
	if req.Description != nil {
		nextDesc = *req.Description
	}
	nextTarget := cur.slo.TargetValue
	if req.TargetValue != nil {
		v, vErr := model.ValidateSLOTargetValue(cur.slo.SLIKind, *req.TargetValue)
		if vErr != nil {
			return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, vErr)
		}
		nextTarget = v
	}
	nextSeverity := cur.slo.SeverityFilter
	if req.SeverityFilter != nil {
		sf, sfErr := model.ValidateSLOSeverityFilter(cur.slo.SLIKind, *req.SeverityFilter)
		if sfErr != nil {
			return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, sfErr)
		}
		nextSeverity = sf
	}
	nextFast := cur.slo.BurnRateFastThreshold
	if req.BurnRateFastThreshold != nil {
		nextFast = *req.BurnRateFastThreshold
	}
	nextSlow := cur.slo.BurnRateSlowThreshold
	if req.BurnRateSlowThreshold != nil {
		nextSlow = *req.BurnRateSlowThreshold
	}
	var thrErr error
	nextFast, nextSlow, thrErr = model.ValidateSLOBurnThresholds(nextFast, nextSlow)
	if thrErr != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, thrErr)
	}
	nextActive := cur.slo.IsActive
	if req.IsActive != nil {
		nextActive = *req.IsActive
	}
	nextActiveInt := 0
	if nextActive {
		nextActiveInt = 1
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update service_slos
		set name = ?,
		    description = ?,
		    target_value = ?,
		    severity_filter = ?,
		    burn_rate_fast_threshold = ?,
		    burn_rate_slow_threshold = ?,
		    is_active = ?,
		    version = version + 1,
		    updated_by_user_id = ?,
		    updated_at = ?
		where id = ?
	`, nextName, nextDesc, nextTarget, nextSeverity, nextFast, nextSlow, nextActiveInt, actorUserID, nowUTC, cur.slo.ID); err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("update service slo: %w", err)
	}

	resID := cur.slo.ResourceID
	changes := []model.AuditChange{
		{Field: "slo.id", Operation: model.AuditChangeUpdate, After: cur.slo.ID},
		{Field: "slo.targetValue", Operation: model.AuditChangeUpdate, Before: cur.slo.TargetValue, After: nextTarget},
		{Field: "slo.isActive", Operation: model.AuditChangeUpdate, Before: cur.slo.IsActive, After: nextActive},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "slo.updated", changes); err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}

	updated, err := scanServiceSLORow(tx.QueryRowContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+` where s.id = ?
	`, cur.slo.ID))
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("reload updated service slo: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ServiceSLOWithEvaluation{}, fmt.Errorf("commit update service slo tx: %w", err)
	}
	eval, err := r.evaluateSLO(ctx, updated.slo, updated.resourceCreatedAt, nowUTC)
	if err != nil {
		return model.ServiceSLOWithEvaluation{}, err
	}
	return model.ServiceSLOWithEvaluation{
		ServiceSLO: updated.slo,
		Evaluation: eval,
	}, nil
}

func (r *ServiceSLORepository) DeleteServiceSLOWithAudit(ctx context.Context, actorUserID, id uint64, now time.Time) error {
	_ = now
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete service slo tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	conds := []string{"s.id = ?", "r.archived_at is null"}
	args := []any{id}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		pred, predArgs, applied := scope.ResourceSQLPredicate("r")
		if applied {
			conds = append(conds, "("+pred+")")
			args = append(args, predArgs...)
		}
	}

	cur, err := scanServiceSLORow(tx.QueryRowContext(ctx, `
		select `+serviceSLOSelectCols+serviceSLOBaseFrom+`
		where `+strings.Join(conds, " and ")+`
		for update of s
	`, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrSLONotFound
		}
		return fmt.Errorf("lock service slo for delete: %w", err)
	}
	tier := cur.slo.EnvironmentTier
	if err := service.RequireMFAForProductionTier(ctx, &tier); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `delete from service_slos where id = ?`, cur.slo.ID); err != nil {
		return fmt.Errorf("delete service slo: %w", err)
	}
	resID := cur.slo.ResourceID
	changes := []model.AuditChange{
		{Field: "slo.id", Operation: model.AuditChangeRemove, Before: cur.slo.ID},
		{Field: "slo.resourceId", Operation: model.AuditChangeRemove, Before: resID},
		{Field: "slo.sliKind", Operation: model.AuditChangeRemove, Before: cur.slo.SLIKind},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "slo.deleted", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete service slo tx: %w", err)
	}
	return nil
}

func (r *ServiceSLORepository) evaluateSLO(ctx context.Context, slo model.ServiceSLO, resourceCreatedAt, now time.Time) (model.ServiceSLOEvaluation, error) {
	winEnd := now.UTC()
	winStart := winEnd.Add(-time.Duration(slo.WindowDays) * 24 * time.Hour)

	switch slo.SLIKind {
	case model.SLIKindProbeAvailability:
		return r.evalProbeAvailability(ctx, slo, winStart, winEnd)
	case model.SLIKindIncidentAvailability:
		return r.evalIncidentAvailability(ctx, slo, winStart, winEnd, resourceCreatedAt)
	case model.SLIKindIncidentMTTR:
		return r.evalIncidentMTTR(ctx, slo, winStart, winEnd)
	case model.SLIKindChangeFailureRate:
		return r.evalChangeFailureRate(ctx, slo, winStart, winEnd)
	default:
		return model.ServiceSLOEvaluation{
			WindowStart:  winStart,
			WindowEnd:    winEnd,
			DataStatus:   model.SLODataStatusInsufficientData,
			BudgetStatus: model.SLOBudgetStatusInsufficientData,
		}, nil
	}
}

func (r *ServiceSLORepository) evalProbeAvailability(ctx context.Context, slo model.ServiceSLO, winStart, winEnd time.Time) (model.ServiceSLOEvaluation, error) {
	queryRange := func(start, end time.Time) (model.ProbeBucketCounts, error) {
		var c model.ProbeBucketCounts
		if err := r.db.QueryRowContext(ctx, `
			select
				coalesce(sum(healthy_count), 0),
				coalesce(sum(warning_count), 0),
				coalesce(sum(critical_count), 0),
				coalesce(sum(unknown_count), 0)
			from resource_health_probe_buckets
			where resource_id = ?
			  and bucket_start >= ?
			  and bucket_start <= ?
		`, slo.ResourceID, start.UTC().Truncate(time.Hour), end.UTC().Truncate(time.Hour)).Scan(
			&c.Healthy, &c.Warning, &c.Critical, &c.Unknown,
		); err != nil {
			return model.ProbeBucketCounts{}, fmt.Errorf("query probe buckets: %w", err)
		}
		return c, nil
	}
	winCounts, err := queryRange(winStart, winEnd)
	if err != nil {
		return model.ServiceSLOEvaluation{}, err
	}
	counts1h, err := queryRange(winEnd.Add(-1*time.Hour), winEnd)
	if err != nil {
		return model.ServiceSLOEvaluation{}, err
	}
	counts6h, err := queryRange(winEnd.Add(-6*time.Hour), winEnd)
	if err != nil {
		return model.ServiceSLOEvaluation{}, err
	}
	return model.EvaluateProbeAvailabilitySLO(slo, winStart, winEnd, winCounts, counts1h, counts6h), nil
}

func sloSeverityClause(filter string) string {
	switch filter {
	case model.SLOSeverityFilterP1Only:
		return " and i.severity = 'p1'"
	case model.SLOSeverityFilterP1P2:
		return " and i.severity in ('p1', 'p2')"
	default:
		return ""
	}
}

func (r *ServiceSLORepository) evalIncidentAvailability(ctx context.Context, slo model.ServiceSLO, winStart, winEnd, resourceCreatedAt time.Time) (model.ServiceSLOEvaluation, error) {
	rows, err := r.db.QueryContext(ctx, `
		select i.triggered_at, i.resolved_at
		from incidents i
		where i.resource_id = ?
		  and i.triggered_at < ?
		  and (i.resolved_at is null or i.resolved_at > ?)
	`+sloSeverityClause(slo.SeverityFilter), slo.ResourceID, winEnd, winStart)
	if err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("query incident availability intervals: %w", err)
	}
	defer rows.Close()

	var intervals []model.TimeInterval
	for rows.Next() {
		var (
			trig time.Time
			res  sql.NullTime
		)
		if err := rows.Scan(&trig, &res); err != nil {
			return model.ServiceSLOEvaluation{}, fmt.Errorf("scan incident interval: %w", err)
		}
		end := winEnd
		if res.Valid {
			end = res.Time.UTC()
		}
		intervals = append(intervals, model.TimeInterval{Start: trig.UTC(), End: end})
	}
	if err := rows.Err(); err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("iterate incident intervals: %w", err)
	}
	return model.EvaluateIncidentAvailabilitySLO(slo, winStart, winEnd, resourceCreatedAt, intervals), nil
}

func (r *ServiceSLORepository) evalIncidentMTTR(ctx context.Context, slo model.ServiceSLO, winStart, winEnd time.Time) (model.ServiceSLOEvaluation, error) {
	rows, err := r.db.QueryContext(ctx, `
		select i.triggered_at, i.resolved_at
		from incidents i
		where i.resource_id = ?
		  and i.status = 'resolved'
		  and i.resolved_at is not null
		  and i.resolved_at >= ?
		  and i.resolved_at <= ?
	`+sloSeverityClause(slo.SeverityFilter), slo.ResourceID, winStart, winEnd)
	if err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("query incident mttr samples: %w", err)
	}
	defer rows.Close()

	var samples []float64
	for rows.Next() {
		var trig, res time.Time
		if err := rows.Scan(&trig, &res); err != nil {
			return model.ServiceSLOEvaluation{}, fmt.Errorf("scan incident mttr row: %w", err)
		}
		d := res.UTC().Sub(trig.UTC()).Seconds()
		if d < 0 {
			d = 0
		}
		samples = append(samples, d)
	}
	if err := rows.Err(); err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("iterate incident mttr rows: %w", err)
	}
	return model.EvaluateIncidentMTTRSLO(slo, winStart, winEnd, samples), nil
}

func (r *ServiceSLORepository) evalChangeFailureRate(ctx context.Context, slo model.ServiceSLO, winStart, winEnd time.Time) (model.ServiceSLOEvaluation, error) {
	var terminalTotal, failedOrIncidentLinked int64
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			count(distinct case
				when c.status in ('failed', 'rolled_back')
				  or c.linked_incident_id is not null
				  or exists (select 1 from incident_links il where il.link_type = 'change' and il.target_id = c.id)
				then c.id else null end)
		from change_requests c
		where c.resource_id = ?
		  and c.completed_at >= ?
		  and c.completed_at <= ?
		  and c.status in ('completed', 'failed', 'rolled_back')
	`, slo.ResourceID, winStart, winEnd).Scan(&terminalTotal, &failedOrIncidentLinked); err != nil {
		return model.ServiceSLOEvaluation{}, fmt.Errorf("query slo change failure rate: %w", err)
	}
	return model.EvaluateChangeFailureRateSLO(slo, winStart, winEnd, failedOrIncidentLinked, terminalTotal), nil
}

func isMySQLDuplicateKeyErr(err error) bool {
	var mysqlErr *mysqldriver.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

var _ service.ServiceSLORepository = (*ServiceSLORepository)(nil)
