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
	defaultSQLExecPollInterval      = 500 * time.Millisecond
	defaultSQLExecLeaseTTL          = 90 * time.Second
	defaultSQLExecLeaseSafetyMargin = 15 * time.Second
	defaultSQLExecSweepInterval     = 15 * time.Second
)

// SQLExecWorkerOptions tunes background HA worker intervals and test seams.
type SQLExecWorkerOptions struct {
	WorkerID          string
	PollInterval      time.Duration
	LeaseTTL          time.Duration
	LeaseSafetyMargin time.Duration
	SweepInterval     time.Duration
	Executor          *sqlexec.Executor
	Logger            *slog.Logger
}

// SQLExecWorker claims queued managed SQL executions using FOR UPDATE SKIP
// LOCKED, re-verifies live target/credential/freeze invariants before opening
// an isolated target write connection, runs bounded single-transaction DML,
// records lease-fenced finalization, and sweeps expired running leases to
// 'unknown' (never replaying!).
type SQLExecWorker struct {
	repo              SQLExecRepository
	keyring           *credvault.Keyring
	cfg               config.SQLExecConfig
	clock             Clock
	executor          *sqlexec.Executor
	workerID          string
	pollInterval      time.Duration
	leaseTTL          time.Duration
	leaseSafetyMargin time.Duration
	sweepInterval     time.Duration
	logger            *slog.Logger
	metrics           SQLExecMetricsObserver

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
	safetyMargin := opts.LeaseSafetyMargin
	if safetyMargin <= 0 {
		safetyMargin = defaultSQLExecLeaseSafetyMargin
		if safetyMargin >= opts.LeaseTTL/2 {
			safetyMargin = opts.LeaseTTL / 4
		}
	} else if safetyMargin >= opts.LeaseTTL {
		safetyMargin = opts.LeaseTTL / 4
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
		repo:              repo,
		keyring:           keyring,
		cfg:               cfg,
		clock:             clock,
		executor:          opts.Executor,
		workerID:          workerID,
		pollInterval:      opts.PollInterval,
		leaseTTL:          opts.LeaseTTL,
		leaseSafetyMargin: safetyMargin,
		sweepInterval:     opts.SweepInterval,
		logger:            opts.Logger,
	}
}

