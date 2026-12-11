package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeRunRepo struct {
	runs          []model.SavedInvestigationRun
	owners        map[uint64]uint64
	auditMachines map[uint64]uint64
	nextID        uint64
	getErr        error
}

func (f *fakeRunRepo) InsertInvestigationRun(_ context.Context, owner uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	f.nextID++
	run.ID, run.CapturedAt = f.nextID, now
	if f.owners == nil {
		f.owners = map[uint64]uint64{}
	}
	f.owners[run.ID] = owner
	f.runs = append(f.runs, run)
	return run, nil
}

func (f *fakeRunRepo) InsertPersonalMachineInvestigationRun(ctx context.Context, owner, machinePrincipalID uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	saved, err := f.InsertInvestigationRun(ctx, owner, run, now)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if f.auditMachines == nil {
		f.auditMachines = map[uint64]uint64{}
	}
	f.auditMachines[saved.ID] = machinePrincipalID
	return saved, nil
}

func (f *fakeRunRepo) ListInvestigationRuns(context.Context, uint64, int) ([]model.SavedInvestigationRun, error) {
	return f.runs, nil
}

func (f *fakeRunRepo) GetInvestigationRun(_ context.Context, owner, id uint64) (model.SavedInvestigationRun, error) {
	if f.getErr != nil {
		return model.SavedInvestigationRun{}, f.getErr
	}
	if f.owners[id] != owner {
		return model.SavedInvestigationRun{}, sql.ErrNoRows
	}
	for _, run := range f.runs {
		if run.ID == id {
			run.OwnedByCaller = true
			return run, nil
		}
	}
	return model.SavedInvestigationRun{}, sql.ErrNoRows
}

func (f *fakeRunRepo) ListVisibleInvestigationRuns(_ context.Context, caller uint64, scope string, _ int) ([]model.SavedInvestigationRun, error) {
	var out []model.SavedInvestigationRun
	for i := len(f.runs) - 1; i >= 0; i-- {
		run := f.runs[i]
		owned := f.owners[run.ID] == caller
		switch scope {
		case model.InvestigationScopePersonal:
			if !owned {
				continue
			}
		case model.InvestigationScopeShared:
			if run.Visibility != model.InvestigationVisibilityShared {
				continue
			}
		default:
			if !owned && run.Visibility != model.InvestigationVisibilityShared {
				continue
			}
		}
		run.OwnedByCaller = owned
		out = append(out, run)
	}
	return out, nil
}

func (f *fakeRunRepo) GetVisibleInvestigationRun(_ context.Context, caller, id uint64) (model.SavedInvestigationRun, error) {
	if f.getErr != nil {
		return model.SavedInvestigationRun{}, f.getErr
	}
	for _, run := range f.runs {
		if run.ID != id {
			continue
		}
		owned := f.owners[run.ID] == caller
		if !owned && run.Visibility != model.InvestigationVisibilityShared {
			return model.SavedInvestigationRun{}, sql.ErrNoRows
		}
		run.OwnedByCaller = owned
		return run, nil
	}
	return model.SavedInvestigationRun{}, sql.ErrNoRows
}

type fakeSummaryExecutionReader struct {
	fakeExecutionReader
	summary      model.InvestigationExecutionSummary
	summaryErr   error
	summaryOwner uint64
}

func (f *fakeSummaryExecutionReader) ReadOwnedExecutionSummary(_ context.Context, owner, _ uint64) (model.InvestigationExecutionSummary, error) {
	if f.summaryErr != nil {
		return model.InvestigationExecutionSummary{}, f.summaryErr
	}
	if f.summaryOwner != 0 && owner != f.summaryOwner {
		return model.InvestigationExecutionSummary{}, ErrQueryExecutionNotFound
	}
	return f.summary, nil
}

type fakeExecutionReader struct {
	evidence model.PGLockEvidence
	err      error
	calls    int
}

