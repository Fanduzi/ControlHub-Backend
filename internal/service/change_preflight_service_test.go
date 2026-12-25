package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

type fakePreflightRepo struct {
	pctx            *PreflightChangeContext
	windows         []model.GovernanceWindow
	peers           []uint64
	incidents       []PreflightIncidentSignal
	diagState       PreflightDiagSnapshotState
	conflicts       []PreflightConflictSignal
	workloadRows    []model.DBTableWorkloadSnapshotRow
	leadNames       map[uint64][]string
	rolloutCtx      *PreflightRolloutStageContext
	hangOnIncident  bool
	panicOnWindow   bool
	loadParentDelay time.Duration
	loadStageDelay  time.Duration
	saveErr         error
	savedReport     *model.ChangePreflightResult
}

func (f *fakePreflightRepo) LoadPreflightChangeContext(ctx context.Context, _ uint64) (*PreflightChangeContext, error) {
	if f.loadParentDelay > 0 {
		select {
		case <-time.After(f.loadParentDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.pctx, nil
}

func (f *fakePreflightRepo) ListOverlappingGovernanceWindows(context.Context, time.Time, *time.Time, *time.Time) ([]model.GovernanceWindow, error) {
	if f.panicOnWindow {
		panic("simulated check panic")
	}
	return f.windows, nil
}

func (f *fakePreflightRepo) ListClusterPeerResourceIDs(context.Context, uint64) ([]uint64, error) {
	return f.peers, nil
}

func (f *fakePreflightRepo) ListOpenHighSevIncidentsForResources(ctx context.Context, _ []uint64) ([]PreflightIncidentSignal, error) {
	if f.hangOnIncident {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.incidents, nil
}

func (f *fakePreflightRepo) GetLatestDiagnosticStateForPreflight(context.Context, uint64) (PreflightDiagSnapshotState, error) {
	return f.diagState, nil
}

func (f *fakePreflightRepo) ListActiveExecutionConflictsForResources(context.Context, uint64, []uint64) ([]PreflightConflictSignal, error) {
	return f.conflicts, nil
}

func (f *fakePreflightRepo) ListTableWorkloadSnapshots24h(context.Context, uint64, uint64, []sqllint.TableRef, string, time.Time) ([]model.DBTableWorkloadSnapshotRow, error) {
	return f.workloadRows, nil
}

func (f *fakePreflightRepo) ListTeamLeadDisplayNames(context.Context, []uint64) (map[uint64][]string, error) {
	return f.leadNames, nil
}

func (f *fakePreflightRepo) SavePreflightReportWithAudit(_ context.Context, actor AuthenticatedUser, _ *uint64, res model.ChangePreflightResult, now time.Time) (model.ChangePreflightResult, error) {
	if f.saveErr != nil {
		return model.ChangePreflightResult{}, f.saveErr
	}
	id := uint64(99)
	res.ReportID = &id
	res.LatestSavedReportID = &id
	res.LatestSavedAt = &now
	res.TriggeredByUserID = &actor.ID
	res.CreatedAt = &now
	cp := res
	f.savedReport = &cp
	return res, nil
}

func (f *fakePreflightRepo) ListPreflightHistory(context.Context, uint64, int) ([]model.ChangePreflightResult, error) {
	if f.savedReport == nil {
		return []model.ChangePreflightResult{}, nil
	}
	return []model.ChangePreflightResult{*f.savedReport}, nil
}

func (f *fakePreflightRepo) LoadRolloutStageForPreflight(ctx context.Context, _ uint64, _ uint32) (*PreflightRolloutStageContext, error) {
	if f.loadStageDelay > 0 {
		select {
		case <-time.After(f.loadStageDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.rolloutCtx, nil
}

type fakePreflightBlastRadius struct {
	resp *model.BlastRadiusResponse
	err  error
}

func (f *fakePreflightBlastRadius) Analyze(context.Context, uint64, int) (*model.BlastRadiusResponse, error) {
	return f.resp, f.err
}

type fixedPreflightClock struct{ now time.Time }

func (c fixedPreflightClock) Now() time.Time { return c.now }

func sampleCleanPreflightRepo(now time.Time) (*fakePreflightRepo, *fakePreflightBlastRadius) {
	resID := uint64(42)
	resName := "orders-stg-mysql"
	tier := model.EnvironmentTierStaging
	envID := uint64(2)
	lag := int64(120)
	blocked := uint32(0)
	maxTrx := uint32(2)

	// Build 24h workload snapshots where peak is at hour 14 and current hour (now.Hour()==3) is quiet.
	peakTime := time.Date(now.Year(), now.Month(), now.Day()-1, 14, 0, 0, 0, time.UTC)
	recentTime := now.Add(-10 * time.Minute)
	interval := uint32(60)
	peakDelta := uint64(100000)
	recentDelta := uint64(500)
	estExplainRows := uint64(100)
	workload := []model.DBTableWorkloadSnapshotRow{
		{CapturedAt: peakTime, IntervalSec: &interval, DatabaseName: "shop_demo", TableName: "orders", DeltaInsertRows: &peakDelta},
		{CapturedAt: recentTime, IntervalSec: &interval, DatabaseName: "shop_demo", TableName: "orders", DeltaInsertRows: &recentDelta},
	}

	repo := &fakePreflightRepo{
		pctx: &PreflightChangeContext{
			Change: model.ChangeRequest{
				ID:              10,
				ChangeKey:       "CHG-000010",
				Title:           "Add index to orders",
				ChangeType:      model.ChangeTypeDatabaseDDL,
				RiskLevel:       model.ChangeRiskMedium,
				Status:          model.ChangeStatusPendingApproval,
				ExecutionKind:   model.ChangeExecutionKindManagedSQL,
				ResourceID:      &resID,
				EnvironmentTier: &tier,
				SpecSHA256:      strings.Repeat("a", 64),
			},
			LatestPrecheck: &model.ChangeSQLPrecheck{
				ID:               55,
				ChangeRequestID:  10,
				ChangeSpecSHA256: strings.Repeat("a", 64),
				Engine:           "mysql",
				DatabaseName:     "shop_demo",
				SQLText:          "ALTER TABLE orders ADD INDEX idx_status (status) -- secret literal 'alice@corp.internal'",
				StatementCount:   1,
				RiskLevel:        model.ChangeRiskLow,
				LiveCheckStatus:  model.LiveCheckStatusSucceeded,
				Findings:         []model.SQLPrecheckFinding{},
				Impact: &model.SQLPrecheckImpact{
					Tables:   []model.TableImpactSummary{{Schema: "shop_demo", TableName: "orders", Exists: true, EstimatedRows: 1200}},
					Explains: []model.StatementExplainImpact{{FullTableScan: false, EstimatedRows: &estExplainRows}},
				},
			},
			TargetResourceID:    &resID,
			TargetDisplayName:   &resName,
			TargetEnvironmentID: &envID,
			TargetTier:          &tier,
		},
		diagState: PreflightDiagSnapshotState{
			Configured:       true,
			Enabled:          true,
			TargetGeneration: 1,
			HasSnapshot:      true,
			CapturedAt:       now.Add(-5 * time.Minute),
			Status:           model.DBDiagStatusHealthy,
			BlockedSessions:  &blocked,
			MaxTrxAgeSec:     &maxTrx,
			ReplicationLagMs: &lag,
		},
		workloadRows: workload,
		leadNames:    map[uint64][]string{},
	}
	br := &fakePreflightBlastRadius{
		resp: &model.BlastRadiusResponse{
			RootResourceID:   resID,
			ImpactedServices: []model.BlastRadiusImpactedService{},
			ImpactedTeams:    []model.BlastRadiusImpactedTeam{},
		},
	}
	return repo, br
}

func TestChangePreflightService_All8GreenAndNoPIILeak(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)
	repo, br := sampleCleanPreflightRepo(now)
	svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})

	res, err := svc.Evaluate(context.Background(), 10)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Verdict != model.PreflightStatusGreen {
		t.Fatalf("Verdict = %q, want green; checks=%+v", res.Verdict, res.Checks)
	}
	if res.HardBlockCount != 0 || res.WarningCount != 0 || res.UnknownCount != 0 || res.TimedOut {
		t.Fatalf("counts = (%d,%d,%d) timedOut=%v, want all zero", res.HardBlockCount, res.WarningCount, res.UnknownCount, res.TimedOut)
	}
	wantKeys := model.CanonicalPreflightCheckKeys()
	if len(res.Checks) != 8 {
		t.Fatalf("len(Checks) = %d, want 8", len(res.Checks))
	}
	for i, key := range wantKeys {
		if res.Checks[i].CheckKey != key {
			t.Fatalf("check[%d].CheckKey = %q, want %q", i, res.Checks[i].CheckKey, key)
		}
		if res.Checks[i].Status != model.PreflightStatusGreen {
			t.Fatalf("check %s status = %q (detail=%s), want green", key, res.Checks[i].Status, res.Checks[i].DetailCode)
		}
	}
	// Verify raw SQL literal / email from SQL never leaks into notification draft.
	if strings.Contains(res.NotificationDraft, "alice@corp.internal") || strings.Contains(res.NotificationDraft, "ALTER TABLE") {
		t.Fatalf("notificationDraft leaked raw SQL or email: %q", res.NotificationDraft)
	}
}

func TestChangePreflightService_TimeoutReturnsGrayWithoutBlocking(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)
	repo, br := sampleCleanPreflightRepo(now)
	repo.hangOnIncident = true
	repo.panicOnWindow = true

	svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now}).WithTimeout(120 * time.Millisecond)

	start := time.Now()
	res, err := svc.Evaluate(context.Background(), 10)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("Evaluate blocked for %v, expected bounded <= 120ms budget", elapsed)
	}
	if !res.TimedOut {
		t.Fatal("expected TimedOut=true when active_incidents hangs")
	}
	if res.Verdict != model.PreflightStatusGray {
		t.Fatalf("Verdict = %q, want gray (fail-honest, never fake green)", res.Verdict)
	}
	if res.Checks[2].CheckKey != model.PreflightCheckGovernanceWindows || res.Checks[2].Status != model.PreflightStatusGray || res.Checks[2].DetailCode != "check_panic" {
		t.Fatalf("governance_windows panic recovery = %+v", res.Checks[2])
	}
	if res.Checks[3].CheckKey != model.PreflightCheckActiveIncidents || res.Checks[3].Status != model.PreflightStatusGray || res.Checks[3].DetailCode != "check_timeout" {
		t.Fatalf("active_incidents timeout = %+v", res.Checks[3])
	}
}

