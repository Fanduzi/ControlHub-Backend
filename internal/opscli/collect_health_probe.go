package opscli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxProbeBodyBytes       = 4 << 10 // 4 KiB cap, discarded without reporting ([W2-P0-9])
	tlsWarningExpiryWindow  = 14 * 24 * time.Hour
	tlsCriticalExpiryWindow = 3 * 24 * time.Hour
)

type resolvedProbeTarget struct {
	Protocol       model.ProbeProtocol
	Host           string
	Port           int
	Path           string
	ExpectedStatus int
	TLSServerName  string
}

// hostProbeLimiter serializes concurrent probes targeting the same host so one
// collector run cannot flood or port-scan a single target ([W2-P0-11]).
type hostProbeLimiter struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func newHostProbeLimiter() *hostProbeLimiter {
	return &hostProbeLimiter{locks: make(map[string]chan struct{})}
}

func (l *hostProbeLimiter) acquire(ctx context.Context, host string) (func(), error) {
	key := strings.ToLower(strings.TrimSpace(host))
	l.mu.Lock()
	sem, ok := l.locks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		l.locks[key] = sem
	}
	l.mu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// resolveProbeTarget determines the read-only probe target strictly from the
// resource's own CMDB profile plus optional admin-governed probe config.
// It NEVER reads service.repositoryUrl or arbitrary URLs ([W2-P0-8]).
func resolveProbeTarget(res model.Resource, profile map[string]any, cfg *model.ResourceProbeConfig) (resolvedProbeTarget, string, bool) {
	if cfg != nil && !cfg.Enabled {
		return resolvedProbeTarget{}, "probe_disabled", false
	}

	proto, ok := resolveProbeProtocol(res.ResourceType, cfg)
	if !ok {
		return resolvedProbeTarget{}, "probe_not_configured", false
	}

	host, profilePort, ok := extractSafeProfileHostPort(res.ResourceType, profile)
	if !ok {
		return resolvedProbeTarget{}, "incomplete_profile", false
	}

	target := resolvedProbeTarget{
		Protocol:       proto,
		Host:           host,
		Path:           "/",
		ExpectedStatus: http.StatusOK,
	}

	switch proto {
	case model.ProbeProtocolDNS:
		target.Port = 0
	case model.ProbeProtocolTCP:
		port := profilePort
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return resolvedProbeTarget{}, "incomplete_profile", false
		}
		target.Port = port
	case model.ProbeProtocolHTTP:
		port := 80
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return resolvedProbeTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.Path != nil && *cfg.Path != "" {
			if err := model.ValidateProbePath(*cfg.Path); err != nil {
				return resolvedProbeTarget{}, "invalid_probe_config", false
			}
			target.Path = *cfg.Path
		}
		if cfg != nil && cfg.ExpectedStatus != nil {
			target.ExpectedStatus = *cfg.ExpectedStatus
		}
	case model.ProbeProtocolHTTPS:
		port := 443
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return resolvedProbeTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.Path != nil && *cfg.Path != "" {
			if err := model.ValidateProbePath(*cfg.Path); err != nil {
				return resolvedProbeTarget{}, "invalid_probe_config", false
			}
			target.Path = *cfg.Path
		}
		if cfg != nil && cfg.ExpectedStatus != nil {
			target.ExpectedStatus = *cfg.ExpectedStatus
		}
		if cfg != nil && cfg.TLSServerName != nil && *cfg.TLSServerName != "" {
			if err := model.ValidateProbeTLSServerName(*cfg.TLSServerName); err != nil {
				return resolvedProbeTarget{}, "invalid_probe_config", false
			}
			target.TLSServerName = *cfg.TLSServerName
		}
	case model.ProbeProtocolTLS:
		port := 443
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return resolvedProbeTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.TLSServerName != nil && *cfg.TLSServerName != "" {
			if err := model.ValidateProbeTLSServerName(*cfg.TLSServerName); err != nil {
				return resolvedProbeTarget{}, "invalid_probe_config", false
			}
			target.TLSServerName = *cfg.TLSServerName
		}
	default:
		return resolvedProbeTarget{}, "invalid_probe_config", false
	}

	return target, "", true
}

func resolveProbeProtocol(rt model.ResourceType, cfg *model.ResourceProbeConfig) (model.ProbeProtocol, bool) {
	if cfg != nil {
		if err := cfg.Protocol.Validate(); err != nil {
			return "", false
		}
		return cfg.Protocol, true
	}
	switch rt {
	case model.ResourceTypeDatabaseInstance, model.ResourceTypeDatabaseProxy:
		return model.ProbeProtocolTCP, true
	case model.ResourceTypeDomainName:
		return model.ProbeProtocolDNS, true
	default:
		return "", false
	}
}

