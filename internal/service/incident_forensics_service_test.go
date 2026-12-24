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
	activeGenFn         func(resourceID uint64) uint64
	onAcquireClaim      func(resourceID, targetGeneration uint64, acquired bool)
	persistDelay        time.Duration
	releaseDelay        time.Duration
	correlatedDelay     time.Duration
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
	activeGenFn := f.activeGenFn
	onAcquire := f.onAcquireClaim
	f.mu.Unlock()

	if activeGenFn != nil {
		if activeGen := activeGenFn(resourceID); activeGen != targetGeneration {
			if onAcquire != nil {
				onAcquire(resourceID, targetGeneration, false)
			}
			return false, nil
		}
	}

	f.mu.Lock()
	cur, exists := f.claims[resourceID]
	acquired := false
	if !exists || !cur.expiresAt.After(now) || cur.gen != targetGeneration {
		f.claims[resourceID] = fakeForensicsClaim{
			gen:       targetGeneration,
			token:     claimToken,
			expiresAt: now.Add(ttl),
		}
		acquired = true
	}
	f.mu.Unlock()
	if onAcquire != nil {
		onAcquire(resourceID, targetGeneration, acquired)
	}
	return acquired, nil
}

func (f *fakeForensicsRepo) ReleaseForensicsCaptureClaim(ctx context.Context, resourceID uint64, claimToken string) error {
	f.mu.Lock()
	delay := f.releaseDelay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

func (f *fakeForensicsRepo) PersistForensicsSnapshotAndTimeline(ctx context.Context, w ForensicsSnapshotWrite) (model.IncidentForensicsSnapshot, error) {
	f.mu.Lock()
	delay := f.persistDelay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return model.IncidentForensicsSnapshot{}, ctx.Err()
		}
	}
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
	delay := f.correlatedDelay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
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