func TestChangePreflightService_VerdictPrecedenceAndRedaction(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)

	t.Run("stale diagnostics (>30m) returns honest gray", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.diagState.CapturedAt = now.Add(-45 * time.Minute)
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if res.Verdict != model.PreflightStatusGray || res.Checks[4].Status != model.PreflightStatusGray || res.Checks[4].DetailCode != "diagnostics_snapshot_stale" {
			t.Fatalf("stale diag verdict=%s check=%+v", res.Verdict, res.Checks[4])
		}
	})

	t.Run("red hard block overrides yellow and gray + redacts restricted owners/incidents/conflicts", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.pctx.LatestPrecheck.LiveCheckStatus = model.LiveCheckStatusNotRequested // gray
		repo.incidents = []PreflightIncidentSignal{
			{IncidentKey: "INC-SECRET-99", Severity: model.IncidentSeverityP1, Visible: false},
		}
		repo.conflicts = []PreflightConflictSignal{
			{ExecutionKey: "SQLEXEC-SECRET-88", Status: model.SQLExecStatusRunning, Visible: false},
		}
		teamID := uint64(5)
		br.resp = &model.BlastRadiusResponse{
			RootResourceID: 42,
			ImpactedServices: []model.BlastRadiusImpactedService{
				{ID: 77, Name: "checkout-api", DisplayName: "Checkout API", EnvironmentTier: model.EnvironmentTierProduction},
			},
			ImpactedTeams: []model.BlastRadiusImpactedTeam{
				{ID: teamID, Slug: "checkout", Name: "Checkout Platform"},
			},
			RestrictedImpactedCount: 1,
		}
		repo.leadNames = map[uint64][]string{
			teamID: {"Alice Lead (alice@corp.internal)", "bob@corp.internal"},
		}
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if res.Verdict != model.PreflightStatusRed || res.HardBlockCount < 2 || res.UnknownCount < 1 || res.WarningCount < 1 {
			t.Fatalf("unexpected verdict/counts: verdict=%s hard=%d warn=%d unknown=%d", res.Verdict, res.HardBlockCount, res.WarningCount, res.UnknownCount)
		}
		if res.RestrictedImpactedCount != 1 {
			t.Fatalf("RestrictedImpactedCount = %d, want 1", res.RestrictedImpactedCount)
		}
		// Zero leak of out-of-scope incident key, conflict key, restricted service name, or raw emails.
		if strings.Contains(res.NotificationDraft, "secret-billing-svc") ||
			strings.Contains(res.NotificationDraft, "INC-SECRET-99") ||
			strings.Contains(res.NotificationDraft, "SQLEXEC-SECRET-88") ||
			strings.Contains(res.NotificationDraft, "@corp.internal") {
			t.Fatalf("notificationDraft leaked restricted/PII data: %q", res.NotificationDraft)
		}
		for _, ao := range res.AffectedOwners {
			for _, ln := range ao.LeadNames {
				if strings.Contains(ln, "@") {
					t.Fatalf("AffectedOwners leadName leaked email: %q", ln)
				}
			}
		}
	})
}

