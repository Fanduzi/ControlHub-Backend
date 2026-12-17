package sqlexec

import (
	"errors"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func basePGRepackTableMeta() TableSafetyMetadata {
	return TableSafetyMetadata{
		Engine:             model.DBExecEnginePostgreSQL,
		ServerFlavor:       "postgresql",
		EngineVersion:      "16.4",
		DatabaseName:       "orders_pg",
		SchemaName:         "public",
		TableName:          "orders",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "permanent",
		PrimaryKeyColumns:  []string{"id"},
		NonNullUniqueKeys:  []UniqueKeyMeta{{Name: "orders_pkey", Columns: []string{"id"}}},
		IsReplica:          false,
		PGRepackExtVersion: "1.5.0",
	}
}

func TestParsePGRepackTarget(t *testing.T) {
	t.Run("explicit quoted target only", func(t *testing.T) {
		target, err := ParsePGRepackTarget("orders_pg", "public", "", `"app"."orders""2026"`)
		if err != nil {
			t.Fatalf("ParsePGRepackTarget failed: %v", err)
		}
		if target.SchemaName != "app" || target.TableName != `orders"2026` || target.ObjectName != `"app"."orders""2026"` {
			t.Fatalf("unexpected parsed target: %+v", target)
		}
	})

	t.Run("unqualified explicit target inherits default schema", func(t *testing.T) {
		target, err := ParsePGRepackTarget("orders_pg", "billing", "", "invoices")
		if err != nil {
			t.Fatalf("ParsePGRepackTarget failed: %v", err)
		}
		if target.SchemaName != "billing" || target.TableName != "invoices" {
			t.Fatalf("unexpected parsed target: %+v", target)
		}
	})

	t.Run("directive and SQL forms matching explicit target", func(t *testing.T) {
		inputs := []string{
			`pg_repack --table "public"."orders" --wait-timeout 60 --no-kill-backend`,
			`-- pg_repack --table="public"."orders"`,
			`REPACK TABLE "public"."orders";`,
			`VACUUM (FULL) "public"."orders";`,
			`REINDEX TABLE "public"."orders";`,
			`CLUSTER "public"."orders";`,
		}
		for _, sqlText := range inputs {
			target, err := ParsePGRepackTarget("orders_pg", "public", sqlText, `"public"."orders"`)
			if err != nil {
				t.Fatalf("ParsePGRepackTarget(%q) failed: %v", sqlText, err)
			}
			if target.SchemaName != "public" || target.TableName != "orders" {
				t.Fatalf("unexpected target for %q: %+v", sqlText, target)
			}
		}
	})

	t.Run("directive detection", func(t *testing.T) {
		if !IsPGRepackDirectiveText(`pg_repack --table "public"."orders"`) {
			t.Fatal("expected pg_repack CLI form to be detected as directive")
		}
		if !IsPGRepackDirectiveText(`"public"."orders"`) {
			t.Fatal("expected bare schema.table to be detected as directive")
		}
		if IsPGRepackDirectiveText(`VACUUM (ANALYZE) "public"."orders"`) {
			t.Fatal("VACUUM SQL must NOT be treated as non-SQL directive")
		}
	})

	t.Run("preserves exact quoted schema and table bytes including trailing spaces", func(t *testing.T) {
		inputs := []struct {
			name       string
			sql        string
			explicit   string
			wantSchema string
			wantTable  string
			wantObject string
		}{
			{
				name:       "explicit trailing-space table",
				explicit:   `"public"."orders "`,
				wantSchema: "public",
				wantTable:  "orders ",
				wantObject: `"public"."orders "`,
			},
			{
				name:       "cli directive trailing-space table and schema",
				sql:        `pg_repack --table "my schema "."orders " --only-indexes --wait-timeout 10 --jobs 3 --no-kill-backend`,
				wantSchema: "my schema ",
				wantTable:  "orders ",
				wantObject: `"my schema "."orders "`,
			},
			{
				name:       "bare quoted trailing-space target",
				sql:        `"public"."orders ";`,
				wantSchema: "public",
				wantTable:  "orders ",
				wantObject: `"public"."orders "`,
			},
			{
				name:       "VACUUM quoted trailing-space target",
				sql:        `VACUUM (ANALYZE) "my schema "."orders ";`,
				wantSchema: "my schema ",
				wantTable:  "orders ",
				wantObject: `"my schema "."orders "`,
			},
		}
		for _, tc := range inputs {
			t.Run(tc.name, func(t *testing.T) {
				target, _, err := ParsePGRepackInput("orders_pg", "public", tc.sql, tc.explicit)
				if err != nil {
					t.Fatalf("ParsePGRepackInput(%q, %q) failed: %v", tc.sql, tc.explicit, err)
				}
				if target.SchemaName != tc.wantSchema || target.TableName != tc.wantTable || target.ObjectName != tc.wantObject {
					t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", target.SchemaName, target.TableName, target.ObjectName, tc.wantSchema, tc.wantTable, tc.wantObject)
				}
			})
		}

		// "orders" and "orders " must be treated as distinct relations (never silently normalized together).
		if _, err := ParsePGRepackTarget("orders_pg", "public", `pg_repack --table "public"."orders"`, `"public"."orders "`); !errors.Is(err, ErrPlanRejected) {
			t.Fatalf("expected mismatch between orders and 'orders ', got: %v", err)
		}

		// CompilePGRepackPlan must also preserve schema/table trailing spaces verbatim.
		meta := basePGRepackTableMeta()
		meta.SchemaName = "my schema "
		meta.TableName = "orders "
		steps, err := CompilePlan(model.SQLExecModePGRepack, CompileInput{
			Engine:       model.DBExecEnginePostgreSQL,
			DatabaseName: "orders_pg",
			SchemaName:   "my schema ",
			Bounds: model.SQLExecPlanBounds{
				PGRepackOptions: &model.SQLExecPGRepackBounds{
					WaitTimeoutSec: 60,
					Jobs:           1,
					NoKillBackend:  true,
				},
			},
			TableMeta: meta,
		})
		if err != nil {
			t.Fatalf("CompilePlan with trailing-space schema/table failed: %v", err)
		}
		if steps[0].SchemaName != "my schema " || steps[0].TableName != "orders " || steps[0].ObjectName != `"my schema "."orders "` {
			t.Fatalf("compiled step mutated quoted identifiers: %+v", steps[0])
		}
		if !strings.Contains(steps[0].RenderedSQL, `--table "my schema "."orders " `) {
			t.Fatalf("rendered SQL mutated quoted identifiers: %q", steps[0].RenderedSQL)
		}
	})

	t.Run("strict CLI directive flag parsing and unknown token rejection", func(t *testing.T) {
		target, opts, err := ParsePGRepackInput("orders_pg", "public", `pg_repack --table public.orders --only-indexes --wait-timeout 10 --jobs 3 --no-kill-backend`, "")
		if err != nil {
			t.Fatalf("ParsePGRepackInput failed: %v", err)
		}
		if target.ObjectName != `"public"."orders"` {
			t.Fatalf("unexpected target: %+v", target)
		}
		if opts == nil || !opts.IsCLIDirective || opts.OnlyIndexes == nil || !*opts.OnlyIndexes ||
			opts.WaitTimeoutSec == nil || *opts.WaitTimeoutSec != 10 ||
			opts.Jobs == nil || *opts.Jobs != 3 ||
			opts.NoKillBackend == nil || !*opts.NoKillBackend {
			t.Fatalf("unexpected parsed directive opts: %+v", opts)
		}

		// Also accept --flag=value and reordered flags.
		_, optsEq, err := ParsePGRepackInput("orders_pg", "public", `pg_repack --only-indexes --wait-timeout=45 --jobs=2 --table="public"."orders"`, "")
		if err != nil {
			t.Fatalf("ParsePGRepackInput(=form) failed: %v", err)
		}
		if optsEq == nil || optsEq.OnlyIndexes == nil || !*optsEq.OnlyIndexes || *optsEq.WaitTimeoutSec != 45 || *optsEq.Jobs != 2 {
			t.Fatalf("unexpected =form directive opts: %+v", optsEq)
		}

		badDirectives := []string{
			`pg_repack --table public.orders --kill-backend`,
			`pg_repack --table public.orders --unknown-flag`,
			`pg_repack --table public.orders --all`,
			`pg_repack --table public.orders extra_token`,
			`pg_repack --table public.orders --wait-timeout 5`,
			`pg_repack --table public.orders --wait-timeout 999`,
			`pg_repack --table public.orders --jobs 0`,
			`pg_repack --table public.orders --jobs 9`,
			`pg_repack --table public.orders --wait-timeout`,
			`pg_repack --table public.orders --jobs`,
			`pg_repack --table public.orders --only-indexes --only-indexes`,
			`-- pg_repack --table public.orders --bogus`,
		}
		for _, raw := range badDirectives {
			if _, _, err := ParsePGRepackInput("orders_pg", "public", raw, ""); !errors.Is(err, ErrPlanRejected) {
				t.Fatalf("directive %q expected ErrPlanRejected, got: %v", raw, err)
			}
		}
	})

	t.Run("rejections", func(t *testing.T) {
		badCases := []struct {
			name     string
			sql      string
			explicit string
			wantSub  string
		}{
			{"empty target and sql", "", "", "requires a single target"},
			{"mismatched explicit and sql", `VACUUM "public"."events"`, `"public"."orders"`, "does not match"},
			{"system schema pg_catalog", "", `"pg_catalog"."pg_class"`, "system schema"},
			{"system schema information_schema", "", `"information_schema"."tables"`, "system schema"},
			{"system schema pg_temp", "", `"pg_temp_1"."scratch"`, "system schema"},
			{"destructive DROP TABLE rejected", `DROP TABLE "public"."orders"`, "", ""},
			{"DML DELETE rejected", `DELETE FROM "public"."orders" WHERE id = 1`, "", ""},
			{"multi-statement rejected", `VACUUM "public"."orders"; VACUUM "public"."events"`, "", ""},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParsePGRepackTarget("orders_pg", "public", tc.sql, tc.explicit)
				if !errors.Is(err, ErrPlanRejected) {
					t.Fatalf("err = %v, want ErrPlanRejected", err)
				}
				if tc.wantSub != "" && !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
					t.Fatalf("err %q missing substring %q", err.Error(), tc.wantSub)
				}
			})
		}
	})
}

