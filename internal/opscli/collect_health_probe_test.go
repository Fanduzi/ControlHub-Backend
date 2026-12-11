package opscli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestProbeSSRFPolicy_AlwaysDeniesLoopbackAndCloudMetadata(t *testing.T) {
	allowAllV4, err := ParseAllowCIDRs("0.0.0.0/0,::/0")
	if err != nil {
		t.Fatalf("ParseAllowCIDRs: %v", err)
	}

	policies := []struct {
		name   string
		policy ProbeSSRFPolicy
	}{
		{name: "default", policy: ProbeSSRFPolicy{}},
		{name: "allow-all-cidrs-must-not-override-denylist", policy: ProbeSSRFPolicy{AllowCIDRs: allowAllV4}},
	}

	deniedIPs := []string{
		"127.0.0.1",
		"127.0.1.5",
		"::1",
		"169.254.169.254",
		"169.254.0.1",
		"fe80::1",
		"fd00:ec2::254",
		"100.100.100.200", // Alibaba Cloud metadata inside CGNAT
		"0.0.0.0",
		"::",
		"224.0.0.1",
		"ff02::1",
		"255.255.255.255",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:100.100.100.200",
	}

	for _, tc := range policies {
		t.Run(tc.name, func(t *testing.T) {
			for _, ip := range deniedIPs {
				addr := netip.MustParseAddr(ip)
				if err := tc.policy.ValidateAddr(addr); !errors.Is(err, ErrProbeTargetBlocked) {
					t.Errorf("ValidateAddr(%s) = %v, want ErrProbeTargetBlocked", ip, err)
				}
				dialAddr := net.JoinHostPort(ip, "80")
				if err := tc.policy.DialControl("tcp", dialAddr, nil); !errors.Is(err, ErrProbeTargetBlocked) {
					t.Errorf("DialControl(%s) = %v, want ErrProbeTargetBlocked", dialAddr, err)
				}
			}
			for _, host := range []string{
				"localhost",
				"sub.localhost",
				"metadata.google.internal",
				"metadata.google.internal.",
				"METADATA.TENCENTYUN.COM",
				"metadata.goog",
				"instance-data.ec2.internal",
			} {
				if err := tc.policy.ValidateHostname(host); !errors.Is(err, ErrProbeTargetBlocked) {
					t.Errorf("ValidateHostname(%q) = %v, want ErrProbeTargetBlocked", host, err)
				}
			}
		})
	}

	t.Run("allows RFC1918 by default and restricts via --allow-cidrs", func(t *testing.T) {
		defaultPolicy := ProbeSSRFPolicy{}
		for _, ip := range []string{"10.0.0.5", "172.16.12.34", "192.168.10.20", "93.184.216.34"} {
			if err := defaultPolicy.ValidateAddr(netip.MustParseAddr(ip)); err != nil {
				t.Errorf("default policy rejected %s: %v", ip, err)
			}
		}

		restrictedCIDRs, err := ParseAllowCIDRs("10.0.0.0/8, 172.16.0.0/12")
		if err != nil {
			t.Fatalf("ParseAllowCIDRs: %v", err)
		}
		restricted := ProbeSSRFPolicy{AllowCIDRs: restrictedCIDRs}
		if err := restricted.ValidateAddr(netip.MustParseAddr("10.1.2.3")); err != nil {
			t.Errorf("expected 10.1.2.3 allowed, got %v", err)
		}
		if err := restricted.ValidateAddr(netip.MustParseAddr("192.168.1.10")); !errors.Is(err, ErrProbeTargetBlocked) {
			t.Errorf("expected 192.168.1.10 blocked outside allow-cidrs, got %v", err)
		}
	})

	t.Run("default dialer rejects loopback listener at connect time", func(t *testing.T) {
		port, closeFn := startLoopbackTCPListener(t)
		defer closeFn()
		exec := &probeExecutor{
			policy:  ProbeSSRFPolicy{},
			timeout: time.Second,
			nowFn:   time.Now,
			limiter: newHostProbeLimiter(),
		}
		status, _, summary := exec.execute(context.Background(), resolvedProbeTarget{
			Protocol: model.ProbeProtocolTCP,
			Host:     "127.0.0.1",
			Port:     port,
		})
		if status != model.HealthStatusCritical || !strings.Contains(summary, "SSRF") {
			t.Fatalf("expected SSRF block on 127.0.0.1, got status=%s summary=%q", status, summary)
		}
	})
}

