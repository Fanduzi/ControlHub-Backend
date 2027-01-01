// Package config loads environment variables into a typed Config struct.
package config

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/joho/godotenv"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/oidc"
	"github.com/fan/controlhub/internal/version"
)

var metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// Config carries the process environment. Optional integrations stay zero.
type Config struct {
	Port        string
	DatabaseDSN string
	JWTSecret   string
	// PGHTTPEntries is the production PostgreSQL HTTP release gate: true only
	// when CONTROLHUB_PG_HTTP_ENTRIES is exactly "on" at process start.
	PersonalQueryTokens             bool
	CatalogCollectorID              uint64
	PGHTTPEntries                   bool
	PGLockEvidence                  bool
	DeploymentInvestigation         bool
	InvestigationMetricsURL         *url.URL
	InvestigationMetricsToken       string
	InvestigationMetricsMetric      string
	InvestigationMetricsErrorMetric string
	CHPreviewDir                    string
	RedisWorksheetPath              string
	MongoWorksheetPath              string
	ConsoleDir                      string
	ConsoleOrigin                   string
	MetricsEnabled                  bool
	MetricsToken                    string
	WebhookAllowPrivateURLs         bool
	CredentialEncryptionKey         []byte
	CredentialEncryptionKeyID       string
	CredentialEncryptionLegacyKeys  map[string][]byte
	KMS                             KMSConfig
	Scheduler                       SchedulerConfig
	DBDiagnostics                   DBDiagnosticsConfig
	SQLExec                         SQLExecConfig
	OIDCConfigured                  bool
	EnvironmentMode                 string
	OIDCGroupsClaim                 string
	OIDCAdminGroups                 []string
	OIDCEditorGroups                []string
	OIDCViewerGroups                []string
	OIDCTeamGroupsMap               map[string]string
	AgentBridgeBinDir               string
	AgentBridgeReleaseVersion       string
	AIProxyAllowlist                []string
	BuildVersion                    string
}

func LoadDotEnv(filenames ...string) error {
	if len(filenames) == 0 {
		filenames = []string{".env"}
	}

	if err := godotenv.Load(filenames...); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	return nil
}

// ErrQueryExecutionTokenMaxAgeRejected is returned by Load when the deprecated
// QUERY_EXECUTION_TOKEN_MAX_AGE environment variable is set. The eight-hour
// freshness bound is a fixed backend contract (Issue #21) and must not be
// configurable.
var ErrQueryExecutionTokenMaxAgeRejected = errors.New("QUERY_EXECUTION_TOKEN_MAX_AGE is removed; the eight-hour freshness bound is a fixed backend contract")

func Load() (Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadFromEnv loads and validates Config using the supplied getenv function.
func LoadFromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	return LoadFromLookup(func(key string) (string, bool) {
		val := getenv(key)
		return val, val != ""
	})
}

