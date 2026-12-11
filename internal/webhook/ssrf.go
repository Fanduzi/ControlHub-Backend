package webhook

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	stdpath "path"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	MaxWebhookURLLen = 512
	wecomWebhookHost = "qyapi.weixin.qq.com"
	wecomWebhookPath = "/cgi-bin/webhook/send"
)

var (
	// ErrURLInvalid indicates a syntactically invalid webhook URL.
	ErrURLInvalid = errors.New("webhook url is invalid")
	// ErrURLForbidden indicates an SSRF-disallowed scheme or non-public destination.
	ErrURLForbidden = errors.New("webhook url is forbidden by SSRF policy")
)

var (
	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	docV4A         = netip.MustParsePrefix("192.0.2.0/24")
	docV4B         = netip.MustParsePrefix("198.51.100.0/24")
	docV4C         = netip.MustParsePrefix("203.0.113.0/24")
	docV6          = netip.MustParsePrefix("2001:db8::/32")
	thisNetworkV4  = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4     = netip.MustParsePrefix("240.0.0.0/4")
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	discardV6      = netip.MustParsePrefix("100::/64")
	sixToFourV6    = netip.MustParsePrefix("2002::/16")
	teredoV6       = netip.MustParsePrefix("2001::/32")

	awsIPv6IMDS          = netip.MustParseAddr("fd00:ec2::254")
	alibabaCloudMetadata = netip.MustParseAddr("100.100.100.200")
	ipv4Broadcast        = netip.MustParseAddr("255.255.255.255")

	deniedMetadataExactHostnames = map[string]struct{}{
		"localhost":                  {},
		"metadata.google.internal":   {},
		"metadata.goog":              {},
		"metadata.tencentyun.com":    {},
		"metadata.azure.internal":    {},
		"instance-data":              {},
		"instance-data.ec2.internal": {},
	}
	deniedMetadataHostnameSuffixes = []string{
		".localhost",
		".metadata.google.internal",
		".metadata.goog",
		".metadata.tencentyun.com",
	}
)

// isCloudMetadataHostname reports whether host matches a cloud instance
// metadata hostname (unconditionally forbidden even when allowPrivate=true).
func isCloudMetadataHostname(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" || normalized == "localhost" || strings.HasSuffix(normalized, ".localhost") {
		return false
	}
	return IsDeniedMetadataHostname(normalized)
}

// IsDeniedMetadataHostname reports whether host targets loopback or a known
// cloud instance metadata hostname.
func IsDeniedMetadataHostname(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" {
		return true
	}
	if _, denied := deniedMetadataExactHostnames[normalized]; denied {
		return true
	}
	for _, suffix := range deniedMetadataHostnameSuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

// ValidateURL checks syntax, length, absence of embedded credentials/fragments,
// and SSRF rules (HTTPS required and no private/loopback/link-local literal IPs
// or localhost hostnames unless allowPrivate is explicitly enabled in
// nonproduction).
func ValidateURL(raw string, allowPrivate bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxWebhookURLLen || !utf8.ValidString(trimmed) {
		return "", fmt.Errorf("%w: url is required and must be at most %d bytes", ErrURLInvalid, MaxWebhookURLLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: url must not contain control characters", ErrURLInvalid)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: url must be a valid absolute URL", ErrURLInvalid)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w: url must not contain embedded userinfo", ErrURLInvalid)
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("%w: url must not contain a fragment", ErrURLInvalid)
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !allowPrivate {
			return "", fmt.Errorf("%w: webhook url must use https", ErrURLForbidden)
		}
	default:
		return "", fmt.Errorf("%w: webhook url scheme must be https", ErrURLForbidden)
	}

	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if strings.Contains(host, "%") {
		return "", fmt.Errorf("%w: zoned IPv6 addresses are not permitted", ErrURLForbidden)
	}
	if isCloudMetadataHostname(host) {
		return "", fmt.Errorf("%w: cloud metadata hostnames are not permitted", ErrURLForbidden)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !allowPrivate {
			if IsDisallowedAddr(addr) {
				return "", fmt.Errorf("%w: private, loopback, or link-local addresses are not permitted", ErrURLForbidden)
			}
		} else if !(addr.IsLoopback() && addr.Zone() == "") && IsAlwaysDeniedInternalAddr(addr) {
			return "", fmt.Errorf("%w: metadata, NAT64, or reserved addresses are not permitted", ErrURLForbidden)
		}
	}
	if !allowPrivate {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || IsDeniedMetadataHostname(host) {
			return "", fmt.Errorf("%w: local or internal hostnames are not permitted", ErrURLForbidden)
		}
	}

	parsed.Scheme = scheme
	return parsed.String(), nil
}

