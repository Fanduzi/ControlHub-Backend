package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

type mockOIDCProvider struct {
	server *httptest.Server

	mu             sync.Mutex
	rsaKey         *rsa.PrivateKey
	rsaKID         string
	ecKey          *ecdsa.PrivateKey
	ecKID          string
	signAlg        string
	lastVerifier   string
	email          string
	emailVerified  bool
	nonceOverride  string
	audOverride    any
	expOffset      time.Duration
	groupsInToken  any
	userinfoGroups any
	userinfoSub    string
	userinfoStatus int
	userinfoCalls  int
}

func newMockOIDCProvider(t *testing.T) *mockOIDCProvider {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}
	m := &mockOIDCProvider{
		rsaKey:        rsaKey,
		rsaKID:        "rsa-k1",
		ecKey:         ecKey,
		ecKID:         "ec-k1",
		signAlg:       "RS256",
		email:         "sso.admin@example.com",
		emailVerified: true,
		expOffset:     5 * time.Minute,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 m.server.URL,
			"authorization_endpoint": m.server.URL + "/authorize",
			"token_endpoint":         m.server.URL + "/token",
			"userinfo_endpoint":      m.server.URL + "/userinfo",
			"jwks_uri":               m.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.userinfoCalls++
		if m.userinfoStatus != 0 && m.userinfoStatus != http.StatusOK {
			http.Error(w, "userinfo failure", m.userinfoStatus)
			return
		}
		sub := m.userinfoSub
		if sub == "" {
			sub = "sub-12345"
		}
		payload := map[string]any{
			"sub": sub,
		}
		if m.userinfoGroups != nil {
			payload["groups"] = m.userinfoGroups
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		eBytes := big.NewInt(int64(m.rsaKey.PublicKey.E)).Bytes()
		xBytes := make([]byte, 32)
		yBytes := make([]byte, 32)
		m.ecKey.PublicKey.X.FillBytes(xBytes)
		m.ecKey.PublicKey.Y.FillBytes(yBytes)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"use": "sig",
					"kid": m.rsaKID,
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(m.rsaKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				},
				{
					"kty": "EC",
					"use": "sig",
					"kid": m.ecKID,
					"alg": "ES256",
					"crv": "P-256",
					"x":   base64.RawURLEncoding.EncodeToString(xBytes),
					"y":   base64.RawURLEncoding.EncodeToString(yBytes),
				},
			},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.lastVerifier = r.FormValue("code_verifier")
		nonce := r.FormValue("code") // test passes expected nonce inside code for convenience
		if m.nonceOverride != "" {
			nonce = m.nonceOverride
		}
		aud := m.audOverride
		if aud == nil {
			aud = r.FormValue("client_id")
		}
		now := time.Now().UTC()
		claims := map[string]any{
			"iss":            m.server.URL,
			"sub":            "sub-12345",
			"aud":            aud,
			"iat":            now.Unix(),
			"exp":            now.Add(m.expOffset).Unix(),
			"nonce":          nonce,
			"email":          m.email,
			"email_verified": m.emailVerified,
			"name":           "SSO Admin",
		}
		if m.groupsInToken != nil {
			claims["groups"] = m.groupsInToken
		}
		jwtStr := m.signToken(t, claims)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "unused-access-token",
			"token_type":   "Bearer",
			"id_token":     jwtStr,
		})
	})

	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOIDCProvider) signToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	kid := m.rsaKID
	if m.signAlg == "ES256" {
		kid = m.ecKID
	}
	hdrBytes, _ := json.Marshal(map[string]string{"alg": m.signAlg, "typ": "JWT", "kid": kid})
	pldBytes, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(pldBytes)
	digest := sha256.Sum256([]byte(input))

	var sig []byte
	var err error
	switch m.signAlg {
	case "RS256":
		sig, err = rsa.SignPKCS1v15(rand.Reader, m.rsaKey, crypto.SHA256, digest[:])
	case "ES256":
		r, s, e := ecdsa.Sign(rand.Reader, m.ecKey, digest[:])
		err = e
		if err == nil {
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
		}
	case "none":
		sig = nil
	default:
		t.Fatalf("unsupported test alg %q", m.signAlg)
	}
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestParseConfigFailClosedAndDefaults(t *testing.T) {
	// Unset -> disabled.
	cfg, err := ParseConfig(func(string) string { return "" }, "https://console.example.com")
	if err != nil || cfg != nil {
		t.Fatalf("unset config = (%v, %v), want (nil, nil)", cfg, err)
	}

	// Partial config without issuer -> fail closed.
	_, err = ParseConfig(func(k string) string {
		if k == "CONTROLHUB_OIDC_CLIENT_ID" {
			return "client-1"
		}
		return ""
	}, "https://console.example.com")
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("partial config err = %v, want ErrInvalidConfig", err)
	}

	// HTTP issuer in production -> fail closed.
	_, err = ParseConfig(func(k string) string {
		switch k {
		case "CONTROLHUB_OIDC_ISSUER":
			return "http://127.0.0.1:9999"
		case "CONTROLHUB_OIDC_CLIENT_ID":
			return "client-1"
		default:
			return ""
		}
	}, "https://console.example.com")
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("http issuer in prod err = %v, want ErrInvalidConfig", err)
	}

	// Valid production HTTPS config.
	cfg, err = ParseConfig(func(k string) string {
		switch k {
		case "CONTROLHUB_OIDC_ISSUER":
			return "https://idp.example.com/realms/main/"
		case "CONTROLHUB_OIDC_CLIENT_ID":
			return "controlhub-web"
		case "CONTROLHUB_OIDC_DISPLAY_NAME":
			return "Okta"
		default:
			return ""
		}
	}, "https://console.example.com")
	if err != nil || cfg == nil {
		t.Fatalf("valid prod config failed: cfg=%v err=%v", cfg, err)
	}
	if cfg.IssuerURL != "https://idp.example.com/realms/main" ||
		cfg.DisplayName != "Okta" ||
		cfg.RedirectURL != "https://console.example.com/api/operator-session/oidc/callback" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestClientPKCEExchangeAndJWKSValidation(t *testing.T) {
	idp := newMockOIDCProvider(t)
	cfg, err := ParseConfig(func(k string) string {
		switch k {
		case "CONTROLHUB_ENVIRONMENT":
			return "nonproduction"
		case "CONTROLHUB_OIDC_ISSUER":
			return idp.server.URL
		case "CONTROLHUB_OIDC_CLIENT_ID":
			return "controlhub-client"
		case "CONTROLHUB_OIDC_CLIENT_SECRET":
			return "client-secret-value"
		default:
			return ""
		}
	}, "http://localhost:8080")
	if err != nil || cfg == nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	client := NewClient(*cfg, WithHTTPClient(idp.server.Client()))

	verifier, challenge, err := GeneratePKCE()
	if err != nil || len(verifier) < 40 || challenge == "" {
		t.Fatalf("GeneratePKCE failed: err=%v", err)
	}
	authURL, err := client.AuthorizationURL(context.Background(), "state-1", "nonce-1", challenge)
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil || parsed.Query().Get("code_challenge_method") != "S256" || parsed.Query().Get("nonce") != "nonce-1" {
		t.Fatalf("unexpected auth URL: %s", authURL)
	}

	// 1. RS256 success.
	id, err := client.ExchangeAndVerify(context.Background(), "nonce-1", verifier, "nonce-1")
	if err != nil {
		t.Fatalf("RS256 ExchangeAndVerify: %v", err)
	}
	if id.Email != "sso.admin@example.com" || id.DisplayName != "SSO Admin" || idp.lastVerifier != verifier {
		t.Fatalf("unexpected identity: %+v", id)
	}

	// 2. ES256 + array audience success.
	idp.mu.Lock()
	idp.signAlg = "ES256"
	idp.audOverride = []string{"other-client", "controlhub-client"}
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-2", verifier, "nonce-2"); err != nil {
		t.Fatalf("ES256 ExchangeAndVerify: %v", err)
	}

	// 3. Key rotation triggers forced JWKS refresh and succeeds.
	rotatedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp.mu.Lock()
	idp.rsaKey = rotatedKey
	idp.rsaKID = "rsa-k2"
	idp.signAlg = "RS256"
	idp.audOverride = nil
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-3", verifier, "nonce-3"); err != nil {
		t.Fatalf("key rotation ExchangeAndVerify: %v", err)
	}

	// 4. Rejects unverified email, wrong nonce, alg=none, and expired tokens.
	idp.mu.Lock()
	idp.emailVerified = false
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-4", verifier, "nonce-4"); !errors.Is(err, ErrIDTokenInvalid) {
		t.Fatalf("unverified email err = %v, want ErrIDTokenInvalid", err)
	}

	idp.mu.Lock()
	idp.emailVerified = true
	idp.nonceOverride = "wrong-nonce"
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-5", verifier, "nonce-5"); !errors.Is(err, ErrIDTokenInvalid) {
		t.Fatalf("wrong nonce err = %v, want ErrIDTokenInvalid", err)
	}

	idp.mu.Lock()
	idp.nonceOverride = ""
	idp.signAlg = "none"
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-6", verifier, "nonce-6"); !errors.Is(err, ErrIDTokenInvalid) {
		t.Fatalf("alg=none err = %v, want ErrIDTokenInvalid", err)
	}

	idp.mu.Lock()
	idp.signAlg = "RS256"
	idp.expOffset = -2 * time.Minute
	idp.mu.Unlock()
	if _, err := client.ExchangeAndVerify(context.Background(), "nonce-7", verifier, "nonce-7"); !errors.Is(err, ErrIDTokenInvalid) {
		t.Fatalf("expired token err = %v, want ErrIDTokenInvalid", err)
	}
}

