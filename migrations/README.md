# Migrations Module

Forward and rollback MySQL schema/data migrations applied in numeric order.

## Files

| File | Responsibility |
|------|---------------|
| embed.go | Exposes `migrations.FS` (`//go:embed *.sql`) and `LatestVersion()` so the single `controlhub` binary can run explicit `controlhub migrate <up\|status\|down-one>` and verify applied schema head in `GET /readyz` |
| 00043_query_access_requests.sql | Stores time-bounded controlled query access and export exception approval requests with target/user FKs, closed kind/status/duration CHECK constraints, and requester/active-grant/status indexes. |
| 00044_audit_and_claim_indexes.sql | Adds composite ordering/filtering indexes on `audit_events(created_at, id)`, `audit_events(target_resource_id, created_at, id)`, and `query_execution_claims(target_resource_id, execution_id, claimed_at)`. |
| 00045_control_plane_epoch.sql | Adds single-row monotonic `control_plane_epoch(id, epoch, updated_at)` counter (seeded at `(1, 1)`) for cross-replica RCU control-plane snapshot invalidation and linearizability. |
| 00046_governance_webhooks.sql | Stores admin-managed outbound governance webhooks with AES-256-GCM encrypted signing secret ciphertext, JSON event allowlist, active flag, and last-delivery metadata (no foreign keys). |
| 00055_change_governance_and_runbooks.sql | Adds `ops_event_outbox.aggregate_type` cross-aggregate FIFO isolation, widens `alerts.suppressed_key` to `VARBINARY(41)` with kind prefix, adds `oncall_schedule_spec_versions`, `governance_windows` (DB `CHECK` preventing `change_freeze` alert suppression), `change_requests` (anti-TOCTOU `spec_sha256`, no self-approval/self-override `CHECK`s), `runbook_targets` (closed `webhook`/`k8s_api`/`ci_pipeline` enum, Vault-sealed secrets, monotonic `version`), `runbooks`, immutable `runbook_versions`, approval-pinned `runbook_executions`, and evidence-guarded Down rollback. |
| 00053_alerts_incidents_and_outbox.sql | Adds ADR-3 `governance_webhooks.team_id`, `ops_event_outbox` (single `claimable_at` index, fencing `lease_token`, per-aggregate ordering), `ops_event_deliveries` + `governance_webhook_deliveries.outbox_event_id`, `alert_integrations` (`CHAR(43) ascii_bin`, `BINARY(32)` secret digest, scope & priority bounds), scoped `alert_silences` (v1.3.0 `kind`/`approved_by`), `incidents` & `alerts` (denormalized `scope_environment_id`/`scope_owner_id`, partial-unique `open_group_key`/`active_key`, `rule_key`, `suppression_kind`/`suppressed_by_id`), `incident_timeline_events`, generic `incident_links`, `alert_ingest_rate_limits`, and evidence-guarded Down rollback. |
| 00052_teams_scoped_rbac_and_mfa_policy.sql | Adds `environments.tier` (fail-closed backfill), `teams`, `team_members`, `team_scopes`, `users.access_mode`, singleton `security_policies` seeded `(1,0,0,0)`, `governance_webhooks.url_ciphertext`, and `governance_webhook_deliveries.payload_format` default `'controlhub'`. |
| 00051_workbook_engine_configs.sql | Adds `workbook_engine_configs` storing DB-managed ClickHouse, Redis, and MongoDB governed workbook target configurations (`resource_id` PK with `ON DELETE CASCADE` FK to `resources(id)`, `engine`, `credential_ref`, `environment_policy`, `enabled`, monotonic `version`, validated non-secret `config_json`, and `(engine, enabled)` index). |
| 00050_mfa_recovery_codes_and_login_rate_limits.sql | Adds `user_mfa_recovery_codes` for one-time HMAC-SHA256 hashed TOTP MFA recovery codes and `auth_login_rate_limits` for multi-replica shared login rate-limit buckets (no foreign keys). |
| 00049_ha_active_queries_and_user_mfa.sql | Adds `active_query_leases` for multi-replica in-flight query visibility and cross-replica kill signals, and `user_mfa_totp` for optional encrypted RFC 6238 TOTP MFA enrollments and replay-step tracking (no foreign keys). |
| 00048_rbac_viewer_and_webhook_deliveries.sql | Idempotently seeds `viewer` role, adds `payload_format` on `governance_webhooks`, and creates `governance_webhook_deliveries` for delivery history and manual replay (no foreign keys). |
| 00047_query_credential_secrets.sql | Stores admin-managed query target credential secrets as AAD-bound AES-256-GCM ciphertext envelopes keyed by unique `credential_ref`, with key identifier and rotation metadata (no foreign keys). |
| 00040_exact_service_investigation_evidence.sql | Keeps validated investigation JSON as UTF-8 text to preserve each reviewed latency sample. Removes temporary review tokens from historical rows. |
| 00039_service_investigation_runs.sql | Stores immutable owner-scoped service investigations and links a rerun to its prior capture. Downgrade guards saved evidence. |
| 00038_service_deployments.sql | Stores immutable non-production service deployment receipts keyed by release event ID and indexed by environment, service and completion time. Downgrade guards recorded receipts. |
| 00037_pg_execution_lock_checks.sql | Stores one optional PostgreSQL wait sample per eligible terminal execution. A NULL pair records insufficient evidence. Downgrade guards stored evidence. |
| 00036_git_service_catalog.sql | Stores the last applied Git service declaration, owned edge, and references to the latest attempt and successful scan. Downgrade refuses when source evidence exists. |
| 00035_personal_query_budget_execution_link.sql | Adds a nullable `execution_id` link from each settled reservation to the terminal execution it paid for, so a charge is reconcilable against a real execution row. Additive only; rollback drops the link and leaves ownership, admission and row accounting untouched. |
| 00034_personal_query_budget.sql | Durable per-owner admission and delivered-row reservations. Quiesce personal query traffic before downgrade; rollback revokes personal credentials before removing their accounting. |
| 00033_machine_principal_owner.sql | Adds optional personal ownership and the owner's captured authorization version. Existing service principals remain ownerless. Quiesce issuance/rotation before rollback. Down revokes personal credentials before dropping ownership. Re-upgrade does not revive old credentials. |
| 00032_claim_attempt_timeout.sql | Adds nullable attempt_timeout_ms (the per-claim resolved statement-timeout budget the running/unknown derivation thresholds against); NULL stays NULL on pre-T10-C claims — the missing budget is an evidence gap and reads derive `unknown`, never an invented expiry; rollback refuses while any claim records a budget |
| 00031_claim_identity_collation.sql | Re-collates claim key/scope/digest and executions.client_execution_id to utf8mb4_0900_bin so opaque claim keys compare byte-exact; rollback refuses while ANY claim row or keyed execution row exists (no stored identity can be proven safe under ai_ci) |
| 00030_disclosure_policy_nopad_collation.sql | Re-collates the four disclosure name segments to utf8mb4_0900_bin (NO PAD) so trailing-space canonical names stay distinct under equality and the five-part unique key; rollback refuses while any name segment carries a trailing U+0020 or PAD-colliding sibling keys exist |
| 00029_pg_query_connections.sql | Widens query connection identity to (resource_id, database_name), adds pinned-schema and PostgreSQL evidence columns plus the per-key claim table; rollback refuses while any new-dimension data exists |
| 00028_query_workspace_and_execution_statement.sql | Adds one bounded JSON workspace row per owner and nullable private full SQL without backfill; rollback refuses while either contains data |
| 00027_collector_scan_lifecycle.sql | Adds the idempotent per-principal completed-scan ledger and capped per-principal/per-CI Missing state; rollback refuses while either contains data |
| 00026_machine_query_evidence_identity.sql | Makes query execution evidence exactly one-of user/machine actor and audit evidence at-most-one, with machine lookup indexes, no foreign keys, and guarded rollback |
| 00025_machine_principals.sql | Adds FK-free machine principals and independently expiring/revocable hash-only credentials with one to seven closed scopes |
| 00024_named_inventory_views.sql | Adds reusable personal/shared Inventory view state without result snapshots |
| 00023_observed_effective_values.sql | Adds FK-free per-CI/source/field observations and versioned manual overrides after migration 00022 |
| 00022_resource_health_observations.sql | Makes the legacy health column a nullable manual override and stores one latest observation per resource/observer |
| 00018_inventory_audit_changes.sql | Adds JSON field-diff evidence to inventory audit events |
| 0001_initial_schema.sql–00017_auth_audit_nullable_actor.sql | Baseline schema and prior forward changes |

