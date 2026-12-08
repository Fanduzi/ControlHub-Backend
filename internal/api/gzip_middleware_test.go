package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestGzipMiddlewareCompressesLargeJSONResponses(t *testing.T) {
	payload := `{"items":["` + strings.Repeat("controlhub-resource-", 200) + `"]}`
	h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(payload))
	}))

	req := httptest.NewRequest(http.MethodGet, "/resources", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
	}
	if rec.Body.Len() >= len(payload) {
		t.Fatalf("compressed len %d not smaller than raw len %d", rec.Body.Len(), len(payload))
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	decoded, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if string(decoded) != payload {
		t.Fatalf("decoded body mismatch: len=%d want=%d", len(decoded), len(payload))
	}
}

func TestGzipMiddlewareSkipsSmallNoBodyBinaryAndOptOut(t *testing.T) {
	tests := []struct {
		name           string
		acceptEncoding string
		contentType    string
		status         int
		body           string
	}{
		{"small json", "gzip", "application/json", http.StatusOK, `{"status":"ok"}`},
		{"opt out q=0", "gzip;q=0", "application/json", http.StatusOK, strings.Repeat("a", 4096)},
		{"no accept header", "", "application/json", http.StatusOK, strings.Repeat("a", 4096)},
		{"204 no content", "gzip", "application/json", http.StatusNoContent, ""},
		{"binary octet stream", "gzip", "application/octet-stream", http.StatusOK, strings.Repeat("x", 4096)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if enc := rec.Header().Get("Content-Encoding"); enc != "" {
				t.Fatalf("Content-Encoding = %q, want empty", enc)
			}
			if rec.Body.String() != tc.body {
				t.Fatalf("body mismatch: got len %d want len %d", rec.Body.Len(), len(tc.body))
			}
		})
	}
}

func TestGzipMiddlewareConcurrentPoolSafety(t *testing.T) {
	payload := `{"data":"` + strings.Repeat("0123456789abcdef", 256) + `"}`
	h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				req := httptest.NewRequest(http.MethodGet, "/resources", nil)
				req.Header.Set("Accept-Encoding", "gzip")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Header().Get("Content-Encoding") != "gzip" {
					t.Errorf("expected gzip response")
					return
				}
				gr, err := gzip.NewReader(rec.Body)
				if err != nil {
					t.Errorf("gzip reader: %v", err)
					return
				}
				decoded, err := io.ReadAll(gr)
				_ = gr.Close()
				if err != nil || string(decoded) != payload {
					t.Errorf("decoded mismatch: err=%v len=%d", err, len(decoded))
					return
				}
			}
		}()
	}
	wg.Wait()
}
