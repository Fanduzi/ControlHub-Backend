package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeDBRemAndSweepRepo struct {
	*fakeDBDiagRepo
	remMu          sync.Mutex
	remediations   map[uint64]model.DBRemediationAction
	byActorIdem    map[string]uint64
	usedHandles    map[string]bool
	nextRemID      uint64
	prunedCutoffs  []time.Time
	autoIncidents  []DBDiagIncidentSignal
	openIncByGroup map[string]uint64

	finalizeErr        error
	incidentErr        error
	finalizeCalls      int
	beforeIdemLookupFn func()
}

func newFakeDBRemAndSweepRepo() *fakeDBRemAndSweepRepo {
	return &fakeDBRemAndSweepRepo{
		fakeDBDiagRepo: newFakeDBDiagRepo(),
		remediations:   make(map[uint64]model.DBRemediationAction),
		byActorIdem:    make(map[string]uint64),
		usedHandles:    make(map[string]bool),
		nextRemID:      1,
		openIncByGroup: make(map[string]uint64),
	}
}

func (f *fakeDBRemAndSweepRepo) GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	st, err := f.fakeDBDiagRepo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil || st == nil || st.OutOfScope {
		return st, err
	}
	if st.Target.RemediationCredentialID != nil {
		f.mu.Lock()
		if rc, ok := f.creds[*st.Target.RemediationCredentialID]; ok {
			cp := rc
			st.RemCred = &cp
		}
		f.mu.Unlock()
	}
	return st, nil
}

