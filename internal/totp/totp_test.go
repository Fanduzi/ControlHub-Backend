package totp

import (
	"encoding/base32"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGenerateSecretAndOTPAuthURL(t *testing.T) {
	s1, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret #1: %v", err)
	}
	s2, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret #2: %v", err)
	}
	if len(s1) != 32 || len(s2) != 32 {
		t.Fatalf("expected 32-char unpadded base32 secrets, got %d and %d", len(s1), len(s2))
	}
	if s1 == s2 {
		t.Fatal("expected distinct random TOTP secrets")
	}
	if strings.Contains(s1, "=") {
		t.Fatalf("secret must be unpadded base32, got %q", s1)
	}

	uri := BuildOTPAuthURL("ControlHub", "alice@example.com", s1)
	if !strings.HasPrefix(uri, "otpauth://totp/ControlHub:alice@example.com?") {
		t.Fatalf("unexpected otpauth URL prefix: %q", uri)
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", uri, err)
	}
	q := parsed.Query()
	if q.Get("secret") != s1 || q.Get("issuer") != "ControlHub" || q.Get("digits") != "6" || q.Get("period") != "30" || q.Get("algorithm") != "SHA1" {
		t.Fatalf("unexpected otpauth query params: %v", q)
	}
}

func TestRFC6238SHA1Vectors(t *testing.T) {
	// Official RFC 6238 Appendix B SHA-1 seed: ASCII "12345678901234567890" (20 bytes).
	seedBase32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))

	// Expected 6-digit TOTP values (last 6 digits of RFC 6238 Appendix B 8-digit SHA-1 vectors).
	vectors := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, tc := range vectors {
		got, err := GenerateCode(seedBase32, time.Unix(tc.unix, 0).UTC())
		if err != nil {
			t.Fatalf("GenerateCode(t=%d): %v", tc.unix, err)
		}
		if got != tc.want {
			t.Fatalf("GenerateCode(t=%d) = %q, want %q", tc.unix, got, tc.want)
		}
	}
}

func TestVerifyCode_SkewReplayAndValidation(t *testing.T) {
	secret, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	base := time.Date(2026, 12, 10, 12, 0, 15, 0, time.UTC)

	codePrev, _ := GenerateCode(secret, base.Add(-30*time.Second))
	codeCurr, _ := GenerateCode(secret, base)
	codeNext, _ := GenerateCode(secret, base.Add(30*time.Second))
	codeTooOld, _ := GenerateCode(secret, base.Add(-60*time.Second))
	codeTooNew, _ := GenerateCode(secret, base.Add(60*time.Second))

	// Previous, current, and next steps (±1 skew) are accepted.
	for _, tc := range []struct {
		name      string
		code      string
		wantDelta int64
	}{
		{"previous step", codePrev, -1},
		{"current step", codeCurr, 0},
		{"next step", codeNext, 1},
	} {
		step, ok, err := VerifyCode(secret, tc.code, base, nil)
		if err != nil || !ok || step != TimeStep(base)+tc.wantDelta {
			t.Fatalf("%s: got (step=%d, ok=%v, err=%v), want step=%d ok=true", tc.name, step, ok, err, TimeStep(base)+tc.wantDelta)
		}
	}

	// Outside ±1 window is rejected.
	if _, ok, err := VerifyCode(secret, codeTooOld, base, nil); err != nil || ok {
		t.Fatalf("code -2 steps must be rejected: ok=%v err=%v", ok, err)
	}
	if _, ok, err := VerifyCode(secret, codeTooNew, base, nil); err != nil || ok {
		t.Fatalf("code +2 steps must be rejected: ok=%v err=%v", ok, err)
	}

	// Replay protection: once current step is used, same step AND older step are rejected,
	// while a strictly newer step is still accepted.
	usedStep := TimeStep(base)
	if _, ok, err := VerifyCode(secret, codeCurr, base, &usedStep); err != nil || ok {
		t.Fatalf("replayed current step must be rejected: ok=%v err=%v", ok, err)
	}
	if _, ok, err := VerifyCode(secret, codePrev, base, &usedStep); err != nil || ok {
		t.Fatalf("older step than lastUsedStep must be rejected: ok=%v err=%v", ok, err)
	}
	if step, ok, err := VerifyCode(secret, codeNext, base, &usedStep); err != nil || !ok || step != usedStep+1 {
		t.Fatalf("next step after lastUsedStep should succeed: step=%d ok=%v err=%v", step, ok, err)
	}

	// Non-6-digit codes fail without error; bad secret returns ErrInvalidSecret.
	for _, badCode := range []string{"", "12345", "1234567", "abcdef", "123 45"} {
		if _, ok, err := VerifyCode(secret, badCode, base, nil); err != nil || ok {
			t.Fatalf("bad code %q: ok=%v err=%v", badCode, ok, err)
		}
	}
	if _, _, err := VerifyCode("not-base32!!!", "123456", base, nil); err != ErrInvalidSecret {
		t.Fatalf("bad secret err = %v, want ErrInvalidSecret", err)
	}
}
