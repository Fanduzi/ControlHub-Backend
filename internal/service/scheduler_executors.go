package service

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/version"
)

// BuiltinSchedulerObserver is the observer identifier written into
// resource_health_observations by built-in active_health_probe jobs (ADR-4).
const BuiltinSchedulerObserver = "controlhub-builtin-scheduler"

// SchedulerProbeTarget pairs a CMDB resource with its safe profile map and
// optional admin-governed probe config for active_health_probe execution.
type SchedulerProbeTarget struct {
	Resource    model.Resource
	Profile     map[string]any
	ProbeConfig *model.ResourceProbeConfig
}

// SchedulerTLSTarget identifies one in-scope resource endpoint for handshake-only
// TLS certificate scanning (ADR-5).
type SchedulerTLSTarget struct {
	ResourceID uint64
	TargetHost string
	Port       int
	ServerName string
}

// SchedulerProbeStore is the consumer-owned persistence contract for built-in
// active health probes and TLS certificate scans.
type SchedulerProbeStore interface {
	ListActiveProbeTargets(ctx context.Context, includeDefaultTargets bool, maxTargets int) ([]SchedulerProbeTarget, error)
	ListTLSScanTargets(ctx context.Context, maxTargets int) ([]SchedulerTLSTarget, error)
	UpsertResourceTLSCertificate(ctx context.Context, cert model.ResourceTLSCertificate) error
	UpsertHealthObservationNoNotify(ctx context.Context, resourceID uint64, observation model.HealthObservation) error
	NotifyReadModelOnce(ctx context.Context)
}

// SchedulerScopeResolver derives the strict background AccessScope for a
// claimed scheduled job from its immutable scope bindings.
type SchedulerScopeResolver interface {
	ResolveJobExecutionScope(ctx context.Context, job model.ScheduledJob) (model.AccessScope, error)
}

// SchedulerRunbookDryRunner provides strictly read-only runbook inspection and
// preflight dry-run validation without ever dispatching side effects (W1-P0-7).
type SchedulerRunbookDryRunner interface {
	GetDetail(ctx context.Context, id uint64) (model.RunbookDetail, error)
	DryRun(ctx context.Context, runbookID uint64, req model.RunbookDryRunRequest) (model.RunbookDryRunResponse, error)
}

// SchedulerDBDiagnosticsSweeper runs bounded read-only database diagnostics
// sweeps inside the scheduled job's immutable AccessScope, resuming from the
// job's durable cursor in ops_scheduled_job_runs.summary_json.
type SchedulerDBDiagnosticsSweeper interface {
	RunSweepForJob(ctx context.Context, jobID uint64, lastRunSummaryJSON json.RawMessage, cfg model.DBDiagnosticsSweepJobConfig) (DBDiagSweepSummary, error)
}

// SchedulerDBHealthDigestRunner aggregates persisted database fleet health,
// slow queries, open DB incidents, and pending approvals inside the scheduled
// job's immutable AccessScope and produces a db.health_digest outbox event to
// commit atomically with the fenced job completion.
type SchedulerDBHealthDigestRunner interface {
	RunDigestForJob(ctx context.Context, job model.ScheduledJob, cfg model.DBHealthDigestJobConfig) (DBHealthDigestRunSummary, *ScheduledJobOutboxEvent, error)
}

// SchedulerExecutionResult captures the sanitized outcome of one scheduled run.
type SchedulerExecutionResult struct {
	Succeeded    bool
	SummaryJSON  string
	ErrorCode    string
	ErrorSummary string
	OutboxEvent  *ScheduledJobOutboxEvent
}

const maxReplicaSchedulerConcurrency = 8