// WithMetricsObserver wires zero-DB-scrape SQL execution metrics observation.
// Must be called strictly before Start().
func (w *SQLExecWorker) WithMetricsObserver(obs SQLExecMetricsObserver) *SQLExecWorker {
	if w != nil {
		w.metrics = obs
	}
	return w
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
			if swept, err := w.SweepOnce(ctx); err != nil {
				if isClosedLeaseDBError(err) {
					return
				}
				if ctx.Err() == nil {
					w.logger.Warn("sql execution expired lease sweep failed", "worker_id", w.workerID, "err", err)
				}
			} else if swept > 0 {
				w.logger.Warn("swept expired sql execution leases to unknown", "worker_id", w.workerID, "count", swept)
			}
		case <-pollTicker.C:
			// Drain queued runs eagerly while work exists, checking ctx between claims.
			for ctx.Err() == nil {
				claimed, err := w.RunOnce(ctx)
				if err != nil {
					if isClosedLeaseDBError(err) {
						return
					}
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
	claimStartedAt := w.clock.Now()
	claimed, err := w.repo.ClaimNextQueuedExecution(ctx, w.workerID, w.leaseTTL)
	if err != nil {
		return false, err
	}
	if claimed == nil {
		return false, nil
	}
	w.executeClaimedRun(ctx, *claimed, claimStartedAt)
	return true, nil
}

func (w *SQLExecWorker) executeClaimedRun(parentCtx context.Context, claimed SQLExecClaimedRun, claimStartedAt time.Time) {
	runCtx, cancelRun := context.WithCancel(parentCtx)
	defer cancelRun()

	// Renew lease periodically and proactively cancel runCtx before the
	// confirmed lease expires (minus safety margin) to prevent split-brain writes.
	confirmedExpiresAt := claimStartedAt.Add(w.leaseTTL)
	renewDone := make(chan struct{})
	go w.renewLeaseLoop(runCtx, claimed, confirmedExpiresAt, cancelRun, renewDone)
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
		}, claimStartedAt)
		return
	}

	startedAt := claimStartedAt
	if dctx != nil && dctx.Execution.StartedAt != nil && !dctx.Execution.StartedAt.IsZero() {
		startedAt = *dctx.Execution.StartedAt
	}

	// Re-verify ALL control-plane invariants strictly BEFORE opening target write DB.
	if errCode, errSummary, ok := validateDispatchContext(claimed, dctx); !ok {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    errCode,
			ErrorSummary: errSummary,
		}, startedAt)
		return
	}

	if w.keyring == nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "credential vault keyring is not configured",
		}, startedAt)
		return
	}
	rawDSN, err := w.keyring.DecryptContext(runCtx, DBExecCredentialAAD(dctx.Credential.SecretRef), dctx.Credential.DSNCiphertext)
	if err != nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "failed to decrypt execution credential",
		}, startedAt)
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

	if runCtx.Err() != nil {
		w.finalize(claimed, sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrLeaseExpired,
			ErrorSummary: "execution lease lost or expired before target dispatch",
		}, startedAt)
		return
	}

	cb := w.buildWorkerCallbacks(claimed)
	var result sqlexec.ExecResult
	switch dctx.Plan.ExecutionMode {
	case model.SQLExecModeDMLSingleTX:
		result = w.executor.ExecuteDMLSingleTX(runCtx, dctx.Credential.Engine, rawDSN, policy, pin, dctx.Plan.RenderedSteps[0], dctx.Plan.Bounds)
	case model.SQLExecModeDMLBatched:
		resume, rErr := w.buildBatchedResumeState(runCtx, dctx)
		if rErr != nil {
			result = sqlexec.ExecResult{
				Outcome:      sqlexec.ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "failed to decrypt persisted opaque batch cursor",
			}
		} else {
			result = w.executor.ExecuteDMLBatched(runCtx, dctx.Credential.Engine, rawDSN, policy, pin, dctx.Plan.RenderedSteps[0], dctx.Plan.Bounds, resume, cb)
		}
	case model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace:
		result = w.executor.ExecuteMySQLDDL(runCtx, dctx.Credential.Engine, rawDSN, policy, pin, dctx.Plan.RenderedSteps[0], dctx.Plan.Bounds)
	case model.SQLExecModePGSafeDDL:
		result = w.executor.ExecutePGDDL(runCtx, rawDSN, policy, pin, dctx.Plan.RenderedSteps, dctx.Plan.Bounds, cb)
	case model.SQLExecModeTiDBNative:
		var extRef string
		if dctx.Execution.ExternalJobRef != nil {
			extRef = *dctx.Execution.ExternalJobRef
		}
		result = w.executor.ExecuteTiDBDDL(runCtx, rawDSN, policy, pin, dctx.Plan.RenderedSteps[0], dctx.Plan.Bounds, sqlexec.TiDBDDLResumeState{
			ExecutionKey:   dctx.Execution.ExecutionKey,
			ExternalJobRef: extRef,
			AckedSignalSeq: dctx.Execution.AckedSignalSeq,
		}, cb)
	case model.SQLExecModeThrottledArchive:
		resume, rErr := w.buildBatchedResumeState(runCtx, dctx)
		if rErr != nil {
			result = sqlexec.ExecResult{
				Outcome:      sqlexec.ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "failed to decrypt persisted opaque archive cursor",
			}
		} else {
			result = w.executor.ExecuteThrottledArchive(runCtx, dctx.Credential.Engine, rawDSN, policy, pin, dctx.Plan.RenderedSteps[0], dctx.Plan.Bounds, resume, cb)
		}
	case model.SQLExecModeGhostOrphanCleanup:
		activeGhost := make([]sqlexec.ActiveGhostExecution, 0, len(dctx.ActiveGhostExecutions))
		for _, a := range dctx.ActiveGhostExecutions {
			activeGhost = append(activeGhost, sqlexec.ActiveGhostExecution{
				ExecutionKey: a.ExecutionKey,
				DatabaseName: a.DatabaseName,
				TableName:    a.TableName,
			})
		}
		result = w.executor.ExecuteGhostOrphanCleanup(runCtx, rawDSN, policy, pin, dctx.Plan.RenderedSteps, dctx.Plan.Bounds, activeGhost, w.clock.Now().UTC(), cb)
	default:
		result = sqlexec.ExecResult{
			Outcome:      sqlexec.ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: fmt.Sprintf("unsupported worker execution mode %q", dctx.Plan.ExecutionMode),
		}
	}
	w.finalize(claimed, result, startedAt)
}

