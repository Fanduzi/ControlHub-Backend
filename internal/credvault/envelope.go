package credvault

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

const (
	// ExternalEnvelopeVersion is the ciphertext envelope prefix for secrets
	// sealed with an external KMS-wrapped random 256-bit DEK:
	// ev1.<logicalKeyId>.<base64url(wrappedDEK)>.<base64url(nonce12 || gcmCT)>.
	ExternalEnvelopeVersion = "ev1"

	ProviderNameEnv          = "env"
	ProviderNameVaultTransit = "vault_transit"
	ProviderNameAWSKMS       = "aws_kms"
	ProviderNameHTTPKMS      = "http_kms"

	DefaultKMSTimeout     = 5 * time.Second
	DefaultUnwrapCacheTTL = 60 * time.Second
	MaxUnwrapCacheTTL     = 300 * time.Second
	MaxUnwrapCacheEntries = 256
	MaxKMSResponseBytes   = 64 * 1024
)

var (
	// ErrKMSUnavailable reports that the configured external KMS provider could
	// not complete the request. Errors never echo credentials or raw HTTP bodies.
	ErrKMSUnavailable = errors.New("external kms provider unavailable")
	// ErrKMSConfigInvalid reports invalid or incomplete KMS provider configuration.
	ErrKMSConfigInvalid = errors.New("external kms configuration invalid")
	// ErrKMSURLForbidden reports a KMS endpoint URL blocked by TLS or SSRF policy.
	ErrKMSURLForbidden = errors.New("external kms endpoint url forbidden by security policy")
	// ErrKMSResponseInvalid reports a malformed or oversized KMS wire response.
	ErrKMSResponseInvalid = errors.New("external kms returned invalid response")
)

// KMSHealthStatus summarizes a non-mutating provider health or self-test check.
// It never contains tokens, keys, or raw URLs with credentials.
type KMSHealthStatus struct {
	Provider   string `json:"provider"`
	KeyID      string `json:"keyId"`
	Healthy    bool   `json:"healthy"`
	KeyVersion string `json:"keyVersion,omitempty"`
	KeyState   string `json:"keyState,omitempty"`
	LatencyMs  int64  `json:"latencyMs"`
	Message    string `json:"message,omitempty"`
}

// EnvelopeKeyProvider abstracts external KMS data-key wrapping/unwrapping so
// plaintext secrets never cross the KMS wire — only random 32-byte DEKs.
type EnvelopeKeyProvider interface {
	// Name returns the closed provider name ("vault_transit", "aws_kms", "http_kms").
	Name() string
	// KeyID returns the validated logical key identifier matching ^[a-zA-Z0-9_-]{1,64}$.
	KeyID() string
	// GenerateDataKey returns a fresh 32-byte plaintext DEK and its KMS-wrapped
	// representation bound to aad where supported by the provider.
	GenerateDataKey(ctx context.Context, aad string) (plainDEK []byte, wrappedDEK []byte, err error)
	// DecryptDataKey unwraps wrappedDEK back into its 32-byte plaintext DEK.
	DecryptDataKey(ctx context.Context, wrappedDEK []byte, aad string) (plainDEK []byte, err error)
	// CheckHealth performs a non-mutating read-only provider availability check.
	CheckHealth(ctx context.Context) (KMSHealthStatus, error)
}

// OperationObserver optionally records low-cardinality KMS operation metrics
// (provider in env|vault_transit|aws_kms|http_kms, operation in wrap|unwrap|health,
// result in ok|error|cache_hit).
type OperationObserver func(provider, operation, result string, duration time.Duration)

// IsEnvelope reports whether ciphertext uses a recognized credvault envelope
// version prefix ("cv1." or "ev1.").
func IsEnvelope(ciphertext string) bool {
	return strings.HasPrefix(ciphertext, EnvelopeVersion+".") ||
		strings.HasPrefix(ciphertext, ExternalEnvelopeVersion+".")
}

