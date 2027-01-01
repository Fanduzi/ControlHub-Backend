// Package service provides the optional stateless SSRF-guarded AI chat proxy
// for browser Custom API Key mode (CORS relay). Credentials, prompts, and
// responses are never logged or persisted.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/version"
)

const (
	aiProxyDefaultTimeout            = 60 * time.Second
	aiProxyDialTimeout               = 15 * time.Second
	aiProxyMaxResponseBytes          = 2 * 1024 * 1024 // 2 MiB
	aiProxyMaxBaseURLLen             = 512
	aiProxyMaxAPIKeyLen              = 512
	aiProxyMaxModelLen               = 128
	aiProxyMaxMessages               = 64
	aiProxyMaxTokensCap              = 32768
	aiProxyDefaultAnthropicMaxTokens = 2048
	aiProxyAnthropicVersion          = "2023-06-01"
)

var aiProxyUserAgent = version.UserAgent("ControlHub-AI-Proxy")

var (
	// ErrAIProxySSRFBlocked indicates baseUrl or its resolved IP was blocked by SSRF policy.
	ErrAIProxySSRFBlocked = errors.New("AI proxy target URL is blocked by SSRF policy")
	// ErrAIProxyAuthFailed indicates the upstream AI provider rejected the supplied API key (401/403).
	ErrAIProxyAuthFailed = errors.New("upstream AI provider rejected the API key")
	// ErrAIProxyUpstreamError indicates an upstream network, timeout, protocol, or HTTP error.
	ErrAIProxyUpstreamError = errors.New("upstream AI provider request failed")
)

var (
	aiProxyAWSIPv6IMDS       = netip.MustParseAddr("fd00:ec2::254")
	aiProxyAlibabaMetadata   = netip.MustParseAddr("100.100.100.200")
	aiProxyIPv4Broadcast     = netip.MustParseAddr("255.255.255.255")
	aiProxyNAT64WellKnown    = netip.MustParsePrefix("64:ff9b::/96")
	aiProxyNAT64LocalUse     = netip.MustParsePrefix("64:ff9b:1::/48")
	aiProxyThisNetworkV4     = netip.MustParsePrefix("0.0.0.0/8")
	aiProxyReservedV4        = netip.MustParsePrefix("240.0.0.0/4")
	aiProxyRelay6to4V4       = netip.MustParsePrefix("192.88.99.0/24")
	aiProxyDiscardV6         = netip.MustParsePrefix("100::/64")
	aiProxySixToFourV6       = netip.MustParsePrefix("2002::/16")
	aiProxyTeredoV6          = netip.MustParsePrefix("2001::/32")
	aiProxySiteLocalV6       = netip.MustParsePrefix("fec0::/10")
	aiProxyIPv4CompatV6      = netip.MustParsePrefix("::/96")
	aiProxySIITTranslatedV6  = netip.MustParsePrefix("::ffff:0:0:0/96")
	aiProxyMetadataHostExact = map[string]struct{}{
		"metadata.google.internal":   {},
		"metadata.goog":              {},
		"metadata.tencentyun.com":    {},
		"metadata.azure.internal":    {},
		"instance-data":              {},
		"instance-data.ec2.internal": {},
	}
	aiProxyMetadataHostSuffix = []string{
		".metadata.google.internal",
		".metadata.goog",
		".metadata.tencentyun.com",
	}
)

// AIProxyAllowEntry represents one operator-configured allowlist rule from
// CONTROLHUB_AI_PROXY_ALLOWLIST (exact origin, host:port, or hostname/IP).
type AIProxyAllowEntry struct {
	Scheme string // "", "http", or "https"
	Host   string // lowercase hostname or canonical IP
	Port   string // "" (any port) or numeric port string
}

