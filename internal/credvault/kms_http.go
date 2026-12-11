package credvault

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const maxKMSEndpointURLLen = 512

var (
	kmsThisNetworkV4  = netip.MustParsePrefix("0.0.0.0/8")
	kmsReservedV4     = netip.MustParsePrefix("240.0.0.0/4")
	kmsNAT64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	kmsNAT64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	kmsDiscardV6      = netip.MustParsePrefix("100::/64")
	kmsSixToFourV6    = netip.MustParsePrefix("2002::/16")
	kmsTeredoV6       = netip.MustParsePrefix("2001::/32")

	kmsAWSIPv6IMDS          = netip.MustParseAddr("fd00:ec2::254")
	kmsAlibabaCloudMetadata = netip.MustParseAddr("100.100.100.200")
	kmsIPv4Broadcast        = netip.MustParseAddr("255.255.255.255")

	kmsDeniedMetadataExact = map[string]struct{}{
		"metadata.google.internal":   {},
		"metadata.goog":              {},
		"metadata.tencentyun.com":    {},
		"metadata.azure.internal":    {},
		"instance-data":              {},
		"instance-data.ec2.internal": {},
	}
	kmsDeniedMetadataSuffixes = []string{
		".metadata.google.internal",
		".metadata.goog",
		".metadata.tencentyun.com",
		".metadata.azure.internal",
	}
)

// KMSHTTPConfig configures the dedicated SSRF- and TLS-hardened KMS HTTP client.
type KMSHTTPConfig struct {
	AllowInsecureHTTP bool
	AllowLoopback     bool
	CAFile            string
	ClientCertFile    string
	ClientKeyFile     string
	Timeout           time.Duration
}

// IsDeniedKMSAddr enforces the ADR-5 dial-time KMS address policy:
//   - Always denies invalid/zoned IPv6, link-local (169.254.0.0/16, fe80::/10),
//     AWS IPv6 IMDS (fd00:ec2::254), Alibaba metadata (100.100.100.200),
//     NAT64 (64:ff9b::/96, 64:ff9b:1::/48), 6to4, Teredo, multicast, unspecified,
//     broadcast, 0.0.0.0/8, 240.0.0.0/4, and 100::/64.
//   - Allows RFC1918 private IPs and IPv6 ULA (Vault ClusterIP / AWS VPC PrivateLink).
//   - Gates loopback (127.0.0.0/8, ::1) strictly on allowLoopback == true.
func IsDeniedKMSAddr(addr netip.Addr, allowLoopback bool) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() {
		return !allowLoopback
	}
	if addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr == kmsAWSIPv6IMDS || addr == kmsAlibabaCloudMetadata || addr == kmsIPv4Broadcast {
		return true
	}
	if kmsNAT64WellKnown.Contains(addr) ||
		kmsNAT64LocalUse.Contains(addr) ||
		kmsThisNetworkV4.Contains(addr) ||
		kmsReservedV4.Contains(addr) ||
		kmsDiscardV6.Contains(addr) ||
		kmsSixToFourV6.Contains(addr) ||
		kmsTeredoV6.Contains(addr) {
		return true
	}
	return false
}

