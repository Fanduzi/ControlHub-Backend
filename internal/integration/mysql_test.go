//go:build integration

// Package integration provides real-MySQL schema proofs for goose migrations.
package integration

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/fan/controlhub/migrations"
)

func TestGooseCleanMigration(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// Verify seed patch truth remains visible after all migrations using business keys.
	assertResourceDisplayNameByName(t, db,
		"payment-mysql-replica-01-prod",
		"Payment MySQL Replica 01",
	)
	assertResourceDisplayNameByName(t, db,
		"notification-service-prod",
		"Notification Delivery Service",
	)
	assertResourceExistsByName(t, db, "payment-proxysql-02-prod")
	assertRelationExistsByBusinessKeys(t, db, "payment-proxysql-02-prod", "payment-mysql-cluster-prod", "fronts")
	assertRelationExistsByBusinessKeys(t, db, "payment-mysql-primary-prod", "payment-mysql-replica-01-prod", "replicates_to")
}

func TestSchemaUsesBigintPrimaryKeysWithoutForeignKeys(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	expectedUnsignedBigintIDs := map[string][]string{
		"roles":                            {"id"},
		"users":                            {"id", "role_id", "authorization_version"},
		"environments":                     {"id"},
		"owners":                           {"id"},
		"resources":                        {"id", "environment_id", "owner_id", "archived_by"},
		"resource_aliases":                 {"id", "resource_id", "environment_id"},
		"resource_external_identifiers":    {"id", "resource_id"},
		"resource_relations":               {"id", "from_resource_id", "to_resource_id"},
		"query_saved_statements":           {"id", "target_resource_id", "owner_user_id"},
		"query_saved_statement_parameters": {"id", "statement_id"},
		"named_inventory_views":            {"id", "owner_user_id"},
		"machine_principals":               {"id", "created_by_user_id"},
		"machine_principal_credentials":    {"id", "machine_principal_id", "created_by_user_id", "rotated_from_credential_id"},
		"collector_scan_ledger":            {"id", "machine_principal_id"},
		"query_executions":                 {"id", "target_resource_id", "actor_user_id", "actor_machine_principal_id"},
		"query_access_requests":            {"id", "target_resource_id", "requester_user_id", "reviewer_user_id"},
		"governance_webhooks":              {"id", "created_by_user_id", "team_id"},
		"governance_webhook_deliveries":    {"id", "webhook_id", "replayed_from_id", "outbox_event_id"},
		"ops_event_outbox":                 {"id", "aggregate_id", "aggregate_version", "team_id"},
		"ops_event_deliveries":             {"id", "outbox_id", "webhook_id"},
		"alert_integrations":               {"id", "allowed_environment_id", "allowed_owner_id", "default_environment_id", "default_team_id", "created_by_user_id", "updated_by_user_id"},
		"alert_silences":                   {"id", "scope_environment_id", "scope_owner_id", "team_id", "resource_id", "created_by_user_id", "approved_by_user_id", "expired_by_user_id"},
		"incidents":                        {"id", "integration_id", "resource_id", "scope_environment_id", "scope_owner_id", "owning_team_id", "assignee_user_id", "suppressed_by_id"},
		"alerts":                           {"id", "integration_id", "resource_id", "scope_environment_id", "scope_owner_id", "owning_team_id", "incident_id", "suppressed_by_id"},
		"incident_timeline_events":         {"id", "incident_id", "actor_user_id"},
		"incident_links":                   {"id", "incident_id", "target_id", "created_by_user_id"},
		"oncall_schedules":                 {"id", "team_id", "created_by"},
		"oncall_rotation_members":          {"id", "schedule_id", "user_id"},
		"oncall_overrides":                 {"id", "schedule_id", "user_id", "created_by"},
		"escalation_policies":              {"id", "team_id", "fallback_webhook_id", "created_by"},
		"escalation_steps":                 {"id", "policy_id", "target_id"},
		"query_credential_secrets":         {"id", "updated_by_user_id"},
		"user_mfa_recovery_codes":          {"id", "user_id"},
		"audit_events":                     {"id", "actor_user_id", "actor_machine_principal_id", "target_resource_id"},
		"incident_postmortem_drafts":       {"id", "incident_id", "owner_user_id", "actor_machine_principal_id"},
		"service_slos":                     {"id", "resource_id", "version", "created_by_user_id", "updated_by_user_id"},
		"compliance_evidence_exports":      {"id", "exported_by_user_id", "total_rows", "archive_bytes"},
		"ops_scheduled_jobs":               {"id", "scope_environment_id", "scope_owner_id", "owning_team_id", "pending_trigger_by_user_id", "last_run_id", "version", "created_by_user_id", "updated_by_user_id"},
		"ops_scheduled_job_runs":           {"id", "job_id", "triggered_by_user_id"},
		"expiry_alert_dispatches":          {"id", "item_id", "linked_incident_id"},
		"status_page_components":           {"id", "resource_id", "created_by_user_id", "updated_by_user_id"},
		"incident_status_updates":          {"id", "incident_id", "author_user_id", "updated_by_user_id"},
		"change_sql_prechecks":             {"id", "change_request_id", "target_resource_id", "created_by_user_id"},
		"team_sql_snippets":                {"id", "owning_team_id", "scope_environment_id", "scope_owner_id", "scope_uniqueness_key", "version", "created_by_user_id", "updated_by_user_id"},
		"schema_catalog_notes":             {"id", "resource_id", "updated_by_user_id"},
	}
	for _, columnName := range []string{"machine_principal_id", "resource_id"} {
		assertUnsignedBigintColumn(t, db, "collector_ci_scan_states", columnName)
	}
	assertPrimaryKeyColumns(t, db, "collector_ci_scan_states", "machine_principal_id", "resource_id")
	for tableName, columns := range expectedUnsignedBigintIDs {
		for _, columnName := range columns {
			assertUnsignedBigintColumn(t, db, tableName, columnName)
		}
		assertPrimaryKeyColumns(t, db, tableName, "id")
	}

	// query_execution_claims is the composite-keyed occupancy ledger: its
	// primary key is (target_resource_id, client_execution_id), not an id
	// column, so it is asserted outside the id-keyed map above.
	for _, columnName := range []string{"target_resource_id", "actor_user_id", "actor_machine_principal_id", "execution_id", "attempt_timeout_ms"} {
		assertUnsignedBigintColumn(t, db, "query_execution_claims", columnName)
	}
	assertPrimaryKeyColumns(t, db, "query_execution_claims", "target_resource_id", "client_execution_id")

	// active_query_leases is keyed by active_id (varchar), not an auto-increment id.
	for _, columnName := range []string{"target_resource_id", "actor_user_id", "actor_machine_principal_id", "owner_user_id", "killed_by_user_id"} {
		assertUnsignedBigintColumn(t, db, "active_query_leases", columnName)
	}
	assertPrimaryKeyColumns(t, db, "active_query_leases", "active_id")

	// user_mfa_totp is keyed by user_id (bigint unsigned).
	assertUnsignedBigintColumn(t, db, "user_mfa_totp", "user_id")
	assertPrimaryKeyColumns(t, db, "user_mfa_totp", "user_id")

	// auth_login_rate_limits is keyed by hashed/namespaced scope_key (varchar).
	assertPrimaryKeyColumns(t, db, "auth_login_rate_limits", "scope_key")

	// incident_escalation_state is keyed by incident_id; resource_probe_configs by resource_id.
	for _, columnName := range []string{"incident_id", "policy_id"} {
		assertUnsignedBigintColumn(t, db, "incident_escalation_state", columnName)
	}
	assertPrimaryKeyColumns(t, db, "incident_escalation_state", "incident_id")
	for _, columnName := range []string{"resource_id", "updated_by"} {
		assertUnsignedBigintColumn(t, db, "resource_probe_configs", columnName)
	}
	assertPrimaryKeyColumns(t, db, "resource_probe_configs", "resource_id")

	// resource_health_probe_buckets is keyed by (resource_id, bucket_start).
	assertUnsignedBigintColumn(t, db, "resource_health_probe_buckets", "resource_id")
	assertPrimaryKeyColumns(t, db, "resource_health_probe_buckets", "resource_id", "bucket_start")

	// resource_tls_certificates is keyed by resource_id (bigint unsigned).
	assertUnsignedBigintColumn(t, db, "resource_tls_certificates", "resource_id")
	assertPrimaryKeyColumns(t, db, "resource_tls_certificates", "resource_id")

	// db_diagnostic_target_generations is keyed by resource_id (bigint unsigned).
	for _, columnName := range []string{"resource_id", "last_generation"} {
		assertUnsignedBigintColumn(t, db, "db_diagnostic_target_generations", columnName)
	}
	assertPrimaryKeyColumns(t, db, "db_diagnostic_target_generations", "resource_id")

	// user_favorite_tables is composite-keyed by (user_id, resource_id, database_name, schema_name, table_name).
	for _, columnName := range []string{"user_id", "resource_id"} {
		assertUnsignedBigintColumn(t, db, "user_favorite_tables", columnName)
	}
	assertPrimaryKeyColumns(t, db, "user_favorite_tables", "user_id", "resource_id", "database_name", "schema_name", "table_name")

	for _, tableName := range []string{
		"roles",
		"users",
		"environments",
		"owners",
		"resources",
		"resource_aliases",
		"resource_external_identifiers",
		"resource_health_observations",
		"resource_relations",
		"resource_profiles_host",
		"resource_profiles_database_instance",
		"resource_profiles_database_cluster",
		"resource_profiles_service",
		"resource_profiles_domain_name",
		"resource_profiles_virtual_ip",
		"resource_profiles_database_proxy",
		"resource_profiles_control_plane_component",
		"resource_observed_values",
		"resource_manual_overrides",
		"query_saved_statements",
		"query_saved_statement_parameters",
		"named_inventory_views",
		"machine_principals",
		"machine_principal_credentials",
		"collector_scan_ledger",
		"collector_ci_scan_states",
		"git_service_catalog_dependencies",
		"query_executions",
		"query_execution_claims",
		// query_access_requests gained a RESTRICT FK (actor_machine_principal_id ->
		// machine_principals) in migration 00064 for v1.10.0 MCP attribution.
		// governance_webhooks (team_id -> teams) and governance_webhook_deliveries
		// (outbox_event_id -> ops_event_outbox) gained RESTRICT FKs in migration 00053
		// alongside the v1.2.0 operational tables.
		"query_credential_secrets",
		"active_query_leases",
		"user_mfa_totp",
		"user_mfa_recovery_codes",
		"auth_login_rate_limits",
		"audit_events",
	} {
		assertNoForeignKeys(t, db, tableName)
	}
}