// ParseAIProxyAllowlistEntry parses and validates one CONTROLHUB_AI_PROXY_ALLOWLIST entry.
// Cloud metadata hostnames and link-local/metadata IP literals are always rejected.
func ParseAIProxyAllowlistEntry(raw string) (AIProxyAllowEntry, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 256 || strings.ContainsAny(trimmed, " \t\r\n") || hasControlChar(trimmed) {
		return AIProxyAllowEntry{}, fmt.Errorf("%w: invalid AI proxy allowlist entry", ErrValidationFailed)
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return AIProxyAllowEntry{}, fmt.Errorf("%w: allowlist URL entry must be exact http(s)://host[:port]", ErrValidationFailed)
		}
		host, err := normalizeAllowlistHost(u.Hostname())
		if err != nil {
			return AIProxyAllowEntry{}, err
		}
		port := u.Port()
		if port == "" {
			if u.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		} else if err := validatePortString(port); err != nil {
			return AIProxyAllowEntry{}, err
		}
		return AIProxyAllowEntry{Scheme: u.Scheme, Host: host, Port: port}, nil
	}

	// Support host:port, [ipv6]:port, bare IP, or bare hostname.
	var hostRaw, port string
	if strings.HasPrefix(trimmed, "[") {
		h, p, err := net.SplitHostPort(trimmed)
		if err != nil {
			// Try bracketed bare IPv6 without port
			if strings.HasSuffix(trimmed, "]") {
				hostRaw = strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
			} else {
				return AIProxyAllowEntry{}, fmt.Errorf("%w: invalid bracketed IPv6 allowlist entry", ErrValidationFailed)
			}
		} else {
			hostRaw, port = h, p
		}
	} else if addr, err := netip.ParseAddr(trimmed); err == nil {
		hostRaw = addr.String()
	} else if h, p, err := net.SplitHostPort(trimmed); err == nil {
		hostRaw, port = h, p
	} else {
		hostRaw = trimmed
	}

	host, err := normalizeAllowlistHost(hostRaw)
	if err != nil {
		return AIProxyAllowEntry{}, err
	}
	if port != "" {
		if err := validatePortString(port); err != nil {
			return AIProxyAllowEntry{}, err
		}
	}
	return AIProxyAllowEntry{Host: host, Port: port}, nil
}

func normalizeAllowlistHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if host == "" || strings.ContainsAny(host, " \t\r\n/@\\") {
		return "", fmt.Errorf("%w: invalid allowlist host", ErrValidationFailed)
	}
	if isCloudMetadataHostname(host) {
		return "", fmt.Errorf("%w: cloud metadata hostnames cannot be allowlisted", ErrValidationFailed)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := validateAllowlistedAddr(addr); err != nil {
			return "", fmt.Errorf("%w: restricted metadata or link-local IP cannot be allowlisted", ErrValidationFailed)
		}
		return addr.WithZone("").Unmap().String(), nil
	}
	return host, nil
}

func validatePortString(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("%w: invalid port in allowlist entry", ErrValidationFailed)
	}
	return nil
}

func (e AIProxyAllowEntry) matches(scheme, host, effectivePort string) bool {
	if e.Scheme != "" && e.Scheme != scheme {
		return false
	}
	if e.Host != host {
		return false
	}
	if e.Port != "" && e.Port != effectivePort {
		return false
	}
	return true
}

// AIProxyService executes stateless, SSRF-guarded OpenAI and Anthropic chat
// completion relays without logging or persisting credentials or messages.
// WithTransport is a construction-time test hook and must not be mutated
// concurrently with Chat or Close.
type AIProxyService struct {
	allowlist            []AIProxyAllowEntry
	timeout              time.Duration
	transport            http.RoundTripper
	transportMu          sync.Mutex
	standardTransport    *http.Transport
	allowlistedTransport *http.Transport
}

// NewAIProxyService constructs an AIProxyService with optional allowlisted
// hosts/origins (from CONTROLHUB_AI_PROXY_ALLOWLIST). Invalid entries are
// ignored here because config.Load validates them at process startup.
func NewAIProxyService(allowlistRaw []string) *AIProxyService {
	entries := make([]AIProxyAllowEntry, 0, len(allowlistRaw))
	for _, raw := range allowlistRaw {
		if entry, err := ParseAIProxyAllowlistEntry(raw); err == nil {
			entries = append(entries, entry)
		}
	}
	return &AIProxyService{
		allowlist:            entries,
		timeout:              aiProxyDefaultTimeout,
		standardTransport:    newAIProxyTransport(false, aiProxyDefaultTimeout),
		allowlistedTransport: newAIProxyTransport(true, aiProxyDefaultTimeout),
	}
}

