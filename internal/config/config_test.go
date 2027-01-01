// Package config tests validate configuration loading behavior.
package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/version"
)

func TestLoadDotEnvLoadsMissingValuesWithoutOverridingExistingEnv(t *testing.T) {
	t.Setenv("DATABASE_DSN", "env-dsn")
	unsetEnv(t, "JWT_SECRET")
	unsetEnv(t, "APP_PORT")

	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")

	if err := os.WriteFile(envFile, []byte("DATABASE_DSN=file-dsn\nJWT_SECRET=file-secret\nAPP_PORT=9090\n"), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	if err := LoadDotEnv(envFile); err != nil {
		t.Fatalf("load dot env: %v", err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}

	if cfg.DatabaseDSN != "env-dsn" {
		t.Fatalf("expected DATABASE_DSN from exported env, got %q", cfg.DatabaseDSN)
	}

	if cfg.JWTSecret != "file-secret" {
		t.Fatalf("expected JWT_SECRET from .env, got %q", cfg.JWTSecret)
	}

	if cfg.Port != "9090" {
		t.Fatalf("expected APP_PORT from .env, got %q", cfg.Port)
	}
}

func TestLoadDotEnvIgnoresMissingFile(t *testing.T) {
	if err := LoadDotEnv(filepath.Join(t.TempDir(), ".env")); err != nil {
		t.Fatalf("expected missing .env to be ignored, got %v", err)
	}
}

func TestValidateJWTSecret_RejectsBlankAndWhitespaceOnly(t *testing.T) {
	for _, secret := range []string{"", "   ", "\t", "\n", " \t\n "} {
		if err := ValidateJWTSecret(secret); err == nil {
			t.Errorf("ValidateJWTSecret(%q) = nil, want error", secret)
		}
	}
}

func TestValidateJWTSecret_RejectsKnownPlaceholders(t *testing.T) {
	// ADR phase-38x item 6: a deployed instance must not boot with a
	// guessable signing key, so documented placeholders are hard errors.
	for _, secret := range []string{"change-me", "CHANGE-ME", "ChangE-Me", "changeme", "secret", "SECRET", "your-secret-key", "override-secret", "OVERRIDE-SECRET", "oVeRrIdE-sEcReT", "<generated-hex-value>", "<GENERATED-HEX-VALUE>"} {
		err := ValidateJWTSecret(secret)
		if err == nil {
			t.Errorf("ValidateJWTSecret(%q) = nil, want error", secret)
			continue
		}
		// The error must be the fixed sentinel: rejection text never varies
		// with (and so never echoes) the rejected secret.
		if err != ErrInvalidJWTSecret {
			t.Errorf("ValidateJWTSecret(%q) = %v, want ErrInvalidJWTSecret", secret, err)
		}
	}
}

func TestValidateJWTSecret_AcceptsNonPlaceholderSecrets(t *testing.T) {
	for _, secret := range []string{strings.Repeat("a", 32), "9f8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9f8a7"} {
		if err := ValidateJWTSecret(secret); err != nil {
			t.Errorf("ValidateJWTSecret(%q) = %v, want nil", secret, err)
		}
	}
}

func TestValidateJWTSecret_RejectsShortSecrets(t *testing.T) {
	for _, secret := range []string{"test-secret", "ci-e2e-secret", strings.Repeat("a", 31)} {
		err := ValidateJWTSecret(secret)
		if err != ErrInvalidJWTSecret {
			t.Errorf("ValidateJWTSecret(%q) = %v, want ErrInvalidJWTSecret", secret, err)
		}
	}
}

func TestLoadRejectsQueryExecutionTokenMaxAgeEnvVar(t *testing.T) {
	// WHY: the eight-hour freshness bound is a fixed backend contract (Issue #21).
	// Supplying QUERY_EXECUTION_TOKEN_MAX_AGE must fail startup with a controlled
	// error so no deployment can silently extend the Operator Access Boundary.
	t.Setenv("QUERY_EXECUTION_TOKEN_MAX_AGE", "12h")
	unsetEnv(t, "APP_PORT")
	unsetEnv(t, "DATABASE_DSN")
	unsetEnv(t, "JWT_SECRET")

	_, err := Load()
	if err != ErrQueryExecutionTokenMaxAgeRejected {
		t.Fatalf("Load() with QUERY_EXECUTION_TOKEN_MAX_AGE set: err = %v, want ErrQueryExecutionTokenMaxAgeRejected", err)
	}
}

func TestLoadRejectsExplicitlyEmptyQueryExecutionTokenMaxAgeEnvVar(t *testing.T) {
	// WHY: an explicitly empty QUERY_EXECUTION_TOKEN_MAX_AGE (="") must be
	// rejected the same as a non-empty value. The variable is removed; its
	// mere presence signals a stale deployment config.
	t.Setenv("QUERY_EXECUTION_TOKEN_MAX_AGE", "")
	unsetEnv(t, "APP_PORT")
	unsetEnv(t, "DATABASE_DSN")
	unsetEnv(t, "JWT_SECRET")

	_, err := Load()
	if err != ErrQueryExecutionTokenMaxAgeRejected {
		t.Fatalf("Load() with QUERY_EXECUTION_TOKEN_MAX_AGE=\"\": err = %v, want ErrQueryExecutionTokenMaxAgeRejected", err)
	}
}

func TestLoadAcceptsMissingQueryExecutionTokenMaxAgeEnvVar(t *testing.T) {
	// WHY: the eight-hour constant is hardcoded in the middleware; Load() must
	// succeed when the deprecated env var is absent.
	unsetEnv(t, "QUERY_EXECUTION_TOKEN_MAX_AGE")
	unsetEnv(t, "APP_PORT")
	unsetEnv(t, "DATABASE_DSN")
	unsetEnv(t, "JWT_SECRET")

	_, err := Load()
	if err != nil {
		t.Fatalf("Load() without QUERY_EXECUTION_TOKEN_MAX_AGE: err = %v", err)
	}
}

func TestPersonalQueryGateProductionGraduated(t *testing.T) {
	for _, tc := range []struct {
		mode, environment string
		enabled, valid    bool
	}{
		{"", "", false, true},
		{"off", "production", false, true},
		{"on", "nonproduction", true, true},
		{"on", "production", true, true},
		{"on", "", true, true},
		{"yes", "nonproduction", false, false},
		{"yes", "production", false, false},
	} {
		t.Setenv("CONTROLHUB_PERSONAL_QUERY_TOKENS", tc.mode)
		t.Setenv("CONTROLHUB_ENVIRONMENT", tc.environment)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.PersonalQueryTokens != tc.enabled {
			t.Fatalf("personal opt-in %q/%q: enabled=%t err=%v", tc.mode, tc.environment, cfg.PersonalQueryTokens, err)
		}
	}
}

func TestCatalogCollectorProductionGraduated(t *testing.T) {
	for _, tc := range []struct {
		value, environment string
		want               uint64
		valid              bool
	}{
		{"", "production", 0, true},
		{"19", "nonproduction", 19, true},
		{"19", "production", 19, true},
		{"19", "", 19, true},
		{"0", "nonproduction", 0, false},
		{"0", "production", 0, false},
		{"invalid", "production", 0, false},
	} {
		t.Setenv("CONTROLHUB_CATALOG_COLLECTOR_ID", tc.value)
		t.Setenv("CONTROLHUB_ENVIRONMENT", tc.environment)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.CatalogCollectorID != tc.want {
			t.Fatalf("catalog config %q/%q: collector=%d err=%v", tc.value, tc.environment, cfg.CatalogCollectorID, err)
		}
	}
}

func TestDeploymentInvestigationGateProductionGraduated(t *testing.T) {
	for _, tc := range []struct {
		value, environment string
		enabled, valid     bool
	}{
		{"", "production", false, true},
		{"off", "nonproduction", false, true},
		{"on", "nonproduction", true, true},
		{"on", "production", true, true},
		{"on", "", true, true},
		{"ON", "nonproduction", false, false},
		{"ON", "production", false, false},
	} {
		t.Setenv("CONTROLHUB_ENVIRONMENT", tc.environment)
		t.Setenv("CONTROLHUB_DEPLOYMENT_INVESTIGATION", tc.value)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.DeploymentInvestigation != tc.enabled {
			t.Fatalf("deployment gate %q/%q: enabled=%t err=%v", tc.value, tc.environment, cfg.DeploymentInvestigation, err)
		}
	}
}

func TestPGLockEvidenceProductionGraduatedRequiresHTTPEntries(t *testing.T) {
	for _, tc := range []struct {
		value, environment, pgEntries string
		enabled, valid                bool
	}{
		{"", "production", "on", false, true},
		{"on", "nonproduction", "on", true, true},
		{"on", "production", "on", true, true},
		{"on", "", "on", true, true},
		{"on", "nonproduction", "off", false, false},
		{"on", "production", "off", false, false},
		{"on", "production", "", false, false},
		{"ON", "production", "on", false, false},
	} {
		t.Setenv("CONTROLHUB_ENVIRONMENT", tc.environment)
		t.Setenv("CONTROLHUB_PG_HTTP_ENTRIES", tc.pgEntries)
		t.Setenv("CONTROLHUB_PG_LOCK_EVIDENCE", tc.value)
		cfg, err := Load()
		if (err == nil) != tc.valid || cfg.PGLockEvidence != tc.enabled {
			t.Fatalf("lock evidence config %q/%q/%q: enabled=%t err=%v", tc.value, tc.environment, tc.pgEntries, cfg.PGLockEvidence, err)
		}
	}
}

func TestLoadPGHTTPEntriesGate(t *testing.T) {
	// WHY: the production PG HTTP release gate must be exact — only an
	// explicit, correctly spelled "on" opens construction-time assembly.
	// Loose forms ("true", "1", "ON", padded variants) are operator mistakes
	// and must fail startup closed instead of silently defaulting either way.
	unsetEnv(t, "APP_PORT")
	unsetEnv(t, "DATABASE_DSN")
	unsetEnv(t, "JWT_SECRET")

	for _, tc := range []struct {
		name    string
		set     bool
		value   string
		want    bool
		wantErr bool
	}{
		{"unset", false, "", false, false},
		{"empty", true, "", false, false},
		{"off", true, "off", false, false},
		{"on", true, "on", true, false},
		{"true is rejected", true, "true", false, true},
		{"false is rejected", true, "false", false, true},
		{"one is rejected", true, "1", false, true},
		{"zero is rejected", true, "0", false, true},
		{"uppercase is rejected", true, "ON", false, true},
		{"padded on is rejected", true, " on", false, true},
		{"padded off is rejected", true, "off ", false, true},
		{"typo is rejected", true, "onn", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("CONTROLHUB_PG_HTTP_ENTRIES", tc.value)
			} else {
				unsetEnv(t, "CONTROLHUB_PG_HTTP_ENTRIES")
			}

			cfg, err := Load()
			if tc.wantErr {
				if err != ErrInvalidPGHTTPEntries {
					t.Fatalf("Load() = %v, want ErrInvalidPGHTTPEntries", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if cfg.PGHTTPEntries != tc.want {
				t.Fatalf("PGHTTPEntries = %v, want %v", cfg.PGHTTPEntries, tc.want)
			}
		})
	}
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()

	value, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}

	t.Cleanup(func() {
		var err error
		if existed {
			err = os.Setenv(key, value)
		} else {
			err = os.Unsetenv(key)
		}

		if err != nil {
			t.Fatalf("restore %s: %v", key, err)
		}
	})
}

// The loaded metric name must reach the returned Config in both production and
// nonproduction modes, while keeping HTTPS bearer-token and URL fail-closed
// guards intact.
func TestLoadCarriesTheInvestigationMetricName(t *testing.T) {
	t.Setenv("CONTROLHUB_ENVIRONMENT", "production")
	t.Setenv("CONTROLHUB_DEPLOYMENT_INVESTIGATION", "on")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", "https://prometheus.invalid")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN", "prom-bearer-token")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InvestigationMetricsMetric != "http_request_duration_seconds_bucket" {
		t.Fatalf("default metric = %q", cfg.InvestigationMetricsMetric)
	}
	// Bearer token over plaintext HTTP must still fail closed in production.
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", "http://prometheus.invalid")
	if _, err := Load(); err == nil {
		t.Fatal("bearer token over non-HTTPS Prometheus URL must be refused")
	}
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", "https://prometheus.invalid")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN", "")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "prometheus_http_request_duration_seconds_bucket")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InvestigationMetricsMetric != "prometheus_http_request_duration_seconds_bucket" || cfg.InvestigationMetricsURL == nil {
		t.Fatalf("loaded metric = %q url = %v", cfg.InvestigationMetricsMetric, cfg.InvestigationMetricsURL)
	}
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "bad metric")
	if _, err := Load(); err == nil {
		t.Fatal("an unplain metric name must be refused")
	}
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "prometheus_http_request_duration_seconds_bucket")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC", "prometheus_http_requests_total")
	cfg, err = Load()
	if err != nil || cfg.InvestigationMetricsErrorMetric != "prometheus_http_requests_total" {
		t.Fatalf("error metric = %q err = %v", cfg.InvestigationMetricsErrorMetric, err)
	}
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC", "bad metric")
	if _, err := Load(); err == nil {
		t.Fatal("an unplain error metric name must be refused")
	}
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", "")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC", "prometheus_http_requests_total")
	if _, err := Load(); err == nil {
		t.Fatal("an error metric without Prometheus URL must be refused")
	}
}

