package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	DefaultBuiltinSchedulerPollInterval  = 10 * time.Second
	DefaultBuiltinSchedulerLeaseDuration = 90 * time.Second
	DefaultBuiltinSchedulerExecTimeout   = 45 * time.Second
	DefaultBuiltinSchedulerBatchSize     = 4
	MaxBuiltinSchedulerBatchSize         = 8
	DefaultBuiltinSchedulerDrainTimeout  = 10 * time.Second
)

// BuiltinSchedulerOptions configures the multi-replica HA SKIP LOCKED scheduler.
type BuiltinSchedulerOptions struct {
	ReplicaID     string
	PollInterval  time.Duration
	LeaseDuration time.Duration
	ExecTimeout   time.Duration
	BatchSize     int
	Clock         Clock
	OnRunOutcome  func(jobKind, result string, duration time.Duration)
}

// BuiltinScheduler polls ops_scheduled_jobs via two-phase short-TX FOR UPDATE
// SKIP LOCKED leasing and fencing tokens (ADR-3 / W1-P0-5).
//
// serverboot.Parts.Close() MUST close BuiltinScheduler STRICTLY BEFORE
// OutboxWorker, WebhookDispatcher, ControlPlaneStore, and DB.
type BuiltinScheduler struct {
	store         ScheduledJobRepository
	executors     *SchedulerExecutors
	replicaID     string
	pollInterval  time.Duration
	leaseDuration time.Duration
	execTimeout   time.Duration
	batchSize     int
	clock         Clock
	onRunOutcome  func(jobKind, result string, duration time.Duration)

	mu      sync.Mutex
	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	closed  atomic.Bool
}

// NewBuiltinScheduler constructs a BuiltinScheduler. Call Start for background
// execution or ProcessOnce directly in deterministic tests.
func NewBuiltinScheduler(store ScheduledJobRepository, executors *SchedulerExecutors, opts BuiltinSchedulerOptions) *BuiltinScheduler {
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultBuiltinSchedulerPollInterval
	}
	leaseDuration := opts.LeaseDuration
	if leaseDuration <= 0 {
		leaseDuration = DefaultBuiltinSchedulerLeaseDuration
	}
	execTimeout := opts.ExecTimeout
	if execTimeout <= 0 {
		execTimeout = DefaultBuiltinSchedulerExecTimeout
	}
	// Keep execution timeout strictly shorter than lease TTL to prevent premature reclaim.
	if maxExec := leaseDuration - 10*time.Second; maxExec > 5*time.Second && execTimeout > maxExec {
		execTimeout = maxExec
	} else if execTimeout >= leaseDuration {
		execTimeout = leaseDuration / 2
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBuiltinSchedulerBatchSize
	}
	if batchSize > MaxBuiltinSchedulerBatchSize {
		batchSize = MaxBuiltinSchedulerBatchSize
	}
	replicaID := opts.ReplicaID
	if replicaID == "" {
		replicaID = "controlhub-scheduler"
	}
	clk := opts.Clock
	if clk == nil {
		clk = realSystemClock{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &BuiltinScheduler{
		store:         store,
		executors:     executors,
		replicaID:     replicaID,
		pollInterval:  pollInterval,
		leaseDuration: leaseDuration,
		execTimeout:   execTimeout,
		batchSize:     batchSize,
		clock:         clk,
		onRunOutcome:  opts.OnRunOutcome,
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Start launches the background HA scheduler loop once. Safe to call repeatedly.
func (s *BuiltinScheduler) Start() {
	if s == nil || s.store == nil || s.executors == nil || s.closed.Load() {
		return
	}
	s.mu.Lock()
	if s.started || s.closed.Load() {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.wg.Add(1)
	s.mu.Unlock()

	go s.loop()
}

// Close cancels the scheduler loop and waits cleanly for any in-flight work.
func (s *BuiltinScheduler) Close() {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.cancel()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(DefaultBuiltinSchedulerDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// ProcessOnce claims up to batchSize due or lease-expired scheduled jobs,
// executes each outside any DB transaction, and writes fenced completions.
func (s *BuiltinScheduler) ProcessOnce(ctx context.Context) (int, error) {
	if s == nil || s.store == nil || s.executors == nil {
		return 0, nil
	}
	claimCtx, cancelClaim := context.WithTimeout(ctx, 10*time.Second)
	claimed, err := s.store.ClaimDueJobs(claimCtx, s.replicaID, s.leaseDuration, s.batchSize)
	cancelClaim()
	if err != nil {
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}

	var wg sync.WaitGroup
	for _, item := range claimed {
		if item.ReclaimedPriorID != nil && s.onRunOutcome != nil {
			s.onRunOutcome(item.Job.JobKind, model.ScheduledJobRunStatusLeaseExpired, 0)
		}
		wg.Add(1)
		go func(c model.ClaimedScheduledJob) {
			defer wg.Done()
			s.executeClaimed(ctx, c)
		}(item)
	}
	wg.Wait()
	return len(claimed), nil
}

func (s *BuiltinScheduler) executeClaimed(parentCtx context.Context, claimed model.ClaimedScheduledJob) {
	start := time.Now()
	execCtx, cancelExec := context.WithTimeout(parentCtx, s.execTimeout)
	res := s.executors.Execute(execCtx, claimed.Job)
	cancelExec()
	elapsed := time.Since(start)
	durationMs := uint32(elapsed.Milliseconds())

	runStatus := model.ScheduledJobRunStatusSucceeded
	if !res.Succeeded {
		runStatus = model.ScheduledJobRunStatusFailed
	}

	// Compute strictly future next_run_at > max(dbNow, clockNow) so downtime never causes catch-up storms.
	anchor := s.clock.Now().UTC()
	if claimed.ClaimedAtDBNow.After(anchor) {
		anchor = claimed.ClaimedAtDBNow
	}
	nextRunAt := computeNextFutureRun(claimed.Job.CronExpr, claimed.Job.Timezone, anchor)

	// Use a short detached timeout for fenced completion unless parentCtx was not yet canceled;
	// even during shutdown drain, attempt up to 5s to record the finished run cleanly.
	completeCtx, cancelComplete := context.WithTimeout(context.Background(), 5*time.Second)
	_, _ = s.store.CompleteJobRunWithFence(completeCtx, ScheduledJobCompletionInput{
		JobID:        claimed.Job.ID,
		RunID:        claimed.RunID,
		LeaseToken:   claimed.LeaseToken,
		NextRunAt:    nextRunAt,
		RunStatus:    runStatus,
		DurationMs:   durationMs,
		SummaryJSON:  res.SummaryJSON,
		ErrorCode:    res.ErrorCode,
		ErrorSummary: res.ErrorSummary,
	})
	cancelComplete()

	if s.onRunOutcome != nil {
		s.onRunOutcome(claimed.Job.JobKind, runStatus, elapsed)
	}
}

func computeNextFutureRun(cronExpr, tzName string, anchor time.Time) time.Time {
	_, loc, tzErr := model.ValidateIANAName(tzName)
	if tzErr != nil {
		loc = time.UTC
	}
	sched, err := model.ParseCronSchedule(cronExpr)
	if err == nil {
		if next, nErr := sched.Next(anchor.UTC(), loc); nErr == nil {
			return next
		}
	}
	return anchor.UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
}

func (s *BuiltinScheduler) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.ProcessOnce(s.ctx)
		}
	}
}