// Close releases idle upstream HTTP connections held by the AI proxy transports.
func (s *AIProxyService) Close() {
	if s == nil {
		return
	}
	s.transportMu.Lock()
	std := s.standardTransport
	allow := s.allowlistedTransport
	s.transportMu.Unlock()
	if std != nil {
		std.CloseIdleConnections()
	}
	if allow != nil {
		allow.CloseIdleConnections()
	}
}

// WithTransport overrides the outbound HTTP RoundTripper for deterministic
// offline test harnesses (such as OpenAPI fuzzing) after input validation and
// pre-dial SSRF URL checks have run. Production callers must leave it nil so
// dial-time SSRF controls always execute.
func (s *AIProxyService) WithTransport(rt http.RoundTripper) *AIProxyService {
	s.transport = rt
	return s
}

// Chat validates the relay payload, enforces HTTPS + SSRF dial-time controls,
// forwards the completion request to OpenAI or Anthropic, and returns a
// normalized response.
func (s *AIProxyService) Chat(ctx context.Context, req model.AIProxyChatRequest) (model.AIProxyChatResponse, error) {
	provider := strings.TrimSpace(strings.ToLower(req.Provider))
	if provider != model.AIProxyProviderOpenAI && provider != model.AIProxyProviderAnthropic {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: provider must be openai or anthropic", ErrValidationFailed)
	}

	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" || len(apiKey) > aiProxyMaxAPIKeyLen || !utf8.ValidString(apiKey) || hasControlChar(apiKey) {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: apiKey is required and must be a valid single-line key", ErrValidationFailed)
	}

	modelName := strings.TrimSpace(req.Model)
	if modelName == "" || len(modelName) > aiProxyMaxModelLen || !utf8.ValidString(modelName) || hasControlChar(modelName) {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: model is required", ErrValidationFailed)
	}

	if len(req.Messages) == 0 || len(req.Messages) > aiProxyMaxMessages {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: messages must contain between 1 and %d items", ErrValidationFailed, aiProxyMaxMessages)
	}
	hasNonSystem := false
	cleanMessages := make([]model.AIProxyMessage, 0, len(req.Messages))
	for i, msg := range req.Messages {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role != "system" && role != "user" && role != "assistant" {
			return model.AIProxyChatResponse{}, fmt.Errorf("%w: messages[%d].role must be system, user, or assistant", ErrValidationFailed, i)
		}
		if !utf8.ValidString(msg.Content) || strings.TrimSpace(msg.Content) == "" {
			return model.AIProxyChatResponse{}, fmt.Errorf("%w: messages[%d].content must be non-empty UTF-8 text", ErrValidationFailed, i)
		}
		if role != "system" {
			hasNonSystem = true
		}
		cleanMessages = append(cleanMessages, model.AIProxyMessage{Role: role, Content: msg.Content})
	}
	if provider == model.AIProxyProviderAnthropic && !hasNonSystem {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: anthropic requires at least one user or assistant message", ErrValidationFailed)
	}

	if req.Temperature != nil {
		if math.IsNaN(*req.Temperature) || math.IsInf(*req.Temperature, 0) || *req.Temperature < 0 || *req.Temperature > 2 {
			return model.AIProxyChatResponse{}, fmt.Errorf("%w: temperature must be between 0 and 2", ErrValidationFailed)
		}
	}
	if req.MaxTokens != nil {
		if *req.MaxTokens < 1 || *req.MaxTokens > aiProxyMaxTokensCap {
			return model.AIProxyChatResponse{}, fmt.Errorf("%w: maxTokens must be between 1 and %d", ErrValidationFailed, aiProxyMaxTokensCap)
		}
	}

	parsedBase, allowlisted, err := s.validateBaseURL(req.BaseURL)
	if err != nil {
		return model.AIProxyChatResponse{}, err
	}

	endpointURL, payloadBytes, headers, err := buildAIProxyUpstreamRequest(provider, parsedBase, apiKey, modelName, cleanMessages, req.Temperature, req.MaxTokens)
	if err != nil {
		return model.AIProxyChatResponse{}, err
	}

	client := s.buildHTTPClient(allowlisted)
	callCtx, cancel := context.WithTimeout(ctx, s.effectiveTimeout())
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpointURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: unable to construct upstream request", ErrAIProxyUpstreamError)
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, netprobe.ErrTargetBlocked) || errors.Is(err, ErrAIProxySSRFBlocked) {
			return model.AIProxyChatResponse{}, ErrAIProxySSRFBlocked
		}
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream request failed", ErrAIProxyUpstreamError)
	}
	defer resp.Body.Close()

	// Reject any upstream 3xx redirect to defeat redirect-to-metadata SSRF.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream redirects are not permitted", ErrAIProxySSRFBlocked)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return model.AIProxyChatResponse{}, ErrAIProxyAuthFailed
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, aiProxyMaxResponseBytes+1))
	if err != nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: failed to read upstream response", ErrAIProxyUpstreamError)
	}
	if len(body) > aiProxyMaxResponseBytes {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream response exceeded 2 MiB limit", ErrAIProxyUpstreamError)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned HTTP %d", ErrAIProxyUpstreamError, resp.StatusCode)
	}

	if provider == model.AIProxyProviderOpenAI {
		return parseOpenAIChatResponse(body, modelName)
	}
	return parseAnthropicChatResponse(body, modelName)
}

