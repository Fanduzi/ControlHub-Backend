package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	dbDiagProdTimeout    = 5 * time.Second
	dbDiagNonProdTimeout = 10 * time.Second
	dbDiagMaxPerTarget   = 2
	dbDiagMaxGlobal      = 16
)

// DBDiagnosticsService orchestrates isolated Vault-sealed diagnostic
// credentials, CMDB host/port-pinned targets, live MySQL/Percona/MariaDB,
// PostgreSQL, and TiDB diagnostics overviews, optional BinlogServer & TiCDC
// read-only integrations, generation-isolated snapshot history, HA sweeps, and
// controlled two-phase session remediation.
//
// By construction, it NEVER depends on QueryCredentialSecretRepository or
// CompositeCredentialResolver.
type DBDiagnosticsService struct {
	repo                   DBDiagnosticsRepository
	remRepo                DBRemediationRepository
	sweepRepo              DBDiagSweepRepository
	slowQueryRepo          DBSlowQueryRepository
	workloadRepo           DBTableWorkloadRepository
	healthProfileRepo      DBHealthProfileRepository
	lifecycleRepo          DBTableLifecycleRepository
	blastRadius            DBTableLifecycleBlastRadiusAnalyzer
	draftStore             ManagedSQLDraftStore
	auditRules             SQLAuditRulePolicyResolver
	stepUp                 DBDiagStepUpVerifier
	metrics                DBDiagMetricsObserver
	keyring                *credvault.Keyring
	collector              DBDiagCollector
	workloadCollector      DBTableWorkloadCollector
	healthProfileCollector DBHealthProfileCollector
	pgAdvisorCollector     DBPGMaintenanceAdvisorCollector
	forensicsTrigger       func(ForensicsCaptureJob)
	cfg                    config.DBDiagnosticsConfig
	clock                  Clock

	mu                  sync.Mutex
	targetInFlight      map[uint64]int
	totalInFlight       int
	lastWorkloadRefresh map[uint64]time.Time
	lastHealthRefresh   map[uint64]time.Time
}

// NewDBDiagnosticsService constructs a DBDiagnosticsService.
func NewDBDiagnosticsService(
	repo DBDiagnosticsRepository,
	keyring *credvault.Keyring,
	collector DBDiagCollector,
	cfg config.DBDiagnosticsConfig,
	clock Clock,
) *DBDiagnosticsService {
	if collector == nil {
		collector = dbdiag.NewMultiEngineCollector()
	}
	if clock == nil {
		clock = realSystemClock{}
	}
	svc := &DBDiagnosticsService{
		repo:                repo,
		keyring:             keyring,
		collector:           collector,
		cfg:                 cfg,
		clock:               clock,
		targetInFlight:      make(map[uint64]int),
		lastWorkloadRefresh: make(map[uint64]time.Time),
		lastHealthRefresh:   make(map[uint64]time.Time),
	}
	if rr, ok := repo.(DBRemediationRepository); ok {
		svc.remRepo = rr
	}
	if sr, ok := repo.(DBDiagSweepRepository); ok {
		svc.sweepRepo = sr
	}
	if sqr, ok := repo.(DBSlowQueryRepository); ok {
		svc.slowQueryRepo = sqr
	}
	if wr, ok := repo.(DBTableWorkloadRepository); ok {
		svc.workloadRepo = wr
	}
	if hpr, ok := repo.(DBHealthProfileRepository); ok {
		svc.healthProfileRepo = hpr
	}
	if lcr, ok := repo.(DBTableLifecycleRepository); ok {
		svc.lifecycleRepo = lcr
	}
	return svc
}

// WithForensicsTrigger attaches a non-blocking auto-forensics trigger invoked
// after UpsertDBDiagAutoIncident creates a new database incident (reusing the
// already-collected OverviewResult without double-probing the target DB).
func (s *DBDiagnosticsService) WithForensicsTrigger(fn func(ForensicsCaptureJob)) *DBDiagnosticsService {
	if s != nil {
		s.forensicsTrigger = fn
	}
	return s
}