func (f *fakeExecutionReader) ReadPGLockEvidence(_ context.Context, identity model.QueryExecutionIdentity, executionID uint64) (model.PGLockEvidence, error) {
	f.calls++
	if f.err != nil {
		return model.PGLockEvidence{}, f.err
	}
	if identity.ID == 0 || identity.Kind != model.QueryExecutionActorUser {
		return model.PGLockEvidence{}, ErrQueryNotAllowed
	}
	evidence := f.evidence
	evidence.ExecutionID = ""
	return evidence, nil
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

type fakeDeploymentRepo struct {
	receipt model.DeploymentReceipt
	owner   string
}

func (f *fakeDeploymentRepo) RecordDeployment(context.Context, DeploymentActor, model.DeploymentReceipt, time.Time) (model.DeploymentReceipt, error) {
	return f.receipt, nil
}
func (f *fakeDeploymentRepo) IsDeploymentEnvironment(context.Context, uint64) (bool, error) {
	return true, nil
}
func (f *fakeDeploymentRepo) DeploymentServiceEvidence(_ context.Context, ids []uint64) (map[uint64]model.DeploymentServiceEvidence, error) {
	out := map[uint64]model.DeploymentServiceEvidence{}
	for _, id := range ids {
		out[id] = model.DeploymentServiceEvidence{Owner: f.owner}
	}
	return out, nil
}
func (f *fakeDeploymentRepo) ListDeployments(_ context.Context, _ uint64, ids []uint64, from, through time.Time, _ int) ([]model.DeploymentReceipt, error) {
	for _, id := range ids {
		if id == f.receipt.ServiceID && !f.receipt.DeployedAt.Before(from) && !f.receipt.DeployedAt.After(through) {
			return []model.DeploymentReceipt{f.receipt}, nil
		}
	}
	return nil, nil
}

func newRunTestService(t *testing.T, executions ExecutionEvidenceReader) (*DeploymentService, *fakeRunRepo) {
	t.Helper()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	receipt := model.DeploymentReceipt{EventID: "orders-1", ServiceID: 101, EnvironmentID: 2,
		DeployedAt: now.Add(-5 * time.Minute), SourceURL: "https://github.com/Fanduzi/ControlHub-Backend/commit/eb9e3da02379885db49567bc36bc7ffb82adb9c4"}
	topologyRepo := &fakeTopologyRepo{resources: map[uint64]model.Resource{
		101: {ID: 101, ResourceType: model.ResourceTypeService, DisplayName: "orders-api", EnvironmentID: 2},
		102: {ID: 102, ResourceType: model.ResourceTypeDatabaseCluster, DisplayName: "orders-db", EnvironmentID: 2},
	}, relations: []model.ResourceRelation{{FromResourceID: 101, ToResourceID: 102, RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-time.Hour)}}}
	runs := &fakeRunRepo{}
	deployments := NewDeploymentService(&fakeDeploymentRepo{receipt: receipt, owner: "Platform Team"}, NewTopologyService(topologyRepo), fixedClock{now: now}).
		WithInvestigationRuns(runs).
		WithCaptureKey([]byte("capture-test-key"))
	if executions != nil {
		deployments.WithExecutionEvidence(executions)
	}
	return deployments, runs
}

