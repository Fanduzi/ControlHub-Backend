package consolebff

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV1130AvatarCookieSyncAndPublicBridgeInstallRoutes(t *testing.T) {
	baseNow := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	currentNow := baseNow
	cfg := testConfig(t, nil)

	apiStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/auth/login":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       testBearerToken,
				"role":        "editor",
				"userId":      42,
				"email":       "alice@example.com",
				"displayName": "Alice SRE",
				"avatarKey":   "shiba",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/me/profile":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"userId":      42,
				"email":       "alice@example.com",
				"displayName": "Alice Updated",
				"avatarKey":   "corgi",
				"role":        "editor",
				"mfaEnabled":  false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/ai-assistant/proxy/chat":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"ai_proxy_auth_failed","message":"upstream AI provider rejected the API key"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/agent-bridge/install.sh":
			w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
			_, _ = w.Write([]byte("#!/bin/sh\necho ok\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/agent-bridge/install.ps1":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Write-Host ok\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/agent-bridge/binary/darwin/arm64":
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.URL.Query().Get("component") == "mcp" {
				_, _ = w.Write([]byte("MCPBINARYDATA"))
			} else {
				_, _ = w.Write([]byte("BINARYDATA"))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	h := NewHandler(apiStub, testConsoleFS(), &cfg, WithNow(func() time.Time { return currentNow }))

	// 1. Login seals avatarKey into session cookie and returns it in identity response.
	loginReq := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session",
		strings.NewReader(`{"email":"alice@example.com","password":"secret"}`))
	loginReq.Header.Set("Origin", testLocalOrigin)
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d %s", loginRec.Code, loginRec.Body.String())
	}
	loginBody := decodeJSONMap(t, loginRec.Body.Bytes())
	if loginBody["avatarKey"] != "shiba" || loginBody["displayName"] != "Alice SRE" {
		t.Fatalf("unexpected login identity: %+v", loginBody)
	}
	origCookie := findCookie(loginRec.Result().Cookies(), SessionCookieName)
	if origCookie == nil {
		t.Fatal("missing session cookie on login")
	}
	origPayload, reason := Unseal(origCookie.Value, cfg, currentNow)
	if reason != UnsealOK || origPayload.AvatarKey != "shiba" {
		t.Fatalf("unseal orig cookie = %+v reason=%q", origPayload, reason)
	}

	// 2. Advance clock by 2 hours, then PATCH /api/proxy/me/profile.
	// Cookie must refresh DisplayName + AvatarKey WITHOUT extending IAT/EXP!
	currentNow = baseNow.Add(2 * time.Hour)
	patchReq := httptest.NewRequest(http.MethodPatch, testLocalOrigin+"/api/proxy/me/profile",
		strings.NewReader(`{"displayName":"Alice Updated","avatarKey":"corgi"}`))
	patchReq.Header.Set("Origin", testLocalOrigin)
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq.AddCookie(origCookie)
	patchRec := httptest.NewRecorder()
	h.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/proxy/me/profile = %d %s", patchRec.Code, patchRec.Body.String())
	}
	refreshedCookie := findCookie(patchRec.Result().Cookies(), SessionCookieName)
	if refreshedCookie == nil {
		t.Fatal("expected refreshed session cookie after PATCH /api/proxy/me/profile")
	}
	refreshedPayload, reason := Unseal(refreshedCookie.Value, cfg, currentNow)
	if reason != UnsealOK {
		t.Fatalf("unseal refreshed cookie failed: %q", reason)
	}
	if refreshedPayload.DisplayName != "Alice Updated" || refreshedPayload.AvatarKey != "corgi" {
		t.Fatalf("refreshed payload = %+v, want Alice Updated / corgi", refreshedPayload)
	}
	if refreshedPayload.IAT != origPayload.IAT || refreshedPayload.EXP != origPayload.EXP {
		t.Fatalf("profile update altered session window: orig=(%d,%d) new=(%d,%d)", origPayload.IAT, origPayload.EXP, refreshedPayload.IAT, refreshedPayload.EXP)
	}

	// 3. Subsequent GET /api/operator-session reflects updated displayName and avatarKey.
	idReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
	idReq.AddCookie(refreshedCookie)
	idRec := httptest.NewRecorder()
	h.ServeHTTP(idRec, idReq)
	if idRec.Code != http.StatusOK {
		t.Fatalf("GET /api/operator-session = %d %s", idRec.Code, idRec.Body.String())
	}
	idBody := decodeJSONMap(t, idRec.Body.Bytes())
	if idBody["displayName"] != "Alice Updated" || idBody["avatarKey"] != "corgi" {
		t.Fatalf("GET /api/operator-session = %+v", idBody)
	}

	// 4. Upstream AI proxy auth failure (502) preserves the operator session cookie.
	aiReq := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/proxy/ai-assistant/proxy/chat", strings.NewReader(`{}`))
	aiReq.Header.Set("Origin", testLocalOrigin)
	aiReq.Header.Set("Content-Type", "application/json")
	aiReq.AddCookie(refreshedCookie)
	aiRec := httptest.NewRecorder()
	h.ServeHTTP(aiRec, aiReq)
	if aiRec.Code != http.StatusBadGateway {
		t.Fatalf("AI proxy auth fail = %d %s, want 502", aiRec.Code, aiRec.Body.String())
	}
	if cleared := findCookie(aiRec.Result().Cookies(), SessionCookieName); cleared != nil && cleared.MaxAge <= 0 {
		t.Fatal("AI proxy auth failure must NOT clear operator session cookie")
	}

	// 5. Public GET /agent-bridge/install.sh, install.ps1, and binary/* bypass SPA gate even without cookie and with Accept: text/html.
	for _, tc := range []struct {
		path     string
		contains string
	}{
		{"/agent-bridge/install.sh", "#!/bin/sh"},
		{"/agent-bridge/install.ps1", "Write-Host"},
		{"/agent-bridge/binary/darwin/arm64", "BINARYDATA"},
		{"/agent-bridge/binary/darwin/arm64?component=mcp", "MCPBINARYDATA"},
	} {
		req := httptest.NewRequest(http.MethodGet, testLocalOrigin+tc.path, nil)
		req.Header.Set("Accept", "text/html, */*")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.contains) {
			t.Fatalf("direct public route %s = %d %q, want 200 containing %q", tc.path, rec.Code, rec.Body.String(), tc.contains)
		}
	}
}
