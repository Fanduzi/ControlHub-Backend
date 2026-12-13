package dbdiag

import (
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/netprobe"
)

func TestParseAndHardenPGDSN_StrictSecurityAndPinning(t *testing.T) {
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
		MaxTimeout:   5 * time.Second,
	}
	nonProdPolicy := DSNPolicy{
		IsProduction:    false,
		SSRF:            netprobe.SSRFPolicy{AllowPrivate: true, AllowLoopbackForTests: true},
		AllowUnixSocket: true,
		MaxTimeout:      5 * time.Second,
	}

	// Valid production DSN with sslmode=verify-full and matching pin.
	pin := &TargetPin{Host: "pg-prod.internal", Port: 5432}
	cfg, host, port, err := ParseAndHardenPGDSN(
		"postgres://diag_ro:pass@pg-prod.internal:5432/postgres?sslmode=verify-full&connect_timeout=30",
		prodPolicy,
		pin,
		true,
	)
	if err != nil {
		t.Fatalf("valid prod PG DSN failed: %v", err)
	}
	if host != "pg-prod.internal" || port != 5432 {
		t.Fatalf("host:port = %s:%d, want pg-prod.internal:5432", host, port)
	}
	if cfg.ConnectTimeout > 5*time.Second {
		t.Fatalf("ConnectTimeout = %v, want <= 5s", cfg.ConnectTimeout)
	}
	if cfg.RuntimeParams["default_transaction_read_only"] != "on" {
		t.Fatalf("expected default_transaction_read_only=on for readOnly=true, got %q", cfg.RuntimeParams["default_transaction_read_only"])
	}

	cases := []struct {
		name    string
		dsn     string
		policy  DSNPolicy
		pin     *TargetPin
		wantErr error
	}{
		{
			name:    "reject multi-host URL",
			dsn:     "postgres://diag_ro:pass@pg1.internal:5432,pg2.internal:5432/postgres?sslmode=verify-full",
			policy:  prodPolicy,
			wantErr: ErrDSNInvalid,
		},
		{
			name:    "reject multi-host keyword",
			dsn:     "host=pg1.internal,pg2.internal port=5432 user=diag_ro dbname=postgres sslmode=verify-full",
			policy:  prodPolicy,
			wantErr: ErrDSNInvalid,
		},
		{
			name:    "reject missing explicit port",
			dsn:     "postgres://diag_ro:pass@pg-prod.internal/postgres?sslmode=verify-full",
			policy:  prodPolicy,
			wantErr: ErrDSNInvalid,
		},
		{
			name:    "reject unix socket in prod",
			dsn:     "postgres://diag_ro:pass@/postgres?host=/var/run/postgresql",
			policy:  prodPolicy,
			wantErr: ErrDSNInvalid,
		},
		{
			name:    "reject sslmode=require in prod (must verify-full)",
			dsn:     "postgres://diag_ro:pass@pg-prod.internal:5432/postgres?sslmode=require",
			policy:  prodPolicy,
			wantErr: ErrDSNTLSRequired,
		},
		{
			name:    "reject sslmode=disable in prod",
			dsn:     "postgres://diag_ro:pass@pg-prod.internal:5432/postgres?sslmode=disable",
			policy:  prodPolicy,
			wantErr: ErrDSNTLSRequired,
		},
		{
			name:    "reject host/port pin mismatch",
			dsn:     "postgres://diag_ro:pass@pg-other.internal:5432/postgres?sslmode=verify-full",
			policy:  prodPolicy,
			pin:     pin,
			wantErr: ErrDSNHostPortMismatch,
		},
		{
			name:    "reject loopback SSRF in prod",
			dsn:     "postgres://diag_ro:pass@127.0.0.1:5432/postgres?sslmode=verify-full",
			policy:  prodPolicy,
			wantErr: ErrDSNTargetBlocked,
		},
		{
			name:    "reject cloud metadata SSRF",
			dsn:     "postgres://diag_ro:pass@169.254.169.254:5432/postgres?sslmode=verify-full",
			policy:  prodPolicy,
			wantErr: ErrDSNTargetBlocked,
		},
		{
			name:    "reject unix socket when target pinned even in nonprod",
			dsn:     "host=/var/run/postgresql user=diag_ro dbname=postgres",
			policy:  nonProdPolicy,
			pin:     pin,
			wantErr: ErrDSNHostPortMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := ParseAndHardenPGDSN(tc.dsn, tc.policy, tc.pin, true)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}

	// Nonprod allows explicit loopback + sslmode=disable and unix socket without pin.
	if _, _, _, err := ParseAndHardenPGDSN("postgres://diag_ro:pass@127.0.0.1:5432/postgres?sslmode=disable", nonProdPolicy, nil, false); err != nil {
		t.Fatalf("nonprod loopback DSN should succeed: %v", err)
	}
	if _, _, _, err := ParseAndHardenPGDSN("host=/var/run/postgresql user=diag_ro dbname=postgres", nonProdPolicy, nil, true); err != nil {
		t.Fatalf("nonprod unix socket without pin should succeed: %v", err)
	}
}
