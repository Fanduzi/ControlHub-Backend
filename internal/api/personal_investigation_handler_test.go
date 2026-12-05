// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type personalInvBudgetStub struct {
	reserves []uint64
	settles  []struct {
		owner  uint64
		execID uint64
		rows   int
	}
	reserveErr error
	settleErr  error
	nextID     uint64
}

func (b *personalInvBudgetStub) Reserve(_ context.Context, owner uint64, limit int) (uint64, error) {
	b.reserves = append(b.reserves, owner)
	if limit != 1 {
		return 0, service.ErrValidationFailed
	}
	if b.reserveErr != nil {
		return 0, b.reserveErr
	}
	b.nextID++
	return b.nextID, nil
}

func (b *personalInvBudgetStub) Settle(_ context.Context, owner, _ uint64, execID uint64, rows int) error {
	b.settles = append(b.settles, struct {
		owner  uint64
		execID uint64
		rows   int
	}{owner: owner, execID: execID, rows: rows})
	return b.settleErr
}

type personalInvExecReader struct {
	ownerByExec map[uint64]uint64
	targetID    uint64
}

func (r *personalInvExecReader) ReadPGLockEvidence(_ context.Context, identity model.QueryExecutionIdentity, executionID uint64) (model.PGLockEvidence, error) {
	if r.ownerByExec[executionID] != identity.ID {
		return model.PGLockEvidence{}, service.ErrQueryExecutionNotFound
	}
	return model.PGLockEvidence{
		TargetID:   r.targetID,
		Status:     model.PGLockWaitObserved,
		RecordedAt: time.Date(2026, 12, 5, 11, 58, 0, 0, time.UTC),
		Wait:       &model.PGLockWait{ObservedAt: time.Date(2026, 12, 5, 11, 58, 1, 0, time.UTC), BlockingSessions: 1},
	}, nil
}

func (r *personalInvExecReader) ReadOwnedExecutionSummary(_ context.Context, owner, executionID uint64) (model.InvestigationExecutionSummary, error) {
	if r.ownerByExec[executionID] != owner {
		return model.InvestigationExecutionSummary{}, service.ErrQueryExecutionNotFound
	}
	return model.InvestigationExecutionSummary{
		TargetID:   r.targetID,
		TargetName: "order-mysql-prod",
		Engine:     "postgresql",
		Status:     "success",
		RowCount:   5,
		RecordedAt: time.Date(2026, 12, 5, 11, 58, 0, 0, time.UTC),
	}, nil
}

type multiScopeMachineService struct {
	personalOwnerID uint64
	scopes          map[model.MachineScope]bool
}

func (m *multiScopeMachineService) Authenticate(_ context.Context, _ string, required model.MachineScope) (model.MachinePrincipalIdentity, error) {
	if !m.scopes[required] {
		return model.MachinePrincipalIdentity{}, service.ErrMachineScopeDenied
	}
	granted := make([]model.MachineScope, 0, len(m.scopes))
	for s := range m.scopes {
		granted = append(granted, s)
	}
	return model.MachinePrincipalIdentity{
		ID:              91,
		Name:            "personal-mcp",
		CredentialID:    92,
		PersonalOwnerID: m.personalOwnerID,
		Scopes:          granted,
	}, nil
}

func newPersonalInvestigationTestEnv(t *testing.T, machine machineCredentialAPI) (*http.ServeMux, http.Handler, *service.DeploymentService, *personalInvBudgetStub, *memoryInvestigationRunRepo, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	srv := NewTestServer()
	srv.deps.AuthService = newMiddlewareAuthService("test-secret")
	srv.deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: fixedClock(now)}
	srv.deps.MachineCredentialService = machine

	receipt := model.DeploymentReceipt{
		EventID:       "deploy-m13-1",
		ServiceID:     5,
		EnvironmentID: 1,
		DeployedAt:    now.Add(-5 * time.Minute),
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("b", 40),
	}
	runs := &memoryInvestigationRunRepo{}
	budget := &personalInvBudgetStub{}
	// Resource 5 (service) depends_on Resource 3 (database_instance) in NewTestServer().
	execReader := &personalInvExecReader{
		ownerByExec: map[uint64]uint64{42: 7, 99: 43},
		targetID:    3,
	}
	deployments := service.NewDeploymentService(&boundaryDeploymentRepo{receipt: receipt}, srv.deps.TopologyService, boundaryFixedClock{now: now}).
		WithInvestigationRuns(runs).
		WithCaptureKey([]byte("m13-capture-key")).
		WithExecutionEvidence(execReader).
		WithPersonalQueryBudget(budget)
	srv.deps.DeploymentService = deployments
	return nil, NewRouter(srv.deps), deployments, budget, runs, now
}

