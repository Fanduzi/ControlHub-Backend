package agentbridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var pairingBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// AuthConfig configures one-time pairing and ephemeral bearer session behavior.
type AuthConfig struct {
	// PairingCode is a test-only override. Production callers must leave this
	// empty so a random 128-bit code is generated via crypto/rand.
	PairingCode       string
	PairingTTL        time.Duration
	MaxFailedAttempts int
	SessionTTL        time.Duration
	SessionIdleTTL    time.Duration
	Now               func() time.Time
	afterFunc         func(time.Duration, func()) func()
}

type authSession struct {
	id         string
	tokenHash  [32]byte
	expiresAt  time.Time
	lastSeenAt time.Time
	ctx        context.Context
	cancel     context.CancelFunc
	stopTimer  func()
}

// AuthManager enforces single-use pairing with failure lockout and manages
// in-memory 256-bit bearer session tokens with constant-time validation.
type AuthManager struct {
	mu                sync.Mutex
	now               func() time.Time
	pairingCode       string
	pairingCodeHash   [32]byte
	pairingExpiresAt  time.Time
	pairingConsumed   bool
	pairingLocked     bool
	failedAttempts    int
	maxFailedAttempts int
	sessionTTL        time.Duration
	sessionIdleTTL    time.Duration
	sessions          map[string]*authSession
	closed            bool
	afterFunc         func(time.Duration, func()) func()
	onInvalidate      func(authID, reason string)
}

// NewAuthManager creates an AuthManager with a high-entropy one-time pairing code.
func NewAuthManager(cfg AuthConfig) (*AuthManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pairingTTL := cfg.PairingTTL
	if pairingTTL <= 0 {
		pairingTTL = DefaultPairingTTL
	}
	maxFailures := cfg.MaxFailedAttempts
	if maxFailures <= 0 {
		maxFailures = DefaultMaxPairingFailures
	}
	sessionTTL := cfg.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = DefaultSessionTTL
	}
	sessionIdleTTL := cfg.SessionIdleTTL
	if sessionIdleTTL <= 0 {
		sessionIdleTTL = DefaultSessionIdleTTL
	}

	code := cfg.PairingCode
	if code == "" {
		var err error
		code, err = generatePairingCode()
		if err != nil {
			return nil, fmt.Errorf("generate pairing code: %w", err)
		}
	}

	afterFunc := cfg.afterFunc
	if afterFunc == nil {
		afterFunc = func(delay time.Duration, expire func()) func() {
			timer := time.AfterFunc(delay, expire)
			return func() { timer.Stop() }
		}
	}
	now := nowFn().UTC()
	return &AuthManager{
		afterFunc:         afterFunc,
		now:               nowFn,
		pairingCode:       code,
		pairingCodeHash:   sha256.Sum256([]byte(code)),
		pairingExpiresAt:  now.Add(pairingTTL),
		maxFailedAttempts: maxFailures,
		sessionTTL:        sessionTTL,
		sessionIdleTTL:    sessionIdleTTL,
		sessions:          make(map[string]*authSession),
	}, nil
}

// PairingCode returns the initial pairing code while it has not yet been
// consumed or locked out.
func (a *AuthManager) PairingCode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairingCode
}

// PairingAvailable reports whether pairing can still succeed.
func (a *AuthManager) PairingAvailable() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.pairingConsumed || a.pairingLocked || a.pairingCode == "" {
		return false
	}
	return a.now().UTC().Before(a.pairingExpiresAt)
}

// IsPairingLocked reports whether pairing is permanently locked after hitting
// the maximum failed attempt threshold.
func (a *AuthManager) IsPairingLocked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairingLocked
}

// Pair validates the submitted one-time pairing code in constant time,
// atomically consuming it on success and minting a 256-bit bearer token.
func (a *AuthManager) Pair(submitted string) (sessionToken string, expiresAt time.Time, authSessionID string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return "", time.Time{}, "", ErrUnauthorized
	}
	if a.pairingLocked {
		return "", time.Time{}, "", ErrPairingRateLimited
	}

	now := a.now().UTC()
	submittedHash := sha256.Sum256([]byte(submitted))
	codeMatches := subtle.ConstantTimeCompare(submittedHash[:], a.pairingCodeHash[:]) == 1

	if a.pairingConsumed || a.pairingCode == "" || !now.Before(a.pairingExpiresAt) || !codeMatches {
		a.failedAttempts++
		if a.failedAttempts >= a.maxFailedAttempts {
			a.pairingLocked = true
			a.pairingCode = ""
			a.pairingCodeHash = [32]byte{}
		}
		return "", time.Time{}, "", ErrUnauthorized
	}

	token, err := generateBearerToken()
	if err != nil {
		return "", time.Time{}, "", fmt.Errorf("mint session token: %w", err)
	}
	sessID, err := randomPrefixedID("auth_", 8)
	if err != nil {
		return "", time.Time{}, "", fmt.Errorf("mint auth session id: %w", err)
	}

	// Atomically consume and erase the pairing code.
	a.pairingConsumed = true
	a.pairingCode = ""
	a.pairingCodeHash = [32]byte{}

	exp := now.Add(a.sessionTTL)
	ctx, cancel := context.WithCancel(context.Background())
	sess := &authSession{
		id:         sessID,
		tokenHash:  sha256.Sum256([]byte(token)),
		expiresAt:  exp,
		lastSeenAt: now,
		ctx:        ctx,
		cancel:     cancel,
	}
	a.sessions[sessID] = sess
	a.scheduleExpiryLocked(sess, now)
	return token, exp, sessID, nil
}

