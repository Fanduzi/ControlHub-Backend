// Package webhook implements governed outbound webhook secret encryption,
// dial-time SSRF protection, HMAC-SHA256 signing, and bounded async delivery.
package webhook

import (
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
	vaultWebhookAAD      = "governance-webhook:v1"
)

// SecretCipher encrypts and decrypts webhook signing secrets and full webhook
// URLs at rest using AES-256-GCM. When a credvault.Keyring is attached, new
// ciphertexts seal under the active rotating vault primary key ("cv1.<keyId>.")
// while legacy "wh1." ciphertexts derived from the server master secret remain
// transparently decryptable and rewrappable.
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
	derivedKR, _ := credvault.NewDerivedKeyring(masterSecret, nil)
	return &SecretCipher{aead: aead, derivedKeyring: derivedKR}, nil
}

// NewKeyringSecretCipher constructs a SecretCipher backed by keyring, with an
// optional legacyMasterSecret enabling transparent decryption and rewrap of
// pre-v1.3.1 "wh1." ciphertexts.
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
		c.aead = aead
	}
	return c, nil
}

// WithKeyring attaches a rotating credvault.Keyring so new encryptions seal
// under keyring.PrimaryKeyID() while existing wh1 ciphertexts continue to decrypt.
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

// Encrypt seals plaintext into a versioned base64url envelope.
func (c *SecretCipher) Encrypt(plaintext string) (string, error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", errors.New("webhook cipher not initialized")
	}
	if plaintext == "" {
		return "", errors.New("webhook secret plaintext must not be empty")
	}
	if c.keyring != nil {
		ct, _, err := c.keyring.Encrypt(vaultWebhookAAD, plaintext)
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

// Decrypt unseals a versioned ciphertext envelope ("cv1.<keyId>." or legacy "wh1.").
func (c *SecretCipher) Decrypt(ciphertext string) (string, error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", errors.New("webhook cipher not initialized")
	}
	if strings.HasPrefix(ciphertext, credvault.EnvelopeVersion+".") {
		kr := c.keyring
		if kr == nil {
			kr = c.derivedKeyring
		}
		if kr == nil {
			return "", errors.New("webhook vault keyring not initialized")
		}
		plain, err := kr.Decrypt(vaultWebhookAAD, ciphertext)
		if err != nil {
			return "", errors.New("failed to decrypt webhook secret")
		}
		return plain, nil
	}
	if !strings.HasPrefix(ciphertext, secretEnvelopePrefix) {
		return "", errors.New("invalid webhook secret ciphertext version")
	}
	if c.aead == nil {
		return "", errors.New("legacy webhook cipher not initialized")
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

// Rewrap decrypts ciphertext and re-encrypts it under the active primary key
// whenever it was sealed under a legacy keyring key or the legacy wh1 envelope.
// Plaintext is returned to callers so URL redaction drift can be checked in the
// same pass without double decryption.
func (c *SecretCipher) Rewrap(ciphertext string) (newCiphertext string, changed bool, plaintext string, err error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", false, "", errors.New("webhook cipher not initialized")
	}
	plain, err := c.Decrypt(ciphertext)
	if err != nil {
		return "", false, "", err
	}
	if c.keyring == nil {
		return ciphertext, false, plain, nil
	}
	primaryPrefix := credvault.EnvelopeVersion + "." + c.keyring.PrimaryKeyID() + "."
	if strings.HasPrefix(ciphertext, primaryPrefix) {
		return ciphertext, false, plain, nil
	}
	reencrypted, err := c.Encrypt(plain)
	if err != nil {
		return "", false, "", err
	}
	return reencrypted, true, plain, nil
}

// RewrapRow computes updated url, url_ciphertext, and signing_secret_ciphertext
// values for one governance_webhooks row:
//   - Backfills legacy pre-00052 rows where url_ciphertext is empty by encrypting
//     url and replacing url with RedactURL(plaintextURL).
//   - Rewraps legacy-keyed url_ciphertext / signing_secret_ciphertext envelopes
//     onto the active primary key.
//   - Re-redacts url whenever its stored value differs from RedactURL(plaintextURL)
//     (e.g. legacy Slack/Feishu rows with unredacted path tokens).
func (c *SecretCipher) RewrapRow(currentURL, currentURLCiphertext, currentSigningCiphertext string) (newURL, newURLCiphertext, newSigningCiphertext string, changed bool, err error) {
	if c == nil || (c.keyring == nil && c.aead == nil) {
		return "", "", "", false, errors.New("webhook cipher not initialized")
	}
	newURL = currentURL
	newURLCiphertext = currentURLCiphertext
	newSigningCiphertext = currentSigningCiphertext

	if currentURLCiphertext == "" {
		trimmedURL := strings.TrimSpace(currentURL)
		if trimmedURL != "" {
			encURL, encErr := c.Encrypt(trimmedURL)
			if encErr != nil {
				return "", "", "", false, errors.New("failed to encrypt legacy plaintext webhook url")
			}
			newURLCiphertext = encURL
			newURL = RedactURL(trimmedURL)
			changed = true
		}
	} else {
		rewrappedURLCT, urlCTChanged, plainURL, rwErr := c.Rewrap(currentURLCiphertext)
		if rwErr != nil {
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
		rewrappedSigCT, sigChanged, _, rwErr := c.Rewrap(currentSigningCiphertext)
		if rwErr != nil {
			return "", "", "", false, errors.New("failed to decrypt or re-encrypt webhook signing secret")
		}
		if sigChanged {
			newSigningCiphertext = rewrappedSigCT
			changed = true
		}
	}
	return newURL, newURLCiphertext, newSigningCiphertext, changed, nil
}