func (f *fakeDBRemAndSweepRepo) GetRemediationByActorIdempotency(_ context.Context, actorUserID uint64, idempotencyKey string) (*model.DBRemediationAction, error) {
	if f.beforeIdemLookupFn != nil {
		f.beforeIdemLookupFn()
	}
	f.remMu.Lock()
	defer f.remMu.Unlock()
	key := fmt.Sprintf("%d:%s", actorUserID, idempotencyKey)
	if id, ok := f.byActorIdem[key]; ok {
		cp := f.remediations[id]
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeDBRemAndSweepRepo) CommitRemediationIntent(_ context.Context, in DBRemediationCommitInput) (model.DBRemediationAction, bool, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	idemKey := fmt.Sprintf("%d:%s", in.ActorUserID, in.IdempotencyKey)
	if existingID, exists := f.byActorIdem[idemKey]; exists {
		return f.remediations[existingID], false, nil
	}
	if f.usedHandles[in.ObservationHandleSHA256] {
		return model.DBRemediationAction{}, false, ErrDBRemediationHandleInvalid
	}
	f.usedHandles[in.ObservationHandleSHA256] = true
	id := f.nextRemID
	f.nextRemID++
	act := model.DBRemediationAction{
		ID:                      id,
		ActionKey:               fmt.Sprintf("REM-%06d", id),
		IdempotencyKey:          in.IdempotencyKey,
		ResourceID:              in.ResourceID,
		TargetGeneration:        in.ExpectedGeneration,
		Engine:                  in.Engine,
		ActionKind:              in.ActionKind,
		TargetSessionRef:        in.TargetSessionRef,
		ObservationHandleSHA256: in.ObservationHandleSHA256,
		FingerprintJSON:         json.RawMessage(in.FingerprintJSON),
		Reason:                  in.Reason,
		ActorUserID:             in.ActorUserID,
		StepUpProofRef:          in.StepUpProofRef,
		Status:                  model.DBRemStatusIntentCommitted,
		LinkedIncidentID:        in.LinkedIncidentID,
		CreatedAt:               in.Now,
		UpdatedAt:               in.Now,
	}
	f.remediations[id] = act
	f.byActorIdem[idemKey] = id
	return act, true, nil
}

func (f *fakeDBRemAndSweepRepo) FinalizeRemediationWithAuditAndOutbox(_ context.Context, in DBRemediationFinalizeInput) (model.DBRemediationAction, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	f.finalizeCalls++
	if f.finalizeErr != nil {
		return model.DBRemediationAction{}, f.finalizeErr
	}
	act, ok := f.remediations[in.ActionID]
	if !ok || act.Status != model.DBRemStatusIntentCommitted {
		return model.DBRemediationAction{}, ErrDBRemediationAlreadyFinalized
	}
	act.Status = in.Status
	oc := in.OutcomeCode
	act.OutcomeCode = &oc
	act.OutcomeSummary = in.OutcomeSummary
	act.UpdatedAt = in.Now
	f.remediations[in.ActionID] = act
	return act, nil
}

func (f *fakeDBRemAndSweepRepo) ListRemediations(_ context.Context, resourceID, targetGeneration uint64, _, _ int) ([]model.DBRemediationAction, int, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	var out []model.DBRemediationAction
	for _, a := range f.remediations {
		if a.ResourceID == resourceID && a.TargetGeneration == targetGeneration {
			out = append(out, a)
		}
	}
	return out, len(out), nil
}

func (f *fakeDBRemAndSweepRepo) ListSweepTargets(_ context.Context, afterResourceID uint64, limit int) ([]DBDiagSweepTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var after, before []DBDiagSweepTarget
	for _, t := range f.targets {
		if !t.Enabled {
			continue
		}
		item := DBDiagSweepTarget{ResourceID: t.ResourceID, TargetGeneration: t.TargetGeneration, Engine: t.Engine}
		if t.ResourceID > afterResourceID {
			after = append(after, item)
		} else {
			before = append(before, item)
		}
	}
	sort.Slice(after, func(i, j int) bool { return after[i].ResourceID < after[j].ResourceID })
	sort.Slice(before, func(i, j int) bool { return before[i].ResourceID < before[j].ResourceID })
	all := append(after, before...)
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

func (f *fakeDBRemAndSweepRepo) GetLastSweepCursor(_ context.Context, _ uint64) (uint64, error) {
	return 0, nil
}

func (f *fakeDBRemAndSweepRepo) PruneOldSnapshots(_ context.Context, cutoff time.Time, _ int) (int64, error) {
	f.remMu.Lock()
	f.prunedCutoffs = append(f.prunedCutoffs, cutoff)
	f.remMu.Unlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	var kept []model.DBDiagSnapshotRecord
	var deleted int64
	for _, s := range f.snapshots {
		if s.CapturedAt.Before(cutoff) {
			deleted++
			continue
		}
		kept = append(kept, s)
	}
	f.snapshots = kept
	return deleted, nil
}

func (f *fakeDBRemAndSweepRepo) UpsertDBDiagAutoIncident(_ context.Context, sig DBDiagIncidentSignal, _ time.Time) (uint64, bool, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	if f.incidentErr != nil {
		return 0, false, f.incidentErr
	}
	key := fmt.Sprintf("dbdiag:%d:%s", sig.ResourceID, sig.Category)
	if id, ok := f.openIncByGroup[key]; ok {
		return id, false, nil
	}
	id := uint64(len(f.openIncByGroup) + 100)
	f.openIncByGroup[key] = id
	f.autoIncidents = append(f.autoIncidents, sig)
	return id, true, nil
}

type fakeStepUpVerifier struct {
	mu         sync.Mutex
	mfaEnabled map[uint64]bool
	validCode  string
	used       bool
}

func (f *fakeStepUpVerifier) IsUserMFAEnabled(_ context.Context, userID uint64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mfaEnabled[userID], nil
}

func (f *fakeStepUpVerifier) VerifyStepUpTOTP(_ context.Context, userID uint64, code string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.mfaEnabled[userID] || code == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	if code != f.validCode || f.used {
		return "", ErrInvalidMFACode
	}
	f.used = true
	return "totp:59500000:0123456789abcdef", nil
}

type countingDBDiagMetrics struct {
	mu            sync.Mutex
	remCounts     map[string]int
	finFailCounts map[string]int
}

func newCountingDBDiagMetrics() *countingDBDiagMetrics {
	return &countingDBDiagMetrics{
		remCounts:     make(map[string]int),
		finFailCounts: make(map[string]int),
	}
}

func (m *countingDBDiagMetrics) RecordDBDiagPoll(string, string, time.Duration) {}
func (m *countingDBDiagMetrics) RecordDBRemediation(engine, actionKind, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remCounts[engine+":"+actionKind+":"+outcome]++
}
func (m *countingDBDiagMetrics) RecordDBRemediationFinalizationFailure(engine, phase string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finFailCounts[engine+":"+phase]++
}

type countingExternalKMSProvider struct {
	genCalls     atomic.Int64
	decryptCalls atomic.Int64
}

func (p *countingExternalKMSProvider) Name() string  { return credvault.ProviderNameHTTPKMS }
func (p *countingExternalKMSProvider) KeyID() string { return "kms_test_1" }
func (p *countingExternalKMSProvider) GenerateDataKey(context.Context, string) ([]byte, []byte, error) {
	p.genCalls.Add(1)
	dek := bytes.Repeat([]byte{0x55}, credvault.KeySizeBytes)
	return dek, append([]byte("wrapped:"), dek...), nil
}
func (p *countingExternalKMSProvider) DecryptDataKey(_ context.Context, wrapped []byte, _ string) ([]byte, error) {
	p.decryptCalls.Add(1)
	return bytes.TrimPrefix(wrapped, []byte("wrapped:")), nil
}
func (p *countingExternalKMSProvider) CheckHealth(context.Context) (credvault.KMSHealthStatus, error) {
	return credvault.KMSHealthStatus{Healthy: true}, nil
}

func TestDBRemediationService_RBACStepUpHandleIdempotencyAndSweep(t *testing.T) {
	ctx := context.Background()
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x33}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newFakeDBRemAndSweepRepo()
	repo.resources[22] = DBDiagLiveResourceInfo{
		ResourceID: 22, ResourceName: "orders-pg-prod", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentName: "prod", EnvironmentSlug: "prod",
		EnvironmentTier: model.EnvironmentTierProduction, ProfileEngine: "postgresql",
		ProfileHost: "pg-prod.internal", ProfilePort: 5432,
	}

	var phase2Calls int
	clientBackend := "client backend"
	col := &fakeDBDiagCollector{
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
			CapturedAt:   clk.Now(),
			Status:       model.DBDiagStatusWarning,
			Capabilities: model.UnknownDBDiagCapabilities(),
			Locks: model.DBDiagLockSummary{
				Status: model.DBDiagCapAvailable,
				Sessions: []model.DBDiagSessionItem{
					{SessionID: "4242", DBUser: "app", Command: "client backend", BackendType: &clientBackend, State: "active", Actionable: true},
					{SessionID: "0", DBUser: "", Command: "prepared", State: "prepared", Actionable: false},
				},
			},
			Replication: model.DBDiagReplicationSummary{Status: model.DBDiagCapAvailable, Role: model.DBDiagRolePrimary},
			Deadlocks:   model.DBDiagDeadlocksSummary{Status: model.DBDiagCapAvailable},
			SlowDigests: model.DBDiagSlowDigestsSummary{Status: model.DBDiagCapAvailable},
		},
		remediateFn: func(_ context.Context, _ string, _ dbdiag.DSNPolicy, _ dbdiag.TargetPin, in dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
			phase2Calls++
			return dbdiag.RemediationOutcome{
				Status:         model.DBRemStatusObservedEnded,
				OutcomeCode:    "observed_ended",
				OutcomeSummary: "cancelled pid " + in.TargetSessionRef,
			}, nil
		},
	}

	stepUp := &fakeStepUpVerifier{mfaEnabled: map[uint64]bool{1: true, 2: true}, validCode: "654321"}
	svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{
		IsProduction:       true,
		AllowPrivate:       true,
		AllowHardTerminate: false,
	}, clk).WithStepUpVerifier(stepUp).WithRemediationRepo(repo).WithSweepRepo(repo)

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	globalEditor := AuthenticatedUser{ID: 2, Role: "editor", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	scopedEditor := AuthenticatedUser{ID: 3, Role: "editor", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{TeamIDs: []uint64{1}}}
	viewer := AuthenticatedUser{ID: 4, Role: "viewer", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	diagCred, err := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-diag-ro", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://diag_ro:pw@pg-prod.internal:5432/postgres?sslmode=verify-full",
	})
	if err != nil {
		t.Fatalf("CreateCredential diag_ro: %v", err)
	}
	remCred, err := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-rem-kill", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindRemediationKill,
		DSN: "postgres://rem_kill:pw@pg-prod.internal:5432/postgres?sslmode=verify-full",
	})
	if err != nil {
		t.Fatalf("CreateCredential rem_kill: %v", err)
	}
	if _, err := svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{
		ResourceID: 22, Engine: model.DBDiagEnginePostgreSQL,
		DiagCredentialID: diagCred.ID, RemediationCredentialID: &remCred.ID,
		AutoIncidentEnabled: true,
	}); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}

	ovAdmin, err := svc.GetOverview(ctx, admin, 22)
	if err != nil {
		t.Fatalf("GetOverview(admin): %v", err)
	}
	if !ovAdmin.RemediationAvailable || ovAdmin.Locks.Sessions[0].ObservationHandle == nil || *ovAdmin.Locks.Sessions[0].ObservationHandle == "" {
		t.Fatalf("expected observationHandle on actionable session for admin: %+v", ovAdmin.Locks.Sessions)
	}
	if ovAdmin.Locks.Sessions[1].ObservationHandle != nil {
		t.Fatal("prepared transaction (actionable=false) must NEVER receive observationHandle")
	}
	handle := *ovAdmin.Locks.Sessions[0].ObservationHandle

	if _, err := svc.ExecuteRemediation(ctx, viewer, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-viewer",
	}); !errors.Is(err, ErrDBRemediationForbidden) {
		t.Fatalf("viewer cancel err = %v, want ErrDBRemediationForbidden", err)
	}
	if _, err := svc.ExecuteRemediation(ctx, scopedEditor, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-scoped",
	}); !errors.Is(err, ErrDBRemediationForbidden) {
		t.Fatalf("scoped editor cancel err = %v, want ErrDBRemediationForbidden", err)
	}
	if _, err := svc.ExecuteRemediation(ctx, globalEditor, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGTerminateBackend, ObservationHandle: handle,
		Reason: "terminate stuck connection safely", IdempotencyKey: "k-ed-hard",
	}); !errors.Is(err, ErrDBRemediationForbidden) {
		t.Fatalf("global editor hard terminate err = %v, want ErrDBRemediationForbidden", err)
	}
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGTerminateBackend, ObservationHandle: handle,
		Reason: "terminate stuck connection safely", IdempotencyKey: "k-adm-hard",
	}); !errors.Is(err, ErrDBRemediationActionDisabled) {
		t.Fatalf("admin hard terminate while disabled err = %v, want ErrDBRemediationActionDisabled", err)
	}

	if _, err := svc.ExecuteRemediation(ctx, globalEditor, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "global editor tries admin handle", IdempotencyKey: "k-cross-actor", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("cross-actor handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}
	if stepUp.used {
		t.Fatal("invalid handle must NOT consume step-up TOTP")
	}

	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-no-totp",
	}); !errors.Is(err, ErrDBRemediationStepUpRequired) {
		t.Fatalf("missing totp on prod err = %v, want ErrDBRemediationStepUpRequired", err)
	}

	act, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-ok-1", TOTPCode: "654321",
	})
	if err != nil || act.ActionKey != "REM-000001" || act.Status != model.DBRemStatusObservedEnded || phase2Calls != 1 {
		t.Fatalf("unexpected remediation result: (%+v, %v) phase2Calls=%d", act, err, phase2Calls)
	}

	actReplay, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-ok-1", TOTPCode: "654321",
	})
	if err != nil || actReplay.ID != act.ID || phase2Calls != 1 {
		t.Fatalf("idempotent replay = (%+v, %v) phase2Calls=%d", actReplay, err, phase2Calls)
	}

	stepUp.used = false
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "attempt to replay consumed handle", IdempotencyKey: "k-ok-2", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("replayed handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}

	ov2, _ := svc.GetOverview(ctx, admin, 22)
	clk.now = clk.now.Add(125 * time.Second)
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: *ov2.Locks.Sessions[0].ObservationHandle,
		Reason: "attempt to use expired handle", IdempotencyKey: "k-expired", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("expired handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}

	// Scheduled sweep: unreachable never pages; critical inactive slot (walStatus=lost) pages ONCE!
	col.overviewErr = dbdiag.ErrTargetUnreachable
	exec := NewSchedulerExecutors(SchedulerExecutorsOptions{DBDiagnosticsSvc: svc, Clock: clk})
	resUnreach := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	if !resUnreach.Succeeded || len(repo.autoIncidents) != 0 {
		t.Fatalf("unreachable sweep = %+v incidents=%d", resUnreach, len(repo.autoIncidents))
	}

	col.overviewErr = nil
	inactiveSlots := uint64(2)
	critSlots := uint64(1)
	col.overviewRes.Replication.PGInactiveSlotCount = &inactiveSlots
	col.overviewRes.Replication.PGCriticalInactiveSlotCount = &critSlots
	col.overviewRes.Replication.PGSlots = []model.DBDiagPGSlotItem{{SlotName: "lost_slot", Active: false, WalStatus: "lost"}}
	res1 := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	res2 := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	if !res1.Succeeded || !res2.Succeeded || len(repo.autoIncidents) != 1 || repo.autoIncidents[0].Category != "pg_slot_inactive" {
		t.Fatalf("sweep results: res1=%+v res2=%+v incidents=%+v", res1, res2, repo.autoIncidents)
	}
	if len(repo.prunedCutoffs) != 3 {
		t.Fatalf("expected retention prune on every sweep run, got %d", len(repo.prunedCutoffs))
	}
}

func TestDBRemediationService_ConcurrentIdempotencyRace_SingleDispatchAndNoOverwrite(t *testing.T) {
	// P0-1: Two concurrent service instances race with the SAME (actor, idempotencyKey)
	// and TWO DISTINCT valid handles, both missing the initial lookup simultaneously.
	// Assert strictly ONE Phase 2 signal, ONE terminal transition, and 409 conflict on the loser!
	ctx := context.Background()
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x44}, credvault.KeySizeBytes), nil)
	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newFakeDBRemAndSweepRepo()
	repo.resources[30] = DBDiagLiveResourceInfo{
		ResourceID: 30, ResourceName: "pg-nonprod", ResourceType: "database_instance",
		EnvironmentID: 2, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "pg-dev.internal", ProfilePort: 5432,
	}

	var dispatches atomic.Int64
	var dispatchedSession atomic.Value
	clientBackend := "client backend"
	col := &fakeDBDiagCollector{
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
			CapturedAt:   clk.Now(),
			Status:       model.DBDiagStatusHealthy,
			Capabilities: model.UnknownDBDiagCapabilities(),
			Locks: model.DBDiagLockSummary{
				Status: model.DBDiagCapAvailable,
				Sessions: []model.DBDiagSessionItem{
					{SessionID: "1001", DBUser: "app", Command: "client backend", BackendType: &clientBackend, State: "active", Actionable: true},
					{SessionID: "1002", DBUser: "app", Command: "client backend", BackendType: &clientBackend, State: "active", Actionable: true},
				},
			},
		},
		remediateFn: func(_ context.Context, _ string, _ dbdiag.DSNPolicy, _ dbdiag.TargetPin, in dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
			dispatches.Add(1)
			dispatchedSession.Store(in.TargetSessionRef)
			time.Sleep(30 * time.Millisecond)
			return dbdiag.RemediationOutcome{Status: model.DBRemStatusObservedEnded, OutcomeCode: "observed_ended", OutcomeSummary: "ended"}, nil
		},
	}

	cfg := config.DBDiagnosticsConfig{IsProduction: false, AllowPrivate: true}
	svcA := NewDBDiagnosticsService(repo, kr, col, cfg, clk).WithRemediationRepo(repo)
	svcB := NewDBDiagnosticsService(repo, kr, col, cfg, clk).WithRemediationRepo(repo)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	diagCred, _ := svcA.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-dev-ro", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@pg-dev.internal:5432/postgres?sslmode=disable",
	})
	remCred, _ := svcA.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-dev-rem", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindRemediationKill,
		DSN: "postgres://rem:pw@pg-dev.internal:5432/postgres?sslmode=disable",
	})
	if _, err := svcA.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{
		ResourceID: 30, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: diagCred.ID, RemediationCredentialID: &remCred.ID,
	}); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}

	ov, err := svcA.GetOverview(ctx, admin, 30)
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	handle1 := *ov.Locks.Sessions[0].ObservationHandle
	handle2 := *ov.Locks.Sessions[1].ObservationHandle

	// Force both goroutines to pass GetRemediationByActorIdempotency simultaneously before either commits!
	var barrier sync.WaitGroup
	barrier.Add(2)
	repo.beforeIdemLookupFn = func() {
		barrier.Done()
		barrier.Wait()
	}

	type result struct {
		act model.DBRemediationAction
		err error
	}
	resCh := make(chan result, 2)
	go func() {
		a, e := svcA.ExecuteRemediation(ctx, admin, 30, model.DBRemediationCreateRequest{
			ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle1,
			Reason: "concurrent cancel session 1001", IdempotencyKey: "race-idem-key",
		})
		resCh <- result{a, e}
	}()
	go func() {
		a, e := svcB.ExecuteRemediation(ctx, admin, 30, model.DBRemediationCreateRequest{
			ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle2,
			Reason: "concurrent cancel session 1002", IdempotencyKey: "race-idem-key",
		})
		resCh <- result{a, e}
	}()

	r1 := <-resCh
	r2 := <-resCh
	if dispatches.Load() != 1 {
		t.Fatalf("expected strictly 1 Phase 2 dispatch across concurrent same-key requests, got %d", dispatches.Load())
	}
	successes, conflicts := 0, 0
	var winner model.DBRemediationAction
	for _, r := range []result{r1, r2} {
		if r.err == nil {
			successes++
			winner = r.act
		} else if errors.Is(r.err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected error in concurrent race: %v", r.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("expected 1 success + 1 conflict, got successes=%d conflicts=%d", successes, conflicts)
	}
	if dispatchedSession.Load().(string) != winner.TargetSessionRef {
		t.Fatalf("dispatched session %v != ledger session %s", dispatchedSession.Load(), winner.TargetSessionRef)
	}
	if repo.finalizeCalls != 1 {
		t.Fatalf("expected strictly 1 finalization transition, got %d", repo.finalizeCalls)
	}
}

