# Upgrading & Operations Recovery Guide

This document defines ControlHub's `v1.x` General Availability (GA) compatibility policy, zero-downtime rolling upgrade procedure (`v0.8.0 -> ... -> v1.23.0 -> v1.24.0 -> v1.25.0 -> v1.25.1 -> v1.25.2`), and break-glass operator recovery runbooks.

## 1. GA Compatibility Policy (`v1.x`)

Starting with `v1.0.0`, ControlHub adheres strictly to [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html):

- **Patch releases (`1.x.Z`)**: Bug fixes, security hardening, and dependency updates with zero breaking API, CLI, Helm value, or schema changes.
- **Minor releases (`1.Y.0`)**: Backward-compatible API endpoints, optional request/response fields, additive CLI flags/subcommands, and strictly additive MySQL schema migrations.
- **Major releases (`2.0.0`)**: Reserved for breaking OpenAPI contract removals, incompatible configuration changes, or non-additive schema transitions.

### OpenAPI & Console BFF Backward Compatibility

- Existing HTTP routes, required request fields, response fields, and closed `ErrorResponse.error` codes in `internal/openapi/openapi.yaml` remain backward-compatible across the `1.x` series.
- New features ship via additive endpoints, optional fields (nullable or omitted when unset), or opt-in environment gates (`CONTROLHUB_*`).
- Production single binaries embed the matching Vite + React 19 Console SPA (`-tags console_embed`) verified against the pinned backend tree SHA at release time, eliminating frontend/backend skew.

### Additive SQL Migrations & Safe `migrate down-one` Bounds

- **Explicit migrations only**: ControlHub **never** runs schema migrations automatically on server startup. Operators apply migrations explicitly with `controlhub migrate up` (or the pre-upgrade Helm hook Job in `charts/controlhub`).
- **Additive forward evolution**: Minor `1.x` migrations add new tables, nullable/defaulted columns, or non-blocking indexes so running `N-1` replicas continue serving traffic cleanly while the schema advances to `N` during a rolling upgrade.
- **Safe `migrate down-one` bounds**:
  - Purely additive migrations (such as `00049_ha_active_queries_and_user_mfa.sql`, `00050_mfa_recovery_codes_and_login_rate_limits.sql`, `00051_workbook_engine_configs.sql`, and `00052_teams_scoped_rbac_and_mfa_policy.sql`) drop only their newly introduced tables/columns and leave all earlier tables (`users`, `query_credential_secrets`, `audit_events`, `governance_webhooks`, `user_mfa_totp`, `active_query_leases`) untouched.
  - Rollback drops data written exclusively to the rolled-back release's new tables/columns (for example, rolling back `00052 -> 00050` drops `teams`, `team_members`, `team_scopes`, `security_policies`, `environments.tier`, `users.access_mode`, `governance_webhooks.url_ciphertext`, and `workbook_engine_configs`). Always roll application pods back to `N-1` **before** running `controlhub migrate down-one`.
  - Migrations carrying destructive-rollback safety guards (SQLSTATE `45000` procedures on earlier historical migrations) intentionally refuse rollback while newer-format records exist; reconcile or restore from a pre-upgrade snapshot instead of forcing schema changes.

---

## 2. Zero-Downtime Rolling Upgrade Runbook (`v1.25.1 -> v1.25.2`)

### What Changes in `v1.25.2` (Zero New Schema Migrations — Schema Remains `77`)
- **Drop-In Rolling Upgrade from `v1.25.0` / `v1.25.1`**: `v1.25.2` introduces **zero new SQL migrations** (`schemaVersion` stays at `77`), zero new error codes (`215` total), and zero breaking API, CLI, or Helm value changes. Replicas can roll forward or back cleanly across `v1.25.0`, `v1.25.1`, and `v1.25.2` without schema changes. (Upgrades from `v1.24.0` or earlier still apply `00077_data_export_xlsx_format.sql` as documented below.)
- **Per-Leaf Redis Read-Only Command Authority & UX Polish Closure**: Extends `RedisKeyTreeLeaf` on `GET /query-targets/{id}/redis/keys?mode=tree` with strictly authority-scoped optional `allowedCommands` and `defaultHashField` fields derived solely from the caller's resolved Redis approval (never leaking unapproved keys, commands, or hash fields), and pairs single-binary release packaging with ControlHub Frontend `v1.25.2` UX polish.

### Historical Notes: `v1.25.1` (Zero New Schema Migrations — Schema Remained `77`)
- **Drop-In Rolling Upgrade from `v1.25.0`**: `v1.25.1` introduced **zero new SQL migrations** (`schemaVersion` stayed at `77`), zero new error codes (`215` total), and zero breaking API, CLI, or Helm value changes.
- **Dogfood UX Polish & Local Playground Redis Persistence**: Fixed `deploy/demo/seed.sh` Redis demo key expiry by persisting core demo keys (`PERSIST`) while assigning a 30-day TTL (`EXPIRE ... 2592000`) to 2 dedicated TTL-showcase keys (`demo:order:102` and `demo:session:active`) so the Redis Prefix Tree stays populated across days, and paired single-binary release packaging with ControlHub Frontend `v1.25.1` UX polish.

### Historical Notes: `v1.25.0` (`00077` — Schema Advanced `76 -> 77`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00077_data_export_xlsx_format.sql` widens `data_export_requests.chk_data_exp_format` from `('csv', 'json')` to `('csv', 'json', 'xlsx')`, seeds zero rows, and includes guarded rollback procedure `guard_v125_down` (refusing downgrade while any `format = 'xlsx'` row exists). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Safe Rolling-Upgrade Ordering (`v1.24.0 -> v1.25.0`)**:
  - `00077` is strictly backward-compatible with running `v1.24.0` replicas while no `xlsx` export tickets are submitted. Wait until all API and worker replicas are on `v1.25.0` before submitting `xlsx` export tickets so every worker replica streams OOXML `.xlsx` artifacts natively.
  - **Guarded Rollback (`00077 -> 00076`)**: Before rolling application replicas back to `v1.24.0`, freeze new `xlsx` export submissions and resolve, cancel, or drain **all** `pending`, `approved`, and `running` `xlsx` export tickets (a `v1.24.0` worker cannot stream OOXML `.xlsx` if a pending `xlsx` ticket is approved after rollback). Roll all replicas back to `v1.24.0`, and retain the `v1.25.0` binary to run `controlhub migrate down-one` (`77 -> 76`) because the `v1.24.0` binary only embeds migrations through `00076` and cannot resolve `00077`; `guard_v125_down` refuses rollback while any `data_export_requests` row has `format = 'xlsx'`.
- **Governed `.xlsx` Data Export & Pure-SVG Result Charts**: Adds zero-dependency streaming OOXML `.xlsx` export artifacts (`export.xlsx` + `manifest.json` inside the deterministic 12 MiB Vault-sealed ZIP) with formula neutralization, XML 1.0 control-char stripping, SQL `NULL` omission, and 64-bit integer losslessness, plus lazy pure-SVG result charting (`Table | Transposed | Chart`) in the Console workbench.
- **Multi-Engine Object Explorers**: Extends `GET /query-targets/{id}/redis/keys` with `mode=tree` (scope-safe virtual roots + clean-socket pipelined `TYPE`/`TTL` with `-NOPERM` degradation) and adds `GET /query-targets/{id}/mongo/collections` (filtered ordered indexes + best-effort `collStats`), `GET /query-targets/{id}/clickhouse/schema`, and `GET /query-targets/{id}/clickhouse/partitions` (`max_result_rows`-clamped active `system.parts` summaries).

### Historical Notes: `v1.24.0` (`00076` — Schema Advanced `75 -> 76`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00076_cluster_locks_archive_and_ghost_cleanup.sql` creates one purely additive InnoDB table (`db_cluster_maintenance_locks` with `ON DELETE RESTRICT` FKs and `CHECK` constraints) and widens `execution_mode` `CHECK` constraints on `change_sql_execution_plans`, `change_sql_executions`, `sql_rollout_pipeline_stage_targets`, and `sql_rollout_run_targets` to 10 modes (adding `throttled_archive` and `ghost_orphan_cleanup`), seeds zero rows, and includes guarded rollback procedure `guard_v124_down`. Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Safe Rolling-Upgrade Ordering (`v1.23.0 -> v1.24.0`)**:
  - `v1.24.0` acquires `db_cluster_maintenance_locks` for **all** managed SQL execution modes (all 8 existing `v1.23.0` native/runner modes, scheduled auto-executions, rollbacks/flashbacks, and the 2 new maintenance modes), whereas `v1.23.0` API/worker replicas do not read, insert, or delete `db_cluster_maintenance_locks` rows and do not claim `throttled_archive` / `ghost_orphan_cleanup` plans.
  - **Recommended rollout practice**: Drain or pause new managed SQL admissions and scheduled auto-executions during the brief mixed-version window, and do **not** compile or admit `throttled_archive` or `ghost_orphan_cleanup` plans until **every** API and worker replica is running `v1.24.0+`.
  - **Automatic Mixed-Version Stale-Terminal Lock Safety Net**: If a `v1.24.0` API/scheduler replica admits an existing-mode execution and an N-1 `v1.23.0` worker finalizes it directly to a **proven terminal** status (`succeeded`, `failed`, `cancelled`, or `rolled_back`) without deleting its `db_cluster_maintenance_locks` row, the next `v1.24.0` admission safely reconciles and deletes that stale lock row under serialized `FOR UPDATE` locks while logging a warning. Every `active` (`queued`, `running`, `paused`, `awaiting_cutover`) and `unknown` (`unknown_held`) holder is strictly preserved and never auto-reconciled.
  - **Guarded Rollback (`00076 -> 00075`)**: Roll all replicas back to `v1.23.0` before attempting `controlhub migrate down-one`; `guard_v124_down` refuses rollback while any `db_cluster_maintenance_locks` row or `throttled_archive`/`ghost_orphan_cleanup` plan, execution, rollout target, runner, or credential allowlist entry exists.