// LoadFromLookup loads and validates Config using the supplied lookup function
// (matching os.LookupEnv semantics so explicitly empty removed env vars still fail closed).
func LoadFromLookup(lookup func(string) (string, bool)) (Config, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	getenv := func(key string) string {
		val, _ := lookup(key)
		return val
	}
	if _, ok := lookup("QUERY_EXECUTION_TOKEN_MAX_AGE"); ok {
		return Config{}, ErrQueryExecutionTokenMaxAgeRejected
	}

	port := getenv("APP_PORT")
	if port == "" {
		port = "8080"
	}

	pgHTTPEntries, err := parsePGHTTPEntries(getenv("CONTROLHUB_PG_HTTP_ENTRIES"))
	if err != nil {
		return Config{}, err
	}

	lockEvidence := getenv("CONTROLHUB_PG_LOCK_EVIDENCE")
	if lockEvidence != "" && lockEvidence != "off" && lockEvidence != "on" {
		return Config{}, errors.New("CONTROLHUB_PG_LOCK_EVIDENCE must be on or off")
	}
	if lockEvidence == "on" && !pgHTTPEntries {
		return Config{}, errors.New("PostgreSQL lock evidence requires enabled PostgreSQL HTTP entries")
	}
	deployment := getenv("CONTROLHUB_DEPLOYMENT_INVESTIGATION")
	if deployment != "" && deployment != "off" && deployment != "on" {
		return Config{}, errors.New("CONTROLHUB_DEPLOYMENT_INVESTIGATION must be on or off")
	}
	webhookAllowPrivate := getenv("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS")
	if webhookAllowPrivate != "" && webhookAllowPrivate != "off" && webhookAllowPrivate != "on" {
		return Config{}, errors.New("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS must be on or off")
	}
	if webhookAllowPrivate == "on" && getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction" {
		return Config{}, errors.New("CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}
	var metricsURL *url.URL
	metricsToken := getenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN")
	if raw := getenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL"); raw != "" {
		parsed, err := url.Parse(raw)
		if deployment != "on" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || (metricsToken != "" && parsed.Scheme != "https") {
			return Config{}, errors.New("investigation metrics require enabled deployment investigation and a Prometheus URL without credentials, query or fragment; bearer credentials require HTTPS")
		}
		metricsURL = parsed
	} else if metricsToken != "" {
		return Config{}, errors.New("investigation metrics credentials require a Prometheus URL")
	}
	metricsMetric := getenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC")
	if metricsMetric == "" {
		metricsMetric = "http_request_duration_seconds_bucket"
	}
	if !metricNamePattern.MatchString(metricsMetric) {
		return Config{}, errors.New("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC must be a plain Prometheus metric name")
	}
	metricsErrorMetric := getenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC")
	if metricsErrorMetric != "" {
		if metricsURL == nil {
			return Config{}, errors.New("investigation error metric requires a Prometheus URL")
		}
		if !metricNamePattern.MatchString(metricsErrorMetric) {
			return Config{}, errors.New("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC must be a plain Prometheus metric name")
		}
	}
	personal := getenv("CONTROLHUB_PERSONAL_QUERY_TOKENS")
	if personal != "" && personal != "off" && personal != "on" {
		return Config{}, errors.New("CONTROLHUB_PERSONAL_QUERY_TOKENS must be on or off")
	}
	previewDir := getenv("CONTROLHUB_CH_PREVIEW_DIR")
	if previewDir != "" && !filepath.IsAbs(previewDir) {
		return Config{}, errors.New("CONTROLHUB_CH_PREVIEW_DIR must be absolute")
	}
	redisPath := getenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG")
	if redisPath != "" && !filepath.IsAbs(redisPath) {
		return Config{}, errors.New("CONTROLHUB_REDIS_WORKSHEET_CONFIG must be absolute")
	}
	mongoPath := getenv("CONTROLHUB_MONGO_WORKSHEET_CONFIG")
	if mongoPath != "" && !filepath.IsAbs(mongoPath) {
		return Config{}, errors.New("CONTROLHUB_MONGO_WORKSHEET_CONFIG must be absolute")
	}
	var catalogCollectorID uint64
	if raw := getenv("CONTROLHUB_CATALOG_COLLECTOR_ID"); raw != "" {
		catalogCollectorID, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || catalogCollectorID == 0 {
			return Config{}, errors.New("CONTROLHUB_CATALOG_COLLECTOR_ID must be a positive principal ID")
		}
	}
	consoleDir := getenv("CONTROLHUB_CONSOLE_DIR")
	if consoleDir != "" && !filepath.IsAbs(consoleDir) {
		return Config{}, errors.New("CONTROLHUB_CONSOLE_DIR must be absolute")
	}
	metricsEnabledRaw := getenv("CONTROLHUB_METRICS_ENABLED")
	if metricsEnabledRaw != "" && metricsEnabledRaw != "off" && metricsEnabledRaw != "on" {
		return Config{}, errors.New("CONTROLHUB_METRICS_ENABLED must be on or off")
	}
	metricsScrapeToken := getenv("CONTROLHUB_METRICS_TOKEN")
	if metricsScrapeToken != "" && metricsEnabledRaw != "on" {
		return Config{}, errors.New("CONTROLHUB_METRICS_TOKEN requires CONTROLHUB_METRICS_ENABLED=on")
	}
	credKey, credKeyID, credLegacyKeys, err := parseCredentialEncryptionConfig(
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS"),
	)
	if err != nil {
		return Config{}, err
	}
	kmsCfg, err := ParseKMSConfig(getenv)
	if err != nil {
		return Config{}, err
	}
	schedulerCfg, err := ParseSchedulerConfig(getenv)
	if err != nil {
		return Config{}, err
	}
	dbDiagCfg, err := ParseDBDiagnosticsConfig(getenv)
	if err != nil {
		return Config{}, err
	}
	sqlExecCfg, err := ParseSQLExecConfig(getenv)
	if err != nil {
		return Config{}, err
	}
	oidcGroupsClaim, oidcAdminGroups, oidcEditorGroups, oidcViewerGroups, oidcTeamGroupsMap, err := parseOIDCGroupRoleConfig(
		getenv("CONTROLHUB_OIDC_GROUPS_CLAIM"),
		getenv("CONTROLHUB_OIDC_ADMIN_GROUPS"),
		getenv("CONTROLHUB_OIDC_EDITOR_GROUPS"),
		getenv("CONTROLHUB_OIDC_VIEWER_GROUPS"),
		getenv("CONTROLHUB_OIDC_TEAM_GROUPS_MAP"),
	)
	if err != nil {
		return Config{}, err
	}
	agentBridgeBinDir := strings.TrimSpace(getenv("CONTROLHUB_AGENT_BRIDGE_BIN_DIR"))
	if agentBridgeBinDir != "" && !filepath.IsAbs(agentBridgeBinDir) {
		return Config{}, errors.New("CONTROLHUB_AGENT_BRIDGE_BIN_DIR must be absolute")
	}
	agentBridgeVersion := strings.TrimSpace(getenv("CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION"))
	if agentBridgeVersion == "" {
		agentBridgeVersion = version.Tag()
	} else if !isValidReleaseVersion(agentBridgeVersion) {
		return Config{}, errors.New("CONTROLHUB_AGENT_BRIDGE_RELEASE_VERSION must match ^[A-Za-z0-9._-]{1,64}$")
	}
	aiProxyAllowlist, err := parseAIProxyAllowlist(getenv("CONTROLHUB_AI_PROXY_ALLOWLIST"))
	if err != nil {
		return Config{}, err
	}
	environmentMode := "production"
	if getenv("CONTROLHUB_ENVIRONMENT") == "nonproduction" {
		environmentMode = "nonproduction"
	}
	oidcConfigured := strings.TrimSpace(getenv("CONTROLHUB_OIDC_ISSUER")) != ""
	return Config{
		CatalogCollectorID:              catalogCollectorID,
		RedisWorksheetPath:              redisPath,
		MongoWorksheetPath:              mongoPath,
		CHPreviewDir:                    previewDir,
		ConsoleDir:                      consoleDir,
		ConsoleOrigin:                   strings.TrimRight(strings.TrimSpace(getenv("CONTROLHUB_BFF_CONSOLE_ORIGIN")), "/"),
		MetricsEnabled:                  metricsEnabledRaw == "on",
		MetricsToken:                    metricsScrapeToken,
		WebhookAllowPrivateURLs:         webhookAllowPrivate == "on",
		CredentialEncryptionKey:         credKey,
		CredentialEncryptionKeyID:       credKeyID,
		CredentialEncryptionLegacyKeys:  credLegacyKeys,
		KMS:                             kmsCfg,
		Scheduler:                       schedulerCfg,
		DBDiagnostics:                   dbDiagCfg,
		SQLExec:                         sqlExecCfg,
		OIDCConfigured:                  oidcConfigured,
		EnvironmentMode:                 environmentMode,
		OIDCGroupsClaim:                 oidcGroupsClaim,
		OIDCAdminGroups:                 oidcAdminGroups,
		OIDCEditorGroups:                oidcEditorGroups,
		OIDCViewerGroups:                oidcViewerGroups,
		OIDCTeamGroupsMap:               oidcTeamGroupsMap,
		AgentBridgeBinDir:               agentBridgeBinDir,
		AgentBridgeReleaseVersion:       agentBridgeVersion,
		AIProxyAllowlist:                aiProxyAllowlist,
		Port:                            port,
		DatabaseDSN:                     getenv("DATABASE_DSN"),
		JWTSecret:                       getenv("JWT_SECRET"),
		PersonalQueryTokens:             personal == "on",
		PGHTTPEntries:                   pgHTTPEntries,
		PGLockEvidence:                  lockEvidence == "on",
		DeploymentInvestigation:         deployment == "on",
		InvestigationMetricsURL:         metricsURL,
		InvestigationMetricsToken:       metricsToken,
		InvestigationMetricsMetric:      metricsMetric,
		InvestigationMetricsErrorMetric: metricsErrorMetric,
	}, nil
}

