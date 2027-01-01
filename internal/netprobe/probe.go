package netprobe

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
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/version"
)

const (
	MaxProbeBodyBytes       = 4 << 10 // 4 KiB cap, discarded without reporting
	TLSWarningExpiryWindow  = 14 * 24 * time.Hour
	TLSCriticalExpiryWindow = 3 * 24 * time.Hour
)

var DefaultUserAgent = version.UserAgent("ControlHub-Health-Probe")

// ResolvedTarget is a validated read-only health probe target derived strictly
// from a CMDB resource's typed profile or admin-governed target_host.
type ResolvedTarget struct {
	Protocol       model.ProbeProtocol
	Host           string
	Port           int
	Path           string
	ExpectedStatus int
	TLSServerName  string
}

// HostLimiter serializes concurrent probes targeting the same host so one run
// cannot flood or port-scan a single target.
type HostLimiter struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// NewHostLimiter constructs a per-host probe concurrency limiter.
func NewHostLimiter() *HostLimiter {
	return &HostLimiter{locks: make(map[string]chan struct{})}
}

// Acquire blocks until the caller holds the single-slot semaphore for host.
func (l *HostLimiter) Acquire(ctx context.Context, host string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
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

// AllowsConfigTargetHost reports whether resourceType permits an admin-governed
// resource_probe_configs.target_host override (ADR-2).
func AllowsConfigTargetHost(rt model.ResourceType) bool {
	switch rt {
	case model.ResourceTypeService,
		model.ResourceTypeDatabaseCluster,
		model.ResourceTypeControlPlaneComponent:
		return true
	default:
		return false
	}
}

// ResolveTarget determines the read-only probe target strictly from the
// resource's own CMDB profile plus optional admin-governed probe config
// (including target_host for service / database_cluster / control_plane_component).
// It NEVER reads service.repositoryUrl or arbitrary URLs.
func ResolveTarget(res model.Resource, profile map[string]any, cfg *model.ResourceProbeConfig) (ResolvedTarget, string, bool) {
	if cfg != nil && !cfg.Enabled {
		return ResolvedTarget{}, "probe_disabled", false
	}

	proto, ok := ResolveProtocol(res.ResourceType, cfg)
	if !ok {
		return ResolvedTarget{}, "probe_not_configured", false
	}

	var host string
	var profilePort int
	if cfg != nil && cfg.TargetHost != nil && strings.TrimSpace(*cfg.TargetHost) != "" && AllowsConfigTargetHost(res.ResourceType) {
		candidate := strings.TrimSpace(*cfg.TargetHost)
		if !isSafeHostValue(candidate) {
			return ResolvedTarget{}, "invalid_probe_config", false
		}
		host = candidate
	} else {
		var found bool
		host, profilePort, found = ExtractSafeProfileHostPort(res.ResourceType, profile)
		if !found {
			return ResolvedTarget{}, "incomplete_profile", false
		}
	}

	target := ResolvedTarget{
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
			return ResolvedTarget{}, "incomplete_profile", false
		}
		target.Port = port
	case model.ProbeProtocolHTTP:
		port := 80
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return ResolvedTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.Path != nil && *cfg.Path != "" {
			if err := model.ValidateProbePath(*cfg.Path); err != nil {
				return ResolvedTarget{}, "invalid_probe_config", false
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
			return ResolvedTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.Path != nil && *cfg.Path != "" {
			if err := model.ValidateProbePath(*cfg.Path); err != nil {
				return ResolvedTarget{}, "invalid_probe_config", false
			}
			target.Path = *cfg.Path
		}
		if cfg != nil && cfg.ExpectedStatus != nil {
			target.ExpectedStatus = *cfg.ExpectedStatus
		}
		if cfg != nil && cfg.TLSServerName != nil && *cfg.TLSServerName != "" {
			if err := model.ValidateProbeTLSServerName(*cfg.TLSServerName); err != nil {
				return ResolvedTarget{}, "invalid_probe_config", false
			}
			target.TLSServerName = *cfg.TLSServerName
		}
	case model.ProbeProtocolTLS:
		port := 443
		if cfg != nil && cfg.Port != nil {
			port = *cfg.Port
		}
		if port < 1 || port > 65535 {
			return ResolvedTarget{}, "incomplete_profile", false
		}
		target.Port = port
		if cfg != nil && cfg.TLSServerName != nil && *cfg.TLSServerName != "" {
			if err := model.ValidateProbeTLSServerName(*cfg.TLSServerName); err != nil {
				return ResolvedTarget{}, "invalid_probe_config", false
			}
			target.TLSServerName = *cfg.TLSServerName
		}
	default:
		return ResolvedTarget{}, "invalid_probe_config", false
	}

	return target, "", true
}

// ResolveProtocol determines the probe protocol from explicit config or default CI rules.
func ResolveProtocol(rt model.ResourceType, cfg *model.ResourceProbeConfig) (model.ProbeProtocol, bool) {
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

// ExtractSafeProfileHostPort extracts ONLY governed host/ipAddress/hostname/fqdn
// fields from the CI's own profile. It explicitly NEVER reads repositoryUrl.
func ExtractSafeProfileHostPort(rt model.ResourceType, profile map[string]any) (string, int, bool) {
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
		// NEVER probe repositoryUrl. Only accept explicit safe host/ipAddress/fqdn if present.
		host = firstNonEmptyProfileField(profile, "host", "ipAddress", "fqdn")
	default:
		host = firstNonEmptyProfileField(profile, "host", "ipAddress", "fqdn")
	}
	if host == "" || !isSafeHostValue(host) {
		return "", 0, false
	}
	port, _ := parseProfilePort(profile["port"])
	return host, port, true
}

func isSafeHostValue(host string) bool {
	if strings.ContainsAny(host, " \t\r\n/@\\") {
		return false
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6() && addr.Zone() == ""
	}
	return true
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

// Executor runs bounded, SSRF-guarded read-only active health probes.
type Executor struct {
	Policy     SSRFPolicy
	Timeout    time.Duration
	Now        func() time.Time
	DialTCP    func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error)
	LookupHost func(ctx context.Context, host string) ([]string, error)
	RootCAs    *x509.CertPool
	Limiter    *HostLimiter
	UserAgent  string
}

func (e *Executor) nowUTC() time.Time {
	if e != nil && e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Executor) effectiveTimeout() time.Duration {
	if e != nil && e.Timeout > 0 {
		return e.Timeout
	}
	return 5 * time.Second
}

func (e *Executor) userAgent() string {
	if e != nil && strings.TrimSpace(e.UserAgent) != "" {
		return e.UserAgent
	}
	return DefaultUserAgent
}

// Execute runs one read-only active health probe with per-host concurrency limiting.
func (e *Executor) Execute(ctx context.Context, target ResolvedTarget) (model.HealthStatus, time.Duration, string) {
	release, err := e.Limiter.Acquire(ctx, target.Host)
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

func (e *Executor) probeTCP(ctx context.Context, target ResolvedTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.Policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "tcp probe failed: target blocked by SSRF policy"
	}
	timeout := e.effectiveTimeout()
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	var (
		elapsed time.Duration
		dialErr error
	)
	if e.DialTCP != nil {
		elapsed, dialErr = e.DialTCP(ctx, addr, timeout)
	} else {
		dialer := e.Policy.NewDialer(timeout)
		start := time.Now()
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		elapsed = time.Since(start)
		if err == nil {
			_ = conn.Close()
		}
		dialErr = err
	}
	status, summary := classifyTCPProbe(elapsed, dialErr, timeout)
	return status, elapsed, summary
}

func (e *Executor) probeHTTP(ctx context.Context, target ResolvedTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.Policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, fmt.Sprintf("%s probe failed: target blocked by SSRF policy", target.Protocol)
	}
	timeout := e.effectiveTimeout()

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
			RootCAs:            e.RootCAs,
			Time:               e.nowUTC,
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

	probeClient := newHardenedHTTPClient(timeout, e.Policy, tlsCfg)
	probeURL := buildProbeURL(target)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return model.HealthStatusCritical, 0, fmt.Sprintf("%s probe failed: invalid request", target.Protocol)
	}
	// Strictly NO Authorization header and NO custom headers from profile.
	req.Header.Set("User-Agent", e.userAgent())

	start := time.Now()
	resp, err := probeClient.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return model.HealthStatusCritical, elapsed, classifyHTTPProbeError(target.Protocol, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxProbeBodyBytes))

	if resp.StatusCode != target.ExpectedStatus {
		return model.HealthStatusCritical, elapsed, fmt.Sprintf("%s probe status %d (expected %d)", target.Protocol, resp.StatusCode, target.ExpectedStatus)
	}

	if target.Protocol == model.ProbeProtocolHTTPS {
		mu.Lock()
		exp := leafNotAfter
		mu.Unlock()
		if exp != nil {
			if certStatus, certMsg, degraded := classifyTLSCertExpiry(*exp, e.nowUTC()); degraded {
				return certStatus, elapsed, fmt.Sprintf("https probe status %d; %s", resp.StatusCode, certMsg)
			}
		}
	}

	if elapsed > timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("%s probe slow (%dms)", target.Protocol, elapsed.Milliseconds())
	}
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("%s probe ok (%dms)", target.Protocol, elapsed.Milliseconds())
}

