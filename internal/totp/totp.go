// Package totp implements zero-dependency RFC 6238 HMAC-SHA1 TOTP generation
// and constant-time verification with replay-step protection.
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

const (
	// PeriodSeconds is the standard RFC 6238 TOTP time-step interval (30s).
	PeriodSeconds = 30
	// Digits is the standard 6-digit TOTP code width.
	Digits = 6
	// SecretByteLen is the 160-bit HMAC-SHA1 key size recommended by RFC 4226/6238.
	SecretByteLen = 20

	minDecodedSecretBytes = 10
	digitsModulus         = 1_000_000
)

var (
	// ErrInvalidSecret reports a malformed or too-short Base32 TOTP secret.
	ErrInvalidSecret = errors.New("invalid totp secret")
	// ErrInvalidTimestamp reports a negative Unix timestamp.
	ErrInvalidTimestamp = errors.New("invalid totp timestamp")
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateSecret produces 20 cryptographically random bytes encoded as unpadded
// uppercase RFC 4648 Base32 (32 characters).
func GenerateSecret() (string, error) {
	raw := make([]byte, SecretByteLen)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", fmt.Errorf("generate totp secret: %w", err)
	}
	return base32NoPad.EncodeToString(raw), nil
}

// BuildOTPAuthURL builds a standard authenticator otpauth://totp URI.
func BuildOTPAuthURL(issuer, accountEmail, secret string) string {
	cleanIssuer := strings.TrimSpace(issuer)
	if cleanIssuer == "" {
		cleanIssuer = "ControlHub"
	}
	cleanAccount := strings.TrimSpace(accountEmail)
	label := url.PathEscape(cleanIssuer) + ":" + url.PathEscape(cleanAccount)
	q := url.Values{}
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("issuer", cleanIssuer)
	q.Set("period", "30")
	q.Set("secret", strings.ToUpper(strings.TrimSpace(secret)))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// TimeStep returns the 30-second RFC 6238 counter step for now.
func TimeStep(now time.Time) int64 {
	return now.UTC().Unix() / PeriodSeconds
}

// GenerateCode computes the 6-digit RFC 6238 HMAC-SHA1 TOTP code for secret at now.
func GenerateCode(secret string, now time.Time) (string, error) {
	key, err := decodeSecret(secret)
	if err != nil {
		return "", err
	}
	unixSec := now.UTC().Unix()
	if unixSec < 0 {
		return "", ErrInvalidTimestamp
	}
	return generateCodeForStep(key, uint64(unixSec/PeriodSeconds)), nil
}

// VerifyCode validates a 6-digit TOTP code against secret at now with ±1 step
// (±30s) clock skew tolerance using constant-time comparison. If lastUsedStep
// is non-nil, any matched step <= *lastUsedStep is rejected to prevent replay.
// Returns (matchedStep, true, nil) on success, (0, false, nil) on mismatch/replay.
func VerifyCode(secret, code string, now time.Time, lastUsedStep *int64) (int64, bool, error) {
	key, err := decodeSecret(secret)
	if err != nil {
		return 0, false, err
	}
	unixSec := now.UTC().Unix()
	if unixSec < 0 {
		return 0, false, ErrInvalidTimestamp
	}
	if !isSixDigitCode(code) {
		return 0, false, nil
	}

	baseStep := unixSec / PeriodSeconds
	codeBytes := []byte(code)

	var (
		matched     bool
		matchedStep int64
	)
	for _, delta := range []int64{-1, 0, 1} {
		step := baseStep + delta
		if step < 0 {
			continue
		}
		expected := generateCodeForStep(key, uint64(step))
		eq := subtle.ConstantTimeCompare(codeBytes, []byte(expected)) == 1
		if eq && !matched {
			if lastUsedStep == nil || step > *lastUsedStep {
				matched = true
				matchedStep = step
			}
		}
	}
	if !matched {
		return 0, false, nil
	}
	return matchedStep, true, nil
}

func decodeSecret(secret string) ([]byte, error) {
	normalized := strings.ToUpper(strings.TrimSpace(secret))
	normalized = strings.ReplaceAll(normalized, " ", "")
	normalized = strings.TrimRight(normalized, "=")
	if normalized == "" {
		return nil, ErrInvalidSecret
	}
	raw, err := base32NoPad.DecodeString(normalized)
	if err != nil || len(raw) < minDecodedSecretBytes {
		return nil, ErrInvalidSecret
	}
	return raw, nil
}

func generateCodeForStep(key []byte, step uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], step)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", binCode%digitsModulus)
}

func isSixDigitCode(code string) bool {
	if len(code) != Digits {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}