// WithStepUpVerifier attaches the single-use step-up TOTP verifier used by
// governed database session remediation.
func (s *DBDiagnosticsService) WithStepUpVerifier(v DBDiagStepUpVerifier) *DBDiagnosticsService {
	if s != nil {
		s.stepUp = v
	}
	return s
}

// WithRemediationRepo attaches the durable Phase 1/Phase 3 remediation ledger repository.
func (s *DBDiagnosticsService) WithRemediationRepo(r DBRemediationRepository) *DBDiagnosticsService {
	if s != nil {
		s.remRepo = r
	}
	return s
}

// WithSweepRepo attaches the HA scheduled sweep, retention prune, and
// deduplicated auto-incident repository.
func (s *DBDiagnosticsService) WithSweepRepo(r DBDiagSweepRepository) *DBDiagnosticsService {
	if s != nil {
		s.sweepRepo = r
	}
	return s
}

// WithMetricsObserver attaches the bounded Prometheus metrics observer.
func (s *DBDiagnosticsService) WithMetricsObserver(m DBDiagMetricsObserver) *DBDiagnosticsService {
	if s != nil {
		s.metrics = m
	}
	return s
}

// WithPGMaintenanceAdvisorCollector attaches an explicit PostgreSQL maintenance
// advisor collector hook (primarily for unit tests; production uses
// dbdiag.MultiEngineCollector directly via s.collector).
func (s *DBDiagnosticsService) WithPGMaintenanceAdvisorCollector(c DBPGMaintenanceAdvisorCollector) *DBDiagnosticsService {
	if s != nil {
		s.pgAdvisorCollector = c
	}
	return s
}

func isGlobalAdminUser(actor AuthenticatedUser) bool {
	return isAdmin(actor) &&
		actor.ID > 0 &&
		actor.AccessMode != model.AccessModeScoped &&
		actor.AccessScope.Unrestricted &&
		!actor.AccessScope.IsRestricted()
}

func canViewWholeInstanceSessionDetail(actor AuthenticatedUser) bool {
	if actor.ID == 0 {
		return false
	}
	if actor.Role == "admin" {
		return true
	}
	return actor.AccessMode != model.AccessModeScoped && actor.AccessScope.Unrestricted && !actor.AccessScope.IsRestricted()
}

func (s *DBDiagnosticsService) dsnPolicy(timeout time.Duration) dbdiag.DSNPolicy {
	return dbdiag.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		MaxTimeout:      timeout,
	}
}

func (s *DBDiagnosticsService) probeTimeout() time.Duration {
	if s.cfg.IsProduction {
		return dbDiagProdTimeout
	}
	return dbDiagNonProdTimeout
}

func (s *DBDiagnosticsService) acquireTargetSlot(resourceID uint64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalInFlight >= dbDiagMaxGlobal || s.targetInFlight[resourceID] >= dbDiagMaxPerTarget {
		return nil, ErrQueryRateLimited
	}
	s.totalInFlight++
	s.targetInFlight[resourceID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.totalInFlight--
			if s.targetInFlight[resourceID] <= 1 {
				delete(s.targetInFlight, resourceID)
			} else {
				s.targetInFlight[resourceID]--
			}
			s.mu.Unlock()
		})
	}, nil
}

// ListCredentials returns all non-secret diagnostic credential metadata rows
// for a global administrator.
func (s *DBDiagnosticsService) ListCredentials(ctx context.Context, actor AuthenticatedUser) (model.DBDiagCredentialListResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagCredentialListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListCredentials(ctx)
	if err != nil {
		return model.DBDiagCredentialListResponse{}, err
	}
	if items == nil {
		items = []model.DBDiagCredential{}
	}
	return model.DBDiagCredentialListResponse{Items: items}, nil
}