func TestProfileTablesUseUniqueResourceIDInsteadOfPrimaryKeyResourceID(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	profileTables := []string{
		"resource_profiles_host",
		"resource_profiles_database_instance",
		"resource_profiles_database_cluster",
		"resource_profiles_service",
		"resource_profiles_domain_name",
		"resource_profiles_virtual_ip",
		"resource_profiles_database_proxy",
		"resource_profiles_control_plane_component",
	}
	for _, tableName := range profileTables {
		assertUnsignedBigintColumn(t, db, tableName, "id")
		assertUnsignedBigintColumn(t, db, tableName, "resource_id")
		assertPrimaryKeyColumns(t, db, tableName, "id")
		assertUniqueIndexOnSingleColumn(t, db, tableName, "resource_id")
	}
}

func assertSchemaChainBaseline(t *testing.T, db *sql.DB) {
	t.Helper()

	// goose_db_version must exist after migration.
	var count int
	err := db.QueryRow("SELECT count(*) FROM goose_db_version").Scan(&count)
	if err != nil {
		t.Fatalf("goose_db_version table missing: %v", err)
	}
	if count == 0 {
		t.Fatal("goose_db_version has no rows — migrations not recorded")
	}

	// Latest version should match the highest embedded migration.
	expectedVersion, err := migrations.LatestVersion()
	if err != nil {
		t.Fatalf("resolve latest migration version: %v", err)
	}
	var maxVersion int64
	err = db.QueryRow("SELECT max(version_id) FROM goose_db_version WHERE is_applied = true").Scan(&maxVersion)
	if err != nil {
		t.Fatalf("query max version: %v", err)
	}
	if maxVersion != expectedVersion {
		t.Fatalf("migration version = %d, want %d", maxVersion, expectedVersion)
	}
	for _, idx := range []struct{ table, name string }{
		{"audit_events", "idx_audit_created"},
		{"audit_events", "idx_audit_target_created"},
		{"query_execution_claims", "idx_claims_target_exec_claimed"},
		{"incidents", "idx_incidents_triggered_scope"},
		{"service_deployments", "idx_service_deployments_deployed_env"},
		{"change_requests", "idx_change_requests_completed_scope"},
		{"runbook_executions", "idx_runbook_executions_created_scope"},
		{"query_executions", "idx_query_executions_created"},
		{"query_access_requests", "idx_qar_created"},
		{"compliance_evidence_exports", "idx_compliance_exports_created"},
		{"machine_principal_credentials", "idx_mpc_revoked_expires"},
		{"query_access_requests", "idx_qar_status_expires"},
		{"ops_scheduled_jobs", "idx_sched_jobs_claim"},
		{"ops_scheduled_job_runs", "idx_sched_runs_job_started"},
		{"resource_tls_certificates", "idx_res_tls_certs_not_after"},
		{"expiry_alert_dispatches", "uk_expiry_dispatch"},
		{"status_page_components", "idx_status_comp_pub_order"},
		{"incident_status_updates", "idx_inc_status_upd_pub"},
		{"change_sql_prechecks", "idx_csp_change_created"},
		{"change_sql_prechecks", "idx_csp_change_id"},
		{"change_sql_prechecks", "idx_csp_change_sha"},
		{"change_requests", "idx_cr_approved_sql_precheck"},
		{"team_sql_snippets", "uk_team_snippets_scope_name"},
		{"team_sql_snippets", "idx_team_snippets_scope"},
		{"db_diagnostic_credentials", "uk_db_diag_creds_name"},
		{"db_diagnostic_credentials", "uk_db_diag_creds_secret_ref"},
		{"db_diagnostic_targets", "uk_db_diag_targets_resource"},
		{"db_diagnostic_targets", "idx_db_diag_targets_enabled"},
		{"db_diagnostic_snapshots", "idx_db_diag_snap_res_gen_time"},
		{"db_remediation_actions", "uk_db_rem_action_key"},
		{"db_remediation_actions", "uk_db_rem_actor_idem"},
		{"db_execution_credentials", "uk_db_exec_creds_name"},
		{"db_execution_credentials", "uk_db_exec_creds_secret_ref"},
		{"change_sql_execution_plans", "idx_csep_change_plan_sha"},
		{"db_ddl_runners", "uk_db_ddl_runners_name"},
		{"db_ddl_runners", "uk_db_ddl_runners_key"},
		{"db_ddl_runners", "uk_db_ddl_runners_token_hash"},
		{"change_sql_executions", "uk_cse_key"},
		{"change_sql_executions", "uk_cse_change_request"},
		{"change_sql_executions", "uk_cse_active_target_db"},
		{"change_sql_execution_steps", "uk_cses_exec_step_attempt"},
		{"change_requests", "idx_cr_approved_sql_exec_plan"},
		{"change_requests", "idx_cr_actor_machine"},
		{"change_sql_prechecks", "idx_csp_actor_machine"},
		{"query_access_requests", "idx_qar_actor_machine"},
		{"sql_rollout_pipelines", "uk_srp_team_name"},
		{"sql_rollout_pipeline_stages", "uk_srps_pipeline_ord"},
		{"sql_rollout_pipeline_stage_targets", "uk_srpst_stage_target_db"},
		{"gitops_sql_integrations", "uk_gsi_name"},
		{"gitops_sql_integrations", "uk_gsi_key"},
		{"gitops_sql_revisions", "uk_gsr_key"},
		{"gitops_sql_deliveries", "uk_gsd_integration_delivery"},
		{"sql_rollout_runs", "uk_srr_key"},
		{"sql_rollout_runs", "uk_srr_gitops_revision"},
		{"sql_rollout_run_targets", "uk_srrt_change_request"},
		{"db_slow_query_snapshots", "idx_db_sq_snap_res_gen_time"},
		{"db_slow_query_snapshots", "idx_db_sq_snap_res_gen_digest"},
		{"db_slow_query_snapshots", "idx_db_sq_snap_captured"},
		{"user_presence_sessions", "idx_user_presence_sessions_last_seen"},
		{"user_presence_daily_minutes", "idx_user_presence_daily_date"},
		{"sql_audit_rule_policies", "idx_sql_audit_rule_policies_updated"},
		{"schema_catalog_notes", "uk_schema_catalog_notes_target"},
		{"schema_catalog_notes", "idx_schema_catalog_notes_updated"},
		{"user_favorite_tables", "idx_user_favorite_tables_user_created"},
		{"user_favorite_tables", "idx_user_favorite_tables_resource"},
	} {
		if !indexExists(t, db, idx.table, idx.name) {
			t.Fatalf("expected index %s.%s after migration chain", idx.table, idx.name)
		}
	}
	if !columnExists(t, db, "resource_probe_configs", "target_host") {
		t.Fatal("expected column resource_probe_configs.target_host after migration 00060")
	}
	if !columnExists(t, db, "incidents", "open_internal_group_key") {
		t.Fatal("expected column incidents.open_internal_group_key after migration 00060")
	}
	if !indexExists(t, db, "incidents", "uk_incidents_open_internal_group") {
		t.Fatal("expected unique index uk_incidents_open_internal_group on incidents after migration 00060")
	}
	if !columnExists(t, db, "change_requests", "approved_sql_precheck_id") {
		t.Fatal("expected column change_requests.approved_sql_precheck_id after migration 00061")
	}
	if !columnExists(t, db, "change_requests", "execution_kind") {
		t.Fatal("expected column change_requests.execution_kind after migration 00063")
	}
	if !columnExists(t, db, "change_requests", "approved_sql_execution_plan_id") {
		t.Fatal("expected column change_requests.approved_sql_execution_plan_id after migration 00063")
	}
	for _, tbl := range []string{"change_requests", "change_sql_prechecks", "query_access_requests"} {
		if !columnExists(t, db, tbl, "actor_machine_principal_id") {
			t.Fatalf("expected column %s.actor_machine_principal_id after migration 00064", tbl)
		}
	}
	if !columnExists(t, db, "team_sql_snippets", "scope_uniqueness_key") {
		t.Fatal("expected generated column team_sql_snippets.scope_uniqueness_key after migration 00061")
	}
	if !columnExists(t, db, "users", "avatar_key") {
		t.Fatal("expected column users.avatar_key after migration 00067")
	}

	expectedTables := []string{
		"roles", "users", "environments", "owners", "resources",
		"resource_aliases", "resource_external_identifiers",
		"resource_health_observations",
		"resource_relations",
		"resource_profiles_host",
		"resource_profiles_database_instance",
		"resource_profiles_database_cluster",
		"resource_profiles_service",
		"resource_profiles_domain_name",
		"resource_profiles_virtual_ip",
		"resource_profiles_database_proxy",
		"resource_profiles_control_plane_component",
		"audit_events",
		"named_inventory_views",
		"machine_principals", "machine_principal_credentials",
		"collector_scan_ledger", "collector_ci_scan_states", "git_service_catalog_dependencies", "pg_execution_lock_checks", "service_deployments", "service_investigation_runs",
		"query_execution_claims", "query_access_requests", "governance_webhooks", "governance_webhook_deliveries", "query_credential_secrets",
		"active_query_leases", "user_mfa_totp",
		"user_mfa_recovery_codes", "auth_login_rate_limits",
		"workbook_engine_configs",
		"teams", "team_members", "team_scopes", "security_policies",
		"ops_event_outbox", "ops_event_deliveries",
		"alert_integrations", "alert_silences",
		"incidents", "alerts", "incident_timeline_events", "incident_links",
		"alert_ingest_rate_limits",
		"oncall_schedules", "oncall_rotation_members", "oncall_overrides",
		"escalation_policies", "escalation_steps", "incident_escalation_state",
		"resource_probe_configs",
		"governance_windows", "change_requests", "runbook_targets",
		"runbooks", "runbook_versions", "runbook_executions",
		"oncall_schedule_spec_versions",
		"discovery_runs", "discovery_run_resources",
		"incident_postmortem_drafts", "resource_health_probe_buckets", "service_slos",
		"user_im_identities", "im_callback_configs", "im_callback_nonces", "ci_integrations",
		"compliance_evidence_exports",
		"ops_scheduled_jobs", "ops_scheduled_job_runs", "resource_tls_certificates",
		"expiry_alert_dispatches", "status_page_components", "incident_status_updates",
		"change_sql_prechecks", "team_sql_snippets",
		"db_diagnostic_credentials", "db_diagnostic_targets",
		"db_diagnostic_snapshots", "db_remediation_actions",
		"db_execution_credentials", "change_sql_execution_plans",
		"db_ddl_runners", "change_sql_executions", "change_sql_execution_steps",
		"sql_rollout_pipelines", "sql_rollout_pipeline_stages", "sql_rollout_pipeline_stage_targets",
		"gitops_sql_integrations", "gitops_sql_revisions", "gitops_sql_deliveries",
		"sql_rollout_runs", "sql_rollout_run_targets",
		"user_presence_sessions", "user_presence_daily_minutes",
		"sql_audit_rule_policies",
	}
	for _, table := range expectedTables {
		if !tableExists(t, db, table) {
			t.Errorf("expected table %q not found", table)
		}
	}

	if !indexExists(t, db, "resources", "idx_resources_lifecycle") {
		t.Error("expected index idx_resources_lifecycle on resources")
	}
	if !indexExists(t, db, "resources", "uq_resource_name_env_type") {
		t.Error("expected unique index uq_resource_name_env_type on resources")
	}
	for _, col := range []string{"archived_at", "archived_by", "archive_reason"} {
		if !columnExists(t, db, "resources", col) {
			t.Errorf("expected column %q on resources", col)
		}
	}
	if !indexExists(t, db, "resources", "idx_resources_archived_at") {
		t.Error("expected index idx_resources_archived_at on resources")
	}
	if uniqueIndexOnColumnOnly(t, db, "resources", "name") {
		t.Error("resources should not have a global unique index on name alone")
	}
	if !columnExists(t, db, "resources", "origin") || columnExists(t, db, "resources", "source") || columnExists(t, db, "resources", "external_id") {
		t.Error("resources must use origin and normalized external identifiers")
	}
	if !indexExists(t, db, "resource_aliases", "uq_resource_alias_env") {
		t.Error("expected per-environment alias uniqueness")
	}
	if !indexExists(t, db, "resource_external_identifiers", "uq_resource_external_identifier") {
		t.Error("expected global external identifier uniqueness")
	}
	if !indexExists(t, db, "resource_relations", "uq_relation") {
		t.Error("expected unique index uq_relation on resource_relations")
	}
	if !indexExists(t, db, "query_executions", "idx_query_executions_machine_actor_created") {
		t.Error("expected machine actor history index on query_executions")
	}
	if !indexExists(t, db, "audit_events", "idx_audit_events_machine_actor_created") {
		t.Error("expected machine actor index on audit_events")
	}
	if !indexExists(t, db, "collector_scan_ledger", "uq_collector_scan_ledger_principal_scan") {
		t.Error("expected per-principal collector scan idempotency key")
	}
	if !indexExists(t, db, "collector_ci_scan_states", "idx_collector_ci_scan_states_missing") {
		t.Error("expected per-principal Missing-state lookup index")
	}
	if !indexExists(t, db, "query_credential_secrets", "uq_query_credential_secrets_ref") {
		t.Error("expected unique credential_ref index on query_credential_secrets")
	}
	if !columnExists(t, db, "governance_webhooks", "payload_format") {
		t.Error("expected payload_format column on governance_webhooks")
	}
	if !indexExists(t, db, "governance_webhook_deliveries", "idx_webhook_deliveries_webhook_id") {
		t.Error("expected idx_webhook_deliveries_webhook_id on governance_webhook_deliveries")
	}
	if !indexExists(t, db, "active_query_leases", "idx_active_query_leases_heartbeat") {
		t.Error("expected idx_active_query_leases_heartbeat on active_query_leases")
	}
	if !indexExists(t, db, "active_query_leases", "idx_active_query_leases_replica_cancel") {
		t.Error("expected idx_active_query_leases_replica_cancel on active_query_leases")
	}
	if !indexExists(t, db, "user_mfa_recovery_codes", "uk_user_mfa_recovery_code_hash") {
		t.Error("expected uk_user_mfa_recovery_code_hash on user_mfa_recovery_codes")
	}
	if !indexExists(t, db, "user_mfa_recovery_codes", "idx_user_mfa_recovery_user_unused") {
		t.Error("expected idx_user_mfa_recovery_user_unused on user_mfa_recovery_codes")
	}
	if !indexExists(t, db, "auth_login_rate_limits", "idx_auth_login_rate_limits_updated") {
		t.Error("expected idx_auth_login_rate_limits_updated on auth_login_rate_limits")
	}
	for _, tbl := range []string{"user_mfa_recovery_codes", "auth_login_rate_limits", "change_sql_prechecks", "team_sql_snippets"} {
		var tableComment string
		if err := db.QueryRow(`
			select table_comment
			from information_schema.tables
			where table_schema = DATABASE() and table_name = ?
		`, tbl).Scan(&tableComment); err != nil || strings.TrimSpace(tableComment) == "" {
			t.Errorf("expected non-empty table comment on %s, got %q err=%v", tbl, tableComment, err)
		}
		var uncommented int
		if err := db.QueryRow(`
			select count(*)
			from information_schema.columns
			where table_schema = DATABASE()
			  and table_name = ?
			  and trim(column_comment) = ''
		`, tbl).Scan(&uncommented); err != nil || uncommented != 0 {
			t.Errorf("expected zero uncommented columns on %s, got %d err=%v", tbl, uncommented, err)
		}
	}
	var viewerCount int
	if err := db.QueryRow(`SELECT count(*) FROM roles WHERE name = 'viewer'`).Scan(&viewerCount); err != nil || viewerCount != 1 {
		t.Errorf("expected seeded viewer role in roles table, count=%d err=%v", viewerCount, err)
	}
}

