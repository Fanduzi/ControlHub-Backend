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
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix = netip.MustParsePrefix("198.18.0.0/15")
	docV4A      = netip.MustParsePrefix("192.0.2.0/24")
	docV4B      = netip.MustParsePrefix("198.51.100.0/24")
	docV4C      = netip.MustParsePrefix("203.0.113.0/24")
	docV6       = netip.MustParsePrefix("2001:db8::/32")
)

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
	if !allowPrivate {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return "", fmt.Errorf("%w: local or internal hostnames are not permitted", ErrURLForbidden)
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if IsDisallowedAddr(addr) {
				return "", fmt.Errorf("%w: private, loopback, or link-local addresses are not permitted", ErrURLForbidden)
			}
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
// /services/... and Feishu/Lark /open-apis/bot/v2/hook/<token>) with masked
// tokens ("****abcd" or "****") so secret credentials never appear in API
// responses, audit trails, or logs.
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
	changed := false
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
	const feishuPrefix = "/open-apis/bot/v2/hook/"
	if strings.HasPrefix(path, feishuPrefix) {
		rest := strings.TrimPrefix(path, feishuPrefix)
		if rest != "" {
			segs := strings.Split(rest, "/")
			for i, seg := range segs {
				if seg != "" {
					segs[i] = maskQuerySecret(seg)
				}
			}
			return feishuPrefix + strings.Join(segs, "/"), true
		}
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	const slackPrefix = "/services/"
	if (lowerHost == "hooks.slack.com" || lowerHost == "hooks.slack-gov.com") && strings.HasPrefix(path, slackPrefix) {
		rest := strings.TrimPrefix(path, slackPrefix)
		if rest != "" {
			segs := strings.Split(rest, "/")
			lastNonEmpty := -1
			for i, seg := range segs {
				if seg != "" {
					lastNonEmpty = i
				}
			}
			if lastNonEmpty >= 0 {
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
				return slackPrefix + strings.Join(segs, "/"), true
			}
		}
	}
	return path, false
}

func maskQuerySecret(val string) string {
	runes := []rune(val)
	if len(runes) <= 4 {
		return "****"
	}
	return "****" + string(runes[len(runes)-4:])
}

// IsDisallowedAddr reports whether addr targets a non-public destination
// (loopback, private RFC1918/ULA, link-local, CGNAT, multicast, unspecified,
// or documentation/benchmark reserved space). IPv4-mapped IPv6 addresses are
// unmapped before evaluation so ::ffff:127.0.0.1 is properly rejected.
func IsDisallowedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() ||
		!addr.IsGlobalUnicast() {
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
	if !allowPrivate {
		dialer.Control = func(_ string, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: invalid dial target", ErrURLForbidden)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || IsDisallowedAddr(addr) {
				return fmt.Errorf("%w: resolved destination address is not publicly routable", ErrURLForbidden)
			}
			return nil
		}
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
