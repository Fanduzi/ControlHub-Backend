package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeDBDiagRepo struct {
	creds     map[uint64]model.DBDiagCredentialRecord
	targets   map[uint64]model.DBDiagTarget
	resources map[uint64]DBDiagLiveResourceInfo
	snapshots []model.DBDiagSnapshotRecord
	nextID    uint64
	outScope  bool
}

func newFakeDBDiagRepo() *fakeDBDiagRepo {
	return &fakeDBDiagRepo{
		creds:     make(map[uint64]model.DBDiagCredentialRecord),
		targets:   make(map[uint64]model.DBDiagTarget),
		resources: make(map[uint64]DBDiagLiveResourceInfo),
		nextID:    1,
	}
}

func (f *fakeDBDiagRepo) ListCredentials(context.Context) ([]model.DBDiagCredential, error) {
	out := make([]model.DBDiagCredential, 0, len(f.creds))
	for _, c := range f.creds {
		out = append(out, c.DBDiagCredential)
	}
	return out, nil
}

func (f *fakeDBDiagRepo) GetCredentialByID(_ context.Context, id uint64) (*model.DBDiagCredentialRecord, error) {
	c, ok := f.creds[id]
	if !ok {
		return nil, ErrDBDiagCredentialNotFound
	}
	cp := c
	return &cp, nil
}

func (f *fakeDBDiagRepo) CreateCredentialWithAudit(_ context.Context, _ uint64, rec model.DBDiagCredentialRecord, now time.Time) (model.DBDiagCredential, error) {
	rec.ID = f.nextID
	f.nextID++
	rec.Version = 1
	rec.RotatedAt = now
	rec.CreatedAt = now
	rec.UpdatedAt = now
	f.creds[rec.ID] = rec
	return rec.DBDiagCredential, nil
}

func (f *fakeDBDiagRepo) UpdateCredentialWithAudit(_ context.Context, actorUserID, id uint64, name string, newCT, newKeyID *string, expectedVersion *uint64, now time.Time) (model.DBDiagCredential, error) {
	cur, ok := f.creds[id]
	if !ok {
		return model.DBDiagCredential{}, ErrDBDiagCredentialNotFound
	}
	if expectedVersion != nil && cur.Version != *expectedVersion {
		return model.DBDiagCredential{}, ErrDBDiagCredentialConflict
	}
	cur.Name = name
	if newCT != nil && newKeyID != nil {
		cur.DSNCiphertext = *newCT
		cur.KeyID = *newKeyID
		cur.RotatedAt = now
	}
	cur.Version++
	u := actorUserID
	cur.UpdatedByUserID = &u
	cur.UpdatedAt = now
	f.creds[id] = cur
	return cur.DBDiagCredential, nil
}

