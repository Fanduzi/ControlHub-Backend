package schemadiff_test

import (
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
	"github.com/fan/controlhub/internal/sqlexec"
)

func TestRenderCreateTableAndCombinedAlter_MySQLAndPG(t *testing.T) {
	validator := func(ep schemadiff.Endpoint, mode, sqlText string) error {
		_, err := sqlexec.ParseDDLTarget(ep.Engine, mode, ep.Database, ep.Schema, sqlText)
		return err
	}

	// MySQL: mirrors the approve_business multi-clause scenario (drop old unique index,
	// modify column type + comment, add two consecutive columns with AFTER chain,
	// add new secondary index, plus ON UPDATE CURRENT_TIMESTAMP preservation).
	src := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "mysql", Database: "yid"},
		Tables: []schemadiff.TableMeta{{
			Name:          "approve_business",
			StorageEngine: "InnoDB",
			TableCollate:  "utf8mb4_0900_ai_ci",
			TableComment:  "审批业务记录表",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint unsigned", Nullable: false, AutoIncrement: true, Comment: "自增ID"},
				{Name: "biz_id", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(50)", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "", Comment: "业务ID"},
				{Name: "app_id", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "", Comment: "应用ID"},
				{Name: "app_sub_id", OrdinalPosition: 4, DataType: "varchar", ColumnType: "varchar(32)", Nullable: true, DefaultKind: schemadiff.DefaultNull, Comment: "子应用ID"},
				{Name: "biz_data", OrdinalPosition: 5, DataType: "longtext", ColumnType: "longtext", Nullable: true, DefaultKind: schemadiff.DefaultNone, Comment: "审批数据"},
				{Name: "updated_at", OrdinalPosition: 6, DataType: "datetime", ColumnType: "datetime", Nullable: false, DefaultKind: schemadiff.DefaultExpression, DefaultValue: "CURRENT_TIMESTAMP", Extra: "DEFAULT_GENERATED on update CURRENT_TIMESTAMP", Comment: "更新时间"},
			},
			Indexes: []schemadiff.IndexMeta{
				{Name: "PRIMARY", Primary: true, Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "id", OrdinalInKey: 1}}},
				{Name: "idx_approve_id", Unique: false, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "biz_id", OrdinalInKey: 1}}},
			},
		}},
	}
	dst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 20, Engine: "mysql", Database: "rc_yid"},
		Tables: []schemadiff.TableMeta{{
			Name:          "approve_business",
			StorageEngine: "InnoDB",
			TableCollate:  "utf8mb4_0900_ai_ci",
			TableComment:  "审批业务记录表",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint unsigned", Nullable: false, AutoIncrement: true, Comment: "自增ID"},
				{Name: "biz_id", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(50)", Nullable: false, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "", Comment: "业务ID"},
				{Name: "biz_data", OrdinalPosition: 3, DataType: "text", ColumnType: "text", Nullable: true, DefaultKind: schemadiff.DefaultNone, Comment: "审批数据"},
				{Name: "updated_at", OrdinalPosition: 4, DataType: "datetime", ColumnType: "datetime", Nullable: false, DefaultKind: schemadiff.DefaultExpression, DefaultValue: "CURRENT_TIMESTAMP", Comment: "更新时间"},
			},
			Indexes: []schemadiff.IndexMeta{
				{Name: "PRIMARY", Primary: true, Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "id", OrdinalInKey: 1}}},
				{Name: "uniq_old_approve", Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "biz_id", OrdinalInKey: 1}}},
			},
		}},
	}

	res, err := schemadiff.ComputeWithOptions(src, dst, schemadiff.ComputeOptions{
		IncludeDestructive: true,
		TableNames:         []string{"approve_business"},
		Validator:          validator,
	})
	if err != nil {
		t.Fatalf("ComputeWithOptions failed: %v", err)
	}
	if len(res.TableDiffs) != 1 {
		t.Fatalf("expected 1 TableDiff, got %d", len(res.TableDiffs))
	}
	td := res.TableDiffs[0]
	if !strings.Contains(td.SourceCreateSQL, "ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间'") {
		t.Fatalf("SourceCreateSQL missing ON UPDATE + COMMENT:\n%s", td.SourceCreateSQL)
	}
	if !strings.Contains(td.SourceCreateSQL, "ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='审批业务记录表';") {
		t.Fatalf("SourceCreateSQL missing canonical table options:\n%s", td.SourceCreateSQL)
	}
	if strings.Contains(td.SourceCreateSQL, "AUTO_INCREMENT=") {
		t.Fatalf("SourceCreateSQL must omit volatile AUTO_INCREMENT=<n>:\n%s", td.SourceCreateSQL)
	}
	if !strings.Contains(td.TargetCreateSQL, "UNIQUE KEY `uniq_old_approve` (`biz_id`)") {
		t.Fatalf("TargetCreateSQL missing inline UNIQUE KEY:\n%s", td.TargetCreateSQL)
	}
	if td.CombinedAlter == nil {
		t.Fatalf("expected non-nil CombinedAlter")
	}
	if !td.CombinedAlter.CompileEligible || td.CombinedAlter.SuggestedExecutionMode != model.SQLExecModeMySQLInplace {
		t.Fatalf("expected combinedAlter compileEligible under mysql_inplace, got %+v", td.CombinedAlter)
	}
	if td.CombinedAlter.ClauseCount != 6 {
		t.Fatalf("expected 6 clauses (DROP INDEX, 2 MODIFY, 2 ADD COLUMN, ADD INDEX), got %d:\n%s", td.CombinedAlter.ClauseCount, td.CombinedAlter.SQL)
	}
	// Verify clause ordering and consecutive AFTER chain inside combined ALTER.
	dropPos := strings.Index(td.CombinedAlter.SQL, "DROP INDEX `uniq_old_approve`")
	modPos := strings.Index(td.CombinedAlter.SQL, "MODIFY COLUMN `biz_data` longtext")
	add1Pos := strings.Index(td.CombinedAlter.SQL, "ADD COLUMN `app_id` varchar(64) NOT NULL DEFAULT '' COMMENT '应用ID' AFTER `biz_id`")
	add2Pos := strings.Index(td.CombinedAlter.SQL, "ADD COLUMN `app_sub_id` varchar(32) NULL DEFAULT NULL COMMENT '子应用ID' AFTER `app_id`")
	addIdxPos := strings.Index(td.CombinedAlter.SQL, "ADD INDEX `idx_approve_id` (`biz_id`)")
	if !(dropPos >= 0 && dropPos < modPos && modPos < add1Pos && add1Pos < add2Pos && add2Pos < addIdxPos) {
		t.Fatalf("unexpected combined ALTER ordering or clauses:\n%s", td.CombinedAlter.SQL)
	}

	// Standalone atomic statement for app_sub_id must NOT reference nonexistent `app_id` in AFTER.
	for _, st := range res.Statements {
		if st.OperationKind == "add_column" && strings.Contains(st.SQL, "`app_sub_id`") {
			if strings.Contains(st.SQL, "AFTER `app_id`") {
				t.Fatalf("standalone atomic ADD COLUMN must not reference uncreated sibling column: %s", st.SQL)
			}
			if !strings.Contains(st.SQL, "AFTER `biz_id`") {
				t.Fatalf("standalone atomic ADD COLUMN should fall back to nearest existing dst column `biz_id`: %s", st.SQL)
			}
		}
	}

	// Scope-bound diffSha256 must differ when tableNames changes.
	resNoFilter, err := schemadiff.ComputeWithOptions(src, dst, schemadiff.ComputeOptions{
		IncludeDestructive: true,
		Validator:          validator,
	})
	if err != nil {
		t.Fatalf("ComputeWithOptions(no filter) failed: %v", err)
	}
	if resNoFilter.DiffSHA256 == res.DiffSHA256 {
		t.Fatalf("expected diffSha256 to bind tableNames scope")
	}

	// PostgreSQL: safe fast alters (ADD COLUMN + DROP NOT NULL + SET DEFAULT) merge into
	// a compile-eligible combinedAlter while COMMENT ON COLUMN stays preview-only.
	pgSrc := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 30, Engine: "postgresql", Database: "appdb", Schema: "app_schema"},
		Tables: []schemadiff.TableMeta{{
			Name:         "orders",
			TableComment: "Orders table",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", Nullable: false},
				{Name: "notes", OrdinalPosition: 2, DataType: "text", Nullable: true, DefaultKind: schemadiff.DefaultLiteral, DefaultValue: "none", Comment: "Operator note"},
				{Name: "coupon", OrdinalPosition: 3, DataType: "text", Nullable: true, DefaultKind: schemadiff.DefaultNone},
			},
		}},
	}
	pgDst := schemadiff.Snapshot{
		Endpoint: schemadiff.Endpoint{TargetResourceID: 40, Engine: "postgresql", Database: "appdb", Schema: "prod_schema"},
		Tables: []schemadiff.TableMeta{{
			Name:         "orders",
			TableComment: "Orders table",
			Columns: []schemadiff.ColumnMeta{
				{Name: "id", OrdinalPosition: 1, DataType: "bigint", Nullable: false},
				{Name: "notes", OrdinalPosition: 2, DataType: "text", Nullable: false, DefaultKind: schemadiff.DefaultNone, Comment: "Old note"},
			},
		}},
	}
	pgRes, err := schemadiff.ComputeWithValidator(pgSrc, pgDst, false, validator)
	if err != nil {
		t.Fatalf("PG ComputeWithValidator failed: %v", err)
	}
	if len(pgRes.TableDiffs) != 1 || pgRes.TableDiffs[0].CombinedAlter == nil {
		t.Fatalf("expected PG TableDiff with CombinedAlter: %+v", pgRes.TableDiffs)
	}
	pgTD := pgRes.TableDiffs[0]
	// SourceCreateSQL/TargetCreateSQL should omit cross-schema prefix to avoid noisy line-1 diff.
	if !strings.HasPrefix(pgTD.SourceCreateSQL, `CREATE TABLE "orders" (`) || !strings.HasPrefix(pgTD.TargetCreateSQL, `CREATE TABLE "orders" (`) {
		t.Fatalf("PG CreateSQL should use unqualified table header:\nsrc=%s\ndst=%s", pgTD.SourceCreateSQL, pgTD.TargetCreateSQL)
	}
	if !pgTD.CombinedAlter.CompileEligible || pgTD.CombinedAlter.SuggestedExecutionMode != model.SQLExecModePGSafeDDL {
		t.Fatalf("expected PG fast-alter CombinedAlter compileEligible, got %+v", pgTD.CombinedAlter)
	}
	if !strings.Contains(pgTD.CombinedAlter.SQL, `DROP NOT NULL`) || !strings.Contains(pgTD.CombinedAlter.SQL, `SET DEFAULT 'none'`) || !strings.Contains(pgTD.CombinedAlter.SQL, `ADD COLUMN "coupon"`) {
		t.Fatalf("unexpected PG CombinedAlter SQL:\n%s", pgTD.CombinedAlter.SQL)
	}
	foundCommentStmt := false
	for _, st := range pgRes.Statements {
		if st.OperationKind == "comment_column" {
			foundCommentStmt = true
			if st.CompileEligible || !strings.Contains(st.SQL, `COMMENT ON COLUMN "prod_schema"."orders"."notes" IS 'Operator note'`) {
				t.Fatalf("unexpected PG comment_column stmt: %+v", st)
			}
		}
	}
	if !foundCommentStmt {
		t.Fatalf("expected preview-only PG comment_column statement")
	}
}
