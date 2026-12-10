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

type stubQueryCredentialSecretBoundaryAPI struct{}

func (*stubQueryCredentialSecretBoundaryAPI) List(context.Context) ([]model.QueryCredentialSecretSummary, error) {
	return []model.QueryCredentialSecretSummary{}, nil
}

func (*stubQueryCredentialSecretBoundaryAPI) Upsert(_ context.Context, actor service.AuthenticatedUser, credentialRef string, _ model.QueryCredentialSecretUpsertInput) (model.QueryCredentialSecretSummary, bool, error) {
	now := time.Now().UTC()
	return model.QueryCredentialSecretSummary{
		CredentialRef:   credentialRef,
		KeyID:           "derived-v1",
		UpdatedByUserID: actor.ID,
		RotatedAt:       now,
		CreatedAt:       now,
		UpdatedAt:       now,
		HasEnvFallback:  false,
	}, true, nil
}

func (*stubQueryCredentialSecretBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, string) error {
	return nil
}

func (*stubQueryCredentialSecretBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   "derived-v1",
		TotalCount:     0,
		RewrappedCount: 0,
		SkippedCount:   0,
	}, nil
}

type failingQueryCredentialSecretAPI struct {
	err error
}

func (f *failingQueryCredentialSecretAPI) List(context.Context) ([]model.QueryCredentialSecretSummary, error) {
	return nil, f.err
}

func (f *failingQueryCredentialSecretAPI) Upsert(context.Context, service.AuthenticatedUser, string, model.QueryCredentialSecretUpsertInput) (model.QueryCredentialSecretSummary, bool, error) {
	return model.QueryCredentialSecretSummary{}, false, f.err
}

func (f *failingQueryCredentialSecretAPI) Delete(context.Context, service.AuthenticatedUser, string) error {
	return f.err
}

func (f *failingQueryCredentialSecretAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{}, f.err
}