- **Cluster-Wide Maintenance Mutex & MCP Tool #42**: Adds deterministic bounded-BFS cluster/replication component lock enforcement (`db_cluster_maintenance_locks`) across manual admit, scheduled auto-execution (`held_busy`), rollback, and flashback apply with fail-safe `unknown_held` retention on ambiguous outcomes; integrates cluster lock checks into Change Pre-Flight check #6 (`cluster_conflicts`); and adds `GET /databases/{id}/maintenance-lock` (`ops:read` personal token + Operator Session, live `AccessScope` holder redaction) + MCP tool #42 `get_db_maintenance_status` (`41 -> 42` tools).
- **Controlled AIMD Throttled Data Archiving (`throttled_archive`)**: Adds fresh non-viewer Operator Session `POST /databases/{id}/maintenance/archive-estimate` (AST tautology rejection + live `EXPLAIN` full-scan refusal + PK/FK/trigger/target compatibility validation) and native in-process AIMD batched archiving (`copy_then_delete` / `purge`) for MySQL, TiDB, and PostgreSQL with `Threads_running`/replica-lag/latency adaptation and zero-PII audit/telemetry.
- **`gh-ost` Orphan Shadow Table Discovery & Safe Cleanup (`ghost_orphan_cleanup`)**: Adds fresh Operator Session `GET /databases/{id}/maintenance/ghost-orphans` (MySQL-only 3-layer active-migration exclusion + mandatory `>=24h` cooldown + pre-drain assessment) and throttled pre-drain + `DROP TABLE IF EXISTS` cleanup execution strictly bounded to `^_(.+)_(gho|ghc|del)$`.

### Historical Notes: `v1.23.0` (`00075` — Schema Advanced `74 -> 75`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00075_preflight_approvals_and_scheduled_exec.sql` creates three purely additive InnoDB tables (`change_preflight_reports`, `approval_workflow_policies`, `approval_workflow_steps`), adds nullable/defaulted scheduled execution columns and index `idx_cr_scheduled_due` to `change_requests`, seeds zero rows, and includes guarded rollback procedure `guard_v123_down`. Existing `v1.22.x` replicas remain compatible while the schema advances to `75` **provided no multi-stage approval workflow policies are enabled and no scheduled SQL executions are armed during mixed-version rollout**; take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Safe Rolling-Upgrade Ordering (`v1.22.x -> v1.23.0`)**: Legacy `v1.22.x` replicas do not evaluate `approval_workflow_steps` (a `v1.22.x` decision writer handling a `pending_approval` ticket would finalize it directly without advancing remaining stages) and do not run `ScheduledChangeExecWorker`. Keep custom `approval_workflow_policies` disabled (or uncreated) and do **not** arm scheduled SQL executions until **every** API and worker replica is running `v1.23.0+`.
- **3-Second Change Pre-Flight Engine & MCP Tool #41**: Adds bounded 3-second concurrent 8-check `GET /changes/{id}/preflight` & `GET /changes/{id}/preflight/history` (`ops:read` personal token + Operator Session, strictly read-only, zero PII/SQL leakage), `POST /changes/{id}/preflight` (`201`, immutable report + `change.preflight_checked` audit), `GET /sql-rollouts/{id}/stages/{stageOrdinal}/preflight`, and `run_change_preflight` in `controlhub-mcp` (`40 -> 41` tools).
- **Configurable Multi-Stage Approval Workflows**: Adds fresh global-admin `/admin/approval-workflows` (`GET`/`POST`, `/{id}` `PUT`/`DELETE`) wired into Change Requests, Data Export Requests, Query Access Requests (`scope=approvable`), and IM interactive cards (`stepOrder` anti-replay), with strict non-production low-risk-only `autoApprove` safety bounds and 100% single-stage fallback when no policy matches.
- **Scheduled Maintenance Window Auto-Execution**: Adds fresh human non-viewer `POST /changes/{id}/execution/schedule` & `/cancel` backed by the HA `ScheduledChangeExecWorker` (`FOR UPDATE SKIP LOCKED`, `held_freeze`/`held_lag`/`held_busy`/`dispatched`, `change.schedule_held` outbox alert).

### Historical Notes: `v1.22.1` (Zero New Schema Migrations — Schema Remained `74`)
- **Drop-In Rolling Upgrade from `v1.22.0`**: `v1.22.1` introduces **zero new SQL migrations** (`schemaVersion` stays at `74`) and zero breaking API, CLI, or Helm value changes. Replicas can roll forward or back cleanly between `v1.22.0` and `v1.22.1` without schema changes. (Upgrades from `v1.21.0` or earlier still apply `00074_db_health_profile_and_table_lifecycle.sql` as documented below.)
- **Health Profile & Table Lifecycle UX Polish**: Adds a `1,000`-row minimum threshold (`GREATEST(count, modify_count) >= 1000`) to TiDB `tidb_stale_stats` detection so tiny seed/lookup tables are not noisily flagged while bulk-loaded un-analyzed tables are still caught; emits engine-aware PostgreSQL canonical DDL change summaries (`"Normalized DDL changed (volatile table options excluded)."`); and anchors `deploy/demo/seed.sh` multi-day size/capacity curves dynamically to real container storage (`68% -> 97%`) to eliminate post-sweep cliff drops.

### Historical Notes: `v1.22.0` (`00074` — Schema Advanced `73 -> 74`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00074_db_health_profile_and_table_lifecycle.sql` creates four purely additive InnoDB tables (`db_health_scoring_policies`, `db_health_profile_snapshots`, `db_table_size_snapshots`, `db_table_schema_snapshots`) with `ON DELETE RESTRICT` foreign keys, zero auto-seeded rows, and guarded rollback procedure `guard_v122_down`. Existing `v1.21.0` replicas remain compatible while the schema advances to `74`; take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Cross-Engine Database Health Profile, Scoring Governance, Capacity Forecast & Daily Digest**: Adds `GET /databases/health-summary`, `GET /databases/{id}/health-profile` (`ops:read`, operator-only throttled `refresh=true`), and fresh global-admin `/admin/db-health-scoring-policies` (`GET`/`PUT`/`DELETE`) across MySQL/Percona/MariaDB, TiDB, and PostgreSQL, with 5-dimension deterministic 0–100 scoring, linear-regression capacity runway forecasting, 24h hot/cold diurnal profiling, and additive `healthProfileSummary`/`topScoreDrops`/`topCapacityRisks` in `DBHealthDigestSummary`.
- **Single-Table Full Lifecycle Timeline & 40-Tool MCP**: Adds `GET /databases/{id}/tables/lifecycle` (`ops:read`, operator-only throttled `refresh=true`) aggregating storage/row curves, noise-filtered canonical DDL version diffs, scoped SQL changes/rollouts/executions/disclosure audits, and `BlastRadiusService` upstream services with redacted stubs, plus `get_db_health_profile` and `get_table_lifecycle_timeline` in `controlhub-mcp` (`38 -> 40` tools).

### Historical Notes: `v1.21.0` (`00073` — Schema Advanced `72 -> 73`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00073_forensics_and_table_workload.sql` creates four purely additive InnoDB tables (`db_table_workload_snapshots`, `db_table_workload_status`, `incident_forensics_snapshots`, and `incident_forensics_capture_claims`) with `ON DELETE RESTRICT` foreign keys and guarded rollback procedure `guard_v121_down`. Existing `v1.20.2` replicas remain compatible while the schema advances to `73`; take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Alert Auto-Forensics Black Box & Deterministic RCA**: Captures bounded read-only (`<= 5s`) forensics snapshots automatically after incident creation/escalation (`AlertIntakeService` post-TX and DB diagnostics auto-incidents) with 90s per-target storm cooldown, deterministic 9-rule RCA (`0..100` confidence), `forensics_captured` timeline events, scoped/MFA-protected `GET /incidents/{id}/forensics` (`ops:read` + `wholeInstanceRedacted`/`resourceRestricted`), and operator-session-only `POST /incidents/{id}/forensics/capture`.
- **Cross-Engine Table Workload & AST Write-Storm Attribution**: Adds `GET /databases/{id}/workload` (`ops:read`, operator-only `refresh=true` with 15s throttle) across MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB using AST write-target attribution (`vitess/sqlparser` and WASM `go-pgquery`) that distinguishes write-target tables from read-only joined tables, plus `get_incident_forensics` and `get_db_workload_attribution` in `controlhub-mcp` (`36 -> 38` tools).

### Historical Notes: `v1.20.2` (Zero New Schema Migrations — Schema Remained `72`)
- **Drop-In Rolling Upgrade from `v1.20.1`**: `v1.20.2` introduced **zero new SQL migrations** (`schemaVersion` stayed at `72`) and zero breaking CLI or Helm value changes. Replicas could roll forward or back cleanly between `v1.20.1` and `v1.20.2` without schema changes.
- **SQL Change Authoring Guard & Approver Context (`215` Error Codes)**: Adds `409 change_sql_precheck_required` on `POST /changes/{id}/submit` for `database_ddl`/`database_dml` changes lacking an attached precheck, optional inline `sqlPrecheck` on `POST /changes`, `POST /changes/{id}/withdraw`, draft `executionKind`/`resourceId` editing on `PATCH /changes/{id}`, TiDB precheck support, scoped `GET /query-access-requests/{id}`, per-environment SQL audit rules across all authoring/ingest paths, UTC timestamp normalization on `runbook_executions`, aligned CMDB `ciCompletenessRate`, actionable ClickHouse guard messages, standalone/primary DB topology role classification, and refreshed `deploy/demo/seed.sh`.

### Historical Notes: `v1.20.1` (Zero New Schema Migrations — Schema Remained `72`)
- **Console Dual Workspace Switcher (`ControlHub-Frontend v1.20.1`)**: Paired the embedded single-binary Console SPA with `v1.20.1`'s Dual Workspace Switcher separating **Database Studio** and **SRE & Ops** workflows in the Console sidebar.

### Historical Notes: `v1.20.0` (Zero New Schema Migrations — Schema Remained `72`)
- **Drop-In Rolling Upgrade from `v1.19.0`**: `v1.20.0` introduced **zero new SQL migrations** (`schemaVersion` stayed at `72`) and zero breaking API, CLI, or Helm value changes.
- **Read-Only Admin Onboarding Hub Summary (`GET /admin/onboarding/summary`)**: Added fresh global-administrator operator-session-only `GET /admin/onboarding/summary` (`Cache-Control: no-store`, rejecting machine credentials with `403 machine_scope_denied`) returning strictly non-secret `serverVersion`, `environmentMode`, boolean `runtimeFlags`, and aggregate `assets` / `integrations` counts.
- **Enterprise Onboarding Guide & 6-Engine Local Playground**: Added `docs/company-onboarding.md` for Day-1 production adoption and `deploy/demo/` for local-only 6-engine evaluation (never deploy `deploy/demo/` in production).

