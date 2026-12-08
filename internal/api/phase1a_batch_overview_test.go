package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestOverviewSummaryEndpointAndValidation(t *testing.T) {
	server := NewTestServer()
	token := mintToken(t, "test-secret", 1, "admin", qeTestNow)
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	router := NewRouter(server.deps)

	req := httptest.NewRequest(http.MethodGet, "/overview/summary", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /overview/summary status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var summary model.OverviewSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode OverviewSummary: %v", err)
	}
	if summary.Metrics.Total == 0 {
		t.Fatalf("expected seeded resources in overview total, got %+v", summary.Metrics)
	}
	if summary.Metrics.Pending != len(summary.AttentionResources) {
		t.Fatalf("metrics.pending (%d) != len(attentionResources) (%d)", summary.Metrics.Pending, len(summary.AttentionResources))
	}
	if len(summary.Environments) == 0 || len(summary.Owners) == 0 {
		t.Fatalf("expected environments and owners in summary, got %d envs / %d owners", len(summary.Environments), len(summary.Owners))
	}

	// Scoped environmentId works and invalid/duplicate values fail 400.
	scopedReq := httptest.NewRequest(http.MethodGet, "/overview/summary?environmentId=1", nil)
	scopedReq.Header.Set("Authorization", "Bearer "+token)
	scopedRec := httptest.NewRecorder()
	router.ServeHTTP(scopedRec, scopedReq)
	if scopedRec.Code != http.StatusOK {
		t.Fatalf("scoped status = %d, want 200", scopedRec.Code)
	}
	for _, bad := range []string{"/overview/summary?environmentId=abc", "/overview/summary?environmentId=0", "/overview/summary?environmentId=1&environmentId=2"} {
		badReq := httptest.NewRequest(http.MethodGet, bad, nil)
		badReq.Header.Set("Authorization", "Bearer "+token)
		badRec := httptest.NewRecorder()
		router.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", bad, badRec.Code)
		}
	}
}

func TestListResourcesIDBatchFilterAndLimits(t *testing.T) {
	server := NewTestServer()
	token := mintToken(t, "test-secret", 1, "admin", qeTestNow)
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	router := NewRouter(server.deps)

	req := httptest.NewRequest(http.MethodGet, "/resources?id=1&id=2&id=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /resources?id=1&id=2 status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items    []model.Resource `json:"items"`
		PageInfo model.PageInfo   `json:"pageInfo"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode resources: %v", err)
	}
	if resp.PageInfo.TotalItems != 2 || len(resp.Items) != 2 {
		t.Fatalf("got %d items (total %d), want 2", len(resp.Items), resp.PageInfo.TotalItems)
	}

	// Reject invalid ID and > 200 IDs.
	badReq := httptest.NewRequest(http.MethodGet, "/resources?id=nope", nil)
	badReq.Header.Set("Authorization", "Bearer "+token)
	badRec := httptest.NewRecorder()
	router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status = %d, want 400", badRec.Code)
	}

	var many strings.Builder
	many.WriteString("/resources?")
	for i := 1; i <= model.MaxResourceIDFilterCount+1; i++ {
		if i > 1 {
			many.WriteByte('&')
		}
		fmt.Fprintf(&many, "id=%d", i)
	}
	tooManyReq := httptest.NewRequest(http.MethodGet, many.String(), nil)
	tooManyReq.Header.Set("Authorization", "Bearer "+token)
	tooManyRec := httptest.NewRecorder()
	router.ServeHTTP(tooManyRec, tooManyReq)
	if tooManyRec.Code != http.StatusBadRequest {
		t.Fatalf("too many ids status = %d, want 400", tooManyRec.Code)
	}
}

func TestQueryCredentialsBatchValidationAndMachineRejection(t *testing.T) {
	stub := &stubQueryCredential{statusResp: configuredStatusResponse()}
	router := newCredentialRouter(stub)
	token := adminToken(t)

	// Valid batch request.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, qeRequest(http.MethodGet, "/query-targets/credentials?targetId=22&targetId=23", "", token))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch GET status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// Missing targetId -> 400.
	recMissing := httptest.NewRecorder()
	router.ServeHTTP(recMissing, qeRequest(http.MethodGet, "/query-targets/credentials", "", token))
	if recMissing.Code != http.StatusBadRequest {
		t.Fatalf("missing targetId status = %d, want 400", recMissing.Code)
	}

	// > 100 targetIds -> 400.
	var many strings.Builder
	many.WriteString("/query-targets/credentials?")
	for i := 1; i <= model.MaxQueryCredentialBatchTargets+1; i++ {
		if i > 1 {
			many.WriteByte('&')
		}
		fmt.Fprintf(&many, "targetId=%d", i)
	}
	recMany := httptest.NewRecorder()
	router.ServeHTTP(recMany, qeRequest(http.MethodGet, many.String(), "", token))
	if recMany.Code != http.StatusBadRequest {
		t.Fatalf("too many targetIds status = %d, want 400", recMany.Code)
	}

	// Machine credentials stay rejected on /query-targets/credentials (user-only surface).
	server := NewTestServer()
	machine := &scopeMatrixMachineService{granted: model.MachineScopeGovernedSelect}
	server.deps.MachineCredentialService = machine
	server.deps.QueryCredentialService = stub
	reqMachine := httptest.NewRequest(http.MethodGet, "/query-targets/credentials?targetId=22", nil)
	reqMachine.Header.Set("Authorization", "Bearer chmp_route-test.secret")
	recMachine := httptest.NewRecorder()
	NewRouter(server.deps).ServeHTTP(recMachine, reqMachine)
	if recMachine.Code != http.StatusForbidden || !strings.Contains(recMachine.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("machine batch credential = %d %s, want 403 machine_scope_denied", recMachine.Code, recMachine.Body.String())
	}
}
