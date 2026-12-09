package metrics

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type fakeDBStats struct {
	stats sql.DBStats
}

func (f fakeDBStats) Stats() sql.DBStats { return f.stats }

func TestRegistryPrometheusExpositionAndBoundedLabels(t *testing.T) {
	reg := NewRegistry("v0.6.0").
		WithDBStats(fakeDBStats{stats: sql.DBStats{
			OpenConnections: 7,
			InUse:           2,
			Idle:            5,
			WaitCount:       3,
			WaitDuration:    150 * time.Millisecond,
		}}).
		WithAuditCounters(
			func() int64 { return 1 },
			func() int64 { return 4 },
			func() int64 { return 2 },
		)

	r := chi.NewRouter()
	r.Use(reg.Middleware)
	r.Get("/resources/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/metrics", reg.Handler(""))

	// Hit concrete resource IDs — metric labels must record the route pattern,
	// never raw path segments or IDs.
	for _, path := range []string{"/resources/42", "/resources/999"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, rec.Code)
		}
	}

	// Unmatched route collapses to route="unmatched".
	rec404 := httptest.NewRecorder()
	r.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/secret-unmatched-98765", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unmatched status = %d", rec404.Code)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	body := rec.Body.String()

	for _, want := range []string{
		`controlhub_build_info{version="v0.6.0"} 1`,
		`controlhub_db_open_connections 7`,
		`controlhub_db_in_use_connections 2`,
		`controlhub_db_idle_connections 5`,
		`controlhub_db_wait_count_total 3`,
		`controlhub_auth_audit_persistence_failures_total 1`,
		`controlhub_auth_audit_suppressed_rejections_total 4`,
		`controlhub_query_evidence_persistence_failures_total 2`,
		`controlhub_http_requests_total{method="GET",route="/resources/{id}",status_class="2xx"} 2`,
		`controlhub_http_requests_total{method="GET",route="unmatched",status_class="4xx"} 1`,
		`controlhub_http_request_duration_seconds_count{method="GET",route="/resources/{id}"} 2`,
		`controlhub_http_request_duration_seconds_bucket{method="GET",route="/resources/{id}",le="+Inf"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nbody:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{"/resources/42", "/resources/999", "secret-unmatched-98765", `route="/metrics"`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("metrics output leaked unbounded/excluded label %q", forbidden)
		}
	}
}

func TestRegistryHandlerBearerProtection(t *testing.T) {
	reg := NewRegistry("v0.6.0")
	h := reg.Handler("scrape-secret-token")

	// Missing Authorization -> 401
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", rec.Code)
	}

	// Wrong token -> 401
	reqBad := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong-token")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", recBad.Code)
	}

	// Matching token -> 200
	reqOK := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reqOK.Header.Set("Authorization", "Bearer scrape-secret-token")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid bearer status = %d, want 200", recOK.Code)
	}
}