// extractSafeProfileHostPort extracts ONLY governed host/ipAddress/hostname/fqdn
// fields from the CI's own profile. It explicitly NEVER reads repositoryUrl.
func extractSafeProfileHostPort(rt model.ResourceType, profile map[string]any) (string, int, bool) {
	if len(profile) == 0 {
		return "", 0, false
	}
	var host string
	switch rt {
	case model.ResourceTypeDatabaseInstance, model.ResourceTypeDatabaseProxy:
		host = stringProfileField(profile, "host")
	case model.ResourceTypeHost:
		host = stringProfileField(profile, "ipAddress")
		if host == "" {
			host = stringProfileField(profile, "hostname")
		}
	case model.ResourceTypeVirtualIP:
		host = stringProfileField(profile, "ipAddress")
	case model.ResourceTypeDomainName:
		host = stringProfileField(profile, "fqdn")
	case model.ResourceTypeService:
		// Services do not have a governed host/endpoint in CMDB today;
		// NEVER probe repositoryUrl ([W2-P0-8]). Only accept explicit safe
		// host/ipAddress/fqdn keys if ever supplied by a future typed field.
		host = firstNonEmptyProfileField(profile, "host", "ipAddress", "fqdn")
	default:
		host = firstNonEmptyProfileField(profile, "host", "ipAddress", "fqdn")
	}
	if host == "" {
		return "", 0, false
	}
	// Reject URL-like values or embedded credentials in profile host fields.
	if strings.ContainsAny(host, " \t\r\n/@:\\") && !isIPv6Literal(host) {
		return "", 0, false
	}
	port, _ := parseProfilePort(profile["port"])
	return host, port, true
}

func isIPv6Literal(host string) bool {
	return net.ParseIP(host) != nil && strings.Contains(host, ":")
}

func stringProfileField(profile map[string]any, key string) string {
	raw, ok := profile[key]
	if !ok {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func firstNonEmptyProfileField(profile map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := stringProfileField(profile, k); v != "" {
			return v
		}
	}
	return ""
}

type probeExecutor struct {
	policy     ProbeSSRFPolicy
	timeout    time.Duration
	nowFn      func() time.Time
	dialTCP    func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error)
	lookupHost func(ctx context.Context, host string) ([]string, error)
	rootCAs    *x509.CertPool
	limiter    *hostProbeLimiter
}

func (e *probeExecutor) execute(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	release, err := e.limiter.acquire(ctx, target.Host)
	if err != nil {
		return model.HealthStatusCritical, 0, fmt.Sprintf("%s probe failed: canceled", target.Protocol)
	}
	defer release()

	switch target.Protocol {
	case model.ProbeProtocolTCP:
		return e.probeTCP(ctx, target)
	case model.ProbeProtocolHTTP, model.ProbeProtocolHTTPS:
		return e.probeHTTP(ctx, target)
	case model.ProbeProtocolDNS:
		return e.probeDNS(ctx, target)
	case model.ProbeProtocolTLS:
		return e.probeTLS(ctx, target)
	default:
		return model.HealthStatusCritical, 0, "unsupported probe protocol"
	}
}

func (e *probeExecutor) probeTCP(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "tcp probe failed: target blocked by SSRF policy"
	}
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	var (
		elapsed time.Duration
		dialErr error
	)
	if e.dialTCP != nil {
		elapsed, dialErr = e.dialTCP(ctx, addr, e.timeout)
	} else {
		dialer := e.policy.NewDialer(e.timeout)
		start := time.Now()
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		elapsed = time.Since(start)
		if err == nil {
			_ = conn.Close()
		}
		dialErr = err
	}
	status, summary := classifyTCPProbe(elapsed, dialErr, e.timeout)
	return status, elapsed, summary
}

