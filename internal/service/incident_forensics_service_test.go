package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fixedForensicsClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedForensicsClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedForensicsClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

type fakeForensicsClaim struct {
	gen       uint64
	token     string
	expiresAt time.Time
}

type fakeForensicsRepo struct {
	mu                  sync.Mutex
	inc                 *model.Incident
	resSummary          *model.IncidentResourceSummary
	snapshots           map[uint64]model.IncidentForensicsSnapshot
	snapshotOrder       []uint64
	latestByIncident    map[uint64]uint64
	correlatedChanges   []model.ForensicsCorrelatedChange
	scopedChanges       []model.ForensicsCorrelatedChange
	useScopedChanges    bool
	persistedWrites     []ForensicsSnapshotWrite
	claims              map[uint64]fakeForensicsClaim
	deadlockBaseline    ForensicsDeadlockBaseline
	deadlockBaselineErr error
	nextID              uint64
}

func newFakeForensicsRepo() *fakeForensicsRepo {
	return &fakeForensicsRepo{
		snapshots:        make(map[uint64]model.IncidentForensicsSnapshot),
		latestByIncident: make(map[uint64]uint64),
		claims:           make(map[uint64]fakeForensicsClaim),
		nextID:           100,
	}
}

func (f *fakeForensicsRepo) GetIncidentForForensics(_ context.Context, incidentID uint64) (*model.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inc == nil || f.inc.ID != incidentID {
		return nil, ErrIncidentNotFound
	}
	cp := *f.inc
	return &cp, nil
}

func (f *fakeForensicsRepo) GetIncidentResourceSummary(_ context.Context, resourceID uint64) (*model.IncidentResourceSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resSummary == nil || f.resSummary.ID != resourceID {
		return nil, nil
	}
	cp := *f.resSummary
	return &cp, nil
}

func (f *fakeForensicsRepo) FindRecentReusableSnapshot(_ context.Context, resourceID, targetGeneration uint64, since time.Time) (*model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *model.IncidentForensicsSnapshot
	for _, id := range f.snapshotOrder {
		s := f.snapshots[id]
		if s.IsClone || s.ResourceID == nil || *s.ResourceID != resourceID {
			continue
		}
		if s.TargetGeneration == nil || *s.TargetGeneration != targetGeneration {
			continue
		}
		if s.CaptureStatus != model.ForensicsStatusSucceeded && s.CaptureStatus != model.ForensicsStatusPartial {
			continue
		}
		srcAt := effectiveSourceCapturedAt(s)
		if srcAt.Before(since) {
			continue
		}
		if best == nil || !srcAt.Before(effectiveSourceCapturedAt(*best)) {
			cp := deepCopyForensicsSnapshot(s)
			best = &cp
		}
	}
	return best, nil
}

func (f *fakeForensicsRepo) AcquireForensicsCaptureClaim(_ context.Context, resourceID, targetGeneration uint64, claimToken string, now time.Time, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, exists := f.claims[resourceID]
	if !exists || !cur.expiresAt.After(now) || cur.gen != targetGeneration {
		f.claims[resourceID] = fakeForensicsClaim{
			gen:       targetGeneration,
			token:     claimToken,
			expiresAt: now.Add(ttl),
		}
		return true, nil
	}
	return false, nil
}

func (f *fakeForensicsRepo) ReleaseForensicsCaptureClaim(_ context.Context, resourceID uint64, claimToken string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur, ok := f.claims[resourceID]; ok && cur.token == claimToken {
		delete(f.claims, resourceID)
	}
	return nil
}

func (f *fakeForensicsRepo) GetPriorDeadlockBaseline(_ context.Context, _, _ uint64, _ time.Time) (ForensicsDeadlockBaseline, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deadlockBaseline, f.deadlockBaselineErr
}

func (f *fakeForensicsRepo) GetForensicsSnapshotByID(_ context.Context, incidentID, snapshotID uint64) (*model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.snapshots[snapshotID]
	if !ok || s.IncidentID != incidentID {
		return nil, ErrForensicsSnapshotNotFound
	}
	cp := deepCopyForensicsSnapshot(s)
	return &cp, nil
}

func (f *fakeForensicsRepo) GetLatestForensicsSnapshot(_ context.Context, incidentID uint64) (*model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.latestByIncident[incidentID]
	if !ok {
		return nil, nil
	}
	cp := deepCopyForensicsSnapshot(f.snapshots[id])
	return &cp, nil
}