func (e *Executor) probeDNS(ctx context.Context, target ResolvedTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.Policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "dns probe failed: target blocked by SSRF policy"
	}
	timeout := e.effectiveTimeout()
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	lookup := e.LookupHost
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
	if elapsed > timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("dns probe slow (%dms)", elapsed.Milliseconds())
	}
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("dns probe ok (%dms)", elapsed.Milliseconds())
}

func (e *Executor) probeTLS(ctx context.Context, target ResolvedTarget) (model.HealthStatus, time.Duration, string) {
	if err := e.Policy.ValidateHostname(target.Host); err != nil {
		return model.HealthStatusCritical, 0, "tls probe failed: target blocked by SSRF policy"
	}
	timeout := e.effectiveTimeout()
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
		RootCAs:            e.RootCAs,
		Time:               e.nowUTC,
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
		NetDialer: e.Policy.NewDialer(timeout),
		Config:    tlsCfg,
	}
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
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
	if certStatus, certMsg, degraded := classifyTLSCertExpiry(*exp, e.nowUTC()); degraded {
		return certStatus, elapsed, certMsg
	}
	if elapsed > timeout/2 {
		return model.HealthStatusWarning, elapsed, fmt.Sprintf("tls probe slow (%dms)", elapsed.Milliseconds())
	}
	days := int(exp.Sub(e.nowUTC()).Hours() / 24)
	return model.HealthStatusHealthy, elapsed, fmt.Sprintf("tls probe ok (%dms, cert valid %dd)", elapsed.Milliseconds(), days)
}