// CreateCredential validates the DSN against SSRF/TLS/driver safety rules,
// seals it with AAD db-diag-cred:<kind>:<secret_ref>, and persists with audit.
func (s *DBDiagnosticsService) CreateCredential(ctx context.Context, actor AuthenticatedUser, req model.DBDiagCredentialCreateRequest) (model.DBDiagCredential, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagCredential{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.DBDiagCredential{}, errors.New("credential vault keyring is not configured")
	}
	name, err := model.ValidateDBDiagCredentialName(req.Name)
	if err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	engine, err := model.ValidateDBDiagEngine(req.Engine)
	if err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	kind, err := model.ValidateDBDiagCredentialKind(req.CredentialKind)
	if err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := dbdiag.ValidateDiagnosticDSN(engine, req.DSN, s.dsnPolicy(dbDiagProdTimeout), nil); err != nil {
		return model.DBDiagCredential{}, mapDSNValidationError(err)
	}

	secretRef, err := generateSecretRef32Hex()
	if err != nil {
		return model.DBDiagCredential{}, errors.New("failed to generate credential secret ref")
	}
	ciphertext, keyID, err := s.keyring.EncryptContext(ctx, DBDiagCredentialAAD(kind, secretRef), req.DSN)
	if err != nil {
		return model.DBDiagCredential{}, errors.New("failed to seal diagnostic credential")
	}

	rec := model.DBDiagCredentialRecord{
		DBDiagCredential: model.DBDiagCredential{
			Name:            name,
			Engine:          engine,
			CredentialKind:  kind,
			KeyID:           keyID,
			CreatedByUserID: actor.ID,
		},
		SecretRef:     secretRef,
		DSNCiphertext: ciphertext,
	}
	return s.repo.CreateCredentialWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC())
}

