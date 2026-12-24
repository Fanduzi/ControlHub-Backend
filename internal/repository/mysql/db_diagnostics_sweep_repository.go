package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/service"
)

// ListSweepTargets returns up to limit enabled active database diagnostic
// targets strictly inside the caller's ctx AccessScope, advancing via a
// deterministic resource_id keyset cursor starting strictly after
// afterResourceID and wrapping around to <= afterResourceID. Ordering depends
// solely on enabled target resource_ids and NEVER on expiring snapshot history.
func (r *DBDiagnosticsRepository) ListSweepTargets(ctx context.Context, afterResourceID uint64, limit int) ([]service.DBDiagSweepTarget, error) {
	if limit <= 0 {
		limit = 20
	}
	baseWhere := "where t.enabled = 1 and r.archived_at is null and r.resource_type = 'database_instance'"
	var scopeArgs []any
	if scopeSQL, sArgs, applied := accessScopePredicate(ctx, "r"); applied {
		baseWhere += " and (" + scopeSQL + ")"
		scopeArgs = sArgs
	}

	querySlice := func(cmp string, bound uint64, take int) ([]service.DBDiagSweepTarget, error) {
		if take <= 0 {
			return nil, nil
		}
		args := make([]any, 0, len(scopeArgs)+2)
		args = append(args, scopeArgs...)
		args = append(args, bound, take)
		rows, err := r.db.QueryContext(ctx, `
			select t.resource_id, t.target_generation, t.engine
			from db_diagnostic_targets t
			join resources r on r.id = t.resource_id
			`+baseWhere+` and t.resource_id `+cmp+` ?
			order by t.resource_id asc
			limit ?
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("list db diagnostics sweep targets: %w", err)
		}
		defer rows.Close()

		items := make([]service.DBDiagSweepTarget, 0, take)
		for rows.Next() {
			var item service.DBDiagSweepTarget
			if scanErr := rows.Scan(&item.ResourceID, &item.TargetGeneration, &item.Engine); scanErr != nil {
				return nil, fmt.Errorf("scan db diagnostics sweep target: %w", scanErr)
			}
			items = append(items, item)
		}
		return items, rows.Err()
	}

	items, err := querySlice(">", afterResourceID, limit)
	if err != nil {
		return nil, err
	}
	if len(items) < limit && afterResourceID > 0 {
		wrapped, wErr := querySlice("<=", afterResourceID, limit-len(items))
		if wErr != nil {
			return nil, wErr
		}
		items = append(items, wrapped...)
	}
	return items, nil
}

// GetLastSweepCursor reads the durable lastCursorResourceId persisted in the
// most recent non-null ops_scheduled_job_runs.summary_json for jobID.
func (r *DBDiagnosticsRepository) GetLastSweepCursor(ctx context.Context, jobID uint64) (uint64, error) {
	if jobID == 0 {
		return 0, nil
	}
	var raw []byte
	err := r.db.QueryRowContext(ctx, `
		select summary_json
		from ops_scheduled_job_runs
		where job_id = ? and summary_json is not null
		order by id desc
		limit 1
	`, jobID).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("load last db diagnostics sweep cursor: %w", err)
	}
	var parsed struct {
		LastCursorResourceID uint64 `json:"lastCursorResourceId"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, nil
	}
	return parsed.LastCursorResourceID, nil
}

// PruneOldSnapshots deletes historical db_diagnostic_snapshots older than
// cutoff in bounded batches strictly restricted to resources inside the
// caller's AccessScope. Scoped deletes re-join resources and re-verify both
// captured_at < cutoff and the scope predicate atomically inside the DELETE
// statement itself so concurrent resource reassignment between candidate
// selection and deletion can NEVER remove snapshots moved to another scope.
func (r *DBDiagnosticsRepository) PruneOldSnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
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
			continue
		}

		selArgs := make([]any, 0, 2+len(scopeArgs))
		selArgs = append(selArgs, cutoffUTC)
		selArgs = append(selArgs, scopeArgs...)
		selArgs = append(selArgs, batchLimit)
		rows, err := r.db.QueryContext(ctx, `
			select s.id
			from db_diagnostic_snapshots s
			join resources r on r.id = s.resource_id
			where s.captured_at < ? and (`+scopeSQL+`)
			order by s.captured_at asc, s.id asc
			limit ?
		`, selArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("select scoped db diagnostic snapshots to prune: %w", err)
		}
		ids := make([]any, 0, batchLimit)
		rawIDs := make([]uint64, 0, batchLimit)
		placeholders := make([]string, 0, batchLimit)
		for rows.Next() {
			var id uint64
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return totalDeleted, fmt.Errorf("scan scoped db diagnostic snapshot id: %w", scanErr)
			}
			ids = append(ids, id)
			rawIDs = append(rawIDs, id)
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

		if r.beforeScopedPruneDelete != nil {
			r.beforeScopedPruneDelete(ctx, rawIDs)
		}

		delArgs := make([]any, 0, len(ids)+1+len(scopeArgs))
		delArgs = append(delArgs, ids...)
		delArgs = append(delArgs, cutoffUTC)
		delArgs = append(delArgs, scopeArgs...)
		res, err := r.db.ExecContext(ctx, `
			delete s
			from db_diagnostic_snapshots s
			inner join resources r on r.id = s.resource_id
			where s.id in (`+strings.Join(placeholders, ",")+`)
			  and s.captured_at < ?
			  and (`+scopeSQL+`)
		`, delArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("delete scoped old db diagnostic snapshots: %w", err)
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
	if ctx.Err() == nil {
		if sqDeleted, sqErr := r.PruneOldSlowQuerySnapshots(ctx, cutoff, batchLimit); sqErr != nil {
			return totalDeleted, sqErr
		} else {
			totalDeleted += sqDeleted
		}
	}
	if ctx.Err() == nil {
		if twDeleted, twErr := r.PruneOldTableWorkloadSnapshots(ctx, cutoff, batchLimit); twErr != nil {
			return totalDeleted, twErr
		} else {
			totalDeleted += twDeleted
		}
	}
	if ctx.Err() == nil {
		if hpDeleted, hpErr := r.PruneOldHealthProfileData(ctx, cutoff, batchLimit); hpErr != nil {
			return totalDeleted, hpErr
		} else {
			totalDeleted += hpDeleted
		}
	}
	return totalDeleted, nil
}

var _ service.DBDiagSweepRepository = (*DBDiagnosticsRepository)(nil)