## Interfaces

- Goose `Up` and `Down` sections consumed by server/test migration runners.
- `resource_health_observations(resource_id, observer, health_status, observed_at)` latest-evidence table.
- Nullable `resources.health_status` manual override; rollback maps cleared values to `unknown` before restoring `NOT NULL`.
- `resource_observed_values` and `resource_manual_overrides` effective-value tables without foreign keys.
- `machine_principals` and `machine_principal_credentials` with stable lookup IDs, SHA-256 hashes, one to seven closed-scope JSON entries, expiry, last-use, revoke, and rotation lineage.
- Nullable `actor_machine_principal_id` evidence columns: query executions enforce exactly one user/machine actor; audit events allow at most one; both stay FK-free and indexed for actor history.
- `collector_scan_ledger` keeps the SHA-256 payload hash and terminal result under unique `(machine_principal_id, collector_scan_id)` idempotency.
- `collector_ci_scan_states` keeps last-seen/last-completed ledger truth, caps complete-scan omissions at three, and makes `missing_since` non-null exactly at that cap; identity integrity remains application-owned without foreign keys.
- Migration 00027 downgrade fails with SQLSTATE `45000` while either collector lifecycle table contains data; operators must explicitly export or purge both data sets first.
- `query_workspaces(owner_user_id, worksheets, version, updated_at)` stores one optimistic JSON worksheet aggregate per owner without target foreign keys.
- Nullable `query_executions.full_statement` stores private SQL for later exact-owner successful-execution retrieval; migration 00028 performs no legacy backfill.
- Migration 00028 downgrade fails with SQLSTATE `45000` while any workspace row or non-null full statement exists; operators must explicitly export or purge both data sets first.
- `query_target_credentials` rows are composite Query Connections keyed by `(resource_id, database_name)`; empty `database_name` preserves the legacy single-connection identity. `default_schema` pins the PostgreSQL execution schema.
- `query_executions` carries the resolved `database_name`/`schema_name` context, nullable `backend_pid`/`remote_state`/`client_execution_id` evidence, and a NULL-tolerant unique `(target_resource_id, client_execution_id)` key.
- `query_execution_claims(target_resource_id, client_execution_id)` holds at most one occupancy row per key with a request digest and nullable terminal `execution_id` link; exactly one of the two actor columns is populated by the writer.
- `query_saved_statements` and `query_result_disclosure_policies` carry `database_name`/`schema_name` segments; disclosure uniqueness is the five-part `(target_resource_id, database_name, schema_name, object_name, column_name)` key.
- Migration 00029 downgrade fails with SQLSTATE `45000` while any claim row or any new-dimension value (`database_name`/`schema_name`/`default_schema` non-empty, `backend_pid`/`remote_state`/`client_execution_id` populated) exists; operators must explicitly export or purge that data first.
- `query_execution_claims` key/scope/digest columns and `query_executions.client_execution_id` compare under `utf8mb4_0900_bin` (case-sensitive, NO PAD): `KeyA` and `keya` are distinct occupancies under the claim primary key and the keyed-execution unique index. Migration 00031 downgrade fails with SQLSTATE `45000` before any DDL while ANY `query_execution_claims` row exists or ANY `query_executions` row carries a non-NULL `client_execution_id` — under ai_ci even a lowercase key widens its match class, so only an untouched claim space may downgrade.
- `query_result_disclosure_policies` name segments compare under `utf8mb4_0900_bin` (case-sensitive, NO PAD): `orders` and `orders ` are distinct canonical identities under equality and the unique key. Migration 00030 downgrade fails with SQLSTATE `45000` before any DDL while any name segment ends in a U+0020 space — a single such row would widen its match identity under PAD SPACE — or while keys collide under the old semantics; operators must reconcile such rows explicitly first.
- `query_execution_claims.attempt_timeout_ms` records the statement-timeout budget resolved at admission; the history read derives `unknown` only after `claimed_at + attempt_timeout_ms + 60s`. NULL (pre-T10-C claims) is missing budget evidence — reads derive `unknown`; no budget is backfilled or invented. Migration 00032 downgrade fails with SQLSTATE `45000` while any claim row carries a recorded budget.

