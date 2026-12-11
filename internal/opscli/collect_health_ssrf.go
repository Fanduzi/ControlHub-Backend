package opscli

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// ErrProbeTargetBlocked indicates a probe target hostname or resolved IP was
// rejected by the collector's dial-time SSRF policy ([W2-P0-10]).
var ErrProbeTargetBlocked = errors.New("probe target blocked by SSRF policy")

var (
	// awsIPv6IMDS is the AWS EC2 IPv6 Instance Metadata Service address.
	awsIPv6IMDS = netip.MustParseAddr("fd00:ec2::254")
	// alibabaCloudMetadata is the Alibaba Cloud metadata address inside CGNAT space.
	alibabaCloudMetadata = netip.MustParseAddr("100.100.100.200")
	// ipv4Broadcast is the limited IPv4 broadcast address.
	ipv4Broadcast = netip.MustParseAddr("255.255.255.255")

	// Special-purpose, NAT64, and tunneling prefixes that must never be probed ([W1-P0-8], [W1-P0-12]).
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	thisNetworkV4  = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4     = netip.MustParsePrefix("240.0.0.0/4")
	discardV6      = netip.MustParsePrefix("100::/64")
	sixToFourV6    = netip.MustParsePrefix("2002::/16")
	teredoV6       = netip.MustParsePrefix("2001::/32")

	deniedProbeExactHostnames = map[string]struct{}{
		"localhost":                  {},
		"metadata.google.internal":   {},
		"metadata.goog":              {},
		"metadata.tencentyun.com":    {},
		"metadata.azure.internal":    {},
		"instance-data":              {},
		"instance-data.ec2.internal": {},
	}
	deniedProbeHostnameSuffixes = []string{
		".localhost",
		".metadata.google.internal",
		".metadata.goog",
		".metadata.tencentyun.com",
	}
)

// ProbeSSRFPolicy enforces dial-time IP and hostname safety for read-only
// infrastructure health probes ([W2-P0-10]).
//
// Unlike webhook SSRF rules, RFC1918 private addresses are allowed because
// probing internal infrastructure is the collector's job. Loopback, link-local
// (169.254.0.0/16, fe80::/10), AWS IPv6 IMDS (fd00:ec2::254), Alibaba Cloud
// metadata (100.100.100.200), unspecified, multicast, and cloud metadata
// hostnames are ALWAYS denied — even if AllowCIDRs is configured.
type ProbeSSRFPolicy struct {
	AllowCIDRs []netip.Prefix

	// allowLoopbackForTests is strictly for in-process httptest/net.Listen unit
	// tests and is never exposed via CLI flags or external configuration.
	allowLoopbackForTests bool
}

// ParseAllowCIDRs parses a comma-separated list of CIDR prefixes for --allow-cidrs.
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
			return nil, errors.New("--allow-cidrs contains an empty CIDR entry")
		}
		pfx, err := netip.ParsePrefix(token)
		if err != nil {
			return nil, fmt.Errorf("--allow-cidrs invalid CIDR %q: %w", token, err)
		}
		out = append(out, pfx.Masked())
	}
	return out, nil
}

// IsDeniedProbeHostname reports whether host is a cloud metadata or loopback
// hostname that must never be probed.
func IsDeniedProbeHostname(host string) bool {
	normalized := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if normalized == "" {
		return true
	}
	if _, denied := deniedProbeExactHostnames[normalized]; denied {
		return true
	}
	for _, suffix := range deniedProbeHostnameSuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

// IsDeniedProbeAddr reports whether addr is unconditionally forbidden as a
// health-probe target IP address ([W1-P0-8], [W1-P0-12]).
func IsDeniedProbeAddr(addr netip.Addr) bool {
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

// ValidateAddr enforces the always-deny set first, then checks optional AllowCIDRs.
func (p ProbeSSRFPolicy) ValidateAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrProbeTargetBlocked)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IPv6 address", ErrProbeTargetBlocked)
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() {
		if !p.allowLoopbackForTests {
			return fmt.Errorf("%w: loopback address", ErrProbeTargetBlocked)
		}
	} else if IsDeniedProbeAddr(addr) {
		return fmt.Errorf("%w: restricted address", ErrProbeTargetBlocked)
	}
	if len(p.AllowCIDRs) > 0 {
		for _, pfx := range p.AllowCIDRs {
			if pfx.Contains(addr) {
				return nil
			}
		}
		return fmt.Errorf("%w: address outside --allow-cidrs", ErrProbeTargetBlocked)
	}
	return nil
}

// ValidateHostname checks metadata hostname denylists and IP-literal targets
// before dialing or DNS resolution.
func (p ProbeSSRFPolicy) ValidateHostname(host string) error {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return fmt.Errorf("%w: empty host", ErrProbeTargetBlocked)
	}
	if strings.ContainsAny(trimmed, " \t\r\n/@\\") {
		return fmt.Errorf("%w: malformed host", ErrProbeTargetBlocked)
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return p.ValidateAddr(addr)
	}
	if IsDeniedProbeHostname(trimmed) {
		if p.allowLoopbackForTests && strings.EqualFold(strings.TrimSuffix(trimmed, "."), "localhost") {
			return nil
		}
		return fmt.Errorf("%w: restricted metadata or loopback hostname", ErrProbeTargetBlocked)
	}
	return nil
}

// DialControl is wired into net.Dialer.Control so resolved IPs are checked at
// socket connect time, defeating DNS rebinding attacks ([W2-P0-10]).
func (p ProbeSSRFPolicy) DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid dial address", ErrProbeTargetBlocked)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: non-IP dial address", ErrProbeTargetBlocked)
	}
	return p.ValidateAddr(addr)
}

// NewDialer constructs a net.Dialer enforcing p.DialControl on every connection.
func (p ProbeSSRFPolicy) NewDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: p.DialControl,
	}
}
