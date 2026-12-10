package credvault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func testKey(fill byte) []byte {
	return bytes.Repeat([]byte{fill}, KeySizeBytes)
}

func TestKeyring_EncryptDecryptRoundTripAndRandomNonces(t *testing.T) {
	kr, err := NewKeyring("primary", testKey(0x11), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	const ref = "ORDER_MYSQL_RO"
	const dsn = "ro_user:super-secret-pass-987@tcp(10.0.0.12:3306)/orders?parseTime=true"

	ct1, kid1, err := kr.Encrypt(ref, dsn)
	if err != nil {
		t.Fatalf("Encrypt #1: %v", err)
	}
	ct2, kid2, err := kr.Encrypt(ref, dsn)
	if err != nil {
		t.Fatalf("Encrypt #2: %v", err)
	}
	if kid1 != "primary" || kid2 != "primary" {
		t.Fatalf("keyIDs = %q, %q; want primary", kid1, kid2)
	}
	if !strings.HasPrefix(ct1, "cv1.primary.") {
		t.Fatalf("ciphertext prefix = %q, want cv1.primary.", ct1)
	}
	if ct1 == ct2 {
		t.Fatal("encrypting identical plaintext twice must produce distinct ciphertexts (random nonce)")
	}
	if strings.Contains(ct1, "super-secret-pass-987") || strings.Contains(ct1, dsn) {
		t.Fatal("ciphertext must not contain plaintext DSN")
	}

	got1, err := kr.Decrypt(ref, ct1)
	if err != nil || got1 != dsn {
		t.Fatalf("Decrypt #1 = (%q, %v), want (%q, nil)", got1, err, dsn)
	}
	got2, err := kr.Decrypt(ref, ct2)
	if err != nil || got2 != dsn {
		t.Fatalf("Decrypt #2 = (%q, %v), want (%q, nil)", got2, err, dsn)
	}
}

func TestKeyring_CrossRefAADTamperRejectedWithoutLeakingPlaintext(t *testing.T) {
	kr, err := NewKeyring("k1", testKey(0x22), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	const secretDSN = "ro:ultra_secret_password_xyz@tcp(db.internal:3306)/billing"
	ct, _, err := kr.Encrypt("BILLING_MYSQL_RO", secretDSN)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Transplanting ciphertext from BILLING_MYSQL_RO to ORDER_MYSQL_RO must fail AAD check.
	got, err := kr.Decrypt("ORDER_MYSQL_RO", ct)
	if !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-ref Decrypt err = %v, want ErrDecryptFailed", err)
	}
	if got != "" {
		t.Fatalf("cross-ref Decrypt returned non-empty plaintext")
	}
	if strings.Contains(err.Error(), "ultra_secret_password_xyz") || strings.Contains(err.Error(), secretDSN) {
		t.Fatalf("error leaked plaintext: %v", err)
	}

	// Tampering with ciphertext/GCM tag bytes must fail authentication deterministically.
	parts := strings.SplitN(ct, ".", 3)
	raw, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode ciphertext payload: %v", err)
	}
	raw[len(raw)-1] ^= 0x01
	tampered := parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(raw)
	if _, err := kr.Decrypt("BILLING_MYSQL_RO", tampered); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("tampered Decrypt err = %v, want ErrDecryptFailed", err)
	}
}

