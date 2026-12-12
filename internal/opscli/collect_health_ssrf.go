package opscli

import (
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

// ErrProbeTargetBlocked indicates a probe target hostname or resolved IP was
// rejected by the collector's dial-time SSRF policy.
var ErrProbeTargetBlocked = netprobe.ErrTargetBlocked

// ProbeSSRFPolicy enforces dial-time IP and hostname safety for external
// VPC CLI collectors (`controlhub collect health`, `collect k8s`, `collect cloud`).
// Unlike the in-process server scheduler, external collectors explicitly allow
// RFC1918 private addresses while unconditionally denying loopback, link-local,
// IMDS, NAT64, tunneling, zoned IPv6, and cloud metadata hostnames.
type ProbeSSRFPolicy struct {
	AllowCIDRs []netip.Prefix

	// allowLoopbackForTests is strictly for in-process httptest/net.Listen unit
	// tests and is never exposed via CLI flags or external configuration.
	allowLoopbackForTests bool
}

func (p ProbeSSRFPolicy) toNetprobe() netprobe.SSRFPolicy {
	return netprobe.SSRFPolicy{
		AllowPrivate:          true,
		AllowCIDRs:            p.AllowCIDRs,
		AllowLoopbackForTests: p.allowLoopbackForTests,
	}
}

// ParseAllowCIDRs parses a comma-separated list of CIDR prefixes for --allow-cidrs.
func ParseAllowCIDRs(raw string) ([]netip.Prefix, error) {
	return netprobe.ParseAllowCIDRs(raw)
}

// IsDeniedProbeHostname reports whether host is a cloud metadata or loopback hostname.
func IsDeniedProbeHostname(host string) bool {
	return netprobe.IsDeniedHostname(host)
}

// IsDeniedProbeAddr reports whether addr is unconditionally forbidden as a probe target IP.
func IsDeniedProbeAddr(addr netip.Addr) bool {
	return netprobe.IsAlwaysDeniedAddr(addr)
}

// ValidateAddr enforces the always-deny set first, then checks optional AllowCIDRs.
func (p ProbeSSRFPolicy) ValidateAddr(addr netip.Addr) error {
	return p.toNetprobe().ValidateAddr(addr)
}

// ValidateHostname checks metadata hostname denylists and IP-literal targets.
func (p ProbeSSRFPolicy) ValidateHostname(host string) error {
	return p.toNetprobe().ValidateHostname(host)
}

// DialControl is wired into net.Dialer.Control to enforce dial-time IP checks.
func (p ProbeSSRFPolicy) DialControl(network string, address string, c syscall.RawConn) error {
	return p.toNetprobe().DialControl(network, address, c)
}

// NewDialer constructs a net.Dialer enforcing p.DialControl on every connection.
func (p ProbeSSRFPolicy) NewDialer(timeout time.Duration) *net.Dialer {
	return p.toNetprobe().NewDialer(timeout)
}