// probeHTTP executes a read-only GET using a SEPARATE hardened HTTP client
// with Proxy=nil, CheckRedirect=ErrUseLastResponse, dial-time SSRF control,
// zero ControlHub bearer token, and <= 4 KiB discarded response body ([W2-P0-9]).
func (e *probeExecutor) probeHTTP(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, fmt.Sprintf("%s probe failed: target blocked by SSRF policy", target.Protocol)
	}

	var (
		mu           sync.Mutex
		leafNotAfter *time.Time
	)
	var tlsCfg *tls.Config
	if target.Protocol == model.ProbeProtocolHTTPS {
		serverName := target.Host
		if target.TLSServerName != "" {
			serverName = target.TLSServerName
		}
		tlsCfg = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: false,
			ServerName:         serverName,
			RootCAs:            e.rootCAs,
			Time:               e.nowFn,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) > 0 {
					exp := cs.PeerCertificates[0].NotAfter.UTC()
					mu.Lock()
					leafNotAfter = &exp
					mu.Unlock()
				}
				return nil
			},
		}
	}

	probeClient := newHardenedProbeHTTPClient(e.timeout, e.policy, tlsCfg)
	probeURL := buildProbeURL(target)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return model.HealthStatusCritical, 0, fmt.Sprintf("%s probe failed: invalid request", target.Protocol)
	}
	// Strictly NO Authorization header, NO custom headers from profile ([W2-P0-9]).
	req.Header.Set("User-Agent", "ControlHub-Health-Probe/1.3.0")

	start := time.Now()
	resp, err := probeClient.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return model.HealthStatusCritical, elapsed, classifyHTTPProbeError(target.Protocol, err)
	}
	defer resp.Body.Close()
	// Cap and discard response body so untrusted target content is never logged or reported.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProbeBodyBytes))

	if resp.StatusCode != target.ExpectedStatus {
		return model.HealthStatusCritical, elapsed, fmt.Sprintf("%s probe status %d (expected %d)", target.Protocol, resp.StatusCode, target.ExpectedStatus)
	}

	if target.Protocol == model.ProbeProtocolHTTPS {
		mu.Lock()
		exp := leafNotAfter
		mu.Unlock()
		if exp != nil {
			if certStatus, certMsg, degraded := classifyTLSCertExpiry(*exp, e.nowFn().UTC()); degraded {
				return certStatus, elapsed, fmt.Sprintf("https probe status %d; %s", resp.StatusCode, certMsg)
			}
		}
	}

	if elapsed > e.timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("%s probe slow (%dms)", target.Protocol, elapsed.Milliseconds())
	}
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("%s probe ok (%dms)", target.Protocol, elapsed.Milliseconds())
}

// probeDNS performs a timeout-bounded DNS A/AAAA resolution and reports
// NXDOMAIN or SERVFAIL as critical. It NEVER follows CNAMEs into HTTP or TCP
// probing ([W2-P1-3]).
func (e *probeExecutor) probeDNS(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "dns probe failed: target blocked by SSRF policy"
	}
	probeCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	lookup := e.lookupHost
	if lookup == nil {
		resolver := &net.Resolver{}
		lookup = resolver.LookupHost
	}

	start := time.Now()
	addrs, err := lookup(probeCtx, target.Host)
	elapsed := time.Since(start)
	if err != nil {
		return model.HealthStatusCritical, elapsed, classifyDNSProbeError(err)
	}
	if len(addrs) == 0 {
		return model.HealthStatusCritical, elapsed, "dns probe failed: empty answer"
	}
	if elapsed > e.timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("dns probe slow (%dms)", elapsed.Milliseconds())
	}
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("dns probe ok (%dms)", elapsed.Milliseconds())
}

// probeTLS dials using tls.Dialer with strict certificate verification enabled
// (InsecureSkipVerify=false) and inspects PeerCertificates[0].NotAfter in
// VerifyConnection: <=3d or invalid/expired -> critical, <=14d -> warning ([W2-P0-10]).
func (e *probeExecutor) probeTLS(ctx context.Context, target resolvedProbeTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "tls probe failed: target blocked by SSRF policy"
	}
	serverName := target.Host
	if target.TLSServerName != "" {
		serverName = target.TLSServerName
	}

	var (
		mu           sync.Mutex
		leafNotAfter *time.Time
	)
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: false,
		ServerName:         serverName,
		RootCAs:            e.rootCAs,
		Time:               e.nowFn,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no peer certificates presented")
			}
			exp := cs.PeerCertificates[0].NotAfter.UTC()
			mu.Lock()
			leafNotAfter = &exp
			mu.Unlock()
			return nil
		},
	}

	dialer := &tls.Dialer{
		NetDialer: e.policy.NewDialer(e.timeout),
		Config:    tlsCfg,
	}
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	probeCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	start := time.Now()
	conn, err := dialer.DialContext(probeCtx, "tcp", addr)
	elapsed := time.Since(start)
	if err != nil {
		return model.HealthStatusCritical, elapsed, classifyTLSProbeError(err)
	}
	_ = conn.Close()

	mu.Lock()
	exp := leafNotAfter
	mu.Unlock()
	if exp == nil {
		return model.HealthStatusCritical, elapsed, "tls probe failed: missing leaf certificate"
	}
	if certStatus, certMsg, degraded := classifyTLSCertExpiry(*exp, e.nowFn().UTC()); degraded {
		return certStatus, elapsed, certMsg
	}
	if elapsed > e.timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("tls probe slow (%dms)", elapsed.Milliseconds())
	}
	days := int(exp.Sub(e.nowFn().UTC()).Hours() / 24)
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("tls probe ok (%dms, cert valid %dd)", elapsed.Milliseconds(), days)
}

