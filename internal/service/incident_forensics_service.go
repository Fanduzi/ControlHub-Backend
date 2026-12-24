package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	forensicsWorkerCount      = 4
	forensicsQueueCapacity    = 64
	forensicsCaptureTimeout   = 5 * time.Second
	forensicsCooldownDuration = 90 * time.Second
	forensicsChangeLookback   = 24 * time.Hour
	forensicsWorkloadLookback = 15 * time.Minute
	forensicsDefaultStopWait  = 5 * time.Second
	forensicsMaxHistoryRows   = 20
)

// Controlled sentinel error for missing or foreign forensics snapshotId lookups.
var ErrForensicsSnapshotNotFound = errors.New("forensics snapshot not found")

// ForensicsCaptureJob describes one bounded asynchronous auto-forensics request.
type ForensicsCaptureJob struct {
	IncidentID           uint64
	AlertID              *uint64
	ResourceID           uint64
	TriggerSource        string
	PreCollectedOverview *dbdiag.OverviewResult
	PreCollectedTarget   *DBDiagTargetWithLiveState
}

// ForensicsSnapshotWrite carries one finalized forensics snapshot and timeline
// write payload to IncidentForensicsRepository.
type ForensicsSnapshotWrite struct {
	IncidentID           uint64
	AlertID              *uint64
	ResourceID           *uint64
	TargetGeneration     *uint64
	Engine               string
	TriggerSource        string
	CaptureStatus        string
	CapturedAt           time.Time
	CaptureDurationMs    uint64
	CooldownBucketKey    string
	SummaryHeadline      string
	PrimaryRootCauseCode *string
	PrimaryConfidence    int
	RCAConclusions       []model.ForensicsRCAConclusion
	Snapshot             model.ForensicsSnapshotPayload
	ErrorCode            *string
	ErrorSummary         *string
	CreatedByUserID      *uint64
}

// IncidentForensicsRepository is the consumer-owned persistence seam for
// incident auto-forensics black-box snapshots.
type IncidentForensicsRepository interface {
	GetIncidentForForensics(ctx context.Context, incidentID uint64) (*model.Incident, error)
	GetIncidentResourceSummary(ctx context.Context, resourceID uint64) (*model.IncidentResourceSummary, error)
	FindRecentReusableSnapshot(ctx context.Context, resourceID uint64, since time.Time) (*model.IncidentForensicsSnapshot, error)
	GetForensicsSnapshotByID(ctx context.Context, incidentID, snapshotID uint64) (*model.IncidentForensicsSnapshot, error)
	GetLatestForensicsSnapshot(ctx context.Context, incidentID uint64) (*model.IncidentForensicsSnapshot, error)
	ListForensicsHistory(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentForensicsHistoryItem, error)
	PersistForensicsSnapshotAndTimeline(ctx context.Context, write ForensicsSnapshotWrite) (model.IncidentForensicsSnapshot, error)
	ListCorrelatedChangesForResource(ctx context.Context, resourceID uint64, since, until time.Time) ([]model.ForensicsCorrelatedChange, error)
}

// IncidentForensicsService orchestrates bounded non-blocking alert auto-forensics,
// 90s per-target storm cooldown deduplication, deterministic RCA evaluation,
// scoped read redaction, and operator-session-only manual capture.
type IncidentForensicsService struct {
	repo         IncidentForensicsRepository
	diagRepo     DBDiagnosticsRepository
	workloadRepo DBTableWorkloadRepository
	keyring      *credvault.Keyring
	collector    DBDiagCollector
	cfg          config.DBDiagnosticsConfig
	clock        Clock

	jobs      chan ForensicsCaptureJob
	stopCh    chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	wg        sync.WaitGroup

	mu            sync.Mutex
	cooldownCache map[uint64]model.IncidentForensicsSnapshot
}

// NewIncidentForensicsService constructs an IncidentForensicsService with a
// bounded worker pool (4 workers, queue 64). Call Start() to launch workers and
// Stop(ctx)/Close() during graceful shutdown.
func NewIncidentForensicsService(
	repo IncidentForensicsRepository,
	diagRepo DBDiagnosticsRepository,
	workloadRepo DBTableWorkloadRepository,
	keyring *credvault.Keyring,
	collector DBDiagCollector,
	cfg config.DBDiagnosticsConfig,
	clock Clock,
) *IncidentForensicsService {
	if collector == nil {
		collector = dbdiag.NewMultiEngineCollector()
	}
	if clock == nil {
		clock = realSystemClock{}
	}
	return &IncidentForensicsService{
		repo:          repo,
		diagRepo:      diagRepo,
		workloadRepo:  workloadRepo,
		keyring:       keyring,
		collector:     collector,
		cfg:           cfg,
		clock:         clock,
		jobs:          make(chan ForensicsCaptureJob, forensicsQueueCapacity),
		stopCh:        make(chan struct{}),
		cooldownCache: make(map[uint64]model.IncidentForensicsSnapshot),
	}
}

