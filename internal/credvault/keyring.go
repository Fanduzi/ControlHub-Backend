// Package credvault implements AES-256-GCM envelope encryption, external KMS
// DEK wrapping (ev1.), and key rotation for ControlHub's managed secrets.
package credvault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	// EnvelopeVersion is the local AES-256-GCM ciphertext envelope prefix.
	EnvelopeVersion = "cv1"
	// DefaultPrimaryKeyID is used when an explicit primary encryption key is
	// configured without an explicit key ID.
	DefaultPrimaryKeyID = "primary"
	// DerivedKeyID identifies the domain-separated key derived from JWT_SECRET
	// when no explicit CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY is provided.
	DerivedKeyID = "derived-v1"
	// KeySizeBytes is the required AES-256 key length in bytes.
	KeySizeBytes = 32

	derivedKeyDomainPrefix = "controlhub:query-credential-vault:v1:"
)

var (
	keyIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

	// ErrKeyringUninitialized reports an operation against a nil or uninitialized keyring.
	ErrKeyringUninitialized = errors.New("credential keyring not initialized")
	// ErrInvalidKeyID reports a key identifier outside ^[a-zA-Z0-9_-]{1,64}$.
	ErrInvalidKeyID = errors.New("credential encryption key id must match ^[a-zA-Z0-9_-]{1,64}$")
	// ErrInvalidKeyLength reports an AES-256 key that is not exactly 32 bytes.
	ErrInvalidKeyLength = errors.New("credential encryption key must be exactly 32 bytes")
	// ErrDuplicateKeyID reports colliding primary or legacy key identifiers.
	ErrDuplicateKeyID = errors.New("duplicate credential encryption key id")
	// ErrInvalidCredentialRef reports an empty or malformed credential reference.
	ErrInvalidCredentialRef = errors.New("credential reference is invalid for encryption")
	// ErrEmptyPlaintext reports an attempt to encrypt an empty secret.
	ErrEmptyPlaintext = errors.New("credential secret plaintext must not be empty")
	// ErrInvalidEnvelope reports a ciphertext that does not conform to cv1 or ev1 format.
	ErrInvalidEnvelope = errors.New("invalid credential secret ciphertext envelope")
	// ErrUnknownKeyID reports a ciphertext encrypted under a key ID not loaded in the keyring.
	ErrUnknownKeyID = errors.New("credential secret encrypted with unknown key id")
	// ErrDecryptFailed reports authenticated decryption failure (tampered ciphertext,
	// mismatched credentialRef AAD, or wrong key). It never echoes plaintext or key bytes.
	ErrDecryptFailed = errors.New("failed to decrypt credential secret")
)

// ValidateKeyID enforces the closed key identifier grammar ^[a-zA-Z0-9_-]{1,64}$.
func ValidateKeyID(keyID string) error {
	if !keyIDPattern.MatchString(keyID) {
		return ErrInvalidKeyID
	}
	return nil
}

// Keyring seals managed secrets with either a local AES-256-GCM primary key
// (cv1.<keyId>.*) or an external EnvelopeKeyProvider (ev1.<logicalKeyId>.*),
// while seamlessly unsealing legacy cv1.* and optional rollback ev1.* envelopes.
type Keyring struct {
	primaryKeyID           string
	primary                cipher.AEAD
	keys                   map[string]cipher.AEAD
	externalProvider       EnvelopeKeyProvider
	legacyExternalProvider EnvelopeKeyProvider
	unwrapCache            *UnwrapCache
	cacheTTL               time.Duration
	observer               OperationObserver
}

