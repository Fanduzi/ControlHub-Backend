// Package api tests HTTP handlers for user management, self-service security,
// readiness probing, and Prometheus metrics exposure.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type fakeUserAdminHandlerSvc struct {
	listItems   []model.ManagedUser
	listErr     error
	createResp  model.ManagedUser
	createErr   error
	updateResp  model.ManagedUser
	updateErr   error
	revokeResp  model.SessionMutationResponse
	revokeErr   error
	changeResp  model.SessionMutationResponse
	changeErr   error
	selfRevResp model.SessionMutationResponse
	selfRevErr  error
	profileResp model.UserProfileResponse
	profileErr  error
	lastFilter  model.ManagedUserListFilter
}

func (f *fakeUserAdminHandlerSvc) ListUsers(_ context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error) {
	f.lastFilter = filter
	return f.listItems, f.listErr
}

func (f *fakeUserAdminHandlerSvc) CreateUser(context.Context, service.AuthenticatedUser, model.CreateUserRequest) (model.ManagedUser, error) {
	return f.createResp, f.createErr
}

func (f *fakeUserAdminHandlerSvc) UpdateUser(context.Context, service.AuthenticatedUser, uint64, model.UpdateUserRequest) (model.ManagedUser, error) {
	return f.updateResp, f.updateErr
}

func (f *fakeUserAdminHandlerSvc) RevokeUserSessions(context.Context, service.AuthenticatedUser, uint64) (model.SessionMutationResponse, error) {
	return f.revokeResp, f.revokeErr
}

func (f *fakeUserAdminHandlerSvc) ChangeOwnPassword(context.Context, service.AuthenticatedUser, model.ChangeOwnPasswordRequest) (model.SessionMutationResponse, error) {
	return f.changeResp, f.changeErr
}

func (f *fakeUserAdminHandlerSvc) RevokeOwnSessions(context.Context, service.AuthenticatedUser, model.RevokeOwnSessionsRequest) (model.SessionMutationResponse, error) {
	return f.selfRevResp, f.selfRevErr
}

func (f *fakeUserAdminHandlerSvc) GetOwnProfile(context.Context, service.AuthenticatedUser) (model.UserProfileResponse, error) {
	return f.profileResp, f.profileErr
}

func (f *fakeUserAdminHandlerSvc) UpdateOwnProfile(_ context.Context, _ service.AuthenticatedUser, req model.UpdateOwnProfileRequest) (model.UserProfileResponse, error) {
	if f.profileErr != nil {
		return model.UserProfileResponse{}, f.profileErr
	}
	resp := f.profileResp
	if req.DisplayName != nil {
		resp.DisplayName = *req.DisplayName
	}
	if req.AvatarKey != nil {
		resp.AvatarKey = *req.AvatarKey
	}
	f.profileResp = resp
	return resp, nil
}

type fakeReadinessChecker struct {
	resp model.ReadinessResponse
	ok   bool
}

func (f fakeReadinessChecker) Check(context.Context) (model.ReadinessResponse, bool) {
	return f.resp, f.ok
}

