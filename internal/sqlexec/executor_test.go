package sqlexec

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

func TestClassifyCommitError_DefaultsToUnknownUnlessProvenServerRollback(t *testing.T) {
	unknownCases := []struct {
		name string
		err  error
	}{
		{"mysql ErrPktSync", mysqldriver.ErrPktSync},
		{"mysql ErrInvalidConn", mysqldriver.ErrInvalidConn},
		{"io EOF", io.EOF},
		{"io ErrUnexpectedEOF", io.ErrUnexpectedEOF},
		{"context deadline exceeded", context.DeadlineExceeded},
		{"context canceled", context.Canceled},
		{"net closed", net.ErrClosed},
		{"sentinel ErrCommitAmbiguous", ErrCommitAmbiguous},
		{"pg statement_completion_unknown 40003", &pgconn.PgError{Code: "40003", Message: "commit status unknown"}},
		{"pg connection_failure 08006", &pgconn.PgError{Code: "08006", Message: "connection lost"}},
		{"pg admin_shutdown 57P01", &pgconn.PgError{Code: "57P01", Message: "terminating connection"}},
		{"unknown driver error", errors.New("unexpected driver failure during commit")},
	}
	for _, tc := range unknownCases {
		t.Run("unknown/"+tc.name, func(t *testing.T) {
			if got := classifyCommitError(tc.err); got != ExecOutcomeUnknown {
				t.Fatalf("classifyCommitError(%v) = %q, want %q", tc.err, got, ExecOutcomeUnknown)
			}
		})
	}

	rollbackCases := []struct {
		name string
		err  error
	}{
		{"mysql deadlock 1213", &mysqldriver.MySQLError{Number: 1213, Message: "Deadlock found"}},
		{"mysql lock wait timeout 1205", &mysqldriver.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}},
		{"mysql duplicate key 1062", &mysqldriver.MySQLError{Number: 1062, Message: "Duplicate entry"}},
		{"pg serialization failure 40001", &pgconn.PgError{Code: "40001", Message: "could not serialize access"}},
		{"pg deadlock detected 40P01", &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}},
		{"pg unique violation 23505", &pgconn.PgError{Code: "23505", Message: "duplicate key value"}},
		{"pg deferred constraint 23503", &pgconn.PgError{Code: "23503", Message: "violates foreign key constraint"}},
	}
	for _, tc := range rollbackCases {
		t.Run("failed/"+tc.name, func(t *testing.T) {
			if got := classifyCommitError(tc.err); got != ExecOutcomeFailed {
				t.Fatalf("classifyCommitError(%v) = %q, want %q", tc.err, got, ExecOutcomeFailed)
			}
		})
	}
}

func TestVerifyPreMutationTableDrift(t *testing.T) {
	mysqlMeta := sampleMySQLTableMeta()
	mysqlSteps, err := CompileDMLSingleTX(CompileInput{
		Engine:       model.DBExecEngineMySQL,
		DatabaseName: "orders",
		SQL:          "UPDATE order_items SET status = 'archived' WHERE id = 1",
		Bounds:       model.SQLExecPlanBounds{MaxAffectedRows: 10, StatementTimeoutSec: 10},
		TableMeta:    mysqlMeta,
	})
	if err != nil {
		t.Fatalf("compile mysql step: %v", err)
	}
	mysqlStep := mysqlSteps[0]

	if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, mysqlMeta); err != nil {
		t.Fatalf("expected clean match, got %v", err)
	}

	t.Run("storage engine drifted", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.StorageEngine = "MyISAM"
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when storage engine drifted")
		}
	})
	t.Run("pk column drifted", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.PrimaryKeyColumns = []string{"order_pk"}
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when PK column drifted")
		}
	})
	t.Run("pk data type drifted", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.PrimaryKeyDataType = "int64"
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when PK data type drifted")
		}
	})
	t.Run("trigger added after compile", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.TriggerCount = 1
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when trigger added")
		}
	})
	t.Run("cascade FK child added after compile", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.CascadeChildFKCount = 1
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when cascade FK added")
		}
	})
	t.Run("modified column became generated", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.Columns["status"] = ColumnMeta{Name: "status", DataType: "varchar", Generated: true}
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when modified column became generated")
		}
	})
	t.Run("modified column dropped", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		delete(m.Columns, "status")
		if err := verifyPreMutationTableDrift(model.DBExecEngineMySQL, mysqlStep, m); err == nil {
			t.Fatal("expected error when modified column was dropped")
		}
	})

	pgMeta := samplePGTableMeta()
	pgSteps, err := CompileDMLSingleTX(CompileInput{
		Engine:       model.DBExecEnginePostgreSQL,
		DatabaseName: "orders",
		SchemaName:   "public",
		SQL:          "UPDATE public.order_items SET status = 'archived' WHERE id = 1",
		Bounds:       model.SQLExecPlanBounds{MaxAffectedRows: 10, StatementTimeoutSec: 10},
		TableMeta:    pgMeta,
	})
	if err != nil {
		t.Fatalf("compile pg step: %v", err)
	}
	t.Run("pg inheritance added after compile", func(t *testing.T) {
		m := samplePGTableMeta()
		m.InheritanceCount = 1
		if err := verifyPreMutationTableDrift(model.DBExecEnginePostgreSQL, pgSteps[0], m); err == nil {
			t.Fatal("expected error when PG table inheritance added")
		}
	})
}

