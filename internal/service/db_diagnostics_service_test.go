package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeDBDiagRepo struct {
	mu           sync.Mutex
	creds        map[uint64]model.DBDiagCredentialRecord
	targets      map[uint64]model.DBDiagTarget
	generations  map[uint64]uint64
	resources    map[uint64]DBDiagLiveResourceInfo
	snapshots    []model.DBDiagSnapshotRecord
	nextID       uint64
	outScope     bool
	testAuditCnt int

	recordTestErr     error
	recordSnapshotErr error
	onBeforeUpdate    func()
	onBeforeTestWrite func()
}

func newFakeDBDiagRepo() *fakeDBDiagRepo {
	return &fakeDBDiagRepo{
		creds:       make(map[uint64]model.DBDiagCredentialRecord),
		targets:     make(map[uint64]model.DBDiagTarget),
		generations: make(map[uint64]uint64),
		resources:   make(map[uint64]DBDiagLiveResourceInfo),
		nextID:      1,
	}
}

func (f *fakeDBDiagRepo) ListCredentials(context.Context) ([]model.DBDiagCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.DBDiagCredential, 0, len(f.creds))
	for _, c := range f.creds {
		out = append(out, c.DBDiagCredential)
	}
	return out, nil
}

func (f *fakeDBDiagRepo) GetCredentialByID(_ context.Context, id uint64) (*model.DBDiagCredentialRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.creds[id]
	if !ok {
		return nil, ErrDBDiagCredentialNotFound
	}
	cp := c
	return &cp, nil
}

func (f *fakeDBDiagRepo) CreateCredentialWithAudit(_ context.Context, _ uint64, rec model.DBDiagCredentialRecord, now time.Time) (model.DBDiagCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec.ID = f.nextID
	f.nextID++
	rec.Version = 1
	rec.RotatedAt = now
	rec.CreatedAt = now
	rec.UpdatedAt = now
	f.creds[rec.ID] = rec
	return rec.DBDiagCredential, nil
}

