package consolebff

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

const (
	testActiveKeyHex   = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	testPreviousKeyHex = "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"
	testThirdKeyHex    = "404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f"
	testLocalOrigin    = "http://localhost:3100"
	testHTTPSOrigin    = "https://console.example.com"
	testBearerToken    = "server-held-bearer-token"
)

func mustHexBase64(t *testing.T, rawHex string) string {
	t.Helper()
	b, err := hex.DecodeString(rawHex)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func testEnvLookup(overrides map[string]string) func(string) string {
	base := map[string]string{
		"CONTROLHUB_ENVIRONMENT":        "nonproduction",
		"CONTROLHUB_BFF_SESSION_KEY":    mustBase64NoT(testActiveKeyHex),
		"CONTROLHUB_BFF_CONSOLE_ORIGIN": testLocalOrigin,
		"CONTROLHUB_BFF_SECURE_COOKIES": "false",
	}
	for k, v := range overrides {
		base[k] = v
	}
	return func(key string) string { return base[key] }
}

func mustBase64NoT(rawHex string) string {
	b, err := hex.DecodeString(rawHex)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func testConfig(t *testing.T, overrides map[string]string) Config {
	t.Helper()
	cfg, err := LoadConfig(testEnvLookup(overrides))
	if err != nil {
		t.Fatalf("unexpected invalid test config: %v", err)
	}
	return cfg
}

func testConsoleFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html": {
			Data: []byte("<!doctype html><html><body><div id=\"root\">controlhub-spa</div></body></html>"),
		},
		"assets/app-abc123.js": {
			Data: []byte(strings.Repeat("console.log('controlhub-spa');\n", 80)),
		},
		"favicon.ico": {
			Data: []byte{0x00, 0x00, 0x01, 0x00},
		},
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func decodeJSONMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("invalid json %q: %v", string(body), err)
	}
	return m
}

func assertSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	want := map[string]string{
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "strict-origin-when-cross-origin",
		"Permissions-Policy":      "camera=(), microphone=(), geolocation=()",
		"Content-Security-Policy": "frame-ancestors 'none'",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	activeB64 := mustHexBase64(t, testActiveKeyHex)
	prevB64 := mustHexBase64(t, testPreviousKeyHex)

	t.Run("accepts valid nonproduction local config", func(t *testing.T) {
		cfg, err := LoadConfig(testEnvLookup(nil))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cfg.ActiveKey) != 32 || cfg.PreviousKey != nil || cfg.ConsoleOrigin != testLocalOrigin || cfg.SecureCookies {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("accepts valid production HTTPS config", func(t *testing.T) {
		cfg, err := LoadConfig(testEnvLookup(map[string]string{
			"CONTROLHUB_ENVIRONMENT":        "",
			"CONTROLHUB_BFF_CONSOLE_ORIGIN": testHTTPSOrigin + "/",
			"CONTROLHUB_BFF_SECURE_COOKIES": "true",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ConsoleOrigin != testHTTPSOrigin || !cfg.SecureCookies {
			t.Fatalf("unexpected production config: %+v", cfg)
		}
	})

	t.Run("defaults secure cookies to true", func(t *testing.T) {
		cfg, err := LoadConfig(testEnvLookup(map[string]string{
			"CONTROLHUB_BFF_SECURE_COOKIES": "",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !cfg.SecureCookies {
			t.Fatal("expected SecureCookies=true by default")
		}
	})

	t.Run("accepts distinct previous key", func(t *testing.T) {
		cfg, err := LoadConfig(testEnvLookup(map[string]string{
			"CONTROLHUB_BFF_PREVIOUS_SESSION_KEY": prevB64,
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cfg.PreviousKey) != 32 {
			t.Fatalf("expected 32-byte PreviousKey, got %d", len(cfg.PreviousKey))
		}
	})

	t.Run("normalizes default ports and trailing slash", func(t *testing.T) {
		cfg, err := LoadConfig(testEnvLookup(map[string]string{
			"CONTROLHUB_ENVIRONMENT":        "",
			"CONTROLHUB_BFF_CONSOLE_ORIGIN": "HTTPS://Console.Example.Com:443/",
			"CONTROLHUB_BFF_SECURE_COOKIES": "true",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ConsoleOrigin != "https://console.example.com" {
			t.Fatalf("got origin %q", cfg.ConsoleOrigin)
		}
	})

	twoByteCycle := make([]byte, 32)
	for i := range twoByteCycle {
		if i%2 == 0 {
			twoByteCycle[i] = 0x01
		} else {
			twoByteCycle[i] = 0x02
		}
	}
	sixteenByteCycle := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 2)

	invalidCases := []struct {
		name      string
		overrides map[string]string
	}{
		{"missing active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": ""}},
		{"hex active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": testActiveKeyHex}},
		{"short active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": "short"}},
		{"all-zero active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32))}},
		{"two-byte repeating active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": base64.StdEncoding.EncodeToString(twoByteCycle)}},
		{"16-byte repeating active key", map[string]string{"CONTROLHUB_BFF_SESSION_KEY": base64.StdEncoding.EncodeToString(sixteenByteCycle)}},
		{"previous equals active", map[string]string{"CONTROLHUB_BFF_PREVIOUS_SESSION_KEY": activeB64}},
		{"hex previous key", map[string]string{"CONTROLHUB_BFF_PREVIOUS_SESSION_KEY": testPreviousKeyHex}},
		{"missing origin", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": ""}},
		{"non-url origin", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "not-a-url"}},
		{"ftp origin", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "ftp://localhost:3100"}},
		{"origin with path", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "https://console.example.com/app"}},
		{"origin with userinfo", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "https://user:pass@console.example.com"}},
		{"origin with query", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "https://console.example.com?x=1"}},
		{"origin with fragment", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "https://console.example.com#frag"}},
		{"multiple comma origins", map[string]string{"CONTROLHUB_BFF_CONSOLE_ORIGIN": "https://a.example.com,https://b.example.com"}},
		{"http origin in production", map[string]string{
			"CONTROLHUB_ENVIRONMENT":        "",
			"CONTROLHUB_BFF_CONSOLE_ORIGIN": "http://localhost:3100",
			"CONTROLHUB_BFF_SECURE_COOKIES": "true",
		}},
		{"insecure cookies in production", map[string]string{
			"CONTROLHUB_ENVIRONMENT":        "",
			"CONTROLHUB_BFF_CONSOLE_ORIGIN": testHTTPSOrigin,
			"CONTROLHUB_BFF_SECURE_COOKIES": "false",
		}},
		{"invalid secure cookie policy", map[string]string{"CONTROLHUB_BFF_SECURE_COOKIES": "maybe"}},
	}

	for _, tc := range invalidCases {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := LoadConfig(testEnvLookup(tc.overrides))
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			// Never leak secrets or raw origin values in configuration errors.
			if strings.Contains(err.Error(), activeB64) || strings.Contains(err.Error(), testActiveKeyHex) {
				t.Fatalf("error leaked key material: %v", err)
			}
		})
	}
}

func TestSealAndUnseal(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)

	t.Run("round-trips payload with fixed eight-hour lifetime", func(t *testing.T) {
		sealed, err := Seal(SessionPayload{
			Token:       "server-token-123",
			Role:        "admin",
			Email:       "operator@example.com",
			DisplayName: "Lin Operator",
		}, cfg, now)
		if err != nil {
			t.Fatalf("seal failed: %v", err)
		}
		if strings.Contains(sealed, "server-token-123") || strings.Contains(sealed, "admin") || strings.Contains(sealed, "operator@example.com") {
			t.Fatalf("sealed cookie leaked plaintext: %s", sealed)
		}
		parts := strings.Split(sealed, ".")
		if len(parts) != 5 || parts[0] != "v1" || len(parts[1]) != 8 {
			t.Fatalf("unexpected wire format: %s", sealed)
		}

		got, reason := Unseal(sealed, cfg, now)
		if reason != UnsealOK {
			t.Fatalf("unseal failed: %s", reason)
		}
		if got.Token != "server-token-123" || got.Role != "admin" || got.Email != "operator@example.com" || got.DisplayName != "Lin Operator" {
			t.Fatalf("unexpected payload: %+v", got)
		}
		if got.IAT != now.Unix() || got.EXP-got.IAT != SessionMaxAgeSeconds {
			t.Fatalf("unexpected timestamps: iat=%d exp=%d", got.IAT, got.EXP)
		}
	})

	t.Run("rotation window accepts recent previous-key seal and rejects old previous-key seal", func(t *testing.T) {
		recent, err := Seal(SessionPayload{Token: "tok1", Role: "admin"}, cfg, now)
		if err != nil {
			t.Fatal(err)
		}
		old, err := Seal(SessionPayload{Token: "tok2", Role: "admin"}, cfg, now.Add(-2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		rotated := testConfig(t, map[string]string{
			"CONTROLHUB_BFF_SESSION_KEY":          mustHexBase64(t, testPreviousKeyHex),
			"CONTROLHUB_BFF_PREVIOUS_SESSION_KEY": mustHexBase64(t, testActiveKeyHex),
		})
		if _, reason := Unseal(recent, rotated, now); reason != UnsealOK {
			t.Fatalf("expected recent previous-key seal to pass, got %s", reason)
		}
		if _, reason := Unseal(old, rotated, now); reason != UnsealExpired {
			t.Fatalf("expected old previous-key seal to expire, got %s", reason)
		}

		// Closing the rotation window drops previous-key seals immediately.
		closed := testConfig(t, map[string]string{
			"CONTROLHUB_BFF_SESSION_KEY": mustHexBase64(t, testThirdKeyHex),
		})
		if _, reason := Unseal(recent, closed, now); reason != UnsealUnknownKey {
			t.Fatalf("expected unknown-key after window close, got %s", reason)
		}
	})

	t.Run("active-key seal stays valid up to 8h and expires at exactly 8h", func(t *testing.T) {
		sealed, err := Seal(SessionPayload{Token: "tok", Role: "admin"}, cfg, now)
		if err != nil {
			t.Fatal(err)
		}
		expAt := now.Add(SessionMaxAgeSeconds * time.Second)
		if _, reason := Unseal(sealed, cfg, expAt.Add(-time.Second)); reason != UnsealOK {
			t.Fatalf("expected valid 1s before expiry, got %s", reason)
		}
		if _, reason := Unseal(sealed, cfg, expAt); reason != UnsealExpired {
			t.Fatalf("expected expired at exact 8h boundary, got %s", reason)
		}
	})

	t.Run("rejects tampered, malformed, unknown-key, future-issued, and non-8h-lifetime seals", func(t *testing.T) {
		sealed, err := Seal(SessionPayload{Token: "tok", Role: "admin"}, cfg, now)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(sealed, ".")
		ct, _ := base64.RawURLEncoding.DecodeString(parts[3])
		ct[0] ^= 0xff
		parts[3] = base64.RawURLEncoding.EncodeToString(ct)
		if _, reason := Unseal(strings.Join(parts, "."), cfg, now); reason != UnsealTampered {
			t.Fatalf("expected tampered, got %s", reason)
		}

		for _, bad := range []string{"", "garbage", "v1.abc", "v2.a.b.c.d"} {
			if _, reason := Unseal(bad, cfg, now); reason != UnsealMalformed {
				t.Fatalf("expected malformed for %q, got %s", bad, reason)
			}
		}

		if _, reason := Unseal(sealed, cfg, now.Add(-time.Minute)); reason != UnsealMalformed {
			t.Fatalf("expected malformed for future iat, got %s", reason)
		}

		// Forge a valid AES-GCM seal with exp-iat != 8h.
		block, _ := aes.NewCipher(cfg.ActiveKey)
		aead, _ := cipher.NewGCM(block)
		nonce := make([]byte, 12)
		_, _ = io.ReadFull(rand.Reader, nonce)
		pt, _ := json.Marshal(map[string]any{"token": "t", "role": "admin", "iat": now.Unix(), "exp": now.Unix() + SessionMaxAgeSeconds + 1})
		out := aead.Seal(nil, nonce, pt, nil)
		forged := strings.Join([]string{
			"v1",
			keyID(cfg.ActiveKey),
			base64.RawURLEncoding.EncodeToString(nonce),
			base64.RawURLEncoding.EncodeToString(out[:len(out)-16]),
			base64.RawURLEncoding.EncodeToString(out[len(out)-16:]),
		}, ".")
		if _, reason := Unseal(forged, cfg, now); reason != UnsealMalformed {
			t.Fatalf("expected malformed for non-8h payload, got %s", reason)
		}
	})
}

func TestOperatorSessionEndpoints(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, map[string]string{
		"CONTROLHUB_BFF_SECURE_COOKIES": "true",
	})

	t.Run("POST login sets sealed HttpOnly SameSite=Strict Secure cookie and hides bearer", func(t *testing.T) {
		var sawRemoteAddr string
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/auth/login" {
				t.Fatalf("unexpected upstream call: %s %s", r.Method, r.URL.Path)
			}
			sawRemoteAddr = r.RemoteAddr
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       testBearerToken,
				"role":        "admin",
				"email":       "admin@example.com",
				"displayName": "Ada Admin",
			})
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		req := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"admin@example.com","password":"secret123"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testLocalOrigin)
		req.RemoteAddr = "198.51.100.7:43210"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		res := rec.Result()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", res.StatusCode, rec.Body.String())
		}
		if sawRemoteAddr != "198.51.100.7:43210" {
			t.Fatalf("RemoteAddr not preserved: %q", sawRemoteAddr)
		}
		assertSecurityHeaders(t, res.Header)
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q", res.Header.Get("Cache-Control"))
		}
		if strings.Contains(rec.Body.String(), testBearerToken) {
			t.Fatal("login response leaked bearer token")
		}
		body := decodeJSONMap(t, rec.Body.Bytes())
		if body["email"] != "admin@example.com" || body["role"] != "admin" || body["displayName"] != "Ada Admin" {
			t.Fatalf("unexpected identity body: %+v", body)
		}
		cookie := findCookie(res.Cookies(), SessionCookieName)
		if cookie == nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.MaxAge != SessionMaxAgeSeconds {
			t.Fatalf("unexpected cookie attributes: %+v", cookie)
		}
		if strings.Contains(cookie.Value, testBearerToken) {
			t.Fatal("cookie value leaked plaintext token")
		}

		// GET /api/operator-session returns identity without bearer.
		idReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
		idReq.AddCookie(cookie)
		idRec := httptest.NewRecorder()
		h.ServeHTTP(idRec, idReq)
		if idRec.Code != http.StatusOK {
			t.Fatalf("GET identity status = %d", idRec.Code)
		}
		if strings.Contains(idRec.Body.String(), testBearerToken) {
			t.Fatal("GET identity leaked bearer token")
		}
		idBody := decodeJSONMap(t, idRec.Body.Bytes())
		if idBody["email"] != "admin@example.com" || idBody["role"] != "admin" {
			t.Fatalf("unexpected GET identity: %+v", idBody)
		}
	})

	t.Run("maps backend 401 and 429 and rejects foreign/missing Origin and bad bodies", func(t *testing.T) {
		var status atomic.Int32
		status.Store(http.StatusUnauthorized)
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(int(status.Load()))
			_, _ = w.Write([]byte(`{"message":"account disabled: sensitive detail"}`))
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		// 401 generic unauthorized without leaking backend internals.
		req := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"a@b.c","password":"pw"}`))
		req.Header.Set("Origin", testLocalOrigin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "disabled") {
			t.Fatalf("401 mapping failed: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if findCookie(rec.Result().Cookies(), SessionCookieName) != nil {
			t.Fatal("failed login must not set session cookie")
		}

		// 429 rate-limited includes Retry-After: 60.
		status.Store(http.StatusTooManyRequests)
		req429 := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"a@b.c","password":"pw"}`))
		req429.Header.Set("Origin", testLocalOrigin)
		rec429 := httptest.NewRecorder()
		h.ServeHTTP(rec429, req429)
		if rec429.Code != http.StatusTooManyRequests || rec429.Header().Get("Retry-After") != "60" {
			t.Fatalf("429 mapping failed: status=%d retry=%q body=%s", rec429.Code, rec429.Header().Get("Retry-After"), rec429.Body.String())
		}
		if m := decodeJSONMap(t, rec429.Body.Bytes()); m["error"] != "login_rate_limited" {
			t.Fatalf("unexpected 429 error code: %+v", m)
		}

		// Foreign origin rejected with 403.
		reqEvil := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"a@b.c","password":"pw"}`))
		reqEvil.Header.Set("Origin", "https://evil.example")
		recEvil := httptest.NewRecorder()
		h.ServeHTTP(recEvil, reqEvil)
		if recEvil.Code != http.StatusForbidden {
			t.Fatalf("foreign origin status = %d, want 403", recEvil.Code)
		}

		// Oversized login body rejected with 413.
		reqBig := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"a@b.c","password":"`+strings.Repeat("x", 17*1024)+`"}`))
		reqBig.Header.Set("Origin", testLocalOrigin)
		recBig := httptest.NewRecorder()
		h.ServeHTTP(recBig, reqBig)
		if recBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized login status = %d, want 413", recBig.Code)
		}

		// Malformed login JSON rejected with 400.
		reqBad := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`not-json`))
		reqBad.Header.Set("Origin", testLocalOrigin)
		recBad := httptest.NewRecorder()
		h.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("malformed login status = %d, want 400", recBad.Code)
		}

		// DELETE logout checks Origin and clears cookie on valid Origin.
		reqLogoutBad := httptest.NewRequest(http.MethodDelete, testLocalOrigin+"/api/operator-session", nil)
		reqLogoutBad.Header.Set("Origin", "https://evil.example")
		recLogoutBad := httptest.NewRecorder()
		h.ServeHTTP(recLogoutBad, reqLogoutBad)
		if recLogoutBad.Code != http.StatusForbidden || findCookie(recLogoutBad.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("foreign logout must return 403 without clearing cookie")
		}

		reqLogout := httptest.NewRequest(http.MethodDelete, testLocalOrigin+"/api/operator-session", nil)
		reqLogout.Header.Set("Origin", testLocalOrigin)
		recLogout := httptest.NewRecorder()
		h.ServeHTTP(recLogout, reqLogout)
		if recLogout.Code != http.StatusOK {
			t.Fatalf("logout status = %d, want 200", recLogout.Code)
		}
		cleared := findCookie(recLogout.Result().Cookies(), SessionCookieName)
		if cleared == nil || cleared.MaxAge >= 0 || !strings.Contains(recLogout.Header().Get("Set-Cookie"), "Max-Age=0") {
			t.Fatalf("expected Max-Age=0 clear cookie, got %+v / %q", cleared, recLogout.Header().Get("Set-Cookie"))
		}
	})

	t.Run("fails closed with 503 when BFF config is unavailable", func(t *testing.T) {
		h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("upstream must not be called when BFF config is invalid")
		}), testConsoleFS(), nil)
		req := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"a@b.c","password":"pw"}`))
		req.Header.Set("Origin", testLocalOrigin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("forwards totpCode and preserves mfa_required and invalid_mfa_code controlled codes", func(t *testing.T) {
		var seenTOTP string
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenTOTP = body["totpCode"]
			switch seenTOTP {
			case "":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"mfa_required","message":"two-factor authentication code is required"}`))
			case "999999":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_mfa_code","message":"invalid two-factor authentication code"}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token": testBearerToken,
					"role":  "editor",
					"email": "alice@example.com",
				})
			}
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		// 1. Missing totpCode -> 401 error="mfa_required", no cookie.
		req1 := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw"}`))
		req1.Header.Set("Origin", testLocalOrigin)
		rec1 := httptest.NewRecorder()
		h.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusUnauthorized || decodeJSONMap(t, rec1.Body.Bytes())["error"] != "mfa_required" || findCookie(rec1.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("mfa_required mapping failed: status=%d body=%s", rec1.Code, rec1.Body.String())
		}

		// 2. Wrong totpCode -> 401 error="invalid_mfa_code", no cookie.
		req2 := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw","totpCode":"999999"}`))
		req2.Header.Set("Origin", testLocalOrigin)
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusUnauthorized || decodeJSONMap(t, rec2.Body.Bytes())["error"] != "invalid_mfa_code" || seenTOTP != "999999" {
			t.Fatalf("invalid_mfa_code mapping failed: status=%d seen=%q body=%s", rec2.Code, seenTOTP, rec2.Body.String())
		}

		// 3. Valid totpCode -> 200 OK with sealed HttpOnly session cookie.
		req3 := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw","totpCode":"123456"}`))
		req3.Header.Set("Origin", testLocalOrigin)
		rec3 := httptest.NewRecorder()
		h.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusOK || seenTOTP != "123456" || findCookie(rec3.Result().Cookies(), SessionCookieName) == nil {
			t.Fatalf("valid TOTP BFF login failed: status=%d seen=%q body=%s", rec3.Code, seenTOTP, rec3.Body.String())
		}
	})

	t.Run("forwards recoveryCode, rejects mutual exclusion, and preserves invalid_mfa_code", func(t *testing.T) {
		var seenRecovery string
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenRecovery = body["recoveryCode"]
			if seenRecovery == "ABCDE-FGHJK" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token": testBearerToken,
					"role":  "editor",
					"email": "alice@example.com",
				})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_mfa_code","message":"invalid two-factor authentication code"}`))
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		// Mutual exclusion rejected with 400 invalid_request.
		reqBoth := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw","totpCode":"123456","recoveryCode":"ABCDE-FGHJK"}`))
		reqBoth.Header.Set("Origin", testLocalOrigin)
		recBoth := httptest.NewRecorder()
		h.ServeHTTP(recBoth, reqBoth)
		if recBoth.Code != http.StatusBadRequest {
			t.Fatalf("both totpCode and recoveryCode = %d %s, want 400", recBoth.Code, recBoth.Body.String())
		}

		// Invalid recoveryCode -> 401 {"error":"invalid_mfa_code","message":"invalid-mfa-code"}.
		reqBad := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw","recoveryCode":"WRONG-CODES"}`))
		reqBad.Header.Set("Origin", testLocalOrigin)
		recBad := httptest.NewRecorder()
		h.ServeHTTP(recBad, reqBad)
		badMap := decodeJSONMap(t, recBad.Body.Bytes())
		if recBad.Code != http.StatusUnauthorized || badMap["error"] != "invalid_mfa_code" || badMap["message"] != "invalid-mfa-code" {
			t.Fatalf("bad recoveryCode = %d %s, want 401 invalid_mfa_code", recBad.Code, recBad.Body.String())
		}

		// Valid recoveryCode -> 200 OK with sealed session cookie.
		reqOK := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session", strings.NewReader(`{"email":"alice@example.com","password":"pw","recoveryCode":"ABCDE-FGHJK"}`))
		reqOK.Header.Set("Origin", testLocalOrigin)
		recOK := httptest.NewRecorder()
		h.ServeHTTP(recOK, reqOK)
		if recOK.Code != http.StatusOK || seenRecovery != "ABCDE-FGHJK" || findCookie(recOK.Result().Cookies(), SessionCookieName) == nil {
			t.Fatalf("valid recoveryCode BFF login = %d seen=%q body=%s", recOK.Code, seenRecovery, recOK.Body.String())
		}
	})
}

