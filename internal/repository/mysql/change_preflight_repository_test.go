package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/sqllint"
)

var tableWorkloadSnapshotCols = []string{
	"captured_at",
	"interval_sec",
	"database_name",
	"table_name",
	"delta_insert_rows",
	"delta_update_rows",
	"delta_delete_rows",
	"delta_select_rows",
	"counter_reset_detected",
}

func TestListTableWorkloadSnapshots24h_PushesTableFilterAndOrdersNewestFirstThenReverses(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewChangePreflightRepository(db)
	since := time.Date(2027, 1, 1, 0, 0, 0, 123456789, time.FixedZone("CST", 8*3600))
	wantSince := since.UTC().Truncate(time.Microsecond)

	t1 := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	t2 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	t3 := time.Date(2027, 1, 1, 23, 55, 0, 0, time.UTC)

	rows := sqlmock.NewRows(tableWorkloadSnapshotCols).
		AddRow(t3, uint32(300), "shop_demo", "orders", uint64(9000), uint64(1200), uint64(50), uint64(4000), 0).
		AddRow(t2, uint32(300), "other_db", "orders", uint64(7777), uint64(0), uint64(0), uint64(0), 0).
		AddRow(t2, uint32(300), "shop_demo", "order_items", nil, nil, nil, nil, 1).
		AddRow(t1, uint32(300), "shop_demo", "orders", uint64(100), uint64(20), uint64(5), uint64(800), 0)

	mock.ExpectQuery(
		`SELECT captured_at, interval_sec, database_name, table_name,\s+`+
			`delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,\s+`+
			`counter_reset_detected\s+`+
			`FROM db_table_workload_snapshots\s+`+
			`WHERE resource_id = \?\s+`+
			`AND target_generation = \?\s+`+
			`AND captured_at >= \?\s+`+
			`AND table_name IN \(\?, \?\)\s+`+
			`ORDER BY captured_at DESC, id DESC\s+`+
			`LIMIT 2000`,
	).
		WithArgs(uint64(42), uint64(3), wantSince, "orders", "order_items").
		WillReturnRows(rows)

	got, err := repo.ListTableWorkloadSnapshots24h(
		context.Background(),
		42,
		3,
		[]sqllint.TableRef{
			{Schema: "shop_demo", Table: "orders"},
			{Schema: "shop_demo", Table: "order_items"},
		},
		"shop_demo",
		since,
	)
	if err != nil {
		t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3 (cross-database row must be excluded): %+v", len(got), got)
	}
	if !got[0].CapturedAt.Equal(t1) || got[0].TableName != "orders" || got[0].DeltaInsertRows == nil || *got[0].DeltaInsertRows != 100 {
		t.Fatalf("got[0] = %+v, want earliest snapshot t1 for shop_demo.orders", got[0])
	}
	if !got[1].CapturedAt.Equal(t2) || got[1].TableName != "order_items" || !got[1].CounterResetDetected || got[1].DeltaInsertRows != nil {
		t.Fatalf("got[1] = %+v, want middle snapshot t2 for shop_demo.order_items with reset=true and nil deltas", got[1])
	}
	if !got[2].CapturedAt.Equal(t3) || got[2].TableName != "orders" || got[2].DeltaInsertRows == nil || *got[2].DeltaInsertRows != 9000 {
		t.Fatalf("got[2] = %+v, want newest snapshot t3 for shop_demo.orders", got[2])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestListTableWorkloadSnapshots24h_DeduplicatesTablesAndHandlesEmptyInput(t *testing.T) {
	t.Run("empty and blank inputs issue zero queries", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewChangePreflightRepository(db)
		since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

		got, err := repo.ListTableWorkloadSnapshots24h(context.Background(), 42, 1, nil, "shop_demo", since)
		if err != nil || got != nil {
			t.Fatalf("empty tables = (%v, %v), want (nil, nil)", got, err)
		}

		got, err = repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			42,
			1,
			[]sqllint.TableRef{{Table: ""}, {Table: "   "}},
			"shop_demo",
			since,
		)
		if err != nil || got != nil {
			t.Fatalf("blank tables = (%v, %v), want (nil, nil)", got, err)
		}

		got, err = repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			0,
			1,
			[]sqllint.TableRef{{Table: "orders"}},
			"shop_demo",
			since,
		)
		if err != nil || got != nil {
			t.Fatalf("zero resourceID = (%v, %v), want (nil, nil)", got, err)
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("duplicate and blank entries deduplicate cleanly in SQL IN clause", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewChangePreflightRepository(db)
		since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		captured := since.Add(2 * time.Hour)

		mock.ExpectQuery(
			`FROM db_table_workload_snapshots\s+`+
				`WHERE resource_id = \?\s+`+
				`AND target_generation = \?\s+`+
				`AND captured_at >= \?\s+`+
				`AND table_name IN \(\?, \?\)\s+`+
				`ORDER BY captured_at DESC, id DESC\s+`+
				`LIMIT 2000`,
		).
			WithArgs(uint64(42), uint64(2), since, "orders", "order_items").
			WillReturnRows(sqlmock.NewRows(tableWorkloadSnapshotCols).
				AddRow(captured, uint32(60), "shop_demo", "orders", uint64(50), uint64(10), uint64(0), uint64(100), 0))

		got, err := repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			42,
			2,
			[]sqllint.TableRef{
				{Schema: "shop_demo", Table: "orders"},
				{Schema: "shop_demo", Table: " orders "},
				{Schema: "shop_demo", Table: "  "},
				{Schema: "shop_demo", Table: "order_items"},
				{Schema: "", Table: "orders"},
			},
			"shop_demo",
			since,
		)
		if err != nil {
			t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
		}
		if len(got) != 1 || got[0].TableName != "orders" {
			t.Fatalf("got = %+v, want 1 row for orders", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}

func TestListTableWorkloadSnapshots24h_CaseInsensitiveMatchPreserved(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewChangePreflightRepository(db)
	since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := since.Add(1 * time.Hour)
	t2 := since.Add(2 * time.Hour)

	// Under utf8mb4_0900_bin, requesting "Orders" must bind both exact trimmed
	// "Orders" and lowercased "orders" so case-folded MySQL/TiDB snapshots and
	// quoted PostgreSQL identifiers both match in SQL.
	mock.ExpectQuery(
		`FROM db_table_workload_snapshots\s+`+
			`WHERE resource_id = \?\s+`+
			`AND target_generation = \?\s+`+
			`AND captured_at >= \?\s+`+
			`AND table_name IN \(\?, \?\)\s+`+
			`ORDER BY captured_at DESC, id DESC\s+`+
			`LIMIT 2000`,
	).
		WithArgs(uint64(77), uint64(4), since, "Orders", "orders").
		WillReturnRows(sqlmock.NewRows(tableWorkloadSnapshotCols).
			AddRow(t2, uint32(60), "shop_demo", "orders", uint64(400), uint64(50), uint64(10), uint64(900), 0).
			AddRow(t1, uint32(60), "shop_demo", "Orders", uint64(200), uint64(25), uint64(5), uint64(450), 0))

	got, err := repo.ListTableWorkloadSnapshots24h(
		context.Background(),
		77,
		4,
		[]sqllint.TableRef{{Schema: "Shop_Demo", Table: "Orders"}},
		"shop_demo",
		since,
	)
	if err != nil {
		t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
	}
	if !got[0].CapturedAt.Equal(t1) || got[0].TableName != "Orders" {
		t.Fatalf("got[0] = %+v, want t1 Orders", got[0])
	}
	if !got[1].CapturedAt.Equal(t2) || got[1].TableName != "orders" {
		t.Fatalf("got[1] = %+v, want t2 orders", got[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestListTableWorkloadSnapshots24h_PGSchemaVsDatabaseNameCompatibility(t *testing.T) {
	since := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := since.Add(3 * time.Hour)
	t2 := since.Add(4 * time.Hour)

	t.Run("explicit PG schema matches public snapshot and excludes other schemas", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewChangePreflightRepository(db)

		// SQL intentionally omits database_name IN (...) so PG schema names in
		// database_name are never excluded by defaultDB holding the PG database name.
		mock.ExpectQuery(
			`FROM db_table_workload_snapshots\s+`+
				`WHERE resource_id = \?\s+`+
				`AND target_generation = \?\s+`+
				`AND captured_at >= \?\s+`+
				`AND table_name IN \(\?\)\s+`+
				`ORDER BY captured_at DESC, id DESC\s+`+
				`LIMIT 2000`,
		).
			WithArgs(uint64(91), uint64(5), since, "orders").
			WillReturnRows(sqlmock.NewRows(tableWorkloadSnapshotCols).
				AddRow(t2, uint32(60), "public", "orders", uint64(600), uint64(100), uint64(20), uint64(1500), 0).
				AddRow(t1, uint32(60), "archive", "orders", uint64(99999), uint64(0), uint64(0), uint64(0), 0))

		got, err := repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			91,
			5,
			[]sqllint.TableRef{{Schema: "public", Table: "orders"}},
			"shop_db",
			since,
		)
		if err != nil {
			t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
		}
		if len(got) != 1 || got[0].DatabaseName != "public" || got[0].TableName != "orders" || !got[0].CapturedAt.Equal(t2) {
			t.Fatalf("got = %+v, want only public.orders at t2", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("unqualified PG ref with defaultDB still matches schemaname rows when defaultDB absent", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewChangePreflightRepository(db)

		mock.ExpectQuery(
			`FROM db_table_workload_snapshots\s+`+
				`WHERE resource_id = \?\s+`+
				`AND target_generation = \?\s+`+
				`AND captured_at >= \?\s+`+
				`AND table_name IN \(\?\)\s+`+
				`ORDER BY captured_at DESC, id DESC\s+`+
				`LIMIT 2000`,
		).
			WithArgs(uint64(92), uint64(5), since, "orders").
			WillReturnRows(sqlmock.NewRows(tableWorkloadSnapshotCols).
				AddRow(t2, uint32(60), "public", "orders", uint64(800), uint64(200), uint64(10), uint64(1200), 0).
				AddRow(t1, uint32(60), "", "orders", uint64(100), uint64(10), uint64(0), uint64(200), 0))

		got, err := repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			92,
			5,
			[]sqllint.TableRef{{Schema: "", Table: "orders"}},
			"shop_db",
			since,
		)
		if err != nil {
			t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
		}
		if len(got) != 2 || !got[0].CapturedAt.Equal(t1) || !got[1].CapturedAt.Equal(t2) || got[1].DatabaseName != "public" {
			t.Fatalf("got = %+v, want both unqualified digest row (t1) and public.orders row (t2) in ASC order", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("unqualified MySQL ref prefers exact defaultDB rows over another database", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		repo := NewChangePreflightRepository(db)

		mock.ExpectQuery(
			`FROM db_table_workload_snapshots\s+`+
				`WHERE resource_id = \?\s+`+
				`AND target_generation = \?\s+`+
				`AND captured_at >= \?\s+`+
				`AND table_name IN \(\?\)\s+`+
				`ORDER BY captured_at DESC, id DESC\s+`+
				`LIMIT 2000`,
		).
			WithArgs(uint64(93), uint64(5), since, "orders").
			WillReturnRows(sqlmock.NewRows(tableWorkloadSnapshotCols).
				AddRow(t2, uint32(60), "shop_demo", "orders", uint64(500), uint64(50), uint64(5), uint64(1000), 0).
				AddRow(t1, uint32(60), "other_db", "orders", uint64(99999), uint64(0), uint64(0), uint64(0), 0))

		got, err := repo.ListTableWorkloadSnapshots24h(
			context.Background(),
			93,
			5,
			[]sqllint.TableRef{{Schema: "", Table: "orders"}},
			"shop_demo",
			since,
		)
		if err != nil {
			t.Fatalf("ListTableWorkloadSnapshots24h: %v", err)
		}
		if len(got) != 1 || got[0].DatabaseName != "shop_demo" || !got[0].CapturedAt.Equal(t2) {
			t.Fatalf("got = %+v, want only shop_demo.orders when exact defaultDB match exists", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}
