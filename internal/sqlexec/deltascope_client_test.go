package sqlexec

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

func TestDeltaScopeClient_ContractAndGuards(t *testing.T) {
	// 1. Unconfigured returns not_configured cleanly.
	unconf := NewDeltaScopeClient(DeltaScopeClientConfig{})
	res := unconf.Audit(context.Background(), "UPDATE t SET a = 1 WHERE id = 1", "mysql", "app", "8.0.40")
	if res == nil || res.Status != "not_configured" {
		t.Fatalf("expected not_configured, got %+v", res)
	}

	// 2. Configured mock server verifying exact DeltaScope HTTP contract.
	var gotHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audit" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotHeader = r.Header.Get("X-API-Key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"verdict":  "review",
			"coverage": map[string]any{"status": "complete"},
			"summary":  map[string]any{"statements": 1, "blockers": 0, "warnings": 1, "notices": 0},
			"statements": []map[string]any{{
				"index": 0,
				"findings": []map[string]any{{
					"rule_id":    "dml.update.review",
					"level":      "warning",
					"message":    "Review row impact",
					"suggestion": "Keep PK bounded",
				}},
			}},
		})
	}))
	defer srv.Close()

	cli := NewDeltaScopeClient(DeltaScopeClientConfig{
		BaseURL:      srv.URL,
		Preset:       "safety",
		Timeout:      2 * time.Second,
		APIToken:     "ds-test-key",
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	})
	audit := cli.Audit(context.Background(), "UPDATE t SET a = 1 WHERE id = 1", "mysql", "app", "8.0.40-0ubuntu0.22.04.1")
	if gotHeader != "ds-test-key" {
		t.Fatalf("X-API-Key = %q, want ds-test-key", gotHeader)
	}
	if gotBody["dialect"] != "mysql" || gotBody["preset"] != "safety" || gotBody["target_version"] != "8.0.40" {
		t.Fatalf("unexpected request body: %#v", gotBody)
	}
	if audit.Status != "audited" || audit.Verdict != "review" || audit.Summary == nil || audit.Summary.Warnings != 1 || len(audit.Findings) != 1 {
		t.Fatalf("unexpected audit response: %+v", audit)
	}

	// 3. Rejects redirects (fail closed).
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/v1/audit", http.StatusFound)
	}))
	defer redirSrv.Close()
	redirCli := NewDeltaScopeClient(DeltaScopeClientConfig{
		BaseURL: redirSrv.URL,
		SSRF:    netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	})
	redirAudit := redirCli.Audit(context.Background(), "UPDATE t SET a = 1 WHERE id = 1", "mysql", "app", "8.0.40")
	if redirAudit.Status != "unreachable" {
		t.Fatalf("redirect must not be followed; got %+v", redirAudit)
	}

	// 4. Production blocks HTTP & loopback before dial.
	prodCli := NewDeltaScopeClient(DeltaScopeClientConfig{
		BaseURL:      srv.URL,
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: false, AllowLoopbackForTests: false},
	})
	prodAudit := prodCli.Audit(context.Background(), "UPDATE t SET a = 1 WHERE id = 1", "mysql", "app", "8.0.40")
	if prodAudit.Status != "denied" {
		t.Fatalf("expected denied in production for HTTP loopback, got %+v", prodAudit)
	}
}