// NewKeyring constructs a Keyring from an explicit 32-byte primary AES-256 key
// and optional legacy decryption keys keyed by keyId.
func NewKeyring(primaryKeyID string, primaryKey []byte, legacyKeys map[string][]byte) (*Keyring, error) {
	if err := ValidateKeyID(primaryKeyID); err != nil {
		return nil, err
	}
	primaryAEAD, err := newGCM(primaryKey)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]cipher.AEAD, 1+len(legacyKeys))
	keys[primaryKeyID] = primaryAEAD

	for keyID, raw := range legacyKeys {
		if err := ValidateKeyID(keyID); err != nil {
			return nil, fmt.Errorf("legacy key %q: %w", keyID, err)
		}
		if _, exists := keys[keyID]; exists {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateKeyID, keyID)
		}
		aead, err := newGCM(raw)
		if err != nil {
			return nil, fmt.Errorf("legacy key %q: %w", keyID, err)
		}
		keys[keyID] = aead
	}

	return &Keyring{
		primaryKeyID: primaryKeyID,
		primary:      primaryAEAD,
		keys:         keys,
	}, nil
}

// NewDerivedKeyring constructs a zero-config Keyring whose primary key is
// deterministically derived from jwtSecret using domain-separated SHA-256 under
// key ID "derived-v1", plus any optional legacy keys.
func NewDerivedKeyring(jwtSecret string, legacyKeys map[string][]byte) (*Keyring, error) {
	trimmed := strings.TrimSpace(jwtSecret)
	if trimmed == "" {
		return nil, errors.New("credential keyring requires non-empty master secret")
	}
	sum := sha256.Sum256([]byte(derivedKeyDomainPrefix + trimmed))
	return NewKeyring(DerivedKeyID, sum[:], legacyKeys)
}

// WithExternalProvider configures an active external KMS EnvelopeKeyProvider
// (vault_transit, aws_kms, or http_kms) for new ev1. writes while keeping all
// local cv1. keys loaded for zero-downtime decryption and vault rewrap.
func (k *Keyring) WithExternalProvider(provider EnvelopeKeyProvider, unwrapCacheTTL time.Duration) (*Keyring, error) {
	if k == nil {
		return nil, ErrKeyringUninitialized
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: external KMS provider is required", ErrKMSConfigInvalid)
	}
	if err := ValidateKeyID(provider.KeyID()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKMSConfigInvalid, err)
	}
	if unwrapCacheTTL < 0 || unwrapCacheTTL > MaxUnwrapCacheTTL {
		return nil, fmt.Errorf("%w: unwrap cache TTL must be between 0s and %s", ErrKMSConfigInvalid, MaxUnwrapCacheTTL)
	}
	cp := *k
	cp.externalProvider = provider
	cp.cacheTTL = unwrapCacheTTL
	cp.unwrapCache = NewUnwrapCache(MaxUnwrapCacheEntries, unwrapCacheTTL, nil)
	return &cp, nil
}

// WithLegacyExternalProvider attaches a read-only external KMS provider for
// decrypting ev1. envelopes during rollback to local env or migration between
// external KMS providers.
func (k *Keyring) WithLegacyExternalProvider(provider EnvelopeKeyProvider, unwrapCacheTTL time.Duration) (*Keyring, error) {
	if k == nil {
		return nil, ErrKeyringUninitialized
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: legacy external KMS provider is required", ErrKMSConfigInvalid)
	}
	if err := ValidateKeyID(provider.KeyID()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKMSConfigInvalid, err)
	}
	if k.externalProvider != nil && k.externalProvider.KeyID() == provider.KeyID() {
		return nil, fmt.Errorf("%w: legacy KMS logical key ID collides with active KMS key ID %s", ErrDuplicateKeyID, provider.KeyID())
	}
	if unwrapCacheTTL < 0 || unwrapCacheTTL > MaxUnwrapCacheTTL {
		return nil, fmt.Errorf("%w: unwrap cache TTL must be between 0s and %s", ErrKMSConfigInvalid, MaxUnwrapCacheTTL)
	}
	cp := *k
	cp.legacyExternalProvider = provider
	if cp.unwrapCache == nil && unwrapCacheTTL > 0 {
		cp.cacheTTL = unwrapCacheTTL
		cp.unwrapCache = NewUnwrapCache(MaxUnwrapCacheEntries, unwrapCacheTTL, nil)
	}
	return &cp, nil
}

