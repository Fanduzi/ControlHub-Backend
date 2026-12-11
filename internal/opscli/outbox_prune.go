package opscli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// OutboxPruneResult summarizes one dry-run or bounded deletion pass over
// terminal ops_event_outbox rows (delivered, superseded, dead_letter), their
// child ops_event_deliveries rows, and expired alert_ingest_rate_limits buckets.
type OutboxPruneResult struct {
	Cutoff             time.Time
	DryRun             bool
	EligibleCount      int64
	DeletedCount       int64
	EligibleRateLimits int64
	PrunedRateLimits   int64
	Batches            int
}

const outboxRateLimitRetention = 15 * time.Minute

// RunOutboxPrune prunes terminal ops_event_outbox rows strictly older than
// now - opts.BeforeDays in bounded batches (reusing AuditPruneOptions safety
// floor >= 7 days). Child ops_event_deliveries and outbox_event_id FK links on
// governance_webhook_deliveries are cleanly unlinked/deleted before deleting
// parent outbox rows so RESTRICT FKs stay satisfied.
func RunOutboxPrune(ctx context.Context, db *sql.DB, opts AuditPruneOptions, now time.Time) (OutboxPruneResult, error) {
	if db == nil {
		return OutboxPruneResult{}, errors.New("database handle is required")
	}
	if err := ValidateAuditPruneOptions(opts); err != nil {
		return OutboxPruneResult{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	cutoff := now.AddDate(0, 0, -opts.BeforeDays)
	rateLimitCutoff := now.Add(-outboxRateLimitRetention).Truncate(time.Microsecond)

	if opts.DryRun {
		var eligible int64
		if err := db.QueryRowContext(ctx, `
			select count(*)
			from ops_event_outbox
			where status in ('delivered', 'superseded', 'dead_letter')
			  and created_at < ?
		`, cutoff).Scan(&eligible); err != nil {
			return OutboxPruneResult{}, fmt.Errorf("count eligible outbox events: %w", err)
		}
		var eligibleRL int64
		if err := db.QueryRowContext(ctx, `
			select count(*)
			from alert_ingest_rate_limits
			where updated_at < ?
		`, rateLimitCutoff).Scan(&eligibleRL); err != nil {
			return OutboxPruneResult{}, fmt.Errorf("count eligible alert rate limits: %w", err)
		}
		return OutboxPruneResult{
			Cutoff:             cutoff,
			DryRun:             true,
			EligibleCount:      eligible,
			EligibleRateLimits: eligibleRL,
		}, nil
	}

	var deleted int64
	var batches int
	for {
		if err := ctx.Err(); err != nil {
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		rows, err := tx.QueryContext(ctx, `
			select id
			from ops_event_outbox
			where status in ('delivered', 'superseded', 'dead_letter')
			  and created_at < ?
			order by id asc
			limit ?
		`, cutoff, opts.BatchSize)
		if err != nil {
			_ = tx.Rollback()
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		var ids []any
		for rows.Next() {
			var id uint64
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				_ = tx.Rollback()
				return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, scanErr
			}
			ids = append(ids, id)
		}
		_ = rows.Close()
		if len(ids) == 0 {
			_ = tx.Rollback()
			break
		}

		ph := makePlaceholders(len(ids))
		if _, err := tx.ExecContext(ctx, `update governance_webhook_deliveries set outbox_event_id = null where outbox_event_id in (`+ph+`)`, ids...); err != nil {
			_ = tx.Rollback()
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		if _, err := tx.ExecContext(ctx, `delete from ops_event_deliveries where outbox_id in (`+ph+`)`, ids...); err != nil {
			_ = tx.Rollback()
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		res, err := tx.ExecContext(ctx, `delete from ops_event_outbox where id in (`+ph+`)`, ids...)
		if err != nil {
			_ = tx.Rollback()
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		if err := tx.Commit(); err != nil {
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, Batches: batches}, err
		}
		affected, _ := res.RowsAffected()
		deleted += affected
		batches++
	}

	var prunedRL int64
	for {
		if err := ctx.Err(); err != nil {
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, PrunedRateLimits: prunedRL, Batches: batches}, err
		}
		res, err := db.ExecContext(ctx, `
			delete from alert_ingest_rate_limits
			where updated_at < ?
			order by updated_at asc
			limit ?
		`, rateLimitCutoff, opts.BatchSize)
		if err != nil {
			return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, PrunedRateLimits: prunedRL, Batches: batches}, fmt.Errorf("prune expired alert rate limits: %w", err)
		}
		affected, _ := res.RowsAffected()
		prunedRL += affected
		if affected < int64(opts.BatchSize) {
			break
		}
	}
	return OutboxPruneResult{Cutoff: cutoff, DeletedCount: deleted, PrunedRateLimits: prunedRL, Batches: batches}, nil
}

func makePlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, 0, n*2-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '?')
	}
	return string(b)
}

// PrintOutboxPruneReport writes a concise operational summary of an outbox prune pass.
func PrintOutboxPruneReport(w io.Writer, res OutboxPruneResult) {
	if res.DryRun {
		fmt.Fprintf(w, "outbox prune (dry-run): %d terminal outbox rows older than %s eligible; %d expired rate-limit buckets eligible\n", res.EligibleCount, res.Cutoff.Format(time.RFC3339), res.EligibleRateLimits)
		return
	}
	fmt.Fprintf(w, "outbox prune: deleted %d terminal outbox rows older than %s across %d batches; pruned %d expired rate-limit buckets\n", res.DeletedCount, res.Cutoff.Format(time.RFC3339), res.Batches, res.PrunedRateLimits)
}