func TestChangePreflightService_RolloutStageRollup(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)
	repo, br := sampleCleanPreflightRepo(now)
	repo.rolloutCtx = &PreflightRolloutStageContext{
		RolloutRunID: 7,
		StageOrdinal: 1,
		Targets: []model.SQLRolloutRunTargetView{
			{TargetOrdinal: 1, TargetResourceID: 42, TargetDisplayName: "orders-stg-mysql", DatabaseName: "shop_demo", ChangeRequestID: 10, ChangeKey: "CHG-000010"},
		},
	}
	svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
	resp, err := svc.EvaluateRolloutStage(context.Background(), 7, 1)
	if err != nil {
		t.Fatalf("EvaluateRolloutStage: %v", err)
	}
	if resp.Verdict != model.PreflightStatusGreen || len(resp.Targets) != 1 || resp.Targets[0].Verdict != model.PreflightStatusGreen {
		t.Fatalf("unexpected stage rollup: %+v", resp)
	}
}

func TestChangePreflightService_EndToEndBudgetAndFailedSave(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)

	t.Run("delayed parent context load times out within single budget", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.loadParentDelay = 400 * time.Millisecond
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now}).WithTimeout(100 * time.Millisecond)
		start := time.Now()
		_, err := svc.Evaluate(context.Background(), 10)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("delayed parent load err = %v, want ErrQueryTimeout", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("delayed parent load took %v, expected bounded <= 100ms budget", elapsed)
		}
	})

	t.Run("delayed rollout stage load times out within single budget", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.loadStageDelay = 400 * time.Millisecond
		repo.rolloutCtx = &PreflightRolloutStageContext{RolloutRunID: 7, StageOrdinal: 1}
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now}).WithTimeout(100 * time.Millisecond)
		start := time.Now()
		_, err := svc.EvaluateRolloutStage(context.Background(), 7, 1)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("delayed stage load err = %v, want ErrQueryTimeout", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("delayed stage load took %v, expected bounded <= 100ms budget", elapsed)
		}
	})

	t.Run("failed save never claims success", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.saveErr = errors.New("disk full")
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		_, err := svc.EvaluateAndPersist(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, 10)
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("EvaluateAndPersist failed save err = %v, want disk full error", err)
		}
	})
}