func TestDBRemediationService_ReplayParityTelemetryAndFinalizationFailures(t *testing.T) {
	// P1-18 + P1-19: Replay response parity (409 stale, 404 not_found, 409 in-progress, 409 handle mismatch)
	// AND post-intent finalization failure metrics & surfacing (pre_dispatch + post_dispatch).
	ctx := context.Background()
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x55}, credvault.KeySizeBytes), nil)
	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newFakeDBRemAndSweepRepo()
	repo.resources[40] = DBDiagLiveResourceInfo{
		ResourceID: 40, ResourceName: "pg-dev", ResourceType: "database_instance",
		EnvironmentID: 2, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "pg-dev.internal", ProfilePort: 5432,
	}

	nextOutcome := dbdiag.RemediationOutcome{Status: model.DBRemStatusRejectedStale, OutcomeCode: "db_session_changed", OutcomeSummary: "stale"}
	clientBackend := "client backend"
	col := &fakeDBDiagCollector{
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
			CapturedAt:   clk.Now(),
			Status:       model.DBDiagStatusHealthy,
			Capabilities: model.UnknownDBDiagCapabilities(),
			Locks: model.DBDiagLockSummary{
				Status: model.DBDiagCapAvailable,
				Sessions: []model.DBDiagSessionItem{
					{SessionID: "501", DBUser: "app", Command: "client backend", BackendType: &clientBackend, State: "active", Actionable: true},
				},
			},
		},
		remediateFn: func(context.Context, string, dbdiag.DSNPolicy, dbdiag.TargetPin, dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error) {
			return nextOutcome, nil
		},
	}

	obs := newCountingDBDiagMetrics()
	svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{IsProduction: false, AllowPrivate: true}, clk).
		WithRemediationRepo(repo).WithMetricsObserver(obs)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	diagCred, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-r-ro", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@pg-dev.internal:5432/postgres?sslmode=disable",
	})
	remCred, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-r-rem", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindRemediationKill,
		DSN: "postgres://rem:pw@pg-dev.internal:5432/postgres?sslmode=disable",
	})
	_, _ = svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{
		ResourceID: 40, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: diagCred.ID, RemediationCredentialID: &remCred.ID,
	})

	getHandle := func() string {
		ov, err := svc.GetOverview(ctx, admin, 40)
		if err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		return *ov.Locks.Sessions[0].ObservationHandle
	}

	// 1. Stale outcome -> ErrDBSessionChanged on initial AND on matching replay!
	hStale := getHandle()
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hStale,
		Reason: "stale initial attempt", IdempotencyKey: "k-stale",
	}); !errors.Is(err, ErrDBSessionChanged) {
		t.Fatalf("initial stale err = %v, want ErrDBSessionChanged", err)
	}
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hStale,
		Reason: "stale replay attempt", IdempotencyKey: "k-stale",
	}); !errors.Is(err, ErrDBSessionChanged) {
		t.Fatalf("replay stale err = %v, want ErrDBSessionChanged (not 201!)", err)
	}

	// 2. Not found outcome -> ErrDBRemediationNotFound on initial AND on matching replay!
	nextOutcome = dbdiag.RemediationOutcome{Status: model.DBRemStatusNotFound, OutcomeCode: "db_remediation_not_found", OutcomeSummary: "gone"}
	hNF := getHandle()
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hNF,
		Reason: "not found initial attempt", IdempotencyKey: "k-nf",
	}); !errors.Is(err, ErrDBRemediationNotFound) {
		t.Fatalf("initial not_found err = %v, want ErrDBRemediationNotFound", err)
	}
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hNF,
		Reason: "not found replay attempt", IdempotencyKey: "k-nf",
	}); !errors.Is(err, ErrDBRemediationNotFound) {
		t.Fatalf("replay not_found err = %v, want ErrDBRemediationNotFound (not 201!)", err)
	}

	// 3. Post-dispatch finalization failure surfaces error, leaves intent_committed, records BOTH outcome + post_dispatch metric,
	//    and an idempotent replay of that unresolved intent_committed returns ErrConflict (409)!
	nextOutcome = dbdiag.RemediationOutcome{Status: model.DBRemStatusDelivered, OutcomeCode: "delivered", OutcomeSummary: "sent"}
	repo.finalizeErr = errors.New("mysql commit failed")
	hPostFin := getHandle()
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hPostFin,
		Reason: "post-dispatch finalize failure test", IdempotencyKey: "k-post-fin",
	}); err == nil {
		t.Fatal("expected post-dispatch finalization failure to surface error")
	}
	if obs.remCounts["postgresql:pg_cancel_backend:delivered"] != 1 || obs.finFailCounts["postgresql:post_dispatch"] != 1 {
		t.Fatalf("unexpected post-dispatch failure metrics: rem=%v finFail=%v", obs.remCounts, obs.finFailCounts)
	}
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hPostFin,
		Reason: "replay unresolved intent_committed", IdempotencyKey: "k-post-fin",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("replay of unresolved intent_committed err = %v, want ErrConflict", err)
	}

	// 4. Pre-dispatch saturation with failing finalization records pre_dispatch failure metric!
	hPreFin := getHandle()
	rel1, _ := svc.acquireTargetSlot(40)
	rel2, _ := svc.acquireTargetSlot(40)
	defer rel1()
	defer rel2()
	if _, err := svc.ExecuteRemediation(ctx, admin, 40, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: hPreFin,
		Reason: "pre-dispatch saturation finalize fail", IdempotencyKey: "k-pre-fin",
	}); err == nil {
		t.Fatal("expected pre-dispatch saturation finalization failure to surface error")
	}
	if obs.finFailCounts["postgresql:pre_dispatch"] != 1 {
		t.Fatalf("expected pre_dispatch finalization failure count=1, got %v", obs.finFailCounts)
	}
}