// A cited execution is proven readable before it is stored, and the captured
// evidence is what the run keeps — not a pointer to live state.
func TestSaveInvestigationLinksOnlyReadableExecutions(t *testing.T) {
	executions := &fakeExecutionReader{evidence: model.PGLockEvidence{TargetID: 102, Status: "lock_wait_observed",
		RecordedAt: time.Date(2026, 12, 3, 11, 58, 0, 0, time.UTC)}}
	deployments, runs := newRunTestService(t, executions)
	reviewed := mustReview(t, deployments, 101, "orders-1")
	saved, err := deployments.SaveInvestigation(t.Context(), 7, 101, saveRequest(reviewed, "  p95 rose after deploy  ", "42"))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Execution == nil || saved.Execution.ExecutionID != "42" || saved.Execution.LockEvidence == nil || saved.Execution.LockEvidence.Status != "lock_wait_observed" {
		t.Fatalf("the run must keep the readable lock evidence: %+v", saved.Execution)
	}
	if saved.Conclusion != "p95 rose after deploy" {
		t.Fatalf("conclusion = %q", saved.Conclusion)
	}
	stored := runs.runs[0].Evidence
	if stored.Selected == nil || stored.Selected.EventID != "orders-1" || len(stored.Dependencies) != 1 || stored.Dependencies[0].ResourceID != 102 {
		t.Fatalf("persisted evidence lost the anchor: %+v", stored)
	}
	if stored.Service.Owner != "Platform Team" || stored.Service.Name != "orders-api" {
		t.Fatal("persisted evidence must retain the service identity and owner")
	}

	unreadable := &fakeExecutionReader{err: ErrQueryExecutionNotFound}
	blocked, blockedRuns := newRunTestService(t, unreadable)
	blockedReview := mustReview(t, blocked, 101, "orders-1")
	if _, err := blocked.SaveInvestigation(t.Context(), 7, 101, saveRequest(blockedReview, "x", "42")); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("an unreadable execution must be refused, got %v", err)
	}
	if len(blockedRuns.runs) != 0 {
		t.Fatal("a refused reference must not write a run")
	}
	if _, err := blocked.SaveInvestigation(t.Context(), 7, 101, saveRequest(blockedReview, "x", "042")); !errors.Is(err, ErrValidationFailed) {
		t.Fatal("a non-canonical execution ID must be refused")
	}
	if _, err := blocked.SaveInvestigation(t.Context(), 7, 101, saveRequest(blockedReview, "   ", "")); !errors.Is(err, ErrValidationFailed) {
		t.Fatal("an empty conclusion must be refused")
	}
	if _, err := blocked.SaveInvestigation(t.Context(), 7, 101, saveRequest(blockedReview, "x", "0")); !errors.Is(err, ErrValidationFailed) || unreadable.calls != 1 {
		t.Fatalf("an unparseable reference must be refused before the reader, calls=%d", unreadable.calls)
	}
}

// Listing receipts without selecting one must not panic or mint a capture.
func TestInvestigationListWithoutSelectionHasNoCapture(t *testing.T) {
	deployments, _ := newRunTestService(t, nil)
	listed, err := deployments.InvestigateService(t.Context(), 101, "")
	if err != nil {
		t.Fatal(err)
	}
	if listed.Selected != nil || listed.CaptureToken != "" || len(listed.Deployments) != 1 {
		t.Fatalf("unselected review = %+v", listed)
	}
}

