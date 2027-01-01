package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

type stubOnboardingSummaryBoundaryAPI struct {
	resp model.OnboardingSummaryResponse
	err  error
}

func (s *stubOnboardingSummaryBoundaryAPI) GetSummary(context.Context) (model.OnboardingSummaryResponse, error) {
	if s.err != nil {
		return model.OnboardingSummaryResponse{}, s.err
	}
	if s.resp.ServerVersion == "" {
		return model.OnboardingSummaryResponse{
			ServerVersion:   version.Tag(),
			EnvironmentMode: model.EnvironmentModeProduction,
			RuntimeFlags: model.OnboardingRuntimeFlags{
				PGHTTPEntries:              true,
				MetricsEnabled:             true,
				DeploymentInvestigation:    false,
				BuiltinScheduler:           true,
				PersonalQueryTokens:        false,
				CatalogCollectorConfigured: false,
				OIDCConfigured:             true,
			},
			Assets: model.OnboardingAssetSummary{
				TotalActiveResources: 12,
				ByOrigin: model.OnboardingAssetOriginCounts{
					Manual: 5,
					K8s:    3,
					Cloud:  2,
					Host:   1,
					Git:    1,
					Other:  0,
				},
				ActiveDatabaseInstances:  4,
				ReadySQLQueryTargets:     2,
				ManagedWorkbookEngines:   2,
				EnabledDiagnosticTargets: 1,
			},
			Integrations: model.OnboardingIntegrationSummary{
				ActiveAlertIntegrations: 1,
				ActiveIMCallbacks:       1,
				ActiveWebhooks:          2,
				ActiveDDLRunners:        1,
				ActiveMachinePrincipals: 3,
				ActiveSchedules:         4,
			},
		}, nil
	}
	return s.resp, nil
}

func TestOnboardingSummaryHandler_AccessControlHeadersAndPayload(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)
	staleAdminToken := mintToken(t, "test-secret", 1, "admin", now.Add(-9*time.Hour))

	makeRouter := func(svc onboardingSummaryAPI) http.Handler {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.OnboardingSummaryService = svc
		deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		return NewRouter(deps)
	}

	router := makeRouter(&stubOnboardingSummaryBoundaryAPI{})

	// Fresh admin succeeds with Cache-Control: no-store and exact non-secret payload.
	req := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var payload model.OnboardingSummaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v body=%s", err, rec.Body.String())
	}
	if payload.ServerVersion != version.Tag() || payload.EnvironmentMode != "production" {
		t.Fatalf("unexpected header metadata: %+v", payload)
	}
	if !payload.RuntimeFlags.PGHTTPEntries || !payload.RuntimeFlags.OIDCConfigured || payload.Assets.TotalActiveResources != 12 || payload.Integrations.ActiveSchedules != 4 {
		t.Fatalf("unexpected summary payload: %+v", payload)
	}
	// Ensure zero secret/DSN/URL keys or values appear in the serialized response.
	bodyLower := strings.ToLower(rec.Body.String())
	for _, forbidden := range []string{"password", "secret", "dsn", "token", "http://", "https://", "hostname"} {
		if strings.Contains(bodyLower, forbidden) {
			// "personalQueryTokens" legitimately contains "token"; check only key-value leakage.
			if forbidden == "token" && strings.Contains(bodyLower, "personalquerytokens") {
				cleaned := strings.ReplaceAll(bodyLower, "personalquerytokens", "")
				if !strings.Contains(cleaned, "token") {
					continue
				}
			}
			t.Fatalf("onboarding summary response leaked forbidden substring %q: %s", forbidden, rec.Body.String())
		}
	}

	// Unauthenticated -> 401 with Cache-Control: no-store.
	anonRec := httptest.NewRecorder()
	router.ServeHTTP(anonRec, httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil))
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d, want 401", anonRec.Code)
	}
	if got := anonRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("anonymous Cache-Control = %q, want no-store", got)
	}

	// Stale admin (>8h) -> 401 with Cache-Control: no-store.
	staleReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
	staleReq.Header.Set("Authorization", "Bearer "+staleAdminToken)
	staleRec := httptest.NewRecorder()
	router.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale admin GET = %d, want 401", staleRec.Code)
	}
	if got := staleRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("stale admin Cache-Control = %q, want no-store", got)
	}

	// Non-admin editor & viewer -> 403 with Cache-Control: no-store.
	for name, tok := range map[string]string{"editor": editorToken, "viewer": viewerToken} {
		nonAdminReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
		nonAdminReq.Header.Set("Authorization", "Bearer "+tok)
		nonAdminRec := httptest.NewRecorder()
		router.ServeHTTP(nonAdminRec, nonAdminReq)
		if nonAdminRec.Code != http.StatusForbidden {
			t.Fatalf("%s GET = %d, want 403", name, nonAdminRec.Code)
		}
		if got := nonAdminRec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s Cache-Control = %q, want no-store", name, got)
		}
	}

	// Machine credentials (including lowercase bearer scheme) -> 403 machine_scope_denied with Cache-Control: no-store.
	for name, authHeader := range map[string]string{
		"canonical Bearer chmp_": "Bearer chmp_test.secret",
		"lowercase bearer chmp_": "bearer chmp_test.secret",
		"uppercase BEARER chmp_": "BEARER chmp_test.secret",
	} {
		mReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
		mReq.Header.Set("Authorization", authHeader)
		mRec := httptest.NewRecorder()
		router.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusForbidden || !strings.Contains(mRec.Body.String(), `"machine_scope_denied"`) {
			t.Fatalf("%s GET = %d body=%s, want 403 machine_scope_denied", name, mRec.Code, mRec.Body.String())
		}
		if got := mRec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s Cache-Control = %q, want no-store", name, got)
		}
	}

	// Internal store error -> 500 internal_error without leaking raw error text.
	errRouter := makeRouter(&stubOnboardingSummaryBoundaryAPI{err: errors.New("mysql://secret:pass@10.0.0.5:3306 failed")})
	errReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
	errReq.Header.Set("Authorization", "Bearer "+adminToken)
	errRec := httptest.NewRecorder()
	errRouter.ServeHTTP(errRec, errReq)
	if errRec.Code != http.StatusInternalServerError || !strings.Contains(errRec.Body.String(), `"internal_error"`) {
		t.Fatalf("error GET = %d body=%s, want 500 internal_error", errRec.Code, errRec.Body.String())
	}
	if errRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("error Cache-Control = %q, want no-store", errRec.Header().Get("Cache-Control"))
	}
	if strings.Contains(errRec.Body.String(), "secret") || strings.Contains(errRec.Body.String(), "10.0.0.5") {
		t.Fatalf("error response leaked raw store error: %s", errRec.Body.String())
	}
}