func (f *fakeForensicsRepo) ListForensicsHistory(_ context.Context, incidentID uint64, _ int) ([]model.IncidentForensicsHistoryItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.IncidentForensicsHistoryItem
	for i := len(f.snapshotOrder) - 1; i >= 0; i-- {
		s := f.snapshots[f.snapshotOrder[i]]
		if s.IncidentID != incidentID {
			continue
		}
		out = append(out, historyItemFromSnapshot(s))
	}
	return out, nil
}

func (f *fakeForensicsRepo) ListForensicsSnapshots(_ context.Context, incidentID uint64, _ int) ([]model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.IncidentForensicsSnapshot
	for i := len(f.snapshotOrder) - 1; i >= 0; i-- {
		s := f.snapshots[f.snapshotOrder[i]]
		if s.IncidentID != incidentID {
			continue
		}
		out = append(out, deepCopyForensicsSnapshot(s))
	}
	return out, nil
}

func (f *fakeForensicsRepo) PersistForensicsSnapshotAndTimeline(_ context.Context, w ForensicsSnapshotWrite) (model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.persistedWrites = append(f.persistedWrites, w)
	f.nextID++
	id := f.nextID
	srcAt := w.CapturedAt
	if w.SourceCapturedAt != nil && !w.SourceCapturedAt.IsZero() {
		srcAt = *w.SourceCapturedAt
	}
	snap := model.IncidentForensicsSnapshot{
		ID:                   id,
		IncidentID:           w.IncidentID,
		AlertID:              cloneUint64Ptr(w.AlertID),
		ResourceID:           cloneUint64Ptr(w.ResourceID),
		TargetGeneration:     cloneUint64Ptr(w.TargetGeneration),
		Engine:               w.Engine,
		TriggerSource:        w.TriggerSource,
		CaptureStatus:        w.CaptureStatus,
		CapturedAt:           w.CapturedAt,
		IsClone:              w.IsClone,
		SourceCapturedAt:     &srcAt,
		CaptureDurationMs:    w.CaptureDurationMs,
		SummaryHeadline:      w.SummaryHeadline,
		PrimaryRootCauseCode: cloneStringPtr(w.PrimaryRootCauseCode),
		PrimaryConfidence:    w.PrimaryConfidence,
		ErrorCode:            cloneStringPtr(w.ErrorCode),
		ErrorSummary:         cloneStringPtr(w.ErrorSummary),
		CreatedByUserID:      cloneUint64Ptr(w.CreatedByUserID),
		RCAConclusions:       w.RCAConclusions,
		Snapshot:             deepCopyForensicsPayload(w.Snapshot),
	}
	f.snapshots[id] = snap
	f.snapshotOrder = append(f.snapshotOrder, id)
	f.latestByIncident[w.IncidentID] = id
	return deepCopyForensicsSnapshot(snap), nil
}

func (f *fakeForensicsRepo) ListCorrelatedChangesForResource(ctx context.Context, _ uint64, _, _ time.Time) ([]model.ForensicsCorrelatedChange, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.useScopedChanges {
		if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
			out := make([]model.ForensicsCorrelatedChange, len(f.scopedChanges))
			copy(out, f.scopedChanges)
			return out, nil
		}
	}
	out := make([]model.ForensicsCorrelatedChange, len(f.correlatedChanges))
	copy(out, f.correlatedChanges)
	return out, nil
}

type fakeForensicsDiagRepo struct {
	DBDiagnosticsRepository
	mu         sync.Mutex
	live       *DBDiagLiveResourceInfo
	liveErr    error
	liveDelay  time.Duration
	state      *DBDiagTargetWithLiveState
	stateErr   error
	stateDelay time.Duration
}

func (f *fakeForensicsDiagRepo) GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	f.mu.Lock()
	delay := f.liveDelay
	liveErr := f.liveErr
	var liveCopy *DBDiagLiveResourceInfo
	if f.live != nil && f.live.ResourceID == resourceID {
		cp := *f.live
		liveCopy = &cp
	}
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if liveErr != nil {
		return nil, liveErr
	}
	return liveCopy, nil
}

func (f *fakeForensicsDiagRepo) GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	f.mu.Lock()
	delay := f.stateDelay
	stateErr := f.stateErr
	var stateCopy *DBDiagTargetWithLiveState
	if f.state != nil && f.state.Target.ResourceID == resourceID {
		cp := *f.state
		stateCopy = &cp
	}
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if stateErr != nil {
		return nil, stateErr
	}
	return stateCopy, nil
}

type fakeForensicsCollector struct {
	calls atomic.Int32
	ov    dbdiag.OverviewResult
	err   error
	fn    func(ctx context.Context) (dbdiag.OverviewResult, error)
}

