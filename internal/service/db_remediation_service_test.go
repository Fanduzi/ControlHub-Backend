package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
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
	f.remMu.Lock()
	defer f.remMu.Unlock()
	key := fmt.Sprintf("%d:%s", actorUserID, idempotencyKey)
	if id, ok := f.byActorIdem[key]; ok {
		cp := f.remediations[id]
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeDBRemAndSweepRepo) CommitRemediationIntent(_ context.Context, in DBRemediationCommitInput) (model.DBRemediationAction, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	if f.usedHandles[in.ObservationHandleSHA256] {
		return model.DBRemediationAction{}, ErrDBRemediationHandleInvalid
	}
	f.usedHandles[in.ObservationHandleSHA256] = true
	id := f.nextRemID
	f.nextRemID++
	act := model.DBRemediationAction{
		ID:               id,
		ActionKey:        fmt.Sprintf("REM-%06d", id),
		IdempotencyKey:   in.IdempotencyKey,
		ResourceID:       in.ResourceID,
		TargetGeneration: in.ExpectedGeneration,
		Engine:           in.Engine,
		ActionKind:       in.ActionKind,
		TargetSessionRef: in.TargetSessionRef,
		FingerprintJSON:  json.RawMessage(in.FingerprintJSON),
		Reason:           in.Reason,
		ActorUserID:      in.ActorUserID,
		StepUpProofRef:   in.StepUpProofRef,
		Status:           model.DBRemStatusIntentCommitted,
		LinkedIncidentID: in.LinkedIncidentID,
		CreatedAt:        in.Now,
		UpdatedAt:        in.Now,
	}
	f.remediations[id] = act
	f.byActorIdem[fmt.Sprintf("%d:%s", in.ActorUserID, in.IdempotencyKey)] = id
	return act, nil
}

