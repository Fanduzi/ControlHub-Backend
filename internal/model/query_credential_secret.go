package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// QueryCredentialSecretSource reports where a configured credentialRef resolves
// its secret material from without exposing any secret bytes.
type QueryCredentialSecretSource string

const (
	// QueryCredentialSecretSourceManaged indicates an AES-256-GCM managed secret in DB.
	QueryCredentialSecretSourceManaged QueryCredentialSecretSource = "managed"
	// QueryCredentialSecretSourceEnv indicates a process environment variable fallback.
	QueryCredentialSecretSourceEnv QueryCredentialSecretSource = "env"
	// QueryCredentialSecretSourceUnconfigured indicates neither managed nor env secret is available.
	QueryCredentialSecretSourceUnconfigured QueryCredentialSecretSource = "unconfigured"
)

// MaxQueryCredentialSecretDSNBytes caps write-only DSN payloads stored in the
// managed credential vault.
const MaxQueryCredentialSecretDSNBytes = 2048

// QueryCredentialSecretRecord is the internal persistence record for an
// encrypted managed query target credential secret. Never serialize this struct
// into HTTP responses or audit logs.
type QueryCredentialSecretRecord struct {
	ID              uint64    `json:"-"`
	CredentialRef   string    `json:"credentialRef"`
	KeyID           string    `json:"keyId"`
	DSNCiphertext   string    `json:"-"`
	UpdatedByUserID uint64    `json:"updatedByUserId"`
	RotatedAt       time.Time `json:"rotatedAt"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// QueryCredentialSecretSummary is the API-safe metadata projection for a
// managed query target credential secret. It NEVER carries DSN, password,
// host, port, or ciphertext material.
type QueryCredentialSecretSummary struct {
	CredentialRef   string    `json:"credentialRef"`
	KeyID           string    `json:"keyId"`
	UpdatedByUserID uint64    `json:"updatedByUserId"`
	RotatedAt       time.Time `json:"rotatedAt"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
	HasEnvFallback  bool      `json:"hasEnvFallback"`
}

// QueryCredentialSecretListResponse is the response envelope for
// GET /admin/query-credential-secrets.
type QueryCredentialSecretListResponse struct {
	Items []QueryCredentialSecretSummary `json:"items"`
}

// QueryCredentialSecretUpsertInput carries the write-only DSN payload for
// PUT /admin/query-credential-secrets/{credentialRef}.
type QueryCredentialSecretUpsertInput struct {
	DSN string `json:"dsn"`
}

// QueryCredentialSecretRewrapResult reports metadata-only counts after
// re-encrypting legacy-keyed query credential secrets under the active primary key.
type QueryCredentialSecretRewrapResult struct {
	PrimaryKeyID   string `json:"primaryKeyId"`
	TotalCount     int    `json:"totalCount"`
	RewrappedCount int    `json:"rewrappedCount"`
	SkippedCount   int    `json:"skippedCount"`
}

// ValidateQueryCredentialSecretDSN enforces strict bounds and character hygiene
// on a write-only managed credential DSN without ever echoing the DSN value.
func ValidateQueryCredentialSecretDSN(dsn string) error {
	if !utf8.ValidString(dsn) {
		return errors.New("dsn must be valid UTF-8")
	}
	if dsn == "" || strings.TrimSpace(dsn) == "" {
		return errors.New("dsn is required")
	}
	if len(dsn) > MaxQueryCredentialSecretDSNBytes {
		return fmt.Errorf("dsn must not exceed %d bytes", MaxQueryCredentialSecretDSNBytes)
	}
	for _, r := range dsn {
		if r < 0x20 || r == 0x7f {
			return errors.New("dsn must not contain control characters")
		}
	}
	return nil
}
