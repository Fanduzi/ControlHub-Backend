package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	maxSlowQueryBatchInsert = 20
	maxSlowQueryTrendPoints = 200
)

func computeSlowQueryDelta(prev, cur model.DBDiagSlowDigestItem) service.DBSlowQueryDelta {
	// Detect stats reset or server restart if any monotonic counter decreased.
	if cur.CountStar < prev.CountStar ||
		cur.TotalLatencyMs+0.01 < prev.TotalLatencyMs ||
		cur.RowsExamined < prev.RowsExamined ||
		cur.FullScanCount < prev.FullScanCount {
		return service.DBSlowQueryDelta{CounterResetDetected: true}
	}
	dCount := cur.CountStar - prev.CountStar
	dLat := model.RoundTwoDecimals(math.Max(0, cur.TotalLatencyMs-prev.TotalLatencyMs))
	dRows := cur.RowsExamined - prev.RowsExamined
	dFull := cur.FullScanCount - prev.FullScanCount
	return service.DBSlowQueryDelta{
		DeltaCountStar:       &dCount,
		DeltaTotalLatencyMs:  &dLat,
		DeltaRowsExamined:    &dRows,
		DeltaFullScanCount:   &dFull,
		CounterResetDetected: false,
	}
}

// RecordSlowQuerySnapshotBatch atomically locks db_diagnostic_targets for
// resourceID, verifies expectedGeneration, resolves the prior cumulative
// counters per (schema_name, digest) strictly within the same generation,
// computes reset-safe non-negative deltas, and persists up to 20 rows.
func (r *DBDiagnosticsRepository) RecordSlowQuerySnapshotBatch(
	ctx context.Context,
	resourceID, expectedGeneration uint64,
	engine string,
	capturedAt time.Time,
	items []model.DBDiagSlowDigestItem,
) (service.DBSlowQuerySnapshotBatchResult, error) {
	out := service.DBSlowQuerySnapshotBatchResult{
		Deltas: make(map[service.DBSlowQueryDigestKey]service.DBSlowQueryDelta),
	}
	if resourceID == 0 || expectedGeneration == 0 || len(items) == 0 {
		return out, nil
	}

	aggregated := dbdiag.AggregateSlowDigestItems(items)
	if len(aggregated) > maxSlowQueryBatchInsert {
		aggregated = aggregated[:maxSlowQueryBatchInsert]
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("begin slow query snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var liveGen uint64
	if err := tx.QueryRowContext(ctx, `
		select target_generation
		from db_diagnostic_targets
		where resource_id = ?
		for update
	`, resourceID).Scan(&liveGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		return out, fmt.Errorf("lock diagnostic target for slow query snapshot: %w", err)
	}
	if liveGen != expectedGeneration {
		return out, nil
	}

	capturedUTC := capturedAt.UTC().Truncate(time.Microsecond)
	// Enforce strictly monotonic capture timestamps within a generation under
	// the target row lock so overlapping probes completing out-of-order or at
	// equal microseconds cannot trigger false resets or double-count buckets.
	var latestCaptured sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		select max(captured_at)
		from db_slow_query_snapshots
		where resource_id = ?
		  and target_generation = ?
	`, resourceID, expectedGeneration).Scan(&latestCaptured); err != nil {
		return out, fmt.Errorf("read latest slow query snapshot timestamp: %w", err)
	}
	if latestCaptured.Valid && !capturedUTC.After(latestCaptured.Time.UTC().Truncate(time.Microsecond)) {
		return out, nil
	}

	for _, item := range aggregated {
		if strings.TrimSpace(item.Digest) == "" {
			continue
		}
		key := service.DBSlowQueryDigestKey{
			SchemaName: item.SchemaName,
			Digest:     item.Digest,
		}

		var (
			prevCount, prevRows, prevFull uint64
			prevLatency                   float64
		)
		prevErr := tx.QueryRowContext(ctx, `
			select count_star, total_latency_ms, rows_examined, full_scan_count
			from db_slow_query_snapshots
			where resource_id = ?
			  and target_generation = ?
			  and digest = ?
			  and schema_name = ?
			order by captured_at desc, id desc
			limit 1
		`, resourceID, expectedGeneration, item.Digest, item.SchemaName).Scan(
			&prevCount, &prevLatency, &prevRows, &prevFull,
		)
		var delta service.DBSlowQueryDelta
		if prevErr == nil {
			delta = computeSlowQueryDelta(model.DBDiagSlowDigestItem{
				CountStar:      prevCount,
				TotalLatencyMs: prevLatency,
				RowsExamined:   prevRows,
				FullScanCount:  prevFull,
			}, item)
		} else if !errors.Is(prevErr, sql.ErrNoRows) {
			return out, fmt.Errorf("load previous slow query snapshot: %w", prevErr)
		}
		out.Deltas[key] = delta

		var digestTextVal any
		if item.DigestText != nil && !item.TextUnavailable {
			txt := *item.DigestText
			if len(txt) > 512 {
				txt = txt[:512]
			}
			digestTextVal = txt
		}
		var blksRead, blksHit, copTasks any
		if item.SharedBlksRead != nil {
			blksRead = *item.SharedBlksRead
		}
		if item.SharedBlksHit != nil {
			blksHit = *item.SharedBlksHit
		}
		if item.CopTaskCount != nil {
			copTasks = *item.CopTaskCount
		}
		var dCount, dLat, dRows, dFull any
		if delta.DeltaCountStar != nil {
			dCount = *delta.DeltaCountStar
		}
		if delta.DeltaTotalLatencyMs != nil {
			dLat = *delta.DeltaTotalLatencyMs
		}
		if delta.DeltaRowsExamined != nil {
			dRows = *delta.DeltaRowsExamined
		}
		if delta.DeltaFullScanCount != nil {
			dFull = *delta.DeltaFullScanCount
		}
		resetFlag := 0
		if delta.CounterResetDetected {
			resetFlag = 1
		}

		if _, err := tx.ExecContext(ctx, `
			insert into db_slow_query_snapshots (
				resource_id, target_generation, engine, captured_at,
				schema_name, digest, digest_text,
				count_star, total_latency_ms, avg_latency_ms, max_latency_ms,
				rows_examined, rows_sent, created_tmp_disk_tables, full_scan_count,
				shared_blks_read, shared_blks_hit, cop_task_count,
				delta_count_star, delta_total_latency_ms, delta_rows_examined, delta_full_scan_count,
				counter_reset_detected
			) values (
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?,
				?
			)
		`,
			resourceID, expectedGeneration, engine, capturedUTC,
			item.SchemaName, item.Digest, digestTextVal,
			item.CountStar, model.RoundTwoDecimals(item.TotalLatencyMs), model.RoundTwoDecimals(item.AvgLatencyMs), model.RoundTwoDecimals(item.MaxLatencyMs),
			item.RowsExamined, item.RowsSent, item.CreatedTmpDiskTables, item.FullScanCount,
			blksRead, blksHit, copTasks,
			dCount, dLat, dRows, dFull,
			resetFlag,
		); err != nil {
			return out, fmt.Errorf("insert db_slow_query_snapshots: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit slow query snapshot tx: %w", err)
	}
	out.Persisted = true
	return out, nil
}

// GetLatestSlowQueryCounters loads the most recent stored cumulative counters
// for each requested (schema_name, digest) within (resourceID, targetGeneration)
// so filtered/custom-sorted live reads can compute reset-safe deltas without
// persisting skewed instance-wide trend buckets.
func (r *DBDiagnosticsRepository) GetLatestSlowQueryCounters(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	atOrBefore time.Time,
	keys []service.DBSlowQueryDigestKey,
) (map[service.DBSlowQueryDigestKey]model.DBDiagSlowDigestItem, error) {
	res := make(map[service.DBSlowQueryDigestKey]model.DBDiagSlowDigestItem, len(keys))
	if resourceID == 0 || targetGeneration == 0 || len(keys) == 0 {
		return res, nil
	}
	boundUTC := atOrBefore.UTC().Truncate(time.Microsecond)
	for _, k := range keys {
		if strings.TrimSpace(k.Digest) == "" {
			continue
		}
		var (
			countStar, rowsExamined, fullScan uint64
			totalLatency                      float64
		)
		err := r.db.QueryRowContext(ctx, `
			select count_star, total_latency_ms, rows_examined, full_scan_count
			from db_slow_query_snapshots
			where resource_id = ?
			  and target_generation = ?
			  and digest = ?
			  and schema_name = ?
			  and captured_at <= ?
			order by captured_at desc, id desc
			limit 1
		`, resourceID, targetGeneration, k.Digest, k.SchemaName, boundUTC).Scan(
			&countStar, &totalLatency, &rowsExamined, &fullScan,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("load latest slow query counters: %w", err)
		}
		res[k] = model.DBDiagSlowDigestItem{
			SchemaName:     k.SchemaName,
			Digest:         k.Digest,
			CountStar:      countStar,
			TotalLatencyMs: totalLatency,
			RowsExamined:   rowsExamined,
			FullScanCount:  fullScan,
		}
	}
	return res, nil
}

// ListSlowQueryTrends returns bounded chronological trend buckets strictly
// filtered to (resourceID, targetGeneration) and captured_at >= since.
func (r *DBDiagnosticsRepository) ListSlowQueryTrends(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	since time.Time,
	digestFilter, schemaFilter string,
) ([]model.DBSlowQueryTrendPoint, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return []model.DBSlowQueryTrendPoint{}, nil
	}
	sinceUTC := since.UTC().Truncate(time.Microsecond)
	where := []string{
		"resource_id = ?",
		"target_generation = ?",
		"captured_at >= ?",
	}
	args := []any{resourceID, targetGeneration, sinceUTC}
	if df := strings.TrimSpace(digestFilter); df != "" {
		where = append(where, "digest = ?")
		args = append(args, df)
	}
	if sf := strings.TrimSpace(schemaFilter); sf != "" {
		where = append(where, "schema_name = ?")
		args = append(args, sf)
	}
	args = append(args, maxSlowQueryTrendPoints)

	query := fmt.Sprintf(`
		select captured_at,
		       count(*) as digest_count,
		       sum(case when delta_count_star is not null then 1 else 0 end) as has_delta_count,
		       coalesce(sum(delta_count_star), 0) as sum_delta_count,
		       coalesce(sum(delta_total_latency_ms), 0) as sum_delta_latency,
		       coalesce(sum(delta_rows_examined), 0) as sum_delta_rows,
		       coalesce(sum(delta_full_scan_count), 0) as sum_delta_full_scan,
		       coalesce(sum(total_latency_ms), 0) as sum_cum_latency,
		       coalesce(sum(count_star), 0) as sum_cum_count,
		       max(counter_reset_detected) as any_reset
		from db_slow_query_snapshots
		where %s
		group by captured_at
		order by captured_at desc
		limit ?
	`, strings.Join(where, " and "))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list slow query trends: %w", err)
	}
	defer rows.Close()

	points := make([]model.DBSlowQueryTrendPoint, 0, 32)
	for rows.Next() {
		var (
			capturedAt                     time.Time
			digestCount, hasDeltaCount     int
			dCount, dRows, dFull, cumCount uint64
			dLatency, cumLatency           float64
			anyReset                       int
		)
		if scanErr := rows.Scan(
			&capturedAt,
			&digestCount,
			&hasDeltaCount,
			&dCount,
			&dLatency,
			&dRows,
			&dFull,
			&cumLatency,
			&cumCount,
			&anyReset,
		); scanErr != nil {
			return nil, fmt.Errorf("scan slow query trend point: %w", scanErr)
		}
		pt := model.DBSlowQueryTrendPoint{
			CapturedAt:               capturedAt.UTC(),
			DigestCount:              digestCount,
			CumulativeTotalLatencyMs: model.RoundTwoDecimals(cumLatency),
			CumulativeCountStar:      cumCount,
			CounterResetDetected:     anyReset > 0,
		}
		if hasDeltaCount > 0 {
			cCopy := dCount
			lCopy := model.RoundTwoDecimals(dLatency)
			rCopy := dRows
			fCopy := dFull
			pt.DeltaCountStar = &cCopy
			pt.DeltaTotalLatencyMs = &lCopy
			pt.DeltaRowsExamined = &rCopy
			pt.DeltaFullScanCount = &fCopy
		}
		points = append(points, pt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate slow query trend points: %w", err)
	}
	// Reverse to chronological ascending order for charts.
	for i, j := 0, len(points)-1; i < j; i, j = i+1, j-1 {
		points[i], points[j] = points[j], points[i]
	}
	return points, nil
}

// PruneOldSlowQuerySnapshots deletes historical db_slow_query_snapshots older
// than cutoff strictly within the caller's AccessScope using the same atomic
// scope-reverified batch pattern as PruneOldSnapshots.
func (r *DBDiagnosticsRepository) PruneOldSlowQuerySnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	if batchLimit <= 0 || batchLimit > 2000 {
		batchLimit = 500
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	const maxBatches = 20
	scopeSQL, scopeArgs, scoped := accessScopePredicate(ctx, "r")
	var totalDeleted int64

	for range maxBatches {
		if ctx.Err() != nil {
			break
		}
		if !scoped {
			res, err := r.db.ExecContext(ctx, `
				delete from db_slow_query_snapshots
				where captured_at < ?
				order by captured_at asc, id asc
				limit ?
			`, cutoffUTC, batchLimit)
			if err != nil {
				return totalDeleted, fmt.Errorf("prune old db slow query snapshots: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return totalDeleted, err
			}
			totalDeleted += n
			if n < int64(batchLimit) {
				break
			}
			continue
		}

		selArgs := make([]any, 0, 2+len(scopeArgs))
		selArgs = append(selArgs, cutoffUTC)
		selArgs = append(selArgs, scopeArgs...)
		selArgs = append(selArgs, batchLimit)
		rows, err := r.db.QueryContext(ctx, `
			select s.id
			from db_slow_query_snapshots s
			join resources r on r.id = s.resource_id
			where s.captured_at < ? and (`+scopeSQL+`)
			order by s.captured_at asc, s.id asc
			limit ?
		`, selArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("select scoped db slow query snapshots to prune: %w", err)
		}
		ids := make([]any, 0, batchLimit)
		placeholders := make([]string, 0, batchLimit)
		for rows.Next() {
			var id uint64
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return totalDeleted, fmt.Errorf("scan scoped db slow query snapshot id: %w", scanErr)
			}
			ids = append(ids, id)
			placeholders = append(placeholders, "?")
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return totalDeleted, rErr
		}
		_ = rows.Close()
		if len(ids) == 0 {
			break
		}

		delArgs := make([]any, 0, len(ids)+1+len(scopeArgs))
		delArgs = append(delArgs, ids...)
		delArgs = append(delArgs, cutoffUTC)
		delArgs = append(delArgs, scopeArgs...)
		res, err := r.db.ExecContext(ctx, `
			delete s
			from db_slow_query_snapshots s
			inner join resources r on r.id = s.resource_id
			where s.id in (`+strings.Join(placeholders, ",")+`)
			  and s.captured_at < ?
			  and (`+scopeSQL+`)
		`, delArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("delete scoped old db slow query snapshots: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return totalDeleted, err
		}
		totalDeleted += n
		if len(ids) < batchLimit {
			break
		}
	}
	return totalDeleted, nil
}

var _ service.DBSlowQueryRepository = (*DBDiagnosticsRepository)(nil)
