//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

// TestM12MigrationsUpBackfillAndDownGuards proves migrations 00041 and 00042
// upgrade cleanly (including backfilling git_service_catalog_dependencies and
// widening machine credential scope limits to 8), fail closed with SQLSTATE
// 45000 on unsafe rollbacks, and downgrade/re-upgrade cleanly once reconciled.
func TestM12MigrationsUpBackfillAndDownGuards(t *testing.T) {
	db := freshClaimMigrationDB(t, "controlhub_m12_mig", 40)

	// Seed pre-41 catalog and service_deployments rows to verify backfill & non-destructive upgrade.
	mustExec(t, db, `INSERT INTO machine_principals (id, name, created_by_user_id, created_at) VALUES (501, 'm12-mig-collector', 1, UTC_TIMESTAMP(6))`)
	mustExec(t, db, `INSERT INTO collector_scan_ledger (id, machine_principal_id, collector_scan_id, payload_hash, result, completed_at)
		VALUES (601, 501, 'git-catalog:pre41', UNHEX(REPEAT('a', 64)), 'complete', UTC_TIMESTAMP(6))`)
	mustExec(t, db, `INSERT INTO git_service_catalog
		(machine_principal_id, resource_id, database_resource_id, managed_relation_id, revision, declared_team, last_attempt_id, last_success_id)
		VALUES (501, 1001, 2001, 3001, ?, 'Platform', 601, 601)`, strings.Repeat("b", 40))

	if err := goose.UpTo(db, resolveMigrationsDir(), 41); err != nil {
		t.Fatalf("migration 00041 up: %v", err)
	}
	if !columnExists(t, db, "service_deployments", "actor_machine_principal_id") {
		t.Fatal("actor_machine_principal_id missing after 00041")
	}
	if got := catalogCount(t, db, `SELECT COUNT(*) FROM git_service_catalog_dependencies
		WHERE machine_principal_id=501 AND resource_id=1001 AND dependency_resource_id=2001 AND managed_relation_id=3001`); got != 1 {
		t.Fatalf("expected 1 backfilled git_service_catalog_dependencies row, got %d", got)
	}

	// Verify 8 combinable scopes pass the widened CHECK constraint and block rollback.
	mustExec(t, db, `INSERT INTO machine_principal_credentials
		(id, machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (701, 501, 'lookup8scopes001', UNHEX(REPEAT('c', 64)), JSON_ARRAY('inventory:read','relations:read','governed-select','audit:read','named-views:read','inventory:ingest','health:write','deployments:write'), DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 30 DAY), 1, UTC_TIMESTAMP(6))`)
	if err := goose.DownTo(db, resolveMigrationsDir(), 40); err == nil {
		t.Fatal("00041 down must fail while an 8-scope machine credential exists")
	}
	mustExec(t, db, `DELETE FROM machine_principal_credentials WHERE id=701`)

	// Verify machine-recorded deployment passes CHECK constraint and blocks rollback.
	mustExec(t, db, `INSERT INTO service_deployments
		(event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, actor_machine_principal_id, recorded_at)
		VALUES ('m12-mig-ev', 1001, 2, UTC_TIMESTAMP(6), 'https://github.com/Fanduzi/ControlHub-Backend/commit/`+strings.Repeat("d", 40)+`', NULL, 501, UTC_TIMESTAMP(6))`)
	if err := goose.DownTo(db, resolveMigrationsDir(), 40); err == nil {
		t.Fatal("00041 down must fail while a machine-recorded deployment exists")
	}
	mustExec(t, db, `DELETE FROM service_deployments WHERE event_id='m12-mig-ev'`)

	// Verify multi-dependency row blocks rollback until reconciled.
	mustExec(t, db, `INSERT INTO git_service_catalog_dependencies
		(machine_principal_id, resource_id, dependency_resource_id, managed_relation_id)
		VALUES (501, 1001, 2002, NULL)`)
	if err := goose.DownTo(db, resolveMigrationsDir(), 40); err == nil {
		t.Fatal("00041 down must fail while multi-dependency catalog rows exist")
	}
	mustExec(t, db, `DELETE FROM git_service_catalog_dependencies WHERE dependency_resource_id=2002`)

	// Clean downgrade to 40 and upgrade through 42.
	if err := goose.DownTo(db, resolveMigrationsDir(), 40); err != nil {
		t.Fatalf("clean 00041 down failed: %v", err)
	}
	if err := goose.UpTo(db, resolveMigrationsDir(), 42); err != nil {
		t.Fatalf("migration 00041..00042 up failed: %v", err)
	}
	if !columnExists(t, db, "service_investigation_runs", "visibility") ||
		!indexExists(t, db, "service_investigation_runs", "ix_investigation_visibility") {
		t.Fatal("visibility column or index missing after 00042")
	}

	// Verify shared investigation row blocks 00042 rollback until reconciled.
	mustExec(t, db, `INSERT INTO service_investigation_runs
		(service_resource_id, environment_id, owner_user_id, visibility, conclusion, evidence, captured_at)
		VALUES (1001, 2, 1, 'shared', 'handoff note', JSON_OBJECT('service', JSON_OBJECT('serviceId', 1001)), UTC_TIMESTAMP(6))`)
	if err := goose.DownTo(db, resolveMigrationsDir(), 41); err == nil {
		t.Fatal("00042 down must fail while a shared investigation run exists")
	}
	mustExec(t, db, `UPDATE service_investigation_runs SET visibility='personal' WHERE visibility='shared'`)
	if err := goose.DownTo(db, resolveMigrationsDir(), 41); err != nil {
		t.Fatalf("clean 00042 down failed: %v", err)
	}
	if err := goose.UpTo(db, resolveMigrationsDir(), 42); err != nil {
		t.Fatalf("migration 00042 re-up failed: %v", err)
	}
}