// ErrInvalidPGHTTPEntries is returned by Load when
// CONTROLHUB_PG_HTTP_ENTRIES holds a value outside the exact accepted set —
// the production release gate fails closed at startup rather than guessing
// at a typo. The message is fixed and never echoes the raw value.
var ErrInvalidPGHTTPEntries = errors.New("CONTROLHUB_PG_HTTP_ENTRIES must be unset, empty, \"off\", or \"on\" (exact match)")

// parsePGHTTPEntries maps the deployment gate to a boolean. Unset, empty,
// and "off" are the only closed spellings; "on" is the only opening
// spelling; every other value — including "true", "1", "ON", or
// whitespace-padded variants — is a configuration error, never a silent
// default. Matching is exact: no trimming, no case folding.
func parsePGHTTPEntries(raw string) (bool, error) {
	switch raw {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, ErrInvalidPGHTTPEntries
	}
}

func (c Config) HTTPAddress() string {
	return ":" + c.Port
}

// ErrInvalidJWTSecret reports a blank, short, or known-placeholder signing
// secret. The message is fixed and never echoes the secret itself.
var ErrInvalidJWTSecret = errors.New("JWT_SECRET must be at least 32 bytes and must not be a known placeholder")

// jwtSecretPlaceholders are the documented placeholder signing secrets a
// server must refuse to boot with (ADR phase-38x item 6): the widely reused
// override-secret example and the .env.example <generated-hex-value> marker,
// so an unedited example file can never be accepted. Compared
// case-insensitively after trimming.
var jwtSecretPlaceholders = map[string]struct{}{
	"change-me":             {},
	"changeme":              {},
	"secret":                {},
	"your-secret-key":       {},
	"override-secret":       {},
	"<generated-hex-value>": {},
}