func TestLoadConsoleDirValidation(t *testing.T) {
	t.Setenv("CONTROLHUB_CONSOLE_DIR", "relative/dist")
	if _, err := Load(); err == nil {
		t.Fatal("relative CONTROLHUB_CONSOLE_DIR must be rejected")
	}
	t.Setenv("CONTROLHUB_CONSOLE_DIR", "/opt/controlhub/console")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("absolute CONTROLHUB_CONSOLE_DIR failed: %v", err)
	}
	if cfg.ConsoleDir != "/opt/controlhub/console" {
		t.Fatalf("ConsoleDir = %q", cfg.ConsoleDir)
	}
}

func TestLoadMetricsValidation(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("default Load failed: %v", err)
	}
	if cfg.MetricsEnabled || cfg.MetricsToken != "" {
		t.Fatalf("expected metrics disabled by default, got enabled=%v token=%q", cfg.MetricsEnabled, cfg.MetricsToken)
	}

	t.Setenv("CONTROLHUB_METRICS_ENABLED", "true")
	if _, err := Load(); err == nil {
		t.Fatal("invalid CONTROLHUB_METRICS_ENABLED=true must be rejected")
	}

	t.Setenv("CONTROLHUB_METRICS_ENABLED", "off")
	t.Setenv("CONTROLHUB_METRICS_TOKEN", "secret-token")
	if _, err := Load(); err == nil {
		t.Fatal("CONTROLHUB_METRICS_TOKEN without CONTROLHUB_METRICS_ENABLED=on must be rejected")
	}

	t.Setenv("CONTROLHUB_METRICS_ENABLED", "on")
	t.Setenv("CONTROLHUB_METRICS_TOKEN", "secret-token")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("enabled metrics with token failed: %v", err)
	}
	if !cfg.MetricsEnabled || cfg.MetricsToken != "secret-token" {
		t.Fatalf("unexpected metrics config: enabled=%v token=%q", cfg.MetricsEnabled, cfg.MetricsToken)
	}
}

