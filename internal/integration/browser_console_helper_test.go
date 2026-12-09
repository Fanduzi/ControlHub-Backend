//go:build integration

package integration

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/fan/controlhub/internal/consolebff"
)

// newBrowserTestServer starts an httptest.Server for paired Chromium integration
// tests. When the paired frontend checkout has a built Vite SPA (dist/index.html),
// the server wraps apiHandler directly with the Go-embedded Console BFF so the
// test runs in a single Go process without spawning a Node.js server. When no
// built dist/ exists, it falls back to serving apiHandler directly for legacy
// Next.js checkouts.
func newBrowserTestServer(t *testing.T, frontendDir string, apiHandler http.Handler, opts ...consolebff.Option) *httptest.Server {
	t.Helper()
	distDir := filepath.Join(frontendDir, "dist")
	if frontendDir == "" {
		return httptest.NewServer(apiHandler)
	}
	info, err := os.Stat(filepath.Join(distDir, "index.html"))
	if err != nil || info.IsDir() {
		return httptest.NewServer(apiHandler)
	}

	srv := httptest.NewUnstartedServer(nil)
	origin := "http://" + srv.Listener.Addr().String()
	cfg := newTestConsoleBFFConfig(t, origin)
	srv.Config.Handler = consolebff.NewHandler(apiHandler, os.DirFS(distDir), &cfg, opts...)
	srv.Start()
	return srv
}

func tryStartEmbeddedConsoleProxy(t *testing.T, frontendDir, backendURL string) (string, bool) {
	t.Helper()
	distDir := filepath.Join(frontendDir, "dist")
	info, err := os.Stat(filepath.Join(distDir, "index.html"))
	if err != nil || info.IsDir() {
		return "", false
	}
	parsed, err := url.Parse(backendURL)
	if err != nil {
		t.Fatalf("parse backend URL: %v", err)
	}
	proxy := httputil.NewSingleHostReverseProxy(parsed)
	srv := newBrowserTestServer(t, frontendDir, proxy, consolebff.WithDeploymentInvestigationEnabled(true))
	t.Cleanup(srv.Close)
	return srv.URL, true
}

func newTestConsoleBFFConfig(t *testing.T, origin string) consolebff.Config {
	t.Helper()
	for range 8 {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			t.Fatal(err)
		}
		b64 := base64.StdEncoding.EncodeToString(key[:])
		cfg, err := consolebff.LoadConfig(func(k string) string {
			switch k {
			case "CONTROLHUB_ENVIRONMENT":
				return "nonproduction"
			case "CONTROLHUB_BFF_SESSION_KEY":
				return b64
			case "CONTROLHUB_BFF_CONSOLE_ORIGIN":
				return origin
			case "CONTROLHUB_BFF_SECURE_COOKIES":
				return "false"
			default:
				return ""
			}
		})
		if err == nil {
			return cfg
		}
	}
	t.Fatal("failed to generate valid console BFF test config")
	return consolebff.Config{}
}
