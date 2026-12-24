package dbdiag

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestComputeMySQLBloatRatioPct(t *testing.T) {
	if got := ComputeMySQLBloatRatioPct(0, 0, 100); got != nil {
		t.Fatalf("expected nil bloat when data+index=0, got %v", *got)
	}
	got := ComputeMySQLBloatRatioPct(800, 200, 250)
	if got == nil || *got != 25.0 {
		t.Fatalf("expected 25.0%%, got %v", got)
	}
	capped := ComputeMySQLBloatRatioPct(100, 0, 500)
	if capped == nil || *capped != 100.0 {
		t.Fatalf("expected clamped 100.0%%, got %v", capped)
	}
}

func TestComputeAutoIncSaturation(t *testing.T) {
	cases := []struct {
		dataType string
		colType  string
		current  uint64
		wantMax  uint64
		wantPct  float64
		wantOK   bool
	}{
		{"tinyint", "tinyint", 64, math.MaxInt8, 50.39, true},
		{"tinyint", "tinyint unsigned", 255, math.MaxUint8, 100.0, true},
		{"smallint", "smallint", 16384, math.MaxInt16, 50.0, true},
		{"mediumint", "mediumint unsigned", 8388608, 16777215, 50.0, true},
		{"int", "int", 1825361100, math.MaxInt32, 85.0, true},
		{"int", "int unsigned", 2147483648, math.MaxUint32, 50.0, true},
		{"bigint", "bigint", math.MaxInt64 / 2, math.MaxInt64, 50.0, true},
		{"bigint", "bigint unsigned", math.MaxUint64 / 4, math.MaxUint64, 25.0, true},
		{"varchar", "varchar(64)", 10, 0, 0, false},
	}
	for _, tc := range cases {
		maxV, pct, ok := ComputeAutoIncSaturation(tc.dataType, tc.colType, tc.current)
		if ok != tc.wantOK || maxV != tc.wantMax || pct != tc.wantPct {
			t.Fatalf("ComputeAutoIncSaturation(%s,%s,%d) = (%d, %.2f, %v), want (%d, %.2f, %v)",
				tc.dataType, tc.colType, tc.current, maxV, pct, ok, tc.wantMax, tc.wantPct, tc.wantOK)
		}
	}
}

func TestFindRedundantIndexes_ProtectsPrimaryAndUniqueConstraints(t *testing.T) {
	p10 := 10
	p20 := 20
	rows := []RawIndexColumn{
		// PRIMARY (id)
		{DatabaseName: "shop", TableName: "orders", IndexName: "PRIMARY", NonUnique: false, SeqInIndex: 1, ColumnName: "id", IndexType: "BTREE"},
		// Non-unique idx_customer (customer_id) -> covered by idx_customer_created (customer_id, created_at)
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_customer", NonUnique: true, SeqInIndex: 1, ColumnName: "customer_id", IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_customer_created", NonUnique: true, SeqInIndex: 1, ColumnName: "customer_id", IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_customer_created", NonUnique: true, SeqInIndex: 2, ColumnName: "created_at", IndexType: "BTREE"},
		// UNIQUE uq_order_no (order_no) MUST NOT be flagged as covered by non-unique idx_order_no_status (order_no, status)!
		{DatabaseName: "shop", TableName: "orders", IndexName: "uq_order_no", NonUnique: false, SeqInIndex: 1, ColumnName: "order_no", IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_order_no_status", NonUnique: true, SeqInIndex: 1, ColumnName: "order_no", IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_order_no_status", NonUnique: true, SeqInIndex: 2, ColumnName: "status", IndexType: "BTREE"},
		// UNIQUE uq_code_a (code) and UNIQUE uq_code_b (code) -> exact duplicate UNIQUE, only uq_code_b flagged!
		{DatabaseName: "shop", TableName: "orders", IndexName: "uq_code_a", NonUnique: false, SeqInIndex: 1, ColumnName: "code", IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "uq_code_b", NonUnique: false, SeqInIndex: 1, ColumnName: "code", IndexType: "BTREE"},
		// Prefix SubPart: idx_note_10 (note(10)) IS covered by idx_note_20 (note(20)), NOT vice versa!
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_note_10", NonUnique: true, SeqInIndex: 1, ColumnName: "note", SubPart: &p10, IndexType: "BTREE"},
		{DatabaseName: "shop", TableName: "orders", IndexName: "idx_note_20", NonUnique: true, SeqInIndex: 1, ColumnName: "note", SubPart: &p20, IndexType: "BTREE"},
	}

	got := FindRedundantIndexes(rows)
	if len(got) != 3 {
		t.Fatalf("expected 3 redundant indexes (idx_customer, idx_note_10, uq_code_b), got %d: %+v", len(got), got)
	}
	wantByIdx := map[string]string{
		"idx_customer": "idx_customer_created",
		"idx_note_10":  "idx_note_20",
		"uq_code_b":    "uq_code_a",
	}
	for _, r := range got {
		if r.IndexName == "PRIMARY" || r.IndexName == "uq_order_no" {
			t.Fatalf("protected key %s must NEVER be flagged as redundant", r.IndexName)
		}
		if wantByIdx[r.IndexName] != r.CoveredByIndex {
			t.Fatalf("index %s covered by %s, want %s", r.IndexName, r.CoveredByIndex, wantByIdx[r.IndexName])
		}
	}
}

