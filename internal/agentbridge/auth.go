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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	pairedTokensFilename       = "paired-tokens.json"
	pairedTokensSchemaVersion  = 1
	maxPairedTokensFileBytes   = 1 << 20 // 1 MiB
	minBootstrapPairingCodeLen = 16
	maxBootstrapPairingCodeLen = 256
)

var pairingBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// DefaultStateDir returns the default directory (~/.config/controlhub-agent-bridge)
// used to store persistent paired token hashes when --persistent-pairing is enabled.
func DefaultStateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve user home directory for state dir: %w", cmp.Or(err, errors.New("home directory is empty")))
	}
	return filepath.Join(home, ".config", "controlhub-agent-bridge"), nil
}

// ConsumeBootstrapPairingCodeFile reads a one-time pairing code from path (if it exists),
// immediately unlinks the file so the code never lingers on disk, and validates the code.
// A non-existent file returns ("", nil) so daemon restarts after initial bootstrap proceed cleanly.
func ConsumeBootstrapPairingCodeFile(path string) (string, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return "", nil
	}
	f, err := os.Open(trimmedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open bootstrap pairing code file: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, MaxPairBodyBytes+1))
	_ = f.Close()

	// Always unlink immediately so a one-time bootstrap code never lingers on disk.
	rmErr := os.Remove(trimmedPath)
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return "", fmt.Errorf("remove bootstrap pairing code file: %w", rmErr)
	}
	if readErr != nil {
		return "", fmt.Errorf("read bootstrap pairing code file: %w", readErr)
	}
	if len(raw) > MaxPairBodyBytes {
		return "", errors.New("bootstrap pairing code file exceeds maximum allowed size")
	}
	code := strings.TrimSpace(string(raw))
	if len(code) < minBootstrapPairingCodeLen || len(code) > maxBootstrapPairingCodeLen {
		return "", fmt.Errorf("bootstrap pairing code must be between %d and %d characters", minBootstrapPairingCodeLen, maxBootstrapPairingCodeLen)
	}
	if !utf8.ValidString(code) {
		return "", errors.New("bootstrap pairing code must be valid UTF-8")
	}
	for _, r := range code {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("bootstrap pairing code must not contain whitespace or control characters")
		}
	}
	return code, nil
}

// AuthConfig configures one-time pairing and ephemeral or persistent bearer session behavior.
type AuthConfig struct {
	PairingCode       string
	PairingTTL        time.Duration
	MaxFailedAttempts int
	SessionTTL        time.Duration
	SessionIdleTTL    time.Duration
	PersistentPairing bool
	StateDir          string
	PersistentIdleTTL time.Duration
	Now               func() time.Time
}

