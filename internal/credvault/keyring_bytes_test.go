package credvault

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestKeyring_EncryptDecryptBytes_LocalAndLegacy(t *testing.T) {
	k1 := bytes.Repeat([]byte{0x11}, KeySizeBytes)
	k2 := bytes.Repeat([]byte{0x22}, KeySizeBytes)

	kr1, err := NewKeyring("k1", k1, nil)
	if err != nil {
		t.Fatalf("NewKeyring k1: %v", err)
	}
	aadRef := "data_export_artifact:42:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	plain := []byte("PK\x03\x04deterministic-zip-payload-bytes")

	ct, keyID, err := kr1.EncryptBytesContext(context.Background(), aadRef, plain)
	if err != nil {
		t.Fatalf("EncryptBytesContext: %v", err)
	}
	if keyID != "k1" {
		t.Fatalf("keyID = %q, want k1", keyID)
	}

	got, err := kr1.DecryptBytesContext(context.Background(), aadRef, ct)
	if err != nil {
		t.Fatalf("DecryptBytesContext: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("round-trip mismatch")
	}

	// Wrong AAD must fail authentication.
	if _, err := kr1.DecryptBytesContext(context.Background(), "data_export_artifact:43:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", ct); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("wrong AAD error = %v, want ErrDecryptFailed", err)
	}

	// Tampered ciphertext must fail authentication.
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := kr1.DecryptBytesContext(context.Background(), aadRef, tampered); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("tampered error = %v, want ErrDecryptFailed", err)
	}

	// Rotated keyring keeping k1 as legacy must still decrypt.
	kr2, err := NewKeyring("k2", k2, map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}
	gotLegacy, err := kr2.DecryptBytesContext(context.Background(), aadRef, ct)
	if err != nil || !bytes.Equal(gotLegacy, plain) {
		t.Fatalf("legacy decrypt failed: err=%v", err)
	}
}
