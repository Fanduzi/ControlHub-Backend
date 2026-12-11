package outbox

import (
	"context"
	"testing"
	"time"
)

func TestWorkerMaintenancePrunerRunsRateLimitAndProbeBucketPruners(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var gotRLCutoff, gotProbeCutoff time.Time
	w := NewWorker(nil, nil, nil, WorkerOptions{
		RateLimitMaxAge:   20 * time.Minute,
		ProbeBucketMaxAge: 100 * 24 * time.Hour,
		RateLimitPruner: func(_ context.Context, cutoff time.Time) error {
			gotRLCutoff = cutoff
			return nil
		},
		ProbeBucketPruner: func(_ context.Context, cutoff time.Time) error {
			gotProbeCutoff = cutoff
			return nil
		},
	})
	w.RunMaintenancePrune(context.Background(), now)

	wantRL := now.Add(-20 * time.Minute)
	if !gotRLCutoff.Equal(wantRL) {
		t.Fatalf("rate limit cutoff = %v, want %v", gotRLCutoff, wantRL)
	}
	wantProbe := now.Add(-100 * 24 * time.Hour)
	if !gotProbeCutoff.Equal(wantProbe) {
		t.Fatalf("probe bucket cutoff = %v, want %v", gotProbeCutoff, wantProbe)
	}
}
