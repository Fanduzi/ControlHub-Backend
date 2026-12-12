package opscli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/joho/godotenv"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/consolebff"
)

func parseEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	parsed, err := godotenv.UnmarshalBytes(raw)
	if err != nil {
		t.Fatalf("parse dotenv %s: %v", path, err)
	}
	return parsed
}

func assertMode0600(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("%s permissions = %04o, want 0600", path, perm)
	}
}

func assertEnvPassesProductionConfig(t *testing.T, env map[string]string, expectMetrics bool) {
	t.Helper()
	lookup := func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
	getenv := func(key string) string {
		return env[key]
	}

	cfg, err := config.LoadFromLookup(lookup)
	if err != nil {
		t.Fatalf("config.LoadFromLookup failed on generated env: %v", err)
	}
	if err := config.ValidateJWTSecret(cfg.JWTSecret); err != nil {
		t.Fatalf("ValidateJWTSecret failed: %v", err)
	}
	if len(cfg.JWTSecret) < 48 {
		t.Fatalf("JWT_SECRET length = %d, want >= 48", len(cfg.JWTSecret))
	}
	if len(cfg.CredentialEncryptionKey) != 32 {
		t.Fatalf("CredentialEncryptionKey length = %d, want 32", len(cfg.CredentialEncryptionKey))
	}
	if cfg.MetricsEnabled != expectMetrics {
		t.Fatalf("MetricsEnabled = %v, want %v", cfg.MetricsEnabled, expectMetrics)
	}
	if expectMetrics && len(cfg.MetricsToken) < 64 {
		t.Fatalf("MetricsToken length = %d, want >= 64 hex chars", len(cfg.MetricsToken))
	}
	if !expectMetrics && cfg.MetricsToken != "" {
		t.Fatalf("MetricsToken must be empty when observability disabled")
	}

	bffCfg, err := consolebff.LoadConfig(getenv)
	if err != nil {
		t.Fatalf("consolebff.LoadConfig failed on generated env: %v", err)
	}
	if len(bffCfg.ActiveKey) != 32 {
		t.Fatalf("BFF ActiveKey len = %d, want 32", len(bffCfg.ActiveKey))
	}

	if _, err := NormalizeMySQLDSNForMigrations(cfg.DatabaseDSN); err != nil {
		t.Fatalf("NormalizeMySQLDSNForMigrations failed on generated DATABASE_DSN: %v", err)
	}

	kr, err := ResolveVaultKeyring(getenv)
	if err != nil {
		t.Fatalf("ResolveVaultKeyring failed on generated env: %v", err)
	}
	kr.Close()
}

