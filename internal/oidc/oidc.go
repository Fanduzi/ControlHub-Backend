// Package oidc implements a zero-external-dependency OpenID Connect
// Authorization Code + PKCE (S256) + JWKS (RS256/ES256) relying-party client
// for the Go-embedded ControlHub Console BFF.
package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultDisplayName = "SSO"
	maxDisplayNameLen  = 40
	defaultScopes      = "openid email profile"
	maxMetadataBytes   = 256 * 1024
	defaultCacheTTL    = 15 * time.Minute
	defaultClockSkew   = 30 * time.Second
	maxIATFutureSkew   = 5 * time.Minute
)

var (
	// ErrInvalidConfig indicates partial or unsafe OIDC environment configuration.
	ErrInvalidConfig = errors.New("invalid OIDC configuration")
	// ErrDiscoveryFailed indicates OIDC discovery metadata could not be fetched or validated.
	ErrDiscoveryFailed = errors.New("OIDC discovery failed")
	// ErrTokenExchangeFailed indicates the authorization code exchange failed.
	ErrTokenExchangeFailed = errors.New("OIDC token exchange failed")
	// ErrIDTokenInvalid indicates ID token signature or claim validation failed.
	ErrIDTokenInvalid = errors.New("OIDC ID token invalid")
)

// Config holds validated OIDC relying-party settings.
type Config struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string
	DisplayName  string
	Scopes       []string
	RedirectURL  string
	GroupsClaim  string
	AdminGroups  []string
	EditorGroups []string
	ViewerGroups []string
}

// GroupRoleMapping resolves the highest-privilege ControlHub role from
// verified OIDC group claims. When disabled (empty GroupsClaim or no group
// lists configured), ResolveRole always returns ("", false).
type GroupRoleMapping struct {
	GroupsClaim  string
	AdminGroups  []string
	EditorGroups []string
	ViewerGroups []string
}

// RoleMapping returns the optional group-to-role mapping configuration.
func (c Config) RoleMapping() GroupRoleMapping {
	return GroupRoleMapping{
		GroupsClaim:  c.GroupsClaim,
		AdminGroups:  append([]string(nil), c.AdminGroups...),
		EditorGroups: append([]string(nil), c.EditorGroups...),
		ViewerGroups: append([]string(nil), c.ViewerGroups...),
	}
}

// Enabled reports whether optional OIDC group-to-role synchronization is active.
func (m GroupRoleMapping) Enabled() bool {
	return strings.TrimSpace(m.GroupsClaim) != "" &&
		(len(m.AdminGroups) > 0 || len(m.EditorGroups) > 0 || len(m.ViewerGroups) > 0)
}

// ResolveRole resolves the highest-privilege ControlHub role matching groups
// (admin > editor > viewer). When mapping is disabled or no configured group
// matches, it returns ("", false) so pre-provisioned roles remain unchanged.
func (m GroupRoleMapping) ResolveRole(groups []string) (string, bool) {
	if !m.Enabled() || len(groups) == 0 {
		return "", false
	}
	groupSet := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		trimmed := strings.TrimSpace(g)
		if trimmed != "" {
			groupSet[trimmed] = struct{}{}
		}
	}
	if len(groupSet) == 0 {
		return "", false
	}
	for _, want := range m.AdminGroups {
		if _, ok := groupSet[want]; ok {
			return "admin", true
		}
	}
	for _, want := range m.EditorGroups {
		if _, ok := groupSet[want]; ok {
			return "editor", true
		}
	}
	for _, want := range m.ViewerGroups {
		if _, ok := groupSet[want]; ok {
			return "viewer", true
		}
	}
	return "", false
}

// VerifiedIdentity is the validated identity extracted from an OIDC ID Token.
// Raw tokens are never retained or returned.
type VerifiedIdentity struct {
	Subject     string
	Email       string
	DisplayName string
	Groups      []string
}