func (f *fakeDBDiagRepo) DeleteCredentialWithAudit(_ context.Context, _, id uint64) error {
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

func (f *fakeDBDiagRepo) RecordCredentialTestWithAudit(_ context.Context, _, id uint64, flavor, version string, caps *model.DBDiagCapabilities, _, _ bool, now time.Time) error {
	cur, ok := f.creds[id]
	if !ok {
		return ErrDBDiagCredentialNotFound
	}
	t := now
	cur.LastTestedAt = &t
	if flavor != "" {
		fl := flavor
		cur.LastTestFlavor = &fl
	}
	if version != "" {
		v := version
		cur.LastTestVersion = &v
	}
	cur.LastCapabilities = caps
	f.creds[id] = cur
	return nil
}

func (f *fakeDBDiagRepo) GetLiveResourceInfo(_ context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	r, ok := f.resources[resourceID]
	if !ok {
		return nil, nil
	}
	cp := r
	return &cp, nil
}

func (f *fakeDBDiagRepo) ListTargets(context.Context) ([]model.DBDiagTarget, error) {
	out := make([]model.DBDiagTarget, 0, len(f.targets))
	for _, t := range f.targets {
		out = append(out, t)
	}
	return out, nil
}

func (f *fakeDBDiagRepo) GetTargetByID(_ context.Context, id uint64) (*model.DBDiagTarget, error) {
	t, ok := f.targets[id]
	if !ok {
		return nil, ErrDBDiagTargetNotFound
	}
	cp := t
	return &cp, nil
}

func (f *fakeDBDiagRepo) GetTargetWithLiveStateByResourceID(_ context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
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
	for _, existing := range f.targets {
		if existing.ResourceID == rec.ResourceID {
			return model.DBDiagTarget{}, ErrDBDiagTargetConflict
		}
	}
	rec.ID = f.nextID
	f.nextID++
	rec.Version = 1
	rec.CreatedAt = now
	rec.UpdatedAt = now
	f.targets[rec.ID] = rec
	return rec, nil
}

func (f *fakeDBDiagRepo) UpdateTargetWithAudit(_ context.Context, actorUserID uint64, rec model.DBDiagTarget, bumpGen bool, expectedVersion *uint64, now time.Time) (model.DBDiagTarget, error) {
	cur, ok := f.targets[rec.ID]
	if !ok {
		return model.DBDiagTarget{}, ErrDBDiagTargetNotFound
	}
	if expectedVersion != nil && cur.Version != *expectedVersion {
		return model.DBDiagTarget{}, ErrDBDiagTargetConflict
	}
	rec.TargetGeneration = cur.TargetGeneration
	if bumpGen {
		rec.TargetGeneration++
	}
	rec.Version = cur.Version + 1
	u := actorUserID
	rec.UpdatedByUserID = &u
	rec.UpdatedAt = now
	f.targets[rec.ID] = rec
	return rec, nil
}

func (f *fakeDBDiagRepo) DeleteTargetWithAudit(_ context.Context, _, id uint64) error {
	if _, ok := f.targets[id]; !ok {
		return ErrDBDiagTargetNotFound
	}
	delete(f.targets, id)
	return nil
}

func (f *fakeDBDiagRepo) GetLatestSnapshotSummary(_ context.Context, resourceID, targetGen uint64) (*model.DBDiagSnapshotRecord, error) {
	for i := len(f.snapshots) - 1; i >= 0; i-- {
		s := f.snapshots[i]
		if s.ResourceID == resourceID && s.TargetGeneration == targetGen {
			cp := s
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeDBDiagRepo) InsertSnapshot(_ context.Context, snap DBDiagSnapshotInsert) (uint64, error) {
	id := uint64(len(f.snapshots) + 1)
	f.snapshots = append(f.snapshots, model.DBDiagSnapshotRecord{
		ID:               id,
		ResourceID:       snap.ResourceID,
		TargetGeneration: snap.TargetGeneration,
		Engine:           snap.Engine,
		ServerFlavor:     snap.ServerFlavor,
		CapturedAt:       snap.CapturedAt,
		Status:           snap.Status,
		ActiveSessions:   snap.ActiveSessions,
		BlockedSessions:  snap.BlockedSessions,
		MaxLockWaitMs:    snap.MaxLockWaitMs,
		MaxTrxAgeSec:     snap.MaxTrxAgeSec,
		ReplicationLagMs: snap.ReplicationLagMs,
		DeadlockDelta:    snap.DeadlockDelta,
		SummaryJSON:      json.RawMessage(snap.SummaryJSON),
		ErrorCode:        snap.ErrorCode,
	})
	return id, nil
}

func (f *fakeDBDiagRepo) ListSnapshots(_ context.Context, resourceID, targetGen uint64, _, _ int) ([]model.DBDiagSnapshotRecord, int, error) {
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
	probeRes    dbdiag.ProbeResult
	probeErr    error
	overviewRes dbdiag.OverviewResult
	overviewErr error
}

func (f *fakeDBDiagCollector) ProbeCredential(context.Context, string, string, dbdiag.DSNPolicy) (dbdiag.ProbeResult, error) {
	return f.probeRes, f.probeErr
}

func (f *fakeDBDiagCollector) CollectOverview(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, model.DBDiagThresholds) (dbdiag.OverviewResult, error) {
	return f.overviewRes, f.overviewErr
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

	// 1. Scoped admin and editor are rejected from admin credential creation.
	for _, actor := range []AuthenticatedUser{scopedAdmin, scopedEditor} {
		if _, err := svc.CreateCredential(context.Background(), actor, model.DBDiagCredentialCreateRequest{
			Name: "bad", Engine: "mysql", CredentialKind: "diagnostic_ro", DSN: "diag:pw@tcp(10.0.1.10:3306)/?tls=true",
		}); !errors.Is(err, ErrQueryCredentialForbidden) {
			t.Fatalf("actor %+v expected ErrQueryCredentialForbidden, got %v", actor, err)
		}
	}

	// 2. Global admin creates credential & target; host mismatch refuses with drift.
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

	// 3. Production MFA enforced fail-closed on GetOverview & GetHistory.
	mfaMissingCtx := WithActorMFAState(context.Background(), false, true)
	if _, err := svc.GetOverview(mfaMissingCtx, globalAdmin, 10); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("GetOverview without MFA expected ErrMFAEnrollmentRequired, got %v", err)
	}
	if _, err := svc.GetHistory(mfaMissingCtx, globalAdmin, 10, 1, 20); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("GetHistory without MFA expected ErrMFAEnrollmentRequired, got %v", err)
	}

	// 4. Whole-instance session detail redaction: global admin sees rows; scoped editor sees aggregates only!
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

	// 5. Endpoint drift in live CMDB refuses overview with ErrDBDiagTargetDrift; rebinding bumps generation and isolates history.
	live := repo.resources[10]
	live.ProfileHost = "10.0.1.99"
	repo.resources[10] = live
	if _, err := svc.GetOverview(mfaOKCtx, globalAdmin, 10); !errors.Is(err, ErrDBDiagTargetDrift) {
		t.Fatalf("drifted CMDB host expected ErrDBDiagTargetDrift, got %v", err)
	}

	// Rotate credential to new host and rebind endpoint -> generation increments from 1 to 2.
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

	// 6. Out-of-scope target returns 404 (not existence leak).
	repo.outScope = true
	if _, err := svc.GetOverview(mfaOKCtx, scopedEditor, 10); !errors.Is(err, ErrDBDiagTargetNotFound) {
		t.Fatalf("out-of-scope target expected ErrDBDiagTargetNotFound, got %v", err)
	}
}
