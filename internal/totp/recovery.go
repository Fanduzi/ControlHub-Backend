package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// RecoveryCodeCount is the number of one-time recovery codes issued when
	// enabling TOTP MFA or regenerating codes.
	RecoveryCodeCount = 8
	// RecoveryCodeLength is the unformatted character length of one recovery
	// code (10 characters of 5 bits each = 50 bits of entropy).
	RecoveryCodeLength = 10
	// RecoveryCodeAlphabet is the unambiguous 32-character Crockford-style
	// uppercase alphabet (omitting 0, 1, I, O).
	RecoveryCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// RecoveryCodeDomain namespaces recovery-code HMAC-SHA256 digests.
	RecoveryCodeDomain = "controlhub:mfa-recovery:v1"

	recoveryKeyDerivationPrefix = "controlhub:mfa-recovery-key:v1:"
)

var (
	// ErrInvalidRecoveryCode reports a recovery code that does not normalize to
	// 10 characters from RecoveryCodeAlphabet.
	ErrInvalidRecoveryCode = errors.New("invalid recovery code format")
	// ErrInvalidRecoveryKey reports a missing or empty recovery-code HMAC key.
	ErrInvalidRecoveryKey = errors.New("invalid recovery code key")
)

var recoveryAlphabetTable = func() [256]bool {
	var tbl [256]bool
	for i := 0; i < len(RecoveryCodeAlphabet); i++ {
		tbl[RecoveryCodeAlphabet[i]] = true
	}
	return tbl
}()

// DeriveRecoveryCodeKey derives a domain-separated 32-byte HMAC key from the
// server's master secret so recovery code digests cannot be offline-matched
// from a read-only database dump without the server secret.
func DeriveRecoveryCodeKey(masterSecret []byte) ([]byte, error) {
	if len(masterSecret) == 0 {
		return nil, ErrInvalidRecoveryKey
	}
	h := sha256.New()
	_, _ = h.Write([]byte(recoveryKeyDerivationPrefix))
	_, _ = h.Write(masterSecret)
	return h.Sum(nil), nil
}

// GenerateRecoveryCodes generates count unique CSPRNG recovery codes formatted
// as XXXXX-XXXXX using RecoveryCodeAlphabet (50 bits of entropy per code).
func GenerateRecoveryCodes(count int) ([]string, error) {
	if count <= 0 {
		return nil, errors.New("recovery code count must be positive")
	}
	codes := make([]string, 0, count)
	seen := make(map[string]struct{}, count)
	var rawBytes [RecoveryCodeLength]byte
	var buf [RecoveryCodeLength + 1]byte
	for len(codes) < count {
		if _, err := io.ReadFull(rand.Reader, rawBytes[:]); err != nil {
			return nil, fmt.Errorf("generate recovery code: %w", err)
		}
		// Alphabet length is 32 (2^5), so masking the low 5 bits is exact with zero bias.
		for i := 0; i < 5; i++ {
			buf[i] = RecoveryCodeAlphabet[rawBytes[i]&0x1f]
		}
		buf[5] = '-'
		for i := 5; i < RecoveryCodeLength; i++ {
			buf[i+1] = RecoveryCodeAlphabet[rawBytes[i]&0x1f]
		}
		code := string(buf[:])
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	return codes, nil
}

// NormalizeRecoveryCode trims outer whitespace, removes hyphens and spaces,
// uppercases ASCII characters, and verifies exact length and alphabet membership.
func NormalizeRecoveryCode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrInvalidRecoveryCode
	}
	var b strings.Builder
	b.Grow(RecoveryCodeLength)
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if ch == '-' || ch == ' ' {
			continue
		}
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		if !recoveryAlphabetTable[ch] {
			return "", ErrInvalidRecoveryCode
		}
		if b.Len() >= RecoveryCodeLength {
			return "", ErrInvalidRecoveryCode
		}
		b.WriteByte(ch)
	}
	normalized := b.String()
	if len(normalized) != RecoveryCodeLength {
		return "", ErrInvalidRecoveryCode
	}
	return normalized, nil
}

// HashRecoveryCode computes the 64-character lowercase hex HMAC-SHA256 digest
// of rawCode scoped to RecoveryCodeDomain and userID.
func HashRecoveryCode(key []byte, userID uint64, rawCode string) (string, error) {
	if len(key) == 0 {
		return "", ErrInvalidRecoveryKey
	}
	if userID == 0 {
		return "", errors.New("user id must be positive")
	}
	normalized, err := NormalizeRecoveryCode(rawCode)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s:%d:%s", RecoveryCodeDomain, userID, normalized)
	return hex.EncodeToString(mac.Sum(nil)), nil
}