func (w *SQLExecWorker) buildWorkerCallbacks(claimed SQLExecClaimedRun) sqlexec.BatchedExecCallbacks {
	return sqlexec.BatchedExecCallbacks{
		PollControl: func(ctx context.Context) (sqlexec.BatchedControlSnapshot, error) {
			pollRes, err := w.repo.PollExecutionControlAndFreeze(ctx, claimed.ExecutionID, claimed.LeaseToken, claimed.AttemptEpoch)
			if err != nil {
				return sqlexec.BatchedControlSnapshot{}, err
			}
			snap := sqlexec.BatchedControlSnapshot{
				SignalSeq:     pollRes.SignalSeq,
				ControlSignal: pollRes.ControlSignal,
				FreezeActive:  pollRes.FreezeActive,
				LeaseLost:     pollRes.LeaseLost,
			}
			if pollRes.Params != nil {
				snap.BatchSize = pollRes.Params.BatchSize
				snap.SleepMs = pollRes.Params.SleepMs
				snap.MaxLagMs = pollRes.Params.MaxLagMs
			}
			return snap, nil
		},
		ReportProgress: func(ctx context.Context, upd sqlexec.BatchedProgressUpdate) error {
			var throttleRaw, coordsRaw json.RawMessage
			if upd.ThrottleState != nil {
				if b, err := json.Marshal(upd.ThrottleState); err == nil {
					throttleRaw = b
				}
			}
			if upd.RecoveryCoords != nil {
				if b, err := json.Marshal(upd.RecoveryCoords); err == nil {
					coordsRaw = b
				}
			}
			var opaqueCursor string
			if upd.HasCursor && upd.LastCursorPK != "" {
				opaqueCursor = w.sealOpaqueCursor(claimed.ExecutionKey, upd.LastCursorPK)
			}
			return w.repo.UpdateExecutionProgress(ctx, SQLExecProgressInput{
				ExecutionID:        claimed.ExecutionID,
				LeaseToken:         claimed.LeaseToken,
				AttemptEpoch:       claimed.AttemptEpoch,
				CurrentBatch:       upd.CurrentBatch,
				RowsMatched:        upd.RowsMatched,
				RowsAffected:       upd.RowsAffected,
				ProgressPercent:    upd.ProgressPct,
				AckedSignalSeq:     upd.AckedSignalSeq,
				ExternalJobRef:     upd.ExternalJobRef,
				OpaqueCursor:       opaqueCursor,
				ThrottleStateJSON:  throttleRaw,
				RecoveryCoordsJSON: coordsRaw,
			})
		},
		UpdateStep: func(ctx context.Context, upd sqlexec.StepStatusUpdate) error {
			var telRaw json.RawMessage
			if len(upd.Telemetry) > 0 {
				if b, err := json.Marshal(upd.Telemetry); err == nil {
					telRaw = b
				}
			}
			return w.repo.UpdateStepStatus(ctx, SQLExecStepUpdateInput{
				ExecutionID:   claimed.ExecutionID,
				StepOrdinal:   upd.StepOrdinal,
				Status:        upd.Status,
				RowsMatched:   upd.RowsMatched,
				RowsAffected:  upd.RowsAffected,
				TelemetryJSON: telRaw,
				ErrorCode:     upd.ErrorCode,
				ErrorSummary:  upd.ErrorSummary,
			})
		},
		LoadActiveGhostExecutions: func(ctx context.Context) ([]sqlexec.ActiveGhostExecution, error) {
			refs, err := w.repo.ListActiveGhostExecutionsForTarget(ctx, claimed.TargetResourceID)
			if err != nil {
				return nil, err
			}
			out := make([]sqlexec.ActiveGhostExecution, 0, len(refs))
			for _, a := range refs {
				out = append(out, sqlexec.ActiveGhostExecution{
					ExecutionKey: a.ExecutionKey,
					DatabaseName: a.DatabaseName,
					TableName:    a.TableName,
				})
			}
			return out, nil
		},
		Now: func() time.Time {
			return w.clock.Now().UTC()
		},
	}
}

