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

// RunVaultRewrap re-encrypts all legacy-keyed query_credential_secrets rows
// under keyring.PrimaryKeyID() inside one MySQL transaction and records a
// counts-only query.credential.vault_rewrapped audit event.
func RunVaultRewrap(ctx context.Context, db *sql.DB, keyring *credvault.Keyring) (model.QueryCredentialSecretRewrapResult, error) {
	if keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("vault keyring is required")
	}
	repo := mysql.NewQueryCredentialSecretRepository(db)
	primaryKeyID := keyring.PrimaryKeyID()
	return repo.RewrapSecretsWithAudit(ctx, primaryKeyID, 0, func(rec model.QueryCredentialSecretRecord) (string, string, bool, error) {
		newCT, rewrapped, err := keyring.Rewrap(rec.CredentialRef, rec.DSNCiphertext)
		if err != nil {
			return "", "", false, fmt.Errorf("rewrap managed credential secret %q: failed to decrypt or re-encrypt", rec.CredentialRef)
		}
		if !rewrapped && rec.KeyID == primaryKeyID {
			return primaryKeyID, rec.DSNCiphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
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
