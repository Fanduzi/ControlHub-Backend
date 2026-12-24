package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	forensicsWorkerCount       = 4
	forensicsQueueCapacity     = 64
	forensicsCaptureTimeout    = 5 * time.Second
	forensicsPersistTimeout    = 1 * time.Second
	forensicsClaimTTL          = 8 * time.Second
	forensicsClaimWaitInterval = 40 * time.Millisecond
	forensicsCooldownDuration  = 90 * time.Second
	forensicsChangeLookback    = 24 * time.Hour
	forensicsWorkloadLookback  = 15 * time.Minute
	forensicsDefaultStopWait   = 6 * time.Second
	forensicsMaxHistoryRows    = 20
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

// ForensicsDeadlockBaseline holds the prior measurable deadlock counter
// baseline resolved from db_diagnostic_snapshots for direct capture delta computation.
type ForensicsDeadlockBaseline struct {
	Found        bool
	HasNewer     bool
	TotalCount   uint64
	StatsResetAt string
}

// ForensicsWorkerStats reports background auto-forensics queue and execution counters.
type ForensicsWorkerStats struct {
	DroppedJobs   uint64
	FailedJobs    uint64
	CompletedJobs uint64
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
	IsClone              bool
	SourceCapturedAt     *time.Time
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
	FindRecentReusableSnapshot(ctx context.Context, resourceID, targetGeneration uint64, since time.Time) (*model.IncidentForensicsSnapshot, error)
	AcquireForensicsCaptureClaim(ctx context.Context, resourceID, targetGeneration uint64, claimToken string, now time.Time, ttl time.Duration) (bool, error)
	ReleaseForensicsCaptureClaim(ctx context.Context, resourceID uint64, claimToken string) error
	GetPriorDeadlockBaseline(ctx context.Context, resourceID, targetGeneration uint64, measuredAt time.Time) (ForensicsDeadlockBaseline, error)
	GetForensicsSnapshotByID(ctx context.Context, incidentID, snapshotID uint64) (*model.IncidentForensicsSnapshot, error)
	GetLatestForensicsSnapshot(ctx context.Context, incidentID uint64) (*model.IncidentForensicsSnapshot, error)
	ListForensicsHistory(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentForensicsHistoryItem, error)
	ListForensicsSnapshots(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentForensicsSnapshot, error)
	PersistForensicsSnapshotAndTimeline(ctx context.Context, write ForensicsSnapshotWrite) (model.IncidentForensicsSnapshot, error)
	ListCorrelatedChangesForResource(ctx context.Context, resourceID uint64, since, until time.Time) ([]model.ForensicsCorrelatedChange, error)
}

type forensicsCooldownKey struct {
	resourceID       uint64
	targetGeneration uint64
}

// IncidentForensicsService orchestrates bounded non-blocking alert auto-forensics,
// cross-replica 90s per-target-generation storm cooldown deduplication,
// deterministic RCA evaluation, unified scoped read/POST projection, and
// operator-session-only manual capture.
type IncidentForensicsService struct {
	repo         IncidentForensicsRepository
	diagRepo     DBDiagnosticsRepository
	workloadRepo DBTableWorkloadRepository
	keyring      *credvault.Keyring
	collector    DBDiagCollector
	cfg          config.DBDiagnosticsConfig
	clock        Clock

	captureBudget     time.Duration
	claimWaitInterval time.Duration

	jobs         chan ForensicsCaptureJob
	lifeMu       sync.Mutex
	closed       bool
	workerCtx    context.Context
	workerCancel context.CancelFunc
	startOnce    sync.Once
	stopOnce     sync.Once
	wg           sync.WaitGroup

	droppedJobs   atomic.Uint64
	failedJobs    atomic.Uint64
	completedJobs atomic.Uint64

	mu            sync.Mutex
	cooldownCache map[forensicsCooldownKey]model.IncidentForensicsSnapshot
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
	workerCtx, workerCancel := context.WithCancel(context.Background())
	return &IncidentForensicsService{
		repo:              repo,
		diagRepo:          diagRepo,
		workloadRepo:      workloadRepo,
		keyring:           keyring,
		collector:         collector,
		cfg:               cfg,
		clock:             clock,
		captureBudget:     forensicsCaptureTimeout,
		claimWaitInterval: forensicsClaimWaitInterval,
		jobs:              make(chan ForensicsCaptureJob, forensicsQueueCapacity),
		workerCtx:         workerCtx,
		workerCancel:      workerCancel,
		cooldownCache:     make(map[forensicsCooldownKey]model.IncidentForensicsSnapshot),
	}
}

func (s *IncidentForensicsService) effectiveCaptureBudget() time.Duration {
	if s != nil && s.captureBudget > 0 {
		return s.captureBudget
	}
	return forensicsCaptureTimeout
}

func (s *IncidentForensicsService) effectiveClaimWaitInterval() time.Duration {
	if s != nil && s.claimWaitInterval > 0 {
		return s.claimWaitInterval
	}
	return forensicsClaimWaitInterval
}