func TestChangePreflightService_TableWritePeakEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)
	interval := uint32(60)
	peakDelta := uint64(50000)
	zeroDelta := uint64(0)
	staleTime := now.Add(-2 * time.Hour)
	recentTime := now.Add(-5 * time.Minute)

	t.Run("stale-only samples (>30m ago) return gray workload_telemetry_unavailable", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.workloadRows = []model.DBTableWorkloadSnapshotRow{
			{CapturedAt: staleTime, IntervalSec: &interval, DatabaseName: "shop_demo", TableName: "orders", DeltaInsertRows: &peakDelta},
		}
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		ck := res.Checks[6]
		if ck.Status != model.PreflightStatusGray || ck.DetailCode != "workload_telemetry_unavailable" {
			t.Fatalf("stale-only table_write_peak = %+v, want gray/workload_telemetry_unavailable", ck)
		}
	})

	t.Run("disabled diagnostics returns gray workload_telemetry_unavailable", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.diagState.Enabled = false
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		ck := res.Checks[6]
		if ck.Status != model.PreflightStatusGray || ck.DetailCode != "workload_telemetry_unavailable" {
			t.Fatalf("disabled diag table_write_peak = %+v, want gray/workload_telemetry_unavailable", ck)
		}
	})

	t.Run("drifted diagnostics returns gray diagnostics_target_drift", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.diagState.EndpointDrift = true
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		ck := res.Checks[6]
		if ck.Status != model.PreflightStatusGray || ck.DetailCode != "diagnostics_target_drift" {
			t.Fatalf("drifted diag table_write_peak = %+v, want gray/diagnostics_target_drift", ck)
		}
	})

	t.Run("measured-zero recent interval returns green off_peak_window", func(t *testing.T) {
		repo, br := sampleCleanPreflightRepo(now)
		repo.workloadRows = []model.DBTableWorkloadSnapshotRow{
			{CapturedAt: staleTime, IntervalSec: &interval, DatabaseName: "shop_demo", TableName: "orders", DeltaInsertRows: &peakDelta},
			{CapturedAt: recentTime, IntervalSec: &interval, DatabaseName: "shop_demo", TableName: "orders", DeltaInsertRows: &zeroDelta},
		}
		svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
		res, err := svc.Evaluate(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		ck := res.Checks[6]
		if ck.Status != model.PreflightStatusGreen || ck.DetailCode != "off_peak_window" {
			t.Fatalf("measured-zero table_write_peak = %+v, want green/off_peak_window", ck)
		}
	})
}

