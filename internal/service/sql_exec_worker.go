package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

const (
	defaultSQLExecPollInterval  = 500 * time.Millisecond
	defaultSQLExecLeaseTTL      = 90 * time.Second
	defaultSQLExecSweepInterval = 15 * time.Second
)

// SQLExecWorkerOptions tunes background HA worker intervals and test seams.
type SQLExecWorkerOptions struct {
	WorkerID      string
	PollInterval  time.Duration
	LeaseTTL      time.Duration
	SweepInterval time.Duration
	Executor      *sqlexec.Executor
	Logger        *slog.Logger
}

// SQLExecWorker claims queued managed SQL executions using FOR UPDATE SKIP
// LOCKED, re-verifies live target/credential/freeze invariants before opening
// an isolated target write connection, runs bounded single-transaction DML,
// records lease-fenced finalization, and sweeps expired running leases to
// 'unknown' (never replaying!).
type SQLExecWorker struct {
	repo          SQLExecRepository
	keyring       *credvault.Keyring
	cfg           config.SQLExecConfig
	clock         Clock
	executor      *sqlexec.Executor
	workerID      string
	pollInterval  time.Duration
	leaseTTL      time.Duration
	sweepInterval time.Duration
	logger        *slog.Logger

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewSQLExecWorker constructs an HA managed SQL execution worker.
func NewSQLExecWorker(
	repo SQLExecRepository,
	keyring *credvault.Keyring,
	cfg config.SQLExecConfig,
	clock Clock,
	opts SQLExecWorkerOptions,
) *SQLExecWorker {
	if clock == nil {
		clock = realSystemClock{}
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultSQLExecPollInterval
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultSQLExecLeaseTTL
	}
	if opts.SweepInterval <= 0 {
		opts.SweepInterval = defaultSQLExecSweepInterval
	}
	if opts.Executor == nil {
		opts.Executor = sqlexec.NewExecutor()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	workerID := strings.TrimSpace(opts.WorkerID)
	if workerID == "" {
		workerID = defaultSQLExecWorkerID()
	}
	return &SQLExecWorker{
		repo:          repo,
		keyring:       keyring,
		cfg:           cfg,
		clock:         clock,
		executor:      opts.Executor,
		workerID:      workerID,
		pollInterval:  opts.PollInterval,
		leaseTTL:      opts.LeaseTTL,
		sweepInterval: opts.SweepInterval,
		logger:        opts.Logger,
	}
}

// Executor returns the underlying DML executor so integration tests can attach
// deterministic BeforeCommit hooks without global mutable state.
func (w *SQLExecWorker) Executor() *sqlexec.Executor {
	if w == nil {
		return nil
	}
	return w.executor
}

// Start launches the background HA claim and expired-lease sweep loop.
func (w *SQLExecWorker) Start() {
	if w == nil {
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

// Close signals the background worker to stop claiming new executions and waits
// for any in-flight execution + finalization write to drain cleanly.
func (w *SQLExecWorker) Close() error {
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

func (w *SQLExecWorker) loop(ctx context.Context) {
	defer w.wg.Done()

	pollTicker := time.NewTicker(w.pollInterval)
	defer pollTicker.Stop()

	sweepTicker := time.NewTicker(w.sweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sweepTicker.C:
			if swept, err := w.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				w.logger.Warn("sql execution expired lease sweep failed", "worker_id", w.workerID, "err", err)
			} else if swept > 0 {
				w.logger.Warn("swept expired sql execution leases to unknown", "worker_id", w.workerID, "count", swept)
			}
		case <-pollTicker.C:
			// Drain queued runs eagerly while work exists, checking ctx between claims.
			for ctx.Err() == nil {
				claimed, err := w.RunOnce(ctx)
				if err != nil {
					if ctx.Err() == nil {
						w.logger.Warn("sql execution worker cycle failed", "worker_id", w.workerID, "err", err)
					}
					break
				}
				if !claimed {
					break
				}
			}
		}
	}
}

// SweepOnce sweeps expired running execution leases strictly to 'unknown'.
func (w *SQLExecWorker) SweepOnce(ctx context.Context) (int, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	return w.repo.SweepExpiredRunningExecutions(ctx)
}

// RunOnce attempts to claim and execute at most one queued SQL execution.
// It returns (true, nil) when a queued run was claimed and processed.
func (w *SQLExecWorker) RunOnce(ctx context.Context) (bool, error) {
	if w == nil || w.repo == nil {
		return false, nil
	}
	claimed, err := w.repo.ClaimNextQueuedExecution(ctx, w.workerID, w.leaseTTL)
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}
	w.executeClaimedRun(ctx, *claimed)
	return true, nil
}

func (w *SQLExecWorker) executeClaimedRun(parentCtx context.Context, claimed SQLExecClaimedRun) {
	runCtx, cancelRun := context.WithCancel(parentCtx)
	defer cancelRun()

	// Renew lease periodically until execution finishes.
	renewDone := make(chan struct{})
	go w.renewLeaseLoop(runCtx, claimed, cancelRun, renewDone)
	defer func() {
		cancelRun()
		<-renewDone
	}()

	dctx, err := w.repo.LoadDispatchContext(runCtx, claimed.ExecutionID)
	if err != nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "failed to load execution dispatch context",
		})
		return
	}

	// Re-verify ALL control-plane invariants strictly BEFORE opening target write DB.
	if errCode, errSummary, ok := validateDispatchContext(claimed, dctx); !ok {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    errCode,
			ErrorSummary: errSummary,
		})
		return
	}

	if w.keyring == nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "credential vault keyring is not configured",
		})
		return
	}
	rawDSN, err := w.keyring.DecryptContext(runCtx, DBExecCredentialAAD(dctx.Credential.SecretRef), dctx.Credential.DSNCiphertext)
	if err != nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "failed to decrypt execution credential",
		})
		return
	}

	policy := sqlexec.DSNPolicy{
		IsProduction:    w.cfg.IsProduction,
		SSRF:            w.cfg.SSRFPolicy(),
		AllowUnixSocket: w.cfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
	pin := sqlexec.TargetPin{
		Host: strings.TrimSpace(dctx.Credential.BoundHost),
		Port: dctx.Credential.BoundPort,
	}
	step := dctx.Plan.RenderedSteps[0]

	result := w.executor.ExecuteDMLSingleTX(runCtx, dctx.Credential.Engine, rawDSN, policy, pin, step, dctx.Plan.Bounds)
	w.finalize(claimed, result)
}

