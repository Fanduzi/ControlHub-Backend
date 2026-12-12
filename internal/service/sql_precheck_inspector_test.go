package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

type precheckFakeTargetRepo struct {
	targets []model.QueryTarget
}

func (f precheckFakeTargetRepo) ListQueryTargets(_ context.Context, _ model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	return f.targets, len(f.targets), nil
}

type precheckFakeCredReader struct {
	creds map[uint64]model.QueryCredentialMetadata
}

func (f precheckFakeCredReader) GetCredential(_ context.Context, targetID uint64, _ string) (model.QueryCredentialMetadata, error) {
	c, ok := f.creds[targetID]
	if !ok {
		return model.QueryCredentialMetadata{}, sql.ErrNoRows
	}
	return c, nil
}

type precheckFakeResolver struct {
	dsns map[string]string
}

func (f precheckFakeResolver) Resolve(_ context.Context, ref string) (string, error) {
	v, ok := f.dsns[ref]
	if !ok {
		return "", errors.New("missing")
	}
	return v, nil
}

type captureExplainExec struct {
	dsns        []string
	wrappedSQLs []string
	rawJSON     string
	err         error
}

func (c *captureExplainExec) Explain(_ context.Context, dsn string, stmt ExplainStatement) (ExplainRawPlan, error) {
	c.dsns = append(c.dsns, dsn)
	c.wrappedSQLs = append(c.wrappedSQLs, stmt.WrappedSQL())
	if c.err != nil {
		return ExplainRawPlan{}, c.err
	}
	var tree any
	if err := json.Unmarshal([]byte(c.rawJSON), &tree); err != nil {
		return ExplainRawPlan{}, err
	}
	return ExplainRawPlan{tree: tree}, nil
}

func TestSQLPrecheckInspector_ZeroWriteReadOnlyTierAAndTierB(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// Strictly assert ReadOnly tx, parameterized information_schema SELECTs, Rollback, and ZERO Exec calls!
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
		WithArgs("orders_db", "orders").
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
			AddRow("orders_db", "orders", "InnoDB", 150000, 10485760, 2097152))
	mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
		WithArgs("orders_db", "orders").
		WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}).
			AddRow("PRIMARY", 0, "id").
			AddRow("idx_status", 1, "status"))
	mock.ExpectRollback()

	target := model.QueryTarget{
		ResourceID:      22,
		ResourceName:    "orders-mysql-staging",
		DisplayName:     "Orders MySQL Staging",
		EnvironmentID:   2,
		EnvironmentTier: model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "staging",
			Engine:      "mysql",
			Host:        "127.0.0.1",
			Port:        3306,
		},
	}
	access := NewTargetAccessResolver(
		precheckFakeTargetRepo{targets: []model.QueryTarget{target}},
		precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
			22: {
				ResourceID:        22,
				Engine:            "mysql",
				CredentialRef:     "STAGING_ORDERS_RO",
				Enabled:           true,
				EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
			},
		}},
		precheckFakeResolver{dsns: map[string]string{
			"STAGING_ORDERS_RO": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db",
		}},
	)

	explainCap := &captureExplainExec{
		rawJSON: `{"query_block":{"select_id":1,"table":{"table_name":"orders","access_type":"ref","key":"idx_status","rows_examined_per_scan":25000}}}`,
	}
	activeReg := NewActiveQueryRegistry()
	inspector := NewSQLPrecheckInspector(
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		access,
		explainCap,
		NewExplainNormalizer(),
		nil,
	).WithActiveQueryRegistry(activeReg)
	const wantDSN = "ro_user:secret@tcp(127.0.0.1:3306)/orders_db"
	var tierADSN string
	inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) {
		tierADSN = dsn
		return db, func() {}, nil
	}

	lintRes, err := sqllint.Lint(sqllint.EngineMySQL, "UPDATE orders SET status = 'archived' WHERE status = 'old' LIMIT 100")
	if err != nil {
		t.Fatalf("sqllint.Lint: %v", err)
	}

	ctx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())
	outcome, err := inspector.Inspect(ctx, SQLPrecheckInspectionInput{
		Actor:            AuthenticatedUser{ID: 7, Role: "editor"},
		LintResult:       lintRes,
		TargetResourceID: 22,
	})
	if err != nil {
		t.Fatalf("Inspect unexpected error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations failed: %v", err)
	}
	if tierADSN != wantDSN {
		t.Fatalf("Tier A DSN = %q, want %q", tierADSN, wantDSN)
	}
	if outcome.LiveCheckStatus != model.LiveCheckStatusSucceeded {
		t.Fatalf("liveCheckStatus = %q, want succeeded", outcome.LiveCheckStatus)
	}
	if len(outcome.Impact.Tables) != 1 || !outcome.Impact.Tables[0].Exists || outcome.Impact.Tables[0].EstimatedRows != 150000 || outcome.Impact.Tables[0].IndexCount != 2 {
		t.Fatalf("unexpected Tier A table summary: %+v", outcome.Impact.Tables)
	}
	if len(explainCap.wrappedSQLs) != 1 || len(explainCap.dsns) != 1 || explainCap.dsns[0] != wantDSN {
		t.Fatalf("expected 1 EXPLAIN call on %q, got sqls=%d dsns=%v", wantDSN, len(explainCap.wrappedSQLs), explainCap.dsns)
	}
	dispatched := explainCap.wrappedSQLs[0]
	if !strings.HasPrefix(dispatched, "EXPLAIN FORMAT=JSON select 1 from orders where ") {
		t.Fatalf("unexpected dispatched EXPLAIN SQL: %q", dispatched)
	}
	if strings.Contains(strings.ToUpper(dispatched), "ANALYZE") || strings.Contains(strings.ToUpper(dispatched), "UPDATE ") {
		t.Fatalf("dispatched SQL must never contain ANALYZE or raw UPDATE: %q", dispatched)
	}
	if len(outcome.LiveFindings) == 0 {
		t.Fatal("expected LIVE_IMPACT_HIGH_ROWS / DML_UNBOUNDED_BATCH live findings for 150k table / 25k explain rows")
	}
}