func (f *fakeForensicsCollector) ProbeCredential(context.Context, string, string, string, dbdiag.DSNPolicy) (dbdiag.ProbeResult, error) {
	return dbdiag.ProbeResult{}, nil
}

func (f *fakeForensicsCollector) CollectOverview(ctx context.Context, _ string, _ string, _ dbdiag.DSNPolicy, _ dbdiag.TargetPin, _ model.DBDiagThresholds, _ dbdiag.CollectOptions) (dbdiag.OverviewResult, error) {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(ctx)
	}
	return f.ov, f.err
}

func (f *fakeForensicsCollector) ExecuteRemediation(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
	return dbdiag.RemediationOutcome{}, nil
}

func ptrFloat64(v float64) *float64 { return &v }

func makeTestForensicsKeyringAndState(t *testing.T, resID, gen uint64) (*credvault.Keyring, *fakeForensicsDiagRepo) {
	t.Helper()
	keyring, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ct, keyID, err := keyring.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "0123456789abcdef0123456789abcdef"), "ro:pass@tcp(10.0.0.10:3306)/shop_demo")
	if err != nil {
		t.Fatal(err)
	}
	live := DBDiagLiveResourceInfo{
		ResourceID:      resID,
		ResourceName:    "Shop Demo MySQL",
		ResourceType:    string(model.ResourceTypeDatabaseInstance),
		EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine:   model.DBDiagEngineMySQL,
		ProfileHost:     "10.0.0.10",
		ProfilePort:     3306,
	}
	diagRepo := &fakeForensicsDiagRepo{
		live: &live,
		state: &DBDiagTargetWithLiveState{
			Target: model.DBDiagTarget{
				ResourceID:       resID,
				TargetGeneration: gen,
				Engine:           model.DBDiagEngineMySQL,
				BoundHost:        "10.0.0.10",
				BoundPort:        3306,
				Enabled:          true,
			},
			Live: live,
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: keyID},
				SecretRef:        "0123456789abcdef0123456789abcdef",
				DSNCiphertext:    ct,
			},
		},
	}
	return keyring, diagRepo
}

func TestEvaluateDeterministicForensicsRCA_AllNineRules(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	resID := uint64(42)
	active := uint64(120)
	blocked := uint64(6)
	waitMs := uint64(18400)
	trxAge := uint64(340)
	lagMs := int64(12500)
	deadlocks := uint64(7)
	pgXID := 82.5
	pgSlots := uint64(2)

	res := EvaluateDeterministicForensicsRCA(ForensicsRCAInput{
		ResourceID:    &resID,
		Engine:        model.DBDiagEnginePostgreSQL,
		CaptureStatus: model.ForensicsStatusPartial,
		CapturedAt:    now,
		Capabilities: &model.DBDiagCapabilities{
			Sessions:  model.DBDiagCapAvailable,
			Locks:     model.DBDiagCapAvailable,
			Deadlocks: model.DBDiagCapDisabled,
		},
		Payload: model.ForensicsSnapshotPayload{
			OverviewStatus:   model.DBDiagStatusCritical,
			ActiveSessions:   &active,
			BlockedSessions:  &blocked,
			MaxLockWaitMs:    &waitMs,
			MaxTrxAgeSec:     &trxAge,
			ReplicationLagMs: &lagMs,
			DeadlockDelta:    &deadlocks,
			RootBlockers: []model.ForensicsRootBlocker{
				{SessionID: "9012", Command: "Sleep", State: "idle in transaction", DurationSec: 340, BlockedCount: 6},
			},
			LongTransactions: []model.ForensicsLongTransaction{
				{TrxID: "tx-1", SessionID: "9012", AgeSec: 340, State: "idle in transaction"},
			},
			Replication: model.ForensicsReplicationSummary{
				Role:                   model.DBDiagRoleReplica,
				Status:                 model.DBDiagCapAvailable,
				MaxLagMs:               &lagMs,
				PGInactiveSlotCount:    &pgSlots,
				PGMaxXIDFreezeRatioPct: &pgXID,
			},
			WriteStormTables: []model.ForensicsWriteStormTable{
				{TableKey: "public.orders", DatabaseName: "public", TableName: "orders", DominantOp: "update", RowsAffected: 148200, WriteSharePct: 74.5, SurgeRatio: ptrFloat64(4.8)},
			},
			CorrelatedChanges: []model.ForensicsCorrelatedChange{
				{Kind: "change", ID: 5, Key: "CHG-000005", Title: "Add index", Status: "executing", OccurredAt: now.Add(-10 * time.Minute), Href: "/changes/5"},
			},
		},
	})

	gotCodes := make([]string, 0, len(res.Conclusions))
	for _, c := range res.Conclusions {
		gotCodes = append(gotCodes, c.Code)
		if c.Confidence < 0 || c.Confidence > 100 {
			t.Fatalf("confidence out of range for %s: %d", c.Code, c.Confidence)
		}
	}
	wantAll := []string{
		model.ForensicsRCALockBlockingChain,
		model.ForensicsRCAWriteStormReplicationLag,
		model.ForensicsRCATableWriteStorm,
		model.ForensicsRCALongRunningTransaction,
		model.ForensicsRCADeadlockBurst,
		model.ForensicsRCAPGXIDOrSlotPressure,
		model.ForensicsRCACorrelatedRecentChange,
		model.ForensicsRCAConnectionSaturation,
		model.ForensicsRCATelemetryIncomplete,
	}
	for _, code := range wantAll {
		if !slices.Contains(gotCodes, code) {
			t.Fatalf("missing RCA rule %q in got=%v", code, gotCodes)
		}
	}
	if res.PrimaryRootCauseCode == nil || *res.PrimaryRootCauseCode != model.ForensicsRCALockBlockingChain {
		t.Fatalf("primaryRootCauseCode = %v, want lock_blocking_chain", res.PrimaryRootCauseCode)
	}
	if gotCodes[len(gotCodes)-1] != model.ForensicsRCATelemetryIncomplete {
		t.Fatalf("expected telemetry_incomplete last, got %v", gotCodes)
	}
}