// SchedulerExecutors dispatches the five closed built-in scheduled job kinds
// (active_health_probe, tls_cert_scan, expiry_radar_sweep, runbook_dry_run,
// db_diagnostics_sweep).
// It enforces one shared per-replica worker semaphore and one shared per-host
// concurrency limiter across all active_health_probe and tls_cert_scan runs (ADR-3).
type SchedulerExecutors struct {
	probeStore        SchedulerProbeStore
	scopeResolver     SchedulerScopeResolver
	expirySvc         *ExpiryRadarService
	runbookSvc        SchedulerRunbookDryRunner
	dbDiagnosticsSvc  SchedulerDBDiagnosticsSweeper
	dbHealthDigestSvc SchedulerDBHealthDigestRunner
	ssrfPolicy        netprobe.SSRFPolicy
	concurrency       int
	workerSem         chan struct{}
	hostLimiter       *netprobe.HostLimiter
	tlsRootCAs        *x509.CertPool
	clock             Clock
	onProbeResult     func(protocol, result string)
	onTLSScan         func(result string)
}

// SchedulerExecutorsOptions configures SchedulerExecutors.
type SchedulerExecutorsOptions struct {
	ProbeStore        SchedulerProbeStore
	ScopeResolver     SchedulerScopeResolver
	ExpiryService     *ExpiryRadarService
	RunbookSvc        SchedulerRunbookDryRunner
	DBDiagnosticsSvc  SchedulerDBDiagnosticsSweeper
	DBHealthDigestSvc SchedulerDBHealthDigestRunner
	SSRFPolicy        netprobe.SSRFPolicy
	Concurrency       int
	TLSRootCAs        *x509.CertPool
	Clock             Clock
	OnProbeResult     func(protocol, result string)
	OnTLSScan         func(result string)
}

// NewSchedulerExecutors constructs a SchedulerExecutors dispatcher.
func NewSchedulerExecutors(opts SchedulerExecutorsOptions) *SchedulerExecutors {
	conc := opts.Concurrency
	if conc <= 0 {
		conc = maxReplicaSchedulerConcurrency
	}
	if conc > maxReplicaSchedulerConcurrency {
		conc = maxReplicaSchedulerConcurrency
	}
	clk := opts.Clock
	if clk == nil {
		clk = realSystemClock{}
	}
	return &SchedulerExecutors{
		probeStore:        opts.ProbeStore,
		scopeResolver:     opts.ScopeResolver,
		expirySvc:         opts.ExpiryService,
		runbookSvc:        opts.RunbookSvc,
		dbDiagnosticsSvc:  opts.DBDiagnosticsSvc,
		dbHealthDigestSvc: opts.DBHealthDigestSvc,
		ssrfPolicy:        opts.SSRFPolicy,
		concurrency:       conc,
		workerSem:         make(chan struct{}, conc),
		hostLimiter:       netprobe.NewHostLimiter(),
		tlsRootCAs:        opts.TLSRootCAs,
		clock:             clk,
		onProbeResult:     opts.OnProbeResult,
		onTLSScan:         opts.OnTLSScan,
	}
}

func (e *SchedulerExecutors) acquireWorkerSlot(ctx context.Context) (func(), bool) {
	if e.workerSem == nil {
		return func() {}, true
	}
	select {
	case e.workerSem <- struct{}{}:
		return func() { <-e.workerSem }, true
	case <-ctx.Done():
		return func() {}, false
	}
}

// Execute runs one claimed scheduled job inside its immutable AccessScope.
func (e *SchedulerExecutors) Execute(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	execScope := model.UnrestrictedAccessScope()
	if !job.IsGlobal {
		if e.scopeResolver == nil {
			return failExec("scheduler_scope_error", "scheduler scope resolver is unavailable")
		}
		resolved, err := e.scopeResolver.ResolveJobExecutionScope(ctx, job)
		if err != nil {
			return failExec("scheduler_scope_error", "failed to resolve job execution scope")
		}
		execScope = resolved
	}
	execCtx := model.WithAccessScope(ctx, execScope)

	switch job.JobKind {
	case model.ScheduledJobKindActiveHealthProbe:
		return e.runActiveHealthProbe(execCtx, job)
	case model.ScheduledJobKindTLSCertScan:
		return e.runTLSCertScan(execCtx, job)
	case model.ScheduledJobKindExpiryRadarSweep:
		return e.runExpiryRadarSweep(ctx, job)
	case model.ScheduledJobKindRunbookDryRun:
		return e.runRunbookDryRun(execCtx, job)
	case model.ScheduledJobKindDBDiagnosticsSweep:
		return e.runDBDiagnosticsSweep(execCtx, job)
	case model.ScheduledJobKindDBHealthDigest:
		return e.runDBHealthDigest(execCtx, job)
	default:
		return failExec("unsupported_job_kind", "unsupported scheduled job kind")
	}
}

