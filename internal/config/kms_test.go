package config

import (
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
)

func TestParseKMSConfig_ValidationAndSecurityGates(t *testing.T) {
	t.Run("defaults to env provider with 60s cache TTL", func(t *testing.T) {
		cfg, err := ParseKMSConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("ParseKMSConfig: %v", err)
		}
		if cfg.Provider != credvault.ProviderNameEnv || cfg.UnwrapCacheTTL != 60*time.Second {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("rejects insecure http KMS in production", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_KMS_PROVIDER":            "vault_transit",
			"CONTROLHUB_KMS_VAULT_ADDR":          "http://10.0.0.10:8200",
			"CONTROLHUB_KMS_VAULT_TOKEN":         "hvs.secret",
			"CONTROLHUB_KMS_VAULT_KEY":           "controlhub",
			"CONTROLHUB_KMS_ALLOW_INSECURE_HTTP": "on",
		}
		if _, err := ParseKMSConfig(func(k string) string { return env[k] }); err == nil {
			t.Fatal("expected failure when ALLOW_INSECURE_HTTP=on in production")
		}
	})

	t.Run("rejects cloud IMDS address even in nonproduction", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_ENVIRONMENT":             "nonproduction",
			"CONTROLHUB_KMS_PROVIDER":            "http_kms",
			"CONTROLHUB_KMS_HTTP_ENDPOINT":       "http://169.254.169.254",
			"CONTROLHUB_KMS_HTTP_KEY_ID":         "k1",
			"CONTROLHUB_KMS_ALLOW_INSECURE_HTTP": "on",
		}
		if _, err := ParseKMSConfig(func(k string) string { return env[k] }); err == nil {
			t.Fatal("expected failure for IMDS KMS endpoint")
		}
	})

	t.Run("rejects invalid TTL, invalid key ID, and same legacy provider", func(t *testing.T) {
		if _, err := ParseKMSConfig(func(k string) string {
			if k == "CONTROLHUB_KMS_UNWRAP_CACHE_TTL" {
				return "301s"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error for TTL > 300s")
		}
		if _, err := ParseKMSConfig(func(k string) string {
			if k == "CONTROLHUB_KMS_KEY_ID" {
				return "bad:arn/value"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error for invalid CONTROLHUB_KMS_KEY_ID")
		}
		if _, err := ParseKMSConfig(func(k string) string {
			switch k {
			case "CONTROLHUB_KMS_PROVIDER", "CONTROLHUB_KMS_LEGACY_PROVIDER":
				return "vault_transit"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error when legacy provider equals active provider")
		}
	})

	t.Run("accepts valid AWS KMS production config and builds keyring", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_KMS_PROVIDER":         "aws_kms",
			"CONTROLHUB_KMS_AWS_REGION":       "us-east-1",
			"CONTROLHUB_KMS_AWS_KEY_ID":       "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",
			"AWS_ACCESS_KEY_ID":               "AKIAEXAMPLE",
			"AWS_SECRET_ACCESS_KEY":           "SECRETEXAMPLE",
			"CONTROLHUB_KMS_UNWRAP_CACHE_TTL": "0",
		}
		cfg, err := ParseKMSConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("ParseKMSConfig(aws_kms): %v", err)
		}
		kr, err := cfg.BuildKeyring(nil, "", nil, "0123456789abcdef0123456789abcdef")
		if err != nil {
			t.Fatalf("BuildKeyring: %v", err)
		}
		defer kr.Close()
		if kr.ProviderName() != credvault.ProviderNameAWSKMS || !strings.HasPrefix(kr.PrimaryKeyID(), "kms_aws_") || kr.UnwrapCacheTTL() != 0 {
			t.Fatalf("unexpected keyring: provider=%s keyId=%s ttl=%v", kr.ProviderName(), kr.PrimaryKeyID(), kr.UnwrapCacheTTL())
		}
	})

	t.Run("rejects active and legacy KMS logical key ID collision at ParseKMSConfig", func(t *testing.T) {
		env := map[string]string{
			"CONTROLHUB_KMS_PROVIDER":        "vault_transit",
			"CONTROLHUB_KMS_KEY_ID":          "shared_logical_id",
			"CONTROLHUB_KMS_VAULT_ADDR":      "https://vault.internal:8200",
			"CONTROLHUB_KMS_VAULT_TOKEN":     "hvs.secret",
			"CONTROLHUB_KMS_VAULT_KEY":       "controlhub",
			"CONTROLHUB_KMS_LEGACY_PROVIDER": "http_kms",
			"CONTROLHUB_KMS_LEGACY_KEY_ID":   "shared_logical_id",
			"CONTROLHUB_KMS_HTTP_ENDPOINT":   "https://kms.internal:8443",
			"CONTROLHUB_KMS_HTTP_KEY_ID":     "legacy-http-key",
			"CONTROLHUB_KMS_HTTP_TOKEN":      "tok-123",
		}
		if _, err := ParseKMSConfig(func(k string) string { return env[k] }); err == nil {
			t.Fatal("expected ParseKMSConfig to reject colliding active and legacy logical key IDs")
		}
	})
}
