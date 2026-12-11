package serverboot

import (
	"log"
	"strings"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
)

// buildVaultKeyring constructs the unified *credvault.Keyring from local env
// keys and optional external Envelope KMS configuration (vault_transit,
// aws_kms, or http_kms). Returns nil only when both explicit key and JWT_SECRET
// are absent (minimal test fixtures).
func buildVaultKeyring(cfg config.Config) *credvault.Keyring {
	if len(cfg.CredentialEncryptionKey) == 0 && strings.TrimSpace(cfg.JWTSecret) == "" {
		return nil
	}
	kr, err := cfg.KMS.BuildKeyring(
		cfg.CredentialEncryptionKey,
		cfg.CredentialEncryptionKeyID,
		cfg.CredentialEncryptionLegacyKeys,
		cfg.JWTSecret,
	)
	if err != nil {
		log.Fatalf("credential vault kms keyring: %v", err)
	}
	return kr
}