func TestIncidentForensicsService_RebindThreeRequestInterleavingNoLeaseTakeover(t *testing.T) {
	// P1 #3 exact 3-request interleaving:
	// 1. Request A reads gen 1 and pauses before AcquireForensicsCaptureClaim.
	// 2. Target rebinds to gen 2.
	// 3. Request B acquires gen 2 lease and enters probe.
	// 4. Request A resumes and attempts claim for gen 1 -> REJECTED, B's lease UNTOUCHED!
	// 5. Request C enters for gen 2 -> sees B's active lease (rejected), waits for B!
	// 6. B completes and releases lease with its own token -> strictly 1 probe total, C reuses B!
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	repo := newFakeForensicsRepo()
	repo.activeGenFn = func(resourceID uint64) uint64 {
		diagRepo.mu.Lock()
		defer diagRepo.mu.Unlock()
		return diagRepo.state.Target.TargetGeneration
	}

	bProbeEntered := make(chan struct{}, 1)
	releaseBProbe := make(chan struct{})
	aSawGen1Reject := make(chan struct{}, 1)
	cSawGen2Busy := make(chan struct{}, 1)
	var gen1Rejected atomic.Int32
	var gen2Busy atomic.Int32

	repo.onAcquireClaim = func(_ uint64, gen uint64, acquired bool) {
		if gen == 1 && !acquired {
			if gen1Rejected.Add(1) == 1 {
				select {
				case aSawGen1Reject <- struct{}{}:
				default:
				}
			}
		}
		if gen == 2 && !acquired {
			if gen2Busy.Add(1) == 1 {
				select {
				case cSawGen2Busy <- struct{}{}:
				default:
				}
			}
		}
	}

	collector := &fakeForensicsCollector{
		fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
			select {
			case bProbeEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseBProbe:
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

	// Pause A right after it reads gen-1 state by injecting a one-shot hook via a wrapper diagRepo.
	aReadGen1 := make(chan struct{})
	resumeA := make(chan struct{})
	aDiagRepo := &pausingDiagRepo{
		inner:     diagRepo,
		pauseOnce: true,
		onRead:    aReadGen1,
		resume:    resumeA,
	}

	svcA := NewIncidentForensicsService(repo, aDiagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svcB := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svcC := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svcA.claimWaitInterval = 10 * time.Millisecond
	svcB.claimWaitInterval = 10 * time.Millisecond
	svcC.claimWaitInterval = 10 * time.Millisecond

	var wg sync.WaitGroup
	var errA, errB, errC error
	var snapA, snapB, snapC model.IncidentForensicsSnapshot
	var reusedA, reusedB, reusedC bool

	// Step 1: Start A (reads gen 1 and pauses before claim).
	wg.Add(1)
	go func() {
		defer wg.Done()
		snapA, reusedA, errA = svcA.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 301, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
		}, nil, false)
	}()
	<-aReadGen1

	// Step 2: Rebind target to generation 2.
	diagRepo.mu.Lock()
	diagRepo.state.Target.TargetGeneration = 2
	diagRepo.mu.Unlock()

	// Step 3: Start B -> acquires gen 2 lease and enters probe.
	wg.Add(1)
	go func() {
		defer wg.Done()
		snapB, reusedB, errB = svcB.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 302, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
		}, nil, false)
	}()
	<-bProbeEntered

	// Capture B's exact lease token before resuming A.
	repo.mu.Lock()
	leaseBeforeA := repo.claims[42]
	repo.mu.Unlock()
	if leaseBeforeA.gen != 2 || leaseBeforeA.token == "" {
		t.Fatalf("expected B to hold active gen-2 lease, got %+v", leaseBeforeA)
	}

	// Step 4: Resume A -> attempts gen-1 claim -> MUST be rejected, B's lease untouched!
	close(resumeA)
	select {
	case <-aSawGen1Reject:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for A's stale gen-1 claim rejection")
	}

	repo.mu.Lock()
	leaseAfterA := repo.claims[42]
	repo.mu.Unlock()
	if leaseAfterA.gen != 2 || leaseAfterA.token != leaseBeforeA.token {
		t.Fatalf("stale request A displaced B's gen-2 lease! before=%+v after=%+v", leaseBeforeA, leaseAfterA)
	}

	// Token-checked release with wrong token must also leave B's lease untouched!
	if err := repo.ReleaseForensicsCaptureClaim(context.Background(), 42, "wrong-token"); err != nil {
		t.Fatalf("wrong-token release: %v", err)
	}
	repo.mu.Lock()
	leaseAfterWrongRelease := repo.claims[42]
	repo.mu.Unlock()
	if leaseAfterWrongRelease.token != leaseBeforeA.token {
		t.Fatalf("wrong token deleted B's active lease!")
	}

	// Step 5: Start C for gen 2 -> sees B's active lease (cannot double-probe).
	wg.Add(1)
	go func() {
		defer wg.Done()
		snapC, reusedC, errC = svcC.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 303, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
		}, nil, false)
	}()
	select {
	case <-cSawGen2Busy:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for C to observe B's active gen-2 lease")
	}

	// Step 6: Release B -> strictly 1 probe total; both C and A reuse B's gen-2 snapshot!
	close(releaseBProbe)
	wg.Wait()

	if errA != nil || errB != nil || errC != nil {
		t.Fatalf("interleaving errors: errA=%v errB=%v errC=%v", errA, errB, errC)
	}
	if collector.calls.Load() != 1 {
		t.Fatalf("expected strictly 1 target probe across A/B/C, got %d", collector.calls.Load())
	}
	if reusedB || !reusedC || !reusedA {
		t.Fatalf("expected B original and A/C reused, got reused=(A:%v B:%v C:%v)", reusedA, reusedB, reusedC)
	}
	if snapB.TargetGeneration == nil || *snapB.TargetGeneration != 2 ||
		snapC.TargetGeneration == nil || *snapC.TargetGeneration != 2 ||
		snapA.TargetGeneration == nil || *snapA.TargetGeneration != 2 {
		t.Fatalf("expected all snapshots on gen 2, got A=%v B=%v C=%v", snapA.TargetGeneration, snapB.TargetGeneration, snapC.TargetGeneration)
	}
}