func newHardenedHTTPClient(timeout time.Duration, policy SSRFPolicy, tlsCfg *tls.Config) *http.Client {
	transport := &http.Transport{
		Proxy:                 nil, // NEVER honor HTTP_PROXY/HTTPS_PROXY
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

func buildProbeURL(target ResolvedTarget) string {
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
	if remaining <= TLSCriticalExpiryWindow {
		hours := int(remaining.Hours())
		return model.HealthStatusCritical, fmt.Sprintf("tls certificate expires in %dh (<= 3d)", hours), true
	}
	if remaining <= TLSWarningExpiryWindow {
		days := int(remaining.Hours() / 24)
		return model.HealthStatusWarning, fmt.Sprintf("tls certificate expires in %dd (<= 14d)", days), true
	}
	return model.HealthStatusHealthy, "", false
}

func classifyHTTPProbeError(proto model.ProbeProtocol, err error) string {
	if errors.Is(err, ErrTargetBlocked) {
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
	if errors.Is(err, ErrTargetBlocked) {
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

// ClassifyTCPProbe classifies a TCP dial result and elapsed latency into a health status.
func ClassifyTCPProbe(elapsed time.Duration, dialErr error, timeout time.Duration) (model.HealthStatus, string) {
	return classifyTCPProbe(elapsed, dialErr, timeout)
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
	if errors.Is(err, ErrTargetBlocked) {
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
