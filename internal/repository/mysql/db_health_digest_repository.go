package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// DBHealthDigestRepository aggregates bounded read-only database fleet health,
// recent slow-query snapshots, open DB incidents, and pending approval backlog
// strictly from ControlHub's own persisted tables (zero live target DB probes),
// enforcing live AccessScope on every query.
type DBHealthDigestRepository struct {
	db *sql.DB
}

// NewDBHealthDigestRepository constructs a MySQL-backed DBHealthDigestRepository.
func NewDBHealthDigestRepository(db *sql.DB) *DBHealthDigestRepository {
	return &DBHealthDigestRepository{db: db}
}

// AggregateDigest reads persisted fleet health, top degraded targets, top slow
// queries within lookbackHours, open DB incidents, and pending approvals.
func (r *DBHealthDigestRepository) AggregateDigest(
	ctx context.Context,
	lookbackHours int,
	topLimit int,
	excludeProduction bool,
	includeSlowQueries bool,
	now time.Time,
) (model.DBHealthDigestSummary, error) {
	if r == nil || r.db == nil {
		return model.DBHealthDigestSummary{
			GeneratedAt:        now.UTC(),
			LookbackHours:      lookbackHours,
			TopDegradedTargets: []model.DBHealthDigestDegradedTarget{},
			TopSlowQueries:     []model.DBHealthDigestSlowQuery{},
			TopScoreDrops:      []model.DBHealthDigestScoreDrop{},
			TopCapacityRisks:   []model.DBHealthDigestCapacityRisk{},
		}, nil
	}
	nowUTC := now.UTC()
	cutoff := nowUTC.Add(-time.Duration(lookbackHours) * time.Hour)

	fleetHealth, topDegraded, err := r.loadFleetHealthAndDegraded(ctx, topLimit, excludeProduction)
	if err != nil {
		return model.DBHealthDigestSummary{}, err
	}
	topSlow := []model.DBHealthDigestSlowQuery{}
	if includeSlowQueries {
		topSlow, err = r.loadTopSlowQueries(ctx, cutoff, topLimit, excludeProduction)
		if err != nil {
			return model.DBHealthDigestSummary{}, err
		}
	}
	openIncidents, err := r.countOpenDBIncidents(ctx, excludeProduction)
	if err != nil {
		return model.DBHealthDigestSummary{}, err
	}
	pending, err := r.loadPendingApprovals(ctx, excludeProduction)
	if err != nil {
		return model.DBHealthDigestSummary{}, err
	}
	profileSummary, topScoreDrops, topCapacityRisks, err := r.loadHealthProfileDigestSections(ctx, topLimit, excludeProduction)
	if err != nil {
		return model.DBHealthDigestSummary{}, err
	}

	return model.DBHealthDigestSummary{
		GeneratedAt:          nowUTC,
		LookbackHours:        lookbackHours,
		FleetHealth:          fleetHealth,
		TopDegradedTargets:   topDegraded,
		TopSlowQueries:       topSlow,
		PendingApprovals:     pending,
		OpenIncidentsCount:   openIncidents,
		HealthProfileSummary: profileSummary,
		TopScoreDrops:        topScoreDrops,
		TopCapacityRisks:     topCapacityRisks,
	}, nil
}

