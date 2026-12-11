// Package webhook implements governed outbound webhook secret encryption,
// dial-time SSRF protection, HMAC-SHA256 signing, and bounded async delivery.
package webhook

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fan/controlhub/internal/credvault"
)

const (
	secretEnvelopePrefix = "wh1."
	legacyWH1KeyID       = "wh1"
)

// ErrLegacyWebhookSecretRequired is returned when a pre-v1.3.1 "wh1." webhook
// ciphertext is encountered without the legacy JWT_SECRET master key available.
var ErrLegacyWebhookSecretRequired = errors.New("legacy wh1 webhook ciphertext requires JWT_SECRET to decrypt")

// WebhookURLAAD returns the AES-GCM AAD binding a cv1. url_ciphertext envelope
// strictly to one governance_webhooks row and the URL column.
func WebhookURLAAD(webhookID uint64) string {
	return fmt.Sprintf("governance-webhook-url:%d", webhookID)
}

// WebhookSecretAAD returns the AES-GCM AAD binding a cv1. signing_secret_ciphertext
// envelope strictly to one governance_webhooks row and the signing secret column.
func WebhookSecretAAD(webhookID uint64) string {
	return fmt.Sprintf("governance-webhook-secret:%d", webhookID)
}

// SecretCipher encrypts and decrypts webhook signing secrets and full webhook
// URLs at rest using AES-256-GCM. When a credvault.Keyring is attached, new
// ciphertexts seal under the active rotating vault primary key ("cv1.<keyId>.")
// with per-row, per-column AAD, while legacy "wh1." ciphertexts and earlier
// "cv1.derived-v1." envelopes derived from JWT_SECRET remain transparently
// decryptable and rewrappable.
type SecretCipher struct {
	aead           cipher.AEAD
	keyring        *credvault.Keyring
	derivedKeyring *credvault.Keyring
}

// NewSecretCipher constructs a SecretCipher from masterSecret (using legacy wh1
// envelopes for writes while also supporting decryption of derived-v1 vault
// envelopes derived from the same masterSecret).
func NewSecretCipher(masterSecret string) (*SecretCipher, error) {
	aead, err := deriveWH1AEAD(masterSecret)
	if err != nil {
		return nil, err
	}
	derivedKR, err := credvault.NewDerivedKeyring(masterSecret, nil)
	if err != nil {
		return nil, fmt.Errorf("derive webhook fallback keyring: %w", err)
	}
	return &SecretCipher{aead: aead, derivedKeyring: derivedKR}, nil
}

// NewKeyringSecretCipher constructs a SecretCipher backed by keyring, with an
// optional legacyMasterSecret enabling transparent decryption and rewrap of
// both pre-v1.3.1 "wh1." ciphertexts and earlier "cv1.derived-v1." ciphertexts.
func NewKeyringSecretCipher(keyring *credvault.Keyring, legacyMasterSecret string) (*SecretCipher, error) {
	if keyring == nil {
		return nil, errors.New("webhook vault keyring is required")
	}
	c := &SecretCipher{keyring: keyring}
	if strings.TrimSpace(legacyMasterSecret) != "" {
		aead, err := deriveWH1AEAD(legacyMasterSecret)
		if err != nil {
			return nil, err
		}
		derivedKR, err := credvault.NewDerivedKeyring(legacyMasterSecret, nil)
		if err != nil {
			return nil, fmt.Errorf("derive legacy webhook fallback keyring: %w", err)
		}
		c.aead = aead
		c.derivedKeyring = derivedKR
	}
	return c, nil
}

// WithKeyring attaches a rotating credvault.Keyring so new encryptions seal
// under keyring.PrimaryKeyID() while existing wh1 and derived-v1 ciphertexts
// continue to decrypt and rewrap cleanly.
func (c *SecretCipher) WithKeyring(keyring *credvault.Keyring) *SecretCipher {
	if c == nil || keyring == nil {
		return c
	}
	cp := *c
	cp.keyring = keyring
	return &cp
}

func deriveWH1AEAD(masterSecret string) (cipher.AEAD, error) {
	trimmed := strings.TrimSpace(masterSecret)
	if trimmed == "" {
		return nil, errors.New("webhook cipher requires non-empty master secret")
	}
	sum := sha256.Sum256([]byte("controlhub:webhook-secret:v1:" + trimmed))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, fmt.Errorf("create webhook aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create webhook gcm: %w", err)
	}
	return aead, nil
}

// PrimaryKeyID returns the active encryption key identifier used for newly
// sealed webhook ciphertexts ("wh1" when no rotating keyring is attached).
func (c *SecretCipher) PrimaryKeyID() string {
	if c == nil {
		return ""
	}
	if c.keyring != nil {
		return c.keyring.PrimaryKeyID()
	}
	if c.aead != nil {
		return legacyWH1KeyID
	}
	return ""
}

