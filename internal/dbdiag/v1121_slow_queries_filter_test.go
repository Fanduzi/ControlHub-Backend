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
		{"references information_schema", "appdb", strPtr("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?")},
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
		{"performance_schema probe", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM performance_schema.threads")}},
		{"information_schema probe", model.DBDiagSlowDigestItem{FullScanCount: 5, RowsExamined: 100, DigestText: strPtr("SELECT * FROM information_schema.tables")}},
	}
	for _, tc := range suppressed {
		t.Run("suppressed/"+tc.name, func(t *testing.T) {
			tags := model.EvaluateSlowDigestRiskTags(tc.item)
			if slices.Contains(tags, model.DBSlowQueryRiskFullTableScan) {
				t.Fatalf("item %+v unexpectedly tagged full_table_scan: %v", tc.item, tags)
			}
		})
	}

	realScan := model.DBDiagSlowDigestItem{
		FullScanCount: 3,
		RowsExamined:  4200,
		DigestText:    strPtr("SELECT * FROM orders WHERE note = ?"),
	}
	if tags := model.EvaluateSlowDigestRiskTags(realScan); !slices.Contains(tags, model.DBSlowQueryRiskFullTableScan) {
		t.Fatalf("genuine full table scan missing full_table_scan tag: %v", tags)
	}
}