// Start launches the bounded background auto-forensics worker goroutines.
func (s *IncidentForensicsService) Start() {
	if s == nil {
		return
	}
	s.startOnce.Do(func() {
		for range forensicsWorkerCount {
			s.wg.Add(1)
			go s.workerLoop()
		}
	})
}

// Stop stops accepting background auto-forensics jobs and waits up to ctx for
// in-flight workers to complete cleanly.
func (s *IncidentForensicsService) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close shuts down the background worker pool with a bounded 5s drain timeout.
func (s *IncidentForensicsService) Close() {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), forensicsDefaultStopWait)
	defer cancel()
	_ = s.Stop(ctx)
}

// EnqueueAutoCapture enqueues one non-blocking background auto-forensics job.
// If the queue is full or the service is stopping, it drops cleanly without
// ever blocking alert ingestion or scheduled sweeps.
func (s *IncidentForensicsService) EnqueueAutoCapture(job ForensicsCaptureJob) bool {
	if s == nil || job.IncidentID == 0 || job.ResourceID == 0 {
		return false
	}
	select {
	case <-s.stopCh:
		return false
	default:
	}
	select {
	case s.jobs <- job:
		return true
	default:
		return false
	}
}

func (s *IncidentForensicsService) workerLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.stopCh:
			return
		case job := <-s.jobs:
			// Execute each capture with an unrestricted background scope for the
			// specific database CI (read-time AccessScope redaction protects viewers).
			ctx, cancel := context.WithTimeout(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), forensicsCaptureTimeout+2*time.Second)
			_, _, _ = s.captureForIncident(ctx, job, nil, false)
			cancel()
		}
	}
}

func (s *IncidentForensicsService) dsnPolicy() dbdiag.DSNPolicy {
	return dbdiag.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		MaxTimeout:      forensicsCaptureTimeout,
	}
}

