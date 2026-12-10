package consolebff

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/oidc"
	"github.com/fan/controlhub/internal/service"
)

type stubOIDCProvider struct {
	displayName string
	authURL     string
	authErr     error
	identity    oidc.VerifiedIdentity
	exchangeErr error
	gotCode     string
	gotVerifier string
	gotNonce    string
}

func (s *stubOIDCProvider) DisplayName() string { return s.displayName }

func (s *stubOIDCProvider) AuthorizationURL(_ context.Context, state, nonce, codeChallenge string) (string, error) {
	if s.authErr != nil {
		return "", s.authErr
	}
	u, _ := url.Parse(s.authURL)
	q := u.Query()
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (s *stubOIDCProvider) ExchangeAndVerify(_ context.Context, code, codeVerifier, expectedNonce string) (oidc.VerifiedIdentity, error) {
	s.gotCode = code
	s.gotVerifier = codeVerifier
	s.gotNonce = expectedNonce
	if s.exchangeErr != nil {
		return oidc.VerifiedIdentity{}, s.exchangeErr
	}
	return s.identity, nil
}

type stubOIDCSessionIssuer struct {
	users map[string]model.LoginResponse
}

func (s *stubOIDCSessionIssuer) LoginOIDCEmailContext(_ context.Context, email string) (*model.LoginResponse, string, error) {
	resp, ok := s.users[strings.ToLower(strings.TrimSpace(email))]
	if !ok {
		return nil, "", service.ErrInvalidCredentials
	}
	cp := resp
	return &cp, strings.ToLower(strings.TrimSpace(email)), nil
}

type stubOIDCAuditor struct {
	events []string
}

func (s *stubOIDCAuditor) EmitAuthAudit(eventType, result string, actorUserID *uint64, _ *uint64) error {
	suffix := "nil"
	if actorUserID != nil {
		suffix = "actor"
	}
	s.events = append(s.events, eventType+":"+result+":"+suffix)
	return nil
}

func TestOIDCAuthMethodsDisabledAndEnabled(t *testing.T) {
	cfg := testConfig(t, nil)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	// Disabled by default.
	hOff := NewHandler(api, testConsoleFS(), &cfg)
	rec := httptest.NewRecorder()
	hOff.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/auth-methods", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("disabled auth-methods = %d %s", rec.Code, rec.Body.String())
	}
	recStart := httptest.NewRecorder()
	hOff.ServeHTTP(recStart, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/start", nil))
	if recStart.Code != http.StatusNotFound {
		t.Fatalf("disabled oidc/start = %d, want 404", recStart.Code)
	}

	// Enabled advertises displayName only (no secrets/issuer).
	prov := &stubOIDCProvider{displayName: "Okta SSO", authURL: "https://idp.example.com/authorize"}
	issuer := &stubOIDCSessionIssuer{}
	hOn := NewHandler(api, testConsoleFS(), &cfg, WithOIDC(prov, issuer, nil))
	recOn := httptest.NewRecorder()
	hOn.ServeHTTP(recOn, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/auth-methods", nil))
	if recOn.Code != http.StatusOK || !strings.Contains(recOn.Body.String(), `"displayName":"Okta SSO"`) || strings.Contains(recOn.Body.String(), "idp.example.com") {
		t.Fatalf("enabled auth-methods = %d %s", recOn.Code, recOn.Body.String())
	}
}

func TestOIDCEndToEndBFFFlowAndSecurityGuards(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	prov := &stubOIDCProvider{
		displayName: "Corp SSO",
		authURL:     "https://idp.example.com/authorize",
		identity: oidc.VerifiedIdentity{
			Subject:     "sub-77",
			Email:       "admin@example.com",
			DisplayName: "Ada SSO",
		},
	}
	issuer := &stubOIDCSessionIssuer{
		users: map[string]model.LoginResponse{
			"admin@example.com": {Token: testBearerToken, Role: "admin", UserID: 1},
		},
	}
	auditor := &stubOIDCAuditor{}
	h := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }), WithOIDC(prov, issuer, auditor))

	// 1. Start redirects to IdP with state/nonce/PKCE and seals SameSite=Lax tx cookie.
	// Open redirect attempt (//evil.com) must sanitize back to /overview.
	startRec := httptest.NewRecorder()
	h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/start?from=//evil.com", nil))
	if startRec.Code != http.StatusFound {
		t.Fatalf("oidc/start status = %d, want 302", startRec.Code)
	}
	loc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	state := loc.Query().Get("state")
	nonce := loc.Query().Get("nonce")
	if state == "" || nonce == "" || loc.Query().Get("code_challenge") == "" {
		t.Fatalf("missing OIDC query params: %s", loc.String())
	}
	txCookie := findCookie(startRec.Result().Cookies(), oidcTxCookieName)
	if txCookie == nil || !txCookie.HttpOnly || txCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected tx cookie: %+v", txCookie)
	}

	// 2. Callback with wrong state is rejected and clears tx cookie.
	badStateReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=abc&state=wrong", nil)
	badStateReq.AddCookie(txCookie)
	badStateRec := httptest.NewRecorder()
	h.ServeHTTP(badStateRec, badStateReq)
	if badStateRec.Code != http.StatusSeeOther || badStateRec.Header().Get("Location") != "/login?reason=oidc-failed" {
		t.Fatalf("bad state callback = %d %q", badStateRec.Code, badStateRec.Header().Get("Location"))
	}

	// 3. Valid callback seals operator session cookie, clears tx cookie, audits success, and redirects to sanitized /overview.
	cbReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=valid-code&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(txCookie)
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/overview" {
		t.Fatalf("valid callback = %d %q", cbRec.Code, cbRec.Header().Get("Location"))
	}
	if prov.gotCode != "valid-code" || prov.gotNonce != nonce || prov.gotVerifier == "" {
		t.Fatalf("unexpected exchange args: code=%q nonce=%q verifierLen=%d", prov.gotCode, prov.gotNonce, len(prov.gotVerifier))
	}
	sessCookie := findCookie(cbRec.Result().Cookies(), SessionCookieName)
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("missing or invalid session cookie: %+v", sessCookie)
	}
	clearedTx := findCookie(cbRec.Result().Cookies(), oidcTxCookieName)
	if clearedTx == nil || clearedTx.MaxAge >= 0 {
		t.Fatalf("tx cookie was not cleared: %+v", clearedTx)
	}

	// Sealed session immediately works on GET /api/operator-session without leaking bearer token.
	idReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
	idReq.AddCookie(sessCookie)
	idRec := httptest.NewRecorder()
	h.ServeHTTP(idRec, idReq)
	if idRec.Code != http.StatusOK || strings.Contains(idRec.Body.String(), testBearerToken) || !strings.Contains(idRec.Body.String(), `"email":"admin@example.com"`) {
		t.Fatalf("GET /api/operator-session after OIDC = %d %s", idRec.Code, idRec.Body.String())
	}

	// 4. Unprovisioned / disabled user redirects to oidc-account-unavailable without issuing a session cookie.
	prov.identity.Email = "unknown@example.com"
	unprovReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=c2&state="+url.QueryEscape(state), nil)
	unprovReq.AddCookie(txCookie)
	unprovRec := httptest.NewRecorder()
	h.ServeHTTP(unprovRec, unprovReq)
	if unprovRec.Code != http.StatusSeeOther || unprovRec.Header().Get("Location") != "/login?reason=oidc-account-unavailable" {
		t.Fatalf("unprovisioned user callback = %d %q", unprovRec.Code, unprovRec.Header().Get("Location"))
	}
	if findCookie(unprovRec.Result().Cookies(), SessionCookieName) != nil {
		t.Fatal("unprovisioned user must not receive session cookie")
	}

	// 5. Upstream exchange error redirects to oidc-failed.
	prov.exchangeErr = errors.New("upstream timeout")
	errReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=c3&state="+url.QueryEscape(state), nil)
	errReq.AddCookie(txCookie)
	errRec := httptest.NewRecorder()
	h.ServeHTTP(errRec, errReq)
	if errRec.Code != http.StatusSeeOther || errRec.Header().Get("Location") != "/login?reason=oidc-failed" {
		t.Fatalf("exchange error callback = %d %q", errRec.Code, errRec.Header().Get("Location"))
	}

	// Audit events recorded for rejected & succeeded flows.
	if len(auditor.events) != 4 || auditor.events[1] != "auth.oidc.login:succeeded:actor" {
		t.Fatalf("unexpected OIDC audit events: %v", auditor.events)
	}
}