// Authenticate validates an Authorization: Bearer <token> header in constant
// time, enforces absolute and idle TTLs, and returns the owning authSessionID.
func (a *AuthManager) Authenticate(authHeader string) (string, bool) {
	sess := a.authenticate(authHeader)
	if sess == nil {
		return "", false
	}
	return sess.id, true
}

func (a *AuthManager) authenticate(authHeader string) *authSession {
	token, ok := parseBearerHeader(authHeader)
	if !ok {
		return nil
	}
	digest := sha256.Sum256([]byte(token))

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	now := a.now().UTC()
	var matched *authSession
	for _, sess := range a.sessions {
		if subtle.ConstantTimeCompare(digest[:], sess.tokenHash[:]) == 1 {
			matched = sess
		}
	}
	if matched == nil {
		a.mu.Unlock()
		return nil
	}
	if !now.Before(a.deadline(matched)) {
		a.invalidateLocked(matched)
		a.mu.Unlock()
		a.notifyInvalidated(matched.id, "auth_session_expired")
		return nil
	}
	matched.lastSeenAt = now
	a.mu.Unlock()
	return matched
}

func (a *AuthManager) deadline(sess *authSession) time.Time {
	idle := sess.lastSeenAt.Add(a.sessionIdleTTL)
	if idle.Before(sess.expiresAt) {
		return idle
	}
	return sess.expiresAt
}

func (a *AuthManager) scheduleExpiryLocked(sess *authSession, now time.Time) {
	sess.stopTimer = a.afterFunc(a.deadline(sess).Sub(now), func() {
		a.mu.Lock()
		if a.sessions[sess.id] != sess {
			a.mu.Unlock()
			return
		}
		now := a.now().UTC()
		if now.Before(a.deadline(sess)) {
			a.scheduleExpiryLocked(sess, now)
			a.mu.Unlock()
			return
		}
		a.invalidateLocked(sess)
		a.mu.Unlock()
		a.notifyInvalidated(sess.id, "auth_session_expired")
	})
}

func (a *AuthManager) invalidateLocked(sess *authSession) {
	delete(a.sessions, sess.id)
	sess.cancel()
	sess.stopTimer()
}

func (a *AuthManager) notifyInvalidated(id, reason string) {
	if a.onInvalidate != nil {
		a.onInvalidate(id, reason)
	}
}

// IsValid reports whether authSessionID is currently active and unexpired.
func (a *AuthManager) IsValid(authSessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	sess := a.sessions[authSessionID]
	if sess == nil {
		return false
	}
	return a.now().UTC().Before(a.deadline(sess))
}

// Revoke invalidates the auth session so its bearer token is immediately rejected.
func (a *AuthManager) Revoke(authSessionID string) {
	a.mu.Lock()
	sess := a.sessions[authSessionID]
	if sess != nil {
		a.invalidateLocked(sess)
	}
	a.mu.Unlock()
	if sess != nil {
		a.notifyInvalidated(sess.id, "auth_session_revoked")
	}
}

// revokeNewAuth disables pairing and immediately rejects new authentication
// lookups without canceling already-authenticated session contexts so live SSE
// streams can finish flushing session.closed within their write deadline before
// close() cancels auth contexts and stops expiry timers.
func (a *AuthManager) revokeNewAuth() {
	a.mu.Lock()
	a.closed = true
	a.pairingConsumed = true
	a.pairingCode = ""
	a.pairingCodeHash = [32]byte{}
	a.mu.Unlock()
}

func (a *AuthManager) close() {
	a.mu.Lock()
	a.closed = true
	var ids []string
	for id, sess := range a.sessions {
		a.invalidateLocked(sess)
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		a.notifyInvalidated(id, "server_shutdown")
	}
}

func parseBearerHeader(header string) (string, bool) {
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := parts[1]
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func generatePairingCode() (string, error) {
	// 16 bytes = 128 bits of cryptographic entropy -> 26 unpadded base32 chars.
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "CHB-" + pairingBase32.EncodeToString(raw[:]), nil
}

func generateBearerToken() (string, error) {
	// 32 bytes = 256 bits of cryptographic entropy.
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// GenerateSessionID mints an opaque public control identifier with prefix.
func GenerateSessionID(prefix string, numBytes int) (string, error) {
	return randomPrefixedID(prefix, numBytes)
}

func randomPrefixedID(prefix string, numBytes int) (string, error) {
	if numBytes <= 0 {
		return "", errors.New("numBytes must be positive")
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}
