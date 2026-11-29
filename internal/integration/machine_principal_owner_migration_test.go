//go:build integration

package integration

import (
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"
)

func machinePrincipalOwnerColumns(t *testing.T, db *sql.DB) (found bool) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'machine_principals'
		AND COLUMN_NAME IN ('owner_user_id', 'owner_authorization_version')`).Scan(&count); err != nil {
		t.Fatalf("owner column probe: %v", err)
	}
	return count == 2
}

// TestMachinePrincipalOwnerMigrationKeepsRollbackFailClosed proves the three
// states the milestone requires: a legacy database upgrades without inventing
// owners, a fresh install at 00033 works, and rolling back revokes personal
// credentials instead of silently re-validating them as service principals.
func TestMachinePrincipalOwnerMigrationKeepsRollbackFailClosed(t *testing.T) {
	db := freshClaimMigrationDB(t, "controlhub_machine_owner", 32)

	mustExec(t, db, `INSERT INTO machine_principals (name, created_by_user_id, created_at)
		VALUES ('legacy-service', 7, UTC_TIMESTAMP(6))`)
	var servicePrincipalID uint64
	if err := db.QueryRow(`SELECT id FROM machine_principals WHERE name = 'legacy-service'`).Scan(&servicePrincipalID); err != nil {
		t.Fatalf("legacy principal id: %v", err)
	}
	mustExec(t, db, `INSERT INTO machine_principal_credentials
		(machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (?, 'legacyservice001', UNHEX(REPEAT('ab', 32)), '["inventory:read"]', DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 30 DAY), 7, UTC_TIMESTAMP(6))`,
		servicePrincipalID)

	if err := goose.UpTo(db, resolveMigrationsDir(), 33); err != nil {
		t.Fatalf("migration 00033 up: %v", err)
	}
	if !machinePrincipalOwnerColumns(t, db) {
		t.Fatal("owner columns missing after 00033 up")
	}
	// Legacy rows keep NULL owner: an upgrade never converts a service
	// principal into somebody's personal token.
	var owner sql.Null[uint64]
	if err := db.QueryRow(`SELECT owner_user_id FROM machine_principals WHERE id = ?`, servicePrincipalID).Scan(&owner); err != nil {
		t.Fatalf("legacy owner read: %v", err)
	}
	if owner.Valid {
		t.Fatalf("legacy service principal gained owner %d", owner.V)
	}

	// A personal principal created at 00033 carries owner + captured version.
	mustExec(t, db, `INSERT INTO machine_principals
		(name, created_by_user_id, owner_user_id, owner_authorization_version, created_at)
		VALUES ('my laptop agent', 41, 41, 3, UTC_TIMESTAMP(6))`)
	var personalPrincipalID uint64
	if err := db.QueryRow(`SELECT id FROM machine_principals WHERE name = 'my laptop agent'`).Scan(&personalPrincipalID); err != nil {
		t.Fatalf("personal principal id: %v", err)
	}
	mustExec(t, db, `INSERT INTO machine_principal_credentials
		(machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (?, 'personalagent01', UNHEX(REPEAT('cd', 32)), '["governed-select"]', DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 30 DAY), 41, UTC_TIMESTAMP(6))`,
		personalPrincipalID)

	if err := goose.DownTo(db, resolveMigrationsDir(), 32); err != nil {
		t.Fatalf("migration 00033 down: %v", err)
	}
	if machinePrincipalOwnerColumns(t, db) {
		t.Fatal("owner columns survived rollback")
	}
	// Fail closed: the personal credential is revoked, so it cannot come back
	// as an ownerless service credential.
	var personalRevoked sql.NullTime
	if err := db.QueryRow(`SELECT revoked_at FROM machine_principal_credentials
		WHERE machine_principal_id = ?`, personalPrincipalID).Scan(&personalRevoked); err != nil {
		t.Fatalf("personal credential read: %v", err)
	}
	if !personalRevoked.Valid {
		t.Fatal("rollback left the personal credential usable as a service credential")
	}
	var serviceRevoked sql.NullTime
	if err := db.QueryRow(`SELECT revoked_at FROM machine_principal_credentials
		WHERE machine_principal_id = ?`, servicePrincipalID).Scan(&serviceRevoked); err != nil {
		t.Fatalf("service credential read: %v", err)
	}
	if serviceRevoked.Valid {
		t.Fatal("rollback revoked an unaffected administrator service credential")
	}

	// Re-applying 00033 keeps the revoked stamp: a re-upgrade must not revive it.
	if err := goose.UpTo(db, resolveMigrationsDir(), 33); err != nil {
		t.Fatalf("migration 00033 re-up: %v", err)
	}
	if err := db.QueryRow(`SELECT revoked_at FROM machine_principal_credentials
		WHERE machine_principal_id = ?`, personalPrincipalID).Scan(&personalRevoked); err != nil || !personalRevoked.Valid {
		t.Fatalf("re-upgrade revived the personal credential: %v", err)
	}
}
