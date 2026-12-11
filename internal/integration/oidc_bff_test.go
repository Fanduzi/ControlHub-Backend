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
	server         *httptest.Server
	key            *rsa.PrivateKey
	kid            string
	email          string
	groups         []string
	userinfoStatus int
	userinfoGroups []string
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
			"userinfo_endpoint":      m.server.URL + "/userinfo",
			"jwks_uri":               m.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if m.userinfoStatus != 0 && m.userinfoStatus != http.StatusOK {
			http.Error(w, "userinfo error", m.userinfoStatus)
			return
		}
		payload := map[string]any{"sub": "idp-sub-1"}
		if m.userinfoGroups != nil {
			payload["groups"] = m.userinfoGroups
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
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
		claims := map[string]any{
			"iss":            m.server.URL,
			"sub":            "idp-sub-1",
			"aud":            "controlhub-it",
			"exp":            now.Add(5 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"nonce":          nonce,
			"email":          m.email,
			"email_verified": true,
		}
		if m.groups != nil {
			claims["groups"] = m.groups
		}
		claimsJSON, _ := json.Marshal(claims)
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

func TestOIDCBFF_GroupToRoleSyncAndLastAdminSafeguardAgainstRealMySQL(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	memberEmail := "oidc-sync-member@example.com"
	memberID := insertAuthzTestUser(t, db, memberEmail, "viewer")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from audit_events where actor_user_id = ? and event_type in ('auth.oidc.login', 'auth.oidc.role_synced')`, memberID)
		deleteAuthzTestUser(t, db, memberID)
	})

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	emitter := mysql.NewAuthAuditEmitter(db)
	apiRouter := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		AuthAuditEmitter: emitter,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: time.Now,
		},
	})

	idp := newIntegrationOIDCServer(t, memberEmail)
	oidcCfg := oidc.Config{
		IssuerURL:    idp.server.URL,
		ClientID:     "controlhub-it",
		ClientSecret: "controlhub-it-secret",
		DisplayName:  "Corporate SSO",
		Scopes:       []string{"openid", "email", "profile"},
		RedirectURL:  "http://console.test/api/operator-session/oidc/callback",
		GroupsClaim:  "groups",
		AdminGroups:  []string{"ch-admins"},
		EditorGroups: []string{"ch-editors"},
		ViewerGroups: []string{"ch-viewers"},
	}
	oidcClient := oidc.NewClient(oidcCfg, oidc.WithHTTPClient(idp.server.Client()))

	activeKey := make([]byte, 32)
	for i := range activeKey {
		activeKey[i] = byte(i + 7)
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
		consolebff.WithOIDCAndRoleSync(oidcClient, authSvc, emitter, oidcCfg.RoleMapping(), authSvc),
	)

	runOIDCAndReadRole := func() string {
		t.Helper()
		startRec := httptest.NewRecorder()
		handler.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/oidc/start", nil))
		if startRec.Code != http.StatusFound {
			t.Fatalf("start = %d, want 302", startRec.Code)
		}
		authzURL, _ := url.Parse(startRec.Header().Get("Location"))
		state := authzURL.Query().Get("state")
		nonce := authzURL.Query().Get("nonce")

		cbReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/oidc/callback?code="+url.QueryEscape(nonce)+"&state="+url.QueryEscape(state), nil)
		for _, c := range startRec.Result().Cookies() {
			cbReq.AddCookie(c)
		}
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusSeeOther {
			t.Fatalf("callback = %d loc=%q, want 303", cbRec.Code, cbRec.Header().Get("Location"))
		}
		var sessCookie *http.Cookie
		for _, c := range cbRec.Result().Cookies() {
			if c.Name == "controlhub.operator-session" && c.Value != "" {
				sessCookie = c
			}
		}
		if sessCookie == nil {
			t.Fatal("missing operator-session cookie")
		}
		sessReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session", nil)
		sessReq.AddCookie(sessCookie)
		sessRec := httptest.NewRecorder()
		handler.ServeHTTP(sessRec, sessReq)
		var payload struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(sessRec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		return payload.Role
	}

	// 1. Highest-privilege group wins: ["ch-viewers", "ch-editors"] promotes viewer -> editor and writes auth.oidc.role_synced.
	idp.groups = []string{"ch-viewers", "ch-editors"}
	if got := runOIDCAndReadRole(); got != "editor" {
		t.Fatalf("synced role = %q, want editor", got)
	}
	var syncedCount int
	if err := db.QueryRow(
		`select count(*) from audit_events where actor_user_id = ? and event_type = 'auth.oidc.role_synced' and result = 'succeeded'`,
		memberID,
	).Scan(&syncedCount); err != nil || syncedCount != 1 {
		t.Fatalf("expected 1 auth.oidc.role_synced succeeded audit row, got %d err=%v", syncedCount, err)
	}

	// 2. Unmatched group preserves existing editor role.
	idp.groups = []string{"unmapped-team"}
	if got := runOIDCAndReadRole(); got != "editor" {
		t.Fatalf("unmatched group role = %q, want preserved editor", got)
	}

	// 3. Promote to admin; if no other active admins exist, verify last-active-admin safeguard refuses demotion to viewer.
	idp.groups = []string{"ch-admins", "ch-viewers"}
	if got := runOIDCAndReadRole(); got != "admin" {
		t.Fatalf("admin precedence role = %q, want admin", got)
	}
	var otherActiveAdmins int
	if err := db.QueryRow(
		`select count(*) from users u join roles r on r.id = u.role_id where r.name = 'admin' and u.is_active = 1 and u.id <> ?`,
		memberID,
	).Scan(&otherActiveAdmins); err != nil {
		t.Fatalf("count other active admins: %v", err)
	}
	if otherActiveAdmins == 0 {
		idp.groups = []string{"ch-viewers"}
		if got := runOIDCAndReadRole(); got != "admin" {
			t.Fatalf("last active admin must not be demoted, got role %q", got)
		}
		var refusedCount int
		if err := db.QueryRow(
			`select count(*) from audit_events where actor_user_id = ? and event_type = 'auth.oidc.role_synced' and result = 'rejected'`,
			memberID,
		).Scan(&refusedCount); err != nil || refusedCount < 1 {
			t.Fatalf("expected auth.oidc.role_synced rejected audit row, got %d err=%v", refusedCount, err)
		}
	}
}

func TestOIDCBFF_TeamSyncMissingGroupsPreservesAndExplicitEmptyStripsAgainstRealMySQL(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	memberEmail := "oidc-team-guard@example.com"
	memberID := insertAuthzTestUser(t, db, memberEmail, "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from team_members where user_id = ?`, memberID)
		_, _ = db.Exec(`delete from teams where slug in ('v131-oidc-team-a', 'v131-manual-team-b')`)
		deleteAuthzTestUser(t, db, memberID)
	})

	resA, err := db.Exec(`insert into teams (slug, name, description) values ('v131-oidc-team-a', 'OIDC Team A', 'oidc-managed')`)
	if err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	teamAID, _ := resA.LastInsertId()
	resB, err := db.Exec(`insert into teams (slug, name, description) values ('v131-manual-team-b', 'Manual Team B', 'manual')`)
	if err != nil {
		t.Fatalf("insert team B: %v", err)
	}
	teamBID, _ := resB.LastInsertId()

	if _, err := db.Exec(`insert into team_members (team_id, user_id, role, source) values (?, ?, 'member', 'oidc'), (?, ?, 'member', 'manual')`, teamAID, memberID, teamBID, memberID); err != nil {
		t.Fatalf("seed team_members: %v", err)
	}

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	teamSvc := service.NewTeamService(mysql.NewTeamRepository(db))
	emitter := mysql.NewAuthAuditEmitter(db)
	apiRouter := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		AuthAuditEmitter: emitter,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: time.Now,
		},
	})

	idp := newIntegrationOIDCServer(t, memberEmail)
	oidcCfg := oidc.Config{
		IssuerURL:     idp.server.URL,
		ClientID:      "controlhub-it",
		ClientSecret:  "controlhub-it-secret",
		DisplayName:   "Corporate SSO",
		Scopes:        []string{"openid", "email", "profile"},
		RedirectURL:   "http://console.test/api/operator-session/oidc/callback",
		GroupsClaim:   "groups",
		TeamGroupsMap: map[string]string{"idp-team-a": "v131-oidc-team-a"},
	}
	oidcClient := oidc.NewClient(oidcCfg, oidc.WithHTTPClient(idp.server.Client()))

	activeKey := make([]byte, 32)
	for i := range activeKey {
		activeKey[i] = byte(i + 21)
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
		consolebff.WithOIDCAndGroupSync(oidcClient, authSvc, emitter, oidc.GroupRoleMapping{}, nil, oidcCfg.TeamMapping(), teamSvc),
	)

	runOIDCLogin := func(t *testing.T) {
		t.Helper()
		startRec := httptest.NewRecorder()
		handler.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/oidc/start", nil))
		if startRec.Code != http.StatusFound {
			t.Fatalf("start = %d, want 302", startRec.Code)
		}
		authzURL, _ := url.Parse(startRec.Header().Get("Location"))
		state := authzURL.Query().Get("state")
		nonce := authzURL.Query().Get("nonce")

		cbReq := httptest.NewRequest(http.MethodGet, "http://console.test/api/operator-session/oidc/callback?code="+url.QueryEscape(nonce)+"&state="+url.QueryEscape(state), nil)
		for _, c := range startRec.Result().Cookies() {
			cbReq.AddCookie(c)
		}
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/overview" {
			t.Fatalf("callback = %d loc=%q, want 303 /overview", cbRec.Code, cbRec.Header().Get("Location"))
		}
	}

	countMembership := func(teamID int64) int {
		var cnt int
		if err := db.QueryRow(`select count(*) from team_members where team_id = ? and user_id = ?`, teamID, memberID).Scan(&cnt); err != nil {
			t.Fatalf("count membership: %v", err)
		}
		return cnt
	}

	// 1. Absent groups claim in ID token + failing userinfo (HTTP 500): login succeeds and preserves existing source='oidc' membership!
	idp.groups = nil
	idp.userinfoStatus = http.StatusInternalServerError
	idp.userinfoGroups = nil
	runOIDCLogin(t)
	if countMembership(teamAID) != 1 || countMembership(teamBID) != 1 {
		t.Fatalf("absent groups claim must preserve both memberships: teamA(oidc)=%d teamB(manual)=%d", countMembership(teamAID), countMembership(teamBID))
	}

	// 2. Explicit empty groups claim ("groups": []): login succeeds, strips source='oidc' (team A) while preserving source='manual' (team B).
	idp.groups = []string{}
	idp.userinfoStatus = http.StatusOK
	runOIDCLogin(t)
	if countMembership(teamAID) != 0 {
		t.Fatalf("explicit empty groups claim must remove source='oidc' membership, got count=%d", countMembership(teamAID))
	}
	if countMembership(teamBID) != 1 {
		t.Fatalf("explicit empty groups claim must preserve source='manual' membership, got count=%d", countMembership(teamBID))
	}
}
