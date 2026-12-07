package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRouterSecurityHeadersAndPinnedDocs(t *testing.T) {
	srv := NewTestServer()

	t.Run("health includes nosniff", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		srv.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
	})

	t.Run("docs pins scalar version and emits defensive headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/docs", nil)
		rec := httptest.NewRecorder()
		srv.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /docs status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("X-Frame-Options = %q, want DENY", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
		}
		if !strings.Contains(rec.Body.String(), "@scalar/api-reference@") {
			t.Fatalf("expected pinned @scalar/api-reference version in /docs HTML")
		}
	})

	t.Run("openapi.yaml emits nosniff and no-referrer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil)
		rec := httptest.NewRecorder()
		srv.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /openapi.yaml status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
		}
	})
}

func TestDecodeJSONBodyRejectsOversizedPayload(t *testing.T) {
	oversized := `{"name":"` + strings.Repeat("a", int(defaultMaxJSONBodyBytes)+128) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/resources", strings.NewReader(oversized))
	var out struct {
		Name string `json:"name"`
	}
	if err := decodeJSONBody(req, &out); err == nil {
		t.Fatal("expected error for JSON body exceeding defaultMaxJSONBodyBytes, got nil")
	}
}