// UpdateCredential updates the display name and/or rotates the Vault-sealed DSN.
func (s *DBDiagnosticsService) UpdateCredential(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DBDiagCredentialUpdateRequest) (model.DBDiagCredential, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagCredential{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBDiagCredential{}, fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.DSN == nil {
		return model.DBDiagCredential{}, fmt.Errorf("%w: at least one of name or dsn is required", ErrValidationFailed)
	}
	cur, err := s.repo.GetCredentialByID(ctx, id)
	if err != nil {
		return model.DBDiagCredential{}, err
	}
	if req.ExpectedVersion != nil && cur.Version != *req.ExpectedVersion {
		return model.DBDiagCredential{}, ErrDBDiagCredentialConflict
	}

	nextName := cur.Name
	if req.Name != nil {
		validated, vErr := model.ValidateDBDiagCredentialName(*req.Name)
		if vErr != nil {
			return model.DBDiagCredential{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		nextName = validated
	}

	var newCT, newKeyID *string
	if req.DSN != nil {
		if s.keyring == nil {
			return model.DBDiagCredential{}, errors.New("credential vault keyring is not configured")
		}
		if err := dbdiag.ValidateDiagnosticDSN(cur.Engine, *req.DSN, s.dsnPolicy(dbDiagProdTimeout), nil); err != nil {
			return model.DBDiagCredential{}, mapDSNValidationError(err)
		}
		ct, kID, eErr := s.keyring.EncryptContext(ctx, DBDiagCredentialAAD(cur.CredentialKind, cur.SecretRef), *req.DSN)
		if eErr != nil {
			return model.DBDiagCredential{}, errors.New("failed to seal rotated diagnostic credential")
		}
		newCT = &ct
		newKeyID = &kID
	}

	return s.repo.UpdateCredentialWithAudit(ctx, actor.ID, id, nextName, newCT, newKeyID, cur.Version, req.ExpectedVersion, s.clock.Now().UTC())
}

// DeleteCredential removes an unreferenced diagnostic credential with audit.
func (s *DBDiagnosticsService) DeleteCredential(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if !isGlobalAdminUser(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteCredentialWithAudit(ctx, actor.ID, id)
}

// TestCredential decrypts the sealed DSN, runs a bounded read-only flavor +
// least-privilege grant + per-panel capability probe strictly outside DB
// transactions, persists probe metadata with audit, and rejects overprivileged
// credentials in production.
func (s *DBDiagnosticsService) TestCredential(ctx context.Context, actor AuthenticatedUser, id uint64) (model.DBDiagCredentialTestResult, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBDiagCredentialTestResult{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DBDiagCredentialTestResult{}, fmt.Errorf("%w: credential id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.DBDiagCredentialTestResult{}, errors.New("credential vault keyring is not configured")
	}
	cred, err := s.repo.GetCredentialByID(ctx, id)
	if err != nil {
		return model.DBDiagCredentialTestResult{}, err
	}

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(cred.CredentialKind, cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.DBDiagCredentialTestResult{}, errors.New("failed to decrypt diagnostic credential")
	}

	timeout := s.probeTimeout()
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	now := s.clock.Now().UTC()
	probeRes, probeErr := s.collector.ProbeCredential(probeCtx, cred.Engine, dsn, cred.CredentialKind, s.dsnPolicy(dbDiagProdTimeout))
	if probeErr != nil {
		if errors.Is(probeErr, dbdiag.ErrCredentialOverprivileged) {
			capsCopy := probeRes.Capabilities
			if recErr := s.repo.RecordCredentialTestWithAudit(ctx, actor.ID, cred.ID, cred.Version, probeRes.Server.Flavor, probeRes.Server.Version, &capsCopy, true, true, now); recErr != nil {
				return model.DBDiagCredentialTestResult{}, recErr
			}
			return model.DBDiagCredentialTestResult{}, ErrDBDiagCredentialOverprivileged
		}
		if errors.Is(probeErr, dbdiag.ErrUnsupportedEngine) {
			return model.DBDiagCredentialTestResult{}, ErrDBDiagTargetUnsupported
		}
		if errors.Is(probeErr, dbdiag.ErrDSNInvalid) || errors.Is(probeErr, dbdiag.ErrDSNTargetBlocked) || errors.Is(probeErr, dbdiag.ErrDSNTLSRequired) {
			return model.DBDiagCredentialTestResult{}, mapDSNValidationError(probeErr)
		}
		if recErr := s.repo.RecordCredentialTestWithAudit(ctx, actor.ID, cred.ID, cred.Version, model.DBDiagFlavorUnknown, "", nil, false, false, now); recErr != nil {
			return model.DBDiagCredentialTestResult{}, recErr
		}
		return model.DBDiagCredentialTestResult{}, ErrDBDiagUnreachable
	}

	capsCopy := probeRes.Capabilities
	if err := s.repo.RecordCredentialTestWithAudit(ctx, actor.ID, cred.ID, cred.Version, probeRes.Server.Flavor, probeRes.Server.Version, &capsCopy, true, probeRes.Overprivileged, now); err != nil {
		return model.DBDiagCredentialTestResult{}, err
	}

	warnings := probeRes.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	return model.DBDiagCredentialTestResult{
		CredentialID:   cred.ID,
		Reachable:      true,
		Flavor:         probeRes.Server.Flavor,
		Version:        probeRes.Server.Version,
		GaleraActive:   probeRes.Server.GaleraActive,
		Capabilities:   probeRes.Capabilities,
		Overprivileged: probeRes.Overprivileged,
		Warnings:       warnings,
		TestedAt:       now,
	}, nil
}

// GetOverview collects a live read-only diagnostics overview for resourceID,
// enforcing live AccessScope (404 out-of-scope), live endpoint drift refusal,
// fail-closed production MFA, bounded concurrency, snapshot persistence, and
// whole-instance session detail redaction for scoped non-admin operators.
func (s *DBDiagnosticsService) GetOverview(ctx context.Context, actor AuthenticatedUser, resourceID uint64) (model.DBDiagOverviewResponse, error) {
	if resourceID == 0 {
		return model.DBDiagOverviewResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.DBDiagOverviewResponse{}, errors.New("credential vault keyring is not configured")
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBDiagOverviewResponse{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBDiagOverviewResponse{}, ErrDBDiagTargetNotFound
	}

	// Live target binding re-verification on every overview call.
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		return model.DBDiagOverviewResponse{}, ErrDBDiagTargetDrift
	}

	// Enforce live require_mfa_for_production_access fail-closed (missing tier treated as production).
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBDiagOverviewResponse{}, err
	}

	if !state.Target.Enabled {
		return model.DBDiagOverviewResponse{}, fmt.Errorf("%w: database diagnostic target is disabled", ErrDBDiagTargetUnsupported)
	}

	release, err := s.acquireTargetSlot(resourceID)
	if err != nil {
		return model.DBDiagOverviewResponse{}, err
	}
	defer release()

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
	if err != nil {
		return model.DBDiagOverviewResponse{}, errors.New("failed to decrypt diagnostic credential")
	}

	timeout := dbDiagNonProdTimeout
	if tier == "" || tier == model.EnvironmentTierProduction {
		timeout = dbDiagProdTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	opts := s.buildCollectOptions(state.Target)
	start := time.Now()
	ov, collectErr := s.collector.CollectOverview(execCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin, state.Target.Thresholds, opts)
	elapsed := time.Since(start)
	now := s.clock.Now().UTC()
	if collectErr != nil {
		if errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch) {
			s.recordPollMetric(state.Target.Engine, "drift", elapsed)
			return model.DBDiagOverviewResponse{}, ErrDBDiagTargetDrift
		}
		if errors.Is(collectErr, dbdiag.ErrUnsupportedEngine) {
			s.recordPollMetric(state.Target.Engine, "unsupported", elapsed)
			return model.DBDiagOverviewResponse{}, ErrDBDiagTargetUnsupported
		}
		if errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged) {
			s.recordPollMetric(state.Target.Engine, "rejected", elapsed)
			return model.DBDiagOverviewResponse{}, ErrDBDiagCredentialOverprivileged
		}
		if errors.Is(collectErr, dbdiag.ErrDSNInvalid) || errors.Is(collectErr, dbdiag.ErrDSNTargetBlocked) || errors.Is(collectErr, dbdiag.ErrDSNTLSRequired) {
			s.recordPollMetric(state.Target.Engine, "rejected", elapsed)
			return model.DBDiagOverviewResponse{}, mapDSNValidationError(collectErr)
		}
		s.recordPollMetric(state.Target.Engine, "unreachable", elapsed)
		// Record an unreachable snapshot with NULL metrics (never fabricate 0s!),
		// guarded on expected generation and propagating storage failures.
		errCode := "db_diag_unreachable"
		if _, recErr := s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
			ResourceID:         state.Target.ResourceID,
			ExpectedGeneration: state.Target.TargetGeneration,
			Engine:             state.Target.Engine,
			ServerFlavor:       model.DBDiagFlavorUnknown,
			CapturedAt:         now,
			Status:             model.DBDiagStatusUnreachable,
			SummaryJSON:        `{"status":"unreachable"}`,
			ErrorCode:          &errCode,
		}); recErr != nil {
			return model.DBDiagOverviewResponse{}, recErr
		}
		return model.DBDiagOverviewResponse{}, ErrDBDiagUnreachable
	}

	// Ensure every measurable deadlock observation carries a normalized UTC
	// microsecond measurement timestamp (preferring the target server clock read
	// in the same SELECT as INNODB_METRICS.COUNT or pg_stat_database).
	var deadlockMeasuredAt *time.Time
	if ov.Deadlocks.TotalCount != nil {
		if ov.Deadlocks.MeasuredAt != nil && !ov.Deadlocks.MeasuredAt.IsZero() {
			ts := ov.Deadlocks.MeasuredAt.UTC().Truncate(time.Microsecond)
			deadlockMeasuredAt = &ts
		} else {
			ts := ov.CapturedAt.UTC().Truncate(time.Microsecond)
			deadlockMeasuredAt = &ts
		}
		ov.Deadlocks.MeasuredAt = deadlockMeasuredAt
	}

	var pgXIDFreezeRatio *float64
	if ov.PGBloatAndXID != nil && ov.PGBloatAndXID.MaxXIDFreezeRatioPct != nil {
		v := *ov.PGBloatAndXID.MaxXIDFreezeRatioPct
		pgXIDFreezeRatio = &v
	}

	// Atomically serialize deadlock-delta baseline resolution and snapshot
	// persistence under the target row lock (strictly outside remote I/O).
	// If the binding was deleted or rebound while collection was in flight,
	// persistence is skipped cleanly without contaminating the new generation.
	snapRes, recErr := s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
		ResourceID:           state.Target.ResourceID,
		ExpectedGeneration:   state.Target.TargetGeneration,
		Engine:               state.Target.Engine,
		ServerFlavor:         ov.Server.Flavor,
		CapturedAt:           ov.CapturedAt,
		Status:               ov.Status,
		ActiveSessions:       ov.Locks.ActiveSessions,
		BlockedSessions:      ov.Locks.BlockedSessions,
		MaxLockWaitMs:        ov.Locks.MaxLockWaitMs,
		MaxTrxAgeSec:         ov.Locks.MaxTrxAgeSec,
		ReplicationLagMs:     ov.Replication.MaxLagMs,
		DeadlockTotal:        ov.Deadlocks.TotalCount,
		DeadlockMeasuredAt:   deadlockMeasuredAt,
		DeadlockStatsResetAt: ov.Deadlocks.StatsResetAt,
		PGXIDFreezeRatioPct:  pgXIDFreezeRatio,
		PGInactiveSlotCount:  ov.Replication.PGInactiveSlotCount,
		SummaryJSON:          buildSafeSnapshotSummaryJSON(ov),
		ErrorCode:            ov.ErrorCode,
		FinalizeWithDelta: func(delta *uint64) (string, string) {
			nextOv := ov
			nextOv.Deadlocks.Delta = delta
			nextOv.Status = dbdiag.EvaluateOverviewStatusFull(nextOv.Locks, nextOv.Replication, nextOv.Deadlocks, nextOv.PGBloatAndXID, nextOv.BinlogBackup, state.Target.Thresholds)
			return nextOv.Status, buildSafeSnapshotSummaryJSON(nextOv)
		},
	})
	if recErr != nil {
		s.recordPollMetric(state.Target.Engine, "error", elapsed)
		return model.DBDiagOverviewResponse{}, recErr
	}
	if snapRes.Persisted {
		ov.Deadlocks.Delta = snapRes.DeadlockDelta
		ov.Status = snapRes.Status
		if s.slowQueryRepo != nil && ov.SlowDigests.Status == model.DBDiagCapAvailable && len(ov.SlowDigests.Items) > 0 {
			_, _ = s.slowQueryRepo.RecordSlowQuerySnapshotBatch(
				ctx,
				state.Target.ResourceID,
				state.Target.TargetGeneration,
				state.Target.Engine,
				ov.CapturedAt,
				ov.SlowDigests.Items,
			)
		}
	}
	s.recordPollMetric(state.Target.Engine, ov.Status, elapsed)

	resp := model.DBDiagOverviewResponse{
		ResourceID:           state.Target.ResourceID,
		ResourceName:         state.Live.ResourceName,
		TargetGeneration:     state.Target.TargetGeneration,
		Engine:               state.Target.Engine,
		ServerFlavor:         ov.Server.Flavor,
		ServerVersion:        ov.Server.Version,
		Status:               ov.Status,
		CapturedAt:           ov.CapturedAt,
		Capabilities:         ov.Capabilities,
		Locks:                ov.Locks,
		Replication:          ov.Replication,
		Deadlocks:            ov.Deadlocks,
		SlowDigests:          ov.SlowDigests,
		PGBloatAndXID:        ov.PGBloatAndXID,
		TiDBDDLJobs:          ov.TiDBDDLJobs,
		BinlogBackup:         ov.BinlogBackup,
		RemediationAvailable: state.Target.RemediationCredentialID != nil && canExecuteSoftRemediation(actor),
		ErrorCode:            ov.ErrorCode,
		ErrorSummary:         ov.ErrorSummary,
	}

	// Whole-instance session detail protection (P0-1 / P1-17):
	// Scoped non-admin operators receive aggregate counts and instance health
	// metrics with ALL instance-wide detail arrays and peer endpoints redacted
	// and zero observation handles issued.
	if !canViewWholeInstanceSessionDetail(actor) {
		redactOverviewForScopedViewer(&resp)
		return resp, nil
	}

	// Issue short-lived locally-sealed multi-replica observationHandle ONLY on
	// verifiably actionable sessions for operators authorized to remediate when
	// a dedicated remediation_kill credential is bound to the target.
	if resp.RemediationAvailable && len(resp.Locks.Sessions) > 0 {
		allowHardForActor := canExecuteHardRemediation(actor) && s.cfg.AllowHardTerminate
		sessions := make([]model.DBDiagSessionItem, len(resp.Locks.Sessions))
		copy(sessions, resp.Locks.Sessions)
		attempted := 0
		failed := 0
		for i := range sessions {
			if !isSessionEligibleForObservationHandle(state.Target.Engine, sessions[i], allowHardForActor) {
				continue
			}
			attempted++
			handle, hErr := sealObservationHandle(ctx, s.keyring, actor.ID, state.Target, ov.Server.Flavor, sessions[i], now)
			if hErr != nil {
				failed++
				continue
			}
			hCopy := handle
			sessions[i].ObservationHandle = &hCopy
		}
		if failed > 0 {
			resp.RemediationHandlesPartial = true
			if failed == attempted {
				resp.RemediationAvailable = false
			}
		}
		resp.Locks.Sessions = sessions
	}
	return resp, nil
}

