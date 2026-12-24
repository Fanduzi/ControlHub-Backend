package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type spyHealthLifecycleDBDiagAPI struct {
	stubDBDiagnosticsBoundaryAPI

	fleetResp model.DBFleetHealthSummaryResponse
	fleetErr  error
	gotEnvID  *uint64
	gotGrade  string

	profileResp model.DBHealthProfileResponse
	profileErr  error
	gotRefresh  bool
	gotActorNil bool

	lifecycleResp model.DBTableLifecycleResponse
	lifecycleErr  error
	gotLCQuery    model.DBTableLifecycleQuery

	policyErr    error
	gotScopeKey  string
	gotPolicyReq model.DBHealthScoringPolicyUpsertRequest
}

func (s *spyHealthLifecycleDBDiagAPI) GetFleetHealthSummary(_ context.Context, actor *service.AuthenticatedUser, envID *uint64, grade string) (model.DBFleetHealthSummaryResponse, error) {
	s.gotActorNil = actor == nil
	s.gotEnvID = envID
	s.gotGrade = grade
	return s.fleetResp, s.fleetErr
}

func (s *spyHealthLifecycleDBDiagAPI) GetHealthProfile(_ context.Context, actor *service.AuthenticatedUser, _ uint64, refresh bool) (model.DBHealthProfileResponse, error) {
	s.gotActorNil = actor == nil
	s.gotRefresh = refresh
	return s.profileResp, s.profileErr
}

func (s *spyHealthLifecycleDBDiagAPI) GetTableLifecycle(_ context.Context, actor *service.AuthenticatedUser, _ uint64, query model.DBTableLifecycleQuery) (model.DBTableLifecycleResponse, error) {
	s.gotActorNil = actor == nil
	s.gotLCQuery = query
	return s.lifecycleResp, s.lifecycleErr
}