func TestLoadWebhookAllowPrivateValidation(t *testing.T) {
	t.Setenv("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS", "true")
	if _, err := Load(); err == nil {
		t.Fatal("invalid CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=true must be rejected")
	}

	t.Setenv("CONTROLHUB_ENVIRONMENT", "production")
	t.Setenv("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS", "on")
	if _, err := Load(); err == nil {
		t.Fatal("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on must be rejected in production")
	}

	t.Setenv("CONTROLHUB_ENVIRONMENT", "")
	t.Setenv("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS", "on")
	if _, err := Load(); err == nil {
		t.Fatal("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on must be rejected when CONTROLHUB_ENVIRONMENT is unset")
	}

	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")
	t.Setenv("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS", "on")
	cfg, err := Load()
	if err != nil || !cfg.WebhookAllowPrivateURLs {
		t.Fatalf("expected nonproduction WebhookAllowPrivateURLs=true, got %v err=%v", cfg.WebhookAllowPrivateURLs, err)
	}
}

func TestLoadCredentialEncryptionConfig(t *testing.T) {
	key1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	key2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 32))
	key3 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, 32))
	shortKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x44}, 16))

	unsetEnv(t, "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY")
	unsetEnv(t, "CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID")
	unsetEnv(t, "CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("default Load: %v", err)
	}
	if len(cfg.CredentialEncryptionKey) != 0 || cfg.CredentialEncryptionKeyID != "primary" || len(cfg.CredentialEncryptionLegacyKeys) != 0 {
		t.Fatalf("unexpected default credential encryption config: keyLen=%d keyId=%q legacy=%d", len(cfg.CredentialEncryptionKey), cfg.CredentialEncryptionKeyID, len(cfg.CredentialEncryptionLegacyKeys))
	}

	// Valid primary + custom key ID + legacy keys.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", key1)
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID", "kms-2026-q4")
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS", "kms-2026-q2="+key2+", kms-2026-q1="+key3)
	cfg, err = Load()
	if err != nil {
		t.Fatalf("valid explicit config failed: %v", err)
	}
	if len(cfg.CredentialEncryptionKey) != 32 || cfg.CredentialEncryptionKeyID != "kms-2026-q4" || len(cfg.CredentialEncryptionLegacyKeys) != 2 {
		t.Fatalf("unexpected loaded encryption config: %+v", cfg)
	}

	// Invalid base64 key must fail without echoing the raw key.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", "not!valid!base64!secret")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "not!valid!base64!secret") {
		t.Fatalf("invalid base64 err = %v, want safe error", err)
	}

	// Wrong decoded byte length must fail.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", shortKey)
	if _, err := Load(); err == nil {
		t.Fatal("16-byte key must be rejected")
	}

	// Invalid key ID must fail.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY", key1)
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID", "bad.key:id")
	if _, err := Load(); err == nil {
		t.Fatal("invalid key id must be rejected")
	}

	// Legacy key colliding with primary key ID must fail.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID", "k2")
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS", "k2="+key2)
	if _, err := Load(); err == nil {
		t.Fatal("legacy key colliding with primary key id must be rejected")
	}

	// Duplicate legacy key IDs must fail.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS", "k1="+key2+",k1="+key3)
	if _, err := Load(); err == nil {
		t.Fatal("duplicate legacy key ids must be rejected")
	}

	// Malformed legacy entry must fail.
	t.Setenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS", "missing_equals")
	if _, err := Load(); err == nil {
		t.Fatal("malformed legacy entry must be rejected")
	}
}