func (r *DBHealthDigestRepository) loadFleetHealthAndDegraded(
	ctx context.Context,
	topLimit int,
	excludeProduction bool,
) (model.DBHealthDigestFleetHealth, []model.DBHealthDigestDegradedTarget, error) {
	query := `
		SELECT t.resource_id,
		       COALESCE(r.display_name, ''),
		       t.engine,
		       COALESCE(e.name, ''),
		       s.status,
		       s.replication_lag_ms,
		       s.blocked_sessions,
		       s.max_lock_wait_ms,
		       s.deadlock_delta,
		       s.pg_xid_freeze_ratio_pct,
		       s.captured_at
		FROM db_diagnostic_targets t
		JOIN resources r ON r.id = t.resource_id
		LEFT JOIN environments e ON e.id = r.environment_id
		LEFT JOIN (
			SELECT resource_id, target_generation, status,
			       replication_lag_ms, blocked_sessions, max_lock_wait_ms,
			       deadlock_delta, pg_xid_freeze_ratio_pct, captured_at,
			       ROW_NUMBER() OVER (PARTITION BY resource_id, target_generation ORDER BY captured_at DESC, id DESC) AS rn
			FROM db_diagnostic_snapshots
		) s ON s.resource_id = t.resource_id AND s.target_generation = t.target_generation AND s.rn = 1
		WHERE t.enabled = 1
		  AND r.archived_at IS NULL
	`
	var args []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if excludeProduction {
		query += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	query += " ORDER BY t.resource_id ASC"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return model.DBHealthDigestFleetHealth{}, nil, fmt.Errorf("aggregate db fleet health: %w", err)
	}
	defer rows.Close()

	var (
		fh       model.DBHealthDigestFleetHealth
		degraded []model.DBHealthDigestDegradedTarget
	)
	for rows.Next() {
		var (
			resID    uint64
			dispName string
			engine   string
			envName  string
			status   sql.NullString
			lagMs    sql.NullInt64
			blocked  sql.Null[uint32]
			lockMs   sql.Null[uint64]
			deadlock sql.Null[uint32]
			xidPct   sql.NullFloat64
			captured sql.NullTime
		)
		if scanErr := rows.Scan(
			&resID, &dispName, &engine, &envName, &status,
			&lagMs, &blocked, &lockMs, &deadlock, &xidPct, &captured,
		); scanErr != nil {
			return model.DBHealthDigestFleetHealth{}, nil, fmt.Errorf("scan db fleet health row: %w", scanErr)
		}
		fh.TotalTargets++
		if !status.Valid || status.String == "" {
			fh.NoSnapshotCount++
			continue
		}
		switch status.String {
		case model.DBDiagStatusHealthy:
			fh.HealthyCount++
		case model.DBDiagStatusWarning:
			fh.WarningCount++
		case model.DBDiagStatusCritical:
			fh.CriticalCount++
		case model.DBDiagStatusUnreachable:
			fh.UnreachableCount++
		default:
			fh.NoSnapshotCount++
			continue
		}
		if status.String != model.DBDiagStatusHealthy {
			item := model.DBHealthDigestDegradedTarget{
				ResourceID:      resID,
				DisplayName:     dispName,
				Engine:          engine,
				EnvironmentName: envName,
				Status:          status.String,
			}
			if lagMs.Valid {
				v := lagMs.Int64
				item.ReplicationLagMs = &v
			}
			if blocked.Valid {
				v := blocked.V
				item.BlockedSessions = &v
			}
			if lockMs.Valid {
				v := lockMs.V
				item.MaxLockWaitMs = &v
			}
			if deadlock.Valid {
				v := deadlock.V
				item.DeadlockDelta = &v
			}
			if xidPct.Valid {
				v := model.RoundTwoDecimals(xidPct.Float64)
				item.PGXIDFreezePct = &v
			}
			if captured.Valid {
				ts := captured.Time.UTC()
				item.CapturedAt = &ts
			}
			degraded = append(degraded, item)
		}
	}
	if err := rows.Err(); err != nil {
		return model.DBHealthDigestFleetHealth{}, nil, fmt.Errorf("iterate db fleet health: %w", err)
	}

	sort.Slice(degraded, func(i, j int) bool {
		ri, rj := digestStatusSeverityRank(degraded[i].Status), digestStatusSeverityRank(degraded[j].Status)
		if ri != rj {
			return ri < rj
		}
		li, lj := ptrInt64Val(degraded[i].ReplicationLagMs), ptrInt64Val(degraded[j].ReplicationLagMs)
		if li != lj {
			return li > lj
		}
		wi, wj := ptrUint64Val(degraded[i].MaxLockWaitMs), ptrUint64Val(degraded[j].MaxLockWaitMs)
		if wi != wj {
			return wi > wj
		}
		xi, xj := ptrFloat64Val(degraded[i].PGXIDFreezePct), ptrFloat64Val(degraded[j].PGXIDFreezePct)
		if xi != xj {
			return xi > xj
		}
		di, dj := ptrUint32Val(degraded[i].DeadlockDelta), ptrUint32Val(degraded[j].DeadlockDelta)
		if di != dj {
			return di > dj
		}
		return degraded[i].ResourceID < degraded[j].ResourceID
	})
	if topLimit > 0 && len(degraded) > topLimit {
		degraded = degraded[:topLimit]
	}
	if degraded == nil {
		degraded = []model.DBHealthDigestDegradedTarget{}
	}
	return fh, degraded, nil
}