// WithObserver attaches an optional low-cardinality operation telemetry hook.
func (k *Keyring) WithObserver(fn OperationObserver) *Keyring {
	if k == nil {
		return nil
	}
	k.observer = fn
	return k
}

// Close zeroes any cached unwrapped DEKs and releases idle KMS HTTP connections.
func (k *Keyring) Close() {
	if k == nil {
		return
	}
	if k.unwrapCache != nil {
		k.unwrapCache.Close()
	}
	if closer, ok := k.externalProvider.(io.Closer); ok && closer != nil {
		_ = closer.Close()
	}
	if closer, ok := k.legacyExternalProvider.(io.Closer); ok && closer != nil {
		_ = closer.Close()
	}
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySizeBytes {
		return nil, ErrInvalidKeyLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create credential aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create credential gcm: %w", err)
	}
	return aead, nil
}

// PrimaryKeyID returns the logical key identifier used for newly encrypted ciphertexts.
func (k *Keyring) PrimaryKeyID() string {
	if k == nil {
		return ""
	}
	if k.externalProvider != nil {
		return k.externalProvider.KeyID()
	}
	return k.primaryKeyID
}

// ProviderName returns the active KMS provider name ("env", "vault_transit",
// "aws_kms", or "http_kms").
func (k *Keyring) ProviderName() string {
	if k == nil || k.externalProvider == nil {
		return ProviderNameEnv
	}
	return k.externalProvider.Name()
}

// LegacyProviderName returns the configured read-only rollback KMS provider name, if any.
func (k *Keyring) LegacyProviderName() string {
	if k == nil || k.legacyExternalProvider == nil {
		return ""
	}
	return k.legacyExternalProvider.Name()
}

// IsExternalKMS reports whether new writes use an external EnvelopeKeyProvider.
func (k *Keyring) IsExternalKMS() bool {
	return k != nil && k.externalProvider != nil
}

// IsDerivedFallback reports whether the active provider is local env using the
// zero-config JWT_SECRET-derived fallback key ("derived-v1").
func (k *Keyring) IsDerivedFallback() bool {
	return k != nil && k.externalProvider == nil && k.primaryKeyID == DerivedKeyID
}

// ActiveEnvelopeVersion returns "ev1" when an external KMS provider is active,
// or "cv1" for the local env provider.
func (k *Keyring) ActiveEnvelopeVersion() string {
	if k != nil && k.externalProvider != nil {
		return ExternalEnvelopeVersion
	}
	return EnvelopeVersion
}

// UnwrapCacheTTL returns the active DEK unwrap cache TTL (0 when disabled or env-only).
func (k *Keyring) UnwrapCacheTTL() time.Duration {
	if k == nil || k.unwrapCache == nil {
		return 0
	}
	return k.cacheTTL
}

// LocalLegacyKeyCount returns the number of loaded local legacy cv1 decryption keys.
func (k *Keyring) LocalLegacyKeyCount() int {
	if k == nil || len(k.keys) == 0 {
		return 0
	}
	if k.externalProvider != nil {
		return len(k.keys)
	}
	if len(k.keys) > 0 {
		return len(k.keys) - 1
	}
	return 0
}

// NeedsRewrap reports whether ciphertext is sealed under a different envelope
// version or logical key ID than the currently active primary provider.
func (k *Keyring) NeedsRewrap(ciphertext string) bool {
	if k == nil {
		return false
	}
	ver, keyID, err := ParseEnvelopeHeader(ciphertext)
	if err != nil {
		return true
	}
	return ver != k.ActiveEnvelopeVersion() || keyID != k.PrimaryKeyID()
}

func (k *Keyring) observe(provider, op, result string, start time.Time) {
	if k != nil && k.observer != nil {
		k.observer(provider, op, result, time.Since(start))
	}
}