// ValidateJWTSecret rejects blank, whitespace-only, short, and known-placeholder
// signing secrets so startup fails before any service that signs tokens runs.
func ValidateJWTSecret(secret string) error {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return ErrInvalidJWTSecret
	}
	if _, ok := jwtSecretPlaceholders[strings.ToLower(trimmed)]; ok {
		return ErrInvalidJWTSecret
	}
	// len(string) counts UTF-8 bytes, which is the signing-secret contract.
	if len(trimmed) < 32 {
		return ErrInvalidJWTSecret
	}
	return nil
}

// ParseCredentialEncryptionConfig parses and validates the primary and legacy
// AES-256-GCM vault key environment variables without echoing key material.
func ParseCredentialEncryptionConfig(rawKey, rawKeyID, rawLegacy string) ([]byte, string, map[string][]byte, error) {
	return parseCredentialEncryptionConfig(rawKey, rawKeyID, rawLegacy)
}

func parseCredentialEncryptionConfig(rawKey, rawKeyID, rawLegacy string) ([]byte, string, map[string][]byte, error) {
	keyID := credvault.DefaultPrimaryKeyID
	if rawKeyID != "" {
		if err := credvault.ValidateKeyID(rawKeyID); err != nil {
			return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID must match ^[a-zA-Z0-9_-]{1,64}$")
		}
		keyID = rawKeyID
	}

	var primaryKey []byte
	if rawKey != "" {
		decoded, err := decodeAES256Base64Key(rawKey)
		if err != nil {
			return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY must be a valid base64-encoded 32-byte key")
		}
		primaryKey = decoded
	}

	activePrimaryID := credvault.DerivedKeyID
	if len(primaryKey) == credvault.KeySizeBytes {
		activePrimaryID = keyID
	}

	var legacyKeys map[string][]byte
	if rawLegacy != "" {
		parts := strings.Split(rawLegacy, ",")
		legacyKeys = make(map[string][]byte, len(parts))
		for _, part := range parts {
			entry := strings.TrimSpace(part)
			if entry == "" {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS contains an empty entry")
			}
			legacyID, encodedKey, ok := strings.Cut(entry, "=")
			if !ok || legacyID == "" || encodedKey == "" {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS entries must have format keyId=base64key")
			}
			if err := credvault.ValidateKeyID(legacyID); err != nil {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS contains an invalid key id")
			}
			if legacyID == activePrimaryID {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS must not reuse the active primary key id")
			}
			if _, dup := legacyKeys[legacyID]; dup {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS contains duplicate key ids")
			}
			decoded, err := decodeAES256Base64Key(encodedKey)
			if err != nil {
				return nil, "", nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS contains an invalid base64 32-byte key")
			}
			legacyKeys[legacyID] = decoded
		}
	}

	return primaryKey, keyID, legacyKeys, nil
}

