package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExportAuditEvents_CSVJSONAndValidation(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	router := NewRouter(deps)

	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	staleAdminToken := mintToken(t, "test-secret", 1, "admin", now.Add(-9*time.Hour))

	// Anonymous -> 401
	anonRec := httptest.NewRecorder()
	router.ServeHTTP(anonRec, httptest.NewRequest(http.MethodGet, "/audit-events/export", nil))
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous export = %d, want 401", anonRec.Code)
	}

	// Editor -> 403
	editorReq := httptest.NewRequest(http.MethodGet, "/audit-events/export", nil)
	editorReq.Header.Set("Authorization", "Bearer "+editorToken)
	editorRec := httptest.NewRecorder()
	router.ServeHTTP(editorRec, editorReq)
	if editorRec.Code != http.StatusForbidden {
		t.Fatalf("editor export = %d, want 403", editorRec.Code)
	}

	// Stale admin (> 8h) -> 401
	deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	freshRouter := NewRouter(deps)
	staleReq := httptest.NewRequest(http.MethodGet, "/audit-events/export", nil)
	staleReq.Header.Set("Authorization", "Bearer "+staleAdminToken)
	staleRec := httptest.NewRecorder()
	freshRouter.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale admin export = %d, want 401", staleRec.Code)
	}

	// Default CSV export -> 200 text/csv attachment with no-store
	csvReq := httptest.NewRequest(http.MethodGet, "/audit-events/export?limit=50", nil)
	csvReq.Header.Set("Authorization", "Bearer "+adminToken)
	csvRec := httptest.NewRecorder()
	freshRouter.ServeHTTP(csvRec, csvReq)
	if csvRec.Code != http.StatusOK {
		t.Fatalf("csv export = %d %s, want 200", csvRec.Code, csvRec.Body.String())
	}
	if !strings.HasPrefix(csvRec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv Content-Type = %q", csvRec.Header().Get("Content-Type"))
	}
	if !strings.Contains(csvRec.Header().Get("Content-Disposition"), ".csv") {
		t.Fatalf("csv Content-Disposition = %q", csvRec.Header().Get("Content-Disposition"))
	}
	if csvRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("csv Cache-Control = %q, want no-store", csvRec.Header().Get("Cache-Control"))
	}
	if !strings.HasPrefix(csvRec.Body.String(), "id,created_at,event_type,result,actor_type,actor_id,actor_name,target_resource_id,changes_json\n") {
		t.Fatalf("unexpected CSV header: %q", csvRec.Body.String())
	}

	// JSON export -> 200 application/json attachment
	jsonReq := httptest.NewRequest(http.MethodGet, "/audit-events/export?format=json&limit=10", nil)
	jsonReq.Header.Set("Authorization", "Bearer "+adminToken)
	jsonRec := httptest.NewRecorder()
	freshRouter.ServeHTTP(jsonRec, jsonReq)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("json export = %d %s, want 200", jsonRec.Code, jsonRec.Body.String())
	}
	if !strings.HasPrefix(jsonRec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("json Content-Type = %q", jsonRec.Header().Get("Content-Type"))
	}
	var payload struct {
		Format        string `json:"format"`
		Limit         int    `json:"limit"`
		ExportedCount int    `json:"exportedCount"`
		TotalMatched  int    `json:"totalMatched"`
		Items         []any  `json:"items"`
	}
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode JSON export: %v", err)
	}
	if payload.Format != "json" || payload.Limit != 10 {
		t.Fatalf("unexpected JSON payload: %+v", payload)
	}

	// Invalid format / limit -> 400 validation_failed
	for _, path := range []string{
		"/audit-events/export?format=xml",
		"/audit-events/export?format=",
		"/audit-events/export?limit=0",
		"/audit-events/export?limit=5001",
		"/audit-events/export?limit=abc",
		"/audit-events/export?targetResourceId=0",
	} {
		badReq := httptest.NewRequest(http.MethodGet, path, nil)
		badReq.Header.Set("Authorization", "Bearer "+adminToken)
		badRec := httptest.NewRecorder()
		freshRouter.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400; body=%s", path, badRec.Code, badRec.Body.String())
		}
	}
}
