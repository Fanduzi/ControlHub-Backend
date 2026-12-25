package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

type fakePreflightRepo struct {
	pctx           *PreflightChangeContext
	windows        []model.GovernanceWindow
	peers          []uint64
	incidents      []PreflightIncidentSignal
	diagState      PreflightDiagSnapshotState
	conflicts      []PreflightConflictSignal
	workloadRows   []model.DBTableWorkloadSnapshotRow
	leadNames      map[uint64][]string
	rolloutCtx     *PreflightRolloutStageContext
	hangOnIncident bool
	panicOnWindow  bool
	savedReport    *model.ChangePreflightResult
}

func (f *fakePreflightRepo) LoadPreflightChangeContext(context.Context, uint64) (*PreflightChangeContext, error) {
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

func (f *fakePreflightRepo) LoadRolloutStageForPreflight(context.Context, uint64, uint32) (*PreflightRolloutStageContext, error) {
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
