package agentbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

type closeUnreadBodyKey struct{}

// eofTrackingBody wraps an HTTP/1 POST request body to record whether the
// handler drained the request body to io.EOF.
type eofTrackingBody struct {
	io.ReadCloser
	drained *atomic.Bool
}

func (b *eofTrackingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.drained.Store(true)
	}
	return n, err
}

// unreadBodyResponseGuard intercepts ANY HTTP/1 response (across all methods,
// including ServeMux redirects, 403/404/405 rejections, or GET/OPTIONS/DELETE
// requests carrying an unsolicited body) when the request body was not drained
// to EOF, setting Connection: close BEFORE WriteHeader and signaling
// securityMiddleware to expire the read deadline.
type unreadBodyResponseGuard struct {
	http.ResponseWriter
	bodyDrained *atomic.Bool
	closeUnread *atomic.Bool
	wroteHeader bool
}

func (g *unreadBodyResponseGuard) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *unreadBodyResponseGuard) WriteHeader(status int) {
	if !g.wroteHeader {
		g.wroteHeader = true
		if !g.bodyDrained.Load() {
			g.Header().Set("Connection", "close")
			g.closeUnread.Store(true)
		}
	}
	g.ResponseWriter.WriteHeader(status)
}

func (g *unreadBodyResponseGuard) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	return g.ResponseWriter.Write(p)
}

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
		if strings.Contains(origin, "%") {
			return nil, nil, fmt.Errorf("invalid origin %q: percent-encoding is forbidden", origin)
		}
		// Direct exact-origin grammar: scheme "://" authority, with zero path,
		// query, userinfo, fragment, backslash, whitespace, or control bytes.
		sepIdx := strings.Index(origin, "://")
		if sepIdx <= 0 {
			return nil, nil, fmt.Errorf("invalid origin %q: must be exact scheme://host[:port]", origin)
		}
		scheme := strings.ToLower(origin[:sepIdx])
		if scheme != "http" && scheme != "https" {
			return nil, nil, fmt.Errorf("invalid origin %q: scheme must be http or https", origin)
		}
		authority := origin[sepIdx+3:]
		if authority == "" {
			return nil, nil, fmt.Errorf("invalid origin %q: host is required", origin)
		}
		for i := 0; i < len(authority); i++ {
			b := authority[i]
			if b <= 0x20 || b >= 0x7f {
				return nil, nil, fmt.Errorf("invalid origin %q: hostname must be printable ASCII (use punycode xn--... for internationalized domains)", origin)
			}
			switch b {
			case '/', '?', '#', '@', '\\':
				return nil, nil, fmt.Errorf("invalid origin %q: must be exact scheme://host[:port] without path, query, userinfo, or fragment", origin)
			}
		}

		var rawHost, port string
		var isIPv6 bool
		if strings.HasPrefix(authority, "[") {
			closeIdx := strings.IndexByte(authority, ']')
			if closeIdx < 0 {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid IPv6 host", origin)
			}
			rawHost = authority[1:closeIdx]
			rest := authority[closeIdx+1:]
			if rest != "" {
				if rest[0] != ':' || len(rest) == 1 {
					return nil, nil, fmt.Errorf("invalid origin %q: invalid port", origin)
				}
				port = rest[1:]
			}
			isIPv6 = true
		} else {
			if strings.ContainsAny(authority, "[]") {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid host", origin)
			}
			if colonIdx := strings.LastIndexByte(authority, ':'); colonIdx >= 0 {
				if strings.IndexByte(authority, ':') != colonIdx {
					return nil, nil, fmt.Errorf("invalid origin %q: invalid IPv6 host", origin)
				}
				rawHost = authority[:colonIdx]
				port = authority[colonIdx+1:]
				if port == "" {
					return nil, nil, fmt.Errorf("invalid origin %q: invalid port", origin)
				}
			} else {
				rawHost = authority
			}
		}
		if rawHost == "" {
			return nil, nil, fmt.Errorf("invalid origin %q: host is required", origin)
		}

		portSuffix := ""
		if port != "" {
			if !validPort(port, false) {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid port", origin)
			}
			portNum, _ := strconv.Atoi(port)
			// Match WHATWG URL origin serialization by omitting default ports
			// (:80 for http, :443 for https) while preserving non-default ports.
			if !((scheme == "http" && portNum == 80) || (scheme == "https" && portNum == 443)) {
				portSuffix = ":" + strconv.Itoa(portNum)
			}
		}

		host := strings.ToLower(rawHost)
		if isIPv6 {
			addr, addrErr := netip.ParseAddr(host)
			if addrErr != nil || !addr.Is6() || addr.Zone() != "" {
				return nil, nil, fmt.Errorf("invalid origin %q: invalid IPv6 host", origin)
			}
			host = "[" + formatWHATWGIPv6(addr) + "]"
		} else if endsInIPv4Number(host) {
			// Per WHATWG URL §3.5.5, reject abbreviated, octal, hex, or integer
			// IPv4 forms (e.g. 127.1, 0177.0.0.1, 0x7f.1, 2130706433) so allowlist
			// entries always match canonical browser-serialized dotted-quad IPv4.
			// Per WHATWG §3.5.5, a single trailing dot on canonical dotted-quad IPv4
			// (e.g. 127.0.0.1.) is stripped to canonical dotted-quad (127.0.0.1).
			trimmedIPv4 := strings.TrimSuffix(host, ".")
			addr, addrErr := netip.ParseAddr(trimmedIPv4)
			if addrErr != nil || !addr.Is4() || addr.String() != trimmedIPv4 {
				return nil, nil, fmt.Errorf("invalid origin %q: IPv4 host must be canonical dotted-quad form", origin)
			}
			host = addr.String()
		} else if !isValidWHATWGASCIIDomain(host) {
			return nil, nil, fmt.Errorf("invalid origin %q: invalid ASCII domain hostname", origin)
		}
		canonical := scheme + "://" + host + portSuffix
		if _, exists := set[canonical]; !exists {
			set[canonical] = struct{}{}
			ordered = append(ordered, canonical)
		}
	}
	return set, ordered, nil
}