// Encrypt seals plaintext using the active provider with a bounded timeout for
// external KMS calls.
func (k *Keyring) Encrypt(credentialRef, plaintext string) (ciphertext string, keyID string, err error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if k != nil && k.externalProvider != nil {
		ctx, cancel = context.WithTimeout(ctx, DefaultKMSTimeout)
		defer cancel()
	}
	return k.EncryptContext(ctx, credentialRef, plaintext)
}

// EncryptContext seals plaintext into either ev1.<logicalKeyId>.<b64(wrappedDEK)>.<b64(nonce||ct)>
// (when an external KMS provider is configured) or cv1.<keyId>.<b64(nonce||ct)>
// (local env provider). Plaintext secrets never cross the KMS wire.
func (k *Keyring) EncryptContext(ctx context.Context, credentialRef, plaintext string) (ciphertext string, keyID string, err error) {
	if k == nil || (k.externalProvider == nil && k.primary == nil) {
		return "", "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", "", err
	}
	if plaintext == "" {
		return "", "", ErrEmptyPlaintext
	}

	if k.externalProvider != nil {
		start := time.Now()
		logicalKeyID := k.externalProvider.KeyID()
		aad := buildEV1AAD(logicalKeyID, credentialRef)
		plainDEK, wrappedDEK, err := k.externalProvider.GenerateDataKey(ctx, string(aad))
		if err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return "", "", err
		}
		defer clear(plainDEK)
		if len(plainDEK) != KeySizeBytes || len(wrappedDEK) == 0 {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return "", "", ErrKMSResponseInvalid
		}
		aead, err := newGCM(plainDEK)
		if err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return "", "", err
		}
		nonce := make([]byte, aead.NonceSize())
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return "", "", fmt.Errorf("generate credential secret nonce: %w", err)
		}
		sealed := aead.Seal(nonce, nonce, []byte(plaintext), aad)
		envelope := ExternalEnvelopeVersion + "." + logicalKeyID + "." +
			base64.RawURLEncoding.EncodeToString(wrappedDEK) + "." +
			base64.RawURLEncoding.EncodeToString(sealed)
		k.observe(k.externalProvider.Name(), "wrap", "ok", start)
		return envelope, logicalKeyID, nil
	}

	start := time.Now()
	nonce := make([]byte, k.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		k.observe(ProviderNameEnv, "wrap", "error", start)
		return "", "", fmt.Errorf("generate credential secret nonce: %w", err)
	}
	aad := buildAAD(k.primaryKeyID, credentialRef)
	sealed := k.primary.Seal(nonce, nonce, []byte(plaintext), aad)
	envelope := EnvelopeVersion + "." + k.primaryKeyID + "." + base64.RawURLEncoding.EncodeToString(sealed)
	k.observe(ProviderNameEnv, "wrap", "ok", start)
	return envelope, k.primaryKeyID, nil
}

// EncryptLocal seals short-lived operational tokens (such as stateless
// multi-replica remediation observation handles) strictly with the local
// AES-256-GCM primary key (cv1.<keyId>.*), avoiding per-item external KMS
// GenerateDataKey RPCs while remaining unsealable via DecryptContext across all
// replicas sharing the local keyset.
func (k *Keyring) EncryptLocal(credentialRef, plaintext string) (ciphertext string, keyID string, err error) {
	if k == nil || k.primary == nil {
		return "", "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", "", err
	}
	if plaintext == "" {
		return "", "", ErrEmptyPlaintext
	}
	start := time.Now()
	nonce := make([]byte, k.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		k.observe(ProviderNameEnv, "wrap", "error", start)
		return "", "", fmt.Errorf("generate local envelope nonce: %w", err)
	}
	aad := buildAAD(k.primaryKeyID, credentialRef)
	sealed := k.primary.Seal(nonce, nonce, []byte(plaintext), aad)
	envelope := EnvelopeVersion + "." + k.primaryKeyID + "." + base64.RawURLEncoding.EncodeToString(sealed)
	k.observe(ProviderNameEnv, "wrap", "ok", start)
	return envelope, k.primaryKeyID, nil
}