// GetIncidentForensics serves GET /incidents/{id}/forensics with live
// AccessScope 404 isolation, fail-closed production MFA, full redaction when
// resourceRestricted == true, whole-instance detail redaction for scoped
// non-admin readers, and optional specific snapshotId selection.
func (s *IncidentForensicsService) GetIncidentForensics(
	ctx context.Context,
	actor *AuthenticatedUser,
	incidentID uint64,
	snapshotID *uint64,
) (model.IncidentForensicsResponse, error) {
	if incidentID == 0 {
		return model.IncidentForensicsResponse{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	if snapshotID != nil && *snapshotID == 0 {
		return model.IncidentForensicsResponse{}, fmt.Errorf("%w: snapshotId must be a positive integer", ErrValidationFailed)
	}

	inc, err := s.repo.GetIncidentForForensics(ctx, incidentID)
	if err != nil {
		return model.IncidentForensicsResponse{}, err
	}
	if err := RequireMFAForProductionTier(ctx, inc.EnvironmentTier); err != nil {
		return model.IncidentForensicsResponse{}, err
	}

	wholeInstanceRedacted := !canViewWholeInstanceDetailFromContext(ctx, actor)
	resp := model.IncidentForensicsResponse{
		IncidentID:            inc.ID,
		ResourceID:            inc.ResourceID,
		WholeInstanceRedacted: wholeInstanceRedacted,
		History:               []model.IncidentForensicsHistoryItem{},
	}

	// Re-verify correlated resource under reader's live AccessScope.
	// If the resource is outside live AccessScope, return resourceRestricted=true
	// with latest=nil, history=[], resourceName=nil, canManualCapture=false!
	if inc.ResourceID != nil && *inc.ResourceID > 0 {
		resSummary, resErr := s.repo.GetIncidentResourceSummary(ctx, *inc.ResourceID)
		if resErr != nil {
			return model.IncidentForensicsResponse{}, resErr
		}
		if resSummary == nil {
			resp.ResourceRestricted = true
			resp.CanManualCapture = false
			resp.Latest = nil
			resp.History = []model.IncidentForensicsHistoryItem{}
			return resp, nil
		}
		if err := RequireMFAForProductionTier(ctx, &resSummary.EnvironmentTier); err != nil {
			return model.IncidentForensicsResponse{}, err
		}
		resName := resSummary.Name
		resType := resSummary.ResourceType
		resp.ResourceName = &resName
		resp.ResourceType = &resType
		resp.CanManualCapture = resSummary.ResourceType == string(model.ResourceTypeDatabaseInstance) &&
			!IsPersonalMachineContext(ctx) &&
			actor != nil && actor.ID > 0 && actor.Role != "viewer"
	}

	var selected *model.IncidentForensicsSnapshot
	if snapshotID != nil {
		snap, err := s.repo.GetForensicsSnapshotByID(ctx, inc.ID, *snapshotID)
		if err != nil {
			return model.IncidentForensicsResponse{}, err
		}
		selected = snap
	} else {
		snap, err := s.repo.GetLatestForensicsSnapshot(ctx, inc.ID)
		if err != nil {
			return model.IncidentForensicsResponse{}, err
		}
		selected = snap
	}

	history, err := s.repo.ListForensicsHistory(ctx, inc.ID, forensicsMaxHistoryRows)
	if err != nil {
		return model.IncidentForensicsResponse{}, err
	}
	if history == nil {
		history = []model.IncidentForensicsHistoryItem{}
	}
	resp.History = history

	if inc.ResourceID != nil && *inc.ResourceID > 0 {
		resp.CooldownRemainingSec = s.computeCooldownRemainingSec(ctx, *inc.ResourceID, s.clock.Now().UTC())
	}

	if selected != nil {
		cp := *selected
		// Re-filter correlated changes under the caller's live AccessScope if restricted.
		if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() && inc.ResourceID != nil && *inc.ResourceID > 0 {
			scopedChanges, cErr := s.repo.ListCorrelatedChangesForResource(ctx, *inc.ResourceID, cp.CapturedAt.Add(-forensicsChangeLookback), cp.CapturedAt)
			if cErr == nil {
				cp.Snapshot.CorrelatedChanges = scopedChanges
			} else {
				cp.Snapshot.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
			}
		}
		if wholeInstanceRedacted {
			redactForensicsSnapshotForScopedViewer(&cp)
		}
		resp.Latest = &cp
	}

	return resp, nil
}

// CaptureManual executes POST /incidents/{id}/forensics/capture strictly for a
// fresh non-viewer Operator Session. Returns reusedExisting=true during the 90s
// cooldown window (HTTP 200) or a newly captured snapshot (HTTP 201).
func (s *IncidentForensicsService) CaptureManual(
	ctx context.Context,
	actor AuthenticatedUser,
	incidentID uint64,
) (model.IncidentForensicsCaptureResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.IncidentForensicsCaptureResponse{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.IncidentForensicsCaptureResponse{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}

	inc, err := s.repo.GetIncidentForForensics(ctx, incidentID)
	if err != nil {
		return model.IncidentForensicsCaptureResponse{}, err
	}
	if err := RequireMFAForProductionTier(ctx, inc.EnvironmentTier); err != nil {
		return model.IncidentForensicsCaptureResponse{}, err
	}
	if inc.ResourceID == nil || *inc.ResourceID == 0 {
		return model.IncidentForensicsCaptureResponse{}, fmt.Errorf("%w: incident has no correlated database_instance resource", ErrValidationFailed)
	}

	resSummary, err := s.repo.GetIncidentResourceSummary(ctx, *inc.ResourceID)
	if err != nil {
		return model.IncidentForensicsCaptureResponse{}, err
	}
	if resSummary == nil {
		return model.IncidentForensicsCaptureResponse{}, ErrIncidentNotFound
	}
	if err := RequireMFAForProductionTier(ctx, &resSummary.EnvironmentTier); err != nil {
		return model.IncidentForensicsCaptureResponse{}, err
	}
	if resSummary.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.IncidentForensicsCaptureResponse{}, fmt.Errorf("%w: forensics capture requires a correlated database_instance resource", ErrValidationFailed)
	}

	actorID := actor.ID
	snap, reused, err := s.captureForIncident(ctx, ForensicsCaptureJob{
		IncidentID:    inc.ID,
		ResourceID:    *inc.ResourceID,
		TriggerSource: model.ForensicsTriggerManual,
	}, &actorID, true)
	if err != nil {
		return model.IncidentForensicsCaptureResponse{}, err
	}
	if !canViewWholeInstanceSessionDetail(actor) {
		redactForensicsSnapshotForScopedViewer(&snap)
	}
	rem := s.computeCooldownRemainingSec(ctx, *inc.ResourceID, s.clock.Now().UTC())
	if !reused && (snap.CaptureStatus == model.ForensicsStatusSucceeded || snap.CaptureStatus == model.ForensicsStatusPartial) && rem == 0 {
		rem = int(forensicsCooldownDuration.Seconds())
	}
	return model.IncidentForensicsCaptureResponse{
		Snapshot:             snap,
		ReusedExisting:       reused,
		CooldownRemainingSec: rem,
	}, nil
}

func (s *IncidentForensicsService) computeCooldownRemainingSec(ctx context.Context, resourceID uint64, now time.Time) int {
	since := now.Add(-forensicsCooldownDuration)
	if cached, ok := s.getCachedReusable(resourceID, since); ok {
		rem := int(mathCeilSeconds(forensicsCooldownDuration - now.Sub(cached.CapturedAt)))
		if rem > 0 {
			return rem
		}
	}
	if recent, err := s.repo.FindRecentReusableSnapshot(ctx, resourceID, since); err == nil && recent != nil {
		rem := int(mathCeilSeconds(forensicsCooldownDuration - now.Sub(recent.CapturedAt)))
		if rem > 0 {
			return rem
		}
	}
	return 0
}

func mathCeilSeconds(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	sec := int(d / time.Second)
	if d%time.Second != 0 {
		sec++
	}
	return float64(sec)
}

func (s *IncidentForensicsService) getCachedReusable(resourceID uint64, since time.Time) (model.IncidentForensicsSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.cooldownCache[resourceID]
	if !ok {
		return model.IncidentForensicsSnapshot{}, false
	}
	if cached.CapturedAt.Before(since) {
		delete(s.cooldownCache, resourceID)
		return model.IncidentForensicsSnapshot{}, false
	}
	return cached, true
}

func (s *IncidentForensicsService) putCachedReusable(resourceID uint64, snap model.IncidentForensicsSnapshot) {
	if resourceID == 0 {
		return
	}
	if snap.CaptureStatus != model.ForensicsStatusSucceeded && snap.CaptureStatus != model.ForensicsStatusPartial {
		return
	}
	s.mu.Lock()
	s.cooldownCache[resourceID] = snap
	s.mu.Unlock()
}

func forensicsCooldownBucketKey(resourceID uint64, now time.Time) string {
	bucket := now.UTC().Unix() / int64(forensicsCooldownDuration.Seconds())
	return fmt.Sprintf("res:%d:%d", resourceID, bucket)
}

// captureForIncident runs the bounded forensics capture pipeline:
// 1. Verifies active database_instance CI.
// 2. Checks 90s per-target storm cooldown (in-memory + DB) to avoid hammering a stressed DB.
// 3. Reuses pre-collected overview from sweepOneTarget if provided, or executes a bounded <=5s read-only probe.
// 4. Loads recent 15m write-storm tables + 24h correlated changes.
// 5. Runs the 9-rule deterministic RCA engine.
// 6. Persists incident_forensics_snapshots + forensics_captured timeline event.
func (s *IncidentForensicsService) captureForIncident(
	ctx context.Context,
	job ForensicsCaptureJob,
	createdByUserID *uint64,
	isManual bool,
) (model.IncidentForensicsSnapshot, bool, error) {
	startWall := time.Now()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	resID := job.ResourceID

	// Step 1: Check 90s storm cooldown (in-memory first, then cross-replica DB lookup).
	// Skip cooldown reuse only if PreCollectedOverview was already gathered for this incident!
	if job.PreCollectedOverview == nil {
		since := now.Add(-forensicsCooldownDuration)
		var reusable *model.IncidentForensicsSnapshot
		if cached, ok := s.getCachedReusable(resID, since); ok {
			cp := cached
			reusable = &cp
		} else if dbSnap, err := s.repo.FindRecentReusableSnapshot(ctx, resID, since); err == nil && dbSnap != nil {
			reusable = dbSnap
			s.putCachedReusable(resID, *dbSnap)
		}
		if reusable != nil {
			if isManual && reusable.IncidentID == job.IncidentID {
				return *reusable, true, nil
			}
			// Clone evidence onto this incident with cooldownReused=true without re-probing target DB.
			payload := reusable.Snapshot
			payload.CooldownReused = true
			persisted, err := s.repo.PersistForensicsSnapshotAndTimeline(ctx, ForensicsSnapshotWrite{
				IncidentID:           job.IncidentID,
				AlertID:              job.AlertID,
				ResourceID:           &resID,
				TargetGeneration:     reusable.TargetGeneration,
				Engine:               reusable.Engine,
				TriggerSource:        job.TriggerSource,
				CaptureStatus:        reusable.CaptureStatus,
				CapturedAt:           now,
				CaptureDurationMs:    uint64(time.Since(startWall).Milliseconds()),
				CooldownBucketKey:    forensicsCooldownBucketKey(resID, now),
				SummaryHeadline:      reusable.SummaryHeadline,
				PrimaryRootCauseCode: reusable.PrimaryRootCauseCode,
				PrimaryConfidence:    reusable.PrimaryConfidence,
				RCAConclusions:       reusable.RCAConclusions,
				Snapshot:             payload,
				ErrorCode:            reusable.ErrorCode,
				ErrorSummary:         reusable.ErrorSummary,
				CreatedByUserID:      createdByUserID,
			})
			return persisted, true, err
		}
	}

	// Step 2: Verify live database_instance CI.
	var live *DBDiagLiveResourceInfo
	var state *DBDiagTargetWithLiveState
	if job.PreCollectedTarget != nil {
		state = job.PreCollectedTarget
		cp := job.PreCollectedTarget.Live
		live = &cp
	} else if s.diagRepo != nil {
		var err error
		live, err = s.diagRepo.GetLiveResourceInfo(ctx, resID)
		if err != nil {
			return model.IncidentForensicsSnapshot{}, false, err
		}
		if live == nil || live.Archived || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
			if !isManual {
				// Auto-forensics silently skips non-database CIs (e.g. service/host alerts).
				return model.IncidentForensicsSnapshot{}, false, nil
			}
			return model.IncidentForensicsSnapshot{}, false, fmt.Errorf("%w: resource is not an active database_instance", ErrValidationFailed)
		}
		state, _ = s.diagRepo.GetTargetWithLiveStateByResourceID(ctx, resID)
	}

	correlatedChanges, _ := s.repo.ListCorrelatedChangesForResource(ctx, resID, now.Add(-forensicsChangeLookback), now)
	if correlatedChanges == nil {
		correlatedChanges = []model.ForensicsCorrelatedChange{}
	}

	payload := model.ForensicsSnapshotPayload{
		OverviewStatus:    model.DBDiagStatusUnreachable,
		SessionStates:     []model.ForensicsSessionStateItem{},
		RootBlockers:      []model.ForensicsRootBlocker{},
		LongTransactions:  []model.ForensicsLongTransaction{},
		Replication:       model.ForensicsReplicationSummary{Role: model.DBDiagRoleUnknown, Status: model.DBDiagCapUnknown},
		WriteStormTables:  []model.ForensicsWriteStormTable{},
		CorrelatedChanges: correlatedChanges,
	}

	engine := "unknown"
	var targetGen *uint64
	captureStatus := model.ForensicsStatusSucceeded
	var errCode, errSummary *string
	var capsPtr *model.DBDiagCapabilities

	finalize := func() (model.IncidentForensicsSnapshot, bool, error) {
		errSumStr := ""
		if errSummary != nil {
			errSumStr = *errSummary
		}
		rca := EvaluateDeterministicForensicsRCA(ForensicsRCAInput{
			ResourceID:    &resID,
			Engine:        engine,
			CaptureStatus: captureStatus,
			CapturedAt:    now,
			ErrorSummary:  errSumStr,
			Capabilities:  capsPtr,
			Payload:       payload,
		})
		durMs := uint64(time.Since(startWall).Milliseconds())
		persisted, err := s.repo.PersistForensicsSnapshotAndTimeline(ctx, ForensicsSnapshotWrite{
			IncidentID:           job.IncidentID,
			AlertID:              job.AlertID,
			ResourceID:           &resID,
			TargetGeneration:     targetGen,
			Engine:               engine,
			TriggerSource:        job.TriggerSource,
			CaptureStatus:        captureStatus,
			CapturedAt:           now,
			CaptureDurationMs:    durMs,
			CooldownBucketKey:    forensicsCooldownBucketKey(resID, now),
			SummaryHeadline:      rca.SummaryHeadline,
			PrimaryRootCauseCode: rca.PrimaryRootCauseCode,
			PrimaryConfidence:    rca.PrimaryConfidence,
			RCAConclusions:       rca.Conclusions,
			Snapshot:             payload,
			ErrorCode:            errCode,
			ErrorSummary:         errSummary,
			CreatedByUserID:      createdByUserID,
		})
		if err == nil {
			s.putCachedReusable(resID, persisted)
		}
		return persisted, false, err
	}

	if state == nil || state.OutOfScope || !state.Target.Enabled {
		if live != nil {
			eng := normalizeForensicsEngine(live.ProfileEngine)
			engine = eng
			if eng == "unknown" && strings.TrimSpace(live.ProfileEngine) != "" {
				captureStatus = model.ForensicsStatusUnsupported
				ec := "db_diag_target_unsupported"
				es := "Engine " + live.ProfileEngine + " is unsupported for automated database forensics."
				errCode, errSummary = &ec, &es
				return finalize()
			}
		}
		captureStatus = model.ForensicsStatusUnconfigured
		ec := "db_diag_target_not_found"
		es := "No enabled diagnostic target is configured for this database instance."
		errCode, errSummary = &ec, &es
		return finalize()
	}

	engine = normalizeForensicsEngine(state.Target.Engine)
	genCopy := state.Target.TargetGeneration
	targetGen = &genCopy

	drifted := state.Live.Archived ||
		state.Live.ResourceType != string(model.ResourceTypeDatabaseInstance) ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort
	if drifted {
		captureStatus = model.ForensicsStatusDrift
		ec := "db_diag_target_drift"
		es := "Diagnostic target host/port drifted from live CMDB profile."
		errCode, errSummary = &ec, &es
		return finalize()
	}

	var ov dbdiag.OverviewResult
	if job.PreCollectedOverview != nil {
		ov = *job.PreCollectedOverview
	} else {
		if s.keyring == nil || s.collector == nil {
			captureStatus = model.ForensicsStatusUnconfigured
			ec := "db_diag_target_not_found"
			es := "Credential vault or diagnostics collector is not configured."
			errCode, errSummary = &ec, &es
			return finalize()
		}
		dsn, decErr := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
		if decErr != nil {
			captureStatus = model.ForensicsStatusUnreachable
			ec := "db_diag_unreachable"
			es := "Failed to decrypt diagnostic credential."
			errCode, errSummary = &ec, &es
			return finalize()
		}
		probeCtx, cancel := context.WithTimeout(ctx, forensicsCaptureTimeout)
		pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
		opts := dbdiag.CollectOptions{
			TiCDCConfig:            state.Target.TiCDCConfig,
			BinlogServerConfig:     state.Target.BinlogServerConfig,
			TiCDCBearerToken:       s.cfg.TiCDCBearerToken,
			BinlogServerAuthToken:  s.cfg.BinlogServerAuthToken,
			BinlogServerAuthHeader: s.cfg.BinlogServerAuthHeader,
		}
		var collectErr error
		ov, collectErr = s.collector.CollectOverview(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(), pin, state.Target.Thresholds, opts)
		timedOut := errors.Is(collectErr, context.DeadlineExceeded) || errors.Is(probeCtx.Err(), context.DeadlineExceeded)
		cancel()
		if collectErr != nil {
			switch {
			case timedOut:
				captureStatus = model.ForensicsStatusTimeout
				ec := "db_diag_unreachable"
				es := "Forensics read-only probe timed out after 5s."
				errCode, errSummary = &ec, &es
			case errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch):
				captureStatus = model.ForensicsStatusDrift
				ec := "db_diag_target_drift"
				es := "Target endpoint drifted from pinned CMDB host/port."
				errCode, errSummary = &ec, &es
			case errors.Is(collectErr, dbdiag.ErrUnsupportedEngine):
				captureStatus = model.ForensicsStatusUnsupported
				ec := "db_diag_target_unsupported"
				es := "Target database engine is unsupported."
				errCode, errSummary = &ec, &es
			case errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged):
				captureStatus = model.ForensicsStatusPermissionDenied
				ec := "db_diag_credential_overprivileged"
				es := "Diagnostic credential rejected by least-privilege policy."
				errCode, errSummary = &ec, &es
			default:
				captureStatus = model.ForensicsStatusUnreachable
				ec := "db_diag_unreachable"
				es := "Target database was unreachable during forensics capture."
				errCode, errSummary = &ec, &es
			}
			// Even on unreachable/timeout, enrich with persisted recent write-storm tables if available.
			payload.WriteStormTables = s.loadRecentWriteStormTables(ctx, resID, state.Target.TargetGeneration, now)
			return finalize()
		}
	}

	capsCopy := ov.Capabilities
	capsPtr = &capsCopy
	populateForensicsPayloadFromOverview(&payload, ov)
	payload.WriteStormTables = s.loadRecentWriteStormTables(ctx, resID, state.Target.TargetGeneration, now)

	// Classify honest capture status from panel capabilities.
	if ov.Capabilities.Sessions == model.DBDiagCapDenied && ov.Capabilities.Locks == model.DBDiagCapDenied {
		captureStatus = model.ForensicsStatusPermissionDenied
		ec := "db_diag_unreachable"
		es := "Diagnostic credential lacks permission to inspect sessions and locks."
		errCode, errSummary = &ec, &es
	} else if ov.Capabilities.Sessions != model.DBDiagCapAvailable || ov.Capabilities.Locks != model.DBDiagCapAvailable {
		captureStatus = model.ForensicsStatusPartial
	} else {
		captureStatus = model.ForensicsStatusSucceeded
	}

	return finalize()
}