func sqlExecCursorAAD(executionKey string) string {
	return "sqlexec-cursor:" + strings.TrimSpace(executionKey)
}

func (w *SQLExecWorker) sealOpaqueCursor(executionKey, rawPK string) string {
	if w == nil || w.keyring == nil || strings.TrimSpace(rawPK) == "" || strings.TrimSpace(executionKey) == "" {
		return ""
	}
	ct, _, err := w.keyring.EncryptContext(context.Background(), sqlExecCursorAAD(executionKey), strings.TrimSpace(rawPK))
	if err != nil {
		return ""
	}
	return ct
}

func (w *SQLExecWorker) buildBatchedResumeState(ctx context.Context, dctx *SQLExecDispatchContext) (sqlexec.BatchedExecResumeState, error) {
	st := sqlexec.BatchedExecResumeState{
		ExecutionKey:   dctx.Execution.ExecutionKey,
		StartBatch:     dctx.Execution.CurrentBatch,
		RowsMatched:    dctx.Execution.RowsMatched,
		RowsAffected:   dctx.Execution.RowsAffected,
		RecoveryCoords: dctx.Execution.RecoveryCoords,
	}
	if ts := dctx.Execution.ThrottleState; ts != nil {
		st.HasThrottleState = true
		st.BatchSize = ts.BatchSize
		st.SleepMs = ts.SleepMs
		st.MaxLagMs = ts.MaxLagMs
	}
	if strings.TrimSpace(dctx.OpaqueCursor) != "" {
		if w == nil || w.keyring == nil {
			return sqlexec.BatchedExecResumeState{}, fmt.Errorf("vault keyring unavailable for opaque batch cursor")
		}
		plainPK, err := w.keyring.DecryptContext(ctx, sqlExecCursorAAD(dctx.Execution.ExecutionKey), dctx.OpaqueCursor)
		if err != nil {
			return sqlexec.BatchedExecResumeState{}, err
		}
		st.HasCursor = true
		st.LastCursorPK = strings.TrimSpace(plainPK)
	}
	return st, nil
}

