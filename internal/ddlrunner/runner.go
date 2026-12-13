package ddlrunner

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	defaultRunnerVersion      = "v1.9.0"
	defaultPollInterval       = 3 * time.Second
	defaultHeartbeatInterval  = 25 * time.Second
	defaultLeaseRenewInterval = 20 * time.Second
	defaultLeaseSafetyMargin  = 15 * time.Second
)

// RunnerConfig configures the pull-mode controlhub-ddl-runner daemon.
type RunnerConfig struct {
	RunnerVersion         string
	ImageDigest           string
	GhOstBinary           string
	BinlogvizBinary       string
	MySQLBinary           string
	WorkDir               string
	PollInterval          time.Duration
	HeartbeatInterval     time.Duration
	LeaseRenewInterval    time.Duration
	LeaseSafetyMargin     time.Duration
	SocketPollInterval    time.Duration
	AllowInsecureLocalDev bool
	GhostPrecheck         GhostPrecheckFunc
	Logger                *log.Logger
}

// Runner is the pull-mode daemon that heartbeats, claims authorized jobs,
// maintains fenced leases, and drives gh-ost / binlogviz subprocesses.
type Runner struct {
	client       ControlHubClient
	cfg          RunnerConfig
	toolVersions model.DDLRunnerHeartbeatRequest
	logger       *log.Logger
}

// NewRunner constructs a pull-mode Runner bound to client and cfg.
func NewRunner(client ControlHubClient, cfg RunnerConfig) *Runner {
	if strings.TrimSpace(cfg.RunnerVersion) == "" {
		cfg.RunnerVersion = defaultRunnerVersion
	}
	if strings.TrimSpace(cfg.GhOstBinary) == "" {
		cfg.GhOstBinary = "gh-ost"
	}
	if strings.TrimSpace(cfg.BinlogvizBinary) == "" {
		cfg.BinlogvizBinary = "binlogviz"
	}
	if strings.TrimSpace(cfg.MySQLBinary) == "" {
		cfg.MySQLBinary = "mysql"
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.LeaseRenewInterval <= 0 {
		cfg.LeaseRenewInterval = defaultLeaseRenewInterval
	}
	if cfg.LeaseSafetyMargin <= 0 {
		cfg.LeaseSafetyMargin = defaultLeaseSafetyMargin
	}
	if cfg.SocketPollInterval <= 0 {
		cfg.SocketPollInterval = defaultGhostSocketPollInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}

	r := &Runner{
		client: client,
		cfg:    cfg,
		logger: logger,
	}
	r.toolVersions = model.DDLRunnerHeartbeatRequest{
		RunnerVersion:    sanitizeVersionToken(cfg.RunnerVersion),
		GhOstVersion:     probeBinaryVersion(cfg.GhOstBinary, "--version"),
		BinlogVizVersion: probeBinaryVersion(cfg.BinlogvizBinary, "--version"),
		ImageDigest:      strings.TrimSpace(cfg.ImageDigest),
	}
	return r
}

// SendHeartbeat reports liveness and probed tool versions to ControlHub.
func (r *Runner) SendHeartbeat(ctx context.Context) (model.DDLRunnerHeartbeatResponse, error) {
	return r.client.Heartbeat(ctx, r.toolVersions)
}

// Run loops heartbeating and claiming jobs until ctx is cancelled (SIGTERM/SIGINT).
func (r *Runner) Run(ctx context.Context) error {
	if _, err := r.SendHeartbeat(ctx); err != nil {
		r.logger.Printf("ddl-runner initial heartbeat warning: %v", err)
	}

	pollTicker := time.NewTicker(r.cfg.PollInterval)
	hbTicker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer pollTicker.Stop()
	defer hbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-hbTicker.C:
			if _, err := r.SendHeartbeat(ctx); err != nil && ctx.Err() == nil {
				r.logger.Printf("ddl-runner heartbeat failed: %v", err)
			}
		case <-pollTicker.C:
			claimed, err := r.RunOnce(ctx)
			if err != nil && ctx.Err() == nil {
				r.logger.Printf("ddl-runner cycle error: %v", err)
				continue
			}
			// If we claimed and completed a job, check immediately for more queued work.
			for claimed && ctx.Err() == nil {
				claimed, err = r.RunOnce(ctx)
				if err != nil && ctx.Err() == nil {
					r.logger.Printf("ddl-runner cycle error: %v", err)
					break
				}
			}
		}
	}
}

// RunOnce claims at most one job, executes it under fenced lease renewal, and
// reports its terminal outcome back to ControlHub.
func (r *Runner) RunOnce(ctx context.Context) (bool, error) {
	job, err := r.client.Claim(ctx)
	if err != nil {
		return false, err
	}
	if !job.Claimed {
		return false, nil
	}
	return true, r.executeClaimedJob(ctx, job)
}

