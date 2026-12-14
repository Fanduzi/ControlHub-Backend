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

func TestCombinedAlter_P1AndP2ReviewRegressions(t *testing.T) {
	validator := func(ep schemadiff.Endpoint, mode, sqlText string) error {
		_, err := sqlexec.ParseDDLTarget(ep.Engine, mode, ep.Database, ep.Schema, sqlText)
		return err
	}

	t.Run("P1_1_functional_index_replacement_never_emits_lone_drop", func(t *testing.T) {
		src := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "users",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "email", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(128)"},
				},
				Indexes: []schemadiff.IndexMeta{
					{Name: "uq_email", Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{Expression: "expression", OrdinalInKey: 1}}},
				},
			}},
		}
		dst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "users",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "email", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(128)"},
				},
				Indexes: []schemadiff.IndexMeta{
					{Name: "uq_email", Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "email", OrdinalInKey: 1}}},
				},
			}},
		}
		res, err := schemadiff.ComputeWithValidator(src, dst, true, validator)
		if err != nil {
			t.Fatalf("Compute failed: %v", err)
		}
		if res.TableDiffs[0].CombinedAlter != nil {
			t.Fatalf("expected nil CombinedAlter when only change is unrenderable unique replacement, got %+v", res.TableDiffs[0].CombinedAlter)
		}

		// Alongside an unrelated ADD COLUMN, CombinedAlter must omit DROP INDEX and stay preview-only.
		src.Tables[0].Columns = append(src.Tables[0].Columns, schemadiff.ColumnMeta{
			Name: "nickname", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)", Nullable: true, DefaultKind: schemadiff.DefaultNull,
		})
		resWithCol, err := schemadiff.ComputeWithValidator(src, dst, true, validator)
		if err != nil {
			t.Fatalf("Compute with col failed: %v", err)
		}
		ca := resWithCol.TableDiffs[0].CombinedAlter
		if ca == nil || strings.Contains(ca.SQL, "DROP INDEX") || ca.CompileEligible {
			t.Fatalf("expected preview-only CombinedAlter without lone DROP INDEX, got %+v", ca)
		}
	})

	t.Run("P1_1_index_on_skipped_generated_column_omitted", func(t *testing.T) {
		src := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "items",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "norm_name", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(64)", GeneratedExpr: "generated"},
					{Name: "note", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)", Nullable: true},
				},
				Indexes: []schemadiff.IndexMeta{
					{Name: "idx_norm", Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "norm_name", OrdinalInKey: 1}}},
				},
			}},
		}
		dst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "items",
				Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
			}},
		}
		res, err := schemadiff.ComputeWithValidator(src, dst, false, validator)
		if err != nil {
			t.Fatalf("Compute failed: %v", err)
		}
		ca := res.TableDiffs[0].CombinedAlter
		if ca == nil || strings.Contains(ca.SQL, "idx_norm") || ca.CompileEligible {
			t.Fatalf("expected CombinedAlter to omit idx_norm on skipped generated column and stay preview-only, got %+v", ca)
		}
	})

	t.Run("P1_3_tidb_chained_add_column_and_index_replacement_preview_only", func(t *testing.T) {
		src := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "tidb", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "orders",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "a", OrdinalPosition: 2, DataType: "int", ColumnType: "int", Nullable: true},
					{Name: "b", OrdinalPosition: 3, DataType: "int", ColumnType: "int", Nullable: true},
				},
			}},
		}
		dst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "tidb", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "orders",
				Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
			}},
		}
		res, err := schemadiff.ComputeWithValidator(src, dst, false, validator)
		if err != nil {
			t.Fatalf("TiDB Compute failed: %v", err)
		}
		ca := res.TableDiffs[0].CombinedAlter
		if ca == nil || ca.CompileEligible || ca.PreviewOnlyReason != schemadiff.PreviewUnsupportedAlter {
			t.Fatalf("TiDB consecutive ADD COLUMN chain must stay preview-only, got %+v", ca)
		}

		// Same-name index replacement on TiDB must also remain preview-only.
		srcIdx := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "tidb", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "orders",
				Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}, {Name: "code", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)"}},
				Indexes: []schemadiff.IndexMeta{{Name: "idx_code", Unique: true, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "code", OrdinalInKey: 1}}}},
			}},
		}
		dstIdx := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "tidb", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "orders",
				Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}, {Name: "code", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)"}},
				Indexes: []schemadiff.IndexMeta{{Name: "idx_code", Unique: false, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "code", OrdinalInKey: 1}}}},
			}},
		}
		resIdx, err := schemadiff.ComputeWithValidator(srcIdx, dstIdx, true, validator)
		if err != nil {
			t.Fatalf("TiDB idx Compute failed: %v", err)
		}
		if resIdx.TableDiffs[0].CombinedAlter == nil || resIdx.TableDiffs[0].CombinedAlter.CompileEligible {
			t.Fatalf("TiDB same-name index replacement must stay preview-only, got %+v", resIdx.TableDiffs[0].CombinedAlter)
		}
	})

	t.Run("P1_4_mysql_case_insensitive_vs_pg_case_sensitive_members", func(t *testing.T) {
		mySrc := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "users",
				Columns: []schemadiff.ColumnMeta{{Name: "EMAIL", OrdinalPosition: 1, DataType: "varchar", ColumnType: "varchar(128)"}},
				Indexes: []schemadiff.IndexMeta{{Name: "IDX_EMAIL", Unique: false, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "EMAIL", OrdinalInKey: 1}}}},
			}},
		}
		myDst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "users",
				Columns: []schemadiff.ColumnMeta{{Name: "email", OrdinalPosition: 1, DataType: "varchar", ColumnType: "varchar(128)"}},
				Indexes: []schemadiff.IndexMeta{{Name: "idx_email", Unique: false, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "email", OrdinalInKey: 1}}}},
			}},
		}
		myEq, err := schemadiff.ComputeWithValidator(mySrc, myDst, false, validator)
		if err != nil {
			t.Fatalf("MySQL equal case-only Compute failed: %v", err)
		}
		if len(myEq.TableDiffs) != 0 {
			t.Fatalf("MySQL case-only column/index names must compare equal, got %+v", myEq.TableDiffs)
		}

		// Changed uniqueness on case-only index name must classify as modified (NOT duplicate ADD INDEX).
		mySrc.Tables[0].Indexes[0].Unique = true
		myMod, err := schemadiff.ComputeWithValidator(mySrc, myDst, false, validator)
		if err != nil {
			t.Fatalf("MySQL changed case-only Compute failed: %v", err)
		}
		if len(myMod.TableDiffs) != 1 || len(myMod.TableDiffs[0].IndexDiffs) != 1 || myMod.TableDiffs[0].IndexDiffs[0].Status != schemadiff.DiffStatusModified {
			t.Fatalf("expected single modified index diff, got %+v", myMod.TableDiffs)
		}
		if myMod.TableDiffs[0].CombinedAlter != nil {
			t.Fatalf("includeDestructive=false must not emit duplicate ADD INDEX in CombinedAlter, got %+v", myMod.TableDiffs[0].CombinedAlter)
		}
		for _, st := range myMod.Statements {
			if st.CompileEligible || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(st.SQL)), "ALTER TABLE") {
				t.Fatalf("includeDestructive=false modified index must emit explanatory preview comment, got %+v", st)
			}
		}

		// PostgreSQL keeps exact case sensitivity.
		pgSrc := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 3, Engine: "postgresql", Database: "app", Schema: "public"},
			Tables: []schemadiff.TableMeta{{
				Name:    "users",
				Columns: []schemadiff.ColumnMeta{{Name: "EMAIL", OrdinalPosition: 1, DataType: "text"}},
			}},
		}
		pgDst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 4, Engine: "postgresql", Database: "app", Schema: "public"},
			Tables: []schemadiff.TableMeta{{
				Name:    "users",
				Columns: []schemadiff.ColumnMeta{{Name: "email", OrdinalPosition: 1, DataType: "text"}},
			}},
		}
		pgRes, err := schemadiff.ComputeWithValidator(pgSrc, pgDst, false, validator)
		if err != nil {
			t.Fatalf("PG case-sensitive Compute failed: %v", err)
		}
		if len(pgRes.TableDiffs) != 1 || len(pgRes.TableDiffs[0].ColumnDiffs) != 2 {
			t.Fatalf("PG must treat EMAIL and email as distinct columns, got %+v", pgRes.TableDiffs)
		}
	})

	t.Run("P1_5_long_comments_and_invisible_columns", func(t *testing.T) {
		for _, n := range []int{512, 513, 1024} {
			cmt := strings.Repeat("a", n)
			src := schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
				Tables: []schemadiff.TableMeta{{
					Name: "docs",
					Columns: []schemadiff.ColumnMeta{
						{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
						{Name: "body", OrdinalPosition: 2, DataType: "text", ColumnType: "text", Nullable: true, Comment: cmt},
					},
				}},
			}
			dst := schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
				Tables: []schemadiff.TableMeta{{
					Name: "docs",
					Columns: []schemadiff.ColumnMeta{
						{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					},
				}},
			}
			res, err := schemadiff.ComputeWithValidator(src, dst, false, validator)
			if err != nil {
				t.Fatalf("comment len %d Compute failed: %v", n, err)
			}
			if res.TableDiffs[0].CombinedAlter == nil || !res.TableDiffs[0].CombinedAlter.CompileEligible || !strings.Contains(res.TableDiffs[0].CombinedAlter.SQL, cmt) {
				t.Fatalf("comment len %d must synthesize intact and stay compileEligible: %+v", n, res.TableDiffs[0].CombinedAlter)
			}
		}

		// 1025-char overflow sentinel must withhold eligibility and never silently truncate.
		overflow := strings.Repeat("b", 1025)
		srcOver := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "docs",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "body", OrdinalPosition: 2, DataType: "text", ColumnType: "text", Nullable: true, Comment: overflow},
				},
			}},
		}
		dstOver := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:    "docs",
				Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
			}},
		}
		resOver, err := schemadiff.ComputeWithValidator(srcOver, dstOver, false, validator)
		if err != nil {
			t.Fatalf("overflow Compute failed: %v", err)
		}
		if resOver.TableDiffs[0].CombinedAlter != nil {
			t.Fatalf("overflow comment must not emit truncated CombinedAlter, got %+v", resOver.TableDiffs[0].CombinedAlter)
		}
		if len(resOver.Statements) != 1 || resOver.Statements[0].CompileEligible || resOver.Statements[0].PreviewOnlyReason != schemadiff.PreviewUnrepresentableDef {
			t.Fatalf("overflow comment atomic stmt must be PreviewUnrepresentableDef, got %+v", resOver.Statements)
		}

		// MySQL 8+ INVISIBLE column must preserve INVISIBLE in DDL and detect visibility-only drift.
		srcInv := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "secrets",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "internal_tag", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)", Nullable: true, Extra: "INVISIBLE"},
				},
			}},
		}
		dstInv := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name: "secrets",
				Columns: []schemadiff.ColumnMeta{
					{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
					{Name: "internal_tag", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)", Nullable: true, Extra: ""},
				},
			}},
		}
		resInv, err := schemadiff.ComputeWithValidator(srcInv, dstInv, false, validator)
		if err != nil {
			t.Fatalf("invisible Compute failed: %v", err)
		}
		if len(resInv.TableDiffs) != 1 || !strings.Contains(resInv.TableDiffs[0].SourceCreateSQL, "INVISIBLE") {
			t.Fatalf("expected visibility drift and INVISIBLE in SourceCreateSQL, got %+v", resInv.TableDiffs)
		}
		if resInv.TableDiffs[0].CombinedAlter == nil || !strings.Contains(resInv.TableDiffs[0].CombinedAlter.SQL, "INVISIBLE") {
			t.Fatalf("CombinedAlter must preserve INVISIBLE keyword, got %+v", resInv.TableDiffs[0].CombinedAlter)
		}
	})

	t.Run("P2_6_table_only_drift_and_P2_7_pg_schema_previews", func(t *testing.T) {
		src := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 1, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:          "events",
				StorageEngine: "InnoDB",
				TableCollate:  "utf8mb4_0900_ai_ci",
				TableComment:  "New table comment",
				Columns:       []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
			}},
		}
		dst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 2, Engine: "mysql", Database: "app"},
			Tables: []schemadiff.TableMeta{{
				Name:          "events",
				StorageEngine: "InnoDB",
				TableCollate:  "utf8mb4_0900_ai_ci",
				TableComment:  "Old table comment",
				Columns:       []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
			}},
		}
		res, err := schemadiff.ComputeWithValidator(src, dst, false, validator)
		if err != nil {
			t.Fatalf("table-only Compute failed: %v", err)
		}
		if len(res.TableDiffs) != 1 || res.TableDiffs[0].Status != schemadiff.TableStatusModified {
			t.Fatalf("expected table-only drift to surface modified TableDiff, got %+v", res.TableDiffs)
		}
		if !strings.Contains(res.TableDiffs[0].SourceCreateSQL, "New table comment") || !strings.Contains(res.TableDiffs[0].TargetCreateSQL, "Old table comment") {
			t.Fatalf("expected CREATE snapshots on table-only drift: %+v", res.TableDiffs[0])
		}

		// PG missing-table index preview, extra-table DROP preview, and newly-added column COMMENT must all qualify target schema.
		pgSrc := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "postgresql", Database: "appdb", Schema: "src_ns"},
			Tables: []schemadiff.TableMeta{
				{
					Name:    "new_tbl",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}},
					Indexes: []schemadiff.IndexMeta{{Name: "idx_new_id", Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "id", OrdinalInKey: 1}}}},
				},
				{
					Name: "existing_tbl",
					Columns: []schemadiff.ColumnMeta{
						{Name: "id", OrdinalPosition: 1, DataType: "bigint"},
						{Name: "label", OrdinalPosition: 2, DataType: "text", Nullable: true, Comment: "Added label comment"},
					},
				},
			},
		}
		pgDst := schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 20, Engine: "postgresql", Database: "appdb", Schema: "dst_ns"},
			Tables: []schemadiff.TableMeta{
				{
					Name:    "existing_tbl",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}},
				},
				{
					Name:    "extra_tbl",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}},
				},
			},
		}
		pgRes, err := schemadiff.ComputeWithValidator(pgSrc, pgDst, true, validator)
		if err != nil {
			t.Fatalf("PG schema-qualified Compute failed: %v", err)
		}
		var sawDrop, sawIdx, sawAddComment bool
		for _, st := range pgRes.Statements {
			switch st.OperationKind {
			case "drop_table":
				sawDrop = strings.Contains(st.SQL, `DROP TABLE "dst_ns"."extra_tbl"`)
			case "create_index":
				sawIdx = strings.Contains(st.SQL, `ON "dst_ns"."new_tbl"`)
			case "comment_column":
				sawAddComment = strings.Contains(st.SQL, `COMMENT ON COLUMN "dst_ns"."existing_tbl"."label" IS 'Added label comment'`)
			}
		}
		if !sawDrop || !sawIdx || !sawAddComment {
			t.Fatalf("PG schema-qualified previews incomplete: drop=%v idx=%v addComment=%v stmts=%+v", sawDrop, sawIdx, sawAddComment, pgRes.Statements)
		}
	})
}
