package netprobe

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// ErrTargetBlocked indicates a probe target hostname or resolved IP was
// rejected by the dial-time SSRF policy (ADR-1).
var ErrTargetBlocked = errors.New("probe target blocked by SSRF policy")

var (
	// awsIPv6IMDS is the AWS EC2 IPv6 Instance Metadata Service address.
	awsIPv6IMDS = netip.MustParseAddr("fd00:ec2::254")
	// alibabaCloudMetadata is the Alibaba Cloud metadata address inside CGNAT space.
	alibabaCloudMetadata = netip.MustParseAddr("100.100.100.200")
	// ipv4Broadcast is the limited IPv4 broadcast address.
	ipv4Broadcast = netip.MustParseAddr("255.255.255.255")

	// Special-purpose, NAT64, deprecated IPv6, and tunneling prefixes unconditionally blocked.
	nat64WellKnown   = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUse    = netip.MustParsePrefix("64:ff9b:1::/48")
	thisNetworkV4    = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4       = netip.MustParsePrefix("240.0.0.0/4")
	relay6to4V4      = netip.MustParsePrefix("192.88.99.0/24")
	discardV6        = netip.MustParsePrefix("100::/64")
	sixToFourV6      = netip.MustParsePrefix("2002::/16")
	teredoV6         = netip.MustParsePrefix("2001::/32")
	siteLocalV6      = netip.MustParsePrefix("fec0::/10")
	ipv4CompatV6     = netip.MustParsePrefix("::/96")
	siitTranslatedV6 = netip.MustParsePrefix("::ffff:0:0:0/96")

	// Private / non-public prefixes blocked by default in in-process server mode
	// (AllowPrivate == false and no matching AllowCIDRs).
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	benchPrefix = netip.MustParsePrefix("198.18.0.0/15")
	docV4A      = netip.MustParsePrefix("192.0.2.0/24")
	docV4B      = netip.MustParsePrefix("198.51.100.0/24")
	docV4C      = netip.MustParsePrefix("203.0.113.0/24")
	docV6       = netip.MustParsePrefix("2001:db8::/32")

	deniedExactHostnames = map[string]struct{}{
		"localhost":                  {},
		"metadata.google.internal":   {},
		"metadata.goog":              {},
		"metadata.tencentyun.com":    {},
		"metadata.azure.internal":    {},
		"instance-data":              {},
		"instance-data.ec2.internal": {},
	}
	deniedHostnameSuffixes = []string{
		".localhost",
		".metadata.google.internal",
		".metadata.goog",
		".metadata.tencentyun.com",
	}
)

// SSRFPolicy enforces dial-time IP and hostname safety for read-only health
// probes and TLS certificate scans (ADR-1).
//
// Zero-value SSRFPolicy fails closed on RFC1918, IPv6 ULA, CGNAT, benchmark,
// and documentation ranges (AllowPrivate == false) for in-process server safety.
// External VPC collectors (`controlhub collect health`) explicitly set
// AllowPrivate: true.
//
// Loopback, link-local (169.254.0.0/16, fe80::/10), AWS IPv6 IMDS
// (fd00:ec2::254), Alibaba Cloud metadata (100.100.100.200), NAT64, 6to4,
// Teredo, zoned IPv6, broadcast, unspecified, multicast, and cloud metadata
// hostnames are ALWAYS denied — even if AllowPrivate or AllowCIDRs is set.
type SSRFPolicy struct {
	AllowPrivate bool
	AllowCIDRs   []netip.Prefix

	// AllowLoopbackForTests is strictly for in-process httptest/net.Listen tests
	// and is NEVER exposed via env vars, CLI flags, or API configuration.
	AllowLoopbackForTests bool
}

// ParseAllowCIDRs parses a comma-separated list of CIDR prefixes.
func ParseAllowCIDRs(raw string) ([]netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, errors.New("allow CIDRs contains an empty entry")
		}
		pfx, err := netip.ParsePrefix(token)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", token, err)
		}
		out = append(out, pfx.Masked())
	}
	return out, nil
}