func TestIncidentForensicsService_ScopedProjectionZeroLeakAcrossGETHistoryAndPOST(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	resID := uint64(42)
	tierStaging := model.EnvironmentTierStaging
	repo := newFakeForensicsRepo()
	repo.inc = &model.Incident{
		ID:              12,
		IncidentKey:     "INC-000012",
		ResourceID:      &resID,
		EnvironmentTier: &tierStaging,
	}
	repo.resSummary = &model.IncidentResourceSummary{
		ID:              42,
		Name:            "Shop Demo MySQL",
		ResourceType:    string(model.ResourceTypeDatabaseInstance),
		EnvironmentTier: model.EnvironmentTierStaging,
	}
	repo.correlatedChanges = []model.ForensicsCorrelatedChange{
		{Kind: "deployment", ID: 77, Key: "DEP-SECRET-OUT-OF-SCOPE", Title: "Foreign service deploy", Status: "completed", OccurredAt: now.Add(-15 * time.Minute), Href: "/resources/999"},
	}
	repo.useScopedChanges = true
	repo.scopedChanges = []model.ForensicsCorrelatedChange{}

	blocked := uint64(4)
	waitMs := uint64(12000)
	trxAge := uint64(120)
	collector := &fakeForensicsCollector{
		ov: dbdiag.OverviewResult{
			Status:     model.DBDiagStatusCritical,
			CapturedAt: now,
			Capabilities: model.DBDiagCapabilities{
				Sessions: model.DBDiagCapAvailable,
				Locks:    model.DBDiagCapAvailable,
			},
			Locks: model.DBDiagLockSummary{
				BlockedSessions: &blocked,
				MaxLockWaitMs:   &waitMs,
				MaxTrxAgeSec:    &trxAge,
				Sessions: []model.DBDiagSessionItem{
					{SessionID: "9012", Command: "Sleep", State: "In transaction", TimeSec: 120, TrxAgeSec: &trxAge, IsRootBlocker: true, BlockedCount: 4},
				},
			},
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	// 1. Admin captures unrestricted snapshot containing blocker session 9012 & foreign deployment DEP-SECRET-OUT-OF-SCOPE.
	cap1, err := svc.CaptureManual(context.Background(), admin, 12)
	if err != nil {
		t.Fatalf("admin capture: %v", err)
	}
	if cap1.ReusedExisting || collector.calls.Load() != 1 {
		t.Fatalf("expected fresh capture (calls=1), got reused=%v calls=%d", cap1.ReusedExisting, collector.calls.Load())
	}

	// 2. Scoped editor reads GET /forensics (latest + history) AND triggers POST cooldown reuse.
	env1 := uint64(1)
	scopedEditor := AuthenticatedUser{
		ID:          7,
		Role:        "editor",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.AccessScope{Rules: []model.AccessScopeRule{{EnvironmentID: &env1}}},
	}
	scopedCtx := model.WithAccessScope(context.Background(), scopedEditor.AccessScope)

	scopedGet, err := svc.GetIncidentForensics(scopedCtx, &scopedEditor, 12, nil)
	if err != nil {
		t.Fatalf("scoped GET: %v", err)
	}
	getBytes, _ := json.Marshal(scopedGet)
	for _, secret := range []string{"9012", "DEP-SECRET-OUT-OF-SCOPE", "/resources/999"} {
		if strings.Contains(string(getBytes), secret) {
			t.Fatalf("scoped GET leaked %q in payload: %s", secret, string(getBytes))
		}
	}
	if !scopedGet.WholeInstanceRedacted || scopedGet.Latest == nil || len(scopedGet.History) != 1 {
		t.Fatalf("unexpected scoped GET metadata: %+v", scopedGet)
	}
	if scopedGet.Latest.Snapshot.BlockedSessions == nil || *scopedGet.Latest.Snapshot.BlockedSessions != 4 {
		t.Fatalf("expected aggregate blockedSessions preserved, got %+v", scopedGet.Latest.Snapshot.BlockedSessions)
	}

	// 3. Scoped editor POST during cooldown reuses cached snapshot WITHOUT leaking session 9012 or foreign deployment, AND never mutates cache!
	clk.Set(now.Add(30 * time.Second))
	scopedPost, err := svc.CaptureManual(scopedCtx, scopedEditor, 12)
	if err != nil {
		t.Fatalf("scoped POST cooldown reuse: %v", err)
	}
	if !scopedPost.ReusedExisting || collector.calls.Load() != 1 {
		t.Fatalf("expected cooldown reuse without re-probe, got reused=%v calls=%d", scopedPost.ReusedExisting, collector.calls.Load())
	}
	postBytes, _ := json.Marshal(scopedPost)
	for _, secret := range []string{"9012", "DEP-SECRET-OUT-OF-SCOPE", "/resources/999"} {
		if strings.Contains(string(postBytes), secret) {
			t.Fatalf("scoped POST cooldown reuse leaked %q in payload: %s", secret, string(postBytes))
		}
	}

	// 4. Subsequent admin GET verifies cache was NOT mutated by scoped projection!
	adminGet, err := svc.GetIncidentForensics(context.Background(), &admin, 12, nil)
	if err != nil {
		t.Fatalf("admin GET after scoped projection: %v", err)
	}
	adminBytes, _ := json.Marshal(adminGet)
	if !strings.Contains(string(adminBytes), "9012") || !strings.Contains(string(adminBytes), "DEP-SECRET-OUT-OF-SCOPE") {
		t.Fatalf("cache was mutated by scoped projection: %s", string(adminBytes))
	}

	// 5. Restricted resource returns latest=nil, history=[], resourceRestricted=true.
	repo.resSummary = nil
	restrictedResp, err := svc.GetIncidentForensics(scopedCtx, &scopedEditor, 12, nil)
	if err != nil {
		t.Fatalf("restricted GET: %v", err)
	}
	if !restrictedResp.ResourceRestricted || restrictedResp.Latest != nil || len(restrictedResp.History) != 0 || restrictedResp.ResourceName != nil || restrictedResp.CanManualCapture {
		t.Fatalf("expected full redaction on restricted resource, got %+v", restrictedResp)
	}

	// 6. Foreign snapshotId returns ErrForensicsSnapshotNotFound.
	repo.resSummary = &model.IncidentResourceSummary{ID: 42, Name: "Shop Demo MySQL", ResourceType: string(model.ResourceTypeDatabaseInstance), EnvironmentTier: model.EnvironmentTierStaging}
	bogusSnap := uint64(99999)
	if _, err := svc.GetIncidentForensics(context.Background(), &admin, 12, &bogusSnap); !errors.Is(err, ErrForensicsSnapshotNotFound) {
		t.Fatalf("expected ErrForensicsSnapshotNotFound, got %v", err)
	}
}

func TestIncidentForensicsService_MultiReplicaClaimRace_CloneCooldown_AndRebind(t *testing.T) {
	// P1 #3 & #4:
	// 1. Two independent service instances racing across a 90s bucket boundary probe DB strictly ONCE.
	// 2. Clone at +60s does NOT renew cooldown at +120s.
	// 3. Rebind from gen 1 -> gen 2 invalidates gen 1 cooldown reuse immediately.
	baseTime := time.Unix(89, 0).UTC() // 1 second before a 90s bucket boundary!
	clk1 := &fixedForensicsClock{now: baseTime}
	clk2 := &fixedForensicsClock{now: baseTime.Add(2 * time.Second)} // crosses bucket boundary at 90s!
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	resID := uint64(42)
	tierStaging := model.EnvironmentTierStaging
	sharedRepo := newFakeForensicsRepo()
	sharedRepo.inc = &model.Incident{ID: 101, IncidentKey: "INC-101", ResourceID: &resID, EnvironmentTier: &tierStaging}
	sharedRepo.resSummary = &model.IncidentResourceSummary{ID: 42, Name: "Shop Demo MySQL", ResourceType: string(model.ResourceTypeDatabaseInstance), EnvironmentTier: model.EnvironmentTierStaging}

	probeStarted := make(chan struct{}, 2)
	releaseProbe := make(chan struct{})
	collector := &fakeForensicsCollector{
		fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
			probeStarted <- struct{}{}
			select {
			case <-releaseProbe:
			case <-ctx.Done():
				return dbdiag.OverviewResult{}, ctx.Err()
			}
			return dbdiag.OverviewResult{
				Status:       model.DBDiagStatusHealthy,
				CapturedAt:   baseTime,
				Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
			}, nil
		},
	}

	svc1 := NewIncidentForensicsService(sharedRepo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk1)
	svc2 := NewIncidentForensicsService(sharedRepo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk2)
	svc1.claimWaitInterval = 10 * time.Millisecond
	svc2.claimWaitInterval = 10 * time.Millisecond

	var wg sync.WaitGroup
	var err1, err2 error
	var snap1, snap2 model.IncidentForensicsSnapshot
	var reused1, reused2 bool

	wg.Add(1)
	go func() {
		defer wg.Done()
		snap1, reused1, err1 = svc1.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 101, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
		}, nil, false)
	}()

	<-probeStarted // Replica 1 holds the atomic DB claim and is probing.
	wg.Add(1)
	go func() {
		defer wg.Done()
		snap2, reused2, err2 = svc2.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 102, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
		}, nil, false)
	}()

	time.Sleep(40 * time.Millisecond)
	close(releaseProbe)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("race errors: err1=%v err2=%v", err1, err2)
	}
	if collector.calls.Load() != 1 {
		t.Fatalf("concurrent replicas across bucket boundary probed DB %d times, want strictly 1", collector.calls.Load())
	}
	if reused1 || !reused2 || !snap2.IsClone {
		t.Fatalf("expected replica 1 original (reused=%v) and replica 2 clone (reused=%v isClone=%v), snaps=(%d,%d)", reused1, reused2, snap2.IsClone, snap1.ID, snap2.ID)
	}

	// Switch collector to immediate return for subsequent tests.
	collector.fn = nil
	collector.ov = dbdiag.OverviewResult{
		Status:       model.DBDiagStatusHealthy,
		CapturedAt:   baseTime,
		Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
	}

	// 2. Clone at +60s must reuse original, and MUST NOT renew cooldown at +120s!
	clk1.Set(baseTime.Add(60 * time.Second))
	cloneAt60, reusedAt60, err := svc1.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 103, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil || !reusedAt60 || !cloneAt60.IsClone || collector.calls.Load() != 1 {
		t.Fatalf("expected clone reuse at +60s, got reused=%v isClone=%v calls=%d err=%v", reusedAt60, cloneAt60.IsClone, collector.calls.Load(), err)
	}

	clk1.Set(baseTime.Add(120 * time.Second))
	freshAt120, reusedAt120, err := svc1.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 104, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil || reusedAt120 || freshAt120.IsClone || collector.calls.Load() != 2 {
		t.Fatalf("clone at +60s must NOT renew cooldown at +120s; got reused=%v isClone=%v calls=%d err=%v", reusedAt120, freshAt120.IsClone, collector.calls.Load(), err)
	}

	// 3. Rebind target from generation 1 -> generation 2 within 10s invalidates gen 1 reuse immediately!
	diagRepo.mu.Lock()
	diagRepo.state.Target.TargetGeneration = 2
	diagRepo.mu.Unlock()
	clk1.Set(baseTime.Add(130 * time.Second))
	gen2Snap, reusedGen2, err := svc1.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 105, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil || reusedGen2 || collector.calls.Load() != 3 || gen2Snap.TargetGeneration == nil || *gen2Snap.TargetGeneration != 2 {
		t.Fatalf("rebind gen 1->2 must invalidate gen 1 reuse; got reused=%v calls=%d gen=%v err=%v", reusedGen2, collector.calls.Load(), gen2Snap.TargetGeneration, err)
	}
}