type pausingDiagRepo struct {
	DBDiagnosticsRepository
	inner     *fakeForensicsDiagRepo
	mu        sync.Mutex
	pauseOnce bool
	paused    bool
	onRead    chan struct{}
	resume    chan struct{}
}

func (p *pausingDiagRepo) GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	return p.inner.GetLiveResourceInfo(ctx, resourceID)
}

func (p *pausingDiagRepo) GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	st, err := p.inner.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	p.mu.Lock()
	shouldPause := p.pauseOnce && !p.paused
	if shouldPause {
		p.paused = true
	}
	p.mu.Unlock()
	if shouldPause {
		close(p.onRead)
		<-p.resume
	}
	return st, err
}

func TestIncidentForensicsService_DelayedSweepPreservesOriginalMeasurementTime(t *testing.T) {
	// P1 #4: Sweep measures at t=0, worker dequeues job at t=20s.
	// SourceCapturedAt MUST be t=0 (not t=20s), so cooldown expires at t=90s (not t=110s)!
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: t0.Add(20 * time.Second)} // 20s queue delay!
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)
	repo := newFakeForensicsRepo()
	collector := &fakeForensicsCollector{
		ov: dbdiag.OverviewResult{
			Status:       model.DBDiagStatusHealthy,
			CapturedAt:   t0.Add(100 * time.Second),
			Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)

	preOv := dbdiag.OverviewResult{
		Status:       model.DBDiagStatusCritical,
		CapturedAt:   t0, // Measured at t=0!
		Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
	}
	stateCopy := *diagRepo.state
	sweepSnap, reused, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID:           401,
		ResourceID:           42,
		TriggerSource:        model.ForensicsTriggerDBDiagAutoIncident,
		PreCollectedOverview: &preOv,
		PreCollectedTarget:   &stateCopy,
	}, nil, false)
	if err != nil || reused {
		t.Fatalf("sweep capture failed: reused=%v err=%v", reused, err)
	}
	if sweepSnap.SourceCapturedAt == nil || !sweepSnap.SourceCapturedAt.Equal(t0) {
		t.Fatalf("SourceCapturedAt = %v, want original measurement time %v (not worker time %v)", sweepSnap.SourceCapturedAt, t0, t0.Add(20*time.Second))
	}

	// At t=85s (85s after t=0, within 90s): MUST reuse!
	clk.Set(t0.Add(85 * time.Second))
	_, reusedAt85, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 402, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil || !reusedAt85 || collector.calls.Load() != 0 {
		t.Fatalf("expected reuse at t=85s, got reused=%v calls=%d err=%v", reusedAt85, collector.calls.Load(), err)
	}

	// At t=100s (100s after t=0, past 90s even though only 80s after worker dequeue at t=20s): MUST NOT reuse!
	clk.Set(t0.Add(100 * time.Second))
	freshAt100, reusedAt100, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
		IncidentID: 403, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated,
	}, nil, false)
	if err != nil || reusedAt100 || freshAt100.IsClone || collector.calls.Load() != 1 {
		t.Fatalf("delayed sweep measurement must expire at t=90s (not t=110s); at t=100s got reused=%v isClone=%v calls=%d err=%v", reusedAt100, freshAt100.IsClone, collector.calls.Load(), err)
	}
}

type blockingWorkloadRepo struct {
	fakeWorkloadRepo
	delay time.Duration
}

