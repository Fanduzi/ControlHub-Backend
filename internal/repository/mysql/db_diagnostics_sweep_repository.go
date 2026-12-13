package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/service"
)

// ListSweepTargets returns up to limit enabled active database diagnostic
// targets strictly inside the caller's ctx AccessScope, ordered fairly by
// never-captured first and then oldest latest snapshot timestamp so large
// fleets never starve tail targets across scheduled runs.
func (r *DBDiagnosticsRepository) ListSweepTargets(ctx context.Context, limit int) ([]service.DBDiagSweepTarget, error) {
	if limit <= 0 {
		limit = 20
	}
	whereClause := "where t.enabled = 1 and r.archived_at is null and r.resource_type = 'database_instance'"
	var args []any
	if scopeSQL, scopeArgs, applied := accessScopePredicate(ctx, "r"); applied {
		whereClause += " and " + scopeSQL
		args = append(args, scopeArgs...)
	}
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, `
		select t.resource_id, t.target_generation, t.engine, max(s.captured_at) as last_captured_at
		from db_diagnostic_targets t
		join resources r on r.id = t.resource_id
		left join db_diagnostic_snapshots s
		  on s.resource_id = t.resource_id and s.target_generation = t.target_generation
		`+whereClause+`
		group by t.resource_id, t.target_generation, t.engine
		order by (max(s.captured_at) is not null) asc, max(s.captured_at) asc, t.resource_id asc
		limit ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list db diagnostics sweep targets: %w", err)
	}
	defer rows.Close()

	items := make([]service.DBDiagSweepTarget, 0)
	for rows.Next() {
		var item service.DBDiagSweepTarget
		var lastCap sql.NullTime
		if scanErr := rows.Scan(&item.ResourceID, &item.TargetGeneration, &item.Engine, &lastCap); scanErr != nil {
			return nil, fmt.Errorf("scan db diagnostics sweep target: %w", scanErr)
		}
		item.LastCapturedAt = nullTimeToPtr(lastCap)
		items = append(items, item)
	}
	return items, rows.Err()
}

// PruneOldSnapshots deletes historical db_diagnostic_snapshots older than
// cutoff in bounded batches using idx_db_diag_snap_captured so retention cleanup
// never creates oversized transactions or lock stalls.
func (r *DBDiagnosticsRepository) PruneOldSnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	if batchLimit <= 0 || batchLimit > 2000 {
		batchLimit = 500
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	const maxBatches = 20
	var totalDeleted int64
	for range maxBatches {
		if ctx.Err() != nil {
			break
		}
		res, err := r.db.ExecContext(ctx, `
			delete from db_diagnostic_snapshots
			where captured_at < ?
			order by captured_at asc, id asc
			limit ?
		`, cutoffUTC, batchLimit)
		if err != nil {
			return totalDeleted, fmt.Errorf("prune old db diagnostic snapshots: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return totalDeleted, err
		}
		totalDeleted += n
		if n < int64(batchLimit) {
			break
		}
	}
	return totalDeleted, nil
}

var _ service.DBDiagSweepRepository = (*DBDiagnosticsRepository)(nil)
