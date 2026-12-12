package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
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
	wrappedSQLs []string
	rawJSON     string
	err         error
}

func (c *captureExplainExec) Explain(_ context.Context, _ string, stmt ExplainStatement) (ExplainRawPlan, error) {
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
	mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COLUMN_NAME`).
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
	inspector.mysqlDBOpener = func(dsn string) (*sql.DB, func(), error) {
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
	if outcome.LiveCheckStatus != model.LiveCheckStatusSucceeded {
		t.Fatalf("liveCheckStatus = %q, want succeeded", outcome.LiveCheckStatus)
	}
	if len(outcome.Impact.Tables) != 1 || !outcome.Impact.Tables[0].Exists || outcome.Impact.Tables[0].EstimatedRows != 150000 || outcome.Impact.Tables[0].IndexCount != 2 {
		t.Fatalf("unexpected Tier A table summary: %+v", outcome.Impact.Tables)
	}
	if len(explainCap.wrappedSQLs) != 1 {
		t.Fatalf("expected 1 EXPLAIN call, got %d", len(explainCap.wrappedSQLs))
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
		mock.ExpectQuery(`SELECT INDEX_NAME, NON_UNIQUE, COLUMN_NAME`).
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
}