func TestCompilePGRepackPlanAndLiveSafety(t *testing.T) {
	t.Run("success with PK and forced noKillBackend=true", func(t *testing.T) {
		meta := basePGRepackTableMeta()
		steps, err := CompilePlan(model.SQLExecModePGRepack, CompileInput{
			Engine:       model.DBExecEnginePostgreSQL,
			DatabaseName: "orders_pg",
			SchemaName:   "public",
			Bounds: model.SQLExecPlanBounds{
				PGRepackOptions: &model.SQLExecPGRepackBounds{
					OnlyIndexes:    false,
					WaitTimeoutSec: 90,
					Jobs:           2,
					NoKillBackend:  false, // compiler MUST server-force true
				},
			},
			TableMeta: meta,
		})
		if err != nil {
			t.Fatalf("CompilePlan(pg_repack) failed: %v", err)
		}
		if len(steps) != 1 {
			t.Fatalf("steps len = %d, want 1", len(steps))
		}
		if steps[0].Kind != model.SQLExecModePGRepack || steps[0].DDLSubKind != "pg_repack_table" {
			t.Fatalf("unexpected step: %+v", steps[0])
		}
		if !strings.Contains(steps[0].RenderedSQL, "--no-kill-backend") ||
			!strings.Contains(steps[0].RenderedSQL, "--wait-timeout 90") ||
			!strings.Contains(steps[0].RenderedSQL, "--jobs 2") ||
			strings.Contains(steps[0].RenderedSQL, "--only-indexes") {
			t.Fatalf("unexpected RenderedSQL: %q", steps[0].RenderedSQL)
		}
	})

	t.Run("success with NOT NULL UNIQUE key (no PK) and onlyIndexes=true", func(t *testing.T) {
		meta := basePGRepackTableMeta()
		meta.PrimaryKeyColumns = nil
		meta.NonNullUniqueKeys = []UniqueKeyMeta{{Name: "orders_code_uk", Columns: []string{"code"}}}

		steps, err := CompilePlan(model.SQLExecModePGRepack, CompileInput{
			Engine:       model.DBExecEnginePostgreSQL,
			DatabaseName: "orders_pg",
			SchemaName:   "public",
			Bounds: model.SQLExecPlanBounds{
				PGRepackOptions: &model.SQLExecPGRepackBounds{
					OnlyIndexes:    true,
					WaitTimeoutSec: 60,
					Jobs:           1,
					NoKillBackend:  true,
				},
			},
			TableMeta: meta,
		})
		if err != nil {
			t.Fatalf("CompilePlan(onlyIndexes) failed: %v", err)
		}
		if steps[0].DDLSubKind != "pg_repack_indexes" || !strings.Contains(steps[0].RenderedSQL, "--only-indexes") {
			t.Fatalf("unexpected index-only step: %+v", steps[0])
		}
	})

	t.Run("live safety hard rejections", func(t *testing.T) {
		cases := []struct {
			name    string
			mutate  func(m *TableSafetyMetadata, b *model.SQLExecPlanBounds)
			wantSub string
		}{
			{
				name:    "rejects standby in recovery",
				mutate:  func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.IsReplica = true },
				wantSub: "in recovery",
			},
			{
				name:    "rejects missing pg_repack extension",
				mutate:  func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.PGRepackExtVersion = "" },
				wantSub: "pg_repack extension is not installed",
			},
			{
				name:    "rejects non-existent table",
				mutate:  func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.Exists = false },
				wantSub: "does not exist",
			},
			{
				name:    "rejects non-base table (view/matview)",
				mutate:  func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.IsBaseTable = false },
				wantSub: "ordinary base table",
			},
			{
				name:    "rejects unlogged/temp table",
				mutate:  func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.StorageEngine = "unlogged" },
				wantSub: "permanent table",
			},
			{
				name: "rejects missing PK and NOT NULL UNIQUE index",
				mutate: func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) {
					m.PrimaryKeyColumns = nil
					m.NonNullUniqueKeys = nil
				},
				wantSub: "PRIMARY KEY or NOT NULL UNIQUE",
			},
			{
				name: "rejects waitTimeoutSec out of bounds",
				mutate: func(_ *TableSafetyMetadata, b *model.SQLExecPlanBounds) {
					b.PGRepackOptions.WaitTimeoutSec = 5
				},
				wantSub: "waitTimeoutSec",
			},
			{
				name: "rejects jobs out of bounds",
				mutate: func(_ *TableSafetyMetadata, b *model.SQLExecPlanBounds) {
					b.PGRepackOptions.Jobs = 8
				},
				wantSub: "jobs",
			},
			{
				name: "VerifyPGRepackLiveSafety directly rejects noKillBackend=false",
				mutate: func(_ *TableSafetyMetadata, b *model.SQLExecPlanBounds) {
					b.PGRepackOptions.NoKillBackend = false
				},
				wantSub: "noKillBackend",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				meta := basePGRepackTableMeta()
				bounds := model.SQLExecPlanBounds{
					PGRepackOptions: &model.SQLExecPGRepackBounds{
						WaitTimeoutSec: 60,
						Jobs:           1,
						NoKillBackend:  true,
					},
				}
				tc.mutate(&meta, &bounds)
				err := VerifyPGRepackLiveSafety(meta, bounds)
				if !errors.Is(err, ErrPlanRejected) {
					t.Fatalf("err = %v, want ErrPlanRejected", err)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("err %q missing %q", err.Error(), tc.wantSub)
				}
			})
		}
	})
}