func TestCollectMySQLHealthProfileFromDB_DegradesUnusedIndexWhenPSDenied(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// 1. missing_primary_key
	mock.ExpectQuery("FROM information_schema.TABLES t").
		WithArgs(healthMaxMissingPKTables).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "TABLE_ROWS", "TOTAL_BYTES"}).
			AddRow("shop_demo", "audit_scratch", 420000, 134217728))

	// 2. table_sizes_and_bloat + full-target total storage
	mock.ExpectQuery("SELECT TABLE_SCHEMA").
		WithArgs(healthMaxTableSizes).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "DATA_LENGTH", "INDEX_LENGTH", "DATA_FREE", "TABLE_ROWS"}).
			AddRow("shop_demo", "orders", 800000, 200000, 300000, 50000))
	mock.ExpectQuery("SUM\\(COALESCE\\(DATA_LENGTH, 0\\)\\)").
		WillReturnRows(sqlmock.NewRows([]string{"DATA_TOTAL", "INDEX_TOTAL"}).
			AddRow(uint64(800000), uint64(200000)))

	// 3. unused_indexes: performance_schema ON, query returns 1142 access denied
	mock.ExpectQuery("SELECT @@performance_schema").
		WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow(1))
	mock.ExpectQuery("FROM performance_schema.table_io_waits_summary_by_index_usage").
		WithArgs(healthMaxUnusedIndexes).
		WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

	// 4. redundant_indexes (fetches max+1 to detect truncation)
	mock.ExpectQuery("FROM information_schema.STATISTICS").
		WithArgs(healthMaxStatisticsRows + 1).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "INDEX_NAME", "NON_UNIQUE", "SEQ_IN_INDEX", "COLUMN_NAME", "SUB_PART", "INDEX_TYPE"}))

	// 5. auto_increment_saturation (ordered by saturation ratio in SQL before LIMIT)
	mock.ExpectQuery("LOWER\\(c.EXTRA\\) LIKE '%auto_increment%'").
		WithArgs(healthMaxAutoIncTables).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME", "DATA_TYPE", "COLUMN_TYPE", "AUTO_INCREMENT"}).
			AddRow("shop_demo", "orders", "id", "int", "int", uint64(1850000000)))

	// 6. SHOW CREATE TABLE for top table
	mock.ExpectQuery("SHOW CREATE TABLE `shop_demo`.`orders`").
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
			AddRow("orders", "CREATE TABLE `orders` (`id` int NOT NULL AUTO_INCREMENT, PRIMARY KEY (`id`)) ENGINE=InnoDB AUTO_INCREMENT=1850000000"))

	res, err := CollectMySQLHealthProfileFromDB(context.Background(), db, ServerInfo{Flavor: model.DBDiagFlavorMySQL80}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectMySQLHealthProfileFromDB: %v", err)
	}
	if len(res.MissingPrimaryKeyTables) != 1 || res.MissingPrimaryKeyTables[0].TableName != "audit_scratch" {
		t.Fatalf("unexpected missing PK tables: %+v", res.MissingPrimaryKeyTables)
	}
	if len(res.TableSizes) != 1 || res.TableSizes[0].BloatRatioPct == nil || *res.TableSizes[0].BloatRatioPct != 30.0 {
		t.Fatalf("unexpected table sizes/bloat: %+v", res.TableSizes)
	}
	if res.TotalUserStorage == nil || res.TotalUserStorage.TotalBytes != 1000000 {
		t.Fatalf("unexpected total user storage: %+v", res.TotalUserStorage)
	}
	if len(res.AutoIncRisks) != 1 || res.AutoIncRisks[0].SaturationPct < 85.0 {
		t.Fatalf("unexpected autoInc risks: %+v", res.AutoIncRisks)
	}
	if len(res.SchemaCaptures) != 1 {
		t.Fatalf("expected 1 schema capture, got %d", len(res.SchemaCaptures))
	}
	foundDenied := false
	for _, ch := range res.Checks {
		if ch.CheckKey == "unused_indexes" && ch.Status == model.DBHealthCheckPermissionDenied {
			foundDenied = true
		}
	}
	if !foundDenied {
		t.Fatalf("expected unused_indexes check to be permission_denied: %+v", res.Checks)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestFindRedundantIndexesForEngine_PGCaseSensitiveUniqueAndTruncationGuard(t *testing.T) {
	// P1 #01a: PG distinct quoted columns "code" vs "Code" MUST NEVER collide as redundant unique indexes.
	pgRows := []RawIndexColumn{
		{DatabaseName: "public", TableName: "items", IndexName: "a_lower", NonUnique: false, SeqInIndex: 1, ColumnName: "code", IndexType: "BTREE"},
		{DatabaseName: "public", TableName: "items", IndexName: "z_upper", NonUnique: false, SeqInIndex: 1, ColumnName: "Code", IndexType: "BTREE"},
	}
	if gotPG := FindRedundantIndexesForEngine(model.DBDiagEnginePostgreSQL, pgRows); len(gotPG) != 0 {
		t.Fatalf("PostgreSQL distinct-case unique indexes must NOT be redundant, got %+v", gotPG)
	}
	// Exact same case on PG IS detected as duplicate unique index.
	pgDup := []RawIndexColumn{
		{DatabaseName: "public", TableName: "items", IndexName: "a_lower", NonUnique: false, SeqInIndex: 1, ColumnName: "code", IndexType: "BTREE"},
		{DatabaseName: "public", TableName: "items", IndexName: "z_dup", NonUnique: false, SeqInIndex: 1, ColumnName: "code", IndexType: "BTREE"},
	}
	if gotPGDup := FindRedundantIndexesForEngine(model.DBDiagEnginePostgreSQL, pgDup); len(gotPGDup) != 1 || gotPGDup[0].IndexName != "z_dup" {
		t.Fatalf("PostgreSQL exact duplicate unique index should flag z_dup, got %+v", gotPGDup)
	}
	// MySQL case-insensitive column comparison still treats code / Code as the same column.
	if gotMySQL := FindRedundantIndexesForEngine(model.DBDiagEngineMySQL, pgRows); len(gotMySQL) != 1 || gotMySQL[0].IndexName != "z_upper" {
		t.Fatalf("MySQL case-insensitive comparison should flag z_upper, got %+v", gotMySQL)
	}

	// P1 #01b: 3,000-row truncation guard drops potentially incomplete trailing (schema,table,index) group.
	// Suppose a_ab(a,b) precedes z_ac(a,c), and maxRows=3 cuts z_ac right after (a) while row 4 (sentinel) has (c).
	truncatedInput := []RawIndexColumn{
		{DatabaseName: "public", TableName: "orders", IndexName: "a_ab", NonUnique: true, SeqInIndex: 1, ColumnName: "a", IndexType: "BTREE"},
		{DatabaseName: "public", TableName: "orders", IndexName: "a_ab", NonUnique: true, SeqInIndex: 2, ColumnName: "b", IndexType: "BTREE"},
		{DatabaseName: "public", TableName: "orders", IndexName: "z_ac", NonUnique: true, SeqInIndex: 1, ColumnName: "a", IndexType: "BTREE"},
		{DatabaseName: "public", TableName: "orders", IndexName: "z_ac", NonUnique: true, SeqInIndex: 2, ColumnName: "c", IndexType: "BTREE"},
	}
	trimmed, wasTruncated := trimTruncatedTrailingIndexGroup(truncatedInput, 3)
	if !wasTruncated {
		t.Fatal("expected truncation to be detected when len(rows) > maxRows")
	}
	if len(trimmed) != 2 {
		t.Fatalf("expected incomplete trailing z_ac group dropped leaving 2 rows for a_ab, got %d: %+v", len(trimmed), trimmed)
	}
	if got := FindRedundantIndexesForEngine(model.DBDiagEnginePostgreSQL, trimmed); len(got) != 0 {
		t.Fatalf("truncated composite index z_ac(a,c) must NEVER be flagged redundant by a_ab(a,b): %+v", got)
	}
}

func TestCollectMySQLHealthProfileFromDB_AllPermissionDeniedSkipsSchemaSnapshot(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	denied := &mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"}
	mock.ExpectQuery("FROM information_schema.TABLES t").WithArgs(healthMaxMissingPKTables).WillReturnError(denied)
	mock.ExpectQuery("SELECT TABLE_SCHEMA").WithArgs(healthMaxTableSizes).WillReturnError(denied)
	mock.ExpectQuery("SELECT @@performance_schema").WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow(1))
	mock.ExpectQuery("FROM performance_schema.table_io_waits_summary_by_index_usage").WithArgs(healthMaxUnusedIndexes).WillReturnError(denied)
	mock.ExpectQuery("FROM information_schema.STATISTICS").WithArgs(healthMaxStatisticsRows + 1).WillReturnError(denied)
	mock.ExpectQuery("LOWER\\(c.EXTRA\\) LIKE '%auto_increment%'").WithArgs(healthMaxAutoIncTables).WillReturnError(denied)

	res, err := CollectMySQLHealthProfileFromDB(context.Background(), db, ServerInfo{Flavor: model.DBDiagFlavorMySQL80}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectMySQLHealthProfileFromDB: %v", err)
	}
	if res.TotalUserStorage != nil {
		t.Fatalf("expected nil TotalUserStorage when table_sizes denied, got %+v", res.TotalUserStorage)
	}
	for _, ch := range res.Checks {
		if ch.Status != model.DBHealthCheckPermissionDenied {
			t.Fatalf("check %s = %s, want permission_denied (schema_snapshot must NOT fake available)", ch.CheckKey, ch.Status)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations: %v", err)
	}
}

func TestQueryMySQLUnusedIndexes_EnrichesSizeAndHandlesDeniedIndexStats(t *testing.T) {
	t.Run("populates real bytes from mysql.innodb_index_stats", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery("SELECT @@performance_schema").
			WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow(1))
		mock.ExpectQuery("FROM performance_schema.table_io_waits_summary_by_index_usage").
			WithArgs(healthMaxUnusedIndexes).
			WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME", "INDEX_NAME"}).
				AddRow("shop", "orders", "idx_small").
				AddRow("shop", "orders", "idx_large"))
		mock.ExpectQuery("FROM mysql.innodb_index_stats").
			WithArgs("shop", "orders", "idx_small", "shop", "orders", "idx_large").
			WillReturnRows(sqlmock.NewRows([]string{"database_name", "table_name", "index_name", "size_bytes"}).
				AddRow("shop", "orders", "idx_small", uint64(2<<20)).
				AddRow("shop", "orders", "idx_large", uint64(64<<20)))

		items, chk, err := queryMySQLUnusedIndexes(context.Background(), db)
		if err != nil {
			t.Fatalf("queryMySQLUnusedIndexes: %v", err)
		}
		if chk.Status != model.DBHealthCheckAvailable {
			t.Fatalf("check status = %s, want available", chk.Status)
		}
		if len(items) != 2 || items[0].IndexSizeBytes == nil || *items[0].IndexSizeBytes != 2<<20 || items[1].IndexSizeBytes == nil || *items[1].IndexSizeBytes != 64<<20 {
			t.Fatalf("unexpected enriched unused indexes: %+v", items)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("marks partial when mysql.innodb_index_stats is denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery("SELECT @@performance_schema").
			WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow(1))
		mock.ExpectQuery("FROM performance_schema.table_io_waits_summary_by_index_usage").
			WithArgs(healthMaxUnusedIndexes).
			WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME", "INDEX_NAME"}).
				AddRow("shop", "orders", "idx_unknown"))
		mock.ExpectQuery("FROM mysql.innodb_index_stats").
			WithArgs("shop", "orders", "idx_unknown").
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

		items, chk, err := queryMySQLUnusedIndexes(context.Background(), db)
		if err != nil {
			t.Fatalf("queryMySQLUnusedIndexes: %v", err)
		}
		if chk.Status != model.DBHealthCheckPartial || chk.Reason == nil || !strings.Contains(*chk.Reason, "unusedIndexMinMib") {
			t.Fatalf("expected partial check mentioning unusedIndexMinMib, got %+v", chk)
		}
		if len(items) != 1 || items[0].IndexSizeBytes != nil {
			t.Fatalf("expected nil IndexSizeBytes when stats denied: %+v", items)
		}
	})
}