func TestRunInit_ComposeProduction_ValidatesConfigPermsAndZeroSecretLeak(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer

	cfg, err := ParseInitFlags([]string{
		"--out", dir,
		"--mode", "compose",
		"--console-origin", "https://ops.example.com/",
	}, &stderr)
	if err != nil {
		t.Fatalf("ParseInitFlags: %v (stderr=%s)", err, stderr.String())
	}

	res, err := RunInit(cfg, &stdout)
	if err != nil {
		t.Fatalf("RunInit: %v", err)
	}

	envPath := filepath.Join(dir, ".env")
	tokenPath := filepath.Join(dir, "prometheus-metrics.token")
	if res.EnvFile != envPath || res.MetricsTokenFile != tokenPath || res.SystemdUnitFile != "" {
		t.Fatalf("unexpected InitResult: %+v", res)
	}

	assertMode0600(t, envPath)
	assertMode0600(t, tokenPath)

	env := parseEnvFile(t, envPath)
	assertEnvPassesProductionConfig(t, env, true)

	if env["CONTROLHUB_BFF_CONSOLE_ORIGIN"] != "https://ops.example.com" {
		t.Fatalf("normalized origin = %q, want https://ops.example.com", env["CONTROLHUB_BFF_CONSOLE_ORIGIN"])
	}
	if env["CONTROLHUB_DOMAIN"] != "ops.example.com" {
		t.Fatalf("CONTROLHUB_DOMAIN = %q, want ops.example.com", env["CONTROLHUB_DOMAIN"])
	}
	if env["CONTROLHUB_BFF_SECURE_COOKIES"] != "true" {
		t.Fatalf("CONTROLHUB_BFF_SECURE_COOKIES = %q, want true", env["CONTROLHUB_BFF_SECURE_COOKIES"])
	}
	if !strings.Contains(env["DATABASE_DSN"], env["MYSQL_PASSWORD"]) {
		t.Fatalf("compose DATABASE_DSN must match generated MYSQL_PASSWORD")
	}
	if env["MYSQL_ROOT_PASSWORD"] == "" || env["MYSQL_ROOT_PASSWORD"] == env["MYSQL_PASSWORD"] {
		t.Fatalf("MYSQL_ROOT_PASSWORD must be non-empty and distinct from MYSQL_PASSWORD")
	}
	if env["GRAFANA_ADMIN_PASSWORD"] == "" {
		t.Fatalf("GRAFANA_ADMIN_PASSWORD must be generated when observability enabled")
	}

	tokBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	if strings.TrimSpace(string(tokBytes)) != env["CONTROLHUB_METRICS_TOKEN"] {
		t.Fatalf("prometheus-metrics.token does not match CONTROLHUB_METRICS_TOKEN")
	}

	// Zero secret leakage to stdout or stderr!
	combinedOut := stdout.String() + "\n" + stderr.String()
	for _, secretKey := range []string{
		"JWT_SECRET",
		"CONTROLHUB_BFF_SESSION_KEY",
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY",
		"MYSQL_PASSWORD",
		"MYSQL_ROOT_PASSWORD",
		"CONTROLHUB_METRICS_TOKEN",
		"GRAFANA_ADMIN_PASSWORD",
	} {
		val := env[secretKey]
		if val == "" {
			t.Fatalf("expected non-empty %s", secretKey)
		}
		if strings.Contains(combinedOut, val) {
			t.Fatalf("stdout/stderr leaked %s value!", secretKey)
		}
	}
	for _, wantHint := range []string{"docker compose up -d", "chown 65534:65534", "bootstrap-admin", "doctor --json", "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"} {
		if !strings.Contains(stdout.String(), wantHint) {
			t.Fatalf("stdout missing expected operator guidance %q:\n%s", wantHint, stdout.String())
		}
	}

	assertEnvFileSourcesInPOSIXShell(t, envPath, env["DATABASE_DSN"])
}

func assertEnvFileSourcesInPOSIXShell(t *testing.T, envPath, wantDSN string) {
	t.Helper()
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read %s: %v", envPath, err)
	}
	if !strings.Contains(string(raw), "DATABASE_DSN='"+wantDSN+"'") {
		t.Fatalf("%s must single-quote DATABASE_DSN='...' for safe POSIX sh/systemd/Compose parsing", envPath)
	}
	if runtime.GOOS == "windows" {
		return
	}
	cmd := exec.Command("sh", "-c", `set -a && . "$1" && set +a && printf '%s' "$DATABASE_DSN"`, "_", envPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("POSIX sh failed sourcing %s: %v (output=%q)", envPath, err, string(out))
	}
	if string(out) != wantDSN {
		t.Fatalf("POSIX sh sourced DATABASE_DSN = %q, want %q", string(out), wantDSN)
	}
}

