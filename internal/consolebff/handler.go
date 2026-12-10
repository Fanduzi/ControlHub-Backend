package consolebff

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/oidc"
)

const (
	defaultLoginTimeout          = 10 * time.Second
	defaultProxyTimeout          = 30 * time.Second
	defaultMaxLoginBodyBytes     = 16 * 1024
	defaultMaxProxyBodyBytes     = 10 * 1024 * 1024
	defaultMaxProxyResponseBytes = 16 * 1024 * 1024
)

// Option customizes a Console BFF handler (primarily for deterministic tests).
type Option func(*handler)

// WithNow overrides the wall clock used for sealing/unsealing sessions.
func WithNow(fn func() time.Time) Option {
	return func(h *handler) {
		if fn != nil {
			h.now = fn
		}
	}
}

// WithProxyTimeout overrides the server-side proxy backstop timeout.
func WithProxyTimeout(d time.Duration) Option {
	return func(h *handler) {
		if d > 0 {
			h.proxyTimeout = d
		}
	}
}

// WithLoginTimeout overrides the server-side login backstop timeout.
func WithLoginTimeout(d time.Duration) Option {
	return func(h *handler) {
		if d > 0 {
			h.loginTimeout = d
		}
	}
}

// WithConfigProvider supplies a dynamic configuration loader (useful in tests
// exercising fail-closed misconfiguration or live key rotation).
func WithConfigProvider(fn func() (Config, bool)) Option {
	return func(h *handler) {
		if fn != nil {
			h.configProvider = fn
		}
	}
}

// WithDeploymentInvestigationEnabled advertises whether deployment/service
// investigation endpoints are active on the API router so the Console SPA can
// omit optional investigation probes when the feature is disabled.
func WithDeploymentInvestigationEnabled(enabled bool) Option {
	return func(h *handler) {
		h.deploymentInvestigation = enabled
	}
}

type handler struct {
	apiHandler              http.Handler
	consoleFS               fs.FS
	staticCfg               *Config
	configProvider          func() (Config, bool)
	now                     func() time.Time
	loginTimeout            time.Duration
	proxyTimeout            time.Duration
	maxLoginBodyBytes       int64
	maxProxyBodyBytes       int64
	maxProxyResponseBytes   int64
	deploymentInvestigation bool
	oidcProvider            OIDCProvider
	oidcIssuer              OIDCSessionIssuer
	oidcAuditor             OIDCAuthAuditor
	oidcRoleMapping         oidc.GroupRoleMapping
	oidcRoleSyncer          OIDCRoleSyncer
}

