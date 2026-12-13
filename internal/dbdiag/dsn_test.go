package dbdiag

import (
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

func TestParseAndHardenMySQLDSN_SecurityGuards(t *testing.T) {
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
	}
	nonProdPolicy := DSNPolicy{
		IsProduction: false,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
	}

	t.Run("production accepts valid TLS private TCP DSN and clamps timeouts", func(t *testing.T) {
		cfg, host, port, err := ParseAndHardenMySQLDSN(
			"diag_ro:p@ssword@tcp(10.20.30.40:3306)/?tls=true&timeout=30s&readTimeout=25s&writeTimeout=15s",
			prodPolicy,
			&TargetPin{Host: "10.20.30.40", Port: 3306},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if host != "10.20.30.40" || port != 3306 {
			t.Fatalf("host:port = %s:%d, want 10.20.30.40:3306", host, port)
		}
		if cfg.Timeout != 5*time.Second || cfg.ReadTimeout != 5*time.Second || cfg.WriteTimeout != 5*time.Second {
			t.Fatalf("timeouts not clamped: %v %v %v", cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout)
		}
		if cfg.MultiStatements || cfg.AllowAllFiles || cfg.InterpolateParams || cfg.DialFunc == nil {
			t.Fatalf("hardening flags not enforced: multi=%v files=%v interp=%v dial=%v",
				cfg.MultiStatements, cfg.AllowAllFiles, cfg.InterpolateParams, cfg.DialFunc != nil)
		}
		if cfg.Params["time_zone"] != "'SYSTEM'" {
			t.Fatalf("expected session time_zone='SYSTEM' to match InnoDB host clock, got %q", cfg.Params["time_zone"])
		}
	})

	t.Run("production rejects missing or weak TLS", func(t *testing.T) {
		for _, dsn := range []string{
			"diag_ro:pw@tcp(10.20.30.40:3306)/",
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=false",
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=skip-verify",
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=preferred",
		} {
			if _, _, _, err := ParseAndHardenMySQLDSN(dsn, prodPolicy, nil); !errors.Is(err, ErrDSNTLSRequired) {
				t.Fatalf("dsn %q: got err=%v, want ErrDSNTLSRequired", dsn, err)
			}
		}
	})

	t.Run("rejects dangerous mysql driver flags and missing port", func(t *testing.T) {
		for _, dsn := range []string{
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=true&multiStatements=true",
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=true&allowAllFiles=true",
			"diag_ro:pw@tcp(10.20.30.40:3306)/?tls=true&interpolateParams=true",
			"diag_ro:pw@tcp(10.20.30.40)/?tls=true",
			"diag_ro:pw@unix(/tmp/mysql.sock)/?tls=true",
		} {
			if _, _, _, err := ParseAndHardenMySQLDSN(dsn, prodPolicy, nil); !errors.Is(err, ErrDSNInvalid) {
				t.Fatalf("dsn %q: got err=%v, want ErrDSNInvalid", dsn, err)
			}
		}
	})

	t.Run("blocks loopback, IMDS, link-local, NAT64, Teredo, metadata hostnames", func(t *testing.T) {
		for _, host := range []string{
			"127.0.0.1",
			"localhost",
			"169.254.169.254",
			"[fd00:ec2::254]",
			"100.100.100.200",
			"[64:ff9b::10.0.0.1]",
			"[2001:0000:4136:e378:8000:63bf:3fff:fdd2]",
			"[fe80::1%eth0]",
			"metadata.google.internal",
		} {
			dsn := "diag_ro:pw@tcp(" + host + ":3306)/?tls=true"
			if _, _, _, err := ParseAndHardenMySQLDSN(dsn, prodPolicy, nil); !errors.Is(err, ErrDSNTargetBlocked) {
				t.Fatalf("host %q: got err=%v, want ErrDSNTargetBlocked", host, err)
			}
		}
	})

	t.Run("enforces host and port pinning on drift", func(t *testing.T) {
		if _, _, _, err := ParseAndHardenMySQLDSN(
			"diag_ro:pw@tcp(10.20.30.41:3306)/?tls=true",
			prodPolicy,
			&TargetPin{Host: "10.20.30.40", Port: 3306},
		); !errors.Is(err, ErrDSNHostPortMismatch) {
			t.Fatalf("expected ErrDSNHostPortMismatch on host drift, got %v", err)
		}
		if _, _, _, err := ParseAndHardenMySQLDSN(
			"diag_ro:pw@tcp(10.20.30.40:3307)/?tls=true",
			prodPolicy,
			&TargetPin{Host: "10.20.30.40", Port: 3306},
		); !errors.Is(err, ErrDSNHostPortMismatch) {
			t.Fatalf("expected ErrDSNHostPortMismatch on port drift, got %v", err)
		}
	})

	t.Run("nonproduction allows loopback when opted in", func(t *testing.T) {
		_, host, port, err := ParseAndHardenMySQLDSN("diag_ro:pw@tcp(127.0.0.1:3306)/", nonProdPolicy, &TargetPin{Host: "127.0.0.1", Port: 3306})
		if err != nil || host != "127.0.0.1" || port != 3306 {
			t.Fatalf("nonprod loopback failed: host=%s port=%d err=%v", host, port, err)
		}
	})
}