func TestHardenedHTTPProbe_NoBearerTokenNoRedirectsAndBodyCapped(t *testing.T) {
	const collectorToken = "chmp_collector_secret_must_never_leak_to_targets"

	var (
		mu              sync.Mutex
		seenAuthHeaders []string
		redirectTarget  int
	)

	redirectSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		redirectTarget++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectSink.Close()

	probeTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("SENSITIVE_PROBE_BODY_" + strings.Repeat("x", 8192)))
		case "/redirect":
			http.Redirect(w, r, redirectSink.URL, http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer probeTarget.Close()

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(probeTarget.URL, "http://"))
	if err != nil {
		t.Fatalf("split probe target port: %v", err)
	}
	targetPort, _ := strconv.Atoi(portStr)
	healthPath := "/healthz"
	redirectPath := "/redirect"
	expected200 := 200

	var (
		obsMu  sync.Mutex
		posted = make(map[uint64]model.HealthObservation)
	)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+collectorToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/resource-probe-configs":
			_ = json.NewEncoder(w).Encode(model.ResourceProbeConfigListResponse{
				Items: []model.ResourceProbeConfig{
					{
						ResourceID:     101,
						ResourceType:   model.ResourceTypeHost,
						ResourceName:   "web-host-01",
						EnvironmentID:  1,
						Protocol:       model.ProbeProtocolHTTP,
						Port:           &targetPort,
						Path:           &healthPath,
						ExpectedStatus: &expected200,
						Enabled:        true,
					},
					{
						ResourceID:     102,
						ResourceType:   model.ResourceTypeVirtualIP,
						ResourceName:   "vip-redirect-02",
						EnvironmentID:  1,
						Protocol:       model.ProbeProtocolHTTP,
						Port:           &targetPort,
						Path:           &redirectPath,
						ExpectedStatus: &expected200,
						Enabled:        true,
					},
					{
						ResourceID:     103,
						ResourceType:   model.ResourceTypeService,
						ResourceName:   "payments-svc",
						EnvironmentID:  1,
						Protocol:       model.ProbeProtocolHTTPS,
						Path:           &healthPath,
						ExpectedStatus: &expected200,
						Enabled:        true,
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/resources":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":    []model.Resource{},
				"pageInfo": model.PageInfo{Page: 1, PageSize: 200},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/resources/101/profile":
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID:   101,
				ResourceType: model.ResourceTypeHost,
				Profile:      map[string]any{"hostname": "web-01", "ipAddress": "127.0.0.1"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/resources/102/profile":
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID:   102,
				ResourceType: model.ResourceTypeVirtualIP,
				Profile:      map[string]any{"ipAddress": "127.0.0.1"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/resources/103/profile":
			// repositoryUrl MUST NEVER be probed ([W2-P0-8]).
			_ = json.NewEncoder(w).Encode(model.ResourceProfileResponse{
				ResourceID:   103,
				ResourceType: model.ResourceTypeService,
				Profile:      map[string]any{"systemName": "payments", "repositoryUrl": probeTarget.URL + "/healthz"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/health-observations"):
			idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/resources/"), "/health-observations")
			id, _ := strconv.ParseUint(idStr, 10, 64)
			var obs model.HealthObservation
			if err := json.NewDecoder(r.Body).Decode(&obs); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			obsMu.Lock()
			posted[id] = obs
			obsMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiServer.Close()

	var out bytes.Buffer
	summary, err := RunCollectHealth(context.Background(), CollectHealthConfig{
		ServerURL:             apiServer.URL,
		Token:                 collectorToken,
		Timeout:               2 * time.Second,
		Concurrency:           4,
		allowLoopbackForTests: true,
	}, &out)
	if err != nil {
		t.Fatalf("RunCollectHealth: %v\n%s", err, out.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenAuthHeaders) != 2 {
		t.Fatalf("expected exactly 2 HTTP probe calls (host + vip, NOT service.repositoryUrl), got %d", len(seenAuthHeaders))
	}
	for i, auth := range seenAuthHeaders {
		if auth != "" {
			t.Fatalf("probe request %d leaked Authorization header: %q", i, auth)
		}
	}
	if redirectTarget != 0 {
		t.Fatalf("redirect target was contacted %d times; redirects MUST NOT be followed", redirectTarget)
	}
	if strings.Contains(out.String(), "SENSITIVE_PROBE_BODY") || strings.Contains(out.String(), collectorToken) {
		t.Fatalf("collector output leaked response body or bearer token:\n%s", out.String())
	}

	obsMu.Lock()
	defer obsMu.Unlock()
	if posted[101].Status != model.HealthStatusHealthy {
		t.Fatalf("resource 101 status = %q, want healthy", posted[101].Status)
	}
	if posted[102].Status != model.HealthStatusCritical {
		t.Fatalf("resource 102 (302 redirect) status = %q, want critical", posted[102].Status)
	}
	if _, probedSvc := posted[103]; probedSvc {
		t.Fatalf("service 103 must NEVER probe repositoryUrl; expected skipped")
	}
	if summary.Probed != 2 || summary.SkippedIncomplete != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}

func TestMultiProtocolProbes_DNSAndTLSExpiryThresholds(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("DNS probe NXDOMAIN critical and healthy lookup without dialing CNAME", func(t *testing.T) {
		execOK := &probeExecutor{
			policy:  ProbeSSRFPolicy{},
			timeout: time.Second,
			nowFn:   func() time.Time { return now },
			lookupHost: func(_ context.Context, host string) ([]string, error) {
				if host != "api.internal.example" {
					t.Errorf("unexpected host lookup: %q", host)
				}
				return []string{"10.10.0.5"}, nil
			},
			limiter: newHostProbeLimiter(),
		}
		status, _, summary := execOK.execute(context.Background(), resolvedProbeTarget{
			Protocol: model.ProbeProtocolDNS,
			Host:     "api.internal.example",
		})
		if status != model.HealthStatusHealthy {
			t.Fatalf("DNS ok: got status=%s summary=%q", status, summary)
		}

		execNX := &probeExecutor{
			policy:  ProbeSSRFPolicy{},
			timeout: time.Second,
			nowFn:   func() time.Time { return now },
			lookupHost: func(_ context.Context, _ string) ([]string, error) {
				return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
			},
			limiter: newHostProbeLimiter(),
		}
		status, _, summary = execNX.execute(context.Background(), resolvedProbeTarget{
			Protocol: model.ProbeProtocolDNS,
			Host:     "missing.internal.example",
		})
		if status != model.HealthStatusCritical || !strings.Contains(summary, "nxdomain") {
			t.Fatalf("DNS NXDOMAIN: got status=%s summary=%q", status, summary)
		}
	})

	t.Run("TLS probe verifies cert chain, SNI override, and 14d/3d expiry thresholds", func(t *testing.T) {
		caCert, caKey, caPool := generateTestCA(t, now)

		cases := []struct {
			name          string
			dnsNames      []string
			notBefore     time.Time
			notAfter      time.Time
			tlsServerName string
			useCA         bool
			wantStatus    model.HealthStatus
		}{
			{
				name:          "valid_30d_healthy",
				dnsNames:      []string{"db.internal.example"},
				notBefore:     now.Add(-24 * time.Hour),
				notAfter:      now.Add(30 * 24 * time.Hour),
				tlsServerName: "db.internal.example",
				useCA:         true,
				wantStatus:    model.HealthStatusHealthy,
			},
			{
				name:          "expiring_10d_warning",
				dnsNames:      []string{"db.internal.example"},
				notBefore:     now.Add(-24 * time.Hour),
				notAfter:      now.Add(10 * 24 * time.Hour),
				tlsServerName: "db.internal.example",
				useCA:         true,
				wantStatus:    model.HealthStatusWarning,
			},
			{
				name:          "expiring_2d_critical",
				dnsNames:      []string{"db.internal.example"},
				notBefore:     now.Add(-24 * time.Hour),
				notAfter:      now.Add(48 * time.Hour),
				tlsServerName: "db.internal.example",
				useCA:         true,
				wantStatus:    model.HealthStatusCritical,
			},
			{
				name:          "expired_critical",
				dnsNames:      []string{"db.internal.example"},
				notBefore:     now.Add(-72 * time.Hour),
				notAfter:      now.Add(-1 * time.Hour),
				tlsServerName: "db.internal.example",
				useCA:         true,
				wantStatus:    model.HealthStatusCritical,
			},
			{
				name:          "untrusted_ca_critical",
				dnsNames:      []string{"db.internal.example"},
				notBefore:     now.Add(-24 * time.Hour),
				notAfter:      now.Add(30 * 24 * time.Hour),
				tlsServerName: "db.internal.example",
				useCA:         false,
				wantStatus:    model.HealthStatusCritical,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				leaf := generateTestLeafCert(t, caCert, caKey, tc.dnsNames, tc.notBefore, tc.notAfter)
				ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
					Certificates: []tls.Certificate{leaf},
					MinVersion:   tls.VersionTLS12,
				})
				if err != nil {
					t.Fatalf("tls.Listen: %v", err)
				}
				defer ln.Close()
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func(c net.Conn) {
							defer c.Close()
							_ = c.(*tls.Conn).Handshake()
						}(conn)
					}
				}()

				port := ln.Addr().(*net.TCPAddr).Port
				var pool *x509.CertPool
				if tc.useCA {
					pool = caPool
				} else {
					pool = x509.NewCertPool()
				}
				exec := &probeExecutor{
					policy:  ProbeSSRFPolicy{allowLoopbackForTests: true},
					timeout: 2 * time.Second,
					nowFn:   func() time.Time { return now },
					rootCAs: pool,
					limiter: newHostProbeLimiter(),
				}
				status, _, summary := exec.execute(context.Background(), resolvedProbeTarget{
					Protocol:      model.ProbeProtocolTLS,
					Host:          "127.0.0.1",
					Port:          port,
					TLSServerName: tc.tlsServerName,
				})
				if status != tc.wantStatus {
					t.Fatalf("%s: got status=%s (summary=%q), want %s", tc.name, status, summary, tc.wantStatus)
				}
			})
		}
	})
}

func TestParseCollectHealthFlags_AllowCIDRs(t *testing.T) {
	getenv := func(k string) string {
		if k == DefaultCollectorTokenEnv {
			return "chmp_token"
		}
		return ""
	}
	var errBuf bytes.Buffer
	cfg, err := ParseCollectHealthFlags([]string{"--allow-cidrs", "10.0.0.0/8,172.16.0.0/12"}, getenv, &errBuf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.AllowCIDRs) != 2 {
		t.Fatalf("AllowCIDRs len = %d, want 2", len(cfg.AllowCIDRs))
	}

	_, err = ParseCollectHealthFlags([]string{"--allow-cidrs", "not-a-cidr"}, getenv, &errBuf)
	if err == nil {
		t.Fatal("expected error for invalid --allow-cidrs")
	}
	var usageErr *CollectHealthUsageError
	if !errors.As(err, &usageErr) {
		t.Fatalf("expected CollectHealthUsageError, got %T", err)
	}
}

func generateTestCA(t *testing.T, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ControlHub Test CA"},
		NotBefore:             now.Add(-365 * 24 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return cert, key, pool
}

func generateTestLeafCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dnsNames []string, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der, ca.Raw},
		PrivateKey:  key,
	}
}