func TestKeyring_LegacyKeyRotationDecryptionAndWrongKeyFailure(t *testing.T) {
	oldKey := testKey(0x33)
	newKey := testKey(0x44)
	wrongKey := testKey(0x55)

	oldRing, err := NewKeyring("k_2026_01", oldKey, nil)
	if err != nil {
		t.Fatalf("oldRing: %v", err)
	}
	const dsn = "postgres://ro:rot_secret_pw@pg.internal:5432/app?sslmode=require"
	oldCiphertext, oldKID, err := oldRing.Encrypt("APP_PG_RO", dsn)
	if err != nil {
		t.Fatalf("old Encrypt: %v", err)
	}
	if oldKID != "k_2026_01" {
		t.Fatalf("oldKID = %q, want k_2026_01", oldKID)
	}

	// Rotated ring encrypts with k_2026_06 and decrypts both old and new ciphertexts.
	rotatedRing, err := NewKeyring("k_2026_06", newKey, map[string][]byte{"k_2026_01": oldKey})
	if err != nil {
		t.Fatalf("rotatedRing: %v", err)
	}
	gotOld, err := rotatedRing.Decrypt("APP_PG_RO", oldCiphertext)
	if err != nil || gotOld != dsn {
		t.Fatalf("Decrypt old with rotated ring = (%q, %v), want (%q, nil)", gotOld, err, dsn)
	}
	newCiphertext, newKID, err := rotatedRing.Encrypt("APP_PG_RO", dsn)
	if err != nil {
		t.Fatalf("new Encrypt: %v", err)
	}
	if newKID != "k_2026_06" || !strings.HasPrefix(newCiphertext, "cv1.k_2026_06.") {
		t.Fatalf("new ciphertext/keyId unexpected: %q %q", newKID, newCiphertext)
	}
	gotNew, err := rotatedRing.Decrypt("APP_PG_RO", newCiphertext)
	if err != nil || gotNew != dsn {
		t.Fatalf("Decrypt new with rotated ring = (%q, %v), want (%q, nil)", gotNew, err, dsn)
	}

	// Wrong key under the same keyId fails with ErrDecryptFailed and zero plaintext leakage.
	wrongRing, err := NewKeyring("k_2026_01", wrongKey, nil)
	if err != nil {
		t.Fatalf("wrongRing: %v", err)
	}
	if plain, err := wrongRing.Decrypt("APP_PG_RO", oldCiphertext); !errors.Is(err, ErrDecryptFailed) || plain != "" {
		t.Fatalf("wrong key Decrypt = (%q, %v), want ('', ErrDecryptFailed)", plain, err)
	} else if strings.Contains(err.Error(), "rot_secret_pw") {
		t.Fatalf("wrong key error leaked secret: %v", err)
	}

	// Unknown keyId fails with ErrUnknownKeyID.
	missingKeyRing, err := NewKeyring("k_2026_06", newKey, nil)
	if err != nil {
		t.Fatalf("missingKeyRing: %v", err)
	}
	if _, err := missingKeyRing.Decrypt("APP_PG_RO", oldCiphertext); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("missing keyId Decrypt err = %v, want ErrUnknownKeyID", err)
	}

	// KeyId header swap attack: rewriting keyId in envelope prefix fails AAD verification
	// even if the substituted keyId exists in the keyring.
	sameKeyRing, err := NewKeyring("k_2026_06", oldKey, map[string][]byte{"k_2026_01": oldKey})
	if err != nil {
		t.Fatalf("sameKeyRing: %v", err)
	}
	swappedEnvelope := strings.Replace(oldCiphertext, "cv1.k_2026_01.", "cv1.k_2026_06.", 1)
	if _, err := sameKeyRing.Decrypt("APP_PG_RO", swappedEnvelope); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("swapped keyId envelope err = %v, want ErrDecryptFailed", err)
	}
}

func TestKeyring_DerivedFallbackAndValidation(t *testing.T) {
	derivedA, err := NewDerivedKeyring("super-long-jwt-secret-0123456789abcdef", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring A: %v", err)
	}
	derivedB, err := NewDerivedKeyring("super-long-jwt-secret-0123456789abcdef", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring B: %v", err)
	}
	if derivedA.PrimaryKeyID() != DerivedKeyID {
		t.Fatalf("PrimaryKeyID = %q, want %q", derivedA.PrimaryKeyID(), DerivedKeyID)
	}
	ct, kid, err := derivedA.Encrypt("DEMO_RO", "user:pass@tcp(127.0.0.1:3306)/demo")
	if err != nil {
		t.Fatalf("derived Encrypt: %v", err)
	}
	if kid != DerivedKeyID {
		t.Fatalf("kid = %q, want %q", kid, DerivedKeyID)
	}
	plain, err := derivedB.Decrypt("DEMO_RO", ct)
	if err != nil || plain != "user:pass@tcp(127.0.0.1:3306)/demo" {
		t.Fatalf("derived Decrypt = (%q, %v)", plain, err)
	}

	if _, err := NewDerivedKeyring("   ", nil); err == nil {
		t.Fatal("empty jwtSecret must fail")
	}
	if _, err := NewKeyring("bad.id", testKey(1), nil); !errors.Is(err, ErrInvalidKeyID) {
		t.Fatalf("invalid keyId err = %v, want ErrInvalidKeyID", err)
	}
	if _, err := NewKeyring("primary", []byte("short"), nil); !errors.Is(err, ErrInvalidKeyLength) {
		t.Fatalf("short key err = %v, want ErrInvalidKeyLength", err)
	}
	if _, err := NewKeyring("primary", testKey(1), map[string][]byte{"primary": testKey(2)}); !errors.Is(err, ErrDuplicateKeyID) {
		t.Fatalf("duplicate keyId err = %v, want ErrDuplicateKeyID", err)
	}
	if _, _, err := derivedA.Encrypt("DEMO_RO", ""); !errors.Is(err, ErrEmptyPlaintext) {
		t.Fatalf("empty plaintext err = %v, want ErrEmptyPlaintext", err)
	}
	for _, badEnv := range []string{"", "wh1.abc", "cv1.onlytwo", "cv1.bad.key.extra", "cv1.derived-v1.!!!", "cv1.derived-v1.AAAA"} {
		if _, err := derivedA.Decrypt("DEMO_RO", badEnv); !errors.Is(err, ErrInvalidEnvelope) {
			t.Fatalf("bad envelope %q err = %v, want ErrInvalidEnvelope", badEnv, err)
		}
	}
}

