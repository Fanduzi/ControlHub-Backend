// Package credvault implements AES-256-GCM envelope encryption and key rotation
// for managed query target credential secrets.
package credvault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	// EnvelopeVersion is the active ciphertext envelope version prefix.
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
	// ErrInvalidEnvelope reports a ciphertext that does not conform to cv1.<keyId>.<base64url>.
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

// Keyring seals managed credential secrets with a single active AES-256-GCM
// primary key and unseals ciphertexts encrypted under the primary key or any
// configured legacy key. Every ciphertext binds both keyId and credentialRef
// into GCM AAD so a ciphertext row cannot be transplanted across credential refs.
type Keyring struct {
	primaryKeyID string
	primary      cipher.AEAD
	keys         map[string]cipher.AEAD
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

// PrimaryKeyID returns the key identifier used for newly encrypted ciphertexts.
func (k *Keyring) PrimaryKeyID() string {
	if k == nil {
		return ""
	}
	return k.primaryKeyID
}

// Encrypt seals plaintext into a cv1.<keyId>.<base64url> envelope bound via
// GCM AAD to "cv1:<keyId>:<credentialRef>".
func (k *Keyring) Encrypt(credentialRef, plaintext string) (ciphertext string, keyID string, err error) {
	if k == nil || k.primary == nil {
		return "", "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", "", err
	}
	if plaintext == "" {
		return "", "", ErrEmptyPlaintext
	}
	nonce := make([]byte, k.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", "", fmt.Errorf("generate credential secret nonce: %w", err)
	}
	aad := buildAAD(k.primaryKeyID, credentialRef)
	sealed := k.primary.Seal(nonce, nonce, []byte(plaintext), aad)
	envelope := EnvelopeVersion + "." + k.primaryKeyID + "." + base64.RawURLEncoding.EncodeToString(sealed)
	return envelope, k.primaryKeyID, nil
}

// Decrypt unseals a cv1.<keyId>.<base64url> envelope and verifies AAD binding
// against credentialRef. Errors never echo plaintext, ciphertext, or key bytes.
func (k *Keyring) Decrypt(credentialRef, ciphertext string) (string, error) {
	if k == nil || len(k.keys) == 0 {
		return "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", err
	}
	keyID, encoded, err := parseEnvelope(ciphertext)
	if err != nil {
		return "", err
	}
	aead, ok := k.keys[keyID]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return "", ErrInvalidEnvelope
	}
	ns := aead.NonceSize()
	if len(raw) <= ns {
		return "", ErrInvalidEnvelope
	}
	aad := buildAAD(keyID, credentialRef)
	plain, err := aead.Open(nil, raw[:ns], raw[ns:], aad)
	if err != nil {
		return "", ErrDecryptFailed
	}
	return string(plain), nil
}

// Rewrap decrypts ciphertext using the active primary or any configured legacy
// key and re-encrypts it under PrimaryKeyID when the envelope is sealed under a
// non-primary key. Ciphertexts already sealed under PrimaryKeyID are verified
// and returned unchanged with rewrapped=false.
func (k *Keyring) Rewrap(credentialRef, ciphertext string) (newCiphertext string, rewrapped bool, err error) {
	if k == nil || k.primary == nil || len(k.keys) == 0 {
		return "", false, ErrKeyringUninitialized
	}
	if err := validateRefForAAD(credentialRef); err != nil {
		return "", false, err
	}
	keyID, _, err := parseEnvelope(ciphertext)
	if err != nil {
		return "", false, err
	}
	plain, err := k.Decrypt(credentialRef, ciphertext)
	if err != nil {
		return "", false, err
	}
	if keyID == k.primaryKeyID {
		return ciphertext, false, nil
	}
	reencrypted, _, err := k.Encrypt(credentialRef, plain)
	if err != nil {
		return "", false, err
	}
	return reencrypted, true, nil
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
	// allowing ':' in credentialRef preserves an injective "cv1:<keyID>:<ref>"
	// AAD encoding for scoped namespaces such as "mfa-totp:<userID>".
	for _, r := range credentialRef {
		if r < 0x21 || r == 0x7f || r == '.' {
			return ErrInvalidCredentialRef
		}
	}
	return nil
}
