//go:build integration

package integration

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"
)

// TestPersonalBudgetExecutionLinkMigration proves the additive link upgrades a
// pre-35 accounting row untouched, and that rollback removes only the link: the
// charge keeps its pre-35 meaning, so a downgrade never releases budget.
func TestPersonalBudgetExecutionLinkMigration(t *testing.T) {
	db := freshClaimMigrationDB(t, "controlhub_budget_link", 34)
	mustExec(t, db, `INSERT INTO personal_query_reservations
		(owner_user_id, admitted_window, charged_window, charged_rows, settled)
		VALUES (41, 1800000010, 1800000010, 2, TRUE)`)
	if columnExists(t, db, "personal_query_reservations", "execution_id") {
		t.Fatal("link column present before 00035")
	}
	if err := goose.UpTo(db, resolveMigrationsDir(), 35); err != nil {
		t.Fatalf("migration 00035 up: %v", err)
	}
	if !columnExists(t, db, "personal_query_reservations", "execution_id") ||
		!indexExists(t, db, "personal_query_reservations", "idx_personal_budget_execution") {
		t.Fatal("link column or index missing after 00035")
	}
	var charged int
	var link sql.Null[uint64]
	if err := db.QueryRow(`SELECT charged_rows, execution_id FROM personal_query_reservations WHERE owner_user_id=41`).Scan(&charged, &link); err != nil {
		t.Fatalf("existing accounting row lost on upgrade: %v", err)
	}
	if charged != 2 || link.Valid {
		t.Fatalf("upgrade invented data: rows=%d linkValid=%v", charged, link.Valid)
	}
	mustExec(t, db, `UPDATE personal_query_reservations SET execution_id=7 WHERE owner_user_id=41`)

	if err := goose.DownTo(db, resolveMigrationsDir(), 34); err != nil {
		t.Fatalf("migration 00035 down: %v", err)
	}
	if columnExists(t, db, "personal_query_reservations", "execution_id") ||
		indexExists(t, db, "personal_query_reservations", "idx_personal_budget_execution") {
		t.Fatal("link survived rollback")
	}
	if err := db.QueryRow(`SELECT charged_rows FROM personal_query_reservations WHERE owner_user_id=41`).Scan(&charged); err != nil || charged != 2 {
		t.Fatalf("rollback changed accounting: rows=%d err=%v", charged, err)
	}

	if err := goose.UpTo(db, resolveMigrationsDir(), 35); err != nil {
		t.Fatalf("migration 00035 re-up: %v", err)
	}
	if !columnExists(t, db, "personal_query_reservations", "execution_id") {
		t.Fatal("link column missing after re-upgrade")
	}
}
