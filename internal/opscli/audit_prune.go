package opscli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// MinAuditPruneDays is the hard retention safety floor for audit pruning.
	MinAuditPruneDays = 7
	// DefaultAuditPruneDays is the default audit retention horizon.
	DefaultAuditPruneDays = 90
	// MaxAuditPruneDays caps retention windows to prevent calendar overflow.
	MaxAuditPruneDays = 36500
	// MinAuditPruneBatchSize is the minimum allowed DELETE batch size.
	MinAuditPruneBatchSize = 1
	// DefaultAuditPruneBatchSize is the default DELETE chunk size.
	DefaultAuditPruneBatchSize = 1000
	// MaxAuditPruneBatchSize caps DELETE batch sizes to avoid long locks.
	MaxAuditPruneBatchSize = 10000
)

// AuditPruneOptions configures one explicit audit_events retention pruning run.
type AuditPruneOptions struct {
	BeforeDays int
	BatchSize  int
	DryRun     bool
}

// AuditPruneResult summarizes one dry-run or chunked audit_events pruning run.
type AuditPruneResult struct {
	Cutoff        time.Time
	DryRun        bool
	EligibleCount int64
	DeletedCount  int64
	Batches       int
}

// ParseAuditPruneArgs parses and validates flags passed after `controlhub audit prune`.
func ParseAuditPruneArgs(args []string) (AuditPruneOptions, error) {
	fs := flag.NewFlagSet("audit prune", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	beforeDays := fs.Int("before-days", DefaultAuditPruneDays, "prune audit events older than N days (min 7)")
	batchSize := fs.Int("batch-size", DefaultAuditPruneBatchSize, "rows deleted per batch (1..10000)")
	dryRun := fs.Bool("dry-run", false, "count eligible rows without deleting")
	if err := fs.Parse(args); err != nil {
		return AuditPruneOptions{}, err
	}
	if fs.NArg() > 0 {
		return AuditPruneOptions{}, fmt.Errorf("unexpected positional arguments for audit prune: %s", strings.Join(fs.Args(), " "))
	}
	opts := AuditPruneOptions{
		BeforeDays: *beforeDays,
		BatchSize:  *batchSize,
		DryRun:     *dryRun,
	}
	if err := ValidateAuditPruneOptions(opts); err != nil {
		return AuditPruneOptions{}, err
	}
	return opts, nil
}

// ValidateAuditPruneOptions enforces the safety floor and batch size bounds.
func ValidateAuditPruneOptions(opts AuditPruneOptions) error {
	if opts.BeforeDays < MinAuditPruneDays {
		return fmt.Errorf("--before-days must be at least %d (got %d)", MinAuditPruneDays, opts.BeforeDays)
	}
	if opts.BeforeDays > MaxAuditPruneDays {
		return fmt.Errorf("--before-days must not exceed %d (got %d)", MaxAuditPruneDays, opts.BeforeDays)
	}
	if opts.BatchSize < MinAuditPruneBatchSize || opts.BatchSize > MaxAuditPruneBatchSize {
		return fmt.Errorf("--batch-size must be between %d and %d (got %d)", MinAuditPruneBatchSize, MaxAuditPruneBatchSize, opts.BatchSize)
	}
	return nil
}

// RunAuditPrune counts (dry-run) or deletes audit_events rows strictly older
// than now - BeforeDays days in bounded ORDER BY id LIMIT chunks.
func RunAuditPrune(ctx context.Context, db *sql.DB, opts AuditPruneOptions, now time.Time) (AuditPruneResult, error) {
	if db == nil {
		return AuditPruneResult{}, errors.New("database handle is required")
	}
	if err := ValidateAuditPruneOptions(opts); err != nil {
		return AuditPruneResult{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	cutoff := now.AddDate(0, 0, -opts.BeforeDays)

	if opts.DryRun {
		var eligible int64
		if err := db.QueryRowContext(ctx, `select count(*) from audit_events where created_at < ?`, cutoff).Scan(&eligible); err != nil {
			return AuditPruneResult{}, fmt.Errorf("count eligible audit events: %w", err)
		}
		return AuditPruneResult{
			Cutoff:        cutoff,
			DryRun:        true,
			EligibleCount: eligible,
		}, nil
	}

	var deleted int64
	var batches int
	for {
		if err := ctx.Err(); err != nil {
			return AuditPruneResult{
				Cutoff:       cutoff,
				DeletedCount: deleted,
				Batches:      batches,
			}, err
		}
		res, err := db.ExecContext(ctx, `delete from audit_events where created_at < ? order by id limit ?`, cutoff, opts.BatchSize)
		if err != nil {
			return AuditPruneResult{
				Cutoff:       cutoff,
				DeletedCount: deleted,
				Batches:      batches,
			}, fmt.Errorf("delete audit events batch: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return AuditPruneResult{
				Cutoff:       cutoff,
				DeletedCount: deleted,
				Batches:      batches,
			}, fmt.Errorf("read deleted audit event count: %w", err)
		}
		if affected == 0 {
			break
		}
		deleted += affected
		batches++
	}
	return AuditPruneResult{
		Cutoff:       cutoff,
		DryRun:       false,
		DeletedCount: deleted,
		Batches:      batches,
	}, nil
}

// PrintAuditPruneReport prints a concise non-secret summary of an audit prune run.
func PrintAuditPruneReport(w io.Writer, res AuditPruneResult) {
	fmt.Fprintln(w, "audit prune")
	fmt.Fprintf(w, "  cutoff:   %s\n", res.Cutoff.UTC().Format(time.RFC3339))
	if res.DryRun {
		fmt.Fprintln(w, "  mode:     dry-run")
		fmt.Fprintf(w, "  eligible: %d\n", res.EligibleCount)
		return
	}
	fmt.Fprintln(w, "  mode:     prune")
	fmt.Fprintf(w, "  deleted:  %d\n", res.DeletedCount)
	fmt.Fprintf(w, "  batches:  %d\n", res.Batches)
}
