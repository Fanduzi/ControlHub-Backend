package agentbridge

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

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

func ValidateBoundListenerAddr(addr net.Addr) error {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || tcpAddr == nil || tcpAddr.IP == nil {
		return errors.New("listener did not bind to a TCP loopback address")
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok || !ip.Unmap().IsLoopback() {
		return fmt.Errorf("listener bound to non-loopback address %v", addr)
	}
	return nil
}

func ValidateLoopbackHost(rawHost string) bool {
	if rawHost == "" {
		return false
	}
	for i := 0; i < len(rawHost); i++ {
		if c := rawHost[i]; c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == '@' || c == '?' || c == '#' {
			return false
		}
	}
	if host, portStr, err := net.SplitHostPort(rawHost); err == nil {
		if !validPort(portStr, false) {
			return false
		}
		if strings.HasPrefix(rawHost, "[") {
			return isIPv6LoopbackToken(host)
		}
		return isNonIPv6LoopbackHostToken(host)
	}
	if strings.HasPrefix(rawHost, "[") && strings.HasSuffix(rawHost, "]") {
		return isIPv6LoopbackToken(rawHost[1 : len(rawHost)-1])
	}
	if strings.Contains(rawHost, ":") || strings.ContainsAny(rawHost, "[]") {
		return false
	}
	return isNonIPv6LoopbackHostToken(rawHost)
}

func isIPv6LoopbackToken(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is6() && ip.Zone() == "" && !ip.Is4In6() && ip == netip.MustParseAddr("::1")
}

func isNonIPv6LoopbackHostToken(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && ip == netip.MustParseAddr("127.0.0.1")
}

func isNumericLoopbackIP(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Zone() == "" && !ip.Is4In6() && ip.IsLoopback()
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
	return err == nil && port <= 65535 && (port > 0 || (allowZero && port == 0))
}

func ParseAllowedOrigins(rawOrigins []string) (map[string]struct{}, []string, error) {
	if len(rawOrigins) == 0 {
		return nil, nil, errors.New("at least one allowed origin must be configured")
	}
	set := make(map[string]struct{}, len(rawOrigins))
	ordered := make([]string, 0, len(rawOrigins))

	for _, raw := range rawOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" || strings.ContainsAny(origin, "*%\\") {
			return nil, nil, fmt.Errorf("invalid origin %q: empty, wildcard, percent-encoded, and backslash origins are forbidden", raw)
		}
		for i := 0; i < len(origin); i++ {
			if origin[i] <= 0x20 || origin[i] >= 0x7f {
				return nil, nil, fmt.Errorf("invalid origin %q: must be ASCII scheme://host[:port]", origin)
			}
		}
		u, err := url.Parse(origin)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawPath != "" || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
			return nil, nil, fmt.Errorf("invalid origin %q: must be exact scheme://host[:port]", origin)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, nil, fmt.Errorf("invalid origin %q: scheme must be http or https", origin)
		}
		hostname := strings.ToLower(u.Hostname())
		if hostname == "" {
			return nil, nil, fmt.Errorf("invalid origin %q: host is required", origin)
		}
		portSuffix := ""
		if port := u.Port(); port != "" {
			if !validPort(port, false) {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid port", origin)
			}
			portNum, _ := strconv.Atoi(port)
			if !((scheme == "http" && portNum == 80) || (scheme == "https" && portNum == 443)) {
				portSuffix = ":" + strconv.Itoa(portNum)
			}
		}

		var canonicalHost string
		if strings.HasPrefix(u.Host, "[") {
			addr, err := netip.ParseAddr(hostname)
			if err != nil || !addr.Is6() || addr.Zone() != "" {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid IPv6 host", origin)
			}
			canonicalHost = "[" + addr.String() + "]"
		} else if addr, err := netip.ParseAddr(hostname); err == nil {
			if !addr.Is4() || addr.String() != hostname {
				return nil, nil, fmt.Errorf("invalid origin %q: IPv4 host must be canonical dotted-quad", origin)
			}
			canonicalHost = addr.String()
		} else {
			if strings.ContainsAny(hostname, "[]<>^|") || hasPunycodeLabel(hostname) {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid ASCII hostname", origin)
			}
			canonicalHost = hostname
		}

		canonical := scheme + "://" + canonicalHost + portSuffix
		if _, exists := set[canonical]; !exists {
			set[canonical] = struct{}{}
			ordered = append(ordered, canonical)
		}
	}
	return set, ordered, nil
}

