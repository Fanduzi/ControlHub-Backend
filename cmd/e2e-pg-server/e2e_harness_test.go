package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestE2EHarness_ControlEndpointsAndRecording(t *testing.T) {
	h := newE2EHarness("run-test-1", "http://localhost:3100")
	mux := http.NewServeMux()
	h.registerControlRoutes(mux)

	var ctxCanceled bool
	mux.Handle("/", h.wrapAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxCanceled = r.Context().Err() != nil
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})))

	// Health reflects runId and cancelForwarding.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"runId":"run-test-1"`) || !strings.Contains(rec.Body.String(), `"cancelForwarding":true`) {
		t.Fatalf("unexpected /__health: %d %s", rec.Code, rec.Body.String())
	}

	// Recording /query-workspace captures sanitized OCC metadata without storing SQL.
	req := httptest.NewRequest(http.MethodPut, "/query-workspace", strings.NewReader(`{"expectedVersion":3,"worksheets":[{"sql":"SELECT secret"}]}`))
	req.Header.Set("Authorization", "Bearer tok-1")
	req.Header.Set("Referer", "http://localhost:3100/query")
	mux.ServeHTTP(httptest.NewRecorder(), req)

	recLog := httptest.NewRecorder()
	mux.ServeHTTP(recLog, httptest.NewRequest(http.MethodGet, "/__recorded-requests?path=/query-workspace", nil))
	if strings.Contains(recLog.Body.String(), "SELECT secret") || strings.Contains(recLog.Body.String(), "tok-1") {
		t.Fatalf("recorded request leaked SQL or token: %s", recLog.Body.String())
	}
	var entries []recordedRequest
	if err := json.Unmarshal(recLog.Body.Bytes(), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected entries: err=%v body=%s", err, recLog.Body.String())
	}
	if entries[0].Via != "browser" || entries[0].Status == nil || *entries[0].Status != http.StatusCreated {
		t.Fatalf("unexpected entry metadata: %+v", entries[0])
	}

	// Reset clears recorded entries.
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/__reset-recorded-requests?path=/query-workspace", nil))
	recAfter := httptest.NewRecorder()
	mux.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/__recorded-requests?path=/query-workspace", nil))
	if strings.TrimSpace(recAfter.Body.String()) != "[]" {
		t.Fatalf("expected empty list after reset, got %s", recAfter.Body.String())
	}

	// Negative-control toggle detaches context cancellation.
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/__cancel-forwarding", strings.NewReader(`{"enabled":false}`)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/resources", nil).WithContext(ctx))
	if ctxCanceled {
		t.Fatal("expected WithoutCancel when cancelForwarding is disabled")
	}
}