// NewHandler wraps apiHandler with the Go-embedded Console BFF endpoints
// (/api/operator-session, /api/proxy/*) and static SPA hosting backed by
// consoleFS. If cfg is nil and no WithConfigProvider is given, BFF endpoints
// fail closed (503) and protected Console pages redirect to /login.
func NewHandler(apiHandler http.Handler, consoleFS fs.FS, cfg *Config, opts ...Option) http.Handler {
	h := &handler{
		apiHandler:            apiHandler,
		consoleFS:             consoleFS,
		now:                   time.Now,
		loginTimeout:          defaultLoginTimeout,
		proxyTimeout:          defaultProxyTimeout,
		maxLoginBodyBytes:     defaultMaxLoginBodyBytes,
		maxProxyBodyBytes:     defaultMaxProxyBodyBytes,
		maxProxyResponseBytes: defaultMaxProxyResponseBytes,
	}
	if cfg != nil {
		copyCfg := *cfg
		copyCfg.ActiveKey = append([]byte(nil), cfg.ActiveKey...)
		if len(cfg.PreviousKey) > 0 {
			copyCfg.PreviousKey = append([]byte(nil), cfg.PreviousKey...)
		}
		h.staticCfg = &copyCfg
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func (h *handler) loadConfig() (Config, bool) {
	if h.configProvider != nil {
		return h.configProvider()
	}
	if h.staticCfg == nil {
		return Config{}, false
	}
	return *h.staticCfg, true
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	if p == "/api/operator-session" {
		applySecurityHeaders(w.Header())
		h.handleOperatorSession(w, r)
		return
	}
	if p == "/api/operator-session/auth-methods" {
		applySecurityHeaders(w.Header())
		h.handleAuthMethods(w, r)
		return
	}
	if p == "/api/operator-session/oidc/start" {
		applySecurityHeaders(w.Header())
		h.handleOIDCStart(w, r)
		return
	}
	if p == "/api/operator-session/oidc/callback" {
		applySecurityHeaders(w.Header())
		h.handleOIDCCallback(w, r)
		return
	}
	if p == "/api/proxy" || strings.HasPrefix(p, "/api/proxy/") {
		applySecurityHeaders(w.Header())
		h.handleProxy(w, r)
		return
	}

	// Non-GET/HEAD requests, bearer-authenticated API calls, and explicit
	// backend infrastructure routes always go straight to the REST API router.
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		r.Header.Get("Authorization") != "" ||
		isDirectAPIRoute(p) {
		h.apiHandler.ServeHTTP(w, r)
		return
	}

	if h.tryServeStaticAsset(w, r) {
		return
	}

	if isPureConsoleRoute(p) || acceptsHTML(r.Header.Get("Accept")) {
		h.serveGatedPage(w, r)
		return
	}

	h.apiHandler.ServeHTTP(w, r)
}

func (h *handler) handleOperatorSession(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		h.handleLogin(w, r)
	case http.MethodGet:
		h.handleReadIdentity(w, r)
	case http.MethodDelete:
		h.handleLogout(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		w.Header().Set("Cache-Control", "no-store")
		writeBFFJSON(w, http.StatusMethodNotAllowed, "method-not-allowed")
	}
}

func (h *handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	if !originAllowed(r, cfg.ConsoleOrigin) {
		writeBFFJSON(w, http.StatusForbidden, "forbidden")
		return
	}

	bodyBytes, status := readBoundedBody(r, h.maxLoginBodyBytes)
	if status != 0 {
		if status == http.StatusRequestEntityTooLarge {
			writeBFFJSON(w, http.StatusRequestEntityTooLarge, "payload-too-large")
		} else {
			writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
		}
		return
	}
	var loginReq map[string]any
	if err := json.Unmarshal(bodyBytes, &loginReq); err != nil || loginReq == nil {
		writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
		return
	}
	email, emailOK := loginReq["email"].(string)
	password, passwordOK := loginReq["password"].(string)
	if !emailOK || email == "" || !passwordOK || password == "" {
		writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
		return
	}
	var totpCode string
	if rawTOTP, hasTOTP := loginReq["totpCode"]; hasTOTP && rawTOTP != nil {
		code, ok := rawTOTP.(string)
		if !ok {
			writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
			return
		}
		totpCode = code
	}
	var recoveryCode string
	if rawRecovery, hasRecovery := loginReq["recoveryCode"]; hasRecovery && rawRecovery != nil {
		code, ok := rawRecovery.(string)
		if !ok {
			writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
			return
		}
		recoveryCode = code
	}
	if strings.TrimSpace(totpCode) != "" && strings.TrimSpace(recoveryCode) != "" {
		writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
		return
	}

	upstreamPayload, err := json.Marshal(struct {
		Email        string `json:"email"`
		Password     string `json:"password"`
		TOTPCode     string `json:"totpCode,omitempty"`
		RecoveryCode string `json:"recoveryCode,omitempty"`
	}{Email: email, Password: password, TOTPCode: totpCode, RecoveryCode: recoveryCode})
	if err != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.loginTimeout)
	defer cancel()
	upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "/auth/login", bytes.NewReader(upstreamPayload))
	if err != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.RemoteAddr = r.RemoteAddr
	upstreamReq.Host = r.Host

	rec := newBoundedResponseRecorder(h.maxProxyResponseBytes)
	h.apiHandler.ServeHTTP(rec, upstreamReq)

	switch {
	case rec.status == http.StatusBadRequest:
		writeBFFJSON(w, http.StatusBadRequest, "invalid-request")
		return
	case rec.status == http.StatusUnauthorized:
		var backendErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rec.body.Bytes(), &backendErr) == nil {
			switch backendErr.Error {
			case "mfa_required":
				writeBFFJSON(w, http.StatusUnauthorized, "mfa-required")
				return
			case "invalid_mfa_code":
				writeBFFJSON(w, http.StatusUnauthorized, "invalid-mfa-code")
				return
			}
		}
		writeBFFJSON(w, http.StatusUnauthorized, "unauthorized")
		return
	case rec.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "60")
		writeBFFJSON(w, http.StatusTooManyRequests, "login-rate-limited")
		return
	case rec.status < 200 || rec.status >= 300 || rec.overflow:
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	var backendResp map[string]any
	if err := json.Unmarshal(rec.body.Bytes(), &backendResp); err != nil || backendResp == nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	token, tokenOK := backendResp["token"].(string)
	role, roleOK := backendResp["role"].(string)
	if !tokenOK || token == "" || !roleOK {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	respEmail := email
	if beEmail, ok := backendResp["email"].(string); ok && beEmail != "" {
		respEmail = beEmail
	}
	var displayName string
	if beName, ok := backendResp["displayName"].(string); ok && beName != "" {
		displayName = beName
	}

	sealed, err := Seal(SessionPayload{
		Token:       token,
		Role:        role,
		Email:       respEmail,
		DisplayName: displayName,
	}, cfg, h.now())
	if err != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	setSessionCookie(w, sealed, cfg.SecureCookies, SessionMaxAgeSeconds)
	writeJSONNoStore(w, http.StatusOK, identityResponse{
		Email:       respEmail,
		DisplayName: displayName,
		Role:        role,
		Features: consoleFeatures{
			DeploymentInvestigation: h.deploymentInvestigation,
		},
	})
}