func TestProxyBoundary(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)
	sealed, err := Seal(SessionPayload{Token: testBearerToken, Role: "admin", Email: "op@example.com"}, cfg, now)
	if err != nil {
		t.Fatal(err)
	}

	makeReq := func(method, target string, body io.Reader, origin string) *http.Request {
		req := httptest.NewRequest(method, testLocalOrigin+target, body)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		return req
	}

	t.Run("forwards with server-held bearer, strips cookies, preserves query string, compresses large JSON", func(t *testing.T) {
		largeJSON := `{"items":[` + strings.Repeat(`{"id":1,"name":"controlhub-resource"},`, 60) + `{"id":999,"name":"last"}]}`
		var gotAuth, gotCookie, gotQuery, gotPath string
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			gotCookie = r.Header.Get("Cookie")
			if r.Header.Get("Accept-Encoding") != "" {
				t.Errorf("upstream should not receive Accept-Encoding, got %q", r.Header.Get("Accept-Encoding"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "evil=1")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Connection", "keep-alive, x-internal-hop")
			w.Header().Set("X-Internal-Hop", "drop-me")
			w.Header().Set("X-Request-Id", "req-123")
			w.Header().Set("Cache-Control", "max-age=60")
			_, _ = w.Write([]byte(largeJSON))
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		req := makeReq(http.MethodGet, "/api/proxy/resources?limit=2&page=1", nil, "")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if gotPath != "/resources" || gotQuery != "limit=2&page=1" || gotAuth != "Bearer "+testBearerToken || gotCookie != "" {
			t.Fatalf("unexpected upstream forwarding: path=%q query=%q auth=%q cookie=%q", gotPath, gotQuery, gotAuth, gotCookie)
		}
		assertSecurityHeaders(t, rec.Header())
		if rec.Header().Get("Cache-Control") != "no-store" ||
			rec.Header().Get("Set-Cookie") != "" ||
			rec.Header().Get("Access-Control-Allow-Origin") != "" ||
			rec.Header().Get("X-Internal-Hop") != "" ||
			rec.Header().Get("X-Request-Id") != "req-123" ||
			rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("unexpected response headers: %+v", rec.Header())
		}
		gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("expected valid gzip body: %v", err)
		}
		plain, err := io.ReadAll(gr)
		if err != nil || string(plain) != largeJSON {
			t.Fatalf("decompressed mismatch: err=%v len=%d", err, len(plain))
		}
	})

	t.Run("refuses blocked prefixes and traversal paths without calling upstream", func(t *testing.T) {
		var called atomic.Int32
		h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Add(1)
		}), testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		badTargets := []string{
			"/api/proxy",
			"/api/proxy/",
			"/api/proxy/.",
			"/api/proxy/resources/../auth/login",
			"/api/proxy/resources/%2e%2e/auth/login",
			"/api/proxy/resources%2fauth",
			"/api/proxy/resources%5cauth",
			"/api/proxy/auth/login",
			"/api/proxy/AUTH/login",
			"/api/proxy/docs",
			"/api/proxy/docs/index.html",
			"/api/proxy/openapi.yaml",
			"/api/proxy/e2e/assembly",
			"/api/proxy/__health",
		}
		for _, target := range badTargets {
			req := makeReq(http.MethodGet, target, nil, "")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s -> status %d, want 404", target, rec.Code)
			}
		}
		if called.Load() != 0 {
			t.Fatalf("upstream called %d times for blocked paths", called.Load())
		}
	})

	t.Run("rejects client Authorization header, bad Origin on unsafe methods, missing/invalid cookie", func(t *testing.T) {
		var called atomic.Int32
		h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Add(1)
		}), testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		// Client Authorization header -> 400 forbidden_header.
		reqAuth := makeReq(http.MethodGet, "/api/proxy/resources", nil, "")
		reqAuth.Header.Set("Authorization", "Bearer client-token")
		recAuth := httptest.NewRecorder()
		h.ServeHTTP(recAuth, reqAuth)
		if recAuth.Code != http.StatusBadRequest || decodeJSONMap(t, recAuth.Body.Bytes())["error"] != "forbidden_header" {
			t.Fatalf("Authorization confusion check failed: %d %s", recAuth.Code, recAuth.Body.String())
		}

		// Unsafe method with missing/foreign Origin -> 403.
		for _, origin := range []string{"", "https://evil.example"} {
			reqUnsafe := makeReq(http.MethodPost, "/api/proxy/resources", strings.NewReader(`{}`), origin)
			recUnsafe := httptest.NewRecorder()
			h.ServeHTTP(recUnsafe, reqUnsafe)
			if recUnsafe.Code != http.StatusForbidden {
				t.Fatalf("unsafe origin=%q got %d, want 403", origin, recUnsafe.Code)
			}
		}

		// Missing cookie -> 401 without clearing cookie.
		reqNoCookie := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/proxy/resources", nil)
		recNoCookie := httptest.NewRecorder()
		h.ServeHTTP(recNoCookie, reqNoCookie)
		if recNoCookie.Code != http.StatusUnauthorized || findCookie(recNoCookie.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("missing cookie: status=%d cookies=%v", recNoCookie.Code, recNoCookie.Result().Cookies())
		}

		// Invalid cookie -> 401 AND clears cookie.
		reqBadCookie := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/proxy/resources", nil)
		reqBadCookie.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "v1.deadbeef.abc.def.ghi"})
		recBadCookie := httptest.NewRecorder()
		h.ServeHTTP(recBadCookie, reqBadCookie)
		if recBadCookie.Code != http.StatusUnauthorized || findCookie(recBadCookie.Result().Cookies(), SessionCookieName) == nil {
			t.Fatalf("invalid cookie: status=%d set-cookie=%q", recBadCookie.Code, recBadCookie.Header().Get("Set-Cookie"))
		}

		if called.Load() != 0 {
			t.Fatalf("upstream called %d times", called.Load())
		}
	})

	t.Run("upstream 401 clears session without leaking details; upstream 403 preserves body and keeps session", func(t *testing.T) {
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/revoked":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"token revoked: session 42"}`))
			case "/denied":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"query_result_disclosure_blocked","message":"blocked by policy"}`))
			case "/databases/1/remediations":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_mfa_code","message":"invalid or already used two-factor authentication code; secret=detail"}`))
			}
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		rec401 := httptest.NewRecorder()
		h.ServeHTTP(rec401, makeReq(http.MethodGet, "/api/proxy/revoked", nil, ""))
		if rec401.Code != http.StatusUnauthorized || strings.Contains(rec401.Body.String(), "revoked") ||
			findCookie(rec401.Result().Cookies(), SessionCookieName) == nil {
			t.Fatalf("upstream 401 handling failed: code=%d body=%s cookie=%v", rec401.Code, rec401.Body.String(), rec401.Header().Get("Set-Cookie"))
		}

		recStepUp := httptest.NewRecorder()
		h.ServeHTTP(recStepUp, makeReq(http.MethodPost, "/api/proxy/databases/1/remediations", strings.NewReader(`{"totpCode":"000000"}`), testLocalOrigin))
		stepUpMap := decodeJSONMap(t, recStepUp.Body.Bytes())
		if recStepUp.Code != http.StatusUnauthorized ||
			stepUpMap["error"] != "invalid_mfa_code" ||
			stepUpMap["message"] != "invalid-mfa-code" ||
			strings.Contains(recStepUp.Body.String(), "secret=detail") ||
			findCookie(recStepUp.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("upstream 401 invalid_mfa_code handling failed: code=%d body=%s cookie=%v", recStepUp.Code, recStepUp.Body.String(), recStepUp.Header().Get("Set-Cookie"))
		}

		rec403 := httptest.NewRecorder()
		h.ServeHTTP(rec403, makeReq(http.MethodGet, "/api/proxy/denied", nil, ""))
		if rec403.Code != http.StatusForbidden ||
			decodeJSONMap(t, rec403.Body.Bytes())["error"] != "query_result_disclosure_blocked" ||
			findCookie(rec403.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("upstream 403 handling failed: code=%d body=%s", rec403.Code, rec403.Body.String())
		}
	})

	t.Run("refuses HTML upstream responses and oversized bodies/responses", func(t *testing.T) {
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/html":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte("<html>unsafe</html>"))
			case "/xhtml":
				w.Header().Set("Content-Type", "application/xhtml+xml")
				_, _ = w.Write([]byte("<html/>"))
			case "/huge":
				w.Header().Set("Content-Type", "application/json")
				chunk := bytes.Repeat([]byte("a"), 1024*1024)
				for i := 0; i < 17; i++ {
					_, _ = w.Write(chunk)
				}
			}
		})
		h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		for _, p := range []string{"/api/proxy/html", "/api/proxy/xhtml", "/api/proxy/huge"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, makeReq(http.MethodGet, p, nil, ""))
			if rec.Code != http.StatusBadGateway {
				t.Errorf("%s -> status %d, want 502", p, rec.Code)
			}
		}

		// Oversized request body (> 10 MiB) -> 413 without calling upstream.
		reqBig := makeReq(http.MethodPost, "/api/proxy/resources", bytes.NewReader(bytes.Repeat([]byte("x"), 10*1024*1024+1)), testLocalOrigin)
		recBig := httptest.NewRecorder()
		h.ServeHTTP(recBig, reqBig)
		if recBig.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized request -> status %d, want 413", recBig.Code)
		}
	})

	t.Run("classifies client cancellation as 499 and proxy backstop timeout as 503", func(t *testing.T) {
		// Pre-canceled context -> 499 with zero upstream calls.
		var called atomic.Int32
		hPre := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Add(1)
		}), testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))
		ctxPre, cancelPre := context.WithCancel(context.Background())
		cancelPre()
		recPre := httptest.NewRecorder()
		hPre.ServeHTTP(recPre, makeReq(http.MethodGet, "/api/proxy/resources", nil, "").WithContext(ctxPre))
		if recPre.Code != 499 || called.Load() != 0 || recPre.Body.Len() != 0 {
			t.Fatalf("pre-cancel: code=%d called=%d body=%q", recPre.Code, called.Load(), recPre.Body.String())
		}

		// Mid-flight client cancel propagates into upstream context -> 499.
		started := make(chan struct{})
		upstreamSawCancel := make(chan struct{})
		hMid := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(upstreamSawCancel)
		}), testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))
		ctxMid, cancelMid := context.WithCancel(context.Background())
		recMid := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			hMid.ServeHTTP(recMid, makeReq(http.MethodGet, "/api/proxy/resources", nil, "").WithContext(ctxMid))
		}()
		<-started
		cancelMid()
		<-upstreamSawCancel
		<-done
		if recMid.Code != 499 {
			t.Fatalf("mid-flight cancel: code=%d, want 499", recMid.Code)
		}

		// Server-side proxy backstop timeout without client cancel -> 503.
		hTimeout := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}), testConsoleFS(), &cfg, WithNow(func() time.Time { return now }), WithProxyTimeout(40*time.Millisecond))
		recTimeout := httptest.NewRecorder()
		hTimeout.ServeHTTP(recTimeout, makeReq(http.MethodGet, "/api/proxy/resources", nil, ""))
		if recTimeout.Code != http.StatusServiceUnavailable {
			t.Fatalf("backstop timeout: code=%d, want 503", recTimeout.Code)
		}

		// Upload read failure without client cancel -> 503.
		reqErrBody := makeReq(http.MethodPost, "/api/proxy/resources", errReader{err: errors.New("broken pipe")}, testLocalOrigin)
		recErrBody := httptest.NewRecorder()
		hPre.ServeHTTP(recErrBody, reqErrBody)
		if recErrBody.Code != http.StatusServiceUnavailable {
			t.Fatalf("broken upload: code=%d, want 503", recErrBody.Code)
		}
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestSinglePortRoutingAndPageGate(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)
	sealed, err := Seal(SessionPayload{Token: testBearerToken, Role: "admin"}, cfg, now)
	if err != nil {
		t.Fatal(err)
	}

	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Handler", "api")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"from":"api","path":"` + r.URL.Path + `"}`))
	})
	h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

	t.Run("unauthenticated pure Console routes redirect 307 to /login preserving path and query", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/audits?environment=staging", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("status = %d, want 307", rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || loc.Path != "/login" || loc.Query().Get("from") != "/audits?environment=staging" || loc.Query().Get("reason") != "" {
			t.Fatalf("unexpected redirect Location: %q", rec.Header().Get("Location"))
		}
	})

	t.Run("v1.6.0 pure Console routes (/status, /schedules, /expiry-radar) redirect 307 while /status/overview stays API-proxied", func(t *testing.T) {
		for _, pathWithQuery := range []string{"/status", "/schedules?tab=active", "/expiry-radar?bucket=7d"} {
			req := httptest.NewRequest(http.MethodGet, testLocalOrigin+pathWithQuery, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusTemporaryRedirect {
				t.Fatalf("%s: status = %d, want 307", pathWithQuery, rec.Code)
			}
			assertSecurityHeaders(t, rec.Header())
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil || loc.Path != "/login" || loc.Query().Get("from") != pathWithQuery || loc.Query().Get("reason") != "" {
				t.Fatalf("%s: unexpected redirect Location: %q", pathWithQuery, rec.Header().Get("Location"))
			}
		}

		// /status/overview is a direct REST API route and must NEVER fall through
		// to the SPA handler regardless of Accept header (including browser HTML navigation).
		for _, accept := range []string{"text/html,application/xhtml+xml", "application/json", "*/*", ""} {
			apiReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/status/overview", nil)
			if accept != "" {
				apiReq.Header.Set("Accept", accept)
			}
			apiRec := httptest.NewRecorder()
			h.ServeHTTP(apiRec, apiReq)
			if apiRec.Code != http.StatusOK || apiRec.Header().Get("X-Handler") != "api" {
				t.Fatalf("/status/overview (Accept=%q) must reach API router, got status=%d handler=%q body=%s",
					accept, apiRec.Code, apiRec.Header().Get("X-Handler"), apiRec.Body.String())
			}
		}
	})

	t.Run("v1.7.0 /changes/42 deep link routes HTML to Console SPA, Bearer to REST API, and proxies Phase 3 paths", func(t *testing.T) {
		// 1. Unauthenticated browser navigation to /changes/42 -> 307 /login?from=%2Fchanges%2F42
		unauthReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/changes/42", nil)
		unauthReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		unauthRec := httptest.NewRecorder()
		h.ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("unauth GET /changes/42 HTML status = %d, want 307", unauthRec.Code)
		}
		loc, err := url.Parse(unauthRec.Header().Get("Location"))
		if err != nil || loc.Path != "/login" || loc.Query().Get("from") != "/changes/42" {
			t.Fatalf("unauth GET /changes/42 redirect Location = %q, want /login?from=/changes/42", unauthRec.Header().Get("Location"))
		}

		// 2. Authenticated browser navigation to /changes/42 -> 200 SPA index.html
		authHTMLReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/changes/42", nil)
		authHTMLReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		authHTMLReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		authHTMLRec := httptest.NewRecorder()
		h.ServeHTTP(authHTMLRec, authHTMLReq)
		if authHTMLRec.Code != http.StatusOK || !strings.Contains(authHTMLRec.Header().Get("Content-Type"), "text/html") || !strings.Contains(authHTMLRec.Body.String(), "controlhub-spa") {
			t.Fatalf("auth GET /changes/42 HTML = %d ct=%q body=%q, want 200 SPA", authHTMLRec.Code, authHTMLRec.Header().Get("Content-Type"), authHTMLRec.Body.String())
		}

		// 3. Direct REST API call with Authorization: Bearer -> reaches apiHandler
		bearerReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/changes/42", nil)
		bearerReq.Header.Set("Accept", "text/html,application/json")
		bearerReq.Header.Set("Authorization", "Bearer backend-jwt-token")
		bearerRec := httptest.NewRecorder()
		h.ServeHTTP(bearerRec, bearerReq)
		if bearerRec.Code != http.StatusOK || bearerRec.Header().Get("X-Handler") != "api" {
			t.Fatalf("Bearer GET /changes/42 = %d handler=%q, want 200 api", bearerRec.Code, bearerRec.Header().Get("X-Handler"))
		}

		// 4. BFF proxy forwards /api/proxy/changes/42/sql-prechecks & /api/proxy/query/team-snippets
		for _, proxyPath := range []string{"/api/proxy/changes/42/sql-prechecks", "/api/proxy/query/team-snippets"} {
			pReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+proxyPath, nil)
			pReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
			pRec := httptest.NewRecorder()
			h.ServeHTTP(pRec, pReq)
			if pRec.Code != http.StatusOK || pRec.Header().Get("X-Handler") != "api" {
				t.Fatalf("proxy GET %s = %d handler=%q body=%s, want 200 api", proxyPath, pRec.Code, pRec.Header().Get("X-Handler"), pRec.Body.String())
			}
		}
	})

	t.Run("v1.8.0 /databases/<positive-int>/diagnostics pure Console route isolates JSON API leaves and invalid paths", func(t *testing.T) {
		// Direct helper matrix.
		for _, valid := range []string{"/databases/1/diagnostics", "/databases/42/diagnostics", "/databases/999999/diagnostics"} {
			if !isDatabaseDiagnosticsConsoleRoute(valid) {
				t.Fatalf("isDatabaseDiagnosticsConsoleRoute(%q) = false, want true", valid)
			}
		}
		for _, invalid := range []string{
			"/databases/0/diagnostics",
			"/databases/01/diagnostics",
			"/databases/abc/diagnostics",
			"/databases/-5/diagnostics",
			"/databases/1/diagnostics/overview",
			"/databases/1/diagnostics/history",
			"/databases/1",
			"/databases/1/diagnostics/",
		} {
			if isDatabaseDiagnosticsConsoleRoute(invalid) {
				t.Fatalf("isDatabaseDiagnosticsConsoleRoute(%q) = true, want false", invalid)
			}
		}

		// 1. Anonymous GET and HEAD on /databases/42/diagnostics with HTML, JSON, wildcard, or empty Accept -> 307 /login?from=...
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, accept := range []string{"text/html,application/xhtml+xml", "application/json", "*/*", ""} {
				req := httptest.NewRequest(method, testLocalOrigin+"/databases/42/diagnostics?tab=locks", nil)
				if accept != "" {
					req.Header.Set("Accept", accept)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusTemporaryRedirect {
					t.Fatalf("%s /databases/42/diagnostics (Accept=%q) = %d, want 307", method, accept, rec.Code)
				}
				assertSecurityHeaders(t, rec.Header())
				loc, err := url.Parse(rec.Header().Get("Location"))
				if err != nil || loc.Path != "/login" || loc.Query().Get("from") != "/databases/42/diagnostics?tab=locks" {
					t.Fatalf("%s /databases/42/diagnostics Location = %q, want /login?from=...", method, rec.Header().Get("Location"))
				}
			}
		}

		// 2. Valid session cookie on /databases/42/diagnostics -> 200 SPA index.html
		for _, accept := range []string{"text/html,application/xhtml+xml", "*/*", ""} {
			authReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/databases/42/diagnostics", nil)
			if accept != "" {
				authReq.Header.Set("Accept", accept)
			}
			authReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
			authRec := httptest.NewRecorder()
			h.ServeHTTP(authRec, authReq)
			if authRec.Code != http.StatusOK || !strings.Contains(authRec.Header().Get("Content-Type"), "text/html") || !strings.Contains(authRec.Body.String(), "controlhub-spa") {
				t.Fatalf("cookie GET /databases/42/diagnostics (Accept=%q) = %d ct=%q body=%q", accept, authRec.Code, authRec.Header().Get("Content-Type"), authRec.Body.String())
			}
		}

		// 3. Bearer auth on /databases/42/diagnostics -> reaches API router directly
		bearerReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/databases/42/diagnostics", nil)
		bearerReq.Header.Set("Authorization", "Bearer backend-jwt-token")
		bearerRec := httptest.NewRecorder()
		h.ServeHTTP(bearerRec, bearerReq)
		if bearerRec.Code != http.StatusOK || bearerRec.Header().Get("X-Handler") != "api" {
			t.Fatalf("Bearer GET /databases/42/diagnostics = %d handler=%q, want 200 api", bearerRec.Code, bearerRec.Header().Get("X-Handler"))
		}

		// 4. BFF proxy forwards JSON API leaves cleanly
		for _, proxyPath := range []string{"/api/proxy/databases/42/diagnostics/overview", "/api/proxy/databases/42/diagnostics/history"} {
			pReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+proxyPath, nil)
			pReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
			pRec := httptest.NewRecorder()
			h.ServeHTTP(pRec, pReq)
			if pRec.Code != http.StatusOK || pRec.Header().Get("X-Handler") != "api" {
				t.Fatalf("proxy GET %s = %d handler=%q, want 200 api", proxyPath, pRec.Code, pRec.Header().Get("X-Handler"))
			}
		}

		// 5. Invalid paths and JSON API leaves are NOT intercepted as pure Console routes on JSON/wildcard/empty Accept
		for _, apiLeaf := range []string{"/databases/0/diagnostics", "/databases/abc/diagnostics", "/databases/1/diagnostics/overview", "/databases/1/diagnostics/history"} {
			for _, accept := range []string{"application/json", "*/*", ""} {
				req := httptest.NewRequest(http.MethodGet, testLocalOrigin+apiLeaf, nil)
				if accept != "" {
					req.Header.Set("Accept", accept)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || rec.Header().Get("X-Handler") != "api" {
					t.Fatalf("GET %s (Accept=%q) must hit API router, got status=%d handler=%q", apiLeaf, accept, rec.Code, rec.Header().Get("X-Handler"))
				}
			}
		}
	})

	t.Run("v1.9.0 /settings/db-execution and /changes/42 Console routes gate unauthenticated to 307 /login and authenticated to 200 HTML", func(t *testing.T) {
		// 1. /settings/db-execution is a pure Console route: unauthenticated GET/HEAD
		// across HTML, JSON, wildcard, or empty Accept -> 307 /login?from=...
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, accept := range []string{"text/html,application/xhtml+xml", "application/json", "*/*", ""} {
				req := httptest.NewRequest(method, testLocalOrigin+"/settings/db-execution?tab=runners", nil)
				if accept != "" {
					req.Header.Set("Accept", accept)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusTemporaryRedirect {
					t.Fatalf("%s /settings/db-execution (Accept=%q) = %d, want 307", method, accept, rec.Code)
				}
				assertSecurityHeaders(t, rec.Header())
				loc, err := url.Parse(rec.Header().Get("Location"))
				if err != nil || loc.Path != "/login" || loc.Query().Get("from") != "/settings/db-execution?tab=runners" {
					t.Fatalf("%s /settings/db-execution Location = %q, want /login?from=...", method, rec.Header().Get("Location"))
				}
			}
		}

		// 2. Authenticated /settings/db-execution -> 200 text/html SPA index.html.
		authSettingsReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/settings/db-execution", nil)
		authSettingsReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		authSettingsReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		authSettingsRec := httptest.NewRecorder()
		h.ServeHTTP(authSettingsRec, authSettingsReq)
		if authSettingsRec.Code != http.StatusOK || !strings.Contains(authSettingsRec.Header().Get("Content-Type"), "text/html") || !strings.Contains(authSettingsRec.Body.String(), "controlhub-spa") {
			t.Fatalf("auth GET /settings/db-execution = %d ct=%q body=%q, want 200 text/html SPA",
				authSettingsRec.Code, authSettingsRec.Header().Get("Content-Type"), authSettingsRec.Body.String())
		}
		assertSecurityHeaders(t, authSettingsRec.Header())

		// 3. /changes/42 browser navigation: unauthenticated -> 307 /login?from=%2Fchanges%2F42, authenticated -> 200 text/html SPA.
		unauthChangeReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/changes/42?tab=execution", nil)
		unauthChangeReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		unauthChangeRec := httptest.NewRecorder()
		h.ServeHTTP(unauthChangeRec, unauthChangeReq)
		if unauthChangeRec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("unauth GET /changes/42 HTML = %d, want 307", unauthChangeRec.Code)
		}
		loc, err := url.Parse(unauthChangeRec.Header().Get("Location"))
		if err != nil || loc.Path != "/login" || loc.Query().Get("from") != "/changes/42?tab=execution" {
			t.Fatalf("unauth GET /changes/42 Location = %q", unauthChangeRec.Header().Get("Location"))
		}

		authChangeReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/changes/42", nil)
		authChangeReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		authChangeReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		authChangeRec := httptest.NewRecorder()
		h.ServeHTTP(authChangeRec, authChangeReq)
		if authChangeRec.Code != http.StatusOK || !strings.Contains(authChangeRec.Header().Get("Content-Type"), "text/html") || !strings.Contains(authChangeRec.Body.String(), "controlhub-spa") {
			t.Fatalf("auth GET /changes/42 HTML = %d ct=%q body=%q, want 200 text/html SPA",
				authChangeRec.Code, authChangeRec.Header().Get("Content-Type"), authChangeRec.Body.String())
		}

		// 4. BFF proxy forwards v1.9.0 execution endpoints cleanly to upstream API.
		for _, proxyPath := range []string{
			"/api/proxy/admin/db-execution-credentials",
			"/api/proxy/admin/db-ddl-runners",
			"/api/proxy/changes/42/execution-plans",
			"/api/proxy/changes/42/execution",
		} {
			pReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+proxyPath, nil)
			pReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
			pRec := httptest.NewRecorder()
			h.ServeHTTP(pRec, pReq)
			if pRec.Code != http.StatusOK || pRec.Header().Get("X-Handler") != "api" {
				t.Fatalf("proxy GET %s = %d handler=%q, want 200 api", proxyPath, pRec.Code, pRec.Header().Get("X-Handler"))
			}
		}
	})

	t.Run("invalid cookie on protected Console route redirects with reason=session-expired and clears cookie", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/overview", nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "bad-cookie"})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("status = %d, want 307", rec.Code)
		}
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if loc.Path != "/login" || loc.Query().Get("from") != "/overview" || loc.Query().Get("reason") != "session-expired" {
			t.Fatalf("unexpected Location: %q", rec.Header().Get("Location"))
		}
		if !strings.Contains(rec.Header().Get("Set-Cookie"), "Max-Age=0") {
			t.Fatalf("expected cookie clear, got %q", rec.Header().Get("Set-Cookie"))
		}
	})

	t.Run("/login with valid session redirects 307 to /overview without clearing cookie; invalid cookie clears it", func(t *testing.T) {
		reqValid := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/login", nil)
		reqValid.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		recValid := httptest.NewRecorder()
		h.ServeHTTP(recValid, reqValid)
		if recValid.Code != http.StatusTemporaryRedirect || recValid.Header().Get("Location") != "/overview" ||
			findCookie(recValid.Result().Cookies(), SessionCookieName) != nil {
			t.Fatalf("/login valid session failed: code=%d loc=%q", recValid.Code, recValid.Header().Get("Location"))
		}

		reqBad := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/login", nil)
		reqBad.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "forged"})
		recBad := httptest.NewRecorder()
		h.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusOK || !strings.Contains(recBad.Body.String(), "controlhub-spa") ||
			!strings.Contains(recBad.Header().Get("Set-Cookie"), "Max-Age=0") {
			t.Fatalf("/login bad cookie failed: code=%d set-cookie=%q", recBad.Code, recBad.Header().Get("Set-Cookie"))
		}
	})

	t.Run("authenticated root / redirects 307 to /overview and protected route serves index.html", func(t *testing.T) {
		reqRoot := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/", nil)
		reqRoot.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		recRoot := httptest.NewRecorder()
		h.ServeHTTP(recRoot, reqRoot)
		if recRoot.Code != http.StatusTemporaryRedirect || recRoot.Header().Get("Location") != "/overview" {
			t.Fatalf("authenticated / got %d loc=%q", recRoot.Code, recRoot.Header().Get("Location"))
		}

		reqOverview := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/overview", nil)
		reqOverview.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		recOverview := httptest.NewRecorder()
		h.ServeHTTP(recOverview, reqOverview)
		if recOverview.Code != http.StatusOK || !strings.Contains(recOverview.Body.String(), "controlhub-spa") ||
			recOverview.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("authenticated /overview failed: code=%d cc=%q", recOverview.Code, recOverview.Header().Get("Cache-Control"))
		}
		assertSecurityHeaders(t, recOverview.Header())
	})

	t.Run("disambiguates overlapping /resources and /investigations between browser HTML and REST API", func(t *testing.T) {
		for _, p := range []string{"/resources", "/resources/42", "/investigations", "/investigations/9"} {
			// API client with Accept: application/json -> API router.
			reqAPI := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			reqAPI.Header.Set("Accept", "application/json")
			recAPI := httptest.NewRecorder()
			h.ServeHTTP(recAPI, reqAPI)
			if recAPI.Header().Get("X-Handler") != "api" {
				t.Errorf("JSON request to %s did not hit API router", p)
			}

			// API client with Accept: */* (curl/fetch) -> API router.
			reqWildcard := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			reqWildcard.Header.Set("Accept", "*/*")
			recWildcard := httptest.NewRecorder()
			h.ServeHTTP(recWildcard, reqWildcard)
			if recWildcard.Header().Get("X-Handler") != "api" {
				t.Errorf("*/* request to %s did not hit API router", p)
			}

			// Bearer client even with Accept: text/html -> API router.
			reqBearer := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			reqBearer.Header.Set("Accept", "text/html")
			reqBearer.Header.Set("Authorization", "Bearer cli-token")
			recBearer := httptest.NewRecorder()
			h.ServeHTTP(recBearer, reqBearer)
			if recBearer.Header().Get("X-Handler") != "api" {
				t.Errorf("Bearer request to %s did not hit API router", p)
			}

			// Browser navigation (Accept: text/html, no Authorization) -> SPA page gate.
			reqBrowser := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			reqBrowser.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
			recBrowser := httptest.NewRecorder()
			h.ServeHTTP(recBrowser, reqBrowser)
			if recBrowser.Code != http.StatusTemporaryRedirect {
				t.Errorf("unauthenticated browser nav to %s got %d, want 307", p, recBrowser.Code)
			}

			reqBrowserAuthed := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			reqBrowserAuthed.Header.Set("Accept", "text/html,application/xhtml+xml")
			reqBrowserAuthed.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
			recBrowserAuthed := httptest.NewRecorder()
			h.ServeHTTP(recBrowserAuthed, reqBrowserAuthed)
			if recBrowserAuthed.Code != http.StatusOK || !strings.Contains(recBrowserAuthed.Body.String(), "controlhub-spa") {
				t.Errorf("authenticated browser nav to %s got %d", p, recBrowserAuthed.Code)
			}
		}
	})

	t.Run("direct API infrastructure routes always bypass SPA even with Accept: text/html", func(t *testing.T) {
		for _, p := range []string{"/health", "/openapi.yaml", "/docs", "/e2e/assembly", "/__health"} {
			req := httptest.NewRequest(http.MethodGet, testLocalOrigin+p, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Header().Get("X-Handler") != "api" {
				t.Errorf("infra route %s did not hit API router", p)
			}
		}
	})

	t.Run("serves static /assets/* with immutable cache and gzip without requiring session", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/assets/app-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("static asset status = %d", rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Fatalf("unexpected Cache-Control: %q", rec.Header().Get("Cache-Control"))
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("expected gzip on static JS asset")
		}
		gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip decode failed: %v", err)
		}
		plain, _ := io.ReadAll(gr)
		if !strings.Contains(string(plain), "controlhub-spa") {
			t.Fatalf("unexpected static content")
		}
	})
}