func (f *fakeDBDiagRepo) UpdateCredentialWithAudit(_ context.Context, actorUserID, id uint64, name string, newCT, newKeyID *string, loadedVersion uint64, expectedVersion *uint64, now time.Time) (model.DBDiagCredential, error) {
	if f.onBeforeUpdate != nil {
		f.onBeforeUpdate()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.creds[id]
	if !ok {
		return model.DBDiagCredential{}, ErrDBDiagCredentialNotFound
	}
	if cur.Version != loadedVersion || (expectedVersion != nil && cur.Version != *expectedVersion) {
		return model.DBDiagCredential{}, ErrDBDiagCredentialConflict
	}
	cur.Name = name
	if newCT != nil && newKeyID != nil {
		cur.DSNCiphertext = *newCT
		cur.KeyID = *newKeyID
		cur.RotatedAt = now
		cur.LastTestedAt = nil
		cur.LastTestFlavor = nil
		cur.LastTestVersion = nil
		cur.LastCapabilities = nil
	}
	cur.Version++
	u := actorUserID
	cur.UpdatedByUserID = &u
	cur.UpdatedAt = now
	f.creds[id] = cur
	return cur.DBDiagCredential, nil
}

func (f *fakeDBDiagRepo) DeleteCredentialWithAudit(_ context.Context, _, id uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.creds[id]; !ok {
		return ErrDBDiagCredentialNotFound
	}
	for _, t := range f.targets {
		if t.DiagCredentialID == id || (t.RemediationCredentialID != nil && *t.RemediationCredentialID == id) {
			return ErrDBDiagCredentialInUse
		}
	}
	delete(f.creds, id)
	return nil
}

func (f *fakeDBDiagRepo) RecordCredentialTestWithAudit(_ context.Context, _, id, expectedVersion uint64, flavor, version string, caps *model.DBDiagCapabilities, _, _ bool, now time.Time) error {
	if f.onBeforeTestWrite != nil {
		f.onBeforeTestWrite()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordTestErr != nil {
		return f.recordTestErr
	}
	cur, ok := f.creds[id]
	if !ok {
		return ErrDBDiagCredentialNotFound
	}
	if cur.Version != expectedVersion {
		return ErrDBDiagCredentialConflict
	}
	t := now
	cur.LastTestedAt = &t
	cur.LastTestFlavor = nil
	if flavor != "" {
		fl := flavor
		cur.LastTestFlavor = &fl
	}
	cur.LastTestVersion = nil
	if version != "" {
		v := version
		cur.LastTestVersion = &v
	}
	cur.LastCapabilities = caps
	f.creds[id] = cur
	f.testAuditCnt++
	return nil
}

func (f *fakeDBDiagRepo) GetLiveResourceInfo(_ context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.resources[resourceID]
	if !ok {
		return nil, nil
	}
	cp := r
	return &cp, nil
}

func (f *fakeDBDiagRepo) ListTargets(context.Context) ([]model.DBDiagTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.DBDiagTarget, 0, len(f.targets))
	for _, t := range f.targets {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeDBDiagRepo) GetTargetByID(_ context.Context, id uint64) (*model.DBDiagTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.targets[id]
	if !ok {
		return nil, ErrDBDiagTargetNotFound
	}
	cp := t
	return &cp, nil
}

func (f *fakeDBDiagRepo) GetTargetWithLiveStateByResourceID(_ context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.outScope {
		return &DBDiagTargetWithLiveState{OutOfScope: true}, nil
	}
	for _, t := range f.targets {
		if t.ResourceID == resourceID {
			live := f.resources[resourceID]
			cred := f.creds[t.DiagCredentialID]
			return &DBDiagTargetWithLiveState{Target: t, Live: live, DiagCred: cred}, nil
		}
	}
	return nil, nil
}

func (f *fakeDBDiagRepo) CreateTargetWithAudit(_ context.Context, _ uint64, rec model.DBDiagTarget, now time.Time) (model.DBDiagTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.targets {
		if existing.ResourceID == rec.ResourceID {
			return model.DBDiagTarget{}, ErrDBDiagTargetConflict
		}
	}
	nextGen := f.generations[rec.ResourceID] + 1
	f.generations[rec.ResourceID] = nextGen
	rec.ID = f.nextID
	f.nextID++
	rec.TargetGeneration = nextGen
	rec.Version = 1
	rec.CreatedAt = now
	rec.UpdatedAt = now
	f.targets[rec.ID] = rec
	return rec, nil
}

func (f *fakeDBDiagRepo) UpdateTargetWithAudit(_ context.Context, actorUserID uint64, rec model.DBDiagTarget, bumpGen bool, loadedVersion uint64, expectedVersion *uint64, now time.Time) (model.DBDiagTarget, error) {
	if f.onBeforeUpdate != nil {
		f.onBeforeUpdate()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.targets[rec.ID]
	if !ok {
		return model.DBDiagTarget{}, ErrDBDiagTargetNotFound
	}
	if cur.Version != loadedVersion || (expectedVersion != nil && cur.Version != *expectedVersion) {
		return model.DBDiagTarget{}, ErrDBDiagTargetConflict
	}
	rec.TargetGeneration = cur.TargetGeneration
	if bumpGen {
		nextGen := f.generations[cur.ResourceID]
		if cur.TargetGeneration > nextGen {
			nextGen = cur.TargetGeneration
		}
		nextGen++
		f.generations[cur.ResourceID] = nextGen
		rec.TargetGeneration = nextGen
	}
	rec.Version = cur.Version + 1
	u := actorUserID
	rec.UpdatedByUserID = &u
	rec.UpdatedAt = now
	f.targets[rec.ID] = rec
	return rec, nil
}

func (f *fakeDBDiagRepo) DeleteTargetWithAudit(_ context.Context, _, id uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.targets[id]; !ok {
		return ErrDBDiagTargetNotFound
	}
	delete(f.targets, id)
	return nil
}

func (f *fakeDBDiagRepo) RecordOverviewSnapshot(_ context.Context, snap DBDiagOverviewSnapshotWrite) (DBDiagOverviewSnapshotWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordSnapshotErr != nil {
		return DBDiagOverviewSnapshotWriteResult{}, f.recordSnapshotErr
	}
	var currentTarget *model.DBDiagTarget
	for _, t := range f.targets {
		if t.ResourceID == snap.ResourceID {
			cp := t
			currentTarget = &cp
			break
		}
	}
	if currentTarget == nil || currentTarget.TargetGeneration != snap.ExpectedGeneration {
		return DBDiagOverviewSnapshotWriteResult{
			Persisted:    false,
			StaleBinding: true,
			Status:       snap.Status,
		}, nil
	}

	var delta *uint64
	if snap.DeadlockTotal != nil {
		measuredTime := snap.CapturedAt
		if snap.DeadlockMeasuredAt != nil && !snap.DeadlockMeasuredAt.IsZero() {
			measuredTime = *snap.DeadlockMeasuredAt
		}
		measuredAtStr := FormatDBDiagMeasuredAt(measuredTime)
		hasNewer := false
		var latestPrevTotal uint64
		var latestPrevMeasuredAt string
		var latestPrevID uint64
		hasPrev := false
		for i := range f.snapshots {
			s := f.snapshots[i]
			if s.ResourceID != snap.ResourceID || s.TargetGeneration != currentTarget.TargetGeneration {
				continue
			}
			prevTotal, prevMeasuredAt, ok := ExtractDeadlockMeasurementFromSummary(s.SummaryJSON)
			if !ok {
				// Exact same measurable-counter predicate for both hasNewer and priorBaseline.
				continue
			}
			if prevMeasuredAt > measuredAtStr {
				hasNewer = true
				break
			}
			if !hasPrev || prevMeasuredAt > latestPrevMeasuredAt || (prevMeasuredAt == latestPrevMeasuredAt && s.ID > latestPrevID) {
				hasPrev = true
				latestPrevTotal = prevTotal
				latestPrevMeasuredAt = prevMeasuredAt
				latestPrevID = s.ID
			}
		}
		if !hasNewer && hasPrev && *snap.DeadlockTotal >= latestPrevTotal {
			d := *snap.DeadlockTotal - latestPrevTotal
			delta = &d
		}
	}

	status := snap.Status
	summaryJSON := snap.SummaryJSON
	if snap.FinalizeWithDelta != nil {
		status, summaryJSON = snap.FinalizeWithDelta(delta)
	}
	id := uint64(len(f.snapshots) + 1)
	f.snapshots = append(f.snapshots, model.DBDiagSnapshotRecord{
		ID:               id,
		ResourceID:       snap.ResourceID,
		TargetGeneration: currentTarget.TargetGeneration,
		Engine:           snap.Engine,
		ServerFlavor:     snap.ServerFlavor,
		CapturedAt:       snap.CapturedAt,
		Status:           status,
		ActiveSessions:   snap.ActiveSessions,
		BlockedSessions:  snap.BlockedSessions,
		MaxLockWaitMs:    snap.MaxLockWaitMs,
		MaxTrxAgeSec:     snap.MaxTrxAgeSec,
		ReplicationLagMs: snap.ReplicationLagMs,
		DeadlockDelta:    delta,
		SummaryJSON:      json.RawMessage(summaryJSON),
		ErrorCode:        snap.ErrorCode,
	})
	return DBDiagOverviewSnapshotWriteResult{
		ID:            id,
		Persisted:     true,
		StaleBinding:  false,
		Status:        status,
		DeadlockDelta: delta,
	}, nil
}

func (f *fakeDBDiagRepo) ListSnapshots(_ context.Context, resourceID, targetGen uint64, _, _ int) ([]model.DBDiagSnapshotRecord, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.DBDiagSnapshotRecord
	for i := len(f.snapshots) - 1; i >= 0; i-- {
		s := f.snapshots[i]
		if s.ResourceID == resourceID && s.TargetGeneration == targetGen {
			out = append(out, s)
		}
	}
	return out, len(out), nil
}

type fakeDBDiagCollector struct {
	probeFn     func(ctx context.Context, dsn, kind string, policy dbdiag.DSNPolicy) (dbdiag.ProbeResult, error)
	overviewFn  func(ctx context.Context, dsn string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, thresholds model.DBDiagThresholds) (dbdiag.OverviewResult, error)
	remediateFn func(ctx context.Context, dsn string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, in dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error)

	probeRes    dbdiag.ProbeResult
	probeErr    error
	overviewRes dbdiag.OverviewResult
	overviewErr error
	remRes      dbdiag.RemediationOutcome
	remErr      error
}

func (f *fakeDBDiagCollector) ProbeCredential(ctx context.Context, _, dsn, kind string, policy dbdiag.DSNPolicy) (dbdiag.ProbeResult, error) {
	if f.probeFn != nil {
		return f.probeFn(ctx, dsn, kind, policy)
	}
	return f.probeRes, f.probeErr
}

func (f *fakeDBDiagCollector) CollectOverview(ctx context.Context, _, dsn string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, thresholds model.DBDiagThresholds, _ dbdiag.CollectOptions) (dbdiag.OverviewResult, error) {
	if f.overviewFn != nil {
		return f.overviewFn(ctx, dsn, policy, pin, thresholds)
	}
	return f.overviewRes, f.overviewErr
}

func (f *fakeDBDiagCollector) ExecuteRemediation(ctx context.Context, dsn string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, in dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
	if f.remediateFn != nil {
		return f.remediateFn(ctx, dsn, policy, pin, in)
	}
	return f.remRes, f.remErr
}

func makeFullThresholdsInput(lockWarn, lockCrit, trxWarn, trxCrit uint64, lagWarn, lagCrit int64, blkWarn, blkCrit, dlWarn, dlCrit uint64) *model.DBDiagThresholdsInput {
	return &model.DBDiagThresholdsInput{
		LockWaitWarningMs:        &lockWarn,
		LockWaitCriticalMs:       &lockCrit,
		TrxAgeWarningSec:         &trxWarn,
		TrxAgeCriticalSec:        &trxCrit,
		ReplicationLagWarningMs:  &lagWarn,
		ReplicationLagCriticalMs: &lagCrit,
		BlockedSessionsWarning:   &blkWarn,
		BlockedSessionsCritical:  &blkCrit,
		DeadlockDeltaWarning:     &dlWarn,
		DeadlockDeltaCritical:    &dlCrit,
	}
}

func TestDBDiagnosticsService_SecurityAndScopeBoundaries(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x42}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	repo := newFakeDBDiagRepo()
	repo.resources[10] = DBDiagLiveResourceInfo{
		ResourceID: 10, ResourceName: "orders-mysql-prod", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentName: "prod", EnvironmentTier: model.EnvironmentTierProduction,
		ProfileEngine: "mysql", ProfileHost: "10.0.1.10", ProfilePort: 3306,
	}

	activeCnt := uint64(3)
	blockedCnt := uint64(1)
	col := &fakeDBDiagCollector{
		probeRes: dbdiag.ProbeResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL80, Version: "8.0.40"},
			Capabilities: model.DBDiagCapabilities{Sessions: "available", Locks: "available", Replication: "available", Deadlocks: "available", SlowDigests: "available", Galera: "unsupported"},
		},
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL80, Version: "8.0.40"},
			Status:       model.DBDiagStatusWarning,
			CapturedAt:   time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
			Capabilities: model.DBDiagCapabilities{Sessions: "available", Locks: "available", Replication: "available", Deadlocks: "available", SlowDigests: "available", Galera: "unsupported"},
			Locks: model.DBDiagLockSummary{
				Status:          "available",
				ActiveSessions:  &activeCnt,
				BlockedSessions: &blockedCnt,
				Sessions:        []model.DBDiagSessionItem{{SessionID: "42", DBUser: "app", IsRootBlocker: true}},
				BlockingWaits:   []model.DBDiagLockWaitEdge{{WaiterSessionID: "43", BlockerSessionID: "42"}},
			},
			Replication: model.DBDiagReplicationSummary{Status: "available", Role: "standalone", Channels: []model.DBDiagReplicaChannel{}},
			Deadlocks:   model.DBDiagDeadlocksSummary{Status: "available", MetricEnabled: true},
			SlowDigests: model.DBDiagSlowDigestsSummary{Status: "available", Items: []model.DBDiagSlowDigestItem{{Digest: "abc123"}}},
		},
	}

	svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{IsProduction: true, AllowPrivate: true}, nil)

	globalAdmin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	scopedAdmin := AuthenticatedUser{ID: 2, Role: "admin", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false, TeamIDs: []uint64{1}}}
	scopedEditor := AuthenticatedUser{ID: 3, Role: "editor", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false, TeamIDs: []uint64{1}}}

	for _, actor := range []AuthenticatedUser{scopedAdmin, scopedEditor} {
		if _, err := svc.CreateCredential(context.Background(), actor, model.DBDiagCredentialCreateRequest{
			Name: "bad", Engine: "mysql", CredentialKind: "diagnostic_ro", DSN: "diag:pw@tcp(10.0.1.10:3306)/?tls=true",
		}); !errors.Is(err, ErrQueryCredentialForbidden) {
			t.Fatalf("actor %+v expected ErrQueryCredentialForbidden, got %v", actor, err)
		}
	}

	cred, err := svc.CreateCredential(context.Background(), globalAdmin, model.DBDiagCredentialCreateRequest{
		Name: "orders-ro", Engine: "mysql", CredentialKind: "diagnostic_ro", DSN: "diag:pw@tcp(10.0.1.10:3306)/?tls=true",
	})
	if err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	target, err := svc.CreateTarget(context.Background(), globalAdmin, model.DBDiagTargetCreateRequest{
		ResourceID: 10, Engine: "mysql", DiagCredentialID: cred.ID,
	})
	if err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}

	mfaMissingCtx := WithActorMFAState(context.Background(), false, true)
	if _, err := svc.GetOverview(mfaMissingCtx, globalAdmin, 10); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("GetOverview without MFA expected ErrMFAEnrollmentRequired, got %v", err)
	}
	if _, err := svc.GetHistory(mfaMissingCtx, globalAdmin, 10, 1, 20); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("GetHistory without MFA expected ErrMFAEnrollmentRequired, got %v", err)
	}

	mfaOKCtx := WithActorMFAState(context.Background(), true, true)
	adminOv, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
	if err != nil {
		t.Fatalf("admin GetOverview: %v", err)
	}
	if adminOv.DetailRedactedByScope || len(adminOv.Locks.Sessions) != 1 || len(adminOv.Locks.BlockingWaits) != 1 || len(adminOv.SlowDigests.Items) != 1 {
		t.Fatalf("global admin should see full session/blocker details: %+v", adminOv)
	}

	scopedOv, err := svc.GetOverview(mfaOKCtx, scopedEditor, 10)
	if err != nil {
		t.Fatalf("scoped GetOverview: %v", err)
	}
	if !scopedOv.DetailRedactedByScope || len(scopedOv.Locks.Sessions) != 0 || len(scopedOv.Locks.BlockingWaits) != 0 || len(scopedOv.SlowDigests.Items) != 0 {
		t.Fatalf("scoped editor MUST have whole-instance session/blocker/digest rows redacted: %+v", scopedOv)
	}
	if scopedOv.Locks.ActiveSessions == nil || *scopedOv.Locks.ActiveSessions != 3 || scopedOv.Locks.BlockedSessions == nil || *scopedOv.Locks.BlockedSessions != 1 {
		t.Fatalf("scoped editor must still receive aggregate counts: %+v", scopedOv.Locks)
	}

	live := repo.resources[10]
	live.ProfileHost = "10.0.1.99"
	repo.resources[10] = live
	if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); !errors.Is(err, ErrDBDiagTargetDrift) {
		t.Fatalf("drifted CMDB host expected ErrDBDiagTargetDrift, got %v", err)
	}

	newDSN := "diag:pw@tcp(10.0.1.99:3306)/?tls=true"
	if _, err := svc.UpdateCredential(context.Background(), globalAdmin, cred.ID, model.DBDiagCredentialUpdateRequest{DSN: &newDSN}); err != nil {
		t.Fatalf("rotate cred DSN: %v", err)
	}
	rebound, err := svc.UpdateTarget(context.Background(), globalAdmin, target.ID, model.DBDiagTargetUpdateRequest{RebindEndpoint: true})
	if err != nil {
		t.Fatalf("rebind target: %v", err)
	}
	if rebound.TargetGeneration != 2 || rebound.BoundHost != "10.0.1.99" {
		t.Fatalf("expected generation=2 boundHost=10.0.1.99, got %+v", rebound)
	}
	histAfterRebind, err := svc.GetHistory(mfaOKCtx, globalAdmin, 10, 1, 20)
	if err != nil {
		t.Fatalf("GetHistory after rebind: %v", err)
	}
	if histAfterRebind.TargetGeneration != 2 || len(histAfterRebind.Items) != 0 {
		t.Fatalf("expected 0 generation-1 snapshots leaked after rebind to generation 2, got %+v", histAfterRebind)
	}

	repo.outScope = true
	if _, err := svc.GetOverview(mfaOKCtx, scopedEditor, 10); !errors.Is(err, ErrDBDiagTargetNotFound) {
		t.Fatalf("out-of-scope target expected ErrDBDiagTargetNotFound, got %v", err)
	}
}