type persistedTokenRecord struct {
	ID         string    `json:"id"`
	TokenHash  string    `json:"tokenHash"`
	Origin     string    `json:"origin"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type persistedTokenStore struct {
	Version int                    `json:"version"`
	Tokens  []persistedTokenRecord `json:"tokens"`
}

type authSession struct {
	id                  string
	tokenHash           [32]byte
	origin              string
	persistent          bool
	createdAt           time.Time
	expiresAt           time.Time
	lastSeenAt          time.Time
	persistedLastSeenAt time.Time
	ctx                 context.Context
	cancel              context.CancelFunc
	timer               *time.Timer
}

type pendingRevocation struct {
	id        string
	tokenHash [32]byte
	origin    string
}

// AuthManager enforces single-use pairing with failure lockout and manages
// 256-bit bearer session tokens with constant-time validation.
type AuthManager struct {
	mu                 sync.Mutex
	now                func() time.Time
	pairingCode        string
	pairingCodeHash    [32]byte
	pairingExpiresAt   time.Time
	pairingConsumed    bool
	pairingLocked      bool
	failedAttempts     int
	maxFailedAttempts  int
	sessionTTL         time.Duration
	sessionIdleTTL     time.Duration
	persistentPairing  bool
	stateDir           string
	persistentIdleTTL  time.Duration
	sessions           map[string]*authSession
	pendingRevocations map[string]pendingRevocation
	savePersistentHook func() error
	closed             bool
	onInvalidate       func(authID, reason string)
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
	var stateDir string
	if cfg.PersistentPairing {
		stateDir = strings.TrimSpace(cfg.StateDir)
		if stateDir == "" {
			var err error
			stateDir, err = DefaultStateDir()
			if err != nil {
				return nil, err
			}
		}
		stateDir = filepath.Clean(stateDir)
		if !utf8.ValidString(stateDir) || hasControlRune(stateDir) {
			return nil, errors.New("state directory path is invalid")
		}
	}
	now := nowFn().UTC()
	am := &AuthManager{
		now:                nowFn,
		pairingCode:        code,
		pairingCodeHash:    sha256.Sum256([]byte(code)),
		pairingExpiresAt:   now.Add(cmp.Or(cfg.PairingTTL, DefaultPairingTTL)),
		maxFailedAttempts:  cmp.Or(cfg.MaxFailedAttempts, DefaultMaxPairingFailures),
		sessionTTL:         cmp.Or(cfg.SessionTTL, DefaultSessionTTL),
		sessionIdleTTL:     cmp.Or(cfg.SessionIdleTTL, DefaultSessionIdleTTL),
		persistentPairing:  cfg.PersistentPairing,
		stateDir:           stateDir,
		persistentIdleTTL:  cmp.Or(cfg.PersistentIdleTTL, DefaultPersistentIdleTTL),
		sessions:           make(map[string]*authSession),
		pendingRevocations: make(map[string]pendingRevocation),
	}
	if am.persistentPairing {
		if err := am.loadPersistentTokens(now); err != nil {
			am.close()
			return nil, err
		}
	}
	return am, nil
}

func (a *AuthManager) PersistentPairing() bool {
	return a.persistentPairing
}

func (a *AuthManager) EffectiveIdleTTL() time.Duration {
	if a.persistentPairing {
		return a.persistentIdleTTL
	}
	return a.sessionIdleTTL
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
	token, exp, sessID, _, err := a.PairWithOrigin(submitted, "")
	return token, exp, sessID, err
}

func (a *AuthManager) PairWithOrigin(submitted, origin string) (sessionToken string, expiresAt time.Time, authSessionID string, persistent bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return "", time.Time{}, "", false, ErrUnauthorized
	}
	if a.pairingLocked {
		return "", time.Time{}, "", false, ErrPairingRateLimited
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
		return "", time.Time{}, "", false, ErrUnauthorized
	}

	origin = strings.TrimSpace(origin)
	if a.persistentPairing && origin == "" {
		return "", time.Time{}, "", false, fmt.Errorf("%w: origin is required for persistent pairing", ErrBadRequest)
	}

	token, err := generateBearerToken()
	if err != nil {
		return "", time.Time{}, "", false, fmt.Errorf("mint session token: %w", err)
	}
	sessID, err := randomPrefixedID("auth_", 8)
	if err != nil {
		return "", time.Time{}, "", false, fmt.Errorf("mint auth session id: %w", err)
	}

	exp := now.Add(a.sessionTTL)
	if a.persistentPairing {
		exp = now.Add(a.persistentIdleTTL)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess := &authSession{
		id:                  sessID,
		tokenHash:           sha256.Sum256([]byte(token)),
		origin:              origin,
		persistent:          a.persistentPairing,
		createdAt:           now,
		expiresAt:           exp,
		lastSeenAt:          now,
		persistedLastSeenAt: now,
		ctx:                 ctx,
		cancel:              cancel,
	}
	if !a.persistentPairing {
		sess.origin = ""
	}

	a.sessions[sessID] = sess
	if a.persistentPairing {
		if err := a.savePersistentLocked(); err != nil {
			delete(a.sessions, sessID)
			cancel()
			return "", time.Time{}, "", false, fmt.Errorf("persist paired token: %w", err)
		}
	}

	a.pairingConsumed = true
	a.pairingCode = ""
	a.pairingCodeHash = [32]byte{}
	a.scheduleExpiryLocked(sess, now)
	return token, exp, sessID, a.persistentPairing, nil
}

func (a *AuthManager) Authenticate(authHeader string) (string, bool) {
	return a.AuthenticateWithOrigin(authHeader, "")
}

func (a *AuthManager) AuthenticateWithOrigin(authHeader, origin string) (string, bool) {
	sess := a.authenticate(authHeader, origin)
	if sess == nil {
		return "", false
	}
	return sess.id, true
}

func (a *AuthManager) authenticateRequest(header, origin string) (context.Context, string, bool) {
	sess := a.authenticate(header, origin)
	if sess == nil {
		return nil, "", false
	}
	return sess.ctx, sess.id, true
}

// authenticateForRevoke authenticates either an active session or an already
// memory-revoked persistent session whose durable store removal previously failed,
// enabling callers to retry DELETE /v1/auth/session after a transient storage error.
func (a *AuthManager) authenticateForRevoke(authHeader, origin string) (string, bool) {
	if sess := a.authenticate(authHeader, origin); sess != nil {
		return sess.id, true
	}
	token, ok := parseBearerHeader(authHeader)
	if !ok {
		return "", false
	}
	digest := sha256.Sum256([]byte(token))

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return "", false
	}
	var matched *pendingRevocation
	for _, p := range a.pendingRevocations {
		if subtle.ConstantTimeCompare(digest[:], p.tokenHash[:]) == 1 {
			cp := p
			matched = &cp
		}
	}
	if matched == nil {
		return "", false
	}
	if matched.origin != "" && subtle.ConstantTimeCompare([]byte(matched.origin), []byte(origin)) != 1 {
		return "", false
	}
	return matched.id, true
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

func (a *AuthManager) authenticate(authHeader, origin string) *authSession {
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
	if matched.origin != "" && subtle.ConstantTimeCompare([]byte(matched.origin), []byte(origin)) != 1 {
		a.mu.Unlock()
		return nil
	}
	if !now.Before(a.deadline(matched)) {
		wasPersistent := matched.persistent
		a.invalidateLocked(matched)
		if wasPersistent {
			_ = a.savePersistentLocked()
		}
		a.mu.Unlock()
		a.notifyInvalidated(matched.id, "auth_session_expired")
		return nil
	}
	matched.lastSeenAt = now
	if matched.persistent {
		matched.expiresAt = now.Add(a.persistentIdleTTL)
		persistInterval := min(time.Hour, max(a.persistentIdleTTL/4, time.Second))
		if now.Sub(matched.persistedLastSeenAt) >= persistInterval {
			matched.persistedLastSeenAt = now
			_ = a.savePersistentLocked()
		}
	}
	a.mu.Unlock()
	return matched
}

func (a *AuthManager) deadline(sess *authSession) time.Time {
	if sess.persistent {
		idle := sess.lastSeenAt.Add(a.persistentIdleTTL)
		if !sess.expiresAt.IsZero() && sess.expiresAt.Before(idle) {
			return sess.expiresAt
		}
		return idle
	}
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
		wasPersistent := sess.persistent
		a.invalidateLocked(sess)
		if wasPersistent {
			_ = a.savePersistentLocked()
		}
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

func (a *AuthManager) Revoke(authSessionID string) error {
	a.mu.Lock()
	sess := a.sessions[authSessionID]
	var persistErr error
	if sess != nil {
		wasPersistent := sess.persistent
		pending := pendingRevocation{
			id:        sess.id,
			tokenHash: sess.tokenHash,
			origin:    sess.origin,
		}
		a.invalidateLocked(sess)
		if wasPersistent {
			persistErr = a.savePersistentLocked()
			if persistErr != nil {
				a.pendingRevocations[sess.id] = pending
			}
		}
	} else if _, isPending := a.pendingRevocations[authSessionID]; isPending {
		persistErr = a.savePersistentLocked()
	}
	a.mu.Unlock()
	if sess != nil {
		a.notifyInvalidated(sess.id, "auth_session_revoked")
	}
	if persistErr != nil {
		return fmt.Errorf("persist revoked session removal: %w", persistErr)
	}
	return nil
}

func (a *AuthManager) pairedTokensPath() string {
	return filepath.Join(a.stateDir, pairedTokensFilename)
}

func (a *AuthManager) loadPersistentTokens(now time.Time) error {
	path := a.pairedTokensPath()
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open persistent paired tokens store: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxPairedTokensFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return fmt.Errorf("read persistent paired tokens store: %w", readErr)
	}
	if len(raw) > maxPairedTokensFileBytes {
		return errors.New("persistent paired tokens store exceeds maximum allowed size")
	}
	var store persistedTokenStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return fmt.Errorf("decode persistent paired tokens store: %w", err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	pruned := false
	for _, rec := range store.Tokens {
		id := strings.TrimSpace(rec.ID)
		origin := strings.TrimSpace(rec.Origin)
		rawHash, hexErr := hex.DecodeString(strings.TrimSpace(rec.TokenHash))
		if id == "" || origin == "" || hexErr != nil || len(rawHash) != sha256.Size {
			pruned = true
			continue
		}
		var hash [32]byte
		copy(hash[:], rawHash)
		createdAt := rec.CreatedAt.UTC()
		lastSeenAt := rec.LastSeenAt.UTC()
		if lastSeenAt.IsZero() {
			lastSeenAt = createdAt
		}
		if createdAt.IsZero() {
			createdAt = lastSeenAt
		}
		if lastSeenAt.IsZero() {
			pruned = true
			continue
		}
		exp := lastSeenAt.Add(a.persistentIdleTTL)
		if !rec.ExpiresAt.IsZero() && rec.ExpiresAt.UTC().Before(exp) {
			exp = rec.ExpiresAt.UTC()
		}
		if !now.Before(exp) {
			pruned = true
			continue
		}
		if _, dup := a.sessions[id]; dup {
			pruned = true
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		sess := &authSession{
			id:                  id,
			tokenHash:           hash,
			origin:              origin,
			persistent:          true,
			createdAt:           createdAt,
			expiresAt:           exp,
			lastSeenAt:          lastSeenAt,
			persistedLastSeenAt: lastSeenAt,
			ctx:                 ctx,
			cancel:              cancel,
		}
		a.sessions[id] = sess
		a.scheduleExpiryLocked(sess, now)
	}
	if pruned {
		_ = a.savePersistentLocked()
	}
	return nil
}

func (a *AuthManager) savePersistentLocked() error {
	if !a.persistentPairing || a.stateDir == "" {
		return nil
	}
	if a.savePersistentHook != nil {
		if err := a.savePersistentHook(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(a.stateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := os.Chmod(a.stateDir, 0o700); err != nil {
		return fmt.Errorf("chmod state dir: %w", err)
	}

	records := make([]persistedTokenRecord, 0, len(a.sessions))
	for _, sess := range a.sessions {
		if !sess.persistent || sess.origin == "" {
			continue
		}
		records = append(records, persistedTokenRecord{
			ID:         sess.id,
			TokenHash:  hex.EncodeToString(sess.tokenHash[:]),
			Origin:     sess.origin,
			CreatedAt:  sess.createdAt.UTC(),
			LastSeenAt: sess.lastSeenAt.UTC(),
			ExpiresAt:  sess.expiresAt.UTC(),
		})
	}
	slices.SortFunc(records, func(x, y persistedTokenRecord) int {
		if c := x.CreatedAt.Compare(y.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(x.ID, y.ID)
	})

	payload, err := json.MarshalIndent(persistedTokenStore{
		Version: pairedTokensSchemaVersion,
		Tokens:  records,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal paired tokens: %w", err)
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(a.stateDir, ".paired-tokens-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp paired tokens file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp paired tokens file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp paired tokens file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp paired tokens file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp paired tokens file: %w", err)
	}
	finalPath := a.pairedTokensPath()
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("rename paired tokens file: %w", err)
	}
	cleanupTmp = false
	_ = os.Chmod(finalPath, 0o600)
	clear(a.pendingRevocations)
	return nil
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
