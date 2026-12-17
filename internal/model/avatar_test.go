package model

import "testing"

func TestCuratedAvatarKeyAllowlist(t *testing.T) {
	keys := AllowedAvatarKeys()
	if len(keys) != 40 {
		t.Fatalf("len(AllowedAvatarKeys()) = %d, want 40", len(keys))
	}
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			t.Fatal("AllowedAvatarKeys() must not include empty string")
		}
		if _, dup := seen[k]; dup {
			t.Fatalf("duplicate avatar key %q", k)
		}
		seen[k] = struct{}{}
		if !IsValidAvatarKey(k) {
			t.Fatalf("IsValidAvatarKey(%q) = false, want true", k)
		}
	}

	// Empty string is valid (initials fallback).
	if !IsValidAvatarKey("") {
		t.Fatal("IsValidAvatarKey(\"\") = false, want true")
	}

	// Mutating returned slice must not affect internal allowlist.
	keys[0] = "tampered"
	if IsValidAvatarKey("tampered") {
		t.Fatal("mutating AllowedAvatarKeys() output corrupted allowlist")
	}
	if !IsValidAvatarKey("corgi") {
		t.Fatal("expected corgi to remain allowlisted")
	}

	for _, bad := range []string{"unknown", "CORGI", " corgi", "corgi ", "../corgi", "corgi.webp", "cat\n"} {
		if IsValidAvatarKey(bad) {
			t.Fatalf("IsValidAvatarKey(%q) = true, want false", bad)
		}
	}
}
