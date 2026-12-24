package dbdiag

import (
	"slices"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func workloadKeys(refs []WorkloadTableRef) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.Key())
	}
	return out
}

func TestAnalyzeSQLWorkloadAST_MySQLAndTiDBWriteAttribution(t *testing.T) {
	tests := []struct {
		name          string
		engine        string
		sql           string
		defaultSchema string
		wantOp        string
		wantWrites    []string
		wantReadOnly  []string
		wantRead      []string
		wantConfirmed bool
	}{
		{
			name:          "UPDATE JOIN distinguishes write target from read-only joined table",
			engine:        model.DBDiagEngineMySQL,
			sql:           "UPDATE `orders` AS o JOIN `users` AS u ON o.user_id = u.id SET o.status = ? WHERE u.tier IN ( ... )",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"shop_demo.orders"},
			wantReadOnly:  []string{"shop_demo.users"},
			wantConfirmed: true,
		},
		{
			name:          "Multi-table UPDATE attributes all mutated targets",
			engine:        model.DBDiagEngineTiDB,
			sql:           "UPDATE shop_demo.orders o, shop_demo.inventory i SET o.status = ?, i.stock = i.stock - ? WHERE o.sku_id = i.sku_id",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"shop_demo.inventory", "shop_demo.orders"},
			wantReadOnly:  []string{},
			wantConfirmed: true,
		},
		{
			name:          "DELETE t1 FROM t1 JOIN t2 attributes only deleted target",
			engine:        model.DBDiagEngineMySQL,
			sql:           "DELETE o FROM orders AS o JOIN archived_users AS u ON o.user_id = u.id WHERE u.deleted_at < ?",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpDelete,
			wantWrites:    []string{"shop_demo.orders"},
			wantReadOnly:  []string{"shop_demo.archived_users"},
			wantConfirmed: true,
		},
		{
			name:          "DELETE FROM t1 USING t1 JOIN t2 attributes only deleted target",
			engine:        model.DBDiagEngineTiDB,
			sql:           "DELETE FROM t1 USING `audit_tmp` AS t1 JOIN `accounts` AS t2 ON t1.acct_id = t2.id WHERE t2.active = ?",
			defaultSchema: "ledger_demo",
			wantOp:        model.DBWorkloadOpDelete,
			wantWrites:    []string{"ledger_demo.audit_tmp"},
			wantReadOnly:  []string{"ledger_demo.accounts"},
			wantConfirmed: true,
		},
		{
			name:          "INSERT INTO t1 SELECT FROM t2 attributes write to t1 and read-only to t2",
			engine:        model.DBDiagEngineMySQL,
			sql:           "INSERT INTO `order_archive` SELECT * FROM `orders` WHERE `created_at` < ?",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpInsert,
			wantWrites:    []string{"shop_demo.order_archive"},
			wantReadOnly:  []string{"shop_demo.orders"},
			wantConfirmed: true,
		},
		{
			name:          "REPLACE INTO t1 with VALUES ellipsis normalizes and attributes",
			engine:        model.DBDiagEngineTiDB,
			sql:           "REPLACE INTO `shop_demo`.`session_tokens` (`id`, `payload`) VALUES (?+)",
			defaultSchema: "other_db",
			wantOp:        model.DBWorkloadOpInsert,
			wantWrites:    []string{"shop_demo.session_tokens"},
			wantReadOnly:  []string{},
			wantConfirmed: true,
		},
		{
			name:          "SELECT FROM systems AS sys does NOT exclude business table alias sys",
			engine:        model.DBDiagEngineMySQL,
			sql:           "SELECT sys.id, m.name FROM `systems` AS sys JOIN `modules` AS m ON sys.id = m.system_id WHERE sys.id IN ( ? , ... )",
			defaultSchema: "app_db",
			wantOp:        model.DBWorkloadOpSelect,
			wantRead:      []string{"app_db.modules", "app_db.systems"},
			wantConfirmed: false,
		},
		{
			name:          "System schema qualified tables are excluded",
			engine:        model.DBDiagEngineMySQL,
			sql:           "SELECT * FROM performance_schema.table_io_waits_summary_by_table JOIN sys.innodb_lock_waits ON 1=1",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpSelect,
			wantRead:      []string{},
			wantConfirmed: false,
		},
		{
			name:          "Ambiguous unqualified joined UPDATE leaves write targets empty instead of guessing left table",
			engine:        model.DBDiagEngineMySQL,
			sql:           "UPDATE customers c JOIN orders o ON o.customer_id = c.id SET shipped_at = ?",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{},
			wantReadOnly:  []string{},
			wantConfirmed: false,
		},
		{
			name:          "Mixed qualified and unqualified joined UPDATE attributes only qualified target and stays unconfirmed without labeling peer read-only",
			engine:        model.DBDiagEngineMySQL,
			sql:           "UPDATE customers c JOIN orders o ON o.customer_id = c.id SET o.status = ?, shipped_at = ?",
			defaultSchema: "shop_demo",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"shop_demo.orders"},
			wantReadOnly:  []string{},
			wantConfirmed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := AnalyzeSQLWorkloadAST(tc.engine, tc.sql, tc.defaultSchema)
			if !got.Parsed {
				t.Fatalf("expected Parsed=true for %q", tc.sql)
			}
			if got.OpType != tc.wantOp {
				t.Fatalf("OpType = %q, want %q", got.OpType, tc.wantOp)
			}
			if got.WriteTargetConfirmed != tc.wantConfirmed {
				t.Fatalf("WriteTargetConfirmed = %v, want %v", got.WriteTargetConfirmed, tc.wantConfirmed)
			}
			if gotW := workloadKeys(got.WriteTargets); !slices.Equal(gotW, tc.wantWrites) {
				t.Fatalf("WriteTargets = %v, want %v", gotW, tc.wantWrites)
			}
			if len(tc.wantReadOnly) > 0 || len(got.ReadOnlyJoinedTables) > 0 {
				if gotRO := workloadKeys(got.ReadOnlyJoinedTables); !slices.Equal(gotRO, tc.wantReadOnly) {
					t.Fatalf("ReadOnlyJoinedTables = %v, want %v", gotRO, tc.wantReadOnly)
				}
			}
			if len(tc.wantRead) > 0 || len(got.ReadTables) > 0 {
				if gotR := workloadKeys(got.ReadTables); !slices.Equal(gotR, tc.wantRead) {
					t.Fatalf("ReadTables = %v, want %v", gotR, tc.wantRead)
				}
			}
		})
	}
}

