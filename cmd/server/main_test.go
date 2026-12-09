// Package main provides tests for the ControlHub application entry point
// wiring.
package main

import (
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/serverboot"
)

// TestBuildDependencies_WiresResourceAndProfileServices pins the production
// dependency wiring: the ResourceService (which handles create-with-profile
// atomically through its repository) and the ProfileService (which backs the
// PUT/PATCH/DELETE profile endpoints) must both be present in the router
// dependencies.
func TestBuildDependencies_WiresResourceAndProfileServices(t *testing.T) {
	deps, _ := serverboot.Build(nil, config.Config{JWTSecret: strings.Repeat("a", 32)})
	if deps.ResourceService == nil {
		t.Fatal("ResourceService is nil")
	}
	if deps.ProfileService == nil {
		t.Fatal("ProfileService is nil")
	}
	if deps.QueryWorkspaceService == nil {
		t.Fatal("QueryWorkspaceService is nil")
	}
	if deps.QueryExecutionStatementService == nil {
		t.Fatal("QueryExecutionStatementService is nil")
	}
}

func TestBuildHTTPHandler_ConsoleHostingModes(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	rawKey, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	validEnv := func(k string) string {
		switch k {
		case "CONTROLHUB_ENVIRONMENT":
			return "nonproduction"
		case "CONTROLHUB_BFF_SESSION_KEY":
			return base64.StdEncoding.EncodeToString(rawKey)
		case "CONTROLHUB_BFF_CONSOLE_ORIGIN":
			return "http://localhost:8080"
		case "CONTROLHUB_BFF_SECURE_COOKIES":
			return "false"
		default:
			return ""
		}
	}

	t.Run("API-only when neither consoleDir nor embeddedFS is configured", func(t *testing.T) {
		h, hosted, err := buildHTTPHandler(api, "", nil, func(string) string { return "" })
		if err != nil || hosted {
			t.Fatalf("hosted=%v err=%v", hosted, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d", rec.Code)
		}
	})

	t.Run("fails closed when console assets lack index.html or BFF env is invalid", func(t *testing.T) {
		if _, _, err := buildHTTPHandler(api, "", fstest.MapFS{}, validEnv); err == nil {
			t.Fatal("expected error when index.html is missing")
		}
		goodFS := fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}}
		if _, _, err := buildHTTPHandler(api, "", goodFS, func(string) string { return "" }); err == nil {
			t.Fatal("expected error when BFF config is missing")
		}
	})

	t.Run("wraps router with Console BFF when embeddedFS and BFF config are valid", func(t *testing.T) {
		goodFS := fstest.MapFS{"index.html": {Data: []byte("<html>spa</html>")}}
		h, hosted, err := buildHTTPHandler(api, "", goodFS, validEnv)
		if err != nil || !hosted {
			t.Fatalf("hosted=%v err=%v", hosted, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<html>spa</html>") {
			t.Fatalf("login page status=%d body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("real api.NewRouter preserves direct /health and disambiguates /resources", func(t *testing.T) {
		deps, _ := serverboot.Build(nil, config.Config{JWTSecret: strings.Repeat("a", 32)})
		goodFS := fstest.MapFS{"index.html": {Data: []byte("<html>real-spa</html>")}}
		h, hosted, err := buildHTTPHandler(apiRouterForTest(deps), "", goodFS, validEnv)
		if err != nil || !hosted {
			t.Fatalf("hosted=%v err=%v", hosted, err)
		}

		// Direct /health hits api.NewRouter even with Accept: text/html.
		reqHealth := httptest.NewRequest(http.MethodGet, "/health", nil)
		reqHealth.Header.Set("Accept", "text/html")
		recHealth := httptest.NewRecorder()
		h.ServeHTTP(recHealth, reqHealth)
		if recHealth.Code != http.StatusOK || !strings.Contains(recHealth.Body.String(), `"ok"`) {
			t.Fatalf("/health failed: %d %s", recHealth.Code, recHealth.Body.String())
		}

		// Programmatic GET /resources hits api.NewRouter (401 JSON).
		reqAPI := httptest.NewRequest(http.MethodGet, "/resources", nil)
		reqAPI.Header.Set("Accept", "application/json")
		recAPI := httptest.NewRecorder()
		h.ServeHTTP(recAPI, reqAPI)
		if recAPI.Code != http.StatusUnauthorized {
			t.Fatalf("JSON GET /resources got %d, want 401", recAPI.Code)
		}

		// Browser navigation GET /resources hits Console page gate (307 -> /login?from=%2Fresources).
		reqNav := httptest.NewRequest(http.MethodGet, "/resources", nil)
		reqNav.Header.Set("Accept", "text/html,application/xhtml+xml")
		recNav := httptest.NewRecorder()
		h.ServeHTTP(recNav, reqNav)
		if recNav.Code != http.StatusTemporaryRedirect || !strings.HasPrefix(recNav.Header().Get("Location"), "/login?from=%2Fresources") {
			t.Fatalf("HTML GET /resources got %d loc=%q", recNav.Code, recNav.Header().Get("Location"))
		}
	})
}

func apiRouterForTest(deps api.Dependencies) http.Handler {
	return api.NewRouter(deps)
}