func redactOverviewForScopedViewer(resp *model.DBDiagOverviewResponse) {
	resp.DetailRedactedByScope = true
	resp.RemediationAvailable = false
	resp.RemediationHandlesPartial = false
	resp.Locks.Sessions = []model.DBDiagSessionItem{}
	resp.Locks.BlockingWaits = []model.DBDiagLockWaitEdge{}
	resp.Locks.MetadataLockWaits = []model.DBDiagMetadataLockItem{}
	if resp.Locks.PGIdleInTx != nil {
		cp := *resp.Locks.PGIdleInTx
		cp.Sessions = []model.PGIdleInTxSessionItem{}
		resp.Locks.PGIdleInTx = &cp
	}
	resp.SlowDigests.Items = []model.DBDiagSlowDigestItem{}
	resp.Deadlocks.ObservedEvents = []model.DBDiagDeadlockEvent{}
	resp.Replication.Channels = []model.DBDiagReplicaChannel{}
	resp.Replication.GroupMembers = []model.DBDiagGroupReplicationMember{}
	resp.Replication.PGReplicas = []model.DBDiagPGReplicaItem{}
	resp.Replication.PGSlots = []model.DBDiagPGSlotItem{}
	if resp.Replication.PGWalReceiver != nil {
		cp := *resp.Replication.PGWalReceiver
		cp.SenderHost = ""
		cp.SenderPort = nil
		resp.Replication.PGWalReceiver = &cp
	}
	if resp.Replication.TiCDC != nil {
		cp := *resp.Replication.TiCDC
		cp.Changefeeds = []model.DBDiagTiCDCChangefeed{}
		resp.Replication.TiCDC = &cp
	}
	if resp.PGBloatAndXID != nil {
		cp := *resp.PGBloatAndXID
		cp.TopDeadTupleTables = []model.DBDiagPGTableBloatItem{}
		cp.Databases = []model.DBDiagPGDatabaseXIDItem{}
		cp.TopFreezeAgeTables = []model.DBDiagPGFreezeAgeTableItem{}
		resp.PGBloatAndXID = &cp
	}
	if resp.TiDBDDLJobs != nil {
		cp := *resp.TiDBDDLJobs
		cp.Items = []model.DBDiagTiDBDDLJobItem{}
		resp.TiDBDDLJobs = &cp
	}
	if resp.BinlogBackup != nil {
		cp := *resp.BinlogBackup
		cp.TaskID = ""
		cp.WorkerID = ""
		resp.BinlogBackup = &cp
	}
}