// ValidateURLForFormat runs SSRF validation and additionally pins WeCom robot
// webhooks to https://qyapi.weixin.qq.com/cgi-bin/webhook/send unless
// allowPrivate is enabled in non-production environments.
func ValidateURLForFormat(raw, format string, allowPrivate bool) (string, error) {
	normalized, err := ValidateURL(raw, allowPrivate)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(format), model.WebhookPayloadFormatWeCom) && !allowPrivate {
		parsed, err := url.Parse(normalized)
		if err != nil {
			return "", fmt.Errorf("%w: invalid wecom webhook url", ErrURLInvalid)
		}
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		port := parsed.Port()
		if strings.ToLower(parsed.Scheme) != "https" ||
			host != wecomWebhookHost ||
			(port != "" && port != "443") ||
			parsed.Path != wecomWebhookPath {
			return "", fmt.Errorf("%w: wecom webhooks must target https://qyapi.weixin.qq.com/cgi-bin/webhook/send", ErrURLForbidden)
		}
	}
	return normalized, nil
}

// RedactURL replaces secret query parameter values (such as WeCom ?key=... or
// DingTalk ?access_token=...) and known path-embedded webhook tokens (Slack
// /services/..., /workflows/..., /triggers/..., Feishu/Lark
// /open-apis/bot/v2/hook/<token>, and Discord /api[/v<N>]/webhooks/<id>/<token>,
// including official subdomains, non-normalized paths, and proxy prefixes) with
// URL-safe masked tokens ("****abcd" or "****") so secret credentials never
// appear in API responses, audit trails, or logs. RedactURL is strictly
// idempotent: RedactURL(RedactURL(u)) == RedactURL(u).
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return trimmed
	}
	redactedPath := parsed.EscapedPath()
	changed := parsed.User != nil || parsed.Fragment != ""
	if nextPath, ok := redactWebhookSecretPath(parsed.Hostname(), parsed.Path); ok {
		redactedPath = nextPath
		changed = true
	}
	if parsed.RawQuery != "" {
		parts := strings.Split(parsed.RawQuery, "&")
		redactedParts := make([]string, 0, len(parts))
		for _, part := range parts {
			if part == "" {
				continue
			}
			k, v, hasEq := strings.Cut(part, "=")
			if !hasEq {
				redactedParts = append(redactedParts, k)
				continue
			}
			decodedVal, err := url.QueryUnescape(v)
			if err != nil {
				decodedVal = v
			}
			redactedParts = append(redactedParts, k+"="+maskQuerySecret(decodedVal))
		}
		parsed.RawQuery = strings.Join(redactedParts, "&")
		changed = true
	}
	if !changed {
		return trimmed
	}
	var out strings.Builder
	out.WriteString(parsed.Scheme)
	out.WriteString("://")
	out.WriteString(parsed.Host)
	out.WriteString(redactedPath)
	if parsed.RawQuery != "" {
		out.WriteByte('?')
		out.WriteString(parsed.RawQuery)
	}
	return out.String()
}