func TestDBDiagnosticsService_HardeningRegressions(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x44}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	globalAdmin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	mfaOKCtx := WithActorMFAState(context.Background(), true, true)

	newFixture := func() (*DBDiagnosticsService, *fakeDBDiagRepo, *fakeDBDiagCollector, model.DBDiagCredential, model.DBDiagTarget) {
		repo := newFakeDBDiagRepo()
		repo.resources[10] = DBDiagLiveResourceInfo{
			ResourceID: 10, ResourceName: "orders-db", ResourceType: "database_instance",
			EnvironmentID: 1, EnvironmentName: "staging", EnvironmentTier: "staging",
			ProfileEngine: "mysql", ProfileHost: "10.0.1.10", ProfilePort: 3306,
		}
		col := &fakeDBDiagCollector{
			probeRes: dbdiag.ProbeResult{
				Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL84, Version: "8.4.3"},
				Capabilities: model.DBDiagCapabilities{Sessions: "available", Locks: "available", Replication: "available", Deadlocks: "available", SlowDigests: "available", Galera: "unsupported"},
			},
			overviewRes: dbdiag.OverviewResult{
				Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL84, Version: "8.4.3"},
				Status:       model.DBDiagStatusHealthy,
				CapturedAt:   time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
				Capabilities: model.DBDiagCapabilities{Sessions: "available", Locks: "available", Replication: "available", Deadlocks: "available", SlowDigests: "available", Galera: "unsupported"},
				Locks:        model.DBDiagLockSummary{Status: "available"},
				Replication:  model.DBDiagReplicationSummary{Status: "available", Role: "standalone"},
				Deadlocks:    model.DBDiagDeadlocksSummary{Status: "available", MetricEnabled: true},
				SlowDigests:  model.DBDiagSlowDigestsSummary{Status: "available"},
			},
		}
		svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{IsProduction: false, AllowPrivate: true}, nil)
		cred, err := svc.CreateCredential(context.Background(), globalAdmin, model.DBDiagCredentialCreateRequest{
			Name: "ro-cred", Engine: "mysql", CredentialKind: "diagnostic_ro", DSN: "diag:pw@tcp(10.0.1.10:3306)/",
		})
		if err != nil {
			t.Fatalf("CreateCredential: %v", err)
		}
		target, err := svc.CreateTarget(context.Background(), globalAdmin, model.DBDiagTargetCreateRequest{
			ResourceID: 10, Engine: "mysql", DiagCredentialID: cred.ID,
		})
		if err != nil {
			t.Fatalf("CreateTarget: %v", err)
		}
		return svc, repo, col, cred, target
	}

	t.Run("P0-1: delete + recreate advances generation even with 0 snapshots and drops late old-gen completion", func(t *testing.T) {
		svc, repo, col, cred, target := newFixture()
		if target.TargetGeneration != 1 {
			t.Fatalf("initial generation = %d, want 1", target.TargetGeneration)
		}
		// Delete without writing any snapshot, then recreate -> generation MUST be 2!
		if err := svc.DeleteTarget(context.Background(), globalAdmin, target.ID); err != nil {
			t.Fatalf("DeleteTarget: %v", err)
		}
		recreated, err := svc.CreateTarget(context.Background(), globalAdmin, model.DBDiagTargetCreateRequest{
			ResourceID: 10, Engine: "mysql", DiagCredentialID: cred.ID,
		})
		if err != nil {
			t.Fatalf("recreate target: %v", err)
		}
		if recreated.TargetGeneration != 2 {
			t.Fatalf("recreated generation after 0-snapshot delete = %d, want 2", recreated.TargetGeneration)
		}

		// Simulate an in-flight overview on generation 2 while target is deleted and recreated as generation 3.
		dlTen := uint64(10)
		col.overviewFn = func(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, model.DBDiagThresholds) (dbdiag.OverviewResult, error) {
			if err := svc.DeleteTarget(context.Background(), globalAdmin, recreated.ID); err != nil {
				return dbdiag.OverviewResult{}, err
			}
			t3, err := svc.CreateTarget(context.Background(), globalAdmin, model.DBDiagTargetCreateRequest{
				ResourceID: 10, Engine: "mysql", DiagCredentialID: cred.ID,
			})
			if err != nil {
				return dbdiag.OverviewResult{}, err
			}
			if t3.TargetGeneration != 3 {
				t.Errorf("generation 3 expected, got %d", t3.TargetGeneration)
			}
			ov := col.overviewRes
			ov.Deadlocks.TotalCount = &dlTen
			return ov, nil
		}
		if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); err != nil {
			t.Fatalf("in-flight GetOverview: %v", err)
		}
		// Late gen-2 completion must NOT have been persisted into gen 2 or gen 3!
		if len(repo.snapshots) != 0 {
			t.Fatalf("expected 0 snapshots persisted from stale gen-2 completion, got %+v", repo.snapshots)
		}
		// First observation on gen 3 must start with empty history and Delta=nil.
		col.overviewFn = nil
		dlEleven := uint64(11)
		col.overviewRes.Deadlocks.TotalCount = &dlEleven
		ov3, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
		if err != nil {
			t.Fatalf("gen-3 first GetOverview: %v", err)
		}
		if ov3.TargetGeneration != 3 || ov3.Deadlocks.Delta != nil {
			t.Fatalf("gen-3 first overview must have gen=3 and delta=nil, got gen=%d delta=%v", ov3.TargetGeneration, ov3.Deadlocks.Delta)
		}
	})

	t.Run("P1-9: stale partial edit without expectedVersion returns conflict for both targets and credentials", func(t *testing.T) {
		svc, repo, _, cred, target := newFixture()
		enabledFalse := false
		// Simulate concurrent target update advancing version from 1 -> 2 after read, before locked write.
		repo.onBeforeUpdate = func() {
			repo.mu.Lock()
			cur := repo.targets[target.ID]
			cur.Version++
			repo.targets[target.ID] = cur
			repo.mu.Unlock()
		}
		if _, err := svc.UpdateTarget(context.Background(), globalAdmin, target.ID, model.DBDiagTargetUpdateRequest{
			Enabled: &enabledFalse,
		}); !errors.Is(err, ErrDBDiagTargetConflict) {
			t.Fatalf("stale partial target update without expectedVersion = %v, want ErrDBDiagTargetConflict", err)
		}

		// Simulate concurrent credential rotation advancing version from 1 -> 2 after read, before locked write.
		repo.onBeforeUpdate = func() {
			repo.mu.Lock()
			cur := repo.creds[cred.ID]
			cur.Version++
			repo.creds[cred.ID] = cur
			repo.mu.Unlock()
		}
		renamed := "renamed-stale"
		if _, err := svc.UpdateCredential(context.Background(), globalAdmin, cred.ID, model.DBDiagCredentialUpdateRequest{
			Name: &renamed,
		}); !errors.Is(err, ErrDBDiagCredentialConflict) {
			t.Fatalf("stale partial credential update without expectedVersion = %v, want ErrDBDiagCredentialConflict", err)
		}
	})

	t.Run("P1-10: DSN rotation clears last-test metadata, rename preserves it, mid-probe rotation rejects stale test write", func(t *testing.T) {
		svc, repo, col, cred, _ := newFixture()
		if _, err := svc.TestCredential(context.Background(), globalAdmin, cred.ID); err != nil {
			t.Fatalf("initial TestCredential: %v", err)
		}
		afterTest, _ := repo.GetCredentialByID(context.Background(), cred.ID)
		if afterTest.LastTestedAt == nil || afterTest.LastTestFlavor == nil || afterTest.LastCapabilities == nil {
			t.Fatalf("expected populated last-test metadata, got %+v", afterTest)
		}

		// Rename only preserves last-test metadata.
		newName := "ro-cred-renamed"
		renamed, err := svc.UpdateCredential(context.Background(), globalAdmin, cred.ID, model.DBDiagCredentialUpdateRequest{Name: &newName})
		if err != nil {
			t.Fatalf("rename credential: %v", err)
		}
		if renamed.LastTestedAt == nil || renamed.LastTestFlavor == nil {
			t.Fatalf("rename should preserve last-test metadata, got %+v", renamed)
		}

		// DSN rotation clears all 4 last-test columns.
		rotDSN := "diag2:pw2@tcp(10.0.1.10:3306)/"
		rotated, err := svc.UpdateCredential(context.Background(), globalAdmin, cred.ID, model.DBDiagCredentialUpdateRequest{DSN: &rotDSN})
		if err != nil {
			t.Fatalf("rotate credential: %v", err)
		}
		if rotated.LastTestedAt != nil || rotated.LastTestFlavor != nil || rotated.LastTestVersion != nil || rotated.LastCapabilities != nil {
			t.Fatalf("DSN rotation must clear all last-test columns, got %+v", rotated)
		}

		// Rotation while probe is in flight MUST NOT overwrite metadata or record stale audit.
		auditBefore := repo.testAuditCnt
		col.probeFn = func(context.Context, string, string, dbdiag.DSNPolicy) (dbdiag.ProbeResult, error) {
			rot2 := "diag3:pw3@tcp(10.0.1.10:3306)/"
			if _, rErr := svc.UpdateCredential(context.Background(), globalAdmin, cred.ID, model.DBDiagCredentialUpdateRequest{DSN: &rot2}); rErr != nil {
				return dbdiag.ProbeResult{}, rErr
			}
			return col.probeRes, nil
		}
		if _, err := svc.TestCredential(context.Background(), globalAdmin, cred.ID); !errors.Is(err, ErrDBDiagCredentialConflict) {
			t.Fatalf("in-flight rotated probe expected ErrDBDiagCredentialConflict, got %v", err)
		}
		afterRace, _ := repo.GetCredentialByID(context.Background(), cred.ID)
		if afterRace.LastTestedAt != nil || repo.testAuditCnt != auditBefore {
			t.Fatalf("stale probe must not write metadata or audit: cred=%+v audits=%d (was %d)", afterRace, repo.testAuditCnt, auditBefore)
		}
	})

	t.Run("P1-11: persistence failures propagate on overview success, overview unreachable, and probe paths", func(t *testing.T) {
		svc, repo, col, cred, _ := newFixture()
		dbDown := errors.New("storage write failed")

		repo.recordSnapshotErr = dbDown
		if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); !errors.Is(err, dbDown) {
			t.Fatalf("overview success snapshot write failure swallowed: got %v, want %v", err, dbDown)
		}

		col.overviewErr = dbdiag.ErrTargetUnreachable
		if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); !errors.Is(err, dbDown) {
			t.Fatalf("overview unreachable snapshot write failure swallowed: got %v, want %v", err, dbDown)
		}

		repo.recordTestErr = dbDown
		col.probeErr = dbdiag.ErrTargetUnreachable
		if _, err := svc.TestCredential(context.Background(), globalAdmin, cred.ID); !errors.Is(err, dbDown) {
			t.Fatalf("failed probe metadata write failure swallowed: got %v, want %v", err, dbDown)
		}
	})

	t.Run("P1-12: concurrent reversed measurement order, newer unreachable row, equal timestamps, and counter reset", func(t *testing.T) {
		t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

		t.Run("Case A: concurrent B measures 10 before A measures 11, A commits first -> exactly one warning", func(t *testing.T) {
			svc, _, col, _, _ := newFixture()
			// Baseline at t0: total 10.
			dl10 := uint64(10)
			m0 := t0
			col.overviewRes.CapturedAt = t0
			col.overviewRes.Deadlocks.TotalCount = &dl10
			col.overviewRes.Deadlocks.MeasuredAt = &m0
			ov0, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ov0.Deadlocks.Delta != nil {
				t.Fatalf("baseline overview: ov=%+v err=%v", ov0.Deadlocks, err)
			}

			// Controlled concurrent interleaving of Request A (starts first, measures later at t+200ms)
			// and Request B (starts second, measures earlier at t+100ms, commits after A).
			aStarted := make(chan struct{})
			bMeasured := make(chan struct{})
			aCommitted := make(chan struct{})
			var callSeqMu sync.Mutex
			callSeq := 0
			col.overviewFn = func(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, model.DBDiagThresholds) (dbdiag.OverviewResult, error) {
				callSeqMu.Lock()
				callSeq++
				myCall := callSeq
				callSeqMu.Unlock()

				if myCall == 1 {
					// Request A: starts first (capturedAt = t+1s), waits until B measures 10, then measures 11 at t+200ms.
					close(aStarted)
					<-bMeasured
					dl11 := uint64(11)
					mA := t0.Add(200 * time.Millisecond)
					ov := col.overviewRes
					ov.CapturedAt = t0.Add(1 * time.Second)
					ov.Deadlocks.TotalCount = &dl11
					ov.Deadlocks.MeasuredAt = &mA
					return ov, nil
				}
				// Request B: starts second (capturedAt = t+2s), measures 10 earlier at t+100ms, stalls until A commits!
				dlB := uint64(10)
				mB := t0.Add(100 * time.Millisecond)
				close(bMeasured)
				<-aCommitted
				ov := col.overviewRes
				ov.CapturedAt = t0.Add(2 * time.Second)
				ov.Deadlocks.TotalCount = &dlB
				ov.Deadlocks.MeasuredAt = &mB
				return ov, nil
			}

			var ovA, ovB model.DBDiagOverviewResponse
			var errA, errB error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				ovA, errA = svc.GetOverview(mfaOKCtx, globalAdmin, 10)
				close(aCommitted)
			}()
			<-aStarted
			go func() {
				defer wg.Done()
				ovB, errB = svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			}()
			wg.Wait()

			if errA != nil || errB != nil {
				t.Fatalf("concurrent overviews failed: errA=%v errB=%v", errA, errB)
			}
			if ovA.Deadlocks.Delta == nil || *ovA.Deadlocks.Delta != 1 || ovA.Status != model.DBDiagStatusWarning {
				t.Fatalf("Request A expected delta=1 status=warning, got delta=%v status=%s", ovA.Deadlocks.Delta, ovA.Status)
			}
			if ovB.Deadlocks.Delta != nil || ovB.Status != model.DBDiagStatusHealthy {
				t.Fatalf("Request B (older measurement committing after A) expected delta=nil status=healthy, got delta=%v status=%s", ovB.Deadlocks.Delta, ovB.Status)
			}

			// Request C measures 11 at t+300ms: MUST compare against A (t+200ms, 11) NOT B (t+100ms, 10) -> delta=0!
			col.overviewFn = nil
			dl11 := uint64(11)
			mC := t0.Add(300 * time.Millisecond)
			col.overviewRes.CapturedAt = t0.Add(3 * time.Second)
			col.overviewRes.Deadlocks.TotalCount = &dl11
			col.overviewRes.Deadlocks.MeasuredAt = &mC
			ovC, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil {
				t.Fatalf("Request C failed: %v", err)
			}
			if ovC.Deadlocks.Delta == nil || *ovC.Deadlocks.Delta != 0 || ovC.Status != model.DBDiagStatusHealthy {
				t.Fatalf("Request C expected delta=0 status=healthy (no double warning!), got delta=%v status=%s", ovC.Deadlocks.Delta, ovC.Status)
			}
		})

		t.Run("Case B: newer unreachable snapshot commits before valid sample -> critical jump of 10 is preserved", func(t *testing.T) {
			svc, _, col, _, _ := newFixture()
			dl10 := uint64(10)
			m0 := t0
			col.overviewRes.CapturedAt = t0
			col.overviewRes.Deadlocks.TotalCount = &dl10
			col.overviewRes.Deadlocks.MeasuredAt = &m0
			if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); err != nil {
				t.Fatalf("baseline overview: %v", err)
			}

			aMeasured := make(chan struct{})
			uCommitted := make(chan struct{})
			var seqMu sync.Mutex
			seq := 0
			col.overviewFn = func(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, model.DBDiagThresholds) (dbdiag.OverviewResult, error) {
				seqMu.Lock()
				seq++
				mySeq := seq
				seqMu.Unlock()
				if mySeq == 1 {
					// Request A measures total=20 at t+100ms, waits for unreachable snapshot U to commit at t+200ms.
					close(aMeasured)
					<-uCommitted
					dl20 := uint64(20)
					mA := t0.Add(100 * time.Millisecond)
					ov := col.overviewRes
					ov.CapturedAt = t0.Add(100 * time.Millisecond)
					ov.Deadlocks.TotalCount = &dl20
					ov.Deadlocks.MeasuredAt = &mA
					return ov, nil
				}
				// Request U fails unreachable at a later wall clock time.
				return dbdiag.OverviewResult{}, dbdiag.ErrTargetUnreachable
			}

			var ovA model.DBDiagOverviewResponse
			var errA, errU error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				ovA, errA = svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			}()
			<-aMeasured
			go func() {
				defer wg.Done()
				_, errU = svc.GetOverview(mfaOKCtx, globalAdmin, 10)
				close(uCommitted)
			}()
			wg.Wait()

			if !errors.Is(errU, ErrDBDiagUnreachable) {
				t.Fatalf("expected unreachable error from Request U, got %v", errU)
			}
			if errA != nil {
				t.Fatalf("Request A failed: %v", errA)
			}
			if ovA.Deadlocks.Delta == nil || *ovA.Deadlocks.Delta != 10 || ovA.Status != model.DBDiagStatusCritical {
				t.Fatalf("Request A must preserve critical jump delta=10 despite newer unreachable row, got delta=%v status=%s", ovA.Deadlocks.Delta, ovA.Status)
			}

			// Follow-up Request C measuring 20 at t+300ms computes delta=0 (exactly one critical jump of 10 total).
			col.overviewFn = nil
			dl20 := uint64(20)
			mC := t0.Add(300 * time.Millisecond)
			col.overviewRes.CapturedAt = t0.Add(300 * time.Millisecond)
			col.overviewRes.Deadlocks.TotalCount = &dl20
			col.overviewRes.Deadlocks.MeasuredAt = &mC
			ovC, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ovC.Deadlocks.Delta == nil || *ovC.Deadlocks.Delta != 0 || ovC.Status != model.DBDiagStatusHealthy {
				t.Fatalf("Request C expected delta=0 status=healthy, got delta=%v status=%s err=%v", ovC.Deadlocks.Delta, ovC.Status, err)
			}
		})

		t.Run("Equal measurement timestamp (11,11 -> 1,0) and real counter reset (11 -> 2 -> nil, then 3 -> 1)", func(t *testing.T) {
			svc, _, col, _, _ := newFixture()
			t1 := t0.Add(5 * time.Second)
			t2 := t0.Add(10 * time.Second)
			t3 := t0.Add(15 * time.Second)

			dl10, dl11, dl2, dl3 := uint64(10), uint64(11), uint64(2), uint64(3)
			col.overviewRes.CapturedAt = t0
			col.overviewRes.Deadlocks.TotalCount = &dl10
			col.overviewRes.Deadlocks.MeasuredAt = &t0
			if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); err != nil {
				t.Fatalf("baseline: %v", err)
			}

			col.overviewRes.CapturedAt = t1
			col.overviewRes.Deadlocks.TotalCount = &dl11
			col.overviewRes.Deadlocks.MeasuredAt = &t1
			ov1a, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ov1a.Deadlocks.Delta == nil || *ov1a.Deadlocks.Delta != 1 {
				t.Fatalf("first 11 reading expected delta=1, got %+v err=%v", ov1a.Deadlocks, err)
			}
			ov1b, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ov1b.Deadlocks.Delta == nil || *ov1b.Deadlocks.Delta != 0 {
				t.Fatalf("second equal-timestamp 11 reading expected delta=0, got %+v err=%v", ov1b.Deadlocks, err)
			}

			// Real counter reset (2 < 11) -> delta=nil.
			col.overviewRes.CapturedAt = t2
			col.overviewRes.Deadlocks.TotalCount = &dl2
			col.overviewRes.Deadlocks.MeasuredAt = &t2
			ovReset, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ovReset.Deadlocks.Delta != nil {
				t.Fatalf("counter reset (2 < 11) must leave delta=nil, got %+v err=%v", ovReset.Deadlocks, err)
			}

			// Next reading after reset (3 vs 2) -> delta=1.
			col.overviewRes.CapturedAt = t3
			col.overviewRes.Deadlocks.TotalCount = &dl3
			col.overviewRes.Deadlocks.MeasuredAt = &t3
			ovAfterReset, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10)
			if err != nil || ovAfterReset.Deadlocks.Delta == nil || *ovAfterReset.Deadlocks.Delta != 1 {
				t.Fatalf("reading after reset (3 vs 2) expected delta=1, got %+v err=%v", ovAfterReset.Deadlocks, err)
			}
		})
	})

	t.Run("P1-13: thresholds reject partial/null objects and preserve explicit zero when all 10 fields provided", func(t *testing.T) {
		svc, _, _, cred, target := newFixture()
		onlyOne := uint64(1000)

		// Partial object on UpdateTarget -> ErrValidationFailed.
		if _, err := svc.UpdateTarget(context.Background(), globalAdmin, target.ID, model.DBDiagTargetUpdateRequest{
			Thresholds:    &model.DBDiagThresholdsInput{LockWaitWarningMs: &onlyOne},
			ThresholdsSet: true,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("partial thresholds on update expected ErrValidationFailed, got %v", err)
		}

		// Explicit null thresholds on UpdateTarget -> ErrValidationFailed.
		if _, err := svc.UpdateTarget(context.Background(), globalAdmin, target.ID, model.DBDiagTargetUpdateRequest{
			Thresholds:    nil,
			ThresholdsSet: true,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("null thresholds on update expected ErrValidationFailed, got %v", err)
		}

		// Complete 10-field object with intentional zeros succeeds and preserves zero!
		updated, err := svc.UpdateTarget(context.Background(), globalAdmin, target.ID, model.DBDiagTargetUpdateRequest{
			Thresholds:    makeFullThresholdsInput(0, 0, 60, 300, 0, 0, 1, 5, 1, 10),
			ThresholdsSet: true,
		})
		if err != nil {
			t.Fatalf("complete thresholds with explicit 0 failed: %v", err)
		}
		if updated.Thresholds.LockWaitWarningMs != 0 || updated.Thresholds.LockWaitCriticalMs != 0 || updated.Thresholds.TrxAgeWarningSec != 60 {
			t.Fatalf("unexpected saved thresholds: %+v", updated.Thresholds)
		}

		// Partial object on CreateTarget -> ErrValidationFailed.
		if _, err := svc.CreateTarget(context.Background(), globalAdmin, model.DBDiagTargetCreateRequest{
			ResourceID:       10,
			Engine:           "mysql",
			DiagCredentialID: cred.ID,
			Thresholds:       &model.DBDiagThresholdsInput{LockWaitWarningMs: &onlyOne},
			ThresholdsSet:    true,
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("partial thresholds on create expected ErrValidationFailed, got %v", err)
		}
	})
}