func (s *spyHealthLifecycleDBDiagAPI) UpsertHealthScoringPolicy(_ context.Context, actor service.AuthenticatedUser, scopeKey string, req model.DBHealthScoringPolicyUpsertRequest) (model.DBHealthScoringPolicy, error) {
	s.gotScopeKey = scopeKey
	s.gotPolicyReq = req
	if s.policyErr != nil {
		return model.DBHealthScoringPolicy{}, s.policyErr
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	uid := actor.ID
	return model.DBHealthScoringPolicy{
		ID: 10, ScopeKey: scopeKey, Weights: req.Weights, Thresholds: req.Thresholds,
		UpdatedByUserID: &uid, Version: 2, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *spyHealthLifecycleDBDiagAPI) DeleteHealthScoringPolicy(_ context.Context, _ service.AuthenticatedUser, scopeKey string) error {
	s.gotScopeKey = scopeKey
	return s.policyErr
}

func TestDBHealthProfileAndLifecycleHandlers(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	deps.MachineCredentialService = &scopeMatrixMachineService{granted: model.MachineScopeOpsRead, personalOwnerID: 7}
	deps.PersonalQueryBudget = &stubPersonalSREBudget{}

	spy := &spyHealthLifecycleDBDiagAPI{}
	deps.DBDiagnosticsService = spy
	router := NewRouter(deps)

	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)

	t.Run("GET /databases/health-summary parses filters and supports personal ops:read token", func(t *testing.T) {
		spy.fleetResp = model.DBFleetHealthSummaryResponse{
			GeneratedAt: now,
			Counts:      model.DBFleetHealthCounts{Total: 2, GradeA: 1, GradeD: 1},
		}
		req := httptest.NewRequest(http.MethodGet, "/databases/health-summary?environmentId=3&grade=D", nil)
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
		}
		if !spy.gotActorNil || spy.gotEnvID == nil || *spy.gotEnvID != 3 || spy.gotGrade != "D" {
			t.Fatalf("unexpected parsed args: actorNil=%v env=%v grade=%q", spy.gotActorNil, spy.gotEnvID, spy.gotGrade)
		}

		// Invalid grade & unknown param rejected with 400.
		for _, bad := range []string{"/databases/health-summary?grade=Z", "/databases/health-summary?environmentId=0", "/databases/health-summary?bogus=1"} {
			badReq := httptest.NewRequest(http.MethodGet, bad, nil)
			badReq.Header.Set("Authorization", "Bearer "+editorToken)
			badRec := httptest.NewRecorder()
			router.ServeHTTP(badRec, badReq)
			if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("%s => %d %s, want 400 validation_failed", bad, badRec.Code, badRec.Body.String())
			}
		}
	})

	t.Run("GET /databases/{id}/health-profile parses refresh and maps errors", func(t *testing.T) {
		score := 78
		spy.profileResp = model.DBHealthProfileResponse{
			ResourceID: 102, ResourceName: "Shop Demo MySQL", Engine: "mysql", TargetGeneration: 1,
			CapturedAt: &now, CapabilityStatus: model.DBHealthCapAvailable, OverallScore: &score, Grade: model.DBHealthGradeC,
			PolicyScopeKey: model.DBHealthPolicyScopeDefault, PolicyVersion: 1,
		}
		req := httptest.NewRequest(http.MethodGet, "/databases/102/health-profile?refresh=true", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !spy.gotRefresh || spy.gotActorNil {
			t.Fatalf("status=%d refresh=%v actorNil=%v body=%s", rec.Code, spy.gotRefresh, spy.gotActorNil, rec.Body.String())
		}

		spy.profileErr = service.ErrMFAEnrollmentRequired
		recMFA := httptest.NewRecorder()
		router.ServeHTTP(recMFA, req)
		if recMFA.Code != http.StatusForbidden || !strings.Contains(recMFA.Body.String(), `"error":"mfa_enrollment_required"`) {
			t.Fatalf("MFA error => %d %s", recMFA.Code, recMFA.Body.String())
		}
		spy.profileErr = nil
	})

	t.Run("GET /databases/{id}/tables/lifecycle validates required table, days, eventType", func(t *testing.T) {
		spy.lifecycleResp = model.DBTableLifecycleResponse{
			ResourceID: 102, ResourceName: "Shop Demo MySQL", Engine: "mysql", TargetGeneration: 1,
			DatabaseName: "shop_demo", TableName: "orders", Days: 14, CapabilityStatus: model.DBHealthCapAvailable,
		}
		req := httptest.NewRequest(http.MethodGet, "/databases/102/tables/lifecycle?database=shop_demo&table=orders&days=14&eventType=schema_change,sql_change&refresh=false", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if spy.gotLCQuery.Database != "shop_demo" || spy.gotLCQuery.Table != "orders" || spy.gotLCQuery.Days != 14 || len(spy.gotLCQuery.EventTypes) != 2 {
			t.Fatalf("unexpected lifecycle query: %+v", spy.gotLCQuery)
		}

		for _, bad := range []string{
			"/databases/102/tables/lifecycle",
			"/databases/102/tables/lifecycle?table=orders&days=0",
			"/databases/102/tables/lifecycle?table=orders&days=91",
			"/databases/102/tables/lifecycle?table=orders&eventType=bogus",
			"/databases/102/tables/lifecycle?table=orders&extra=1",
		} {
			badReq := httptest.NewRequest(http.MethodGet, bad, nil)
			badReq.Header.Set("Authorization", "Bearer "+editorToken)
			badRec := httptest.NewRecorder()
			router.ServeHTTP(badRec, badReq)
			if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("%s => %d %s, want 400 validation_failed", bad, badRec.Code, badRec.Body.String())
			}
		}
	})

	t.Run("Admin scoring policies CRUD enforces global admin, strict JSON, and 404/409 mapping", func(t *testing.T) {
		body := `{"weights":{"schemaDesign":25,"indexHygiene":25,"storageBloat":20,"capacityRunway":15,"runtimeStability":15},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":10,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14},"expectedVersion":1}`
		// Non-admin editor rejected 403.
		edReq := httptest.NewRequest(http.MethodPut, "/admin/db-health-scoring-policies/engine:mysql", strings.NewReader(body))
		edReq.Header.Set("Authorization", "Bearer "+editorToken)
		edReq.Header.Set("Content-Type", "application/json")
		edRec := httptest.NewRecorder()
		router.ServeHTTP(edRec, edReq)
		if edRec.Code != http.StatusForbidden {
			t.Fatalf("editor PUT policy => %d, want 403", edRec.Code)
		}

		// Admin PUT succeeds 200.
		adReq := httptest.NewRequest(http.MethodPut, "/admin/db-health-scoring-policies/engine:mysql", strings.NewReader(body))
		adReq.Header.Set("Authorization", "Bearer "+adminToken)
		adReq.Header.Set("Content-Type", "application/json")
		adRec := httptest.NewRecorder()
		router.ServeHTTP(adRec, adReq)
		if adRec.Code != http.StatusOK || spy.gotScopeKey != "engine:mysql" {
			t.Fatalf("admin PUT policy => %d %s", adRec.Code, adRec.Body.String())
		}
		var out model.DBHealthScoringPolicy
		if err := json.Unmarshal(adRec.Body.Bytes(), &out); err != nil || out.Version != 2 {
			t.Fatalf("unexpected policy body: %s (err=%v)", adRec.Body.String(), err)
		}

		// Invalid scopeKey rejected 400.
		badScope := httptest.NewRequest(http.MethodPut, "/admin/db-health-scoring-policies/engine:oracle", strings.NewReader(body))
		badScope.Header.Set("Authorization", "Bearer "+adminToken)
		badScope.Header.Set("Content-Type", "application/json")
		badScopeRec := httptest.NewRecorder()
		router.ServeHTTP(badScopeRec, badScope)
		if badScopeRec.Code != http.StatusBadRequest {
			t.Fatalf("invalid scopeKey => %d, want 400", badScopeRec.Code)
		}

		// Admin DELETE succeeds 204; not found maps to 404.
		delReq := httptest.NewRequest(http.MethodDelete, "/admin/db-health-scoring-policies/engine:mysql", nil)
		delReq.Header.Set("Authorization", "Bearer "+adminToken)
		delRec := httptest.NewRecorder()
		router.ServeHTTP(delRec, delReq)
		if delRec.Code != http.StatusNoContent {
			t.Fatalf("admin DELETE policy => %d, want 204", delRec.Code)
		}

		spy.policyErr = service.ErrDBHealthPolicyNotFound
		delRec404 := httptest.NewRecorder()
		router.ServeHTTP(delRec404, delReq)
		if delRec404.Code != http.StatusNotFound {
			t.Fatalf("DELETE missing policy => %d, want 404", delRec404.Code)
		}
		spy.policyErr = nil
	})

	t.Run("PUT scoring policy enforces strict required field presence while allowing explicit zero weights and unusedIndexMinMib", func(t *testing.T) {
		// P1 #16: Omitting required weight or threshold fields MUST fail 400 validation_failed.
		invalidBodies := []struct {
			name string
			body string
		}{
			{
				"omitted 4 weights with schemaDesign=100",
				`{"weights":{"schemaDesign":100},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":10,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14}}`,
			},
			{
				"omitted unusedIndexMinMib",
				`{"weights":{"schemaDesign":20,"indexHygiene":20,"storageBloat":20,"capacityRunway":20,"runtimeStability":20},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14}}`,
			},
			{
				"explicit null unusedIndexMinMib",
				`{"weights":{"schemaDesign":20,"indexHygiene":20,"storageBloat":20,"capacityRunway":20,"runtimeStability":20},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":null,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14}}`,
			},
			{
				"explicit null expectedVersion",
				`{"weights":{"schemaDesign":20,"indexHygiene":20,"storageBloat":20,"capacityRunway":20,"runtimeStability":20},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":10,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14},"expectedVersion":null}`,
			},
			{
				"missing thresholds object",
				`{"weights":{"schemaDesign":20,"indexHygiene":20,"storageBloat":20,"capacityRunway":20,"runtimeStability":20}}`,
			},
		}
		for _, tc := range invalidBodies {
			req := httptest.NewRequest(http.MethodPut, "/admin/db-health-scoring-policies/default", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+adminToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("%s => %d %s, want 400 validation_failed", tc.name, rec.Code, rec.Body.String())
			}
		}

		// Explicit 0 weights summing to 100 and explicit unusedIndexMinMib: 0 MUST succeed!
		validExplicitZeros := `{"weights":{"schemaDesign":100,"indexHygiene":0,"storageBloat":0,"capacityRunway":0,"runtimeStability":0},"thresholds":{"largeTableGib":50,"bloatPctWarn":20,"bloatPctCrit":40,"autoIncPctWarn":70,"autoIncPctCrit":85,"unusedIndexMinMib":0,"capacityTargetGib":100,"runwayDaysWarn":60,"runwayDaysCrit":14}}`
		req := httptest.NewRequest(http.MethodPut, "/admin/db-health-scoring-policies/default", strings.NewReader(validExplicitZeros))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("explicit zero weights + unusedIndexMinMib=0 => %d %s, want 200", rec.Code, rec.Body.String())
		}
		if spy.gotPolicyReq.Weights.SchemaDesign != 100 || spy.gotPolicyReq.Weights.IndexHygiene != 0 || spy.gotPolicyReq.Thresholds.UnusedIndexMinMiB != 0 {
			t.Fatalf("unexpected decoded explicit-zero policy req: %+v", spy.gotPolicyReq)
		}
	})
}