func TestRunInit_RefusesOverwriteWithoutForceAndRotatesWithForce(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer

	cfg := InitConfig{
		OutDir:            dir,
		Mode:              InitModeCompose,
		ConsoleOrigin:     "https://controlhub.example.com",
		Environment:       InitEnvProduction,
		WithObservability: true,
	}
	if _, err := RunInit(cfg, &out); err != nil {
		t.Fatalf("first RunInit: %v", err)
	}
	firstEnv := parseEnvFile(t, filepath.Join(dir, ".env"))

	// Second run without --force MUST fail and keep live encryption keys intact!
	if _, err := RunInit(cfg, &out); err == nil {
		t.Fatal("expected second RunInit without --force to fail")
	}
	afterRefusal := parseEnvFile(t, filepath.Join(dir, ".env"))
	if afterRefusal["CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"] != firstEnv["CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"] {
		t.Fatal("refused RunInit must not modify existing .env")
	}

	// Explicit --force overwrites with fresh CSPRNG secrets.
	cfg.Force = true
	if _, err := RunInit(cfg, &out); err != nil {
		t.Fatalf("RunInit with --force: %v", err)
	}
	secondEnv := parseEnvFile(t, filepath.Join(dir, ".env"))
	if secondEnv["CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"] == firstEnv["CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"] ||
		secondEnv["JWT_SECRET"] == firstEnv["JWT_SECRET"] {
		t.Fatal("expected --force RunInit to generate fresh distinct CSPRNG secrets")
	}
	assertEnvPassesProductionConfig(t, secondEnv, true)
}

func TestRunInit_SystemdAndEnvModesAndNoObservability(t *testing.T) {
	t.Run("systemd mode writes controlhub.env, controlhub.service, and token with 0600", func(t *testing.T) {
		dir := t.TempDir()
		customDSN := "chuser:Super$Secret&Pass99@tcp(10.0.0.15:3306)/controlhub?parseTime=true&charset=utf8mb4"
		var stdout, stderr bytes.Buffer

		cfg, err := ParseInitFlags([]string{
			"--out", dir,
			"--mode", "systemd",
			"--console-origin", "https://vm-ops.example.com",
			"--dsn", customDSN,
		}, &stderr)
		if err != nil {
			t.Fatalf("ParseInitFlags: %v", err)
		}
		res, err := RunInit(cfg, &stdout)
		if err != nil {
			t.Fatalf("RunInit: %v", err)
		}

		assertMode0600(t, res.EnvFile)
		assertMode0600(t, res.SystemdUnitFile)
		assertMode0600(t, res.MetricsTokenFile)

		env := parseEnvFile(t, res.EnvFile)
		assertEnvPassesProductionConfig(t, env, true)
		if env["DATABASE_DSN"] != customDSN {
			t.Fatalf("DATABASE_DSN = %q, want custom DSN", env["DATABASE_DSN"])
		}
		assertEnvFileSourcesInPOSIXShell(t, res.EnvFile, customDSN)
		if strings.Contains(stdout.String(), "Super$Secret&Pass99") {
			t.Fatal("stdout leaked custom DSN password!")
		}
		unitBytes, err := os.ReadFile(res.SystemdUnitFile)
		if err != nil {
			t.Fatalf("read unit: %v", err)
		}
		for _, directive := range []string{
			"User=controlhub",
			"EnvironmentFile=/etc/controlhub/controlhub.env",
			"ExecStartPre=/usr/local/bin/controlhub doctor",
			"ExecStart=/usr/local/bin/controlhub serve",
			"NoNewPrivileges=yes",
			"ProtectSystem=strict",
			"ProtectHome=yes",
			"PrivateTmp=yes",
		} {
			if !strings.Contains(string(unitBytes), directive) {
				t.Fatalf("generated controlhub.service missing %q", directive)
			}
		}
	})

	t.Run("env mode nonproduction http origin without observability", func(t *testing.T) {
		dir := t.TempDir()
		var stdout, stderr bytes.Buffer

		cfg, err := ParseInitFlags([]string{
			"--out", dir,
			"--mode", "env",
			"--environment", "nonproduction",
			"--console-origin", "http://localhost:8080",
			"--with-observability=false",
		}, &stderr)
		if err != nil {
			t.Fatalf("ParseInitFlags: %v", err)
		}
		res, err := RunInit(cfg, &stdout)
		if err != nil {
			t.Fatalf("RunInit: %v", err)
		}
		if res.MetricsTokenFile != "" {
			t.Fatalf("expected no MetricsTokenFile when --with-observability=false, got %q", res.MetricsTokenFile)
		}
		if _, err := os.Stat(filepath.Join(dir, "prometheus-metrics.token")); !os.IsNotExist(err) {
			t.Fatalf("prometheus-metrics.token should not exist when --with-observability=false")
		}
		assertMode0600(t, res.EnvFile)
		env := parseEnvFile(t, res.EnvFile)
		assertEnvPassesProductionConfig(t, env, false)
		if env["CONTROLHUB_BFF_SECURE_COOKIES"] != "false" {
			t.Fatalf("expected nonproduction http origin secure cookies = false, got %q", env["CONTROLHUB_BFF_SECURE_COOKIES"])
		}
	})

	t.Run("compose mode nonproduction http origin preserves scheme and port in CONTROLHUB_DOMAIN", func(t *testing.T) {
		dir := t.TempDir()
		var stdout, stderr bytes.Buffer

		cfg, err := ParseInitFlags([]string{
			"--out", dir,
			"--mode", "compose",
			"--environment", "nonproduction",
			"--console-origin", "http://localhost:8080",
			"--with-observability=false",
		}, &stderr)
		if err != nil {
			t.Fatalf("ParseInitFlags: %v", err)
		}
		res, err := RunInit(cfg, &stdout)
		if err != nil {
			t.Fatalf("RunInit: %v", err)
		}
		env := parseEnvFile(t, res.EnvFile)
		assertEnvPassesProductionConfig(t, env, false)
		if env["CONTROLHUB_DOMAIN"] != "http://localhost:8080" {
			t.Fatalf("CONTROLHUB_DOMAIN = %q, want http://localhost:8080", env["CONTROLHUB_DOMAIN"])
		}
		if env["GRAFANA_ADMIN_PASSWORD"] == "" {
			t.Fatal("compose mode must still populate random GRAFANA_ADMIN_PASSWORD so fail-closed Compose interpolation succeeds")
		}
		assertEnvFileSourcesInPOSIXShell(t, res.EnvFile, env["DATABASE_DSN"])
	})
}

