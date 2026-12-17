package consolebff

import (
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

func applySecurityHeaders(h http.Header) {
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
}

// isDirectAPIRoute names paths that always bypass the Console SPA and static
// asset lookup on the shared HTTP listener.
func isDirectAPIRoute(p string) bool {
	switch p {
	case "/health", "/readyz", "/metrics", "/openapi.yaml", "/docs", "/e2e",
		"/status/overview",
		"/agent-bridge/install.sh", "/agent-bridge/install.ps1",
		"/__health", "/__cancel-forwarding", "/__recorded-requests", "/__reset-recorded-requests":
		return true
	}
	return strings.HasPrefix(p, "/docs/") || strings.HasPrefix(p, "/e2e/") || strings.HasPrefix(p, "/agent-bridge/binary/")
}

// isDatabaseDiagnosticsConsoleRoute matches ONLY the 3-segment SPA page path
// /databases/<positive-int>/diagnostics (never a blanket /databases/ prefix,
// leaving JSON API leaves such as /databases/{id}/diagnostics/overview and
// /databases/{id}/diagnostics/history untouched).
func isDatabaseDiagnosticsConsoleRoute(p string) bool {
	if !strings.HasPrefix(p, "/databases/") || !strings.HasSuffix(p, "/diagnostics") {
		return false
	}
	trimmed := strings.TrimPrefix(p, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[0] != "databases" || parts[2] != "diagnostics" {
		return false
	}
	idSeg := parts[1]
	if len(idSeg) == 0 || idSeg[0] < '1' || idSeg[0] > '9' {
		return false
	}
	for i := 1; i < len(idSeg); i++ {
		if idSeg[i] < '0' || idSeg[i] > '9' {
			return false
		}
	}
	id, err := strconv.ParseUint(idSeg, 10, 64)
	return err == nil && id > 0
}

// isRolloutsConsoleRoute matches ONLY the pure SPA paths /changes/rollouts and
// /changes/rollouts/<positive-int> (REST API uses /sql-rollouts, so zero overlap).
func isRolloutsConsoleRoute(p string) bool {
	if p == "/changes/rollouts" {
		return true
	}
	if !strings.HasPrefix(p, "/changes/rollouts/") {
		return false
	}
	idSeg := strings.TrimPrefix(p, "/changes/rollouts/")
	if len(idSeg) == 0 || idSeg[0] < '1' || idSeg[0] > '9' {
		return false
	}
	for i := 1; i < len(idSeg); i++ {
		if idSeg[i] < '0' || idSeg[i] > '9' {
			return false
		}
	}
	id, err := strconv.ParseUint(idSeg, 10, 64)
	return err == nil && id > 0
}

// isPureConsoleRoute names SPA page paths that have zero overlap with ControlHub
// REST API routes and therefore always enter the Console page gate on
// unauthenticated GET/HEAD requests regardless of Accept header.
func isPureConsoleRoute(p string) bool {
	switch p {
	case "/", "/login", "/overview", "/cmdb", "/databases", "/databases/schema-diff", "/databases/dictionary", "/query", "/query/exports", "/topology", "/audits", "/settings",
		"/status", "/schedules", "/expiry-radar":
		return true
	}
	return strings.HasPrefix(p, "/settings/") || isDatabaseDiagnosticsConsoleRoute(p) || isRolloutsConsoleRoute(p)
}

// acceptsHTML returns true only when the Accept header explicitly lists
// text/html with a positive quality value. Wildcards such as */* return false
// so programmatic clients hitting overlapping REST paths (/resources,
// /investigations) stay on the JSON API router.
func acceptsHTML(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		mediaType := strings.ToLower(strings.TrimSpace(segments[0]))
		if mediaType != "text/html" {
			continue
		}
		q := 1.0
		validQ := true
		for _, param := range segments[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || strings.ToLower(strings.TrimSpace(k)) != "q" {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				validQ = false
				break
			}
			q = parsed
		}
		if validQ && q > 0 {
			return true
		}
	}
	return false
}

// tryServeStaticAsset serves an existing regular file from consoleFS (such as
// /assets/*, /favicon.ico, /icons/*). Returns false if the request path does
// not match a regular static file.
func (h *handler) tryServeStaticAsset(w http.ResponseWriter, r *http.Request) bool {
	if h.consoleFS == nil {
		return false
	}
	rawPath := r.URL.Path
	if rawPath == "" || rawPath == "/" || rawPath == "/index.html" {
		return false
	}
	if strings.Contains(rawPath, "\x00") || strings.Contains(rawPath, "\\") {
		return false
	}
	cleaned := path.Clean(rawPath)
	if !strings.HasPrefix(cleaned, "/") || cleaned == "/" || cleaned == "/index.html" {
		return false
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if !fs.ValidPath(rel) {
		return false
	}
	info, err := fs.Stat(h.consoleFS, rel)
	if err != nil || info.IsDir() {
		return false
	}
	data, err := fs.ReadFile(h.consoleFS, rel)
	if err != nil {
		return false
	}

	applySecurityHeaders(w.Header())
	if strings.HasPrefix(cleaned, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	if ct := mime.TypeByExtension(filepath.Ext(rel)); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", http.DetectContentType(data))
	}
	writeMaybeGzipped(w, r, http.StatusOK, data)
	return true
}

// serveGatedPage implements the server-side Console page gate with exact parity
// to the previous Next.js proxy middleware:
//   - /login with a valid session redirects 307 -> /overview
//   - /login with an invalid session cookie clears it and serves index.html
//   - any protected route with a valid session serves index.html (no-store)
//   - any protected route without a valid session redirects 307 ->
//     /login?from=<path+query>[&reason=session-expired] and clears invalid cookies
func (h *handler) serveGatedPage(w http.ResponseWriter, r *http.Request) {
	applySecurityHeaders(w.Header())
	w.Header().Set("Cache-Control", "no-store")

	cfg, cfgOK := h.loadConfig()
	cookie, err := r.Cookie(SessionCookieName)
	hasCookie := err == nil && cookie.Value != ""
	sessionValid := false
	if hasCookie && cfgOK {
		_, reason := Unseal(cookie.Value, cfg, h.now())
		sessionValid = reason == UnsealOK
	}
	secureCookie := true
	if cfgOK {
		secureCookie = cfg.SecureCookies
	}

	pathname := r.URL.Path
	if pathname == "/login" {
		if sessionValid {
			http.Redirect(w, r, "/overview", http.StatusTemporaryRedirect)
			return
		}
		if hasCookie {
			clearSessionCookie(w, secureCookie)
		}
		h.serveIndexHTML(w, r)
		return
	}

	if sessionValid {
		if pathname == "/" {
			http.Redirect(w, r, "/overview", http.StatusTemporaryRedirect)
			return
		}
		h.serveIndexHTML(w, r)
		return
	}

	returnTo := pathname
	if r.URL.RawQuery != "" {
		returnTo += "?" + r.URL.RawQuery
	}
	params := url.Values{}
	params.Set("from", returnTo)
	if hasCookie {
		params.Set("reason", "session-expired")
		clearSessionCookie(w, secureCookie)
	}
	http.Redirect(w, r, "/login?"+params.Encode(), http.StatusTemporaryRedirect)
}

func (h *handler) serveIndexHTML(w http.ResponseWriter, r *http.Request) {
	if h.consoleFS == nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	data, err := fs.ReadFile(h.consoleFS, "index.html")
	if err != nil {
		writeBFFJSON(w, http.StatusServiceUnavailable, "service-unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	writeMaybeGzipped(w, r, http.StatusOK, data)
}