type stubOIDCRoleSyncer struct {
	users      map[string]model.LoginResponse
	syncCalls  int
	lastEmail  string
	lastRole   string
	protectErr bool
}

func (s *stubOIDCRoleSyncer) LoginOIDCEmailContext(_ context.Context, email string) (*model.LoginResponse, string, error) {
	key := strings.ToLower(strings.TrimSpace(email))
	resp, ok := s.users[key]
	if !ok {
		return nil, "", service.ErrInvalidCredentials
	}
	cp := resp
	return &cp, key, nil
}

func (s *stubOIDCRoleSyncer) SyncOIDCRoleByEmailContext(_ context.Context, email, desiredRole string) (bool, string, uint64, error) {
	s.syncCalls++
	s.lastEmail = email
	s.lastRole = desiredRole
	key := strings.ToLower(strings.TrimSpace(email))
	resp, ok := s.users[key]
	if !ok {
		return false, "", 0, service.ErrInvalidCredentials
	}
	if s.protectErr && resp.Role == "admin" && desiredRole != "admin" {
		return false, resp.Role, resp.UserID, service.ErrLastAdminProtected
	}
	if resp.Role == desiredRole {
		return false, resp.Role, resp.UserID, nil
	}
	resp.Role = desiredRole
	s.users[key] = resp
	return true, desiredRole, resp.UserID, nil
}