func (s *IncidentForensicsService) loadRecentWriteStormTables(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	now time.Time,
) []model.ForensicsWriteStormTable {
	if s.workloadRepo == nil || resourceID == 0 || targetGeneration == 0 {
		return []model.ForensicsWriteStormTable{}
	}
	from := now.Add(-forensicsWorkloadLookback)
	prevFrom := from.Add(-forensicsWorkloadLookback)
	curRows, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, resourceID, targetGeneration, from, now, "")
	if err != nil || len(curRows) == 0 {
		return []model.ForensicsWriteStormTable{}
	}
	prevRows, _ := s.workloadRepo.ListTableWorkloadSnapshots(ctx, resourceID, targetGeneration, prevFrom, from.Add(-time.Microsecond), "")

	prevWrites := make(map[string]uint64)
	for _, r := range prevRows {
		k := strings.ToLower(model.FormatTableKey(r.DatabaseName, r.TableName))
		_, _, _, _, w := extractRowOpMetrics(r, model.DBWorkloadOpWrite)
		prevWrites[k] += w
	}

	type wAgg struct {
		tableKey, dbName, tblName string
		ins, upd, del, writeRows  uint64
	}
	byTbl := make(map[string]*wAgg)
	var totalWrites uint64
	for _, r := range curRows {
		tk := model.FormatTableKey(r.DatabaseName, r.TableName)
		k := strings.ToLower(tk)
		a, ok := byTbl[k]
		if !ok {
			a = &wAgg{tableKey: tk, dbName: r.DatabaseName, tblName: r.TableName}
			byTbl[k] = a
		}
		if !r.CounterResetDetected {
			if r.DeltaInsertRows != nil {
				a.ins += *r.DeltaInsertRows
			}
			if r.DeltaUpdateRows != nil {
				a.upd += *r.DeltaUpdateRows
			}
			if r.DeltaDeleteRows != nil {
				a.del += *r.DeltaDeleteRows
			}
		}
		_, _, _, _, w := extractRowOpMetrics(r, model.DBWorkloadOpWrite)
		a.writeRows += w
		totalWrites += w
	}

	items := make([]*wAgg, 0, len(byTbl))
	for _, a := range byTbl {
		if a.writeRows > 0 {
			items = append(items, a)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].writeRows != items[j].writeRows {
			return items[i].writeRows > items[j].writeRows
		}
		return items[i].tableKey < items[j].tableKey
	})
	if len(items) > 5 {
		items = items[:5]
	}

	out := make([]model.ForensicsWriteStormTable, 0, len(items))
	for _, a := range items {
		share := 0.0
		if totalWrites > 0 {
			share = float64(int((float64(a.writeRows)/float64(totalWrites))*1000+0.5)) / 10
		}
		k := strings.ToLower(a.tableKey)
		surge := 1.0
		if prev := prevWrites[k]; prev > 0 {
			surge = float64(int((float64(a.writeRows)/float64(prev))*10+0.5)) / 10
		}
		out = append(out, model.ForensicsWriteStormTable{
			TableKey:      a.tableKey,
			DatabaseName:  a.dbName,
			TableName:     a.tblName,
			DominantOp:    deriveDominantOp(a.ins, a.upd, a.del, 0),
			RowsAffected:  a.writeRows,
			WriteSharePct: share,
			SurgeRatio:    surge,
		})
	}
	return out
}