func (h *handler) handleReadIdentity(w http.ResponseWriter, r *http.Request) {
	_, payload, ok := h.authenticateCookie(w, r)
	if !ok {
		return
	}
	writeJSONNoStore(w, http.StatusOK, identityResponse{
		Email:       payload.Email,
		DisplayName: payload.DisplayName,
		Role:        payload.Role,
		Features: consoleFeatures{
			DeploymentInvestigation: h.deploymentInvestigation,
		},
	})
}

func (h *handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	if !originAllowed(r, cfg.ConsoleOrigin) {
		writeBFFJSON(w, http.StatusForbidden, "forbidden")
		return
	}
	clearSessionCookie(w, cfg.SecureCookies)
	writeJSONNoStore(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *handler) authenticateCookie(w http.ResponseWriter, r *http.Request) (Config, SessionPayload, bool) {
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return Config{}, SessionPayload{}, false
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		writeBFFJSON(w, http.StatusUnauthorized, "unauthorized")
		return Config{}, SessionPayload{}, false
	}
	payload, reason := Unseal(cookie.Value, cfg, h.now())
	if reason != UnsealOK {
		clearSessionCookie(w, cfg.SecureCookies)
		writeBFFJSON(w, http.StatusUnauthorized, "unauthorized")
		return Config{}, SessionPayload{}, false
	}
	return cfg, payload, true
}

var (
	blockedProxyPrefixes = map[string]struct{}{
		"auth":         {},
		"docs":         {},
		"openapi.yaml": {},
		"e2e":          {},
	}
	forbiddenRequestHeaders = map[string]struct{}{
		"authorization":       {},
		"proxy-authorization": {},
		"cookie":              {},
		"host":                {},
		"content-length":      {},
		"connection":          {},
		"keep-alive":          {},
		"transfer-encoding":   {},
		"accept-encoding":     {},
		"upgrade":             {},
		"te":                  {},
		"trailer":             {},
	}
	hopByHopResponseHeaders = map[string]struct{}{
		"connection":          {},
		"keep-alive":          {},
		"proxy-authenticate":  {},
		"proxy-authorization": {},
		"te":                  {},
		"trailer":             {},
		"transfer-encoding":   {},
		"upgrade":             {},
	}
	blockedUpstreamContentTypes = map[string]struct{}{
		"text/html":             {},
		"application/xhtml+xml": {},
	}
)

