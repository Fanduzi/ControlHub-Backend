package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func startLoopbackTCPListener(t *testing.T) (port int, cleanup func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback tcp: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return tcpAddr.Port, func() { _ = ln.Close() }
}

func closedLoopbackTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate closed port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestParseCollectHealthFlags_ValidationAndEnvOnlyAuth(t *testing.T) {
	secret := "chmp_test_secret_do_not_leak"
	env := map[string]string{
		"CONTROLHUB_SERVER_URL":      "https://controlhub.internal:8443/",
		"CONTROLHUB_COLLECTOR_TOKEN": secret,
		"CUSTOM_TOKEN":               "chmp_custom_token",
	}
	getenv := func(k string) string { return env[k] }

	t.Run("defaults from env and trims trailing slash", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, err := ParseCollectHealthFlags(nil, getenv, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ServerURL != "https://controlhub.internal:8443" {
			t.Fatalf("ServerURL = %q", cfg.ServerURL)
		}
		if cfg.TokenEnv != DefaultCollectorTokenEnv || cfg.Token != secret {
			t.Fatalf("unexpected token resolution: env=%q token=%q", cfg.TokenEnv, cfg.Token)
		}
		if cfg.Timeout != DefaultCollectorTimeout || cfg.Concurrency != DefaultCollectorConcurrency || cfg.DryRun {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("fallback server URL and custom flags", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, err := ParseCollectHealthFlags(
			[]string{"--token-env", "CUSTOM_TOKEN", "--environment", "prod", "--timeout", "1500ms", "--concurrency", "4", "--dry-run"},
			func(k string) string {
				if k == "CUSTOM_TOKEN" {
					return "chmp_custom_token"
				}
				return ""
			},
			&errBuf,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ServerURL != DefaultCollectorServerURL {
			t.Fatalf("ServerURL = %q, want %q", cfg.ServerURL, DefaultCollectorServerURL)
		}
		if cfg.Token != "chmp_custom_token" || cfg.Environment != "prod" || cfg.Timeout != 1500*time.Millisecond || cfg.Concurrency != 4 || !cfg.DryRun {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
	})

	t.Run("rejects raw --token CLI flag and invalid bounds as usage errors", func(t *testing.T) {
		cases := [][]string{
			{"--token", "chmp_raw_should_fail"},
			{"--concurrency", "0"},
			{"--concurrency", "33"},
			{"--timeout", "0s"},
			{"--timeout", "-1s"},
			{"--server-url", "ftp://invalid.local"},
			{"--server-url", "http://user:pass@controlhub.internal"},
			{"--token-env", "chmp_not-an-env-var"},
			{"--token-env", "BAD=NAME"},
			{"extra-positional"},
		}
		for _, args := range cases {
			var errBuf bytes.Buffer
			_, err := ParseCollectHealthFlags(args, getenv, &errBuf)
			if err == nil {
				t.Fatalf("args=%v: expected error", args)
			}
			var usageErr *CollectHealthUsageError
			if !errors.As(err, &usageErr) {
				t.Fatalf("args=%v: expected CollectHealthUsageError, got %T (%v)", args, err, err)
			}
		}
	})

	t.Run("missing bearer token env returns runtime error without usage type", func(t *testing.T) {
		var errBuf bytes.Buffer
		_, err := ParseCollectHealthFlags([]string{"--token-env", "MISSING_COLLECTOR_TOKEN"}, getenv, &errBuf)
		if err == nil {
			t.Fatal("expected error when token env var is unset")
		}
		var usageErr *CollectHealthUsageError
		if errors.As(err, &usageErr) {
			t.Fatalf("expected non-usage error for missing token env, got %T", err)
		}
		if !strings.Contains(err.Error(), "MISSING_COLLECTOR_TOKEN") {
			t.Fatalf("error should name missing env var, got %q", err.Error())
		}
	})
}

func TestRunCollectHealth_EndToEndLoopbackDiscoveryProbeAndStrictReport(t *testing.T) {
	openPort, closeOpen := startLoopbackTCPListener(t)
	defer closeOpen()
	closedPort := closedLoopbackTCPPort(t)

	const bearerToken = "chmp_live_collector_secret_987654"
	archivedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		posted         = make(map[uint64]model.HealthObservation)
		profileLookups = make(map[uint64]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+bearerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/resources":
			types := r.URL.Query()["resourceType"]
			if len(types) == 0 || types[0] != "database_instance" {
				t.Errorf("unexpected resourceType query: %q", r.URL.RawQuery)
			}
			page := r.URL.Query().Get("page")
			w.Header().Set("Content-Type", "application/json")
			if page == "" || page == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []model.Resource{
						{ID: 1, ResourceType: model.ResourceTypeDatabaseInstance, Name: "mysql-open-01", EnvironmentID: 1},
						{ID: 2, ResourceType: model.ResourceTypeDatabaseInstance, Name: "pg-closed-02", EnvironmentID: 1},
					},
					"pageInfo": model.PageInfo{Page: 1, PageSize: 200, TotalItems: 4, TotalPages: 2, HasNextPage: true},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.Resource{
					{ID: 3, ResourceType: model.ResourceTypeDatabaseInstance, Name: "db-incomplete-03", EnvironmentID: 1},
					{ID: 4, ResourceType: model.ResourceTypeDatabaseInstance, Name: "db-archived-04", EnvironmentID: 1, ArchivedAt: &archivedAt},
				},
				"pageInfo": model.PageInfo{Page: 2, PageSize: 200, TotalItems: 4, TotalPages: 2, HasNextPage: false, HasPreviousPage: true},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/resources/") && strings.HasSuffix(r.URL.Path, "/profile"):
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/resources/"), "/profile")
			id, _ := strconv.ParseUint(trimmed, 10, 64)
			mu.Lock()
			profileLookups[id]++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch id {
			case 1:
				_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
					ResourceID:   1,
					ResourceType: model.ResourceTypeDatabaseInstance,
					Profile:      map[string]any{"engine": "mysql", "host": "127.0.0.1", "port": openPort},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
					ResourceID:   2,
					ResourceType: model.ResourceTypeDatabaseInstance,
					Profile:      map[string]any{"engine": "postgresql", "host": "127.0.0.1", "port": closedPort},
				})
			case 3:
				_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
					ResourceID:   3,
					ResourceType: model.ResourceTypeDatabaseInstance,
					Profile:      map[string]any{"engine": "mysql"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/resources/") && strings.HasSuffix(r.URL.Path, "/health-observations"):
			trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/resources/"), "/health-observations")
			id, _ := strconv.ParseUint(trimmed, 10, 64)
			// Match ControlHub API strict decoding (DisallowUnknownFields).
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			var obs model.HealthObservation
			if err := dec.Decode(&obs); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := obs.Status.Validate(); err != nil || obs.ObservedAt.IsZero() || strings.TrimSpace(obs.Observer) == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			posted[id] = obs
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	summary, err := RunCollectHealth(context.Background(), CollectHealthConfig{
		ServerURL:             srv.URL,
		Token:                 bearerToken,
		Timeout:               2 * time.Second,
		Concurrency:           4,
		allowLoopbackForTests: true,
	}, &out)
	if err != nil {
		t.Fatalf("RunCollectHealth unexpected error: %v\noutput:\n%s", err, out.String())
	}

	if summary.Discovered != 3 || summary.Probed != 2 || summary.Reported != 2 ||
		summary.Healthy != 1 || summary.Warning != 0 || summary.Critical != 1 ||
		summary.SkippedIncomplete != 1 || summary.Errors != 0 {
		t.Fatalf("unexpected summary: %+v\noutput:\n%s", summary, out.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if profileLookups[4] != 0 {
		t.Fatalf("archived resource 4 must never be profiled or probed")
	}
	if posted[1].Status != model.HealthStatusHealthy {
		t.Fatalf("resource 1 posted status = %q, want healthy", posted[1].Status)
	}
	if posted[2].Status != model.HealthStatusCritical {
		t.Fatalf("resource 2 posted status = %q, want critical", posted[2].Status)
	}
	if strings.Contains(out.String(), bearerToken) {
		t.Fatalf("stdout leaked bearer token:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "collect health summary: probed=2 reported=2 healthy=1 warning=0 critical=1 skipped=1 errors=0") {
		t.Fatalf("missing expected summary line in output:\n%s", out.String())
	}
}

func TestRunCollectHealth_DryRunEnvironmentFilterAndWarningClassification(t *testing.T) {
	const bearerToken = "chmp_dry_run_secret"
	postCalls := 0
	var gotEnvQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bearerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/environments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.Environment{
					{ID: 1, Name: "Production", Slug: "prod"},
					{ID: 2, Name: "Staging", Slug: "staging"},
				},
			})
		case "/resources":
			gotEnvQuery = r.URL.Query().Get("environmentId")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.Resource{
					{ID: 10, ResourceType: model.ResourceTypeDatabaseInstance, Name: "slow-mysql-01", EnvironmentID: 2},
					{ID: 11, ResourceType: model.ResourceTypeDatabaseInstance, Name: "prod-ignored-01", EnvironmentID: 1},
				},
				"pageInfo": model.PageInfo{Page: 1, PageSize: 200, TotalItems: 2, TotalPages: 1},
			})
		case "/resources/10/profile":
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID:   10,
				ResourceType: model.ResourceTypeDatabaseInstance,
				Profile:      map[string]any{"host": "10.0.0.10", "port": 3306},
			})
		case "/resources/10/health-observations":
			postCalls++
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	summary, err := RunCollectHealth(context.Background(), CollectHealthConfig{
		ServerURL:   srv.URL,
		Token:       bearerToken,
		Environment: "STAGING",
		Timeout:     1 * time.Second,
		Concurrency: 2,
		DryRun:      true,
		DialTCP: func(_ context.Context, addr string, _ time.Duration) (time.Duration, error) {
			if addr != "10.0.0.10:3306" {
				t.Errorf("unexpected dial addr: %q", addr)
			}
			return 750 * time.Millisecond, nil
		},
	}, &out)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotEnvQuery != "2" {
		t.Fatalf("environmentId query = %q, want 2", gotEnvQuery)
	}
	if postCalls != 0 {
		t.Fatalf("dry-run must never POST health observations, got %d calls", postCalls)
	}
	if summary.Probed != 1 || summary.Warning != 1 || summary.Reported != 0 || summary.Errors != 0 {
		t.Fatalf("unexpected dry-run summary: %+v", summary)
	}
	if !strings.Contains(out.String(), "[dry-run]") || !strings.Contains(out.String(), "status=warning") {
		t.Fatalf("unexpected dry-run output:\n%s", out.String())
	}
}

func TestRunCollectHealth_FailureModes(t *testing.T) {
	t.Run("discovery unauthorized fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		_, err := RunCollectHealth(context.Background(), CollectHealthConfig{
			ServerURL: srv.URL,
			Token:     "chmp_bad",
			Timeout:   time.Second,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("expected HTTP 401 discovery error, got %v", err)
		}
	})

	t.Run("unknown environment fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.Environment{{ID: 1, Name: "Production", Slug: "prod"}},
			})
		}))
		defer srv.Close()

		_, err := RunCollectHealth(context.Background(), CollectHealthConfig{
			ServerURL:   srv.URL,
			Token:       "chmp_ok",
			Environment: "nonexistent",
			Timeout:     time.Second,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected environment not found error, got %v", err)
		}
	})

	t.Run("all report POST failures return non-zero error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/resources":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":    []model.Resource{{ID: 5, ResourceType: model.ResourceTypeDatabaseInstance, Name: "db-5"}},
					"pageInfo": model.PageInfo{Page: 1, PageSize: 200, TotalItems: 1, TotalPages: 1},
				})
			case "/resources/5/profile":
				_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
					ResourceID:   5,
					ResourceType: model.ResourceTypeDatabaseInstance,
					Profile:      map[string]any{"host": "10.0.0.5", "port": 3306},
				})
			case "/resources/5/health-observations":
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		var out bytes.Buffer
		summary, err := RunCollectHealth(context.Background(), CollectHealthConfig{
			ServerURL: srv.URL,
			Token:     "chmp_no_health_write",
			Timeout:   time.Second,
			DialTCP: func(context.Context, string, time.Duration) (time.Duration, error) {
				return 5 * time.Millisecond, nil
			},
		}, &out)
		if err == nil {
			t.Fatalf("expected error when all report POSTs fail; summary=%+v", summary)
		}
		if summary.Probed != 1 || summary.Reported != 0 || summary.Errors != 1 {
			t.Fatalf("unexpected summary: %+v", summary)
		}
		if strings.Contains(err.Error(), "chmp_no_health_write") || strings.Contains(out.String(), "chmp_no_health_write") {
			t.Fatalf("token leaked in error/output")
		}
	})

	t.Run("probe classification handles timeout and boundary latency", func(t *testing.T) {
		status, msg := classifyTCPProbe(500*time.Millisecond, nil, time.Second)
		if status != model.HealthStatusHealthy || !strings.Contains(msg, "tcp probe ok") {
			t.Fatalf("exact half timeout: got (%q, %q)", status, msg)
		}
		status, msg = classifyTCPProbe(501*time.Millisecond, nil, time.Second)
		if status != model.HealthStatusWarning || !strings.Contains(msg, "tcp probe slow") {
			t.Fatalf("over half timeout: got (%q, %q)", status, msg)
		}
		status, msg = classifyTCPProbe(time.Second, context.DeadlineExceeded, time.Second)
		if status != model.HealthStatusCritical || msg != "tcp probe failed: timeout" {
			t.Fatalf("timeout error: got (%q, %q)", status, msg)
		}
	})
}
