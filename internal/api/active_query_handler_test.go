// Package api provides router-level handler tests for active query listing and cancellation.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestActiveQueryHandlers_AuthAndValidation(t *testing.T) {
	machine := &scopeMatrixMachineService{granted: model.MachineScopeGovernedSelect, personalOwnerID: 7}
	stub := &stubQueryExec{}
	router := NewRouter(Dependencies{
		AuthService:              newMiddlewareAuthService("active-secret"),
		QueryExecutionAuth:       QueryExecutionAuthConfig{Clock: func() time.Time { return qeTestNow }},
		MachineCredentialService: machine,
		QueryExecutionService:    stub,
	})

	editorToken := mintToken(t, "active-secret", 7, "editor", qeTestNow)
	staleToken := mintToken(t, "active-secret", 7, "editor", qeTestNow.Add(-MaxQueryTokenAge))
	validActiveID := "aq_0123456789abcdef0123456789abcdef"

	t.Run("unauthenticated rejected with 401", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/query-executions/active"},
			{http.MethodPost, "/query-executions/active/" + validActiveID + "/kill"},
		} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"error":"unauthorized"`) {
				t.Fatalf("%s %s = %d %s, want 401 unauthorized", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("stale operator token rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
		req.Header.Set("Authorization", "Bearer "+staleToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("stale token = %d %s, want 401", rec.Code, rec.Body.String())
		}
	})

	t.Run("machine bearer rejected with 403 machine_scope_denied", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/query-executions/active"},
			{http.MethodPost, "/query-executions/active/" + validActiveID + "/kill"},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer chmp_personal.secret")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"machine_scope_denied"`) {
				t.Fatalf("machine %s %s = %d %s, want 403 machine_scope_denied", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("empty active list encodes empty JSON array never null", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		if strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
			t.Fatalf("body = %q, want {\"items\":[]}", rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	})

	t.Run("invalid activeId rejected with 400 validation_failed", func(t *testing.T) {
		for _, badID := range []string{"not-valid", "aq_1234", "AQ_0123456789abcdef0123456789abcdef", "aq_0123456789abcdef0123456789abcdeg"} {
			req := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+badID+"/kill", nil)
			req.Header.Set("Authorization", "Bearer "+editorToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("bad activeId %q = %d %s, want 400 validation_failed", badID, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("kill accepts empty body without Content-Type and valid JSON body", func(t *testing.T) {
		for _, body := range []string{"", `{}`, `{"reason":"  stuck report  "}`} {
			req := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+validActiveID+"/kill", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+editorToken)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("body %q = %d %s, want 200", body, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("kill rejects malformed, unknown, duplicate, null, oversized, and trailing-garbage bodies", func(t *testing.T) {
		badBodies := []string{
			"null",
			"[]",
			"   ",
			`{"reason":null}`,
			`{"reason":123}`,
			`{"unknown":"x"}`,
			`{"Reason":"case-variant"}`,
			`{"reason":"a","reason":"b"}`,
			`{"reason":"ok"}{}`,
			`{"reason":"` + strings.Repeat("a", 201) + `"}`,
			`{"reason":"` + strings.Repeat("a", 4100) + `"}`,
		}
		for _, body := range badBodies {
			req := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+validActiveID+"/kill", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+editorToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
				t.Fatalf("bad body %q = %d %s, want 400 validation_failed", body, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("unknown activeId maps to 404 not_found", func(t *testing.T) {
		stub.killErr = service.ErrActiveQueryNotFound
		defer func() { stub.killErr = nil }()
		req := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+validActiveID+"/kill", nil)
		req.Header.Set("Authorization", "Bearer "+editorToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error":"not_found"`) {
			t.Fatalf("status = %d body=%s, want 404 not_found", rec.Code, rec.Body.String())
		}
	})
}

type blockingAPIExecutor struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingAPIExecutor) Query(ctx context.Context, _ string, _ service.GuardedQuery) (service.QueryDatabaseResult, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return service.QueryDatabaseResult{}, ctx.Err()
}

func (b *blockingAPIExecutor) QueryTemplate(ctx context.Context, _ string, _ service.GuardedTemplateStatement) (service.QueryDatabaseResult, error) {
	return b.Query(ctx, "", service.GuardedQuery{})
}

func (b *blockingAPIExecutor) QueryRelatedRecords(ctx context.Context, _ string, _ service.RelatedRecordsQueryInput) (service.QueryDatabaseResult, error) {
	return b.Query(ctx, "", service.GuardedQuery{})
}

type liveActiveTestRepo struct {
	mu     sync.Mutex
	audits []string
}

func (r *liveActiveTestRepo) GetCredential(context.Context, uint64, string) (model.QueryCredentialMetadata, error) {
	return model.QueryCredentialMetadata{
		ResourceID: 22, Engine: "mysql", CredentialRef: "LIVE_RO",
		Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
	}, nil
}
func (r *liveActiveTestRepo) ListExecutions(context.Context, model.QueryExecutionListQuery) ([]model.QueryExecutionListItem, int, error) {
	return nil, 0, nil
}
func (r *liveActiveTestRepo) InsertAuditEvent(_ context.Context, _, _ uint64, eventType, result string) error {
	r.mu.Lock()
	r.audits = append(r.audits, eventType+":"+result)
	r.mu.Unlock()
	return nil
}
func (r *liveActiveTestRepo) InsertExecutionWithAudit(context.Context, model.QueryExecutionRecord, string, string) (uint64, error) {
	return 1, nil
}
func (r *liveActiveTestRepo) QueryEvidencePersistenceFailures() int64 { return 0 }

type liveActiveResolver struct{}

func (liveActiveResolver) Resolve(context.Context, string) (string, error) {
	return "ro:pass@tcp(live-mysql.internal:3306)/orders", nil
}

type liveActiveDisclosure struct{}

func (liveActiveDisclosure) Preflight(context.Context, string, uint64, service.GuardedQuery) (service.DisclosurePlan, error) {
	return service.DisclosurePlan{Columns: []service.ColumnDisclosure{{Mode: model.ResultDisclosureRawCopyAllowed, CopyAllowed: true}}}, nil
}
func (liveActiveDisclosure) PreflightRelatedRecords(context.Context, string, uint64, string, string) (service.DisclosurePlan, error) {
	return service.DisclosurePlan{}, nil
}
func (liveActiveDisclosure) Apply(_ service.DisclosurePlan, cols []model.QueryResultColumn, rows [][]any) ([]model.QueryResultColumn, [][]any, error) {
	return cols, rows, nil
}

type liveActiveClock struct{}

func (liveActiveClock) Now() time.Time { return qeTestNow }

func TestActiveQueryHandlers_EndToEndLiveKill(t *testing.T) {
	targetRepo := fakeQueryTargetRepo{targets: []fakeQueryTargetRow{{
		environmentID: 2,
		target: model.QueryTarget{
			ResourceID:      22,
			ResourceName:    "orders-staging",
			DisplayName:     "Orders Staging MySQL",
			EnvironmentSlug: "staging",
			ResourceType:    model.ResourceTypeDatabaseInstance,
			ConnectionContext: model.QueryTargetConnectionContext{
				Environment: "Staging", Engine: "mysql", Host: "live-mysql.internal", Port: 3306,
			},
		},
	}}}
	repo := &liveActiveTestRepo{}
	blocking := &blockingAPIExecutor{started: make(chan struct{})}
	execSvc := service.NewQueryExecutionService(
		targetRepo,
		repo,
		liveActiveResolver{},
		blocking,
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		liveActiveClock{},
		nil,
		liveActiveDisclosure{},
	)
	router := NewRouter(Dependencies{
		AuthService:           newMiddlewareAuthService("live-active-secret"),
		QueryExecutionAuth:    QueryExecutionAuthConfig{Clock: func() time.Time { return qeTestNow }},
		QueryExecutionService: execSvc,
	})

	editorToken := mintToken(t, "live-active-secret", 7, "editor", qeTestNow)
	otherEditorToken := mintToken(t, "live-active-secret", 8, "editor", qeTestNow)
	adminToken := mintToken(t, "live-active-secret", 1, "admin", qeTestNow)

	// Start a live query as editor 7 that blocks in the executor.
	execRecCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/query-targets/22/execute", strings.NewReader(`{"statement":"SELECT 1 AS secret_sql_token_999"}`))
		req.Header.Set("Authorization", "Bearer "+editorToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		execRecCh <- rec
	}()

	select {
	case <-blocking.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for execute request to reach executor")
	}

	// Editor 8 cannot see editor 7's active query.
	otherReq := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
	otherReq.Header.Set("Authorization", "Bearer "+otherEditorToken)
	otherRec := httptest.NewRecorder()
	router.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK || strings.TrimSpace(otherRec.Body.String()) != `{"items":[]}` {
		t.Fatalf("other editor list = %d %s, want empty", otherRec.Code, otherRec.Body.String())
	}

	// Admin sees editor 7's active query (with zero SQL text).
	adminListReq := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
	adminListReq.Header.Set("Authorization", "Bearer "+adminToken)
	adminListRec := httptest.NewRecorder()
	router.ServeHTTP(adminListRec, adminListReq)
	if adminListRec.Code != http.StatusOK {
		t.Fatalf("admin list = %d %s", adminListRec.Code, adminListRec.Body.String())
	}
	if strings.Contains(adminListRec.Body.String(), "secret_sql_token_999") {
		t.Fatalf("active query response leaked SQL: %s", adminListRec.Body.String())
	}
	var listResp model.ActiveQueryListResponse
	if err := json.Unmarshal(adminListRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode active list: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].TargetResourceID != 22 || listResp.Items[0].Database != "orders" {
		t.Fatalf("unexpected active list: %+v", listResp.Items)
	}
	activeID := listResp.Items[0].ActiveID

	// Editor 8 attempting to kill editor 7's active query gets 404 not_found.
	foreignKillReq := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+activeID+"/kill", nil)
	foreignKillReq.Header.Set("Authorization", "Bearer "+otherEditorToken)
	foreignKillRec := httptest.NewRecorder()
	router.ServeHTTP(foreignKillRec, foreignKillReq)
	if foreignKillRec.Code != http.StatusNotFound || !strings.Contains(foreignKillRec.Body.String(), `"error":"not_found"`) {
		t.Fatalf("foreign kill = %d %s, want 404 not_found", foreignKillRec.Code, foreignKillRec.Body.String())
	}

	// Admin kills the live query.
	killReq := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+activeID+"/kill", strings.NewReader(`{"reason":"operator stop"}`))
	killReq.Header.Set("Authorization", "Bearer "+adminToken)
	killReq.Header.Set("Content-Type", "application/json")
	killRec := httptest.NewRecorder()
	router.ServeHTTP(killRec, killReq)
	if killRec.Code != http.StatusOK {
		t.Fatalf("admin kill = %d %s, want 200", killRec.Code, killRec.Body.String())
	}
	var killResp model.KillActiveQueryResult
	if err := json.Unmarshal(killRec.Body.Bytes(), &killResp); err != nil {
		t.Fatalf("decode kill response: %v", err)
	}
	if killResp.ActiveID != activeID || killResp.Status != "cancel_requested" || killResp.KilledByUserID != 1 {
		t.Fatalf("unexpected kill response: %+v", killResp)
	}

	// Blocked execute HTTP request terminates promptly with controlled cancellation error.
	select {
	case execRec := <-execRecCh:
		if execRec.Code != http.StatusBadGateway || !strings.Contains(execRec.Body.String(), "query canceled") {
			t.Fatalf("killed execute response = %d %s, want 502 query canceled", execRec.Code, execRec.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed HTTP execute request to return")
	}

	// Subsequent active list is empty and kill audit was recorded.
	afterReq := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
	afterReq.Header.Set("Authorization", "Bearer "+adminToken)
	afterRec := httptest.NewRecorder()
	router.ServeHTTP(afterRec, afterReq)
	if strings.TrimSpace(afterRec.Body.String()) != `{"items":[]}` {
		t.Fatalf("after-kill active list = %s, want empty", afterRec.Body.String())
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.audits) != 1 || repo.audits[0] != "query_execution.killed:cancel_requested" {
		t.Fatalf("recorded audits = %v, want [query_execution.killed:cancel_requested]", repo.audits)
	}
}

type livePersonalBudget struct{}

func (livePersonalBudget) Reserve(context.Context, uint64, int) (uint64, error) { return 1, nil }
func (livePersonalBudget) Settle(context.Context, uint64, uint64, uint64, int) error {
	return nil
}

func TestActiveQueryHandlers_OwnerCanListAndKillPersonalMCPQuery(t *testing.T) {
	targetRepo := fakeQueryTargetRepo{targets: []fakeQueryTargetRow{{
		environmentID: 2,
		target: model.QueryTarget{
			ResourceID:      22,
			ResourceName:    "orders-staging",
			DisplayName:     "Orders Staging MySQL",
			EnvironmentSlug: "staging",
			ResourceType:    model.ResourceTypeDatabaseInstance,
			ConnectionContext: model.QueryTargetConnectionContext{
				Environment: "Staging", Engine: "mysql", Host: "live-mysql.internal", Port: 3306,
			},
		},
	}}}
	repo := &liveActiveTestRepo{}
	blocking := &blockingAPIExecutor{started: make(chan struct{})}
	execSvc := service.NewQueryExecutionService(
		targetRepo,
		repo,
		liveActiveResolver{},
		blocking,
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		liveActiveClock{},
		nil,
		liveActiveDisclosure{},
	).WithPersonalQueryBudget(livePersonalBudget{})

	router := NewRouter(Dependencies{
		AuthService:              newMiddlewareAuthService("mcp-active-secret"),
		QueryExecutionAuth:       QueryExecutionAuthConfig{Clock: func() time.Time { return qeTestNow }},
		MachineCredentialService: &scopeMatrixMachineService{granted: model.MachineScopeGovernedSelect, personalOwnerID: 7},
		QueryExecutionService:    execSvc,
	})

	ownerToken := mintToken(t, "mcp-active-secret", 7, "editor", qeTestNow)
	otherToken := mintToken(t, "mcp-active-secret", 8, "editor", qeTestNow)

	execDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/query-targets/22/execute", strings.NewReader(`{"statement":"SELECT 1"}`))
		req.Header.Set("Authorization", "Bearer chmp_personal.secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		execDone <- rec
	}()

	select {
	case <-blocking.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for personal MCP query to reach executor")
	}

	// Owner 7 sees their personal MCP query with machine principal metadata.
	listReq := httptest.NewRequest(http.MethodGet, "/query-executions/active", nil)
	listReq.Header.Set("Authorization", "Bearer "+ownerToken)
	listRec := httptest.NewRecorder()
	router.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("owner list = %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp model.ActiveQueryListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Items) != 1 {
		t.Fatalf("owner items len = %d, want 1", len(listResp.Items))
	}
	item := listResp.Items[0]
	if item.ActorType != model.ActiveQueryActorMachine ||
		item.ActorUserID != nil ||
		item.ActorMachinePrincipalID == nil || *item.ActorMachinePrincipalID != 91 ||
		item.ActorMachinePrincipalName == nil || *item.ActorMachinePrincipalName != "collector-a" ||
		item.OwnerUserID == nil || *item.OwnerUserID != 7 {
		t.Fatalf("unexpected personal MCP active item: %+v", item)
	}

	// Foreign editor 8 cannot see or kill it.
	otherKill := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+item.ActiveID+"/kill", nil)
	otherKill.Header.Set("Authorization", "Bearer "+otherToken)
	otherRec := httptest.NewRecorder()
	router.ServeHTTP(otherRec, otherKill)
	if otherRec.Code != http.StatusNotFound {
		t.Fatalf("foreign editor kill = %d %s, want 404", otherRec.Code, otherRec.Body.String())
	}

	// Owner 7 kills their personal MCP query.
	killReq := httptest.NewRequest(http.MethodPost, "/query-executions/active/"+item.ActiveID+"/kill", nil)
	killReq.Header.Set("Authorization", "Bearer "+ownerToken)
	killRec := httptest.NewRecorder()
	router.ServeHTTP(killRec, killReq)
	if killRec.Code != http.StatusOK {
		t.Fatalf("owner kill = %d %s, want 200", killRec.Code, killRec.Body.String())
	}

	select {
	case execRec := <-execDone:
		if execRec.Code != http.StatusBadGateway {
			t.Fatalf("killed MCP execute status = %d %s, want 502", execRec.Code, execRec.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed personal MCP query to exit")
	}
}
