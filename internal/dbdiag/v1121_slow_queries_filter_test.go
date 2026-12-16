package dbdiag

import (
	"slices"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestIsSystemOrNoiseSlowDigest(t *testing.T) {
	t.Parallel()

	strPtr := func(s string) *string { return &s }

	noiseCases := []struct {
		name   string
		schema string
		text   *string
	}{
		{"performance_schema", "performance_schema", strPtr("SELECT * FROM events_statements_summary_by_digest")},
		{"information_schema", "INFORMATION_SCHEMA", strPtr("SELECT * FROM tables")},
		{"mysql schema", "mysql", strPtr("SELECT * FROM user")},
		{"sys schema", "sys", strPtr("SELECT * FROM version")},
		{"SHOW statement", "appdb", strPtr("SHOW TABLES")},
		{"SET statement", "appdb", strPtr("SET SESSION sql_mode = ?")},
		{"USE statement", "appdb", strPtr("USE appdb")},
		{"BEGIN statement", "appdb", strPtr("BEGIN")},
		{"COMMIT statement", "appdb", strPtr("COMMIT")},
		{"ROLLBACK statement", "appdb", strPtr("ROLLBACK")},
		{"START TRANSACTION", "appdb", strPtr("START TRANSACTION READ ONLY")},
		{"CREATE DDL", "appdb", strPtr("CREATE TABLE foo (id BIGINT PRIMARY KEY)")},
		{"DROP DDL", "appdb", strPtr("DROP TABLE foo")},
		{"ALTER DDL", "appdb", strPtr("ALTER TABLE orders ADD INDEX idx_a (a)")},
		{"TRUNCATE DDL", "appdb", strPtr("TRUNCATE TABLE scratch")},
		{"GRANT DCL", "appdb", strPtr("GRANT SELECT ON appdb.* TO ?")},
		{"REVOKE DCL", "appdb", strPtr("REVOKE SELECT ON appdb.* FROM ?")},
		{"FLUSH admin", "appdb", strPtr("FLUSH PRIVILEGES")},
		{"SELECT @@var", "appdb", strPtr("SELECT @@version")},
		{"references performance_schema", "appdb", strPtr("SELECT DIGEST FROM performance_schema.events_statements_summary_by_digest")},
		{"references backtick performance_schema spaced dot", "appdb", strPtr("SELECT * FROM `performance_schema` . `events_waits_current`")},
		{"references information_schema", "appdb", strPtr("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?")},
		{"references backtick information_schema", "appdb", strPtr("SELECT * FROM `information_schema`.`tables`")},
		{"references mysql.user", "appdb", strPtr("SELECT user, host FROM mysql.user")},
		{"references backtick mysql.user spaced dot", "appdb", strPtr("SELECT * FROM `mysql` . `user`")},
		{"references sys.version", "appdb", strPtr("SELECT * FROM sys.version")},
		{"references backtick sys schema", "appdb", strPtr("SELECT * FROM `sys`.`schema_table_statistics`")},
	}
	for _, tc := range noiseCases {
		t.Run("noise/"+tc.name, func(t *testing.T) {
			if !IsSystemOrNoiseSlowDigest(tc.schema, tc.text) {
				t.Fatalf("IsSystemOrNoiseSlowDigest(%q, %q) = false, want true", tc.schema, *tc.text)
			}
		})
	}

	businessCases := []struct {
		name   string
		schema string
		text   *string
	}{
		{"business SELECT", "appdb", strPtr("SELECT id, status FROM orders WHERE customer_id = ?")},
		{"business UPDATE", "appdb", strPtr("UPDATE orders SET status = ? WHERE id = ?")},
		{"business INSERT", "appdb", strPtr("INSERT INTO orders (customer_id) VALUES (?)")},
		{"business DELETE", "appdb", strPtr("DELETE FROM orders WHERE id = ?")},
		{"business UPDATE with information_schema_version column", "appdb", strPtr("UPDATE orders SET information_schema_version = ? WHERE id = ?")},
		{"business DELETE from performance_schema_history table", "appdb", strPtr("DELETE FROM performance_schema_history WHERE id = ?")},
		{"business SELECT from my_mysql schema", "appdb", strPtr("SELECT * FROM my_mysql.orders WHERE id = ?")},
		{"business SELECT from app_sys schema", "appdb", strPtr("SELECT * FROM app_sys.events WHERE id = ?")},
		{"business SELECT using sys table alias", "appdb", strPtr("SELECT sys.id FROM systems AS sys")},
		{"business SELECT using backtick sys table alias", "appdb", strPtr("SELECT `sys` . `id` FROM `systems` AS `sys`")},
		{"business UPDATE using sys table alias", "appdb", strPtr("UPDATE systems AS sys SET enabled = ? WHERE sys.id = ?")},
		{"nil digest text in business schema", "appdb", nil},
	}
	for _, tc := range businessCases {
		t.Run("business/"+tc.name, func(t *testing.T) {
			if IsSystemOrNoiseSlowDigest(tc.schema, tc.text) {
				t.Fatalf("IsSystemOrNoiseSlowDigest(%q, %v) = true, want false", tc.schema, tc.text)
			}
		})
	}
}

func TestEvaluateSlowDigestRiskTags_SuppressesFalseFullTableScan(t *testing.T) {
	t.Parallel()

	strPtr := func(s string) *string { return &s }

	suppressed := []struct {
		name string
		item model.DBDiagSlowDigestItem
	}{
		{"zero rows examined", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 0, DigestText: strPtr("SELECT * FROM orders")}},
		{"SHOW command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SHOW TABLE STATUS")}},
		{"SET command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SET NAMES utf8mb4")}},
		{"CREATE command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("CREATE TABLE t (id INT)")}},
		{"ALTER command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("ALTER TABLE t ADD COLUMN c INT")}},
		{"DROP command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("DROP TABLE t")}},
		{"USE command", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("USE appdb")}},
		{"performance_schema probe", model.DBDiagSlowDigestItem{SchemaName: "appdb", FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM performance_schema.threads")}},
		{"information_schema probe", model.DBDiagSlowDigestItem{SchemaName: "appdb", FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM information_schema.tables")}},
		{"mysql.user qualified probe", model.DBDiagSlowDigestItem{SchemaName: "appdb", FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM mysql.user")}},
		{"sys.version qualified probe", model.DBDiagSlowDigestItem{SchemaName: "appdb", FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM `sys` . `version`")}},
		{"mysql system schema with text", model.DBDiagSlowDigestItem{SchemaName: "mysql", FullScanCount: 1, RowsExamined: 100, DigestText: strPtr("SELECT * FROM user")}},
		{"mysql system schema with nil text", model.DBDiagSlowDigestItem{SchemaName: "mysql", FullScanCount: 1, RowsExamined: 100, DigestText: nil}},
		{"sys system schema with nil text", model.DBDiagSlowDigestItem{SchemaName: "sys", FullScanCount: 2, RowsExamined: 500, DigestText: nil}},
		{"performance_schema with nil text", model.DBDiagSlowDigestItem{SchemaName: "performance_schema", FullScanCount: 2, RowsExamined: 500, DigestText: nil}},
		{"information_schema with nil text", model.DBDiagSlowDigestItem{SchemaName: "INFORMATION_SCHEMA", FullScanCount: 2, RowsExamined: 500, DigestText: nil}},
	}
	for _, tc := range suppressed {
		t.Run("suppressed/"+tc.name, func(t *testing.T) {
			tags := model.EvaluateSlowDigestRiskTags(tc.item)
			if slices.Contains(tags, model.DBSlowQueryRiskFullTableScan) {
				t.Fatalf("item %+v unexpectedly tagged full_table_scan: %v", tc.item, tags)
			}
		})
	}

	for _, realScan := range []model.DBDiagSlowDigestItem{
		{SchemaName: "appdb", FullScanCount: 3, RowsExamined: 4200, DigestText: strPtr("SELECT * FROM orders WHERE note = ?")},
		{SchemaName: "appdb", FullScanCount: 2, RowsExamined: 1200, DigestText: strPtr("UPDATE orders SET information_schema_version = ? WHERE id = ?")},
		{SchemaName: "appdb", FullScanCount: 1, RowsExamined: 800, DigestText: strPtr("DELETE FROM performance_schema_history WHERE id = ?")},
	} {
		if tags := model.EvaluateSlowDigestRiskTags(realScan); !slices.Contains(tags, model.DBSlowQueryRiskFullTableScan) {
			t.Fatalf("genuine full table scan %+v missing full_table_scan tag: %v", realScan, tags)
		}
	}
}