// Decrypt unseals either a cv1. or ev1. ciphertext envelope with a bounded
// timeout for external KMS unwrap RPCs.
func (k *Keyring) Decrypt(credentialRef, ciphertext string) (string, error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if strings.HasPrefix(ciphertext, ExternalEnvelopeVersion+".") {
		ctx, cancel = context.WithTimeout(ctx, DefaultKMSTimeout)
		defer cancel()
	}
	return k.DecryptContext(ctx, credentialRef, ciphertext)
}

// DecryptContext unseals a cv1. or ev1. envelope and verifies AAD binding
// against credentialRef. Errors never echo plaintext, ciphertext, or key bytes.
func (k *Keyring) DecryptContext(ctx context.Context, credentialRef, ciphertext string) (string, error) {
	if k == nil || (len(k.keys) == 0 && k.externalProvider == nil && k.legacyExternalProvider == nil) {
		return "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", err
	}

	if strings.HasPrefix(ciphertext, ExternalEnvelopeVersion+".") {
		return k.decryptEV1Context(ctx, credentialRef, ciphertext)
	}

	start := time.Now()
	keyID, encoded, err := parseEnvelope(ciphertext)
	if err != nil {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return "", err
	}
	aead, ok := k.keys[keyID]
	if !ok {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return "", fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return "", ErrInvalidEnvelope
	}
	ns := aead.NonceSize()
	if len(raw) <= ns {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return "", ErrInvalidEnvelope
	}
	aad := buildAAD(keyID, credentialRef)
	plain, err := aead.Open(nil, raw[:ns], raw[ns:], aad)
	if err != nil {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return "", ErrDecryptFailed
	}
	k.observe(ProviderNameEnv, "unwrap", "ok", start)
	return string(plain), nil
}

func (k *Keyring) decryptEV1Context(ctx context.Context, credentialRef, ciphertext string) (string, error) {
	keyID, wrappedDEK, sealed, err := parseEV1Envelope(ciphertext)
	if err != nil {
		return "", err
	}
	provider := k.resolveEV1Provider(keyID)
	if provider == nil {
		return "", fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
	}

	start := time.Now()
	aad := buildEV1AAD(keyID, credentialRef)
	plainDEK, cacheHit, err := k.unwrapCache.GetOrUnwrap(
		ctx,
		provider.Name(),
		keyID,
		wrappedDEK,
		string(aad),
		func(callCtx context.Context) ([]byte, error) {
			return provider.DecryptDataKey(callCtx, wrappedDEK, string(aad))
		},
	)
	if err != nil {
		k.observe(provider.Name(), "unwrap", "error", start)
		return "", err
	}
	defer clear(plainDEK)

	aead, err := newGCM(plainDEK)
	if err != nil {
		k.observe(provider.Name(), "unwrap", "error", start)
		return "", ErrDecryptFailed
	}
	ns := aead.NonceSize()
	if len(sealed) <= ns {
		k.observe(provider.Name(), "unwrap", "error", start)
		return "", ErrInvalidEnvelope
	}
	plain, err := aead.Open(nil, sealed[:ns], sealed[ns:], aad)
	if err != nil {
		k.observe(provider.Name(), "unwrap", "error", start)
		return "", ErrDecryptFailed
	}
	if cacheHit {
		k.observe(provider.Name(), "unwrap", "cache_hit", start)
	} else {
		k.observe(provider.Name(), "unwrap", "ok", start)
	}
	return string(plain), nil
}

func (k *Keyring) resolveEV1Provider(keyID string) EnvelopeKeyProvider {
	if k.externalProvider != nil && k.externalProvider.KeyID() == keyID {
		return k.externalProvider
	}
	if k.legacyExternalProvider != nil && k.legacyExternalProvider.KeyID() == keyID {
		return k.legacyExternalProvider
	}
	return nil
}