func tableExists(t *testing.T, db *sql.DB, tableName string) bool {
	t.Helper()
	var count int
	err := db.QueryRow(
		"SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?",
		tableName,
	).Scan(&count)
	if err != nil {
		t.Fatalf("check table existence: %v", err)
	}
	return count > 0
}

func indexExists(t *testing.T, db *sql.DB, tableName, indexName string) bool {
	t.Helper()
	var count int
	err := db.QueryRow(
		"SELECT count(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?",
		tableName, indexName,
	).Scan(&count)
	if err != nil {
		t.Fatalf("check index existence: %v", err)
	}
	return count > 0
}

func columnExists(t *testing.T, db *sql.DB, tableName, columnName string) bool {
	t.Helper()
	var count int
	err := db.QueryRow(
		"SELECT count(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
		tableName, columnName,
	).Scan(&count)
	if err != nil {
		t.Fatalf("check column existence: %v", err)
	}
	return count > 0
}

// uniqueIndexOnColumnOnly checks if there is a unique index on exactly one column.
func uniqueIndexOnColumnOnly(t *testing.T, db *sql.DB, tableName, columnName string) bool {
	t.Helper()
	var count int
	err := db.QueryRow(`
		SELECT count(*)
		FROM information_schema.statistics s1
		WHERE s1.table_schema = DATABASE()
		  AND s1.table_name = ?
		  AND s1.column_name = ?
		  AND s1.non_unique = 0
		  AND s1.index_name != 'PRIMARY'
		  AND (
		    SELECT count(*)
		    FROM information_schema.statistics s2
		    WHERE s2.table_schema = s1.table_schema
		      AND s2.table_name = s1.table_name
		      AND s2.index_name = s1.index_name
		  ) = 1`,
		tableName, columnName,
	).Scan(&count)
	if err != nil {
		t.Fatalf("check unique index on column: %v", err)
	}
	return count > 0
}

