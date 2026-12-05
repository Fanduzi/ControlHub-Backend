package agentbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type closeUnreadBodyKey struct{}

// ValidateLoopbackAddr verifies that addr is an explicit host:port binding
// restricted to loopback (127.0.0.1, ::1, or localhost). Empty hosts (":4318"),
// wildcards ("0.0.0.0", "[::]"), and non-loopback addresses are refused fail-closed.
func ValidateLoopbackAddr(addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("listen address must not be empty")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: must be host:port on loopback", addr)
	}
	if !validPort(portStr, true) {
		return fmt.Errorf("invalid listen port %q", portStr)
	}
	if strings.HasPrefix(addr, "[") {
		if !isIPv6LoopbackToken(host) {
			return fmt.Errorf("refusing bracketed non-IPv6 listen host %q: only [::1] may be bracketed", addr)
		}
		return nil
	}
	if !isNonIPv6LoopbackHostToken(host) {
		return fmt.Errorf("refusing non-loopback listen host %q: only 127.0.0.1, ::1, or localhost are allowed", host)
	}
	return nil
}

// ValidateBoundListenerAddr performs a post-bind defense-in-depth check on the
// OS-assigned net.Addr (e.g. guarding against a poisoned /etc/hosts entry for localhost).
func ValidateBoundListenerAddr(addr net.Addr) error {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || tcpAddr == nil || tcpAddr.IP == nil {
		return errors.New("listener did not bind to a TCP loopback address")
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return errors.New("listener IP could not be parsed")
	}
	ip = ip.Unmap()
	if !ip.IsLoopback() {
		return fmt.Errorf("listener bound to non-loopback IP %s", ip.String())
	}
	return nil
}

// ValidateLoopbackHost checks an HTTP Host header against DNS-rebinding attacks,
// permitting only 127.0.0.1, [::1], or localhost (with optional numeric port).
func ValidateLoopbackHost(rawHost string) bool {
	if rawHost == "" {
		return false
	}
	for i := 0; i < len(rawHost); i++ {
		c := rawHost[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' {
			return false
		}
	}
	if host, portStr, err := net.SplitHostPort(rawHost); err == nil {
		if !validPort(portStr, false) {
			return false
		}
		// Brackets are valid ONLY for IPv6 loopback ([::1]); reject bracketed
		// hostnames or IPv4 addresses such as [localhost]:4318 or [127.0.0.1]:4318.
		if strings.HasPrefix(rawHost, "[") {
			return isIPv6LoopbackToken(host)
		}
		return isNonIPv6LoopbackHostToken(host)
	}
	// No port present.
	if strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]") {
		return isIPv6LoopbackToken(rawHost[1 : len(rawHost)-1])
	}
	if strings.Contains(rawHost, ":") || strings.ContainsAny(rawHost, "[]") {
		// Unbracketed IPv6 or malformed host:port.
		return false
	}
	return isNonIPv6LoopbackHostToken(rawHost)
}

func isIPv6LoopbackToken(host string) bool {
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is6() || ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	return ip == netip.MustParseAddr("::1")
}

func isNonIPv6LoopbackHostToken(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return false
	}
	return ip == netip.MustParseAddr("127.0.0.1")
}

func isNumericLoopbackIP(host string) bool {
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	return ip.IsLoopback()
}

