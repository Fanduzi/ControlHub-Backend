// Package main provides tests for the ControlHub application entry point
// wiring.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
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

func TestDispatchCommand_SubcommandsAndFailClosedGuards(t *testing.T) {
	t.Run("no args and serve fall through to HTTP server without invoking migrations", func(t *testing.T) {
		migrateCalled := false
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv:     func(string) string { return "" },
			runMigrate: func(context.Context, string, opscli.MigrateAction, io.Writer) error {
				migrateCalled = true
				return nil
			},
		}
		for _, args := range [][]string{nil, {}, {"serve"}} {
			var out, errBuf bytes.Buffer
			handled, code := dispatchCommand(args, &out, &errBuf, runners)
			if handled || code != 0 {
				t.Fatalf("args=%v: handled=%v code=%d, want false/0", args, handled, code)
			}
		}
		if migrateCalled {
			t.Fatal("default/serve startup must never run migrations automatically")
		}
	})

	t.Run("version and help exit 0", func(t *testing.T) {
		runners := cliRunners{}
		for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
			var out, errBuf bytes.Buffer
			handled, code := dispatchCommand(args, &out, &errBuf, runners)
			if !handled || code != 0 || !strings.HasPrefix(out.String(), "controlhub ") {
				t.Fatalf("args=%v: handled=%v code=%d out=%q", args, handled, code, out.String())
			}
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"--help"}, &out, &errBuf, runners)
		if !handled || code != 0 || !strings.Contains(out.String(), "controlhub migrate") {
			t.Fatalf("help: handled=%v code=%d out=%q", handled, code, out.String())
		}
	})

	t.Run("migrate dispatches explicit action only", func(t *testing.T) {
		var gotAction opscli.MigrateAction
		var gotDSN string
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				if k == "DATABASE_DSN" {
					return "u:p@tcp(127.0.0.1:3306)/controlhub"
				}
				return ""
			},
			runMigrate: func(_ context.Context, rawDSN string, action opscli.MigrateAction, out io.Writer) error {
				gotDSN = rawDSN
				gotAction = action
				_, _ = io.WriteString(out, "ok\n")
				return nil
			},
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"migrate", "up"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotAction != opscli.MigrateUp || gotDSN == "" {
			t.Fatalf("migrate up: handled=%v code=%d action=%q dsn=%q err=%q", handled, code, gotAction, gotDSN, errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"migrate", "invalid"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("migrate invalid: handled=%v code=%d, want true/2", handled, code)
		}
	})

	t.Run("bootstrap-admin validates env and invokes runner", func(t *testing.T) {
		var gotCfg opscli.BootstrapAdminConfig
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				switch k {
				case "DATABASE_DSN":
					return "u:p@tcp(127.0.0.1:3306)/controlhub"
				case "BOOTSTRAP_ADMIN_EMAIL":
					return "Ops@Example.com"
				case "BOOTSTRAP_ADMIN_PASSWORD":
					return "strong-pass"
				default:
					return ""
				}
			},
			runBootstrapAdmin: func(_ context.Context, _ string, cfg opscli.BootstrapAdminConfig, out io.Writer) error {
				gotCfg = cfg
				opscli.PrintBootstrapAdminReport(out, cfg.Email, opscli.OutcomeCreated)
				return nil
			},
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"bootstrap-admin"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotCfg.Email != "ops@example.com" {
			t.Fatalf("bootstrap-admin: handled=%v code=%d cfg=%+v err=%q", handled, code, gotCfg, errBuf.String())
		}
	})

	t.Run("unknown command fails closed with exit 2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"migarte"}, &out, &errBuf, cliRunners{})
		if !handled || code != 2 || !strings.Contains(errBuf.String(), "unknown command") {
			t.Fatalf("unknown cmd: handled=%v code=%d err=%q", handled, code, errBuf.String())
		}
	})

	t.Run("healthcheck probes live HTTP endpoint and returns 0 on 200 and 1 on 503", func(t *testing.T) {
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		}))
		defer okSrv.Close()

		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"healthcheck", "--url", okSrv.URL + "/readyz"}, &out, &errBuf, cliRunners{})
		if !handled || code != 0 || strings.TrimSpace(out.String()) != "ready" {
			t.Fatalf("healthcheck 200: handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
		}

		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer failSrv.Close()
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"healthcheck", "--url", failSrv.URL + "/readyz"}, &out, &errBuf, cliRunners{})
		if !handled || code != 1 || !strings.Contains(errBuf.String(), "HTTP 503") {
			t.Fatalf("healthcheck 503: handled=%v code=%d err=%q", handled, code, errBuf.String())
		}
	})

	t.Run("collect health validates flags, env token, and dispatches runner", func(t *testing.T) {
		var gotCfg opscli.CollectHealthConfig
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				if k == "CONTROLHUB_COLLECTOR_TOKEN" {
					return "chmp_cli_test_token"
				}
				return ""
			},
			runCollectHealth: func(_ context.Context, cfg opscli.CollectHealthConfig, out io.Writer) (opscli.CollectHealthSummary, error) {
				gotCfg = cfg
				_, _ = io.WriteString(out, "collect health summary: probed=1 reported=1 healthy=1 warning=0 critical=0 skipped=0 errors=0\n")
				return opscli.CollectHealthSummary{Probed: 1, Reported: 1, Healthy: 1}, nil
			},
		}

		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"collect", "health", "--server-url", "https://ch.internal", "--concurrency", "4", "--dry-run"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotCfg.ServerURL != "https://ch.internal" || gotCfg.Concurrency != 4 || !gotCfg.DryRun || gotCfg.Token != "chmp_cli_test_token" {
			t.Fatalf("collect health ok: handled=%v code=%d cfg=%+v err=%q", handled, code, gotCfg, errBuf.String())
		}

		// Unknown collect target fails with exit 2.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"collect", "unknown"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("collect unknown: handled=%v code=%d, want true/2", handled, code)
		}

		// Raw --token CLI flag is rejected with exit 2.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"collect", "health", "--token", "chmp_secret"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("collect --token: handled=%v code=%d, want true/2", handled, code)
		}

		// Out-of-range concurrency fails with exit 2.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"collect", "health", "--concurrency", "99"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("collect --concurrency 99: handled=%v code=%d, want true/2", handled, code)
		}

		// Missing env token fails with exit 1.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"collect", "health", "--token-env", "UNSET_TOKEN"}, &out, &errBuf, runners)
		if !handled || code != 1 || !strings.Contains(errBuf.String(), "UNSET_TOKEN") {
			t.Fatalf("collect missing env token: handled=%v code=%d err=%q", handled, code, errBuf.String())
		}
	})

	t.Run("vault rewrap validates args, resolves keyring, and invokes runner", func(t *testing.T) {
		var gotPrimaryKeyID string
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				switch k {
				case "DATABASE_DSN":
					return "u:p@tcp(127.0.0.1:3306)/controlhub"
				case "JWT_SECRET":
					return strings.Repeat("s", 32)
				default:
					return ""
				}
			},
			runVaultRewrap: func(_ context.Context, _ string, kr *credvault.Keyring, out io.Writer) error {
				gotPrimaryKeyID = kr.PrimaryKeyID()
				opscli.PrintVaultRewrapReport(out, model.QueryCredentialSecretRewrapResult{
					PrimaryKeyID:   kr.PrimaryKeyID(),
					TotalCount:     3,
					RewrappedCount: 2,
					SkippedCount:   1,
				})
				return nil
			},
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"vault", "rewrap"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotPrimaryKeyID != credvault.DerivedKeyID || !strings.Contains(out.String(), "rewrapped:    2") {
			t.Fatalf("vault rewrap: handled=%v code=%d key=%q out=%q err=%q", handled, code, gotPrimaryKeyID, out.String(), errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"vault", "unknown"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("vault unknown: handled=%v code=%d, want true/2", handled, code)
		}
	})

	t.Run("audit prune enforces safety floor and dispatches flags", func(t *testing.T) {
		var gotOpts opscli.AuditPruneOptions
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				if k == "DATABASE_DSN" {
					return "u:p@tcp(127.0.0.1:3306)/controlhub"
				}
				return ""
			},
			runAuditPrune: func(_ context.Context, _ string, opts opscli.AuditPruneOptions, out io.Writer) error {
				gotOpts = opts
				_, _ = io.WriteString(out, "audit prune ok\n")
				return nil
			},
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"audit", "prune", "--before-days=30", "--batch-size=500", "--dry-run"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotOpts.BeforeDays != 30 || gotOpts.BatchSize != 500 || !gotOpts.DryRun {
			t.Fatalf("audit prune: handled=%v code=%d opts=%+v err=%q", handled, code, gotOpts, errBuf.String())
		}

		// Hard safety floor (< 7 days) rejected with exit 2.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"audit", "prune", "--before-days=6"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("audit prune --before-days=6: handled=%v code=%d, want true/2", handled, code)
		}
	})

	t.Run("reset-mfa validates email flag/env and dispatches runner", func(t *testing.T) {
		var gotEmail string
		runners := cliRunners{
			loadDotEnv: func() error { return nil },
			getenv: func(k string) string {
				switch k {
				case "DATABASE_DSN":
					return "u:p@tcp(127.0.0.1:3306)/controlhub"
				case "RESET_MFA_EMAIL":
					return "EnvUser@Example.COM"
				default:
					return ""
				}
			},
			runResetMFA: func(_ context.Context, _, email string, out io.Writer) error {
				gotEmail = email
				opscli.PrintResetMFAReport(out, opscli.ResetMFAResult{
					Email:                email,
					MFADisabled:          true,
					RecoveryCodesCleared: 8,
					SessionsRevoked:      true,
				})
				return nil
			},
		}
		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"reset-mfa", "--email=Admin@Example.com"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotEmail != "admin@example.com" || !strings.Contains(out.String(), "sessionsRevoked:      true") {
			t.Fatalf("reset-mfa flag: handled=%v code=%d email=%q out=%q err=%q", handled, code, gotEmail, out.String(), errBuf.String())
		}

		// Falls back to RESET_MFA_EMAIL when --email is omitted.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"reset-mfa"}, &out, &errBuf, runners)
		if !handled || code != 0 || gotEmail != "envuser@example.com" {
			t.Fatalf("reset-mfa env fallback: handled=%v code=%d email=%q err=%q", handled, code, gotEmail, errBuf.String())
		}

		// Invalid email fails with exit 2.
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"reset-mfa", "--email=not-an-email"}, &out, &errBuf, runners)
		if !handled || code != 2 {
			t.Fatalf("reset-mfa bad email: handled=%v code=%d, want true/2", handled, code)
		}

		// Missing email and unset env fails with exit 2.
		noEnvRunners := runners
		noEnvRunners.getenv = func(string) string { return "" }
		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"reset-mfa"}, &out, &errBuf, noEnvRunners)
		if !handled || code != 2 {
			t.Fatalf("reset-mfa missing email: handled=%v code=%d, want true/2", handled, code)
		}
	})

	t.Run("doctor exits 0 on ok/warn, 1 on fail, and 2 on invalid args", func(t *testing.T) {
		var gotJSON bool
		makeRunners := func(status opscli.DoctorStatus) cliRunners {
			return cliRunners{
				loadDotEnv: func() error { return nil },
				getenv:     func(string) string { return "" },
				runDoctor: func(_ context.Context, _ func(string) string, opts opscli.DoctorOptions, out io.Writer) (opscli.DoctorReport, error) {
					gotJSON = opts.JSON
					rep := opscli.DoctorReport{
						Status: status,
						Checks: []opscli.DoctorCheck{{Name: "jwt_secret", Status: status, Message: "checked"}},
					}
					return rep, opscli.PrintDoctorReport(out, rep, opts.JSON)
				},
			}
		}

		var out, errBuf bytes.Buffer
		handled, code := dispatchCommand([]string{"doctor", "--json"}, &out, &errBuf, makeRunners(opscli.DoctorWarn))
		if !handled || code != 0 || !gotJSON || !strings.Contains(out.String(), `"status": "warn"`) {
			t.Fatalf("doctor warn json: handled=%v code=%d json=%v out=%q err=%q", handled, code, gotJSON, out.String(), errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"doctor"}, &out, &errBuf, makeRunners(opscli.DoctorFail))
		if !handled || code != 1 || gotJSON || !strings.Contains(out.String(), "[FAIL]") {
			t.Fatalf("doctor fail: handled=%v code=%d out=%q err=%q", handled, code, out.String(), errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		handled, code = dispatchCommand([]string{"doctor", "extra"}, &out, &errBuf, makeRunners(opscli.DoctorOK))
		if !handled || code != 2 {
			t.Fatalf("doctor extra arg: handled=%v code=%d, want true/2", handled, code)
		}
	})
}

func TestBuildOIDCOptionFailClosedAndEnabled(t *testing.T) {
	opt, enabled, err := buildOIDCOption(func(string) string { return "" }, nil, nil)
	if err != nil || enabled || opt != nil {
		t.Fatalf("unset OIDC = (%v, %v, %v), want disabled", opt, enabled, err)
	}
	_, _, err = buildOIDCOption(func(k string) string {
		if k == "CONTROLHUB_OIDC_CLIENT_ID" {
			return "only-client-id"
		}
		return ""
	}, nil, nil)
	if err == nil {
		t.Fatal("partial OIDC env must fail closed")
	}
}

func TestDispatchCollectK8sAndHostSubcommands(t *testing.T) {
	var k8sCalled, hostCalled bool
	runners := cliRunners{
		loadDotEnv: func() error { return nil },
		getenv: func(k string) string {
			if k == opscli.DefaultCollectorTokenEnv {
				return "chmp_cli.secret"
			}
			return ""
		},
		runCollectK8s: func(_ context.Context, cfg opscli.CollectK8sConfig, _ io.Writer) (opscli.DiscoverySubmitSummary, error) {
			k8sCalled = true
			if cfg.Environment != "staging" || !cfg.AutoConfirm || cfg.MaxItems != 250 {
				t.Fatalf("unexpected collect k8s cfg: %+v", cfg)
			}
			return opscli.DiscoverySubmitSummary{Source: "k8s"}, nil
		},
		runCollectHost: func(_ context.Context, cfg opscli.CollectHostConfig, _ io.Writer) (opscli.DiscoverySubmitSummary, error) {
			hostCalled = true
			if cfg.Environment != "prod" || !cfg.DryRun {
				t.Fatalf("unexpected collect host cfg: %+v", cfg)
			}
			return opscli.DiscoverySubmitSummary{Source: "host"}, nil
		},
	}

	var out, errBuf bytes.Buffer
	handled, code := dispatchCommand([]string{"collect", "k8s", "--environment", "staging", "--max-items", "250", "--auto-confirm"}, &out, &errBuf, runners)
	if !handled || code != 0 || !k8sCalled {
		t.Fatalf("collect k8s dispatch: handled=%v code=%d called=%v err=%q", handled, code, k8sCalled, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	handled, code = dispatchCommand([]string{"collect", "host", "--environment", "prod", "--dry-run"}, &out, &errBuf, runners)
	if !handled || code != 0 || !hostCalled {
		t.Fatalf("collect host dispatch: handled=%v code=%d called=%v err=%q", handled, code, hostCalled, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	handled, code = dispatchCommand([]string{"collect", "unknown"}, &out, &errBuf, runners)
	if !handled || code != 2 {
		t.Fatalf("collect unknown dispatch: handled=%v code=%d, want true/2", handled, code)
	}
}

func TestDispatchInitSubcommand(t *testing.T) {
	dir := t.TempDir()
	var out, errBuf bytes.Buffer
	handled, code := dispatchCommand([]string{"init", "--out", dir, "--console-origin", "https://hub.example.com"}, &out, &errBuf, defaultCLIRunners(func(string) string { return "" }))
	if !handled || code != 0 {
		t.Fatalf("init dispatch = (handled=%v, code=%d), err=%q", handled, code, errBuf.String())
	}
	if !strings.Contains(out.String(), "docker compose up -d") {
		t.Fatalf("init output missing next-step hint: %q", out.String())
	}

	// Second run without --force exits 1 (refuses overwrite).
	out.Reset()
	errBuf.Reset()
	handled, code = dispatchCommand([]string{"init", "--out", dir, "--console-origin", "https://hub.example.com"}, &out, &errBuf, defaultCLIRunners(func(string) string { return "" }))
	if !handled || code != 1 {
		t.Fatalf("init overwrite refusal = (handled=%v, code=%d), want (true, 1)", handled, code)
	}

	// Usage error (invalid --console-origin in production) exits 2.
	out.Reset()
	errBuf.Reset()
	handled, code = dispatchCommand([]string{"init", "--out", dir, "--console-origin", "http://insecure.example.com"}, &out, &errBuf, defaultCLIRunners(func(string) string { return "" }))
	if !handled || code != 2 {
		t.Fatalf("init usage error = (handled=%v, code=%d), want (true, 2)", handled, code)
	}
}