func assertUnsignedBigintColumn(t *testing.T, db *sql.DB, tableName, columnName string) {
	t.Helper()
	var dataType, columnType string
	err := db.QueryRow(`
		SELECT data_type, column_type
		FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
		tableName, columnName,
	).Scan(&dataType, &columnType)
	if err != nil {
		t.Fatalf("query column type for %s.%s: %v", tableName, columnName, err)
	}
	if dataType != "bigint" {
		t.Fatalf("expected %s.%s data_type bigint, got %q", tableName, columnName, dataType)
	}
	if !strings.Contains(strings.ToLower(columnType), "unsigned") {
		t.Fatalf("expected %s.%s column_type to include unsigned, got %q", tableName, columnName, columnType)
	}
}

func assertPrimaryKeyColumns(t *testing.T, db *sql.DB, tableName string, wantColumns ...string) {
	t.Helper()
	rows, err := db.Query(`
		SELECT column_name
		FROM information_schema.key_column_usage
		WHERE table_schema = DATABASE() AND table_name = ? AND constraint_name = 'PRIMARY'
		ORDER BY ordinal_position`, tableName)
	if err != nil {
		t.Fatalf("query primary key for %s: %v", tableName, err)
	}
	defer rows.Close()

	var got []string
	for rows.Next() {
		var columnName string
		if scanErr := rows.Scan(&columnName); scanErr != nil {
			t.Fatalf("scan primary key for %s: %v", tableName, scanErr)
		}
		got = append(got, columnName)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate primary key for %s: %v", tableName, err)
	}
	if strings.Join(got, ",") != strings.Join(wantColumns, ",") {
		t.Fatalf("primary key for %s = %v, want %v", tableName, got, wantColumns)
	}
}

func assertNoForeignKeys(t *testing.T, db *sql.DB, tableName string) {
	t.Helper()
	var count int
	err := db.QueryRow(`
		SELECT count(*)
		FROM information_schema.table_constraints
		WHERE table_schema = DATABASE()
		  AND table_name = ?
		  AND constraint_type = 'FOREIGN KEY'`, tableName).Scan(&count)
	if err != nil {
		t.Fatalf("query foreign keys for %s: %v", tableName, err)
	}
	if count != 0 {
		t.Fatalf("expected no foreign keys on %s, found %d", tableName, count)
	}
}

func assertUniqueIndexOnSingleColumn(t *testing.T, db *sql.DB, tableName, columnName string) {
	t.Helper()
	var count int
	err := db.QueryRow(`
		SELECT count(*)
		FROM information_schema.statistics s1
		WHERE s1.table_schema = DATABASE()
		  AND s1.table_name = ?
		  AND s1.column_name = ?
		  AND s1.non_unique = 0
		  AND s1.index_name != 'PRIMARY'
		  AND (
		    SELECT count(*)
		    FROM information_schema.statistics s2
		    WHERE s2.table_schema = s1.table_schema
		      AND s2.table_name = s1.table_name
		      AND s2.index_name = s1.index_name
		  ) = 1`,
		tableName, columnName,
	).Scan(&count)
	if err != nil {
		t.Fatalf("query unique index on %s.%s: %v", tableName, columnName, err)
	}
	if count == 0 {
		t.Fatalf("expected unique index on %s.%s", tableName, columnName)
	}
}

func assertResourceDisplayNameByName(t *testing.T, db *sql.DB, resourceName, want string) {
	t.Helper()
	var got string
	err := db.QueryRow("SELECT display_name FROM resources WHERE name = ?", resourceName).Scan(&got)
	if err != nil {
		t.Fatalf("query display_name for resource %s: %v", resourceName, err)
	}
	if got != want {
		t.Fatalf("display_name for resource %s = %q, want %q", resourceName, got, want)
	}
}

func assertResourceExistsByName(t *testing.T, db *sql.DB, resourceName string) {
	t.Helper()
	var count int
	err := db.QueryRow("SELECT count(*) FROM resources WHERE name = ?", resourceName).Scan(&count)
	if err != nil {
		t.Fatalf("query resource %s: %v", resourceName, err)
	}
	if count != 1 {
		t.Fatalf("expected resource %s to exist exactly once, got %d", resourceName, count)
	}
}

func assertRelationExistsByBusinessKeys(t *testing.T, db *sql.DB, fromResourceName, toResourceName, relationType string) {
	t.Helper()
	query := fmt.Sprintf(`
		SELECT count(*)
		FROM resource_relations rel
		JOIN resources src ON src.id = rel.from_resource_id
		JOIN resources dst ON dst.id = rel.to_resource_id
		WHERE src.name = ? AND dst.name = ? AND rel.relation_type = ?`)
	var count int
	err := db.QueryRow(query, fromResourceName, toResourceName, relationType).Scan(&count)
	if err != nil {
		t.Fatalf("query relation %s -> %s (%s): %v", fromResourceName, toResourceName, relationType, err)
	}
	if count != 1 {
		t.Fatalf("expected relation %s -> %s (%s) to exist exactly once, got %d", fromResourceName, toResourceName, relationType, count)
	}
}

func lookupResourceIDByName(t *testing.T, db *sql.DB, resourceName string) uint64 {
	t.Helper()
	var id uint64
	err := db.QueryRow("SELECT id FROM resources WHERE name = ?", resourceName).Scan(&id)
	if err != nil {
		t.Fatalf("query resource id for %s: %v", resourceName, err)
	}
	return id
}