type activeHealthProbeSummary struct {
	Discovered int `json:"discovered"`
	Probed     int `json:"probed"`
	Healthy    int `json:"healthy"`
	Warning    int `json:"warning"`
	Critical   int `json:"critical"`
	Skipped    int `json:"skipped"`
	Errors     int `json:"errors"`
}

func (e *SchedulerExecutors) runActiveHealthProbe(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if e.probeStore == nil {
		return failExec("scheduler_unconfigured", "probe store is unavailable")
	}
	var cfg model.ActiveHealthProbeJobConfig
	if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
		return failExec("invalid_job_config", "invalid active_health_probe configJson")
	}
	if cfg.TimeoutSeconds <= 0 || cfg.TimeoutSeconds > model.MaxScheduledJobTimeoutSeconds {
		cfg.TimeoutSeconds = model.DefaultScheduledJobTimeoutSeconds
	}
	if cfg.MaxTargets <= 0 || cfg.MaxTargets > model.MaxScheduledJobTargetsPerRun {
		cfg.MaxTargets = model.MaxScheduledJobTargetsPerRun
	}

	targets, err := e.probeStore.ListActiveProbeTargets(ctx, cfg.IncludeDefaultTargets, cfg.MaxTargets)
	if err != nil {
		return failExec("probe_discovery_failed", "failed to load active probe targets")
	}

	summary := activeHealthProbeSummary{Discovered: len(targets)}
	if len(targets) == 0 {
		return succeedExec(summary)
	}

	exec := &netprobe.Executor{
		Policy:    e.ssrfPolicy,
		Timeout:   time.Duration(cfg.TimeoutSeconds) * time.Second,
		Now:       func() time.Time { return e.clock.Now().UTC() },
		RootCAs:   e.tlsRootCAs,
		Limiter:   e.hostLimiter,
		UserAgent: version.UserAgent("ControlHub-Builtin-Scheduler"),
	}

	workers := e.concurrency
	if workers > len(targets) {
		workers = len(targets)
	}

	var (
		mu            sync.Mutex
		wg            sync.WaitGroup
		persistErrors int
		jobs          = make(chan SchedulerProbeTarget)
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				releaseSlot, acquired := e.acquireWorkerSlot(ctx)
				if !acquired {
					return
				}
				resolved, _, ok := netprobe.ResolveTarget(item.Resource, item.Profile, item.ProbeConfig)
				if !ok {
					releaseSlot()
					mu.Lock()
					summary.Skipped++
					mu.Unlock()
					if e.onProbeResult != nil {
						skipProto := "tcp"
						if item.ProbeConfig != nil && item.ProbeConfig.Protocol != "" {
							skipProto = string(item.ProbeConfig.Protocol)
						} else if item.Resource.ResourceType == model.ResourceTypeDomainName {
							skipProto = string(model.ProbeProtocolDNS)
						}
						e.onProbeResult(skipProto, "skipped")
					}
					continue
				}
				status, _, _ := exec.Execute(ctx, resolved)
				obs := model.HealthObservation{
					Status:     status,
					ObservedAt: e.clock.Now().UTC().Truncate(time.Microsecond),
					Observer:   BuiltinSchedulerObserver,
				}
				persistErr := e.probeStore.UpsertHealthObservationNoNotify(ctx, item.Resource.ID, obs)
				releaseSlot()

				mu.Lock()
				if persistErr != nil {
					persistErrors++
					summary.Errors++
				} else {
					summary.Probed++
					switch status {
					case model.HealthStatusHealthy:
						summary.Healthy++
					case model.HealthStatusWarning:
						summary.Warning++
					default:
						summary.Critical++
					}
				}
				mu.Unlock()

				if e.onProbeResult != nil {
					probeResult := "unhealthy"
					switch status {
					case model.HealthStatusHealthy:
						probeResult = "healthy"
					case model.HealthStatusWarning:
						probeResult = "degraded"
					}
					e.onProbeResult(string(resolved.Protocol), probeResult)
				}
			}
		}()
	}