func (f *fakeDBRemAndSweepRepo) FinalizeRemediationWithAuditAndOutbox(_ context.Context, in DBRemediationFinalizeInput) (model.DBRemediationAction, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	act := f.remediations[in.ActionID]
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

func (f *fakeDBRemAndSweepRepo) ListSweepTargets(_ context.Context, limit int) ([]DBDiagSweepTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []DBDiagSweepTarget
	for _, t := range f.targets {
		if t.Enabled {
			out = append(out, DBDiagSweepTarget{ResourceID: t.ResourceID, TargetGeneration: t.TargetGeneration, Engine: t.Engine})
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeDBRemAndSweepRepo) PruneOldSnapshots(_ context.Context, cutoff time.Time, _ int) (int64, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
	f.prunedCutoffs = append(f.prunedCutoffs, cutoff)
	return 3, nil
}

func (f *fakeDBRemAndSweepRepo) UpsertDBDiagAutoIncident(_ context.Context, sig DBDiagIncidentSignal, _ time.Time) (uint64, bool, error) {
	f.remMu.Lock()
	defer f.remMu.Unlock()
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
	mfaEnabled map[uint64]bool
	validCode  string
	used       bool
}

func (f *fakeStepUpVerifier) IsUserMFAEnabled(_ context.Context, userID uint64) (bool, error) {
	return f.mfaEnabled[userID], nil
}

func (f *fakeStepUpVerifier) VerifyStepUpTOTP(_ context.Context, userID uint64, code string) (string, error) {
	if !f.mfaEnabled[userID] || code == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	if code != f.validCode || f.used {
		return "", ErrInvalidMFACode
	}
	f.used = true
	return "totp:59500000:0123456789abcdef", nil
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
	col := &fakeDBDiagCollector{
		overviewRes: dbdiag.OverviewResult{
			Server:       dbdiag.ServerInfo{Flavor: model.DBDiagFlavorPostgreSQL, Version: "16.4"},
			CapturedAt:   clk.Now(),
			Status:       model.DBDiagStatusWarning,
			Capabilities: model.UnknownDBDiagCapabilities(),
			Locks: model.DBDiagLockSummary{
				Status: model.DBDiagCapAvailable,
				Sessions: []model.DBDiagSessionItem{
					{SessionID: "4242", DBUser: "app", Command: "active", State: "active", Actionable: true},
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

	// Seed diagnostic_ro and remediation_kill PG credentials + target.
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

	// 1. Overview issues sealed observationHandle ONLY on actionable session for global admin/editor, NEVER for scoped editor!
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
	ovScoped, err := svc.GetOverview(ctx, scopedEditor, 22)
	if err != nil {
		t.Fatalf("GetOverview(scoped): %v", err)
	}
	if !ovScoped.DetailRedactedByScope || ovScoped.RemediationAvailable || len(ovScoped.Locks.Sessions) != 0 {
		t.Fatalf("scoped editor overview must redact detail and remediationAvailable: %+v", ovScoped)
	}
	handle := *ovAdmin.Locks.Sessions[0].ObservationHandle

	// 2. RBAC & Hard Terminate fail-closed checks.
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

	// 3. Cross-actor handle rejected BEFORE burning TOTP.
	if _, err := svc.ExecuteRemediation(ctx, globalEditor, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "global editor tries admin handle", IdempotencyKey: "k-cross-actor", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("cross-actor handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}
	if stepUp.used {
		t.Fatal("invalid handle must NOT consume step-up TOTP")
	}

	// 4. Production target unconditionally requires Step-Up TOTP.
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-no-totp",
	}); !errors.Is(err, ErrDBRemediationStepUpRequired) {
		t.Fatalf("missing totp on prod err = %v, want ErrDBRemediationStepUpRequired", err)
	}

	// 5. Valid soft cancel with Step-Up TOTP succeeds once!
	act, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-ok-1", TOTPCode: "654321",
	})
	if err != nil {
		t.Fatalf("ExecuteRemediation valid: %v", err)
	}
	if act.ActionKey != "REM-000001" || act.Status != model.DBRemStatusObservedEnded || phase2Calls != 1 {
		t.Fatalf("unexpected remediation result: %+v phase2Calls=%d", act, phase2Calls)
	}

	// 6. Idempotent retry returns exact persisted action without re-running Phase 2 or TOTP.
	actReplay, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "cancel long running analytical query", IdempotencyKey: "k-ok-1", TOTPCode: "654321",
	})
	if err != nil || actReplay.ID != act.ID || phase2Calls != 1 {
		t.Fatalf("idempotent replay = (%+v, %v) phase2Calls=%d", actReplay, err, phase2Calls)
	}

	// 7. Reusing the SAME handle with a new idempotencyKey + fresh TOTP is rejected single-use!
	stepUp.used = false
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: handle,
		Reason: "attempt to replay consumed handle", IdempotencyKey: "k-ok-2", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("replayed handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}

	// 8. Expired handle (> 120s) rejected.
	ov2, _ := svc.GetOverview(ctx, admin, 22)
	clk.now = clk.now.Add(125 * time.Second)
	if _, err := svc.ExecuteRemediation(ctx, admin, 22, model.DBRemediationCreateRequest{
		ActionKind: model.DBRemActionPGCancelBackend, ObservationHandle: *ov2.Locks.Sessions[0].ObservationHandle,
		Reason: "attempt to use expired handle", IdempotencyKey: "k-expired", TOTPCode: "654321",
	}); !errors.Is(err, ErrDBRemediationHandleInvalid) {
		t.Fatalf("expired handle err = %v, want ErrDBRemediationHandleInvalid", err)
	}

	// 9. Scheduled db_diagnostics_sweep via SchedulerExecutors:
	//    - Unreachable target does NOT open an auto-incident.
	//    - Measured critical PG inactive slot opens exactly ONE deduplicated auto-incident across 2 sweeps.
	col.overviewErr = dbdiag.ErrTargetUnreachable
	exec := NewSchedulerExecutors(SchedulerExecutorsOptions{DBDiagnosticsSvc: svc, Clock: clk})
	resUnreach := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	if !resUnreach.Succeeded || len(repo.autoIncidents) != 0 {
		t.Fatalf("unreachable sweep must succeed without paging auto-incident: %+v incidents=%d", resUnreach, len(repo.autoIncidents))
	}

	col.overviewErr = nil
	inactiveSlots := uint64(2)
	col.overviewRes.Replication.PGInactiveSlotCount = &inactiveSlots
	col.overviewRes.Status = model.DBDiagStatusCritical
	res1 := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	res2 := exec.Execute(ctx, model.ScheduledJob{
		ID: 1, JobKind: model.ScheduledJobKindDBDiagnosticsSweep, IsGlobal: true,
		ConfigJSON: json.RawMessage(`{"maxTargetsPerRun":10,"retentionDays":7}`),
	})
	if !res1.Succeeded || !res2.Succeeded {
		t.Fatalf("sweep runs failed: res1=%+v res2=%+v", res1, res2)
	}
	if len(repo.autoIncidents) != 1 || repo.autoIncidents[0].Category != "pg_slot_inactive" {
		t.Fatalf("expected exactly 1 deduplicated pg_slot_inactive auto-incident, got %+v", repo.autoIncidents)
	}
	if len(repo.prunedCutoffs) != 3 {
		t.Fatalf("expected retention prune on every sweep run, got %d", len(repo.prunedCutoffs))
	}
}
