package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var topologyPathPattern = regexp.MustCompile(`^/resources/[^/]+/topology$`)

type recordedRequest struct {
	Pathname        string            `json:"pathname"`
	Search          string            `json:"search"`
	SearchParams    map[string]string `json:"searchParams"`
	Method          string            `json:"method"`
	At              int64             `json:"at"`
	Sender          string            `json:"sender,omitempty"`
	Via             string            `json:"via,omitempty"`
	ExpectedVersion any               `json:"expectedVersion,omitempty"`
	WorksheetCount  any               `json:"worksheetCount,omitempty"`
	Status          *int              `json:"status,omitempty"`
}

// e2eHarness provides the TEST/CI-ONLY diagnostics and negative-control toggle
// previously hosted by the standalone Playwright api-proxy.mjs process.
// It is wired exclusively in cmd/e2e-pg-server (never in cmd/server).
type e2eHarness struct {
	runID            string
	targetOrigin     string
	cancelForwarding atomic.Bool

	mu       sync.Mutex
	recorded map[string][]recordedRequest
}

func newE2EHarness(runID, targetOrigin string) *e2eHarness {
	h := &e2eHarness{
		runID:        runID,
		targetOrigin: targetOrigin,
		recorded:     make(map[string][]recordedRequest),
	}
	h.cancelForwarding.Store(true)
	return h
}

func (h *e2eHarness) registerControlRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/__health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":               true,
			"kind":             "controlhub-e2e-pg-fixture",
			"runId":            h.runID,
			"target":           h.targetOrigin,
			"cancelForwarding": h.cancelForwarding.Load(),
		})
	})

	mux.HandleFunc("/__cancel-forwarding", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var payload struct {
				Enabled *bool `json:"enabled"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&payload)
			enabled := true
			if payload.Enabled != nil {
				enabled = *payload.Enabled
			}
			h.cancelForwarding.Store(enabled)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":                      true,
				"cancelForwardingEnabled": enabled,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cancelForwardingEnabled": h.cancelForwarding.Load(),
		})
	})

	mux.HandleFunc("/__recorded-requests", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("path")
		h.mu.Lock()
		items := append([]recordedRequest(nil), h.recorded[key]...)
		h.mu.Unlock()
		if items == nil {
			items = []recordedRequest{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(items)
	})

	mux.HandleFunc("/__reset-recorded-requests", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("path")
		if key != "" {
			h.mu.Lock()
			h.recorded[key] = []recordedRequest{}
			h.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
}

func (h *e2eHarness) wrapAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.cancelForwarding.Load() {
			r = r.WithContext(context.WithoutCancel(r.Context()))
		}

		recordKey := recordKeyForPath(r.URL.Path)
		if recordKey == "" {
			next.ServeHTTP(w, r)
			return
		}

		search := ""
		if r.URL.RawQuery != "" {
			search = "?" + r.URL.RawQuery
		}
		params := make(map[string]string, len(r.URL.Query()))
		for k, vals := range r.URL.Query() {
			if len(vals) > 0 {
				params[k] = vals[0]
			}
		}

		entry := recordedRequest{
			Pathname:     r.URL.Path,
			Search:       search,
			SearchParams: params,
			Method:       r.Method,
			At:           time.Now().UnixMilli(),
		}

		if recordKey == "/query-workspace" {
			entry.Sender = stableAuthHash(r.Header.Get("Authorization"))
			if strings.Contains(r.Header.Get("Referer"), "http://") || strings.Contains(r.Header.Get("Referer"), "https://") {
				entry.Via = "browser"
			} else {
				entry.Via = "node"
			}
			if r.Body != nil && r.Body != http.NoBody {
				bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
				if err == nil {
					r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					var parsed map[string]any
					if json.Unmarshal(bodyBytes, &parsed) == nil {
						if ev, ok := parsed["expectedVersion"]; ok {
							entry.ExpectedVersion = ev
						}
						if ws, ok := parsed["worksheets"].([]any); ok {
							entry.WorksheetCount = len(ws)
						}
					}
				}
			}
		}

		h.mu.Lock()
		idx := len(h.recorded[recordKey])
		h.recorded[recordKey] = append(h.recorded[recordKey], entry)
		h.mu.Unlock()

		sw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		if recordKey == "/query-workspace" {
			code := sw.status
			h.mu.Lock()
			if idx < len(h.recorded[recordKey]) && h.recorded[recordKey][idx].Status == nil {
				h.recorded[recordKey][idx].Status = &code
			}
			h.mu.Unlock()
		}
	})
}

func recordKeyForPath(p string) string {
	switch p {
	case "/resources", "/audit-events", "/query-workspace":
		return p
	default:
		if topologyPathPattern.MatchString(p) {
			return "/resources/*/topology"
		}
		return ""
	}
}

func stableAuthHash(auth string) string {
	var hash int32
	for _, r := range auth {
		hash = hash*31 + r
	}
	return "s" + strconv.FormatUint(uint64(uint32(hash)), 36)
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
