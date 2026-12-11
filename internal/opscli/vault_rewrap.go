package opscli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

// ResolveVaultKeyring constructs the AES-256-GCM vault keyring from the exact
// same environment variables as the HTTP server (CONTROLHUB_CREDENTIAL_ENCRYPTION_*
// with zero-config JWT_SECRET derived fallback).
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
	if len(primaryKey) > 0 {
		return credvault.NewKeyring(primaryKeyID, primaryKey, legacyKeys)
	}
	jwtSecret := strings.TrimSpace(getenv("JWT_SECRET"))
	if jwtSecret == "" {
		return nil, errors.New("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY or JWT_SECRET must be set to rewrap vault secrets")
	}
	return credvault.NewDerivedKeyring(jwtSecret, legacyKeys)
}

// RunVaultRewrap re-encrypts all legacy-keyed query_credential_secrets,
// runbook_targets auth ciphertexts, AND governance_webhooks (including legacy
// pre-00052 plaintext URL backfill and path-secret re-redaction) under
// keyring.PrimaryKeyID() and records counts-only audit events.
func RunVaultRewrap(ctx context.Context, db *sql.DB, keyring *credvault.Keyring) (model.QueryCredentialSecretRewrapResult, error) {
	return RunVaultRewrapWithLegacyWebhookSecret(ctx, db, keyring, "")
}

// RunVaultRewrapWithLegacyWebhookSecret runs the full vault rewrap across
// query_credential_secrets, runbook_targets, and governance_webhooks,
// optionally providing legacyJWTSecret so pre-v1.3.1 "wh1." webhook envelopes
// decrypt and migrate onto keyring.PrimaryKeyID() in the same pass.
func RunVaultRewrapWithLegacyWebhookSecret(ctx context.Context, db *sql.DB, keyring *credvault.Keyring, legacyJWTSecret string) (model.QueryCredentialSecretRewrapResult, error) {
	if keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("vault keyring is required")
	}
	repo := mysql.NewQueryCredentialSecretRepository(db)
	primaryKeyID := keyring.PrimaryKeyID()
	credRes, err := repo.RewrapSecretsWithAudit(ctx, primaryKeyID, 0, func(rec model.QueryCredentialSecretRecord) (string, string, bool, error) {
		newCT, rewrapped, err := keyring.Rewrap(rec.CredentialRef, rec.DSNCiphertext)
		if err != nil {
			return "", "", false, fmt.Errorf("rewrap managed credential secret %q: failed to decrypt or re-encrypt", rec.CredentialRef)
		}
		if !rewrapped && rec.KeyID == primaryKeyID {
			return primaryKeyID, rec.DSNCiphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}

	targetRepo := mysql.NewRunbookTargetRepository(db)
	targetRes, err := targetRepo.RewrapRunbookTargetSecretsWithAudit(ctx, primaryKeyID, 0, func(secretRef, keyID, ciphertext string) (string, string, bool, error) {
		aad := "runbook-target-auth:" + secretRef
		newCT, rewrapped, rErr := keyring.Rewrap(aad, ciphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap runbook target secret %q: failed to decrypt or re-encrypt", secretRef)
		}
		if !rewrapped && keyID == primaryKeyID {
			return primaryKeyID, ciphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	credRes.TotalCount += targetRes.TotalCount
	credRes.RewrappedCount += targetRes.RewrappedCount
	credRes.SkippedCount += targetRes.SkippedCount

	webhookCipher, err := webhook.NewKeyringSecretCipher(keyring, legacyJWTSecret)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("initialize webhook vault cipher: %w", err)
	}
	webhookRepo := mysql.NewWebhookRepository(db)
	webhookRes, err := webhookRepo.RewrapWebhooksWithAudit(ctx, primaryKeyID, 0, func(row service.WebhookRewrapRow) (string, string, string, bool, error) {
		newURL, newURLCT, newSigCT, changed, rwErr := webhookCipher.RewrapRow(row.ID, row.URL, row.URLCiphertext, row.SigningSecretCiphertext)
		if rwErr != nil {
			return "", "", "", false, fmt.Errorf("rewrap governance webhook %d: %w", row.ID, rwErr)
		}
		return newURL, newURLCT, newSigCT, changed, nil
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	credRes.TotalCount += webhookRes.TotalCount
	credRes.RewrappedCount += webhookRes.RewrappedCount
	credRes.SkippedCount += webhookRes.SkippedCount

	imCallbackRepo := mysql.NewIMCallbackRepository(db)
	imRes, err := imCallbackRepo.RewrapIMCallbackSecretsWithAudit(ctx, primaryKeyID, 0, func(row service.IMCallbackRewrapRow) (string, string, string, string, bool, error) {
		return service.RewrapIMCallbackRow(keyring, row)
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	credRes.TotalCount += imRes.TotalCount
	credRes.RewrappedCount += imRes.RewrappedCount
	credRes.SkippedCount += imRes.SkippedCount

	ciRepo := mysql.NewCIIntegrationRepository(db)
	ciRes, err := ciRepo.RewrapCIIntegrationSecretsWithAudit(ctx, primaryKeyID, 0, func(row service.CIIntegrationRewrapRow) (string, string, bool, error) {
		return service.RewrapCIIntegrationRow(keyring, row)
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	credRes.TotalCount += ciRes.TotalCount
	credRes.RewrappedCount += ciRes.RewrappedCount
	credRes.SkippedCount += ciRes.SkippedCount
	return credRes, nil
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