func TestLoadOIDCGroupRoleConfig(t *testing.T) {
	unsetEnv(t, "CONTROLHUB_OIDC_GROUPS_CLAIM")
	unsetEnv(t, "CONTROLHUB_OIDC_ADMIN_GROUPS")
	unsetEnv(t, "CONTROLHUB_OIDC_EDITOR_GROUPS")
	unsetEnv(t, "CONTROLHUB_OIDC_VIEWER_GROUPS")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("default Load: %v", err)
	}
	if cfg.OIDCGroupsClaim != "" || len(cfg.OIDCAdminGroups) != 0 || len(cfg.OIDCEditorGroups) != 0 || len(cfg.OIDCViewerGroups) != 0 {
		t.Fatalf("expected OIDC group sync disabled by default, got %+v", cfg)
	}

	// Group lists without claim name must fail closed.
	t.Setenv("CONTROLHUB_OIDC_ADMIN_GROUPS", "platform-admins")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when OIDC group list is set without CONTROLHUB_OIDC_GROUPS_CLAIM")
	}

	// Valid claim + trimmed deduplicated group lists.
	t.Setenv("CONTROLHUB_OIDC_GROUPS_CLAIM", "groups")
	t.Setenv("CONTROLHUB_OIDC_ADMIN_GROUPS", " platform-admins , sre-leads , platform-admins ")
	t.Setenv("CONTROLHUB_OIDC_EDITOR_GROUPS", "engineers")
	t.Setenv("CONTROLHUB_OIDC_VIEWER_GROUPS", "auditors,readonly")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("valid OIDC group config failed: %v", err)
	}
	if cfg.OIDCGroupsClaim != "groups" || len(cfg.OIDCAdminGroups) != 2 || len(cfg.OIDCEditorGroups) != 1 || len(cfg.OIDCViewerGroups) != 2 {
		t.Fatalf("unexpected OIDC group config: claim=%q admin=%v editor=%v viewer=%v",
			cfg.OIDCGroupsClaim, cfg.OIDCAdminGroups, cfg.OIDCEditorGroups, cfg.OIDCViewerGroups)
	}
}

