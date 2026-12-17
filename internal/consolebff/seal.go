package consolebff

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// SessionCookieName is the opaque HttpOnly Operator Session cookie name.
	SessionCookieName = "controlhub.operator-session"
	// SessionMaxAgeSeconds is the fixed eight-hour maximum Operator Session lifetime.
	SessionMaxAgeSeconds = 8 * 60 * 60
	// PreviousKeyWindowSeconds is the fixed fifteen-minute acceptance window
	// for sessions issued under CONTROLHUB_BFF_PREVIOUS_SESSION_KEY.
	PreviousKeyWindowSeconds = 15 * 60

	sealVersion = "v1"
	gcmNonceLen = 12
	gcmTagLen   = 16
)

// SessionPayload is the plaintext structure sealed inside an Operator Session
// cookie. It is never exposed to browser JavaScript.
type SessionPayload struct {
	Token       string `json:"token"`
	Role        string `json:"role"`
	UserID      uint64 `json:"userId,omitempty"`
	Email       string `json:"email,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	AvatarKey   string `json:"avatarKey,omitempty"`
	IAT         int64  `json:"iat"`
	EXP         int64  `json:"exp"`
}

// UnsealReason classifies sealed-cookie verification failures so handlers can
// map all authentication failures to a single generic unauthenticated outcome.
type UnsealReason string

const (
	UnsealOK         UnsealReason = ""
	UnsealMalformed  UnsealReason = "malformed"
	UnsealUnknownKey UnsealReason = "unknown-key"
	UnsealTampered   UnsealReason = "tampered"
	UnsealExpired    UnsealReason = "expired"
)

func keyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

// Seal encrypts and authenticates an Operator Session into the opaque cookie
// wire format `v1.<kid>.<nonce>.<ciphertext>.<authTag>` (base64url, unpadded).
func Seal(session SessionPayload, cfg Config, now time.Time) (string, error) {
	if len(cfg.ActiveKey) != 32 {
		return "", errors.New("invalid active session key")
	}
	if session.Token == "" {
		return "", errors.New("missing session token")
	}
	iat := now.Unix()
	payload := SessionPayload{
		Token:       session.Token,
		Role:        session.Role,
		UserID:      session.UserID,
		Email:       session.Email,
		DisplayName: session.DisplayName,
		AvatarKey:   session.AvatarKey,
		IAT:         iat,
		EXP:         iat + SessionMaxAgeSeconds,
	}
	return sealExactPayload(payload, cfg)
}

// resealPreservingWindow re-encrypts an existing verified SessionPayload with
// updated non-security profile metadata (DisplayName/AvatarKey) while strictly
// preserving its original IAT and EXP so profile updates never extend session TTL.
func resealPreservingWindow(session SessionPayload, cfg Config) (string, error) {
	if len(cfg.ActiveKey) != 32 {
		return "", errors.New("invalid active session key")
	}
	if session.Token == "" {
		return "", errors.New("missing session token")
	}
	if session.EXP-session.IAT != SessionMaxAgeSeconds {
		return "", errors.New("invalid session window")
	}
	return sealExactPayload(session, cfg)
}

func sealExactPayload(payload SessionPayload, cfg Config) (string, error) {
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(cfg.ActiveKey)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcmNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nonce, plaintext, nil)
	ciphertext := sealed[:len(sealed)-gcmTagLen]
	tag := sealed[len(sealed)-gcmTagLen:]

	return strings.Join([]string{
		sealVersion,
		keyID(cfg.ActiveKey),
		base64.RawURLEncoding.EncodeToString(nonce),
		base64.RawURLEncoding.EncodeToString(ciphertext),
		base64.RawURLEncoding.EncodeToString(tag),
	}, "."), nil
}

// Unseal decrypts, authenticates, and validates an Operator Session cookie.
func Unseal(value string, cfg Config, now time.Time) (SessionPayload, UnsealReason) {
	parts := strings.Split(value, ".")
	if len(parts) != 5 || parts[0] != sealVersion {
		return SessionPayload{}, UnsealMalformed
	}

	kid := parts[1]
	var key []byte
	usedPreviousKey := false
	activeKID := keyID(cfg.ActiveKey)
	if len(cfg.ActiveKey) == 32 && subtle.ConstantTimeCompare([]byte(kid), []byte(activeKID)) == 1 {
		key = cfg.ActiveKey
	} else if len(cfg.PreviousKey) == 32 {
		prevKID := keyID(cfg.PreviousKey)
		if subtle.ConstantTimeCompare([]byte(kid), []byte(prevKID)) == 1 {
			key = cfg.PreviousKey
			usedPreviousKey = true
		}
	}
	if key == nil {
		return SessionPayload{}, UnsealUnknownKey
	}

	nonce, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || len(nonce) != gcmNonceLen {
		return SessionPayload{}, UnsealMalformed
	}
	ciphertext, err := base64.RawURLEncoding.Strict().DecodeString(parts[3])
	if err != nil {
		return SessionPayload{}, UnsealMalformed
	}
	tag, err := base64.RawURLEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(tag) != gcmTagLen {
		return SessionPayload{}, UnsealMalformed
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return SessionPayload{}, UnsealTampered
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return SessionPayload{}, UnsealTampered
	}

	combined := make([]byte, len(ciphertext)+len(tag))
	copy(combined, ciphertext)
	copy(combined[len(ciphertext):], tag)
	plaintext, err := aead.Open(nil, nonce, combined, nil)
	if err != nil {
		return SessionPayload{}, UnsealTampered
	}

	var raw map[string]any
	dec := json.NewDecoder(bytes.NewReader(plaintext))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return SessionPayload{}, UnsealMalformed
	}

	token, ok := raw["token"].(string)
	if !ok || token == "" {
		return SessionPayload{}, UnsealMalformed
	}
	role, ok := raw["role"].(string)
	if !ok {
		return SessionPayload{}, UnsealMalformed
	}
	var userID uint64
	if v, exists := raw["userId"]; exists {
		uid, ok := exactJSONUint64(v)
		if !ok {
			return SessionPayload{}, UnsealMalformed
		}
		userID = uid
	}
	var email string
	if v, exists := raw["email"]; exists {
		s, ok := v.(string)
		if !ok {
			return SessionPayload{}, UnsealMalformed
		}
		email = s
	}
	var displayName string
	if v, exists := raw["displayName"]; exists {
		s, ok := v.(string)
		if !ok {
			return SessionPayload{}, UnsealMalformed
		}
		displayName = s
	}
	var avatarKey string
	if v, exists := raw["avatarKey"]; exists {
		s, ok := v.(string)
		if !ok {
			return SessionPayload{}, UnsealMalformed
		}
		avatarKey = s
	}
	iat, ok := exactJSONInt64(raw["iat"])
	if !ok {
		return SessionPayload{}, UnsealMalformed
	}
	exp, ok := exactJSONInt64(raw["exp"])
	if !ok {
		return SessionPayload{}, UnsealMalformed
	}

	// Fixed eight-hour lifetime invariant: reject any sealed payload claiming
	// a different window even if the ciphertext authenticated.
	if exp-iat != SessionMaxAgeSeconds {
		return SessionPayload{}, UnsealMalformed
	}

	nowSec := now.Unix()
	if nowSec >= exp {
		return SessionPayload{}, UnsealExpired
	}
	if nowSec < iat {
		return SessionPayload{}, UnsealMalformed
	}
	if usedPreviousKey && nowSec-iat > PreviousKeyWindowSeconds {
		return SessionPayload{}, UnsealExpired
	}

	return SessionPayload{
		Token:       token,
		Role:        role,
		UserID:      userID,
		Email:       email,
		DisplayName: displayName,
		AvatarKey:   avatarKey,
		IAT:         iat,
		EXP:         exp,
	}, UnsealOK
}

func exactJSONInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.ParseInt(n.String(), 10, 64)
		return i, err == nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func exactJSONUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case json.Number:
		u, err := strconv.ParseUint(n.String(), 10, 64)
		return u, err == nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 0 {
			return 0, false
		}
		return uint64(n), true
	default:
		return 0, false
	}
}
