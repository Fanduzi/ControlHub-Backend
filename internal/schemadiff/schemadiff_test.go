package schemadiff_test

import (
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
	"github.com/fan/controlhub/internal/sqlexec"
)

func TestComputeSchemaDiff_MySQLAndPGAndTruncationSafety(t *testing.T) {
	validator := func(ep schemadiff.Endpoint, mode, sqlText string) error {
		_, err := sqlexec.ParseDDLTarget(ep.Engine, mode, ep.Database, ep.Schema, sqlText)
		return err
	}

	src := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "mysql", Database: "app_staging"},
		Tables: []schemadiff.TableMeta{
			{
				Name: "orders",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint unsigned", Nullable: false, AutoIncrement: true},
					{Name: "status", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "pending"},
					{Name: "region`code", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(16)", Nullable: true, DefaultKind: schemadiff.DefaultNull},
				},
				Indexes: []schemadiff.IndexMeta{
					{Name: "PRIMARY", Primary: true, Unique: true, Valid: true, Columns: []schemadiff.IndexColumnMeta{{ColumnName: "id", OrdinalInKey: 1}}},
					{Name: "idx_status_region", Unique: false, Valid: true, Columns: []schemadiff.IndexColumnMeta{{ColumnName: "status", OrdinalInKey: 1}, {ColumnName: "region`code", OrdinalInKey: 2}}},
				},
			},
			{
				Name: "new_audit_log",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint", Nullable: false},
				},
			},
		},
	}
	dst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 20, Engine: "mysql", Database: "app_prod"},
		Tables: []schemadiff.TableMeta{
			{
				Name: "orders",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint unsigned", Nullable: false, AutoIncrement: true},
					{Name: "status", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "pending"},
					{Name: "legacy_note", OrdinalPosition: 3, DataType: "text", ColumnType: "text", Nullable: true},
				},
				Indexes: []schemadiff.IndexMeta{
					{Name: "PRIMARY", Primary: true, Unique: true, Valid: true, Columns: []schemadiff.IndexColumnMeta{{ColumnName: "id", OrdinalInKey: 1}}},
				},
			},
			{
				Name: "obsolete_tmp",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint", Nullable: false},
				},
			},
		},
	}

	resSafe, err := schemadiff.ComputeWithValidator(src, dst, false, validator)
	if err != nil {
		t.Fatalf("ComputeWithValidator(false) failed: %v", err)
	}
	if resSafe.TablesMissingTarget != 1 || resSafe.TablesModified != 1 || resSafe.TablesExtraTarget != 1 {
		t.Fatalf("unexpected summary counts: %+v", resSafe)
	}
	foundAddCol := false
	foundAddIdx := false
	foundCreateTbl := false
	for _, st := range resSafe.Statements {
		if st.OperationKind == "drop_table" || st.OperationKind == "drop_column" {
			t.Fatalf("non-destructive diff emitted DROP statement: %+v", st)
		}
		if st.OperationKind == "add_column" {
			foundAddCol = true
			if !st.CompileEligible || st.SuggestedExecutionMode != model.SQLExecModeMySQLInplace {
				t.Fatalf("expected add_column compileEligible under mysql_inplace, got %+v", st)
			}
			if !strings.Contains(st.SQL, "`region``code`") {
				t.Fatalf("expected escaped backtick identifier in SQL, got %q", st.SQL)
			}
		}
		if st.OperationKind == "add_index" {
			foundAddIdx = true
			if !st.CompileEligible {
				t.Fatalf("expected add_index compileEligible, got %+v", st)
			}
		}
		if st.OperationKind == "create_table" {
			foundCreateTbl = true
			if st.CompileEligible || st.PreviewOnlyReason != schemadiff.PreviewCreateTable {
				t.Fatalf("create_table must stay preview-only, got %+v", st)
			}
		}
	}
	if !foundAddCol || !foundAddIdx || !foundCreateTbl {
		t.Fatalf("missing expected statements: addCol=%v addIdx=%v createTbl=%v", foundAddCol, foundAddIdx, foundCreateTbl)
	}

	// Truncation refuses ALL executable DDL synthesis!
	truncSrc := src
	truncSrc.Truncated = true
	truncSrc.TruncationReason = "table limit 200 exceeded"
	resTrunc, err := schemadiff.ComputeWithValidator(truncSrc, dst, true, validator)
	if err != nil {
		t.Fatalf("ComputeWithValidator(truncated) failed: %v", err)
	}
	if !resTrunc.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	for _, st := range resTrunc.Statements {
		if st.CompileEligible {
			t.Fatalf("truncated diff must NEVER mark any statement compileEligible: %+v", st)
		}
		if st.PreviewOnlyReason != schemadiff.PreviewSnapshotTruncated {
			t.Fatalf("expected previewOnlyReason=%q on truncated stmt, got %+v", schemadiff.PreviewSnapshotTruncated, st)
		}
	}

	// PG safe index CONCURRENTLY grades eligible under pg_safe_ddl.
	pgSrc := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 30, Engine: "postgresql", Database: "appdb", Schema: "app_schema"},
		Tables: []schemadiff.TableMeta{{
			Name:    "events",
			Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}, {Name: "kind", OrdinalPosition: 2, DataType: "text", Nullable: true}},
			Indexes: []schemadiff.IndexMeta{{Name: "idx_events_kind", Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "kind", OrdinalInKey: 1}}}},
		}},
	}
	pgDst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 31, Engine: "postgresql", Database: "appdb", Schema: "app_schema"},
		Tables: []schemadiff.TableMeta{{
			Name:    "events",
			Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}},
		}},
	}
	pgRes, err := schemadiff.ComputeWithValidator(pgSrc, pgDst, false, validator)
	if err != nil {
		t.Fatalf("PG ComputeWithValidator failed: %v", err)
	}
	eligiblePG := 0
	for _, st := range pgRes.Statements {
		if st.CompileEligible && st.SuggestedExecutionMode == model.SQLExecModePGSafeDDL {
			eligiblePG++
		}
	}
	if eligiblePG < 2 {
		t.Fatalf("expected PG ADD COLUMN and CREATE INDEX CONCURRENTLY both compileEligible, got %+v", pgRes.Statements)
	}
}

