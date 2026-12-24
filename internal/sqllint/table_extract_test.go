package sqllint

import (
	"testing"
)

func TestExtractTableRefs_MySQLAndPostgreSQLPositiveAndNegative(t *testing.T) {
	hasRef := func(refs []TableRef, schema, table string) bool {
		for _, r := range refs {
			if r.Schema == schema && r.Table == table {
				return true
			}
		}
		return false
	}

	// MySQL positive cases
	mysqlPos := []struct {
		sql    string
		schema string
		table  string
	}{
		{"ALTER TABLE shop_demo.orders ADD COLUMN discount_cents BIGINT NOT NULL DEFAULT 0", "shop_demo", "orders"},
		{"UPDATE `shop_demo`.`orders` SET status = 'paid' WHERE id = 1", "shop_demo", "orders"},
		{"DELETE FROM orders WHERE id = 5", "", "orders"},
		{"CREATE INDEX idx_ord_status ON shop_demo.orders (status)", "shop_demo", "orders"},
		{"DROP INDEX idx_ord_status ON shop_demo.orders", "shop_demo", "orders"},
		{"OPTIMIZE TABLE shop_demo.orders", "shop_demo", "orders"},
		{"ANALYZE TABLE shop_demo.orders", "shop_demo", "orders"},
	}
	for _, tc := range mysqlPos {
		refs := ExtractTableRefs(EngineMySQL, tc.sql)
		if !hasRef(refs, tc.schema, tc.table) {
			t.Fatalf("MySQL ExtractTableRefs(%q) = %+v, want (%q, %q)", tc.sql, refs, tc.schema, tc.table)
		}
	}

	// MySQL negative cases: string literal, comments, column name, CTE alias, other DB
	mysqlNeg := []string{
		"UPDATE invoices SET note = 'orders' WHERE id = 1",
		"/* orders */ UPDATE invoices SET status = 'ok' WHERE id = 1",
		"-- shop_demo.orders\nUPDATE invoices SET status = 'ok' WHERE id = 1",
		"UPDATE invoices SET orders = 1 WHERE id = 1",
		"WITH orders AS (SELECT id FROM invoices) SELECT * FROM orders",
	}
	for _, q := range mysqlNeg {
		refs := ExtractTableRefs(EngineMySQL, q)
		for _, r := range refs {
			if r.Table == "orders" {
				t.Fatalf("MySQL ExtractTableRefs(%q) falsely matched orders: %+v", q, refs)
			}
		}
	}

	// Qualified different DB must retain its exact qualifier so caller rejects it for shop_demo
	otherRefs := ExtractTableRefs(EngineMySQL, "ALTER TABLE other_db.orders ADD COLUMN x INT")
	if !hasRef(otherRefs, "other_db", "orders") || hasRef(otherRefs, "shop_demo", "orders") {
		t.Fatalf("expected (other_db, orders), got %+v", otherRefs)
	}

	// PostgreSQL positive & negative cases
	pgPos := []struct {
		sql    string
		schema string
		table  string
	}{
		{"ALTER TABLE public.orders ADD COLUMN note TEXT", "public", "orders"},
		{"CREATE INDEX CONCURRENTLY idx_orders_s ON public.orders (status)", "public", "orders"},
		{"VACUUM ANALYZE public.orders", "public", "orders"},
		{"UPDATE orders SET status = 'paid' WHERE id = 1", "", "orders"},
	}
	for _, tc := range pgPos {
		refs := ExtractTableRefs(EnginePostgreSQL, tc.sql)
		if !hasRef(refs, tc.schema, tc.table) {
			t.Fatalf("PG ExtractTableRefs(%q) = %+v, want (%q, %q)", tc.sql, refs, tc.schema, tc.table)
		}
	}

	pgNeg := []string{
		"UPDATE invoices SET note = 'orders' WHERE id = 1",
		"/* public.orders */ UPDATE invoices SET status = 'ok' WHERE id = 1",
		"UPDATE invoices SET orders = 1 WHERE id = 1",
		"WITH orders AS (SELECT 1 FROM invoices) SELECT * FROM orders",
	}
	for _, q := range pgNeg {
		refs := ExtractTableRefs(EnginePostgreSQL, q)
		for _, r := range refs {
			if r.Table == "orders" {
				t.Fatalf("PG ExtractTableRefs(%q) falsely matched orders: %+v", q, refs)
			}
		}
	}
}
