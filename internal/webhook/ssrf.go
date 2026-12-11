package webhook

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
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
// /open-apis/bot/v2/hook/<token>, and Discord /api/webhooks/<id>/<token>) with
// masked tokens ("****abcd" or "****") so secret credentials never appear in
// API responses, audit trails, or logs.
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
	changed := parsed.User != nil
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

func redactWebhookSecretPath(host, path string) (string, bool) {
	lowerPath := strings.ToLower(path)
	const feishuPrefix = "/open-apis/bot/v2/hook/"
	if strings.HasPrefix(lowerPath, feishuPrefix) {
		origPrefix := path[:len(feishuPrefix)]
		rest := path[len(feishuPrefix):]
		if masked, ok := maskAllPathSegments(rest, true); ok {
			return origPrefix + masked, true
		}
	}

	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "hooks.slack.com" || lowerHost == "hooks.slack-gov.com" {
		for _, prefix := range []string{"/services/", "/workflows/", "/triggers/"} {
			if strings.HasPrefix(lowerPath, prefix) {
				origPrefix := path[:len(prefix)]
				rest := path[len(prefix):]
				if masked, ok := maskTrailingPathSegments(rest); ok {
					return origPrefix + masked, true
				}
			}
		}
	}

	// Match standard Slack incoming webhook shape (/services/T.../B.../<secret>)
	// even when routed through an internal corporate proxy or local test server.
	const slackServicesPrefix = "/services/"
	if strings.HasPrefix(lowerPath, slackServicesPrefix) {
		origPrefix := path[:len(slackServicesPrefix)]
		rest := path[len(slackServicesPrefix):]
		segs := strings.Split(rest, "/")
		if isSlackServicesShape(segs) {
			if masked, ok := maskTrailingPathSegments(rest); ok {
				return origPrefix + masked, true
			}
		}
	}

	if lowerHost == "discord.com" || lowerHost == "discordapp.com" {
		const discordPrefix = "/api/webhooks/"
		if strings.HasPrefix(lowerPath, discordPrefix) {
			origPrefix := path[:len(discordPrefix)]
			rest := path[len(discordPrefix):]
			if masked, ok := maskTrailingPathSegments(rest); ok {
				return origPrefix + masked, true
			}
		}
	}
	return path, false
}

func isSlackServicesShape(segs []string) bool {
	nonEmpty := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg != "" {
			nonEmpty = append(nonEmpty, seg)
		}
	}
	if len(nonEmpty) < 3 {
		return false
	}
	return (strings.HasPrefix(nonEmpty[0], "T") || nonEmpty[0] == "****") &&
		(strings.HasPrefix(nonEmpty[1], "B") || nonEmpty[1] == "****")
}

func maskAllPathSegments(rest string, keepLastFour bool) (string, bool) {
	if rest == "" {
		return rest, false
	}
	segs := strings.Split(rest, "/")
	changed := false
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		if keepLastFour {
			segs[i] = maskQuerySecret(seg)
		} else {
			segs[i] = "****"
		}
		changed = true
	}
	return strings.Join(segs, "/"), changed
}

func maskTrailingPathSegments(rest string) (string, bool) {
	if rest == "" {
		return rest, false
	}
	segs := strings.Split(rest, "/")
	lastNonEmpty := -1
	for i, seg := range segs {
		if seg != "" {
			lastNonEmpty = i
		}
	}
	if lastNonEmpty < 0 {
		return rest, false
	}
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		if i == lastNonEmpty {
			segs[i] = maskQuerySecret(seg)
		} else {
			segs[i] = "****"
		}
	}
	return strings.Join(segs, "/"), true
}

func maskQuerySecret(val string) string {
	runes := []rune(val)
	if len(runes) <= 4 {
		return "****"
	}
	return "****" + string(runes[len(runes)-4:])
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