func TestDBDiagnosticsService_ScopedRedactionStrictConfigsAndZeroKMSHandles(t *testing.T) {
	// P1-16 + P1-17 + P2-20:
	// - Zero external KMS GenerateDataKey RPCs even when sealing 50 handles!
	// - Complete scoped redaction on BOTH GetOverview and ListRemediations!
	// - Strict typed config validation on CreateTarget/UpdateTarget!
	ctx := context.Background()
	baseKR, _ := credvault.NewKeyring("local-v1", bytes.Repeat([]byte{0x66}, credvault.KeySizeBytes), nil)
	kmsProv := &countingExternalKMSProvider{}
	kmsKR, err := baseKR.WithExternalProvider(kmsProv, 60*time.Second)
	if err != nil {
		t.Fatalf("WithExternalProvider: %v", err)
	}
	replicaKR, _ := credvault.NewKeyring("local-v1", bytes.Repeat([]byte{0x66}, credvault.KeySizeBytes), nil)

	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newFakeDBRemAndSweepRepo()
	repo.resources[50] = DBDiagLiveResourceInfo{
		ResourceID: 50, ResourceName: "pg-kms-50", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "pg-50.internal", ProfilePort: 5432,
	}

	clientBackend := "client backend"
	sessions50 := make([]model.DBDiagSessionItem, 50)
	for i := range sessions50 {
		sessions50[i] = model.DBDiagSessionItem{
			SessionID: fmt.Sprintf("%d", 2000+i), DBUser: "app", Command: "client backend",
			BackendType: &clientBackend, State: "active", Actionable: true,
		}
	}
	port5432 := 5432
	lagMs := int64(500)
	col := &fakeDBDiagCollector{
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
			CapturedAt:   clk.Now(),
			Status:       model.DBDiagStatusHealthy,
			Capabilities: model.UnknownDBDiagCapabilities(),
			Locks:        model.DBDiagLockSummary{Status: model.DBDiagCapAvailable, Sessions: sessions50},
			Replication: model.DBDiagReplicationSummary{
				Status:        model.DBDiagCapAvailable,
				Role:          model.DBDiagRolePrimary,
				MaxLagMs:      &lagMs,
				Channels:      []model.DBDiagReplicaChannel{{ChannelName: "ch1", SourceHost: "secret-primary.internal"}},
				PGReplicas:    []model.DBDiagPGReplicaItem{{ApplicationName: "standby-a"}},
				PGSlots:       []model.DBDiagPGSlotItem{{SlotName: "slot_a", Active: true}},
				PGWalReceiver: &model.DBDiagPGWalReceiver{Status: "streaming", SenderHost: "primary.internal", SenderPort: &port5432},
				TiCDC:         &model.DBDiagTiCDCSummary{Status: model.DBDiagExtStatusAvailable, MaxLagMs: &lagMs, Changefeeds: []model.DBDiagTiCDCChangefeed{{ChangefeedID: "cf-secret"}}},
			},
			Deadlocks: model.DBDiagDeadlocksSummary{
				Status:         model.DBDiagCapAvailable,
				ObservedEvents: []model.DBDiagDeadlockEvent{{Instance: "node-1", DeadlockID: 1}},
			},
			PGBloatAndXID: &model.DBDiagPGBloatXIDSummary{
				Status:             model.DBDiagCapAvailable,
				TopDeadTupleTables: []model.DBDiagPGTableBloatItem{{SchemaName: "app", TableName: "secret_orders"}},
				Databases:          []model.DBDiagPGDatabaseXIDItem{{Datname: "tenant_db"}},
			},
			BinlogBackup: &model.DBDiagBinlogBackup{
				Status: model.DBDiagExtStatusAvailable, TaskID: "task-secret-1", WorkerID: "worker-7", TaskState: "running",
			},
		},
	}

	svc := NewDBDiagnosticsService(repo, kmsKR, col, config.DBDiagnosticsConfig{IsProduction: true, AllowPrivate: true}, clk).
		WithRemediationRepo(repo)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	scopedViewer := AuthenticatedUser{ID: 9, Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{TeamIDs: []uint64{1}}}

	diagCred, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-kms-ro", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@pg-50.internal:5432/postgres?sslmode=verify-full",
	})
	remCred, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-kms-rem", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindRemediationKill,
		DSN: "postgres://rem:pw@pg-50.internal:5432/postgres?sslmode=verify-full",
	})

	// P1-16: Invalid HTTP / unknown field in binlogServerConfig rejected strictly at target write time!
	if _, err := svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{
		ResourceID: 50, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: diagCred.ID,
		BinlogServerConfig: json.RawMessage(`{"baseUrl":"http://binlog.internal:8080","unknownField":1}`),
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid binlogServerConfig create err = %v, want ErrValidationFailed", err)
	}

	tgt, err := svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{
		ResourceID: 50, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: diagCred.ID, RemediationCredentialID: &remCred.ID,
	})
	if err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}

	// Reset KMS counter after credential encryption, then run GetOverview with 50 actionable sessions!
	kmsProv.genCalls.Store(0)
	ovAdmin, err := svc.GetOverview(ctx, admin, 50)
	if err != nil {
		t.Fatalf("GetOverview(admin): %v", err)
	}
	if kmsProv.genCalls.Load() != 0 {
		t.Fatalf("expected 0 external KMS GenerateDataKey RPCs for 50 session handles, got %d", kmsProv.genCalls.Load())
	}
	for i, s := range ovAdmin.Locks.Sessions {
		if s.ObservationHandle == nil || *s.ObservationHandle == "" {
			t.Fatalf("session %d missing observationHandle", i)
		}
	}
	// Verify second replica sharing local keyring unseals handle with 0 KMS calls!
	if _, _, uErr := unsealAndVerifyObservationHandle(ctx, replicaKR, *ovAdmin.Locks.Sessions[0].ObservationHandle, admin.ID, tgt, clk.Now()); uErr != nil {
		t.Fatalf("second replica failed to unseal local handle: %v", uErr)
	}

	// P1-17: Scoped viewer gets redacted overview (all instance-wide detail arrays & peer endpoints cleared, counts/status kept).
	ovScoped, err := svc.GetOverview(ctx, scopedViewer, 50)
	if err != nil {
		t.Fatalf("GetOverview(scoped): %v", err)
	}
	if !ovScoped.DetailRedactedByScope || ovScoped.RemediationAvailable ||
		len(ovScoped.Locks.Sessions) != 0 ||
		len(ovScoped.Deadlocks.ObservedEvents) != 0 ||
		len(ovScoped.Replication.Channels) != 0 ||
		len(ovScoped.Replication.PGReplicas) != 0 ||
		len(ovScoped.Replication.PGSlots) != 0 ||
		len(ovScoped.Replication.TiCDC.Changefeeds) != 0 ||
		len(ovScoped.PGBloatAndXID.TopDeadTupleTables) != 0 ||
		len(ovScoped.PGBloatAndXID.Databases) != 0 ||
		ovScoped.Replication.PGWalReceiver.SenderHost != "" ||
		ovScoped.Replication.PGWalReceiver.SenderPort != nil ||
		ovScoped.BinlogBackup.TaskID != "" || ovScoped.BinlogBackup.WorkerID != "" {
		t.Fatalf("scoped overview leaked instance-wide detail: %+v", ovScoped)
	}
	if ovScoped.Replication.MaxLagMs == nil || *ovScoped.Replication.MaxLagMs != 500 || ovScoped.BinlogBackup.TaskState != "running" {
		t.Fatalf("scoped overview should retain aggregate metrics & status: %+v", ovScoped)
	}

	// P1-17: Scoped viewer on ListRemediations gets redacted session ref and empty fingerprintJson!
	_, _, _ = repo.CommitRemediationIntent(ctx, DBRemediationCommitInput{
		ActorUserID: admin.ID, IdempotencyKey: "k-list-1", ResourceID: 50, ExpectedGeneration: tgt.TargetGeneration,
		ExpectedTargetVersion: tgt.Version, Engine: model.DBDiagEnginePostgreSQL, ActionKind: model.DBRemActionPGCancelBackend,
		TargetSessionRef: "2000", ObservationHandleSHA256: "abc", FingerprintJSON: `{"sessionId":"2000","dbUser":"secret_app"}`,
		Reason: "cancel runaway query", StepUpProofRef: "nonprod:1", Now: clk.Now(),
	})
	listScoped, err := svc.ListRemediations(ctx, scopedViewer, 50, 1, 20)
	if err != nil {
		t.Fatalf("ListRemediations(scoped): %v", err)
	}
	if !listScoped.DetailRedactedByScope || len(listScoped.Items) != 1 ||
		listScoped.Items[0].TargetSessionRef != "" || string(listScoped.Items[0].FingerprintJSON) != "{}" {
		t.Fatalf("scoped remediation list leaked session fingerprint: %+v", listScoped)
	}
}

