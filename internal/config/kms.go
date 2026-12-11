package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
)

// KMSConfig holds validated configuration for ControlHub's Envelope KMS
// provider (env, vault_transit, aws_kms, or http_kms) plus optional rollback
// legacy external KMS decryption.
type KMSConfig struct {
	Provider          string
	LegacyProvider    string
	LogicalKeyID      string
	LegacyKeyID       string
	UnwrapCacheTTL    time.Duration
	AllowLoopback     bool
	AllowInsecureHTTP bool
	CAFile            string
	ClientCertFile    string
	ClientKeyFile     string

	// Vault Transit settings
	VaultAddr      string
	VaultToken     string
	VaultTokenFile string
	VaultMount     string
	VaultKey       string
	VaultNamespace string
	VaultDerived   bool

	// AWS KMS settings
	AWSRegion          string
	AWSKeyID           string
	AWSAccessKeyID     string
	AWSSecretAccessKey string
	AWSSessionToken    string
	AWSEndpoint        string

	// Generic HTTP KMS settings
	HTTPEndpoint string
	HTTPKeyID    string
	HTTPToken    string
}

// ParseKMSConfig parses and validates all CONTROLHUB_KMS_* environment variables.
// Validation fails closed on invalid provider names, production HTTP URLs,
// loopback URLs without opt-in, SSRF-denied addresses, invalid key IDs, or
// missing provider credentials. Error messages never echo secret tokens or keys.
func ParseKMSConfig(getenv func(string) string) (KMSConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	isNonProd := getenv("CONTROLHUB_ENVIRONMENT") == "nonproduction"

	provider := strings.TrimSpace(getenv("CONTROLHUB_KMS_PROVIDER"))
	if provider == "" {
		provider = credvault.ProviderNameEnv
	}
	if !isSupportedKMSProvider(provider, true) {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_PROVIDER must be one of env, vault_transit, aws_kms, or http_kms")
	}

	legacyProvider := strings.TrimSpace(getenv("CONTROLHUB_KMS_LEGACY_PROVIDER"))
	if legacyProvider != "" && !isSupportedKMSProvider(legacyProvider, false) {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_LEGACY_PROVIDER must be one of vault_transit, aws_kms, or http_kms")
	}
	if legacyProvider != "" && legacyProvider == provider {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_LEGACY_PROVIDER must differ from CONTROLHUB_KMS_PROVIDER")
	}

	logicalKeyID := strings.TrimSpace(getenv("CONTROLHUB_KMS_KEY_ID"))
	if logicalKeyID != "" {
		if err := credvault.ValidateKeyID(logicalKeyID); err != nil {
			return KMSConfig{}, errors.New("CONTROLHUB_KMS_KEY_ID must match ^[a-zA-Z0-9_-]{1,64}$")
		}
	}
	legacyKeyID := strings.TrimSpace(getenv("CONTROLHUB_KMS_LEGACY_KEY_ID"))
	if legacyKeyID != "" {
		if err := credvault.ValidateKeyID(legacyKeyID); err != nil {
			return KMSConfig{}, errors.New("CONTROLHUB_KMS_LEGACY_KEY_ID must match ^[a-zA-Z0-9_-]{1,64}$")
		}
	}

	cacheTTL, err := parseKMSUnwrapCacheTTL(getenv("CONTROLHUB_KMS_UNWRAP_CACHE_TTL"))
	if err != nil {
		return KMSConfig{}, err
	}

	allowLoopback, err := parseKMSOnOff("CONTROLHUB_KMS_ALLOW_LOOPBACK", getenv("CONTROLHUB_KMS_ALLOW_LOOPBACK"))
	if err != nil {
		return KMSConfig{}, err
	}
	allowInsecureHTTP, err := parseKMSOnOff("CONTROLHUB_KMS_ALLOW_INSECURE_HTTP", getenv("CONTROLHUB_KMS_ALLOW_INSECURE_HTTP"))
	if err != nil {
		return KMSConfig{}, err
	}
	if allowInsecureHTTP && !isNonProd {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_ALLOW_INSECURE_HTTP=on requires CONTROLHUB_ENVIRONMENT=nonproduction")
	}

	caFile := strings.TrimSpace(getenv("CONTROLHUB_KMS_CA_FILE"))
	if caFile != "" && !filepath.IsAbs(caFile) {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_CA_FILE must be an absolute path")
	}
	clientCertFile := strings.TrimSpace(getenv("CONTROLHUB_KMS_CLIENT_CERT_FILE"))
	clientKeyFile := strings.TrimSpace(getenv("CONTROLHUB_KMS_CLIENT_KEY_FILE"))
	if (clientCertFile != "") != (clientKeyFile != "") {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_CLIENT_CERT_FILE and CONTROLHUB_KMS_CLIENT_KEY_FILE must both be set")
	}
	if clientCertFile != "" && (!filepath.IsAbs(clientCertFile) || !filepath.IsAbs(clientKeyFile)) {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_CLIENT_CERT_FILE and CONTROLHUB_KMS_CLIENT_KEY_FILE must be absolute paths")
	}

	vaultTokenFile := strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_TOKEN_FILE"))
	if vaultTokenFile != "" && !filepath.IsAbs(vaultTokenFile) {
		return KMSConfig{}, errors.New("CONTROLHUB_KMS_VAULT_TOKEN_FILE must be an absolute path")
	}
	vaultDerived, err := parseKMSOnOff("CONTROLHUB_KMS_VAULT_DERIVED", getenv("CONTROLHUB_KMS_VAULT_DERIVED"))
	if err != nil {
		return KMSConfig{}, err
	}

	awsAccessKey := strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_ACCESS_KEY_ID"))
	if awsAccessKey == "" {
		awsAccessKey = strings.TrimSpace(getenv("AWS_ACCESS_KEY_ID"))
	}
	awsSecretKey := strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_SECRET_ACCESS_KEY"))
	if awsSecretKey == "" {
		awsSecretKey = strings.TrimSpace(getenv("AWS_SECRET_ACCESS_KEY"))
	}
	awsSessionToken := strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_SESSION_TOKEN"))
	if awsSessionToken == "" {
		awsSessionToken = strings.TrimSpace(getenv("AWS_SESSION_TOKEN"))
	}
	awsEndpoint := strings.TrimSpace(getenv("CONTROLHUB_KMS_ENDPOINT"))
	if awsEndpoint == "" {
		awsEndpoint = strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_ENDPOINT"))
	}

	cfg := KMSConfig{
		Provider:           provider,
		LegacyProvider:     legacyProvider,
		LogicalKeyID:       logicalKeyID,
		LegacyKeyID:        legacyKeyID,
		UnwrapCacheTTL:     cacheTTL,
		AllowLoopback:      allowLoopback,
		AllowInsecureHTTP:  allowInsecureHTTP,
		CAFile:             caFile,
		ClientCertFile:     clientCertFile,
		ClientKeyFile:      clientKeyFile,
		VaultAddr:          strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_ADDR")),
		VaultToken:         strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_TOKEN")),
		VaultTokenFile:     vaultTokenFile,
		VaultMount:         strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_MOUNT")),
		VaultKey:           strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_KEY")),
		VaultNamespace:     strings.TrimSpace(getenv("CONTROLHUB_KMS_VAULT_NAMESPACE")),
		VaultDerived:       vaultDerived,
		AWSRegion:          strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_REGION")),
		AWSKeyID:           strings.TrimSpace(getenv("CONTROLHUB_KMS_AWS_KEY_ID")),
		AWSAccessKeyID:     awsAccessKey,
		AWSSecretAccessKey: awsSecretKey,
		AWSSessionToken:    awsSessionToken,
		AWSEndpoint:        awsEndpoint,
		HTTPEndpoint:       strings.TrimSpace(getenv("CONTROLHUB_KMS_HTTP_ENDPOINT")),
		HTTPKeyID:          strings.TrimSpace(getenv("CONTROLHUB_KMS_HTTP_KEY_ID")),
		HTTPToken:          strings.TrimSpace(getenv("CONTROLHUB_KMS_HTTP_TOKEN")),
	}

	// Eagerly validate active and legacy external provider configurations so
	// misconfigured KMS settings fail closed at config.Load().
	var activeKeyID string
	if cfg.Provider != credvault.ProviderNameEnv {
		p, err := cfg.buildExternalProvider(cfg.Provider, cfg.LogicalKeyID)
		if err != nil {
			return KMSConfig{}, err
		}
		activeKeyID = p.KeyID()
		if closer, ok := p.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
	if cfg.LegacyProvider != "" {
		legacyKID := cfg.LegacyKeyID
		if legacyKID == "" && cfg.Provider == credvault.ProviderNameEnv {
			legacyKID = cfg.LogicalKeyID
		}
		p, err := cfg.buildExternalProvider(cfg.LegacyProvider, legacyKID)
		if err != nil {
			return KMSConfig{}, fmt.Errorf("legacy KMS provider: %w", err)
		}
		resolvedLegacyKeyID := p.KeyID()
		if closer, ok := p.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		if activeKeyID != "" && resolvedLegacyKeyID == activeKeyID {
			return KMSConfig{}, fmt.Errorf("legacy KMS provider: %w: legacy KMS logical key ID collides with active KMS key ID %s", credvault.ErrDuplicateKeyID, resolvedLegacyKeyID)
		}
	}

	return cfg, nil
}

// BuildKeyring constructs the unified *credvault.Keyring from local env keys
// and KMSConfig, supporting both active external KMS (ev1.) and rollback legacy
// external KMS decryption while keeping local cv1. keys loaded for zero-downtime
// decryption and rewrap.
func (c KMSConfig) BuildKeyring(
	primaryKey []byte,
	primaryKeyID string,
	legacyKeys map[string][]byte,
	jwtSecret string,
) (*credvault.Keyring, error) {
	var base *credvault.Keyring
	var err error
	switch {
	case len(primaryKey) > 0:
		base, err = credvault.NewKeyring(primaryKeyID, primaryKey, legacyKeys)
	case strings.TrimSpace(jwtSecret) != "":
		base, err = credvault.NewDerivedKeyring(jwtSecret, legacyKeys)
	default:
		return nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY or JWT_SECRET must be set to initialize vault keyring")
	}
	if err != nil {
		return nil, err
	}

	kr := base
	if c.Provider != "" && c.Provider != credvault.ProviderNameEnv {
		ext, err := c.buildExternalProvider(c.Provider, c.LogicalKeyID)
		if err != nil {
			return nil, err
		}
		kr, err = kr.WithExternalProvider(ext, c.UnwrapCacheTTL)
		if err != nil {
			return nil, err
		}
	}

	if c.LegacyProvider != "" {
		legacyKID := c.LegacyKeyID
		if legacyKID == "" && (c.Provider == "" || c.Provider == credvault.ProviderNameEnv) {
			legacyKID = c.LogicalKeyID
		}
		leg, err := c.buildExternalProvider(c.LegacyProvider, legacyKID)
		if err != nil {
			return nil, err
		}
		kr, err = kr.WithLegacyExternalProvider(leg, c.UnwrapCacheTTL)
		if err != nil {
			return nil, err
		}
	}

	return kr, nil
}

func (c KMSConfig) httpConfig() credvault.KMSHTTPConfig {
	return credvault.KMSHTTPConfig{
		AllowInsecureHTTP: c.AllowInsecureHTTP,
		AllowLoopback:     c.AllowLoopback,
		CAFile:            c.CAFile,
		ClientCertFile:    c.ClientCertFile,
		ClientKeyFile:     c.ClientKeyFile,
		Timeout:           credvault.DefaultKMSTimeout,
	}
}

func (c KMSConfig) buildExternalProvider(providerName, logicalKeyID string) (credvault.EnvelopeKeyProvider, error) {
	switch providerName {
	case credvault.ProviderNameVaultTransit:
		return credvault.NewVaultTransitProvider(credvault.VaultTransitConfig{
			Addr:         c.VaultAddr,
			Token:        c.VaultToken,
			TokenFile:    c.VaultTokenFile,
			Mount:        c.VaultMount,
			KeyName:      c.VaultKey,
			LogicalKeyID: logicalKeyID,
			Namespace:    c.VaultNamespace,
			Derived:      c.VaultDerived,
			HTTPConfig:   c.httpConfig(),
		})
	case credvault.ProviderNameAWSKMS:
		return credvault.NewAWSKMSProvider(credvault.AWSKMSConfig{
			Region:          c.AWSRegion,
			AWSKeyID:        c.AWSKeyID,
			LogicalKeyID:    logicalKeyID,
			AccessKeyID:     c.AWSAccessKeyID,
			SecretAccessKey: c.AWSSecretAccessKey,
			SessionToken:    c.AWSSessionToken,
			Endpoint:        c.AWSEndpoint,
			HTTPConfig:      c.httpConfig(),
		})
	case credvault.ProviderNameHTTPKMS:
		return credvault.NewHTTPKMSProvider(credvault.HTTPKMSConfig{
			Endpoint:     c.HTTPEndpoint,
			RemoteKeyID:  c.HTTPKeyID,
			LogicalKeyID: logicalKeyID,
			BearerToken:  c.HTTPToken,
			HTTPConfig:   c.httpConfig(),
		})
	default:
		return nil, fmt.Errorf("unsupported KMS provider %q", providerName)
	}
}

func isSupportedKMSProvider(provider string, allowEnv bool) bool {
	switch provider {
	case credvault.ProviderNameVaultTransit, credvault.ProviderNameAWSKMS, credvault.ProviderNameHTTPKMS:
		return true
	case credvault.ProviderNameEnv:
		return allowEnv
	default:
		return false
	}
}

func parseKMSOnOff(name, raw string) (bool, error) {
	switch raw {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be on or off", name)
	}
}

func parseKMSUnwrapCacheTTL(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return credvault.DefaultUnwrapCacheTTL, nil
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		d := time.Duration(secs) * time.Second
		if d < 0 || d > credvault.MaxUnwrapCacheTTL {
			return 0, errors.New("CONTROLHUB_KMS_UNWRAP_CACHE_TTL must be between 0s and 300s")
		}
		return d, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil || d < 0 || d > credvault.MaxUnwrapCacheTTL {
		return 0, errors.New("CONTROLHUB_KMS_UNWRAP_CACHE_TTL must be a duration between 0s and 300s")
	}
	return d, nil
}