func validPort(portStr string, allowZero bool) bool {
	if portStr == "" {
		return false
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port > 65535 {
		return false
	}
	if !allowZero && port == 0 {
		return false
	}
	return port >= 0
}

// ParseAllowedOrigins validates and canonicalizes an explicit allowlist of
// exact scheme://host[:port] origins (http/https only, no paths/queries/fragments,
// no wildcards). At least one origin must be provided.
func ParseAllowedOrigins(rawOrigins []string) (map[string]struct{}, []string, error) {
	if len(rawOrigins) == 0 {
		return nil, nil, errors.New("at least one allowed origin must be configured")
	}
	set := make(map[string]struct{}, len(rawOrigins))
	ordered := make([]string, 0, len(rawOrigins))

	for _, raw := range rawOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			return nil, nil, errors.New("allowed origin must not be empty")
		}
		if strings.Contains(origin, "*") {
			return nil, nil, fmt.Errorf("wildcard origin %q is forbidden", origin)
		}
		u, err := url.Parse(origin)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid origin %q: %w", origin, err)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, nil, fmt.Errorf("invalid origin %q: scheme must be http or https", origin)
		}
		if u.Hostname() == "" || u.Host == "" {
			return nil, nil, fmt.Errorf("invalid origin %q: host is required", origin)
		}
		if u.User != nil || u.Opaque != "" || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, nil, fmt.Errorf("invalid origin %q: must be exact scheme://host[:port] without path, query, userinfo, or fragment", origin)
		}
		if port := u.Port(); port != "" && !validPort(port, false) {
			return nil, nil, fmt.Errorf("invalid origin %q: invalid port", origin)
		}
		canonical := scheme + "://" + strings.ToLower(u.Host)
		if _, exists := set[canonical]; !exists {
			set[canonical] = struct{}{}
			ordered = append(ordered, canonical)
		}
	}
	return set, ordered, nil
}

// securityMiddleware enforces DNS-rebinding Host validation, strict Origin
// allowlisting, CORS headers, and Chromium Private Network Access (PNA) preflight.
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers, Access-Control-Request-Private-Network")

		// Arm a bounded read deadline at the entry of EVERY POST route (before
		// auth, Content-Type, or /cancel dispatch) so early rejections never hang
		// draining a stalled HTTP/1 client request body.
		if r.Method == http.MethodPost {
			var closeUnread atomic.Bool
			r = r.WithContext(context.WithValue(r.Context(), closeUnreadBodyKey{}, &closeUnread))
			rc := http.NewResponseController(w)
			readDeadline := s.postReadDeadline
			if readDeadline <= 0 {
				readDeadline = 10 * time.Second
			}
			if err := rc.SetReadDeadline(time.Now().Add(readDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				markCloseUnreadBody(w, r)
				s.writeError(w, http.StatusInternalServerError, "internal_error", "failed to arm request body read deadline")
				return
			}
			defer func() {
				if closeUnread.Load() {
					// Expire the read deadline immediately so net/http's post-handler
					// finishRequest -> reqBody.Close() never blocks draining an unread
					// HTTP/1 POST body on a connection marked Connection: close.
					_ = rc.SetReadDeadline(time.Now().Add(-time.Second))
					return
				}
				_ = rc.SetReadDeadline(time.Time{})
			}()
		}

		if !ValidateLoopbackHost(r.Host) {
			markCloseUnreadBody(w, r)
			s.writeError(w, http.StatusForbidden, "forbidden", "non-loopback Host header rejected")
			return
		}

		originValues := r.Header.Values("Origin")
		if len(originValues) > 1 {
			markCloseUnreadBody(w, r)
			s.writeError(w, http.StatusForbidden, "forbidden", "multiple Origin headers rejected")
			return
		}
		hasOrigin := len(originValues) == 1
		origin := ""
		if hasOrigin {
			origin = originValues[0]
		}
		_, originAllowed := s.allowedOrigins[origin]

		if r.Method == http.MethodOptions {
			if !hasOrigin || origin == "" || !originAllowed {
				s.writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
				return
			}
			reqMethods := r.Header.Values("Access-Control-Request-Method")
			if len(reqMethods) != 1 || !isAllowedPreflightMethod(strings.TrimSpace(reqMethods[0])) {
				s.writeError(w, http.StatusForbidden, "forbidden", "preflight request method not allowed")
				return
			}
			if !areAllowedPreflightHeaders(r.Header.Values("Access-Control-Request-Headers")) {
				s.writeError(w, http.StatusForbidden, "forbidden", "preflight request header not allowed")
				return
			}
			pnaValues := r.Header.Values("Access-Control-Request-Private-Network")
			if len(pnaValues) > 1 {
				s.writeError(w, http.StatusForbidden, "forbidden", "invalid private network preflight header")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			if len(pnaValues) == 1 {
				if !strings.EqualFold(strings.TrimSpace(pnaValues[0]), "true") {
					s.writeError(w, http.StatusForbidden, "forbidden", "invalid private network preflight header")
					return
				}
				w.Header().Set("Access-Control-Allow-Private-Network", "true")
			}
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		isHealthProbe := r.Method == http.MethodGet && r.URL.Path == "/v1/health"
		if !hasOrigin {
			if !isHealthProbe {
				markCloseUnreadBody(w, r)
				s.writeError(w, http.StatusForbidden, "forbidden", "Origin header is required")
				return
			}
		} else {
			if origin == "" || !originAllowed {
				markCloseUnreadBody(w, r)
				s.writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}

		next.ServeHTTP(w, r)
	})
}

// markCloseUnreadBody instructs Go's HTTP/1 server to close the connection and
// signals securityMiddleware's defer to expire the read deadline so net/http's
// finishRequest -> reqBody.Close() never stalls draining an unread POST body.
func markCloseUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.Method == http.MethodPost && r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
		if flag, ok := r.Context().Value(closeUnreadBodyKey{}).(*atomic.Bool); ok && flag != nil {
			flag.Store(true)
		}
	}
}

func isAllowedPreflightMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodDelete:
		return true
	default:
		return false
	}
}

func areAllowedPreflightHeaders(values []string) bool {
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			switch name {
			case "authorization", "content-type":
			default:
				return false
			}
		}
	}
	return true
}

type redactedSecret struct {
	raw        string
	jsonEscRaw string
}

// secretRedactor scrubs configured sensitive values (CONTROLHUB_PERSONAL_TOKEN
// and CONTROLHUB_MCP_URL) from outgoing HTTP messages, SSE payloads, and child
// stderr so credentials and private upstream URLs never leak.
type secretRedactor struct {
	entries []redactedSecret
	maxLen  int
}

func newSecretRedactor(secrets ...string) secretRedactor {
	seen := make(map[string]struct{}, len(secrets))
	entries := make([]redactedSecret, 0, len(secrets))
	maxLen := 0
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if _, dup := seen[secret]; dup {
			continue
		}
		seen[secret] = struct{}{}
		escaped := ""
		if b, err := json.Marshal(secret); err == nil && len(b) >= 2 {
			escaped = string(b[1 : len(b)-1])
		}
		if len(secret) > maxLen {
			maxLen = len(secret)
		}
		if len(escaped) > maxLen {
			maxLen = len(escaped)
		}
		entries = append(entries, redactedSecret{
			raw:        secret,
			jsonEscRaw: escaped,
		})
	}
	// Replace longer secrets first so overlapping substrings cannot leave partials.
	sort.Slice(entries, func(i, j int) bool {
		return len(entries[i].raw) > len(entries[j].raw)
	})
	return secretRedactor{
		entries: entries,
		maxLen:  maxLen,
	}
}

func (r secretRedactor) empty() bool {
	return len(r.entries) == 0
}

func (r secretRedactor) scrubString(s string) string {
	if len(r.entries) == 0 || s == "" {
		return s
	}
	out := s
	for _, e := range r.entries {
		out = strings.ReplaceAll(out, e.raw, "[REDACTED]")
		if e.jsonEscRaw != "" && e.jsonEscRaw != e.raw {
			out = strings.ReplaceAll(out, e.jsonEscRaw, "[REDACTED]")
		}
	}
	return out
}

func (r secretRedactor) scrubJSON(raw json.RawMessage) json.RawMessage {
	if len(r.entries) == 0 || len(raw) == 0 {
		return raw
	}
	out := []byte(raw)
	for _, e := range r.entries {
		out = bytes.ReplaceAll(out, []byte(e.raw), []byte("[REDACTED]"))
		if e.jsonEscRaw != "" && e.jsonEscRaw != e.raw {
			out = bytes.ReplaceAll(out, []byte(e.jsonEscRaw), []byte("[REDACTED]"))
		}
	}
	return json.RawMessage(out)
}