// Stats returns background worker queue drop, failure, and completion counts.
func (s *IncidentForensicsService) Stats() ForensicsWorkerStats {
	if s == nil {
		return ForensicsWorkerStats{}
	}
	return ForensicsWorkerStats{
		DroppedJobs:   s.droppedJobs.Load(),
		FailedJobs:    s.failedJobs.Load(),
		CompletedJobs: s.completedJobs.Load(),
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

// Stop atomically stops accepting new background auto-forensics jobs, drains
// accepted queued jobs within ctx, and cancels in-flight captures if ctx
// expires so workers do not outlive closed server dependencies.
func (s *IncidentForensicsService) Stop(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		s.lifeMu.Lock()
		s.closed = true
		close(s.jobs)
		s.lifeMu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		s.workerCancel()
		return nil
	case <-ctx.Done():
		s.workerCancel()
		drainWait := time.NewTimer(500 * time.Millisecond)
		defer drainWait.Stop()
		select {
		case <-done:
		case <-drainWait.C:
		}
		return ctx.Err()
	}
}

// Close shuts down the background worker pool within a bounded drain timeout.
func (s *IncidentForensicsService) Close() {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), forensicsDefaultStopWait)
	defer cancel()
	_ = s.Stop(ctx)
}

// EnqueueAutoCapture enqueues one non-blocking background auto-forensics job.
// Admission is synchronized with Stop so jobs are never silently accepted after
// shutdown begins; queue-full or post-shutdown drops increment DroppedJobs.
func (s *IncidentForensicsService) EnqueueAutoCapture(job ForensicsCaptureJob) bool {
	if s == nil || job.IncidentID == 0 || job.ResourceID == 0 {
		return false
	}
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closed {
		s.droppedJobs.Add(1)
		return false
	}
	select {
	case s.jobs <- job:
		return true
	default:
		s.droppedJobs.Add(1)
		return false
	}
}

func (s *IncidentForensicsService) workerLoop() {
	defer s.wg.Done()
	for job := range s.jobs {
		if s.workerCtx.Err() != nil {
			s.droppedJobs.Add(1)
			continue
		}
		// Execute each capture with an unrestricted background scope for the
		// specific database CI (unified read/POST projection protects callers).
		ctx := model.WithAccessScope(s.workerCtx, model.UnrestrictedAccessScope())
		if _, _, err := s.captureForIncident(ctx, job, nil, false); err != nil {
			s.failedJobs.Add(1)
		} else {
			s.completedJobs.Add(1)
		}
	}
}

func (s *IncidentForensicsService) dsnPolicy() dbdiag.DSNPolicy {
	return dbdiag.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		MaxTimeout:      s.effectiveCaptureBudget(),
	}
}

// GetIncidentForensics serves GET /incidents/{id}/forensics with live
// AccessScope 404 isolation, fail-closed production MFA, full redaction when
// resourceRestricted == true, unified deep-copy projection for latest and
// history, and optional specific snapshotId selection.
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

	scope, hasScope := model.AccessScopeFromContext(ctx)
	needsProjection := wholeInstanceRedacted || (hasScope && scope.IsRestricted())

	if needsProjection {
		fullHistory, err := s.repo.ListForensicsSnapshots(ctx, inc.ID, forensicsMaxHistoryRows)
		if err != nil {
			return model.IncidentForensicsResponse{}, err
		}
		history := make([]model.IncidentForensicsHistoryItem, 0, len(fullHistory))
		for _, snap := range fullHistory {
			projected := s.projectForensicsSnapshotForCaller(ctx, snap, inc.ResourceID, wholeInstanceRedacted)
			history = append(history, historyItemFromSnapshot(projected))
		}
		resp.History = history
	} else {
		history, err := s.repo.ListForensicsHistory(ctx, inc.ID, forensicsMaxHistoryRows)
		if err != nil {
			return model.IncidentForensicsResponse{}, err
		}
		if history == nil {
			history = []model.IncidentForensicsHistoryItem{}
		}
		resp.History = history
	}

	if inc.ResourceID != nil && *inc.ResourceID > 0 {
		resp.CooldownRemainingSec = s.computeCooldownRemainingSec(ctx, *inc.ResourceID, 0, s.clock.Now().UTC())
	}

	if selected != nil {
		projected := s.projectForensicsSnapshotForCaller(ctx, *selected, inc.ResourceID, wholeInstanceRedacted)
		resp.Latest = &projected
	}

	return resp, nil
}

// CaptureManual executes POST /incidents/{id}/forensics/capture strictly for a
// fresh non-viewer Operator Session. Returns reusedExisting=true during the 90s
// cooldown window (HTTP 200) or a newly captured snapshot (HTTP 201), always
// passing the returned snapshot through the unified scoped projection.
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

	wholeInstanceRedacted := !canViewWholeInstanceSessionDetail(actor)
	projected := s.projectForensicsSnapshotForCaller(ctx, snap, inc.ResourceID, wholeInstanceRedacted)

	var gen uint64
	if snap.TargetGeneration != nil {
		gen = *snap.TargetGeneration
	}
	rem := s.computeCooldownRemainingSec(ctx, *inc.ResourceID, gen, s.clock.Now().UTC())
	if !reused && (snap.CaptureStatus == model.ForensicsStatusSucceeded || snap.CaptureStatus == model.ForensicsStatusPartial) && rem == 0 {
		rem = int(forensicsCooldownDuration.Seconds())
	}
	return model.IncidentForensicsCaptureResponse{
		Snapshot:             projected,
		ReusedExisting:       reused,
		CooldownRemainingSec: rem,
	}, nil
}