func validateDispatchContext(claimed SQLExecClaimedRun, dctx *SQLExecDispatchContext) (string, string, bool) {
	if dctx == nil {
		return model.SQLExecErrPlanMismatch, "execution dispatch context missing", false
	}
	if dctx.Change.Status != model.ChangeStatusExecuting || !dctx.ChangeSpecValid {
		return model.SQLExecErrPlanMismatch, "change request state or spec hash drifted prior to dispatch", false
	}
	if dctx.Plan.ID != claimed.PlanID ||
		!isWorkerSupportedExecMode(dctx.Plan.ExecutionMode) ||
		len(dctx.Plan.RenderedSteps) == 0 {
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
	for _, bw := range dctx.BlockingFreezes {
		if !dctx.Change.FreezeOverride ||
			dctx.Change.FreezeOverrideWindowID == nil ||
			bw.ID != *dctx.Change.FreezeOverrideWindowID ||
			!bw.AllowEmergencyOverride {
			return model.SQLExecErrFreezeActive, "active change freeze or blocking maintenance window prevented execution dispatch", false
		}
	}
	return "", "", true
}

func (w *SQLExecWorker) renewLeaseLoop(
	ctx context.Context,
	claimed SQLExecClaimedRun,
	confirmedExpiresAt time.Time,
	cancelRun context.CancelFunc,
	done chan struct{},
) {
	defer close(done)

	usableWindow := w.leaseTTL - w.leaseSafetyMargin
	interval := w.leaseTTL / 3
	if usableWindow > 0 && interval > usableWindow/2 {
		interval = usableWindow / 2
	}
	if interval < 20*time.Millisecond {
		interval = 20 * time.Millisecond
	}

	safetyDeadline := confirmedExpiresAt.Add(-w.leaseSafetyMargin)
	remaining := safetyDeadline.Sub(w.clock.Now())
	if remaining <= 0 {
		w.logger.Warn("sql execution lease safety margin already reached at claim; cancelling local execution", "execution_id", claimed.ExecutionID)
		cancelRun()
		return
	}

	safetyTimer := time.NewTimer(remaining)
	defer safetyTimer.Stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-safetyTimer.C:
			w.logger.Warn("sql execution confirmed lease safety margin reached without renewal; cancelling local execution", "execution_id", claimed.ExecutionID)
			cancelRun()
			return
		case <-ticker.C:
			attemptStart := w.clock.Now()
			untilSafety := safetyDeadline.Sub(attemptStart)
			if untilSafety <= 0 {
				w.logger.Warn("sql execution confirmed lease safety margin reached before renewal attempt; cancelling local execution", "execution_id", claimed.ExecutionID)
				cancelRun()
				return
			}
			rpcTimeout := 5 * time.Second
			if untilSafety < rpcTimeout {
				rpcTimeout = untilSafety
			}
			renewCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
			ok, err := w.repo.RenewExecutionLease(renewCtx, claimed.ExecutionID, claimed.LeaseToken, claimed.AttemptEpoch, w.leaseTTL)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.logger.Warn("failed to renew sql execution lease", "execution_id", claimed.ExecutionID, "err", err)
				if !w.clock.Now().Before(safetyDeadline) {
					w.logger.Warn("sql execution lease renewal failed past safety deadline; cancelling local execution", "execution_id", claimed.ExecutionID)
					cancelRun()
					return
				}
				continue
			}
			if !ok {
				w.logger.Warn("lost sql execution lease; cancelling local execution", "execution_id", claimed.ExecutionID)
				cancelRun()
				return
			}
			confirmedExpiresAt = attemptStart.Add(w.leaseTTL)
			safetyDeadline = confirmedExpiresAt.Add(-w.leaseSafetyMargin)
			nextRemaining := safetyDeadline.Sub(w.clock.Now())
			if nextRemaining <= 0 {
				w.logger.Warn("sql execution lease renewal exceeded safety window; cancelling local execution", "execution_id", claimed.ExecutionID)
				cancelRun()
				return
			}
			if !safetyTimer.Stop() {
				select {
				case <-safetyTimer.C:
				default:
				}
			}
			safetyTimer.Reset(nextRemaining)
		}
	}
}