func TestSQLPrecheckInspector_SecurityGuards(t *testing.T) {
	mysqlTarget := model.QueryTarget{
		ResourceID:      22,
		ResourceName:    "orders-mysql-prod",
		EnvironmentID:   1,
		EnvironmentTier: model.EnvironmentTierProduction,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "production",
			Engine:      "mysql",
			Host:        "127.0.0.1",
			Port:        3306,
		},
	}
	chTarget := model.QueryTarget{
		ResourceID:      23,
		ResourceName:    "events-ch-staging",
		EnvironmentID:   2,
		EnvironmentTier: model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "staging",
			Engine:      "clickhouse",
			Host:        "127.0.0.1",
			Port:        9000,
		},
	}

	t.Run("rejects unsupported target engine with ErrSQLPrecheckTargetUnsupported", func(t *testing.T) {
		access := NewTargetAccessResolver(precheckFakeTargetRepo{targets: []model.QueryTarget{chTarget}}, precheckFakeCredReader{}, precheckFakeResolver{})
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "SELECT id FROM events LIMIT 10")
		_, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor:            AuthenticatedUser{ID: 1, Role: "admin"},
			LintResult:       lintRes,
			TargetResourceID: 23,
		})
		if !errors.Is(err, ErrSQLPrecheckTargetUnsupported) {
			t.Fatalf("err = %v, want ErrSQLPrecheckTargetUnsupported", err)
		}
	})

	t.Run("rejects MySQL DSN with multiStatements=true fail-closed", func(t *testing.T) {
		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "MULTI_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"MULTI_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db?multiStatements=true",
			}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "SELECT id FROM orders LIMIT 1")
		_, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor:            AuthenticatedUser{ID: 1, Role: "admin"},
			LintResult:       lintRes,
			TargetResourceID: 22,
		})
		if !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("multiStatements DSN err = %v, want ErrQueryNotAllowed", err)
		}
	})

	t.Run("blocks SLEEP() expression at double-guard seam before EXPLAIN", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
				AddRow("orders_db", "orders", "InnoDB", 100, 16384, 16384))
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}))
		mock.ExpectRollback()

		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db",
			}},
		)
		explainCap := &captureExplainExec{}
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, explainCap, NewExplainNormalizer(), nil)
		inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) { return db, func() {}, nil }

		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "UPDATE orders SET status = 'x' WHERE id = SLEEP(30) LIMIT 1")
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor:            AuthenticatedUser{ID: 1, Role: "admin"},
			LintResult:       lintRes,
			TargetResourceID: 22,
		})
		if err != nil {
			t.Fatalf("Inspect unexpected error: %v", err)
		}
		if len(explainCap.wrappedSQLs) != 0 {
			t.Fatalf("SLEEP() must NEVER reach EXPLAIN executor, got %v", explainCap.wrappedSQLs)
		}
		if len(outcome.Impact.Explains) != 1 || outcome.Impact.Explains[0].Status != sqllint.ExplainSkipForbiddenExpr {
			t.Fatalf("expected skipped_forbidden_expr, got %+v", outcome.Impact.Explains)
		}
	})

	t.Run("sanitizes driver errors and never leaks secret DSN", func(t *testing.T) {
		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		secretDSN := "ro_user:SUPER_SECRET_PASSWORD_12345@tcp(127.0.0.1:3306)/orders_db"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{"RO_DSN": secretDSN}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) {
			return nil, nil, errors.New("dial tcp failed with raw dsn " + dsn)
		}
		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "ALTER TABLE orders ADD COLUMN note VARCHAR(64)")
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor:            AuthenticatedUser{ID: 1, Role: "admin"},
			LintResult:       lintRes,
			TargetResourceID: 22,
		})
		if err != nil {
			t.Fatalf("expected sanitized failed_target outcome, got err=%v", err)
		}
		if outcome.LiveCheckStatus != model.LiveCheckStatusFailedTarget {
			t.Fatalf("liveCheckStatus = %q, want failed_target", outcome.LiveCheckStatus)
		}
		raw, _ := json.Marshal(outcome)
		if strings.Contains(string(raw), "SUPER_SECRET_PASSWORD_12345") {
			t.Fatalf("secret leaked in serialized outcome: %s", string(raw))
		}
	})

	t.Run("enforces per-actor concurrency cap", func(t *testing.T) {
		inspector := NewSQLPrecheckInspector(nil, nil, nil, nil, nil)
		r1, err := inspector.acquireSlot(7)
		if err != nil {
			t.Fatalf("slot 1 failed: %v", err)
		}
		defer r1()
		r2, err := inspector.acquireSlot(7)
		if err != nil {
			t.Fatalf("slot 2 failed: %v", err)
		}
		defer r2()
		if _, err := inspector.acquireSlot(7); !errors.Is(err, ErrQueryRateLimited) {
			t.Fatalf("slot 3 err = %v, want ErrQueryRateLimited", err)
		}
	})

	t.Run("rejects MySQL database mismatch and system schemas before target IO", func(t *testing.T) {
		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db",
			}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "SELECT id FROM orders LIMIT 1")
		ctx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())

		if _, err := inspector.Inspect(ctx, SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: "other_db",
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("mismatched database err = %v, want ErrValidationFailed", err)
		}
		// Exact case-sensitive match required (Orders_DB != orders_db).
		if _, err := inspector.Inspect(ctx, SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: "Orders_DB",
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("case-mismatched database err = %v, want ErrValidationFailed", err)
		}
		for _, sysDB := range []string{"mysql", "information_schema", "performance_schema", "sys"} {
			if _, err := inspector.Inspect(ctx, SQLPrecheckInspectionInput{
				Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: sysDB,
			}); !errors.Is(err, ErrValidationFailed) {
				t.Fatalf("system schema %q err = %v, want ErrValidationFailed", sysDB, err)
			}
		}

		// Empty DSN default database + non-empty selector must be rejected so Tier A & Tier B cannot diverge.
		emptyDBAccess := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "NO_DB_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"NO_DB_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/",
			}},
		)
		emptyDBInspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), emptyDBAccess, nil, nil, nil)
		if _, err := emptyDBInspector.Inspect(ctx, SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: "orders_db",
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("empty bound DSN with non-empty database selector err = %v, want ErrValidationFailed", err)
		}

		// Lossy trimming of encoded whitespace in DSN DBName (/%20shop vs selector "shop") must fail closed.
		spacedDBAccess := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "SPACED_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"SPACED_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/%20shop",
			}},
		)
		spacedDBInspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), spacedDBAccess, nil, nil, nil)
		if _, err := spacedDBInspector.Inspect(ctx, SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: "shop",
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("encoded-space DSN DBName with trimmed selector err = %v, want ErrValidationFailed", err)
		}
	})

	t.Run("zero-observation TiDB SELECT 1 records skipped_unsupported instead of succeeded", func(t *testing.T) {
		tidbTarget := mysqlTarget
		tidbTarget.EnvironmentTier = model.EnvironmentTierStaging
		tidbTarget.ConnectionContext.Environment = "staging"
		tidbTarget.ConnectionContext.Engine = "tidb"
		tidbTarget.ConnectionContext.Port = 4000
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{tidbTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "tidb", CredentialRef: "TIDB_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{
				"TIDB_DSN": "ro_user:secret@tcp(127.0.0.1:4000)/orders_db",
			}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "SELECT 1")
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22,
		})
		if err != nil {
			t.Fatalf("TiDB SELECT 1 unexpected err = %v", err)
		}
		if outcome.LiveCheckStatus != model.LiveCheckStatusSkippedUnsupported {
			t.Fatalf("liveCheckStatus = %q, want %q", outcome.LiveCheckStatus, model.LiveCheckStatusSkippedUnsupported)
		}
	})

	t.Run("handles MySQL 8 functional indexes with NULL COLUMN_NAME cleanly", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
				AddRow("orders_db", "orders", "InnoDB", 200, 16384, 16384))
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}).
				AddRow("PRIMARY", 0, "id").
				AddRow("idx_lower_email", 0, nil).
				AddRow("idx_expr_empty", 1, ""))
		mock.ExpectRollback()

		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db"}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) { return db, func() {}, nil }

		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "ALTER TABLE orders ADD COLUMN tag VARCHAR(32)")
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22,
		})
		if err != nil {
			t.Fatalf("functional index inspect err = %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
		if len(outcome.Impact.Tables) != 1 || outcome.Impact.Tables[0].IndexCount != 3 {
			t.Fatalf("expected 3 indexes (including functional indexes), got %+v", outcome.Impact.Tables)
		}
		if idx := outcome.Impact.Tables[0].Indexes[1]; idx.Name != "idx_lower_email" || !idx.Unique || len(idx.Columns) != 0 {
			t.Fatalf("unexpected functional index summary: %+v", idx)
		}
	})

	t.Run("attributes Tier A findings per table role and statement index", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		mock.ExpectBegin()
		// Stmt 0: SELECT from big_read_tbl (500k rows, non-mutating -> NO LIVE_IMPACT_HIGH_ROWS)
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "big_read_tbl").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
				AddRow("orders_db", "big_read_tbl", "InnoDB", 500000, 104857600, 16384))
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
			WithArgs("orders_db", "big_read_tbl").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}))
		// Stmt 1: CREATE TABLE new_audit_tbl (missing, ExpectsExisting=false -> NO LIVE_TARGET_TABLE_MISSING)
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "new_audit_tbl").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}))
		// Stmt 2: ALTER TABLE missing_tbl (missing, ExpectsExisting=true -> LIVE_TARGET_TABLE_MISSING @ stmt 2)
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "missing_tbl").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}))
		mock.ExpectRollback()

		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db"}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) { return db, func() {}, nil }

		lintRes, _ := sqllint.Lint(sqllint.EngineMySQL, "SELECT id FROM big_read_tbl LIMIT 1; CREATE TABLE new_audit_tbl (id INT); ALTER TABLE missing_tbl ADD COLUMN x INT")
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22,
		})
		if err != nil {
			t.Fatalf("Inspect unexpected err = %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
		if len(outcome.LiveFindings) != 1 {
			t.Fatalf("expected exactly 1 Tier A finding (missing_tbl at stmt 2), got %+v", outcome.LiveFindings)
		}
		f := outcome.LiveFindings[0]
		if f.RuleCode != sqllint.RuleLiveTargetTableMissing || f.StatementIndex != 3 {
			t.Fatalf("finding = %+v, want LIVE_TARGET_TABLE_MISSING at statementIndex 3", f)
		}
	})

	t.Run("joined MySQL UPDATE ignores 500k-row read-only join source for LIVE_IMPACT_HIGH_ROWS", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		mock.ExpectBegin()
		// Mutated target: orders (100 rows -> below threshold)
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
				AddRow("orders_db", "orders", "InnoDB", 100, 16384, 16384))
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
			WithArgs("orders_db", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}))
		// Read-only joined source: customers (500,000 rows, Mutating=false -> NO LIVE_IMPACT_HIGH_ROWS)
		mock.ExpectQuery(`SELECT TABLE_SCHEMA, TABLE_NAME`).
			WithArgs("orders_db", "customers").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"}).
				AddRow("orders_db", "customers", "InnoDB", 500000, 104857600, 16384))
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COALESCE\(COLUMN_NAME, ''\)`).
			WithArgs("orders_db", "customers").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}))
		mock.ExpectRollback()

		stagingTarget := mysqlTarget
		stagingTarget.EnvironmentTier = model.EnvironmentTierStaging
		stagingTarget.ConnectionContext.Environment = "staging"
		access := NewTargetAccessResolver(
			precheckFakeTargetRepo{targets: []model.QueryTarget{stagingTarget}},
			precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
				22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			}},
			precheckFakeResolver{dsns: map[string]string{"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db"}},
		)
		inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
		inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) { return db, func() {}, nil }

		lintRes, err := sqllint.Lint(sqllint.EngineMySQL, "UPDATE orders o JOIN customers c ON c.id = o.customer_id SET o.status = 'queued' WHERE o.id = 1")
		if err != nil {
			t.Fatalf("sqllint.Lint: %v", err)
		}
		outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
			Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22, Database: "orders_db",
		})
		if err != nil {
			t.Fatalf("Inspect unexpected err = %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
		for _, f := range outcome.LiveFindings {
			if f.RuleCode == sqllint.RuleLiveImpactHighRows {
				t.Fatalf("read-only joined customers table must not trigger LIVE_IMPACT_HIGH_ROWS, got %+v", outcome.LiveFindings)
			}
		}
	})
}

// txSpyState records driver-level transaction options and execution calls to
// prove Tier A opens ReadOnly:true transactions, never commits, and never executes writes.
type txSpyState struct {
	mu           sync.Mutex
	beginOpts    []driver.TxOptions
	execCalls    int
	commitCalls  int
	rollbackCall int
	queries      []string
}

type txSpyConnector struct{ state *txSpyState }

func (c *txSpyConnector) Connect(context.Context) (driver.Conn, error) {
	return &txSpyConn{state: c.state}, nil
}
func (c *txSpyConnector) Driver() driver.Driver { return nil }

type txSpyConn struct{ state *txSpyState }

func (c *txSpyConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c *txSpyConn) Close() error                        { return nil }
func (c *txSpyConn) Begin() (driver.Tx, error)           { return nil, errors.New("BeginTx required") }
func (c *txSpyConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.beginOpts = append(c.state.beginOpts, opts)
	c.state.mu.Unlock()
	return &txSpyTx{state: c.state}, nil
}
func (c *txSpyConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.execCalls++
	c.state.mu.Unlock()
	return nil, errors.New("writes are strictly forbidden in Tier A")
}
func (c *txSpyConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.queries = append(c.state.queries, query)
	c.state.mu.Unlock()
	if strings.Contains(query, "information_schema.TABLES") {
		return &txSpyRows{
			cols: []string{"TABLE_SCHEMA", "TABLE_NAME", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH"},
			data: [][]driver.Value{{"orders_db", "orders", "InnoDB", int64(42), int64(16384), int64(16384)}},
		}, nil
	}
	return &txSpyRows{
		cols: []string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"},
		data: [][]driver.Value{{"PRIMARY", int64(0), "id"}},
	}, nil
}

type txSpyTx struct{ state *txSpyState }

func (t *txSpyTx) Commit() error {
	t.state.mu.Lock()
	t.state.commitCalls++
	t.state.mu.Unlock()
	return nil
}
func (t *txSpyTx) Rollback() error {
	t.state.mu.Lock()
	t.state.rollbackCall++
	t.state.mu.Unlock()
	return nil
}

type txSpyRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *txSpyRows) Columns() []string { return r.cols }
func (r *txSpyRows) Close() error      { return nil }
func (r *txSpyRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestSQLPrecheckInspector_MySQLTierAEnforcesReadOnlyTxOptions(t *testing.T) {
	state := &txSpyState{}
	spyDB := sql.OpenDB(&txSpyConnector{state: state})
	defer spyDB.Close()

	target := model.QueryTarget{
		ResourceID:      22,
		ResourceName:    "orders-mysql-staging",
		EnvironmentID:   2,
		EnvironmentTier: model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "staging",
			Engine:      "mysql",
			Host:        "127.0.0.1",
			Port:        3306,
		},
	}
	access := NewTargetAccessResolver(
		precheckFakeTargetRepo{targets: []model.QueryTarget{target}},
		precheckFakeCredReader{creds: map[uint64]model.QueryCredentialMetadata{
			22: {ResourceID: 22, Engine: "mysql", CredentialRef: "RO_DSN", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
		}},
		precheckFakeResolver{dsns: map[string]string{"RO_DSN": "ro_user:secret@tcp(127.0.0.1:3306)/orders_db"}},
	)
	inspector := NewSQLPrecheckInspector(NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}), access, nil, nil, nil)
	inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) { return spyDB, func() {}, nil }

	lintRes, err := sqllint.Lint(sqllint.EngineMySQL, "ALTER TABLE orders ADD COLUMN note VARCHAR(32)")
	if err != nil {
		t.Fatalf("sqllint.Lint: %v", err)
	}
	outcome, err := inspector.Inspect(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), SQLPrecheckInspectionInput{
		Actor: AuthenticatedUser{ID: 1, Role: "admin"}, LintResult: lintRes, TargetResourceID: 22,
	})
	if err != nil {
		t.Fatalf("Inspect unexpected err: %v", err)
	}
	if outcome.LiveCheckStatus != model.LiveCheckStatusSucceeded {
		t.Fatalf("liveCheckStatus = %q, want succeeded", outcome.LiveCheckStatus)
	}
	if len(state.beginOpts) != 1 || !state.beginOpts[0].ReadOnly {
		t.Fatalf("expected exactly 1 BeginTx with ReadOnly=true, got %+v", state.beginOpts)
	}
	if state.execCalls != 0 {
		t.Fatalf("expected 0 ExecContext calls, got %d", state.execCalls)
	}
	if state.commitCalls != 0 || state.rollbackCall != 1 {
		t.Fatalf("expected 0 commits and 1 rollback, got commits=%d rollbacks=%d", state.commitCalls, state.rollbackCall)
	}
}