// endsInIPv4Number reports whether host ends in a decimal or 0x-hex numeric
// label per WHATWG URL Standard §3.5.5 ("ends in a number").
func endsInIPv4Number(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return false
		}
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if last == "" {
		return false
	}
	allDigits := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	if len(last) >= 2 && last[0] == '0' && (last[1] == 'x' || last[1] == 'X') {
		for i := 2; i < len(last); i++ {
			c := last[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	return false
}

// isForbiddenWHATWGHostByte reports whether b is a WHATWG URL Standard §3.5
// forbidden host/domain byte (controls/space, DEL, non-ASCII, and #/:<>?@[\]^|%).
func isForbiddenWHATWGHostByte(b byte) bool {
	if b <= 0x20 || b >= 0x7f {
		return true
	}
	switch b {
	case '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|', '%':
		return true
	default:
		return false
	}
}

// isValidWHATWGASCIIDomain validates a lowercase ASCII domain per WHATWG URL
// Standard §3.5.3 non-strict host parsing (beStrict=false): preserves trailing
// dots, empty labels, underscores '_', and labels/domains beyond DNS 63/253
// limits while rejecting WHATWG forbidden host code points and validating every
// xn-- Punycode label strictly per RFC 3492 + canonical round-trip.
func isValidWHATWGASCIIDomain(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		if isForbiddenWHATWGHostByte(host[i]) {
			return false
		}
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if strings.HasPrefix(label, "xn--") && !isValidPunycodeLabel(label) {
			return false
		}
	}
	return true
}

const (
	punyBase        = 36
	punyTMin        = 1
	punyTMax        = 26
	punySkew        = 38
	punyDamp        = 700
	punyInitialBias = 72
	punyInitialN    = 128
)

func punyAdapt(delta, numPoints int, firstTime bool) int {
	if firstTime {
		delta /= punyDamp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
	k := 0
	for delta > ((punyBase-punyTMin)*punyTMax)/2 {
		delta /= punyBase - punyTMin
		k += punyBase
	}
	return k + ((punyBase-punyTMin+1)*delta)/(delta+punySkew)
}

func punyDecodeDigit(b byte) (int, bool) {
	switch {
	case b >= 'a' && b <= 'z':
		return int(b - 'a'), true
	case b >= '0' && b <= '9':
		return int(b-'0') + 26, true
	default:
		return 0, false
	}
}

func punyEncodeDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + (d - 26))
}

