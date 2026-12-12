package netprobe

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Controlled TLS certificate verification error codes (ADR-5).
const (
	TLSVerifyErrExpired          = "cert_expired"
	TLSVerifyErrNotYetValid      = "cert_not_yet_valid"
	TLSVerifyErrHostnameMismatch = "hostname_mismatch"
	TLSVerifyErrUntrustedCA      = "untrusted_ca"
	TLSVerifyErrChainError       = "chain_error"
)

// DefaultTLSInspectTimeout bounds a handshake-only TLS certificate scan.
const DefaultTLSInspectTimeout = 5 * time.Second

// TLSInspectOptions configures a pure-Go handshake-only TLS certificate scan.
type TLSInspectOptions struct {
	Host       string
	Port       int
	ServerName string
	Policy     SSRFPolicy
	Timeout    time.Duration
	RootCAs    *x509.CertPool
	Now        func() time.Time
	Limiter    *HostLimiter
}

// TLSInspectResult carries bounded public leaf certificate metadata and
// explicit x509.Verify status captured without sending any HTTP bytes or tokens.
type TLSInspectResult struct {
	TargetHost        string
	Port              int
	ServerName        string
	SubjectCN         string
	IssuerCN          string
	SerialHex         string
	FingerprintSHA256 string
	TLSVersion        string
	NotBefore         *time.Time
	NotAfter          *time.Time
	DaysRemaining     *int
	ChainVerified     bool
	VerificationError string
	SANCount          int
	ScanStatus        string // "ok" or "error"
	LastError         string
	ScannedAt         time.Time
}

// InspectTLS performs a strictly handshake-only TLS connection using
// netprobe.SSRFPolicy dial control (ADR-5).
//
// InsecureSkipVerify is set ONLY during the handshake so expired, not-yet-valid,
// hostname-mismatched, and self-signed certificates still deliver their leaf
// PeerCertificates[0] metadata. Explicit leaf.Verify(x509.VerifyOptions{...})
// is ALWAYS executed inside VerifyConnection, and the connection is closed
// immediately without sending a single application byte.
func InspectTLS(ctx context.Context, opts TLSInspectOptions) TLSInspectResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC().Truncate(time.Microsecond)

	host := strings.TrimSpace(opts.Host)
	port := opts.Port
	if port <= 0 {
		port = 443
	}
	serverName := strings.TrimSpace(opts.ServerName)
	if serverName == "" {
		serverName = host
	}

	res := TLSInspectResult{
		TargetHost: host,
		Port:       port,
		ServerName: serverName,
		ScanStatus: "error",
		ScannedAt:  now,
	}
	if port < 1 || port > 65535 {
		res.LastError = "invalid tls port"
		return res
	}
	if err := opts.Policy.ValidateHostname(host); err != nil {
		res.LastError = "target blocked by SSRF policy"
		return res
	}

	release, err := opts.Limiter.Acquire(ctx, host)
	if err != nil {
		res.LastError = "scan canceled"
		return res
	}
	defer release()

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTLSInspectTimeout
	}
	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		mu       sync.Mutex
		captured *TLSInspectResult
	)

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		InsecureSkipVerify: true, // Handshake-only capture; explicit leaf.Verify runs below.
		Time:               func() time.Time { return now },
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no peer certificates presented")
			}
			leaf := cs.PeerCertificates[0]
			sum := sha256.Sum256(leaf.Raw)
			notBefore := leaf.NotBefore.UTC().Truncate(time.Microsecond)
			notAfter := leaf.NotAfter.UTC().Truncate(time.Microsecond)
			days := ComputeDaysRemaining(notAfter, now)

			interPool := x509.NewCertPool()
			for _, inter := range cs.PeerCertificates[1:] {
				interPool.AddCert(inter)
			}
			_, verifyErr := leaf.Verify(x509.VerifyOptions{
				DNSName:       serverName,
				Intermediates: interPool,
				Roots:         opts.RootCAs,
				CurrentTime:   now,
				KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
			chainVerified := verifyErr == nil
			verifyCode := ""
			if verifyErr != nil {
				verifyCode = classifyX509VerifyError(verifyErr)
			}

			snap := &TLSInspectResult{
				TargetHost:        host,
				Port:              port,
				ServerName:        serverName,
				SubjectCN:         extractLeafSubject(leaf),
				IssuerCN:          extractLeafIssuer(leaf),
				SerialHex:         extractSerialHex(leaf),
				FingerprintSHA256: hex.EncodeToString(sum[:]),
				TLSVersion:        formatTLSVersion(cs.Version),
				NotBefore:         &notBefore,
				NotAfter:          &notAfter,
				DaysRemaining:     &days,
				ChainVerified:     chainVerified,
				VerificationError: verifyCode,
				SANCount:          len(leaf.DNSNames) + len(leaf.IPAddresses),
				ScanStatus:        "ok",
				LastError:         verifyCode,
				ScannedAt:         now,
			}
			mu.Lock()
			captured = snap
			mu.Unlock()
			return nil
		},
	}

	netDialer := opts.Policy.NewDialer(timeout)
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	rawConn, err := netDialer.DialContext(scanCtx, "tcp", addr)
	if err != nil {
		res.LastError = classifyTLSScanDialError(err)
		return res
	}
	tlsConn := tls.Client(rawConn, tlsCfg)
	handshakeErr := tlsConn.HandshakeContext(scanCtx)
	// Close immediately without writing or reading any application payload.
	_ = tlsConn.Close()

	// Handshake failures strictly take precedence over any partial VerifyConnection
	// snapshot (e.g., peer sent a certificate then aborted before TLS 1.3 Finished).
	// Never return ScanStatus="ok" or ChainVerified=true on a failed handshake.
	if handshakeErr != nil {
		res.ScanStatus = "error"
		res.ChainVerified = false
		res.VerificationError = ""
		res.LastError = classifyTLSScanDialError(handshakeErr)
		return res
	}

	mu.Lock()
	snap := captured
	mu.Unlock()
	if snap != nil {
		return *snap
	}
	res.LastError = "missing peer certificate"
	return res
}