func TestIncidentForensicsService_SingleCaptureBudgetPropagatesAndRecordsTimeout(t *testing.T) {
	// P1 #5: Slow metadata lookup consumes part of the SINGLE capture budget so
	// collector receives only the remaining time, and total expiry records timeout.
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)
	diagRepo.liveDelay = 120 * time.Millisecond

	repo := newFakeForensicsRepo()
	var observedRemaining time.Duration
	collector := &fakeForensicsCollector{
		fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
			if dl, ok := ctx.Deadline(); ok {
				observedRemaining = time.Until(dl)
			}
			<-ctx.Done()
			return dbdiag.OverviewResult{}, ctx.Err()
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svc.captureBudget = 250 * time.Millisecond

	start := time.Now()
	snap, reused, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 55, ResourceID: 42, TriggerSource: model.ForensicsTriggerManual,
	}, nil, true)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("timeout capture should persist controlled timeout snapshot, got err=%v", err)
	}
	if reused || snap.CaptureStatus != model.ForensicsStatusTimeout {
		t.Fatalf("expected timeout snapshot, got reused=%v status=%q", reused, snap.CaptureStatus)
	}
	if observedRemaining > 180*time.Millisecond {
		t.Fatalf("collector received fresh full budget (%v) instead of remaining budget after 120ms metadata delay", observedRemaining)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("total capture exceeded single budget + persist reserve: %v", elapsed)
	}
}

