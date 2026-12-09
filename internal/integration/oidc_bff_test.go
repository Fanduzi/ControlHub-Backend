//go:build integration

package integration

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/consolebff"
	"github.com/fan/controlhub/internal/oidc"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

type integrationOIDCServer struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string
	email  string
}

func newIntegrationOIDCServer(t *testing.T, email string) *integrationOIDCServer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	m := &integrationOIDCServer{
		key:   key,
		kid:   "integration-rsa-1",
		email: email,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 m.server.URL,
			"authorization_endpoint": m.server.URL + "/authorize",
			"token_endpoint":         m.server.URL + "/token",
			"jwks_uri":               m.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"kid": m.kid,
					"use": "sig",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(m.key.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(m.key.PublicKey.E)).Bytes()),
				},
			},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		nonce := r.FormValue("code")
		now := time.Now()
		headerJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": m.kid, "typ": "JWT"})
		claimsJSON, _ := json.Marshal(map[string]any{
			"iss":            m.server.URL,
			"sub":            "idp-sub-1",
			"aud":            "controlhub-it",
			"exp":            now.Add(5 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"nonce":          nonce,
			"email":          m.email,
			"email_verified": true,
		})
		signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
		digest := sha256.Sum256([]byte(signingInput))
		sig, err := rsa.SignPKCS1v15(rand.Reader, m.key, crypto.SHA256, digest[:])
		if err != nil {
			http.Error(w, "sign failed", http.StatusInternalServerError)
			return
		}
		idToken := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "idp-access-unused",
			"token_type":   "Bearer",
			"id_token":     idToken,
		})
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func TestOIDCBFF_PreProvisionedActiveAndDisabledUsersAgainstRealMySQL(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	activeEmail := "oidc-it-active@example.com"
	disabledEmail := "oidc-it-disabled@example.com"
	activeID := insertAuthzTestUser(t, db, activeEmail, "admin")
	disabledID := insertAuthzTestUser(t, db, disabledEmail, "editor")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, activeID)
		deleteAuthzTestUser(t, db, disabledID)
	})

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	if err := authSvc.SetUserActive(disabledID, false); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	emitter := mysql.NewAuthAuditEmitter(db)
	apiRouter := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		AuthAuditEmitter: emitter,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: time.Now,
		},
		QueryCredentialService: &authzCredStub{},
	})

	idp := newIntegrationOIDCServer(t, activeEmail)
	oidcClient := oidc.NewClient(oidc.Config{
		IssuerURL:    idp.server.URL,
		ClientID:     "controlhub-it",
		ClientSecret: "controlhub-it-secret",
		DisplayName:  "Corporate SSO",
		Scopes:       []string{"openid", "email", "profile"},
		RedirectURL:  "http://console.test/api/operator-session/oidc/callback",
	}, oidc.WithHTTPClient(idp.server.Client()))

	activeKey := make([]byte, 32)
	for i := range activeKey {
		activeKey[i] = byte(i + 1)
	}
	bffCfg := &consolebff.Config{
		ActiveKey:     activeKey,
		ConsoleOrigin: "http://console.test",
		SecureCookies: false,
	}
	consoleFS := fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}}
	handler := consolebff.NewHandler(
		apiRouter,
		consoleFS,
		bffCfg,
		consolebff.WithOIDC(oidcClient, authSvc, emitter),
	)

	// 1. Auth methods endpoint advertises OIDC enabled.
	methodsRec := httptest.NewRecorder()
	handler.ServeHTTP(methodsRec, httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/auth-methods", nil))
	if methodsRec.Code != http.StatusOK {
		t.Fatalf("auth-methods status = %d, want 200", methodsRec.Code)
	}
	var methods struct {
		Local bool `json:"local"`
		OIDC  struct {
			Enabled     bool   `json:"enabled"`
			DisplayName string `json:"displayName"`
		} `json:"oidc"`
	}
	if err := json.Unmarshal(methodsRec.Body.Bytes(), &methods); err != nil {
		t.Fatalf("decode auth-methods: %v", err)
	}
	if !methods.Local || !methods.OIDC.Enabled || methods.OIDC.DisplayName != "Corporate SSO" {
		t.Fatalf("unexpected auth-methods: %+v", methods)
	}

	// Helper to run start -> callback with the mock IdP echoing nonce via code.
	runOIDCFlow := func(from string) *httptest.ResponseRecorder {
		startRec := httptest.NewRecorder()
		startURL := "http://console.test/api/operator-session/oidc/start"
		if from != "" {
			startURL += "?from=" + url.QueryEscape(from)
		}
		handler.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, startURL, nil))
		if startRec.Code != http.StatusFound {
			t.Fatalf("start status = %d, want 302; body=%s", startRec.Code, startRec.Body.String())
		}
		authzURL, err := url.Parse(startRec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse authorize Location: %v", err)
		}
		state := authzURL.Query().Get("state")
		nonce := authzURL.Query().Get("nonce")

		cbReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/oidc/callback?code="+url.QueryEscape(nonce)+"&state="+url.QueryEscape(state), nil)
		for _, c := range startRec.Result().Cookies() {
			cbReq.AddCookie(c)
		}
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		return cbRec
	}

	// 2. Active pre-provisioned user succeeds, receives sealed session cookie, and writes auth.oidc.login succeeded audit row.
	okRec := runOIDCFlow("/audits")
	if okRec.Code != http.StatusSeeOther || okRec.Header().Get("Location") != "/audits" {
		t.Fatalf("active OIDC callback = %d %q, want 303 /audits", okRec.Code, okRec.Header().Get("Location"))
	}
	var sessionCookie *http.Cookie
	for _, c := range okRec.Result().Cookies() {
		if c.Name == "controlhub.operator-session" && c.Value != "" {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("expected sealed operator-session cookie after active OIDC login")
	}

	sessReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session", nil)
	sessReq.AddCookie(sessionCookie)
	sessRec := httptest.NewRecorder()
	handler.ServeHTTP(sessRec, sessReq)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("operator-session status = %d, want 200; body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sessPayload struct {
		Email       string `json:"email"`
		DisplayName string `json:"displayName"`
		Role        string `json:"role"`
	}
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessPayload); err != nil {
		t.Fatalf("decode operator-session: %v", err)
	}
	if sessPayload.Email != activeEmail || sessPayload.Role != "admin" {
		t.Fatalf("unexpected session payload: %+v (body=%s)", sessPayload, sessRec.Body.String())
	}

	// Prove the sealed Bearer token works through /api/proxy/* against real MySQL authz.
	proxyReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/proxy/query-targets/1/credential", nil)
	proxyReq.AddCookie(sessionCookie)
	proxyRec := httptest.NewRecorder()
	handler.ServeHTTP(proxyRec, proxyReq)
	if proxyRec.Code == http.StatusUnauthorized || proxyRec.Code == http.StatusForbidden {
		t.Fatalf("proxied request with OIDC-minted session rejected: status=%d body=%s", proxyRec.Code, proxyRec.Body.String())
	}

	var actorID sql.NullInt64
	if err := db.QueryRow(
		`select actor_user_id from audit_events where event_type = 'auth.oidc.login' and result = 'succeeded' order by id desc limit 1`,
	).Scan(&actorID); err != nil {
		t.Fatalf("query auth.oidc.login succeeded audit row: %v", err)
	}
	if !actorID.Valid || uint64(actorID.Int64) != activeID {
		t.Fatalf("audit actor_user_id = %+v, want %d", actorID, activeID)
	}

	// 3. Disabled user fails closed without setting a session cookie and writes auth.oidc.login rejected.
	idp.email = disabledEmail
	disRec := runOIDCFlow("/audits")
	if disRec.Code != http.StatusSeeOther || disRec.Header().Get("Location") != "/login?reason=oidc-account-unavailable" {
		t.Fatalf("disabled OIDC callback = %d %q, want 303 /login?reason=oidc-account-unavailable", disRec.Code, disRec.Header().Get("Location"))
	}
	for _, c := range disRec.Result().Cookies() {
		if c.Name == "controlhub.operator-session" && c.Value != "" {
			t.Fatal("disabled user must not receive operator-session cookie")
		}
	}

	var rejectedCount int
	if err := db.QueryRow(
		`select count(*) from audit_events where event_type = 'auth.oidc.login' and result = 'rejected'`,
	).Scan(&rejectedCount); err != nil || rejectedCount < 1 {
		t.Fatalf("expected auth.oidc.login rejected audit row, got count=%d err=%v", rejectedCount, err)
	}

	// 4. Unknown email (not pre-provisioned) fails closed and never auto-creates a user.
	idp.email = "oidc-it-unknown@example.com"
	unkRec := runOIDCFlow("/overview")
	if unkRec.Code != http.StatusSeeOther || unkRec.Header().Get("Location") != "/login?reason=oidc-account-unavailable" {
		t.Fatalf("unknown email OIDC callback = %d %q, want 303 /login?reason=oidc-account-unavailable", unkRec.Code, unkRec.Header().Get("Location"))
	}
	var created int
	if err := db.QueryRow(`select count(*) from users where email = ?`, "oidc-it-unknown@example.com").Scan(&created); err != nil || created != 0 {
		t.Fatalf("unknown OIDC user must not be auto-provisioned, count=%d err=%v", created, err)
	}
}
