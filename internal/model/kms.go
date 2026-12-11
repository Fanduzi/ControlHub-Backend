package model

import "time"

// VaultTableSecretInventory reports non-secret encryption key hygiene counts
// for one Vault-sealed database table (zero ciphertexts or plaintext values).
type VaultTableSecretInventory struct {
	Table        string `json:"table"`
	TotalCount   int64  `json:"totalCount"`
	PrimaryCount int64  `json:"primaryCount"`
	LegacyCount  int64  `json:"legacyCount"`
}

// KMSStatusResponse is the fresh global admin response for GET /admin/security/kms-status.
// It exposes provider configuration metadata, non-mutating health status, and
// all 7 secret tables' key-rotation inventory without leaking tokens or raw URLs.
type KMSStatusResponse struct {
	Provider              string                      `json:"provider"`
	LegacyProvider        string                      `json:"legacyProvider,omitempty"`
	ActiveEnvelopeVersion string                      `json:"activeEnvelopeVersion"`
	PrimaryKeyID          string                      `json:"primaryKeyId"`
	DerivedFallback       bool                        `json:"derivedFallback"`
	LocalLegacyKeyCount   int                         `json:"localLegacyKeyCount"`
	UnwrapCacheTTLSeconds int                         `json:"unwrapCacheTtlSeconds"`
	Healthy               bool                        `json:"healthy"`
	KeyVersion            string                      `json:"keyVersion,omitempty"`
	KeyState              string                      `json:"keyState,omitempty"`
	HealthLatencyMs       int64                       `json:"healthLatencyMs"`
	HealthMessage         string                      `json:"healthMessage"`
	CheckedAt             time.Time                   `json:"checkedAt"`
	Tables                []VaultTableSecretInventory `json:"tables"`
	TotalSecrets          int64                       `json:"totalSecrets"`
	TotalLegacySecrets    int64                       `json:"totalLegacySecrets"`
}

// KMSSelfTestResponse is the fresh global admin response for POST /admin/security/kms-test.
type KMSSelfTestResponse struct {
	Provider  string    `json:"provider"`
	KeyID     string    `json:"keyId"`
	Passed    bool      `json:"passed"`
	LatencyMs int64     `json:"latencyMs"`
	Message   string    `json:"message"`
	TestedAt  time.Time `json:"testedAt"`
}

// VaultTableRewrapResult reports per-table counts from a unified 7-table vault rewrap.
type VaultTableRewrapResult struct {
	Table          string `json:"table"`
	TotalCount     int    `json:"totalCount"`
	RewrappedCount int    `json:"rewrappedCount"`
	SkippedCount   int    `json:"skippedCount"`
}

// UnifiedVaultRewrapResult reports aggregate and per-table counts across all
// 7 Vault-sealed secret tables for POST /admin/security/vault/rewrap and CLI.
type UnifiedVaultRewrapResult struct {
	Provider              string                   `json:"provider"`
	ActiveEnvelopeVersion string                   `json:"activeEnvelopeVersion"`
	PrimaryKeyID          string                   `json:"primaryKeyId"`
	TotalCount            int                      `json:"totalCount"`
	RewrappedCount        int                      `json:"rewrappedCount"`
	SkippedCount          int                      `json:"skippedCount"`
	Tables                []VaultTableRewrapResult `json:"tables"`
}