func TestKeyring_RewrapAndScopedAAD(t *testing.T) {
	oldKey := testKey(0x61)
	newKey := testKey(0x62)

	oldRing, err := NewKeyring("k_old", oldKey, nil)
	if err != nil {
		t.Fatalf("oldRing: %v", err)
	}
	const ref = "ORDERS_RO"
	const dsn = "ro:rewrap-secret-pw@tcp(10.0.0.5:3306)/orders"
	oldCT, _, err := oldRing.Encrypt(ref, dsn)
	if err != nil {
		t.Fatalf("old Encrypt: %v", err)
	}

	rotatedRing, err := NewKeyring("k_new", newKey, map[string][]byte{"k_old": oldKey})
	if err != nil {
		t.Fatalf("rotatedRing: %v", err)
	}

	// Rewrap legacy envelope to new primary key.
	newCT, rewrapped, err := rotatedRing.Rewrap(ref, oldCT)
	if err != nil || !rewrapped {
		t.Fatalf("Rewrap legacy = (%q, %v, %v), want rewrapped=true", newCT, rewrapped, err)
	}
	if !strings.HasPrefix(newCT, "cv1.k_new.") {
		t.Fatalf("rewrapped ciphertext prefix = %q, want cv1.k_new.", newCT)
	}

	// Primary-only keyring (legacy retired) must decrypt the rewrapped ciphertext cleanly.
	primaryOnlyRing, err := NewKeyring("k_new", newKey, nil)
	if err != nil {
		t.Fatalf("primaryOnlyRing: %v", err)
	}
	got, err := primaryOnlyRing.Decrypt(ref, newCT)
	if err != nil || got != dsn {
		t.Fatalf("Decrypt after retiring legacy key = (%q, %v), want (%q, nil)", got, err, dsn)
	}

	// Rewrapping an envelope already sealed under PrimaryKeyID is a verified no-op.
	sameCT, rewrapped2, err := primaryOnlyRing.Rewrap(ref, newCT)
	if err != nil || rewrapped2 || sameCT != newCT {
		t.Fatalf("Rewrap primary = (same=%v, rewrapped=%v, err=%v), want no-op", sameCT == newCT, rewrapped2, err)
	}

	// Cross-ref tamper fails Rewrap without leaking plaintext.
	if _, _, err := rotatedRing.Rewrap("OTHER_REF", oldCT); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-ref Rewrap err = %v, want ErrDecryptFailed", err)
	} else if strings.Contains(err.Error(), "rewrap-secret-pw") {
		t.Fatalf("Rewrap error leaked secret: %v", err)
	}

	// Scoped AAD namespace (e.g. mfa-totp:<userID>) round-trips and rejects cross-user transplant.
	mfaCT, _, err := primaryOnlyRing.Encrypt("mfa-totp:42", "JBSWY3DPEHPK3PXP")
	if err != nil {
		t.Fatalf("Encrypt scoped AAD: %v", err)
	}
	plainMFA, err := primaryOnlyRing.Decrypt("mfa-totp:42", mfaCT)
	if err != nil || plainMFA != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("Decrypt scoped AAD = (%q, %v)", plainMFA, err)
	}
	if _, err := primaryOnlyRing.Decrypt("mfa-totp:99", mfaCT); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("cross-user MFA AAD err = %v, want ErrDecryptFailed", err)
	}
}