func TestPGBackslashDefaultAndMySQLFulltextAndModifiedIndexPreviewOnly(t *testing.T) {
	validator := func(ep schemadiff.Endpoint, mode, sqlText string) error {
		_, err := sqlexec.ParseDDLTarget(ep.Engine, mode, ep.Database, ep.Schema, sqlText)
		return err
	}

	// P1 #2: PostgreSQL string default with backslash MUST NOT double backslashes.
	pgSrc := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 30, Engine: "postgresql", Database: "appdb", Schema: "app_schema"},
		Tables: []schemadiff.TableMeta{{
			Name: "cfg",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint"},
				{Name: "win_path", OrdinalPosition: 2, DataType: "text", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: `A\B'C`},
			},
		}},
	}
	pgDst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 31, Engine: "postgresql", Database: "appdb", Schema: "app_schema"},
		Tables: []schemadiff.TableMeta{{
			Name:    "cfg",
			Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}},
		}},
	}
	pgRes, err := schemadiff.ComputeWithValidator(pgSrc, pgDst, false, validator)
	if err != nil {
		t.Fatalf("PG backslash default diff failed: %v", err)
	}
	if len(pgRes.Statements) != 1 || !pgRes.Statements[0].CompileEligible {
		t.Fatalf("expected 1 compile-eligible PG ADD COLUMN, got %+v", pgRes.Statements)
	}
	wantPGSQL := `ALTER TABLE "app_schema"."cfg" ADD COLUMN "win_path" text NOT NULL DEFAULT 'A\B''C'`
	if pgRes.Statements[0].SQL != wantPGSQL {
		t.Fatalf("PG backslash default SQL = %q, want %q", pgRes.Statements[0].SQL, wantPGSQL)
	}

	// P1 #3: MySQL FULLTEXT index and same-name modified index MUST stay preview-only.
	mySrc := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "mysql", Database: "appdb"},
		Tables: []schemadiff.TableMeta{{
			Name: "articles",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
				{Name: "title", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(128)"},
				{Name: "slug", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)"},
			},
			Indexes: []schemadiff.IndexMeta{
				{Name: "ft_title", Valid: true, IndexMethod: "fulltext", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "title", OrdinalInKey: 1}}},
				{Name: "idx_slug", Valid: true, Unique: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "slug", OrdinalInKey: 1}}},
				{Name: "idx_title_bt", Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "title", OrdinalInKey: 1}}},
			},
		}},
	}
	myDst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 20, Engine: "mysql", Database: "appdb"},
		Tables: []schemadiff.TableMeta{{
			Name: "articles",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
				{Name: "title", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(128)"},
				{Name: "slug", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)"},
			},
			Indexes: []schemadiff.IndexMeta{
				{Name: "idx_slug", Valid: true, Unique: false, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "slug", OrdinalInKey: 1}}},
			},
		}},
	}
	myRes, err := schemadiff.ComputeWithValidator(mySrc, myDst, false, validator)
	if err != nil {
		t.Fatalf("MySQL index diff failed: %v", err)
	}
	var sawFT, sawModIdx, sawPlainBT bool
	for _, st := range myRes.Statements {
		switch {
		case strings.Contains(st.SQL, "ft_title"):
			sawFT = true
			if st.CompileEligible {
				t.Fatalf("FULLTEXT index must NEVER be compileEligible: %+v", st)
			}
		case strings.Contains(st.SQL, "idx_slug"):
			sawModIdx = true
			if st.CompileEligible {
				t.Fatalf("modified same-name index replacement must NEVER be compileEligible: %+v", st)
			}
		case strings.Contains(st.SQL, "idx_title_bt"):
			sawPlainBT = true
			if !st.CompileEligible {
				t.Fatalf("new plain BTREE index should be compileEligible: %+v", st)
			}
		}
	}
	if !sawFT || !sawModIdx || !sawPlainBT {
		t.Fatalf("missing index statements: ft=%v mod=%v bt=%v stmts=%+v", sawFT, sawModIdx, sawPlainBT, myRes.Statements)
	}
}
