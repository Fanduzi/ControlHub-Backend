package agentbridge

import (
	"cmp"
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
	PairingCode       string
	PairingTTL        time.Duration
	MaxFailedAttempts int
	SessionTTL        time.Duration
	SessionIdleTTL    time.Duration
	Now               func() time.Time
}

type authSession struct {
	id         string
	tokenHash  [32]byte
	expiresAt  time.Time
	lastSeenAt time.Time
	ctx        context.Context
	cancel     context.CancelFunc
	timer      *time.Timer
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
	onInvalidate      func(authID, reason string)
}

func NewAuthManager(cfg AuthConfig) (*AuthManager, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	code := cfg.PairingCode
	if code == "" {
		var err error
		code, err = generatePairingCode()
		if err != nil {
			return nil, fmt.Errorf("generate pairing code: %w", err)
		}
	}
	now := nowFn().UTC()
	return &AuthManager{
		now:               nowFn,
		pairingCode:       code,
		pairingCodeHash:   sha256.Sum256([]byte(code)),
		pairingExpiresAt:  now.Add(cmp.Or(cfg.PairingTTL, DefaultPairingTTL)),
		maxFailedAttempts: cmp.Or(cfg.MaxFailedAttempts, DefaultMaxPairingFailures),
		sessionTTL:        cmp.Or(cfg.SessionTTL, DefaultSessionTTL),
		sessionIdleTTL:    cmp.Or(cfg.SessionIdleTTL, DefaultSessionIdleTTL),
		sessions:          make(map[string]*authSession),
	}, nil
}

func (a *AuthManager) PairingCode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairingCode
}

func (a *AuthManager) PairingAvailable() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.closed && !a.pairingConsumed && !a.pairingLocked && a.pairingCode != "" && a.now().UTC().Before(a.pairingExpiresAt)
}

func (a *AuthManager) IsPairingLocked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairingLocked
}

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

func (a *AuthManager) Authenticate(authHeader string) (string, bool) {
	sess := a.authenticate(authHeader)
	if sess == nil {
		return "", false
	}
	return sess.id, true
}

func (a *AuthManager) authenticateRequest(header string) (context.Context, string, bool) {
	sess := a.authenticate(header)
	if sess == nil {
		return nil, "", false
	}
	return sess.ctx, sess.id, true
}

func (a *AuthManager) sessionContext(authSessionID string) context.Context {
	a.mu.Lock()
	sess := a.sessions[authSessionID]
	a.mu.Unlock()
	if sess == nil {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	return sess.ctx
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
	if idle := sess.lastSeenAt.Add(a.sessionIdleTTL); idle.Before(sess.expiresAt) {
		return idle
	}
	return sess.expiresAt
}

func (a *AuthManager) scheduleExpiryLocked(sess *authSession, now time.Time) {
	delay := max(a.deadline(sess).Sub(now), 0)
	sess.timer = time.AfterFunc(delay, func() {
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
	if sess.timer != nil {
		sess.timer.Stop()
	}
}

func (a *AuthManager) notifyInvalidated(id, reason string) {
	if a.onInvalidate != nil {
		a.onInvalidate(id, reason)
	}
}

func (a *AuthManager) IsValid(authSessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	sess := a.sessions[authSessionID]
	return !a.closed && sess != nil && a.now().UTC().Before(a.deadline(sess))
}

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

func (a *AuthManager) close() {
	a.mu.Lock()
	a.closed = true
	a.pairingConsumed = true
	a.pairingCode = ""
	a.pairingCodeHash = [32]byte{}
	ids := make([]string, 0, len(a.sessions))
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
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func generatePairingCode() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "CHB-" + pairingBase32.EncodeToString(raw[:]), nil
}

func generateBearerToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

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