func populateForensicsPayloadFromOverview(p *model.ForensicsSnapshotPayload, ov dbdiag.OverviewResult) {
	p.OverviewStatus = ov.Status
	p.ActiveSessions = ov.Locks.ActiveSessions
	p.BlockedSessions = ov.Locks.BlockedSessions
	p.MaxLockWaitMs = ov.Locks.MaxLockWaitMs
	p.MaxTrxAgeSec = ov.Locks.MaxTrxAgeSec
	p.ReplicationLagMs = ov.Replication.MaxLagMs
	p.DeadlockDelta = ov.Deadlocks.Delta

	p.Replication = model.ForensicsReplicationSummary{
		Role:                ov.Replication.Role,
		Status:              ov.Replication.Status,
		MaxLagMs:            ov.Replication.MaxLagMs,
		PGInactiveSlotCount: ov.Replication.PGInactiveSlotCount,
	}
	if ov.PGBloatAndXID != nil && ov.PGBloatAndXID.MaxXIDFreezeRatioPct != nil {
		v := *ov.PGBloatAndXID.MaxXIDFreezeRatioPct
		p.Replication.PGMaxXIDFreezeRatioPct = &v
	}

	// Aggregate session states (strictly non-SQL engine state names).
	stateCounts := make(map[string]int)
	for _, sess := range ov.Locks.Sessions {
		st := strings.TrimSpace(sess.State)
		if st == "" {
			st = strings.TrimSpace(sess.Command)
		}
		if st == "" {
			st = "unknown"
		}
		stateCounts[st]++
	}
	states := make([]model.ForensicsSessionStateItem, 0, len(stateCounts))
	for st, cnt := range stateCounts {
		states = append(states, model.ForensicsSessionStateItem{State: st, Count: cnt})
	}
	sort.Slice(states, func(i, j int) bool {
		if states[i].Count != states[j].Count {
			return states[i].Count > states[j].Count
		}
		return states[i].State < states[j].State
	})
	if len(states) > 10 {
		states = states[:10]
	}
	p.SessionStates = states

	// Extract root blockers & long transactions strictly without raw SQL.
	blockers := make([]model.ForensicsRootBlocker, 0, 8)
	longTrxs := make([]model.ForensicsLongTransaction, 0, 8)
	for _, sess := range ov.Locks.Sessions {
		if sess.IsRootBlocker || sess.BlockedCount > 0 {
			dur := sess.TimeSec
			if sess.TrxAgeSec != nil && *sess.TrxAgeSec > dur {
				dur = *sess.TrxAgeSec
			}
			blockers = append(blockers, model.ForensicsRootBlocker{
				SessionID:    sess.SessionID,
				Command:      sess.Command,
				State:        sess.State,
				DurationSec:  dur,
				BlockedCount: sess.BlockedCount,
			})
		}
		if sess.TrxAgeSec != nil && *sess.TrxAgeSec >= 10 {
			trxID := sess.SessionID
			if sess.TrxID != nil && strings.TrimSpace(*sess.TrxID) != "" {
				trxID = *sess.TrxID
			}
			st := sess.State
			if st == "" {
				st = sess.Command
			}
			longTrxs = append(longTrxs, model.ForensicsLongTransaction{
				TrxID:     trxID,
				SessionID: sess.SessionID,
				AgeSec:    *sess.TrxAgeSec,
				State:     st,
			})
		}
	}
	sort.Slice(blockers, func(i, j int) bool {
		if blockers[i].BlockedCount != blockers[j].BlockedCount {
			return blockers[i].BlockedCount > blockers[j].BlockedCount
		}
		if blockers[i].DurationSec != blockers[j].DurationSec {
			return blockers[i].DurationSec > blockers[j].DurationSec
		}
		return blockers[i].SessionID < blockers[j].SessionID
	})
	if len(blockers) > 10 {
		blockers = blockers[:10]
	}
	sort.Slice(longTrxs, func(i, j int) bool {
		if longTrxs[i].AgeSec != longTrxs[j].AgeSec {
			return longTrxs[i].AgeSec > longTrxs[j].AgeSec
		}
		return longTrxs[i].SessionID < longTrxs[j].SessionID
	})
	if len(longTrxs) > 10 {
		longTrxs = longTrxs[:10]
	}
	p.RootBlockers = blockers
	p.LongTransactions = longTrxs
}

func redactForensicsSnapshotForScopedViewer(snap *model.IncidentForensicsSnapshot) {
	if snap == nil {
		return
	}
	snap.Snapshot.SessionStates = []model.ForensicsSessionStateItem{}
	snap.Snapshot.RootBlockers = []model.ForensicsRootBlocker{}
	snap.Snapshot.LongTransactions = []model.ForensicsLongTransaction{}
}

func normalizeForensicsEngine(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case model.DBDiagEngineMySQL, "mariadb", "percona":
		return model.DBDiagEngineMySQL
	case model.DBDiagEngineTiDB:
		return model.DBDiagEngineTiDB
	case model.DBDiagEnginePostgreSQL, "postgres", "pg":
		return model.DBDiagEnginePostgreSQL
	default:
		return "unknown"
	}
}
