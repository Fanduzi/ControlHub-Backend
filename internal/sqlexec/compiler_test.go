package sqlexec

import (
	"errors"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func sampleMySQLTableMeta() TableSafetyMetadata {
	return TableSafetyMetadata{
		Engine:             model.DBExecEngineMySQL,
		ServerFlavor:       "mysql_80",
		EngineVersion:      "8.0.40",
		DatabaseName:       "orders",
		TableName:          "order_items",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "InnoDB",
		PrimaryKeyColumns:  []string{"id"},
		PrimaryKeyDataType: "uint64",
		Columns: map[string]ColumnMeta{
			"id":          {Name: "id", DataType: "bigint"},
			"status":      {Name: "status", DataType: "varchar"},
			"amount":      {Name: "amount", DataType: "int"},
			"note":        {Name: "note", DataType: "varchar"},
			"total_cents": {Name: "total_cents", DataType: "bigint", Generated: true},
		},
	}
}

func samplePGTableMeta() TableSafetyMetadata {
	return TableSafetyMetadata{
		Engine:             model.DBExecEnginePostgreSQL,
		ServerFlavor:       "postgresql",
		EngineVersion:      "16.4",
		DatabaseName:       "orders",
		SchemaName:         "public",
		TableName:          "order_items",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "permanent",
		PrimaryKeyColumns:  []string{"id"},
		PrimaryKeyDataType: "int64",
		Columns: map[string]ColumnMeta{
			"id":          {Name: "id", DataType: "int8"},
			"status":      {Name: "status", DataType: "text"},
			"amount":      {Name: "amount", DataType: "int4"},
			"note":        {Name: "note", DataType: "text"},
			"total_cents": {Name: "total_cents", DataType: "int8", Generated: true},
		},
	}
}

func TestCompileDMLSingleTX_MySQL_ValidAndRejected(t *testing.T) {
	bounds := model.SQLExecPlanBounds{MaxAffectedRows: 100, StatementTimeoutSec: 15}
	meta := sampleMySQLTableMeta()

	validCases := []struct {
		name      string
		sql       string
		wantKind  string
		wantLock  string
		wantApply string
	}{
		{
			name:      "update single pk equality",
			sql:       "UPDATE order_items SET status = 'cancelled', amount = 0 WHERE id = 42 AND status = 'pending';",
			wantKind:  "update",
			wantLock:  "SELECT `id` FROM `orders`.`order_items` WHERE ((`id` = 42 AND `status` = 'pending')) ORDER BY `id` ASC LIMIT 101 FOR UPDATE",
			wantApply: "UPDATE `orders`.`order_items` SET `status` = 'cancelled', `amount` = 0 WHERE `id` IN ({{LOCKED_PK_LIST}}) AND ((`id` = 42 AND `status` = 'pending'))",
		},
		{
			name:      "update pk IN list with null",
			sql:       "UPDATE orders.order_items SET note = NULL WHERE id IN (1, 2, 3) AND note IS NOT NULL",
			wantKind:  "update",
			wantLock:  "SELECT `id` FROM `orders`.`order_items` WHERE ((`id` IN (1, 2, 3) AND `note` IS NOT NULL)) ORDER BY `id` ASC LIMIT 101 FOR UPDATE",
			wantApply: "UPDATE `orders`.`order_items` SET `note` = NULL WHERE `id` IN ({{LOCKED_PK_LIST}}) AND ((`id` IN (1, 2, 3) AND `note` IS NOT NULL))",
		},
		{
			name:      "delete pk BETWEEN with extra OR group under AND",
			sql:       "DELETE FROM order_items WHERE id BETWEEN 10 AND 50 AND (status = 'draft' OR status = 'expired')",
			wantKind:  "delete",
			wantLock:  "SELECT `id` FROM `orders`.`order_items` WHERE ((`id` BETWEEN 10 AND 50 AND (`status` = 'draft' OR `status` = 'expired'))) ORDER BY `id` ASC LIMIT 101 FOR UPDATE",
			wantApply: "DELETE FROM `orders`.`order_items` WHERE `id` IN ({{LOCKED_PK_LIST}}) AND ((`id` BETWEEN 10 AND 50 AND (`status` = 'draft' OR `status` = 'expired')))",
		},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			steps, err := CompileDMLSingleTX(CompileInput{
				Engine:       model.DBExecEngineMySQL,
				DatabaseName: "orders",
				SQL:          tc.sql,
				Bounds:       bounds,
				TableMeta:    meta,
			})
			if err != nil {
				t.Fatalf("CompileDMLSingleTX unexpected err: %v", err)
			}
			if len(steps) != 1 {
				t.Fatalf("steps len = %d, want 1", len(steps))
			}
			st := steps[0]
			if st.DMLKind != tc.wantKind {
				t.Fatalf("dmlKind = %q, want %q", st.DMLKind, tc.wantKind)
			}
			if st.LockSelectSQL != tc.wantLock {
				t.Fatalf("lockSelectSql =\n%s\nwant:\n%s", st.LockSelectSQL, tc.wantLock)
			}
			if st.ApplySQLTemplate != tc.wantApply {
				t.Fatalf("applySqlTemplate =\n%s\nwant:\n%s", st.ApplySQLTemplate, tc.wantApply)
			}
		})
	}

	rejectedCases := []struct {
		name string
		sql  string
	}{
		{"multi statement", "UPDATE order_items SET status = 'x' WHERE id = 1; DELETE FROM order_items WHERE id = 2"},
		{"executable comment", "UPDATE /*!50000 IGNORE */ order_items SET status = 'x' WHERE id = 1"},
		{"optimizer hint", "UPDATE /*+ MAX_EXECUTION_TIME(1000) */ order_items SET status = 'x' WHERE id = 1"},
		{"ddl alter", "ALTER TABLE order_items ADD COLUMN foo INT"},
		{"insert", "INSERT INTO order_items (id, status) VALUES (1, 'a')"},
		{"missing where", "UPDATE order_items SET status = 'x'"},
		{"tautology where", "UPDATE order_items SET status = 'x' WHERE 1 = 1"},
		{"top level OR bypass", "UPDATE order_items SET status = 'x' WHERE id = 1 OR status = 'pending'"},
		{"non-pk filter only", "UPDATE order_items SET status = 'x' WHERE status = 'pending'"},
		{"order by limit bypass", "UPDATE order_items SET status = 'x' WHERE id = 1 ORDER BY id LIMIT 1"},
		{"volatile NOW()", "UPDATE order_items SET note = NOW() WHERE id = 1"},
		{"volatile SLEEP()", "DELETE FROM order_items WHERE id = 1 AND SLEEP(5) = 0"},
		{"volatile LOAD_FILE()", "UPDATE order_items SET note = LOAD_FILE('/etc/passwd') WHERE id = 1"},
		{"subquery in where", "DELETE FROM order_items WHERE id IN (SELECT id FROM order_items)"},
		{"join update", "UPDATE order_items JOIN other_t ON order_items.id = other_t.id SET order_items.status = 'x' WHERE order_items.id = 1"},
		{"cross db ref", "UPDATE other_db.order_items SET status = 'x' WHERE id = 1"},
		{"modify pk", "UPDATE order_items SET id = 99 WHERE id = 1"},
		{"modify generated col", "UPDATE order_items SET total_cents = 100 WHERE id = 1"},
		{"inverted between", "DELETE FROM order_items WHERE id BETWEEN 50 AND 10"},
		{"non-existent column", "UPDATE order_items SET ghost_col = 'x' WHERE id = 1"},
		{"col to col", "UPDATE order_items SET status = 'x' WHERE id = 1 AND amount = id"},
		{"non-constant rhs", "UPDATE order_items SET amount = amount + 1 WHERE id = 1"},
		{"incomplete parse", "UPDATE order_items SET status = 'x' WHERE id = 1 GARBAGE"},
	}

	for _, tc := range rejectedCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			_, err := CompileDMLSingleTX(CompileInput{
				Engine:       model.DBExecEngineMySQL,
				DatabaseName: "orders",
				SQL:          tc.sql,
				Bounds:       bounds,
				TableMeta:    meta,
			})
			if !errors.Is(err, ErrPlanRejected) {
				t.Fatalf("expected ErrPlanRejected for %q, got %v", tc.sql, err)
			}
		})
	}

	// Live table safety failures: non-InnoDB, triggers, FK cascade, composite PK, non-int PK.
	t.Run("reject non-InnoDB", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.StorageEngine = "MyISAM"
		if _, err := CompileDMLSingleTX(CompileInput{Engine: model.DBExecEngineMySQL, DatabaseName: "orders", SQL: "DELETE FROM order_items WHERE id = 1", Bounds: bounds, TableMeta: m}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected ErrPlanRejected, got %v", err)
		}
	})
	t.Run("reject triggers", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.TriggerCount = 1
		if _, err := CompileDMLSingleTX(CompileInput{Engine: model.DBExecEngineMySQL, DatabaseName: "orders", SQL: "DELETE FROM order_items WHERE id = 1", Bounds: bounds, TableMeta: m}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected ErrPlanRejected, got %v", err)
		}
	})
	t.Run("reject FK cascade children", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.CascadeChildFKCount = 1
		if _, err := CompileDMLSingleTX(CompileInput{Engine: model.DBExecEngineMySQL, DatabaseName: "orders", SQL: "DELETE FROM order_items WHERE id = 1", Bounds: bounds, TableMeta: m}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected ErrPlanRejected, got %v", err)
		}
	})
	t.Run("reject composite PK", func(t *testing.T) {
		m := sampleMySQLTableMeta()
		m.PrimaryKeyColumns = []string{"id", "status"}
		if _, err := CompileDMLSingleTX(CompileInput{Engine: model.DBExecEngineMySQL, DatabaseName: "orders", SQL: "DELETE FROM order_items WHERE id = 1", Bounds: bounds, TableMeta: m}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected ErrPlanRejected, got %v", err)
		}
	})
}