dispatchLoop:
	for _, t := range targets {
		select {
		case jobs <- t:
		case <-ctx.Done():
			break dispatchLoop
		}
	}
	close(jobs)
	wg.Wait()

	// Single post-batch RCU read-model refresh prevents N-fold rebuild storms (ADR-3).
	if summary.Probed > 0 {
		e.probeStore.NotifyReadModelOnce(ctx)
	}

	if ctx.Err() != nil {
		return failExecWithSummary("scheduler_execution_timeout", "active_health_probe run exceeded timeout", summary)
	}
	if persistErrors > 0 {
		return failExecWithSummary("probe_persistence_failed", "one or more active health probe observations failed to persist", summary)
	}
	return succeedExec(summary)
}

type tlsCertScanSummary struct {
	Discovered   int `json:"discovered"`
	Scanned      int `json:"scanned"`
	Verified     int `json:"verified"`
	Unverified   int `json:"unverified"`
	Expired      int `json:"expired"`
	ExpiringSoon int `json:"expiringSoon"`
	Errors       int `json:"errors"`
}

func (e *SchedulerExecutors) runTLSCertScan(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if e.probeStore == nil {
		return failExec("scheduler_unconfigured", "probe store is unavailable")
	}
	var cfg model.TLSCertScanJobConfig
	if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
		return failExec("invalid_job_config", "invalid tls_cert_scan configJson")
	}
	if cfg.TimeoutSeconds <= 0 || cfg.TimeoutSeconds > model.MaxScheduledJobTimeoutSeconds {
		cfg.TimeoutSeconds = model.DefaultScheduledJobTimeoutSeconds
	}
	if cfg.MaxTargets <= 0 || cfg.MaxTargets > model.MaxScheduledJobTargetsPerRun {
		cfg.MaxTargets = model.MaxScheduledJobTargetsPerRun
	}

	targets, err := e.probeStore.ListTLSScanTargets(ctx, cfg.MaxTargets)
	if err != nil {
		return failExec("tls_discovery_failed", "failed to load TLS scan targets")
	}

	summary := tlsCertScanSummary{Discovered: len(targets)}
	if len(targets) == 0 {
		return succeedExec(summary)
	}

	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	workers := e.concurrency
	if workers > len(targets) {
		workers = len(targets)
	}

	var (
		mu            sync.Mutex
		wg            sync.WaitGroup
		persistErrors int
		jobs          = make(chan SchedulerTLSTarget)
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				releaseSlot, acquired := e.acquireWorkerSlot(ctx)
				if !acquired {
					return
				}
				inspectRes := netprobe.InspectTLS(ctx, netprobe.TLSInspectOptions{
					Host:       item.TargetHost,
					Port:       item.Port,
					ServerName: item.ServerName,
					Policy:     e.ssrfPolicy,
					Timeout:    timeout,
					RootCAs:    e.tlsRootCAs,
					Now:        func() time.Time { return e.clock.Now().UTC() },
					Limiter:    e.hostLimiter,
				})
				var lastErrPtr *string
				if inspectRes.LastError != "" {
					s := inspectRes.LastError
					lastErrPtr = &s
				}
				cert := model.ResourceTLSCertificate{
					ResourceID:        item.ResourceID,
					TargetHost:        inspectRes.TargetHost,
					Port:              inspectRes.Port,
					ServerName:        inspectRes.ServerName,
					SubjectCN:         inspectRes.SubjectCN,
					IssuerCN:          inspectRes.IssuerCN,
					SerialHex:         inspectRes.SerialHex,
					FingerprintSHA256: inspectRes.FingerprintSHA256,
					TLSVersion:        inspectRes.TLSVersion,
					NotBefore:         inspectRes.NotBefore,
					NotAfter:          inspectRes.NotAfter,
					ChainVerified:     inspectRes.ChainVerified,
					ScanStatus:        inspectRes.ScanStatus,
					LastError:         lastErrPtr,
					ScannedAt:         inspectRes.ScannedAt,
				}
				persistErr := e.probeStore.UpsertResourceTLSCertificate(ctx, cert)
				releaseSlot()

				metricResult := "error"
				mu.Lock()
				if persistErr != nil {
					persistErrors++
					summary.Errors++
				} else if inspectRes.ScanStatus != "ok" {
					summary.Errors++
				} else {
					summary.Scanned++
					if inspectRes.ChainVerified {
						summary.Verified++
						metricResult = "verified"
					} else {
						summary.Unverified++
						metricResult = "unverified"
					}
					if inspectRes.NotAfter != nil {
						days := model.ExpiryDaysRemaining(*inspectRes.NotAfter, inspectRes.ScannedAt)
						if days < 0 || !inspectRes.NotAfter.After(inspectRes.ScannedAt) {
							summary.Expired++
							metricResult = "expired"
						} else if days <= 14 {
							summary.ExpiringSoon++
						}
					}
				}
				mu.Unlock()

				if e.onTLSScan != nil {
					e.onTLSScan(metricResult)
				}
			}
		}()
	}