func TestPersonalTokenInvestigationReadsAndRedaction(t *testing.T) {
	readTokenSvc := &multiScopeMachineService{
		personalOwnerID: 7,
		scopes:          map[model.MachineScope]bool{model.MachineScopeInvestigationsRead: true},
	}
	_, router, deployments, budget, _, now := newPersonalInvestigationTestEnv(t, readTokenSvc)

	// Seed Alice (7) personal run + shared run with executionId=42, and Bob (43) personal + shared runs.
	reviewed, err := deployments.InvestigateService(context.Background(), 5, "deploy-m13-1")
	if err != nil {
		t.Fatalf("seed InvestigateService: %v", err)
	}
	alicePersonal, err := deployments.SaveInvestigation(context.Background(), 7, 5, model.SaveInvestigationRequest{
		Deployment: "deploy-m13-1", Conclusion: "alice private", Visibility: model.InvestigationVisibilityPersonal,
		ExecutionID: "42", Evidence: &reviewed, CaptureToken: reviewed.CaptureToken,
	})
	if err != nil {
		t.Fatalf("seed alice personal: %v", err)
	}
	bobPersonal, err := deployments.SaveInvestigation(context.Background(), 43, 5, model.SaveInvestigationRequest{
		Deployment: "deploy-m13-1", Conclusion: "bob private", Visibility: model.InvestigationVisibilityPersonal,
		Evidence: &reviewed, CaptureToken: reviewed.CaptureToken,
	})
	if err != nil {
		t.Fatalf("seed bob personal: %v", err)
	}
	bobShared, err := deployments.SaveInvestigation(context.Background(), 43, 5, model.SaveInvestigationRequest{
		Deployment: "deploy-m13-1", Conclusion: "bob shared finding", Visibility: model.InvestigationVisibilityShared,
		ExecutionID: "99", Evidence: &reviewed, CaptureToken: reviewed.CaptureToken,
	})
	if err != nil {
		t.Fatalf("seed bob shared: %v", err)
	}

	doPersonal := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		router.ServeHTTP(rec, req)
		return rec
	}

	// All 6 investigation read routes succeed for personal token with investigations:read.
	if rec := doPersonal(http.MethodGet, "/resources/5/service-investigation?deployment=deploy-m13-1"); rec.Code != http.StatusOK {
		t.Fatalf("service-investigation = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doPersonal(http.MethodGet, "/resources/1/deployment-investigation"); rec.Code != http.StatusOK {
		t.Fatalf("deployment-investigation = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doPersonal(http.MethodGet, "/me/investigations"); rec.Code != http.StatusOK {
		t.Fatalf("/me/investigations = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doPersonal(http.MethodGet, "/me/investigations/"+strconv.FormatUint(alicePersonal.ID, 10)); rec.Code != http.StatusOK {
		t.Fatalf("/me/investigations/{own} = %d %s", rec.Code, rec.Body.String())
	} else {
		var run model.SavedInvestigationRun
		if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil || run.Execution == nil || run.Execution.ExecutionID != "42" || run.Execution.LockEvidence == nil {
			t.Fatalf("owner personal token must retain own execution details: %+v err=%v", run.Execution, err)
		}
	}
	// Owner-only 404 isolation preserved on /me/investigations/{foreign} and /investigations/{foreignPersonal}.
	if rec := doPersonal(http.MethodGet, "/me/investigations/"+strconv.FormatUint(bobPersonal.ID, 10)); rec.Code != http.StatusNotFound {
		t.Fatalf("/me/investigations/{foreign} = %d, want 404", rec.Code)
	}
	if rec := doPersonal(http.MethodGet, "/investigations/"+strconv.FormatUint(bobPersonal.ID, 10)); rec.Code != http.StatusNotFound {
		t.Fatalf("/investigations/{foreignPersonal} = %d, want 404", rec.Code)
	}
	// Shared teammate run preserves ownerOnlyRedacted (no executionId, no lockEvidence, safe summary retained).
	if rec := doPersonal(http.MethodGet, "/investigations"); rec.Code != http.StatusOK {
		t.Fatalf("/investigations = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doPersonal(http.MethodGet, "/investigations/"+strconv.FormatUint(bobShared.ID, 10)); rec.Code != http.StatusOK {
		t.Fatalf("/investigations/{bobShared} = %d %s", rec.Code, rec.Body.String())
	} else {
		var run model.SavedInvestigationRun
		if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
			t.Fatalf("decode teammate shared run: %v", err)
		}
		if run.OwnedByCaller || run.Execution == nil || !run.Execution.OwnerOnlyRedacted || run.Execution.ExecutionID != "" || run.Execution.LockEvidence != nil || run.Execution.Summary == nil {
			t.Fatalf("teammate shared run violated ownerOnlyRedacted boundary: %+v", run)
		}
	}

	// Verify every personal-token call reserved 1 call and settled 0 rows against owner 7.
	if len(budget.reserves) != 8 || len(budget.settles) != 8 {
		t.Fatalf("expected 8 personal budget reserve/settle pairs, got reserves=%d settles=%d", len(budget.reserves), len(budget.settles))
	}
	for i, s := range budget.settles {
		if s.owner != 7 || s.execID != 0 || s.rows != 0 {
			t.Fatalf("settle[%d] = %+v, want owner=7 execID=0 rows=0", i, s)
		}
	}

	// Human session calls do NOT consume personal budget.
	humanToken := mintToken(t, "test-secret", 7, "editor", now)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/investigations", nil)
	req.Header.Set("Authorization", "Bearer "+humanToken)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("human /investigations = %d %s", rec.Code, rec.Body.String())
	}
	if len(budget.reserves) != 8 {
		t.Fatalf("human call should not touch personal budget, got %d reserves", len(budget.reserves))
	}

	// Personal budget exhaustion returns 429 query_rate_limited with Retry-After: 1.
	budget.reserveErr = service.ErrQueryRateLimited
	rateRec := doPersonal(http.MethodGet, "/investigations")
	if rateRec.Code != http.StatusTooManyRequests || rateRec.Header().Get("Retry-After") != "1" || !strings.Contains(rateRec.Body.String(), `"error":"query_rate_limited"`) {
		t.Fatalf("rate limited response = %d Retry-After=%q body=%s", rateRec.Code, rateRec.Header().Get("Retry-After"), rateRec.Body.String())
	}
}

func TestPersonalTokenInvestigationDraftAndRerunBoundaries(t *testing.T) {
	draftTokenSvc := &multiScopeMachineService{
		personalOwnerID: 7,
		scopes: map[model.MachineScope]bool{
			model.MachineScopeInvestigationsRead:  true,
			model.MachineScopeInvestigationsDraft: true,
		},
	}
	_, router, deployments, budget, runs, now := newPersonalInvestigationTestEnv(t, draftTokenSvc)

	reviewed, err := deployments.InvestigateService(context.Background(), 5, "deploy-m13-1")
	if err != nil {
		t.Fatalf("InvestigateService: %v", err)
	}
	postPersonal := func(path string, payload any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}

	// Hard reject visibility="shared" with 403 machine_scope_denied before budget or DB writes.
	sharedRec := postPersonal("/resources/5/investigations", model.SaveInvestigationRequest{
		Deployment:   "deploy-m13-1",
		Conclusion:   "attempt to publish shared from personal token",
		Visibility:   model.InvestigationVisibilityShared,
		Evidence:     &reviewed,
		CaptureToken: reviewed.CaptureToken,
	})
	if sharedRec.Code != http.StatusForbidden || !strings.Contains(sharedRec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("personal token visibility=shared = %d %s, want 403 machine_scope_denied", sharedRec.Code, sharedRec.Body.String())
	}
	if len(runs.runs) != 0 || len(budget.reserves) != 0 {
		t.Fatalf("rejected shared draft touched storage/budget: runs=%d reserves=%d", len(runs.runs), len(budget.reserves))
	}

	// Foreign executionId is rejected (400 validation_failed), cannot cite Bob's execution 99.
	foreignExecRec := postPersonal("/resources/5/investigations", model.SaveInvestigationRequest{
		Deployment:   "deploy-m13-1",
		Conclusion:   "citing foreign execution",
		ExecutionID:  "99",
		Evidence:     &reviewed,
		CaptureToken: reviewed.CaptureToken,
	})
	if foreignExecRec.Code != http.StatusBadRequest {
		t.Fatalf("foreign executionId = %d %s, want 400", foreignExecRec.Code, foreignExecRec.Body.String())
	}

	// Valid personal draft with owner-owned executionId (42) and omitted visibility forces visibility="personal".
	okRec := postPersonal("/resources/5/investigations", model.SaveInvestigationRequest{
		Deployment:   "deploy-m13-1",
		Conclusion:   "personal draft from MCP",
		ExecutionID:  "42",
		Evidence:     &reviewed,
		CaptureToken: reviewed.CaptureToken,
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("personal draft save = %d %s, want 200", okRec.Code, okRec.Body.String())
	}
	var saved model.SavedInvestigationRun
	if err := json.Unmarshal(okRec.Body.Bytes(), &saved); err != nil {
		t.Fatalf("decode saved draft: %v", err)
	}
	if saved.Visibility != model.InvestigationVisibilityPersonal || !saved.OwnedByCaller || saved.Execution == nil || saved.Execution.ExecutionID != "42" {
		t.Fatalf("saved personal draft mismatch: %+v", saved)
	}

	// Both /rerun routes stay strictly Operator Session only (reject personal token with 403 machine_scope_denied).
	for _, path := range []string{
		"/me/investigations/" + strconv.FormatUint(saved.ID, 10) + "/rerun",
		"/investigations/" + strconv.FormatUint(saved.ID, 10) + "/rerun",
	} {
		rerunRec := postPersonal(path, model.RerunInvestigationRequest{Conclusion: "rerun via token"})
		if rerunRec.Code != http.StatusForbidden || !strings.Contains(rerunRec.Body.String(), `"error":"machine_scope_denied"`) {
			t.Fatalf("personal token on %s = %d %s, want 403 machine_scope_denied", path, rerunRec.Code, rerunRec.Body.String())
		}
	}

	// Human operator session CAN rerun.
	humanToken := mintToken(t, "test-secret", 7, "editor", now)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/investigations/"+strconv.FormatUint(saved.ID, 10)+"/rerun", strings.NewReader(`{"conclusion":"human rerun"}`))
	req.Header.Set("Authorization", "Bearer "+humanToken)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("human rerun = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func TestInvestigationRoutesRejectServicePrincipalsWrongScopeAndUnwiredMachineAuth(t *testing.T) {
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/resources/5/service-investigation", ""},
		{http.MethodGet, "/resources/1/deployment-investigation", ""},
		{http.MethodGet, "/me/investigations", ""},
		{http.MethodGet, "/me/investigations/1", ""},
		{http.MethodGet, "/investigations", ""},
		{http.MethodGet, "/investigations/1", ""},
		{http.MethodPost, "/resources/5/investigations", `{}`},
		{http.MethodPost, "/me/investigations/1/rerun", `{}`},
		{http.MethodPost, "/investigations/1/rerun", `{}`},
	}

	cases := []struct {
		name    string
		machine machineCredentialAPI
	}{
		{
			name: "service principal with all investigation scopes",
			machine: &multiScopeMachineService{
				personalOwnerID: 0,
				scopes: map[model.MachineScope]bool{
					model.MachineScopeInvestigationsRead:  true,
					model.MachineScopeInvestigationsDraft: true,
				},
			},
		},
		{
			name: "personal token with only governed-select",
			machine: &multiScopeMachineService{
				personalOwnerID: 7,
				scopes:          map[model.MachineScope]bool{model.MachineScopeGovernedSelect: true},
			},
		},
		{
			name:    "unwired MachineCredentialService fails closed",
			machine: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, router, _, _, _, _ := newPersonalInvestigationTestEnv(t, tc.machine)
			for _, route := range routes {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
				req.Header.Set("Authorization", "Bearer chmp_test.secret")
				if route.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
					t.Fatalf("%s %s = %d %s, want 403 machine_scope_denied", route.method, route.path, rec.Code, rec.Body.String())
				}
			}
		})
	}
}