func newHardenedProbeHTTPClient(timeout time.Duration, policy ProbeSSRFPolicy, tlsCfg *tls.Config) *http.Client {
	transport := &http.Transport{
		Proxy:                 nil, // NEVER honor HTTP_PROXY/HTTPS_PROXY ([W2-P0-9])
		DialContext:           policy.NewDialer(timeout).DialContext,
		TLSClientConfig:       tlsCfg,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func buildProbeURL(target resolvedProbeTarget) string {
	pathPart := target.Path
	rawQuery := ""
	if idx := strings.IndexByte(pathPart, '?'); idx >= 0 {
		rawQuery = pathPart[idx+1:]
		pathPart = pathPart[:idx]
	}
	if pathPart == "" {
		pathPart = "/"
	}
	u := url.URL{
		Scheme:   string(target.Protocol),
		Host:     net.JoinHostPort(target.Host, strconv.Itoa(target.Port)),
		Path:     pathPart,
		RawQuery: rawQuery,
	}
	return u.String()
}

func classifyTLSCertExpiry(notAfter, now time.Time) (model.HealthStatus, string, bool) {
	remaining := notAfter.Sub(now)
	if remaining <= 0 {
		return model.HealthStatusCritical, "tls certificate expired", true
	}
	if remaining <= tlsCriticalExpiryWindow {
		hours := int(remaining.Hours())
		return model.HealthStatusCritical, fmt.Sprintf("tls certificate expires in %dh (<= 3d)", hours), true
	}
	if remaining <= tlsWarningExpiryWindow {
		days := int(remaining.Hours() / 24)
		return model.HealthStatusWarning, fmt.Sprintf("tls certificate expires in %dd (<= 14d)", days), true
	}
	return model.HealthStatusHealthy, "", false
}

func classifyHTTPProbeError(proto model.ProbeProtocol, err error) string {
	if errors.Is(err, ErrProbeTargetBlocked) {
		return fmt.Sprintf("%s probe failed: target blocked by SSRF policy", proto)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("%s probe failed: timeout", proto)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Sprintf("%s probe failed: timeout", proto)
	}
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) {
		return fmt.Sprintf("%s probe failed: invalid tls certificate", proto)
	}
	return fmt.Sprintf("%s probe failed: request error", proto)
}

func classifyDNSProbeError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "dns probe failed: timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return "dns probe failed: nxdomain"
		}
		if dnsErr.Timeout() {
			return "dns probe failed: timeout"
		}
		return "dns probe failed: servfail"
	}
	return "dns probe failed: lookup error"
}

func classifyTLSProbeError(err error) string {
	if errors.Is(err, ErrProbeTargetBlocked) {
		return "tls probe failed: target blocked by SSRF policy"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "tls probe failed: timeout"
	}
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) {
		return "tls probe failed: invalid tls certificate"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "tls probe failed: timeout"
	}
	return "tls probe failed: handshake error"
}

func classifyTCPProbe(elapsed time.Duration, dialErr error, timeout time.Duration) (model.HealthStatus, string) {
	if dialErr != nil {
		return model.HealthStatusCritical, classifyTCPDialError(dialErr)
	}
	ms := elapsed.Milliseconds()
	if elapsed > timeout/2 {
		return model.HealthStatusWarning, fmt.Sprintf("tcp probe slow (%dms)", ms)
	}
	return model.HealthStatusHealthy, fmt.Sprintf("tcp probe ok (%dms)", ms)
}

func classifyTCPDialError(err error) string {
	if errors.Is(err, ErrProbeTargetBlocked) {
		return "tcp probe failed: target blocked by SSRF policy"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "tcp probe failed: timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "tcp probe failed: canceled"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "tcp probe failed: timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "tcp probe failed: dns error"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "tcp probe failed: connection refused"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "tcp probe failed: host unreachable"
	}
	return "tcp probe failed: dial error"
}

func parseProfilePort(raw any) (int, bool) {
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case uint64:
		if v > 65535 {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}