func decodeAES256Base64Key(raw string) ([]byte, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, credvault.ErrInvalidKeyLength
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
		if err != nil {
			return nil, err
		}
	}
	if len(decoded) != credvault.KeySizeBytes {
		return nil, credvault.ErrInvalidKeyLength
	}
	return decoded, nil
}

func parseOIDCGroupRoleConfig(rawClaim, rawAdmin, rawEditor, rawViewer, rawTeamMap string) (string, []string, []string, []string, map[string]string, error) {
	claim := strings.TrimSpace(rawClaim)
	if claim != "" {
		if len(claim) > 128 || strings.ContainsAny(claim, " \t\r\n") || hasConfigControlChar(claim) {
			return "", nil, nil, nil, nil, errors.New("CONTROLHUB_OIDC_GROUPS_CLAIM must be a valid claim name without whitespace or control characters")
		}
	}
	adminGroups, err := parseCommaGroups("CONTROLHUB_OIDC_ADMIN_GROUPS", rawAdmin)
	if err != nil {
		return "", nil, nil, nil, nil, err
	}
	editorGroups, err := parseCommaGroups("CONTROLHUB_OIDC_EDITOR_GROUPS", rawEditor)
	if err != nil {
		return "", nil, nil, nil, nil, err
	}
	viewerGroups, err := parseCommaGroups("CONTROLHUB_OIDC_VIEWER_GROUPS", rawViewer)
	if err != nil {
		return "", nil, nil, nil, nil, err
	}
	teamGroupsMap, err := oidc.ParseTeamGroupsMap(rawTeamMap)
	if err != nil {
		return "", nil, nil, nil, nil, err
	}
	if claim == "" && (len(adminGroups) > 0 || len(editorGroups) > 0 || len(viewerGroups) > 0 || len(teamGroupsMap) > 0) {
		return "", nil, nil, nil, nil, errors.New("CONTROLHUB_OIDC_GROUPS_CLAIM is required when OIDC group mappings are configured")
	}
	return claim, adminGroups, editorGroups, viewerGroups, teamGroupsMap, nil
}

func parseCommaGroups(envName, raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, part := range strings.Split(trimmed, ",") {
		g := strings.TrimSpace(part)
		if g == "" {
			continue
		}
		if len(g) > 128 || hasConfigControlChar(g) {
			return nil, errors.New(envName + " contains an invalid group name")
		}
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out, nil
}

func hasConfigControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isValidReleaseVersion(raw string) bool {
	if raw == "" || len(raw) > 64 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func parseAIProxyAllowlist(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, errors.New("CONTROLHUB_AI_PROXY_ALLOWLIST contains an empty entry")
		}
		if len(entry) > 256 || strings.ContainsAny(entry, " \t\r\n") || hasConfigControlChar(entry) {
			return nil, errors.New("CONTROLHUB_AI_PROXY_ALLOWLIST contains an invalid entry")
		}
		if strings.Contains(entry, "://") {
			u, err := url.Parse(entry)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
				return nil, errors.New("CONTROLHUB_AI_PROXY_ALLOWLIST URL entries must have format http(s)://host[:port]")
			}
		}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	return out, nil
}
