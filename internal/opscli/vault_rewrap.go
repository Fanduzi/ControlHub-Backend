package opscli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
)

// ResolveVaultKeyring constructs the AES-256-GCM / external Envelope KMS vault
// keyring from the exact same environment variables as the HTTP server
// (CONTROLHUB_KMS_* + CONTROLHUB_CREDENTIAL_ENCRYPTION_* + JWT_SECRET fallback).
func ResolveVaultKeyring(getenv func(string) string) (*credvault.Keyring, error) {
	if getenv == nil {
		return nil, errors.New("environment lookup is required")
	}
	primaryKey, primaryKeyID, legacyKeys, err := config.ParseCredentialEncryptionConfig(
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS"),
	)
	if err != nil {
		return nil, err
	}
	kmsCfg, err := config.ParseKMSConfig(getenv)
	if err != nil {
		return nil, err
	}
	return kmsCfg.BuildKeyring(primaryKey, primaryKeyID, legacyKeys, getenv("JWT_SECRET"))
}

// RunVaultRewrap re-encrypts all 10 Vault-sealed secret tables under
// keyring.PrimaryKeyID() using lock-free CAS updates and counts-only audits.
func RunVaultRewrap(ctx context.Context, db *sql.DB, keyring *credvault.Keyring) (model.QueryCredentialSecretRewrapResult, error) {
	return RunVaultRewrapWithLegacyWebhookSecret(ctx, db, keyring, "")
}

// RunVaultRewrapWithLegacyWebhookSecret runs lock-free CAS rewrap across all 10
// Vault-sealed secret tables (query_credential_secrets, governance_webhooks,
// user_mfa_totp, alert_integrations, runbook_targets, im_callback_configs,
// ci_integrations, db_diagnostic_credentials, db_execution_credentials, and
// gitops_sql_integrations),
// optionally providing legacyJWTSecret so pre-v1.3.1 "wh1." webhook envelopes
// decrypt and migrate in the same pass.
func RunVaultRewrapWithLegacyWebhookSecret(
	ctx context.Context,
	db *sql.DB,
	keyring *credvault.Keyring,
	legacyJWTSecret string,
) (model.QueryCredentialSecretRewrapResult, error) {
	unified, err := RunUnifiedVaultRewrap(ctx, db, keyring, legacyJWTSecret)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	return model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   unified.PrimaryKeyID,
		TotalCount:     unified.TotalCount,
		RewrappedCount: unified.RewrappedCount,
		SkippedCount:   unified.SkippedCount,
	}, nil
}

// RunUnifiedVaultRewrap runs lock-free CAS rewrap across all 10 Vault-sealed
// secret tables and returns per-table and aggregate counts.
func RunUnifiedVaultRewrap(
	ctx context.Context,
	db *sql.DB,
	keyring *credvault.Keyring,
	legacyJWTSecret string,
) (model.UnifiedVaultRewrapResult, error) {
	if keyring == nil {
		return model.UnifiedVaultRewrapResult{}, errors.New("vault keyring is required")
	}
	repo := mysql.NewVaultSecurityRepository(db)
	return repo.RewrapAllVaultTables(ctx, keyring, legacyJWTSecret, 0)
}

// PrintVaultRewrapReport outputs only key ID and aggregate counts. Plaintext
// DSNs and ciphertexts are never printed.
func PrintVaultRewrapReport(w io.Writer, res model.QueryCredentialSecretRewrapResult) {
	fmt.Fprintln(w, "vault rewrap")
	fmt.Fprintf(w, "  primaryKeyId: %s\n", res.PrimaryKeyID)
	fmt.Fprintf(w, "  total:        %d\n", res.TotalCount)
	fmt.Fprintf(w, "  rewrapped:    %d\n", res.RewrappedCount)
	fmt.Fprintf(w, "  skipped:      %d\n", res.SkippedCount)
}
