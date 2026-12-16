package consolebff

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/oidc"
)

func TestOperatorSessionIncludesUserIDAcrossLoginReadAndOIDC(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	cfg := testConfig(t, nil)

	t.Run("local login and GET /api/operator-session return userId", func(t *testing.T) {
		apiStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/auth/login" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":       testBearerToken,
					"role":        "editor",
					"userId":      42,
					"email":       "alice@example.com",
					"displayName": "Alice SRE",
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		h := NewHandler(apiStub, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }))

		loginReq := httptest.NewRequest(http.MethodPost, testLocalOrigin+"/api/operator-session",
			strings.NewReader(`{"email":"alice@example.com","password":"secret"}`))
		loginReq.Header.Set("Origin", testLocalOrigin)
		loginReq.Header.Set("Content-Type", "application/json")
		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, loginReq)
		if loginRec.Code != http.StatusOK {
			t.Fatalf("POST /api/operator-session = %d %s", loginRec.Code, loginRec.Body.String())
		}
		var loginBody struct {
			UserID      uint64 `json:"userId"`
			Email       string `json:"email"`
			DisplayName string `json:"displayName"`
			Role        string `json:"role"`
		}
		if err := json.Unmarshal(loginRec.Body.Bytes(), &loginBody); err != nil {
			t.Fatalf("decode login body: %v", err)
		}
		if loginBody.UserID != 42 || loginBody.Email != "alice@example.com" || loginBody.Role != "editor" {
			t.Fatalf("unexpected login identity: %+v", loginBody)
		}

		var sessionCookie *http.Cookie
		for _, c := range loginRec.Result().Cookies() {
			if c.Name == SessionCookieName {
				sessionCookie = c
			}
		}
		if sessionCookie == nil {
			t.Fatal("missing sealed operator-session cookie")
		}

		readReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
		readReq.AddCookie(sessionCookie)
		readRec := httptest.NewRecorder()
		h.ServeHTTP(readRec, readReq)
		if readRec.Code != http.StatusOK {
			t.Fatalf("GET /api/operator-session = %d %s", readRec.Code, readRec.Body.String())
		}
		var readBody struct {
			UserID      uint64 `json:"userId"`
			Email       string `json:"email"`
			DisplayName string `json:"displayName"`
			Role        string `json:"role"`
		}
		if err := json.Unmarshal(readRec.Body.Bytes(), &readBody); err != nil {
			t.Fatalf("decode read body: %v", err)
		}
		if readBody.UserID != 42 || readBody.Email != "alice@example.com" || readBody.DisplayName != "Alice SRE" || readBody.Role != "editor" {
			t.Fatalf("unexpected GET /api/operator-session identity: %+v", readBody)
		}
	})

	t.Run("OIDC callback seals userId into operator session", func(t *testing.T) {
		prov := &stubOIDCProvider{
			displayName: "Corp SSO",
			authURL:     "https://idp.example.com/authorize",
			identity: oidc.VerifiedIdentity{
				Subject:     "sub-bob",
				Email:       "bob@example.com",
				DisplayName: "Bob Oncall",
			},
		}
		issuer := &stubOIDCSessionIssuer{
			users: map[string]model.LoginResponse{
				"bob@example.com": {Token: testBearerToken, Role: "admin", UserID: 99},
			},
		}
		h := NewHandler(http.NotFoundHandler(), testConsoleFS(), &cfg,
			WithNow(func() time.Time { return now }),
			WithOIDC(prov, issuer, nil),
		)
		startRec := httptest.NewRecorder()
		h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/start", nil))
		loc, err := url.Parse(startRec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse redirect: %v", err)
		}
		state := loc.Query().Get("state")

		cbReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=ok&state="+url.QueryEscape(state), nil)
		for _, c := range startRec.Result().Cookies() {
			cbReq.AddCookie(c)
		}
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusSeeOther {
			t.Fatalf("OIDC callback = %d %s", cbRec.Code, cbRec.Body.String())
		}

		idReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
		for _, c := range cbRec.Result().Cookies() {
			if c.Name == SessionCookieName {
				idReq.AddCookie(c)
			}
		}
		idRec := httptest.NewRecorder()
		h.ServeHTTP(idRec, idReq)
		if idRec.Code != http.StatusOK {
			t.Fatalf("GET /api/operator-session after OIDC = %d %s", idRec.Code, idRec.Body.String())
		}
		var idBody struct {
			UserID uint64 `json:"userId"`
			Role   string `json:"role"`
		}
		if err := json.Unmarshal(idRec.Body.Bytes(), &idBody); err != nil {
			t.Fatalf("decode OIDC identity: %v", err)
		}
		if idBody.UserID != 99 || idBody.Role != "admin" {
			t.Fatalf("OIDC GET /api/operator-session = %+v, want userId=99 role=admin", idBody)
		}
	})

	t.Run("legacy cookie without userId remains backward compatible", func(t *testing.T) {
		sealed, err := Seal(SessionPayload{Token: testBearerToken, Role: "admin", Email: "legacy@example.com"}, cfg, now)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		got, reason := Unseal(sealed, cfg, now)
		if reason != UnsealOK || got.UserID != 0 {
			t.Fatalf("Unseal legacy = %+v reason=%q", got, reason)
		}
	})
}