func (r *DBHealthDigestRepository) loadTopSlowQueries(
	ctx context.Context,
	cutoff time.Time,
	topLimit int,
	excludeProduction bool,
) ([]model.DBHealthDigestSlowQuery, error) {
	if topLimit <= 0 {
		return []model.DBHealthDigestSlowQuery{}, nil
	}
	query := `
		SELECT sq.resource_id,
		       COALESCE(r.display_name, ''),
		       sq.engine,
		       sq.schema_name,
		       sq.digest,
		       sq.digest_text,
		       sq.count_star,
		       sq.total_latency_ms,
		       sq.avg_latency_ms,
		       sq.max_latency_ms,
		       sq.window_delta_total_latency_ms,
		       sq.full_scan_count,
		       sq.captured_at
		FROM (
			SELECT s.resource_id, s.target_generation, s.engine, s.schema_name, s.digest, s.digest_text,
			       s.count_star, s.total_latency_ms, s.avg_latency_ms, s.max_latency_ms,
			       SUM(s.delta_total_latency_ms) OVER (PARTITION BY s.resource_id, s.target_generation, s.schema_name, s.digest) AS window_delta_total_latency_ms,
			       s.full_scan_count, s.captured_at, s.id,
			       ROW_NUMBER() OVER (PARTITION BY s.resource_id, s.target_generation, s.schema_name, s.digest ORDER BY s.captured_at DESC, s.id DESC) AS rn
			FROM db_slow_query_snapshots s
			WHERE s.captured_at >= ?
		) sq
		JOIN db_diagnostic_targets t ON t.resource_id = sq.resource_id AND t.target_generation = sq.target_generation AND t.enabled = 1
		JOIN resources r ON r.id = t.resource_id AND r.archived_at IS NULL
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE sq.rn = 1
	`
	args := []any{cutoff.UTC().Truncate(time.Microsecond)}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if excludeProduction {
		query += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	query += " ORDER BY CASE WHEN sq.window_delta_total_latency_ms IS NOT NULL THEN 0 ELSE 1 END ASC, COALESCE(sq.window_delta_total_latency_ms, 0) DESC, sq.total_latency_ms DESC, sq.id DESC LIMIT ?"
	args = append(args, topLimit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate top slow queries: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBHealthDigestSlowQuery, 0, topLimit)
	for rows.Next() {
		var (
			item       model.DBHealthDigestSlowQuery
			digestText sql.NullString
			deltaLat   sql.NullFloat64
		)
		if scanErr := rows.Scan(
			&item.ResourceID,
			&item.DisplayName,
			&item.Engine,
			&item.SchemaName,
			&item.Digest,
			&digestText,
			&item.CountStar,
			&item.TotalLatencyMs,
			&item.AvgLatencyMs,
			&item.MaxLatencyMs,
			&deltaLat,
			&item.FullScanCount,
			&item.CapturedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan top slow query row: %w", scanErr)
		}
		item.TotalLatencyMs = model.RoundTwoDecimals(item.TotalLatencyMs)
		item.AvgLatencyMs = model.RoundTwoDecimals(item.AvgLatencyMs)
		item.MaxLatencyMs = model.RoundTwoDecimals(item.MaxLatencyMs)
		item.CapturedAt = item.CapturedAt.UTC()
		if digestText.Valid && strings.TrimSpace(digestText.String) != "" {
			item.DigestPreview = truncateDigestPreview(digestText.String, 160)
		}
		if deltaLat.Valid {
			v := model.RoundTwoDecimals(deltaLat.Float64)
			item.DeltaLatencyMs = &v
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate top slow queries: %w", err)
	}
	return items, nil
}

func (r *DBHealthDigestRepository) countOpenDBIncidents(ctx context.Context, excludeProduction bool) (int, error) {
	query := `
		SELECT COUNT(*)
		FROM incidents i
		JOIN resources r ON r.id = i.resource_id
		LEFT JOIN environments e ON e.id = i.scope_environment_id
		WHERE i.status <> 'resolved'
		  AND r.resource_type IN ('database_instance', 'database_cluster')
		  AND r.archived_at IS NULL
	`
	var args []any
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if excludeProduction {
		query += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	var count int
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count open database incidents: %w", err)
	}
	return count, nil
}

func (r *DBHealthDigestRepository) loadPendingApprovals(ctx context.Context, excludeProduction bool) (model.DBHealthDigestPendingApprovals, error) {
	var out model.DBHealthDigestPendingApprovals

	// 1. Pending change requests.
	chgQuery := `
		SELECT COUNT(*)
		FROM change_requests c
		LEFT JOIN environments e ON e.id = c.scope_environment_id
		WHERE c.status = 'pending_approval'
	`
	var chgArgs []any
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		chgQuery += " AND (" + pred + ")"
		chgArgs = append(chgArgs, predArgs...)
	}
	if excludeProduction {
		chgQuery += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	if err := r.db.QueryRowContext(ctx, chgQuery, chgArgs...).Scan(&out.PendingChanges); err != nil {
		return out, fmt.Errorf("count pending change requests: %w", err)
	}

	// 2. Pending data export tickets.
	expQuery := `
		SELECT COUNT(*)
		FROM data_export_requests d
		JOIN resources r ON r.id = d.target_resource_id
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE d.status = 'pending_approval'
		  AND r.archived_at IS NULL
	`
	var expArgs []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		expQuery += " AND (" + pred + ")"
		expArgs = append(expArgs, predArgs...)
	}
	if excludeProduction {
		expQuery += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	if err := r.db.QueryRowContext(ctx, expQuery, expArgs...).Scan(&out.PendingDataExports); err != nil {
		return out, fmt.Errorf("count pending data export tickets: %w", err)
	}

	// 3. Pending query access requests (including disclosure_reveal breakdown).
	qarQuery := `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN qar.kind = 'disclosure_reveal' THEN 1 ELSE 0 END), 0)
		FROM query_access_requests qar
		JOIN resources r ON r.id = qar.target_resource_id
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE qar.status = 'pending'
		  AND r.archived_at IS NULL
	`
	var qarArgs []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		qarQuery += " AND (" + pred + ")"
		qarArgs = append(qarArgs, predArgs...)
	}
	if excludeProduction {
		qarQuery += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	if err := r.db.QueryRowContext(ctx, qarQuery, qarArgs...).Scan(&out.PendingQueryAccessRequests, &out.PendingDisclosureReveals); err != nil {
		return out, fmt.Errorf("count pending query access requests: %w", err)
	}

	out.TotalPending = out.PendingChanges + out.PendingDataExports + out.PendingQueryAccessRequests
	return out, nil
}

func (r *DBHealthDigestRepository) loadHealthProfileDigestSections(
	ctx context.Context,
	topLimit int,
	excludeProduction bool,
) (
	model.DBHealthDigestProfileSummary,
	[]model.DBHealthDigestScoreDrop,
	[]model.DBHealthDigestCapacityRisk,
	error,
) {
	query := `
		SELECT t.resource_id,
		       COALESCE(NULLIF(r.display_name, ''), r.name),
		       t.engine,
		       COALESCE(e.slug, ''),
		       s.overall_score,
		       s.grade,
		       s.total_storage_bytes,
		       s.estimated_daily_growth_bytes,
		       s.days_until_capacity_threshold,
		       s.profile_json,
		       (
		           SELECT p.overall_score
		           FROM db_health_profile_snapshots p
		           WHERE p.resource_id = t.resource_id
		             AND p.target_generation = t.target_generation
		             AND p.overall_score IS NOT NULL
		             AND p.captured_at <= DATE_SUB(s.captured_at, INTERVAL 24 HOUR)
		           ORDER BY p.captured_at DESC, p.id DESC
		           LIMIT 1
		       ) AS prev_score_24h
		FROM db_diagnostic_targets t
		JOIN resources r ON r.id = t.resource_id
		LEFT JOIN environments e ON e.id = r.environment_id
		JOIN (
			SELECT resource_id, target_generation, overall_score, grade,
			       total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold,
			       captured_at, profile_json,
			       ROW_NUMBER() OVER (PARTITION BY resource_id, target_generation ORDER BY captured_at DESC, id DESC) AS rn
			FROM db_health_profile_snapshots
		) s ON s.resource_id = t.resource_id AND s.target_generation = t.target_generation AND s.rn = 1
		WHERE t.enabled = 1
		  AND r.archived_at IS NULL
	`
	var args []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if excludeProduction {
		query += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	query += " ORDER BY t.resource_id ASC"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return model.DBHealthDigestProfileSummary{}, nil, nil, fmt.Errorf("aggregate health profile digest sections: %w", err)
	}
	defer rows.Close()

	var (
		summary       model.DBHealthDigestProfileSummary
		scoreSum      int
		drops         = make([]model.DBHealthDigestScoreDrop, 0)
		capacityRisks = make([]model.DBHealthDigestCapacityRisk, 0)
	)
	for rows.Next() {
		var (
			resID        uint64
			resName      string
			engine       string
			envSlug      string
			score        sql.NullInt64
			grade        string
			totalStorage sql.Null[uint64]
			dailyGrowth  sql.NullInt64
			runwayDays   sql.Null[uint32]
			profileRaw   []byte
			prevScore    sql.NullInt64
		)
		if scanErr := rows.Scan(
			&resID, &resName, &engine, &envSlug,
			&score, &grade, &totalStorage, &dailyGrowth, &runwayDays, &profileRaw, &prevScore,
		); scanErr != nil {
			return model.DBHealthDigestProfileSummary{}, nil, nil, fmt.Errorf("scan health profile digest row: %w", scanErr)
		}

		if score.Valid {
			sc := int(score.Int64)
			summary.ScoredTargets++
			scoreSum += sc
			switch grade {
			case model.DBHealthGradeA:
				summary.GradeA++
			case model.DBHealthGradeB:
				summary.GradeB++
			case model.DBHealthGradeC:
				summary.GradeC++
			case model.DBHealthGradeD:
				summary.GradeD++
				summary.DegradedCount++
			case model.DBHealthGradeF:
				summary.GradeF++
				summary.DegradedCount++
			}

			if prevScore.Valid {
				delta := sc - int(prevScore.Int64)
				if delta < 0 {
					var critCount int
					var topSummary string
					if len(profileRaw) > 0 {
						var payload model.DBHealthProfileStoredPayload
						if json.Unmarshal(profileRaw, &payload) == nil {
							critCount = payload.CriticalFindings
							if len(payload.Findings) > 0 {
								topSummary = truncateDigestPreview(payload.Findings[0].Summary, 160)
							}
						}
					}
					drops = append(drops, model.DBHealthDigestScoreDrop{
						ResourceID:        resID,
						ResourceName:      resName,
						Engine:            engine,
						EnvironmentSlug:   envSlug,
						OverallScore:      sc,
						Grade:             grade,
						ScoreDelta24h:     delta,
						CriticalFindings:  critCount,
						TopFindingSummary: topSummary,
					})
				}
			}
		}

		if totalStorage.Valid && dailyGrowth.Valid && dailyGrowth.Int64 > 0 && runwayDays.Valid && runwayDays.V <= 90 {
			capacityRisks = append(capacityRisks, model.DBHealthDigestCapacityRisk{
				ResourceID:                resID,
				ResourceName:              resName,
				Engine:                    engine,
				TotalStorageBytes:         totalStorage.V,
				EstimatedDailyGrowthBytes: dailyGrowth.Int64,
				DaysUntilThreshold:        runwayDays.V,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return model.DBHealthDigestProfileSummary{}, nil, nil, fmt.Errorf("iterate health profile digest rows: %w", err)
	}

	if summary.ScoredTargets > 0 {
		avg := model.RoundTwoDecimals(float64(scoreSum) / float64(summary.ScoredTargets))
		summary.AverageScore = &avg
	}

	sort.Slice(drops, func(i, j int) bool {
		if drops[i].ScoreDelta24h != drops[j].ScoreDelta24h {
			return drops[i].ScoreDelta24h < drops[j].ScoreDelta24h
		}
		if drops[i].OverallScore != drops[j].OverallScore {
			return drops[i].OverallScore < drops[j].OverallScore
		}
		return drops[i].ResourceID < drops[j].ResourceID
	})
	if topLimit > 0 && len(drops) > topLimit {
		drops = drops[:topLimit]
	}

	sort.Slice(capacityRisks, func(i, j int) bool {
		if capacityRisks[i].DaysUntilThreshold != capacityRisks[j].DaysUntilThreshold {
			return capacityRisks[i].DaysUntilThreshold < capacityRisks[j].DaysUntilThreshold
		}
		return capacityRisks[i].ResourceID < capacityRisks[j].ResourceID
	})
	if topLimit > 0 && len(capacityRisks) > topLimit {
		capacityRisks = capacityRisks[:topLimit]
	}

	return summary, drops, capacityRisks, nil
}

func digestStatusSeverityRank(status string) int {
	switch status {
	case model.DBDiagStatusCritical:
		return 0
	case model.DBDiagStatusUnreachable:
		return 1
	case model.DBDiagStatusWarning:
		return 2
	default:
		return 3
	}
}

func ptrInt64Val(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func ptrUint64Val(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func ptrUint32Val(p *uint32) uint32 {
	if p == nil {
		return 0
	}
	return *p
}

func ptrFloat64Val(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

func truncateDigestPreview(raw string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	var b strings.Builder
	n := 0
	for _, r := range cleaned {
		if n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	b.WriteString("...")
	return b.String()
}

var _ service.DBHealthDigestStore = (*DBHealthDigestRepository)(nil)