// IsDeniedHostname reports whether host is a cloud metadata or loopback
// hostname that must never be probed.
func IsDeniedHostname(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" {
		return true
	}
	if _, denied := deniedExactHostnames[normalized]; denied {
		return true
	}
	for _, suffix := range deniedHostnameSuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

// IsAlwaysDeniedAddr reports whether addr is unconditionally forbidden as a
// probe or TLS-scan destination (even when AllowPrivate or AllowCIDRs is set).
func IsAlwaysDeniedAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr == awsIPv6IMDS || addr == alibabaCloudMetadata || addr == ipv4Broadcast {
		return true
	}
	if nat64WellKnown.Contains(addr) || nat64LocalUse.Contains(addr) {
		return true
	}
	if thisNetworkV4.Contains(addr) ||
		reservedV4.Contains(addr) ||
		relay6to4V4.Contains(addr) ||
		discardV6.Contains(addr) ||
		sixToFourV6.Contains(addr) ||
		teredoV6.Contains(addr) ||
		siteLocalV6.Contains(addr) ||
		ipv4CompatV6.Contains(addr) ||
		siitTranslatedV6.Contains(addr) {
		return true
	}
	return false
}

// IsPrivateOrSpecialAddr reports whether addr falls in RFC1918/ULA/CGNAT/
// documentation/benchmark or other non-global-unicast space.
func IsPrivateOrSpecialAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.WithZone("").Unmap()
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

// ValidateAddr enforces the unconditional always-deny set first, then
// evaluates explicit AllowCIDRs, and finally enforces AllowPrivate.
func (p SSRFPolicy) ValidateAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrTargetBlocked)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IPv6 address", ErrTargetBlocked)
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() {
		if !p.AllowLoopbackForTests {
			return fmt.Errorf("%w: loopback address", ErrTargetBlocked)
		}
	} else if IsAlwaysDeniedAddr(addr) {
		return fmt.Errorf("%w: restricted address", ErrTargetBlocked)
	}
	if len(p.AllowCIDRs) > 0 {
		for _, pfx := range p.AllowCIDRs {
			if pfx.Contains(addr) {
				return nil
			}
		}
		return fmt.Errorf("%w: address outside allowed CIDRs", ErrTargetBlocked)
	}
	if !p.AllowPrivate && !(p.AllowLoopbackForTests && addr.IsLoopback()) {
		if IsPrivateOrSpecialAddr(addr) {
			return fmt.Errorf("%w: private or non-public address denied", ErrTargetBlocked)
		}
	}
	return nil
}

// ValidateHostname checks metadata hostname denylists and IP-literal targets
// before dialing or DNS resolution.
func (p SSRFPolicy) ValidateHostname(host string) error {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return fmt.Errorf("%w: empty host", ErrTargetBlocked)
	}
	if strings.ContainsAny(trimmed, " \t\r\n/@\\") {
		return fmt.Errorf("%w: malformed host", ErrTargetBlocked)
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return p.ValidateAddr(addr)
	}
	if IsDeniedHostname(trimmed) {
		if p.AllowLoopbackForTests && strings.EqualFold(strings.TrimSuffix(trimmed, "."), "localhost") {
			return nil
		}
		return fmt.Errorf("%w: restricted metadata or loopback hostname", ErrTargetBlocked)
	}
	return nil
}

// DialControl is wired into net.Dialer.Control so resolved IPs are checked at
// socket connect time, defeating DNS rebinding attacks.
func (p SSRFPolicy) DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrTargetBlocked)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: non-IP dial address", ErrTargetBlocked)
	}
	return p.ValidateAddr(addr)
}

// NewDialer constructs a net.Dialer enforcing p.DialControl on every connection.
func (p SSRFPolicy) NewDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: p.DialControl,
	}
}
