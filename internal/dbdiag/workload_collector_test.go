package dbdiag

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestBuildTableWorkloadSamples_HybridMySQLAndTiDBAttribution(t *testing.T) {
	ioRows := []rawTableIORow{
		{
			DatabaseName: "shop_demo",
			TableName:    "orders",
			InsertRows:   500,
			UpdateRows:   12000,
			DeleteRows:   100,
			SelectRows:   3000,
			TotalOps:     15600,
			LatencyMs:    1850.5,
		},
		{
			DatabaseName: "shop_demo",
			TableName:    "users",
			InsertRows:   10,
			UpdateRows:   5,
			DeleteRows:   0,
			SelectRows:   15000,
			TotalOps:     15015,
			LatencyMs:    220.25,
		},
		{
			DatabaseName: "performance_schema",
			TableName:    "threads",
			InsertRows:   999999,
		},
	}
	digestRows := []rawWorkloadDigestRow{
		{
			SchemaName:   "shop_demo",
			Digest:       "dig_upd_join",
			DigestText:   "UPDATE `orders` o JOIN `users` u ON o.user_id = u.id SET o.status = 'paid' WHERE u.tier IN ( ... )",
			StmtCount:    4000,
			LatencyMs:    1800.0,
			RowsAffected: 12000,
			RowsExamined: 48000,
		},
		{
			SchemaName:   "shop_demo",
			Digest:       "dig_del_join",
			DigestText:   "DELETE o FROM `orders` o JOIN `users` u ON o.user_id = u.id WHERE u.id = 99",
			StmtCount:    50,
			LatencyMs:    40.0,
			RowsAffected: 100,
			RowsExamined: 200,
		},
	}

	samples := buildTableWorkloadSamples(model.DBDiagEngineMySQL, ioRows, digestRows, "")
	if len(samples) != 2 {
		t.Fatalf("expected 2 business tables (system schema excluded), got %d: %+v", len(samples), samples)
	}
	orders := samples[0]
	if orders.TableName != "orders" || orders.AttributionSource != model.DBWorkloadSourceHybrid {
		t.Fatalf("expected orders hybrid first, got %+v", orders)
	}
	if orders.CumUpdateRows != 12000 || orders.CumDeleteRows != 100 || orders.CumStmtCount != 4050 {
		t.Fatalf("unexpected orders counters: %+v", orders)
	}
	if orders.CumRowsExamined != 48200 {
		t.Fatalf("expected summed MySQL hybrid rows_examined 48000+200=48200, got %d", orders.CumRowsExamined)
	}
	if orders.CumLatencyMs != 1850.5 {
		t.Fatalf("expected MySQL table_io latency 1850.5 preserved, got %.2f", orders.CumLatencyMs)
	}
	if len(orders.TopDigests) != 2 {
		t.Fatalf("expected 2 write digests on orders, got %+v", orders.TopDigests)
	}
	if !orders.TopDigests[0].WriteTargetConfirmed || len(orders.TopDigests[0].ReadOnlyJoinedTables) != 1 || orders.TopDigests[0].ReadOnlyJoinedTables[0] != "shop_demo.users" {
		t.Fatalf("unexpected top digest write attribution on orders: %+v", orders.TopDigests[0])
	}

	// Crucial invariant: users was ONLY a read-only joined table in UPDATE/DELETE digests,
	// so it MUST NOT inherit write digests from orders!
	users := samples[1]
	if users.TableName != "users" || users.AttributionSource != model.DBWorkloadSourceTableIO {
		t.Fatalf("expected users table_io without leaked write digests, got %+v", users)
	}
	if len(users.TopDigests) != 0 {
		t.Fatalf("read-only joined table users must not receive write digests: %+v", users.TopDigests)
	}
}