func historyItemFromSnapshot(s model.IncidentForensicsSnapshot) model.IncidentForensicsHistoryItem {
	var codePtr *string
	if s.PrimaryRootCauseCode != nil {
		v := *s.PrimaryRootCauseCode
		codePtr = &v
	}
	return model.IncidentForensicsHistoryItem{
		ID:                   s.ID,
		TriggerSource:        s.TriggerSource,
		CaptureStatus:        s.CaptureStatus,
		CapturedAt:           s.CapturedAt,
		CaptureDurationMs:    s.CaptureDurationMs,
		SummaryHeadline:      s.SummaryHeadline,
		PrimaryRootCauseCode: codePtr,
		PrimaryConfidence:    s.PrimaryConfidence,
	}
}

// projectForensicsSnapshotForCaller is the SINGLE unified projection applied to
// GET /incidents/{id}/forensics (both latest and history) AND POST
// /incidents/{id}/forensics/capture (fresh and cooldown-reused). It always deep-
// copies the snapshot, intersects stored correlatedChanges with the caller's
// live AccessScope, strips whole-instance session/blocker/trx details when
// wholeInstanceRedacted is true, and regenerates RCA conclusions & headline
// whenever any evidence was redacted or filtered.
func (s *IncidentForensicsService) projectForensicsSnapshotForCaller(
	ctx context.Context,
	snap model.IncidentForensicsSnapshot,
	resourceID *uint64,
	wholeInstanceRedacted bool,
) model.IncidentForensicsSnapshot {
	cp := deepCopyForensicsSnapshot(snap)

	resID := resourceID
	if (resID == nil || *resID == 0) && cp.ResourceID != nil && *cp.ResourceID > 0 {
		resID = cp.ResourceID
	}

	changesFiltered := false
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() && len(cp.Snapshot.CorrelatedChanges) > 0 {
		if resID != nil && *resID > 0 {
			liveVisible, err := s.repo.ListCorrelatedChangesForResource(ctx, *resID, cp.CapturedAt.Add(-forensicsChangeLookback), cp.CapturedAt)
			if err != nil {
				// Fail closed on scope-filtered correlation query error.
				cp.Snapshot.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
				changesFiltered = true
			} else {
				allowed := make(map[string]struct{}, len(liveVisible))
				for _, ch := range liveVisible {
					allowed[ch.Kind+":"+strconv.FormatUint(ch.ID, 10)] = struct{}{}
				}
				filtered := make([]model.ForensicsCorrelatedChange, 0, len(cp.Snapshot.CorrelatedChanges))
				for _, stored := range cp.Snapshot.CorrelatedChanges {
					if _, ok := allowed[stored.Kind+":"+strconv.FormatUint(stored.ID, 10)]; ok {
						filtered = append(filtered, stored)
					}
				}
				if len(filtered) != len(cp.Snapshot.CorrelatedChanges) {
					changesFiltered = true
				}
				cp.Snapshot.CorrelatedChanges = filtered
			}
		} else {
			cp.Snapshot.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
			changesFiltered = true
		}
	}

	if wholeInstanceRedacted {
		cp.Snapshot.SessionStates = []model.ForensicsSessionStateItem{}
		cp.Snapshot.RootBlockers = []model.ForensicsRootBlocker{}
		cp.Snapshot.LongTransactions = []model.ForensicsLongTransaction{}
	}

	if wholeInstanceRedacted || changesFiltered {
		var origIncomplete *model.ForensicsRCAConclusion
		for i := range cp.RCAConclusions {
			if cp.RCAConclusions[i].Code == model.ForensicsRCATelemetryIncomplete {
				c := deepCopyRCAConclusion(cp.RCAConclusions[i])
				origIncomplete = &c
				break
			}
		}

		errSum := ""
		if cp.ErrorSummary != nil {
			errSum = *cp.ErrorSummary
		}
		rca := EvaluateDeterministicForensicsRCA(ForensicsRCAInput{
			ResourceID:    resID,
			Engine:        cp.Engine,
			CaptureStatus: cp.CaptureStatus,
			CapturedAt:    cp.CapturedAt,
			ErrorSummary:  errSum,
			Payload:       cp.Snapshot,
		})
		// Preserve non-sensitive panel gap details from original telemetry_incomplete if present.
		if origIncomplete != nil {
			foundIdx := -1
			for i := range rca.Conclusions {
				if rca.Conclusions[i].Code == model.ForensicsRCATelemetryIncomplete {
					foundIdx = i
					break
				}
			}
			if foundIdx >= 0 {
				rca.Conclusions[foundIdx] = *origIncomplete
			} else {
				rca.Conclusions = append(rca.Conclusions, *origIncomplete)
				if rca.PrimaryRootCauseCode == nil {
					code := origIncomplete.Code
					rca.PrimaryRootCauseCode = &code
					rca.PrimaryConfidence = origIncomplete.Confidence
					rca.SummaryHeadline = buildForensicsHeadline(*origIncomplete, cp.Snapshot)
				}
			}
		}
		cp.RCAConclusions = rca.Conclusions
		cp.SummaryHeadline = rca.SummaryHeadline
		cp.PrimaryRootCauseCode = rca.PrimaryRootCauseCode
		cp.PrimaryConfidence = rca.PrimaryConfidence
	}

	return cp
}