func TestDBDiagnosticsSweep_AntiStarvationReservedCleanupAndErrorPropagation(t *testing.T) {
	// P0-5 + P1-12:
	// 1. Permanently drifting target #1 writes a durable non-paging attempt marker so target #2 is sampled on Run 2 (maxTargetsPerRun=1)!
	// 2. Slow probe respects cleanup reserve deadline so PruneOldSnapshots STILL runs!
	// 3. Injected repository write/incident errors increment PersistErrors/IncidentErrors and fail the sweep!
	ctx := context.Background()
	kr, _ := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x77}, credvault.KeySizeBytes), nil)
	clk := &fakePoolClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	repo := newFakeDBRemAndSweepRepo()
	// Target 101 has drifted host (bound 10.0.0.1 vs live 10.0.0.99); Target 102 is healthy!
	repo.resources[101] = DBDiagLiveResourceInfo{
		ResourceID: 101, ResourceName: "drifting-1", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "10.0.0.1", ProfilePort: 5432,
	}
	repo.resources[102] = DBDiagLiveResourceInfo{
		ResourceID: 102, ResourceName: "healthy-2", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "10.0.0.2", ProfilePort: 5432,
	}
	repo.resources[103] = DBDiagLiveResourceInfo{
		ResourceID: 103, ResourceName: "healthy-3", ResourceType: "database_instance",
		EnvironmentID: 1, EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine: "postgresql", ProfileHost: "10.0.0.3", ProfilePort: 5432,
	}

	var probedHosts []string
	var probeDelay time.Duration
	col := &fakeDBDiagCollector{
		overviewFn: func(pCtx context.Context, _ string, _ dbdiag.DSNPolicy, pin dbdiag.TargetPin, _ model.DBDiagThresholds) (dbdiag.OverviewResult, error) {
			if probeDelay > 0 {
				select {
				case <-time.After(probeDelay):
				case <-pCtx.Done():
					return dbdiag.OverviewResult{}, dbdiag.ErrTargetUnreachable
				}
			}
			probedHosts = append(probedHosts, pin.Host)
			return dbdiag.OverviewResult{
				Server:     dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
				CapturedAt: clk.Now(),
				Status:     model.DBDiagStatusHealthy,
			}, nil
		},
	}

	svc := NewDBDiagnosticsService(repo, kr, col, config.DBDiagnosticsConfig{IsProduction: false, AllowPrivate: true}, clk).
		WithSweepRepo(repo)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	c1, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-s1", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@10.0.0.1:5432/postgres?sslmode=disable",
	})
	c2, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-s2", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@10.0.0.2:5432/postgres?sslmode=disable",
	})
	c3, _ := svc.CreateCredential(ctx, admin, model.DBDiagCredentialCreateRequest{
		Name: "pg-s3", Engine: model.DBDiagEnginePostgreSQL, CredentialKind: model.DBDiagCredKindDiagnosticRO,
		DSN: "postgres://ro:pw@10.0.0.3:5432/postgres?sslmode=disable",
	})
	_, _ = svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{ResourceID: 101, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: c1.ID, AutoIncidentEnabled: true})
	_, _ = svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{ResourceID: 102, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: c2.ID, AutoIncidentEnabled: true})
	_, _ = svc.CreateTarget(ctx, admin, model.DBDiagTargetCreateRequest{ResourceID: 103, Engine: model.DBDiagEnginePostgreSQL, DiagCredentialID: c3.ID, AutoIncidentEnabled: true})

	// Cause permanent CMDB drift on target 101!
	live101 := repo.resources[101]
	live101.ProfileHost = "10.0.0.99"
	repo.resources[101] = live101

	// P1-#5: Weekly ticks (7d apart) with maxTargetsPerRun=1 and retentionDays=1
	// erase previous snapshots every run, yet durable lastCursorResourceId MUST
	// complete 2 full rotations [101, 102, 103, 101, 102, 103] (never 101,102,101,102)!
	var lastSummary json.RawMessage
	var visited []uint64
	for tick := 1; tick <= 6; tick++ {
		clk.now = clk.now.Add(7 * 24 * time.Hour)
		sum, err := svc.RunSweepForJob(ctx, 77, lastSummary, model.DBDiagnosticsSweepJobConfig{MaxTargetsPerRun: 1, RetentionDays: 1})
		if err != nil {
			t.Fatalf("tick %d RunSweepForJob: %v", tick, err)
		}
		if tick > 1 && sum.PrunedSnapshots < 1 {
			t.Fatalf("tick %d expected prior snapshot pruned under 1d retention, got %+v", tick, sum)
		}
		visited = append(visited, sum.LastCursorResourceID)
		raw, _ := json.Marshal(sum)
		lastSummary = raw
	}
	wantSeq := []uint64{101, 102, 103, 101, 102, 103}
	for i := range wantSeq {
		if visited[i] != wantSeq[i] {
			t.Fatalf("weekly 1d-retention rotation visited %v, want exact 2 full rotations %v", visited, wantSeq)
		}
	}
	if len(probedHosts) != 4 || probedHosts[0] != "10.0.0.2" || probedHosts[1] != "10.0.0.3" || probedHosts[2] != "10.0.0.2" || probedHosts[3] != "10.0.0.3" {
		t.Fatalf("probedHosts = %v, want [10.0.0.2 10.0.0.3 10.0.0.2 10.0.0.3]", probedHosts)
	}

	// Reserved cleanup budget: tight 300ms ctx deadline with slow probes stops probing early and STILL prunes!
	probeDelay = 2 * time.Second
	prunesBefore := len(repo.prunedCutoffs)
	tightCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	sumTight, err := svc.RunSweepWithCursor(tightCtx, model.DBDiagnosticsSweepJobConfig{MaxTargetsPerRun: 2, RetentionDays: 7}, 103)
	if err != nil {
		t.Fatalf("tight budget sweep err = %v", err)
	}
	if !sumTight.BudgetExhausted || len(repo.prunedCutoffs) != prunesBefore+1 {
		t.Fatalf("expected budgetExhausted=true AND retention prune executed, got sum=%+v prunes=%d", sumTight, len(repo.prunedCutoffs))
	}

	// P1-12: Injected snapshot persistence error surfaces PersistErrors + non-nil sweep error!
	probeDelay = 0
	repo.recordSnapshotErr = errors.New("db write unavailable")
	sumErr, err := svc.RunSweepWithCursor(ctx, model.DBDiagnosticsSweepJobConfig{MaxTargetsPerRun: 1, RetentionDays: 7}, 0)
	if err == nil || sumErr.PersistErrors == 0 {
		t.Fatalf("expected snapshot persistence error to surface, got sum=%+v err=%v", sumErr, err)
	}
}
