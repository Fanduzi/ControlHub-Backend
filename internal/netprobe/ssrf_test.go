package netprobe

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestSSRFPolicy_ServerDefaultFailClosedOnPrivateAndAlwaysDenied(t *testing.T) {
	// Zero-value policy: in-process server default (AllowPrivate == false).
	serverDefault := SSRFPolicy{}

	// Public routable address is permitted.
	if err := serverDefault.ValidateAddr(netip.MustParseAddr("93.184.216.34")); err != nil {
		t.Fatalf("expected public IP allowed, got %v", err)
	}

	// RFC1918, ULA, CGNAT, documentation, benchmark MUST be denied by default.
	privateOrSpecial := []string{
		"10.0.0.1",
		"10.255.255.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.1.10",
		"fc00::1",
		"fd12:3456:789a::1",
		"100.64.0.1",
		"100.127.255.254",
		"192.0.2.1",
		"198.51.100.1",
		"203.0.113.1",
		"2001:db8::1",
		"198.18.0.1",
		"::ffff:10.0.0.1",
		"::ffff:192.168.1.1",
	}
	for _, raw := range privateOrSpecial {
		addr := netip.MustParseAddr(raw)
		if err := serverDefault.ValidateAddr(addr); !errors.Is(err, ErrTargetBlocked) {
			t.Errorf("serverDefault.ValidateAddr(%s) = %v, want ErrTargetBlocked", raw, err)
		}
	}

	// Least-privilege AllowCIDRs permits only the configured VPC slice, never other private ranges or always-denied.
	allowVPC, err := ParseAllowCIDRs("10.20.0.0/16")
	if err != nil {
		t.Fatalf("ParseAllowCIDRs: %v", err)
	}
	scopedVPC := SSRFPolicy{AllowPrivate: false, AllowCIDRs: allowVPC}
	if err := scopedVPC.ValidateAddr(netip.MustParseAddr("10.20.5.5")); err != nil {
		t.Fatalf("expected 10.20.5.5 allowed inside AllowCIDRs, got %v", err)
	}
	for _, denied := range []string{"10.21.5.5", "192.168.1.1", "169.254.169.254", "127.0.0.1"} {
		if err := scopedVPC.ValidateAddr(netip.MustParseAddr(denied)); !errors.Is(err, ErrTargetBlocked) {
			t.Errorf("scopedVPC.ValidateAddr(%s) = %v, want ErrTargetBlocked", denied, err)
		}
	}

	// Always-denied addresses MUST stay blocked even when AllowPrivate=true and AllowCIDRs=0.0.0.0/0,::/0.
	allowAll, err := ParseAllowCIDRs("0.0.0.0/0,::/0")
	if err != nil {
		t.Fatalf("ParseAllowCIDRs allowAll: %v", err)
	}
	permissive := SSRFPolicy{AllowPrivate: true, AllowCIDRs: allowAll}
	alwaysDenied := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"fe80::1",
		"fe80::1%en0",
		"fd00:ec2::254",
		"fd00:ec2::254%eth0",
		"100.100.100.200",
		"::ffff:100.100.100.200",
		"64:ff9b::169.254.169.254",
		"64:ff9b::100.100.100.200",
		"64:ff9b:1::127.0.0.1",
		"2002:c0a8:0101::1",
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2",
		"0.0.0.0",
		"0.0.0.1",
		"::",
		"240.0.0.1",
		"100::1",
		"255.255.255.255",
		"224.0.0.1",
		"ff02::1",
		"fec0::1",
		"::10.0.0.1",
		"::ffff:0:169.254.169.254",
		"192.88.99.1",
	}
	for _, raw := range alwaysDenied {
		addr := netip.MustParseAddr(raw)
		if err := permissive.ValidateAddr(addr); !errors.Is(err, ErrTargetBlocked) {
			t.Errorf("permissive.ValidateAddr(%s) = %v, want ErrTargetBlocked", raw, err)
		}
		if err := permissive.DialControl("tcp", net.JoinHostPort(raw, "443"), nil); !errors.Is(err, ErrTargetBlocked) {
			t.Errorf("permissive.DialControl(%s) = %v, want ErrTargetBlocked", raw, err)
		}
	}

	// Metadata & loopback hostnames always denied.
	for _, host := range []string{
		"localhost",
		"api.localhost",
		"metadata.google.internal",
		"metadata.google.internal.",
		"metadata.goog",
		"METADATA.TENCENTYUN.COM",
		"metadata.azure.internal",
		"instance-data",
		"instance-data.ec2.internal",
	} {
		if err := permissive.ValidateHostname(host); !errors.Is(err, ErrTargetBlocked) {
			t.Errorf("permissive.ValidateHostname(%q) = %v, want ErrTargetBlocked", host, err)
		}
	}
}

func TestResolveTarget_UsesTargetHostForServiceOnlyAndNeverRepositoryURL(t *testing.T) {
	serviceHost := "payments-api.internal.example"
	port := 8443
	path := "/healthz"

	svc := model.Resource{ID: 10, ResourceType: model.ResourceTypeService, Name: "payments-api"}
	// Even if profile carries repositoryUrl, it must NEVER be probed.
	svcProfile := map[string]any{"repositoryUrl": "https://git.internal.example/payments"}
	cfg := &model.ResourceProbeConfig{
		ResourceID: 10,
		Protocol:   model.ProbeProtocolHTTPS,
		Port:       &port,
		Path:       &path,
		TargetHost: &serviceHost,
		Enabled:    true,
	}

	target, reason, ok := ResolveTarget(svc, svcProfile, cfg)
	if !ok {
		t.Fatalf("expected service targetHost resolved, got reason=%q", reason)
	}
	if target.Host != serviceHost || target.Port != 8443 || target.Path != "/healthz" {
		t.Fatalf("unexpected resolved target: %+v", target)
	}

	// Without targetHost, repositoryUrl must NOT be extracted.
	cfgNoHost := &model.ResourceProbeConfig{ResourceID: 10, Protocol: model.ProbeProtocolHTTPS, Enabled: true}
	if _, reason, ok := ResolveTarget(svc, svcProfile, cfgNoHost); ok || reason != "incomplete_profile" {
		t.Fatalf("expected incomplete_profile without targetHost, got ok=%v reason=%q", ok, reason)
	}

	// For database_instance, CMDB profile host remains authoritative even if TargetHost were somehow set.
	overrideHost := "rogue.example.com"
	dbRes := model.Resource{ID: 20, ResourceType: model.ResourceTypeDatabaseInstance, Name: "orders-mysql"}
	dbProfile := map[string]any{"host": "10.0.1.50", "port": 3306}
	dbCfg := &model.ResourceProbeConfig{ResourceID: 20, Protocol: model.ProbeProtocolTCP, TargetHost: &overrideHost, Enabled: true}
	dbTarget, _, ok := ResolveTarget(dbRes, dbProfile, dbCfg)
	if !ok || dbTarget.Host != "10.0.1.50" {
		t.Fatalf("expected CMDB profile host 10.0.1.50 for database_instance, got %+v (ok=%v)", dbTarget, ok)
	}
}