func redactWebhookSecretPath(host, rawPath string) (string, bool) {
	if rawPath == "" {
		return rawPath, false
	}
	clean := stdpath.Clean("/" + rawPath)
	if clean == "/" {
		return rawPath, false
	}
	segs := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	lowerSegs := make([]string, len(segs))
	for i, seg := range segs {
		lowerSegs[i] = strings.ToLower(seg)
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))

	// 1. Feishu / Lark webhook path (/open-apis/bot/v2/hook/<token>) at any
	// segment boundary (covers official hosts, double-slashes, dot-segments,
	// and reverse-proxy path prefixes).
	for i := 0; i+4 < len(segs); i++ {
		if lowerSegs[i] == "open-apis" && lowerSegs[i+1] == "bot" && lowerSegs[i+2] == "v2" && lowerSegs[i+3] == "hook" {
			masked := make([]string, len(segs))
			copy(masked, segs)
			for j := i + 4; j < len(masked); j++ {
				masked[j] = maskQuerySecret(masked[j])
			}
			return "/" + strings.Join(masked, "/"), true
		}
	}

	// 2. Slack official incoming webhooks (/services/..., /workflows/..., /triggers/...).
	if lowerHost == "hooks.slack.com" || lowerHost == "hooks.slack-gov.com" {
		for i := 0; i+1 < len(segs); i++ {
			if lowerSegs[i] == "services" || lowerSegs[i] == "workflows" || lowerSegs[i] == "triggers" {
				return maskTrailingSlice(segs, i+1), true
			}
		}
	}

	// 3. Standard Slack incoming webhook shape (/services/T.../B.../<secret> or
	// Enterprise Grid /services/E.../T.../B.../<secret>) at any segment boundary,
	// covering corporate reverse proxies and local test servers.
	for i := 0; i+3 < len(segs); i++ {
		if lowerSegs[i] == "services" && isSlackServicesShape(segs[i+1:]) {
			return maskTrailingSlice(segs, i+1), true
		}
	}

	// 4. Discord webhooks (/api/webhooks/<id>/<token> and versioned
	// /api/v<N>/webhooks/<id>/<token>, including official subdomains and
	// optional trailing /slack or /github compatibility suffixes, plus proxied
	// paths bearing a numeric Discord snowflake ID).
	discordHost := isDiscordHost(lowerHost)
	for i := 0; i+2 < len(segs); i++ {
		if lowerSegs[i] != "api" {
			continue
		}
		tailIdx := -1
		if lowerSegs[i+1] == "webhooks" && i+2 < len(segs) {
			tailIdx = i + 2
		} else if i+3 < len(segs) && isAPIVersionSegment(lowerSegs[i+1]) && lowerSegs[i+2] == "webhooks" {
			tailIdx = i + 3
		}
		if tailIdx < 0 {
			continue
		}
		tail := segs[tailIdx:]
		if !discordHost && (len(tail) < 2 || (!isDiscordSnowflakeID(tail[0]) && tail[0] != "****")) {
			continue
		}
		masked := make([]string, len(segs))
		copy(masked, segs)
		masked[tailIdx] = "****"
		if tailIdx+1 < len(masked) {
			masked[tailIdx+1] = maskQuerySecret(masked[tailIdx+1])
		}
		for j := tailIdx + 2; j < len(masked); j++ {
			if j == tailIdx+2 && j == len(masked)-1 && (lowerSegs[j] == "slack" || lowerSegs[j] == "github") {
				continue
			}
			masked[j] = "****"
		}
		return "/" + strings.Join(masked, "/"), true
	}

	return rawPath, false
}

func isDiscordHost(lowerHost string) bool {
	return lowerHost == "discord.com" ||
		lowerHost == "discordapp.com" ||
		strings.HasSuffix(lowerHost, ".discord.com") ||
		strings.HasSuffix(lowerHost, ".discordapp.com")
}

func isAPIVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func isDiscordSnowflakeID(seg string) bool {
	if len(seg) < 15 || len(seg) > 22 {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func isSlackServicesShape(tail []string) bool {
	if len(tail) < 3 {
		return false
	}
	return isSlackIDSegment(tail[0], 'T', 'E') && isSlackIDSegment(tail[1], 'B', 'T')
}

func isSlackIDSegment(seg string, prefixes ...byte) bool {
	if seg == "****" {
		return true
	}
	if len(seg) < 3 {
		return false
	}
	matchedPrefix := false
	for _, p := range prefixes {
		if seg[0] == p {
			matchedPrefix = true
			break
		}
	}
	if !matchedPrefix {
		return false
	}
	for i := 1; i < len(seg); i++ {
		ch := seg[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
			return false
		}
	}
	return true
}

func maskTrailingSlice(segs []string, startIdx int) string {
	masked := make([]string, len(segs))
	copy(masked, segs)
	lastIdx := len(masked) - 1
	for i := startIdx; i < len(masked); i++ {
		if i == lastIdx {
			masked[i] = maskQuerySecret(masked[i])
		} else {
			masked[i] = "****"
		}
	}
	return "/" + strings.Join(masked, "/")
}

func maskQuerySecret(val string) string {
	runes := []rune(val)
	if len(runes) <= 4 {
		return "****"
	}
	tail := runes[len(runes)-4:]
	var b strings.Builder
	b.Grow(8)
	b.WriteString("****")
	hasSafeChar := false
	for _, r := range tail {
		if isURLSafeMaskRune(r) {
			b.WriteRune(r)
			if r != '*' {
				hasSafeChar = true
			}
		} else {
			b.WriteByte('*')
		}
	}
	if !hasSafeChar {
		return "****"
	}
	return b.String()
}

func isURLSafeMaskRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' || r == '_' || r == '.' || r == '*'
}

// IsAlwaysDeniedInternalAddr reports whether addr is unconditionally forbidden
// even for internal cluster or infrastructure endpoints (e.g. k8s_api targets
// or health probes that legitimately use RFC1918 cluster IPs). It rejects:
//   - invalid or zoned IPv6 addresses (e.g. fd00:ec2::254%eth0)
//   - loopback, link-local unicast/multicast, multicast, interface-local multicast, unspecified
//   - AWS IPv6 IMDS (fd00:ec2::254), Alibaba Cloud metadata (100.100.100.200), broadcast
//   - NAT64 well-known (64:ff9b::/96) & local-use (64:ff9b:1::/48) + embedded IPv4
//   - 0.0.0.0/8, 240.0.0.0/4, 100::/64, 2002::/16 (6to4), 2001::/32 (Teredo)
func IsAlwaysDeniedInternalAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr == awsIPv6IMDS || addr == alibabaCloudMetadata || addr == ipv4Broadcast {
		return true
	}
	if nat64WellKnown.Contains(addr) || nat64LocalUse.Contains(addr) {
		// Unconditionally block NAT64 prefixes (and defensively inspect embedded IPv4).
		if addr.Is6() {
			raw := addr.As16()
			embeddedV4 := netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]})
			if embeddedV4.IsValid() {
				_ = embeddedV4
			}
		}
		return true
	}
	if thisNetworkV4.Contains(addr) ||
		reservedV4.Contains(addr) ||
		discardV6.Contains(addr) ||
		sixToFourV6.Contains(addr) ||
		teredoV6.Contains(addr) {
		return true
	}
	return false
}

// IsDisallowedAddr reports whether addr targets a non-public destination
// (loopback, private RFC1918/ULA, link-local, CGNAT, multicast, unspecified,
// NAT64/6to4/Teredo/zoned-IPv6, or documentation/benchmark reserved space).
// Zoned IPv6 addresses are rejected and IPv4-mapped IPv6 addresses are unmapped
// before evaluation so ::ffff:127.0.0.1, 64:ff9b::169.254.169.254, and
// fd00:ec2::254%eth0 are all properly rejected ([W1-P0-8], [W1-P0-12]).
func IsDisallowedAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if IsAlwaysDeniedInternalAddr(addr) {
		return true
	}
	if addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return true
	}
	if cgnatPrefix.Contains(addr) ||
		benchPrefix.Contains(addr) ||
		docV4A.Contains(addr) ||
		docV4B.Contains(addr) ||
		docV4C.Contains(addr) ||
		docV6.Contains(addr) {
		return true
	}
	return false
}

// NewSafeHTTPClient constructs an HTTP client that enforces dial-time IP
// validation via net.Dialer.Control (blocking DNS rebinding) and disables HTTP
// redirects completely.
func NewSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 15 * time.Second,
	}
	dialer.Control = func(_ string, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("%w: invalid dial target", ErrURLForbidden)
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return fmt.Errorf("%w: invalid dial target address", ErrURLForbidden)
		}
		if !allowPrivate {
			if IsDisallowedAddr(addr) {
				return fmt.Errorf("%w: resolved destination address is not publicly routable", ErrURLForbidden)
			}
			return nil
		}
		if !(addr.IsLoopback() && addr.Zone() == "") && IsAlwaysDeniedInternalAddr(addr) {
			return fmt.Errorf("%w: resolved destination address is forbidden", ErrURLForbidden)
		}
		return nil
	}
	transport := &http.Transport{
		Proxy:                 nil, // Never silently route through an unvalidated proxy.
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
