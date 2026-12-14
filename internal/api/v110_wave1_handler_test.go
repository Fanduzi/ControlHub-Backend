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

type spySchemaDiffAPI struct {
	compareResp model.SchemaDiffResponse
	compareErr  error
	createResp  model.SchemaDiffCreateChangeResponse
	createErr   error
}

func (s *spySchemaDiffAPI) Compare(context.Context, service.AuthenticatedUser, model.SchemaDiffRequest) (model.SchemaDiffResponse, error) {
	return s.compareResp, s.compareErr
}
func (s *spySchemaDiffAPI) CreateManagedChange(context.Context, service.AuthenticatedUser, model.SchemaDiffCreateChangeRequest) (model.SchemaDiffCreateChangeResponse, error) {
	return s.createResp, s.createErr
}

type spyDisclosureDiscoveryAPI struct {
	discoverResp model.DisclosureDiscoveryResponse
	discoverErr  error
	applyResp    model.DisclosureDiscoveryApplyResponse
	applyErr     error
}

func (s *spyDisclosureDiscoveryAPI) Discover(context.Context, service.AuthenticatedUser, model.DisclosureDiscoveryRequest) (model.DisclosureDiscoveryResponse, error) {
	return s.discoverResp, s.discoverErr
}
func (s *spyDisclosureDiscoveryAPI) ApplySuggestions(context.Context, service.AuthenticatedUser, model.DisclosureDiscoveryApplyRequest) (model.DisclosureDiscoveryApplyResponse, error) {
	return s.applyResp, s.applyErr
}

func TestV110Wave1Handlers_ErrorMappingsAndStrictDecoding(t *testing.T) {
	now := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
	diffSpy := &spySchemaDiffAPI{}
	discSpy := &spyDisclosureDiscoveryAPI{}

	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.SchemaDiffService = diffSpy
	deps.DisclosureDiscoveryService = discSpy
	router := NewRouter(deps)

	editorTok := mintToken(t, "test-secret", 7, "editor", now)
	adminTok := mintToken(t, "test-secret", 1, "admin", now)
	viewerTok := mintToken(t, "test-secret", 43, "viewer", now)

	doReq := func(method, path, body, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Unknown field rejection on strict JSON decoding.
	rec := doReq(http.MethodPost, "/query/schema-diff", `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b","unknownField":true}`, editorTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", rec.Code)
	}

	// Viewer forbidden on schema diff & editor forbidden on discovery.
	if r := doReq(http.MethodPost, "/query/schema-diff", `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b"}`, viewerTok); r.Code != http.StatusForbidden {
		t.Fatalf("viewer schema-diff status = %d, want 403", r.Code)
	}
	if r := doReq(http.MethodPost, "/admin/query-disclosure-policies/discover", `{"targetResourceId":1,"databaseName":"a"}`, editorTok); r.Code != http.StatusForbidden {
		t.Fatalf("editor discover status = %d, want 403", r.Code)
	}

	// Controlled error code mappings.
	for _, tc := range []struct {
		name       string
		err        error
		path       string
		body       string
		tok        string
		wantStatus int
		wantCode   string
	}{
		{
			name: "two-sided target 404", err: service.ErrSchemaDiffTargetNotFound,
			path: "/query/schema-diff", body: `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b"}`, tok: editorTok,
			wantStatus: http.StatusNotFound, wantCode: "schema_target_not_found",
		},
		{
			name: "cross-family mismatch 422", err: service.ErrSchemaDiffEngineMismatch,
			path: "/query/schema-diff", body: `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b"}`, tok: editorTok,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "schema_diff_engine_mismatch",
		},
		{
			name: "rate limited 429", err: service.ErrQueryRateLimited,
			path: "/query/schema-diff", body: `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b"}`, tok: editorTok,
			wantStatus: http.StatusTooManyRequests, wantCode: "query_rate_limited",
		},
		{
			name: "stale diff 409", err: service.ErrSchemaDiffStale,
			path: "/query/schema-diff/create-change", body: `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b","expectedDiffSha256":"` + strings.Repeat("a", 64) + `","selectedStatementOrdinal":1}`, tok: editorTok,
			wantStatus: http.StatusConflict, wantCode: "schema_diff_stale",
		},
		{
			name: "truncated diff 422", err: service.ErrSchemaDiffTruncated,
			path: "/query/schema-diff/create-change", body: `{"sourceTargetId":1,"sourceDatabase":"a","targetTargetId":2,"targetDatabase":"b","expectedDiffSha256":"` + strings.Repeat("a", 64) + `","selectedStatementOrdinal":1}`, tok: editorTok,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "schema_diff_truncated",
		},
		{
			name: "stale discovery 409", err: service.ErrDisclosureDiscoveryStale,
			path: "/admin/query-disclosure-policies/apply-suggestions", body: `{"targetResourceId":22,"databaseName":"orders","expectedScanSha256":"` + strings.Repeat("a", 64) + `","items":[{"policyId":1,"objectName":"users","columnName":"email","action":"tighten_to_masked"}]}`, tok: adminTok,
			wantStatus: http.StatusConflict, wantCode: "disclosure_discovery_stale",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diffSpy.compareErr = tc.err
			diffSpy.createErr = tc.err
			discSpy.discoverErr = tc.err
			discSpy.applyErr = tc.err
			r := doReq(http.MethodPost, tc.path, tc.body, tc.tok)
			if r.Code != tc.wantStatus || !strings.Contains(r.Body.String(), `"error":"`+tc.wantCode+`"`) {
				t.Fatalf("%s status=%d body=%s, want %d %s", tc.name, r.Code, r.Body.String(), tc.wantStatus, tc.wantCode)
			}
			if tc.wantStatus == http.StatusTooManyRequests && r.Header().Get("Retry-After") == "" {
				t.Fatalf("expected Retry-After header on 429 response")
			}
		})
	}
}
