package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// SQLExecSchedulePreflight carries non-locking validation metadata checked
// before consuming a single-use Step-Up TOTP code on schedule arming.
type SQLExecSchedulePreflight struct {
	SQLExecAdmitPreflight
	ApprovalExpiresAt *time.Time
	BelongsToRollout  bool
	ScheduleStatus    string
}

// SQLExecScheduleRepository persists armed/cancelled scheduled execution state
// on change_requests.
type SQLExecScheduleRepository interface {
	GetSchedulePreflight(ctx context.Context, changeID uint64) (SQLExecSchedulePreflight, error)
	ScheduleExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionScheduleRequest, stepUpProofRef string, now time.Time) (model.ChangeRequest, error)
	CancelScheduledExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, reason string, now time.Time) (model.ChangeRequest, error)
}

// ScheduledChangeCandidate describes one due armed change claimed via
// FOR UPDATE SKIP LOCKED with a short-lived fencing lease token.
type ScheduledChangeCandidate struct {
	ChangeID                 uint64
	ChangeKey                string
	ChangeTitle              string
	LeaseToken               string
	ScheduledExecuteAt       time.Time
	ScheduledWindowID        *uint64
	ScheduledByUserID        *uint64
	ScheduledStepUpProofRef  string
	ScheduledExpectedPlanSHA string
	TargetResourceID         *uint64
	MaxLagMs                 int64
}

// ScheduledChangePreDispatchCheck summarizes live safety signals inspected
// right before scheduled admission.
type ScheduledChangePreDispatchCheck struct {
	InvalidReason string // non-empty => cancel schedule (expired/spec changed/window cancelled/cred drifted)
	FreezeBlocked bool
	LagBlocked    bool
	LagDetail     string
	BusyBlocked   bool
}

// ScheduledChangeExecRepository backs HA ScheduledChangeExecWorker polling,
// pre-dispatch safety checks, hold alerts, and atomic scheduled admission.
type ScheduledChangeExecRepository interface {
	ClaimNextDueScheduledChange(ctx context.Context, leaseToken string, leaseTTL time.Duration, now time.Time) (*ScheduledChangeCandidate, error)
	EvaluateScheduledPreDispatchSafety(ctx context.Context, cand ScheduledChangeCandidate, now time.Time) (ScheduledChangePreDispatchCheck, error)
	MarkScheduledChangeHeldOrCancelledWithAudit(ctx context.Context, cand ScheduledChangeCandidate, nextStatus, reason string, now time.Time) error
	AdmitScheduledExecutionWithAudit(ctx context.Context, cand ScheduledChangeCandidate, now time.Time) (model.ChangeSQLExecution, error)
}

const (
	defaultScheduledExecPollInterval = 5 * time.Second
	defaultScheduledExecLeaseTTL     = 90 * time.Second
	defaultScheduledExecMaxLagMs     = 5000
)

// ErrScheduledWindowInvalid indicates the bound maintenance window became
// cancelled, expired, or out of scope before final scheduled admission.
var ErrScheduledWindowInvalid = errors.New("bound maintenance window is cancelled, expired, or out of scope")

// ErrScheduledOperatorRevoked indicates the operator who armed a scheduled
// execution is no longer active, authorized, MFA-compliant, or in scope at
// dispatch time.
var ErrScheduledOperatorRevoked = errors.New("scheduling operator is no longer active or authorized for this target")

// ScheduledChangeExecWorkerOptions tunes the HA scheduled change execution worker.
type ScheduledChangeExecWorkerOptions struct {
	PollInterval time.Duration
	LeaseTTL     time.Duration
	Logger       *slog.Logger
}