func (r *Runner) executeClaimedJob(ctx context.Context, job model.DDLRunnerClaimedJob) error {
	leaseExpires := time.Now().UTC().Add(90 * time.Second)
	if job.LeaseExpiresAt != nil && !job.LeaseExpiresAt.IsZero() {
		leaseExpires = job.LeaseExpiresAt.UTC()
	}

	leaseState := newLeaseCoordinator(leaseExpires, job.SignalSeq, job.ControlSignal)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// Start background lease renewal goroutine with local safety-margin fencing.
	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		r.leaseLoop(runCtx, cancelRun, job, leaseState)
	}()

	var completeReq model.DDLRunnerCompleteRequest
	completeReq.LeaseToken = job.LeaseToken
	completeReq.AttemptEpoch = job.AttemptEpoch
	completeReq.JobKind = job.JobKind

	switch job.JobKind {
	case model.DDLRunnerJobKindMySQLGhost:
		res := RunGhostJob(runCtx, job, GhostRunOptions{
			GhOstBinary:           r.cfg.GhOstBinary,
			WorkDir:               r.cfg.WorkDir,
			SocketPollInterval:    r.cfg.SocketPollInterval,
			AllowInsecureLocalDev: r.cfg.AllowInsecureLocalDev,
			Precheck:              r.cfg.GhostPrecheck,
			LeaseState:            leaseState,
		})
		completeReq.Outcome = res.Outcome
		completeReq.ProgressPercent = res.ProgressPercent
		completeReq.ThrottleState = res.ThrottleState
		completeReq.ExternalJobRef = res.ExternalJobRef
		completeReq.AckedSignalSeq = res.AckedSignalSeq
		completeReq.OrphanGuidance = res.OrphanGuidance
		completeReq.ErrorCode = res.ErrorCode
		completeReq.ErrorSummary = res.ErrorSummary

	case model.DDLRunnerJobKindFlashbackPlan:
		res := RunFlashbackPlan(runCtx, job, BinlogvizRunOptions{
			BinlogvizBinary:       r.cfg.BinlogvizBinary,
			MySQLBinary:           r.cfg.MySQLBinary,
			WorkDir:               r.cfg.WorkDir,
			AllowInsecureLocalDev: r.cfg.AllowInsecureLocalDev,
		})
		completeReq.Outcome = res.Outcome
		completeReq.FlashbackPlan = res.Plan
		completeReq.ErrorCode = res.ErrorCode
		completeReq.ErrorSummary = res.ErrorSummary

	case model.DDLRunnerJobKindFlashbackApply:
		res := RunFlashbackApply(runCtx, job, BinlogvizRunOptions{
			BinlogvizBinary:       r.cfg.BinlogvizBinary,
			MySQLBinary:           r.cfg.MySQLBinary,
			WorkDir:               r.cfg.WorkDir,
			AllowInsecureLocalDev: r.cfg.AllowInsecureLocalDev,
		})
		completeReq.Outcome = res.Outcome
		completeReq.RollbackTelemetry = res.Telemetry
		completeReq.ErrorCode = res.ErrorCode
		completeReq.ErrorSummary = res.ErrorSummary

	default:
		completeReq.Outcome = model.SQLExecStatusFailed
		completeReq.ErrorCode = "validation_failed"
		completeReq.ErrorSummary = fmt.Sprintf("unsupported runner job kind %q", job.JobKind)
	}

	// Stop the lease loop before calling Complete so we do not race renewal with completion.
	cancelRun()
	<-leaseDone

	// If lease was already lost on the server, skip Complete (fenced out) unless server still accepts unknown.
	if leaseState.Snapshot().LeaseLost {
		return nil
	}

	// Report completion with a short bounded context so graceful SIGTERM still
	// flushes the final terminal state cleanly to ControlHub.
	compCtx, cancelComp := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelComp()
	if _, err := r.client.Complete(compCtx, job.ExecutionID, completeReq); err != nil {
		if IsLeaseLost(err) {
			return nil
		}
		return fmt.Errorf("complete runner job %d (%s): %w", job.ExecutionID, job.JobKind, err)
	}
	return nil
}

