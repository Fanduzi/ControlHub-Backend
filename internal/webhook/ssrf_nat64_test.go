package webhook

import (
	"net/netip"
	"testing"
)

func TestSSRFHardeningNAT64AndZonedIPv6(t *testing.T) {
	alwaysBlocked := []string{
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"fd00:ec2::254%eth0",
		"fe80::1%en0",
		"fd00:ec2::254",
		"100.100.100.200",
		"169.254.169.254",
		"127.0.0.1",
		"::1",
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
		"0.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"100::1",
		"2002:c0a8:0101::1",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2",
	}

	for _, raw := range alwaysBlocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !IsDisallowedAddr(addr) {
			t.Errorf("IsDisallowedAddr(%q) = false, want true", raw)
		}
		if !IsAlwaysDeniedInternalAddr(addr) {
			t.Errorf("IsAlwaysDeniedInternalAddr(%q) = false, want true", raw)
		}
	}

	// RFC1918 cluster IPs are allowed by IsAlwaysDeniedInternalAddr (for CA-pinned
	// K8s API clusters) while still blocked by public webhook IsDisallowedAddr.
	rfc1918 := netip.MustParseAddr("10.96.0.1")
	if !IsDisallowedAddr(rfc1918) {
		t.Fatal("IsDisallowedAddr(10.96.0.1) = false, want true")
	}
	if IsAlwaysDeniedInternalAddr(rfc1918) {
		t.Fatal("IsAlwaysDeniedInternalAddr(10.96.0.1) = true, want false (RFC1918 K8s cluster IP allowed)")
	}

	// ValidateURL must block NAT64, zoned IPv6, and cloud metadata hostnames even with allowPrivate=true.
	blockedURLs := []string{
		"https://[64:ff9b::169.254.169.254]/latest/meta-data/",
		"https://[64:ff9b::100.100.100.200]/latest/meta-data/",
		"https://[fd00:ec2::254%25eth0]/latest/meta-data/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.goog/computeMetadata/v1/",
	}
	for _, rawURL := range blockedURLs {
		if _, err := ValidateURL(rawURL, false); err == nil {
			t.Errorf("ValidateURL(%q, allowPrivate=false) = nil, want error", rawURL)
		}
		if _, err := ValidateURL(rawURL, true); err == nil {
			t.Errorf("ValidateURL(%q, allowPrivate=true) = nil, want error", rawURL)
		}
	}
}
