package service

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fixedForensicsClock struct{ now time.Time }

func (c *fixedForensicsClock) Now() time.Time { return c.now }

type fakeForensicsRepo struct {
	inc               *model.Incident
	resSummary        *model.IncidentResourceSummary
	recentReusable    *model.IncidentForensicsSnapshot
	snapshots         map[uint64]model.IncidentForensicsSnapshot
	latestByIncident  map[uint64]uint64
	correlatedChanges []model.ForensicsCorrelatedChange
	persistedWrites   []ForensicsSnapshotWrite
	nextID            uint64
}

func newFakeForensicsRepo() *fakeForensicsRepo {
	return &fakeForensicsRepo{
		snapshots:        make(map[uint64]model.IncidentForensicsSnapshot),
		latestByIncident: make(map[uint64]uint64),
		nextID:           100,
	}
}

func (f *fakeForensicsRepo) GetIncidentForForensics(_ context.Context, incidentID uint64) (*model.Incident, error) {
	if f.inc == nil || f.inc.ID != incidentID {
		return nil, ErrIncidentNotFound
	}
	cp := *f.inc
	return &cp, nil
}

func (f *fakeForensicsRepo) GetIncidentResourceSummary(_ context.Context, resourceID uint64) (*model.IncidentResourceSummary, error) {
	if f.resSummary == nil || f.resSummary.ID != resourceID {
		return nil, nil
	}
	cp := *f.resSummary
	return &cp, nil
}