// A rerun appends a new capture and never rewrites the earlier run.
func TestRerunInvestigationAppendsAndKeepsTheEarlierRun(t *testing.T) {
	deployments, runs := newRunTestService(t, nil)
	first, err := deployments.SaveInvestigation(t.Context(), 7, 101, saveRequest(mustReview(t, deployments, 101, "orders-1"), "first read", ""))
	if err != nil {
		t.Fatal(err)
	}
	// A saved receipt stays usable after it passes outside the recent-deployments list.
	deployments.clock = fixedClock{now: first.CapturedAt.Add(48 * time.Hour)}
	second, err := deployments.RerunInvestigation(t.Context(), 7, first.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || second.ParentRunID == nil || *second.ParentRunID != first.ID {
		t.Fatalf("rerun = %+v", second)
	}
	if second.Evidence.Selected == nil || *second.Evidence.Selected != *first.Evidence.Selected {
		t.Fatal("the new capture must retain the exact pinned deployment")
	}
	if second.Evidence.CaptureToken != "" || runs.runs[1].Evidence.CaptureToken != "" {
		t.Fatal("a stored run must never keep the short-lived capture token")
	}
	if second.Conclusion != "first read" {
		t.Fatal("an omitted conclusion must inherit the earlier wording")
	}
	if runs.runs[0].Conclusion != "first read" || runs.runs[0].ParentRunID != nil {
		t.Fatal("the earlier run must stay untouched")
	}
	if _, err := deployments.RerunInvestigation(t.Context(), 8, first.ID, "", ""); !errors.Is(err, ErrInvestigationRunNotFound) {
		t.Fatalf("a foreign run must resolve as not found, got %v", err)
	}
	if len(runs.runs) != 2 {
		t.Fatal("a refused rerun must not write a run")
	}
	if _, err := deployments.RerunInvestigation(t.Context(), 7, first.ID, "", "bogus"); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid visibility on /me rerun must fail validation, got %v", err)
	}
	sharedRun, err := deployments.RerunInvestigation(t.Context(), 7, first.ID, "share note", model.InvestigationVisibilityShared)
	if err != nil || sharedRun.Visibility != model.InvestigationVisibilityShared {
		t.Fatalf("owner /me rerun should honor shared visibility, got run=%+v err=%v", sharedRun, err)
	}
	downgraded, err := deployments.RerunInvestigation(t.Context(), 7, sharedRun.ID, "private note", model.InvestigationVisibilityPersonal)
	if err != nil || downgraded.Visibility != model.InvestigationVisibilityPersonal {
		t.Fatalf("owner /me rerun must honor visibility=personal downgrade, got run=%+v err=%v", downgraded, err)
	}
}

// mustReview is the exact evidence an operator would see before saving.
func mustReview(t *testing.T, deployments *DeploymentService, serviceID uint64, eventID string) model.ServiceInvestigation {
	t.Helper()
	reviewed, err := deployments.InvestigateService(t.Context(), serviceID, eventID)
	if err != nil {
		t.Fatal(err)
	}
	if reviewed.CaptureToken == "" {
		t.Fatal("a review must carry its capture token")
	}
	return reviewed
}

func saveRequest(reviewed model.ServiceInvestigation, conclusion, executionID string) model.SaveInvestigationRequest {
	return model.SaveInvestigationRequest{
		Deployment: reviewed.Selected.EventID, Conclusion: conclusion, ExecutionID: executionID,
		Evidence: &reviewed, CaptureToken: reviewed.CaptureToken,
	}
}