func deepCopyForensicsSnapshot(s model.IncidentForensicsSnapshot) model.IncidentForensicsSnapshot {
	cp := s
	cp.AlertID = cloneUint64Ptr(s.AlertID)
	cp.ResourceID = cloneUint64Ptr(s.ResourceID)
	cp.TargetGeneration = cloneUint64Ptr(s.TargetGeneration)
	cp.SourceCapturedAt = cloneTimePtr(s.SourceCapturedAt)
	cp.PrimaryRootCauseCode = cloneStringPtr(s.PrimaryRootCauseCode)
	cp.ErrorCode = cloneStringPtr(s.ErrorCode)
	cp.ErrorSummary = cloneStringPtr(s.ErrorSummary)
	cp.CreatedByUserID = cloneUint64Ptr(s.CreatedByUserID)
	if s.RCAConclusions != nil {
		cp.RCAConclusions = make([]model.ForensicsRCAConclusion, len(s.RCAConclusions))
		for i := range s.RCAConclusions {
			cp.RCAConclusions[i] = deepCopyRCAConclusion(s.RCAConclusions[i])
		}
	} else {
		cp.RCAConclusions = []model.ForensicsRCAConclusion{}
	}
	cp.Snapshot = deepCopyForensicsPayload(s.Snapshot)
	return cp
}

func deepCopyRCAConclusion(c model.ForensicsRCAConclusion) model.ForensicsRCAConclusion {
	cp := c
	if c.Evidence != nil {
		cp.Evidence = make([]model.ForensicsRCAEvidence, len(c.Evidence))
		copy(cp.Evidence, c.Evidence)
	} else {
		cp.Evidence = []model.ForensicsRCAEvidence{}
	}
	return cp
}