func TestChangePreflightService_MetadataRedactionHrefsAndPerTeamServices(t *testing.T) {
	now := time.Date(2026, 12, 25, 3, 15, 0, 0, time.UTC)
	repo, br := sampleCleanPreflightRepo(now)
	repo.pctx.Change.Title = "Fix orders WHERE token='sk-secret-999' contact ops@corp.internal password=SuperSecret1"
	dirtyTarget := "ProdDB 'db_secret_val' (dba@corp.internal)"
	repo.pctx.TargetDisplayName = &dirtyTarget

	t1, t2 := uint64(10), uint64(20)
	br.resp = &model.BlastRadiusResponse{
		RootResourceID: 42,
		ImpactedServices: []model.BlastRadiusImpactedService{
			{ID: 101, Name: "checkout-api", DisplayName: "Checkout API", EnvironmentTier: model.EnvironmentTierStaging, OwningTeamID: &t1},
			{ID: 102, Name: "payments-api", DisplayName: "Payments API", EnvironmentTier: model.EnvironmentTierStaging, OwningTeamID: &t2},
			{ID: 103, Name: "orphan-svc", DisplayName: "Orphan Service", EnvironmentTier: model.EnvironmentTierStaging, OwningTeamID: nil},
		},
		ImpactedTeams: []model.BlastRadiusImpactedTeam{
			{ID: t1, Slug: "checkout", Name: "Checkout Team"},
			{ID: t2, Slug: "payments", Name: "Payments Team"},
		},
	}

	svc := NewChangePreflightService(repo, br, fixedPreflightClock{now: now})
	res, err := svc.Evaluate(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}

	// P2-04: Synthetic SQL literals, secret KVs, and emails redacted in TargetDisplayName & NotificationDraft.
	for _, forbidden := range []string{"sk-secret-999", "ops@corp.internal", "SuperSecret1", "db_secret_val", "dba@corp.internal"} {
		if res.TargetDisplayName != nil && strings.Contains(*res.TargetDisplayName, forbidden) {
			t.Fatalf("TargetDisplayName leaked %q: %q", forbidden, *res.TargetDisplayName)
		}
		if strings.Contains(res.NotificationDraft, forbidden) {
			t.Fatalf("NotificationDraft leaked %q: %q", forbidden, res.NotificationDraft)
		}
	}

	// P2-07: Emitted internal links match Console SPA routes.
	if res.Checks[2].Href == nil || *res.Checks[2].Href != "/changes?tab=windows" {
		t.Fatalf("governance_windows href = %v, want /changes?tab=windows", res.Checks[2].Href)
	}
	if res.Checks[6].Href == nil || *res.Checks[6].Href != "/databases/42/diagnostics?tab=workload" {
		t.Fatalf("table_write_peak href = %v, want /databases/42/diagnostics?tab=workload", res.Checks[6].Href)
	}

	// P2-07: Per-team verified serviceNames (never attributing unverified services).
	if len(res.AffectedOwners) != 2 {
		t.Fatalf("AffectedOwners len = %d, want 2", len(res.AffectedOwners))
	}
	if len(res.AffectedOwners[0].ServiceNames) != 1 || res.AffectedOwners[0].ServiceNames[0] != "Checkout API" {
		t.Fatalf("team 10 ServiceNames = %v, want [Checkout API]", res.AffectedOwners[0].ServiceNames)
	}
	if len(res.AffectedOwners[1].ServiceNames) != 1 || res.AffectedOwners[1].ServiceNames[0] != "Payments API" {
		t.Fatalf("team 20 ServiceNames = %v, want [Payments API]", res.AffectedOwners[1].ServiceNames)
	}
}