func TestAnalyzeSQLWorkloadAST_PostgreSQLWriteAttribution(t *testing.T) {
	tests := []struct {
		name             string
		sql              string
		defaultSchema    string
		wantOp           string
		wantWrites       []string
		wantModCTEWrites []string
		wantReadOnly     []string
		wantRead         []string
		wantConfirmed    bool
	}{
		{
			name:          "PG UPDATE FROM distinguishes write target from read-only FROM table",
			sql:           "UPDATE public.orders o SET status = $1 FROM public.users u WHERE o.user_id = u.id AND u.tier = $2",
			defaultSchema: "public",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"public.orders"},
			wantReadOnly:  []string{"public.users"},
			wantConfirmed: true,
		},
		{
			name:          "PG DELETE USING distinguishes deleted target from USING table",
			sql:           "DELETE FROM analytics.events e USING analytics.retention_rules r WHERE e.kind = r.kind AND e.created_at < $1",
			defaultSchema: "public",
			wantOp:        model.DBWorkloadOpDelete,
			wantWrites:    []string{"analytics.events"},
			wantReadOnly:  []string{"analytics.retention_rules"},
			wantConfirmed: true,
		},
		{
			name:          "PG INSERT SELECT with CTE excludes CTE name and separates source table",
			sql:           "WITH hot AS (SELECT id FROM raw_events WHERE score > $1) INSERT INTO fact_events SELECT * FROM hot",
			defaultSchema: "public",
			wantOp:        model.DBWorkloadOpInsert,
			wantWrites:    []string{"public.fact_events"},
			wantReadOnly:  []string{"public.raw_events"},
			wantConfirmed: true,
		},
		{
			name:          "PG SELECT preserves systems AS sys alias while filtering pg_catalog",
			sql:           "SELECT sys.id FROM systems AS sys JOIN pg_catalog.pg_class c ON c.oid = $1",
			defaultSchema: "public",
			wantOp:        model.DBWorkloadOpSelect,
			wantRead:      []string{"public.systems"},
			wantConfirmed: false,
		},
		{
			name:             "PG modifying CTE tracks nested DELETE target as modifying write and NOT readOnlyJoinedTables",
			sql:              "WITH moved AS (DELETE FROM orders RETURNING *) INSERT INTO archive SELECT * FROM moved",
			defaultSchema:    "",
			wantOp:           model.DBWorkloadOpInsert,
			wantWrites:       []string{"archive"},
			wantModCTEWrites: []string{"orders"},
			wantReadOnly:     []string{},
			wantConfirmed:    true,
		},
		{
			name:             "PG SELECT wrapping modifying CTE excludes modified table from ReadTables",
			sql:              "WITH del AS (DELETE FROM public.orders WHERE status = $1 RETURNING id) SELECT count(*) FROM del",
			defaultSchema:    "",
			wantOp:           model.DBWorkloadOpSelect,
			wantModCTEWrites: []string{"public.orders"},
			wantRead:         []string{},
			wantConfirmed:    false,
		},
		{
			name:          "PG unqualified table leaves schema unresolved when defaultSchema is empty",
			sql:           "UPDATE orders SET status = $1 WHERE id = $2",
			defaultSchema: "",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"orders"},
			wantConfirmed: true,
		},
		{
			name:          "PG preserves case of quoted identifiers distinct from lowercase tables",
			sql:           `UPDATE public."Orders" o SET status = $1 FROM public.orders lo WHERE o.id = lo.id`,
			defaultSchema: "",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"public.Orders"},
			wantReadOnly:  []string{"public.orders"},
			wantConfirmed: true,
		},
		{
			name:          "PG does NOT exclude user schema named sys (MySQL-only system schema)",
			sql:           "UPDATE sys.orders SET status = $1 WHERE id = $2",
			defaultSchema: "",
			wantOp:        model.DBWorkloadOpUpdate,
			wantWrites:    []string{"sys.orders"},
			wantConfirmed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := AnalyzeSQLWorkloadAST(model.DBDiagEnginePostgreSQL, tc.sql, tc.defaultSchema)
			if !got.Parsed {
				t.Fatalf("expected Parsed=true for %q", tc.sql)
			}
			if got.OpType != tc.wantOp {
				t.Fatalf("OpType = %q, want %q", got.OpType, tc.wantOp)
			}
			if got.WriteTargetConfirmed != tc.wantConfirmed {
				t.Fatalf("WriteTargetConfirmed = %v, want %v", got.WriteTargetConfirmed, tc.wantConfirmed)
			}
			if gotW := workloadKeys(got.WriteTargets); !slices.Equal(gotW, tc.wantWrites) {
				t.Fatalf("WriteTargets = %v, want %v", gotW, tc.wantWrites)
			}
			if len(tc.wantModCTEWrites) > 0 || len(got.ModifyingCTEWriteTargets) > 0 {
				if gotMW := workloadKeys(got.ModifyingCTEWriteTargets); !slices.Equal(gotMW, tc.wantModCTEWrites) {
					t.Fatalf("ModifyingCTEWriteTargets = %v, want %v", gotMW, tc.wantModCTEWrites)
				}
			}
			if len(tc.wantReadOnly) > 0 || len(got.ReadOnlyJoinedTables) > 0 {
				if gotRO := workloadKeys(got.ReadOnlyJoinedTables); !slices.Equal(gotRO, tc.wantReadOnly) {
					t.Fatalf("ReadOnlyJoinedTables = %v, want %v", gotRO, tc.wantReadOnly)
				}
			}
			if len(tc.wantRead) > 0 || len(got.ReadTables) > 0 {
				if gotR := workloadKeys(got.ReadTables); !slices.Equal(gotR, tc.wantRead) {
					t.Fatalf("ReadTables = %v, want %v", gotR, tc.wantRead)
				}
			}
		})
	}
}