### Historical Notes: `v1.19.0` (`00072` — Schema Advanced `71 -> 72`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00072_pg_repack_runner_mode.sql` widens `execution_mode` `CHECK` constraints across `change_sql_execution_plans` (`chk_csep_mode`), `change_sql_executions` (`chk_cse_mode`), `sql_rollout_pipeline_stage_targets` (`chk_srpst_exec_mode`), and `sql_rollout_run_targets` (`chk_srrt_exec_mode`) to admit `pg_repack` (zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`, and wait until all API/worker replicas and opted-in `controlhub-ddl-runner` instances run `v1.19.0+` before admitting `pg_repack` plans.
- **PostgreSQL Deep Diagnostics & Controlled `pg_repack` Runner**: Extends PostgreSQL diagnostics and `pg-maintenance-advisor` with MultiXact wraparound (`mxidAge`/`pg_mxid_wraparound`), top-10 freeze-age tables, and `idle in transaction` telemetry, and adds controlled `pg_repack` pull-runner mode (server-forced `noKillBackend: true`, ephemeral `0600` `PGPASSFILE`, zero shell interpolation).
- **Guarded Rollback (`00072 -> 00071`)**: Roll all replicas back to `v1.18.0` before running `controlhub migrate down-one`. `guard_v119_down` refuses rollback with `SQLSTATE '45000'` while any `pg_repack` execution, plan, rollout target, `db_ddl_runners.allowed_modes_json`, or `db_execution_credentials.allowed_modes_json` entry exists.

### Historical Notes: `v1.18.0` (`00071` — Schema Advanced `70 -> 71`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00071_im_approval_and_digest_extensions.sql` widens `ops_scheduled_jobs.chk_sched_jobs_kind` and `ops_scheduled_job_runs.chk_sched_runs_kind` to admit `db_health_digest` (zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **IM Approval Closed Loop, Daily DB Health Digest & PII Discovery Closed Loop**: Extends non-production IM interactive approval cards and `/api/v1/im-callbacks/{callbackKey}` to `data_export_ticket` and `query_access_request` (with real `ConsoleOrigin` DingTalk deep-links), adds HA `db_health_digest` and `GET /ops/db-health-digest/preview`, and feeds `schema_catalog_notes` into PII discovery with one-click `masked_no_copy` creation.
- **Guarded Rollback (`00071 -> 00070`)**: Roll all replicas back to `v1.17.0` first; `guard_v118_down` refuses rollback with `SQLSTATE '45000'` while any `db_health_digest` scheduled job or run row exists.

### Historical Notes: `v1.17.0` (`00070` — Schema Advanced `69 -> 70`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00070_query_disclosure_reveal_grants.sql` adds `utf8mb4_0900_bin` `schema_name`, `object_name`, and `column_name` columns, composite index `idx_qar_reveal_active`, and widened `chk_qar_kind`, `chk_qar_requested_duration`, `chk_qar_approved_duration`, and `chk_qar_scope_by_kind` constraints on `query_access_requests` (admitting `disclosure_reveal` and `15`/`30`-minute durations; zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Temporary Plaintext Reveal Grants & Masked Column Provenance**: Adds human-operator-session-only column-scoped `disclosure_reveal` grants (`15|30|60|240` min) enforced strictly per caller across MySQL/TiDB and PostgreSQL (never for machine tokens or data exports) and surfaces optional source/grant metadata on `QueryResultColumn`.
- **Guarded Rollback (`00070 -> 00069`)**: Roll all replicas back to `v1.16.1` first; `guard_v117_down` refuses rollback with `SQLSTATE '45000'` while any `disclosure_reveal`, column-scoped, or short-duration (`15`/`30` min) row exists in `query_access_requests`.

### Historical Notes: `v1.16.1` (Zero New Schema Migrations — Schema Remained `69`)
- **Drop-In Rolling Upgrade from `v1.16.0`**: `v1.16.1` introduced **zero new SQL migrations** (`schemaVersion` stayed at `69`) and zero breaking API, CLI, or Helm value changes.
- **Agent Bridge Pi Startup Isolation & Redacted Diagnostics**: Pairs release packaging with `controlhub-agent-bridge v1.16.1` sanitizing ephemeral Pi `settings.json` (`--no-extensions --extension builtin:mcp`), adding secret-redacted stderr diagnostics, and rejecting explicit `"subject": null` in agent context envelopes.

### Historical Notes: `v1.16.0` (Zero New Schema Migrations — Schema Remained `69`)
- **Drop-In Rolling Upgrade from `v1.15.0`**: `v1.16.0` introduced **zero new SQL migrations** (`schemaVersion` stayed at `69`) and zero breaking API, CLI, or Helm value changes.
- **PostgreSQL Table Bloat, Autovacuum & Index Advisor (`GET /databases/{id}/pg-maintenance-advisor`)**: Adds human-operator-session-only read-only PostgreSQL system-catalog analysis (`pg_stat_user_tables`, `pg_stat_user_indexes`, `pg_index`, `pg_constraint`) inside a read-only transaction with live `AccessScope`, production MFA, endpoint drift refusal, and zero user row or raw SQL text access.