func (r *Runner) leaseLoop(runCtx context.Context, cancelRun context.CancelFunc, job model.DDLRunnerClaimedJob, state *leaseCoordinator) {
	ticker := time.NewTicker(r.cfg.LeaseRenewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-runCtx.Done():
			return
		case <-ticker.C:
			req := state.BuildLeaseRequest(job.LeaseToken, job.AttemptEpoch)
			callCtx, cancelCall := context.WithTimeout(runCtx, 10*time.Second)
			resp, err := r.client.RenewLease(callCtx, job.ExecutionID, req)
			cancelCall()
			if err != nil {
				if IsLeaseLost(err) {
					state.MarkLeaseLost()
					cancelRun()
					return
				}
				// Transient network error: enforce local safety-margin fencing so
				// we NEVER keep executing past lease expiry (split-brain prevention).
				if !state.HasLeaseMargin(time.Now().UTC(), r.cfg.LeaseSafetyMargin) {
					state.MarkLeaseLost()
					cancelRun()
					return
				}
				continue
			}
			if !resp.Renewed {
				state.MarkLeaseLost()
				cancelRun()
				return
			}
			state.ApplyLeaseResponse(resp)
		}
	}
}

type leaseSnapshot struct {
	LeaseExpiresAt time.Time
	LeaseLost      bool
	SignalSeq      uint64
	ControlSignal  string
	ControlParams  *model.SQLExecControlParams
	FreezeActive   bool
}

func (s leaseSnapshot) HasValidLease(now time.Time) bool {
	return !s.LeaseLost && !s.LeaseExpiresAt.IsZero() && now.Before(s.LeaseExpiresAt)
}

type leaseCoordinator struct {
	mu              sync.Mutex
	leaseExpiresAt  time.Time
	leaseLost       bool
	signalSeq       uint64
	controlSignal   string
	controlParams   *model.SQLExecControlParams
	freezeActive    bool
	reportedStatus  string
	progressPercent *float64
	throttleState   *model.SQLExecThrottleState
	externalJobRef  string
	ackedSignalSeq  uint64
}

func newLeaseCoordinator(expiresAt time.Time, initialSeq uint64, initialSignal string) *leaseCoordinator {
	return &leaseCoordinator{
		leaseExpiresAt: expiresAt,
		signalSeq:      initialSeq,
		controlSignal:  initialSignal,
	}
}

func (c *leaseCoordinator) MarkLeaseLost() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leaseLost = true
}

func (c *leaseCoordinator) HasLeaseMargin(now time.Time, margin time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leaseLost || c.leaseExpiresAt.IsZero() {
		return false
	}
	return now.Add(margin).Before(c.leaseExpiresAt)
}

func (c *leaseCoordinator) ApplyLeaseResponse(resp model.DDLRunnerLeaseResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !resp.LeaseExpiresAt.IsZero() {
		c.leaseExpiresAt = resp.LeaseExpiresAt.UTC()
	}
	c.signalSeq = resp.SignalSeq
	c.controlSignal = resp.ControlSignal
	c.controlParams = resp.ControlParams
	c.freezeActive = resp.FreezeActive
}

func (c *leaseCoordinator) SetExternalJobRef(ref string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.externalJobRef = ref
}

func (c *leaseCoordinator) SetAckedSignalSeq(seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq > c.ackedSignalSeq {
		c.ackedSignalSeq = seq
	}
}

func (c *leaseCoordinator) SetReportedStatus(status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reportedStatus = status
}

func (c *leaseCoordinator) SetTelemetry(pct *float64, th *model.SQLExecThrottleState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pct != nil {
		v := *pct
		c.progressPercent = &v
	}
	if th != nil {
		cp := *th
		c.throttleState = &cp
	}
}

func (c *leaseCoordinator) BuildLeaseRequest(leaseToken string, attemptEpoch uint64) model.DDLRunnerLeaseRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	req := model.DDLRunnerLeaseRequest{
		LeaseToken:     leaseToken,
		AttemptEpoch:   attemptEpoch,
		Status:         c.reportedStatus,
		ExternalJobRef: c.externalJobRef,
		AckedSignalSeq: c.ackedSignalSeq,
	}
	if c.progressPercent != nil {
		v := *c.progressPercent
		req.ProgressPercent = &v
	}
	if c.throttleState != nil {
		cp := *c.throttleState
		req.ThrottleState = &cp
	}
	return req
}

func (c *leaseCoordinator) Snapshot() leaseSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return leaseSnapshot{
		LeaseExpiresAt: c.leaseExpiresAt,
		LeaseLost:      c.leaseLost,
		SignalSeq:      c.signalSeq,
		ControlSignal:  c.controlSignal,
		ControlParams:  c.controlParams,
		FreezeActive:   c.freezeActive,
	}
}

func probeBinaryVersion(binary, flag string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, flag)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return ""
	}
	line := strings.TrimSpace(out.String())
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	return sanitizeVersionToken(line)
}

func sanitizeVersionToken(raw string) string {
	clean := sanitizeRunnerError(raw)
	if len(clean) > 64 {
		clean = clean[:64]
	}
	return clean
}
