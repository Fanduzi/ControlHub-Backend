package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type wave3MultiScopeMachineService struct {
	scopes          []model.MachineScope
	personalOwnerID uint64
	ownerRole       string
	mfaEnrolled     bool
	requireProdMFA  bool
}

func (s *wave3MultiScopeMachineService) ListOwn(context.Context, service.AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	return nil, nil
}
func (s *wave3MultiScopeMachineService) CreateOwn(context.Context, service.AuthenticatedUser, model.PersonalMachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}
func (s *wave3MultiScopeMachineService) RevokeOwn(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (s *wave3MultiScopeMachineService) List(context.Context, service.AuthenticatedUser) ([]model.MachinePrincipalListItem, error) {
	return nil, nil
}
func (s *wave3MultiScopeMachineService) Create(context.Context, service.AuthenticatedUser, model.MachinePrincipalCreateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}
func (s *wave3MultiScopeMachineService) Rotate(context.Context, service.AuthenticatedUser, uint64, model.MachineCredentialRotateRequest) (model.MachineCredentialIssue, error) {
	return model.MachineCredentialIssue{}, nil
}
func (s *wave3MultiScopeMachineService) Revoke(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}
func (s *wave3MultiScopeMachineService) Authenticate(_ context.Context, _ string, required model.MachineScope) (model.MachinePrincipalIdentity, error) {
	has := false
	for _, sc := range s.scopes {
		if sc == required {
			has = true
			break
		}
	}
	if !has {
		return model.MachinePrincipalIdentity{}, service.ErrMachineScopeDenied
	}
	role := s.ownerRole
	if role == "" {
		role = "editor"
	}
	return model.MachinePrincipalIdentity{
		ID:                         301,
		Name:                       "wave3-personal-agent",
		CredentialID:               302,
		PersonalOwnerID:            s.personalOwnerID,
		OwnerRole:                  role,
		Scopes:                     append([]model.MachineScope(nil), s.scopes...),
		AccessScope:                model.UnrestrictedAccessScope(),
		OwnerMFAEnrolled:           s.mfaEnrolled,
		PolicyRequireMFAProdAccess: s.requireProdMFA,
	}, nil
}

func newWave3ScopeTestRouter(machineSvc *wave3MultiScopeMachineService, budget service.PersonalQueryBudget) http.Handler {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.MachinePrincipalService = machineSvc
	deps.MachineCredentialService = machineSvc
	deps.PersonalQueryBudget = budget
	deps.MCPGovernanceService = &stubMCPGovernanceBoundaryAPI{}
	deps.SQLPrecheckService = &stubSQLPrecheckBoundaryAPI{}
	deps.SchemaDiffService = &stubSchemaDiffBoundaryAPI{}
	deps.QueryAccessRequestService = service.NewQueryAccessRequestService(newAPITestAccessStore(), nil, nil)
	deps.ChangeRequestService = &stubChangeRequestBoundaryAPI{}
	deps.SQLExecService = &stubSQLExecBoundaryAPI{}
	deps.SQLRolloutService = &stubSQLRolloutBoundaryAPI{}
	return NewRouter(deps)
}

func TestV110Wave3MachineRouteScopeMatrix(t *testing.T) {
	sqlDraftBody := `{"targetResourceId":22,"databaseName":"appdb","engine":"mysql","title":"Agent Draft","changeType":"database_ddl","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`
	sqlLintBody := `{"engine":"mysql","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`
	precheckBody := `{"engine":"mysql","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`
	schemaDiffBody := `{"sourceTargetId":10,"sourceDatabase":"orders_stg","targetTargetId":20,"targetDatabase":"orders_dev"}`
	jitReqBody := `{"kind":"target_access","targetResourceId":22,"reason":"need temporary query access","requestedDurationMinutes":60}`

	// 1. Personal token with sql_change:draft allowed routes.
	draftRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          []model.MachineScope{model.MachineScopeSQLChangeDraft},
		personalOwnerID: 7,
	}, &stubPersonalSREBudget{})

	for _, tc := range []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{"capabilities", http.MethodGet, "/mcp/capabilities", "", http.StatusOK},
		{"sql-lint", http.MethodPost, "/changes/sql-lint", sqlLintBody, http.StatusOK},
		{"sql-draft", http.MethodPost, "/changes/sql-draft", sqlDraftBody, http.StatusCreated},
		{"sql-precheck", http.MethodPost, "/changes/1/sql-prechecks", precheckBody, http.StatusCreated},
		{"schema-diff", http.MethodPost, "/query/schema-diff", schemaDiffBody, http.StatusOK},
	} {
		t.Run("sql_change_draft_allows/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			draftRouter.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}

	// 2. Compound scope (governed-select + ops:read) allows schema-diff & disclosure-explain, denies sql-draft/lint/prechecks.
	compoundRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          []model.MachineScope{model.MachineScopeGovernedSelect, model.MachineScopeOpsRead},
		personalOwnerID: 7,
	}, &stubPersonalSREBudget{})
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/mcp/capabilities", "", http.StatusOK},
		{http.MethodPost, "/query/schema-diff", schemaDiffBody, http.StatusOK},
		{http.MethodGet, "/query/disclosure-explain?targetResourceId=22&databaseName=orders&tableName=users", "", http.StatusOK},
		{http.MethodPost, "/changes/sql-draft", sqlDraftBody, http.StatusForbidden},
		{http.MethodPost, "/changes/sql-lint", sqlLintBody, http.StatusForbidden},
		{http.MethodPost, "/changes/1/sql-prechecks", precheckBody, http.StatusForbidden},
	} {
		t.Run("compound_scope/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			compoundRouter.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
			}
		})
	}

	// 3. Personal token with query_access:request allows JIT list/create + disclosure-explain + capabilities;
	// strictly denies cancel/approve/reject/revoke and SQL draft routes.
	jitRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          []model.MachineScope{model.MachineScopeQueryAccessRequest},
		personalOwnerID: 7,
	}, &stubPersonalSREBudget{})
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/mcp/capabilities", "", http.StatusOK},
		{http.MethodGet, "/query/disclosure-explain?targetResourceId=22&databaseName=orders&tableName=users", "", http.StatusOK},
		{http.MethodGet, "/query-access-requests", "", http.StatusOK},
		{http.MethodPost, "/query-access-requests", jitReqBody, http.StatusCreated},
		{http.MethodPost, "/query-access-requests/1/cancel", `{}`, http.StatusForbidden},
		{http.MethodPost, "/query-access-requests/1/approve", `{}`, http.StatusForbidden},
		{http.MethodPost, "/query-access-requests/1/reject", `{"decisionNote":"no"}`, http.StatusForbidden},
		{http.MethodPost, "/query-access-requests/1/revoke", `{}`, http.StatusForbidden},
		{http.MethodPost, "/changes/sql-draft", sqlDraftBody, http.StatusForbidden},
	} {
		t.Run("query_access_request_scope/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			jitRouter.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
			}
		})
	}

	// 4. Permanently human-only actions stay 403 machine_scope_denied even with ALL 9 personal scopes.
	allPersonalRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          allPersonalMCPScopes,
		personalOwnerID: 7,
	}, &stubPersonalSREBudget{})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/query/schema-diff/create-change", `{}`},
		{http.MethodPost, "/changes/1/approve", `{}`},
		{http.MethodPost, "/changes/1/execution", `{}`},
		{http.MethodPost, "/changes/1/execution/rollback", `{}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/approve", `{}`},
		{http.MethodPost, "/sql-rollouts/1/stages/1/execute", `{}`},
		{http.MethodPost, "/query-access-requests/1/approve", `{}`},
		{http.MethodPost, "/query-access-requests/1/cancel", `{}`},
		{http.MethodGet, "/changes/1/sql-prechecks", ""},
	} {
		t.Run("hard_denied_human_only/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			allPersonalRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
				t.Fatalf("%s %s = %d %s, want 403 machine_scope_denied", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	// 5. Service principals (PersonalOwnerID == 0) are denied on ALL Wave 3 personal-admitted routes.
	serviceRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          allPersonalMCPScopes,
		personalOwnerID: 0,
	}, &stubPersonalSREBudget{})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/mcp/capabilities", ""},
		{http.MethodPost, "/changes/sql-lint", sqlLintBody},
		{http.MethodPost, "/changes/sql-draft", sqlDraftBody},
		{http.MethodPost, "/changes/1/sql-prechecks", precheckBody},
		{http.MethodPost, "/query/schema-diff", schemaDiffBody},
		{http.MethodGet, "/query/disclosure-explain?targetResourceId=22&databaseName=orders&tableName=users", ""},
		{http.MethodGet, "/query-access-requests", ""},
		{http.MethodPost, "/query-access-requests", jitReqBody},
	} {
		t.Run("service_principal_denied/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_service.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			serviceRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
				t.Fatalf("%s %s = %d %s, want 403 machine_scope_denied", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	// 6. Fail-closed budget checks on Wave 3 personal-admitted routes: unwired -> 502, exhausted -> 429 + Retry-After.
	unwiredRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          allPersonalMCPScopes,
		personalOwnerID: 7,
	}, nil)
	exhaustedRouter := newWave3ScopeTestRouter(&wave3MultiScopeMachineService{
		scopes:          allPersonalMCPScopes,
		personalOwnerID: 7,
	}, &stubPersonalSREBudget{reserveErr: service.ErrQueryRateLimited})

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/mcp/capabilities", ""},
		{http.MethodPost, "/changes/sql-lint", sqlLintBody},
		{http.MethodPost, "/changes/sql-draft", sqlDraftBody},
		{http.MethodPost, "/changes/1/sql-prechecks", precheckBody},
		{http.MethodPost, "/query/schema-diff", schemaDiffBody},
		{http.MethodGet, "/query/disclosure-explain?targetResourceId=22&databaseName=orders&tableName=users", ""},
		{http.MethodGet, "/query-access-requests", ""},
		{http.MethodPost, "/query-access-requests", jitReqBody},
	} {
		t.Run("budget_unwired_502/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			unwiredRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("%s %s unwired budget = %d %s, want 502", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
		t.Run("budget_exhausted_429/"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			exhaustedRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
				t.Fatalf("%s %s exhausted budget = %d retry=%q %s, want 429", tc.method, tc.path, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
			}
		})
	}
}

type rateLimitedSchemaDiffStub struct{ stubSchemaDiffBoundaryAPI }

func (*rateLimitedSchemaDiffStub) Compare(context.Context, service.AuthenticatedUser, model.SchemaDiffRequest) (model.SchemaDiffResponse, error) {
	return model.SchemaDiffResponse{}, service.ErrQueryRateLimited
}

type rateLimitedPrecheckStub struct{ stubSQLPrecheckBoundaryAPI }

func (*rateLimitedPrecheckStub) Attach(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLPrecheckCreateRequest) (model.ChangeSQLPrecheck, error) {
	return model.ChangeSQLPrecheck{}, service.ErrQueryRateLimited
}

func TestV110Wave3Regression_HumanConcurrency429PreservesRetryAfter5(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.SchemaDiffService = &rateLimitedSchemaDiffStub{}
	deps.SQLPrecheckService = &rateLimitedPrecheckStub{}
	router := NewRouter(deps)
	editorToken := mintToken(t, "test-secret", 7, "editor", time.Now().UTC())

	for _, tc := range []struct {
		path, body, wantSubstr string
	}{
		{"/query/schema-diff", `{"sourceTargetId":10,"sourceDatabase":"a","targetTargetId":20,"targetDatabase":"b"}`, "live schema diff concurrency limit reached"},
		{"/changes/1/sql-prechecks", `{"engine":"mysql","sql":"ALTER TABLE t ADD COLUMN c INT NULL"}`, "live SQL precheck concurrency limit reached"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+editorToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "5" || !strings.Contains(rec.Body.String(), tc.wantSubstr) {
			t.Fatalf("human POST %s = %d retry=%q body=%s, want 429 Retry-After=5 %q", tc.path, rec.Code, rec.Header().Get("Retry-After"), rec.Body.String(), tc.wantSubstr)
		}
	}
}