func TestIncidentForensicsService_ThreeLevelBlockingChainPrefersTrueRootBlocker(t *testing.T) {
	// P1 #6: A -> B -> C, D where B is a blocked intermediary with BlockedCount=2
	// and A is the true root blocker with BlockedCount=1 + IsRootBlocker=true.
	blocked := uint64(3)
	waitMs := uint64(9000)
	ov := dbdiag.OverviewResult{
		Status: model.DBDiagStatusCritical,
		Locks: model.DBDiagLockSummary{
			BlockedSessions: &blocked,
			MaxLockWaitMs:   &waitMs,
			Sessions: []model.DBDiagSessionItem{
				{SessionID: "B", Command: "Query", State: "Updating", TimeSec: 20, IsRootBlocker: false, BlockedCount: 2},
				{SessionID: "A", Command: "Sleep", State: "In transaction", TimeSec: 50, IsRootBlocker: true, BlockedCount: 1},
				{SessionID: "C", Command: "Query", State: "Waiting", TimeSec: 10, IsRootBlocker: false, BlockedCount: 0},
				{SessionID: "D", Command: "Query", State: "Waiting", TimeSec: 10, IsRootBlocker: false, BlockedCount: 0},
			},
		},
	}

	var payload model.ForensicsSnapshotPayload
	populateForensicsPayloadFromOverview(&payload, ov)
	if len(payload.RootBlockers) != 1 || payload.RootBlockers[0].SessionID != "A" {
		t.Fatalf("expected true root blocker A only, got %+v", payload.RootBlockers)
	}
	resID := uint64(42)
	rca := EvaluateDeterministicForensicsRCA(ForensicsRCAInput{
		ResourceID:    &resID,
		Engine:        model.DBDiagEngineMySQL,
		CaptureStatus: model.ForensicsStatusSucceeded,
		CapturedAt:    time.Now().UTC(),
		Payload:       payload,
	})
	if len(rca.Conclusions) == 0 || !strings.Contains(rca.Conclusions[0].Summary, "#A") || strings.Contains(rca.Conclusions[0].Summary, "#B") {
		t.Fatalf("expected RCA to name root blocker #A (not intermediary #B), got %+v", rca.Conclusions)
	}
}