func (s *AIProxyService) effectiveTimeout() time.Duration {
	if s != nil && s.timeout > 0 {
		return s.timeout
	}
	return aiProxyDefaultTimeout
}

func (s *AIProxyService) validateBaseURL(raw string) (*url.URL, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > aiProxyMaxBaseURLLen || !utf8.ValidString(trimmed) || hasControlChar(trimmed) || strings.ContainsAny(trimmed, " \t\r\n") {
		return nil, false, fmt.Errorf("%w: baseUrl is required and must be a valid URL", ErrValidationFailed)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, false, fmt.Errorf("%w: baseUrl must be a valid http(s) URL without credentials, query, or fragment", ErrValidationFailed)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, false, fmt.Errorf("%w: baseUrl scheme must be https (or http for explicitly allowlisted hosts)", ErrValidationFailed)
	}
	u.Scheme = scheme

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if isCloudMetadataHostname(host) {
		return nil, false, fmt.Errorf("%w: cloud metadata hostname is forbidden", ErrAIProxySSRFBlocked)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.WithZone("").Unmap().String()
	}

	port := u.Port()
	if port != "" {
		if err := validatePortString(port); err != nil {
			return nil, false, fmt.Errorf("%w: baseUrl port is invalid", ErrValidationFailed)
		}
	} else if scheme == "https" {
		port = "443"
	} else {
		port = "80"
	}

	allowlisted := false
	if s != nil {
		for _, entry := range s.allowlist {
			if entry.matches(scheme, host, port) {
				allowlisted = true
				break
			}
		}
	}

	if allowlisted {
		if addr, err := netip.ParseAddr(host); err == nil {
			if err := validateAllowlistedAddr(addr); err != nil {
				return nil, false, err
			}
		}
		return u, true, nil
	}

	if scheme != "https" {
		return nil, false, fmt.Errorf("%w: HTTPS is required unless host is explicitly allowlisted", ErrAIProxySSRFBlocked)
	}
	policy := netprobe.SSRFPolicy{}
	if err := policy.ValidateHostname(u.Hostname()); err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrAIProxySSRFBlocked, err)
	}
	return u, false, nil
}

func newAIProxyTransport(allowlisted bool, timeout time.Duration) *http.Transport {
	var dialer *net.Dialer
	if allowlisted {
		dialer = &net.Dialer{
			Timeout: aiProxyDialTimeout,
			Control: allowlistedAIProxyDialControl,
		}
	} else {
		dialer = (netprobe.SSRFPolicy{}).NewDialer(aiProxyDialTimeout)
	}
	return &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		Proxy:                 nil,
	}
}

