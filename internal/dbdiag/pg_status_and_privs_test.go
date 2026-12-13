package dbdiag

import (
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestBuildPGLockSummary_ParallelGroupCanonicalWaiterAndPID0(t *testing.T) {
	waitMs := uint64(350) // late lock wait from pg_locks.waitstart (NOT long query state_change!)
	trxAge := uint64(45)

	rows := []pgActivityRow{
		// Blocker: prepared transaction PID 0 (appears via blockingPIDs) + normal leader 100
		{
			pid: 200, usename: "app", backendType: "client backend", state: "active",
			trxAgeSec: &trxAge, waitAgeMs: nil, blockingPIDs: []int32{0},
		},
		// 4 parallel workers under leader 200 also report blocked by PID 0; worker 201 has waitstart 350ms.
		{pid: 201, leaderPID: 200, usename: "app", backendType: "parallel worker", state: "active", waitAgeMs: &waitMs, blockingPIDs: []int32{0}},
		{pid: 202, leaderPID: 200, usename: "app", backendType: "parallel worker", state: "active", waitAgeMs: &waitMs, blockingPIDs: []int32{0}},
		{pid: 203, leaderPID: 200, usename: "app", backendType: "parallel worker", state: "active", waitAgeMs: &waitMs, blockingPIDs: []int32{0}},
		{pid: 204, leaderPID: 200, usename: "app", backendType: "parallel worker", state: "active", waitAgeMs: &waitMs, blockingPIDs: []int32{0}},
	}

	summary := BuildPGLockSummary(rows, nil)
	if summary.BlockedSessions == nil || *summary.BlockedSessions != 1 {
		t.Fatalf("parallel worker group must count as 1 canonical blocked leader, got %v", summary.BlockedSessions)
	}
	if summary.RootBlockerCount == nil || *summary.RootBlockerCount != 1 {
		t.Fatalf("expected 1 root blocker (PID 0), got %v", summary.RootBlockerCount)
	}
	if summary.MaxLockWaitMs == nil || *summary.MaxLockWaitMs != 350 {
		t.Fatalf("expected MaxLockWaitMs=350 from waitstart (not 45000ms trx age), got %v", summary.MaxLockWaitMs)
	}
	var sawPID0 bool
	for _, s := range summary.Sessions {
		if s.SessionID == "0" {
			sawPID0 = true
			if s.Actionable {
				t.Fatal("prepared transaction PID 0 must stay actionable=false")
			}
		}
	}
	if !sawPID0 {
		t.Fatal("expected prepared transaction PID 0 to be preserved in session list")
	}
}

func TestEvaluatePGPrivilegeAssessment_CleanOverprivilegedIndeterminateAndPG14Public(t *testing.T) {
	// 1. Clean PG 16 diagnostic_ro role.
	clean := EvaluatePGPrivilegeAssessment(PGPrivilegeSummary{
		HasReadAllStats: true,
	}, model.DBDiagCredKindDiagnosticRO)
	if clean.Overprivileged || clean.Indeterminate {
		t.Fatalf("clean role assessment = %+v, want clean", clean)
	}

	// 2. diagnostic_ro with pg_signal_backend is overprivileged.
	sig := EvaluatePGPrivilegeAssessment(PGPrivilegeSummary{
		HasReadAllStats:  true,
		HasSignalBackend: true,
	}, model.DBDiagCredKindDiagnosticRO)
	if !sig.Overprivileged {
		t.Fatalf("diagnostic_ro with pg_signal_backend must be flagged overprivileged: %+v", sig)
	}

	// 3. Denied catalog inspection is explicitly indeterminate (never silently clean!).
	indet := EvaluatePGPrivilegeAssessment(PGPrivilegeSummary{
		HasReadAllStats:       true,
		TableWriteCheckFailed: true,
	}, model.DBDiagCredKindDiagnosticRO)
	if !indet.Indeterminate || indet.Overprivileged {
		t.Fatalf("denied catalog check = %+v, want Indeterminate=true Overprivileged=false", indet)
	}

	// 4. PG 14 inherited default PUBLIC CREATE on public emits hardening warning without blocking legitimate diag_ro.
	pg14 := EvaluatePGPrivilegeAssessment(PGPrivilegeSummary{
		HasReadAllStats:            true,
		HasPG14DefaultPublicCreate: true,
	}, model.DBDiagCredKindDiagnosticRO)
	if pg14.Overprivileged || pg14.Indeterminate || len(pg14.Warnings) == 0 {
		t.Fatalf("PG 14 inherited PUBLIC CREATE = %+v, want warning-only without overprivileged", pg14)
	}
}

func TestEvaluateOverviewStatusAndBreaches_ZeroDisabledWarningVsCriticalAndMixed(t *testing.T) {
	// 1. Threshold 0 ALWAYS disables that check (never matches >= 0!).
	zeroThresholds := model.DBDiagThresholds{} // all zeros = all threshold checks disabled
	zeroLag := int64(0)
	zeroBlocked := uint64(0)
	zeroDelta := uint64(0)
	st, breaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{BlockedSessions: &zeroBlocked},
		model.DBDiagReplicationSummary{MaxLagMs: &zeroLag},
		model.DBDiagDeadlocksSummary{Delta: &zeroDelta},
		nil, nil, zeroThresholds,
	)
	if st != model.DBDiagStatusHealthy || len(breaches) != 0 {
		t.Fatalf("zero thresholds must disable checks: status=%q breaches=%+v", st, breaches)
	}

	// 2. Warning-only samples (ordinary inactive slot, 76% freeze ratio, 55% wraparound, warning lag) produce 0 critical breaches!
	tDef := model.DefaultDBDiagThresholds()
	inactive1 := uint64(1)
	freeze76 := 76.0
	wrap55 := 55.0
	warnLag := int64(10000)
	stWarn, warnBreaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{},
		model.DBDiagReplicationSummary{
			MaxLagMs:            &warnLag,
			PGInactiveSlotCount: &inactive1,
			PGSlots:             []model.DBDiagPGSlotItem{{SlotName: "s1", Active: false, WalStatus: "reserved"}},
		},
		model.DBDiagDeadlocksSummary{},
		&model.DBDiagPGBloatXIDSummary{
			Status:               model.DBDiagCapAvailable,
			MaxXIDFreezeRatioPct: &freeze76,
			MaxXIDWraparoundPct:  &wrap55,
		},
		nil, tDef,
	)
	if stWarn != model.DBDiagStatusWarning || len(warnBreaches) != 0 {
		t.Fatalf("warning-only samples must NOT emit critical breaches: status=%q breaches=%+v", stWarn, warnBreaches)
	}

	// 3. Unmeasured/missing (nil) metrics produce healthy + 0 breaches (e.g. PG standby with nil MaxLagMs).
	stNil, nilBreaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{},
		model.DBDiagReplicationSummary{Role: model.DBDiagRoleStandby, MaxLagMs: nil},
		model.DBDiagDeadlocksSummary{Delta: nil},
		nil, nil, tDef,
	)
	if stNil != model.DBDiagStatusHealthy || len(nilBreaches) != 0 {
		t.Fatalf("nil metrics must stay healthy with 0 breaches: status=%q breaches=%+v", stNil, nilBreaches)
	}

	// 4. Warning alongside an unrelated critical category emits ONLY the critical category!
	critInactive := uint64(1)
	stMix, mixBreaches := EvaluateOverviewStatusAndBreaches(
		model.DBDiagLockSummary{},
		model.DBDiagReplicationSummary{
			MaxLagMs:                    &warnLag, // warning only (< 30000ms)
			PGInactiveSlotCount:         &inactive1,
			PGCriticalInactiveSlotCount: &critInactive, // critical!
		},
		model.DBDiagDeadlocksSummary{},
		&model.DBDiagPGBloatXIDSummary{
			Status:               model.DBDiagCapAvailable,
			MaxXIDFreezeRatioPct: &freeze76, // warning/healthy only (< 95%)
		},
		nil, tDef,
	)
	if stMix != model.DBDiagStatusCritical || len(mixBreaches) != 1 || mixBreaches[0].Category != "pg_slot_inactive" {
		t.Fatalf("mixed warning+critical must emit ONLY pg_slot_inactive breach: status=%q breaches=%+v", stMix, mixBreaches)
	}
}