func TestIncidentForensicsService_DirectCaptureComputesLiveDeadlockDelta(t *testing.T) {
	// P1 #7: Direct alert/manual capture resolves prior total=10 -> live total=15
	// and computes DeadlockDelta=5 so deadlock_burst RCA rule fires!
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	repo := newFakeForensicsRepo()
	repo.deadlockBaseline = ForensicsDeadlockBaseline{Found: true, TotalCount: 10}

	liveTotal := uint64(15)
	collector := &fakeForensicsCollector{
		ov: dbdiag.OverviewResult{
			Status:       model.DBDiagStatusWarning,
			CapturedAt:   now,
			Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
			Deadlocks:    model.DBDiagDeadlocksSummary{TotalCount: &liveTotal, MeasuredAt: &now},
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	snap, _, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 88, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil {
		t.Fatalf("direct capture: %v", err)
	}
	if snap.Snapshot.DeadlockDelta == nil || *snap.Snapshot.DeadlockDelta != 5 {
		t.Fatalf("expected DeadlockDelta=5, got %v", snap.Snapshot.DeadlockDelta)
	}
	if snap.PrimaryRootCauseCode == nil || *snap.PrimaryRootCauseCode != model.ForensicsRCADeadlockBurst {
		t.Fatalf("expected deadlock_burst RCA rule to fire, got %v (conclusions=%+v)", snap.PrimaryRootCauseCode, snap.RCAConclusions)
	}
}

func TestIncidentForensicsService_TargetLookupErrorNotRecordedAsUnconfigured(t *testing.T) {
	// P1 #16: Missing target (nil, nil) -> unconfigured; DB read error -> error (ZERO unconfigured persisted!).
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	repo := newFakeForensicsRepo()
	diagRepo.state = nil
	diagRepo.stateErr = errors.New("mysql connection lost")
	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, &fakeForensicsCollector{}, config.DBDiagnosticsConfig{}, clk)

	if _, _, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 91, ResourceID: 42, TriggerSource: model.ForensicsTriggerManual,
	}, nil, true); err == nil {
		t.Fatal("expected lookup error to propagate instead of recording unconfigured")
	}
	if len(repo.persistedWrites) != 0 {
		t.Fatalf("expected 0 persisted snapshots on transient lookup error, got %d", len(repo.persistedWrites))
	}

	// Genuine missing target (nil, nil) records unconfigured.
	diagRepo.stateErr = nil
	snap, _, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 91, ResourceID: 42, TriggerSource: model.ForensicsTriggerManual,
	}, nil, true)
	if err != nil || snap.CaptureStatus != model.ForensicsStatusUnconfigured {
		t.Fatalf("expected genuine missing target to record unconfigured, got status=%q err=%v", snap.CaptureStatus, err)
	}
}