func TestLoadV1130AgentBridgeAndAIProxyConfig(t *testing.T) {
	unsetEnv(t, "CONTROLHUB_AGENT_BRIDGE_BIN_DIR")
	unsetEnv(t, "CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION")
	unsetEnv(t, "CONTROLHUB_AI_PROXY_ALLOWLIST")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("default Load: %v", err)
	}
	if cfg.AgentBridgeReleaseVersion != version.Tag() || cfg.AgentBridgeBinDir != "" || len(cfg.AIProxyAllowlist) != 0 {
		t.Fatalf("unexpected defaults: version=%q binDir=%q allowlist=%v", cfg.AgentBridgeReleaseVersion, cfg.AgentBridgeBinDir, cfg.AIProxyAllowlist)
	}
	if cfg.EnvironmentMode != "production" || cfg.OIDCConfigured {
		t.Fatalf("unexpected default onboarding runtime config: envMode=%q oidc=%v", cfg.EnvironmentMode, cfg.OIDCConfigured)
	}

	t.Setenv("CONTROLHUB_AGENT_BRIDGE_BIN_DIR", "relative/path")
	if _, err := Load(); err == nil {
		t.Fatal("relative CONTROLHUB_AGENT_BRIDGE_BIN_DIR must fail")
	}

	t.Setenv("CONTROLHUB_AGENT_BRIDGE_BIN_DIR", "/opt/controlhub/bridge-bins")
	t.Setenv("CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION", "v1.13.0;id")
	if _, err := Load(); err == nil {
		t.Fatal("shell metacharacters in CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION must fail")
	}

	t.Setenv("CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION", "v1.13.0-rc1")
	t.Setenv("CONTROLHUB_AI_PROXY_ALLOWLIST", "http://127.0.0.1:11434, llm.internal:8000, http://127.0.0.1:11434")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("valid v1.13.0 config failed: %v", err)
	}
	if cfg.AgentBridgeBinDir != "/opt/controlhub/bridge-bins" || cfg.AgentBridgeReleaseVersion != "v1.13.0-rc1" || len(cfg.AIProxyAllowlist) != 2 {
		t.Fatalf("unexpected v1.13.0 config: binDir=%q version=%q allowlist=%v", cfg.AgentBridgeBinDir, cfg.AgentBridgeReleaseVersion, cfg.AIProxyAllowlist)
	}

	t.Setenv("CONTROLHUB_AI_PROXY_ALLOWLIST", "http://127.0.0.1:11434/with-path")
	if _, err := Load(); err == nil {
		t.Fatal("allowlist URL with path must fail")
	}
}