func TestQueryCredentialSecretHandlers_StrictJSONHeadersAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	staleAdminToken := mintToken(t, "test-secret", 1, "admin", now.Add(-9*time.Hour))

	makeRouter := func(svc queryCredentialSecretAPI) http.Handler {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.QueryCredentialSecretService = svc
		deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		return NewRouter(deps)
	}

	r := makeRouter(&stubQueryCredentialSecretBoundaryAPI{})

	// GET returns 200 with Cache-Control: no-store.
	getReq := httptest.NewRequest(http.MethodGet, "/admin/query-credential-secrets", nil)
	getReq.Header.Set("Authorization", "Bearer "+adminToken)
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || getRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/query-credential-secrets = %d cc=%q", getRec.Code, getRec.Header().Get("Cache-Control"))
	}
	var listResp model.QueryCredentialSecretListResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}

	// PUT valid secret returns 200 metadata-only (zero DSN in response) + Cache-Control: no-store.
	const secretDSN = "ro_user:do-not-return-secret-999@tcp(10.0.0.5:3306)/orders"
	putReq := httptest.NewRequest(http.MethodPut, "/admin/query-credential-secrets/ORDER_MYSQL_RO", bytes.NewBufferString(`{"dsn":"`+secretDSN+`"}`))
	putReq.Header.Set("Authorization", "Bearer "+adminToken)
	putRec := httptest.NewRecorder()
	r.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK || putRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT secret = %d cc=%q body=%s", putRec.Code, putRec.Header().Get("Cache-Control"), putRec.Body.String())
	}
	if strings.Contains(putRec.Body.String(), "do-not-return-secret-999") || strings.Contains(putRec.Body.String(), secretDSN) {
		t.Fatalf("PUT response leaked DSN: %s", putRec.Body.String())
	}

	// Unknown JSON field rejected with 400 validation_failed.
	unknownReq := httptest.NewRequest(http.MethodPut, "/admin/query-credential-secrets/ORDER_MYSQL_RO", bytes.NewBufferString(`{"dsn":"ro:pw@tcp(127.0.0.1:3306)/db","extra":true}`))
	unknownReq.Header.Set("Authorization", "Bearer "+adminToken)
	unknownRec := httptest.NewRecorder()
	r.ServeHTTP(unknownRec, unknownReq)
	if unknownRec.Code != http.StatusBadRequest || !strings.Contains(unknownRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("unknown field = %d %s", unknownRec.Code, unknownRec.Body.String())
	}

	// Invalid credentialRef rejected with 400 validation_failed.
	badRefReq := httptest.NewRequest(http.MethodPut, "/admin/query-credential-secrets/bad-ref", bytes.NewBufferString(`{"dsn":"ro:pw@tcp(127.0.0.1:3306)/db"}`))
	badRefReq.Header.Set("Authorization", "Bearer "+adminToken)
	badRefRec := httptest.NewRecorder()
	r.ServeHTTP(badRefRec, badRefReq)
	if badRefRec.Code != http.StatusBadRequest || !strings.Contains(badRefRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("invalid ref = %d %s", badRefRec.Code, badRefRec.Body.String())
	}

	// Control character in DSN rejected with 400 validation_failed and zero DSN echo.
	ctrlReq := httptest.NewRequest(http.MethodPut, "/admin/query-credential-secrets/ORDER_MYSQL_RO", bytes.NewBufferString(`{"dsn":"ro:leaked-pw\n@tcp(127.0.0.1:3306)/db"}`))
	ctrlReq.Header.Set("Authorization", "Bearer "+adminToken)
	ctrlRec := httptest.NewRecorder()
	r.ServeHTTP(ctrlRec, ctrlReq)
	if ctrlRec.Code != http.StatusBadRequest || !strings.Contains(ctrlRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("control char dsn = %d %s", ctrlRec.Code, ctrlRec.Body.String())
	}
	if strings.Contains(ctrlRec.Body.String(), "leaked-pw") {
		t.Fatalf("validation error echoed DSN: %s", ctrlRec.Body.String())
	}

	// Non-admin editor gets 403, stale admin gets 401.
	edReq := httptest.NewRequest(http.MethodGet, "/admin/query-credential-secrets", nil)
	edReq.Header.Set("Authorization", "Bearer "+editorToken)
	edRec := httptest.NewRecorder()
	r.ServeHTTP(edRec, edReq)
	if edRec.Code != http.StatusForbidden {
		t.Fatalf("editor GET = %d, want 403", edRec.Code)
	}

	staleReq := httptest.NewRequest(http.MethodGet, "/admin/query-credential-secrets", nil)
	staleReq.Header.Set("Authorization", "Bearer "+staleAdminToken)
	staleRec := httptest.NewRecorder()
	r.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale admin GET = %d, want 401", staleRec.Code)
	}

	// DELETE returns 204 + Cache-Control: no-store.
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/query-credential-secrets/ORDER_MYSQL_RO", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminToken)
	delRec := httptest.NewRecorder()
	r.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent || delRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("DELETE = %d cc=%q", delRec.Code, delRec.Header().Get("Cache-Control"))
	}

	// Not-found maps to 404 query_credential_secret_not_found.
	nfRouter := makeRouter(&failingQueryCredentialSecretAPI{err: service.ErrQueryCredentialSecretNotFound})
	nfReq := httptest.NewRequest(http.MethodDelete, "/admin/query-credential-secrets/MISSING_REF", nil)
	nfReq.Header.Set("Authorization", "Bearer "+adminToken)
	nfRec := httptest.NewRecorder()
	nfRouter.ServeHTTP(nfRec, nfReq)
	if nfRec.Code != http.StatusNotFound || !strings.Contains(nfRec.Body.String(), `"query_credential_secret_not_found"`) {
		t.Fatalf("DELETE missing = %d %s", nfRec.Code, nfRec.Body.String())
	}

	// Regression check: PUT /query-targets/{id}/credential MUST still strictly reject dsn.
	metaReq := httptest.NewRequest(http.MethodPut, "/query-targets/1/credential", bytes.NewBufferString(`{"credentialRef":"ORDER_MYSQL_RO","enabled":true,"environmentPolicy":"non_prod_only","dsn":"ro:pw@tcp(127.0.0.1:3306)/db"}`))
	metaReq.Header.Set("Authorization", "Bearer "+adminToken)
	metaRec := httptest.NewRecorder()
	r.ServeHTTP(metaRec, metaReq)
	if metaRec.Code != http.StatusBadRequest || !strings.Contains(metaRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("PUT /query-targets/1/credential with dsn = %d %s, want 400 validation_failed", metaRec.Code, metaRec.Body.String())
	}

	// POST /admin/query-credential-secrets/rewrap accepts empty or {} body with Cache-Control: no-store and rejects unknown fields.
	for _, body := range []string{"", "{}"} {
		rwReq := httptest.NewRequest(http.MethodPost, "/admin/query-credential-secrets/rewrap", bytes.NewBufferString(body))
		rwReq.Header.Set("Authorization", "Bearer "+adminToken)
		rwRec := httptest.NewRecorder()
		r.ServeHTTP(rwRec, rwReq)
		if rwRec.Code != http.StatusOK || rwRec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("POST rewrap(%q) = %d cc=%q body=%s", body, rwRec.Code, rwRec.Header().Get("Cache-Control"), rwRec.Body.String())
		}
	}
	rwBadReq := httptest.NewRequest(http.MethodPost, "/admin/query-credential-secrets/rewrap", bytes.NewBufferString(`{"extra":1}`))
	rwBadReq.Header.Set("Authorization", "Bearer "+adminToken)
	rwBadRec := httptest.NewRecorder()
	r.ServeHTTP(rwBadRec, rwBadReq)
	if rwBadRec.Code != http.StatusBadRequest || !strings.Contains(rwBadRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("POST rewrap unknown field = %d %s, want 400 validation_failed", rwBadRec.Code, rwBadRec.Body.String())
	}
}