// isValidPunycodeLabel validates a lowercase "xn--..." label via RFC 3492
// Bootstring decoding, verifying valid non-ASCII Unicode output (rejecting
// control/space/forbidden/noncharacter/non-lowercase runes such as U+0080 from
// "xn--a") and canonical RFC 3492 re-encoding round-trip.
func isValidPunycodeLabel(label string) bool {
	encoded := strings.TrimPrefix(label, "xn--")
	if encoded == "" {
		return false
	}
	b := strings.LastIndexByte(encoded, '-')
	var out []rune
	idx := 0
	if b >= 0 {
		if b == 0 {
			return false
		}
		out = make([]rune, 0, b+8)
		for i := 0; i < b; i++ {
			if encoded[i] >= 0x80 {
				return false
			}
			out = append(out, rune(encoded[i]))
		}
		idx = b + 1
		if idx >= len(encoded) {
			return false
		}
	}

	n := punyInitialN
	i := 0
	bias := punyInitialBias
	inserted := false
	for idx < len(encoded) {
		oldi := i
		w := 1
		for k := punyBase; ; k += punyBase {
			if idx >= len(encoded) {
				return false
			}
			d, ok := punyDecodeDigit(encoded[idx])
			if !ok {
				return false
			}
			idx++
			if d > (math.MaxInt32-i)/w {
				return false
			}
			i += d * w
			t := k - bias
			if t < punyTMin {
				t = punyTMin
			} else if t > punyTMax {
				t = punyTMax
			}
			if d < t {
				break
			}
			if w > math.MaxInt32/(punyBase-t) {
				return false
			}
			w *= punyBase - t
		}
		outLen := len(out) + 1
		bias = punyAdapt(i-oldi, outLen, oldi == 0)
		if i/outLen > math.MaxInt32-n {
			return false
		}
		n += i / outLen
		i %= outLen
		r := rune(n)
		if n < punyInitialN || n > utf8.MaxRune || !utf8.ValidRune(r) {
			return false
		}
		out = append(out, 0)
		copy(out[i+1:], out[i:])
		out[i] = r
		inserted = true
		i++
	}
	if !inserted {
		return false
	}
	for _, r := range out {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Co, r) || unicode.Is(unicode.Z, r) {
			return false
		}
		if (r >= 0xFDD0 && r <= 0xFDEF) || (r&0xFFFE == 0xFFFE) {
			return false
		}
		if r < 0x80 {
			if isForbiddenWHATWGHostByte(byte(r)) || r == '.' || (r >= 'A' && r <= 'Z') {
				return false
			}
		} else if unicode.ToLower(r) != r {
			return false
		}
	}
	reencoded, ok := punycodeEncode(out)
	return ok && reencoded == encoded
}