func deepCopyForensicsPayload(p model.ForensicsSnapshotPayload) model.ForensicsSnapshotPayload {
	cp := p
	cp.ActiveSessions = cloneUint64Ptr(p.ActiveSessions)
	cp.BlockedSessions = cloneUint64Ptr(p.BlockedSessions)
	cp.MaxLockWaitMs = cloneUint64Ptr(p.MaxLockWaitMs)
	cp.MaxTrxAgeSec = cloneUint64Ptr(p.MaxTrxAgeSec)
	cp.ReplicationLagMs = cloneInt64Ptr(p.ReplicationLagMs)
	cp.DeadlockDelta = cloneUint64Ptr(p.DeadlockDelta)
	cp.Replication = model.ForensicsReplicationSummary{
		Role:                   p.Replication.Role,
		Status:                 p.Replication.Status,
		MaxLagMs:               cloneInt64Ptr(p.Replication.MaxLagMs),
		PGInactiveSlotCount:    cloneUint64Ptr(p.Replication.PGInactiveSlotCount),
		PGMaxXIDFreezeRatioPct: cloneFloat64Ptr(p.Replication.PGMaxXIDFreezeRatioPct),
	}
	if p.SessionStates != nil {
		cp.SessionStates = make([]model.ForensicsSessionStateItem, len(p.SessionStates))
		copy(cp.SessionStates, p.SessionStates)
	} else {
		cp.SessionStates = []model.ForensicsSessionStateItem{}
	}
	if p.RootBlockers != nil {
		cp.RootBlockers = make([]model.ForensicsRootBlocker, len(p.RootBlockers))
		for i := range p.RootBlockers {
			cp.RootBlockers[i] = p.RootBlockers[i]
			cp.RootBlockers[i].SQLDigestText = cloneStringPtr(p.RootBlockers[i].SQLDigestText)
		}
	} else {
		cp.RootBlockers = []model.ForensicsRootBlocker{}
	}
	if p.LongTransactions != nil {
		cp.LongTransactions = make([]model.ForensicsLongTransaction, len(p.LongTransactions))
		for i := range p.LongTransactions {
			cp.LongTransactions[i] = p.LongTransactions[i]
			cp.LongTransactions[i].SQLDigestText = cloneStringPtr(p.LongTransactions[i].SQLDigestText)
		}
	} else {
		cp.LongTransactions = []model.ForensicsLongTransaction{}
	}
	if p.WriteStormTables != nil {
		cp.WriteStormTables = make([]model.ForensicsWriteStormTable, len(p.WriteStormTables))
		for i := range p.WriteStormTables {
			cp.WriteStormTables[i] = p.WriteStormTables[i]
			cp.WriteStormTables[i].SurgeRatio = cloneFloat64Ptr(p.WriteStormTables[i].SurgeRatio)
		}
	} else {
		cp.WriteStormTables = []model.ForensicsWriteStormTable{}
	}
	if p.CorrelatedChanges != nil {
		cp.CorrelatedChanges = make([]model.ForensicsCorrelatedChange, len(p.CorrelatedChanges))
		copy(cp.CorrelatedChanges, p.CorrelatedChanges)
	} else {
		cp.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
	}
	return cp
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func effectiveSourceCapturedAt(snap model.IncidentForensicsSnapshot) time.Time {
	if snap.SourceCapturedAt != nil && !snap.SourceCapturedAt.IsZero() {
		return snap.SourceCapturedAt.UTC()
	}
	return snap.CapturedAt.UTC()
}

func (s *IncidentForensicsService) computeCooldownRemainingSec(ctx context.Context, resourceID, targetGeneration uint64, now time.Time) int {
	gen := targetGeneration
	if gen == 0 && s.diagRepo != nil && resourceID > 0 {
		if st, err := s.diagRepo.GetTargetWithLiveStateByResourceID(ctx, resourceID); err == nil && st != nil && st.Target.Enabled {
			gen = st.Target.TargetGeneration
		}
	}
	if gen == 0 {
		return 0
	}
	since := now.Add(-forensicsCooldownDuration)
	if cached, ok := s.getCachedReusable(resourceID, gen, since); ok {
		rem := int(mathCeilSeconds(forensicsCooldownDuration - now.Sub(effectiveSourceCapturedAt(cached))))
		if rem > 0 {
			return rem
		}
	}
	if recent, err := s.repo.FindRecentReusableSnapshot(ctx, resourceID, gen, since); err == nil && recent != nil && !recent.IsClone {
		rem := int(mathCeilSeconds(forensicsCooldownDuration - now.Sub(effectiveSourceCapturedAt(*recent))))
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

func (s *IncidentForensicsService) getCachedReusable(resourceID, targetGeneration uint64, since time.Time) (model.IncidentForensicsSnapshot, bool) {
	if resourceID == 0 || targetGeneration == 0 {
		return model.IncidentForensicsSnapshot{}, false
	}
	key := forensicsCooldownKey{resourceID: resourceID, targetGeneration: targetGeneration}
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.cooldownCache[key]
	if !ok {
		return model.IncidentForensicsSnapshot{}, false
	}
	if cached.IsClone || effectiveSourceCapturedAt(cached).Before(since) {
		delete(s.cooldownCache, key)
		return model.IncidentForensicsSnapshot{}, false
	}
	return deepCopyForensicsSnapshot(cached), true
}

func (s *IncidentForensicsService) putCachedReusable(resourceID, targetGeneration uint64, snap model.IncidentForensicsSnapshot) {
	if resourceID == 0 || targetGeneration == 0 || snap.IsClone {
		return
	}
	if snap.CaptureStatus != model.ForensicsStatusSucceeded && snap.CaptureStatus != model.ForensicsStatusPartial {
		return
	}
	key := forensicsCooldownKey{resourceID: resourceID, targetGeneration: targetGeneration}
	s.mu.Lock()
	s.cooldownCache[key] = deepCopyForensicsSnapshot(snap)
	s.mu.Unlock()
}

func forensicsCooldownBucketKey(resourceID, targetGeneration uint64, now time.Time) string {
	bucket := now.UTC().Unix() / int64(forensicsCooldownDuration.Seconds())
	return fmt.Sprintf("res:%d:gen:%d:%d", resourceID, targetGeneration, bucket)
}

func generateForensicsClaimToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("claim-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func isForensicsBudgetTimeout(err error, budgetCtx, parentCtx context.Context) bool {
	if parentCtx.Err() != nil {
		return errors.Is(parentCtx.Err(), context.DeadlineExceeded)
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(budgetCtx.Err(), context.DeadlineExceeded)
}

// captureForIncident runs the bounded forensics capture pipeline under ONE
// single 5s total capture budget (plus a bounded 1s persist reserve):
//  1. Resolves live database_instance CI and live target binding + generation FIRST.
//  2. Checks generation-scoped non-clone 90s cooldown reuse & acquires an atomic
//     cross-replica capture claim before probing so sibling replicas never stampede.
//  3. Reuses pre-collected overview from sweepOneTarget if provided, or executes
//     a bounded read-only probe sharing the remaining capture budget.
//  4. Computes generation-aware reset-safe live deadlock delta on direct captures.
//  5. Loads recent 15m write-storm tables + 24h correlated changes.
//  6. Runs the 9-rule deterministic RCA engine and persists snapshot + neutral timeline.
func (s *IncidentForensicsService) captureForIncident(
	ctx context.Context,
	job ForensicsCaptureJob,
	createdByUserID *uint64,
	isManual bool,
) (model.IncidentForensicsSnapshot, bool, error) {
	startWall := time.Now()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	resID := job.ResourceID

	budgetCtx, budgetCancel := context.WithTimeout(ctx, s.effectiveCaptureBudget())
	defer budgetCancel()

	newPersistCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), forensicsPersistTimeout)
	}

	payload := model.ForensicsSnapshotPayload{
		OverviewStatus:    model.DBDiagStatusUnreachable,
		SessionStates:     []model.ForensicsSessionStateItem{},
		RootBlockers:      []model.ForensicsRootBlocker{},
		LongTransactions:  []model.ForensicsLongTransaction{},
		Replication:       model.ForensicsReplicationSummary{Role: model.DBDiagRoleUnknown, Status: model.DBDiagCapUnknown},
		WriteStormTables:  []model.ForensicsWriteStormTable{},
		CorrelatedChanges: []model.ForensicsCorrelatedChange{},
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
		var genVal uint64
		if targetGen != nil {
			genVal = *targetGen
		}
		sourceAt := now
		pCtx, pCancel := newPersistCtx()
		defer pCancel()
		persisted, err := s.repo.PersistForensicsSnapshotAndTimeline(pCtx, ForensicsSnapshotWrite{
			IncidentID:           job.IncidentID,
			AlertID:              job.AlertID,
			ResourceID:           &resID,
			TargetGeneration:     targetGen,
			Engine:               engine,
			TriggerSource:        job.TriggerSource,
			CaptureStatus:        captureStatus,
			CapturedAt:           now,
			IsClone:              false,
			SourceCapturedAt:     &sourceAt,
			CaptureDurationMs:    durMs,
			CooldownBucketKey:    forensicsCooldownBucketKey(resID, genVal, now),
			SummaryHeadline:      rca.SummaryHeadline,
			PrimaryRootCauseCode: rca.PrimaryRootCauseCode,
			PrimaryConfidence:    rca.PrimaryConfidence,
			RCAConclusions:       rca.Conclusions,
			Snapshot:             payload,
			ErrorCode:            errCode,
			ErrorSummary:         errSummary,
			CreatedByUserID:      createdByUserID,
		})
		if err == nil && genVal > 0 {
			s.putCachedReusable(resID, genVal, persisted)
		}
		return persisted, false, err
	}

	finalizeTimeout := func() (model.IncidentForensicsSnapshot, bool, error) {
		captureStatus = model.ForensicsStatusTimeout
		ec := "db_diag_unreachable"
		es := "Forensics capture exceeded the 5s total budget."
		errCode, errSummary = &ec, &es
		return finalize()
	}

	// Step 1: Verify live database_instance CI and live target binding + generation FIRST.
	var live *DBDiagLiveResourceInfo
	var state *DBDiagTargetWithLiveState
	if job.PreCollectedTarget != nil {
		state = job.PreCollectedTarget
		cp := job.PreCollectedTarget.Live
		live = &cp
	} else if s.diagRepo != nil {
		var err error
		live, err = s.diagRepo.GetLiveResourceInfo(budgetCtx, resID)
		if err != nil {
			if isForensicsBudgetTimeout(err, budgetCtx, ctx) {
				return finalizeTimeout()
			}
			return model.IncidentForensicsSnapshot{}, false, err
		}
		if live == nil || live.Archived || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
			if !isManual {
				// Auto-forensics silently skips non-database CIs (e.g. service/host alerts).
				return model.IncidentForensicsSnapshot{}, false, nil
			}
			return model.IncidentForensicsSnapshot{}, false, fmt.Errorf("%w: resource is not an active database_instance", ErrValidationFailed)
		}
		// Distinguish genuine missing target (nil, nil) from metadata DB read errors (Finding #16).
		var stateErr error
		state, stateErr = s.diagRepo.GetTargetWithLiveStateByResourceID(budgetCtx, resID)
		if stateErr != nil {
			if isForensicsBudgetTimeout(stateErr, budgetCtx, ctx) {
				if live != nil {
					engine = normalizeForensicsEngine(live.ProfileEngine)
				}
				return finalizeTimeout()
			}
			return model.IncidentForensicsSnapshot{}, false, fmt.Errorf("lookup diagnostic target state: %w", stateErr)
		}
	}

	loadCorrelatedChanges := func() {
		if budgetCtx.Err() != nil {
			return
		}
		// Store full correlated changes on the immutable snapshot; read/POST
		// projection intersects with each caller's live AccessScope.
		unrestrictedCtx := model.WithAccessScope(budgetCtx, model.UnrestrictedAccessScope())
		changes, cErr := s.repo.ListCorrelatedChangesForResource(unrestrictedCtx, resID, now.Add(-forensicsChangeLookback), now)
		if cErr == nil && changes != nil {
			payload.CorrelatedChanges = changes
		}
	}

	if state == nil || state.OutOfScope || !state.Target.Enabled {
		loadCorrelatedChanges()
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
		loadCorrelatedChanges()
		captureStatus = model.ForensicsStatusDrift
		ec := "db_diag_target_drift"
		es := "Diagnostic target host/port drifted from live CMDB profile."
		errCode, errSummary = &ec, &es
		return finalize()
	}

	// Step 2: Generation-scoped non-clone 90s storm cooldown + atomic cross-replica claim.
	if job.PreCollectedOverview == nil {
		tryReuse := func() (*model.IncidentForensicsSnapshot, bool, error) {
			checkNow := s.clock.Now().UTC().Truncate(time.Microsecond)
			since := checkNow.Add(-forensicsCooldownDuration)
			var reusable *model.IncidentForensicsSnapshot
			if cached, ok := s.getCachedReusable(resID, genCopy, since); ok {
				reusable = &cached
			} else {
				dbSnap, err := s.repo.FindRecentReusableSnapshot(budgetCtx, resID, genCopy, since)
				if err != nil {
					return nil, false, err
				}
				if dbSnap != nil && !dbSnap.IsClone {
					reusable = dbSnap
					s.putCachedReusable(resID, genCopy, *dbSnap)
				}
			}
			if reusable == nil {
				return nil, false, nil
			}
			if isManual && reusable.IncidentID == job.IncidentID {
				cp := deepCopyForensicsSnapshot(*reusable)
				return &cp, true, nil
			}
			origSourceAt := effectiveSourceCapturedAt(*reusable)
			clonedPayload := deepCopyForensicsPayload(reusable.Snapshot)
			clonedPayload.CooldownReused = true
			pCtx, pCancel := newPersistCtx()
			defer pCancel()
			persisted, err := s.repo.PersistForensicsSnapshotAndTimeline(pCtx, ForensicsSnapshotWrite{
				IncidentID:           job.IncidentID,
				AlertID:              job.AlertID,
				ResourceID:           &resID,
				TargetGeneration:     targetGen,
				Engine:               reusable.Engine,
				TriggerSource:        job.TriggerSource,
				CaptureStatus:        reusable.CaptureStatus,
				CapturedAt:           checkNow,
				IsClone:              true,
				SourceCapturedAt:     &origSourceAt,
				CaptureDurationMs:    uint64(time.Since(startWall).Milliseconds()),
				CooldownBucketKey:    forensicsCooldownBucketKey(resID, genCopy, checkNow),
				SummaryHeadline:      reusable.SummaryHeadline,
				PrimaryRootCauseCode: reusable.PrimaryRootCauseCode,
				PrimaryConfidence:    reusable.PrimaryConfidence,
				RCAConclusions:       reusable.RCAConclusions,
				Snapshot:             clonedPayload,
				ErrorCode:            reusable.ErrorCode,
				ErrorSummary:         reusable.ErrorSummary,
				CreatedByUserID:      createdByUserID,
			})
			if err != nil {
				return nil, false, err
			}
			return &persisted, true, nil
		}

		if reusedSnap, ok, err := tryReuse(); err != nil {
			if isForensicsBudgetTimeout(err, budgetCtx, ctx) {
				return finalizeTimeout()
			}
			return model.IncidentForensicsSnapshot{}, false, err
		} else if ok {
			return *reusedSnap, true, nil
		}

		// Acquire a short atomic shared claim per (resource_id, target_generation)
		// BEFORE decrypting credentials or touching the target database.
		claimToken := generateForensicsClaimToken()
		var releaseClaim func()
		for {
			acquired, claimErr := s.repo.AcquireForensicsCaptureClaim(budgetCtx, resID, genCopy, claimToken, s.clock.Now().UTC(), forensicsClaimTTL)
			if claimErr != nil {
				if isForensicsBudgetTimeout(claimErr, budgetCtx, ctx) {
					return finalizeTimeout()
				}
				return model.IncidentForensicsSnapshot{}, false, fmt.Errorf("acquire forensics capture claim: %w", claimErr)
			}
			if acquired {
				releaseClaim = func() {
					rCtx, rCancel := context.WithTimeout(context.Background(), forensicsPersistTimeout)
					defer rCancel()
					_ = s.repo.ReleaseForensicsCaptureClaim(rCtx, resID, claimToken)
				}
				// Re-check reusable snapshot once after winning claim to handle
				// a peer replica that committed and released right before us.
				if reusedSnap, ok, err := tryReuse(); err != nil {
					releaseClaim()
					if isForensicsBudgetTimeout(err, budgetCtx, ctx) {
						return finalizeTimeout()
					}
					return model.IncidentForensicsSnapshot{}, false, err
				} else if ok {
					releaseClaim()
					return *reusedSnap, true, nil
				}
				break
			}

			// Another replica is actively probing this exact (resource, generation).
			// Wait briefly and reuse its persisted result instead of double-probing.
			if reusedSnap, ok, err := tryReuse(); err != nil {
				if isForensicsBudgetTimeout(err, budgetCtx, ctx) {
					return finalizeTimeout()
				}
				return model.IncidentForensicsSnapshot{}, false, err
			} else if ok {
				return *reusedSnap, true, nil
			}

			waitTimer := time.NewTimer(s.effectiveClaimWaitInterval())
			select {
			case <-budgetCtx.Done():
				waitTimer.Stop()
				if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return model.IncidentForensicsSnapshot{}, false, ctx.Err()
				}
				return finalizeTimeout()
			case <-waitTimer.C:
			}
		}
		if releaseClaim != nil {
			defer releaseClaim()
		}
	}

	if budgetCtx.Err() != nil {
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return model.IncidentForensicsSnapshot{}, false, ctx.Err()
		}
		return finalizeTimeout()
	}

	loadCorrelatedChanges()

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
		dsn, decErr := s.keyring.DecryptContext(budgetCtx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
		if decErr != nil {
			if isForensicsBudgetTimeout(decErr, budgetCtx, ctx) {
				return finalizeTimeout()
			}
			captureStatus = model.ForensicsStatusUnreachable
			ec := "db_diag_unreachable"
			es := "Failed to decrypt diagnostic credential."
			errCode, errSummary = &ec, &es
			return finalize()
		}
		pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
		opts := dbdiag.CollectOptions{
			TiCDCConfig:            state.Target.TiCDCConfig,
			BinlogServerConfig:     state.Target.BinlogServerConfig,
			TiCDCBearerToken:       s.cfg.TiCDCBearerToken,
			BinlogServerAuthToken:  s.cfg.BinlogServerAuthToken,
			BinlogServerAuthHeader: s.cfg.BinlogServerAuthHeader,
		}
		var collectErr error
		ov, collectErr = s.collector.CollectOverview(budgetCtx, state.Target.Engine, dsn, s.dsnPolicy(), pin, state.Target.Thresholds, opts)
		timedOut := isForensicsBudgetTimeout(collectErr, budgetCtx, ctx)
		if collectErr != nil {
			switch {
			case timedOut:
				captureStatus = model.ForensicsStatusTimeout
				ec := "db_diag_unreachable"
				es := "Forensics read-only probe timed out within the 5s capture budget."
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
			// Enrich with recent write-storm tables only while capture budget remains.
			if budgetCtx.Err() == nil {
				payload.WriteStormTables = s.loadRecentWriteStormTables(budgetCtx, resID, genCopy, now)
			}
			return finalize()
		}

		// Direct alert and manual captures compute generation-aware reset-safe
		// live deadlock delta against the prior db_diagnostic_snapshots baseline
		// so the deadlock_burst RCA rule fires accurately (Finding #7).
		if ov.Deadlocks.Delta == nil && ov.Deadlocks.TotalCount != nil && budgetCtx.Err() == nil {
			measuredAt := now
			if ov.Deadlocks.MeasuredAt != nil && !ov.Deadlocks.MeasuredAt.IsZero() {
				measuredAt = ov.Deadlocks.MeasuredAt.UTC().Truncate(time.Microsecond)
			} else if !ov.CapturedAt.IsZero() {
				measuredAt = ov.CapturedAt.UTC().Truncate(time.Microsecond)
			}
			if base, bErr := s.repo.GetPriorDeadlockBaseline(budgetCtx, resID, genCopy, measuredAt); bErr == nil && base.Found && !base.HasNewer {
				curResetStr := ""
				if ov.Deadlocks.StatsResetAt != nil && !ov.Deadlocks.StatsResetAt.IsZero() {
					curResetStr = FormatDBDiagMeasuredAt(*ov.Deadlocks.StatsResetAt)
				}
				if curResetStr == base.StatsResetAt && *ov.Deadlocks.TotalCount >= base.TotalCount {
					d := *ov.Deadlocks.TotalCount - base.TotalCount
					ov.Deadlocks.Delta = &d
				}
			}
		}
	}

	capsCopy := ov.Capabilities
	capsPtr = &capsCopy
	populateForensicsPayloadFromOverview(&payload, ov)
	if budgetCtx.Err() == nil {
		payload.WriteStormTables = s.loadRecentWriteStormTables(budgetCtx, resID, genCopy, now)
	}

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
	curRows, _, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, resourceID, targetGeneration, from, now, "")
	if err != nil || len(curRows) == 0 {
		return []model.ForensicsWriteStormTable{}
	}
	prevRows, _, _ := s.workloadRepo.ListTableWorkloadSnapshots(ctx, resourceID, targetGeneration, prevFrom, from.Add(-time.Microsecond), "")

	// Preserve exact physical identifier case matching utf8mb4_0900_bin storage.
	prevWrites := make(map[string]uint64)
	for _, r := range prevRows {
		k := model.FormatTableKey(r.DatabaseName, r.TableName)
		ext := extractRowOpMetrics(r, model.DBWorkloadOpWrite)
		prevWrites[k] += ext.writeRows
	}

	type wAgg struct {
		tableKey, dbName, tblName string
		ins, upd, del, writeRows  uint64
	}
	byTbl := make(map[string]*wAgg)
	var totalWrites uint64
	for _, r := range curRows {
		tk := model.FormatTableKey(r.DatabaseName, r.TableName)
		a, ok := byTbl[tk]
		if !ok {
			a = &wAgg{tableKey: tk, dbName: r.DatabaseName, tblName: r.TableName}
			byTbl[tk] = a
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
		ext := extractRowOpMetrics(r, model.DBWorkloadOpWrite)
		a.writeRows += ext.writeRows
		totalWrites += ext.writeRows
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
			share = math.Round((float64(a.writeRows)/float64(totalWrites))*1000) / 10
		}
		var surgePtr *float64
		if prev := prevWrites[a.tableKey]; prev > 0 {
			v := math.Round((float64(a.writeRows)/float64(prev))*10) / 10
			surgePtr = &v
		}
		out = append(out, model.ForensicsWriteStormTable{
			TableKey:      a.tableKey,
			DatabaseName:  a.dbName,
			TableName:     a.tblName,
			DominantOp:    deriveDominantOp(a.ins, a.upd, a.del, 0),
			RowsAffected:  a.writeRows,
			WriteSharePct: share,
			SurgeRatio:    surgePtr,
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

	// Preserve IsRootBlocker so true root blockers strictly outrank blocked
	// intermediaries even when an intermediary has a higher direct BlockedCount.
	hasExplicitRoot := false
	for _, sess := range ov.Locks.Sessions {
		if sess.IsRootBlocker {
			hasExplicitRoot = true
			break
		}
	}
	type rankedBlocker struct {
		item   model.ForensicsRootBlocker
		isRoot bool
	}
	blockerCandidates := make([]rankedBlocker, 0, 8)
	longTrxs := make([]model.ForensicsLongTransaction, 0, 8)
	for _, sess := range ov.Locks.Sessions {
		if sess.IsRootBlocker || (!hasExplicitRoot && sess.BlockedCount > 0) {
			dur := sess.TimeSec
			if sess.TrxAgeSec != nil && *sess.TrxAgeSec > dur {
				dur = *sess.TrxAgeSec
			}
			blockerCandidates = append(blockerCandidates, rankedBlocker{
				isRoot: sess.IsRootBlocker,
				item: model.ForensicsRootBlocker{
					SessionID:    sess.SessionID,
					Command:      sess.Command,
					State:        sess.State,
					DurationSec:  dur,
					BlockedCount: sess.BlockedCount,
				},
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
	sort.Slice(blockerCandidates, func(i, j int) bool {
		if blockerCandidates[i].isRoot != blockerCandidates[j].isRoot {
			return blockerCandidates[i].isRoot
		}
		if blockerCandidates[i].item.BlockedCount != blockerCandidates[j].item.BlockedCount {
			return blockerCandidates[i].item.BlockedCount > blockerCandidates[j].item.BlockedCount
		}
		if blockerCandidates[i].item.DurationSec != blockerCandidates[j].item.DurationSec {
			return blockerCandidates[i].item.DurationSec > blockerCandidates[j].item.DurationSec
		}
		return blockerCandidates[i].item.SessionID < blockerCandidates[j].item.SessionID
	})
	if len(blockerCandidates) > 10 {
		blockerCandidates = blockerCandidates[:10]
	}
	blockers := make([]model.ForensicsRootBlocker, 0, len(blockerCandidates))
	for _, c := range blockerCandidates {
		blockers = append(blockers, c.item)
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
