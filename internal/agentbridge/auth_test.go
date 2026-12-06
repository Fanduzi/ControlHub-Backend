package agentbridge

import (
	"errors"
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
	am2.Revoke(authID2)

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