func isSessionEligibleForObservationHandle(engine string, sess model.DBDiagSessionItem, allowHardTerminate bool) bool {
	if !sess.Actionable || strings.TrimSpace(sess.SessionID) == "" {
		return false
	}
	switch engine {
	case model.DBDiagEngineMySQL:
		if sess.ThreadID == nil || *sess.ThreadID == 0 {
			return false
		}
		isSleep := strings.EqualFold(strings.TrimSpace(sess.Command), "sleep")
		if !isSleep && sess.EventID != nil && *sess.EventID > 0 {
			return true
		}
		return allowHardTerminate
	case model.DBDiagEnginePostgreSQL:
		if sess.SessionID == "0" {
			return false
		}
		if sess.BackendType != nil && !strings.EqualFold(strings.TrimSpace(*sess.BackendType), "client backend") {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(sess.State), "active") {
			return true
		}
		return allowHardTerminate
	case model.DBDiagEngineTiDB:
		if sess.Instance == nil || strings.TrimSpace(*sess.Instance) == "" {
			return false
		}
		isSleep := strings.EqualFold(strings.TrimSpace(sess.Command), "sleep")
		return !isSleep || allowHardTerminate
	default:
		return false
	}
}

// GetHistory returns paginated diagnostic snapshots strictly filtered by
// (resource_id, current target_generation) so rebinding never exposes a prior
// tenant's history.
func (s *DBDiagnosticsService) GetHistory(ctx context.Context, actor AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBDiagHistoryResponse, error) {
	if resourceID == 0 {
		return model.DBDiagHistoryResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBDiagHistoryResponse{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBDiagHistoryResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBDiagHistoryResponse{}, err
	}

	items, total, err := s.repo.ListSnapshots(ctx, state.Target.ResourceID, state.Target.TargetGeneration, page, pageSize)
	if err != nil {
		return model.DBDiagHistoryResponse{}, err
	}
	if items == nil {
		items = []model.DBDiagSnapshotRecord{}
	}
	return model.DBDiagHistoryResponse{
		ResourceID:       state.Target.ResourceID,
		TargetGeneration: state.Target.TargetGeneration,
		Items:            items,
		PageInfo:         model.NewPageInfo(page, pageSize, total),
	}, nil
}

func mapDSNValidationError(err error) error {
	switch {
	case errors.Is(err, dbdiag.ErrUnsupportedEngine):
		return ErrDBDiagTargetUnsupported
	case errors.Is(err, dbdiag.ErrDSNHostPortMismatch):
		return ErrDBDiagTargetDrift
	case errors.Is(err, dbdiag.ErrDSNTLSRequired),
		errors.Is(err, dbdiag.ErrDSNTargetBlocked),
		errors.Is(err, dbdiag.ErrDSNInvalid):
		return fmt.Errorf("%w: %v", ErrValidationFailed, err)
	default:
		return fmt.Errorf("%w: invalid diagnostic dsn", ErrValidationFailed)
	}
}

func generateSecretRef32Hex() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
