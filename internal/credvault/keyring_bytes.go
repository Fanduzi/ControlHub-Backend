package credvault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

var (
	binaryLocalMagic    = []byte("CHB1")
	binaryExternalMagic = []byte("CHBE")
)

const (
	binaryEnvelopeLocalVer    = "cb1"
	binaryEnvelopeExternalVer = "eb1"
)

// EncryptBytesContext seals binary plaintext (such as ephemeral encrypted export
// ZIP archives) without base64 expansion, using either the configured external
// KMS DEK wrapper (CHBE) or the local AES-256-GCM primary key (CHB1).
func (k *Keyring) EncryptBytesContext(ctx context.Context, aadRef string, plaintext []byte) (ciphertext []byte, keyID string, err error) {
	if k == nil || (k.externalProvider == nil && k.primary == nil) {
		return nil, "", ErrKeyringUninitialized
	}
	if err := validateRefForAAD(aadRef); err != nil {
		return nil, "", err
	}
	if len(plaintext) == 0 {
		return nil, "", ErrEmptyPlaintext
	}

	if k.externalProvider != nil {
		start := time.Now()
		logicalKeyID := k.externalProvider.KeyID()
		aad := buildBinaryAAD(binaryEnvelopeExternalVer, logicalKeyID, aadRef)
		plainDEK, wrappedDEK, err := k.externalProvider.GenerateDataKey(ctx, string(aad))
		if err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return nil, "", err
		}
		defer clear(plainDEK)
		if len(plainDEK) != KeySizeBytes || len(wrappedDEK) == 0 || len(wrappedDEK) > 0xffff {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return nil, "", ErrKMSResponseInvalid
		}
		aead, err := newGCM(plainDEK)
		if err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return nil, "", err
		}
		nonce := make([]byte, aead.NonceSize())
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			k.observe(k.externalProvider.Name(), "wrap", "error", start)
			return nil, "", fmt.Errorf("generate binary envelope nonce: %w", err)
		}
		sealed := aead.Seal(nonce, nonce, plaintext, aad)
		out := make([]byte, 0, 4+2+len(logicalKeyID)+2+len(wrappedDEK)+len(sealed))
		out = append(out, binaryExternalMagic...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(logicalKeyID)))
		out = append(out, logicalKeyID...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(wrappedDEK)))
		out = append(out, wrappedDEK...)
		out = append(out, sealed...)
		k.observe(k.externalProvider.Name(), "wrap", "ok", start)
		return out, logicalKeyID, nil
	}

	start := time.Now()
	nonce := make([]byte, k.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		k.observe(ProviderNameEnv, "wrap", "error", start)
		return nil, "", fmt.Errorf("generate binary envelope nonce: %w", err)
	}
	aad := buildBinaryAAD(binaryEnvelopeLocalVer, k.primaryKeyID, aadRef)
	sealed := k.primary.Seal(nonce, nonce, plaintext, aad)
	out := make([]byte, 0, 4+2+len(k.primaryKeyID)+len(sealed))
	out = append(out, binaryLocalMagic...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(k.primaryKeyID)))
	out = append(out, k.primaryKeyID...)
	out = append(out, sealed...)
	k.observe(ProviderNameEnv, "wrap", "ok", start)
	return out, k.primaryKeyID, nil
}

// DecryptBytesContext unseals a binary CHB1 or CHBE envelope and verifies AAD
// binding against aadRef. Supports active and legacy keys/providers seamlessly.
func (k *Keyring) DecryptBytesContext(ctx context.Context, aadRef string, ciphertext []byte) ([]byte, error) {
	if k == nil || (len(k.keys) == 0 && k.externalProvider == nil && k.legacyExternalProvider == nil) {
		return nil, ErrKeyringUninitialized
	}
	if err := validateRefForAAD(aadRef); err != nil {
		return nil, err
	}
	if len(ciphertext) < 6 {
		return nil, ErrInvalidEnvelope
	}
	magic := ciphertext[:4]
	rest := ciphertext[4:]

	if bytes.Equal(magic, binaryExternalMagic) {
		keyLen := int(binary.BigEndian.Uint16(rest[:2]))
		rest = rest[2:]
		if keyLen == 0 || len(rest) < keyLen+2 {
			return nil, ErrInvalidEnvelope
		}
		keyID := string(rest[:keyLen])
		rest = rest[keyLen:]
		if err := ValidateKeyID(keyID); err != nil {
			return nil, ErrInvalidEnvelope
		}
		dekLen := int(binary.BigEndian.Uint16(rest[:2]))
		rest = rest[2:]
		if dekLen == 0 || len(rest) <= dekLen {
			return nil, ErrInvalidEnvelope
		}
		wrappedDEK := rest[:dekLen]
		sealed := rest[dekLen:]
		provider := k.resolveEV1Provider(keyID)
		if provider == nil {
			return nil, fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
		}
		start := time.Now()
		aad := buildBinaryAAD(binaryEnvelopeExternalVer, keyID, aadRef)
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
			return nil, err
		}
		defer clear(plainDEK)
		aead, err := newGCM(plainDEK)
		if err != nil {
			k.observe(provider.Name(), "unwrap", "error", start)
			return nil, ErrDecryptFailed
		}
		ns := aead.NonceSize()
		if len(sealed) <= ns {
			k.observe(provider.Name(), "unwrap", "error", start)
			return nil, ErrInvalidEnvelope
		}
		plain, err := aead.Open(nil, sealed[:ns], sealed[ns:], aad)
		if err != nil {
			k.observe(provider.Name(), "unwrap", "error", start)
			return nil, ErrDecryptFailed
		}
		if cacheHit {
			k.observe(provider.Name(), "unwrap", "cache_hit", start)
		} else {
			k.observe(provider.Name(), "unwrap", "ok", start)
		}
		return plain, nil
	}

	if !bytes.Equal(magic, binaryLocalMagic) {
		return nil, ErrInvalidEnvelope
	}
	start := time.Now()
	keyLen := int(binary.BigEndian.Uint16(rest[:2]))
	rest = rest[2:]
	if keyLen == 0 || len(rest) <= keyLen {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return nil, ErrInvalidEnvelope
	}
	keyID := string(rest[:keyLen])
	sealed := rest[keyLen:]
	if err := ValidateKeyID(keyID); err != nil {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return nil, ErrInvalidEnvelope
	}
	aead, ok := k.keys[keyID]
	if !ok {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return nil, fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
	}
	ns := aead.NonceSize()
	if len(sealed) <= ns {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return nil, ErrInvalidEnvelope
	}
	aad := buildBinaryAAD(binaryEnvelopeLocalVer, keyID, aadRef)
	plain, err := aead.Open(nil, sealed[:ns], sealed[ns:], aad)
	if err != nil {
		k.observe(ProviderNameEnv, "unwrap", "error", start)
		return nil, ErrDecryptFailed
	}
	k.observe(ProviderNameEnv, "unwrap", "ok", start)
	return plain, nil
}

func buildBinaryAAD(ver, keyID, aadRef string) []byte {
	return []byte(ver + ":" + keyID + ":" + aadRef)
}