// isDeniedKMSMetadataHost reports whether host matches a cloud metadata hostname.
func isDeniedKMSMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return true
	}
	if _, ok := kmsDeniedMetadataExact[h]; ok {
		return true
	}
	for _, suffix := range kmsDeniedMetadataSuffixes {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// ValidateKMSEndpointURL checks scheme, syntax, absence of userinfo/query/fragment,
// cloud metadata hostname denial, and literal IP SSRF policy.
func ValidateKMSEndpointURL(raw string, allowInsecureHTTP, allowLoopback bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxKMSEndpointURLLen || !utf8.ValidString(trimmed) {
		return nil, fmt.Errorf("%w: endpoint URL is required and must be at most %d bytes", ErrKMSConfigInvalid, maxKMSEndpointURLLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return nil, fmt.Errorf("%w: endpoint URL must not contain control characters", ErrKMSConfigInvalid)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("%w: endpoint URL must be a valid absolute URL", ErrKMSConfigInvalid)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: endpoint URL must not contain embedded credentials", ErrKMSURLForbidden)
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("%w: endpoint URL must not contain query parameters or fragments", ErrKMSURLForbidden)
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !allowInsecureHTTP {
			return nil, fmt.Errorf("%w: https is required (http requires nonproduction + CONTROLHUB_KMS_ALLOW_INSECURE_HTTP=on)", ErrKMSURLForbidden)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported KMS URL scheme", ErrKMSURLForbidden)
	}

	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if strings.Contains(host, "%") {
		return nil, fmt.Errorf("%w: zoned IPv6 addresses are forbidden", ErrKMSURLForbidden)
	}
	if isDeniedKMSMetadataHost(host) {
		return nil, fmt.Errorf("%w: cloud metadata hostnames are forbidden", ErrKMSURLForbidden)
	}
	if !allowLoopback && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return nil, fmt.Errorf("%w: loopback KMS endpoints require CONTROLHUB_KMS_ALLOW_LOOPBACK=on", ErrKMSURLForbidden)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if IsDeniedKMSAddr(addr, allowLoopback) {
			return nil, fmt.Errorf("%w: KMS endpoint IP address is forbidden by SSRF policy", ErrKMSURLForbidden)
		}
	}

	parsed.Scheme = scheme
	if port := parsed.Port(); port != "" {
		parsed.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		parsed.Host = "[" + host + "]"
	} else {
		parsed.Host = host
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed, nil
}

// NewKMSHTTPClient constructs a dedicated HTTP client enforcing Proxy: nil,
// disabled redirects, TLS 1.2+, optional custom CA / mTLS, 5s timeout, and
// dial-time SSRF validation via net.Dialer.Control (ADR-5).
func NewKMSHTTPClient(cfg KMSHTTPConfig) (*http.Client, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultKMSTimeout
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if strings.TrimSpace(cfg.CAFile) != "" {
		pemBytes, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("%w: unable to read KMS CA certificate file", ErrKMSConfigInvalid)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("%w: invalid PEM in KMS CA certificate file", ErrKMSConfigInvalid)
		}
		tlsCfg.RootCAs = pool
	}
	certFile := strings.TrimSpace(cfg.ClientCertFile)
	keyFile := strings.TrimSpace(cfg.ClientKeyFile)
	if (certFile != "") != (keyFile != "") {
		return nil, fmt.Errorf("%w: KMS client certificate and key files must both be set", ErrKMSConfigInvalid)
	}
	if certFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("%w: unable to load KMS mTLS client certificate pair", ErrKMSConfigInvalid)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	allowLoopback := cfg.AllowLoopback
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 15 * time.Second,
		Control: func(_ string, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: invalid dial target", ErrKMSURLForbidden)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%w: invalid dial address", ErrKMSURLForbidden)
			}
			if IsDeniedKMSAddr(addr, allowLoopback) {
				return fmt.Errorf("%w: resolved KMS address denied by SSRF policy", ErrKMSURLForbidden)
			}
			return nil
		},
	}

	transport := &http.Transport{
		Proxy:                 nil, // Never silently route KMS traffic through ambient proxy env vars.
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsCfg,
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
	}, nil
}

func readBoundedKMSResponse(body io.Reader) ([]byte, error) {
	if body == nil {
		return nil, ErrKMSResponseInvalid
	}
	data, err := io.ReadAll(io.LimitReader(body, MaxKMSResponseBytes+1))
	if err != nil {
		return nil, ErrKMSUnavailable
	}
	if len(data) > MaxKMSResponseBytes {
		return nil, ErrKMSResponseInvalid
	}
	return data, nil
}