func TestSharedInvestigationRedactsPrivateExecutionAndAllowsTeammateRerun(t *testing.T) {
	executions := &fakeSummaryExecutionReader{
		fakeExecutionReader: fakeExecutionReader{
			evidence: model.PGLockEvidence{
				TargetID: 102, Status: model.PGLockWaitObserved,
				RecordedAt: time.Date(2026, 12, 3, 11, 58, 0, 0, time.UTC),
				Wait:       &model.PGLockWait{ObservedAt: time.Date(2026, 12, 3, 11, 58, 1, 0, time.UTC), BlockingSessions: 2},
			},
		},
		summary: model.InvestigationExecutionSummary{
			TargetID: 102, TargetName: "orders-db", Engine: "postgresql", Status: "success", RowCount: 14,
			RecordedAt: time.Date(2026, 12, 3, 11, 58, 0, 0, time.UTC),
		},
		summaryOwner: 7,
	}
	deployments, _ := newRunTestService(t, executions)

	// Invalid visibility is rejected.
	badVis := saveRequest(mustReview(t, deployments, 101, "orders-1"), "bad vis", "")
	badVis.Visibility = "public"
	if _, err := deployments.SaveInvestigation(t.Context(), 7, 101, badVis); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid visibility err = %v", err)
	}

	// Owner 7 saves one personal run and one shared run citing execution 42.
	personal, err := deployments.SaveInvestigation(t.Context(), 7, 101, saveRequest(mustReview(t, deployments, 101, "orders-1"), "private draft", ""))
	if err != nil || personal.Visibility != model.InvestigationVisibilityPersonal {
		t.Fatalf("personal save = %+v, err=%v", personal, err)
	}
	sharedReq := saveRequest(mustReview(t, deployments, 101, "orders-1"), "shared finding", "42")
	sharedReq.Visibility = model.InvestigationVisibilityShared
	shared, err := deployments.SaveInvestigation(t.Context(), 7, 101, sharedReq)
	if err != nil || shared.Visibility != model.InvestigationVisibilityShared || shared.Execution == nil || shared.Execution.Summary == nil || shared.Execution.LockEvidence == nil {
		t.Fatalf("shared save = %+v, err=%v", shared, err)
	}

	// Teammate 8 cannot see personal run, sees shared run with private executionId & lockEvidence redacted.
	if _, err := deployments.GetVisibleInvestigation(t.Context(), 8, personal.ID); !errors.Is(err, ErrInvestigationRunNotFound) {
		t.Fatalf("teammate read private run err = %v", err)
	}
	teammateView, err := deployments.GetVisibleInvestigation(t.Context(), 8, shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	if teammateView.OwnedByCaller || teammateView.Execution == nil || !teammateView.Execution.OwnerOnlyRedacted || teammateView.Execution.ExecutionID != "" || teammateView.Execution.LockEvidence != nil {
		t.Fatalf("teammate view leaked private execution details: %+v", teammateView.Execution)
	}
	if teammateView.Execution.Summary == nil || teammateView.Execution.Summary.RowCount != 14 || teammateView.Execution.Summary.Engine != "postgresql" {
		t.Fatalf("teammate view lost safe execution summary: %+v", teammateView.Execution)
	}

	// Teammate 8 reruns shared run: creates new run owned by 8 citing parent, without inheriting owner 7's execution.
	rerun, err := deployments.RerunVisibleInvestigation(t.Context(), 8, shared.ID, "verified recovery after rollback", "")
	if err != nil {
		t.Fatal(err)
	}
	if rerun.ParentRunID == nil || *rerun.ParentRunID != shared.ID || !rerun.OwnedByCaller || rerun.Visibility != model.InvestigationVisibilityShared || rerun.Execution != nil {
		t.Fatalf("teammate rerun = %+v", rerun)
	}

	// List scope filtering works accurately for both operators, and foreign shared
	// runs with execution citations retain the marker-only ownerOnlyRedacted flag.
	sharedOnly, err := deployments.ListVisibleInvestigations(t.Context(), 8, model.InvestigationScopeShared)
	if err != nil || len(sharedOnly) != 2 {
		t.Fatalf("shared scope list = %d, err=%v", len(sharedOnly), err)
	}
	var sawRedactedMarker bool
	for _, item := range sharedOnly {
		if item.ID == shared.ID {
			if item.Execution == nil || !item.Execution.OwnerOnlyRedacted || item.Execution.ExecutionID != "" || item.Execution.LockEvidence != nil || item.Execution.Summary != nil {
				t.Fatalf("foreign shared list item must carry marker-only ownerOnlyRedacted: %+v", item.Execution)
			}
			sawRedactedMarker = true
		} else if item.ID == rerun.ID && item.Execution != nil {
			t.Fatalf("owned rerun without execution should omit execution in list: %+v", item.Execution)
		}
	}
	if !sawRedactedMarker {
		t.Fatal("shared list did not include owner 7's shared run")
	}
	personalOnly, err := deployments.ListVisibleInvestigations(t.Context(), 8, model.InvestigationScopePersonal)
	if err != nil || len(personalOnly) != 1 || personalOnly[0].ID != rerun.ID {
		t.Fatalf("personal scope list for teammate = %+v, err=%v", personalOnly, err)
	}

	// Tampering with errorRate against the signed captureToken is refused.
	tampered := mustReview(t, deployments, 101, "orders-1")
	tampered.ErrorRate = &model.InvestigationErrorRate{
		State: "available", Source: "Prometheus", Metric: "tampered_metric",
		Points: []model.InvestigationErrorRatePoint{{At: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), Ratio: 0.9}},
	}
	if _, err := deployments.SaveInvestigation(t.Context(), 7, 101, saveRequest(tampered, "tampered error rate", "")); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("tampered errorRate must fail captureToken verification, got %v", err)
	}

	// Disabling PG lock evidence hides LockEvidence on reopen while retaining safe summary.
	executions.fakeExecutionReader.err = ErrQueryExecutionNotFound
	reopenedOwner, err := deployments.GetVisibleInvestigation(t.Context(), 7, shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reopenedOwner.Execution == nil || reopenedOwner.Execution.Summary == nil || reopenedOwner.Execution.LockEvidence != nil {
		t.Fatalf("reopening with lock evidence disabled must clear LockEvidence while keeping Summary: %+v", reopenedOwner.Execution)
	}
	reopenedLegacy, err := deployments.GetInvestigation(t.Context(), 7, shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reopenedLegacy.Execution == nil || reopenedLegacy.Execution.Summary == nil || reopenedLegacy.Execution.LockEvidence != nil {
		t.Fatalf("legacy reopen with lock evidence disabled must clear LockEvidence while keeping Summary: %+v", reopenedLegacy.Execution)
	}
}

func TestSharedInvestigationRunsReFilterOutOfScopeDependenciesAndExecutionTarget(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	teamAOwner := uint64(10)
	teamBOwner := uint64(20)
	stagingEnv := uint64(2)

	topoRepo := &fakeTopologyRepo{
		resources: map[uint64]model.Resource{
			101: {ID: 101, ResourceType: model.ResourceTypeService, Name: "orders-api", DisplayName: "Orders API", EnvironmentID: stagingEnv, OwnerID: teamAOwner},
			201: {ID: 201, ResourceType: model.ResourceTypeDatabaseInstance, Name: "orders-db", DisplayName: "Orders DB", EnvironmentID: stagingEnv, OwnerID: teamAOwner},
			202: {ID: 202, ResourceType: model.ResourceTypeDatabaseInstance, Name: "billing-secret-db", DisplayName: "Billing Secret DB", EnvironmentID: stagingEnv, OwnerID: teamBOwner},
		},
		relations: []model.ResourceRelation{
			{ID: 1, FromResourceID: 101, ToResourceID: 201, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
			{ID: 2, FromResourceID: 101, ToResourceID: 202, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
		},
	}
	depRepo := &fakeDeploymentRepo{
		receipt: model.DeploymentReceipt{
			EventID: "orders-rel-1", ServiceID: 101, EnvironmentID: stagingEnv,
			DeployedAt: now.Add(-time.Hour), SourceURL: "https://github.com/org/orders/commit/0123456789abcdef0123456789abcdef01234567",
		},
		owner: "Team A",
	}
	runs := &fakeRunRepo{}
	executions := &fakeSummaryExecutionReader{
		fakeExecutionReader: fakeExecutionReader{evidence: model.PGLockEvidence{TargetID: 202}},
		summary: model.InvestigationExecutionSummary{
			TargetID: 202, TargetName: "Billing Secret DB", Engine: "postgresql", Status: "succeeded", RowCount: 5, RecordedAt: now,
		},
		summaryOwner: 1,
	}
	svc := NewDeploymentService(depRepo, NewTopologyService(topoRepo), fixedClock{now: now}).
		WithCaptureKey([]byte("test-capture-key")).
		WithInvestigationRuns(runs).
		WithExecutionEvidence(executions)

	// Unrestricted admin saves a shared investigation referencing BOTH in-scope DB 201 and Team B DB 202 (plus execution on DB 202).
	adminReview, err := svc.InvestigateService(context.Background(), 101, "orders-rel-1")
	if err != nil || len(adminReview.Dependencies) != 2 {
		t.Fatalf("admin InvestigateService = (%d deps, %v), want 2 deps", len(adminReview.Dependencies), err)
	}
	saveReq := saveRequest(adminReview, "shared cross-team finding", "77")
	saveReq.Visibility = model.InvestigationVisibilityShared
	saved, err := svc.SaveInvestigation(context.Background(), 1, 101, saveReq)
	if err != nil {
		t.Fatalf("SaveInvestigation: %v", err)
	}

	// Scoped Team A reader (owner=10 only, cannot see Team B owner=20 DB 202).
	teamAScope := model.ScopedAccessScope([]model.AccessScopeRule{{OwnerID: &teamAOwner}})
	scopedCtx := model.WithAccessScope(context.Background(), teamAScope)

	// 1. GetVisibleInvestigation strips out-of-scope dependency 202 AND strips out-of-scope execution summary targetName/targetId.
	gotDetail, err := svc.GetVisibleInvestigation(scopedCtx, 2, saved.ID)
	if err != nil {
		t.Fatalf("scoped GetVisibleInvestigation: %v", err)
	}
	if len(gotDetail.Evidence.Dependencies) != 1 || gotDetail.Evidence.Dependencies[0].ResourceID != 201 {
		t.Fatalf("scoped GetVisibleInvestigation leaked out-of-scope dependency: %+v", gotDetail.Evidence.Dependencies)
	}
	if gotDetail.Execution == nil || !gotDetail.Execution.OwnerOnlyRedacted || gotDetail.Execution.Summary != nil {
		t.Fatalf("scoped GetVisibleInvestigation must strip out-of-scope execution summary while preserving OwnerOnlyRedacted: %+v", gotDetail.Execution)
	}

	// 2. ListVisibleInvestigations also strips out-of-scope dependency 202 from every listed run.
	gotList, err := svc.ListVisibleInvestigations(scopedCtx, 2, model.InvestigationScopeShared)
	if err != nil || len(gotList) != 1 {
		t.Fatalf("scoped ListVisibleInvestigations = (%d, %v), want 1", len(gotList), err)
	}
	if len(gotList[0].Evidence.Dependencies) != 1 || gotList[0].Evidence.Dependencies[0].ResourceID != 201 {
		t.Fatalf("scoped ListVisibleInvestigations leaked out-of-scope dependency: %+v", gotList[0].Evidence.Dependencies)
	}

	// 3. Unrestricted admin still sees all 2 dependencies and execution summary.
	adminDetail, err := svc.GetVisibleInvestigation(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), 1, saved.ID)
	if err != nil || len(adminDetail.Evidence.Dependencies) != 2 || adminDetail.Execution == nil || adminDetail.Execution.Summary == nil {
		t.Fatalf("unrestricted GetVisibleInvestigation = (%d deps, exec=%+v, err=%v)", len(adminDetail.Evidence.Dependencies), adminDetail.Execution, err)
	}

	// 4. Malformed zero-ID-only dependencies and summaries are stripped consistently when restricted.
	zeroRuns := []model.SavedInvestigationRun{{
		ID: 999,
		Evidence: model.ServiceInvestigation{
			Dependencies: []model.InvestigationDependency{{ResourceID: 0, Name: "ghost-zero-dep"}},
		},
		Execution: &model.InvestigationExecution{
			Summary: &model.InvestigationExecutionSummary{TargetID: 0, TargetName: "ghost-zero-target"},
		},
	}}
	if err := svc.filterInvestigationRunsEvidenceForScope(scopedCtx, zeroRuns); err != nil {
		t.Fatalf("filterInvestigationRunsEvidenceForScope zero-ID: %v", err)
	}
	if len(zeroRuns[0].Evidence.Dependencies) != 0 || zeroRuns[0].Execution.Summary != nil {
		t.Fatalf("zero-ID-only run was not stripped: deps=%+v exec=%+v", zeroRuns[0].Evidence.Dependencies, zeroRuns[0].Execution)
	}
}