func validateDispatchContext(claimed SQLExecClaimedRun, dctx *SQLExecDispatchContext) (string, string, bool) {
	if dctx == nil {
		return model.SQLExecErrPlanMismatch, "execution dispatch context missing", false
	}
	if dctx.Change.Status != model.ChangeStatusExecuting || !dctx.ChangeSpecValid {
		return model.SQLExecErrPlanMismatch, "change request state or spec hash drifted prior to dispatch", false
	}
	if dctx.Plan.ID != claimed.PlanID ||
		dctx.Plan.ExecutionMode != model.SQLExecModeDMLSingleTX ||
		len(dctx.Plan.RenderedSteps) != 1 {
		return model.SQLExecErrPlanMismatch, "compiled execution plan is invalid or unsupported", false
	}
	if !dctx.Credential.Enabled ||
		dctx.Credential.PolicyVersion != claimed.ExecCredentialPolicyVersion ||
		dctx.Credential.ResourceID != claimed.TargetResourceID {
		return model.SQLExecErrPlanMismatch, "execution credential was disabled or modified after approval", false
	}
	if dctx.LiveResource.Archived ||
		dctx.LiveResource.ResourceType != "database_instance" ||
		!strings.EqualFold(strings.TrimSpace(dctx.LiveResource.ProfileHost), strings.TrimSpace(dctx.Credential.BoundHost)) ||
		dctx.LiveResource.ProfilePort != dctx.Credential.BoundPort {
		return model.SQLExecErrPlanMismatch, "CMDB target endpoint drifted from pinned execution credential", false
	}
	liveTier := strings.TrimSpace(dctx.LiveResource.EnvironmentTier)
	if liveTier == "" {
		liveTier = model.EnvironmentTierProduction
	}
	if !strings.EqualFold(liveTier, strings.TrimSpace(dctx.Plan.TargetEnvironmentTier)) {
		return model.SQLExecErrPlanMismatch, "target environment tier drifted from compiled execution plan", false
	}
	if len(dctx.BlockingFreezes) > 0 && !dctx.Change.FreezeOverride {
		return model.SQLExecErrFreezeActive, "active change freeze or blocking maintenance window prevented execution dispatch", false
	}
	return "", "", true
}

func (w *SQLExecWorker) renewLeaseLoop(ctx context.Context, claimed SQLExecClaimedRun, cancelRun context.CancelFunc, done chan struct{}) {
	defer close(done)

	interval := w.leaseTTL / 3
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			ok, err := w.repo.RenewExecutionLease(renewCtx, claimed.ExecutionID, claimed.LeaseToken, claimed.AttemptEpoch, w.leaseTTL)
			cancel()
			if err != nil {
				w.logger.Warn("failed to renew sql execution lease", "execution_id", claimed.ExecutionID, "err", err)
				continue
			}
			if !ok {
				w.logger.Warn("lost sql execution lease; cancelling local execution", "execution_id", claimed.ExecutionID)
				cancelRun()
				return
			}
		}
	}
}

func (w *SQLExecWorker) finalize(claimed SQLExecClaimedRun, res sqlexec.ExecResult) {
	var coordsJSON json.RawMessage
	if res.RecoveryCoords != nil {
		if b, err := json.Marshal(res.RecoveryCoords); err == nil {
			coordsJSON = b
		}
	}
	telemetry, _ := json.Marshal(map[string]any{
		"workerId":      w.workerID,
		"engine":        claimed.Engine,
		"executionMode": claimed.ExecutionMode,
		"batches":       res.BatchCount,
	})

	outcome := string(res.Outcome)
	switch outcome {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusFailed, model.SQLExecStatusUnknown:
	default:
		outcome = model.SQLExecStatusFailed
	}

	finCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := w.repo.FinalizeExecutionWithAudit(finCtx, SQLExecFinalizeInput{
		ExecutionID:        claimed.ExecutionID,
		ChangeRequestID:    claimed.ChangeRequestID,
		LeaseToken:         claimed.LeaseToken,
		AttemptEpoch:       claimed.AttemptEpoch,
		Outcome:            outcome,
		RowsMatched:        res.RowsMatched,
		RowsAffected:       res.RowsAffected,
		BatchCount:         res.BatchCount,
		RecoveryCoordsJSON: coordsJSON,
		TelemetryJSON:      telemetry,
		ErrorCode:          res.ErrorCode,
		ErrorSummary:       res.ErrorSummary,
		Now:                w.clock.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		w.logger.Error("failed to finalize sql execution", "execution_id", claimed.ExecutionID, "outcome", outcome, "err", err)
	}
}

func defaultSQLExecWorkerID() string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = "controlhub"
	}
	if len(host) > 64 {
		host = host[:64]
	}
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("sqlexec-%s-%s", host, hex.EncodeToString(buf[:]))
}