func TestBuildTableWorkloadSamples_TiDBASTOnlyNeverBlamesJoinedTable(t *testing.T) {
	digestRows := []rawWorkloadDigestRow{
		{
			SchemaName:   "ledger_demo",
			Digest:       "tidb_upd_1",
			DigestText:   "UPDATE `ledger_entries` le JOIN `accounts` a ON le.account_id = a.id SET le.status = ? WHERE a.region = ?",
			StmtCount:    900,
			LatencyMs:    620.0,
			RowsAffected: 9000,
			RowsExamined: 18000,
		},
	}

	samples := buildTableWorkloadSamples(model.DBDiagEngineTiDB, nil, digestRows, "")
	if len(samples) != 1 {
		t.Fatalf("expected strictly 1 write-target table in TiDB digest_ast mode, got %d: %+v", len(samples), samples)
	}
	if samples[0].DatabaseName != "ledger_demo" || samples[0].TableName != "ledger_entries" {
		t.Fatalf("unexpected TiDB attributed table: %+v", samples[0])
	}
	if samples[0].AttributionSource != model.DBWorkloadSourceDigestAST || samples[0].CumUpdateRows != 9000 {
		t.Fatalf("unexpected TiDB sample stats: %+v", samples[0])
	}
	if len(samples[0].TopDigests) != 1 || len(samples[0].TopDigests[0].ReadOnlyJoinedTables) != 1 || samples[0].TopDigests[0].ReadOnlyJoinedTables[0] != "ledger_demo.accounts" {
		t.Fatalf("expected readOnlyJoinedTables=[ledger_demo.accounts], got %+v", samples[0].TopDigests)
	}
}