### Historical Notes: `v1.15.0` (`00069` — Schema Advanced `68 -> 69`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00069_data_dictionary_notes_and_favorites.sql` creates `schema_catalog_notes` (unique `(resource_id, database_name, schema_name, table_name, column_name)` with `utf8mb4_0900_bin` identity columns) and `user_favorite_tables` (zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Global Data Dictionary, Team Notes, Favorite Tables & ER Graph**: Adds `/schema-catalog/notes`, `/me/favorite-tables` (100/user cap), enhanced `/query-schema-search` & `/schema-catalog/search`, and `GET /query-targets/{id}/er-graph` with physical FKs and deterministic `*_id` inferred edges.
- **Guarded Rollback (`00069 -> 00068`)**: Roll all replicas back to `v1.14.0` first; `guard_v115_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `schema_catalog_notes` or `user_favorite_tables`.

### Historical Notes: `v1.14.0` (`00068` — Schema Advanced `67 -> 68`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00068_sql_audit_rule_policies.sql` creates `sql_audit_rule_policies` (`PRIMARY KEY (environment_id, rule_code)`, `environment_id = 0` for Global Default, zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Configurable Per-Environment SQL Audit Rule Engine**: Expands `internal/sqllint` to 23 closed rules with 3-tier inheritance (`builtin -> global_override -> environment_override`), locked fail-closed rules (`RCE_FILE_EXFIL`, `PRIVILEGE_ESCALATION`, `SQL_PARSE_ERROR`), `GET /sql-audit-rules`, and fresh global-admin `PUT /admin/sql-audit-rules` / `POST /admin/sql-audit-rules/reset`.
- **Guarded Rollback (`00068 -> 00067`)**: Roll all replicas back to `v1.13.1` first; `guard_v114_down` refuses rollback with `SQLSTATE '45000'` while any policy override row exists in `sql_audit_rule_policies`.

### Historical Notes: `v1.13.1` (Zero New Schema Migrations — Schema Remained `67`)
- **Drop-In Rolling Upgrade from `v1.13.0`**: `v1.13.1` introduced **zero new SQL migrations** (`schemaVersion` stayed at `67`) and zero breaking API, CLI, or Helm value changes.
- **AI Assistant 2.1, Pi Native MCP & Dual-Binary Installer**: Adds `page_assistant` / `console_assistant` context handling, ephemeral `0700` `--agent-dir` + env-interpolated `0600` `mcp.json` wiring for `PiRPCAdapter`, hot-reloadable `/v1/mcp/configure`, and `?component=bridge|mcp` co-installation via `GET /agent-bridge/binary/{os}/{arch}`.

### Historical Notes: `v1.13.0` (`00067` — Schema Advanced `66 -> 67`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00067_user_avatar_and_presence.sql` adds `users.avatar_key` (`VARCHAR(64) NOT NULL DEFAULT ''`) and creates `user_presence_sessions` and `user_presence_daily_minutes` (zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Agent Bridge 2.0, Operator Profiles, Presence & Optional Stateless AI Proxy (`214` Error Codes)**: Adds native Pi RPC adapter, Codex model/effort/ephemeral options, one-click installer routes, 40-key `/me/profile` avatars, UTC minute-deduplicated `/presence*`, and optional SSRF-guarded `POST /ai-assistant/proxy/chat`.
- **Guarded Rollback (`00067 -> 00066`)**: Roll all replicas back to `v1.12.1` first; `guard_v113_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `user_presence_daily_minutes` or any user has a non-empty `users.avatar_key`.

### Historical Notes: `v1.12.1` (Zero New Schema Migrations — Schema Remained `66`)
- **Drop-In Rolling Upgrade from `v1.12.0`**: `v1.12.1` introduced **zero new SQL migrations** (`schemaVersion` stayed at `66`) and zero breaking API, CLI, or Helm value changes.
- **Workbench & Governance Hardening**: Adds scoped `GET /db-execution-credentials`, bulk `PUT /query-disclosure-policies/bulk`, `POST /changes` optional `executionKind`, `includeSystem` slow-query noise filter, server-resolved blocked-column `details` map on `403 query_result_disclosure_blocked`, and expanded PII auto-discovery patterns.

### Historical Notes: `v1.12.0` (`00066` — Schema Advanced `65 -> 66`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00066_governed_data_export_tickets.sql` creates `data_export_requests` (`ON DELETE RESTRICT` FKs, bounded `CHECK` constraints) and `data_export_artifacts` (`MEDIUMBLOB` Vault-sealed ZIPs up to 12 MiB, `ON DELETE CASCADE`; zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Governed Asynchronous Data Export Tickets (`211` Error Codes)**: Adds human-only `/data-exports*` with binary Vault envelope sealing (`CHB1`/`CHBE`), two-person approval + production Step-Up TOTP, multi-engine read-only streaming across MySQL/Percona/MariaDB, TiDB (with Error `1235` `READ ONLY` fallback), and PostgreSQL, `[MASKED]` enforcement, and immediate ciphertext purge on consume/revoke/expiry.
- **Guarded Rollback (`00066 -> 00065`)**: Roll all replicas back to `v1.11.0` first; `guard_v112_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `data_export_artifacts` or `data_export_requests`.

### Historical Notes: `v1.11.0` (`00065` — Schema Advanced `64 -> 65`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**: Migration `00065_db_slow_query_snapshots.sql` creates `db_slow_query_snapshots` (generation-isolated `utf8mb4_0900_bin` `schema_name`, `ON DELETE RESTRICT` FK, reset-safe nullable delta columns; zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **Top SQL Slow Query Digest, Δ Trends & Governed Index Drafts**: Adds fresh operator-session-only `GET /databases/{id}/slow-queries/top`, `GET /databases/{id}/slow-queries/trends`, and strict single-statement index draft creation via `POST /databases/{id}/slow-queries/draft-index-change` across MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB.
- **Guarded Rollback (`00065 -> 00064`)**: Roll all replicas back to `v1.10.2` first; `guard_v111_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `db_slow_query_snapshots`.

### Historical Notes: `v1.10.2` & `v1.10.1` (Zero New Schema Migrations — Schema Remained `64`)
- **Drop-In Rolling Upgrades from `v1.10.0`**: Neither `v1.10.1` nor `v1.10.2` introduced SQL migrations (`schemaVersion` stayed at `64`) or breaking API/CLI/Helm changes. `v1.10.1` added GitHub-style normalized `CREATE TABLE` snapshots, per-table `combinedAlter`, and explicit `tableNames[]` pushdown to Schema Diff; `v1.10.2` removed duplicate `/usr/share/zoneinfo` from `Dockerfile` (`< 16 MiB` compressed image via embedded `time/tzdata`).

### Historical Notes: `v1.10.0` (`00064`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**:
  - Migration `00064_gitops_rollout_pipelines_and_mcp_governance.sql` creates 8 tables (`gitops_sql_integrations`, `gitops_sql_deliveries`, `gitops_sql_revisions`, `sql_rollout_pipelines`, `sql_rollout_pipeline_stages`, `sql_rollout_pipeline_stage_targets`, `sql_rollout_runs`, `sql_rollout_run_targets`) and adds nullable `actor_machine_principal_id` columns on `change_requests`, `change_sql_prechecks`, and `query_access_requests`. Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **10-Table Credential Vault & KMS Parity**:
  - `gitops_sql_integrations` is Vault-sealed secret table #10 (webhook signing secret + optional status writeback token). `controlhub doctor --json` Check #4 (`credential_vault`) and `controlhub vault rewrap` automatically cover all 10 tables.
- **Zero-DB-Scrape Observability**:
  - Adds 5 closed-cardinality Prometheus metric families (`controlhub_schema_diff_total`, `controlhub_disclosure_discovery_total`, `controlhub_gitops_webhooks_total`, `controlhub_rollout_runs_total`, `controlhub_mcp_governed_actions_total`), alert group `controlhub.gitops_rollout`, and Grafana dashboard `version: 7` (Row 10, 39 panels).
- **Guarded Rollback (`00064 -> 00063`)**:
  - Roll all application replicas back to `v1.9.0` **before** attempting schema rollback. `guard_v110_down` refuses rollback with `SQLSTATE '45000'` while any v1.10.0 GitOps integration, revision, rollout pipeline, rollout run, or agent-attributed row exists.

### Historical Notes: `v1.9.0` (`00063` — Schema Advanced `62 -> 63`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**:
  - Migration `00063_sql_change_execution_engine.sql` creates 5 InnoDB tables (`db_execution_credentials`, `change_sql_execution_plans`, `db_ddl_runners`, `change_sql_executions` with generated `active_lock_key` unique index `uk_cse_active_target_db`, and `change_sql_execution_steps`) and alters `change_requests` (`change_type` widened for `database_dml`, `execution_kind`, and `approved_sql_execution_plan_id`; zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **9-Table Credential Vault & KMS Parity**:
  - `db_execution_credentials` is Vault-sealed secret table #9 (AAD `db-exec-cred:<secret_ref>`), isolated from Query Workbench and DB Diagnostics credentials. `controlhub doctor --json` Check #4 (`credential_vault`) and `controlhub vault rewrap` automatically cover all 9 tables, preserving `policy_version` across pure key rotations.
- **Controlled SQL Execution & Pull-Mode `controlhub-ddl-runner` (`187` Error Codes)**:
  - Adds bounded/batched DML (`dml_single_tx`, `dml_batched`), native online DDL (`mysql_instant`, `mysql_inplace`, `pg_safe_ddl`, `tidb_native_ddl`), optional SSRF-guarded DeltaScope Server HTTP audit, pull-mode `controlhub-ddl-runner` (`mysql_ghost` + exact session-GTID `binlogviz flashback`), 8 execution Prometheus metrics, alert group `controlhub.sql_execution`, and Grafana dashboard `version: 6` (Row 9, 35 panels).
- **Guarded Rollback (`00063 -> 00062`)**:
  - Roll all application replicas back to `v1.8.0` **before** attempting schema rollback. `guard_v190_sql_exec_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `change_sql_execution_steps`, `change_sql_executions`, `change_sql_execution_plans`, `db_ddl_runners`, or `db_execution_credentials`, or while any `change_requests` row uses `database_dml`, `execution_kind <> 'manual'`, or `approved_sql_execution_plan_id IS NOT NULL`.

### Historical Notes: `v1.8.0` (`00062` — Schema Advanced `61 -> 62`)
- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**:
  - Migration `00062_db_diagnostics_and_remediation.sql` creates 5 InnoDB tables (`db_diagnostic_credentials`, `db_diagnostic_targets`, `db_diagnostic_target_generations`, `db_diagnostic_snapshots`, `db_remediation_actions`) and widens `ops_scheduled_jobs.chk_sched_jobs_kind` and `ops_scheduled_job_runs.chk_sched_runs_kind` to admit `db_diagnostics_sweep` (zero seed rows). Take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **8-Table Credential Vault & KMS Parity**:
  - `db_diagnostic_credentials` is Vault-sealed secret table #8 (AAD `db-diag-cred:<credential_kind>:<secret_ref>`), isolated from Query Workbench credentials. `controlhub doctor --json` Check #4 (`credential_vault`) and `controlhub vault rewrap` automatically cover all 8 tables.
- **Multi-Engine Diagnostics, HA Sweep & Controlled Session Remediation (`167` Error Codes)**:
  - Adds safe-by-construction MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB v7.5+/v8.5+ diagnostics collectors (zero raw SQL or `LOCK_DATA` exposure), optional SSRF-guarded `BinlogServer`/`TiCDC` HTTP integrations, HA `db_diagnostics_sweep` with deduplicated auto-incidents, and two-phase Step-Up TOTP session remediation (`GET/POST /databases/{id}/remediations`).
- **Guarded Rollback (`00062 -> 00061`)**:
  - Roll all application replicas back to `v1.7.0` **before** attempting schema rollback. `guard_v180_db_diag_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `db_remediation_actions`, `db_diagnostic_snapshots`, `db_diagnostic_targets`, `db_diagnostic_target_generations`, or `db_diagnostic_credentials`, or while any `db_diagnostics_sweep` scheduled job or job run exists.

### Historical Notes: `v1.7.0` (`00061`)

ControlHub supports direct sequential schema upgrades across versions (`v0.8.0` `00048` -> `v0.9.0` `00049` -> `v1.0.0` `00050` -> `v1.1.0` `00051` + `00052` -> `v1.2.0` `00053` + `00054` -> `v1.3.0` `00055` + `00056` -> `v1.3.1` `00056` -> `v1.4.0` `00057` + `00058` -> `v1.5.0` `00059` -> `v1.5.1` `00059` -> `v1.6.0` `00060` -> `v1.7.0` `00061`), verified against real MySQL 8.0/8.4 in `TestCrossVersionUpgrade_V080_To_V090_To_V100_AndRollback` (including `61 -> 60 -> 61`, `61 -> 59 -> 61`, `61 -> 54 -> 61`, `61 -> 52 -> 61`, `61 -> 50 -> 61`, and `controlhub doctor --json`).

### What Changes in `v1.7.0` (`00061`)

- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**:
  - Migration `00061_sql_change_prechecks_and_team_snippets.sql` creates `change_sql_prechecks` and `team_sql_snippets` and adds nullable `change_requests.approved_sql_precheck_id` (`FK -> change_sql_prechecks(id) ON DELETE RESTRICT`). Existing `change_requests.spec_sha256` calculation is completely untouched so all `v1.3.0..v1.6.0` change requests upgrade cleanly. Because MySQL DDL is non-transactional, take a consistent logical/snapshot backup (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up`.
- **SQL Change Lint & Two-Tier Zero-Write Read-Only Impact Precheck (`00061`)**:
  - Adds operator-session-only `POST /changes/sql-lint`, `GET/POST /changes/{id}/sql-prechecks`, and `GET /changes/{id}/sql-prechecks/{precheckId}`. Static linting is pure-Go (`vitess/sqlparser` for MySQL/TiDB, WASM `wasilibs/go-pgquery` for PostgreSQL); optional live target impact inspection runs strictly read-only (`ReadOnly: true` + `Rollback()`) outside the control-plane DB transaction (Tier A parameterized `information_schema`/`pg_catalog` metadata + Tier B double-guarded synthesized `SELECT 1 FROM ... WHERE ...` `EXPLAIN FORMAT=JSON`; raw DDL/DML and `EXPLAIN ANALYZE` are never sent to target DBs).
  - Enforces an admin-only anti-TOCTOU critical-finding approval gate (`acknowledgeCriticalSql: true` + exact `criticalPrecheckId`, else `409 change_sql_critical_ack_required`) when a change's latest SQL precheck carries critical findings (automatically blocking one-click IM approval of critical SQL changes while preserving 100% `v1.3.0` behavior for changes without prechecks).
- **Governed Team SQL Snippet Library (`00061`)**:
  - Adds `team_sql_snippets` with generated `scope_uniqueness_key = COALESCE(owning_team_id, 0)` (eliminating MySQL `NULL != NULL` duplicate global names), optimistic `version` locking (`409 team_snippet_conflict`), live `AccessScope` isolation, global-admin-only `isGlobal`, and mandatory read-only single-`SELECT` AST validation across `mysql`, `tidb`, `postgresql`, and `clickhouse`. Zero rows are auto-seeded during migration.
- **Zero-DB-Scrape Metrics & Observability Pack**:
  - Adds 3 closed-enum Prometheus metric families (`controlhub_sql_prechecks_total`, `controlhub_sql_precheck_duration_seconds`, `controlhub_team_snippets_total`), rule group `controlhub.sql_precheck` (2 rules identically in `deploy/observability/prometheus-alerts.yaml` and `deploy/observability/prometheus-rules.yml`, totaling 8 groups / 25 rules), and Grafana dashboard `version: 4` (29 panels across 7 rows).
- **Guarded Rollback (`00061 -> 00060`)**:
  - Roll all application replicas back to `v1.6.0` **before** attempting schema rollback. `guard_v170_phase3_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `change_sql_prechecks` or `team_sql_snippets`, or while any `change_requests.approved_sql_precheck_id IS NOT NULL`. Reconcile or restore from your pre-upgrade backup instead of bypassing the guard.

### Historical Notes: `v1.6.0` (`00060`)

- **Pre-Upgrade Backup Requirement (Non-Transactional MySQL DDL)**:
  - Migration `00060_scheduler_expiry_radar_and_status_page.sql` executes multiple MySQL DDL statements (`ALTER TABLE` on `resource_probe_configs`, `machine_principal_credentials`, `query_access_requests`, and `incidents` plus 6 `CREATE TABLE` statements). Because MySQL DDL causes implicit commits and is **non-transactional**, operators **MUST take a consistent pre-upgrade snapshot or logical backup** (`mysqldump --single-transaction --routines --triggers`) before running `controlhub migrate up` so recovery is clean if a migration is interrupted mid-flight.
- **Built-In HA Scheduler, Pure-Go TLS Scanner & Unified Expiry Radar (`00060`)**:
  - Adds `ops_scheduled_jobs`, `ops_scheduled_job_runs`, `resource_tls_certificates`, `expiry_alert_dispatches`, `resource_probe_configs.target_host`, expiry indexes on `machine_principal_credentials` and `query_access_requests`, and partial-unique `incidents.open_internal_group_key`. Zero jobs are auto-seeded during migration.
  - `CONTROLHUB_BUILTIN_SCHEDULER` defaults to `"on"` (idle polling performs one indexed `10s` query with zero network I/O until jobs are configured). In-process server probes fail closed on RFC1918/ULA/CGNAT by default (`CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE=off`); for internal VPC probing, prefer `CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS` (which acts as a **strict exclusive allowlist** when non-empty and never overrides always-denied loopback/link-local/IMDS ranges).
- **Authenticated Internal Service Status Page & Curated Stakeholder Updates (`00060`)**:
  - Adds `status_page_components` (global-admin opt-in `/admin/status-page/components*`), `incident_status_updates` (scoped `/incidents/{id}/status-updates*`), and strictly redacted `GET /status/overview` accessible to ALL active authenticated users (`admin`, `editor`, `viewer`, `global`, `scoped`).
- **Observability Pack, Helm Chart & `controlhub doctor` Check #11**:
  - Adds 5 zero-DB-scrape scheduler/probe/TLS/expiry Prometheus metric families, rule group `controlhub.scheduler` (3 rules in both `deploy/observability/prometheus-alerts.yaml` and `deploy/observability/prometheus-rules.yml`), Grafana dashboard `version: 3` (27 panels / 6 rows), Helm `builtinScheduler` values, and `controlhub doctor` Check #11 (`builtin_scheduler`).
- **Guarded Rollback (`00060 -> 00059`)**:
  - Roll all application replicas back to `v1.5.1` **before** attempting schema rollback. `guard_v160_phase2_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `ops_scheduled_jobs`, `ops_scheduled_job_runs`, `resource_tls_certificates`, `expiry_alert_dispatches`, `status_page_components`, `incident_status_updates`, or while any `resource_probe_configs.target_host IS NOT NULL`. Reconcile or restore from your pre-upgrade backup instead of bypassing the guard.

### Historical Notes: `v1.5.1` (Zero New Schema Migrations — Schema Remained `59`)

- **Drop-In Patch Upgrade from `v1.5.0`**: `v1.5.1` introduces **zero new SQL migrations** (`schemaVersion` remains `59`) and zero breaking API/CLI/Helm changes. Replicas can roll forward or back seamlessly between `v1.5.0` and `v1.5.1`.
- **Zero-K8s Turnkey Deployment & `controlhub init`**: Adds the hardened production Docker Compose kit (`deploy/compose/` with Caddy TLS, standalone `deploy/observability/prometheus-rules.yml`, and optional `--profile observability` + `--profile vault`), hardened Linux VM `systemd` packaging (`deploy/systemd/`), and pure-Go `controlhub init` CLI for generating `0600` CSPRNG secrets without ever printing secrets to stdout/stderr.
- **Helm & Telemetry Hardening (`P2-1`..`P2-5`)**: Supports bare integer `kms.unwrapCacheTtl: 0` plus `extraVolumes`/`extraVolumeMounts` in `charts/controlhub`, refines escalation/alert/compliance telemetry counters (excluding `400` compliance export validation typos from `result="failed"`), and tightens compliance string sanitization boundaries (`dev1.*`/`rev1.*` preserved while embedded free-text HTTP(S) URLs are redacted).

### Historical Notes: `v1.5.0` (`00059`)

- **SOC2 / ISO27001 Enterprise Compliance Audit Center (`00059`)**:
  - Adds immutable `compliance_evidence_exports` export ledger (`ON DELETE RESTRICT`, SHA-256 `CHAR(64)` digest columns, guarded `Down` procedure `guard_v150_compliance_down`) and time-leading export indexes `query_executions.idx_query_executions_created (created_at, id)` and `query_access_requests.idx_qar_created (created_at, id)`.
  - Exposes fresh global admin (`Cache-Control: no-store`, machine credentials rejected with `403 machine_scope_denied`) `GET /admin/compliance/posture`, `GET /admin/compliance/evidence-packs`, and `POST /admin/compliance/evidence-packs` (deterministic `<= 90d`, `<= 10,000` rows/artifact, `<= 12 MiB` `.zip` archives with `manifest.json` per-file SHA-256 + `rootHash` and fail-closed self-audit).
- **External Envelope KMS Provider (`ev1.`) & 7-Table Lock-Free Vault Rewrap**:
  - Supports zero-SDK pure-Go envelope DEK wrapping via `vault_transit`, `aws_kms`, and `http_kms` (default remains local `env` `cv1.` AES-256-GCM keyring). Zero schema `ALTER` is required on ciphertext or `*_key_id` columns.
  - Completes **7-table** Vault rewrap coverage (`query_credential_secrets`, `governance_webhooks`, `user_mfa_totp`, `alert_integrations`, `runbook_targets`, `im_callback_configs`, `ci_integrations`) via both `controlhub vault rewrap` and fresh global admin `POST /admin/security/vault/rewrap`, using lock-free Compare-And-Swap (`WHERE id = ? AND <ct> = ?`) so external KMS RPCs never hold InnoDB row locks.
  - Adds fresh global admin `GET /admin/security/kms-status` and `POST /admin/security/kms-test`, upgrades `controlhub doctor` Check #4 (`credential_vault`) across all 7 secret tables, and adds Check #10 (`kms_provider`).
  - **Rolling-Upgrade Order**: Roll **all** API/worker replicas to `v1.5.0` BEFORE enabling an external KMS provider or rewrapping existing `cv1.` rows to `ev1.` (earlier `v1.4.0` replicas cannot decrypt `ev1.` envelopes).
- **Full `v1.2–v1.5` Zero-DB-Scrape Observability Pack & Helm KMS Support**:
  - Adds 12 closed-enum in-process Prometheus metric families covering alert intake, incidents, escalations, durable outbox, changes, runbooks, IM callbacks, CI webhooks, discovery runs, KMS ops + latency histogram, and compliance exports with zero SQL queries during `GET /metrics`.
  - Expands `deploy/observability/prometheus-alerts.yaml` (6 rule groups / 20 rules) and upgrades `deploy/observability/grafana-dashboard.json` (`version: 2`, 23 visualization panels across 5 collapsible rows). Re-apply both artifacts after upgrading.
  - Adds non-secret `kms:` configuration under `charts/controlhub/values.yaml` (all KMS secrets remain strictly inside `existingSecret`).
- **Guarded Rollback (`00059 -> 00058`)**:
  - `guard_v150_compliance_down` refuses rollback with `SQLSTATE '45000'` while any row exists in `compliance_evidence_exports`. If you enabled external KMS (`ev1.`), first follow the zero-downtime `external KMS -> env` rollback runbook below to rewrap all 7 tables back to `cv1.` before rolling replicas back to `v1.4.0`.

### Historical Notes: `v1.4.0` (`00057` & `00058`)

- **SRE MCP/BYOA, Postmortem Drafts & Service SLOs (`00057`)**:
  - Widens `machine_principal_credentials` scope array check from `1..8` to `1..16` for personal-only `ops:read` and `postmortem:draft` scopes, and adds `incident_postmortem_drafts`, `resource_health_probe_buckets`, and `service_slos`.
- **Zero-Trust IM Interactive Approval Callbacks (`00058`)**:
  - Adds `user_im_identities`, `im_callback_configs`, and `im_callback_nonces`.
  - **Setup**: As a fresh administrator, configure a channel via `POST /admin/im-callbacks` with an explicit `expectedTenantId` (Slack `team_id`, Feishu `tenant_key`, WeCom `CorpID`, or DingTalk `corpId`) and bind each eligible operator via `POST /admin/im-identities`. Point your IM provider's interactive callback URL to `POST /api/v1/im-callbacks/{callbackKey}`. Interactive Approve/Reject cards and callbacks apply **strictly to non-production (`staging`/`development`/`test`) low/medium risk approvals**; production, global, and high/critical requests stay Console + MFA only.
- **CI/CD Automated Deployment & Change Receipts (`00058`)**:
  - Adds `ci_integrations`, adds `service_deployments.actor_ci_integration_id` with a 3-way exclusive-or actor check, and widens `service_deployments.source_url` to `VARCHAR(512)`.
  - **Setup**: Create a channel via `POST /admin/ci-integrations` (store the one-time `chci_` secret in your CI secret manager) and configure your CI workflow to POST to `/api/v1/ci-webhooks/{integrationKey}` (`X-Hub-Signature-256` for GitHub Actions, `X-Gitlab-Token` for GitLab CI, `Authorization: Bearer chci_...` or `X-ControlHub-Signature-256` + `X-ControlHub-Timestamp` for ArgoCD/Generic).
  - **Vault Key Rotation**: `controlhub vault rewrap` now covers `query_credential_secrets`, `runbook_targets`, `governance_webhooks`, `im_callback_configs`, and `ci_integrations` in one shot. HTTP rotation endpoints `POST /admin/im-callbacks/rewrap` and `POST /admin/ci-integrations/rewrap` are also available for fresh administrators.
- **Pure-Go Read-Only Cloud Discovery (`controlhub collect cloud`, `00058`)**:
  - Widens `discovery_runs.source` check constraint to include `'cloud'`.
  - Supply read-only cloud credentials strictly via environment variables (never CLI flags):
    - **AWS**: `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, optional `AWS_SESSION_TOKEN`
    - **Aliyun**: `ALIBABA_CLOUD_ACCESS_KEY_ID`, `ALIBABA_CLOUD_ACCESS_KEY_SECRET`, optional `ALIBABA_CLOUD_SECURITY_TOKEN`
    - **TencentCloud**: `TENCENTCLOUD_SECRET_ID`, `TENCENTCLOUD_SECRET_KEY`, optional `TENCENTCLOUD_TOKEN`
    - **ControlHub collector token**: `CONTROLHUB_COLLECTOR_TOKEN` (`inventory:ingest`, plus `inventory:read` if resolving `--environment` by slug)
  - Example: `controlhub collect cloud --provider=aws --region=us-east-1 --environment=staging --auto-confirm` (specifying `--services=compute,rds` subset automatically sets `collectorScanResult=incomplete` so untouched peer CIs are never marked missing).
- **Guarded Rollback (`00058 -> 00056`)**:
  - Both `00058` and `00057` include guarded `Down` procedures (`SQLSTATE '45000'`) refusing rollback while rows exist in `user_im_identities`, `im_callback_configs`, `im_callback_nonces`, `ci_integrations`, CI-recorded or `>255`-char `service_deployments`, `cloud` `discovery_runs`, `incident_postmortem_drafts`, `resource_health_probe_buckets`, `service_slos`, or `>8`-scope machine credentials. Roll application pods back to `v1.3.1` first before reverting schema.

### Historical Notes: `v1.3.1` (Zero New Schema Migrations — Schema Remained `56`)

- **Zero DB Migrations (`schemaVersion: 56`) & Rolling-Upgrade Order**: `v1.3.1` introduces no new SQL migrations. However, newly created, updated, or rewrapped `governance_webhooks` rows are sealed as rotating Vault `cv1.` envelopes (`governance-webhook-url:<id>` / `governance-webhook-secret:<id>` AAD) which `v1.3.0` replicas cannot decrypt. **Complete rolling all API/worker replicas to `v1.3.1` before mutating webhooks or running `vault rewrap` / `POST /admin/webhooks/rewrap`.** Rollback to `v1.3.0` (`helm rollback`) is seamless only before any webhook is written or rewrapped as `cv1.`; once `cv1.` webhook ciphertexts exist, rolling back to `v1.3.0` requires restoring a pre-upgrade DB backup or re-saving affected webhooks on `v1.3.0`.
- **Governance Webhook Path-Secret Redaction & Vault Rewrap/Backfill (`POST /admin/webhooks/rewrap` & `controlhub vault rewrap`)**:
  - `governance_webhooks` URL and signing secret ciphertexts now seal under the rotating AES-256-GCM Vault keyring (`CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`) with per-row, per-column AAD while transparently decrypting legacy `wh1.` envelopes and earlier `JWT_SECRET`-only `cv1.derived-v1.` envelopes.
  - After all replicas are running `v1.3.1`, run `controlhub vault rewrap` (or invoke `POST /admin/webhooks/rewrap` as a fresh administrator) to backfill any pre-`00052` plaintext webhook rows into `url_ciphertext`, re-encrypt legacy `wh1.` / `cv1.derived-v1.` / legacy-key webhook ciphertexts under the active primary vault key, and re-redact stored Slack/Feishu/Lark/Discord path-embedded webhook tokens in `governance_webhooks.url`. `controlhub vault rewrap` covers `query_credential_secrets`, `runbook_targets`, and `governance_webhooks` atomically in one shot.
  - **Legacy `wh1.` / `derived-v1` CLI Requirement**: When running `controlhub vault rewrap` with `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` set against pre-`v1.3.1` `wh1.` rows (or rows previously sealed in `JWT_SECRET`-only mode), keep `JWT_SECRET` set in the CLI environment during the migration pass; omitting `JWT_SECRET` when `wh1.` rows exist fails closed with `legacy wh1 webhook ciphertext requires JWT_SECRET to decrypt`.
- **Dedicated Kubernetes Discovery Collector ServiceAccount (`charts/controlhub`)**:
  - When `k8sDiscoveryCollector.enabled=true`, the Helm chart now provisions a dedicated `ServiceAccount` (`<fullname>-k8s-discovery`, configurable via `k8sDiscoveryCollector.serviceAccount`) and binds `ClusterRoleBinding` strictly to that collector ServiceAccount so the main ControlHub API server `Deployment` never holds Kubernetes API read credentials even if `serviceAccount.automount` is changed.
- **Pre-`v1.1.0` Direct Upgrade Reminder (`environments.tier`)**:
  - Operators upgrading directly from pre-`v1.1.0` (`schemaVersion < 52`) who maintain custom non-production environments (such as `uat`, `preprod`, or `sandbox`) should verify `GET /environments` immediately after migration `00052` runs: unknown slugs default fail-closed to `tier='production'` and must be explicitly updated if they are non-production environments.

### What Changes in `v1.3.0` (`00055` & `00056`)

- **Change Governance, Maintenance/Freeze Windows & Governed Runbooks (`00055`)**:
  - Adds `governance_windows` (strictly separating `change_freeze` from alert-suppressing `alert_silences`), `change_requests` (two-person approval, anti-TOCTOU `spec_sha256`, DB-clock `approval_expires_at`, per-change audited admin emergency freeze override), `runbook_targets` (closed `webhook`/`k8s_api`/`ci_pipeline` target registry with Vault-sealed secrets and monotonic anti-TOCTOU `version`), `runbooks`, immutable `runbook_versions`, approval-pinned `runbook_executions`, `oncall_schedule_spec_versions` (backfilled from `oncall_schedules`), `ops_event_outbox.aggregate_type` FIFO isolation, and `VARBINARY(41)` kind-prefixed `alerts.suppressed_key`.
  - **Vault Key Rotation (`vault rewrap` & `POST /admin/runbook-targets/rewrap`)**: Rotating `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` via CLI `controlhub vault rewrap` automatically re-encrypts both `query_credential_secrets` and `runbook_targets` auth ciphertexts. Operators rotating keys via the HTTP API should invoke both `POST /admin/query-credential-secrets/rewrap` and `POST /admin/runbook-targets/rewrap` (neither bumps `runbook_targets.version`).
- **SRE Operations Dashboard Indexes & Discovery Run Projections (`00056`)**:
  - Adds time-leading composite indexes on `incidents`, `service_deployments`, `change_requests`, and `runbook_executions` backing scoped `{7d, 30d, 90d}` queries on `GET /ops/metrics/sre` and `GET /ops/metrics/sre/trends`.
  - Adds `discovery_runs` and `discovery_run_resources` populated atomically on every confirmed collector/manual ingestion to power scoped `GET /ops/discovery-runs`.
- **Read-Only Infrastructure Auto-Discovery Collectors (`controlhub collect k8s` & `controlhub collect host`)**:
  - Provision a service Machine Credential with `inventory:ingest` (and `inventory:read` if passing an environment slug instead of numeric ID) and supply it strictly via `CONTROLHUB_COLLECTOR_TOKEN` (never CLI flags).
  - `controlhub collect k8s` supports in-cluster ServiceAccount auth or `--kubeconfig` (strictly refusing `exec`/`auth-provider` plugins and `insecure-skip-tls-verify`) and reads ONLY non-secret K8s resources (`nodes`, `deployments`, `statefulsets`, `services`, `ingresses`). For Helm deployments, opt in via `k8sDiscoveryCollector.enabled=true` and optional `k8sDiscoveryCollector.createClusterRole=true`.
  - `controlhub collect host` uses pure-Go stdlib inspection (zero `exec.Command`) and defaults to `--scan-result incomplete` so multiple hosts sharing one collector principal never mark peers omitted.
- **Guarded Rollback (`00056 -> 00054`)**:
  - Both `00056` and `00055` include guarded `Down` procedures (`SQLSTATE '45000'`) refusing destructive drops while live `discovery_runs`, `governance_windows`, `change_requests`, `runbook_targets`, `runbooks`, `runbook_versions`, `runbook_executions`, `maintenance_window`-suppressed alerts, historical `oncall_schedule_spec_versions`, or non-incident `ops_event_outbox` rows exist. Always roll application pods back to `v1.2.0` first before running schema rollbacks, or restore from a pre-upgrade snapshot.

### Historical Notes: `v1.2.0` (`00053` & `00054`)

- **Unified Alert Intake, Incident Command & Durable Outbox (`00053`)**:
  - Adds `ops_event_outbox`, `ops_event_deliveries`, `alert_integrations`, `alert_silences`, `incidents`, `alerts`, `incident_timeline_events`, `incident_links`, `alert_ingest_rate_limits`, and nullable `governance_webhooks.team_id` (existing webhooks remain `team_id IS NULL` global targets).
  - Schedule periodic retention cleanup for delivered/dead-lettered outbox rows via `controlhub outbox prune --older-than 30d` (add `--dry-run` to preview).
- **On-Call Schedules, Multi-Tier HA Escalations & Typed Probe Configs (`00054`)**:
  - Adds `oncall_schedules`, versioned `oncall_rotation_members`, `oncall_overrides`, `escalation_policies`, `escalation_steps`, `incident_escalation_state`, `resource_probe_configs`, `alerts.suppressed_key` deduplication, and terminal `ops_event_deliveries.status='rejected'`.
  - `cmd/server` embeds `time/tzdata` so every replica resolves civil-time on-call rotations and DST transitions identically regardless of container base image tzdata.
  - Multi-replica HA escalation polling runs automatically via `FOR UPDATE OF i, s SKIP LOCKED` (no leader election required).
- **Multi-Protocol Read-Only Health Collector (`controlhub collect health`)**:
  - Automatically discovers `database_instance`, `database_proxy`, `domain_name`, and any CI with an enabled `resource_probe_configs` row (`GET /resource-probe-configs`).
  - Enforces dial-time SSRF protection (`net.Dialer.Control`) blocking loopback, link-local (`169.254.0.0/16`, `fe80::/10`), AWS IPv6 IMDS (`fd00:ec2::254`), Alibaba Cloud metadata (`100.100.100.200`), and metadata hostnames. Optionally constrain targets further with `--allow-cidrs` (Helm value `healthCollector.allowCidrs`).
- **Guarded Rollback (`00054 -> 00052`)**:
  - Both `00054` and `00053` include guarded `Down` procedures (`SQLSTATE '45000'`) that refuse destructive drops if live incidents, outbox events, on-call schedules, escalation policies, or probe configs exist. Roll application pods back to `v1.1.0` first; only revert schema when no `v1.2.0` records are retained or restore from a pre-upgrade snapshot.

### Historical Notes: `v1.1.0` (`00051` & `00052`)

- **Managed Workbook Engine Configs (`00051`)**:
  - Adds `workbook_engine_configs` for DB-managed ClickHouse, Redis, and MongoDB workbook targets.
  - **Delete vs. Disable Trust Semantics**: Setting `enabled: false` on a DB-managed row **overrides and blocks** any matching legacy file-based approval (`CONTROLHUB_*_WORKSHEET_FILE` / `CONTROLHUB_CLICKHOUSE_PREVIEW_FILE`), and any database lookup error fails closed. Deleting a DB-managed row (`DELETE /admin/workbook-engines/{resourceId}`) removes the DB override and falls back to file-based configuration if one is mounted; to permanently disable a target while keeping a legacy file mounted, keep the row with `enabled: false`.
- **Canonical `environments.tier` (`00052`)**:
  - Adds `environments.tier ENUM('production','staging','development','test') NOT NULL DEFAULT 'production'`.
  - Existing rows with explicit `staging`/`stage`, `dev`/`development`, or `test`/`testing`/`qa` slugs or names are backfilled to `staging`/`development`/`test`; all other rows — including custom non-production environments such as `uat`, `sandbox`, or `preprod` — default fail-closed to `tier='production'`. After upgrading, verify `GET /environments` and explicitly update `environments.tier` for any custom non-production slugs that should remain non-production.
- **Backward-Compatible `users.access_mode` (`00052`)**:
  - Adds `users.access_mode ENUM('global','scoped') NOT NULL DEFAULT 'global'`. Existing users default to `global`, preserving pre-upgrade visibility. Switching a non-admin user to `scoped` is fail-closed: until assigned to an active team with at least one `team_scopes` row, that user sees zero resources.
- **Admin-Enforced MFA Policy (`00052`)**:
  - Adds singleton `security_policies` seeded `(1, 0, 0, 0)` (all enforcement flags off by default). Flags apply to local password logins and operator TOTP enrollment compliance (`appliesToLocalPasswordLogins: true`; OIDC `amr`/`acr` enforcement is tracked separately).
  - `controlhub doctor` now runs 9 read-only checks including `security_policy` (warns if `require_mfa_for_admins=true` with `0` enrolled active admins).
- **Encrypted Webhook URLs (`00052`)**:
  - Adds `governance_webhooks.url_ciphertext`. Newly created/updated webhooks store encrypted URLs in `url_ciphertext` and query/path-redacted URLs in `url`. Pre-`00052` rows with `url_ciphertext IS NULL` continue delivering via backward-compatible fallback until updated.
  - **Downgrade note (`00052 -> 00050`)**: Rolling back migration `00052` drops `governance_webhooks.url_ciphertext`, leaving only the redacted `url` column for webhooks created or updated after `00052`. Back up your webhook destinations or re-register those webhooks after downgrading.

### Step 1: Verify Release Artifacts Before Rollout

```bash
# Verify GHCR container image SLSA provenance, SPDX SBOM, and keyless Cosign signature
gh attestation verify oci://ghcr.io/fanduzi/controlhub:v1.25.2 --repo Fanduzi/ControlHub-Backend
gh attestation verify oci://ghcr.io/fanduzi/controlhub:v1.25.2 \
  --repo Fanduzi/ControlHub-Backend \
  --predicate-type https://spdx.dev/Document/v2.3
cosign verify ghcr.io/fanduzi/controlhub:v1.25.2 \
  --certificate-identity-regexp='^https://github\.com/Fanduzi/ControlHub-Backend/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer='https://token.actions.githubusercontent.com'

# Verify OCI Helm chart SLSA provenance
gh attestation verify oci://ghcr.io/fanduzi/charts/controlhub:1.25.2 --repo Fanduzi/ControlHub-Backend
```

### Step 2: Back Up the ControlHub Metadata MySQL Database

Take a consistent snapshot or logical backup (`mysqldump --single-transaction --routines --triggers`) of the ControlHub metadata database before applying migrations.

### Step 3: Run Read-Only Preflight Diagnostics (`controlhub doctor`)

Run the new binary's strictly read-only `doctor` command against the live environment before touching the database. It checks `jwt_secret`, `database`, `schema`, `credential_vault`, `console_bff`, `ha_readiness`, and `workbook_engines` without mutating any state or printing secret values:

```bash
# Human-readable report (or --json for CI/automation)
controlhub doctor
controlhub doctor --json
```

When upgrading from `v1.25.0` or `v1.25.1` to `v1.25.2`, `schema` reports `OK` immediately (`applied=77 expected=77`). When upgrading from `v1.24.0` (or an earlier `v1.x` release) to `v1.25.2`, `doctor` reports `schema` as `FAIL` (`applied=76 expected=77` or `applied=<old> expected=77`) until `00077_data_export_xlsx_format.sql` is applied. Fix any non-schema configuration errors (e.g., `jwt_secret`, `credential_vault`, `console_bff`) before proceeding.

> **Multi-replica HA note:** Set a unique `CONTROLHUB_REPLICA_ID` per pod/instance (the Helm chart injects the pod name automatically when configured, or falls back to an ephemeral replica ID with a `WARN` in `doctor`).

### Step 4: Verify or Apply Explicit Schema Migrations

Apply pending additive migrations through `00077_data_export_xlsx_format.sql` while existing `v1.24.0` replicas remain online:

```bash
controlhub migrate status
controlhub migrate up
```

- `00049` adds `active_query_leases` and `user_mfa_totp` (used for HA cross-replica active query visibility/kill and optional TOTP MFA).
- `00050` adds `user_mfa_recovery_codes` and `auth_login_rate_limits` (used for one-time MFA recovery codes and multi-replica shared login rate limiting).
- `00051` adds `workbook_engine_configs` (DB-managed ClickHouse, Redis, and MongoDB workbook configurations).
- `00052` adds `environments.tier`, `teams`, `team_members`, `team_scopes`, `users.access_mode`, `security_policies`, and `governance_webhooks.url_ciphertext`.
- `00053` adds `ops_event_outbox`, `ops_event_deliveries`, `alert_integrations`, `alert_silences`, `incidents`, `alerts`, `incident_timeline_events`, `incident_links`, `alert_ingest_rate_limits`, and `governance_webhooks.team_id`.
- `00054` adds `oncall_schedules`, `oncall_rotation_members`, `oncall_overrides`, `escalation_policies`, `escalation_steps`, `incident_escalation_state`, `resource_probe_configs`, `alerts.suppressed_key`, and `ops_event_deliveries.status='rejected'`.

- `00057` widens `machine_principal_credentials` scope limits (`1..16`) and adds `incident_postmortem_drafts`, `resource_health_probe_buckets`, and `service_slos`.
- `00058` adds `user_im_identities`, `im_callback_configs`, `im_callback_nonces`, `ci_integrations`, `service_deployments.actor_ci_integration_id` (3-way actor check + `VARCHAR(512)` `source_url`), and `'cloud'` in `discovery_runs.source`.
- `00059` adds `compliance_evidence_exports` plus time-leading compliance export indexes `query_executions.idx_query_executions_created` and `query_access_requests.idx_qar_created`.
- `00060` adds `resource_probe_configs.target_host`, expiry indexes on `machine_principal_credentials` and `query_access_requests`, `incidents.open_internal_group_key`, `ops_scheduled_jobs`, `ops_scheduled_job_runs`, `resource_tls_certificates`, `expiry_alert_dispatches`, `status_page_components`, and `incident_status_updates`.
- `00061` adds `change_sql_prechecks`, nullable `change_requests.approved_sql_precheck_id`, and `team_sql_snippets` (with generated `scope_uniqueness_key`).
- `00062` adds database diagnostics & controlled remediation tables (`db_diagnostic_credentials`, `db_diagnostic_targets`, `db_diagnostic_runs`, `db_diagnostic_remediations`).
- `00063` adds managed SQL change execution & DDL runner tables (`db_execution_credentials`, `db_ddl_runners`, `change_sql_execution_plans`, `change_sql_executions`, `change_sql_execution_steps`, `change_sql_execution_artifacts`, plus `change_requests.execution_kind` and `approved_sql_execution_plan_id`).
- `00064` adds 8 tables (`gitops_sql_integrations`, `gitops_sql_deliveries`, `gitops_sql_revisions`, `sql_rollout_pipelines`, `sql_rollout_pipeline_stages`, `sql_rollout_pipeline_stage_targets`, `sql_rollout_runs`, `sql_rollout_run_targets`), nullable `actor_machine_principal_id` columns on `change_requests`, `change_sql_prechecks`, and `query_access_requests`, and guarded rollback procedure `guard_v110_down`.
- `00065`..`00072` advance the schema through `v1.19.0` (`v1.20.0`, `v1.20.1`, and `v1.20.2` remained on schema `72`).
- `00073` adds `db_table_workload_snapshots` and `incident_forensics_snapshots` with guarded rollback procedure `guard_v121_down`.
- `00074` adds `db_health_scoring_policies`, `db_health_profile_snapshots`, `db_table_size_snapshots`, and `db_table_schema_snapshots` with guarded rollback procedure `guard_v122_down`.
- `00075` adds `change_preflight_reports`, `approval_workflow_policies`, `approval_workflow_steps`, and `change_requests` scheduled execution columns (`idx_cr_scheduled_due`) with guarded rollback procedure `guard_v123_down`.
- `00076` adds `db_cluster_maintenance_locks` and widens `execution_mode` CHECK constraints on `change_sql_execution_plans`, `change_sql_executions`, `sql_rollout_pipeline_stage_targets`, and `sql_rollout_run_targets` to 10 modes (`throttled_archive`, `ghost_orphan_cleanup`) with guarded rollback procedure `guard_v124_down`.
- `00077` widens `data_export_requests.chk_data_exp_format` to admit `xlsx` alongside `csv` and `json` with guarded rollback procedure `guard_v125_down` (current migration head: `00077_data_export_xlsx_format.sql`).

All prior tables and encrypted ciphertexts (`users`, `query_credential_secrets`, `audit_events`, `governance_webhooks`, `user_mfa_totp`, `user_mfa_recovery_codes`, `active_query_leases`) remain untouched.

### Step 5: Roll Out `v1.25.2` Application Replicas

> **Mixed-version execution guard (when upgrading from `v1.24.0` or earlier):** Do **not** submit `xlsx` governed data export tickets until **all** API and HA worker replicas have finished rolling to `v1.25.0+`.

#### Kubernetes (OCI Helm Chart — Recommended)

The default `migrationJob.enabled=true` runs `/controlhub migrate up` as a `pre-upgrade` hook Job automatically before the `Deployment` performs a rolling update (`PodDisruptionBudget` keeps `minAvailable: 1`, `terminationGracePeriodSeconds: 35` drains in-flight governed queries):

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.25.2 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com
```

#### Docker Compose / Single Binary (`systemd`)

Update `CONTROLHUB_IMAGE=ghcr.io/fanduzi/controlhub:v1.25.2` (and `CONTROLHUB_DDL_RUNNER_IMAGE=ghcr.io/fanduzi/controlhub-ddl-runner:v1.25.2` when using `--profile ddl-runner`) in `deploy/compose/.env` (or replace `/usr/local/bin/controlhub` for `deploy/systemd/`), restart replicas one by one, and wait for readiness on each node.

### Step 6: Verify Post-Upgrade Health

1. Confirm `GET /readyz` returns `200 OK` with `"status": "ready"` and matching `schemaVersion: 77` / `expectedSchemaVersion: 77`.
2. Re-run `controlhub doctor` (or `controlhub doctor --json`) and verify exit code `0` across all checks (`schema`, `credential_vault` covering all 10 secret tables, `ha_readiness`, `security_policy`, `kms_provider`, and `builtin_scheduler` reporting `OK`).
3. Run `controlhub vault rewrap` (or invoke `POST /admin/security/vault/rewrap` as a fresh global administrator) to re-encrypt any secrets sealed under legacy vault keys across all 10 secret tables.
4. Apply the updated observability rules (`deploy/observability/prometheus-alerts.yaml` / `deploy/observability/prometheus-rules.yml`, 11 groups / 35 rules) and import `deploy/observability/grafana-dashboard.json` (`version: 7`, 39 panels).

### Application Rollback Procedure (`v1.25.2 -> v1.25.1` / `v1.25.0` / `v1.24.0`)

1. **Rolling back `v1.25.2 -> v1.25.1` (or `v1.25.0`)**: Roll the `Deployment`, Compose image, or Linux binary back to `v1.25.1` (`helm rollback controlhub <revision>` or pin `ghcr.io/fanduzi/controlhub:v1.25.1` / chart `1.25.1`). **Do NOT run `controlhub migrate down-one` when rolling back across `v1.25.x`**: all `v1.25.x` releases share identical schema version `77` (`00077_data_export_xlsx_format.sql`).
2. **Rolling further back to `v1.24.0` on schema `77`**: Before rolling application replicas back to `v1.24.0`, freeze new `xlsx` export submissions and resolve, cancel, or drain **all** `pending`, `approved`, and `running` `xlsx` data export tickets so no `v1.24.0` replica can later approve or claim a `format = 'xlsx'` ticket.
3. **Retain a `v1.25.x` `controlhub` binary (or container image)** if you plan to revert schema `77 -> 76` after rolling back to `v1.24.0` (`helm rollback controlhub <revision>` or pin `ghcr.io/fanduzi/controlhub:v1.24.0` / chart `1.24.0`). Run `controlhub migrate down-one` using the **retained `v1.25.x` binary** (the `v1.24.0` binary only embeds migrations through `00076` and cannot resolve `00077`). Note that `guard_v125_down` refuses rollback with `SQLSTATE '45000'` while any row in `data_export_requests` has `format = 'xlsx'`; reconcile or restore from your pre-upgrade backup instead.

---

## 3. Emergency Recovery Runbook

All recovery subcommands operate directly against `DATABASE_DSN` using the single `controlhub` binary, run in explicit bounded transactions, and never print secrets or DSNs.

### Break-Glass Operator MFA Reset (`controlhub reset-mfa`)

Use when an operator (including the last active administrator) loses both their TOTP authenticator device and all one-time recovery codes:

```bash
DATABASE_DSN="controlhub:...@tcp(mysql.internal:3306)/controlhub?parseTime=true&charset=utf8mb4" \
  controlhub reset-mfa --email=admin@example.com
```

You may also supply the target address via `RESET_MFA_EMAIL` instead of `--email`.

What `reset-mfa` does atomically in one transaction:
1. Deletes the operator's `user_mfa_totp` enrollment row.
2. Deletes all remaining `user_mfa_recovery_codes` rows for that operator.
3. Increments `users.authorization_version` to immediately revoke all active Bearer tokens and BFF sessions.
4. Inserts a non-secret CLI-attributed `user.mfa_reset` audit event (`actor_user_id = NULL`, `source = "cli"`).

After reset, the operator signs in with email + password (or OIDC SSO) and re-enrolls TOTP MFA under **Settings → Security**.

> For non-break-glass resets of another user, an authenticated administrator can use `POST /admin/users/{id}/reset-mfa` in the Console UI (self-reset via API is intentionally blocked with `403 self_action_forbidden`).

### Break-Glass Security Policy Reset (`controlhub security-policy reset`)

Use when workspace-wide MFA enforcement (`require_mfa_for_admins` or `require_mfa_for_all_users`) prevents administrators from reaching `/admin/security-policy` (for example, after an out-of-band MFA reset left zero enrolled active admins):

```bash
DATABASE_DSN="controlhub:...@tcp(mysql.internal:3306)/controlhub?parseTime=true&charset=utf8mb4" \
  controlhub security-policy reset
```

What `security-policy reset` does atomically in one transaction:
1. Resets `require_mfa_for_admins`, `require_mfa_for_production_access`, and `require_mfa_for_all_users` in `security_policies` (`id = 1`) to `0` (`false`).
2. Clears `updated_by_user_id` to `NULL` and updates `updated_at`.
3. Inserts a non-secret CLI-attributed `security_policy.updated` audit event (`actor_user_id = NULL`, `source = "cli"`).

After resetting, administrators can immediately access the Console, re-enroll TOTP MFA, and re-enable enforcement flags safely.

### Managed Credential Vault Key Rotation & Zero-Downtime KMS Cutover (`env <-> external KMS`)

All **7 Vault-sealed secret tables** (`query_credential_secrets`, `governance_webhooks`, `user_mfa_totp`, `alert_integrations`, `runbook_targets`, `im_callback_configs`, `ci_integrations`) are re-encrypted atomically with lock-free Compare-And-Swap (`WHERE id = ? AND <ct> = ?`) via either `controlhub vault rewrap` or fresh global admin `POST /admin/security/vault/rewrap`.

#### A. Rotating Local `env` Master Keys (`cv1.k1 -> cv1.k2`)

1. Set the new key as `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, assign a new `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID` (e.g., `k2`), and keep the old key in `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS` (e.g., `k1=<old-base64-key>`).
2. Roll ControlHub replicas with the updated keyring so both new and legacy ciphertexts decrypt seamlessly.
3. Run `controlhub vault rewrap` (or trigger `POST /admin/security/vault/rewrap` as a fresh global administrator):
   ```bash
   controlhub vault rewrap
   ```
4. Run `controlhub doctor --json` (or inspect `GET /admin/security/kms-status`) to confirm `legacyCount: 0` across all 7 tables before retiring the old key from `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS`.

#### B. Zero-Downtime Cutover: Local `env` (`cv1.`) -> External Envelope KMS (`ev1.`)

1. Ensure **all** ControlHub replicas are running `v1.5.0` and keep your existing `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` (and `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS` / `JWT_SECRET`) configured in `existingSecret` so existing `cv1.` and `wh1.` rows continue decrypting throughout cutover.
2. Add your external KMS credentials to `existingSecret` (`CONTROLHUB_KMS_VAULT_TOKEN`, AWS KMS keys, or `CONTROLHUB_KMS_HTTP_TOKEN`) and configure the non-secret provider values (`CONTROLHUB_KMS_PROVIDER=vault_transit|aws_kms|http_kms`, plus `kms.*` Helm values).
3. Validate connectivity before rollout with read-only `controlhub doctor --json` (Check #10 `kms_provider` must report `OK`), then roll out all replicas.
4. Run `POST /admin/security/kms-test` (ephemeral random-DEK round-trip with zero DB mutations) to verify live wrap + unwrap end-to-end.
5. Rewrap all 7 tables from `cv1.` to `ev1.` without holding InnoDB row locks:
   ```bash
   controlhub vault rewrap
   # Or via fresh global admin API: POST /admin/security/vault/rewrap
   ```
6. Verify `GET /admin/security/kms-status` and `controlhub doctor --json` show `legacyCount: 0` across all 7 tables (`query_credential_secrets`, `governance_webhooks`, `user_mfa_totp`, `alert_integrations`, `runbook_targets`, `im_callback_configs`, `ci_integrations`). Only after confirming zero `cv1.` rows remain may you retire old `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS`.

#### C. Zero-Downtime Rollback: External Envelope KMS (`ev1.`) -> Local `env` (`cv1.`)

1. Ensure an explicit 32-byte `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` + `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID` are set in `existingSecret`.
2. Switch `CONTROLHUB_KMS_PROVIDER=env` while keeping your external KMS configured in read-only legacy decrypt mode via `CONTROLHUB_KMS_LEGACY_PROVIDER=<vault_transit|aws_kms|http_kms>` (and `CONTROLHUB_KMS_LEGACY_KEY_ID` if a custom logical key ID was used) so existing `ev1.` rows remain decryptable while new writes seal under `cv1.`.
3. Roll out all replicas and verify `GET /admin/security/kms-status` reports active provider `env` and legacy provider `<previous>`.
4. Run `controlhub vault rewrap` (or `POST /admin/security/vault/rewrap`) to re-seal all `ev1.` rows across all 7 tables back to `cv1.<primaryKeyId>.*`.
5. Confirm `GET /admin/security/kms-status` and `controlhub doctor --json` show `legacyCount: 0` on all 7 tables, then remove `CONTROLHUB_KMS_LEGACY_PROVIDER` and the external KMS credentials from `existingSecret`.

### Audit Retention Pruning (`controlhub audit prune`)

ControlHub never deletes `audit_events` rows automatically. To enforce an explicit retention window without long table locks:

```bash
# 1. Dry-run first to inspect eligible row count (default 90 days)
controlhub audit prune --before-days=90 --dry-run

# 2. Delete in bounded primary-key chunks (batch-size 1..10000, hard safety floor --before-days >= 7)
controlhub audit prune --before-days=90 --batch-size=1000
```

Export archival copies via `GET /audit-events/export?format=json|csv` before pruning if required by your compliance policy.