func punycodeEncode(runes []rune) (string, bool) {
	var out strings.Builder
	basic := 0
	for _, r := range runes {
		if r < 0x80 {
			out.WriteByte(byte(r))
			basic++
		}
	}
	h := basic
	if basic > 0 {
		out.WriteByte('-')
	}
	n := punyInitialN
	delta := 0
	bias := punyInitialBias
	for h < len(runes) {
		m := math.MaxInt32
		for _, r := range runes {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if m-n > (math.MaxInt32-delta)/(h+1) {
			return "", false
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range runes {
			if int(r) < n {
				delta++
				if delta < 0 {
					return "", false
				}
			} else if int(r) == n {
				q := delta
				for k := punyBase; ; k += punyBase {
					t := k - bias
					if t < punyTMin {
						t = punyTMin
					} else if t > punyTMax {
						t = punyTMax
					}
					if q < t {
						break
					}
					out.WriteByte(punyEncodeDigit(t + (q-t)%(punyBase-t)))
					q = (q - t) / (punyBase - t)
				}
				out.WriteByte(punyEncodeDigit(q))
				bias = punyAdapt(delta, h+1, h == basic)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return out.String(), true
}

// formatWHATWGIPv6 serializes an IPv6 address strictly per WHATWG URL Standard
// §3.5.4 (8 lowercase 16-bit hex pieces with the longest >1 zero run compressed
// to "::", never emitting dotted IPv4-mapped notation like "::ffff:192.0.2.1").
func formatWHATWGIPv6(addr netip.Addr) string {
	raw := addr.As16()
	var pieces [8]uint16
	for i := 0; i < 8; i++ {
		pieces[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	compressStart := -1
	compressLen := 0
	for i := 0; i < 8; {
		if pieces[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && pieces[j] == 0 {
			j++
		}
		if runLen := j - i; runLen > 1 && runLen > compressLen {
			compressStart = i
			compressLen = runLen
		}
		i = j
	}
	var b strings.Builder
	for i := 0; i < 8; {
		if i == compressStart {
			b.WriteString("::")
			i += compressLen
			continue
		}
		b.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
		if i < 7 && i+1 != compressStart {
			b.WriteByte(':')
		}
		i++
	}
	return b.String()
}

// securityMiddleware enforces DNS-rebinding Host validation, strict Origin
// allowlisting, CORS headers, and Chromium Private Network Access (PNA) preflight.
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers, Access-Control-Request-Private-Network")

		// Arm a bounded read deadline and unread-body guard at entry for EVERY
		// POST request AND any HTTP/1 request carrying a body (Content-Length != 0
		// or Transfer-Encoding set, across GET/OPTIONS/DELETE/POST/etc.) so early
		// rejections, redirects, or unhandled bodies never hang draining a stalled
		// HTTP/1 body. Normal bodyless SSE GET streams stay unaffected.
		hasPossibleHTTP1Body := r.ProtoMajor == 1 && r.Body != nil && r.Body != http.NoBody && (r.ContentLength != 0 || len(r.TransferEncoding) > 0)
		if r.Method == http.MethodPost || hasPossibleHTTP1Body {
			var closeUnread atomic.Bool
			var bodyDrained atomic.Bool
			r = r.WithContext(context.WithValue(r.Context(), closeUnreadBodyKey{}, &closeUnread))
			if r.ProtoMajor == 1 {
				if !hasPossibleHTTP1Body {
					bodyDrained.Store(true)
				} else {
					r.Body = &eofTrackingBody{
						ReadCloser: r.Body,
						drained:    &bodyDrained,
					}
				}
				w = &unreadBodyResponseGuard{
					ResponseWriter: w,
					bodyDrained:    &bodyDrained,
					closeUnread:    &closeUnread,
				}
			}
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
				if closeUnread.Load() || (hasPossibleHTTP1Body && !bodyDrained.Load()) {
					// Expire the read deadline immediately so net/http's post-handler
					// finishRequest -> reqBody.Close() never blocks draining an unread
					// HTTP/1 body on a connection marked Connection: close.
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

// secretRedactor scrubs configured sensitive values (CONTROLHUB_PERSONAL_TOKEN
// and CONTROLHUB_MCP_URL) from outgoing HTTP messages, SSE payloads, and child
// stderr so credentials and private upstream URLs never leak.
type secretRedactor struct {
	patterns []string // unique raw & JSON-escaped forms sorted longest-first
	maxLen   int
}

func newSecretRedactor(secrets ...string) secretRedactor {
	seen := make(map[string]struct{}, len(secrets)*2)
	patterns := make([]string, 0, len(secrets)*2)
	maxLen := 0
	addPattern := func(pat string) {
		if pat == "" {
			return
		}
		if _, dup := seen[pat]; dup {
			return
		}
		seen[pat] = struct{}{}
		if len(pat) > maxLen {
			maxLen = len(pat)
		}
		patterns = append(patterns, pat)
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		addPattern(secret)
		if b, err := json.Marshal(secret); err == nil && len(b) >= 2 {
			addPattern(string(b[1 : len(b)-1]))
		}
	}
	// Sort longest-first so longest matches win and overlapping prefix checks can stop early.
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	return secretRedactor{
		patterns: patterns,
		maxLen:   maxLen,
	}
}

func (r secretRedactor) empty() bool {
	return len(r.patterns) == 0
}

// scanStream scans raw unredacted bytes left-to-right and commits longest-match
// redactions only when no longer registered secret could start at or overlap
// the candidate position with future bytes. When final is false, any trailing
// prefix of a registered secret or incomplete UTF-8 rune is held in remainder.
func (r secretRedactor) scanStream(buf string, final bool) (emit string, remainder string) {
	if len(r.patterns) == 0 || buf == "" {
		if final || buf == "" {
			return buf, ""
		}
		safeEnd := trimIncompleteTrailingUTF8(buf)
		return buf[:safeEnd], buf[safeEnd:]
	}

	var out strings.Builder
	pos := 0
	for pos < len(buf) {
		rem := buf[pos:]
		// 1. If future bytes may arrive and rem is a proper prefix of ANY pattern,
		//    hold back everything from pos so a shorter match never eagerly breaks
		//    a longer secret spanning across chunks.
		if !final {
			needMore := false
			for _, pat := range r.patterns {
				if len(rem) < len(pat) && strings.HasPrefix(pat, rem) {
					needMore = true
					break
				}
			}
			if needMore {
				return out.String(), buf[pos:]
			}
		}

		// 2. Find the longest pattern matching at pos (patterns are sorted longest-first).
		matchedLen := 0
		for _, pat := range r.patterns {
			if len(rem) >= len(pat) && strings.HasPrefix(rem, pat) {
				matchedLen = len(pat)
				break
			}
		}

		if matchedLen > 0 {
			// Check whether a strictly LONGER pattern starting inside (pos, pos+matchedLen)
			// either already matches or could still complete with future bytes.
			deferForLonger := false
			longerAlreadyMatches := false
			for k := pos + 1; k < pos+matchedLen; k++ {
				sub := buf[k:]
				for _, pat := range r.patterns {
					if len(pat) <= matchedLen {
						break
					}
					if len(sub) >= len(pat) && strings.HasPrefix(sub, pat) {
						longerAlreadyMatches = true
						break
					}
					if !final && len(sub) < len(pat) && strings.HasPrefix(pat, sub) {
						deferForLonger = true
						break
					}
				}
				if deferForLonger || longerAlreadyMatches {
					break
				}
			}
			if deferForLonger {
				return out.String(), buf[pos:]
			}
			if !longerAlreadyMatches {
				out.WriteString("[REDACTED]")
				pos += matchedLen
				continue
			}
		}

		// 3. No committed redaction at pos: emit one UTF-8 rune, holding back any
		//    incomplete multi-byte rune at the buffer end when !final.
		if !final && !utf8.FullRuneInString(rem) {
			return out.String(), buf[pos:]
		}
		_, size := utf8.DecodeRuneInString(rem)
		if size <= 0 {
			size = 1
		}
		out.WriteString(rem[:size])
		pos += size
	}
	return out.String(), ""
}

func trimIncompleteTrailingUTF8(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	// Walk back at most utf8.UTFMax-1 bytes to find the start of the last rune.
	start := n - 1
	for start > 0 && n-start < utf8.UTFMax && !utf8.RuneStart(s[start]) {
		start--
	}
	if utf8.FullRuneInString(s[start:]) {
		return n
	}
	return start
}

func (r secretRedactor) scrubString(s string) string {
	if len(r.patterns) == 0 || s == "" {
		return s
	}
	out, _ := r.scanStream(s, true)
	return out
}

func (r secretRedactor) scrubJSON(raw json.RawMessage) json.RawMessage {
	if len(r.patterns) == 0 || len(raw) == 0 {
		return raw
	}
	out, _ := r.scanStream(string(raw), true)
	return json.RawMessage(out)
}