dispatchLoop:
	for _, t := range targets {
		select {
		case jobs <- t:
		case <-ctx.Done():
			break dispatchLoop
		}
	}
	close(jobs)
	wg.Wait()

	if ctx.Err() != nil {
		return failExecWithSummary("scheduler_execution_timeout", "tls_cert_scan run exceeded timeout", summary)
	}
	if persistErrors > 0 {
		return failExecWithSummary("tls_persistence_failed", "one or more TLS certificate scan snapshots failed to persist", summary)
	}
	return succeedExec(summary)
}

func (e *SchedulerExecutors) runExpiryRadarSweep(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if !job.IsGlobal {
		return failExec("scheduler_scope_error", "expiry_radar_sweep must be global")
	}
	if e.expirySvc == nil {
		return failExec("scheduler_unconfigured", "expiry radar service is unavailable")
	}
	var cfg model.ExpiryRadarSweepJobConfig
	if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
		return failExec("invalid_job_config", "invalid expiry_radar_sweep configJson")
	}
	summary, err := e.expirySvc.RunSweep(ctx, cfg)
	if err != nil {
		return failExecWithSummary("expiry_sweep_failed", sanitizeSchedulerError(err.Error()), summary)
	}
	return succeedExec(summary)
}

type runbookDryRunSummary struct {
	RunbookID         uint64 `json:"runbookId"`
	RunbookVersion    uint32 `json:"runbookVersion"`
	ActionKind        string `json:"actionKind"`
	RequiresApproval  bool   `json:"requiresApproval"`
	ActiveFreezeCount int    `json:"activeFreezeCount"`
	BlastRadiusCount  int    `json:"blastRadiusCount"`
	Valid             bool   `json:"valid"`
}

