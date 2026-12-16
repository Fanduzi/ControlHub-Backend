package pgsql

import (
	"strings"
	"testing"
)

type exportTestColResolver struct{}

func (exportTestColResolver) Columns(schema, rel string) ([]string, error) {
	if (schema == "" || schema == "app") && rel == "orders" {
		return []string{"id", "email"}, nil
	}
	return nil, ErrRelationNotFound
}

func TestRewriteFromGuardCapped(t *testing.T) {
	resolver := exportTestColResolver{}

	t.Run("unbounded select gets sentinel limit", func(t *testing.T) {
		stmt := "SELECT id, email FROM orders ORDER BY id"
		gr, err := GuardPG(stmt)
		if err != nil {
			t.Fatalf("GuardPG: %v", err)
		}
		rw, win, err := RewriteFromGuardCapped(stmt, "app", gr, resolver, 5000)
		if err != nil {
			t.Fatalf("RewriteFromGuardCapped: %v", err)
		}
		if !win.BudgetLimited || win.RowLimit != 5000 || win.FetchCount != 5001 {
			t.Fatalf("unexpected window: %+v", win)
		}
		if !strings.Contains(rw.SQL, "LIMIT 5001") {
			t.Fatalf("expected LIMIT 5001 in rewritten SQL, got: %s", rw.SQL)
		}
	})

	t.Run("explicit smaller limit preserved without sentinel", func(t *testing.T) {
		stmt := "SELECT id FROM orders LIMIT 25 OFFSET 10"
		gr, err := GuardPG(stmt)
		if err != nil {
			t.Fatalf("GuardPG: %v", err)
		}
		rw, win, err := RewriteFromGuardCapped(stmt, "app", gr, resolver, 5000)
		if err != nil {
			t.Fatalf("RewriteFromGuardCapped: %v", err)
		}
		if win.BudgetLimited || win.RowLimit != 25 || win.FetchCount != 25 {
			t.Fatalf("unexpected window: %+v", win)
		}
		if !strings.Contains(rw.SQL, "LIMIT 25") || !strings.Contains(rw.SQL, "OFFSET 10") {
			t.Fatalf("expected LIMIT 25 OFFSET 10 in rewritten SQL, got: %s", rw.SQL)
		}
	})

	t.Run("explicit larger limit clamped to maxRows+1", func(t *testing.T) {
		stmt := "SELECT id FROM orders LIMIT 100000"
		gr, err := GuardPG(stmt)
		if err != nil {
			t.Fatalf("GuardPG: %v", err)
		}
		rw, win, err := RewriteFromGuardCapped(stmt, "app", gr, resolver, 10000)
		if err != nil {
			t.Fatalf("RewriteFromGuardCapped: %v", err)
		}
		if !win.BudgetLimited || win.RowLimit != 10000 || win.FetchCount != 10001 {
			t.Fatalf("unexpected window: %+v", win)
		}
		if !strings.Contains(rw.SQL, "LIMIT 10001") {
			t.Fatalf("expected LIMIT 10001 in rewritten SQL, got: %s", rw.SQL)
		}
	})
}