func TestOIDCGroupClaimExtractionAndRoleMapping(t *testing.T) {
	// ParseConfig rejects group mappings without CONTROLHUB_OIDC_GROUPS_CLAIM.
	_, err := ParseConfig(func(k string) string {
		switch k {
		case "CONTROLHUB_OIDC_ISSUER":
			return "https://idp.example.com"
		case "CONTROLHUB_OIDC_CLIENT_ID":
			return "ch-web"
		case "CONTROLHUB_OIDC_ADMIN_GROUPS":
			return "admins"
		default:
			return ""
		}
	}, "https://console.example.com")
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("groups without claim err = %v, want ErrInvalidConfig", err)
	}

	// Highest-privilege role wins (admin > editor > viewer); disabled or unmatched returns false.
	mapping := GroupRoleMapping{
		GroupsClaim:  "groups",
		AdminGroups:  []string{"platform-admins"},
		EditorGroups: []string{"app-devs"},
		ViewerGroups: []string{"observers"},
	}
	if !mapping.Enabled() {
		t.Fatal("expected mapping to be enabled")
	}
	if role, ok := mapping.ResolveRole([]string{"observers", "app-devs", "platform-admins"}); !ok || role != "admin" {
		t.Fatalf("admin precedence = (%q, %v), want (admin, true)", role, ok)
	}
	if role, ok := mapping.ResolveRole([]string{"observers", "app-devs"}); !ok || role != "editor" {
		t.Fatalf("editor precedence = (%q, %v), want (editor, true)", role, ok)
	}
	if role, ok := mapping.ResolveRole([]string{"observers"}); !ok || role != "viewer" {
		t.Fatalf("viewer match = (%q, %v), want (viewer, true)", role, ok)
	}
	if role, ok := mapping.ResolveRole([]string{"unrelated-group"}); ok || role != "" {
		t.Fatalf("unmatched group = (%q, %v), want ('', false)", role, ok)
	}
	disabled := GroupRoleMapping{AdminGroups: []string{"platform-admins"}}
	if disabled.Enabled() {
		t.Fatal("mapping without GroupsClaim must stay disabled")
	}
	if role, ok := disabled.ResolveRole([]string{"platform-admins"}); ok || role != "" {
		t.Fatalf("disabled mapping resolved (%q, %v), want ('', false)", role, ok)
	}

	// ID token groups claim extraction + userinfo fallback + sub binding check.
	idp := newMockOIDCProvider(t)
	cfg, err := ParseConfig(func(k string) string {
		switch k {
		case "CONTROLHUB_ENVIRONMENT":
			return "nonproduction"
		case "CONTROLHUB_OIDC_ISSUER":
			return idp.server.URL
		case "CONTROLHUB_OIDC_CLIENT_ID":
			return "controlhub-client"
		case "CONTROLHUB_OIDC_GROUPS_CLAIM":
			return "groups"
		case "CONTROLHUB_OIDC_ADMIN_GROUPS":
			return "platform-admins"
		case "CONTROLHUB_OIDC_VIEWER_GROUPS":
			return "observers"
		default:
			return ""
		}
	}, "http://localhost:8080")
	if err != nil || cfg == nil {
		t.Fatalf("ParseConfig with groups: %v", err)
	}
	client := NewClient(*cfg, WithHTTPClient(idp.server.Client()))
	verifier, _, _ := GeneratePKCE()

	// 1. Groups directly in ID token.
	idp.mu.Lock()
	idp.groupsInToken = []string{"observers", "platform-admins"}
	idp.userinfoGroups = nil
	idp.mu.Unlock()
	id, err := client.ExchangeAndVerify(context.Background(), "nonce-g1", verifier, "nonce-g1")
	if err != nil {
		t.Fatalf("ExchangeAndVerify ID token groups: %v", err)
	}
	if len(id.Groups) != 2 || id.Groups[0] != "observers" || id.Groups[1] != "platform-admins" {
		t.Fatalf("ID token groups = %v, want [observers platform-admins]", id.Groups)
	}

	// 2. Fallback to userinfo when groups claim absent from ID token.
	idp.mu.Lock()
	idp.groupsInToken = nil
	idp.userinfoGroups = []string{"observers"}
	idp.userinfoSub = "sub-12345"
	idp.mu.Unlock()
	id2, err := client.ExchangeAndVerify(context.Background(), "nonce-g2", verifier, "nonce-g2")
	if err != nil {
		t.Fatalf("ExchangeAndVerify userinfo fallback: %v", err)
	}
	if len(id2.Groups) != 1 || id2.Groups[0] != "observers" {
		t.Fatalf("userinfo fallback groups = %v, want [observers]", id2.Groups)
	}

	// 3. Mismatched userinfo subject must be ignored fail-safe.
	idp.mu.Lock()
	idp.userinfoSub = "different-subject"
	idp.mu.Unlock()
	id3, err := client.ExchangeAndVerify(context.Background(), "nonce-g3", verifier, "nonce-g3")
	if err != nil {
		t.Fatalf("ExchangeAndVerify userinfo mismatched sub: %v", err)
	}
	if len(id3.Groups) != 0 || id3.GroupsPresent {
		t.Fatalf("mismatched userinfo sub must ignore groups, got (%v, present=%v)", id3.Groups, id3.GroupsPresent)
	}

	// 4. Absent groups in ID token + userinfo HTTP 500 -> GroupsPresent=false (never strips OIDC teams).
	idp.mu.Lock()
	idp.groupsInToken = nil
	idp.userinfoSub = "sub-12345"
	idp.userinfoStatus = http.StatusInternalServerError
	idp.mu.Unlock()
	id4, err := client.ExchangeAndVerify(context.Background(), "nonce-g4", verifier, "nonce-g4")
	if err != nil {
		t.Fatalf("ExchangeAndVerify userinfo 500: %v", err)
	}
	if id4.GroupsPresent || len(id4.Groups) != 0 {
		t.Fatalf("userinfo 500 = (%v, present=%v), want (nil, false)", id4.Groups, id4.GroupsPresent)
	}

	// 5. Absent groups in ID token + userinfo omits groups key -> GroupsPresent=false.
	idp.mu.Lock()
	idp.userinfoStatus = http.StatusOK
	idp.userinfoGroups = nil
	idp.mu.Unlock()
	id5, err := client.ExchangeAndVerify(context.Background(), "nonce-g5", verifier, "nonce-g5")
	if err != nil {
		t.Fatalf("ExchangeAndVerify userinfo omitted groups: %v", err)
	}
	if id5.GroupsPresent || len(id5.Groups) != 0 {
		t.Fatalf("userinfo omitted groups = (%v, present=%v), want (nil, false)", id5.Groups, id5.GroupsPresent)
	}

	// 6. Absent groups in ID token + userinfo returns explicit empty [] -> GroupsPresent=true.
	idp.mu.Lock()
	idp.userinfoGroups = []string{}
	idp.mu.Unlock()
	id6, err := client.ExchangeAndVerify(context.Background(), "nonce-g6", verifier, "nonce-g6")
	if err != nil {
		t.Fatalf("ExchangeAndVerify userinfo explicit empty: %v", err)
	}
	if !id6.GroupsPresent || len(id6.Groups) != 0 {
		t.Fatalf("userinfo explicit empty = (%v, present=%v), want ([], true)", id6.Groups, id6.GroupsPresent)
	}

	// 7. Explicit empty [] in ID token -> GroupsPresent=true and userinfo is NOT called.
	idp.mu.Lock()
	idp.groupsInToken = []string{}
	beforeCalls := idp.userinfoCalls
	idp.mu.Unlock()
	id7, err := client.ExchangeAndVerify(context.Background(), "nonce-g7", verifier, "nonce-g7")
	if err != nil {
		t.Fatalf("ExchangeAndVerify ID token explicit empty: %v", err)
	}
	idp.mu.Lock()
	afterCalls := idp.userinfoCalls
	idp.mu.Unlock()
	if !id7.GroupsPresent || len(id7.Groups) != 0 || afterCalls != beforeCalls {
		t.Fatalf("ID token explicit empty = (%v, present=%v, userinfoDelta=%d), want ([], true, 0)", id7.Groups, id7.GroupsPresent, afterCalls-beforeCalls)
	}
}