func TestOIDCGroupToRoleSyncBehavior(t *testing.T) {
	now := time.Unix(1_752_000_000, 0)
	cfg := testConfig(t, nil)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mapping := oidc.GroupRoleMapping{
		GroupsClaim:  "groups",
		AdminGroups:  []string{"ch-admins"},
		EditorGroups: []string{"ch-editors"},
		ViewerGroups: []string{"ch-viewers"},
	}

	runLogin := func(t *testing.T, h http.Handler) (*httptest.ResponseRecorder, string) {
		t.Helper()
		startRec := httptest.NewRecorder()
		h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/start", nil))
		loc, _ := url.Parse(startRec.Header().Get("Location"))
		txCookie := findCookie(startRec.Result().Cookies(), oidcTxCookieName)
		cbReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=ok&state="+url.QueryEscape(loc.Query().Get("state")), nil)
		cbReq.AddCookie(txCookie)
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		sessCookie := findCookie(cbRec.Result().Cookies(), SessionCookieName)
		if sessCookie == nil {
			return cbRec, ""
		}
		idReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session", nil)
		idReq.AddCookie(sessCookie)
		idRec := httptest.NewRecorder()
		h.ServeHTTP(idRec, idReq)
		return cbRec, idRec.Body.String()
	}

	// 1. Default OFF (disabled mapping) never invokes role sync.
	prov := &stubOIDCProvider{
		displayName: "Corp SSO",
		authURL:     "https://idp.example.com/authorize",
		identity:    oidc.VerifiedIdentity{Subject: "s1", Email: "alice@example.com", Groups: []string{"ch-admins"}},
	}
	syncer := &stubOIDCRoleSyncer{
		users: map[string]model.LoginResponse{
			"alice@example.com": {Token: testBearerToken, Role: "viewer", UserID: 10},
		},
	}
	hOff := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }), WithOIDC(prov, syncer, nil))
	_, body := runLogin(t, hOff)
	if syncer.syncCalls != 0 || !strings.Contains(body, `"role":"viewer"`) {
		t.Fatalf("disabled mapping must preserve role without sync: calls=%d body=%s", syncer.syncCalls, body)
	}

	// 2. Enabled: highest privilege wins (admin > editor > viewer).
	auditor := &stubOIDCAuditor{}
	hOn := NewHandler(api, testConsoleFS(), &cfg, WithNow(func() time.Time { return now }), WithOIDCAndRoleSync(prov, syncer, auditor, mapping, syncer))
	prov.identity.Groups = []string{"ch-viewers", "ch-admins"}
	_, body = runLogin(t, hOn)
	if syncer.syncCalls != 1 || !strings.Contains(body, `"role":"admin"`) {
		t.Fatalf("expected promotion to admin: calls=%d body=%s", syncer.syncCalls, body)
	}

	// 3. No matching group preserves existing role untouched.
	prov.identity.Groups = []string{"unrelated-group"}
	_, body = runLogin(t, hOn)
	if syncer.syncCalls != 1 || !strings.Contains(body, `"role":"admin"`) {
		t.Fatalf("unmatched group must preserve existing role without sync: calls=%d body=%s", syncer.syncCalls, body)
	}

	// 4. Last active admin demotion is refused safely: keeps admin role and records rejected role_synced audit.
	syncer.protectErr = true
	prov.identity.Groups = []string{"ch-viewers"}
	cbRec, body := runLogin(t, hOn)
	if cbRec.Code != http.StatusSeeOther || !strings.Contains(body, `"role":"admin"`) {
		t.Fatalf("last admin must remain admin on refused demotion: code=%d body=%s", cbRec.Code, body)
	}
	foundRefusal := false
	for _, ev := range auditor.events {
		if ev == "auth.oidc.role_synced:rejected:actor" {
			foundRefusal = true
		}
	}
	if !foundRefusal {
		t.Fatalf("expected auth.oidc.role_synced:rejected:actor audit event, got %v", auditor.events)
	}

	// 5. Unknown email is never auto-provisioned.
	prov.identity.Email = "stranger@example.com"
	prov.identity.Groups = []string{"ch-admins"}
	unkRec, unkBody := runLogin(t, hOn)
	if unkRec.Code != http.StatusSeeOther || unkRec.Header().Get("Location") != "/login?reason=oidc-account-unavailable" || unkBody != "" {
		t.Fatalf("unknown user must fail closed: code=%d loc=%q body=%q", unkRec.Code, unkRec.Header().Get("Location"), unkBody)
	}
}

