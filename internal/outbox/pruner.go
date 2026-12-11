package outbox

import (
	"context"
	"time"
)

const (
	DefaultRateLimitPruneInt = 10 * time.Minute
	DefaultRateLimitTTL      = 15 * time.Minute
	DefaultProbeBucketMaxAge = 120 * 24 * time.Hour
)

type maintenancePruner struct {
	rateLimitPruner   func(ctx context.Context, cutoff time.Time) error
	rateLimitMaxAge   time.Duration
	probeBucketPruner func(ctx context.Context, cutoff time.Time) error
	probeBucketMaxAge time.Duration
	imNoncePruner     func(ctx context.Context, cutoff time.Time) error
	interval          time.Duration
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
	return maintenancePruner{
		rateLimitPruner:   opts.RateLimitPruner,
		rateLimitMaxAge:   rlMaxAge,
		probeBucketPruner: opts.ProbeBucketPruner,
		probeBucketMaxAge: probeMaxAge,
		imNoncePruner:     opts.IMNoncePruner,
		interval:          interval,
	}
}

func (p maintenancePruner) enabled() bool {
	return p.rateLimitPruner != nil || p.probeBucketPruner != nil || p.imNoncePruner != nil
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