// ParseEnvelopeHeader extracts the envelope version ("cv1" or "ev1") and
// validated logical key ID without decrypting or calling any external KMS.
func ParseEnvelopeHeader(ciphertext string) (version string, keyID string, err error) {
	if strings.HasPrefix(ciphertext, EnvelopeVersion+".") {
		kid, _, pErr := parseEnvelope(ciphertext)
		if pErr != nil {
			return "", "", pErr
		}
		return EnvelopeVersion, kid, nil
	}
	if strings.HasPrefix(ciphertext, ExternalEnvelopeVersion+".") {
		kid, _, _, pErr := parseEV1Envelope(ciphertext)
		if pErr != nil {
			return "", "", pErr
		}
		return ExternalEnvelopeVersion, kid, nil
	}
	return "", "", ErrInvalidEnvelope
}

// parseEV1Envelope strictly parses ev1.<logicalKeyId>.<b64url(wrappedDEK)>.<b64url(nonce12 || gcmCT)>.
func parseEV1Envelope(ciphertext string) (keyID string, wrappedDEK []byte, sealed []byte, err error) {
	prefix := ExternalEnvelopeVersion + "."
	if !strings.HasPrefix(ciphertext, prefix) {
		return "", nil, nil, ErrInvalidEnvelope
	}
	rest := strings.TrimPrefix(ciphertext, prefix)
	keyID, afterKey, ok := strings.Cut(rest, ".")
	if !ok || keyID == "" || afterKey == "" {
		return "", nil, nil, ErrInvalidEnvelope
	}
	if err := ValidateKeyID(keyID); err != nil {
		return "", nil, nil, ErrInvalidEnvelope
	}
	wrappedEnc, sealedEnc, ok := strings.Cut(afterKey, ".")
	if !ok || wrappedEnc == "" || sealedEnc == "" || strings.Contains(sealedEnc, ".") {
		return "", nil, nil, ErrInvalidEnvelope
	}
	wrappedDEK, err = base64.RawURLEncoding.Strict().DecodeString(wrappedEnc)
	if err != nil || len(wrappedDEK) == 0 {
		return "", nil, nil, ErrInvalidEnvelope
	}
	sealed, err = base64.RawURLEncoding.Strict().DecodeString(sealedEnc)
	if err != nil || len(sealed) == 0 {
		return "", nil, nil, ErrInvalidEnvelope
	}
	return keyID, wrappedDEK, sealed, nil
}

func buildEV1AAD(keyID, credentialRef string) []byte {
	return []byte(ExternalEnvelopeVersion + ":" + keyID + ":" + credentialRef)
}

// DeriveLogicalKeyID produces a deterministic logical key identifier strictly
// conforming to ValidateKeyID (^[a-zA-Z0-9_-]{1,64}$) so external provider
// identifiers (AWS KMS ARNs, Vault mount/key paths, HTTP KMS key names) fit
// safely in every VARCHAR(64) *_key_id column and preserve injective AAD encoding.
func DeriveLogicalKeyID(provider, externalKey string) string {
	var prefix string
	switch provider {
	case ProviderNameVaultTransit:
		prefix = "kms_vault_"
	case ProviderNameAWSKMS:
		prefix = "kms_aws_"
	case ProviderNameHTTPKMS:
		prefix = "kms_http_"
	default:
		prefix = "kms_"
	}

	raw := strings.TrimSpace(externalKey)
	sum := sha256.Sum256([]byte(provider + "\x00" + raw))
	shortHash := hex.EncodeToString(sum[:6]) // 12 lowercase hex chars

	var clean strings.Builder
	clean.Grow(len(raw))
	dirty := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			clean.WriteRune(r)
		} else {
			dirty = true
			clean.WriteByte('_')
		}
	}
	sanitized := strings.Trim(clean.String(), "_")
	for strings.Contains(sanitized, "__") {
		sanitized = strings.ReplaceAll(sanitized, "__", "_")
	}

	// If clean and short enough without collision risk, use readable form;
	// otherwise include deterministic 12-hex suffix to avoid truncation/sanitization collisions.
	if !dirty && sanitized != "" && len(prefix)+len(sanitized) <= 64 {
		candidate := prefix + sanitized
		if ValidateKeyID(candidate) == nil {
			return candidate
		}
	}

	maxBody := 64 - len(prefix) - 1 - len(shortHash)
	if len(sanitized) > maxBody {
		// Keep the tail of ARNs/paths (usually key UUID or alias) when truncating.
		sanitized = strings.TrimLeft(sanitized[len(sanitized)-maxBody:], "_")
	}
	if sanitized == "" {
		return prefix + shortHash
	}
	return prefix + sanitized + "_" + shortHash
}