func (s *AIProxyService) getTransport(allowlisted bool) http.RoundTripper {
	if s == nil {
		return newAIProxyTransport(allowlisted, aiProxyDefaultTimeout)
	}
	if s.transport != nil {
		return s.transport
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	if allowlisted {
		if s.allowlistedTransport == nil {
			s.allowlistedTransport = newAIProxyTransport(true, s.effectiveTimeout())
		}
		return s.allowlistedTransport
	}
	if s.standardTransport == nil {
		s.standardTransport = newAIProxyTransport(false, s.effectiveTimeout())
	}
	return s.standardTransport
}

func (s *AIProxyService) buildHTTPClient(allowlisted bool) *http.Client {
	return &http.Client{
		Transport: s.getTransport(allowlisted),
		Timeout:   s.effectiveTimeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func allowlistedAIProxyDialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrAIProxySSRFBlocked)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: non-IP dial address", ErrAIProxySSRFBlocked)
	}
	return validateAllowlistedAddr(addr)
}

// validateAllowlistedAddr permits loopback/RFC1918/ULA addresses for explicitly
// allowlisted local/corporate LLM gateways while unconditionally blocking cloud
// metadata, link-local, multicast, unspecified, broadcast, and tunneling ranges.
func validateAllowlistedAddr(addr netip.Addr) error {
	if !addr.IsValid() || addr.Zone() != "" {
		return fmt.Errorf("%w: invalid or zoned IP address", ErrAIProxySSRFBlocked)
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr == aiProxyAWSIPv6IMDS ||
		addr == aiProxyAlibabaMetadata ||
		addr == aiProxyIPv4Broadcast ||
		aiProxyNAT64WellKnown.Contains(addr) ||
		aiProxyNAT64LocalUse.Contains(addr) ||
		aiProxyThisNetworkV4.Contains(addr) ||
		aiProxyReservedV4.Contains(addr) ||
		aiProxyRelay6to4V4.Contains(addr) ||
		aiProxyDiscardV6.Contains(addr) ||
		aiProxySixToFourV6.Contains(addr) ||
		aiProxyTeredoV6.Contains(addr) ||
		aiProxySiteLocalV6.Contains(addr) ||
		aiProxyIPv4CompatV6.Contains(addr) ||
		aiProxySIITTranslatedV6.Contains(addr) {
		return fmt.Errorf("%w: restricted cloud metadata or link-local address", ErrAIProxySSRFBlocked)
	}
	return nil
}

func isCloudMetadataHostname(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if _, denied := aiProxyMetadataHostExact[normalized]; denied {
		return true
	}
	for _, suffix := range aiProxyMetadataHostSuffix {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

func buildAIProxyUpstreamRequest(
	provider string,
	baseURL *url.URL,
	apiKey, modelName string,
	messages []model.AIProxyMessage,
	temperature *float64,
	maxTokens *int,
) (string, []byte, map[string]string, error) {
	base := strings.TrimRight(baseURL.String(), "/")
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"User-Agent":   aiProxyUserAgent,
	}

	if provider == model.AIProxyProviderOpenAI {
		endpoint := base
		if !strings.HasSuffix(endpoint, "/chat/completions") {
			endpoint += "/chat/completions"
		}
		headers["Authorization"] = "Bearer " + apiKey
		payload := map[string]any{
			"model":    modelName,
			"messages": messages,
		}
		if temperature != nil {
			payload["temperature"] = *temperature
		}
		if maxTokens != nil {
			payload["max_tokens"] = *maxTokens
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return "", nil, nil, fmt.Errorf("%w: encode openai payload", ErrAIProxyUpstreamError)
		}
		return endpoint, encoded, headers, nil
	}

	// Anthropic Messages API (/v1/messages)
	endpoint := base
	switch {
	case strings.HasSuffix(endpoint, "/messages"):
	case strings.HasSuffix(endpoint, "/v1"):
		endpoint += "/messages"
	case baseURL.Path == "" || baseURL.Path == "/":
		endpoint += "/v1/messages"
	default:
		endpoint += "/messages"
	}
	headers["x-api-key"] = apiKey
	headers["anthropic-version"] = aiProxyAnthropicVersion

	var systemParts []string
	chatMessages := make([]model.AIProxyMessage, 0, len(messages))
	for _, msg := range messages {
		if msg.Role == "system" {
			systemParts = append(systemParts, msg.Content)
			continue
		}
		chatMessages = append(chatMessages, msg)
	}
	effectiveMaxTokens := aiProxyDefaultAnthropicMaxTokens
	if maxTokens != nil {
		effectiveMaxTokens = *maxTokens
	}
	payload := map[string]any{
		"model":      modelName,
		"max_tokens": effectiveMaxTokens,
		"messages":   chatMessages,
	}
	if len(systemParts) > 0 {
		payload["system"] = strings.Join(systemParts, "\n\n")
	}
	if temperature != nil {
		payload["temperature"] = *temperature
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", nil, nil, fmt.Errorf("%w: encode anthropic payload", ErrAIProxyUpstreamError)
	}
	return endpoint, encoded, headers, nil
}

func parseOpenAIChatResponse(body []byte, fallbackModel string) (model.AIProxyChatResponse, error) {
	var raw struct {
		Model   string `json:"model"`
		Choices []struct {
			Message *struct {
				Content *json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: invalid upstream JSON response", ErrAIProxyUpstreamError)
	}
	if len(raw.Choices) == 0 {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned no choices", ErrAIProxyUpstreamError)
	}
	if raw.Choices[0].Message == nil || raw.Choices[0].Message.Content == nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned missing message content", ErrAIProxyUpstreamError)
	}
	content, err := extractOpenAIMessageContent(*raw.Choices[0].Message.Content)
	if err != nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned unsupported message content", ErrAIProxyUpstreamError)
	}
	outModel := strings.TrimSpace(raw.Model)
	if outModel == "" {
		outModel = fallbackModel
	}
	var usage *model.AIProxyUsage
	if raw.Usage != nil {
		usage = &model.AIProxyUsage{
			PromptTokens:     raw.Usage.PromptTokens,
			CompletionTokens: raw.Usage.CompletionTokens,
		}
	}
	return model.AIProxyChatResponse{
		Content: content,
		Model:   outModel,
		Usage:   usage,
	}, nil
}

func extractOpenAIMessageContent(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("missing content")
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil {
		return str, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(trimmed, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String(), nil
	}
	return "", errors.New("unsupported content shape")
}

func parseAnthropicChatResponse(body []byte, fallbackModel string) (model.AIProxyChatResponse, error) {
	var raw struct {
		Type    string `json:"type"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: invalid upstream JSON response", ErrAIProxyUpstreamError)
	}
	if strings.EqualFold(strings.TrimSpace(raw.Type), "error") {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned error payload", ErrAIProxyUpstreamError)
	}
	if len(raw.Content) == 0 {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned no content blocks", ErrAIProxyUpstreamError)
	}
	var sb strings.Builder
	hasTextBlock := false
	for _, block := range raw.Content {
		if block.Type == "text" {
			hasTextBlock = true
			sb.WriteString(block.Text)
		}
	}
	if !hasTextBlock {
		return model.AIProxyChatResponse{}, fmt.Errorf("%w: upstream returned no text content blocks", ErrAIProxyUpstreamError)
	}
	outModel := strings.TrimSpace(raw.Model)
	if outModel == "" {
		outModel = fallbackModel
	}
	var usage *model.AIProxyUsage
	if raw.Usage != nil {
		usage = &model.AIProxyUsage{
			PromptTokens:     raw.Usage.InputTokens,
			CompletionTokens: raw.Usage.OutputTokens,
		}
	}
	return model.AIProxyChatResponse{
		Content: sb.String(),
		Model:   outModel,
		Usage:   usage,
	}, nil
}