func TestProxyBodylessPostHasNonNilBodyAndFeatureFlags(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)
	sealed, err := Seal(SessionPayload{Token: testBearerToken, Role: "admin", Email: "admin@example.com"}, cfg, now)
	if err != nil {
		t.Fatal(err)
	}

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			t.Error("expected non-nil upstream r.Body for bodyless POST")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(b) != 0 {
			t.Errorf("unexpected body read: len=%d err=%v", len(b), err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"connected"}`))
	})

	hDisabled := NewHandler(upstream, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))
	reqPost := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/proxy/query-targets/1/credential/test", nil)
	reqPost.Header.Set("Origin", testLocalOrigin)
	reqPost.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
	recPost := httptest.NewRecorder()
	hDisabled.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusOK || !strings.Contains(recPost.Body.String(), `"connected"`) {
		t.Fatalf("bodyless POST proxy failed: code=%d body=%s", recPost.Code, recPost.Body.String())
	}

	reqID := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
	reqID.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
	recID := httptest.NewRecorder()
	hDisabled.ServeHTTP(recID, reqID)
	bodyDisabled := decodeJSONMap(t, recID.Body.Bytes())
	featsDisabled, _ := bodyDisabled["features"].(map[string]any)
	if featsDisabled["deploymentInvestigation"] != false {
		t.Fatalf("expected deploymentInvestigation=false by default, got %v", bodyDisabled)
	}

	hEnabled := NewHandler(upstream, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }), WithDeploymentInvestigationEnabled(true))
	recID2 := httptest.NewRecorder()
	hEnabled.ServeHTTP(recID2, reqID)
	bodyEnabled := decodeJSONMap(t, recID2.Body.Bytes())
	featsEnabled, _ := bodyEnabled["features"].(map[string]any)
	if featsEnabled["deploymentInvestigation"] != true {
		t.Fatalf("expected deploymentInvestigation=true when enabled, got %v", bodyEnabled)
	}
}

func TestDirectAPIRoutesBypassConsoleSPAForReadyzAndMetrics(t *testing.T) {
	cfg := testConfig(t, nil)
	var seen []string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("api:" + r.URL.Path))
	})
	h := NewHandler(api, testConsoleFS(), &cfg)

	for _, path := range []string{"/readyz", "/metrics"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testLocalOrigin+path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "api:"+path {
			t.Fatalf("GET %s = %d %q, want direct API dispatch", path, rec.Code, rec.Body.String())
		}
	}
	if len(seen) != 2 || seen[0] != "/readyz" || seen[1] != "/metrics" {
		t.Fatalf("unexpected direct API paths: %v", seen)
	}
}

func TestV110PureConsoleRoutesServeSPA(t *testing.T) {
	cfg := testConfig(t, nil)
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	sealed, err := Seal(SessionPayload{Token: testBearerToken, Role: "admin", Email: "admin@example.com"}, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("pure Console SPA route %s unexpectedly reached upstream API", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

	for _, path := range []string{"/databases/schema-diff", "/databases/dictionary", "/query/exports", "/changes/rollouts", "/changes/rollouts/42", "/settings/gitops-sql"} {
		// Unauthenticated redirects to /login (Console gate, not API 401/404).
		recAnon := httptest.NewRecorder()
		h.ServeHTTP(recAnon, httptest.NewRequest(http.MethodGet, testLocalOrigin+path, nil))
		if recAnon.Code != http.StatusTemporaryRedirect || !strings.HasPrefix(recAnon.Header().Get("Location"), "/login") {
			t.Fatalf("anon GET %s = %d loc=%q, want 307 /login", path, recAnon.Code, recAnon.Header().Get("Location"))
		}
		// Authenticated serves SPA index.html.
		reqAuth := httptest.NewRequest(http.MethodGet, testLocalOrigin+path, nil)
		reqAuth.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sealed})
		recAuth := httptest.NewRecorder()
		h.ServeHTTP(recAuth, reqAuth)
		if recAuth.Code != http.StatusOK || !strings.Contains(recAuth.Body.String(), "controlhub-spa") {
			t.Fatalf("auth GET %s = %d body=%q, want 200 SPA index.html", path, recAuth.Code, recAuth.Body.String())
		}
	}
}
