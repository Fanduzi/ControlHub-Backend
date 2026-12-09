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
)

const secretEnvelopePrefix = "wh1."

// SecretCipher encrypts and decrypts webhook signing secrets at rest using
// AES-256-GCM with a domain-separated key derived from the server master secret.
type SecretCipher struct {
	aead cipher.AEAD
}

// NewSecretCipher constructs a SecretCipher from masterSecret.
func NewSecretCipher(masterSecret string) (*SecretCipher, error) {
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
	return &SecretCipher{aead: aead}, nil
}

// Encrypt seals plaintext into a versioned base64url envelope.
func (c *SecretCipher) Encrypt(plaintext string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errors.New("webhook cipher not initialized")
	}
	if plaintext == "" {
		return "", errors.New("webhook signing secret must not be empty")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate webhook secret nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte("wh1"))
	return secretEnvelopePrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt unseals a versioned ciphertext envelope back into the signing secret.
func (c *SecretCipher) Decrypt(ciphertext string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errors.New("webhook cipher not initialized")
	}
	if !strings.HasPrefix(ciphertext, secretEnvelopePrefix) {
		return "", errors.New("invalid webhook secret ciphertext version")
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
