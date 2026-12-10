package api

import (
	"bytes"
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

type stubWorkbookEngineConfigBoundaryAPI struct{}

func (*stubWorkbookEngineConfigBoundaryAPI) List(context.Context) ([]model.WorkbookEngineConfigSummary, error) {
	return []model.WorkbookEngineConfigSummary{}, nil
}

func (*stubWorkbookEngineConfigBoundaryAPI) Get(_ context.Context, resourceID uint64) (model.WorkbookEngineConfigSummary, error) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	uid := uint64(1)
	return model.WorkbookEngineConfigSummary{
		ResourceID:        resourceID,
		ResourceName:      "redis-staging-01",
		EnvironmentSlug:   "staging",
		Engine:            model.WorkbookEngineTypeRedis,
		CredentialRef:     "REDIS_STG_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		Enabled:           true,
		Version:           1,
		SecretSource:      model.QueryCredentialSecretSourceManaged,
		Config:            json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}`),
		UpdatedByUserID:   &uid,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, nil
}

func (*stubWorkbookEngineConfigBoundaryAPI) Upsert(_ context.Context, actor service.AuthenticatedUser, resourceID uint64, input model.WorkbookEngineConfigUpsertInput) (model.WorkbookEngineConfigSummary, bool, error) {
	canonical, err := input.ValidateAndNormalize()
	if err != nil {
		return model.WorkbookEngineConfigSummary{}, false, service.ErrValidationFailed
	}
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	uid := actor.ID
	return model.WorkbookEngineConfigSummary{
		ResourceID:        resourceID,
		ResourceName:      "redis-staging-01",
		EnvironmentSlug:   "staging",
		Engine:            input.Engine,
		CredentialRef:     input.CredentialRef,
		EnvironmentPolicy: input.EnvironmentPolicy,
		Enabled:           input.Enabled,
		Version:           1,
		SecretSource:      model.QueryCredentialSecretSourceManaged,
		Config:            canonical,
		UpdatedByUserID:   &uid,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, true, nil
}

func (*stubWorkbookEngineConfigBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

type failingWorkbookEngineConfigAPI struct {
	err error
}

func (f *failingWorkbookEngineConfigAPI) List(context.Context) ([]model.WorkbookEngineConfigSummary, error) {
	return nil, f.err
}

func (f *failingWorkbookEngineConfigAPI) Get(context.Context, uint64) (model.WorkbookEngineConfigSummary, error) {
	return model.WorkbookEngineConfigSummary{}, f.err
}

func (f *failingWorkbookEngineConfigAPI) Upsert(context.Context, service.AuthenticatedUser, uint64, model.WorkbookEngineConfigUpsertInput) (model.WorkbookEngineConfigSummary, bool, error) {
	return model.WorkbookEngineConfigSummary{}, false, f.err
}

func (f *failingWorkbookEngineConfigAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return f.err
}

func TestWorkbookEngineConfigHandlers_StrictJSONHeadersAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	staleAdminToken := mintToken(t, "test-secret", 1, "admin", now.Add(-9*time.Hour))

	makeRouter := func(svc workbookEngineConfigAPI) http.Handler {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.WorkbookEngineConfigService = svc
		deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		return NewRouter(deps)
	}

	r := makeRouter(&stubWorkbookEngineConfigBoundaryAPI{})

	// GET list returns 200 with Cache-Control: no-store and non-null items array.
	listReq := httptest.NewRequest(http.MethodGet, "/admin/workbook-engines", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminToken)
	listRec := httptest.NewRecorder()
	r.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || listRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET list = %d cc=%q body=%s", listRec.Code, listRec.Header().Get("Cache-Control"), listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "null") {
		t.Fatalf("list must return empty array, not null: %s", listRec.Body.String())
	}

	// GET single returns 200 with secretSource and Cache-Control: no-store.
	getReq := httptest.NewRequest(http.MethodGet, "/admin/workbook-engines/22", nil)
	getReq.Header.Set("Authorization", "Bearer "+adminToken)
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || getRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(getRec.Body.String(), `"secretSource":"managed"`) {
		t.Fatalf("GET single = %d cc=%q body=%s", getRec.Code, getRec.Header().Get("Cache-Control"), getRec.Body.String())
	}

	// PUT valid payload returns 200.
	validPayload := `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"all_environments","enabled":true,"config":{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`
	putReq := httptest.NewRequest(http.MethodPut, "/admin/workbook-engines/22", bytes.NewBufferString(validPayload))
	putReq.Header.Set("Authorization", "Bearer "+adminToken)
	putRec := httptest.NewRecorder()
	r.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK || putRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT valid = %d cc=%q body=%s", putRec.Code, putRec.Header().Get("Cache-Control"), putRec.Body.String())
	}

	// Reject unknown top-level field, missing required field, invalid resourceId, and embedded password/dsn in config.
	badCases := []struct {
		name string
		path string
		body string
	}{
		{"invalid resourceId", "/admin/workbook-engines/not-a-number", validPayload},
		{"zero resourceId", "/admin/workbook-engines/0", validPayload},
		{"unknown top-level field", "/admin/workbook-engines/22", `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","enabled":true,"extra":1,"config":{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`},
		{"missing enabled", "/admin/workbook-engines/22", `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","config":{"address":"127.0.0.1:6379","user":"ro_reader","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`},
		{"null config", "/admin/workbook-engines/22", `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","enabled":true,"config":null}`},
		{"embedded password in config", "/admin/workbook-engines/22", `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","enabled":true,"config":{"address":"127.0.0.1:6379","user":"ro_reader","password":"do-not-store","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`},
		{"embedded dsn in config", "/admin/workbook-engines/22", `{"engine":"redis","credentialRef":"REDIS_STG_RO","environmentPolicy":"non_prod_only","enabled":true,"config":{"address":"127.0.0.1:6379","user":"ro_reader","dsn":"rediss://u:p@127.0.0.1:6379/0","users":[1],"keys":{"order:1":"raw_copy_allowed"}}}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer "+adminToken)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"validation_failed"`) {
				t.Fatalf("case %s = %d %s, want 400 validation_failed", tc.name, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "do-not-store") || strings.Contains(rec.Body.String(), "rediss://") {
				t.Fatalf("case %s leaked secret in error response: %s", tc.name, rec.Body.String())
			}
		})
	}

	// Non-admin editor gets 403, stale admin gets 401.
	edReq := httptest.NewRequest(http.MethodGet, "/admin/workbook-engines", nil)
	edReq.Header.Set("Authorization", "Bearer "+editorToken)
	edRec := httptest.NewRecorder()
	r.ServeHTTP(edRec, edReq)
	if edRec.Code != http.StatusForbidden {
		t.Fatalf("editor GET = %d, want 403", edRec.Code)
	}

	staleReq := httptest.NewRequest(http.MethodGet, "/admin/workbook-engines", nil)
	staleReq.Header.Set("Authorization", "Bearer "+staleAdminToken)
	staleRec := httptest.NewRecorder()
	r.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale admin GET = %d, want 401", staleRec.Code)
	}

	// DELETE returns 204 + Cache-Control: no-store.
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/workbook-engines/22", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminToken)
	delRec := httptest.NewRecorder()
	r.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent || delRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("DELETE = %d cc=%q", delRec.Code, delRec.Header().Get("Cache-Control"))
	}

	// Error mappings: 404 not_found, 404 resource_not_found, 409 resource_archived.
	for _, tc := range []struct {
		name       string
		err        error
		method     string
		wantStatus int
		wantCode   string
	}{
		{"config not found", service.ErrWorkbookEngineConfigNotFound, http.MethodGet, http.StatusNotFound, "not_found"},
		{"delete not found", service.ErrWorkbookEngineConfigNotFound, http.MethodDelete, http.StatusNotFound, "not_found"},
		{"resource not found", service.ErrResourceNotFound, http.MethodPut, http.StatusNotFound, "resource_not_found"},
		{"resource archived", service.ErrResourceArchived, http.MethodPut, http.StatusConflict, "resource_archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := makeRouter(&failingWorkbookEngineConfigAPI{err: tc.err})
			var body *bytes.Buffer
			if tc.method == http.MethodPut {
				body = bytes.NewBufferString(validPayload)
			} else {
				body = bytes.NewBuffer(nil)
			}
			req := httptest.NewRequest(tc.method, "/admin/workbook-engines/22", body)
			req.Header.Set("Authorization", "Bearer "+adminToken)
			rec := httptest.NewRecorder()
			fr.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), `"`+tc.wantCode+`"`) {
				t.Fatalf("%s = %d %s, want %d %s", tc.name, rec.Code, rec.Body.String(), tc.wantStatus, tc.wantCode)
			}
		})
	}
}