func (e *SchedulerExecutors) runRunbookDryRun(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if e.runbookSvc == nil {
		return failExec("scheduler_unconfigured", "runbook service is unavailable")
	}
	var cfg model.RunbookDryRunJobConfig
	if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
		return failExec("invalid_job_config", "invalid runbook_dry_run configJson")
	}
	detail, err := e.runbookSvc.GetDetail(ctx, cfg.RunbookID)
	if err != nil {
		return failExec("runbook_not_found", "pinned runbook is missing or out of job scope")
	}
	if detail.Runbook.Status != model.RunbookStatusPublished || detail.Runbook.PublishedVersion == nil {
		return failExecWithSummary("runbook_not_published", "runbook_dry_run requires a published runbook", runbookDryRunSummary{
			RunbookID: cfg.RunbookID,
			Valid:     false,
		})
	}
	pubVer := *detail.Runbook.PublishedVersion
	if cfg.Version != nil && *cfg.Version != pubVer {
		return failExecWithSummary("runbook_not_published", "scheduled runbook version does not match published version", runbookDryRunSummary{
			RunbookID:      cfg.RunbookID,
			RunbookVersion: *cfg.Version,
			Valid:          false,
		})
	}
	req := model.RunbookDryRunRequest{
		Version:            &pubVer,
		ResourceID:         cfg.ResourceID,
		ScopeEnvironmentID: job.ScopeEnvironmentID,
		ScopeOwnerID:       job.ScopeOwnerID,
		OwningTeamID:       job.OwningTeamID,
		Params:             cfg.Params,
	}
	resp, err := e.runbookSvc.DryRun(ctx, cfg.RunbookID, req)
	if err != nil {
		return failExecWithSummary("runbook_dry_run_failed", sanitizeSchedulerError(err.Error()), runbookDryRunSummary{
			RunbookID:      cfg.RunbookID,
			RunbookVersion: pubVer,
			Valid:          false,
		})
	}
	blastCount := 0
	if resp.BlastRadius != nil {
		blastCount = resp.BlastRadius.HardImpactCount + resp.BlastRadius.DegradedImpactCount + resp.BlastRadius.RiskImpactCount
	}
	return succeedExec(runbookDryRunSummary{
		RunbookID:         resp.RunbookID,
		RunbookVersion:    resp.RunbookVersion,
		ActionKind:        resp.ActionKind,
		RequiresApproval:  resp.RequiresApproval,
		ActiveFreezeCount: len(resp.ActiveBlockingFreezes) + resp.HiddenBlockingFreezeCount,
		BlastRadiusCount:  blastCount,
		Valid:             true,
	})
}

func (e *SchedulerExecutors) runDBDiagnosticsSweep(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if e.dbDiagnosticsSvc == nil {
		return failExec("scheduler_unconfigured", "database diagnostics service is unavailable")
	}
	var cfg model.DBDiagnosticsSweepJobConfig
	if len(job.ConfigJSON) > 0 {
		if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
			return failExec("invalid_job_config", "invalid db_diagnostics_sweep configJson")
		}
	}
	summary, err := e.dbDiagnosticsSvc.RunSweepForJob(ctx, job.ID, job.LastRunSummaryJSON, cfg)
	if err != nil {
		return failExecWithSummary("db_diagnostics_sweep_failed", sanitizeSchedulerError(err.Error()), summary)
	}
	return succeedExec(summary)
}

func (e *SchedulerExecutors) runDBHealthDigest(ctx context.Context, job model.ScheduledJob) SchedulerExecutionResult {
	if e.dbHealthDigestSvc == nil {
		return failExec("scheduler_unconfigured", "database health digest service is unavailable")
	}
	var cfg model.DBHealthDigestJobConfig
	if len(job.ConfigJSON) > 0 {
		if err := json.Unmarshal(job.ConfigJSON, &cfg); err != nil {
			return failExec("invalid_job_config", "invalid db_health_digest configJson")
		}
	}
	summary, outboxEv, err := e.dbHealthDigestSvc.RunDigestForJob(ctx, job, cfg)
	if err != nil {
		return failExecWithSummary("db_health_digest_failed", sanitizeSchedulerError(err.Error()), summary)
	}
	res := succeedExec(summary)
	res.OutboxEvent = outboxEv
	return res
}

func succeedExec(summary any) SchedulerExecutionResult {
	raw, err := json.Marshal(summary)
	if err != nil {
		raw = []byte("{}")
	}
	return SchedulerExecutionResult{
		Succeeded:   true,
		SummaryJSON: string(raw),
	}
}

func failExec(code, msg string) SchedulerExecutionResult {
	return SchedulerExecutionResult{
		Succeeded:    false,
		ErrorCode:    code,
		ErrorSummary: sanitizeSchedulerError(msg),
	}
}

func failExecWithSummary(code, msg string, summary any) SchedulerExecutionResult {
	raw, err := json.Marshal(summary)
	if err != nil {
		raw = []byte("{}")
	}
	return SchedulerExecutionResult{
		Succeeded:    false,
		SummaryJSON:  string(raw),
		ErrorCode:    code,
		ErrorSummary: sanitizeSchedulerError(msg),
	}
}

func sanitizeSchedulerError(raw string) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if count >= 480 {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}