func (w *SQLExecWorker) finalize(claimed SQLExecClaimedRun, res sqlexec.ExecResult, startedAt time.Time) {
	var coordsJSON, throttleJSON json.RawMessage
	if res.RecoveryCoords != nil {
		if b, err := json.Marshal(res.RecoveryCoords); err == nil {
			coordsJSON = b
		}
	}
	if res.ThrottleState != nil {
		if b, err := json.Marshal(res.ThrottleState); err == nil {
			throttleJSON = b
		}
	}
	telMap := map[string]any{
		"workerId":      w.workerID,
		"engine":        claimed.Engine,
		"executionMode": claimed.ExecutionMode,
		"batches":       res.BatchCount,
	}
	for k, v := range res.Telemetry {
		telMap[k] = v
	}
	telemetry, _ := json.Marshal(telMap)

	stepResults := make([]SQLExecStepUpdateInput, 0, len(res.StepResults))
	for _, sr := range res.StepResults {
		var srTel json.RawMessage
		if len(sr.Telemetry) > 0 {
			if b, err := json.Marshal(sr.Telemetry); err == nil {
				srTel = b
			}
		}
		stepResults = append(stepResults, SQLExecStepUpdateInput{
			ExecutionID:   claimed.ExecutionID,
			StepOrdinal:   sr.StepOrdinal,
			Status:        sr.Status,
			RowsMatched:   sr.RowsMatched,
			RowsAffected:  sr.RowsAffected,
			TelemetryJSON: srTel,
			ErrorCode:     sr.ErrorCode,
			ErrorSummary:  sr.ErrorSummary,
		})
	}

	outcome := string(res.Outcome)
	switch outcome {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusFailed, model.SQLExecStatusUnknown,
		model.SQLExecStatusPaused, model.SQLExecStatusCancelled:
	default:
		outcome = model.SQLExecStatusFailed
	}

	finCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var opaqueCursor string
	if res.HasCursor && res.LastCursorPK != "" {
		opaqueCursor = w.sealOpaqueCursor(claimed.ExecutionKey, res.LastCursorPK)
	}

	finishedAt := w.clock.Now().UTC().Truncate(time.Microsecond)
	err := w.repo.FinalizeExecutionWithAudit(finCtx, SQLExecFinalizeInput{
		ExecutionID:        claimed.ExecutionID,
		ChangeRequestID:    claimed.ChangeRequestID,
		LeaseToken:         claimed.LeaseToken,
		AttemptEpoch:       claimed.AttemptEpoch,
		Outcome:            outcome,
		RowsMatched:        res.RowsMatched,
		RowsAffected:       res.RowsAffected,
		BatchCount:         res.BatchCount,
		AckedSignalSeq:     res.AckedSignalSeq,
		ExternalJobRef:     res.ExternalJobRef,
		OpaqueCursor:       opaqueCursor,
		RecoveryCoordsJSON: coordsJSON,
		ThrottleStateJSON:  throttleJSON,
		TelemetryJSON:      telemetry,
		StepResults:        stepResults,
		ErrorCode:          res.ErrorCode,
		ErrorSummary:       res.ErrorSummary,
		Now:                finishedAt,
	})
	if err != nil {
		w.logger.Error("failed to finalize sql execution", "execution_id", claimed.ExecutionID, "outcome", outcome, "err", err)
		return
	}
	if w.metrics != nil && outcome != model.SQLExecStatusPaused {
		dur := finishedAt.Sub(startedAt)
		if dur < 0 {
			dur = 0
		}
		w.metrics.RecordSQLExecCompleted(claimed.Engine, claimed.ExecutionMode, outcome, dur)
	}
}

func isWorkerSupportedExecMode(mode string) bool {
	switch mode {
	case model.SQLExecModeDMLSingleTX,
		model.SQLExecModeDMLBatched,
		model.SQLExecModeMySQLInstant,
		model.SQLExecModeMySQLInplace,
		model.SQLExecModeTiDBNative,
		model.SQLExecModePGSafeDDL,
		model.SQLExecModeThrottledArchive,
		model.SQLExecModeGhostOrphanCleanup:
		return true
	default:
		return false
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