// EncryptURL seals a webhook destination URL bound to webhookID's URL column.
func (c *SecretCipher) EncryptURL(webhookID uint64, rawURL string) (string, error) {
	if webhookID == 0 {
		return "", errors.New("webhook id must be positive to encrypt url")
	}
	return c.EncryptFor(WebhookURLAAD(webhookID), rawURL)
}

// DecryptURL unseals a webhook destination URL bound to webhookID's URL column
// (or a legacy pre-v1.3.1 wh1 envelope).
func (c *SecretCipher) DecryptURL(webhookID uint64, ciphertext string) (string, error) {
	if webhookID == 0 {
		return "", errors.New("webhook id must be positive to decrypt url")
	}
	return c.DecryptFor(WebhookURLAAD(webhookID), ciphertext)
}

// EncryptSigningSecret seals a webhook HMAC signing secret bound to webhookID's
// signing_secret_ciphertext column.
func (c *SecretCipher) EncryptSigningSecret(webhookID uint64, secret string) (string, error) {
	if webhookID == 0 {
		return "", errors.New("webhook id must be positive to encrypt signing secret")
	}
	return c.EncryptFor(WebhookSecretAAD(webhookID), secret)
}

// DecryptSigningSecret unseals a webhook HMAC signing secret bound to
// webhookID's signing_secret_ciphertext column (or a legacy pre-v1.3.1 wh1
// envelope).
func (c *SecretCipher) DecryptSigningSecret(webhookID uint64, ciphertext string) (string, error) {
	if webhookID == 0 {
		return "", errors.New("webhook id must be positive to decrypt signing secret")
	}
	return c.DecryptFor(WebhookSecretAAD(webhookID), ciphertext)
}

// EncryptFor seals plaintext into a versioned base64url envelope bound to aad
// when a rotating keyring is configured, or into a legacy wh1 envelope when no
// keyring is attached.
func (c *SecretCipher) EncryptFor(aad, plaintext string) (string, error) {
	return c.EncryptForContext(context.Background(), aad, plaintext)
}

// EncryptForContext seals plaintext with ctx propagation for external KMS keyrings.
func (c *SecretCipher) EncryptForContext(ctx context.Context, aad, plaintext string) (string, error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", errors.New("webhook cipher not initialized")
	}
	if plaintext == "" {
		return "", errors.New("webhook secret plaintext must not be empty")
	}
	if c.keyring != nil {
		if strings.TrimSpace(aad) == "" {
			return "", errors.New("webhook vault encryption requires non-empty AAD")
		}
		ct, _, err := c.keyring.EncryptContext(ctx, aad, plaintext)
		if err != nil {
			return "", fmt.Errorf("encrypt webhook secret with vault keyring: %w", err)
		}
		return ct, nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate webhook secret nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte("wh1"))
	return secretEnvelopePrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// DecryptFor unseals a versioned ciphertext envelope ("cv1.<keyId>.",
// "ev1.<logicalKeyId>.", or legacy "wh1."). When an explicit rotating keyring
// does not recognize a local cv1 key ID (e.g. migrating from JWT_SECRET-only
// "derived-v1" to an explicit CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY), DecryptFor
// transparently falls back to the JWT_SECRET-derived keyring if configured.
func (c *SecretCipher) DecryptFor(aad, ciphertext string) (string, error) {
	return c.DecryptForContext(context.Background(), aad, ciphertext)
}

// DecryptForContext unseals wh1., cv1., or ev1. ciphertexts with ctx propagation.
func (c *SecretCipher) DecryptForContext(ctx context.Context, aad, ciphertext string) (string, error) {
	if c == nil || (c.keyring == nil && c.derivedKeyring == nil && c.aead == nil) {
		return "", errors.New("webhook cipher not initialized")
	}
	if credvault.IsEnvelope(ciphertext) {
		if strings.TrimSpace(aad) == "" {
			return "", errors.New("webhook vault decryption requires non-empty AAD")
		}
		if c.keyring != nil {
			plain, err := c.keyring.DecryptContext(ctx, aad, ciphertext)
			if err == nil {
				return plain, nil
			}
			if errors.Is(err, credvault.ErrUnknownKeyID) && c.derivedKeyring != nil && strings.HasPrefix(ciphertext, credvault.EnvelopeVersion+".") {
				if derivedPlain, derivedErr := c.derivedKeyring.DecryptContext(ctx, aad, ciphertext); derivedErr == nil {
					return derivedPlain, nil
				}
			}
			return "", errors.New("failed to decrypt webhook secret")
		}
		if c.derivedKeyring == nil {
			return "", errors.New("webhook vault keyring not initialized")
		}
		plain, err := c.derivedKeyring.DecryptContext(ctx, aad, ciphertext)
		if err != nil {
			return "", errors.New("failed to decrypt webhook secret")
		}
		return plain, nil
	}
	if !strings.HasPrefix(ciphertext, secretEnvelopePrefix) {
		return "", errors.New("invalid webhook secret ciphertext version")
	}
	if c.aead == nil {
		return "", ErrLegacyWebhookSecretRequired
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ciphertext, secretEnvelopePrefix))
	if err != nil {
		return "", fmt.Errorf("decode webhook secret ciphertext: %w", err)
	}
	ns := c.aead.NonceSize()
	if len(raw) <= ns {
		return "", errors.New("truncated webhook secret ciphertext")
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], []byte("wh1"))
	if err != nil {
		return "", errors.New("failed to decrypt webhook signing secret")
	}
	return string(plain), nil
}

