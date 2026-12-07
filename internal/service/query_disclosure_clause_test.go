package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestPreflight_ClauseDisclosureAndSubqueryHardening(t *testing.T) {
	t.Parallel()

	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Name: "customers",
			Columns: []ColumnSummary{
				{Name: "id"},
				{Name: "status"},
				{Name: "email"},
				{Name: "ssn"},
			},
		},
	}
	reader := &fakeDisclosureReader{
		policies: map[disclosureScopeKeyT]model.ResultDisclosurePolicy{
			disclosureScopeKey("testdb", "", "customers", "id"): {
				Mode: model.ResultDisclosureRawCopyAllowed,
			},
			disclosureScopeKey("testdb", "", "customers", "status"): {
				Mode: model.ResultDisclosureRawCopyAllowed,
			},
			disclosureScopeKey("testdb", "", "customers", "email"): {
				Mode: model.ResultDisclosureMaskedNoCopy,
			},
			// ssn intentionally has no policy (unapproved).
		},
	}
	targets := &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 1}}}
	svc := newTestDisclosureService(reader, inspector, targets)

	allowed := []string{
		"SELECT id, email FROM customers WHERE id = 42 ORDER BY status DESC",
		"SELECT id AS cid, status FROM customers WHERE id IN (1, 2) GROUP BY cid HAVING cid > 0 ORDER BY cid",
		"SELECT id, email FROM customers ORDER BY 1",
		"SELECT id FROM customers WHERE status = ?",
	}
	for _, stmt := range allowed {
		t.Run("allow/"+stmt, func(t *testing.T) {
			if _, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{OriginalStatement: stmt}); err != nil {
				t.Fatalf("Preflight(%q) unexpected error: %v", stmt, err)
			}
		})
	}

	blocked := []string{
		"SELECT id FROM customers WHERE email = 'alice@example.com'",
		"SELECT id FROM customers WHERE ssn LIKE '123%'",
		"SELECT id FROM customers ORDER BY email",
		"SELECT id, email FROM customers ORDER BY 2",
		"SELECT id, email AS e FROM customers ORDER BY e",
		"SELECT email AS id FROM customers ORDER BY id",
		"SELECT id FROM customers GROUP BY email",
		"SELECT id, email AS e FROM customers GROUP BY id HAVING e > 'a'",
		"SELECT id FROM customers WHERE EXISTS (SELECT 1 FROM other_table)",
		"SELECT id FROM customers WHERE id IN (SELECT id FROM other_table)",
	}
	for _, stmt := range blocked {
		t.Run("block/"+stmt, func(t *testing.T) {
			_, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{OriginalStatement: stmt})
			if !errors.Is(err, ErrQueryDisclosureBlocked) {
				t.Fatalf("Preflight(%q) error = %v, want ErrQueryDisclosureBlocked", stmt, err)
			}
		})
	}
}

func TestQueryGuard_RejectsNestedLocksIntoAndWaitFunctions(t *testing.T) {
	t.Parallel()

	guard := NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500})
	cases := []string{
		"SELECT id FROM customers WHERE id IN (SELECT id FROM customers FOR UPDATE)",
		"SELECT id FROM customers WHERE id IN (SELECT id FROM customers LOCK IN SHARE MODE)",
		"SELECT id FROM (SELECT id FROM customers FOR SHARE) sub",
		"SELECT id FROM (SELECT id FROM customers UNION SELECT id FROM customers FOR UPDATE) sub",
		"SELECT WAIT_FOR_EXECUTED_GTID_SET('aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1', 5)",
		"SELECT WAIT_UNTIL_SQL_THREAD_AFTER_GTIDS('aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1', 5)",
		"SELECT SOURCE_POS_WAIT('binlog.000001', 100, 5)",
		"SELECT MASTER_POS_WAIT('binlog.000001', 100, 5)",
	}
	for _, stmt := range cases {
		t.Run(stmt, func(t *testing.T) {
			if _, err := guard.Guard(stmt, 0); !errors.Is(err, ErrQueryStatementNotAllowed) {
				t.Fatalf("Guard(%q) error = %v, want ErrQueryStatementNotAllowed", stmt, err)
			}
		})
	}
}