func TestSanitizeWorkloadDigestText_MasksLiteralsAndBoundsLength(t *testing.T) {
	rawMySQL := "UPDATE `orders` /* pii: alice@example.com */ SET `email` = 'alice@example.com', `total` = 98765.43, `token` = 0xdeadbeef WHERE `id` = 42 -- secret comment\n"
	got := SanitizeWorkloadDigestText(model.DBDiagEngineMySQL, rawMySQL)
	for _, forbidden := range []string{"alice@example.com", "98765", "deadbeef", "42", "secret comment", "/*"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("sanitized MySQL digest leaked %q: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "UPDATE `orders`") || !strings.Contains(got, "?") {
		t.Fatalf("unexpected sanitized MySQL digest: %q", got)
	}

	rawPG := `UPDATE "orders" SET note = $$secret-dollar-body$$, email = 'bob@example.com' WHERE id = $1 AND score > 500`
	gotPG := SanitizeWorkloadDigestText(model.DBDiagEnginePostgreSQL, rawPG)
	for _, forbidden := range []string{"secret-dollar-body", "bob@example.com", "500"} {
		if strings.Contains(gotPG, forbidden) {
			t.Fatalf("sanitized PG digest leaked %q: %q", forbidden, gotPG)
		}
	}
	if !strings.Contains(gotPG, "$1") || !strings.Contains(gotPG, `"orders"`) {
		t.Fatalf("expected PG identifier and $1 preserved, got: %q", gotPG)
	}

	if gotPriv := SanitizeWorkloadDigestText(model.DBDiagEnginePostgreSQL, "<insufficient privilege>"); gotPriv != "" {
		t.Fatalf("expected empty string for PG insufficient privilege marker, got %q", gotPriv)
	}

	longSQL := "SELECT " + strings.Repeat("a, ", 300) + "b FROM orders"
	bounded := SanitizeWorkloadDigestText(model.DBDiagEngineMySQL, longSQL)
	if len([]rune(bounded)) > model.MaxDBWorkloadDigestText {
		t.Fatalf("bounded digest length = %d, want <= %d", len([]rune(bounded)), model.MaxDBWorkloadDigestText)
	}
}
