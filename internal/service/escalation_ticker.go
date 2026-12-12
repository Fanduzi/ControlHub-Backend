package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultEscalationPollInterval = 5 * time.Second
	DefaultEscalationBatchSize    = 20
	DefaultEscalationTickTimeout  = 15 * time.Second
	DefaultEscalationDrainTimeout = 5 * time.Second
)

// EscalationTickStore executes one HA-safe, SKIP LOCKED escalation tick in MySQL
// obeying strict lock order: incidents FIRST, then incident_escalation_state ([W2-P0-5]).
// ProcessDueEscalations returns the number of escalation steps actually dispatched
// (excluding incidents whose escalation state was disabled/exhausted without executing a step).
type EscalationTickStore interface {
	ProcessDueEscalations(ctx context.Context, limit int) (int, error)
}

// EscalationTickerOptions configures the multi-replica HA escalation loop.
type EscalationTickerOptions struct {
	PollInterval time.Duration
	BatchSize    int
	TickTimeout  time.Duration
	OnOutcome    func(result string)
}

// EscalationTicker polls triggered incidents whose incident_escalation_state is due
// using FOR UPDATE OF i, s SKIP LOCKED (no leader election required, [W2-P1-1]).
// serverboot.Parts.Close MUST close EscalationTicker BEFORE OutboxWorker,
// WebhookDispatcher, and DB.
type EscalationTicker struct {
	store        EscalationTickStore
	pollInterval time.Duration
	batchSize    int
	tickTimeout  time.Duration
	onOutcome    func(result string)

	mu      sync.Mutex
	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	closed  atomic.Bool
}

// NewEscalationTicker constructs an EscalationTicker. Call Start to run in the
// background, or ProcessOnce directly in deterministic tests.
func NewEscalationTicker(store EscalationTickStore, opts EscalationTickerOptions) *EscalationTicker {
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultEscalationPollInterval
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 || batchSize > 50 {
		batchSize = DefaultEscalationBatchSize
	}
	tickTimeout := opts.TickTimeout
	if tickTimeout <= 0 {
		tickTimeout = DefaultEscalationTickTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &EscalationTicker{
		store:        store,
		pollInterval: pollInterval,
		batchSize:    batchSize,
		tickTimeout:  tickTimeout,
		onOutcome:    opts.OnOutcome,
		ctx:          ctx,
		cancel:       cancel,
	}
}

// Start launches the background escalation ticker once. Safe to call multiple times.
func (t *EscalationTicker) Start() {
	if t == nil || t.store == nil || t.closed.Load() {
		return
	}
	t.mu.Lock()
	if t.started || t.closed.Load() {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.wg.Add(1)
	t.mu.Unlock()

	go t.loop()
}

// Close stops the background loop and waits cleanly for any in-flight tick.
func (t *EscalationTicker) Close() {
	if t == nil || !t.closed.CompareAndSwap(false, true) {
		return
	}
	t.cancel()

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(DefaultEscalationDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// ProcessOnce runs one bounded escalation tick synchronously.
func (t *EscalationTicker) ProcessOnce(ctx context.Context) (int, error) {
	if t == nil || t.store == nil {
		return 0, nil
	}
	n, err := t.store.ProcessDueEscalations(ctx, t.batchSize)
	if t.onOutcome != nil {
		for i := 0; i < n; i++ {
			t.onOutcome("dispatched")
		}
		if err != nil {
			t.onOutcome("error")
		}
	}
	return n, err
}

func (t *EscalationTicker) loop() {
	defer t.wg.Done()
	ticker := time.NewTicker(t.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return
		case <-ticker.C:
			tickCtx, cancel := context.WithTimeout(t.ctx, t.tickTimeout)
			_, _ = t.ProcessOnce(tickCtx)
			cancel()
		}
	}
}