// ParseConfig loads optional OIDC configuration from getenv.
// When CONTROLHUB_OIDC_ISSUER is unset and no companion OIDC variables are set,
// it returns (nil, nil) so OIDC stays disabled. Partial or unsafe configuration
// fails closed with ErrInvalidConfig without echoing secrets.
func ParseConfig(getenv func(string) string, consoleOrigin string) (*Config, error) {
	issuerRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_ISSUER"))
	clientID := strings.TrimSpace(getenv("CONTROLHUB_OIDC_CLIENT_ID"))
	clientSecret := strings.TrimSpace(getenv("CONTROLHUB_OIDC_CLIENT_SECRET"))
	displayName := strings.TrimSpace(getenv("CONTROLHUB_OIDC_DISPLAY_NAME"))
	scopesRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_SCOPES"))
	groupsClaim := strings.TrimSpace(getenv("CONTROLHUB_OIDC_GROUPS_CLAIM"))
	adminGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_ADMIN_GROUPS"))
	editorGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_EDITOR_GROUPS"))
	viewerGroupsRaw := strings.TrimSpace(getenv("CONTROLHUB_OIDC_VIEWER_GROUPS"))

	if issuerRaw == "" {
		if clientID != "" || clientSecret != "" || displayName != "" || scopesRaw != "" ||
			groupsClaim != "" || adminGroupsRaw != "" || editorGroupsRaw != "" || viewerGroupsRaw != "" {
			return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER is required when other CONTROLHUB_OIDC_* variables are set", ErrInvalidConfig)
		}
		return nil, nil
	}

	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"
	issuerURL, err := validateIssuerURL(issuerRaw, isProduction)
	if err != nil {
		return nil, err
	}
	if clientID == "" || hasControlChar(clientID) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_CLIENT_ID is required", ErrInvalidConfig)
	}
	if hasControlChar(clientSecret) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_CLIENT_SECRET contains invalid characters", ErrInvalidConfig)
	}

	if displayName == "" {
		displayName = defaultDisplayName
	}
	if !utf8.ValidString(displayName) || utf8.RuneCountInString(displayName) > maxDisplayNameLen || hasControlChar(displayName) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_DISPLAY_NAME must be valid UTF-8 and at most %d characters", ErrInvalidConfig, maxDisplayNameLen)
	}

	if scopesRaw == "" {
		scopesRaw = defaultScopes
	}
	scopes, err := parseScopes(scopesRaw)
	if err != nil {
		return nil, err
	}

	origin := strings.TrimRight(strings.TrimSpace(consoleOrigin), "/")
	if origin == "" {
		return nil, fmt.Errorf("%w: console origin is required for OIDC callback URL", ErrInvalidConfig)
	}

	if groupsClaim != "" {
		if !utf8.ValidString(groupsClaim) || len(groupsClaim) > 128 || strings.ContainsAny(groupsClaim, " \t\r\n") || hasControlChar(groupsClaim) {
			return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_GROUPS_CLAIM must be a valid claim name", ErrInvalidConfig)
		}
	}
	adminGroups, err := parseGroupList("CONTROLHUB_OIDC_ADMIN_GROUPS", adminGroupsRaw)
	if err != nil {
		return nil, err
	}
	editorGroups, err := parseGroupList("CONTROLHUB_OIDC_EDITOR_GROUPS", editorGroupsRaw)
	if err != nil {
		return nil, err
	}
	viewerGroups, err := parseGroupList("CONTROLHUB_OIDC_VIEWER_GROUPS", viewerGroupsRaw)
	if err != nil {
		return nil, err
	}
	if groupsClaim == "" && (len(adminGroups) > 0 || len(editorGroups) > 0 || len(viewerGroups) > 0) {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_GROUPS_CLAIM is required when OIDC role group mappings are configured", ErrInvalidConfig)
	}

	return &Config{
		IssuerURL:    issuerURL,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		DisplayName:  displayName,
		Scopes:       scopes,
		RedirectURL:  origin + "/api/operator-session/oidc/callback",
		GroupsClaim:  groupsClaim,
		AdminGroups:  adminGroups,
		EditorGroups: editorGroups,
		ViewerGroups: viewerGroups,
	}, nil
}

