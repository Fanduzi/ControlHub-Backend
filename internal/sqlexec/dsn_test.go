package sqlexec

import (
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

func TestValidateExecutionDSN_SafetyAndPinning(t *testing.T) {
	prodPolicy := DSNPolicy{
		IsProduction: true,
		SSRF:         netprobe.SSRFPolicy{AllowPrivate: true},
	}
	pin := &TargetPin{Host: "10.10.0.5", Port: 3306}

	// Valid production MySQL DSN with tls=true and matching pin.
	if err := ValidateExecutionDSN(model.DBExecEngineMySQL, "exec_w:pass@tcp(10.10.0.5:3306)/app?tls=true", prodPolicy, pin); err != nil {
		t.Fatalf("valid prod MySQL DSN failed: %v", err)
	}
	// MultiStatements rejected.
	if err := ValidateExecutionDSN(model.DBExecEngineMySQL, "exec_w:pass@tcp(10.10.0.5:3306)/app?tls=true&multiStatements=true", prodPolicy, pin); !errors.Is(err, ErrDSNInvalid) {
		t.Fatalf("multiStatements must fail ErrDSNInvalid, got %v", err)
	}
	// Missing TLS in prod rejected.
	if err := ValidateExecutionDSN(model.DBExecEngineMySQL, "exec_w:pass@tcp(10.10.0.5:3306)/app", prodPolicy, pin); !errors.Is(err, ErrDSNTLSRequired) {
		t.Fatalf("missing TLS in prod must fail ErrDSNTLSRequired, got %v", err)
	}
	// Pin mismatch rejected.
	if err := ValidateExecutionDSN(model.DBExecEngineMySQL, "exec_w:pass@tcp(10.10.0.9:3306)/app?tls=true", prodPolicy, pin); !errors.Is(err, ErrDSNHostPortMismatch) {
		t.Fatalf("host mismatch must fail ErrDSNHostPortMismatch, got %v", err)
	}
	// PG multi-host rejected.
	pgPin := &TargetPin{Host: "db.internal", Port: 5432}
	if err := ValidateExecutionDSN(model.DBExecEnginePostgreSQL, "postgres://u:p@db.internal:5432,db2.internal:5432/app?sslmode=verify-full", prodPolicy, pgPin); !errors.Is(err, ErrDSNInvalid) {
		t.Fatalf("PG multi-host must fail ErrDSNInvalid, got %v", err)
	}
	// PG sslmode=require rejected in prod (requires verify-full).
	if err := ValidateExecutionDSN(model.DBExecEnginePostgreSQL, "postgres://u:p@db.internal:5432/app?sslmode=require", prodPolicy, pgPin); !errors.Is(err, ErrDSNTLSRequired) {
		t.Fatalf("PG sslmode=require in prod must fail ErrDSNTLSRequired, got %v", err)
	}
}