func (f *fakeForensicsRepo) FindRecentReusableSnapshot(_ context.Context, resourceID uint64, since time.Time) (*model.IncidentForensicsSnapshot, error) {
	if f.recentReusable != nil && f.recentReusable.ResourceID != nil && *f.recentReusable.ResourceID == resourceID && !f.recentReusable.CapturedAt.Before(since) {
		cp := *f.recentReusable
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeForensicsRepo) GetForensicsSnapshotByID(_ context.Context, incidentID, snapshotID uint64) (*model.IncidentForensicsSnapshot, error) {
	s, ok := f.snapshots[snapshotID]
	if !ok || s.IncidentID != incidentID {
		return nil, ErrForensicsSnapshotNotFound
	}
	cp := s
	return &cp, nil
}

func (f *fakeForensicsRepo) GetLatestForensicsSnapshot(_ context.Context, incidentID uint64) (*model.IncidentForensicsSnapshot, error) {
	id, ok := f.latestByIncident[incidentID]
	if !ok {
		return nil, nil
	}
	s := f.snapshots[id]
	return &s, nil
}

func (f *fakeForensicsRepo) ListForensicsHistory(_ context.Context, incidentID uint64, _ int) ([]model.IncidentForensicsHistoryItem, error) {
	var out []model.IncidentForensicsHistoryItem
	for _, s := range f.snapshots {
		if s.IncidentID != incidentID {
			continue
		}
		out = append(out, model.IncidentForensicsHistoryItem{
			ID:                   s.ID,
			TriggerSource:        s.TriggerSource,
			CaptureStatus:        s.CaptureStatus,
			CapturedAt:           s.CapturedAt,
			CaptureDurationMs:    s.CaptureDurationMs,
			SummaryHeadline:      s.SummaryHeadline,
			PrimaryRootCauseCode: s.PrimaryRootCauseCode,
			PrimaryConfidence:    s.PrimaryConfidence,
		})
	}
	return out, nil
}

func (f *fakeForensicsRepo) PersistForensicsSnapshotAndTimeline(_ context.Context, w ForensicsSnapshotWrite) (model.IncidentForensicsSnapshot, error) {
	f.persistedWrites = append(f.persistedWrites, w)
	f.nextID++
	id := f.nextID
	snap := model.IncidentForensicsSnapshot{
		ID:                   id,
		IncidentID:           w.IncidentID,
		AlertID:              w.AlertID,
		ResourceID:           w.ResourceID,
		TargetGeneration:     w.TargetGeneration,
		Engine:               w.Engine,
		TriggerSource:        w.TriggerSource,
		CaptureStatus:        w.CaptureStatus,
		CapturedAt:           w.CapturedAt,
		CaptureDurationMs:    w.CaptureDurationMs,
		SummaryHeadline:      w.SummaryHeadline,
		PrimaryRootCauseCode: w.PrimaryRootCauseCode,
		PrimaryConfidence:    w.PrimaryConfidence,
		ErrorCode:            w.ErrorCode,
		ErrorSummary:         w.ErrorSummary,
		CreatedByUserID:      w.CreatedByUserID,
		RCAConclusions:       w.RCAConclusions,
		Snapshot:             w.Snapshot,
	}
	f.snapshots[id] = snap
	f.latestByIncident[w.IncidentID] = id
	if snap.CaptureStatus == model.ForensicsStatusSucceeded || snap.CaptureStatus == model.ForensicsStatusPartial {
		cp := snap
		f.recentReusable = &cp
	}
	return snap, nil
}

func (f *fakeForensicsRepo) ListCorrelatedChangesForResource(_ context.Context, _ uint64, _, _ time.Time) ([]model.ForensicsCorrelatedChange, error) {
	return f.correlatedChanges, nil
}

type fakeForensicsDiagRepo struct {
	DBDiagnosticsRepository
	live  *DBDiagLiveResourceInfo
	state *DBDiagTargetWithLiveState
}

func (f *fakeForensicsDiagRepo) GetLiveResourceInfo(_ context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	if f.live != nil && f.live.ResourceID == resourceID {
		cp := *f.live
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeForensicsDiagRepo) GetTargetWithLiveStateByResourceID(_ context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	if f.state != nil && f.state.Target.ResourceID == resourceID {
		cp := *f.state
		return &cp, nil
	}
	return nil, nil
}

type fakeForensicsCollector struct {
	calls atomic.Int32
	ov    dbdiag.OverviewResult
	err   error
}

func (f *fakeForensicsCollector) ProbeCredential(context.Context, string, string, string, dbdiag.DSNPolicy) (dbdiag.ProbeResult, error) {
	return dbdiag.ProbeResult{}, nil
}

func (f *fakeForensicsCollector) CollectOverview(context.Context, string, string, dbdiag.DSNPolicy, dbdiag.TargetPin, model.DBDiagThresholds, dbdiag.CollectOptions) (dbdiag.OverviewResult, error) {
	f.calls.Add(1)
	return f.ov, f.err
}

func (f *fakeForensicsCollector) ExecuteRemediation(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
	return dbdiag.RemediationOutcome{}, nil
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
				{TableKey: "public.orders", DatabaseName: "public", TableName: "orders", DominantOp: "update", RowsAffected: 148200, WriteSharePct: 74.5, SurgeRatio: 4.8},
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
	// telemetry_incomplete must rank last when concrete findings exist.
	if gotCodes[len(gotCodes)-1] != model.ForensicsRCATelemetryIncomplete {
		t.Fatalf("expected telemetry_incomplete last, got %v", gotCodes)
	}
}

func TestIncidentForensicsService_CooldownRedactionAndRestrictedResource(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ct, keyID, err := keyring.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "0123456789abcdef0123456789abcdef"), "ro:pass@tcp(10.0.0.10:3306)/shop_demo")
	if err != nil {
		t.Fatal(err)
	}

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

	diagRepo := &fakeForensicsDiagRepo{
		live: &DBDiagLiveResourceInfo{
			ResourceID:      42,
			ResourceName:    "Shop Demo MySQL",
			ResourceType:    string(model.ResourceTypeDatabaseInstance),
			EnvironmentTier: model.EnvironmentTierStaging,
			ProfileEngine:   model.DBDiagEngineMySQL,
			ProfileHost:     "10.0.0.10",
			ProfilePort:     3306,
		},
		state: &DBDiagTargetWithLiveState{
			Target: model.DBDiagTarget{
				ResourceID:       42,
				TargetGeneration: 1,
				Engine:           model.DBDiagEngineMySQL,
				BoundHost:        "10.0.0.10",
				BoundPort:        3306,
				Enabled:          true,
			},
			Live: DBDiagLiveResourceInfo{
				ResourceID:      42,
				ResourceName:    "Shop Demo MySQL",
				ResourceType:    string(model.ResourceTypeDatabaseInstance),
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   model.DBDiagEngineMySQL,
				ProfileHost:     "10.0.0.10",
				ProfilePort:     3306,
			},
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: keyID},
				SecretRef:        "0123456789abcdef0123456789abcdef",
				DSNCiphertext:    ct,
			},
		},
	}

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

	// 1. First manual capture probes DB once and returns reusedExisting=false.
	cap1, err := svc.CaptureManual(context.Background(), admin, 12)
	if err != nil {
		t.Fatalf("first manual capture: %v", err)
	}
	if cap1.ReusedExisting || collector.calls.Load() != 1 {
		t.Fatalf("expected fresh capture (calls=1), got reused=%v calls=%d", cap1.ReusedExisting, collector.calls.Load())
	}
	if cap1.Snapshot.CaptureStatus != model.ForensicsStatusSucceeded || len(cap1.Snapshot.Snapshot.RootBlockers) != 1 {
		t.Fatalf("unexpected captured snapshot: %+v", cap1.Snapshot)
	}

	// 2. Second manual capture within 90s reuses existing snapshot without probing DB again!
	clk.now = now.Add(30 * time.Second)
	cap2, err := svc.CaptureManual(context.Background(), admin, 12)
	if err != nil {
		t.Fatalf("second manual capture during cooldown: %v", err)
	}
	if !cap2.ReusedExisting || collector.calls.Load() != 1 || cap2.CooldownRemainingSec <= 0 {
		t.Fatalf("expected cooldown reuse without re-probing, got reused=%v calls=%d rem=%d", cap2.ReusedExisting, collector.calls.Load(), cap2.CooldownRemainingSec)
	}

	// 3. Scoped non-admin reader receives wholeInstanceRedacted=true and empty rootBlockers/longTransactions/sessionStates.
	env1 := uint64(1)
	scopedEditor := AuthenticatedUser{
		ID:          7,
		Role:        "editor",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.AccessScope{Rules: []model.AccessScopeRule{{EnvironmentID: &env1}}},
	}
	scopedCtx := model.WithAccessScope(context.Background(), scopedEditor.AccessScope)
	scopedResp, err := svc.GetIncidentForensics(scopedCtx, &scopedEditor, 12, nil)
	if err != nil {
		t.Fatalf("scoped GetIncidentForensics: %v", err)
	}
	if !scopedResp.WholeInstanceRedacted || scopedResp.Latest == nil {
		t.Fatalf("expected wholeInstanceRedacted=true with latest snapshot, got %+v", scopedResp)
	}
	if len(scopedResp.Latest.Snapshot.RootBlockers) != 0 || len(scopedResp.Latest.Snapshot.LongTransactions) != 0 || len(scopedResp.Latest.Snapshot.SessionStates) != 0 {
		t.Fatalf("expected session/blocker/trx details redacted for scoped viewer, got %+v", scopedResp.Latest.Snapshot)
	}
	if scopedResp.Latest.Snapshot.BlockedSessions == nil || *scopedResp.Latest.Snapshot.BlockedSessions != 4 {
		t.Fatalf("expected aggregate blockedSessions preserved, got %+v", scopedResp.Latest.Snapshot.BlockedSessions)
	}

	// 4. Restricted resource (correlated CI outside reader's live AccessScope) returns latest=nil, history=[], resourceRestricted=true.
	repo.resSummary = nil
	restrictedResp, err := svc.GetIncidentForensics(scopedCtx, &scopedEditor, 12, nil)
	if err != nil {
		t.Fatalf("restricted GetIncidentForensics: %v", err)
	}
	if !restrictedResp.ResourceRestricted || restrictedResp.Latest != nil || len(restrictedResp.History) != 0 || restrictedResp.ResourceName != nil || restrictedResp.CanManualCapture {
		t.Fatalf("expected full redaction on restricted resource, got %+v", restrictedResp)
	}

	// 5. Foreign snapshotId returns ErrForensicsSnapshotNotFound.
	repo.resSummary = &model.IncidentResourceSummary{ID: 42, Name: "Shop Demo MySQL", ResourceType: string(model.ResourceTypeDatabaseInstance), EnvironmentTier: model.EnvironmentTierStaging}
	bogusSnap := uint64(99999)
	if _, err := svc.GetIncidentForensics(context.Background(), &admin, 12, &bogusSnap); !errors.Is(err, ErrForensicsSnapshotNotFound) {
		t.Fatalf("expected ErrForensicsSnapshotNotFound, got %v", err)
	}

	// 6. Background worker graceful Start + Stop without leaks.
	svc.Start()
	if err := svc.Stop(context.Background()); err != nil {
		t.Fatalf("stop worker pool: %v", err)
	}
}