func TestParseInitFlags_RejectsInvalidConsoleOriginAndFlags(t *testing.T) {
	invalidCases := []struct {
		name string
		args []string
	}{
		{"http in production", []string{"--console-origin", "http://controlhub.example.com"}},
		{"userinfo in origin", []string{"--console-origin", "https://admin:pass@controlhub.example.com"}},
		{"query in origin", []string{"--console-origin", "https://controlhub.example.com?a=1"}},
		{"empty query in origin", []string{"--console-origin", "https://controlhub.example.com?"}},
		{"fragment in origin", []string{"--console-origin", "https://controlhub.example.com#section"}},
		{"path in origin", []string{"--console-origin", "https://controlhub.example.com/console"}},
		{"ftp scheme", []string{"--console-origin", "ftp://controlhub.example.com"}},
		{"missing host", []string{"--console-origin", "https://"}},
		{"invalid port", []string{"--console-origin", "https://controlhub.example.com:99999"}},
		{"invalid mode", []string{"--mode", "kubernetes"}},
		{"invalid environment", []string{"--environment", "staging"}},
		{"newline in dsn", []string{"--dsn", "u:p@tcp(127.0.0.1:3306)/db\nEVIL=1"}},
		{"single quote in dsn", []string{"--dsn", "u:p'$(id)@tcp(127.0.0.1:3306)/db"}},
		{"unexpected positional arg", []string{"extra-arg"}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if _, err := ParseInitFlags(tc.args, &stderr); err == nil {
				t.Fatalf("ParseInitFlags(%v) succeeded, want error", tc.args)
			}
		})
	}
}