func (h *handler) handleProxy(w http.ResponseWriter, r *http.Request) {
	cfg, ok := h.loadConfig()
	if !ok {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	targetPath, valid := resolveProxyTargetPath(r.URL)
	if !valid {
		writeBFFJSON(w, http.StatusNotFound, "not-found")
		return
	}

	// Authentication-source confusion guard: reject client-supplied
	// Authorization / Proxy-Authorization outright without forwarding.
	if r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" ||
		hasHeaderKey(r.Header, "Authorization") || hasHeaderKey(r.Header, "Proxy-Authorization") {
		writeBFFJSON(w, http.StatusBadRequest, "forbidden-header")
		return
	}

	if isUnsafeMethod(r.Method) && !originAllowed(r, cfg.ConsoleOrigin) {
		writeBFFJSON(w, http.StatusForbidden, "forbidden")
		return
	}

	_, payload, authed := h.authenticateCookie(w, r)
	if !authed {
		return
	}

	var bodyBytes []byte
	if methodAllowsRequestBody(r.Method) {
		var readErr int
		bodyBytes, readErr = readProxyRequestBody(r, h.maxProxyBodyBytes)
		switch readErr {
		case http.StatusRequestEntityTooLarge:
			writeBFFJSON(w, http.StatusRequestEntityTooLarge, "payload-too-large")
			return
		case 499:
			writeClientGone(w)
			return
		case http.StatusServiceUnavailable:
			writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
			return
		}
	}

	if r.Context().Err() != nil {
		writeClientGone(w)
		return
	}

	upstreamCtx, cancel := context.WithTimeout(r.Context(), h.proxyTimeout)
	defer cancel()

	var bodyReader io.Reader = http.NoBody
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	upstreamURL := targetPath
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, r.Method, upstreamURL, bodyReader)
	if err != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	if upstreamReq.Body == nil {
		upstreamReq.Body = http.NoBody
	}
	upstreamReq.RemoteAddr = r.RemoteAddr
	upstreamReq.Host = r.Host

	reqConnTokens := connectionHeaderTokens(r.Header)
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if _, forbidden := forbiddenRequestHeaders[lower]; forbidden {
			continue
		}
		if _, hop := reqConnTokens[lower]; hop {
			continue
		}
		for _, v := range values {
			upstreamReq.Header.Add(name, v)
		}
	}
	// The only credential forwarded is the server-held Bearer credential
	// unsealed from the Operator Session cookie.
	upstreamReq.Header.Set("Authorization", "Bearer "+payload.Token)

	rec := newBoundedResponseRecorder(h.maxProxyResponseBytes)
	h.apiHandler.ServeHTTP(rec, upstreamReq)

	// Client cancellation takes precedence over synthesized backend outages.
	if r.Context().Err() != nil {
		writeClientGone(w)
		return
	}
	if upstreamCtx.Err() != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}

	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}

	if status == http.StatusUnauthorized {
		clearSessionCookie(w, cfg.SecureCookies)
		writeBFFJSON(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if isBlockedUpstreamContentType(rec.Header().Get("Content-Type")) || rec.overflow {
		writeBFFJSON(w, http.StatusBadGateway, "service-unavailable")
		return
	}

	copyUpstreamResponseHeaders(w.Header(), rec.Header())
	applySecurityHeaders(w.Header())

	if status == http.StatusNoContent || r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}

	writeMaybeGzipped(w, r, status, rec.body.Bytes())
}

