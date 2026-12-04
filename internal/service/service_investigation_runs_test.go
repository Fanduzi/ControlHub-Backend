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
	runs   []model.SavedInvestigationRun
	owners map[uint64]uint64
	nextID uint64
	getErr error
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
			return run, nil
		}
	}
	return model.SavedInvestigationRun{}, sql.ErrNoRows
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
	second, err := deployments.RerunInvestigation(t.Context(), 7, first.ID, "")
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
	if _, err := deployments.RerunInvestigation(t.Context(), 8, first.ID, ""); !errors.Is(err, ErrInvestigationRunNotFound) {
		t.Fatalf("a foreign run must resolve as not found, got %v", err)
	}
	if len(runs.runs) != 2 {
		t.Fatal("a refused rerun must not write a run")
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
