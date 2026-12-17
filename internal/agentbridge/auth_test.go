package agentbridge

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuthManagerSingleUsePairingAndLockout(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	am, err := NewAuthManager(AuthConfig{
		PairingTTL: 10 * time.Minute,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer am.close()

	code := am.PairingCode()
	if !strings.HasPrefix(code, "CHB-") || len(code) < 28 {
		t.Fatalf("unexpected pairing code format: %q", code)
	}
	if !am.PairingAvailable() {
		t.Fatal("expected pairing available initially")
	}

	// Wrong code fails unauthorized without locking on first attempt.
	if _, _, _, err := am.Pair("CHB-WRONG"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong code err = %v, want ErrUnauthorized", err)
	}

	// Correct code succeeds once and mints a 256-bit bearer token.
	tok, exp, authID, err := am.Pair(code)
	if err != nil {
		t.Fatalf("valid Pair failed: %v", err)
	}
	if len(tok) < 40 || authID == "" || !exp.Equal(now.Add(DefaultSessionTTL)) {
		t.Fatalf("unexpected Pair output: len(tok)=%d authID=%q exp=%v", len(tok), authID, exp)
	}
	if am.PairingCode() != "" || am.PairingAvailable() {
		t.Fatal("pairing code must be erased and unavailable after consumption")
	}

	// Replaying the same pairing code fails closed.
	if _, _, _, err := am.Pair(code); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("replayed code err = %v, want ErrUnauthorized", err)
	}

	// 10 failed attempts permanently lock pairing (ErrPairingRateLimited).
	lockedAM, err := NewAuthManager(AuthConfig{
		MaxFailedAttempts: 10,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lockedAM.close()

	realCode := lockedAM.PairingCode()
	for i := 0; i < 10; i++ {
		if _, _, _, err := lockedAM.Pair("CHB-GUESS"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("attempt %d err = %v, want ErrUnauthorized", i+1, err)
		}
	}
	if !lockedAM.IsPairingLocked() || lockedAM.PairingAvailable() || lockedAM.PairingCode() != "" {
		t.Fatal("expected pairing permanently locked after 10 failures")
	}
	if _, _, _, err := lockedAM.Pair(realCode); !errors.Is(err, ErrPairingRateLimited) {
		t.Fatalf("locked Pair err = %v, want ErrPairingRateLimited", err)
	}
}

func TestAuthManagerPairingExpiryAndBearerTTLs(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Expired pairing code fails closed.
	expAM, err := NewAuthManager(AuthConfig{PairingTTL: 5 * time.Minute, Now: getNow})
	if err != nil {
		t.Fatal(err)
	}
	defer expAM.close()
	expCode := expAM.PairingCode()
	advance(6 * time.Minute)
	if expAM.PairingAvailable() {
		t.Fatal("expected expired pairing unavailable")
	}
	if _, _, _, err := expAM.Pair(expCode); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired Pair err = %v, want ErrUnauthorized", err)
	}

	// Idle and absolute TTL checks.
	am, err := NewAuthManager(AuthConfig{
		SessionTTL:     8 * time.Hour,
		SessionIdleTTL: 2 * time.Hour,
		Now:            getNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer am.close()

	tok, _, authID, err := am.Pair(am.PairingCode())
	if err != nil {
		t.Fatal(err)
	}

	// Malformed bearer headers rejected.
	for _, bad := range []string{"", "Basic abc", "Bearer ", "Bearer a b", "Bearer wrong"} {
		if _, ok := am.Authenticate(bad); ok {
			t.Errorf("Authenticate(%q) = true, want false", bad)
		}
	}

	// Activity within idle window refreshes idle deadline up to absolute TTL.
	for i := 0; i < 4; i++ {
		advance(90 * time.Minute)
		gotID, ok := am.Authenticate("Bearer " + tok)
		if !ok || gotID != authID {
			t.Fatalf("step %d Authenticate failed: ok=%v id=%q", i, ok, gotID)
		}
	}
	// Exceed absolute 8h TTL -> expires immediately.
	advance(3 * time.Hour)
	if _, ok := am.Authenticate("Bearer " + tok); ok {
		t.Fatal("expected token expired past absolute TTL")
	}
}

func TestAuthManagerRevokeAndActiveTimerExpiry(t *testing.T) {
	invalidated := make(chan string, 2)
	am, err := NewAuthManager(AuthConfig{
		SessionTTL:     200 * time.Millisecond,
		SessionIdleTTL: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer am.close()
	am.onInvalidate = func(authID, reason string) {
		invalidated <- authID + ":" + reason
	}

	tok, _, authID, err := am.Pair(am.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	if !am.IsValid(authID) {
		t.Fatal("expected auth session valid")
	}

	// Active idle timer invalidates automatically.
	select {
	case got := <-invalidated:
		if got != authID+":auth_session_expired" {
			t.Fatalf("invalidation = %q, want %s:auth_session_expired", got, authID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle expiry timer")
	}
	if _, ok := am.Authenticate("Bearer " + tok); ok {
		t.Fatal("expected expired token rejected")
	}

	// Explicit revocation immediately invalidates and notifies.
	revoked := make(chan string, 1)
	am2, err := NewAuthManager(AuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer am2.close()
	am2.onInvalidate = func(id, reason string) { revoked <- id + ":" + reason }

	tok2, _, authID2, err := am2.Pair(am2.PairingCode())
	if err != nil {
		t.Fatal(err)
	}
	authCtx := am2.sessionContext(authID2)
	if err := am2.Revoke(authID2); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	if authCtx.Err() == nil {
		t.Fatal("expected auth context canceled on Revoke")
	}
	if _, ok := am2.Authenticate("Bearer " + tok2); ok {
		t.Fatal("expected revoked token rejected")
	}
	select {
	case got := <-revoked:
		if got != authID2+":auth_session_revoked" {
			t.Fatalf("revocation = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("expected onInvalidate on Revoke")
	}
}

func TestConsumeBootstrapPairingCodeFileDeletesImmediately(t *testing.T) {
	tmp := t.TempDir()

	// Missing file is tolerated cleanly (e.g. subsequent daemon restarts).
	code, err := ConsumeBootstrapPairingCodeFile(filepath.Join(tmp, "does-not-exist"))
	if err != nil || code != "" {
		t.Fatalf("missing bootstrap file = (%q, %v), want (\"\", nil)", code, err)
	}

	// Valid code is read, trimmed, and immediately unlinked.
	validPath := filepath.Join(tmp, "bootstrap.code")
	if err := os.WriteFile(validPath, []byte("  CHB-BOOTSTRAPCODE1234567890 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, err = ConsumeBootstrapPairingCodeFile(validPath)
	if err != nil || code != "CHB-BOOTSTRAPCODE1234567890" {
		t.Fatalf("valid bootstrap file = (%q, %v)", code, err)
	}
	if _, statErr := os.Stat(validPath); !os.IsNotExist(statErr) {
		t.Fatalf("bootstrap file was NOT deleted after read: stat err=%v", statErr)
	}

	// Too-short code returns error AND STILL unlinks the file.
	shortPath := filepath.Join(tmp, "short.code")
	if err := os.WriteFile(shortPath, []byte("CHB-SHORT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ConsumeBootstrapPairingCodeFile(shortPath); err == nil {
		t.Fatal("expected short bootstrap pairing code rejected")
	}
	if _, statErr := os.Stat(shortPath); !os.IsNotExist(statErr) {
		t.Fatalf("invalid bootstrap file was NOT deleted: stat err=%v", statErr)
	}
}

func TestAuthManagerPersistentOriginBoundTokensSurviveRestartAndRevokeFromDisk(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	stateDir := filepath.Join(t.TempDir(), "state")

	// Memory-only default never writes paired-tokens.json even if StateDir is set.
	memAM, err := NewAuthManager(AuthConfig{
		PersistentPairing: false,
		StateDir:          stateDir,
		Now:               getNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, persistent, err := memAM.PairWithOrigin(memAM.PairingCode(), "http://localhost:3000"); err != nil || persistent {
		t.Fatalf("memory-only PairWithOrigin = (persistent=%v, err=%v)", persistent, err)
	}
	memAM.close()
	if _, err := os.Stat(filepath.Join(stateDir, pairedTokensFilename)); !os.IsNotExist(err) {
		t.Fatalf("memory-only mode must not write %s", pairedTokensFilename)
	}

	// Persistent mode writes SHA-256 hash + origin with 0700/0600 perms and survives restart.
	am1, err := NewAuthManager(AuthConfig{
		PersistentPairing: true,
		StateDir:          stateDir,
		Now:               getNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, authID, persistent, err := am1.PairWithOrigin(am1.PairingCode(), "http://localhost:3000")
	if err != nil || !persistent {
		t.Fatalf("persistent PairWithOrigin = (persistent=%v, err=%v)", persistent, err)
	}
	if !exp.Equal(now.Add(DefaultPersistentIdleTTL)) {
		t.Fatalf("persistent expiry = %v, want %v", exp, now.Add(DefaultPersistentIdleTTL))
	}

	storePath := filepath.Join(stateDir, pairedTokensFilename)
	rawStore, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read paired-tokens.json: %v", err)
	}
	if strings.Contains(string(rawStore), tok) {
		t.Fatalf("paired-tokens.json leaked plaintext bearer token!")
	}
	if !strings.Contains(string(rawStore), `"origin": "http://localhost:3000"`) {
		t.Fatalf("paired-tokens.json missing bound origin: %s", string(rawStore))
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Errorf("state dir perm = %#o, want 0700", perm)
		}
		fileInfo, err := os.Stat(storePath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Errorf("paired-tokens.json perm = %#o, want 0600", perm)
		}
	}

	// Graceful shutdown must keep persisted token intact on disk.
	am1.close()

	// Restart 10 days later -> token still valid for exact Origin, rejected for wrong/empty Origin.
	advance(10 * 24 * time.Hour)
	am2, err := NewAuthManager(AuthConfig{
		PersistentPairing: true,
		StateDir:          stateDir,
		Now:               getNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotID, ok := am2.AuthenticateWithOrigin("Bearer "+tok, "http://localhost:3000"); !ok || gotID != authID {
		t.Fatalf("reloaded AuthenticateWithOrigin failed: ok=%v id=%q want=%q", ok, gotID, authID)
	}
	if _, ok := am2.AuthenticateWithOrigin("Bearer "+tok, "https://other.example"); ok {
		t.Fatal("wrong Origin must be rejected for origin-bound persistent token")
	}
	if _, ok := am2.Authenticate("Bearer " + tok); ok {
		t.Fatal("empty Origin must be rejected for origin-bound persistent token")
	}

	// Revoke removes token from memory AND disk.
	if err := am2.Revoke(authID); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}
	if _, ok := am2.AuthenticateWithOrigin("Bearer "+tok, "http://localhost:3000"); ok {
		t.Fatal("revoked token still accepted in memory")
	}
	am2.close()

	rawAfterRevoke, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAfterRevoke), authID) {
		t.Fatalf("revoked token still present on disk: %s", string(rawAfterRevoke))
	}

	// Restart again -> revoked token stays rejected!
	am3, err := NewAuthManager(AuthConfig{
		PersistentPairing: true,
		StateDir:          stateDir,
		Now:               getNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer am3.close()
	if _, ok := am3.AuthenticateWithOrigin("Bearer "+tok, "http://localhost:3000"); ok {
		t.Fatal("revoked token resurrected after restart")
	}
}