func TestPlanSHA256PinsObservedMetadataAndDatabaseWideLockKey(t *testing.T) {
	if got := ExtractEngineVersionMajorMinor("8.0.40-0ubuntu0.22.04.1"); got != "8.0" {
		t.Fatalf("ExtractEngineVersionMajorMinor(mysql) = %q, want 8.0", got)
	}
	if got := ExtractEngineVersionMajorMinor("PostgreSQL 16.4 (Debian 16.4-1)"); got != "16.4" {
		t.Fatalf("ExtractEngineVersionMajorMinor(pg) = %q, want 16.4", got)
	}

	base := PlanHashInput{
		ChangeRequestID:             1,
		PrecheckID:                  2,
		ChangeSpecSHA256:            "a",
		OriginalSQLSHA256:           "b",
		PhysicalEngine:              model.DBExecEngineMySQL,
		ServerFlavor:                "mysql",
		EngineVersionMajorMinor:     "8.0",
		TargetResourceID:            7,
		TargetEnvironmentTier:       model.EnvironmentTierProduction,
		DatabaseName:                "orders",
		ExecCredentialID:            3,
		ExecCredentialPolicyVersion: 1,
		ExecutionMode:               model.SQLExecModeDMLSingleTX,
		RenderedSteps:               []model.SQLExecPlanStep{{Ordinal: 1, StorageEngine: "InnoDB", PKColumn: "id", PKType: "uint64"}},
		Bounds:                      model.SQLExecPlanBounds{MaxAffectedRows: 10, StatementTimeoutSec: 10},
	}
	h1 := ComputePlanSHA256(base)

	diffFlavor := base
	diffFlavor.ServerFlavor = "mariadb"
	if ComputePlanSHA256(diffFlavor) == h1 {
		t.Fatal("expected plan_sha256 to change when ServerFlavor changes")
	}
	diffVer := base
	diffVer.EngineVersionMajorMinor = "8.4"
	if ComputePlanSHA256(diffVer) == h1 {
		t.Fatal("expected plan_sha256 to change when EngineVersionMajorMinor changes")
	}
	diffEng := base
	diffEng.RenderedSteps = []model.SQLExecPlanStep{{Ordinal: 1, StorageEngine: "MyISAM", PKColumn: "id", PKType: "uint64"}}
	if ComputePlanSHA256(diffEng) == h1 {
		t.Fatal("expected plan_sha256 to change when StorageEngine changes")
	}

	// P0 #4: PostgreSQL canonical lock key must be database-wide across schemas.
	k1 := model.CanonicalDBLockKey(model.DBExecEnginePostgreSQL, "ExecPG", "public")
	k2 := model.CanonicalDBLockKey(model.DBExecEnginePostgreSQL, "execpg", "s2")
	if k1 != "execpg" || k1 != k2 {
		t.Fatalf("expected database-wide PG lock key 'execpg', got k1=%q k2=%q", k1, k2)
	}
}