func TestCollectMySQLSingleTable_AmbiguityAndDeniedDDLAndUnicodeIdent(t *testing.T) {
	t.Run("empty database matching two schemas returns ErrAmbiguousTableDatabase", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery("FROM information_schema.TABLES").
			WithArgs("orders", 2).
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "DATA_LENGTH", "INDEX_LENGTH", "DATA_FREE", "TABLE_ROWS"}).
				AddRow("archive", 1000, 100, 0, 10).
				AddRow("sales", 2000, 200, 0, 20))

		_, err = collectMySQLOrTiDBSingleTable(context.Background(), db, time.Now().UTC(), "", "orders", true)
		if !errors.Is(err, ErrAmbiguousTableDatabase) {
			t.Fatalf("expected ErrAmbiguousTableDatabase, got %v", err)
		}
	})

	t.Run("denied SHOW CREATE TABLE surfaces DDLUnavailableReason instead of silently succeeding", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery("FROM information_schema.TABLES").
			WithArgs("orders", "sales", 1).
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "DATA_LENGTH", "INDEX_LENGTH", "DATA_FREE", "TABLE_ROWS"}).
				AddRow("sales", 2000, 200, 50, 20))
		mock.ExpectQuery("SHOW CREATE TABLE `sales`.`orders`").
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SHOW VIEW command denied"})

		res, err := collectMySQLOrTiDBSingleTable(context.Background(), db, time.Now().UTC(), "sales", "orders", true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.DDLUnavailableReason == "" || !strings.Contains(res.DDLUnavailableReason, "Permission denied") {
			t.Fatalf("expected explicit DDLUnavailableReason, got %+v", res)
		}
	})

	t.Run("clampIdent preserves 43-char CJK table name and truncates on rune boundary", func(t *testing.T) {
		cjk43 := strings.Repeat("表", 43) // 129 UTF-8 bytes, 43 runes
		if got := clampIdent(cjk43); got != cjk43 {
			t.Fatalf("43-char CJK identifier was truncated or corrupted: got %q (%d runes)", got, utf8.RuneCountInString(got))
		}
		if got := clampPGIdentLen(cjk43); got != cjk43 {
			t.Fatalf("clampPGIdentLen corrupted 43-char CJK identifier: got %q", got)
		}
		cjk140 := strings.Repeat("表", 140)
		clamped := clampIdent(cjk140)
		if !utf8.ValidString(clamped) || utf8.RuneCountInString(clamped) != model.MaxLifecycleIdentLen {
			t.Fatalf("clampIdent must cut cleanly at %d valid UTF-8 runes, got valid=%v runes=%d",
				model.MaxLifecycleIdentLen, utf8.ValidString(clamped), utf8.RuneCountInString(clamped))
		}
	})
}