// ComputeDaysRemaining returns floor((notAfter - now) / 24h) so negative values
// accurately reflect expired certificates without rounding -0.5d up to 0.
func ComputeDaysRemaining(notAfter, now time.Time) int {
	return int(math.Floor(notAfter.Sub(now).Hours() / 24.0))
}

func classifyX509VerifyError(err error) string {
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &certInvalid) {
		switch certInvalid.Reason {
		case x509.Expired:
			if strings.Contains(strings.ToLower(certInvalid.Detail), "before") {
				return TLSVerifyErrNotYetValid
			}
			return TLSVerifyErrExpired
		default:
			return TLSVerifyErrChainError
		}
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return TLSVerifyErrHostnameMismatch
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return TLSVerifyErrUntrustedCA
	}
	return TLSVerifyErrChainError
}

func classifyTLSScanDialError(err error) string {
	if errors.Is(err, ErrTargetBlocked) {
		return "target blocked by SSRF policy"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "tls handshake timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "tls handshake timeout"
	}
	return "tls handshake failed"
}

func extractLeafSubject(leaf *x509.Certificate) string {
	if leaf == nil {
		return ""
	}
	if s := sanitizeMetaText(leaf.Subject.CommonName, 255); s != "" {
		return s
	}
	if len(leaf.DNSNames) > 0 {
		if s := sanitizeMetaText(leaf.DNSNames[0], 255); s != "" {
			return s
		}
	}
	return sanitizeMetaText(leaf.Subject.String(), 255)
}

func extractLeafIssuer(leaf *x509.Certificate) string {
	if leaf == nil {
		return ""
	}
	if s := sanitizeMetaText(leaf.Issuer.CommonName, 255); s != "" {
		return s
	}
	if len(leaf.Issuer.Organization) > 0 {
		if s := sanitizeMetaText(leaf.Issuer.Organization[0], 255); s != "" {
			return s
		}
	}
	return sanitizeMetaText(leaf.Issuer.String(), 255)
}

func extractSerialHex(leaf *x509.Certificate) string {
	if leaf == nil || leaf.SerialNumber == nil {
		return ""
	}
	raw := strings.ToLower(leaf.SerialNumber.Text(16))
	if len(raw) > 128 {
		return raw[:128]
	}
	return raw
}

func formatTLSVersion(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	default:
		return ""
	}
}

func sanitizeMetaText(raw string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}
