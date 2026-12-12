package netprobe

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestCertChain(t *testing.T, cn string, dnsNames []string, ips []net.IP, notBefore, notAfter time.Time, selfSigned bool) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "ControlHub Test Root CA"},
		NotBefore:             time.Now().Add(-365 * 24 * time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(0xabcdef1234),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	parent := caCert
	signer := caKey
	if selfSigned {
		parent = leafTmpl
		signer = leafKey
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, parent, &leafKey.PublicKey, signer)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return tls.Certificate{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}, pool
}

func startOneShotTLSServer(t *testing.T, cert tls.Certificate) (port int, bytesReceived *atomic.Int64, cleanup func()) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	})
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	var received atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				if tlsConn, ok := c.(*tls.Conn); ok {
					_ = tlsConn.Handshake()
				}
				n, _ := io.Copy(io.Discard, c)
				received.Add(n)
			}(conn)
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return tcpAddr.Port, &received, func() { _ = ln.Close() }
}

func TestInspectTLS_CapturesValidExpiredSelfSignedAndZeroAppBytes(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)
	loopbackPolicy := SSRFPolicy{AllowLoopbackForTests: true}

	t.Run("valid CA-signed certificate sends zero application bytes", func(t *testing.T) {
		cert, pool := generateTestCertChain(
			t, "payments.internal.example", []string{"payments.internal.example"}, nil,
			now.Add(-24*time.Hour), now.Add(45*24*time.Hour), false,
		)
		port, bytesRx, closeFn := startOneShotTLSServer(t, cert)
		defer closeFn()

		res := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       port,
			ServerName: "payments.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
			Timeout:    3 * time.Second,
		})
		if res.ScanStatus != "ok" || !res.ChainVerified || res.VerificationError != "" {
			t.Fatalf("unexpected valid scan result: %+v", res)
		}
		if res.SubjectCN != "payments.internal.example" || res.IssuerCN != "ControlHub Test Root CA" {
			t.Fatalf("unexpected subject/issuer: %+v", res)
		}
		if len(res.FingerprintSHA256) != 64 || res.SerialHex != "abcdef1234" {
			t.Fatalf("unexpected fingerprint/serial: fp=%q serial=%q", res.FingerprintSHA256, res.SerialHex)
		}
		if res.TLSVersion != "TLS 1.3" && res.TLSVersion != "TLS 1.2" {
			t.Fatalf("unexpected tls version: %q", res.TLSVersion)
		}
		if res.DaysRemaining == nil || *res.DaysRemaining != 45 {
			t.Fatalf("daysRemaining = %v, want 45", res.DaysRemaining)
		}
		// Give server goroutine a moment to observe EOF and confirm ZERO HTTP/app bytes were sent.
		time.Sleep(50 * time.Millisecond)
		if got := bytesRx.Load(); got != 0 {
			t.Fatalf("expected 0 application bytes sent during handshake-only TLS scan, got %d", got)
		}
	})

	t.Run("already-expired CA-signed certificate still yields exact NotAfter and negative days", func(t *testing.T) {
		notAfter := now.Add(-36 * time.Hour)
		cert, pool := generateTestCertChain(
			t, "expired.internal.example", []string{"expired.internal.example"}, nil,
			now.Add(-90*24*time.Hour), notAfter, false,
		)
		port, _, closeFn := startOneShotTLSServer(t, cert)
		defer closeFn()

		res := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       port,
			ServerName: "expired.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
		})
		if res.ScanStatus != "ok" {
			t.Fatalf("expected scanStatus=ok for expired cert capture, got %+v", res)
		}
		if res.ChainVerified {
			t.Fatal("expected ChainVerified=false for expired cert")
		}
		if res.VerificationError != TLSVerifyErrExpired {
			t.Fatalf("VerificationError = %q, want %q", res.VerificationError, TLSVerifyErrExpired)
		}
		if res.NotAfter == nil || !res.NotAfter.Equal(notAfter) {
			t.Fatalf("NotAfter = %v, want %v", res.NotAfter, notAfter)
		}
		if res.DaysRemaining == nil || *res.DaysRemaining != -2 {
			t.Fatalf("DaysRemaining = %v, want -2 (floor(-1.5d))", res.DaysRemaining)
		}
	})

	t.Run("self-signed certificate yields untrusted_ca and metadata", func(t *testing.T) {
		cert, pool := generateTestCertChain(
			t, "selfsigned.internal.example", []string{"selfsigned.internal.example"}, nil,
			now.Add(-24*time.Hour), now.Add(10*24*time.Hour), true,
		)
		port, _, closeFn := startOneShotTLSServer(t, cert)
		defer closeFn()

		res := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       port,
			ServerName: "selfsigned.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
		})
		if res.ScanStatus != "ok" || res.ChainVerified || res.VerificationError != TLSVerifyErrUntrustedCA {
			t.Fatalf("expected ok + untrusted_ca, got %+v", res)
		}
		if res.SubjectCN != "selfsigned.internal.example" || res.DaysRemaining == nil || *res.DaysRemaining != 10 {
			t.Fatalf("unexpected self-signed metadata: %+v", res)
		}
	})

	t.Run("hostname mismatch yields hostname_mismatch", func(t *testing.T) {
		cert, pool := generateTestCertChain(
			t, "other.internal.example", []string{"other.internal.example"}, nil,
			now.Add(-24*time.Hour), now.Add(30*24*time.Hour), false,
		)
		port, _, closeFn := startOneShotTLSServer(t, cert)
		defer closeFn()

		res := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       port,
			ServerName: "expected.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
		})
		if res.ScanStatus != "ok" || res.ChainVerified || res.VerificationError != TLSVerifyErrHostnameMismatch {
			t.Fatalf("expected ok + hostname_mismatch, got %+v", res)
		}
	})

	t.Run("default SSRF policy blocks loopback target", func(t *testing.T) {
		res := InspectTLS(context.Background(), TLSInspectOptions{
			Host:   "127.0.0.1",
			Port:   443,
			Policy: SSRFPolicy{},
		})
		if res.ScanStatus != "error" || res.LastError != "target blocked by SSRF policy" {
			t.Fatalf("expected SSRF block error, got %+v", res)
		}
	})

	t.Run("aborted TLS handshake after valid cert never returns ok or verified", func(t *testing.T) {
		cert, pool := generateTestCertChain(
			t, "abort.internal.example", []string{"abort.internal.example"}, nil,
			now.Add(-24*time.Hour), now.Add(60*24*time.Hour), false,
		)

		// Subcase 1: TLS 1.2 server aborts after VerifyConnection when client lacks mTLS cert.
		ln12, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tls12: %v", err)
		}
		defer ln12.Close()
		go func() {
			raw, aErr := ln12.Accept()
			if aErr != nil {
				return
			}
			defer raw.Close()
			_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
			srv := tls.Server(raw, &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12,
				MaxVersion:   tls.VersionTLS12,
				ClientAuth:   tls.RequireAnyClientCert,
			})
			_ = srv.Handshake()
		}()
		res12 := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       ln12.Addr().(*net.TCPAddr).Port,
			ServerName: "abort.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
		})
		if res12.ScanStatus != "error" || res12.ChainVerified || res12.LastError == "" {
			t.Fatalf("expected ScanStatus=error & ChainVerified=false on aborted TLS 1.2 handshake, got %+v", res12)
		}

		// Subcase 2: TLS 1.3 server sends valid certificate flight then truncates Finished and closes.
		ln13, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tls13: %v", err)
		}
		defer ln13.Close()
		go func() {
			raw, aErr := ln13.Accept()
			if aErr != nil {
				return
			}
			defer raw.Close()
			_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
			trunc := &tls13DropFinishedConn{Conn: raw}
			srv := tls.Server(trunc, &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS13,
				MaxVersion:   tls.VersionTLS13,
			})
			_ = srv.Handshake()
		}()
		res13 := InspectTLS(context.Background(), TLSInspectOptions{
			Host:       "127.0.0.1",
			Port:       ln13.Addr().(*net.TCPAddr).Port,
			ServerName: "abort.internal.example",
			Policy:     loopbackPolicy,
			RootCAs:    pool,
			Now:        func() time.Time { return now },
		})
		if res13.ScanStatus != "error" || res13.ChainVerified || res13.LastError == "" {
			t.Fatalf("expected ScanStatus=error & ChainVerified=false on truncated TLS 1.3 handshake, got %+v", res13)
		}
	})
}

// tls13DropFinishedConn forwards the TLS 1.3 ServerHello/Certificate flight while
// stripping the trailing Finished record and closing the socket so the client
// runs VerifyConnection on the valid cert before HandshakeContext fails.
type tls13DropFinishedConn struct {
	net.Conn
	aborted bool
}

func (c *tls13DropFinishedConn) Write(p []byte) (int, error) {
	if c.aborted {
		return 0, net.ErrClosed
	}
	// Go's TLS 1.3 server flushes ServerHello+CCS+EncryptedExtensions+Cert+CertVerify+Finished
	// in a single large buffer (>400 bytes). Drop the final 48 bytes (Finished record) and close.
	if len(p) > 400 {
		c.aborted = true
		cut := len(p) - 48
		_, _ = c.Conn.Write(p[:cut])
		_ = c.Conn.Close()
		return cut, net.ErrClosed
	}
	return c.Conn.Write(p)
}