// ScheduledChangeExecWorker runs in-process on every ControlHub replica,
// polling due armed scheduled changes via FOR UPDATE SKIP LOCKED, running live
// freeze / lag / cluster-conflict pre-dispatch safety checks, emitting
// change.schedule_held alerts when held, or atomically admitting managed SQL
// execution using the sealed Step-Up proof reference.
type ScheduledChangeExecWorker struct {
	repo         ScheduledChangeExecRepository
	clock        Clock
	metrics      SQLExecMetricsObserver
	pollInterval time.Duration
	leaseTTL     time.Duration
	logger       *slog.Logger

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewScheduledChangeExecWorker constructs an HA ScheduledChangeExecWorker.
func NewScheduledChangeExecWorker(
	repo ScheduledChangeExecRepository,
	clock Clock,
	opts ScheduledChangeExecWorkerOptions,
) *ScheduledChangeExecWorker {
	if clock == nil {
		clock = realSystemClock{}
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultScheduledExecPollInterval
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultScheduledExecLeaseTTL
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &ScheduledChangeExecWorker{
		repo:         repo,
		clock:        clock,
		pollInterval: opts.PollInterval,
		leaseTTL:     opts.LeaseTTL,
		logger:       opts.Logger,
	}
}

// WithMetricsObserver wires zero-DB-scrape SQL execution metrics observation.
func (w *ScheduledChangeExecWorker) WithMetricsObserver(obs SQLExecMetricsObserver) *ScheduledChangeExecWorker {
	if w != nil {
		w.metrics = obs
	}
	return w
}

// Start launches the 5-second background polling loop.
func (w *ScheduledChangeExecWorker) Start() {
	if w == nil || w.repo == nil {
		return
	}
	w.mu.Lock()
	if w.started || w.closed {
		w.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.started = true
	w.wg.Add(1)
	w.mu.Unlock()

	go w.loop(ctx)
}

// Close stops polling and waits for any in-flight dispatch to finish cleanly.
func (w *ScheduledChangeExecWorker) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	cancel := w.cancel
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
	return nil
}

func (w *ScheduledChangeExecWorker) loop(ctx context.Context) {
	defer w.wg.Done()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := w.ProcessOnce(ctx); err != nil {
				if isClosedLeaseDBError(err) {
					return
				}
				if ctx.Err() == nil {
					w.logger.Warn("scheduled change execution worker tick failed", "err", err)
				}
			}
		}
	}
}

// ProcessOnce claims and evaluates all currently due armed scheduled changes
// (bounded per tick to avoid starvation). Exported as a deterministic test seam.
func (w *ScheduledChangeExecWorker) ProcessOnce(ctx context.Context) (int, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	const maxPerTick = 32
	processed := 0
	for processed < maxPerTick {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		now := w.clock.Now().UTC().Truncate(time.Microsecond)
		token, err := generateScheduleLeaseToken()
		if err != nil {
			return processed, err
		}
		cand, err := w.repo.ClaimNextDueScheduledChange(ctx, token, w.leaseTTL, now)
		if err != nil {
			return processed, err
		}
		if cand == nil {
			break
		}
		processed++
		if err := w.processCandidate(ctx, *cand, now); err != nil {
			w.logger.Warn("scheduled change execution candidate processing failed",
				"change_id", cand.ChangeID, "change_key", cand.ChangeKey, "err", err)
		}
	}
	return processed, nil
}

func (w *ScheduledChangeExecWorker) processCandidate(ctx context.Context, cand ScheduledChangeCandidate, now time.Time) error {
	check, err := w.repo.EvaluateScheduledPreDispatchSafety(ctx, cand, now)
	if err != nil {
		return err
	}
	if check.InvalidReason != "" {
		return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusCancelled, check.InvalidReason, now)
	}
	if check.FreezeBlocked {
		return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusHeldFreeze, "Active change freeze window blocked scheduled execution", now)
	}
	if check.LagBlocked {
		reason := check.LagDetail
		if strings.TrimSpace(reason) == "" {
			reason = "Target replication lag or critical lock contention exceeded safety threshold"
		}
		return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusHeldLag, reason, now)
	}
	if check.BusyBlocked {
		return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusHeldBusy, "Another active or unreconciled SQL execution is running on target or cluster", now)
	}

	execItem, err := w.repo.AdmitScheduledExecutionWithAudit(ctx, cand, now)
	if err != nil {
		switch {
		case errors.Is(err, ErrChangeFreezeActive):
			return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusHeldFreeze, "Active change freeze window blocked scheduled execution", now)
		case errors.Is(err, ErrSQLExecTargetBusy):
			return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusHeldBusy, "Another active or unreconciled SQL execution is running on target or cluster", now)
		case errors.Is(err, ErrScheduledWindowInvalid):
			return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusCancelled, "Scheduled execution cancelled: bound maintenance window is cancelled, expired, or no longer covers the change scope", now)
		case errors.Is(err, ErrChangeApprovalExpired), errors.Is(err, ErrChangeSpecChanged), errors.Is(err, ErrSQLExecPlanMismatch), errors.Is(err, ErrSQLExecPlanRejected), errors.Is(err, ErrSQLExecStepUpRequired), errors.Is(err, ErrScheduledOperatorRevoked):
			return w.repo.MarkScheduledChangeHeldOrCancelledWithAudit(ctx, cand, model.ChangeScheduleStatusCancelled, fmt.Sprintf("Scheduled execution cancelled: %v", err), now)
		default:
			return err
		}
	}
	if w.metrics != nil {
		w.metrics.RecordSQLExecAdmitted(execItem.Engine, execItem.ExecutionMode, "scheduled")
	}
	return nil
}

func generateScheduleLeaseToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate schedule lease token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
