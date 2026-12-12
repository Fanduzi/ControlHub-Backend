package outbox

import (
	"context"
	"time"
)

const (
	DefaultRateLimitPruneInt    = 10 * time.Minute
	DefaultRateLimitTTL         = 15 * time.Minute
	DefaultProbeBucketMaxAge    = 120 * 24 * time.Hour
	DefaultScheduledRunMaxAge   = 30 * 24 * time.Hour
	DefaultExpiryDispatchMaxAge = 180 * 24 * time.Hour
)

type maintenancePruner struct {
	rateLimitPruner      func(ctx context.Context, cutoff time.Time) error
	rateLimitMaxAge      time.Duration
	probeBucketPruner    func(ctx context.Context, cutoff time.Time) error
	probeBucketMaxAge    time.Duration
	imNoncePruner        func(ctx context.Context, cutoff time.Time) error
	scheduledRunPruner   func(ctx context.Context, cutoff time.Time) error
	scheduledRunMaxAge   time.Duration
	expiryDispatchPruner func(ctx context.Context, cutoff time.Time) error
	expiryDispatchMaxAge time.Duration
	interval             time.Duration
}

func newMaintenancePruner(opts WorkerOptions) maintenancePruner {
	interval := opts.PruneInterval
	if interval <= 0 {
		interval = DefaultRateLimitPruneInt
	}
	rlMaxAge := opts.RateLimitMaxAge
	if rlMaxAge <= 0 {
		rlMaxAge = DefaultRateLimitTTL
	}
	probeMaxAge := opts.ProbeBucketMaxAge
	if probeMaxAge <= 0 {
		probeMaxAge = DefaultProbeBucketMaxAge
	}
	schedRunMaxAge := opts.ScheduledRunMaxAge
	if schedRunMaxAge <= 0 {
		schedRunMaxAge = DefaultScheduledRunMaxAge
	}
	expiryDispMaxAge := opts.ExpiryDispatchMaxAge
	if expiryDispMaxAge <= 0 {
		expiryDispMaxAge = DefaultExpiryDispatchMaxAge
	}
	return maintenancePruner{
		rateLimitPruner:      opts.RateLimitPruner,
		rateLimitMaxAge:      rlMaxAge,
		probeBucketPruner:    opts.ProbeBucketPruner,
		probeBucketMaxAge:    probeMaxAge,
		imNoncePruner:        opts.IMNoncePruner,
		scheduledRunPruner:   opts.ScheduledRunPruner,
		scheduledRunMaxAge:   schedRunMaxAge,
		expiryDispatchPruner: opts.ExpiryDispatchPruner,
		expiryDispatchMaxAge: expiryDispMaxAge,
		interval:             interval,
	}
}

func (p maintenancePruner) enabled() bool {
	return p.rateLimitPruner != nil ||
		p.probeBucketPruner != nil ||
		p.imNoncePruner != nil ||
		p.scheduledRunPruner != nil ||
		p.expiryDispatchPruner != nil
}

func (p maintenancePruner) runOnce(parent context.Context, now time.Time) {
	nowUTC := now.UTC()
	if p.rateLimitPruner != nil {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		_ = p.rateLimitPruner(ctx, nowUTC.Add(-p.rateLimitMaxAge))
		cancel()
	}
	if p.probeBucketPruner != nil {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		_ = p.probeBucketPruner(ctx, nowUTC.Add(-p.probeBucketMaxAge))
		cancel()
	}
	if p.imNoncePruner != nil {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		_ = p.imNoncePruner(ctx, nowUTC)
		cancel()
	}
	if p.scheduledRunPruner != nil {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		_ = p.scheduledRunPruner(ctx, nowUTC.Add(-p.scheduledRunMaxAge))
		cancel()
	}
	if p.expiryDispatchPruner != nil {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		_ = p.expiryDispatchPruner(ctx, nowUTC.Add(-p.expiryDispatchMaxAge))
		cancel()
	}
}

// RunMaintenancePrune executes configured maintenance pruners once using now.
// Exposed for deterministic tests and maintenance checks.
func (w *Worker) RunMaintenancePrune(ctx context.Context, now time.Time) {
	if w == nil || !w.pruner.enabled() {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	w.pruner.runOnce(ctx, now)
}