func TestCollectMySQLTableWorkload_HonestDegradationPaths(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	t.Run("performance_schema disabled returns unavailable without faking zeros", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@performance_schema`).
			WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("0"))

		res, err := CollectMySQLTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectMySQLTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapUnavailable || !strings.Contains(res.CapabilityReason, "performance_schema") {
			t.Fatalf("expected unavailable capability, got status=%q reason=%q", res.CapabilityStatus, res.CapabilityReason)
		}
		if len(res.Samples) != 0 {
			t.Fatalf("expected 0 samples when performance_schema disabled, got %d", len(res.Samples))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("access denied on both performance_schema views returns permission_denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@performance_schema`).
			WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`FROM performance_schema\.table_io_waits_summary_by_table`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})
		mock.ExpectQuery(`FROM performance_schema\.events_statements_summary_by_digest`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

		res, err := CollectMySQLTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectMySQLTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapPermissionDenied || len(res.Samples) != 0 {
			t.Fatalf("expected permission_denied with 0 samples, got status=%q samples=%d", res.CapabilityStatus, len(res.Samples))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("table_io available with digest denied returns partial", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@performance_schema`).
			WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`FROM performance_schema\.table_io_waits_summary_by_table`).
			WillReturnRows(sqlmock.NewRows([]string{"s", "t", "ins", "upd", "del", "fetch", "star", "pico"}).
				AddRow("shop_demo", "orders", uint64(10), uint64(400), uint64(5), uint64(100), uint64(515), uint64(150000000000)))
		mock.ExpectQuery(`FROM performance_schema\.events_statements_summary_by_digest`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

		res, err := CollectMySQLTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectMySQLTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapPartial || !strings.Contains(res.CapabilityReason, model.DBWorkloadCapPermissionDenied) {
			t.Fatalf("expected partial capability referencing permission_denied, got status=%q reason=%q", res.CapabilityStatus, res.CapabilityReason)
		}
		if len(res.Samples) != 1 || res.Samples[0].AttributionSource != model.DBWorkloadSourceTableIO || res.Samples[0].CumUpdateRows != 400 {
			t.Fatalf("unexpected partial samples: %+v", res.Samples)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestCollectTiDBTableWorkload_FallbackAndDegradation(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	t.Run("falls back from CLUSTER_STATEMENTS_SUMMARY to STATEMENTS_SUMMARY with AST write attribution and interval epoch", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1146, Message: "Table 'INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY' doesn't exist"})
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.STATEMENTS_SUMMARY`).
			WillReturnRows(sqlmock.NewRows([]string{"schema", "digest", "text", "exec", "lat", "aff", "keys", "min_begin", "max_begin", "epoch_count"}).
				AddRow("ledger_demo", "d_tidb_1", "UPDATE ledger_entries le JOIN accounts a ON le.account_id = a.id SET le.status = ? WHERE a.region = ?", uint64(500), uint64(250000000), float64(5000), float64(10000), "2026-12-24T01:00:00Z", "2026-12-24T01:00:00Z", uint64(1)))

		res, err := CollectTiDBTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectTiDBTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapAvailable || len(res.Samples) != 1 {
			t.Fatalf("expected available with 1 write target, got status=%q samples=%+v", res.CapabilityStatus, res.Samples)
		}
		if res.Samples[0].TableName != "ledger_entries" || res.Samples[0].CumUpdateRows != 5000 || res.Samples[0].SourceIntervalEpoch != "2026-12-24T01:00:00Z" {
			t.Fatalf("unexpected TiDB fallback sample: %+v", res.Samples[0])
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("marks mixed TiDB cluster SUMMARY_BEGIN_TIME epochs as incomparable", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`).
			WillReturnRows(sqlmock.NewRows([]string{"schema", "digest", "text", "exec", "lat", "aff", "keys", "min_begin", "max_begin", "epoch_count"}).
				AddRow("ledger_demo", "d_tidb_mix", "UPDATE ledger_entries SET status = ? WHERE id = ?", uint64(300), uint64(100000000), float64(300), float64(600), "2026-12-24T01:00:00Z", "2026-12-24T01:30:00Z", uint64(2)))

		res, err := CollectTiDBTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectTiDBTableWorkload: %v", err)
		}
		if len(res.Samples) != 1 || res.Samples[0].SourceIntervalEpoch != "mixed" {
			t.Fatalf("expected SourceIntervalEpoch=mixed for mixed cluster epochs, got %+v", res.Samples)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("access denied on CLUSTER_STATEMENTS_SUMMARY returns permission_denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied; you need PROCESS privilege"})

		res, err := CollectTiDBTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectTiDBTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapPermissionDenied || len(res.Samples) != 0 {
			t.Fatalf("expected permission_denied with 0 samples, got status=%q samples=%d", res.CapabilityStatus, len(res.Samples))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("unknown non-transport error degrades honestly to unavailable", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`).
			WillReturnError(errors.New("statement summary disabled"))

		res, err := CollectTiDBTableWorkload(context.Background(), db, now)
		if err != nil {
			t.Fatalf("CollectTiDBTableWorkload: %v", err)
		}
		if res.CapabilityStatus != model.DBWorkloadCapUnavailable || len(res.Samples) != 0 {
			t.Fatalf("expected unavailable with 0 samples, got status=%q samples=%d", res.CapabilityStatus, len(res.Samples))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestBuildTableWorkloadSamples_PGHybridLatencyCasePreservationAndSysSchema(t *testing.T) {
	ioRows := []rawTableIORow{
		{
			DatabaseName:    "public",
			TableName:       "orders",
			UpdateRows:      500,
			SelectRows:      4000,
			RowsExamined:    4000,
			HasLatency:      false,
			HasRowsExamined: true,
		},
		{
			DatabaseName:    "public",
			TableName:       "Orders",
			UpdateRows:      150,
			SelectRows:      100,
			RowsExamined:    100,
			HasLatency:      false,
			HasRowsExamined: true,
		},
		{
			DatabaseName:    "sys",
			TableName:       "orders",
			InsertRows:      80,
			RowsExamined:    80,
			HasLatency:      false,
			HasRowsExamined: true,
		},
	}
	digestRows := []rawWorkloadDigestRow{
		{
			SchemaName:   "",
			Digest:       "pg_ord_upd_1",
			DigestText:   "UPDATE public.orders SET status = $1 WHERE id = $2",
			StmtCount:    120,
			LatencyMs:    345.25,
			RowsAffected: 500,
			RowsExamined: 500,
		},
		{
			SchemaName:   "",
			Digest:       "pg_ord_upd_2",
			DigestText:   "UPDATE public.orders SET amount = $1 WHERE id = $2",
			StmtCount:    30,
			LatencyMs:    54.75,
			RowsAffected: 60,
			RowsExamined: 60,
		},
		{
			SchemaName:   "",
			Digest:       "pg_quoted_upd",
			DigestText:   `UPDATE public."Orders" SET status = $1 WHERE id = $2`,
			StmtCount:    40,
			LatencyMs:    95.5,
			RowsAffected: 150,
			RowsExamined: 150,
		},
		{
			SchemaName:   "",
			Digest:       "pg_unqual_upd",
			DigestText:   "UPDATE orders SET status = $1 WHERE id = $2",
			StmtCount:    10,
			LatencyMs:    22.0,
			RowsAffected: 25,
			RowsExamined: 25,
		},
		{
			SchemaName:   "",
			Digest:       "pg_sys_ins",
			DigestText:   "INSERT INTO sys.orders (id) VALUES ($1)",
			StmtCount:    80,
			LatencyMs:    40.0,
			RowsAffected: 80,
			RowsExamined: 80,
		},
	}

	samples := buildTableWorkloadSamples(model.DBDiagEnginePostgreSQL, ioRows, digestRows, "")
	byKey := make(map[string]model.DBTableWorkloadSample, len(samples))
	for _, s := range samples {
		byKey[model.FormatTableKey(s.DatabaseName, s.TableName)] = s
	}

	// 1. PG hybrid public.orders preserves table_io rows + carries summed PG digest latency (345.25 + 54.75 = 400.00)!
	ord, ok := byKey["public.orders"]
	if !ok {
		t.Fatalf("missing public.orders in %+v", byKey)
	}
	if ord.AttributionSource != model.DBWorkloadSourceHybrid || ord.CumLatencyMs != 400.0 || ord.CumStmtCount != 150 || ord.CumUpdateRows != 500 || ord.CumRowsExamined != 4000 {
		t.Fatalf("unexpected PG hybrid public.orders: %+v", ord)
	}

	// 2. Quoted public."Orders" remains completely distinct from public.orders!
	quotedOrd, ok := byKey["public.Orders"]
	if !ok {
		t.Fatalf("missing case-distinct public.Orders in %+v", byKey)
	}
	if quotedOrd.CumUpdateRows != 150 || quotedOrd.CumLatencyMs != 95.5 {
		t.Fatalf("unexpected public.Orders sample: %+v", quotedOrd)
	}

	// 3. Ambiguous unqualified PG digest when 2+ physical schemas share relname
	// ("public.orders" and "sys.orders") MUST NOT emit a duplicate additive ""."orders"
	// table row that would double-count physical writes.
	if _, dup := byKey["orders"]; dup {
		t.Fatalf("ambiguous unqualified PG digest must not emit duplicate standalone 'orders' row: %+v", byKey["orders"])
	}

	// 4. PostgreSQL sys.orders is NOT dropped (sys is MySQL-only system schema)!
	sysOrd, ok := byKey["sys.orders"]
	if !ok || sysOrd.AttributionSource != model.DBWorkloadSourceHybrid || sysOrd.CumInsertRows != 80 || sysOrd.CumLatencyMs != 40.0 {
		t.Fatalf("expected PG sys.orders preserved, got %+v", sysOrd)
	}
}

func TestBuildTableWorkloadSamples_MixedJoinedUpdateDoesNotChargePartialSubset(t *testing.T) {
	// P1 #8: UPDATE customers c JOIN orders o ON o.customer_id=c.id SET c.flag=c.flag, shipped_at=?
	// has WriteTargetConfirmed=false because shipped_at is unqualified (owned by orders).
	// Digest-only attribution MUST NOT charge 100 affected rows onto customers!
	digestRows := []rawWorkloadDigestRow{
		{
			SchemaName:   "shop_demo",
			Digest:       "mixed_upd_join",
			DigestText:   "UPDATE customers c JOIN orders o ON o.customer_id = c.id SET c.flag = c.flag, shipped_at = ?",
			StmtCount:    10,
			LatencyMs:    120.0,
			RowsAffected: 100,
			RowsExamined: 500,
		},
	}

	samples := buildTableWorkloadSamples(model.DBDiagEngineMySQL, nil, digestRows, "")
	for _, s := range samples {
		if s.TableName == "customers" {
			if s.CumUpdateRows != 0 || s.CumInsertRows != 0 || s.CumDeleteRows != 0 {
				t.Fatalf("unconfirmed mixed joined UPDATE charged %d update rows onto customers: %+v", s.CumUpdateRows, s)
			}
			if s.OpBreakdown != nil && s.OpBreakdown.Update.RowsAffected != 0 {
				t.Fatalf("unconfirmed mixed joined UPDATE charged opBreakdown rowsAffected=%d onto customers", s.OpBreakdown.Update.RowsAffected)
			}
			for _, d := range s.TopDigests {
				if d.RowsAffected != 0 || d.WriteTargetConfirmed {
					t.Fatalf("expected WriteTargetConfirmed=false and RowsAffected=0 on unconfirmed digest, got %+v", d)
				}
			}
		}
	}
}

func TestBuildTableWorkloadSamples_PGUnqualifiedDigestSingleMatchAvoidsDoubleCount(t *testing.T) {
	// P1 #10: For both default `public` and tenant `tenant_a` search_path:
	// - When pg_stat_user_tables sees exactly ONE physical schema.orders (100 writes)
	//   and pg_stat_statements has unqualified `UPDATE orders ...` (100 writes),
	//   attach digest latency/statements/metadata to that physical table so total
	//   writes = 100 (NOT 200) and write share = 100% (NOT 50%)!
	// - When 0 physical tables match relname while pg_stat_user_tables is available,
	//   do NOT emit a duplicate standalone ""."<table>" row.
	for _, schema := range []string{"public", "tenant_a"} {
		t.Run("search_path_"+schema, func(t *testing.T) {
			ioRows := []rawTableIORow{
				{
					DatabaseName:    schema,
					TableName:       "orders",
					UpdateRows:      100,
					SelectRows:      50,
					RowsExamined:    50,
					HasLatency:      false,
					HasRowsExamined: true,
				},
			}
			digestRows := []rawWorkloadDigestRow{
				{
					SchemaName:   "",
					Digest:       "pg_unqual_ord",
					DigestText:   "UPDATE orders SET status = $1 WHERE id = $2",
					StmtCount:    25,
					LatencyMs:    88.5,
					RowsAffected: 100,
					RowsExamined: 100,
				},
				{
					SchemaName:   "",
					Digest:       "pg_unqual_missing",
					DigestText:   "UPDATE ghost_table SET status = $1 WHERE id = $2",
					StmtCount:    5,
					LatencyMs:    12.0,
					RowsAffected: 40,
					RowsExamined: 40,
				},
			}

			samples := buildTableWorkloadSamples(model.DBDiagEnginePostgreSQL, ioRows, digestRows, "")
			if len(samples) != 1 {
				t.Fatalf("expected strictly 1 physical sample for %s.orders (no duplicate or unmatched unqualified row), got %d: %+v", schema, len(samples), samples)
			}
			got := samples[0]
			if got.DatabaseName != schema || got.TableName != "orders" || got.AttributionSource != model.DBWorkloadSourceHybrid {
				t.Fatalf("expected hybrid %s.orders, got %+v", schema, got)
			}
			totalWrites := got.CumInsertRows + got.CumUpdateRows + got.CumDeleteRows
			if totalWrites != 100 {
				t.Fatalf("total writes = %d, want 100 (must not double-count to 200)", totalWrites)
			}
			if got.CumStmtCount != 25 || got.CumLatencyMs != 88.5 || len(got.TopDigests) != 1 {
				t.Fatalf("expected digest latency/stmts/metadata attached to %s.orders, got %+v", schema, got)
			}
			// Share is 100 / 100 = 100% (not 50%!).
			var sumWrites uint64
			for _, s := range samples {
				sumWrites += s.CumInsertRows + s.CumUpdateRows + s.CumDeleteRows
			}
			writeSharePct := (float64(totalWrites) / float64(sumWrites)) * 100.0
			if writeSharePct != 100.0 {
				t.Fatalf("writeSharePct = %.1f%%, want 100.0%%", writeSharePct)
			}
		})
	}
}

func TestBuildTableWorkloadSamples_RecentLastSeenBeatsIdleHistoricalDigests(t *testing.T) {
	// P1 #17: 55 idle historical digests (each 1,000,000 lifetime rows, old LastSeenMs)
	// plus 1 recently active digest (6,000 rows, fresh LastSeenMs) MUST retain the
	// active digest at rank #1 instead of dropping it before differencing.
	ioRows := []rawTableIORow{
		{DatabaseName: "shop_demo", TableName: "orders", UpdateRows: 55006000, LatencyMs: 5000, HasLatency: true},
	}
	oldSeen := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).UnixMilli()
	freshSeen := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC).UnixMilli()
	digestRows := make([]rawWorkloadDigestRow, 0, 56)
	for i := range 55 {
		digestRows = append(digestRows, rawWorkloadDigestRow{
			SchemaName:   "shop_demo",
			Digest:       "idle_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26))),
			DigestText:   "UPDATE orders SET status = ? WHERE id = ?",
			StmtCount:    100000,
			LatencyMs:    10000.0,
			RowsAffected: 1000000,
			RowsExamined: 1000000,
			LastSeenMs:   oldSeen,
		})
	}
	digestRows = append(digestRows, rawWorkloadDigestRow{
		SchemaName:   "shop_demo",
		Digest:       "active_recent",
		DigestText:   "UPDATE orders SET amount_cents = ? WHERE customer_id = ?",
		StmtCount:    600,
		LatencyMs:    450.0,
		RowsAffected: 6000,
		RowsExamined: 12000,
		LastSeenMs:   freshSeen,
	})

	samples := buildTableWorkloadSamples(model.DBDiagEngineMySQL, ioRows, digestRows, "")
	if len(samples) != 1 || len(samples[0].TopDigests) == 0 {
		t.Fatalf("expected 1 orders sample with digests, got %+v", samples)
	}
	if samples[0].TopDigests[0].Digest != "active_recent" {
		t.Fatalf("expected active_recent digest ranked #1 by LastSeenMs, got %+v", samples[0].TopDigests[0])
	}
}

func TestBuildTableWorkloadSamples_UnqualifiedJoinedUpdateAttributesNothing(t *testing.T) {
	digestRows := []rawWorkloadDigestRow{
		{
			SchemaName:   "shop_demo",
			Digest:       "ambig_upd",
			DigestText:   "UPDATE customers c JOIN orders o ON o.customer_id = c.id SET shipped_at = ?",
			StmtCount:    500,
			LatencyMs:    900.0,
			RowsAffected: 10000,
			RowsExamined: 50000,
		},
	}
	samples := buildTableWorkloadSamples(model.DBDiagEngineMySQL, nil, digestRows, "")
	if len(samples) != 0 {
		t.Fatalf("expected 0 attributed tables for ambiguous unqualified joined UPDATE, got %+v", samples)
	}
}