// Rewrap decrypts ciphertext using the active or legacy keys/providers and
// re-encrypts it under the active primary provider and key ID when needed.
func (k *Keyring) Rewrap(credentialRef, ciphertext string) (newCiphertext string, rewrapped bool, err error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if k != nil && (k.externalProvider != nil || k.legacyExternalProvider != nil || strings.HasPrefix(ciphertext, ExternalEnvelopeVersion+".")) {
		ctx, cancel = context.WithTimeout(ctx, 2*DefaultKMSTimeout)
		defer cancel()
	}
	return k.RewrapContext(ctx, credentialRef, ciphertext)
}

// RewrapContext decrypts ciphertext under ctx and re-encrypts it under the
// active provider and PrimaryKeyID whenever NeedsRewrap(ciphertext) is true.
func (k *Keyring) RewrapContext(ctx context.Context, credentialRef, ciphertext string) (newCiphertext string, rewrapped bool, err error) {
	if k == nil || (k.externalProvider == nil && k.primary == nil) {
		return "", false, ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", false, err
	}
	plain, err := k.DecryptContext(ctx, credentialRef, ciphertext)
	if err != nil {
		return "", false, err
	}
	if !k.NeedsRewrap(ciphertext) {
		return ciphertext, false, nil
	}
	reencrypted, _, err := k.EncryptContext(ctx, credentialRef, plain)
	if err != nil {
		return "", false, err
	}
	return reencrypted, true, nil
}

// CheckHealth performs a non-mutating read-only provider availability check.
func (k *Keyring) CheckHealth(ctx context.Context) (KMSHealthStatus, error) {
	if k == nil || (k.externalProvider == nil && k.primary == nil) {
		return KMSHealthStatus{Provider: ProviderNameEnv, Healthy: false, Message: "keyring not initialized"}, ErrKeyringUninitialized
	}
	if k.externalProvider == nil {
		start := time.Now()
		k.observe(ProviderNameEnv, "health", "ok", start)
		return KMSHealthStatus{
			Provider: ProviderNameEnv,
			KeyID:    k.primaryKeyID,
			Healthy:  true,
			KeyState: "Enabled",
			Message:  "local env AES-256-GCM keyring ready",
		}, nil
	}
	start := time.Now()
	status, err := k.externalProvider.CheckHealth(ctx)
	if err != nil {
		k.observe(k.externalProvider.Name(), "health", "error", start)
		return status, err
	}
	k.observe(k.externalProvider.Name(), "health", "ok", start)
	return status, nil
}