// RewrapFor decrypts ciphertext under aad and re-encrypts it under the active
// primary key with aad whenever it was sealed under a legacy keyring key,
// derived-v1 fallback key, different envelope version (cv1 <-> ev1), or legacy
// wh1 envelope. Plaintext is returned to callers so URL redaction drift can be
// checked in the same pass without double decryption.
func (c *SecretCipher) RewrapFor(aad, ciphertext string) (newCiphertext string, changed bool, plaintext string, err error) {
	return c.RewrapForContext(context.Background(), aad, ciphertext)
}

// RewrapForContext performs RewrapFor with ctx propagation for external KMS providers.
func (c *SecretCipher) RewrapForContext(ctx context.Context, aad, ciphertext string) (newCiphertext string, changed bool, plaintext string, err error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", false, "", errors.New("webhook cipher not initialized")
	}
	plain, err := c.DecryptForContext(ctx, aad, ciphertext)
	if err != nil {
		return "", false, "", err
	}
	if c.keyring == nil {
		return ciphertext, false, plain, nil
	}
	if !c.keyring.NeedsRewrap(ciphertext) {
		return ciphertext, false, plain, nil
	}
	reencrypted, err := c.EncryptForContext(ctx, aad, plain)
	if err != nil {
		return "", false, "", err
	}
	return reencrypted, true, plain, nil
}

// RewrapRow computes updated url, url_ciphertext, and signing_secret_ciphertext
// values for one governance_webhooks row bound to webhookID.
func (c *SecretCipher) RewrapRow(webhookID uint64, currentURL, currentURLCiphertext, currentSigningCiphertext string) (newURL, newURLCiphertext, newSigningCiphertext string, changed bool, err error) {
	return c.RewrapRowContext(context.Background(), webhookID, currentURL, currentURLCiphertext, currentSigningCiphertext)
}

// RewrapRowContext performs RewrapRow with ctx propagation for external KMS providers.
func (c *SecretCipher) RewrapRowContext(ctx context.Context, webhookID uint64, currentURL, currentURLCiphertext, currentSigningCiphertext string) (newURL, newURLCiphertext, newSigningCiphertext string, changed bool, err error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", "", "", false, errors.New("webhook cipher not initialized")
	}
	if webhookID == 0 {
		return "", "", "", false, errors.New("webhook id must be positive to rewrap row")
	}
	newURL = currentURL
	newURLCiphertext = currentURLCiphertext
	newSigningCiphertext = currentSigningCiphertext

	if currentURLCiphertext == "" {
		trimmedURL := strings.TrimSpace(currentURL)
		if trimmedURL != "" {
			encURL, encErr := c.EncryptForContext(ctx, WebhookURLAAD(webhookID), trimmedURL)
			if encErr != nil {
				return "", "", "", false, errors.New("failed to encrypt legacy plaintext webhook url")
			}
			newURLCiphertext = encURL
			newURL = RedactURL(trimmedURL)
			changed = true
		}
	} else {
		rewrappedURLCT, urlCTChanged, plainURL, rwErr := c.RewrapForContext(ctx, WebhookURLAAD(webhookID), currentURLCiphertext)
		if rwErr != nil {
			if errors.Is(rwErr, ErrLegacyWebhookSecretRequired) {
				return "", "", "", false, ErrLegacyWebhookSecretRequired
			}
			return "", "", "", false, errors.New("failed to decrypt or re-encrypt webhook url ciphertext")
		}
		expectedRedacted := RedactURL(plainURL)
		if urlCTChanged {
			newURLCiphertext = rewrappedURLCT
			changed = true
		}
		if currentURL != expectedRedacted {
			newURL = expectedRedacted
			changed = true
		}
	}

	if currentSigningCiphertext != "" {
		rewrappedSigCT, sigChanged, _, rwErr := c.RewrapForContext(ctx, WebhookSecretAAD(webhookID), currentSigningCiphertext)
		if rwErr != nil {
			if errors.Is(rwErr, ErrLegacyWebhookSecretRequired) {
				return "", "", "", false, ErrLegacyWebhookSecretRequired
			}
			return "", "", "", false, errors.New("failed to decrypt or re-encrypt webhook signing secret")
		}
		if sigChanged {
			newSigningCiphertext = rewrappedSigCT
			changed = true
		}
	}
	return newURL, newURLCiphertext, newSigningCiphertext, changed, nil
}