func TestCompileDMLSingleTX_PostgreSQL_ValidAndRejected(t *testing.T) {
	bounds := model.SQLExecPlanBounds{MaxAffectedRows: 50, StatementTimeoutSec: 10}
	meta := samplePGTableMeta()

	steps, err := CompileDMLSingleTX(CompileInput{
		Engine:       model.DBExecEnginePostgreSQL,
		DatabaseName: "orders",
		SchemaName:   "public",
		SQL:          "UPDATE public.order_items SET status = 'done', amount = -5 WHERE id IN (10, 20) AND status = 'open';",
		Bounds:       bounds,
		TableMeta:    meta,
	})
	if err != nil {
		t.Fatalf("PG CompileDMLSingleTX failed: %v", err)
	}
	if len(steps) != 1 || !strings.Contains(steps[0].LockSelectSQL, `LIMIT 51 FOR UPDATE`) ||
		!strings.Contains(steps[0].ApplySQLTemplate, `UPDATE "public"."order_items" SET "status" = 'done', "amount" = -5 WHERE "id" IN ({{LOCKED_PK_LIST}})`) ||
		steps[0].StorageEngine != "permanent" || len(steps[0].ModifiedColumns) != 2 {
		t.Fatalf("unexpected PG compiled step: %+v", steps)
	}

	for _, bad := range []string{
		"UPDATE order_items SET note = pg_sleep(1) WHERE id = 1",
		"UPDATE order_items SET status = 'x' FROM other_t WHERE order_items.id = 1",
		"DELETE FROM order_items WHERE id = 1 RETURNING id",
		"UPDATE order_items SET total_cents = 1 WHERE id = 1",
		"DELETE FROM order_items WHERE id = 1 OR status = 'open'",
		"UPDATE order_items SET status = $$hello$$ WHERE id = 1",
		"UPDATE other_schema.order_items SET status = 'x' WHERE id = 1",
		"UPDATE order_items SET status = 'x' WHERE id = 1; DELETE FROM order_items WHERE id = 2",
		"UPDATE ONLY public.order_items SET status = 'x' WHERE id = 1",
		"DELETE FROM ONLY order_items WHERE id = 1",
	} {
		if _, err := CompileDMLSingleTX(CompileInput{
			Engine:       model.DBExecEnginePostgreSQL,
			DatabaseName: "orders",
			SchemaName:   "public",
			SQL:          bad,
			Bounds:       bounds,
			TableMeta:    meta,
		}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected PG ErrPlanRejected for %q, got %v", bad, err)
		}
	}

	t.Run("reject PG inherited or partitioned table", func(t *testing.T) {
		m := samplePGTableMeta()
		m.InheritanceCount = 1
		if _, err := CompileDMLSingleTX(CompileInput{
			Engine:       model.DBExecEnginePostgreSQL,
			DatabaseName: "orders",
			SchemaName:   "public",
			SQL:          "UPDATE public.order_items SET status = 'x' WHERE id = 1",
			Bounds:       bounds,
			TableMeta:    m,
		}); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected PG ErrPlanRejected for inherited table, got %v", err)
		}
	})
}