type stubOIDCTeamSyncer struct {
	calls     int
	lastEmail string
	lastSlugs []string
}

func (s *stubOIDCTeamSyncer) SyncOIDCTeamsByEmailContext(_ context.Context, verifiedEmail string, teamSlugs []string) error {
	s.calls++
	s.lastEmail = verifiedEmail
	s.lastSlugs = append([]string(nil), teamSlugs...)
	return nil
}

func TestOIDCCallback_TeamSyncSkipsMissingGroupsClaimAndStripsOnExplicitEmpty(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	activeKey := make([]byte, 32)
	for i := range activeKey {
		activeKey[i] = 0x44
	}
	cfg := Config{
		ActiveKey:     activeKey,
		ConsoleOrigin: testLocalOrigin,
		SecureCookies: false,
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	prov := &stubOIDCProvider{
		displayName: "Corp SSO",
		authURL:     "https://idp.example.com/authorize",
		identity: oidc.VerifiedIdentity{
			Subject:       "s1",
			Email:         "alice@example.com",
			Groups:        nil,
			GroupsPresent: false, // missing claim (e.g., userinfo fallback failed)
		},
	}
	issuer := &stubOIDCRoleSyncer{
		users: map[string]model.LoginResponse{
			"alice@example.com": {Token: testBearerToken, Role: "editor", UserID: 10},
		},
	}
	teamSyncer := &stubOIDCTeamSyncer{}
	teamMapping := oidc.GroupTeamMapping{
		GroupsClaim:   "groups",
		TeamGroupsMap: map[string]string{"idp-alpha": "alpha-team"},
	}
	h := NewHandler(
		api,
		testConsoleFS(),
		&cfg,
		WithNow(func() time.Time { return now }),
		WithOIDCAndGroupSync(prov, issuer, nil, oidc.GroupRoleMapping{}, nil, teamMapping, teamSyncer),
	)

	runCB := func(t *testing.T) {
		t.Helper()
		startRec := httptest.NewRecorder()
		h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/start", nil))
		loc, _ := url.Parse(startRec.Header().Get("Location"))
		txCookie := findCookie(startRec.Result().Cookies(), oidcTxCookieName)
		cbReq := httptest.NewRequest(http.MethodGet, testLocalOrigin+"/api/operator-session/oidc/callback?code=ok&state="+url.QueryEscape(loc.Query().Get("state")), nil)
		cbReq.AddCookie(txCookie)
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusSeeOther {
			t.Fatalf("callback code = %d, want 303", cbRec.Code)
		}
	}

	// 1. Missing groups claim (GroupsPresent == false) MUST skip team sync so existing oidc memberships are preserved.
	runCB(t)
	if teamSyncer.calls != 0 {
		t.Fatalf("expected missing groups claim to skip team sync, got calls=%d", teamSyncer.calls)
	}

	// 2. Explicit empty groups claim (GroupsPresent == true, Groups == []) MUST invoke team sync with empty slugs to strip stale oidc memberships.
	prov.identity.GroupsPresent = true
	prov.identity.Groups = []string{}
	runCB(t)
	if teamSyncer.calls != 1 || len(teamSyncer.lastSlugs) != 0 {
		t.Fatalf("expected explicit empty groups claim to invoke sync with empty slugs, got calls=%d slugs=%v", teamSyncer.calls, teamSyncer.lastSlugs)
	}

	// 3. Explicit populated groups claim syncs mapped team slugs.
	prov.identity.Groups = []string{"idp-alpha"}
	runCB(t)
	if teamSyncer.calls != 2 || len(teamSyncer.lastSlugs) != 1 || teamSyncer.lastSlugs[0] != "alpha-team" {
		t.Fatalf("expected mapped team slug alpha-team, got calls=%d slugs=%v", teamSyncer.calls, teamSyncer.lastSlugs)
	}
}