func resolveProxyTargetPath(u *url.URL) (string, bool) {
	raw := u.RawPath
	if raw == "" {
		raw = u.Path
	}
	if !strings.HasPrefix(raw, "/api/proxy/") {
		return "", false
	}
	rest := strings.TrimPrefix(raw, "/api/proxy/")
	if rest == "" {
		return "", false
	}
	rawSegments := strings.Split(rest, "/")
	escaped := make([]string, 0, len(rawSegments))
	for i, rawSeg := range rawSegments {
		if rawSeg == "" {
			return "", false
		}
		seg, err := url.PathUnescape(rawSeg)
		if err != nil || seg == "" || seg == "." || seg == ".." ||
			strings.ContainsAny(seg, "/\\\x00") {
			return "", false
		}
		if i == 0 {
			lower := strings.ToLower(seg)
			if _, blocked := blockedProxyPrefixes[lower]; blocked {
				return "", false
			}
			if strings.HasPrefix(lower, "__") {
				return "", false
			}
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	return "/" + strings.Join(escaped, "/"), true
}

func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func originAllowed(r *http.Request, consoleOrigin string) bool {
	origin := r.Header.Get("Origin")
	return origin != "" && origin == consoleOrigin
}

func methodAllowsRequestBody(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func hasHeaderKey(h http.Header, canonical string) bool {
	_, exists := h[http.CanonicalHeaderKey(canonical)]
	return exists
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, int) {
	if r.ContentLength > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	if r.Body == nil {
		return nil, http.StatusBadRequest
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, http.StatusBadRequest
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	if len(data) == 0 {
		return nil, http.StatusBadRequest
	}
	return data, 0
}

func readProxyRequestBody(r *http.Request, maxBytes int64) ([]byte, int) {
	if r.ContentLength > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, 0
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		if r.Context().Err() != nil {
			return nil, 499
		}
		return nil, http.StatusServiceUnavailable
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge
	}
	return data, 0
}

func isBlockedUpstreamContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	_, blocked := blockedUpstreamContentTypes[mediaType]
	return blocked
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	tokens := make(map[string]struct{})
	for _, value := range h.Values("Connection") {
		for _, part := range strings.Split(value, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token != "" {
				tokens[token] = struct{}{}
			}
		}
	}
	return tokens
}

func copyUpstreamResponseHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for name, values := range src {
		lower := strings.ToLower(name)
		if lower == "set-cookie" ||
			lower == "content-encoding" ||
			lower == "content-length" ||
			strings.HasPrefix(lower, "access-control-") {
			continue
		}
		if _, hop := hopByHopResponseHeaders[lower]; hop {
			continue
		}
		if _, conn := connTokens[lower]; conn {
			continue
		}
		for _, v := range values {
			dst.Add(name, v)
		}
	}
	dst.Set("Cache-Control", "no-store")
	dst.Set("X-Content-Type-Options", "nosniff")
	if dst.Get("Content-Type") == "" {
		dst.Set("Content-Type", "application/json")
	}
}

func setSessionCookie(w http.ResponseWriter, value string, secure bool, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, secure bool) {
	// In Go net/http, MaxAge < 0 emits Max-Age=0 in Set-Cookie.
	setSessionCookie(w, "", secure, -1)
}

type consoleFeatures struct {
	DeploymentInvestigation bool `json:"deploymentInvestigation"`
}

type identityResponse struct {
	Email       string          `json:"email,omitempty"`
	DisplayName string          `json:"displayName,omitempty"`
	Role        string          `json:"role"`
	Features    consoleFeatures `json:"features"`
}

func writeBFFJSON(w http.ResponseWriter, status int, message string) {
	writeJSONNoStore(w, status, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{
		Error:   strings.ReplaceAll(message, "-", "_"),
		Message: message,
	})
}

func writeJSONNoStore(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeClientGone(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(499)
}

// boundedResponseRecorder captures an in-process HTTP response up to maxBytes
// without allowing unbounded memory allocation.
type boundedResponseRecorder struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
	maxBytes    int64
	overflow    bool
}

func newBoundedResponseRecorder(maxBytes int64) *boundedResponseRecorder {
	return &boundedResponseRecorder{
		header:   make(http.Header),
		maxBytes: maxBytes,
	}
}

func (r *boundedResponseRecorder) Header() http.Header {
	return r.header
}

func (r *boundedResponseRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.status = code
	r.wroteHeader = true
	if rawLen := strings.TrimSpace(r.header.Get("Content-Length")); rawLen != "" {
		if n, err := strconv.ParseInt(rawLen, 10, 64); err == nil && n > r.maxBytes {
			r.overflow = true
		}
	}
}

func (r *boundedResponseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.overflow {
		return len(p), nil
	}
	if int64(r.body.Len())+int64(len(p)) > r.maxBytes {
		r.overflow = true
		r.body.Reset()
		return len(p), nil
	}
	return r.body.Write(p)
}