func (b *blockingWorkloadRepo) ListTableWorkloadSnapshots(ctx context.Context, _ uint64, _ uint64, _, _ time.Time, _ string) ([]model.DBTableWorkloadSnapshotRow, bool, error) {
	select {
	case <-time.After(b.delay):
		return nil, false, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func TestIncidentForensicsService_EnrichmentTimeoutDowngradesToPartialAndHardDeadlineBoundsCleanup(t *testing.T) {
	// P1 #5:
	// 1. Overview succeeds quickly, but workload enrichment times out -> MUST downgrade
	//    captureStatus to partial (NOT succeeded) with reason & honest captureDurationMs!
	// 2. Blocking persistence & release stay inside the single hard capture budget!
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)

	t.Run("enrichment timeout downgrades succeeded to partial", func(t *testing.T) {
		repo := newFakeForensicsRepo()
		wlRepo := &blockingWorkloadRepo{delay: 500 * time.Millisecond}
		collector := &fakeForensicsCollector{
			ov: dbdiag.OverviewResult{
				Status:       model.DBDiagStatusHealthy,
				CapturedAt:   now,
				Capabilities: model.DBDiagCapabilities{Sessions: model.DBDiagCapAvailable, Locks: model.DBDiagCapAvailable},
			},
		}
		svc := NewIncidentForensicsService(repo, diagRepo, wlRepo, keyring, collector, config.DBDiagnosticsConfig{}, clk)
		svc.captureBudget = 180 * time.Millisecond

		snap, _, err := svc.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 501, ResourceID: 42, TriggerSource: model.ForensicsTriggerManual,
		}, nil, true)
		if err != nil {
			t.Fatalf("enrichment timeout capture: %v", err)
		}
		if snap.CaptureStatus != model.ForensicsStatusPartial {
			t.Fatalf("enrichment timeout must downgrade captureStatus to partial, got %q", snap.CaptureStatus)
		}
		if snap.ErrorSummary == nil || !strings.Contains(*snap.ErrorSummary, "timed out") {
			t.Fatalf("expected enrichment timeout reason in ErrorSummary, got %v", snap.ErrorSummary)
		}
		if snap.CaptureDurationMs < 100 {
			t.Fatalf("expected CaptureDurationMs to include enrichment wait, got %dms", snap.CaptureDurationMs)
		}
	})

	t.Run("blocking persistence and release remain bounded by single hard budget", func(t *testing.T) {
		repo := newFakeForensicsRepo()
		repo.persistDelay = 800 * time.Millisecond
		repo.releaseDelay = 400 * time.Millisecond
		collector := &fakeForensicsCollector{
			fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
				<-ctx.Done()
				return dbdiag.OverviewResult{}, ctx.Err()
			},
		}
		svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
		svc.captureBudget = 250 * time.Millisecond

		start := time.Now()
		_, _, _ = svc.captureForIncident(context.Background(), ForensicsCaptureJob{
			IncidentID: 502, ResourceID: 42, TriggerSource: model.ForensicsTriggerManual,
		}, nil, true)
		elapsed := time.Since(start)
		if elapsed > 450*time.Millisecond {
			t.Fatalf("probe timeout + blocking persist/release escaped hard 250ms budget: took %v", elapsed)
		}
	})
}

func TestIncidentForensicsService_RootlessLockCycleNeverFabricatesRootBlocker(t *testing.T) {
	// P1 #6: Mutual wait cycle 201 <-> 202 where BlockedSessions=2 and NO session has
	// IsRootBlocker=true. RootBlockers MUST remain empty [] and lock_blocking_chain RCA
	// MUST emit a truthful cycle/contention summary without fabricating rootBlockerSessionId!
	blocked := uint64(2)
	rootCnt := uint64(0)
	waitMs := uint64(7500)
	ov := dbdiag.OverviewResult{
		Status: model.DBDiagStatusCritical,
		Locks: model.DBDiagLockSummary{
			BlockedSessions:  &blocked,
			RootBlockerCount: &rootCnt,
			MaxLockWaitMs:    &waitMs,
			PartialTree:      true,
			Sessions: []model.DBDiagSessionItem{
				{SessionID: "201", Command: "Query", State: "Updating", TimeSec: 15, IsRootBlocker: false, BlockedCount: 1},
				{SessionID: "202", Command: "Query", State: "Updating", TimeSec: 15, IsRootBlocker: false, BlockedCount: 1},
			},
		},
	}

	var payload model.ForensicsSnapshotPayload
	populateForensicsPayloadFromOverview(&payload, ov)
	if len(payload.RootBlockers) != 0 {
		t.Fatalf("rootless lock cycle 201<->202 must leave RootBlockers empty, got %+v", payload.RootBlockers)
	}
	if payload.BlockedSessions == nil || *payload.BlockedSessions != 2 {
		t.Fatalf("expected aggregate BlockedSessions=2 preserved, got %v", payload.BlockedSessions)
	}

	resID := uint64(42)
	rca := EvaluateDeterministicForensicsRCA(ForensicsRCAInput{
		ResourceID:    &resID,
		Engine:        model.DBDiagEngineMySQL,
		CaptureStatus: model.ForensicsStatusSucceeded,
		CapturedAt:    time.Now().UTC(),
		Payload:       payload,
	})
	if len(rca.Conclusions) == 0 || rca.Conclusions[0].Code != model.ForensicsRCALockBlockingChain {
		t.Fatalf("expected lock_blocking_chain conclusion, got %+v", rca.Conclusions)
	}
	c := rca.Conclusions[0]
	for _, ev := range c.Evidence {
		if ev.Label == "rootBlockerSessionId" {
			t.Fatalf("rootless lock cycle must NOT fabricate rootBlockerSessionId evidence: %+v", c.Evidence)
		}
	}
	if strings.Contains(c.Summary, "201") || strings.Contains(c.Summary, "202") || !strings.Contains(strings.ToLower(c.Summary), "cycle") {
		t.Fatalf("expected truthful cycle/contention summary without fabricated session ID, got %q", c.Summary)
	}
}

