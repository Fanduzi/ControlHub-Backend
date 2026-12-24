package dbdiag

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestCollectTiDBHealthProfileFromDB_HonestUnsupportedAndStaleStats(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// 1. missing_primary_key
	mock.ExpectQuery("FROM information_schema.TABLES t").
		WithArgs(healthMaxMissingPKTables).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "TABLE_ROWS", "TOTAL_BYTES"}))

	// 2. table_sizes (DATA_FREE ignored on TiDB -> BloatRatioPct must stay nil) + full-target total storage
	mock.ExpectQuery("SELECT TABLE_SCHEMA").
		WithArgs(healthMaxTableSizes).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "DATA_LENGTH", "INDEX_LENGTH", "DATA_FREE", "TABLE_ROWS"}).
			AddRow("ledger_demo", "entries", 5000000, 1000000, 999999, 100000))
	mock.ExpectQuery("SUM\\(COALESCE\\(DATA_LENGTH, 0\\)\\)").
		WillReturnRows(sqlmock.NewRows([]string{"DATA_TOTAL", "INDEX_TOTAL"}).
			AddRow(uint64(5000000), uint64(1000000)))

	// 3. redundant_indexes (fetches max+1 to detect truncation)
	mock.ExpectQuery("FROM information_schema.STATISTICS").
		WithArgs(healthMaxStatisticsRows + 1).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "INDEX_NAME", "NON_UNIQUE", "SEQ_IN_INDEX", "COLUMN_NAME", "SUB_PART", "INDEX_TYPE"}))

	// 4. auto_increment_saturation
	mock.ExpectQuery("LOWER\\(c.EXTRA\\) LIKE '%auto_increment%'").
		WithArgs(healthMaxAutoIncTables).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME", "DATA_TYPE", "COLUMN_TYPE", "AUTO_INCREMENT"}))

	// 5. tidb_stale_stats
	mock.ExpectQuery("FROM information_schema.TABLES t\\s+JOIN mysql.stats_meta sm").
		WithArgs(healthMaxTiDBStaleStats).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "count", "modify_count"}).
			AddRow("ledger_demo", "entries", 100000, 45000))

	// 6. tidb_mvcc_or_region_skew -> permission denied cleanly degraded
	mock.ExpectQuery("FROM INFORMATION_SCHEMA.TIKV_REGION_STATUS").
		WithArgs(healthMaxTiDBRegionSkews).
		WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

	// 7. SHOW CREATE TABLE
	mock.ExpectQuery("SHOW CREATE TABLE `ledger_demo`.`entries`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
			AddRow("entries", "CREATE TABLE `entries` (`id` bigint NOT NULL, PRIMARY KEY (`id`))"))

	res, err := CollectTiDBHealthProfileFromDB(context.Background(), db, ServerInfo{Flavor: model.DBDiagFlavorTiDB}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectTiDBHealthProfileFromDB: %v", err)
	}
	if len(res.TableSizes) != 1 || res.TableSizes[0].BloatRatioPct != nil || res.TableSizes[0].FreeOrDeadBytes != nil {
		t.Fatalf("TiDB must not report InnoDB DATA_FREE bloat: %+v", res.TableSizes)
	}
	if len(res.TiDBStaleStats) != 1 || res.TiDBStaleStats[0].StalePct != 45.0 {
		t.Fatalf("expected 45%% stale stats on ledger_demo.entries, got %+v", res.TiDBStaleStats)
	}

	checks := make(map[string]string)
	for _, c := range res.Checks {
		checks[c.CheckKey] = c.Status
	}
	if checks["table_bloat_fragmentation"] != model.DBHealthCheckUnsupported {
		t.Fatalf("table_bloat_fragmentation = %q, want unsupported", checks["table_bloat_fragmentation"])
	}
	if checks["unused_indexes"] != model.DBHealthCheckUnsupported {
		t.Fatalf("unused_indexes = %q, want unsupported", checks["unused_indexes"])
	}
	if checks["tidb_stale_stats"] != model.DBHealthCheckAvailable {
		t.Fatalf("tidb_stale_stats = %q, want available", checks["tidb_stale_stats"])
	}
	if checks["tidb_mvcc_or_region_skew"] != model.DBHealthCheckPermissionDenied {
		t.Fatalf("tidb_mvcc_or_region_skew = %q, want permission_denied", checks["tidb_mvcc_or_region_skew"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}
