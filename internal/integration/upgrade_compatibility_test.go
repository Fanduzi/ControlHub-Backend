//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/migrations"
)

func assertUpgradeSchemaVersion(t *testing.T, db *sql.DB, want int64) {
	t.Helper()
	var got int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`).Scan(&got); err != nil {
		t.Fatalf("read goose_db_version: %v", err)
	}
	if got != want {
		t.Fatalf("goose schema version = %d, want %d", got, want)
	}
}

func TestCrossVersionUpgrade_V080_To_V090_To_V100_AndRollback(t *testing.T) {
	admin := setupTestDB(t)

	const schemaName = "ch_upgrade_v100_test"
	dropDatabase(t, admin, schemaName)
	createDatabase(t, admin, schemaName)
	t.Cleanup(func() { dropDatabase(t, admin, schemaName) })

	upgradeDB := openNamedTestDB(t, schemaName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	// Step 1 (v0.8.0 baseline): migrate up to 00048 and seed realistic v0.8.0 records.
	if err := goose.UpTo(upgradeDB, ".", 48); err != nil {
		t.Fatalf("goose up to v0.8.0 (48): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 48)

	var adminRoleID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM roles WHERE name = 'admin'`).Scan(&adminRoleID); err != nil {
		t.Fatalf("lookup admin role: %v", err)
	}

	const (
		adminEmail  = "upgrade-admin@example.com"
		secretRef   = "UPGRADE_V080_ORDERS_RO"
		secretPlain = "ro_user:upgrade-secret@tcp(127.0.0.1:3306)/orders"
		auditEvent  = "upgrade.v080.baseline"
		webhookName = "upgrade-v080-hook"
		webhookURL  = "https://hooks.example.com/controlhub-v080"
	)

	res, err := upgradeDB.Exec(`
		INSERT INTO users (email, password_hash, display_name, role_id, is_active, authorization_version)
		VALUES (?, '$argon2id$v=19$m=65536,t=3,p=1$c2FsdHNhbHQ$aGFzaGhhc2g', 'Upgrade Admin', ?, 1, 1)
	`, adminEmail, adminRoleID)
	if err != nil {
		t.Fatalf("insert v0.8.0 admin user: %v", err)
	}
	adminUserID64, err := res.LastInsertId()
	if err != nil || adminUserID64 <= 0 {
		t.Fatalf("admin user last insert id = (%d, %v)", adminUserID64, err)
	}
	adminUserID := uint64(adminUserID64)

	primaryKeyRaw := bytes.Repeat([]byte{0x3a, 0x7c}, 16)
	primaryKeyB64 := base64.StdEncoding.EncodeToString(primaryKeyRaw)
	kr, err := credvault.NewKeyring("k1", primaryKeyRaw, nil)
	if err != nil {
		t.Fatalf("credvault.NewKeyring: %v", err)
	}
	secretCiphertext, secretKeyID, err := kr.Encrypt(secretRef, secretPlain)
	if err != nil {
		t.Fatalf("encrypt managed credential secret: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := upgradeDB.Exec(`
		INSERT INTO query_credential_secrets (credential_ref, key_id, dsn_ciphertext, updated_by_user_id, rotated_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, secretRef, secretKeyID, secretCiphertext, adminUserID, now, now, now); err != nil {
		t.Fatalf("insert v0.8.0 query_credential_secrets: %v", err)
	}

	auditRes, err := upgradeDB.Exec(`
		INSERT INTO audit_events (actor_user_id, target_resource_id, event_type, result, created_at)
		VALUES (?, NULL, ?, 'succeeded', ?)
	`, adminUserID, auditEvent, now)
	if err != nil {
		t.Fatalf("insert v0.8.0 audit_events: %v", err)
	}
	auditID, err := auditRes.LastInsertId()
	if err != nil || auditID <= 0 {
		t.Fatalf("audit event last insert id = (%d, %v)", auditID, err)
	}

	webhookRes, err := upgradeDB.Exec(`
		INSERT INTO governance_webhooks (name, url, signing_secret_ciphertext, event_types, payload_format, is_active, created_by_user_id)
		VALUES (?, ?, 'v1:webhook-signing-cipher', JSON_ARRAY('query.executed'), 'controlhub', 1, ?)
	`, webhookName, webhookURL, adminUserID)
	if err != nil {
		t.Fatalf("insert v0.8.0 governance_webhooks: %v", err)
	}
	webhookID, err := webhookRes.LastInsertId()
	if err != nil || webhookID <= 0 {
		t.Fatalf("governance webhook last insert id = (%d, %v)", webhookID, err)
	}

	verifyV080Rows := func(stage string) {
		t.Helper()
		var gotEmail string
		var gotActive int
		var gotAuthVer uint64
		if err := upgradeDB.QueryRow(`SELECT email, is_active, authorization_version FROM users WHERE id = ?`, adminUserID).
			Scan(&gotEmail, &gotActive, &gotAuthVer); err != nil {
			t.Fatalf("%s: read v0.8.0 user: %v", stage, err)
		}
		if gotEmail != adminEmail || gotActive != 1 || gotAuthVer != 1 {
			t.Fatalf("%s: v0.8.0 user mutated: email=%q active=%d authVer=%d", stage, gotEmail, gotActive, gotAuthVer)
		}

		var gotKeyID, gotCipher string
		if err := upgradeDB.QueryRow(`SELECT key_id, dsn_ciphertext FROM query_credential_secrets WHERE credential_ref = ?`, secretRef).
			Scan(&gotKeyID, &gotCipher); err != nil {
			t.Fatalf("%s: read v0.8.0 query_credential_secrets: %v", stage, err)
		}
		if gotKeyID != "k1" || gotCipher != secretCiphertext {
			t.Fatalf("%s: v0.8.0 secret row mutated: key_id=%q", stage, gotKeyID)
		}
		decrypted, err := kr.Decrypt(secretRef, gotCipher)
		if err != nil || decrypted != secretPlain {
			t.Fatalf("%s: decrypt v0.8.0 secret failed: err=%v", stage, err)
		}

		var gotEventType, gotResult string
		if err := upgradeDB.QueryRow(`SELECT event_type, result FROM audit_events WHERE id = ?`, auditID).
			Scan(&gotEventType, &gotResult); err != nil {
			t.Fatalf("%s: read v0.8.0 audit_events: %v", stage, err)
		}
		if gotEventType != auditEvent || gotResult != "succeeded" {
			t.Fatalf("%s: v0.8.0 audit row mutated: type=%q result=%q", stage, gotEventType, gotResult)
		}

		var gotWHName, gotWHURL, gotWHFormat string
		if err := upgradeDB.QueryRow(`SELECT name, url, payload_format FROM governance_webhooks WHERE id = ?`, webhookID).
			Scan(&gotWHName, &gotWHURL, &gotWHFormat); err != nil {
			t.Fatalf("%s: read v0.8.0 governance_webhooks: %v", stage, err)
		}
		if gotWHName != webhookName || gotWHURL != webhookURL || gotWHFormat != "controlhub" {
			t.Fatalf("%s: v0.8.0 webhook mutated: name=%q url=%q format=%q", stage, gotWHName, gotWHURL, gotWHFormat)
		}
	}

	// Step 2 (v0.8.0 -> v0.9.0): migrate to 00049, verify v0.8.0 rows, seed v0.9.0 HA & MFA rows.
	if err := goose.UpTo(upgradeDB, ".", 49); err != nil {
		t.Fatalf("goose up to v0.9.0 (49): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 49)
	verifyV080Rows("after v0.9.0 upgrade")

	const (
		totpCipher = "v1:totp-seed-ciphertext"
		activeID   = "aq_0123456789abcdef0123456789abcdef"
		replicaID  = "upgrade-replica-v090"
	)
	if _, err := upgradeDB.Exec(`
		INSERT INTO user_mfa_totp (user_id, secret_ciphertext, enabled, enrolled_at, verified_at, last_used_step)
		VALUES (?, ?, 1, ?, ?, 59000100)
	`, adminUserID, totpCipher, now, now); err != nil {
		t.Fatalf("insert v0.9.0 user_mfa_totp: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO active_query_leases (
			active_id, replica_id, target_resource_id, target_display_name, engine, database_name,
			actor_type, actor_user_id, actor_email, owner_user_id, started_at, heartbeat_at
		) VALUES (?, ?, 101, 'Orders Staging MySQL', 'mysql', 'orders', 'operator', ?, ?, ?, ?, ?)
	`, activeID, replicaID, adminUserID, adminEmail, adminUserID, now, now); err != nil {
		t.Fatalf("insert v0.9.0 active_query_leases: %v", err)
	}

	verifyV090Rows := func(stage string) {
		t.Helper()
		var gotTOTPCipher string
		var gotEnabled int
		var gotStep int64
		if err := upgradeDB.QueryRow(`SELECT secret_ciphertext, enabled, last_used_step FROM user_mfa_totp WHERE user_id = ?`, adminUserID).
			Scan(&gotTOTPCipher, &gotEnabled, &gotStep); err != nil {
			t.Fatalf("%s: read v0.9.0 user_mfa_totp: %v", stage, err)
		}
		if gotTOTPCipher != totpCipher || gotEnabled != 1 || gotStep != 59000100 {
			t.Fatalf("%s: v0.9.0 user_mfa_totp mutated: enabled=%d step=%d", stage, gotEnabled, gotStep)
		}

		var gotRep, gotEngine, gotDBName string
		if err := upgradeDB.QueryRow(`SELECT replica_id, engine, database_name FROM active_query_leases WHERE active_id = ?`, activeID).
			Scan(&gotRep, &gotEngine, &gotDBName); err != nil {
			t.Fatalf("%s: read v0.9.0 active_query_leases: %v", stage, err)
		}
		if gotRep != replicaID || gotEngine != "mysql" || gotDBName != "orders" {
			t.Fatalf("%s: v0.9.0 active_query_leases mutated: replica=%q engine=%q db=%q", stage, gotRep, gotEngine, gotDBName)
		}
	}

	// Step 3 (v0.9.0 -> v1.0.0 -> v1.1.0): migrate to 00050, seed v1.0.0 rows + custom env, then migrate to 00051 -> 00052 and run Doctor.
	if err := goose.UpTo(upgradeDB, ".", 50); err != nil {
		t.Fatalf("goose up to v1.0.0 (50): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 50)
	verifyV080Rows("after v1.0.0 upgrade")
	verifyV090Rows("after v1.0.0 upgrade")

	recoveryCodeHash := strings.Repeat("a", 64)
	if _, err := upgradeDB.Exec(`
		INSERT INTO user_mfa_recovery_codes (user_id, code_hash, used_at, created_at)
		VALUES (?, ?, NULL, ?)
	`, adminUserID, recoveryCodeHash, now); err != nil {
		t.Fatalf("insert v1.0.0 user_mfa_recovery_codes: %v", err)
	}

	rateLimitKey := "acct:" + strings.Repeat("b", 64)
	if _, err := upgradeDB.Exec(`
		INSERT INTO auth_login_rate_limits (scope_key, failure_count, window_started_at, blocked_until, updated_at)
		VALUES (?, 2, ?, NULL, ?)
	`, rateLimitKey, now, now); err != nil {
		t.Fatalf("insert v1.0.0 auth_login_rate_limits: %v", err)
	}

	// Seed a custom environment before 00052 to verify fail-closed 'production' tier backfill.
	if _, err := upgradeDB.Exec(`
		INSERT INTO environments (name, slug, description)
		VALUES ('Canary EU', 'canary-eu', 'custom environment must fail closed to production')
	`); err != nil {
		t.Fatalf("insert custom pre-00052 environment: %v", err)
	}

	if err := goose.UpTo(upgradeDB, ".", 51); err != nil {
		t.Fatalf("goose up to v1.1.0 (51): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 51)
	if !tableExists(t, upgradeDB, "workbook_engine_configs") {
		t.Fatal("v1.1.0 table workbook_engine_configs missing after UpTo(51)")
	}

	if err := goose.UpTo(upgradeDB, ".", 52); err != nil {
		t.Fatalf("goose up to v1.1.0 (52): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 52)
	verifyV110Schema := func(stage string) {
		t.Helper()
		for _, tbl := range []string{"workbook_engine_configs", "teams", "team_members", "team_scopes", "security_policies"} {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: v1.1.0 table %s missing", stage, tbl)
			}
		}
		var accessMode string
		if err := upgradeDB.QueryRow(`SELECT access_mode FROM users WHERE id = ?`, adminUserID).Scan(&accessMode); err != nil {
			t.Fatalf("%s: read users.access_mode: %v", stage, err)
		}
		if accessMode != "global" {
			t.Fatalf("%s: existing user access_mode = %q, want global", stage, accessMode)
		}
		var reqAdmins, reqProd, reqAll int
		if err := upgradeDB.QueryRow(`SELECT require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users FROM security_policies WHERE id = 1`).
			Scan(&reqAdmins, &reqProd, &reqAll); err != nil {
			t.Fatalf("%s: read singleton security_policies: %v", stage, err)
		}
		if reqAdmins != 0 || reqProd != 0 || reqAll != 0 {
			t.Fatalf("%s: default security_policies = (%d,%d,%d), want (0,0,0)", stage, reqAdmins, reqProd, reqAll)
		}
		var canaryTier string
		if err := upgradeDB.QueryRow(`SELECT tier FROM environments WHERE slug = 'canary-eu'`).Scan(&canaryTier); err != nil {
			t.Fatalf("%s: read canary-eu tier: %v", stage, err)
		}
		if canaryTier != "production" {
			t.Fatalf("%s: unknown environment canary-eu tier = %q, want fail-closed production", stage, canaryTier)
		}
		var stagingTier string
		if err := upgradeDB.QueryRow(`SELECT tier FROM environments WHERE slug = 'staging'`).Scan(&stagingTier); err == nil && stagingTier != "staging" {
			t.Fatalf("%s: staging tier = %q, want staging", stage, stagingTier)
		}
		var devTier string
		if err := upgradeDB.QueryRow(`SELECT tier FROM environments WHERE slug IN ('dev','development') LIMIT 1`).Scan(&devTier); err == nil && devTier != "development" {
			t.Fatalf("%s: dev tier = %q, want development", stage, devTier)
		}
		var urlCipher sql.NullString
		if err := upgradeDB.QueryRow(`SELECT url_ciphertext FROM governance_webhooks WHERE id = ?`, webhookID).Scan(&urlCipher); err != nil {
			t.Fatalf("%s: read url_ciphertext on legacy webhook: %v", stage, err)
		}
		if urlCipher.Valid {
			t.Fatalf("%s: pre-00052 webhook url_ciphertext should remain NULL, got %q", stage, urlCipher.String)
		}
	}
	verifyV110Schema("after v1.1.0 upgrade (52)")
	verifyV080Rows("after v1.1.0 upgrade (52)")
	verifyV090Rows("after v1.1.0 upgrade (52)")

	// Step 3b (v1.1.0 -> v1.2.0): migrate to 00053 -> 00054 (alerts, incidents, outbox, on-call, escalations, probe configs).
	if err := goose.UpTo(upgradeDB, ".", 53); err != nil {
		t.Fatalf("goose up to v1.2.0 Wave 1 (53): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 53)
	if err := goose.UpTo(upgradeDB, ".", 54); err != nil {
		t.Fatalf("goose up to v1.2.0 Wave 2 (54): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 54)
	v120Wave1Tables := []string{
		"ops_event_outbox",
		"ops_event_deliveries",
		"alert_integrations",
		"alert_silences",
		"incidents",
		"alerts",
		"incident_timeline_events",
		"incident_links",
		"alert_ingest_rate_limits",
	}
	v120Wave2Tables := []string{
		"oncall_schedules",
		"oncall_rotation_members",
		"oncall_overrides",
		"escalation_policies",
		"escalation_steps",
		"incident_escalation_state",
		"resource_probe_configs",
	}
	v120AllTables := append(append([]string{}, v120Wave1Tables...), v120Wave2Tables...)
	verifyV120Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v120AllTables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: v1.2.0 table %s missing", stage, tbl)
			}
		}
		var teamID sql.Null[uint64]
		if err := upgradeDB.QueryRow(`SELECT team_id FROM governance_webhooks WHERE id = ?`, webhookID).Scan(&teamID); err != nil {
			t.Fatalf("%s: read governance_webhooks.team_id: %v", stage, err)
		}
		if teamID.Valid {
			t.Fatalf("%s: pre-00053 webhook team_id should remain NULL, got %d", stage, teamID.V)
		}
	}
	verifyV120Schema("after v1.2.0 upgrade (54)")
	verifyV080Rows("after v1.2.0 upgrade (54)")
	verifyV090Rows("after v1.2.0 upgrade (54)")

	// Step 3c (v1.3.0 Wave 1): migrate up to 00055 (change governance, freeze/maint windows, runbooks, spec versions).
	if err := goose.UpTo(upgradeDB, ".", 55); err != nil {
		t.Fatalf("goose up to v1.3.0 Wave 1 (55): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 55)

	v130Wave1Tables := []string{
		"oncall_schedule_spec_versions",
		"governance_windows",
		"change_requests",
		"runbook_targets",
		"runbooks",
		"runbook_versions",
		"runbook_executions",
	}
	verifyV130Wave1Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v130Wave1Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.3.0 Wave 1 table %s to exist", stage, tbl)
			}
		}
		var aggType string
		if err := upgradeDB.QueryRow(`SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'ops_event_outbox' AND COLUMN_NAME = 'aggregate_type'`).Scan(&aggType); err != nil {
			t.Fatalf("%s: expected ops_event_outbox.aggregate_type column: %v", stage, err)
		}
	}
	verifyV130Wave1Schema("after v1.3.0 Wave 1 upgrade (55)")
	verifyV080Rows("after v1.3.0 Wave 1 upgrade (55)")
	verifyV090Rows("after v1.3.0 Wave 1 upgrade (55)")

	// Step 3d (v1.3.0 Wave 2): migrate up to 00056 (SRE dashboard indexes & discovery runs projection).
	if err := goose.UpTo(upgradeDB, ".", 56); err != nil {
		t.Fatalf("goose up to v1.3.0 Wave 2 (56): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 56)

	v130Wave2Tables := []string{"discovery_runs", "discovery_run_resources"}
	v130Wave2Indexes := []struct{ table, name string }{
		{"incidents", "idx_incidents_triggered_scope"},
		{"service_deployments", "idx_service_deployments_deployed_env"},
		{"change_requests", "idx_change_requests_completed_scope"},
		{"runbook_executions", "idx_runbook_executions_created_scope"},
	}
	verifyV130Wave2Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v130Wave2Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.3.0 Wave 2 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v130Wave2Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.3.0 Wave 2 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV130Wave2Schema("after v1.3.0 Wave 2 upgrade (56)")
	verifyV080Rows("after v1.3.0 Wave 2 upgrade (56)")
	verifyV090Rows("after v1.3.0 Wave 2 upgrade (56)")

	// Step 3e (v1.4.0 Wave 1): migrate up to 00057 (SRE MCP scopes, postmortem drafts, probe buckets, service SLOs).
	if err := goose.UpTo(upgradeDB, ".", 57); err != nil {
		t.Fatalf("goose up to v1.4.0 Wave 1 (57): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 57)

	v140Wave1Tables := []string{"incident_postmortem_drafts", "resource_health_probe_buckets", "service_slos"}
	verifyV140Wave1Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v140Wave1Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.4.0 Wave 1 table %s to exist", stage, tbl)
			}
		}
	}
	verifyV140Wave1Schema("after v1.4.0 Wave 1 upgrade (57)")
	verifyV080Rows("after v1.4.0 Wave 1 upgrade (57)")
	verifyV090Rows("after v1.4.0 Wave 1 upgrade (57)")

	// Step 3f (v1.4.0 Wave 2): migrate up to 00058 (IM callbacks, CI integrations, cloud discovery).
	if err := goose.UpTo(upgradeDB, ".", 58); err != nil {
		t.Fatalf("goose up to v1.4.0 Wave 2 (58): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 58)

	v140Wave2Tables := []string{"user_im_identities", "im_callback_configs", "im_callback_nonces", "ci_integrations"}
	verifyV140Wave2Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v140Wave2Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.4.0 Wave 2 table %s to exist", stage, tbl)
			}
		}
		var colName string
		if err := upgradeDB.QueryRow(`SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'service_deployments' AND COLUMN_NAME = 'actor_ci_integration_id'`).Scan(&colName); err != nil {
			t.Fatalf("%s: expected service_deployments.actor_ci_integration_id: %v", stage, err)
		}
	}
	verifyV140Wave2Schema("after v1.4.0 Wave 2 upgrade (58)")
	verifyV080Rows("after v1.4.0 Wave 2 upgrade (58)")
	verifyV090Rows("after v1.4.0 Wave 2 upgrade (58)")

	// Step 3g (v1.5.0 Wave 1): migrate up to 00059 (compliance evidence exports ledger & time-leading export indexes).
	if err := goose.UpTo(upgradeDB, ".", 59); err != nil {
		t.Fatalf("goose up to v1.5.0 Wave 1 (59): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 59)

	v150Wave1Tables := []string{"compliance_evidence_exports"}
	v150Wave1Indexes := []struct{ table, name string }{
		{"query_executions", "idx_query_executions_created"},
		{"query_access_requests", "idx_qar_created"},
		{"compliance_evidence_exports", "idx_compliance_exports_created"},
	}
	verifyV150Wave1Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v150Wave1Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.5.0 Wave 1 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v150Wave1Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.5.0 Wave 1 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV150Wave1Schema("after v1.5.0 Wave 1 upgrade (59)")
	verifyV080Rows("after v1.5.0 Wave 1 upgrade (59)")
	verifyV090Rows("after v1.5.0 Wave 1 upgrade (59)")

	// Step 3h (v1.6.0 Phase 2): migrate up to 00060 (HA scheduler, TLS scanner, expiry radar, status page).
	if err := goose.UpTo(upgradeDB, ".", 60); err != nil {
		t.Fatalf("goose up to v1.6.0 Phase 2 (60): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 60)

	v160Phase2Tables := []string{
		"ops_scheduled_jobs",
		"ops_scheduled_job_runs",
		"resource_tls_certificates",
		"expiry_alert_dispatches",
		"status_page_components",
		"incident_status_updates",
	}
	v160Phase2Indexes := []struct{ table, name string }{
		{"machine_principal_credentials", "idx_mpc_revoked_expires"},
		{"query_access_requests", "idx_qar_status_expires"},
		{"incidents", "uk_incidents_open_internal_group"},
	}
	verifyV160Phase2Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v160Phase2Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.6.0 Phase 2 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v160Phase2Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.6.0 Phase 2 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
		if !columnExists(t, upgradeDB, "resource_probe_configs", "target_host") {
			t.Fatalf("%s: expected resource_probe_configs.target_host to exist", stage)
		}
		if !columnExists(t, upgradeDB, "incidents", "open_internal_group_key") {
			t.Fatalf("%s: expected incidents.open_internal_group_key to exist", stage)
		}
	}
	verifyV160Phase2Schema("after v1.6.0 Phase 2 upgrade (60)")
	verifyV080Rows("after v1.6.0 Phase 2 upgrade (60)")
	verifyV090Rows("after v1.6.0 Phase 2 upgrade (60)")

	// Step 3i (v1.7.0 Phase 3): migrate up to 00061 (SQL change prechecks & team SQL snippets).
	if err := goose.UpTo(upgradeDB, ".", 61); err != nil {
		t.Fatalf("goose up to v1.7.0 Phase 3 (61): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 61)

	v170Phase3Tables := []string{
		"change_sql_prechecks",
		"team_sql_snippets",
	}
	v170Phase3Indexes := []struct{ table, name string }{
		{"change_requests", "idx_cr_approved_sql_precheck"},
		{"change_sql_prechecks", "idx_csp_change_created"},
		{"change_sql_prechecks", "idx_csp_change_id"},
		{"team_sql_snippets", "uk_team_snippets_scope_name"},
	}
	verifyV170Phase3Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v170Phase3Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.7.0 Phase 3 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v170Phase3Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.7.0 Phase 3 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
		if !columnExists(t, upgradeDB, "change_requests", "approved_sql_precheck_id") {
			t.Fatalf("%s: expected change_requests.approved_sql_precheck_id to exist", stage)
		}
		if !columnExists(t, upgradeDB, "team_sql_snippets", "scope_uniqueness_key") {
			t.Fatalf("%s: expected team_sql_snippets.scope_uniqueness_key to exist", stage)
		}
	}
	verifyV170Phase3Schema("after v1.7.0 Phase 3 upgrade (61)")
	verifyV080Rows("after v1.7.0 Phase 3 upgrade (61)")
	verifyV090Rows("after v1.7.0 Phase 3 upgrade (61)")

	// Step 3k (v1.8.0 Wave 1): migrate up to 00062 (DB diagnostics & remediation foundation).
	if err := goose.UpTo(upgradeDB, ".", 62); err != nil {
		t.Fatalf("goose up to v1.8.0 Wave 1 (62): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 62)

	v180Wave1Tables := []string{
		"db_diagnostic_credentials",
		"db_diagnostic_targets",
		"db_diagnostic_target_generations",
		"db_diagnostic_snapshots",
		"db_remediation_actions",
	}
	v180Wave1Indexes := []struct{ table, name string }{
		{"db_diagnostic_credentials", "uk_db_diag_creds_name"},
		{"db_diagnostic_credentials", "uk_db_diag_creds_secret_ref"},
		{"db_diagnostic_targets", "uk_db_diag_targets_resource"},
		{"db_diagnostic_snapshots", "idx_db_diag_snap_res_gen_time"},
		{"db_remediation_actions", "uk_db_rem_action_key"},
	}
	verifyV180Wave1Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v180Wave1Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.8.0 Wave 1 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v180Wave1Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.8.0 Wave 1 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV180Wave1Schema("after v1.8.0 Wave 1 upgrade (62)")
	verifyV080Rows("after v1.8.0 Wave 1 upgrade (62)")
	verifyV090Rows("after v1.8.0 Wave 1 upgrade (62)")

	// Step 3l (v1.9.0 Wave 1): migrate up to 00063 (SQL change execution engine foundation).
	if err := goose.UpTo(upgradeDB, ".", 63); err != nil {
		t.Fatalf("goose up to v1.9.0 Wave 1 (63): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 63)

	v190Wave1Tables := []string{
		"db_execution_credentials",
		"change_sql_execution_plans",
		"db_ddl_runners",
		"change_sql_executions",
		"change_sql_execution_steps",
	}
	v190Wave1Indexes := []struct{ table, name string }{
		{"db_execution_credentials", "uk_db_exec_creds_name"},
		{"db_execution_credentials", "uk_db_exec_creds_secret_ref"},
		{"change_sql_execution_plans", "idx_csep_change_plan_sha"},
		{"db_ddl_runners", "uk_db_ddl_runners_key"},
		{"change_sql_executions", "uk_cse_key"},
		{"change_sql_executions", "uk_cse_active_target_db"},
		{"change_sql_execution_steps", "uk_cses_exec_step_attempt"},
		{"change_requests", "idx_cr_approved_sql_exec_plan"},
	}
	verifyV190Wave1Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v190Wave1Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.9.0 Wave 1 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v190Wave1Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.9.0 Wave 1 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
		if !columnExists(t, upgradeDB, "change_requests", "execution_kind") ||
			!columnExists(t, upgradeDB, "change_requests", "approved_sql_execution_plan_id") {
			t.Fatalf("%s: expected v1.9.0 Wave 1 columns on change_requests", stage)
		}
	}
	verifyV190Wave1Schema("after v1.9.0 Wave 1 upgrade (63)")
	verifyV080Rows("after v1.9.0 Wave 1 upgrade (63)")
	verifyV090Rows("after v1.9.0 Wave 1 upgrade (63)")

	// Step 3m (v1.10.0 Wave 2): migrate up to 00064 (GitOps SQL PR intake, rollout pipelines, and MCP attribution).
	if err := goose.UpTo(upgradeDB, ".", 64); err != nil {
		t.Fatalf("goose up to v1.10.0 Wave 2 (64): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 64)

	v110Wave2Tables := []string{
		"sql_rollout_pipelines",
		"sql_rollout_pipeline_stages",
		"sql_rollout_pipeline_stage_targets",
		"gitops_sql_integrations",
		"gitops_sql_revisions",
		"gitops_sql_deliveries",
		"sql_rollout_runs",
		"sql_rollout_run_targets",
	}
	v110Wave2Indexes := []struct{ table, name string }{
		{"change_requests", "idx_cr_actor_machine"},
		{"change_sql_prechecks", "idx_csp_actor_machine"},
		{"query_access_requests", "idx_qar_actor_machine"},
		{"sql_rollout_pipelines", "uk_srp_team_name"},
		{"sql_rollout_pipeline_stage_targets", "uk_srpst_stage_target_db"},
		{"gitops_sql_integrations", "uk_gsi_key"},
		{"gitops_sql_revisions", "uk_gsr_key"},
		{"gitops_sql_deliveries", "uk_gsd_integration_delivery"},
		{"sql_rollout_runs", "uk_srr_gitops_revision"},
		{"sql_rollout_run_targets", "uk_srrt_change_request"},
	}
	verifyV110Wave2Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v110Wave2Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.10.0 Wave 2 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v110Wave2Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.10.0 Wave 2 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
		for _, tbl := range []string{"change_requests", "change_sql_prechecks", "query_access_requests"} {
			if !columnExists(t, upgradeDB, tbl, "actor_machine_principal_id") {
				t.Fatalf("%s: expected v1.10.0 column %s.actor_machine_principal_id", stage, tbl)
			}
		}
	}
	verifyV110Wave2Schema("after v1.10.0 Wave 2 upgrade (64)")
	verifyV080Rows("after v1.10.0 Wave 2 upgrade (64)")
	verifyV090Rows("after v1.10.0 Wave 2 upgrade (64)")

	// Step 3n (v1.11.0 Wave 2): migrate up to 00065 (Slow query digest snapshots & trend deltas).
	if err := goose.UpTo(upgradeDB, ".", 65); err != nil {
		t.Fatalf("goose up to v1.11.0 Wave 2 (65): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 65)

	v111Wave2Tables := []string{"db_slow_query_snapshots"}
	v111Wave2Indexes := []struct{ table, name string }{
		{"db_slow_query_snapshots", "idx_db_sq_snap_res_gen_time"},
		{"db_slow_query_snapshots", "idx_db_sq_snap_res_gen_digest"},
		{"db_slow_query_snapshots", "idx_db_sq_snap_captured"},
	}
	verifyV111Wave2Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v111Wave2Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.11.0 Wave 2 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v111Wave2Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.11.0 Wave 2 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV111Wave2Schema("after v1.11.0 Wave 2 upgrade (65)")
	verifyV080Rows("after v1.11.0 Wave 2 upgrade (65)")
	verifyV090Rows("after v1.11.0 Wave 2 upgrade (65)")

	// Step 3o (v1.12.0): migrate up to 00066 (Governed asynchronous data export tickets & encrypted artifacts).
	if err := goose.UpTo(upgradeDB, ".", 66); err != nil {
		t.Fatalf("goose up to v1.12.0 (66): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 66)

	v112Tables := []string{"data_export_requests", "data_export_artifacts"}
	v112Indexes := []struct{ table, name string }{
		{"data_export_requests", "idx_data_exp_status_created"},
		{"data_export_requests", "idx_data_exp_target_status"},
		{"data_export_requests", "idx_data_exp_requester_created"},
		{"data_export_requests", "idx_data_exp_status_expires"},
		{"data_export_requests", "idx_data_exp_status_lease"},
	}
	verifyV112Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v112Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.12.0 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v112Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.12.0 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV112Schema("after v1.12.0 upgrade (66)")
	verifyV080Rows("after v1.12.0 upgrade (66)")
	verifyV090Rows("after v1.12.0 upgrade (66)")

	// Step 3p (v1.13.0): migrate up to 00067 (Operator curated avatar_key + team presence & daily duration tracking).
	if err := goose.UpTo(upgradeDB, ".", 67); err != nil {
		t.Fatalf("goose up to v1.13.0 (67): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 67)

	v113Tables := []string{"user_presence_sessions", "user_presence_daily_minutes"}
	v113Indexes := []struct{ table, name string }{
		{"user_presence_sessions", "idx_user_presence_sessions_last_seen"},
		{"user_presence_daily_minutes", "idx_user_presence_daily_date"},
	}
	verifyV113Schema := func(stage string) {
		t.Helper()
		if !columnExists(t, upgradeDB, "users", "avatar_key") {
			t.Fatalf("%s: expected users.avatar_key column to exist", stage)
		}
		for _, tbl := range v113Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.13.0 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v113Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.13.0 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV113Schema("after v1.13.0 upgrade (67)")
	verifyV080Rows("after v1.13.0 upgrade (67)")
	verifyV090Rows("after v1.13.0 upgrade (67)")

	// Step 3q (v1.14.0): migrate up to 00068 (Configurable Per-Environment SQL Audit Rule Engine).
	if err := goose.UpTo(upgradeDB, ".", 68); err != nil {
		t.Fatalf("goose up to v1.14.0 (68): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 68)

	v114Tables := []string{"sql_audit_rule_policies"}
	v114Indexes := []struct{ table, name string }{
		{"sql_audit_rule_policies", "idx_sql_audit_rule_policies_updated"},
	}
	verifyV114Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v114Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.14.0 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v114Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.14.0 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV114Schema("after v1.14.0 upgrade (68)")
	verifyV080Rows("after v1.14.0 upgrade (68)")
	verifyV090Rows("after v1.14.0 upgrade (68)")

	// Step 3r (v1.15.0): migrate up to 00069 (Global Data Dictionary business notes & favorite tables).
	if err := goose.UpTo(upgradeDB, ".", 69); err != nil {
		t.Fatalf("goose up to v1.15.0 (69): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)

	v115Tables := []string{"schema_catalog_notes", "user_favorite_tables"}
	v115Indexes := []struct{ table, name string }{
		{"schema_catalog_notes", "uk_schema_catalog_notes_target"},
		{"schema_catalog_notes", "idx_schema_catalog_notes_updated"},
		{"user_favorite_tables", "idx_user_favorite_tables_user_created"},
		{"user_favorite_tables", "idx_user_favorite_tables_resource"},
	}
	verifyV115Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v115Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.15.0 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range v115Indexes {
			if !indexExists(t, upgradeDB, idx.table, idx.name) {
				t.Fatalf("%s: expected v1.15.0 index %s.%s to exist", stage, idx.table, idx.name)
			}
		}
	}
	verifyV115Schema("after v1.15.0 upgrade (69)")
	verifyV080Rows("after v1.15.0 upgrade (69)")
	verifyV090Rows("after v1.15.0 upgrade (69)")

	bffKeyB64 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789ABCDEF"))
	doctorEnv := map[string]string{
		"CONTROLHUB_ENVIRONMENT":                  "nonproduction",
		"JWT_SECRET":                              "upgrade-it-jwt-secret-0123456789abcdef",
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY":    primaryKeyB64,
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID": "k1",
		"CONTROLHUB_REPLICA_ID":                   "upgrade-v110-replica",
		"CONTROLHUB_BFF_SESSION_KEY":              bffKeyB64,
		"CONTROLHUB_BFF_CONSOLE_ORIGIN":           "http://localhost:8080",
		"CONTROLHUB_BFF_SECURE_COOKIES":           "false",
	}
	verifyDoctorOK := func(stage string) {
		t.Helper()
		report := opscli.RunDoctor(context.Background(), func(k string) string { return doctorEnv[k] }, opscli.DoctorOptions{
			DB:              upgradeDB,
			EmbeddedConsole: true,
		})
		if report.HasFailure() {
			t.Fatalf("%s: doctor report has failure: %+v", stage, report)
		}
		var schemaOK, haOK, secOK, kmsOK, schedOK bool
		for _, c := range report.Checks {
			if c.Name == "schema" && c.Status == opscli.DoctorOK {
				schemaOK = true
			}
			if c.Name == "ha_readiness" && c.Status == opscli.DoctorOK {
				haOK = true
			}
			if c.Name == "security_policy" && c.Status == opscli.DoctorOK {
				secOK = true
			}
			if c.Name == "kms_provider" && c.Status == opscli.DoctorOK {
				kmsOK = true
			}
			if c.Name == "builtin_scheduler" && c.Status == opscli.DoctorOK {
				schedOK = true
			}
		}
		if !schemaOK || !haOK || !secOK || !kmsOK || !schedOK {
			t.Fatalf("%s: expected schema, ha_readiness, security_policy, kms_provider, and builtin_scheduler checks ok (schema=%v ha=%v sec=%v kms=%v sched=%v): %+v", stage, schemaOK, haOK, secOK, kmsOK, schedOK, report.Checks)
		}
	}
	// Step 3s (v1.17.0): migrate up to 00070 (Temporary column-scoped plaintext reveal grants).
	if err := goose.UpTo(upgradeDB, ".", 70); err != nil {
		t.Fatalf("goose up to v1.17.0 (70): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 70)

	verifyV117Schema := func(stage string) {
		t.Helper()
		for _, col := range []string{"schema_name", "object_name", "column_name"} {
			if !columnExists(t, upgradeDB, "query_access_requests", col) {
				t.Fatalf("%s: expected query_access_requests.%s to exist", stage, col)
			}
			var coll string
			if err := upgradeDB.QueryRow(`
				SELECT COLLATION_NAME
				FROM information_schema.COLUMNS
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'query_access_requests' AND COLUMN_NAME = ?
			`, col).Scan(&coll); err != nil {
				t.Fatalf("%s: lookup collation for query_access_requests.%s: %v", stage, col, err)
			}
			if coll != "utf8mb4_0900_bin" {
				t.Fatalf("%s: query_access_requests.%s collation = %q, want utf8mb4_0900_bin", stage, col, coll)
			}
		}
		if !indexExists(t, upgradeDB, "query_access_requests", "idx_qar_reveal_active") {
			t.Fatalf("%s: expected index query_access_requests.idx_qar_reveal_active to exist", stage)
		}
	}
	verifyV117Schema("after v1.17.0 upgrade (70)")
	verifyV080Rows("after v1.17.0 upgrade (70)")
	verifyV090Rows("after v1.17.0 upgrade (70)")

	// Step 3t (v1.18.0): migrate up to 00071 (db_health_digest scheduled job kind CHECK extension).
	if err := goose.UpTo(upgradeDB, ".", 71); err != nil {
		t.Fatalf("goose up to v1.18.0 (71): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)

	verifyV118Schema := func(stage string) {
		t.Helper()
		for _, chk := range []struct{ tbl, name string }{
			{"ops_scheduled_jobs", "chk_sched_jobs_kind"},
			{"ops_scheduled_job_runs", "chk_sched_runs_kind"},
		} {
			var clause string
			if err := upgradeDB.QueryRow(`
				SELECT cc.CHECK_CLAUSE
				FROM information_schema.CHECK_CONSTRAINTS cc
				JOIN information_schema.TABLE_CONSTRAINTS tc
				  ON tc.CONSTRAINT_SCHEMA = cc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = cc.CONSTRAINT_NAME
				WHERE tc.TABLE_SCHEMA = DATABASE() AND tc.TABLE_NAME = ? AND tc.CONSTRAINT_NAME = ?
			`, chk.tbl, chk.name).Scan(&clause); err != nil {
				t.Fatalf("%s: lookup check constraint %s.%s: %v", stage, chk.tbl, chk.name, err)
			}
			if !strings.Contains(clause, "db_health_digest") {
				t.Fatalf("%s: %s.%s clause %q missing db_health_digest", stage, chk.tbl, chk.name, clause)
			}
		}
	}
	verifyV118Schema("after v1.18.0 upgrade (71)")
	verifyV080Rows("after v1.18.0 upgrade (71)")
	verifyV090Rows("after v1.18.0 upgrade (71)")

	// Step 3u (v1.19.0): migrate up to 00072 (pg_repack execution_mode CHECK extension).
	if err := goose.UpTo(upgradeDB, ".", 72); err != nil {
		t.Fatalf("goose up to v1.19.0 (72): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 72)

	verifyV119Schema := func(stage string) {
		t.Helper()
		for _, chk := range []struct{ tbl, name string }{
			{"change_sql_execution_plans", "chk_csep_mode"},
			{"change_sql_executions", "chk_cse_mode"},
			{"sql_rollout_pipeline_stage_targets", "chk_srpst_exec_mode"},
			{"sql_rollout_run_targets", "chk_srrt_exec_mode"},
		} {
			var clause string
			if err := upgradeDB.QueryRow(`
				SELECT cc.CHECK_CLAUSE
				FROM information_schema.CHECK_CONSTRAINTS cc
				JOIN information_schema.TABLE_CONSTRAINTS tc
				  ON tc.CONSTRAINT_SCHEMA = cc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = cc.CONSTRAINT_NAME
				WHERE tc.TABLE_SCHEMA = DATABASE() AND tc.TABLE_NAME = ? AND tc.CONSTRAINT_NAME = ?
			`, chk.tbl, chk.name).Scan(&clause); err != nil {
				t.Fatalf("%s: lookup check constraint %s.%s: %v", stage, chk.tbl, chk.name, err)
			}
			if !strings.Contains(clause, "pg_repack") {
				t.Fatalf("%s: %s.%s clause %q missing pg_repack", stage, chk.tbl, chk.name, clause)
			}
		}
	}
	verifyV119Schema("after v1.19.0 upgrade (72)")
	verifyV080Rows("after v1.19.0 upgrade (72)")
	verifyV090Rows("after v1.19.0 upgrade (72)")

	// Step 3v (v1.21.0): migrate up to 00073 (alert auto-forensics black box & cross-engine table workload attribution).
	if err := goose.UpTo(upgradeDB, ".", 73); err != nil {
		t.Fatalf("goose up to v1.21.0 (73): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 73)

	v121Tables := []string{
		"db_table_workload_snapshots",
		"db_table_workload_status",
		"incident_forensics_snapshots",
		"incident_forensics_capture_claims",
	}
	verifyV121Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v121Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.21.0 table %s to exist", stage, tbl)
			}
		}
		if !indexExists(t, upgradeDB, "incident_forensics_snapshots", "idx_ifs_reusable") {
			t.Fatalf("%s: expected incident_forensics_snapshots.idx_ifs_reusable to exist", stage)
		}
	}
	verifyV121Schema("after v1.21.0 upgrade (73)")
	verifyV080Rows("after v1.21.0 upgrade (73)")
	verifyV090Rows("after v1.21.0 upgrade (73)")

	// Step 3w (v1.22.0): migrate up to 00074 (cross-engine health profile, scoring policies & table lifecycle).
	if err := goose.UpTo(upgradeDB, ".", 74); err != nil {
		t.Fatalf("goose up to v1.22.0 (74): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 74)

	v122Tables := []string{
		"db_health_scoring_policies",
		"db_health_profile_snapshots",
		"db_table_size_snapshots",
		"db_table_schema_snapshots",
	}
	verifyV122Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v122Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.22.0 table %s to exist", stage, tbl)
			}
		}
		if !indexExists(t, upgradeDB, "db_table_schema_snapshots", "uk_db_tsc_res_gen_tbl_ver") {
			t.Fatalf("%s: expected db_table_schema_snapshots.uk_db_tsc_res_gen_tbl_ver to exist", stage)
		}
	}
	verifyV122Schema("after v1.22.0 upgrade (74)")
	verifyV080Rows("after v1.22.0 upgrade (74)")
	verifyV090Rows("after v1.22.0 upgrade (74)")

	// Step 3x (v1.23.0): migrate up to 00075 (3-second change pre-flight, multi-stage approval workflows & scheduled execution).
	if err := goose.UpTo(upgradeDB, ".", 75); err != nil {
		t.Fatalf("goose up to v1.23.0 (75): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 75)

	v123Tables := []string{
		"change_preflight_reports",
		"approval_workflow_policies",
		"approval_workflow_steps",
	}
	v123ChangeCols := []string{
		"scheduled_execute_at",
		"scheduled_window_id",
		"schedule_status",
		"schedule_status_reason",
		"scheduled_by_user_id",
		"scheduled_step_up_proof_ref",
		"scheduled_expected_plan_sha256",
		"scheduled_lease_token",
		"scheduled_lease_expires_at",
	}
	verifyV123Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v123Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.23.0 table %s to exist", stage, tbl)
			}
		}
		for _, col := range v123ChangeCols {
			if !columnExists(t, upgradeDB, "change_requests", col) {
				t.Fatalf("%s: expected change_requests.%s to exist", stage, col)
			}
		}
		if !indexExists(t, upgradeDB, "change_requests", "idx_cr_scheduled_due") {
			t.Fatalf("%s: expected change_requests.idx_cr_scheduled_due to exist", stage)
		}
		if !indexExists(t, upgradeDB, "approval_workflow_steps", "uk_aws_ticket_round_stage") {
			t.Fatalf("%s: expected approval_workflow_steps.uk_aws_ticket_round_stage to exist", stage)
		}
	}
	verifyV123Schema("after v1.23.0 upgrade (75)")
	verifyV080Rows("after v1.23.0 upgrade (75)")
	verifyV090Rows("after v1.23.0 upgrade (75)")

	// Step 3y (v1.24.0): migrate up to 00076 (cluster-wide maintenance lock, throttled archive & ghost orphan cleanup).
	if err := goose.UpTo(upgradeDB, ".", 76); err != nil {
		t.Fatalf("goose up to v1.24.0 (76): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 76)

	v124Tables := []string{
		"db_cluster_maintenance_locks",
	}
	verifyV124Schema := func(stage string) {
		t.Helper()
		for _, tbl := range v124Tables {
			if !tableExists(t, upgradeDB, tbl) {
				t.Fatalf("%s: expected v1.24.0 table %s to exist", stage, tbl)
			}
		}
		for _, idx := range []string{"uk_dcml_cluster_lock_key", "uk_dcml_holder_execution", "ix_dcml_state_acquired", "ix_dcml_holder_target"} {
			if !indexExists(t, upgradeDB, "db_cluster_maintenance_locks", idx) {
				t.Fatalf("%s: expected db_cluster_maintenance_locks.%s to exist", stage, idx)
			}
		}
		// Verify all 4 execution_mode CHECK constraints include throttled_archive & ghost_orphan_cleanup.
		for _, chk := range []string{"chk_csep_mode", "chk_cse_mode", "chk_srpst_exec_mode", "chk_srrt_exec_mode"} {
			var clause string
			if err := upgradeDB.QueryRow(`
				SELECT cc.CHECK_CLAUSE
				FROM information_schema.CHECK_CONSTRAINTS cc
				WHERE cc.CONSTRAINT_SCHEMA = DATABASE() AND cc.CONSTRAINT_NAME = ?
			`, chk).Scan(&clause); err != nil {
				t.Fatalf("%s: read check constraint %s: %v", stage, chk, err)
			}
			if !strings.Contains(clause, "throttled_archive") || !strings.Contains(clause, "ghost_orphan_cleanup") {
				t.Fatalf("%s: %s clause missing v1.24.0 modes: %s", stage, chk, clause)
			}
		}
	}
	verifyV124Schema("after v1.24.0 upgrade (76)")
	verifyV080Rows("after v1.24.0 upgrade (76)")
	verifyV090Rows("after v1.24.0 upgrade (76)")

	// Step 3z (v1.25.0): migrate up to 00077 (governed OOXML .xlsx data export format).
	if err := goose.UpTo(upgradeDB, ".", 77); err != nil {
		t.Fatalf("goose up to v1.25.0 (77): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)

	verifyV125Schema := func(stage string) {
		t.Helper()
		var clause string
		if err := upgradeDB.QueryRow(`
			SELECT cc.CHECK_CLAUSE
			FROM information_schema.CHECK_CONSTRAINTS cc
			WHERE cc.CONSTRAINT_SCHEMA = DATABASE() AND cc.CONSTRAINT_NAME = 'chk_data_exp_format'
		`).Scan(&clause); err != nil {
			t.Fatalf("%s: read check constraint chk_data_exp_format: %v", stage, err)
		}
		if !strings.Contains(clause, "xlsx") {
			t.Fatalf("%s: chk_data_exp_format clause missing xlsx: %s", stage, clause)
		}
	}
	verifyV125Schema("after v1.25.0 upgrade (77)")
	verifyV080Rows("after v1.25.0 upgrade (77)")
	verifyV090Rows("after v1.25.0 upgrade (77)")
	verifyDoctorOK("after v1.25.0 upgrade (77)")

	// Guarded Down refusal on 00077 -> 00076 when data_export_requests contains xlsx rows.
	var guardV125ResID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&guardV125ResID); err != nil {
		t.Fatalf("lookup resource for 00077 down guard: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO data_export_requests (
			target_resource_id, engine, database_name, schema_name, statement_text,
			statement_sha256, statement_preview, spec_sha256, format, max_rows,
			masking_mode, ttl_hours, max_downloads, reason, status, requester_user_id,
			created_at, updated_at
		) VALUES (?, 'mysql', 'shop_demo', '', 'SELECT id FROM orders', ?, 'SELECT id FROM orders', ?, 'xlsx', 100, 'redact_masked', 24, 1, 'v125 down guard check', 'pending_approval', ?, ?, ?)
	`, guardV125ResID, strings.Repeat("a", 64), strings.Repeat("b", 64), adminUserID, now, now); err != nil {
		t.Fatalf("seed xlsx export row for 00077 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 76); err == nil || !strings.Contains(err.Error(), "xlsx") {
		t.Fatalf("expected populated 00077 data_export_requests down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)
	if _, err := upgradeDB.Exec(`DELETE FROM data_export_requests WHERE format = 'xlsx'`); err != nil {
		t.Fatalf("clear v125 xlsx export row after guard check: %v", err)
	}

	// Clean Down 77 -> 76 -> 77 -> 76 before verifying 76 -> 75.
	if err := goose.DownTo(upgradeDB, ".", 76); err != nil {
		t.Fatalf("clean goose down 77 -> 76: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 76)
	var narrowedFormatClause string
	if err := upgradeDB.QueryRow(`
		SELECT cc.CHECK_CLAUSE
		FROM information_schema.CHECK_CONSTRAINTS cc
		WHERE cc.CONSTRAINT_SCHEMA = DATABASE() AND cc.CONSTRAINT_NAME = 'chk_data_exp_format'
	`).Scan(&narrowedFormatClause); err != nil {
		t.Fatalf("read chk_data_exp_format after DownTo(76): %v", err)
	}
	if strings.Contains(narrowedFormatClause, "xlsx") {
		t.Fatalf("chk_data_exp_format must not include xlsx after DownTo(76): %s", narrowedFormatClause)
	}
	if err := goose.UpTo(upgradeDB, ".", 77); err != nil {
		t.Fatalf("goose re-up 76 -> 77: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)
	verifyV125Schema("after re-up 76 -> 77")
	if err := goose.DownTo(upgradeDB, ".", 76); err != nil {
		t.Fatalf("clean goose down 77 -> 76 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 76)

	// Guarded Down refusal on 00076 -> 00075 when db_ddl_runners authorizes v1.24.0 modes.
	if _, err := upgradeDB.Exec(`
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			pinned_image_digest, status, version, created_by_user_id, created_at, updated_at
		) VALUES ('v124-guard-runner', 'rk_v124_guard', ?, '[]', '["throttled_archive"]', '', 'active', 1, ?, ?, ?)
	`, strings.Repeat("e", 64), adminUserID, now, now); err != nil {
		t.Fatalf("seed throttled_archive runner for 00076 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 75); err == nil || !strings.Contains(err.Error(), "db_ddl_runners") {
		t.Fatalf("expected populated 00076 db_ddl_runners down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 76)
	if _, err := upgradeDB.Exec(`DELETE FROM db_ddl_runners WHERE runner_key = 'rk_v124_guard'`); err != nil {
		t.Fatalf("clear v124 runner after guard check: %v", err)
	}

	// Clean Down 76 -> 75 -> 76 -> 75 before verifying 75 -> 74.
	if err := goose.DownTo(upgradeDB, ".", 75); err != nil {
		t.Fatalf("clean goose down 76 -> 75: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 75)
	for _, tbl := range v124Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(75)", tbl)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 76); err != nil {
		t.Fatalf("goose re-up 75 -> 76: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 76)
	verifyV124Schema("after re-up 75 -> 76")
	if err := goose.DownTo(upgradeDB, ".", 75); err != nil {
		t.Fatalf("clean goose down 76 -> 75 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 75)

	// Guarded Down refusal on 00075 -> 00074 when approval_workflow_policies or scheduled changes contain data.
	if _, err := upgradeDB.Exec(`
		INSERT INTO approval_workflow_policies (
			name, description, ticket_kind, enabled, priority, auto_approve, stages_json, version, created_by_user_id, created_at, updated_at
		) VALUES ('v123-guard-policy', '', 'change_request', 1, 100, 0, JSON_ARRAY(JSON_OBJECT('stageOrder', 1, 'label', 'Admin', 'approverKind', 'admin')), 1, ?, ?, ?)
	`, adminUserID, now, now); err != nil {
		t.Fatalf("seed approval_workflow_policies for 00075 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 74); err == nil || !strings.Contains(err.Error(), "approval_workflow_policies") {
		t.Fatalf("expected populated 00075 approval_workflow_policies down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 75)
	if _, err := upgradeDB.Exec(`DELETE FROM approval_workflow_policies WHERE name = 'v123-guard-policy'`); err != nil {
		t.Fatalf("clear approval_workflow_policies after guard check: %v", err)
	}

	// Clean Down 75 -> 74 -> 75 -> 74 before verifying 74 -> 73.
	if err := goose.DownTo(upgradeDB, ".", 74); err != nil {
		t.Fatalf("clean goose down 75 -> 74: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 74)
	for _, tbl := range v123Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(74)", tbl)
		}
	}
	for _, col := range v123ChangeCols {
		if columnExists(t, upgradeDB, "change_requests", col) {
			t.Fatalf("change_requests.%s must be dropped on DownTo(74)", col)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 75); err != nil {
		t.Fatalf("goose re-up 74 -> 75: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 75)
	verifyV123Schema("after re-up 74 -> 75")
	if err := goose.DownTo(upgradeDB, ".", 74); err != nil {
		t.Fatalf("clean goose down 75 -> 74 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 74)

	// Clean Down 74 -> 73 -> 74 -> 73 before verifying 73 -> 72.
	if err := goose.DownTo(upgradeDB, ".", 73); err != nil {
		t.Fatalf("clean goose down 74 -> 73: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 73)
	for _, tbl := range v122Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(73)", tbl)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 74); err != nil {
		t.Fatalf("goose re-up 73 -> 74: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 74)
	verifyV122Schema("after re-up 73 -> 74")
	if err := goose.DownTo(upgradeDB, ".", 73); err != nil {
		t.Fatalf("clean goose down 74 -> 73 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 73)

	// Clean Down 73 -> 72 -> 73 -> 72 before verifying guarded Down on 00072 -> 00071.
	if err := goose.DownTo(upgradeDB, ".", 72); err != nil {
		t.Fatalf("clean goose down 73 -> 72: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 72)
	for _, tbl := range v121Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(72)", tbl)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 73); err != nil {
		t.Fatalf("goose re-up 72 -> 73: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 73)
	verifyV121Schema("after re-up 72 -> 73")
	if err := goose.DownTo(upgradeDB, ".", 72); err != nil {
		t.Fatalf("clean goose down 73 -> 72 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 72)

	// Guarded Down refusal on 00072 -> 00071 when pg_repack runners exist.
	if _, err := upgradeDB.Exec(`
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			pinned_image_digest, status, version, created_by_user_id, created_at, updated_at
		) VALUES ('v119-guard-runner', 'rk_v119_guard', ?, '[]', '["pg_repack"]', '', 'active', 1, ?, ?, ?)
	`, strings.Repeat("f", 64), adminUserID, now, now); err != nil {
		t.Fatalf("seed pg_repack runner for 00072 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 71); err == nil || !strings.Contains(err.Error(), "pg_repack") {
		t.Fatalf("expected populated 00072 down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 72)
	if _, err := upgradeDB.Exec(`DELETE FROM db_ddl_runners WHERE runner_key = 'rk_v119_guard'`); err != nil {
		t.Fatalf("clear pg_repack runner after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 71); err != nil {
		t.Fatalf("clean goose down 72 -> 71: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)
	if err := goose.UpTo(upgradeDB, ".", 72); err != nil {
		t.Fatalf("goose re-up 71 -> 72: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 72)
	verifyV119Schema("after re-up 71 -> 72")
	if err := goose.DownTo(upgradeDB, ".", 71); err != nil {
		t.Fatalf("clean goose down 72 -> 71 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)

	// Guarded Down refusal on 00071 -> 00070 when db_health_digest jobs or runs exist.
	resGuardJob, err := upgradeDB.Exec(`
		INSERT INTO ops_scheduled_jobs (
			name, description, job_kind, cron_expr, timezone, enabled, is_global,
			config_json, status, next_run_at, claimable_at, created_by_user_id, created_at, updated_at
		) VALUES ('v118-guard-digest', '', 'db_health_digest', '0 8 * * *', 'UTC', 1, 1,
		          '{"lookbackHours":24,"topLimit":5}', 'idle', ?, ?, ?, ?, ?)
	`, now.Add(time.Hour), now.Add(time.Hour), adminUserID, now, now)
	if err != nil {
		t.Fatalf("seed db_health_digest job for 00071 down guard: %v", err)
	}
	guardDigestJobID, _ := resGuardJob.LastInsertId()
	if _, err := upgradeDB.Exec(`
		INSERT INTO ops_scheduled_job_runs (
			job_id, job_kind, trigger_source, replica_id, status, started_at, completed_at, duration_ms
		) VALUES (?, 'db_health_digest', 'schedule', 'upgrade-replica', 'succeeded', ?, ?, 12)
	`, guardDigestJobID, now, now); err != nil {
		t.Fatalf("seed db_health_digest run for 00071 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 70); err == nil || !strings.Contains(err.Error(), "db_health_digest") {
		t.Fatalf("expected populated 00071 runs down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)
	if _, err := upgradeDB.Exec(`DELETE FROM ops_scheduled_job_runs WHERE job_kind = 'db_health_digest'`); err != nil {
		t.Fatalf("clear db_health_digest runs after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 70); err == nil || !strings.Contains(err.Error(), "db_health_digest") {
		t.Fatalf("expected populated 00071 jobs down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)
	if _, err := upgradeDB.Exec(`DELETE FROM ops_scheduled_jobs WHERE job_kind = 'db_health_digest'`); err != nil {
		t.Fatalf("clear db_health_digest jobs after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 70); err != nil {
		t.Fatalf("clean goose down 71 -> 70: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 70)
	if err := goose.UpTo(upgradeDB, ".", 71); err != nil {
		t.Fatalf("goose re-up 70 -> 71: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 71)
	verifyV118Schema("after re-up 70 -> 71")
	if err := goose.DownTo(upgradeDB, ".", 70); err != nil {
		t.Fatalf("clean goose down 71 -> 70 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 70)

	// Guarded Down refusal on 00070 -> 00069 when disclosure_reveal rows exist.
	var guardV117ResID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&guardV117ResID); err != nil {
		t.Fatalf("lookup resource for 00070 down guard: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO query_access_requests (
			kind, target_resource_id, database_name, schema_name, object_name, column_name,
			requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at
		) VALUES ('disclosure_reveal', ?, 'shop_demo', '', 'customers', 'email', ?, 'guard test', 15, 'pending', ?, ?)
	`, guardV117ResID, adminUserID, now, now); err != nil {
		t.Fatalf("seed disclosure_reveal for 00070 down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 69); err == nil || !strings.Contains(err.Error(), "disclosure_reveal") {
		t.Fatalf("expected populated 00070 down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 70)
	if _, err := upgradeDB.Exec(`DELETE FROM query_access_requests WHERE kind = 'disclosure_reveal'`); err != nil {
		t.Fatalf("clear disclosure_reveal after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 69); err != nil {
		t.Fatalf("clean goose down 70 -> 69: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)
	for _, col := range []string{"schema_name", "object_name", "column_name"} {
		if columnExists(t, upgradeDB, "query_access_requests", col) {
			t.Fatalf("query_access_requests.%s must be dropped on DownTo(69)", col)
		}
	}
	if indexExists(t, upgradeDB, "query_access_requests", "idx_qar_reveal_active") {
		t.Fatal("query_access_requests.idx_qar_reveal_active must be dropped on DownTo(69)")
	}
	if err := goose.UpTo(upgradeDB, ".", 70); err != nil {
		t.Fatalf("goose re-up 69 -> 70: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 70)
	verifyV117Schema("after re-up 69 -> 70")
	if err := goose.DownTo(upgradeDB, ".", 69); err != nil {
		t.Fatalf("clean goose down 70 -> 69 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)

	// Guarded Down refusal on 00069 -> 00068 when schema_catalog_notes or user_favorite_tables rows exist.
	var guardV115ResID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&guardV115ResID); err != nil {
		t.Fatalf("lookup resource for 00069 down guard: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO schema_catalog_notes (resource_id, database_name, schema_name, table_name, column_name, business_note, tags_json, updated_by_user_id)
		VALUES (?, 'shop_demo', '', 'orders', 'status', '0=pending, 1=paid', '["core"]', ?)
	`, guardV115ResID, adminUserID); err != nil {
		t.Fatalf("seed schema_catalog_notes for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 68); err == nil || !strings.Contains(err.Error(), "schema_catalog_notes") {
		t.Fatalf("expected populated 00069 schema_catalog_notes down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)
	if _, err := upgradeDB.Exec(`DELETE FROM schema_catalog_notes`); err != nil {
		t.Fatalf("clear schema_catalog_notes after guard check: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO user_favorite_tables (user_id, resource_id, database_name, schema_name, table_name)
		VALUES (?, ?, 'shop_demo', '', 'orders')
	`, adminUserID, guardV115ResID); err != nil {
		t.Fatalf("seed user_favorite_tables for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 68); err == nil || !strings.Contains(err.Error(), "user_favorite_tables") {
		t.Fatalf("expected populated 00069 user_favorite_tables down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)
	if _, err := upgradeDB.Exec(`DELETE FROM user_favorite_tables`); err != nil {
		t.Fatalf("clear user_favorite_tables after guard check: %v", err)
	}

	// Clean Down 00069 -> 00068 and re-up 68 -> 69 -> 68.
	if err := goose.DownTo(upgradeDB, ".", 68); err != nil {
		t.Fatalf("clean goose down 69 -> 68: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 68)
	for _, tbl := range v115Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(68)", tbl)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 69); err != nil {
		t.Fatalf("goose re-up 68 -> 69: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 69)
	verifyV115Schema("after re-up 68 -> 69")
	if err := goose.DownTo(upgradeDB, ".", 68); err != nil {
		t.Fatalf("clean goose down 69 -> 68 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 68)

	// Guarded Down refusal on 00068 -> 00067 when policy override rows exist.
	if _, err := upgradeDB.Exec(`
		INSERT INTO sql_audit_rule_policies (environment_id, rule_code, enabled, severity, threshold_int, updated_by_user_id)
		VALUES (0, 'DDL_REQUIRE_PRIMARY_KEY', 1, 'critical', NULL, ?)
	`, adminUserID); err != nil {
		t.Fatalf("seed sql_audit_rule_policies for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 67); err == nil || !strings.Contains(err.Error(), "sql_audit_rule_policies") {
		t.Fatalf("expected populated 00068 down guard failure, got: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 68)
	if _, err := upgradeDB.Exec(`DELETE FROM sql_audit_rule_policies`); err != nil {
		t.Fatalf("clear sql_audit_rule_policies after guard check: %v", err)
	}

	// Clean Down 00068 -> 00067 and re-up 67 -> 68 -> 67.
	if err := goose.DownTo(upgradeDB, ".", 67); err != nil {
		t.Fatalf("clean goose down 68 -> 67: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 67)
	for _, tbl := range v114Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(67)", tbl)
		}
	}
	if err := goose.UpTo(upgradeDB, ".", 68); err != nil {
		t.Fatalf("goose re-up 67 -> 68: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 68)
	verifyV114Schema("after re-up 67 -> 68")
	if err := goose.DownTo(upgradeDB, ".", 67); err != nil {
		t.Fatalf("clean goose down 68 -> 67 (second pass): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 67)

	// Clean Down 00067 -> 00066.
	if err := goose.DownTo(upgradeDB, ".", 66); err != nil {
		t.Fatalf("clean goose down 67 -> 66: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 66)
	if columnExists(t, upgradeDB, "users", "avatar_key") {
		t.Fatal("users.avatar_key must be dropped on DownTo(66)")
	}
	for _, tbl := range v113Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(66)", tbl)
		}
	}

	// Guarded Down refusal on 00066 -> 00065.
	var guardResID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&guardResID); err != nil {
		t.Fatalf("lookup resource for 00066 down guard: %v", err)
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO data_export_requests (
			target_resource_id, engine, database_name, schema_name,
			statement_text, statement_sha256, statement_preview, spec_sha256,
			format, max_rows, masking_mode, ttl_hours, max_downloads, reason,
			status, requester_user_id, version, created_at, updated_at
		) VALUES (?, 'mysql', 'orders', '', 'SELECT 1', REPEAT('a', 64), 'SELECT 1', REPEAT('b', 64),
			'csv', 100, 'redact_masked', 24, 1, 'upgrade down guard test', 'pending_approval', ?, 1, ?, ?)
	`, guardResID, adminUserID, now, now); err != nil {
		t.Fatalf("seed data_export_requests for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 65); err == nil || !strings.Contains(err.Error(), "data_export_requests") {
		t.Fatalf("expected DownTo(65) blocked by guard_v112_down for data_export_requests, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM data_export_requests`); err != nil {
		t.Fatalf("cleanup data_export_requests after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 65); err != nil {
		t.Fatalf("clean goose down 66 -> 65: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 65)
	for _, tbl := range v112Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(65)", tbl)
		}
	}

	// Guarded Down refusal on 00065 -> 00064 -> 00065.
	if _, err := upgradeDB.Exec(`
		INSERT INTO db_slow_query_snapshots (
			resource_id, target_generation, engine, captured_at, schema_name, digest, digest_text,
			count_star, total_latency_ms, avg_latency_ms, max_latency_ms
		) VALUES (?, 1, 'mysql', ?, 'orders', 'abcd1234', 'SELECT * FROM orders WHERE id = ?', 10, 120.50, 12.05, 40.00)
	`, guardResID, now); err != nil {
		t.Fatalf("seed db_slow_query_snapshots for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 64); err == nil || !strings.Contains(err.Error(), "db_slow_query_snapshots") {
		t.Fatalf("expected DownTo(64) blocked by guard_v111_down for db_slow_query_snapshots, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM db_slow_query_snapshots`); err != nil {
		t.Fatalf("cleanup db_slow_query_snapshots after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 64); err != nil {
		t.Fatalf("clean goose down 65 -> 64: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 64)
	for _, tbl := range v111Wave2Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(64)", tbl)
		}
	}

	// Guarded Down refusal on 00064 -> 00063 -> 00064.
	var guardTeamID uint64
	if err := upgradeDB.QueryRow(`SELECT id FROM teams ORDER BY id ASC LIMIT 1`).Scan(&guardTeamID); err != nil {
		res, iErr := upgradeDB.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('upgrade-v110-team', 'Upgrade V110 Team', '', ?, ?)`, now, now)
		if iErr != nil {
			t.Fatalf("seed team for 00064 down guard: %v", iErr)
		}
		tid, _ := res.LastInsertId()
		guardTeamID = uint64(tid)
		t.Cleanup(func() { _, _ = upgradeDB.Exec(`DELETE FROM teams WHERE id = ?`, guardTeamID) })
	}
	if _, err := upgradeDB.Exec(`
		INSERT INTO sql_rollout_pipelines (
			name, description, owning_team_id, enabled, version, created_by_user_id, created_at, updated_at
		) VALUES ('upgrade-guard-pipeline', '', ?, 1, 1, ?, ?, ?)
	`, guardTeamID, adminUserID, now, now); err != nil {
		t.Fatalf("seed sql_rollout_pipelines for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 63); err == nil || !strings.Contains(err.Error(), "sql_rollout_pipelines") {
		t.Fatalf("expected DownTo(63) blocked by guard_v110_down for sql_rollout_pipelines, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM sql_rollout_pipelines`); err != nil {
		t.Fatalf("cleanup sql_rollout_pipelines after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 63); err != nil {
		t.Fatalf("clean goose down 64 -> 63: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 63)
	for _, tbl := range v110Wave2Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(63)", tbl)
		}
	}

	// Guarded Down refusal on 00063 -> 00062 -> 00063.
	if _, err := upgradeDB.Exec(`
		INSERT INTO db_ddl_runners (
			name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json,
			status, version, created_by_user_id, created_at, updated_at
		) VALUES ('upgrade-guard-runner', 'rn_0123456789abcdef', REPEAT('a', 64), JSON_ARRAY(), JSON_ARRAY('mysql_ghost'), 'active', 1, ?, ?, ?)
	`, adminUserID, now, now); err != nil {
		t.Fatalf("seed db_ddl_runners for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 62); err == nil || !strings.Contains(err.Error(), "db_ddl_runners") {
		t.Fatalf("expected DownTo(62) blocked by guard_v190_sql_exec_down for db_ddl_runners, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM db_ddl_runners`); err != nil {
		t.Fatalf("cleanup db_ddl_runners after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 62); err != nil {
		t.Fatalf("clean goose down 63 -> 62: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 62)
	for _, tbl := range v190Wave1Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(62)", tbl)
		}
	}

	// Step 3j (Guarded Down refusal on 00062 -> 00061 -> 00062 and 00061): confirm guards refuse rollback with data.
	if _, err := upgradeDB.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('upgrade-guard-diag', 'mysql', 'diagnostic_ro', '0123456789abcdef0123456789abcdef', 'cv1.k1.stub', 'k1', 1, ?, ?, ?, ?)
	`, adminUserID, now, now, now); err != nil {
		t.Fatalf("seed db_diagnostic_credentials for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 61); err == nil || !strings.Contains(err.Error(), "db_diagnostic_credentials") {
		t.Fatalf("expected DownTo(61) blocked by guard_v180_db_diag_down for db_diagnostic_credentials, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM db_diagnostic_credentials`); err != nil {
		t.Fatalf("cleanup db_diagnostic_credentials after guard check: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 61); err != nil {
		t.Fatalf("clean goose down 62 -> 61: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 61)
	for _, tbl := range v180Wave1Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(61)", tbl)
		}
	}

	if _, err := upgradeDB.Exec(`
		INSERT INTO team_sql_snippets (
			name, description, engine_type, statement, tags_json, is_global,
			version, created_by_user_id, created_at, updated_at
		) VALUES ('upgrade-guard-snippet', 'guard check', 'mysql', 'SELECT 1', JSON_ARRAY('ops'), 1, 1, ?, ?, ?)
	`, adminUserID, now, now); err != nil {
		t.Fatalf("seed team_sql_snippets for down guard: %v", err)
	}
	if err := goose.DownTo(upgradeDB, ".", 60); err == nil || !strings.Contains(err.Error(), "team_sql_snippets") {
		t.Fatalf("expected DownTo(60) blocked by guard_v170_phase3_down for team_sql_snippets, got %v", err)
	}
	if _, err := upgradeDB.Exec(`DELETE FROM team_sql_snippets`); err != nil {
		t.Fatalf("cleanup team_sql_snippets after guard check: %v", err)
	}

	// Step 4 (Rollback 61 -> 60 -> 61 and 61 -> 59 -> 61): prove clean rollback with zero seeded rows.
	if err := goose.DownTo(upgradeDB, ".", 60); err != nil {
		t.Fatalf("goose down 61 -> 60: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 60)
	for _, tbl := range v170Phase3Tables {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(60)", tbl)
		}
	}
	if columnExists(t, upgradeDB, "change_requests", "approved_sql_precheck_id") {
		t.Fatal("change_requests.approved_sql_precheck_id must be dropped on DownTo(60)")
	}
	if indexExists(t, upgradeDB, "change_requests", "idx_cr_approved_sql_precheck") {
		t.Fatal("change_requests.idx_cr_approved_sql_precheck must be dropped on DownTo(60)")
	}
	if err := goose.UpTo(upgradeDB, ".", 61); err != nil {
		t.Fatalf("goose re-up 60 -> 61: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 61)
	verifyV170Phase3Schema("after re-up 60 -> 61")

	if err := goose.DownTo(upgradeDB, ".", 59); err != nil {
		t.Fatalf("goose down 61 -> 59: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 59)
	for _, tbl := range append(append([]string{}, v170Phase3Tables...), v160Phase2Tables...) {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(59)", tbl)
		}
	}
	for _, idx := range v160Phase2Indexes {
		if indexExists(t, upgradeDB, idx.table, idx.name) {
			t.Fatalf("index %s.%s must be dropped on DownTo(59)", idx.table, idx.name)
		}
	}
	if columnExists(t, upgradeDB, "resource_probe_configs", "target_host") {
		t.Fatal("resource_probe_configs.target_host must be dropped on DownTo(59)")
	}
	if columnExists(t, upgradeDB, "incidents", "open_internal_group_key") {
		t.Fatal("incidents.open_internal_group_key must be dropped on DownTo(59)")
	}
	if indexExists(t, upgradeDB, "incidents", "uk_incidents_open_internal_group") {
		t.Fatal("incidents.uk_incidents_open_internal_group must be dropped on DownTo(59)")
	}
	if err := goose.UpTo(upgradeDB, ".", 61); err != nil {
		t.Fatalf("goose re-up 59 -> 61: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 61)
	verifyV160Phase2Schema("after re-up 59 -> 61")
	verifyV170Phase3Schema("after re-up 59 -> 61")

	// Step 4a (Rollback 61 -> 54 & Re-up 54 -> 61): verify v1.7.0..v1.3.0 rollback to v1.2.0 leaves v1.2.0 intact.
	if err := goose.DownTo(upgradeDB, ".", 54); err != nil {
		t.Fatalf("goose down 61 -> 54: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 54)
	for _, tbl := range append(append(append(append(append(append(append([]string{}, v170Phase3Tables...), v160Phase2Tables...), v150Wave1Tables...), v140Wave2Tables...), v140Wave1Tables...), v130Wave2Tables...), v130Wave1Tables...) {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(54)", tbl)
		}
	}
	for _, idx := range append(append(append([]struct{ table, name string }{}, v130Wave2Indexes...), v150Wave1Indexes[:2]...), v160Phase2Indexes...) {
		if indexExists(t, upgradeDB, idx.table, idx.name) {
			t.Fatalf("index %s.%s must be dropped on DownTo(54)", idx.table, idx.name)
		}
	}
	verifyV120Schema("after rollback 61 -> 54")
	verifyV080Rows("after rollback 61 -> 54")
	verifyV090Rows("after rollback 61 -> 54")

	if err := goose.UpTo(upgradeDB, ".", 77); err != nil {
		t.Fatalf("goose re-up 54 -> 77: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)
	verifyV130Wave1Schema("after re-up 54 -> 77")
	verifyV130Wave2Schema("after re-up 54 -> 77")
	verifyV140Wave1Schema("after re-up 54 -> 77")
	verifyV140Wave2Schema("after re-up 54 -> 77")
	verifyV150Wave1Schema("after re-up 54 -> 77")
	verifyV160Phase2Schema("after re-up 54 -> 77")
	verifyV170Phase3Schema("after re-up 54 -> 77")
	verifyV180Wave1Schema("after re-up 54 -> 77")
	verifyV190Wave1Schema("after re-up 54 -> 77")
	verifyV110Wave2Schema("after re-up 54 -> 77")
	verifyV111Wave2Schema("after re-up 54 -> 77")
	verifyV112Schema("after re-up 54 -> 77")
	verifyV113Schema("after re-up 54 -> 77")
	verifyV114Schema("after re-up 54 -> 77")
	verifyV115Schema("after re-up 54 -> 77")
	verifyV117Schema("after re-up 54 -> 77")
	verifyV118Schema("after re-up 54 -> 77")
	verifyV119Schema("after re-up 54 -> 77")
	verifyV121Schema("after re-up 54 -> 77")
	verifyV122Schema("after re-up 54 -> 77")
	verifyV123Schema("after re-up 54 -> 77")
	verifyV124Schema("after re-up 54 -> 77")
	verifyV125Schema("after re-up 54 -> 77")
	verifyDoctorOK("after re-up 54 -> 77")

	// Step 4b (Rollback 77 -> 52 & Re-up 52 -> 77): verify v1.25.0..v1.2.0 rollback to v1.1.0 leaves v1.1.0 intact.
	if err := goose.DownTo(upgradeDB, ".", 52); err != nil {
		t.Fatalf("goose down 77 -> 52: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 52)
	for _, tbl := range append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append(append([]string{}, v124Tables...), v123Tables...), v122Tables...), v121Tables...), v115Tables...), v114Tables...), v113Tables...), v112Tables...), v111Wave2Tables...), v110Wave2Tables...), v190Wave1Tables...), v180Wave1Tables...), v170Phase3Tables...), v160Phase2Tables...), v150Wave1Tables...), v140Wave2Tables...), v140Wave1Tables...), v130Wave2Tables...), v130Wave1Tables...), v120AllTables...) {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(52)", tbl)
		}
	}
	verifyV110Schema("after rollback 77 -> 52")
	verifyV080Rows("after rollback 77 -> 52")
	verifyV090Rows("after rollback 77 -> 52")

	if err := goose.UpTo(upgradeDB, ".", 77); err != nil {
		t.Fatalf("goose re-up 52 -> 77: %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)
	verifyV120Schema("after re-up 52 -> 77")
	verifyV130Wave1Schema("after re-up 52 -> 77")
	verifyV130Wave2Schema("after re-up 52 -> 77")
	verifyV140Wave1Schema("after re-up 52 -> 77")
	verifyV140Wave2Schema("after re-up 52 -> 77")
	verifyV150Wave1Schema("after re-up 52 -> 77")
	verifyV160Phase2Schema("after re-up 52 -> 77")
	verifyV170Phase3Schema("after re-up 52 -> 77")
	verifyV180Wave1Schema("after re-up 52 -> 77")
	verifyV190Wave1Schema("after re-up 52 -> 77")
	verifyV110Wave2Schema("after re-up 52 -> 77")
	verifyV111Wave2Schema("after re-up 52 -> 77")
	verifyV112Schema("after re-up 52 -> 77")
	verifyV113Schema("after re-up 52 -> 77")
	verifyV114Schema("after re-up 52 -> 77")
	verifyV115Schema("after re-up 52 -> 77")
	verifyV117Schema("after re-up 52 -> 77")
	verifyV118Schema("after re-up 52 -> 77")
	verifyV119Schema("after re-up 52 -> 77")
	verifyV121Schema("after re-up 52 -> 77")
	verifyV122Schema("after re-up 52 -> 77")
	verifyV123Schema("after re-up 52 -> 77")
	verifyV124Schema("after re-up 52 -> 77")
	verifyV125Schema("after re-up 52 -> 77")
	verifyDoctorOK("after re-up 52 -> 77")

	// Step 4c (Rollback 77 -> 50 & Re-up 50 -> 77): verify full rollback to v1.0.0 and clean re-up to 77.
	if err := goose.DownTo(upgradeDB, ".", 50); err != nil {
		t.Fatalf("goose down to v1.0.0 (50): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 50)
	allDropped := append([]string{"workbook_engine_configs", "teams", "team_members", "team_scopes", "security_policies"}, v120AllTables...)
	allDropped = append(allDropped, v130Wave1Tables...)
	allDropped = append(allDropped, v130Wave2Tables...)
	allDropped = append(allDropped, v140Wave1Tables...)
	allDropped = append(allDropped, v140Wave2Tables...)
	allDropped = append(allDropped, v150Wave1Tables...)
	allDropped = append(allDropped, v160Phase2Tables...)
	allDropped = append(allDropped, v170Phase3Tables...)
	allDropped = append(allDropped, v180Wave1Tables...)
	allDropped = append(allDropped, v190Wave1Tables...)
	allDropped = append(allDropped, v110Wave2Tables...)
	allDropped = append(allDropped, v111Wave2Tables...)
	allDropped = append(allDropped, v112Tables...)
	allDropped = append(allDropped, v113Tables...)
	allDropped = append(allDropped, v114Tables...)
	allDropped = append(allDropped, v115Tables...)
	allDropped = append(allDropped, v121Tables...)
	allDropped = append(allDropped, v122Tables...)
	allDropped = append(allDropped, v123Tables...)
	allDropped = append(allDropped, v124Tables...)
	for _, tbl := range allDropped {
		if tableExists(t, upgradeDB, tbl) {
			t.Fatalf("table %s must be dropped on DownTo(50)", tbl)
		}
	}
	if !tableExists(t, upgradeDB, "user_mfa_recovery_codes") || !tableExists(t, upgradeDB, "auth_login_rate_limits") {
		t.Fatal("v1.0.0 tables must remain intact after rollback 77 -> 50")
	}
	verifyV080Rows("after rollback 77 -> 50")
	verifyV090Rows("after rollback 77 -> 50")

	if err := goose.Up(upgradeDB, "."); err != nil {
		t.Fatalf("goose re-up to latest (77): %v", err)
	}
	assertUpgradeSchemaVersion(t, upgradeDB, 77)
	verifyV110Schema("after re-up 50 -> 77")
	verifyV120Schema("after re-up 50 -> 77")
	verifyV130Wave1Schema("after re-up 50 -> 77")
	verifyV130Wave2Schema("after re-up 50 -> 77")
	verifyV140Wave1Schema("after re-up 50 -> 77")
	verifyV140Wave2Schema("after re-up 50 -> 77")
	verifyV150Wave1Schema("after re-up 50 -> 77")
	verifyV160Phase2Schema("after re-up 50 -> 77")
	verifyV170Phase3Schema("after re-up 50 -> 77")
	verifyV180Wave1Schema("after re-up 50 -> 77")
	verifyV190Wave1Schema("after re-up 50 -> 77")
	verifyV110Wave2Schema("after re-up 50 -> 77")
	verifyV111Wave2Schema("after re-up 50 -> 77")
	verifyV112Schema("after re-up 50 -> 77")
	verifyV113Schema("after re-up 50 -> 77")
	verifyV114Schema("after re-up 50 -> 77")
	verifyV115Schema("after re-up 50 -> 77")
	verifyV117Schema("after re-up 50 -> 77")
	verifyV118Schema("after re-up 50 -> 77")
	verifyV119Schema("after re-up 50 -> 77")
	verifyV121Schema("after re-up 50 -> 77")
	verifyV122Schema("after re-up 50 -> 77")
	verifyV123Schema("after re-up 50 -> 77")
	verifyV124Schema("after re-up 50 -> 77")
	verifyV125Schema("after re-up 50 -> 77")
	verifyV080Rows("after re-up 50 -> 77")
	verifyV090Rows("after re-up 50 -> 77")
	verifyDoctorOK("after re-up 50 -> 77")
}