func parseGroupList(envName, raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		g := strings.TrimSpace(part)
		if g == "" {
			continue
		}
		if !utf8.ValidString(g) || len(g) > 128 || hasControlChar(g) {
			return nil, fmt.Errorf("%w: %s contains an invalid group name", ErrInvalidConfig, envName)
		}
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		out = append(out, g)
	}
	return out, nil
}

func validateIssuerURL(raw string, isProduction bool) (string, error) {
	if hasControlChar(raw) || strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER must be a clean URL", ErrInvalidConfig)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER must be a valid HTTP(S) URL without credentials, query, or fragment", ErrInvalidConfig)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER scheme must be https", ErrInvalidConfig)
	}
	if scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if isProduction || (host != "localhost" && host != "127.0.0.1" && host != "::1") {
			return "", fmt.Errorf("%w: CONTROLHUB_OIDC_ISSUER requires https (loopback http allowed only in nonproduction)", ErrInvalidConfig)
		}
	}
	// Preserve issuer path exactly without trailing slash normalization surprises,
	// stripping only a trailing slash so discovery appends /.well-known cleanly.
	return strings.TrimRight(raw, "/"), nil
}

func parseScopes(raw string) ([]string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES cannot be empty", ErrInvalidConfig)
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, s := range fields {
		if hasControlChar(s) {
			return nil, fmt.Errorf("%w: invalid OIDC scope", ErrInvalidConfig)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if _, ok := seen["openid"]; !ok {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES must include openid", ErrInvalidConfig)
	}
	if _, ok := seen["email"]; !ok {
		return nil, fmt.Errorf("%w: CONTROLHUB_OIDC_SCOPES must include email", ErrInvalidConfig)
	}
	return out, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// GeneratePKCE produces a cryptographically random PKCE code_verifier (43 chars)
// and its S256 code_challenge.
func GeneratePKCE() (verifier string, challenge string, err error) {
	verifier, err = RandomURLSafe(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// RandomURLSafe returns nBytes of crypto/rand bytes encoded as unpadded base64url.
func RandomURLSafe(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

type discoveryDoc struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type jwksDoc struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// Client handles OIDC discovery, authorization URL construction, PKCE token
// exchange, and JWKS signature/claims verification.
type Client struct {
	cfg        Config
	httpClient *http.Client
	now        func() time.Time
	cacheTTL   time.Duration

	mu               sync.RWMutex
	discovery        *discoveryDoc
	discoveryFetched time.Time
	jwksKeys         map[string]crypto.PublicKey
	jwksFallback     []crypto.PublicKey
	jwksFetched      time.Time
}

// ClientOption customizes an OIDC Client (primarily for deterministic testing).
type ClientOption func(*Client)

// WithHTTPClient overrides the HTTP client used for discovery, JWKS, and token exchange.
func WithHTTPClient(c *http.Client) ClientOption {
	return func(cl *Client) {
		if c != nil {
			cl.httpClient = c
		}
	}
}

// WithClock overrides the clock used for cache TTL and ID token time checks.
func WithClock(fn func() time.Time) ClientOption {
	return func(cl *Client) {
		if fn != nil {
			cl.now = fn
		}
	}
}

// NewClient creates a new OIDC Client for cfg.
func NewClient(cfg Config, opts ...ClientOption) *Client {
	cl := &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now:      time.Now,
		cacheTTL: defaultCacheTTL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cl)
		}
	}
	return cl
}

// DisplayName returns the safe operator-facing SSO provider label.
func (c *Client) DisplayName() string {
	return c.cfg.DisplayName
}

// AuthorizationURL builds the IdP redirect URL with PKCE S256, state, and nonce.
func (c *Client) AuthorizationURL(ctx context.Context, state, nonce, codeChallenge string) (string, error) {
	doc, err := c.getDiscovery(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("%w: invalid authorization_endpoint", ErrDiscoveryFailed)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURL)
	q.Set("scope", strings.Join(c.cfg.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeAndVerify trades code + codeVerifier at the IdP token_endpoint and
// verifies the returned ID token signature and claims against JWKS and expectedNonce.
func (c *Client) ExchangeAndVerify(ctx context.Context, code, codeVerifier, expectedNonce string) (VerifiedIdentity, error) {
	if strings.TrimSpace(code) == "" || strings.TrimSpace(codeVerifier) == "" || strings.TrimSpace(expectedNonce) == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: missing exchange parameters", ErrTokenExchangeFailed)
	}
	doc, err := c.getDiscovery(ctx)
	if err != nil {
		return VerifiedIdentity{}, err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.cfg.RedirectURL)
	form.Set("client_id", c.cfg.ClientID)
	form.Set("code_verifier", codeVerifier)
	if c.cfg.ClientSecret != "" {
		form.Set("client_secret", c.cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%w: build request", ErrTokenExchangeFailed)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return VerifiedIdentity{}, fmt.Errorf("%w: upstream request failed", ErrTokenExchangeFailed)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil || len(body) > maxMetadataBytes {
		return VerifiedIdentity{}, fmt.Errorf("%w: invalid token response body", ErrTokenExchangeFailed)
	}
	if resp.StatusCode != http.StatusOK {
		return VerifiedIdentity{}, fmt.Errorf("%w: upstream status %d", ErrTokenExchangeFailed, resp.StatusCode)
	}

	var tokenResp struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil || strings.TrimSpace(tokenResp.IDToken) == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: missing id_token", ErrTokenExchangeFailed)
	}

	identity, groupsFound, err := c.verifyIDToken(ctx, doc, tokenResp.IDToken, expectedNonce)
	if err != nil {
		return VerifiedIdentity{}, err
	}
	if c.cfg.GroupsClaim != "" && !groupsFound && doc.UserinfoEndpoint != "" && strings.TrimSpace(tokenResp.AccessToken) != "" {
		if groups, ok := c.fetchUserinfoGroups(ctx, doc.UserinfoEndpoint, strings.TrimSpace(tokenResp.AccessToken), identity.Subject); ok {
			identity.Groups = groups
		}
	}
	return identity, nil
}

func (c *Client) getDiscovery(ctx context.Context) (*discoveryDoc, error) {
	c.mu.RLock()
	if c.discovery != nil && c.now().Sub(c.discoveryFetched) < c.cacheTTL {
		doc := *c.discovery
		c.mu.RUnlock()
		return &doc, nil
	}
	c.mu.RUnlock()

	wellKnown := c.cfg.IssuerURL + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build discovery request", ErrDiscoveryFailed)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: discovery request failed", ErrDiscoveryFailed)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: discovery status %d", ErrDiscoveryFailed, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil || len(raw) > maxMetadataBytes {
		return nil, fmt.Errorf("%w: discovery payload too large", ErrDiscoveryFailed)
	}
	var doc discoveryDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: malformed discovery JSON", ErrDiscoveryFailed)
	}
	if strings.TrimRight(doc.Issuer, "/") != c.cfg.IssuerURL {
		return nil, fmt.Errorf("%w: discovery issuer mismatch", ErrDiscoveryFailed)
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.JWKSURI == "" {
		return nil, fmt.Errorf("%w: discovery document missing required endpoints", ErrDiscoveryFailed)
	}

	c.mu.Lock()
	c.discovery = &doc
	c.discoveryFetched = c.now()
	c.mu.Unlock()
	return &doc, nil
}

func (c *Client) getSigningKeys(ctx context.Context, jwksURI, kid string, forceRefresh bool) ([]crypto.PublicKey, error) {
	if !forceRefresh {
		c.mu.RLock()
		fresh := c.now().Sub(c.jwksFetched) < c.cacheTTL && (len(c.jwksKeys) > 0 || len(c.jwksFallback) > 0)
		if fresh {
			if kid != "" {
				if key, ok := c.jwksKeys[kid]; ok {
					c.mu.RUnlock()
					return []crypto.PublicKey{key}, nil
				}
			} else if len(c.jwksFallback) > 0 {
				keys := append([]crypto.PublicKey(nil), c.jwksFallback...)
				c.mu.RUnlock()
				return keys, nil
			}
		}
		c.mu.RUnlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build jwks request", ErrIDTokenInvalid)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: jwks fetch failed", ErrIDTokenInvalid)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: jwks status %d", ErrIDTokenInvalid, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil || len(raw) > maxMetadataBytes {
		return nil, fmt.Errorf("%w: jwks payload too large", ErrIDTokenInvalid)
	}
	var doc jwksDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: malformed jwks JSON", ErrIDTokenInvalid)
	}

	byKID := make(map[string]crypto.PublicKey)
	all := make([]crypto.PublicKey, 0, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, ok := parseJWKPublicKey(k)
		if !ok {
			continue
		}
		if k.Kid != "" {
			byKID[k.Kid] = pub
		}
		all = append(all, pub)
	}

	c.mu.Lock()
	c.jwksKeys = byKID
	c.jwksFallback = all
	c.jwksFetched = c.now()
	c.mu.Unlock()

	if kid != "" {
		if key, ok := byKID[kid]; ok {
			return []crypto.PublicKey{key}, nil
		}
		return nil, fmt.Errorf("%w: signing key not found", ErrIDTokenInvalid)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("%w: no usable signing keys", ErrIDTokenInvalid)
	}
	return all, nil
}

func (c *Client) verifyIDToken(ctx context.Context, doc *discoveryDoc, rawJWT, expectedNonce string) (VerifiedIdentity, bool, error) {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: malformed JWT structure", ErrIDTokenInvalid)
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: invalid JWT header encoding", ErrIDTokenInvalid)
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: invalid JWT payload encoding", ErrIDTokenInvalid)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: invalid JWT signature encoding", ErrIDTokenInvalid)
	}

	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: malformed JWT header", ErrIDTokenInvalid)
	}
	if header.Alg != "RS256" && header.Alg != "ES256" {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: unsupported JWT alg %q", ErrIDTokenInvalid, header.Alg)
	}

	signingInput := []byte(parts[0] + "." + parts[1])
	keys, err := c.getSigningKeys(ctx, doc.JWKSURI, header.Kid, false)
	if err != nil && header.Kid != "" {
		// Key rotation: retry once with forced JWKS refresh.
		keys, err = c.getSigningKeys(ctx, doc.JWKSURI, header.Kid, true)
	}
	if err != nil {
		return VerifiedIdentity{}, false, err
	}

	verifiedSig := false
	for _, pub := range keys {
		if verifyJWTSignature(header.Alg, pub, signingInput, sigBytes) {
			verifiedSig = true
			break
		}
	}
	if !verifiedSig && header.Kid != "" {
		// Cached key for kid may have rotated; try one forced refresh.
		if refreshed, rErr := c.getSigningKeys(ctx, doc.JWKSURI, header.Kid, true); rErr == nil {
			for _, pub := range refreshed {
				if verifyJWTSignature(header.Alg, pub, signingInput, sigBytes) {
					verifiedSig = true
					break
				}
			}
		}
	}
	if !verifiedSig {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: signature verification failed", ErrIDTokenInvalid)
	}

	var claims struct {
		Issuer        string          `json:"iss"`
		Subject       string          `json:"sub"`
		Audience      json.RawMessage `json:"aud"`
		Exp           *int64          `json:"exp"`
		Nbf           *int64          `json:"nbf"`
		Iat           *int64          `json:"iat"`
		Nonce         string          `json:"nonce"`
		Email         string          `json:"email"`
		EmailVerified *bool           `json:"email_verified"`
		Name          string          `json:"name"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: malformed JWT claims", ErrIDTokenInvalid)
	}

	if strings.TrimRight(claims.Issuer, "/") != c.cfg.IssuerURL {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: issuer mismatch", ErrIDTokenInvalid)
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: missing subject", ErrIDTokenInvalid)
	}
	if !audienceMatches(claims.Audience, c.cfg.ClientID) {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: audience mismatch", ErrIDTokenInvalid)
	}
	now := c.now()
	if claims.Exp == nil || now.After(time.Unix(*claims.Exp, 0).Add(defaultClockSkew)) {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: token expired", ErrIDTokenInvalid)
	}
	if claims.Nbf != nil && now.Add(defaultClockSkew).Before(time.Unix(*claims.Nbf, 0)) {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: token not yet valid", ErrIDTokenInvalid)
	}
	if claims.Iat != nil && time.Unix(*claims.Iat, 0).After(now.Add(maxIATFutureSkew)) {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: token issued in the future", ErrIDTokenInvalid)
	}
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: nonce mismatch", ErrIDTokenInvalid)
	}
	if claims.EmailVerified == nil || !*claims.EmailVerified {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: email_verified must be true", ErrIDTokenInvalid)
	}
	email := strings.TrimSpace(strings.ToLower(claims.Email))
	if email == "" || !strings.Contains(email, "@") || hasControlChar(email) {
		return VerifiedIdentity{}, false, fmt.Errorf("%w: missing or invalid email claim", ErrIDTokenInvalid)
	}

	var groups []string
	var groupsFound bool
	if c.cfg.GroupsClaim != "" {
		var rawClaims map[string]json.RawMessage
		if err := json.Unmarshal(payloadBytes, &rawClaims); err == nil {
			groups, groupsFound = extractStringSliceClaim(rawClaims, c.cfg.GroupsClaim)
		}
	}

	return VerifiedIdentity{
		Subject:     strings.TrimSpace(claims.Subject),
		Email:       email,
		DisplayName: strings.TrimSpace(claims.Name),
		Groups:      groups,
	}, groupsFound, nil
}

func (c *Client) fetchUserinfoGroups(ctx context.Context, userinfoURL, accessToken, expectedSubject string) ([]string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userinfoURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil || len(body) > maxMetadataBytes {
		return nil, false
	}
	var rawClaims map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawClaims); err != nil {
		return nil, false
	}
	var sub string
	if rawSub, ok := rawClaims["sub"]; !ok || json.Unmarshal(rawSub, &sub) != nil ||
		subtle.ConstantTimeCompare([]byte(strings.TrimSpace(sub)), []byte(expectedSubject)) != 1 {
		return nil, false
	}
	return extractStringSliceClaim(rawClaims, c.cfg.GroupsClaim)
}

func extractStringSliceClaim(claims map[string]json.RawMessage, claimName string) ([]string, bool) {
	raw, exists := claims[claimName]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return dedupTrimmedGroups(many), true
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return dedupTrimmedGroups([]string{single}), true
	}
	return nil, false
}

func dedupTrimmedGroups(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, g := range raw {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" || hasControlChar(trimmed) {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func audienceMatches(raw json.RawMessage, clientID string) bool {
	if len(raw) == 0 {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return subtle.ConstantTimeCompare([]byte(single), []byte(clientID)) == 1
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, aud := range many {
			if subtle.ConstantTimeCompare([]byte(aud), []byte(clientID)) == 1 {
				return true
			}
		}
	}
	return false
}

func parseJWKPublicKey(k jwkKey) (crypto.PublicKey, bool) {
	switch k.Kty {
	case "RSA":
		nBytes, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(nBytes) < 128 || len(eBytes) == 0 || len(eBytes) > 8 {
			return nil, false
		}
		var e int
		for _, b := range eBytes {
			e = (e << 8) | int(b)
		}
		if e < 3 || e%2 == 0 {
			return nil, false
		}
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: e,
		}, true

	case "EC":
		if k.Crv != "P-256" {
			return nil, false
		}
		xBytes, err1 := base64.RawURLEncoding.DecodeString(k.X)
		yBytes, err2 := base64.RawURLEncoding.DecodeString(k.Y)
		if err1 != nil || err2 != nil || len(xBytes) == 0 || len(yBytes) == 0 {
			return nil, false
		}
		curve := elliptic.P256()
		x := new(big.Int).SetBytes(xBytes)
		y := new(big.Int).SetBytes(yBytes)
		if !curve.IsOnCurve(x, y) {
			return nil, false
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, true

	default:
		return nil, false
	}
}

func verifyJWTSignature(alg string, pub crypto.PublicKey, signingInput, sig []byte) bool {
	digest := sha256.Sum256(signingInput)
	switch alg {
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return false
		}
		return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest[:], sig) == nil
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return false
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(ecPub, digest[:], r, s)
	default:
		return false
	}
}
