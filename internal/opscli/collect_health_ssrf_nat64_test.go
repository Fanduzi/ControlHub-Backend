package opscli

import (
	"net/netip"
	"testing"
)

func TestCollectHealthSSRFBlocksNAT64AndZonedIPv6(t *testing.T) {
	blocked := []string{
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
		"64:ff9b:1::127.0.0.1",
		"fd00:ec2::254%eth0",
		"fe80::1%en0",
		"0.0.0.1",
		"240.0.0.1",
		"100::1",
		"2002:c0a8:0101::1",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2",
	}
	strictPolicy := ProbeSSRFPolicy{}
	loopbackPolicy := ProbeSSRFPolicy{allowLoopbackForTests: true}
	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !IsDeniedProbeAddr(addr) {
			t.Errorf("IsDeniedProbeAddr(%q) = false, want true", raw)
		}
		if err := strictPolicy.ValidateAddr(addr); err == nil {
			t.Errorf("strictPolicy.ValidateAddr(%q) = nil, want error", raw)
		}
		if err := loopbackPolicy.ValidateAddr(addr); err == nil {
			t.Errorf("loopbackPolicy.ValidateAddr(%q) = nil, want error", raw)
		}
	}

	// RFC1918 targets remain probeable by the internal collector.
	if err := strictPolicy.ValidateAddr(netip.MustParseAddr("10.1.2.3")); err != nil {
		t.Fatalf("strictPolicy.ValidateAddr(10.1.2.3) = %v, want nil", err)
	}
}