func TestIncidentForensicsService_ForcedShutdownAccountsQueuedJobsAndUnblocksWorkers(t *testing.T) {
	// P2 #22: All 4 workers occupied + 2 queued jobs under a short cancel context.
	// Stop(ctx) MUST cancel workers, unblock cleanup, and account all still-queued
	// jobs into DroppedJobs before returning.
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, diagRepo := makeTestForensicsKeyringAndState(t, 42, 1)
	repo := newFakeForensicsRepo()
	repo.persistDelay = 2 * time.Second // slow detached persistence if entered

	workerStarted := make(chan struct{}, forensicsWorkerCount)
	collector := &fakeForensicsCollector{
		fn: func(ctx context.Context) (dbdiag.OverviewResult, error) {
			workerStarted <- struct{}{}
			<-ctx.Done()
			return dbdiag.OverviewResult{}, ctx.Err()
		},
	}

	svc := NewIncidentForensicsService(repo, diagRepo, nil, keyring, collector, config.DBDiagnosticsConfig{}, clk)
	svc.claimWaitInterval = 5 * time.Millisecond
	svc.Start()

	// Occupy all 4 workers with distinct resource IDs so they all enter CollectOverview immediately.
	// Use a multi-resource diagRepo wrapper returning valid state for resource IDs 101..106.
	for i := uint64(1); i <= uint64(forensicsWorkerCount); i++ {
		if !svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 600 + i, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) {
			t.Fatalf("failed to enqueue worker job %d", i)
		}
	}
	// Wait until worker 1 is actively probing (workers 2..4 are waiting on claim or probing).
	<-workerStarted
	// Give workers 2..4 a moment to pull jobs 2..4 from s.jobs channel into active wait/probe.
	time.Sleep(30 * time.Millisecond)

	// Enqueue 2 extra jobs that will definitely sit queued in s.jobs while all 4 workers are occupied.
	if !svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 610, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) ||
		!svc.EnqueueAutoCapture(ForensicsCaptureJob{IncidentID: 611, ResourceID: 42, TriggerSource: model.ForensicsTriggerAlertCreated}) {
		t.Fatal("failed to enqueue additional queued jobs")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := svc.Stop(stopCtx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on forced stop, got %v", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("forced Stop took too long: %v", elapsed)
	}
	stats := svc.Stats()
	if stats.DroppedJobs < 2 {
		t.Fatalf("expected at least 2 queued jobs accounted into DroppedJobs before Stop returned, got %+v", stats)
	}
	if total := stats.CompletedJobs + stats.FailedJobs + stats.DroppedJobs; total != 6 {
		t.Fatalf("expected all 6 submitted jobs accounted (completed+failed+dropped=6), got %+v", stats)
	}
}
