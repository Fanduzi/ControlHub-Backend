package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A successful status line may arrive before the connection carrying the
// result fails. In either case a second Execute could duplicate work.
func TestExecuteInterruptedResponseBody(t *testing.T) {
	for _, mode := range []string{"short body", "body timeout"} {
		t.Run(mode, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"items":[{"resourceId":7,"displayName":"Orders","engine":"mysql"}]}`))
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Length", "256")
				_, _ = w.Write([]byte(`{"rows":[`))
				w.(http.Flusher).Flush()
				if mode == "body timeout" {
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			up, err := newUpstream(server.URL, "chmp_body_fixture", true)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			result, _, err := up.runQuery(ctx, nil, queryInput{TargetID: 7, Statement: "SELECT id FROM orders"})
			if result != nil || err == nil || !strings.Contains(err.Error(), "query outcome unconfirmed; no retry was submitted") || posts.Load() != 1 {
				t.Fatalf("interrupted body: result present=%t error=%v POST count=%d", result != nil, err, posts.Load())
			}
		})
	}
}
