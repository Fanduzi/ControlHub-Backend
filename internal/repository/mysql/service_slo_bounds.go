package mysql

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// probeWindowAggregate bundles probe availability counts across the full SLO
// window plus the 1h and 6h burn-rate windows from a single batched SQL pass.
type probeWindowAggregate struct {
	Window model.ProbeBucketCounts
	Last1h model.ProbeBucketCounts
	Last6h model.ProbeBucketCounts
}

// probeBucketWindowBounds returns the inclusive hourly bucket bounds
// [ceilHour(windowStart), floorHour(windowEnd)] for probe_availability queries.
//
// Because every probe sample in bucket B occurred at or after B, starting at
// ceilHour(windowStart) guarantees no sample strictly older than windowStart is
// ever admitted, while ending at floorHour(windowEnd) keeps live current-hour
// samples immediately visible (exact 720/6/1 buckets at any mid-hour instant).
func probeBucketWindowBounds(windowStart, windowEnd time.Time) (startBucket, endBucket time.Time) {
	ws := windowStart.UTC()
	we := windowEnd.UTC()
	startBucket = ws.Add(time.Hour - time.Nanosecond).Truncate(time.Hour)
	endBucket = we.Truncate(time.Hour)
	return startBucket, endBucket
}

// resourceAgeSecondsSQL computes elapsed UTC seconds for session-local
// resources.created_at (written with NOW() across v0.1-v1.6 databases).
// Subtracting UNIX_TIMESTAMP(r.created_at) from unambiguous UTC UNIX_TIMESTAMP()
// handles fixed offsets (-05:00/+08:00), spring-forward DST, and fall-back
// evaluations cleanly while staying compatible with pre-v1.6.0 rows. (A row
// created strictly during the once-a-year repeated local fall-back hour remains
// inherently ambiguous in MySQL DATETIME without rebuilding resources.)
const resourceAgeSecondsSQL = `case
	when unix_timestamp(r.created_at) > 0 and unix_timestamp() > 0
		then cast(unix_timestamp() as signed) - cast(unix_timestamp(r.created_at) as signed)
	else timestampdiff(second, r.created_at, now())
end`

// resourceCreatedAtUTCFromAgeSeconds reconstructs a UTC creation instant from
// elapsed UTC age seconds computed by resourceAgeSecondsSQL.
func resourceCreatedAtUTCFromAgeSeconds(nowUTC time.Time, ageSeconds int64) time.Time {
	if ageSeconds < 0 {
		ageSeconds = 0
	}
	return nowUTC.UTC().Add(-time.Duration(ageSeconds) * time.Second)
}

func formatMySQLHourUTC(t time.Time) string {
	return t.UTC().Truncate(time.Hour).Format("2006-01-02 15:04:05")
}

// queryBatchedProbeSLOAggregates fetches window, 6h, and 1h probe bucket totals
// for one or more resources in a SINGLE conditional-SUM SQL query using the
// shared probeBucketWindowBounds convention.
func queryBatchedProbeSLOAggregates(
	ctx context.Context,
	q sqlQuerier,
	resIDs []uint64,
	winStart, winEnd time.Time,
) (map[uint64]probeWindowAggregate, error) {
	out := make(map[uint64]probeWindowAggregate, len(resIDs))
	if len(resIDs) == 0 {
		return out, nil
	}

	startWin, endBucket := probeBucketWindowBounds(winStart, winEnd)
	start6h, _ := probeBucketWindowBounds(winEnd.Add(-6*time.Hour), winEnd)
	start1h, _ := probeBucketWindowBounds(winEnd.Add(-1*time.Hour), winEnd)

	minStart := startWin
	if start6h.Before(minStart) {
		minStart = start6h
	}
	if start1h.Before(minStart) {
		minStart = start1h
	}
	if minStart.After(endBucket) {
		return out, nil
	}

	startWinStr := formatMySQLHourUTC(startWin)
	start6hStr := formatMySQLHourUTC(start6h)
	start1hStr := formatMySQLHourUTC(start1h)
	minStartStr := formatMySQLHourUTC(minStart)
	endStr := formatMySQLHourUTC(endBucket)

	args := make([]any, 0, 14+len(resIDs))
	args = append(args,
		startWinStr, startWinStr, startWinStr, startWinStr,
		start6hStr, start6hStr, start6hStr, start6hStr,
		start1hStr, start1hStr, start1hStr, start1hStr,
	)
	for _, id := range resIDs {
		args = append(args, id)
	}
	args = append(args, minStartStr, endStr)

	rows, err := q.QueryContext(ctx, `
		select
			resource_id,
			coalesce(sum(case when bucket_start >= ? then healthy_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then warning_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then critical_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then unknown_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then healthy_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then warning_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then critical_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then unknown_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then healthy_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then warning_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then critical_count else 0 end), 0),
			coalesce(sum(case when bucket_start >= ? then unknown_count else 0 end), 0)
		from resource_health_probe_buckets
		where resource_id in (`+buildInClause(len(resIDs))+`)
		  and bucket_start >= ?
		  and bucket_start <= ?
		group by resource_id
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("query batched probe availability buckets: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			resID uint64
			agg   probeWindowAggregate
		)
		if err := rows.Scan(
			&resID,
			&agg.Window.Healthy, &agg.Window.Warning, &agg.Window.Critical, &agg.Window.Unknown,
			&agg.Last6h.Healthy, &agg.Last6h.Warning, &agg.Last6h.Critical, &agg.Last6h.Unknown,
			&agg.Last1h.Healthy, &agg.Last1h.Warning, &agg.Last1h.Critical, &agg.Last1h.Unknown,
		); err != nil {
			return nil, fmt.Errorf("scan batched probe availability bucket: %w", err)
		}
		out[resID] = agg
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batched probe availability buckets: %w", err)
	}
	return out, nil
}