func TestIncidentForensicsService_GracefulShutdownDrainsQueuedAndRejectsPostStop(t *testing.T) {
	// P2 #22: Busy workers + queued job drain cleanly during Stop, while post-Stop
	// EnqueueAutoCapture atomically rejects and increments DroppedJobs.
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)
	repo := newFakeForensicsRepo()

	firstStarted := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	collector := &fakeForensicsCollector{
		fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
			select {
			case firstStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return dbdiag.OverviewResult{}, ctx.Err()
			}
			return dbdiag.OverviewResult{
				Status:       model.DBDiagStatusHealthy,
				CapturedAt:   now,
				Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
			}, nil
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svc.claimWaitInterval = 5 * time.Millisecond
	svc.Start()

	if !svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 201, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) {
		t.Fatal("failed to enqueue first job")
	}
	<-firstStarted
	if !svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 202, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) {
		t.Fatal("failed to enqueue second queued job")
	}

	stopDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stopDone <- svc.Stop(ctx)
	}()

	// Wait until Stop has closed admission, then verify new enqueue is rejected and counted.
	time.Sleep(20 * time.Millisecond)
	if svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 203, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) {
		t.Fatal("EnqueueAutoCapture must fail closed once Stop has started")
	}
	close(releaseFirst)
	if err := <-stopDone; err != nil {
		t.Fatalf("graceful Stop failed: %v", err)
	}
	stats := svc.Stats()
	if stats.CompletedJobs != 2 || stats.DroppedJobs != 1 {
		t.Fatalf("expected 2 completed drained jobs and 1 post-stop dropped job, got %+v", stats)
	}
}

func TestIncidentService_SanitizesForensicsTimelineWhenResourceRestricted(t *testing.T) {
	// P1 #1: Defense-in-depth scrubbing of forensics_captured timeline events on
	// GET /incidents/{id} when the correlated resource left live AccessScope.
	events := []model.IncidentTimelineEvent{
		{
			ID:        1,
			EventType: model.IncidentTimelineForensicsCaptured,
			Message:   "Write storm on secret_db.secret_orders driving 15000ms replication lag",
			Metadata: map[string]any{
				"forensicsSnapshotId":  uint64(55),
				"captureStatus":        "succeeded",
				"engine":               "mysql",
				"primaryRootCauseCode": "write_storm_replication_lag",
				"primaryConfidence":    92,
			},
		},
	}
	sanitizeRestrictedForensicsTimeline(events)
	raw, _ := json.Marshal(events[0])
	for _, secret := range []string{"secret_orders", "15000ms", "mysql", "write_storm_replication_lag"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("restricted timeline event still leaked %q: %s", secret, string(raw))
		}
	}
	if events[0].Message != "Database forensics snapshot captured" || events[0].Metadata["captureStatus"] != "succeeded" {
		t.Fatalf("unexpected sanitized timeline event: %+v", events[0])
	}
}
