package totp

import (
	"errors"
	"strings"
	"testing"
)

func TestGenerateRecoveryCodes_FormatAlphabetAndUniqueness(t *testing.T) {
	codes, err := GenerateRecoveryCodes(RecoveryCodeCount)
	if err != nil {
		t.Fatalf("GenerateRecoveryCodes: %v", err)
	}
	if len(codes) != RecoveryCodeCount {
		t.Fatalf("len(codes) = %d, want %d", len(codes), RecoveryCodeCount)
	}
	seen := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		if len(code) != 11 || code[5] != '-' {
			t.Fatalf("code %q must be formatted XXXXX-XXXXX", code)
		}
		if _, dup := seen[code]; dup {
			t.Fatalf("duplicate recovery code generated: %q", code)
		}
		seen[code] = struct{}{}
		norm, err := NormalizeRecoveryCode(code)
		if err != nil || len(norm) != RecoveryCodeLength {
			t.Fatalf("NormalizeRecoveryCode(%q) = (%q, %v)", code, norm, err)
		}
		for _, badChar := range []string{"0", "1", "I", "O"} {
			if strings.Contains(norm, badChar) {
				t.Fatalf("code %q contains ambiguous character %q", code, badChar)
			}
		}
	}

	if _, err := GenerateRecoveryCodes(0); err == nil {
		t.Fatal("expected error for zero recovery code count")
	}
}

func TestNormalizeAndHashRecoveryCode_DeterministicAndUserBound(t *testing.T) {
	key, err := DeriveRecoveryCodeKey([]byte("server-master-secret-for-recovery-codes"))
	if err != nil {
		t.Fatalf("DeriveRecoveryCodeKey: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("derived key len = %d, want 32", len(key))
	}
	if _, err := DeriveRecoveryCodeKey(nil); !errors.Is(err, ErrInvalidRecoveryKey) {
		t.Fatalf("nil master secret err = %v, want ErrInvalidRecoveryKey", err)
	}

	canonical := "ABCDE-FGHJK"
	variants := []string{
		"ABCDE-FGHJK",
		"abcde-fghjk",
		"  ab cde - fg hjk  ",
		"ABCDEFGHJK",
	}
	wantHash, err := HashRecoveryCode(key, 7, canonical)
	if err != nil {
		t.Fatalf("HashRecoveryCode canonical: %v", err)
	}
	if len(wantHash) != 64 {
		t.Fatalf("hash len = %d, want 64 hex chars", len(wantHash))
	}
	for _, v := range variants {
		got, err := HashRecoveryCode(key, 7, v)
		if err != nil {
			t.Fatalf("HashRecoveryCode(%q): %v", v, err)
		}
		if got != wantHash {
			t.Fatalf("HashRecoveryCode(%q) = %q, want %q", v, got, wantHash)
		}
	}

	// Cross-user isolation: same code for user 8 must hash differently.
	otherUserHash, err := HashRecoveryCode(key, 8, canonical)
	if err != nil {
		t.Fatalf("HashRecoveryCode user 8: %v", err)
	}
	if otherUserHash == wantHash {
		t.Fatal("recovery code hash must be bound to userID")
	}

	// Cross-key isolation: different server key must hash differently.
	otherKey, _ := DeriveRecoveryCodeKey([]byte("different-server-master-secret-00000000"))
	otherKeyHash, err := HashRecoveryCode(otherKey, 7, canonical)
	if err != nil {
		t.Fatalf("HashRecoveryCode other key: %v", err)
	}
	if otherKeyHash == wantHash {
		t.Fatal("recovery code hash must depend on server key")
	}

	// Invalid codes rejected.
	for _, bad := range []string{
		"",
		"   ",
		"ABCDE-FGHJ",   // too short (9)
		"ABCDE-FGHJK2", // too long (11)
		"0BCDE-FGHJK",  // '0' excluded
		"1BCDE-FGHJK",  // '1' excluded
		"IBCDE-FGHJK",  // 'I' excluded
		"OBCDE-FGHJK",  // 'O' excluded
		"ABCDE_FGHJK",  // '_' excluded
		"ABCDE\nFGHJK", // newline excluded
	} {
		if _, err := NormalizeRecoveryCode(bad); !errors.Is(err, ErrInvalidRecoveryCode) {
			t.Fatalf("NormalizeRecoveryCode(%q) err = %v, want ErrInvalidRecoveryCode", bad, err)
		}
	}
}