## Dependencies

- Upstream: MySQL 8.0 schema state through migration 00055.
- Migration `00055_change_governance_and_runbooks.sql` adds `governance_windows`, `change_requests`, `runbook_targets`, `runbooks`, `runbook_versions`, `runbook_executions`, `oncall_schedule_spec_versions`, `ops_event_outbox.aggregate_type`, and `VARBINARY(41)` `alerts.suppressed_key` (guarded `Down` procedure refuses drop with SQLSTATE `45000` while live evidence rows exist).
- Migration `00054_oncall_escalations_and_probe_configs.sql` adds `oncall_schedules`, versioned `oncall_rotation_members` (`user_id` RESTRICT), half-open UTC `oncall_overrides`, `escalation_policies`, `escalation_steps`, `incident_escalation_state`, `resource_probe_configs`, `alerts.suppressed_key` deduplication, and `ops_event_deliveries.status='rejected'` (guarded `Down` procedure refuses drop with SQLSTATE `45000` while live schedules, policies, escalations, or probe configs exist).
- Migration `00053_alerts_incidents_and_outbox.sql` adds `ops_event_outbox`, `alert_integrations`, `alert_silences`, `incidents`, `alerts`, and `incident_timeline_events` for unified alert intake, CMDB correlation, incident command lifecycle, and HA durable outbox delivery.
- Migration `00052_teams_scoped_rbac_and_mfa_policy.sql` adds canonical `environments.tier`, unified team/owner spine (`teams`, `team_members`, `team_scopes`), fail-closed `users.access_mode`, singleton `security_policies`, and encrypted `governance_webhooks.url_ciphertext`.
- Migration `00051_workbook_engine_configs.sql` adds `workbook_engine_configs` for DB-managed ClickHouse, Redis, and MongoDB governed workbook target configurations bound via `FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE` and indexed on `(engine, enabled)`.
- Migration `00050_mfa_recovery_codes_and_login_rate_limits.sql` adds `user_mfa_recovery_codes` for one-time HMAC-SHA256 hashed MFA recovery codes and `auth_login_rate_limits` for multi-replica shared login rate limiting (zero foreign keys).
- Migration `00049_ha_active_queries_and_user_mfa.sql` adds `active_query_leases` for multi-replica active-query heartbeats and cross-replica cancellation signals, and `user_mfa_totp` for optional AAD-encrypted RFC 6238 TOTP seeds and replay-step tracking (zero foreign keys).
- Migration `00048_rbac_viewer_and_webhook_deliveries.sql` idempotently seeds the `viewer` RBAC role, adds `payload_format` (`controlhub`/`slack`/`feishu`/`dingtalk`) to `governance_webhooks`, and creates `governance_webhook_deliveries` for persistent outbound delivery logs and manual replay with zero foreign keys.
- Migration `00047_query_credential_secrets.sql` adds `query_credential_secrets` for AES-256-GCM managed target credential storage with key-ID rotation tracking and zero foreign keys.
- Migration `00046_governance_webhooks.sql` adds `governance_webhooks` for governed outbound event notifications with encrypted signing secrets.
- Migration `00045_control_plane_epoch.sql` adds `control_plane_epoch` for multi-replica RCU control-plane snapshot coordination without requiring MySQL `TRIGGER`/`SUPER` privileges.
- Migration `00044_audit_and_claim_indexes.sql` adds composite indexes on `audit_events` and `query_execution_claims` to accelerate ordered audit queries and unlinked claim history lookups.
- Migration `00043_query_access_requests.sql` adds `query_access_requests` for controlled query access (`target_access`) and export exception (`export_exception`) approvals with fixed duration options (`60`, `240`, `1440` minutes).
- Migration `00042_shared_investigations_and_query_citation.sql` adds `visibility` (`personal` default / `shared`) with `chk_service_investigation_visibility` and `ix_investigation_visibility` to `service_investigation_runs`; downgrade fails with SQLSTATE `45000` while any `shared` run exists.
- Migration `00041_deployment_machine_actor_and_catalog_deps.sql` widens `chk_machine_principal_credentials_scopes` to allow up to 8 combinable scopes, adds `actor_machine_principal_id` (mutually exclusive with `actor_user_id` via `chk_service_deployment_actor`) to `service_deployments`, and creates `git_service_catalog_dependencies` backfilled from `git_service_catalog`; downgrade fails with SQLSTATE `45000` while 8-scope credentials, machine-attributed deployments, or multi-dependency catalog rows exist.
- Downstream: `internal/repository/mysql` queries and integration tests.

## Update Rule

If schema members or contracts change, update this file with the migration.