func TestUserAdminHandlersStrictValidationAndErrorMapping(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc := &fakeUserAdminHandlerSvc{
		listItems: []model.ManagedUser{{ID: 1, Email: "admin@example.com", DisplayName: "Admin", Role: "admin", IsActive: true, CreatedAt: now}},
		createResp: model.ManagedUser{
			ID: 5, Email: "alice@example.com", DisplayName: "Alice", Role: "editor", IsActive: true, CreatedAt: now,
		},
		updateResp: model.ManagedUser{
			ID: 7, Email: "editor@example.com", DisplayName: "Updated", Role: "editor", IsActive: true, CreatedAt: now,
		},
		revokeResp:  model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true},
		changeResp:  model.SessionMutationResponse{Status: "password_changed", SessionsRevoked: true},
		selfRevResp: model.SessionMutationResponse{Status: "revoked", SessionsRevoked: true},
	}

	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.UserAdminService = svc
	router := NewRouter(server.deps)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// List succeeds with Cache-Control: no-store and parses filters.
	rec := doReq(http.MethodGet, "/admin/users?q=admin&role=admin&status=active", adminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/users = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	if svc.lastFilter != (model.ManagedUserListFilter{Query: "admin", Role: "admin", Status: "active"}) {
		t.Fatalf("unexpected filter: %+v", svc.lastFilter)
	}

	// Strict JSON rejects unknown fields, duplicate keys, and null scalars.
	for _, badBody := range []string{
		`{"email":"a@example.com","displayName":"A","role":"editor","password":"password123","extra":1}`,
		`{"email":"a@example.com","email":"b@example.com","displayName":"A","role":"editor","password":"password123"}`,
		`{"email":null,"displayName":"A","role":"editor","password":"password123"}`,
	} {
		rec = doReq(http.MethodPost, "/admin/users", adminToken, badBody)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("bad body %s => %d %s, want 400 validation_failed", badBody, rec.Code, rec.Body.String())
		}
	}

	// Controlled error code mappings.
	svc.createErr = service.ErrUserEmailConflict
	rec = doReq(http.MethodPost, "/admin/users", adminToken, `{"email":"dup@example.com","displayName":"Dup","role":"editor","password":"password123"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"user_email_conflict"`) {
		t.Fatalf("duplicate email = %d %s, want 409 user_email_conflict", rec.Code, rec.Body.String())
	}
	svc.createErr = nil

	svc.updateErr = service.ErrSelfActionForbidden
	rec = doReq(http.MethodPatch, "/admin/users/1", adminToken, `{"isActive":false}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"self_action_forbidden"`) {
		t.Fatalf("self action = %d %s, want 403 self_action_forbidden", rec.Code, rec.Body.String())
	}

	svc.updateErr = service.ErrLastAdminProtected
	rec = doReq(http.MethodPatch, "/admin/users/2", adminToken, `{"isActive":false}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"last_admin_protected"`) {
		t.Fatalf("last admin = %d %s, want 409 last_admin_protected", rec.Code, rec.Body.String())
	}

	svc.updateErr = service.ErrUserNotFound
	rec = doReq(http.MethodPatch, "/admin/users/999", adminToken, `{"displayName":"Nobody"}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error":"not_found"`) {
		t.Fatalf("missing user = %d %s, want 404 not_found", rec.Code, rec.Body.String())
	}
	svc.updateErr = nil

	// Revoke sessions accepts empty body and rejects unexpected body fields.
	rec = doReq(http.MethodPost, "/admin/users/7/revoke-sessions", adminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("empty revoke body = %d %s, want 200", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/admin/users/7/revoke-sessions", adminToken, `{"unexpected":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unexpected revoke body = %d, want 400", rec.Code)
	}

	// Self-service password & revoke work for editor role and map wrong currentPassword to 403 (keeping the BFF session alive).
	svc.changeErr = service.ErrInvalidCredentials
	rec = doReq(http.MethodPost, "/me/password", editorToken, `{"currentPassword":"wrong","newPassword":"newpassword123"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"invalid_credentials"`) {
		t.Fatalf("wrong current password = %d %s, want 403 invalid_credentials", rec.Code, rec.Body.String())
	}
	svc.changeErr = service.ErrLoginConcurrencyLimited
	rec = doReq(http.MethodPost, "/me/password", editorToken, `{"currentPassword":"wrong","newPassword":"newpassword123"}`)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"error":"login_rate_limited"`) {
		t.Fatalf("rate limited = %d %s, want 429 login_rate_limited", rec.Code, rec.Body.String())
	}
	svc.changeErr = nil
	rec = doReq(http.MethodPost, "/me/password", editorToken, `{"currentPassword":"oldpassword1","newPassword":"newpassword123"}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("change own password = %d %s, want 200 no-store", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/me/sessions/revoke-all", editorToken, `{"currentPassword":"newpassword123"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke own sessions = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func TestReadinessAndMetricsEndpoints(t *testing.T) {
	t.Run("readyz 200 and 503", func(t *testing.T) {
		server := NewTestServer()
		server.deps.ReadinessChecker = fakeReadinessChecker{
			resp: model.ReadinessResponse{Status: "ready", SchemaVersion: 45, ExpectedSchemaVersion: 45},
			ok:   true,
		}
		rec := httptest.NewRecorder()
		NewRouter(server.deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("readyz ok status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var got model.ReadinessResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode readyz: %v", err)
		}
		if got.Status != "ready" || got.SchemaVersion != 45 || got.ExpectedSchemaVersion != 45 {
			t.Fatalf("unexpected readyz payload: %+v", got)
		}

		server.deps.ReadinessChecker = fakeReadinessChecker{
			resp: model.ReadinessResponse{Status: "not_ready", Reason: "database_unavailable", ExpectedSchemaVersion: 45},
			ok:   false,
		}
		rec = httptest.NewRecorder()
		NewRouter(server.deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("readyz fail status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("metrics fail-closed by default and token-protected when configured", func(t *testing.T) {
		server := NewTestServer()
		reg := metrics.NewRegistry("0.6.0-test")
		server.deps.MetricsRegistry = reg
		server.deps.MetricsEnabled = false

		// Disabled by default -> 404.
		rec := httptest.NewRecorder()
		NewRouter(server.deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("disabled /metrics status = %d, want 404", rec.Code)
		}

		// Enabled with token -> requires exact Bearer token and exposes Prometheus metrics.
		server.deps.MetricsEnabled = true
		server.deps.MetricsToken = "scrape-secret-xyz"
		router := NewRouter(server.deps)

		// Trigger one request first so HTTP counter populates.
		hrec := httptest.NewRecorder()
		router.ServeHTTP(hrec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if hrec.Code != http.StatusOK {
			t.Fatalf("/health status = %d, want 200", hrec.Code)
		}

		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing metrics bearer status = %d, want 401", rec.Code)
		}

		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer scrape-secret-xyz")
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("authorized /metrics status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, `controlhub_build_info{version="0.6.0-test"} 1`) ||
			!strings.Contains(body, `controlhub_http_requests_total{method="GET",route="/health",status_class="2xx"} 1`) {
			t.Fatalf("unexpected /metrics output:\n%s", body)
		}
	})
}