func hasPunycodeLabel(host string) bool {
	for _, label := range strings.Split(host, ".") {
		if strings.HasPrefix(label, "xn--") {
			return true
		}
	}
	return false
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers, Access-Control-Request-Private-Network")

		if !ValidateLoopbackHost(r.Host) {
			s.writeError(w, http.StatusForbidden, "forbidden", "non-loopback Host header rejected")
			return
		}
		originValues := r.Header.Values("Origin")
		if len(originValues) > 1 {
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
			if !hasOrigin || !originAllowed {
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
			if len(pnaValues) > 1 || (len(pnaValues) == 1 && !strings.EqualFold(strings.TrimSpace(pnaValues[0]), "true")) {
				s.writeError(w, http.StatusForbidden, "forbidden", "invalid private network preflight header")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			if len(pnaValues) == 1 {
				w.Header().Set("Access-Control-Allow-Private-Network", "true")
			}
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		isHealthProbe := r.Method == http.MethodGet && r.URL.Path == "/v1/health"
		if !hasOrigin {
			if !isHealthProbe {
				s.writeError(w, http.StatusForbidden, "forbidden", "Origin header is required")
				return
			}
		} else {
			if !originAllowed {
				s.writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedPreflightMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodPost || method == http.MethodDelete
}

func areAllowedPreflightHeaders(values []string) bool {
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "", "authorization", "content-type":
			default:
				return false
			}
		}
	}
	return true
}

// secretRedactor scrubs configured sensitive values (CONTROLHUB_PERSONAL_TOKEN
// and CONTROLHUB_MCP_URL) using strings.NewReplacer.
type secretRedactor struct {
	replacer *strings.Replacer
	maxLen   int
}

func newSecretRedactor(secrets ...string) secretRedactor {
	seen := make(map[string]struct{}, len(secrets)*2)
	var patterns []string
	maxLen := 0
	add := func(pat string) {
		if pat == "" {
			return
		}
		if _, dup := seen[pat]; dup {
			return
		}
		seen[pat] = struct{}{}
		maxLen = max(maxLen, len(pat))
		patterns = append(patterns, pat)
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		add(secret)
		if b, err := json.Marshal(secret); err == nil && len(b) >= 2 {
			add(string(b[1 : len(b)-1]))
		}
	}
	if len(patterns) == 0 {
		return secretRedactor{}
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	pairs := make([]string, 0, len(patterns)*2)
	for _, pat := range patterns {
		pairs = append(pairs, pat, "[REDACTED]")
	}
	return secretRedactor{replacer: strings.NewReplacer(pairs...), maxLen: maxLen}
}

func (r secretRedactor) empty() bool { return r.replacer == nil }

func (r secretRedactor) scrubString(s string) string {
	if r.replacer == nil || s == "" {
		return s
	}
	return r.replacer.Replace(s)
}

func (r secretRedactor) scrubJSON(raw json.RawMessage) json.RawMessage {
	if r.replacer == nil || len(raw) == 0 {
		return raw
	}
	return json.RawMessage(r.replacer.Replace(string(raw)))
}

// streamRedactor redacts secrets split across chunk boundaries using a
// (maxSecretLen - 1) holdback window aligned to UTF-8 rune starts.
type streamRedactor struct {
	redactor secretRedactor
	streams  map[string]string
}

func newStreamRedactor(redactor secretRedactor) *streamRedactor {
	return &streamRedactor{redactor: redactor, streams: make(map[string]string)}
}

func (r *streamRedactor) Delta(key, chunk string) string {
	if r == nil || r.redactor.empty() || chunk == "" {
		return chunk
	}
	replaced := r.redactor.scrubString(r.streams[key] + chunk)
	hold := r.redactor.maxLen - 1
	if len(replaced) <= hold {
		r.streams[key] = replaced
		return ""
	}
	cut := len(replaced) - hold
	for cut > 0 && !utf8.RuneStart(replaced[cut]) {
		cut--
	}
	if cut == 0 {
		r.streams[key] = replaced
		return ""
	}
	r.streams[key] = strings.Clone(replaced[cut:])
	return replaced[:cut]
}

func (r *streamRedactor) Flush(key string) string {
	if r == nil {
		return ""
	}
	rem := r.streams[key]
	delete(r.streams, key)
	if rem == "" {
		return ""
	}
	return r.redactor.scrubString(rem)
}

type streamFlushEntry struct {
	Key  string
	Text string
}

func (r *streamRedactor) FlushPrefix(prefix string) []streamFlushEntry {
	if r == nil || len(r.streams) == 0 {
		return nil
	}
	var out []streamFlushEntry
	for key, rem := range r.streams {
		if strings.HasPrefix(key, prefix) {
			delete(r.streams, key)
			if text := r.redactor.scrubString(rem); text != "" {
				out = append(out, streamFlushEntry{Key: key, Text: text})
			}
		}
	}
	slices.SortFunc(out, func(a, b streamFlushEntry) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

func (r *streamRedactor) Reset() {
	if r != nil {
		clear(r.streams)
	}
}

func sanitizeLogValue(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return truncateText(strings.TrimSpace(b.String()), maxLen)
}
