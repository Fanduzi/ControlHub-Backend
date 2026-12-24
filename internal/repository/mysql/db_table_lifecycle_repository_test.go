package mysql

import (
	"encoding/json"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestSQLReferencesTable_ASTPositiveAndNegativeCases(t *testing.T) {
	cases := []struct {
		name      string
		engine    string
		sql       string
		rowDB     string
		rowSchema string
		filterDB  string
		table     string
		want      bool
	}{
		// Positive MySQL
		{"mysql qualified match", "mysql", "ALTER TABLE shop_demo.orders ADD COLUMN x INT", "", "", "shop_demo", "orders", true},
		{"mysql unqualified with matching context DB", "mysql", "UPDATE orders SET status = 'paid' WHERE id = 1", "shop_demo", "", "shop_demo", "orders", true},
		{"mysql optimize table match", "mysql", "OPTIMIZE TABLE `shop_demo`.`orders`", "", "", "shop_demo", "orders", true},
		// Negative MySQL
		{"mysql literal mention rejected", "mysql", "UPDATE invoices SET note = 'orders' WHERE id = 1", "shop_demo", "", "shop_demo", "orders", false},
		{"mysql comment mention rejected", "mysql", "/* orders */ UPDATE invoices SET status = 'ok' WHERE id = 1", "shop_demo", "", "shop_demo", "orders", false},
		{"mysql column name rejected", "mysql", "UPDATE invoices SET orders = 1 WHERE id = 1", "shop_demo", "", "shop_demo", "orders", false},
		{"mysql other_db qualified rejected even with rowDB match", "mysql", "ALTER TABLE other_db.orders ADD COLUMN x INT", "shop_demo", "", "shop_demo", "orders", false},
		{"mysql unknown empty context DB rejected when filterDB set", "mysql", "ALTER TABLE orders ADD COLUMN x INT", "", "", "shop_demo", "orders", false},
		// Positive PG
		{"pg qualified match", "postgresql", "ALTER TABLE public.orders ADD COLUMN x INT", "", "", "public", "orders", true},
		{"pg unqualified with matching schema context", "postgresql", "VACUUM ANALYZE orders", "healthpg", "public", "public", "orders", true},
		{"pg app.public normalized filter match", "postgresql", "CREATE INDEX idx_o ON public.orders (id)", "", "", "healthpg.public", "orders", true},
		// Negative PG
		{"pg other schema rejected", "postgresql", "ALTER TABLE archive.orders ADD COLUMN x INT", "healthpg", "public", "public", "orders", false},
		{"pg literal rejected", "postgresql", "UPDATE invoices SET note = 'orders' WHERE id = 1", "healthpg", "public", "public", "orders", false},
		{"pg unknown empty context rejected", "postgresql", "ALTER TABLE orders ADD COLUMN x INT", "", "", "public", "orders", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sqlReferencesTable(tc.engine, tc.sql, tc.rowDB, tc.rowSchema, tc.filterDB, tc.table)
			if got != tc.want {
				t.Fatalf("sqlReferencesTable(%q, %q, rowDB=%q, rowSch=%q, filterDB=%q, tbl=%q) = %v, want %v",
					tc.engine, tc.sql, tc.rowDB, tc.rowSchema, tc.filterDB, tc.table, got, tc.want)
			}
		})
	}
}

func TestSanitizeLifecycleActorLabel_RedactsEmailLikePII(t *testing.T) {
	if got := sanitizeLifecycleActorLabel("ops@example.invalid", 7, 0); got == nil || *got != "user#7" {
		t.Fatalf("email display name must fall back to user#7, got %v", got)
	}
	if got := sanitizeLifecycleActorLabel("Alice <alice@example.invalid>", 9, 0); got == nil || *got != "user#9" {
		t.Fatalf("display name containing email must fall back to user#9, got %v", got)
	}
	if got := sanitizeLifecycleActorLabel("Alice Chen", 7, 0); got == nil || *got != "Alice Chen" {
		t.Fatalf("safe display name must be preserved, got %v", got)
	}
	if got := sanitizeLifecycleActorLabel("", 0, 12); got == nil || *got != "machine#12" {
		t.Fatalf("empty display name with machine id must use machine#12, got %v", got)
	}
}

func TestMatchDisclosureAuditChanges_SingleAndBulkObjectNames(t *testing.T) {
	singleRaw, _ := json.Marshal([]model.AuditChange{
		{Field: "databaseName", Operation: model.AuditChangeAdd, After: "shop_demo"},
		{Field: "objectName", Operation: model.AuditChangeAdd, After: "orders"},
		{Field: "columnName", Operation: model.AuditChangeAdd, After: "email"},
		{Field: "mode", Operation: model.AuditChangeAdd, After: "masked_no_copy"},
	})
	ok, col, mode := matchDisclosureAuditChanges(string(singleRaw), "shop_demo", "orders")
	if !ok || col != "email" || mode != "masked_no_copy" {
		t.Fatalf("single disclosure audit match failed: ok=%v col=%q mode=%q", ok, col, mode)
	}
	if okOther, _, _ := matchDisclosureAuditChanges(string(singleRaw), "other_db", "orders"); okOther {
		t.Fatal("mismatched database must not match single disclosure audit")
	}

	bulkRaw, _ := json.Marshal([]model.AuditChange{
		{Field: "databaseName", Operation: model.AuditChangeUpdate, After: "shop_demo"},
		{Field: "objectNames", Operation: model.AuditChangeUpdate, After: []string{"customers", "orders"}},
		{Field: "totalCount", Operation: model.AuditChangeUpdate, After: 3},
	})
	if okBulk, _, _ := matchDisclosureAuditChanges(string(bulkRaw), "shop_demo", "orders"); !okBulk {
		t.Fatal("bulk disclosure audit containing orders in objectNames must match")
	}
	if okMiss, _, _ := matchDisclosureAuditChanges(string(bulkRaw), "shop_demo", "invoices"); okMiss {
		t.Fatal("bulk disclosure audit not containing invoices must not match")
	}
	if okOtherDB, _, _ := matchDisclosureAuditChanges(string(bulkRaw), "other_db", "orders"); okOtherDB {
		t.Fatal("bulk disclosure audit from shop_demo must not match other_db")
	}
}