// SelfTest executes an ephemeral 32-byte random-key wrap + unwrap round-trip
// bypassing the unwrap cache with zero database mutations and full buffer zeroing.
func (k *Keyring) SelfTest(ctx context.Context) (KMSHealthStatus, error) {
	start := time.Now()
	if k == nil || (k.externalProvider == nil && k.primary == nil) {
		return KMSHealthStatus{Provider: ProviderNameEnv, Healthy: false, Message: "keyring not initialized"}, ErrKeyringUninitialized
	}
	probe := make([]byte, KeySizeBytes)
	if _, err := io.ReadFull(rand.Reader, probe); err != nil {
		return KMSHealthStatus{Provider: k.ProviderName(), KeyID: k.PrimaryKeyID(), Healthy: false, Message: "entropy generation failed"}, err
	}
	defer clear(probe)
	probeRef := "kms-self-test:" + base64.RawURLEncoding.EncodeToString(probe[:8])

	if k.externalProvider == nil {
		ct, _, err := k.EncryptContext(ctx, probeRef, base64.RawURLEncoding.EncodeToString(probe))
		if err != nil {
			return KMSHealthStatus{Provider: ProviderNameEnv, KeyID: k.primaryKeyID, Healthy: false, LatencyMs: time.Since(start).Milliseconds(), Message: "local encrypt self-test failed"}, err
		}
		got, err := k.DecryptContext(ctx, probeRef, ct)
		if err != nil || subtle.ConstantTimeCompare([]byte(got), []byte(base64.RawURLEncoding.EncodeToString(probe))) != 1 {
			return KMSHealthStatus{Provider: ProviderNameEnv, KeyID: k.primaryKeyID, Healthy: false, LatencyMs: time.Since(start).Milliseconds(), Message: "local decrypt self-test failed"}, ErrDecryptFailed
		}
		return KMSHealthStatus{
			Provider:  ProviderNameEnv,
			KeyID:     k.primaryKeyID,
			Healthy:   true,
			KeyState:  "Enabled",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "local AES-256-GCM wrap/unwrap self-test succeeded",
		}, nil
	}

	aad := string(buildEV1AAD(k.externalProvider.KeyID(), probeRef))
	plainDEK, wrappedDEK, err := k.externalProvider.GenerateDataKey(ctx, aad)
	if err != nil {
		return KMSHealthStatus{
			Provider:  k.externalProvider.Name(),
			KeyID:     k.externalProvider.KeyID(),
			Healthy:   false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "external KMS GenerateDataKey self-test failed",
		}, err
	}
	defer clear(plainDEK)

	unwrappedDEK, err := k.externalProvider.DecryptDataKey(ctx, wrappedDEK, aad)
	if err != nil {
		return KMSHealthStatus{
			Provider:  k.externalProvider.Name(),
			KeyID:     k.externalProvider.KeyID(),
			Healthy:   false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "external KMS DecryptDataKey self-test failed",
		}, err
	}
	defer clear(unwrappedDEK)

	if len(plainDEK) != KeySizeBytes || subtle.ConstantTimeCompare(plainDEK, unwrappedDEK) != 1 {
		return KMSHealthStatus{
			Provider:  k.externalProvider.Name(),
			KeyID:     k.externalProvider.KeyID(),
			Healthy:   false,
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "external KMS DEK round-trip mismatch",
		}, ErrDecryptFailed
	}

	return KMSHealthStatus{
		Provider:  k.externalProvider.Name(),
		KeyID:     k.externalProvider.KeyID(),
		Healthy:   true,
		KeyState:  "Enabled",
		LatencyMs: time.Since(start).Milliseconds(),
		Message:   "external KMS wrap/unwrap round-trip self-test succeeded",
	}, nil
}

func parseEnvelope(ciphertext string) (keyID string, encoded string, err error) {
	prefix := EnvelopeVersion + "."
	if !strings.HasPrefix(ciphertext, prefix) {
		return "", "", ErrInvalidEnvelope
	}
	rest := strings.TrimPrefix(ciphertext, prefix)
	keyID, encoded, ok := strings.Cut(rest, ".")
	if !ok || keyID == "" || encoded == "" || strings.Contains(encoded, ".") {
		return "", "", ErrInvalidEnvelope
	}
	if err := ValidateKeyID(keyID); err != nil {
		return "", "", ErrInvalidEnvelope
	}
	return keyID, encoded, nil
}

func buildAAD(keyID, credentialRef string) []byte {
	return []byte(EnvelopeVersion + ":" + keyID + ":" + credentialRef)
}

func validateRefForAAD(credentialRef string) error {
	if credentialRef == "" || len(credentialRef) > 128 {
		return ErrInvalidCredentialRef
	}
	// keyID strictly matches ^[a-zA-Z0-9_-]{1,64}$ (never contains ':'), so
	// allowing ':' in credentialRef preserves an injective "<ver>:<keyID>:<ref>"
	// AAD encoding for scoped namespaces such as "mfa-totp:<userID>".
	for _, r := range credentialRef {
		if r < 0x21 || r == 0x7f || r == '.' {
			return ErrInvalidCredentialRef
		}
	}
	return nil
}
