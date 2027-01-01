# Changelog

All notable changes to ControlHub Backend are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.25.2] - 2026-12-28

### Fixed
- **Per-Leaf Redis Read-Only Command Authority (`internal/service/redis_key_search.go`, `internal/openapi/openapi.yaml`)** (#449): Added strictly authority-scoped optional `allowedCommands` and `defaultHashField` fields to `RedisKeyTreeLeaf` on `GET /query-targets/{id}/redis/keys?mode=tree`, derived solely from the caller's resolved Redis approval (preserving `additionalProperties: false` and never disclosing unapproved keys, commands, or hash fields), with unit, OpenAPI contract, and live Redis integration coverage.
- **Zero-Migration Release Packaging (`1.25.2`)**: Zero new SQL migrations (`schemaVersion` remains `77`); updated OpenAPI (`1.25.2`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.25.2` alongside ControlHub Frontend `v1.25.2` UX polish with zero new `go.mod` dependencies.

## [1.25.1] - 2026-12-27

### Fixed
- **Demo Playground Redis Key Persistence (`deploy/demo/seed.sh`)** (#448): Persisted core demo Redis keys (`PERSIST`) while assigning a 30-day TTL (`EXPIRE ... 2592000`) to two dedicated TTL-showcase keys (`demo:order:102`, `demo:session:active`) so the Redis Prefix Tree stays populated across days during local evaluation.
- **Zero-Migration Release Packaging (`1.25.1`)**: Zero new SQL migrations (`schemaVersion` remains `77`); updated OpenAPI (`1.25.1`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.25.1` alongside ControlHub Frontend `v1.25.1` UX polish and DeltaScope migration audit CI action `v1.2.1`, with zero new `go.mod` dependencies.

## [1.25.0] - 2026-12-26

### Added
- **Governed Streaming OOXML Excel (`.xlsx`) Data Exports (`migrations/00077_data_export_xlsx_format.sql`)** (#439):
  - Added schema migration `00077_data_export_xlsx_format.sql` (`76 -> 77`, zero seed rows, guarded downgrade `guard_v125_down`) widening `data_export_requests.chk_data_exp_format` from `('csv', 'json')` to `('csv', 'json', 'xlsx')`.
  - Implemented zero-dependency streaming OOXML `.xlsx` archive generation (`internal/service/data_export_xlsx.go`, `export.xlsx` + `manifest.json`) inside the deterministic 12 MiB Vault-sealed ZIP envelope with formula neutralization, XML 1.0 control-character stripping, SQL `NULL` cell omission, and lossless 64-bit integer preservation, paired with lazy pure-SVG result charting (`Table | Transposed | Chart`) in the Console workbench.
- **Multi-Engine Governed Object Explorers (`Redis`, `MongoDB`, `ClickHouse`)** (#439):
  - Extended `GET /query-targets/{id}/redis/keys` with `mode=tree` (`prefix`, `delimiter`, `cursor`, `maxKeys`) supporting scope-safe virtual roots, composite cursor pagination, and clean-socket pipelined `TYPE`/`TTL` metadata with `-NOPERM` graceful degradation (`internal/service/redis_key_search.go`).
  - Added `GET /query-targets/{id}/mongo/collections` (`internal/service/mongo_collections.go`) returning approved collections and fields, ordered `bson.D` index metadata redacting any index referencing unapproved fields, and best-effort `collStats` with Code `13` permission degradation.
  - Added `GET /query-targets/{id}/clickhouse/schema` and `GET /query-targets/{id}/clickhouse/partitions` (`internal/service/clickhouse_explorer.go`) returning UUID-verified MergeTree schema and `max_result_rows`-clamped active `system.parts` partition summaries with error code `497` graceful degradation.
- **Release Packaging (`1.25.0`)**: Schema head advances `76 -> 77`; updated OpenAPI (`1.25.0`, zero new error codes; `215` total), bilingual README showcase, 6-engine demo seed refresh, Helm chart, Compose, systemd, docs, and runtime pins to `1.25.0` with zero new `go.mod` dependencies.

### Fixed
- **Redis Tree Integration Subtest Isolation** (#447): Isolated `TestRedisWorksheetHTTP/v1250_tree_browser_and_noperm` onto a dedicated test user so its per-user rate-limit bucket does not collide with the browser throttle check.

## [1.24.0] - 2026-12-25

### Added
- **Cluster-Wide Maintenance Mutex & MCP Tool #42 (`migrations/00076_cluster_locks_archive_and_ghost_cleanup.sql`)** (#438):
  - Added schema migration `00076_cluster_locks_archive_and_ghost_cleanup.sql` (`75 -> 76`, zero seed rows, guarded downgrade `guard_v124_down`) creating `db_cluster_maintenance_locks` (`ON DELETE RESTRICT` FKs, `active` / `unknown_held` lock states) and widening `execution_mode` `CHECK` constraints across `change_sql_execution_plans`, `change_sql_executions`, `sql_rollout_pipeline_stage_targets`, and `sql_rollout_run_targets` to 10 modes (`throttled_archive`, `ghost_orphan_cleanup`).
  - Enforced deterministic bounded-BFS cluster/replication component locks across manual admission, scheduled auto-execution (`held_busy` + `change.schedule_held`), PostgreSQL rollback, and MySQL flashback apply—re-verifying connected components under ascending `resources` `FOR UPDATE` locks, retaining `unknown_held` on ambiguous commits or expired leases until administrator reconciliation, and safely reconciling stale proven-terminal lock rows during mixed-version rolling upgrades.
  - Integrated cluster lock inspection into Change Pre-Flight check #6 (`cluster_conflicts`), added `GET /databases/{id}/maintenance-lock` (`ops:read` personal token + Operator Session, live `AccessScope` holder redaction `holderRestricted`), and added `controlhub-mcp` tool #42 `get_db_maintenance_status` (`41 -> 42` tools).
- **Controlled AIMD Throttled Data Archiving (`throttled_archive`)** (#438):
  - Added fresh non-viewer Operator Session `POST /databases/{id}/maintenance/archive-estimate` enforcing Vitess/`pg_query` AST tautology and unsafe-syntax rejection, live `EXPLAIN` full-scan refusal, PK/FK/trigger/target compatibility checks, and lossless column projection validation (separating MySQL `DEFAULT_GENERATED` defaults from generated columns).
  - Implemented native in-process AIMD batched `copy_then_delete` (strict `INSERT INTO ... SELECT` with exact copied/deleted row-count verification and rollback-before-delete) and `purge` execution across MySQL, TiDB, and PostgreSQL with live non-sensitive AIMD throttle telemetry (`batchDurationMs`, `threadsRunning`, `maxThreadsRunning`, `aimdAction`, `rowsArchived`, `rowsDeleted`, `estimatedTotalRows`, `etaSeconds`, closed 13-value `SQLExecThrottleReason`) and zero PII/literal logging.
- **`gh-ost` Orphan Shadow Table Discovery & Safe Cleanup (`ghost_orphan_cleanup`)** (#438):
  - Added fresh Operator Session `GET /databases/{id}/maintenance/ghost-orphans` (MySQL-only 3-layer active-migration exclusion across ControlHub executions, live sessions/MDL, and `_ghc` heartbeats with fail-honest `activity_probe_failed`, mandatory `>= 24h` cooldown, case-sensitive shadow table identity verification, and pre-drain assessment).
  - Added strictly bounded `^_(.+)_(gho|ghc|del)$` cleanup execution with explicit-transaction throttled pre-drain (classifying ambiguous commits as `unknown` while retaining `unknown_held`) followed by live pre-drop re-verification and `lock_wait_timeout`-bounded `DROP TABLE IF EXISTS`.
- **Release Packaging (`1.24.0`)**: Schema head advances `75 -> 76`; linked archive and cleanup runs into table lifecycle timelines and health profile action hints, added DeltaScope v1.2.0 Goose migration audit CI, and updated OpenAPI (`1.24.0`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.24.0` with zero new `go.mod` dependencies.

## [1.23.0] - 2026-12-25

### Added
- **3-Second Change Pre-Flight Engine & MCP Tool #41 (`migrations/00075_preflight_approvals_and_scheduled_exec.sql`)** (#437):
  - Added schema migration `00075_preflight_approvals_and_scheduled_exec.sql` (`74 -> 75`, zero seed rows, guarded downgrade `guard_v123_down`) creating `change_preflight_reports`, `approval_workflow_policies`, and `approval_workflow_steps`, plus scheduled execution columns (`scheduled_execute_at`, `scheduled_window_id`, `schedule_status`, `schedule_status_reason`, `scheduled_by_user_id`, `scheduled_step_up_proof_ref`, `scheduled_expected_plan_sha256`, `scheduled_lease_token`, `scheduled_lease_expires_at`) and `idx_cr_scheduled_due`/`idx_cr_scheduled_window` on `change_requests`.
  - Added bounded 3-second concurrent 8-check `GET /changes/{id}/preflight` and `GET /changes/{id}/preflight/history` (`ops:read` personal token + Operator Session, strictly read-only, caller-scoped live projection, fail-honest `gray` on timeout/drift/missing telemetry, zero PII/email/raw SQL leakage), fresh human non-viewer `POST /changes/{id}/preflight` (`201`, immutable report + `change.preflight_checked` audit), fresh Operator Session `GET /sql-rollouts/{id}/stages/{stageOrdinal}/preflight`, and `controlhub-mcp` tool #41 `run_change_preflight` (`40 -> 41` tools).
- **Configurable Multi-Stage Approval Workflows** (#437):
  - Added fresh global-admin `/admin/approval-workflows` (`GET`/`POST`, `/{id}` `PUT`/`DELETE`) with 1–3 serial stages, DB-enforced non-production low-risk non-PII non-critical `autoApprove` safety bounds (`chk_awp_auto_approve_safe`), and 100% single-stage fallback when no policy matches.
  - Wired multi-stage workflow execution (`expectedStageOrder`, `expectedWorkflowRound`, `canApproveCurrentStage`, precheck/plan author SoD on approve and reject, non-admin team approver routing, and `scope=approvable` keyset pagination) across Change Requests, Progressive SQL Rollouts, Data Export Tickets, Query Access Requests, and IM interactive cards (`stepOrder` anti-replay).
- **Scheduled Maintenance Window Auto-Execution** (#437):
  - Added fresh human non-viewer `POST /changes/{id}/execution/schedule` and `/cancel` (with single-use Step-Up TOTP on production/global targets and atomic manual admission supersession) backed by the HA `ScheduledChangeExecWorker` (`FOR UPDATE SKIP LOCKED`, `UTC_TIMESTAMP(6)` lease fencing, ascending-ID cluster peer locking, `held_freeze`/`held_lag`/`held_busy`/`dispatched` states, and `change.schedule_held` outbox alerts).
- **Release Packaging (`1.23.0`)**: Schema head advances `74 -> 75`; updated OpenAPI (`1.23.0`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.23.0` with zero new `go.mod` dependencies.

## [1.22.1] - 2026-12-25

### Fixed
- **TiDB Stale Statistics Minimum Row Threshold (`internal/dbdiag/tidb_health_advisor.go`)**: Added `tidbStaleStatsMinRows = 1000` in both the SQL `mysql.stats_meta` predicate (`GREATEST(COALESCE(sm.count, 0), COALESCE(sm.modify_count, 0)) >= ?`) and Go scan loop so tiny seed/lookup tables with `< 1,000` rows are not noisily flagged as stale statistics while newly bulk-loaded un-analyzed tables (`count=0, modify_count>=1000`) are still caught.
- **Engine-Aware Canonical DDL Change Summary (`internal/service/db_table_lifecycle_service.go`)**: Passed `engine` into `buildTableSchemaVersionsAndEvents` so PostgreSQL changed-version timeline events report `"Normalized DDL changed (volatile table options excluded)."` instead of mentioning MySQL-specific `AUTO_INCREMENT`, while MySQL/TiDB/MariaDB/Percona keep `"Normalized DDL changed (volatile AUTO_INCREMENT excluded)."`.
- **Realistic Non-Cliff Demo Size & Capacity Curves (`deploy/demo/seed.sh`)**: Measured real live storage from `demo-mysql` (`shop_demo.orders` + total non-system user storage) and `demo-postgres` (`public.orders` + total non-system user storage) and scaled seeded multi-day `db_table_size_snapshots` and `db_health_profile_snapshots` monotonically upward (`68% -> 76% -> 84% -> 91% -> 97%`) so subsequent 15-minute `db_diagnostics_sweep` runs continue smoothly upward at `100%` without cliff-dropping into negative daily growth.
- **Zero-Migration Release Packaging (`1.22.1`)**: Zero new SQL migrations (`schemaVersion` remains `74`); updated OpenAPI (`1.22.1`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins (`ddl-runner`, `agentbridge`, `api` installer, `config`, `netprobe`, `opscli`, `ai_proxy`, `onboarding_summary`, `scheduler`, `webhook`) to `1.22.1` with zero new `go.mod` dependencies.

## [1.22.0] - 2026-12-24

### Added
- **Cross-Engine Database Health Profile, Configurable Scoring Governance & Capacity Forecasting (`migrations/00074_db_health_profile_and_table_lifecycle.sql`)** (#436, #442):
  - Added schema migration `00074_db_health_profile_and_table_lifecycle.sql` (`73 -> 74`, zero seed rows, guarded downgrade `guard_v122_down`) creating `db_health_scoring_policies`, `db_health_profile_snapshots`, `db_table_size_snapshots`, and `db_table_schema_snapshots` (`ON DELETE RESTRICT` FKs).
  - Added `GET /databases/health-summary` (single-query batched scoped fleet grade counts and scores), `GET /databases/{id}/health-profile` (`ops:read` personal token + Operator Session, human-only throttled `refresh=true`), and fresh global-admin operator-session-only `/admin/db-health-scoring-policies` (`GET`/`PUT`/`DELETE` with `weights` sum=100 validation and optimistic `expectedVersion`) across MySQL/Percona/MariaDB, TiDB, and PostgreSQL.
  - Implemented 5-dimension deterministic 0–100 scoring (`schemaDesign`, `indexHygiene`, `storageBloat`, `capacityRunway`, `runtimeStability`), honest per-check availability matrix (`overallScore = null` / `grade = "unknown"` when zero checks succeed), zero-PII findings with safe parameterized internal `actionHint`s, linear-regression storage runway forecasting, 24h hot/cold & UTC diurnal workload profiling, and additive `healthProfileSummary`/`topScoreDrops`/`topCapacityRisks` in `DBHealthDigestSummary`.
- **Single-Table Full Lifecycle Timeline & 40-Tool MCP** (#436, #442):
  - Added `GET /databases/{id}/tables/lifecycle` (`ops:read` personal token + Operator Session, human-only throttled `refresh=true`) aggregating storage/row growth curves, noise-filtered canonical DDL versions (`db_table_schema_snapshots`) with adjacent unified diffs, chronologically sorted scoped SQL changes/rollouts/executions/disclosure audits, and `BlastRadiusService` upstream services with redacted stubs.
  - Added read-only `controlhub-mcp` tools `get_db_health_profile` and `get_table_lifecycle_timeline` (`38 -> 40` tools).
- **Release Packaging (`1.22.0`)**: Schema head advances `73 -> 74`; updated OpenAPI (`1.22.0`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.22.0` with zero new `go.mod` dependencies.

## [1.21.0] - 2026-12-24

### Added
- **Alert Auto-Forensics Black Box & Deterministic 9-Rule RCA (`migrations/00073_forensics_and_table_workload.sql`)** (#435, #441):
  - Added schema migration `00073_forensics_and_table_workload.sql` (`72 -> 73`, zero seed rows, guarded downgrade `guard_v121_down`) creating `db_table_workload_snapshots`, `db_table_workload_status`, `incident_forensics_snapshots`, and `incident_forensics_capture_claims` (`ON DELETE RESTRICT` FKs).
  - Automatically captures bounded read-only (`<= 5s`) database black-box forensics snapshots post-transaction after incident creation/escalation (`AlertIntakeService` and DB diagnostics auto-incidents) with cross-replica `incident_forensics_capture_claims` deduplication, 90s per-target storm cooldown (preserving `is_clone`/`source_captured_at` so clones never renew cooldown), deterministic 9-rule RCA (`0..100` confidence), and `forensics_captured` timeline events.
  - Added `GET /incidents/{id}/forensics` (Operator Session + personal `ops:read` token, `resourceRestricted` full redaction, whole-instance session/blocker redaction) and operator-session-only `POST /incidents/{id}/forensics/capture` (`200` on cooldown reuse / `201` on fresh capture).
- **Cross-Engine Table Workload Attribution & 38-Tool MCP** (#435, #441):
  - Added `GET /databases/{id}/workload` (Operator Session + personal `ops:read` token reading persisted snapshots; operator-only `refresh=true` with 15s throttle) across MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB using AST write-target attribution (`vitess/sqlparser` and WASM `go-pgquery`) that distinguishes write-target tables from read-only joined tables, exposing surge ratios, replication lag culprits, scoped timeline markers, BinlogServer non-secret hints, and whole-instance digest redaction.
  - Added read-only `controlhub-mcp` tools `get_incident_forensics` and `get_db_workload_attribution` (`36 -> 38` tools).
- **Release Packaging (`1.21.0`)**: Schema head advances `72 -> 73`; updated OpenAPI (`1.21.0`, zero new error codes; `215` total), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.21.0` with zero new `go.mod` dependencies.

## [1.20.2] - 2026-12-23

### Added
- **Cohesive SQL Change Authoring, Submit Guard, Withdraw & Approver Context**:
  - Added controlled error code `change_sql_precheck_required` (`HTTP 409`, advancing `ErrorResponse.error` to `215` codes) and tightened `SubmitChangeRequestWithAudit` so `database_ddl` and `database_dml` changes can no longer enter `pending_approval` without an attached SQL precheck.
  - Added optional atomic inline `sqlPrecheck` on `POST /changes` (`ChangeRequestCreateRequest`) — runs static lint with live per-environment `SQLAuditRulePolicyResolver` and optional read-only inspection outside the DB transaction before atomically persisting `change_requests` + `change_sql_prechecks` + audit.
  - Added `POST /changes/{id}/withdraw` (`pending_approval -> draft`, requester or global admin, `change.withdrawn` audit) and extended draft `PATCH /changes/{id}` with optional `executionKind`, `resourceId`, and `clearResourceId` (guarded against existing compiled execution plans).
  - Expanded `SQLPrecheckEngine` to `[mysql, tidb, postgresql]`: TiDB static lint skips MySQL-only `ALGORITHM=INPLACE/INSTANT` + `LOCK=NONE` (`DDL_LOCK_RISK`) checks while preserving destructive/safety rules, and TiDB live precheck inspection uses the MySQL protocol adapter.
  - Enriched `ChangeSQLPrecheckSummary` (`databaseName`, `schemaName`, `sqlPreview`, `sqlText`, `changeSpecSha256`, `createdByDisplayName`), batch-hydrated `latestSqlPrecheck` on `GET /changes` in a single query (zero N+1), and added `ChangeSQLExecutionPlanSummary` (`latestSqlExecutionPlan`) plus `rejectedByDisplayName`/`rejectedByEmail` on `ChangeRequest`.
- **Scoped `GET /query-access-requests/{id}` & Approver Decision Enrichments**:
  - Added operator-session-only `GET /query-access-requests/{id}` with requester/admin `AccessScope` isolation, and added human-readable projections across `QueryAccessRequest` (`targetEnvironment`, `targetTier`, `requesterDisplayName`, `reviewerDisplayName`), `RunbookExecution` (12 actor/target/resource/env/team fields), `Incident` (`resourceName`, `resourceDisplayName`, `assigneeDisplayName`, `assigneeEmail`), `EscalationStep`/`EscalationPolicy` (`targetDisplayName`, `fallbackWebhookName`), `SQLRolloutRun`/`SQLRolloutPipelineStageTarget` (`rollbackPlan`, `pipelineName`, `owningTeamName`, `createdByDisplayName`, `targetDisplayName`), and `GitOpsSQLLintSummary.findings`.

### Fixed
- **Per-Environment SQL Audit Rules Consistency**: Wired `SQLAuditRulePolicyResolver` (`sqllint.LintWithPolicy`) across all 4 previously static-only SQL authoring/ingest paths (`MCPGovernanceService`, `SchemaDiffService`, `DBDiagnosticsService.CreateSlowQueryIndexDraft`, `GitOpsSQLService`).
- **`runbook_executions` UTC Correctness**: Replaced all `now(6)` calls in `runbook_execution_repository.go` and `runbook_execution_dispatch_repository.go` with `utc_timestamp(6)` / `queryDBUTCNowTx`.
- **Query Access & Reveal Governance**: Rejected `kind: "disclosure_reveal"` on engines without reveal enforcement (only `mysql`, `percona`, `mariadb`, `tidb`, `postgresql` allowed), enforced `AccessScope` in `QueryAccessRequestRepository.GetByID`, and enforced `RequireMFAForProductionTier` consistently on `Reject` and `Revoke`.
- **GitOps SQL Superseded Revisions & Rollout Audit Comment**: Transitioned older `pending_adoption` revisions for the same `(integration_id, git_branch, git_file_path)` to `superseded` on new commits and recorded `SQLRolloutStageApproveRequest.Comment` in `sql_rollout.stage.approved` audit changes.
- **SRE Fleet Completeness, ClickHouse SQL Guard & Topology Node Role**: Aligned `SREMetricsRepository` `ciCompletenessRate` with `service.DeriveCompleteness`, added concise actionable reasons to ClickHouse `validation_failed` guard errors (such as `SELECT *` and disallowed functions like `version()`), and fixed `TopologyService.classifyNodeRole` so primary/standalone `database_instance` CIs without `replicates_to` edges honor their profile/label role (`primary`) instead of defaulting to `replica`.
- **6-Engine Demo Playground (`deploy/demo/seed.sh`)**: Enforced `--default-character-set=utf8mb4` on MySQL/TiDB seed commands, provisioned least-privilege staging write user `ch_exec` + `/admin/db-execution-credentials`, replaced the hollow manual DDL ticket with a real `managed_sql` DDL change (live precheck + compiled `mysql_instant` plan + submit), computed dynamic yesterday-UTC `rotationStartDate`, fetched PG diagnostics overview snapshot immediately, and seeded fresh health observations for all 10 CIs, Status Page components for the 3 demo services, 1 pending Data Export ticket, and 1 published PostgreSQL Bloat Triage SOP runbook.
- **Zero-Migration Release Packaging (`1.20.2`)**: Zero new SQL migrations (`schemaVersion` remains `72`); updated OpenAPI (`1.20.2`, `215` controlled error codes), Helm chart, Compose, demo playground, systemd, docs, and runtime pins to `1.20.2` with zero new `go.mod` dependencies.

## [1.20.1] - 2026-12-22

### Changed
- **Console Dual Workspace Navigation (`ControlHub-Frontend v1.20.1`)**:
  - Pairs single-binary release packaging with ControlHub Frontend `v1.20.1`, introducing the Dual Workspace Switcher in the Console sidebar to cleanly separate **Database Studio** and **SRE & Ops** workflows.
- **Zero-Migration Release Packaging (`1.20.1`)**: Zero new SQL migrations (`schemaVersion` remains `72`); updated OpenAPI (`1.20.1`, zero new error codes; `214` total), Helm chart, Compose, demo playground, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, `onboarding_summary`, and `agentbridge` release pins to `1.20.1` with zero new `go.mod` dependencies.

## [1.20.0] - 2026-12-22

### Added
- **Admin Workspace Onboarding Summary (`GET /admin/onboarding/summary`)**:
  - Added fresh administrator operator-session-only `GET /admin/onboarding/summary` (`Cache-Control: no-store`; machine credentials rejected with `403 machine_scope_denied`, unauthenticated/stale sessions `401`, non-admin `403`), wired cleanly via `OnboardingSummaryRepository` (`internal/repository/mysql/onboarding_summary_repository.go`), consumer-owned `OnboardingSummaryStore` + `OnboardingSummaryService` (`internal/service/onboarding_summary_service.go`), `handleGetOnboardingSummary` (`internal/api/onboarding_summary_handler.go`), and `serverboot.Build`.
  - Returns strictly non-secret `serverVersion`, `environmentMode` (`production` | `nonproduction`), 7 boolean `runtimeFlags` (`pgHttpEntries`, `metricsEnabled`, `deploymentInvestigation`, `builtinScheduler`, `personalQueryTokens`, `catalogCollectorConfigured`, `oidcConfigured`), and integer aggregate counts across active CMDB `assets` (partitioned deterministically by `byOrigin`: `manual`, `k8s`, `cloud`, `host`, `git`, `other`, plus `activeDatabaseInstances`, `readySqlQueryTargets`, `managedWorkbookEngines`, `enabledDiagnosticTargets`) and active `integrations` (`activeAlertIntegrations`, `activeImCallbacks`, `activeWebhooks`, `activeDdlRunners`, `activeMachinePrincipals`, `activeSchedules`). Zero secrets, DSNs, URLs with credentials, or hostnames are ever exposed.
- **Turnkey 6-Engine Local Playground (`deploy/demo/`)**:
  - Added local-evaluation-only `deploy/demo/docker-compose.yml`, `deploy/demo/seed.sh`, and `deploy/demo/README.md` running ControlHub (`v1.20.0` on port `18780`), metadata MySQL 8.0, and all 6 real database engines (MySQL 8.0 primary + deliberately drifted staging for live Schema Diff, PostgreSQL 16 with `pg_stat_statements` + dead-tuple bloat + unused index + PII columns, TiDB 8.5 unistore, Redis 8 with local TLS + least-privilege ACL, MongoDB 8 with local TLS + indexed collections, and ClickHouse 26 with native TLS + budgeted read-only profile).
  - `deploy/demo/seed.sh` generates ephemeral local TLS certs under `./.demo-state/` (gitignored), seeds realistic schemas/rows across all 6 engines, and wires 7 live targets, Vault credentials, DB-managed workbook engines, disclosure policies, dictionary notes, saved queries, 2 operator accounts (`admin@company.local` & `dev@company.local`), pending approvals, incidents, schedules, on-call rotation, and dependency topology.
- **Open-Source Documentation Refresh & Day-1 Enterprise Adoption Guide**:
  - Added [`docs/company-onboarding.md`](docs/company-onboarding.md) covering Day-1 production deployment, OIDC/RBAC/MFA/KMS governance, automated CMDB discovery (`collect k8s` minimal RBAC + CronJob YAML, `collect cloud`, `collect host`, `controlhub-catalog-sync`), 6-engine database onboarding + diagnostics + PII discovery + `controlhub-ddl-runner`, Prometheus/Alertmanager/IM observability, and local BYOA AI rollout (`agent-bridge` + 36-tool `controlhub-mcp`).
  - Refreshed root `README.md` capability tables, quickstart commands, and deployment links to `v1.20.0`.
- **Zero-Migration Release Packaging (`1.20.0`)**: Zero new SQL migrations (`schemaVersion` remains `72`); updated OpenAPI (`1.20.0`, zero new error codes; `214` total), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.20.0` with zero new `go.mod` dependencies.

## [1.19.0] - 2026-12-17

### Added
- **PostgreSQL Deep Diagnostics: MultiXact Wraparound, Per-Table Freeze Age & `idle in transaction` Governance**:
  - Extended `internal/dbdiag` PostgreSQL collectors (`pg_replication.go`, `pg_locks.go`, `pg_maintenance_advisor.go`, `status.go`) with strictly read-only catalog telemetry:
    - Dual-denominator MultiXact wraparound (`pg_catalog.mxid_age(datminmxid)` vs `current_setting('autovacuum_multixact_freeze_max_age')` and `2147483648`): exposes `mxidAge`, `mxidWraparoundPct`, `mxidFreezeMaxAge`, and `pg_mxid_wraparound` health evaluation (warn >= 50%, critical >= 75%).
    - Top-10 per-table freeze-age offenders (`topFreezeAgeTables` from `pg_class` + `pg_namespace`, `relkind IN ('r','m')`, excluding system schemas via `pg_catalog.starts_with`) with `schemaName`, `tableName`, `xidAge`, `mxidAge`, `tableSizeBytes`, and properly identifier-quoted `VACUUM (FREEZE, ANALYZE) "schema"."table";` suggestions.
    - Dedicated `idle in transaction` & vacuum-blocker telemetry from `pg_stat_activity` (`idleInTxCount`, `maxIdleInTxSec`, `oldestXminAgeSec`, `pg_idle_in_tx` health evaluation: warn >= 300s or count >= 10; critical >= 1800s or `holdingBackendXmin && maxIdleInTxSec >= 600`) with top-15 `sessions` ordered by `idleDurationSec DESC`, exact `(pid, backendStart)` RFC3339 identity, literal-redacted bounded `queryPreview`, optional sealed `observationHandle` for authorized operators, and strict empty-array redaction when `detailRedactedByScope == true`.
  - Enriched `GET /databases/{id}/pg-maintenance-advisor` with additive `hasPrimaryOrUniqueKey`, `repackEligible`, and quoted `repackTarget` on `PGTableMaintenanceItem` plus `xidHealth` and `idleInTxSummary` on `PGMaintenanceAdvisorResponse`.
- **Controlled `pg_repack` Online Table/Index Reorg Pull-Runner (Mirroring MySQL `gh-ost`)**:
  - Added schema migration `migrations/00072_pg_repack_runner_mode.sql` (`71 -> 72`, DeltaScope MySQL 8.0.40 `safety` audit: 0 blockers / 0 warnings / 0 notices) widening `execution_mode` `CHECK` constraints across `change_sql_execution_plans`, `change_sql_executions`, `sql_rollout_pipeline_stage_targets`, and `sql_rollout_run_targets` to admit `pg_repack`, with `guard_v119_down()` rollback protection.
  - Added `SQLExecModePGRepack`, `DDLRunnerModePGRepack`, and `DDLRunnerJobKindPGRepack` (`"pg_repack"`) with closed-target plan compiler (`internal/sqlexec/compiler_ddl_pgrepack.go`), bounded `pgRepackOptions` (`waitTimeoutSec` 10..300 default 60, `jobs` 1..4 default 1, `onlyIndexes`, and `noKillBackend` ALWAYS server-forced `true`), and live primary + `pg_repack` extension + `PRIMARY KEY` / `NOT NULL UNIQUE` precheck (`InspectPGRepackSafety`).
  - Extended `controlhub-ddl-runner` (`cmd/ddl-runner/main.go`, `internal/ddlrunner/pgrepack.go`) with `--pg-repack-binary`, `pgRepackVersion` heartbeat reporting, private `0600` ephemeral `PGPASSFILE` (properly escaping `:` and `\`, removed via `defer` on exit, zero credentials in argv/env dumps/logs), direct `exec.CommandContext` (no shell), target endpoint/primary anti-drift verification, structured `0..100` progress parsing into fenced lease updates, and `SIGTERM -> SIGKILL` process-group teardown on `cancel`, `freezeActive`, or `leaseDeadlineWatchdog`.
- **Release Packaging (`1.19.0`)**: Schema head advances `71 -> 72`; updated OpenAPI (`1.19.0`, zero new error codes; `214` total), bounded Prometheus metrics cardinality, Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.19.0` with zero new `go.mod` dependencies.

## [1.18.0] - 2026-12-17

### Added
- **IM Interactive Approval Cards Closed Loop (Slack / Feishu / WeCom / DingTalk)**:
  - Added `data_export.submitted` and `db.health_digest` to `SupportedGovernanceWebhookEvents()` and durably enqueued sanitized `data_export.submitted` events into `ops_event_outbox` atomically inside `DataExportRepository.CreateWithAudit` (zero raw SQL statements or email addresses).
  - Extended outbound interactive approval cards (`internal/webhook/format_interactive.go`) and signed inbound `/api/v1/im-callbacks/{callbackKey}` approval processing (`internal/service/im_callback_service.go`, `internal/repository/mysql/im_approval_repository.go`) to cover non-production `data_export_ticket` approvals and non-production `query_access_request` (`target_access`, `export_exception`, and `disclosure_reveal` with `schema.table.column` & duration highlights), strictly enforcing ADR-7 non-production boundaries, admin role, no self-approval, HMAC/timestamp/nonce anti-replay, and atomic audit evidence.
  - Replaced DingTalk placeholder `controlhub://im-action/...` action URLs with real live Console deep-links derived from `CONTROLHUB_BFF_CONSOLE_ORIGIN` (`{consoleOrigin}/changes/{id}`, `{consoleOrigin}/query-access?requestId={id}`, `{consoleOrigin}/query/exports?ticketId={id}`, with safe relative fallback when unset).
- **Scheduled Daily Database Health Digest (`db_health_digest` & `GET /ops/db-health-digest/preview`)**:
  - Added schema migration `migrations/00071_im_approval_and_digest_extensions.sql` (`70 -> 71`, DeltaScope MySQL 8.0.40 `safety` audit: 0 blockers / 0 warnings / 0 notices) widening `ops_scheduled_jobs.chk_sched_jobs_kind` and `ops_scheduled_job_runs.chk_sched_runs_kind` to admit `db_health_digest`, with `guard_v118_down()` rollback protection.
  - Implemented `DBHealthDigestService` (`internal/service/db_health_digest_service.go`) and `DBHealthDigestRepository` reading strictly persisted ControlHub tables (latest `db_diagnostic_snapshots`, top recent `db_slow_query_snapshots`, open DB incidents, and pending approvals backlog — zero live DB probes) with HA `db_health_digest` scheduler execution emitting `db.health_digest` outbox events rendered across Slack, Feishu, DingTalk, WeCom, and ControlHub JSON.
  - Added human-operator-session-only `GET /ops/db-health-digest/preview` (`viewer`/`editor`/`admin`, live `AccessScope` isolation, machine tokens denied with `403 machine_scope_denied`).
- **PII Auto-Discovery Enriched with Data Dictionary Notes + One-Click Masking**:
  - Enriched `DisclosureDiscoveryService.Discover` with team `schema_catalog_notes` (`business_note` & `tags_json`) fed into `dataclassification.Classify` so cryptic columns annotated with Chinese/English PII descriptions or tags (e.g. `ext_1` -> `"用户手机号"`, `"身份证号"`, `"银行卡"`, or tag `"PII"`) are discovered with additive `matchSource`, `businessNote`, and `tags` metadata.
  - Extended `DisclosureDiscoveryService.ApplySuggestions` to also bulk-create explicit `masked_no_copy` policies for `unconfigured_blocked` sensitive columns (supporting `tighten_to_masked` and `mask`, reporting `createdMaskedCount`, preserving strict `expectedScanSha256` optimistic concurrency `409 disclosure_discovery_stale`, row-level `FOR UPDATE` guards, and full audit trail).
- **Release Packaging (`1.18.0`)**: Schema head advances `70 -> 71`; updated OpenAPI (`1.18.0`, zero new error codes; `214` total), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.18.0` with zero new `go.mod` dependencies.

## [1.17.0] - 2026-12-17

### Added
- **Temporary Plaintext Reveal Requests (`kind = "disclosure_reveal"`) & Masked Column Provenance**:
  - Added schema migration `migrations/00070_query_disclosure_reveal_grants.sql` (`69 -> 70`, DeltaScope MySQL 8.0.40 `safety` audit: 0 blockers / 0 warnings / 0 notices) extending `query_access_requests` with `utf8mb4_0900_bin` column-scope columns (`schema_name`, `object_name`, `column_name`), widening `chk_qar_kind` (`disclosure_reveal`) and duration `CHECK` constraints (`15`, `30` minutes), adding `idx_qar_reveal_active`, and protecting rollbacks via `guard_v117_down()`.
  - Extended `/query-access-requests` (`POST`/`GET`, `/approve`, `/reject`, `/cancel`, `/revoke`) with strictly human-operator-session-only `disclosure_reveal` requests (`chmp_*` / machine tokens denied with `403 machine_scope_denied`), live `AccessScope` checks, bounded reveal durations (`15 | 30 | 60 | 240` min; `1440` rejected with `400 validation_failed`), fail-closed `masked_no_copy` disclosure policy verification (rejecting unconfigured/blocked and already-`raw_copy_allowed` columns), duplicate active pending request prevention (`409 resource_conflict`), and admin-only non-self approval enforcing production MFA (`403 mfa_enrollment_required`) and `approvedDurationMinutes <= requestedDurationMinutes`.
  - Wired per-operator `ActiveRevealGrantReader` into both MySQL/TiDB (`QueryDisclosureService`) and PostgreSQL (`resolvePGDisclosurePlan`) runtime disclosure paths: elevates `masked_no_copy` projected columns to `raw_copy_allowed` ONLY for the granting human operator when every source column holds an active unexpired non-revoked reveal grant (never for unconfigured/blocked columns, other users, machine tokens, or data exports), immediately re-masking on expiry (`now >= expires_at`) or admin revocation, and recording `revealGrantIds` atomically in the `query.executed` / `related_record_navigation` audit `changes`.
  - Added additive optional provenance and active grant metadata (`sourceSchema`, `sourceTable`, `sourceColumn`, `revealGrantId`, `revealGrantExpiresAt`) on `QueryResultColumn` across MySQL/TiDB and PostgreSQL so Workbench masked cells can prefill one-click temporary reveal requests and display active grant badges.
  - **Release Packaging (`1.17.0`)**: Schema head advances `69 -> 70`; updated OpenAPI (`1.17.0`, zero new error codes; `214` total), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.17.0` with zero new `go.mod` dependencies.

## [1.16.1] - 2026-12-17

### Fixed
- **Pi Coding Agent + MCP Live Startup Timeout & Stdout Isolation (`controlhub-agent-bridge v1.16.1`)**:
  - Sanitized ephemeral `settings.json` staging (`stagePiSanitizedSettingsFile`) when preparing `controlhub-pi-agent-*` `--agent-dir` workspaces, stripping resource-package loading fields (`packages`, `extensions`, `skills`, `prompts`, `themes`) while preserving provider/model/thinking/theme/API-key settings under strict `0600` (`O_CREATE|O_EXCL|O_WRONLY`, bounded size) permissions so `pi --mode rpc --no-session --agent-dir <tmp>` no longer runs `npm install` or `git clone` (~19s startup timeout + stdout JSON-RPC corruption) on session start.
  - Updated `PiRPCAdapter.buildSpawnArgs` to pass `--no-extensions` (with `--extension builtin:mcp` whenever `--agent-dir` is active so Pi's built-in `mcp.json` support stays 100% enabled), `--no-skills`, `--no-prompt-templates`, and `--no-themes` in ephemeral `--agent-dir` and ephemeral workspace sessions (never passing `--no-mcp`), bringing live `pi 1.10.0` `get_state` startup down to ~0.16s with zero stdout pollution.
- **Secret-Redacted Diagnostic Logging in `controlhub-agent-bridge`**:
  - Added concise, secret-redacted stderr diagnostic logging (wired via optional `agentbridge.Config.Logf` / `SessionManagerConfig.Logf`, defaulting to `log.Printf`, and bound to `stderr` in `cmd/controlhub-agent-bridge`) for session start failures, turn start/execution failures, unexpected runtime exits, and MCP configure/delete events while scrubbing tokens, secret URLs, pairing codes, and user prompts.
- **Strict Null-Subject Rejection in Agent Context Validation (`v1.13.1` P2 #8)**:
  - Rejected explicit JSON `"subject": null` in `ValidateContextEnvelope` (including `page_assistant`, matching `topology` and `incident`) while preserving optional omitted `subject`.
- **Release Packaging (`1.16.1`)**: Zero new database migrations (schema stays at `69`); updated OpenAPI (`1.16.1`, zero new error codes; 214 total), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.16.1` with zero new `go.mod` dependencies.

## [1.16.0] - 2026-12-17

### Added
- **PostgreSQL Table Bloat, Autovacuum & Unused/Missing Index Advisor (`GET /databases/{id}/pg-maintenance-advisor`)**:
  - Added human-operator-session-only `GET /databases/{id}/pg-maintenance-advisor` (`Cache-Control: no-store`, zero machine-token admission; `chmp_*` returns `403 machine_scope_denied`) querying strictly read-only PostgreSQL system-catalog statistics (`pg_stat_user_tables`, `pg_stat_user_indexes`, `pg_index`, `pg_constraint`) inside a read-only transaction (`SET LOCAL default_transaction_read_only = on`) with bounded timeouts (`5s` prod / `10s` non-prod) and zero user row or `pg_stat_activity.query` / `pg_stat_statements.query` SQL text access.
  - Added deterministic PostgreSQL maintenance & index advisor analysis returning `summary` aggregates (`tablesAnalyzed`, `bloatWarningCount`, `bloatCriticalCount`, `unusedIndexCount`, `unusedIndexReclaimableBytes`, `seqScanHotspotCount`), top-30 `tables` with dead-tuple ratios, `healthy|warning|critical` severity, `""|vacuum_analyze|review_index` actions, and safely double-quoted `VACUUM (ANALYZE) "<schema>"."<table>";` suggestions (rejecting NUL/control characters), top-30 `unusedIndexes` excluding primary, unique, and constraint-backed indexes with `DROP INDEX CONCURRENTLY IF EXISTS "<schema>"."<index>";` suggestions, and top-20 `seqScanHotspots` with actionable guidance.
  - Enforced live `AccessScope` (`404 db_diag_target_not_found`), fail-closed production MFA (`403 mfa_enrollment_required`), PostgreSQL-only target validation (`400 validation_failed` on non-PostgreSQL engines), live CMDB host/port drift refusal (`409 db_diag_target_drift`), production least-privilege enforcement (`422 db_diag_credential_overprivileged`), bounded concurrency (`429 query_rate_limited`), unreachable target handling (`502 db_diag_unreachable`), and whole-instance detail redaction for scoped non-admin operators.
  - **Release Packaging (`1.16.0`)**: Zero new database migrations (schema stays at `69`); updated OpenAPI (`1.16.0`, zero new error codes; 214 total), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.16.0` with zero new `go.mod` dependencies.

## [1.15.0] - 2026-12-17

### Added
- **Global Data Dictionary, Team Business Notes, Favorite Tables & Database-Wide ER Diagram (`migrations/00069_data_dictionary_notes_and_favorites.sql`)**:
  - Added schema migration `00069_data_dictionary_notes_and_favorites.sql` (schema `68 -> 69`, DeltaScope Up-only safety audit: 0 blockers / 0 warnings / 0 notices) creating `schema_catalog_notes` and `user_favorite_tables` with populated-data downgrade guard `guard_v115_down()`.
  - Added human-operator-session-only team business notes API (`GET /schema-catalog/notes`, editor/admin `PUT /schema-catalog/notes` with strict 8 KiB JSON, 1..1000-rune notes, 0..8 tags, live `AccessScope` check, and atomic `schema_catalog.note.upserted` audit, plus editor/admin `DELETE /schema-catalog/notes/{id}` with live `AccessScope` check and atomic `schema_catalog.note.deleted` audit).
  - Added human-operator-session-only personal starred tables API (`GET /me/favorite-tables`, `PUT /me/favorite-tables` with idempotent upsert, live `AccessScope` check, and 100-favorite per-user cap, and `DELETE /me/favorite-tables`).
  - Enhanced global schema catalog search (`GET /query-schema-search` and alias `GET /schema-catalog/search`) with optional additive `comment`, `businessNote`, `tags`, and `isFavorite` fields on `SchemaCatalogMatch`, live SQL table/column comment matching, and live `AccessScope`-filtered `schema_catalog_notes` merging so Chinese/English business terms return exact tables and columns even when underlying DB comments are empty.
  - Added human-operator-session-only `GET /query-targets/{id}/er-graph` (`database`, `schema`, `maxTables` 1..60 default 36) inspecting live MySQL/TiDB (`information_schema`) and PostgreSQL (`pg_catalog` / `pg_constraint`) tables, columns, primary keys, comments, and physical foreign keys, merging team business notes and caller favorite flags, running pure-Go deterministic `*_id` naming-convention edge inference (`InferEREdges`), and synthesizing dialect-quoted read-only `joinSqlSnippet` queries.
  - **Release Packaging (`1.15.0`)**: Updated OpenAPI (`1.15.0`, zero new error codes; 214 total, schema version `69`), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.15.0` with zero new `go.mod` dependencies.

## [1.14.0] - 2026-12-17

### Added
- **Configurable Per-Environment SQL Audit Rule Engine (`migrations/00068_sql_audit_rule_policies.sql`)**:
  - Added schema migration `00068_sql_audit_rule_policies.sql` (schema `67 -> 68`, DeltaScope safety-audited with 0 blockers/warnings/notices) creating `sql_audit_rule_policies` with populated downgrade guard `guard_v114_down()`.
  - Expanded the closed `internal/sqllint` catalog from 17 to **23 rules** with 6 AST-checked DBA schema governance rules across MySQL and PostgreSQL (`DDL_REQUIRE_PRIMARY_KEY`, `DDL_REQUIRE_TABLE_COMMENT`, `DDL_REQUIRE_COLUMN_COMMENT`, `DDL_REQUIRE_UTF8MB4`, `DDL_MAX_INDEXES_PER_TABLE`, `DDL_DISALLOW_FOREIGN_KEY`) defaulting to disabled in built-in defaults so `sqllint.Lint` stays 100% backward compatible with `v1.13.1`.
  - Added `sqllint.BuiltinRuleCatalog()`, `sqllint.BuildEffectivePolicy()`, and `sqllint.LintWithPolicy()` supporting three-tier inheritance (`builtin -> global_override (environmentId=0) -> environment_override`), fail-closed locked security/syntax rules (`RCE_FILE_EXFIL`, `PRIVILEGE_ESCALATION`, `SQL_PARSE_ERROR` cannot be disabled or downgraded), severity remapping, configurable integer thresholds (`DDL_MAX_INDEXES_PER_TABLE` and `LIVE_IMPACT_HIGH_ROWS`), and accurate `RiskLevel`/`HasCriticalFindings` recomputation.
  - Added human-operator-session-only `GET /sql-audit-rules?environmentId=0` (viewer/editor/admin allowed; `404 not_found` for nonexistent `environmentId > 0`), fresh global-admin `PUT /admin/sql-audit-rules` (strict 64 KiB JSON, atomic upsert + `sql_audit_rules.updated` audit event), and fresh global-admin `POST /admin/sql-audit-rules/reset` (strict 4 KiB JSON, named presets `default`, `dev_relaxed`, `staging_standard`, `prod_strict`, atomic replacement + `sql_audit_rules.reset` audit event).
  - Wired `SQLAuditRuleService` into `SQLPrecheckService`: additive optional `environmentId` on `SQLLintRequest` (`POST /changes/sql-lint`) and automatic `ScopeEnvironmentID` policy + `LIVE_IMPACT_HIGH_ROWS` threshold enforcement on `POST /changes/{id}/sql-prechecks`.
  - **Release Packaging (`1.14.0`)**: Updated OpenAPI (`1.14.0`, 214 controlled error codes, 23 `SQLAuditRuleCode` values, schema version `68`), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, `netprobe`, and `agentbridge` release pins to `1.14.0` with zero new `go.mod` dependencies.

## [1.13.1] - 2026-12-17

### Added
- **AI Assistant 2.1 — Unrestricted Page-Aware Local Chat (`controlhub-agent-bridge v1.13.1`)**:
  - Added `console_assistant` action and `page_assistant` context kind (`controlhub.agent-context/v1`) with bounded subject validation rejecting sensitive credential fields, exposing all 36 governed read-only/draft `controlhub-mcp` tools (enforced server-side by the operator's personal token scopes) and guiding structured action chips (`[[WALKTHROUGH:...]]`, `[[NAVIGATE:...]]`, `[[SQL_DRAFT:...]]`).
- **Native `controlhub-mcp` Wiring for Pi Coding Agent (`PiRPCAdapter`)**:
  - When MCP is configured, `PiRPCAdapter` creates an ephemeral `0700` `--agent-dir` directory (`controlhub-pi-agent-*`), symlinks existing read-only user config files (`auth.json`, `settings.json`, `models.json`, `keybindings.json`) from `PI_CODING_AGENT_DIR` / `~/.pi/agent` without mutating user config, writes a `0600` `mcp.json` using `${CONTROLHUB_BRIDGE_TOKEN_<rand>}` and `${CONTROLHUB_BRIDGE_SECRET_URL_<rand>}` environment interpolation (zero raw secrets written to disk), passes real credentials solely through the redacted child process environment, and removes the ephemeral `--agent-dir` on `Close()` or subprocess exit.
  - Emits `mcpAvailable` truthfully in `session.ready` across Codex, Pi, and ACP runtimes.
- **Hot-Reloadable Live MCP Configuration (`POST /v1/mcp/configure`, `DELETE /v1/mcp/configure`, `--mcp-env-file`)**:
  - Added `--mcp-env-file` (defaulting to `<state-dir>/mcp.env` under `--persistent-pairing`), loading `CONTROLHUB_MCP_URL`, `CONTROLHUB_PERSONAL_TOKEN`, and `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK` on startup when process environment variables are unset.
  - Added authenticated, thread-safe `POST /v1/mcp/configure` (strict 4 KiB JSON body, `DisallowUnknownFields`, `ResolveMCPConfigWithEnv` validation, atomic `0600` `mcp.env` persistence returning `500` on write failure, live mutex-guarded hot-reload) and `DELETE /v1/mcp/configure` (clearing live config and removing `mcp.env`), plus `mcpToolCount`, `mcpBinaryAvailable`, and `mcpUnavailableReason` on `BridgeCapabilities`.
  - Updated `controlhub-mcp` binary discovery to prefer `--mcp-bin`, then a sibling binary next to `controlhub-agent-bridge`, then `PATH`.
- **Dual-Binary Installer & Windows Release Bundling**:
  - Extended public `GET /agent-bridge/binary/{os}/{arch}` with optional `?component=bridge|mcp` (default `bridge`; invalid values return `400 validation_failed`) to serve `controlhub-mcp-<os>-<arch>[.exe]` safely from `CONTROLHUB_AGENT_BRIDGE_BIN_DIR`.
  - Updated `GET /agent-bridge/install.sh` and `GET /agent-bridge/install.ps1` to co-install `controlhub-mcp` alongside `controlhub-agent-bridge` and pass `--mcp-bin` to the background daemon (`launchd`, `systemd --user`, `nohup`, and Windows Scheduled Task).
  - Updated `.github/workflows/release.yml` to build and bundle `controlhub-mcp.exe` inside Windows `amd64`/`arm64` `controlhub-agent-bridge` release ZIP archives.
- **Zero-Migration Patch Packaging (`1.13.1`)**: Updated OpenAPI (`1.13.1`, 214 controlled error codes, schema version unchanged at 67), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, and `agentbridge` release pins to `1.13.1` with zero new `go.mod` dependencies.

## [1.13.0] - 2026-12-17

### Added
- **Local BYOA Agent Bridge 2.0 (`controlhub-agent-bridge v1.13.0`)**:
  - Added native **Pi Coding Agent RPC adapter** (`pi --mode rpc --no-session`) with strict LF-only JSONL framing, `get_state`/`prompt`/`abort` lifecycle, `agent_settled` turn ownership, fail-closed `extension_ui_request` cancellation, `--no-builtin-tools` safety on ephemeral workspaces, secret redaction, and live CLI version probing.
  - Upgraded **Codex app-server adapter** with live CLI version probing plus optional per-session `model`, `effort` (`low|medium|high|xhigh`), and `ephemeral` sidebar toggle (`true` default = hide from Codex sidebar, `false` = retain in Codex sidebar) while preserving `sandbox: "read-only"` and `approvalsReviewer: "user"`.
  - Added `--bootstrap-pairing-code-file` (read once, immediately unlinked, redacted from daemon stderr banner), opt-in `--persistent-pairing` + `--state-dir` (SHA-256 origin-bound `0600` token store with atomic writes and durable `DELETE /v1/auth/session` revocation), and authenticated `POST /v1/rescan`.
- **One-Click Agent Bridge Installer & Self-Hosted Binary Distribution**:
  - Added authenticated `GET /agent-bridge/install-info` plus public `GET /agent-bridge/install.sh`, `GET /agent-bridge/install.ps1`, and `GET /agent-bridge/binary/{os}/{arch}` (`CONTROLHUB_AGENT_BRIDGE_BIN_DIR`, falling back to `Fanduzi/ControlHub-Backend` GitHub Releases including Windows `amd64`/`arm64` archives).
  - Generated macOS `launchd` and Linux `systemd --user` daemons automatically inject sanitized user `PATH` (including `~/.local/bin` and Homebrew paths) so local `codex`/`pi` CLIs are discovered immediately on boot.
- **Operator Avatar Profile & Team Online Presence (`migrations/00067_user_avatar_and_presence.sql`)**:
  - Added migration `00067` (DeltaScope Up-only safety audit: 0 blockers / 0 warnings / 0 notices; populated-data downgrade guard `guard_v113_down()`).
  - Added human-operator-only `GET /me/profile` and `PATCH /me/profile` supporting `displayName` and 40 allowlisted free commercial animal avatar keys from `visualskills.dev/ip-as-logo` (plus `""` initials fallback), propagated through `LoginResponse`, `ManagedUser`, and Console BFF `/api/operator-session` (with window-preserving cookie reseal on profile update).
  - Added human-operator-only `POST /presence/heartbeat` and `GET /presence?range=today|7d|30d` with atomic MySQL UTC minute-bucket deduplication across tabs/devices and a 2-minute online window.
- **Optional Stateless SSRF-Guarded Custom AI Proxy (`POST /ai-assistant/proxy/chat`)**:
  - Added human-operator-only CORS relay supporting OpenAI-compatible and Anthropic endpoints with `internal/netprobe` dial-time SSRF protection, optional `CONTROLHUB_AI_PROXY_ALLOWLIST` (keeping metadata/link-local blocked), zero key/prompt logging, strict HTTP 200 payload validation, and HTTP `502 ai_proxy_auth_failed` mapping on upstream 401/403 so Console BFF never invalidates the operator session.
- **Release Packaging (`1.13.0`)**: Updated OpenAPI (`1.13.0`, 214 controlled error codes), Helm chart, Compose, systemd, `opscli`, `ddl-runner`, `webhook`/`scheduler`, and `.github/workflows/release.yml` (adding Windows `controlhub-agent-bridge.exe` release archives) with zero new `go.mod` dependencies.

## [1.12.1] - 2026-12-16

### Added
- **Scoped Non-Secret Execution Credentials Read (`GET /db-execution-credentials`)**: Fresh operator-session-only endpoint admitting active `editor` and `admin` users (rejecting viewers and machine credentials), returning `AccessScope`-filtered, enabled, non-archived `DBExecCredentialSummary` items (strictly omitting `boundHost`, `boundPort`, `dsn`, `secretRef`, and `keyId`) with optional `?resourceId` filtering.
- **Atomic Bulk Disclosure Policy Upsert/Delete (`PUT /query-disclosure-policies/bulk`)**: Fresh global-admin operator-session-only endpoint accepting 1..200 unique `(objectName, columnName)` entries in a single transaction, upserting `raw_copy_allowed` / `masked_no_copy` rows, deleting rows for `mode: "blocked"` (preserving fail-closed absent=blocked), and emitting one atomic `query.disclosure_policy.bulk_updated` audit event.
- **Managed SQL Change Creation & Enrichment**: `POST /changes` accepts optional `executionKind` (`"manual"` | `"managed_sql"`, restricting `"managed_sql"` to `database_dml` / `database_ddl`), and `ChangeRequest` responses now include optional nullable `requesterEmail`, `requesterDisplayName`, `approverEmail`, `approverDisplayName`, `resourceName`, and `resourceDisplayName`.
- **Audit & Operator Session Enrichment**: Added optional nullable `actorEmail` on `AuditEvent` and `userId` on Console BFF `/api/operator-session` login and identity responses so frontend Separation-of-Duties controls accurately identify the signed-in operator.
- **Slow Queries Noise Filter Toggle (`?includeSystem`)**: Added optional boolean `includeSystem` query parameter (default `false`) to `GET /databases/{id}/slow-queries/top`, filtering system schemas (`performance_schema`, `information_schema`, `mysql`, `sys`) and administrative/DDL/transaction/probe digests by default across MySQL and TiDB.

### Fixed
- **Workbench SQL Error Surfacing & Blocked Column Details**:
  - PostgreSQL unknown column references on materialized scopes and SQLSTATE `42703` / `42601` transport errors now return controlled `400 validation_failed` instead of `500 internal_error`, and `pgsql.ErrEvidenceUnavailable` maps to controlled `502 query_backend_error`.
  - MySQL unknown columns during disclosure preflight now return controlled `400 validation_failed` instead of collapsing into `403 query_result_disclosure_blocked`.
  - Disclosure policy refusals on both MySQL and PostgreSQL now collect all blocked columns (deduplicated, capped at 20, strictly server-resolved catalog identifiers) and return `403 query_result_disclosure_blocked` with `details["<table>.<column>"] = reason` (or `"<schema>.<table>.<column>"` for PG) without leaking raw SQL or cell data.
- **PII Auto-Discovery Coverage**: Updated `dataclassification` rules so `id_card_no`, `id_card_number`, `identity_card_no`, `identity_card_number`, `id_no`, `driver_license_no`, `driver_license_number`, `*id_card*`, and `_num` PII columns (`id_card_num`, `phone_num`, `mobile_num`, `bank_card_num`) are accurately detected without false-positiving on `card_id`, `credit_card_id`, or `order_id`.
- **Diagnostic History Zero-Value Preservation & Slow Digest Risk Tagging**: Fixed `RecordOverviewSnapshot` to preserve measured `0` uint64 metrics instead of storing `NULL`, and suppressed false `full_table_scan` risk tags on zero-row-examined or admin/DDL/system-schema digests.
- **Data Export System Worker Audit Attribution**: Background export worker terminal audits (`data_export.ready` / `data_export.failed` / stale lease reap) now truthfully record `actor_user_id = NULL` with `requesterUserId` and `workerId` in `changes`.
- **Single-TX Managed DML Guidance**: Clarified single-tx primary-key predicate 422 rejections in both MySQL and PostgreSQL compilers to suggest `executionMode: "dml_batched"` for non-primary-key predicates.
- **Zero-Migration Patch Packaging**: Bumped OpenAPI (`1.12.1`), Helm chart, Compose, systemd, `opscli`, `agentbridge`, `ddl-runner`, and `webhook`/`scheduler` release pins to `1.12.1` (schema stays at 66; zero new `go.mod` dependencies).

## [1.12.0] - 2026-12-16

### Added
- **Governed Asynchronous Data Export Tickets (`MySQL/Percona/MariaDB`, `TiDB`, `PostgreSQL`)**:
  - Added migration `00066_governed_data_export_tickets.sql` creating `data_export_requests` and `data_export_artifacts` (zero seed rows, guarded downgrade `guard_v112_down()`, DeltaScope Up-only audit: 0 blockers / 0 warnings / 0 notices).
  - Added binary envelope sealing (`credvault.Keyring.EncryptBytesContext` / `DecryptBytesContext`) supporting both local AES-256-GCM (`CHB1`) and external KMS DEK wrapping (`CHBE`) without base64 expansion so 12 MiB-capped deterministic export ZIPs fit cleanly inside `MEDIUMBLOB` on `read_only: true` HA containers.
  - Added fresh human operator-session-only REST API (`GET/POST /data-exports`, `GET /data-exports/{id}`, `POST /data-exports/{id}/{approve,reject,cancel,revoke}`, requester-only binary ZIP `GET /data-exports/{id}/download`) and pure Console SPA route `/query/exports`, with live `AccessScope`, fail-closed production MFA, anti-TOCTOU `specSha256` approval pinning, non-self admin approval, production Step-Up TOTP, and immediate ciphertext purge on consume, revoke, or TTL expiry.
  - Added multi-engine `DefaultDataExportRunner` and in-process HA `DataExportWorker` (`FOR UPDATE SKIP LOCKED`, max 1 running export per target, live disclosure re-verification at both submit and execute time, `[MASKED]` replacement for `masked_no_copy` columns, RFC 4180 CSV formula neutralization, deterministic NDJSON with unique column key disambiguation, `manifest.json` SHA-256 integrity, and periodic expiry/stale-lease sweeps).
  - Added `//go:build multiengine` real-container verification matrix (`internal/integration/v112_multi_engine_matrix_test.go`) exercising `dbdiag`, `SchemaDiff`, and `DefaultDataExportRunner` end-to-end against live `mysql:5.7`, `mysql:8.0`, `percona/percona-server:8.0`, `mariadb:11.4`, `pingcap/tidb:v8.5.0`, and `postgres:16` containers.
  - Added low-cardinality Prometheus counters `controlhub_data_exports_total` and `controlhub_data_export_downloads_total`, 5 controlled OpenAPI error codes (`206 -> 211`), ADR `docs/decisions/2026-12-16-v112-governed-data-export-tickets.md`, and updated OpenAPI, Helm, Compose, systemd, `opscli`, `agentbridge`, and `ddl-runner` release pins to `1.12.0` with zero new `go.mod` dependencies.

### Fixed
- **TiDB Default `READ ONLY` Transaction Compatibility**: Added `beginMySQLReadOnlyTx` (`internal/service/mysql_readonly_tx.go`) across MySQL-protocol target read paths (Query Workbench, Schema Browser, Schema Diff, SQL Prechecks, Disclosure Preflight, MCP Governance, and Data Exports). Clusters on MySQL/Percona/MariaDB continue using `START TRANSACTION READ ONLY` natively; only TiDB's specific Error `1235` (`function READ ONLY has only noop implementation in tidb now`) falls back to a rollback-only transaction while all other errors fail closed.

## [1.11.0] - 2026-12-16

### Added
- **Top SQL Slow Query Digest, Δ Trends & Governed Index Optimization Loop**:
  - Added migration `00065_db_slow_query_snapshots.sql` creating generation-isolated `db_slow_query_snapshots` (primary key `id`, `utf8mb4_0900_bin` `schema_name`, `(resource_id, target_generation, captured_at)` and `(resource_id, target_generation, digest, schema_name, captured_at)` indexes, zero seed rows, guarded downgrade `guard_v111_down()`, DeltaScope Up-only audit: 0 blockers / 0 warnings / 0 notices).
  - Implemented multi-engine zero-PII slow query digest collectors (`internal/dbdiag/slow_queries.go`): sortable MySQL 5.7/8.0/8.4, Percona Server, and MariaDB `performance_schema.events_statements_summary_by_digest` queries, plus shared PostgreSQL 14–17 (`pg_stat_statements` queryid-only with `RowsSent` only) and TiDB v7.5+/v8.5+ (`CLUSTER_STATEMENTS_SUMMARY` with `STATEMENTS_SUMMARY` fallback, aggregated via `GROUP BY (SCHEMA_NAME, DIGEST)` before `LIMIT` with `RowsExamined = SUM(AVG_PROCESSED_KEYS * EXEC_COUNT)`).
  - Added fresh operator-session-only `GET /databases/{id}/slow-queries/top` (with live endpoint drift `409 db_diag_target_drift` check and `FOR UPDATE` snapshot capture that skips equal or older timestamps), `GET /databases/{id}/slow-queries/trends` (reading the current target generation, reset-safe non-negative nullable Δ series with `counterResetDetected`, `(schema, digest)` drill-down, and whole-instance scope redaction for scoped non-admins), and `POST /databases/{id}/slow-queries/draft-index-change` (binding to the current diagnostic target, strict single-statement index-creation DDL via `ParseStrictDDL` rejecting `ADD PRIMARY KEY`, partition clauses, incomplete indexes, and non-concurrent PostgreSQL `CREATE INDEX`; viewer `403`; fail-closed production MFA; attached SQL precheck and `/changes/{id}` approval handoff).
  - Updated `internal/openapi/openapi.yaml` (`info.version: 1.11.0`, zero new error codes — `206` total), Helm chart (`1.11.0`), Compose, systemd, `opscli`, `agentbridge`, `ddl-runner` pins, and ADR `docs/decisions/2026-12-16-v111-slow-query-loop-and-workbench-upgrades.md` with zero new `go.mod` dependencies.

## [1.10.2] - 2026-12-16

### Changed
- **Single-Binary Container Image Diet (`< 16 MiB` compressed registry download size across `linux/arm64` and `linux/amd64`)**:
  - Removed the duplicate `COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo` layer (~4 MB uncompressed) from `Dockerfile` because `cmd/server/main.go` already embeds Go's `time/tzdata` database directly into the static binary.
  - Added regression coverage (`TestSingleBinaryDockerfileAvoidsDuplicateZoneinfo`) guarding both `Dockerfile` and `cmd/server/main.go`'s embedded `time/tzdata` import.
  - Zero new database migrations (remains schema `64`), zero new `go.mod` dependencies; updated OpenAPI, Helm chart, Compose, systemd, `opscli`, `agentbridge`, and `ddl-runner` release pins to `1.10.2`.

## [1.10.1] - 2026-12-15

### Added
- **GitHub-Style Schema Diff DDL Snapshots, Per-Table Combined Repair `ALTER TABLE` & Table Picker Pushdown**:
  - Added deterministic normalized `CREATE TABLE` rendering (`sourceCreateSql` / `targetCreateSql`) per diffed table in `internal/schemadiff/render_create.go` (preserving `COMMENT`, `ON UPDATE CURRENT_TIMESTAMP`, inline `PRIMARY KEY` / `UNIQUE KEY` / `FULLTEXT KEY` / `KEY`, `ENGINE` / `DEFAULT CHARSET` / `COLLATE` / `COMMENT`, and PG `CREATE INDEX` / `COMMENT ON`, while omitting volatile `AUTO_INCREMENT=<n>` noise).
  - Upgraded DDL synthesis (`internal/schemadiff/combined_alter.go` & `synth.go`) with per-table multi-clause `combinedAlter` (`DROP INDEX -> MODIFY COLUMN -> ADD COLUMN [FIRST|AFTER] -> DROP COLUMN -> ADD INDEX` on MySQL/Percona/MariaDB/TiDB; multi-clause `ADD/ALTER/DROP COLUMN` on PostgreSQL, plus `SET/DROP NOT NULL`, `SET/DROP DEFAULT`, and `COMMENT ON COLUMN`), graded through `sqlexec.ParseDDLTarget` and selectable via `selectedCombinedTable` on `POST /query/schema-diff/create-change`.
  - Added optional `tableNames` (up to 200 tables) to `POST /query/schema-diff`, `POST /query/schema-diff/create-change` (alongside `tablePrefix`), and MCP `diff_database_schema`, pushed directly into read-only MySQL (`BINARY TABLE_NAME IN (...)`) and PostgreSQL (`relname = ANY(...)`) catalog queries so targeted comparisons on large databases avoid the 200-table cap and stay bound into `diffSha256`.
  - Zero new database migrations (remains schema `64`), zero new `go.mod` dependencies; updated OpenAPI, Helm chart, Compose, `opscli`, and `ddl-runner` pins to `1.10.1`.

## [1.10.0] - 2026-12-14

### Added
- **Cross-Target Schema Diff & Tightening-Only Sensitive Column Auto-Discovery (Wave 1)** (#410):
  - Added pure-Go `internal/schemadiff/` (MySQL 5.7/8.0/8.4, Percona, MariaDB, TiDB, PostgreSQL 14-17) and `internal/dataclassification/` (8 closed metadata rules, zero row reads).
  - Added `POST /query/schema-diff`, `POST /query/schema-diff/create-change`, `POST /admin/query-disclosure-policies/discover`, and tightening-only `POST /admin/query-disclosure-policies/apply-suggestions` (`expectedDiffSha256` / `expectedScanSha256` CAS).
- **GitOps SQL PR Intake/Adoption & Multi-Stage Progressive SQL Rollout Pipelines (Wave 2)** (#411):
  - Added migration `00064_gitops_rollout_pipelines_and_mcp_governance.sql` adding 8 tables including Vault-sealed secret table #10 (`gitops_sql_integrations`), `gitops_sql_deliveries`, `gitops_sql_revisions`, `sql_rollout_pipelines`, `sql_rollout_pipeline_stages`, `sql_rollout_pipeline_stage_targets`, `sql_rollout_runs`, `sql_rollout_run_targets`, nullable `actor_machine_principal_id` attribution columns, and guarded `Down` procedure `guard_v110_down`.
  - Added hardened public `POST /api/v1/gitops-sql-webhooks/{integrationKey}`, admin `/admin/gitops-sql-integrations*` & `/admin/gitops-sql/rewrap`, scoped `/gitops-sql-revisions*`, `/sql-rollout-pipelines*`, and `/sql-rollouts*` (`compile -> submit -> approve -> execute`, atomic canary confirmation, Step-Up TOTP, automatic fail-stop, `pause`/`resume`/`cancel`).
- **Agent-Ready Governed MCP (Wave 3)** (#412):
  - Added two personal-only scopes (`sql_change:draft`, `query_access:request`; 9 total personal scopes; strictly excluded from service principals and `viewer` accounts).
  - Added `GET /mcp/capabilities`, `POST /changes/sql-draft`, and non-leaking `GET /query/disclosure-explain` (`shareable_only` vs admin `full_admin`), plus gated personal-token access to `POST /changes/sql-lint`, `POST /changes/{id}/sql-prechecks`, `POST /query/schema-diff` (`visibilityFiltered=true`, 768 KiB cap + `tablePrefix`), and `GET/POST /query-access-requests` (`target_access` only, IM one-click approval hard-blocked for agent-origin changes & JIT requests).
  - Expanded `controlhub-mcp` from 28 -> 36 tools (`controlhub-query-mcp` unchanged at 5 tools).
- **Zero-DB-Scrape Observability, Console BFF Routes & `1.10.0` Packaging (Wave 4)** (#413):
  - Added `internal/metrics/metrics_v110.go` (5 closed-cardinality counters: `controlhub_schema_diff_total`, `controlhub_disclosure_discovery_total`, `controlhub_gitops_webhooks_total`, `controlhub_rollout_runs_total`, `controlhub_mcp_governed_actions_total`), Prometheus alert group `controlhub.gitops_rollout`, Grafana dashboard `version: 7` (Row 10, 39 panels), pure Console SPA routes (`/databases/schema-diff`, `/changes/rollouts`, `/changes/rollouts/{id}`), OpenAPI `1.10.0`, Helm chart `1.10.0`, and ADR `docs/decisions/2026-12-14-v110-schema-diff-gitops-rollouts-and-agent-mcp.md`.

## [1.9.0] - 2026-12-14

### Added
- **Controlled SQL Change Execution Foundation, Vault Table #9 & Bounded `dml_single_tx` (Wave 1)** (#397, #404):
  - Added schema migration `00063_sql_change_execution_engine.sql` (`62 -> 63`, zero seed rows, guarded downgrade `guard_v190_sql_exec_down`) creating 5 tables (`db_execution_credentials`, `change_sql_execution_plans`, `db_ddl_runners`, `change_sql_executions` with generated `active_lock_key` unique index `uk_cse_active_target_db` covering active + `unknown` states, and `change_sql_execution_steps`) and extending `change_requests` with `database_dml`, `execution_kind`, and `approved_sql_execution_plan_id`.
  - Added fresh global-admin `/admin/db-execution-credentials*` (Vault-sealed secret table #9 isolated from Query Workbench and DB Diagnostics with AAD `db-exec-cred:<secret_ref>` and `policyVersion`), `GET/POST /changes/{id}/execution-plans` (closed-grammar AST compiler, live read-only table inspection, optional SSRF-guarded DeltaScope Server `POST /v1/audit` HTTP adapter, immutable `planSha256`), `GET/POST /changes/{id}/execution` (production Step-Up TOTP, `cap + 1` zero-write rollback, ambiguous commit -> `unknown`), and fresh admin `POST /changes/{id}/execution/reconcile`. Unconditionally blocked one-click IM approval for `managed_sql` changes. Added 12 controlled error codes (`167 -> 179`).
- **Batched Throttled DML, Drift-Safe Rollback & Multi-Engine Native Online DDL (Wave 2)** (#398, #405):
  - Added single-integer-PK `dml_batched` (ascending PK cursor sealed in Vault, replica-lag hold gate, operator `pause`/`resume`/`cancel`/`throttle_update` via `POST /changes/{id}/execution/control`, opt-in target-local PostgreSQL `_controlhub_rollback.rb_<key>` CAS CTE rollback via `POST /changes/{id}/execution/rollback`) and native online DDL modes (`mysql_instant`, `mysql_inplace`, `pg_safe_ddl`, `tidb_native_ddl`). Added 4 controlled error codes (`179 -> 183`).
- **Pull-Mode `controlhub-ddl-runner` for `gh-ost v1.1.11` & `binlogviz flashback` (Wave 3)** (#399, #406):
  - Added fresh global-admin `/admin/db-ddl-runners*` (`chdr_<64-hex>` rotating tokens with bounded grace overlap and optional `X-ControlHub-Runner-Image-Digest` pinning), dedicated `ddlRunnerAuth` pull-mode runner endpoints (`/ddl-runner/heartbeat`, `/claim`, `/executions/{id}/lease`, `/executions/{id}/complete`), writable-primary `--assume-master-host` `mysql_ghost` plans with Step-Up TOTP `POST /changes/{id}/execution/cut-over`, and exact session-GTID `POST /changes/{id}/execution/flashback-plan` + `binlogviz flashback` guarded rollback. Added 4 controlled error codes (`183 -> 187`).
- **Zero-DB-Scrape Execution Observability, Companion Packaging & `1.9.0` Release Prep (Wave 4)** (#400, #407):
  - Added 8 closed-cardinality Prometheus metrics (`internal/metrics/metrics_sqlexec.go`), Prometheus alert group `controlhub.sql_execution` (4 rules in both CRD and standalone formats), Grafana dashboard row 9 (`version: 6`, 35 panels), Helm chart `1.9.0` (`sqlExecution.deltascope.*`, optional non-root read-only `ddlRunner` Deployment), Zero-K8s Compose companion profiles (`--profile deltascope`, `--profile binlog-server`, `--profile ddl-runner`), OpenAPI `1.9.0` (`187` controlled error codes), and ADR `docs/decisions/2026-12-14-v190-sql-change-execution-engine.md` with zero new `go.mod` dependencies.

### Fixed
- **`Dockerfile.ddl-runner` Toolchain & Target Arch Alignment** (#408): Aligned `GO_VERSION=1.26` and BuildKit `TARGETARCH` in `Dockerfile.ddl-runner` for multi-arch `controlhub-ddl-runner` builds.

## [1.8.0] - 2026-12-14

### Added
- **Multi-Engine Database Diagnostics Foundation & Vault Table #8 (Wave 1)** (#393, #401):
  - Added schema migration `00062_db_diagnostics_and_remediation.sql` (`61 -> 62`, zero seed rows, guarded downgrade `guard_v180_db_diag_down`) creating 5 tables (`db_diagnostic_credentials`, `db_diagnostic_targets`, `db_diagnostic_target_generations`, `db_diagnostic_snapshots`, `db_remediation_actions`) and widening `ops_scheduled_jobs`/`ops_scheduled_job_runs` `CHECK` constraints to admit `db_diagnostics_sweep`.
  - Extended Vault secret inventory, lock-free CAS rewrap, `controlhub doctor` Check #4, and compliance sanitization to 8 secret tables covering `db_diagnostic_credentials` (AAD `db-diag-cred:<credential_kind>:<secret_ref>`).
  - Added fresh global-admin `/admin/db-diagnostic-credentials*` (least-privilege `/test` probe rejecting overprivileged `diagnostic_ro` in production with `422 db_diag_credential_overprivileged`) and `/admin/db-diagnostic-targets*` (host/port-pinned CMDB bindings with monotonic `targetGeneration`), plus fresh operator-session-only `GET /databases/{id}/diagnostics/overview` & `/history` with MySQL/Percona/MariaDB safe-by-construction collectors (zero raw SQL or `LOCK_DATA` exposure, live `AccessScope` whole-instance redaction, and `409 db_diag_target_drift` checks). Added 9 controlled error codes (`153 -> 162`).
- **PostgreSQL/TiDB Collectors, Optional BinlogServer/TiCDC, HA Sweep & Controlled Session Remediation (Wave 2)** (#394, #402):
  - Added PostgreSQL 14–17 and TiDB v7.5+/v8.5+ safe-by-construction diagnostic collectors plus optional SSRF-guarded `BinlogServer` and `TiCDC` HTTP v2 read-only integrations.
  - Added HA `db_diagnostics_sweep` scheduled job execution with keyset-cursor anti-starvation target selection, scoped snapshot retention pruning, and deduplicated critical auto-incidents (`open_internal_group_key`).
  - Added two-phase controlled session remediation (`GET/POST /databases/{id}/remediations`) enforcing Vault-sealed single-use `observationHandle`s (120s TTL), single-use Step-Up TOTP on production/MFA-enabled operators, live session identity verification, fail-closed admin-only hard terminate (`CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE=on`), and sanitized `db.remediation.executed` outbox/webhook events. Added 5 controlled error codes (`162 -> 167`).
  - Added zero-DB-scrape diagnostic Prometheus metrics (`internal/metrics/metrics_dbdiag.go`), alert rules, Grafana dashboard row, OpenAPI `1.8.0` (`167` controlled error codes), Helm/Compose/systemd `1.8.0` pins, and ADR `docs/decisions/2026-12-13-v180-db-diagnostics-and-remediation.md` with zero new `go.mod` dependencies.

### Fixed
- **Console BFF Step-Up MFA Session Preservation** (#403): Preserved the operator BFF session cookie when an upstream step-up action returns `401 invalid_mfa_code` instead of clearing the signed-in session.

## [1.7.0] - 2026-12-12

### Added
- **Pure-Go SQL Change Linter & Two-Tier Zero-Write Read-Only Impact Precheck (Wave 1)** (#388):
  - Added migration `00061_sql_change_prechecks_and_team_snippets.sql` creating append-only `change_sql_prechecks` (`ON DELETE RESTRICT` on change, target resource, and creator, `CHAR(64) ascii_bin` SHA-256 digests, `(change_request_id, id)` index), adding nullable `change_requests.approved_sql_precheck_id` without altering `spec_sha256` computation, creating `team_sql_snippets` with generated `scope_uniqueness_key = COALESCE(owning_team_id, 0)` eliminating MySQL `NULL != NULL` duplicate global names, seeding zero rows, and guarding downgrade with `guard_v170_phase3_down`.
  - Implemented dependency-free pure-Go `internal/sqllint/` reusing pinned `vitess/sqlparser` (MySQL/TiDB) and WASM `wasilibs/go-pgquery` (PostgreSQL via shared `pgsql.EnsureInitialized()`) with a comment/quote/dollar-quote-aware lexer (unpacking MySQL `/*!...*/` executable comments into `MYSQL_EXECUTABLE_COMMENT`), 17-rule closed catalog (`RCE_FILE_EXFIL`, `PRIVILEGE_ESCALATION`, `DESTRUCTIVE_DROP_DATABASE`, `DESTRUCTIVE_DROP_OR_TRUNCATE`, `DML_MISSING_WHERE`, Boolean-accurate `DML_TAUTOLOGY_WHERE` with zero false positives on `status='active' AND 1=1`, `DDL_LOCK_RISK`, `DYNAMIC_SQL_OR_DO_BLOCK`, `SQL_PARSE_ERROR` fail-closed fallback, `MULTI_STATEMENT_DDL_DML_MIX`, etc.), normalized table extraction, and Tier B synthesized `SELECT` candidates.
  - Implemented zero-write two-tier `service.SQLPrecheckInspector` enforcing `TargetAccessResolver`, live `AccessScope`, production MFA, `non_prod_only` policy, MySQL `MultiStatements == false` fail-closed DSN guard, `ActiveQueryRegistry`, per-actor (2) / global (16) concurrency caps (`429 query_rate_limited`), `5s` prod / `10s` non-prod deadlines, Tier A parameterized `information_schema`/`pg_catalog` metadata inside `ReadOnly: true` + `Rollback()`, and Tier B double-guarded synthesized `SELECT 1 FROM ... WHERE ...` through `QueryGuard.GuardExplainSelect` / `pgsql.GuardPG` -> sealed `MySQLExplainExecutor` / `PGExplainRunner` (`EXPLAIN ANALYZE` and raw DDL/DML are never sent to target DBs).
  - Added operator-session-only `POST /changes/sql-lint`, `GET/POST /changes/{id}/sql-prechecks`, and `GET /changes/{id}/sql-prechecks/{precheckId}` (live inspection strictly outside the control-plane DB transaction, `FOR UPDATE` status/scope re-check + atomic `change.sql_precheck.attached` audit), enriched `GET /changes/{id}` with optional `latestSqlPrecheck` and `approvedSqlPrecheckId`, and added the admin-only anti-TOCTOU critical-finding approval gate (`acknowledgeCriticalSql` + `criticalPrecheckId`, else `409 change_sql_critical_ack_required`, blocking one-click IM approval of critical SQL changes while preserving 100% `v1.3.0` behavior for changes without prechecks).
- **Governed Team SQL Snippet Library (Wave 1)** (#388):
  - Added operator-session-only `GET/POST /query/team-snippets` and `GET/PATCH/DELETE /query/team-snippets/{id}` with live `AccessScope` isolation (`is_global = 1` OR in-scope team rows, `404 team_snippet_not_found` out-of-scope), global-admin-only `isGlobal`, viewer read-only (`403`), optimistic `expectedVersion` locking under `FOR UPDATE` (`409 team_snippet_conflict`), Unicode C0/C1/Cf/invisible-only input rejection, mandatory read-only single-`SELECT` AST validation across `mysql`/`tidb`/`postgresql`/`clickhouse` (blocking DDL/DML/`INTO OUTFILE`/ClickHouse external table functions), and atomic `team_snippet.{created,updated,deleted}` audits with zero raw SQL.
- **Zero-DB-Scrape Phase 3 Telemetry & Observability Parity (Wave 1)** (#388):
  - Added `internal/metrics/metrics_phase3.go` pre-seeding 3 closed-enum metric families (`controlhub_sql_prechecks_total`, `controlhub_sql_precheck_duration_seconds`, `controlhub_team_snippets_total`) wired cleanly in `serverboot_phase3.go` / `serverboot_metrics.go`.
  - Added `controlhub.sql_precheck` rule group (`ControlHubSQLPrecheckLiveFailures`, `ControlHubSQLPrecheckCriticalSpike`) identically to both `deploy/observability/prometheus-alerts.yaml` and `deploy/observability/prometheus-rules.yml` (`8 groups / 25 rules`), and upgraded `deploy/observability/grafana-dashboard.json` to `version: 4` (`7 rows / 29 panels`).

### Changed
- **Release Prep (`1.7.0`)** (#388):
  - Bumped OpenAPI (`internal/openapi/openapi.yaml` to `1.7.0` with all 9 Phase 3 routes and 5 new controlled error codes totaling `153`: `change_sql_critical_ack_required`, `sql_precheck_not_found`, `sql_precheck_target_unsupported`, `team_snippet_conflict`, `team_snippet_not_found`), Helm chart (`charts/controlhub/Chart.yaml`), Compose/systemd defaults, agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.7.0`), netprobe/scheduler user-agents, and collector user-agents to `1.7.0`; updated `docs/upgrading.md` and added ADR `docs/decisions/2026-12-12-v170-sql-change-prechecks-and-team-snippets.md`.

## [1.6.0] - 2026-12-12

### Added
- **Built-In Multi-Replica HA Scheduler, Pure-Go TLS Scanner & Unified Expiry Radar (Wave 1)** (#380):
  - Added migration `00060_scheduler_expiry_radar_and_status_page.sql` adding `resource_probe_configs.target_host`, expiry indexes on `machine_principal_credentials` and `query_access_requests`, partial-unique `incidents.open_internal_group_key`, `ops_scheduled_jobs`, `ops_scheduled_job_runs`, `resource_tls_certificates`, `expiry_alert_dispatches`, `status_page_components`, and `incident_status_updates` (zero auto-seeded rows + guarded `Down` procedure `guard_v160_phase2_down`).
  - Extracted pure-Go `internal/netprobe` (`ssrf.go`, `probe.go`, `tls_inspect.go`) with zero import cycles and fail-closed in-process SSRF defaults (`CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE=off` by default; `CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS` as a strict exclusive allowlist when non-empty; unconditional dial-time denial of loopback, link-local, IMDS, NAT64, 6to4, Teredo, and zoned IPv6).
  - Implemented multi-replica HA `FOR UPDATE SKIP LOCKED` `service.BuiltinScheduler` with 32-hex lease fencing tokens, UTC `UTC_TIMESTAMP(6)` scheduling, pure-Go DST-safe 5-field POSIX cron parser with minimum cadence floors (`>= 60s` for `active_health_probe`, `>= 5m` for `tls_cert_scan`, `expiry_radar_sweep`, `runbook_dry_run`), closed 4-kind job allowlist, side-effect-free `runbook_dry_run`, manual trigger cooldown (`409 scheduled_job_already_running`), single post-batch RCU read-model refresh, and bounded retention pruning (`30d` job runs, `180d` expiry dispatches).
  - Implemented pure-Go handshake-only `crypto/tls` certificate inspection (`MinVersion: TLS1.2`, explicit `x509.Verify` even on expired/self-signed certs), scope-isolated `GET /ops/expiry-radar` (zero secrets/hashes/tokens), re-arming `expiry_alert_dispatches` outbox alerting (`expiry.warning` / `expiry.critical`), and race-free production TLS expiry auto-incidents.
- **Authenticated Zero-Trust Company Service Status Page & Curated Stakeholder Updates (Wave 2)** (#381):
  - Added global-admin operator-session-only (`RouterAdmin`, `403 machine_scope_denied` for `chmp_*`) `/admin/status-page/components` (`GET`/`POST`) and `/admin/status-page/components/{id}` (`PATCH`/`DELETE`) binding active non-archived `service` CIs with plain-text validation (rejecting control chars and HTML angle brackets), `409 status_component_conflict`, `404 status_component_not_found`, and atomic `status_component.{created,updated,deleted}` audit events.
  - Added scoped `/incidents/{id}/status-updates` (`GET`/`POST`) and `/incidents/{id}/status-updates/{updateId}` (`PATCH`) with live `AccessScope` enforcement (`404 incident_not_found` out-of-scope, `404 status_update_not_found` on missing/mismatched incident), viewer read-only denial (`403 forbidden`), instant retraction (`isPublished: false`), and atomic `audit_events` + `incident_timeline_events` writes.
  - Added authenticated `GET /status/overview` accessible to ALL active authenticated users (`admin`, `editor`, `viewer`, `global`, `scoped`; `401` anonymous, `403 machine_scope_denied` for `chmp_*`), projecting strictly published `status_page_components` (with derived status + optional honest 30d availability SLO summary using nullable `actualPercent`), active & recent (7d) curated stakeholder incidents, and active & upcoming (14d) `maintenance_window` schedules (stripping internal `reason` and excluding `change_freeze`), backed by comprehensive negative redaction proof integration tests.
- **Console BFF Pure Route Gate, Zero-DB-Scrape Scheduler Metrics, Observability Pack, Helm & Doctor Check #11 (Wave 2)** (#381):
  - Registered `"/status"`, `"/schedules"`, and `"/expiry-radar"` in `internal/consolebff/spa.go` (`isPureConsoleRoute`) while keeping `/status/overview` API-proxied.
  - Added `internal/metrics/metrics_scheduler.go` pre-seeding 5 closed-enum metric families (`controlhub_scheduler_runs_total`, `controlhub_scheduler_run_duration_seconds`, `controlhub_active_probes_total`, `controlhub_tls_scans_total`, `controlhub_expiry_alerts_total`) wired in `serverboot_scheduler.go` / `serverboot_metrics.go` with zero SQL queries during `GET /metrics`.
  - Added `controlhub.scheduler` rule group (`ControlHubSchedulerRunFailures`, `ControlHubSchedulerLeaseExpirations`, `ControlHubExpiryCriticalAlerts`) identically to both `deploy/observability/prometheus-alerts.yaml` and `deploy/observability/prometheus-rules.yml`, and upgraded `deploy/observability/grafana-dashboard.json` to `version: 3` (27 visualization panels across 6 rows).
  - Added non-secret `builtinScheduler:` values to `charts/controlhub/values.yaml` & `templates/deployment.yaml`, and added `controlhub doctor` Check #11 (`builtin_scheduler` in `internal/opscli/doctor_scheduler.go`).

### Changed
- **Release Prep (`1.6.0`)** (#381):
  - Bumped OpenAPI (`internal/openapi/openapi.yaml` to `1.6.0` with all 16 Phase 2 routes and 6 new controlled error codes `scheduled_job_already_running`, `scheduled_job_conflict`, `scheduled_job_not_found`, `status_component_conflict`, `status_component_not_found`, `status_update_not_found`), Helm chart (`charts/controlhub/Chart.yaml`), Compose/systemd defaults, agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.6.0`), netprobe/scheduler user-agents, and collector user-agents to `1.6.0`; updated `docs/upgrading.md` and added ADR `docs/decisions/2026-12-12-v160-scheduler-expiry-radar-and-status-page.md`.

## [1.5.1] - 2026-12-12

### Added
- **Turnkey Zero-K8s Production Stack (`deploy/compose/`)** (#378):
  - Added production-hardened Docker Compose stack under `deploy/compose/` with internal-only `mysql:8.0` (`utf8mb4`, `mysqladmin ping` healthcheck, zero hardcoded passwords or host port exposure), explicit one-shot `migrate` (`restart: "no"`), non-root `read_only: true` `cap_drop: [ALL]` `no-new-privileges:true` `controlhub` (`ghcr.io/fanduzi/controlhub:v1.5.1`, `/readyz` built-in healthcheck, authenticated `/metrics`), and automatic HTTPS `caddy:2.9-alpine` reverse proxy (`Caddyfile` with security headers and external `/metrics` denial).
  - Added opt-in `observability` profile (`docker compose --profile observability up -d`) bundling loopback-bound `prom/prometheus:v3.2.1` (mounting standalone rule mirror `deploy/observability/prometheus-rules.yml` verified structurally identical to `prometheus-alerts.yaml`), `prom/alertmanager:v0.28.1` (with documented ControlHub alert intake webhook template), and `grafana/grafana:11.6.0` auto-provisioning the Prometheus datasource and all 23 panels from `deploy/observability/grafana-dashboard.json` with zero manual JSON import.
  - Added opt-in non-production `vault` profile (`--profile vault`) demonstrating external Vault Transit KMS wiring without Kubernetes, plus `.env.example` (zero real secrets) and `deploy/compose/README.md`.
- **Hardened Single-Binary Linux VM `systemd` Packaging (`deploy/systemd/`)** (#378):
  - Added hardened `deploy/systemd/controlhub.service` (`User=controlhub`, `EnvironmentFile=/etc/controlhub/controlhub.env`, `ExecStartPre=/usr/local/bin/controlhub doctor`, `ExecStart=/usr/local/bin/controlhub serve`, `NoNewPrivileges=yes`, `ProtectSystem=strict`, `ProtectHome=yes`, `PrivateTmp=yes`, `ProtectKernelTunables=yes`, `RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX`), `deploy/systemd/controlhub.env.example`, and `deploy/systemd/README.md`.
- **Pure-Go `controlhub init` CLI** (#378):
  - Added `controlhub init` (`cmd/server/cli_init.go`, `internal/opscli/init_config.go`) supporting `--out`, `--mode <compose|systemd|env>`, `--console-origin` (strict origin validation enforcing HTTPS in production), `--dsn`, `--environment <production|nonproduction>`, `--with-observability`, and `--force`.
  - Generates CSPRNG (`crypto/rand`) `JWT_SECRET`, `CONTROLHUB_BFF_SESSION_KEY`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, `MYSQL_ROOT_PASSWORD`, `MYSQL_PASSWORD`, `CONTROLHUB_METRICS_TOKEN`, and `GRAFANA_ADMIN_PASSWORD`, writes `.env`/`controlhub.env`, `prometheus-metrics.token`, and `controlhub.service` atomically with `0600` permissions, refuses to overwrite existing files without `--force`, and never prints secret values to stdout or stderr.
- **Static Compose/systemd Validation & Concurrent Metrics Race Test** (#378):
  - Added `internal/opscli/compose_systemd_artifacts_test.go` verifying Compose hardening, zero hardcoded secrets, rule parity between `prometheus-alerts.yaml` and `prometheus-rules.yml`, Grafana provisioning, and byte-for-byte `systemd` unit parity with `opscli.RenderSystemdUnit()`.
  - Added `TestOpsMetrics_ConcurrentRecordAndWritePrometheus` (`P2-4`) hammering all operational metric writers concurrently alongside `WritePrometheus()` under `-race`.

### Fixed
- **v1.5.0 Wave 2 Audit P2 Hardening Sweep** (#378):
  - **`P2-1` (Escalation Ticker Telemetry)**: `EscalationRepository.ProcessDueEscalations` now returns only the count of escalation steps actually dispatched; disabling an inactive, empty-step, or out-of-range escalation policy emits `controlhub_escalations_total{result="exhausted"}` without double-counting `result="dispatched"`.
  - **`P2-2` (Compliance Export Sanitization)**: Required a non-alphanumeric boundary before `cv1.`/`ev1.`/`wh1.` in `scrubComplianceString` so benign hostnames/filenames (`dev1.example.com`, `rev1.yaml`) are not over-redacted, while redacting embedded `http://`/`https://` URLs appearing after leading free text.
  - **`P2-3` (Helm KMS Cache TTL & Volume Mounts)**: Updated `charts/controlhub/templates/deployment.yaml` so bare integer `kms.unwrapCacheTtl: 0` renders `CONTROLHUB_KMS_UNWRAP_CACHE_TTL="0"` cleanly (and omits `null`/empty), and added optional `extraVolumes` / `extraVolumeMounts` to `values.yaml` and `deployment.yaml` for mounting CA/mTLS certificates.
  - **`P2-5` (Alert Intake & Compliance Telemetry Accuracy)**: Emitted `controlhub_incidents_total{action="mitigated"}` (with persisted incident severity) strictly when alert resolution transitions an incident to `mitigated` (preserving `[W1-P1-2]` human-only closure without double-counting `resolved`), recorded `controlhub_alert_intake_total{result="rejected"}` on all pre-tx and `IngestAlertTx` DB/gate failures, and deferred `ComplianceService.ExportEvidencePack` failure telemetry until after client-side `400` validation so operator typos do not fire `ControlHubComplianceExportFailures`.

### Changed
- **Release Prep (`1.5.1`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), Compose defaults, agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.5.1`), and collector user-agents to `1.5.1` with zero new DB migrations (schema remains `59`).

## [1.5.0] - 2026-12-12

### Added
- **External Envelope KMS Provider (`ev1.`) & Lock-Free 7-Table Vault Rewrap (Wave 1)** (#371):
  - Extended `internal/credvault/` with `EnvelopeKeyProvider`, `ev1.<logicalKeyId>.<b64url(wrappedDEK)>.<b64url(nonce12||gcmCT)>` envelope format with injective local AES-256-GCM AAD (`ev1:<logicalKeyId>:<ref>`), fresh 32-byte random DEK per write with `defer clear(dek)`, deterministic `VARCHAR(64)`-safe logical key ID derivation (`DeriveLogicalKeyID`), transparent decryption of legacy `cv1.*` / `wh1.*` envelopes, and rollback legacy external KMS decryption (`CONTROLHUB_KMS_LEGACY_PROVIDER`).
  - Implemented zero-SDK pure-Go providers for HashiCorp Vault Transit (`vault_transit`, omitting `context` unless `CONTROLHUB_KMS_VAULT_DERIVED=on`, bounded `<= 8 KiB` token-file read with buffer zeroing, bidirectional `derived` mismatch health guard), AWS KMS (`aws_kms` with pure-Go SigV4 signing `x-amz-target` + `EncryptionContext`), and enterprise generic HTTP KMS (`http_kms` `/v1/wrap`, `/v1/unwrap`, `/v1/health`) behind a dedicated SSRF/TLS-hardened HTTP client (`Proxy: nil`, no redirects, TLS 1.2+, HTTPS-only in production, dial-time IMDS/NAT64/link-local/zoned-IPv6 denial, `64 KiB` response cap, `5s` timeout) and bounded LRU/TTL unwrap cache (`0..300s`, singleflight dedupe, `clear(dek)` on eviction/expiry/`Close`).
  - Completed 7-table Vault rewrap coverage by adding lock-free Compare-And-Swap (`WHERE id = ? AND <ct> = ?`) rewrap across `query_credential_secrets`, `governance_webhooks`, `user_mfa_totp`, `alert_integrations`, `runbook_targets`, `im_callback_configs`, and `ci_integrations` in `controlhub vault rewrap` and fresh global admin `POST /admin/security/vault/rewrap`.
  - Added fresh global admin `GET /admin/security/kms-status` and `POST /admin/security/kms-test` (`503 kms_unavailable`), upgraded `controlhub doctor` Check #4 (`credential_vault`) to inspect all 7 secret tables, and added Check #10 (`kms_provider` in `internal/opscli/doctor_kms.go`).
- **SOC2 / ISO27001 Enterprise Compliance Audit Center & Verifiable Evidence Packs (Wave 1)** (#371):
  - Added migration `00059_compliance_evidence_exports.sql` introducing immutable `compliance_evidence_exports` ledger (`ON DELETE RESTRICT`, SHA-256 `CHAR(64) ascii_bin` columns, guarded `Down` procedure `guard_v150_compliance_down`) and time-leading export indexes (`query_executions.idx_query_executions_created`, `query_access_requests.idx_qar_created`).
  - Added fresh global admin (`RouterAdmin` + service-level `Unrestricted` guard, `403 machine_scope_denied` for `chmp_*`) `GET /admin/compliance/posture` evaluating 10 honest real-SQL SOC2/ISO27001 controls with closed `pass|warn|fail|insufficient_data` statuses (zero fabricated percentages), `GET /admin/compliance/evidence-packs`, and `POST /admin/compliance/evidence-packs` producing byte-for-byte deterministic, bounded (`<= 90d`, `<= 10,000` rows/artifact, inline-enforced `<= 12 MiB` `413 compliance_export_too_large`), formula-neutralized, strictly redacted (zero secrets, ciphertexts, hashes, `chmp_`/`chci_` tokens, embedded DSNs, SQL statements, or private `incident_postmortem_drafts`) `.zip` archives with `manifest.json` per-file SHA-256 + `rootHash` and fail-closed ledger + self-audit persistence.
- **Full `v1.2–v1.5` Zero-DB-Scrape Prometheus Metrics & Observability Pack (Wave 2)** (#372):
  - Added `internal/metrics/metrics_ops.go` pre-seeding all 12 closed-enum operational metric families (`controlhub_alert_intake_total`, `controlhub_incidents_total`, `controlhub_escalations_total`, `controlhub_outbox_events_total`, `controlhub_changes_total`, `controlhub_runbook_executions_total`, `controlhub_im_callbacks_total`, `controlhub_ci_webhooks_total`, `controlhub_discovery_runs_total`, `controlhub_kms_operations_total`, `controlhub_kms_operation_duration_seconds`, and `controlhub_compliance_exports_total`) wired cleanly via `internal/serverboot/serverboot_metrics.go` with zero SQL queries during `GET /metrics`.
  - Expanded `deploy/observability/prometheus-alerts.yaml` to **6 rule groups / 20 rules** (`controlhub.availability`, `controlhub.database`, `controlhub.governance`, `controlhub.sre_pipeline`, `controlhub.integrations`, `controlhub.kms`) and upgraded `deploy/observability/grafana-dashboard.json` to `version: 2` with **23 visualization panels across 5 collapsible rows**.
  - Added `internal/opscli/observability_artifacts_test.go` enforcing strict live-registry metric-name parity, PromQL selector & `by (...)` label-key parity, balanced syntax, rule annotations/severities, unique Grafana panel IDs, valid grid coordinates, and forbidden high-cardinality label guards.
- **Helm Chart External KMS Support (Wave 2)** (#372):
  - Added non-secret `kms:` configuration block (`provider`, `legacyProvider`, `keyId`, `legacyKeyId`, `unwrapCacheTtl`, `caFile`, `clientCertFile`, `clientKeyFile`, `allowLoopback`, `vault`, `aws`, `http`) to `charts/controlhub/values.yaml` and `charts/controlhub/templates/deployment.yaml`, keeping all KMS credentials strictly inside `existingSecret` (verified in `TestHelmChartArtifactsValidAndSecure` and `helm lint`).

### Changed
- **Wave 1 Audit P1 Hardenings & Release Prep (`1.5.0`)** (#372):
  - Bounded `VaultTransitProvider.resolveToken()` token-file reads to `<= 8 KiB` with buffer zeroing, enforced bidirectional `derived` key mismatch rejection in `CheckHealth`, added inline `boundedArchiveWriter` (`12 MiB`) abort in `BuildComplianceEvidencePackZIP`, added explicit SQL `LIMIT` + `rows.Err()` checks across all 5 integration inventory cursors, hardened `scrubComplianceString` against embedded ciphertexts/hashes/tokens/DSNs/URIs, rejected active/legacy KMS `KeyID` collisions at `ParseKMSConfig`, and lowercased custom SigV4 hosts.
  - Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.5.0`), and collector user-agents to `1.5.0`; updated `docs/upgrading.md` (with zero-downtime `env -> external KMS -> env` 7-table rewrap runbook) and added ADR `docs/decisions/2026-12-12-v150-compliance-kms-and-observability.md`.

## [1.4.0] - 2026-12-11

### Added
- **Full-Stack SRE `controlhub-mcp` & BYOA Personal Postmortem Drafts + Service SLOs & Error Budgets (Wave 1)** (#364):
  - Added migration `00057_sre_mcp_drafts_and_service_slos.sql` widening `machine_principal_credentials` scopes cap (`1..16`) and adding `incident_postmortem_drafts`, replay-safe UTC hourly `resource_health_probe_buckets`, and `service_slos`.
  - Added personal-only scopes `ops:read` and `postmortem:draft`, fail-closed production MFA gating + `PersonalQueryBudget` charging on personal SRE reads, air-gapped per-owner `/incidents/{id}/postmortem-draft` with strictly human-session-only `/promote`, least-privilege `controlhub-mcp` SRE tools + `incident_triage` bridge action, and scoped Service SLOs `/ops/slos*` with zero-fake SLI math (`null` on zero denominator, merged incident interval union, multi-window 1h/6h probe burn rates).
- **Zero-Trust Enterprise IM Interactive Approval Callbacks & Outbound Interactive Cards (Wave 2)** (#365):
  - Added migration `00058_im_callbacks_ci_receipts_and_cloud_discovery.sql` introducing `user_im_identities`, `im_callback_configs`, `im_callback_nonces` (pruned via outbox maintenance pruner), `ci_integrations`, 3-way exclusive-or actor support (`actor_ci_integration_id`) + `VARCHAR(512)` `source_url` on `service_deployments`, and `'cloud'` in `discovery_runs.source`, all protected by guarded `Down` procedures (`SQLSTATE '45000'`).
  - Added fresh-admin `/admin/im-callbacks*` (with `POST /admin/im-callbacks/rewrap`) and `/admin/im-identities*` CRUD endpoints, plus hardened public `POST /api/v1/im-callbacks/{callbackKey}` verifying raw-body cryptographic signatures (`±300s`) for Slack, Feishu/Lark (including post-signature `url_verification`), WeCom (encrypted AES-256-CBC+SHA1 and signed HMAC modes), and DingTalk with uniform `401`, `415` no-gzip, `256 KiB` cap, IPv6 `/64` shared MySQL rate limiting, `im_callback_nonces` replay protection (`409 callback_replayed`), admin-verified tenant-bound actor resolution, live user/role/MFA/scope re-checks, and ADR-7 hard non-production low/medium risk boundaries (`403 im_callback_production_forbidden`).
  - Enqueued atomic `change.submitted` and `runbook.approval_requested` outbox events and added `internal/webhook/format_interactive.go` rendering Approve/Reject buttons strictly for eligible non-production items while rendering Console deep-link-only informational cards for production, global, and high/critical requests.
- **CI/CD Automated Deployment & Change Receipts (Wave 2)** (#365):
  - Added fresh-admin `/admin/ci-integrations*` (returning one-time `chci_` secrets with `Cache-Control: no-store`, plus `POST /admin/ci-integrations/rewrap`) and hardened public `POST /api/v1/ci-webhooks/{integrationKey}` authenticating GitHub Actions (`X-Hub-Signature-256`), GitLab CI (`X-Gitlab-Token`), ArgoCD, and Generic integrations.
  - Enforces exact active `service` CI correlation within `allowed_environment_id`, generalized HTTPS `source_url` validation (up to 512 chars) + optional `allowed_source_url_prefix`, idempotent `service_deployments` receipts (`actor_ci_integration_id`), zero-self-approval / zero-freeze-override linked `change_requests` transitions (ADR-8), and optional deduplicated sanitized auto-incidents on failed production deploys.
  - Wired `im_callback_configs` and `ci_integrations` (with domain-separated AADs and explicit `*_key_id`) into `controlhub vault rewrap` (ADR-9).
- **Pure-Go Read-Only Cloud Discovery Collector (`controlhub collect cloud`) (Wave 2)** (#365):
  - Added zero-SDK pure-Go stdlib signers for AWS SigV4, Aliyun ACS3-HMAC-SHA256, and TencentCloud TC3-HMAC-SHA256 with hardcoded read-only action allowlists (`DescribeInstances`, `DescribeDBInstances`, `DescribeCacheClusters`, `DescribeLoadBalancers`), HTTPS-only TLS 1.2+ `NoProxy` no-redirect `10 MiB` / `20`-page transport guarded by dial-time SSRF/IMDS blocking (`169.254.169.254`, `fd00:ec2::254`, `100.100.100.200`, RFC1918), env-only credentials, validated CMDB profile mapping (`domain_name` for DNS-only LBs, `virtual_ip` for static VIPs), `[W2-P0-2]` `incomplete` defaults on subset/warnings/truncation, and `discovery_runs.source = 'cloud'` classification.

### Changed
- **Release Prep (`1.4.0`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.4.0`), and collector user-agents to `1.4.0`; extended real-MySQL cross-version upgrade/rollback verification through `00058` and updated `docs/upgrading.md` + ADR `docs/decisions/2026-12-11-v140-im-callbacks-ci-receipts-and-cloud-discovery.md`.

## [1.3.1] - 2026-12-11

### Added
- **Governance Webhook Vault Rewrap & Legacy Plaintext Backfill (`POST /admin/webhooks/rewrap` & `controlhub vault rewrap`)** (#361):
  - Upgraded `webhook.SecretCipher` to seal new/rewrapped `governance_webhooks` URL and signing secret ciphertexts under the rotating AES-256-GCM Vault keyring (`cv1.<keyId>.`) while transparently decrypting legacy `wh1.` envelopes.
  - Added fresh-admin operator-session-only `POST /admin/webhooks/rewrap` (`Cache-Control: no-store`, strict empty JSON body, counts-only `governance_webhook.vault_rewrapped` audit) and wired `governance_webhooks` into `controlhub vault rewrap` so one pass backfills pre-`00052` plaintext webhook URLs into `url_ciphertext`, re-encrypts legacy-key ciphertexts, and re-redacts drifted Slack/Feishu/Lark path tokens.

### Fixed
- **Multi-Provider Webhook Path Secret Redaction** (#361): Hardened `webhook.RedactURL` across Slack (`hooks.slack.com`, `hooks.slack-gov.com`, and `/services/T.../B.../<secret>` proxies/workflows/triggers), Feishu/Lark (`open.feishu.cn`, `open.larksuite.com` `/open-apis/bot/v2/hook/<token>`), Discord (`/api/webhooks/<id>/<token>`), embedded userinfo, and combined path+query secrets with idempotent masking across webhook APIs, audits, and runbook dry-run previews.
- **OIDC Missing `groups` Claim Protection** (#361): Verified and hardened `GroupsPresent` handling across ID token extraction, userinfo fallback (HTTP errors, omitted key, `null`, and mismatched `sub`), and real-MySQL `team_members` reconciliation so absent `groups` claims preserve existing `source='oidc'` memberships while explicit `"groups": []` removes `source='oidc'` memberships and preserves `source='manual'`.
- **Scoped RBAC Boundary Tightening** (#361):
  - Applied live `AccessScope` SQL predicates to `member_of` parent cluster lookups in `ResourceRepository` (`getResource` and `attachClusterIDs`) and `QueryTargetRepository` (cluster search and attachment) so out-of-scope parent cluster IDs/names are never exposed on visible member resources.
  - Re-filtered persisted `ServiceInvestigationRun` dependencies and `Execution.Summary` target references against the caller's live `AccessScope` on all investigation read endpoints (`GET /investigations`, `GET /investigations/{runId}`, `GET /me/investigations`, `GET /me/investigations/{runId}`) without altering the OpenAPI schema.
- **SRE Metrics Precision, Team Scope Filtering & Midnight-DST On-Call Handoffs** (#361):
  - Switched `SREMetricsService.normalizeQuery` `to` timestamp truncation from `time.Second` to `time.Microsecond` (matching MySQL `DATETIME(6)`) to eliminate the 1-second sub-second blind spot.
  - Fixed `SREMetricsRepository.validateAndResolveFilters` so explicit `team_scopes` rules on `?teamId=` are not widened by unconditionally appending `team.owner_id` (falling back to `team.owner_id` only when `team_scopes` has 0 rows), and documented `SREFleetMetrics.ciCompletenessRate` (`environment + displayName + profile + fresh health observation`) in `internal/openapi/openapi.yaml`.
  - Fixed `ResolveCivilHandoffUTC` to derive pre-gap offsets from `dayStart.Add(-time.Second)` so midnight spring-forward DST transitions (including `America/Santiago` and positive-offset zones like `Asia/Beirut` / `Africa/Cairo`) resolve to `01:00` local time on the transition day instead of the previous evening.
- **Helm K8s Discovery Dedicated ServiceAccount** (#361): Isolated `charts/controlhub/templates/k8s-discovery-cronjob.yaml` onto a dedicated `<fullname>-k8s-discovery` `ServiceAccount` (`k8sDiscoveryCollector.serviceAccount`) bound to the opt-in read-only `ClusterRoleBinding`, ensuring the main ControlHub API server `Deployment` never holds Kubernetes API read credentials.

### Changed
- **Release Prep (`1.3.1`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.3.1`), and collector user-agents to `1.3.1` with zero new DB migrations (schema remains `56`), and updated `docs/upgrading.md`.

## [1.3.0] - 2026-12-11

### Added
- **Change Governance, Maintenance & Freeze Windows, and Governed Runbooks/SOPs** (#352):
  - Added migration `00055_change_governance_and_runbooks.sql` introducing dedicated `governance_windows` (`maintenance_window` optional alert suppression vs `change_freeze` non-suppressing fail-closed freeze), `change_requests` (two-person approval, anti-TOCTOU `spec_sha256`, DB `CHECK`s preventing self-approval/self-override, per-change audited admin emergency freeze override), `runbook_targets` (closed `webhook`/`k8s_api`/`ci_pipeline` enum, zero raw SSH, Vault-sealed secrets, `scope_environment_id`, monotonic `version`), `runbooks`, immutable `runbook_versions`, approval-pinned `runbook_executions` (two-phase short-TX dispatch with stale-lease `unknown` recovery), `oncall_schedule_spec_versions`, `ops_event_outbox.aggregate_type` FIFO isolation, and `VARBINARY(41)` kind-prefixed `alerts.suppressed_key`.
  - Added operator-session-only `/governance-windows*`, `/changes*`, fresh-admin `/admin/runbook-targets*` (including `POST /admin/runbook-targets/rewrap`), `/runbooks*` (including side-effect-free `/dry-run` with Blast Radius & active freeze preview), and `/runbook-executions*` endpoints, plus scoped `suggestedRunbooks` on `GET /incidents/{id}`.
- **Pure-Go Read-Only Infrastructure Auto-Discovery Collectors (`controlhub collect k8s`, `controlhub collect host`) & Discovery Audit Projection (`GET /ops/discovery-runs`)** (#353):
  - Added migration `00056_sre_metrics_and_discovery_snapshots.sql` introducing time-leading SRE dashboard composite indexes (`incidents.idx_incidents_triggered_scope`, `service_deployments.idx_service_deployments_deployed_env`, `change_requests.idx_change_requests_completed_scope`, `runbook_executions.idx_runbook_executions_created_scope`) and durable `discovery_runs` / `discovery_run_resources` projection tables (with guarded `Down` rollback).
  - Implemented `controlhub collect k8s` using a pure-Go stdlib HTTPS client completely isolated from ControlHub's bearer token, supporting in-cluster ServiceAccount or `--kubeconfig` while strictly refusing kubeconfig `exec`/`auth-provider` plugins and `insecure-skip-tls-verify`, enforcing TLS 1.2+ CA pinning and dial-time SSRF blocking, restricting GETs solely to non-secret K8s APIs (`nodes`, `deployments`, `statefulsets`, `services`, `ingresses` — never `Secrets`, `ConfigMaps`, or `Pods`), bounding pagination (`limit=200`, max 20 pages, 8 MiB/page), respecting the 500-CI collector cap with automatic `collectorScanResult=incomplete` on truncation/partial access, and submitting via exact multipart `/admin/ingestions/preview` (+ optional `--auto-confirm`). Added optional disabled-by-default `k8sDiscoveryCollector` CronJob + opt-in read-only ClusterRole in `charts/controlhub`.
  - Implemented `controlhub collect host` using pure-Go stdlib host inspection (`os.Hostname`, `net.Interfaces`, no-symlink bounded `/etc/os-release` + hashed `/etc/machine-id`; zero `exec.Command`, zero `/etc/shadow`, zero `os.Environ()`), defaulting to `collectorScanResult=incomplete` so multi-host fleets sharing one principal never mark peers omitted.
  - Added operator-session-only `GET /ops/discovery-runs` returning paginated confirmed discovery/ingestion runs strictly filtered by live `AccessScope`.
- **Company-Level SRE Operations Dashboard API (`GET /ops/metrics/sre` & `GET /ops/metrics/sre/trends`)** (#353):
  - Added operator-session-only `GET /ops/metrics/sre` and `GET /ops/metrics/sre/trends` enforcing closed `{7d, 30d, 90d}` windows, live `AccessScope` isolation across every aggregate query (`incidents`, `change_requests`, `service_deployments`, `governance_windows`, `runbook_executions`, and `resources` via `LEFT JOIN owners`), `404` on out-of-scope explicit `teamId`/`environmentId`, `null` on zero denominators, deduplicated change failure rates, and strictly UTC zero-filled daily trend buckets.

### Changed
- **Wave 1 Audit Hardening & Complete Backend `<800L` Decomposition** (#353):
  - Added fresh-admin HTTP vault rotation endpoint `POST /admin/runbook-targets/rewrap`, switched change/runbook `approval_expires_at` calculation to DB `DATE_ADD(NOW(6), INTERVAL ? SECOND)` to eliminate API/DB clock skew, and refined delegated cross-team resource scope derivation in `governance_scope_helpers.go`.
  - Decomposed the final 4 Backend `>=800L` production files (`redis_worksheet_wire.go`, `agentbridge/sessions.go`, `pg_query_executor.go`, `query_execution_repository.go`) along same-package internal seams — reaching **`0` non-test `.go` files `>= 800` lines repo-wide**.
- **Release Prep (`1.3.0`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), webhook user-agent (`ControlHub-Webhook/1.3.0`), and collector user-agents to `1.3.0`; extended real-MySQL cross-version upgrade/rollback verification through `00056` (`50..56 -> 54 -> 56`, `56 -> 52 -> 56`, `56 -> 50 -> 56`) and updated `docs/upgrading.md` + ADR `docs/decisions/2026-12-11-v130-discovery-and-sre-dashboard.md`.

## [1.2.0] - 2026-12-11

### Added
- **Unified Alert Intake, CMDB Correlation, Scoped Incident Command & Durable Event Outbox** (#345):
  - Added migration `00053_alerts_incidents_and_outbox.sql` (with guarded `Down` procedure refusing drop while evidence rows exist) introducing `alert_integrations`, `alert_silences` (v1.3.0 forward-compatible `kind` + scoped windows), `incidents`, `alerts` (with `rule_key`), `incident_timeline_events`, `incident_links`, `alert_ingest_rate_limits`, `ops_event_outbox`, `ops_event_deliveries`, and `governance_webhooks.team_id`.
  - Added admin `/admin/alert-integrations` CRUD + secret rotation, public `POST /api/v1/alert-webhooks/{integrationKey}` (`alertmanager`, `grafana`, `cloudmonitor`, `generic`) with constant-time auth + optional HMAC-SHA256 replay protection + per-IP/integration rate limiting (IPv6 `/64` bucketing), scoped `/alert-silences`, and scoped `/incidents` lifecycle/notes/postmortem/investigation-link endpoints with live `AccessScope` redaction.
  - Added multi-replica HA `outbox.Worker` (`FOR UPDATE SKIP LOCKED`, fencing `lease_token`, per-target delivery status including terminal `rejected`, send-time staleness checks, allowlist-only payloads) and `controlhub outbox prune`.
- **Civil-Time On-Call Schedules & Multi-Tier HA Escalations** (#346):
  - Added migration `00054_oncall_escalations_and_probe_configs.sql` (with guarded `Down` procedure) introducing `oncall_schedules`, versioned `oncall_rotation_members` (`user_id` RESTRICT), half-open UTC `oncall_overrides`, `escalation_policies`, `escalation_steps`, `incident_escalation_state`, `resource_probe_configs`, `alerts.suppressed_key` deduplication, and `ops_event_deliveries.status='rejected'`.
  - Embedded `time/tzdata` in `cmd/server` and implemented DST-safe civil-time rotation math (spring-forward normalization, fall-back deterministic earlier UTC instant, Feb-29 leap-day handoffs), versioned next-handoff rotation member updates, `FOR UPDATE` non-overlapping overrides (`409 oncall_override_conflict`), and scoped `/oncall/schedules*` + `/escalation-policies*` APIs.
  - Added HA `EscalationTicker` (`FOR UPDATE OF i, s SKIP LOCKED`, strict lock order `incidents` FIRST then `incident_escalation_state`), live page-target eligibility filtering (`is_active`, team membership, incident `AccessScope`) with immediate step/fallback fall-through, and atomic same-transaction `incident.escalated` outbox enqueue.
- **Per-Relation Topology Blast Radius (`GET /resources/{id}/blast-radius`)** (#346):
  - Implemented dedicated per-relation-type impact traversal (reverse on `depends_on`/`runs_on`/`points_to`/`fronts` -> `hard`/`failover`; forward on `member_of`/`replicates_to` -> `degraded`; forward on `manages` -> `risk`) with monotonic attenuation so `degraded`/`risk` edges never re-propagate a `hard` outage.
  - Exposed edge provenance (`manual` vs `git_catalog_sync`), `recordedAt`, `dependencyAgeSeconds`, and strict `AccessScope` boundary redaction (`restricted: true` stubs, lower-bound `restrictedImpactedCount`, `scopeTruncated`, and visible-only `impactedServices`/`impactedTeams`/`highestTier`).
- **Admin-Governed Probe Configs & Hardened Multi-Protocol Read-Only Health Collector** (#346):
  - Added `/resources/{id}/probe-config` (`GET` for `inventory:read`, admin-only audited `PUT`/`DELETE`) and `GET /resource-probe-configs` discovery endpoint, restricting target hosts strictly to each CI's CMDB profile (never arbitrary URLs or `service.repositoryUrl`).
  - Upgraded `controlhub collect health` (and Helm `healthCollector.allowCidrs`) to support TCP, HTTP, HTTPS, DNS (NXDOMAIN/SERVFAIL without following CNAMEs), and TLS expiry verification (`<= 14d` warning, `<= 3d`/invalid critical) with a separate hardened probe HTTP client (no bearer token, `Proxy: nil`, no redirects, 4 KiB discarded body), per-host concurrency limiting, and dial-time `net.Dialer.Control` SSRF enforcement always denying loopback, link-local (`169.254.0.0/16`, `fe80::/10`), AWS IPv6 IMDS (`fd00:ec2::254`), Alibaba Cloud metadata (`100.100.100.200`), unspecified/multicast IPs, and cloud metadata hostnames.

### Changed
- **Wave 1 Audit Hardening & Hotspot Splits** (#346):
  - Split `internal/service/query_schema_inspector.go` and `internal/service/pg_schema_inspector.go` cleanly under 800 lines each into sibling relationship-map files.
  - Added suppressed alert deduplication (`uk_alerts_integration_suppressed`), automatic incident priority escalation on higher-severity alert attach (`severity_escalated`), uncorrelated-only `defaultTeamId` fallback, ownerless-team manual incident scope tightening, `lease_token`-fenced outbox target outcomes, and terminal `rejected` delivery handling.
- **Release Prep (`1.2.0`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), and webhook user-agent (`ControlHub-Webhook/1.2.0`) to `1.2.0`; extended real-MySQL cross-version upgrade/rollback verification through `00054` (`50 -> 52 -> 53 -> 54 -> 52 -> 54 -> 50 -> 54`) and updated `docs/upgrading.md` + ADR `docs/decisions/2026-12-11-v120-oncall-blastradius-probes.md`.

## [1.1.0] - 2026-12-10

### Added
- **DB-Managed Workbook Engine Configurations** (#337): Added `workbook_engine_configs` (migration `00051`) and operator-session-only `/admin/workbook-engines` (`GET`, `/admin/workbook-engines/{resourceId}` `GET`/`PUT`/`DELETE`) for ClickHouse, Redis, and MongoDB workbook targets with Managed Vault secret lookup (`secretSource`), immediate target pool cache invalidation, `enabled=false` override precedence over legacy file approvals, fail-closed database error handling, `workbook_engine.updated` governance webhook emission, and `409 conflict` on concurrent initial creation.
- **Canonical Environment Tier (`environments.tier`)** (#339): Added `environments.tier ENUM('production','staging','development','test') NOT NULL DEFAULT 'production'` (migration `00052`) with conservative fail-closed backfill and exposed `tier` on `GET /environments`. Unified production-safety checks across SQL execution, workbook engine policies, personal tokens, and MFA production-access enforcement on `model.Environment.IsProduction()`.
- **Multi-Team Directory & Fail-Closed Scoped RBAC** (#339):
  - Added `teams` (immutable `slug`, optional 1:1 `owner_id`, `archived_at` soft-delete, `version`), `team_members` (`role: lead|member`, `source: manual|oidc`), `team_scopes` (within-row `environment AND owner`, cross-row/team `OR`, generated deduplication keys), and `users.access_mode ENUM('global','scoped') NOT NULL DEFAULT 'global'` (migration `00052`).
  - Added authenticated non-sensitive `GET /teams` (omits member lists and emails) and admin-only `/admin/teams`, `/admin/teams/{id}`, `/admin/teams/{id}/members`, `/admin/teams/{id}/members/{userId}`, `/admin/teams/{id}/scopes`, plus `accessMode` support on `POST /admin/users`, `PATCH /admin/users/{id}`, and `ManagedUser`.
  - Enforced a single live `AccessScope` seam (zero revocation lag) across all 4 auth entry points (including personal machine tokens), SQL list/overview pagination counts (bypassing RCU caches for scoped actors), direct ID `404` concealment, redacted `TopologyNode` stubs (`restricted: true`), all 5 query engines + explain/schema/saved-statements/active-query-kill, and shared `ServiceInvestigationRuns`.
  - Added opt-in OIDC group-to-team sync (`CONTROLHUB_OIDC_TEAM_GROUPS_MAP`) reconciling only `source='oidc'` rows while leaving `source='manual'` memberships untouched.
- **Admin-Enforced Workspace MFA Policy & Break-Glass Reset** (#339):
  - Added singleton `security_policies` table (migration `00052`, seeded `(1, 0, 0, 0)`), `GET /security-policy/me` (`allowMFAPending`), and admin `GET`/`PUT /admin/security-policy` (`appliesToLocalPasswordLogins: true`; OIDC `amr`/`acr` verification tracked as a follow-up).
  - Enforced anti-lockout (`409 actor_mfa_enrollment_required`), per-request `403 mfa_enrollment_required` with explicit enrollment allowlist, `409 mfa_required_by_policy` on `/me/mfa/totp/disable`, personal token compliance checks (`403`/`401`), and production query execution gating (`requireMfaForProductionAccess`).
  - Added break-glass CLI `controlhub security-policy reset` with atomic audit and `controlhub doctor` check #9 (`security_policy`) warning if admin MFA enforcement is enabled with `0` enrolled active administrators.
- **Hardened Enterprise WeCom (`wecom`) Webhooks, Encrypted URLs & Event Expansion** (#339):
  - Added `payloadFormat: "wecom"` with Markdown metacharacter escaping, CJK-safe UTF-8 rune truncation, 4,096-byte content cap, per-target 20 msg/min rate limiting, and host pinning (`qyapi.weixin.qq.com/cgi-bin/webhook/send`).
  - Encrypted webhook URLs at rest in `governance_webhooks.url_ciphertext` (migration `00052`) while storing and returning query-redacted URLs (`?key=****abcd`) across APIs, audit logs, and deliveries.
  - Added HTTP 2xx IM business-level error inspection (`wecom_errcode_<n>`, `dingtalk_errcode_<n>`, `feishu_errcode_<n>`), replay format safety (`409 webhook_format_changed`), and new non-secret allowlisted events (`security_policy.updated`, `team.membership_changed`, `workbook_engine.updated`).

### Changed
- **Backend Hotspot Decomposition** (#339): Split `internal/service/pg_binding_gate.go` (into `pg_binding_gate.go` + `pg_binding_gate_stages.go`), `internal/repository/mysql/resource_repository.go` (into `resource_repository.go` + `resource_repository_writes.go`), and sibling files cleanly under 800 lines per non-test file with zero behavior change.
- **Workbook Secret Guard Precision** (#339): Exempted legitimate database data-name map paths (`collections.*`, `hashFields.*`, `tables.*`, `keys`, `listKeys`, `hashKeys`, `setKeys`, `zsetKeys`, `metadataKeys`) in `walkForbiddenSecrets` so schema-level secret keys still fail closed without rejecting valid column/field names.
- **Release Prep (`1.1.0`)**: Bumped OpenAPI (`internal/openapi/openapi.yaml`), Helm chart (`charts/controlhub/Chart.yaml`), agent bridge (`internal/agentbridge`), and webhook user-agent (`ControlHub-Webhook/1.1.0`) to `1.1.0`; extended real-MySQL cross-version upgrade/rollback verification through `00052` and updated `docs/upgrading.md`.

## [1.0.0] - 2026-12-10

### Added
- **Zero-Lockout TOTP MFA Recovery Codes** (#330): Added `user_mfa_recovery_codes` (migration `00050`), HMAC-SHA256 hashed one-time recovery codes (8 generated on `/me/mfa/totp/verify` and rotated on `POST /me/mfa/totp/recovery-codes/regenerate` with `Cache-Control: no-store`), `recoveryCodesRemaining` reporting on `GET /me/mfa/totp`, mutually exclusive `totpCode` / `recoveryCode` login verification on `POST /auth/login` and the Console BFF, and admin `POST /admin/users/{id}/reset-mfa` (with `403 self_action_forbidden`).
- **Break-Glass MFA Rescue & Preflight Diagnostics CLIs** (#330):
  - `controlhub reset-mfa --email=<email>` (or `RESET_MFA_EMAIL`): single-transaction break-glass CLI clearing `user_mfa_totp` and `user_mfa_recovery_codes`, incrementing `authorization_version` to revoke sessions, and recording an attributed `user.mfa_reset` audit event with zero secret leakage.
  - `controlhub doctor [--json]`: strictly read-only 7-point preflight self-check (`jwt_secret`, `database`, `schema`, `credential_vault`, `console_bff`, `ha_readiness`, `workbook_engines`) with zero secret output.
- **Multi-Replica Shared Login Rate Limiter** (#330): Added `auth_login_rate_limits` (migration `00050`) and MySQL-backed `LoginRateLimitRepository` so failed login attempts and `429 login_rate_limited` (`Retry-After`) lockouts enforce consistently across horizontal ControlHub replicas while hashing account keys (never storing raw emails).
- **OCI Helm Chart Publishing & Provenance Attestation** (#331): Updated `.github/workflows/release.yml` with `azure/setup-helm@v5` (`v3.17.3`) to lint, package (`controlhub-<version>.tgz`), checksum (`SHA256SUMS.txt`), push to `oci://ghcr.io/fanduzi/charts/controlhub`, and emit SLSA Build Provenance attestations (`actions/attest@v4`) for both the `.tgz` release asset and the GHCR OCI chart digest.
- **Real-MySQL Cross-Version Upgrade & Rollback Gate** (#331): Added `TestCrossVersionUpgrade_V080_To_V090_To_V100_AndRollback` verifying zero-data-loss schema upgrades across `00048 -> 00049 -> 00050`, `controlhub doctor` `schema`/`ha_readiness` verification, clean `50 -> 49` rollback, and re-upgrade.
- **GA Compatibility & Operations Runbook** (#331): Added [docs/upgrading.md](docs/upgrading.md) covering `v1.x` SemVer/OpenAPI/migration compatibility guarantees, zero-downtime `v0.8.0 -> v0.9.0 -> v1.0.0` upgrades, and emergency recovery (`reset-mfa`, `vault rewrap`, `audit prune`); bumped OpenAPI, Helm chart, agent bridge, and webhook user-agent versions to `1.0.0`.

### Changed
- **Node 24-Native Zero-Warning GitHub Actions CI** (#331): Upgraded `.github/workflows/backend-ci.yml` and `.github/workflows/release.yml` to Node 24-native action majors (`actions/checkout@v7`, `actions/setup-go@v7`, `actions/setup-node@v7`, `actions/upload-artifact@v7`, `docker/setup-buildx-action@v4`, `docker/login-action@v4`, `docker/build-push-action@v7`, `azure/setup-helm@v5`).
- **Backend Service Hotspot Decomposition** (#331): Split `internal/service/clickhouse_preview.go` (into `clickhouse_preview.go` + `clickhouse_preview_loader.go`) and `internal/service/active_query_registry.go` (into `active_query_registry.go` + `active_query_leases.go`) under 800 lines per file with zero behavior change.

## [0.9.0] - 2026-12-10

### Added
- **Built-In Read-Only Health Collector CLI (`controlhub collect health`)**: Discovers active `database_instance` CIs via Machine Credential Bearer token read exclusively from an environment variable (`--token-env`, default `CONTROLHUB_COLLECTOR_TOKEN`), resolves `host`/`port` profiles, runs bounded concurrent read-only TCP dial probes (`--timeout`, `--concurrency`, `--environment`, `--dry-run`) without opening SQL sessions or touching database credentials, classifies reachability into canonical `healthy` / `warning` / `critical` statuses, and reports observations via `POST /resources/{id}/health-observations`.
- **Kubernetes Helm Health Collector CronJob**: Added `charts/controlhub/templates/collector-cronjob.yaml` and `healthCollector` values (default `enabled: false`, `schedule: "*/5 * * * *"`, `concurrencyPolicy: Forbid`) using the hardened non-root read-only scratch image with Secret-injected `CONTROLHUB_COLLECTOR_TOKEN`; bumped chart `version` and `appVersion` to `0.9.0`.
- **Verifiable Supply-Chain Releases (`.github/workflows/release.yml`)**:
  - Generates an SPDX JSON SBOM (`anchore/sbom-action@v0`, `controlhub_<tag>.spdx.json`) included in `SHA256SUMS.txt` and attached to GitHub Releases.
  - Emits GitHub Artifact Attestations (`actions/attest@v4`) for SLSA Build Provenance and SPDX SBOM on binary release tarballs and multi-arch GHCR container images.
  - Signs pushed multi-arch GHCR image digests with keyless Sigstore Cosign (`sigstore/cosign-installer@v4`).
  - Documented `gh attestation verify` and `cosign verify` commands in `docs/deployment-production.md` and `README.md`.
- **Documentation & Operations**: Added root `CHANGELOG.md` and the `#147` human-gated [PostgreSQL Production Rollout Runbook](docs/production-rollout-pg.md).

## [0.8.0] - 2026-12-10

### Added
- **Dynamic Managed Target Credential Vault** (#312, #317): AES-256-GCM encrypted target credential storage (`query_credential_secrets`, migration `00047`) with key-ID versioning (`CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS`), zero-restart rotation, immediate target connection pool eviction, and transparent fallback to `CONTROLHUB_QUERY_CREDENTIAL_<REF>` environment variables.
- **Enterprise RBAC, OIDC Sync, Webhook Delivery Log & Deployment Pack** (#313, #319):
  - Read-only `viewer` RBAC role (migration `00048`).
  - Opt-in OIDC IdP group-to-role sync (`CONTROLHUB_OIDC_GROUPS_CLAIM`, `CONTROLHUB_OIDC_ADMIN_GROUPS`, `CONTROLHUB_OIDC_EDITOR_GROUPS`, `CONTROLHUB_OIDC_VIEWER_GROUPS`) with last-active-admin protection.
  - Persistent outbound webhook delivery log with 1-click replay (`/admin/webhooks/{id}/deliveries/{deliveryId}/replay`) and Slack, Feishu, and DingTalk payload templates.
  - Production Kubernetes Helm chart (`charts/controlhub/`) and Prometheus alerting rules + Grafana dashboard (`deploy/observability/`).
- **Multi-Engine Query Workbench Depth** (#314, #318):
  - Redis typed reads (`LRANGE`, bounded `HSCAN`/`SSCAN`, `ZRANGE`) and redacted `SLOWLOG GET`.
  - Opt-in remote TLS ClickHouse support plus `IN`, `IS NULL`, and bounded aggregates (`sum`, `avg`, `min`, `max`, `uniqExact`).
  - Opt-in MongoDB bounded `aggregate` pipelines.

### Fixed
- Aligned Docker Compose healthcheck command path with the `FROM scratch` binary (`/controlhub`) (#311).
- Isolated Redis typed-read subtest from browser rate-limit throttle state (#320).

## [0.7.0] - 2026-12-10

### Added
- **Governed Outbound Webhooks** (#310): AES-256-GCM encrypted webhook signing secrets (migration `00046`), dial-time SSRF protection, HMAC-SHA256 request signing, and bounded async delivery dispatcher (`internal/webhook`).
- **Controlled Audit Log Export** (#309): Admin-only `GET /audit-events/export` supporting CSV and JSON with formula-injection neutralization and mandatory self-audit.
- **OIDC / SSO Login & Production Deployment Guide** (#308): Pure-Go OIDC Authorization Code + PKCE (`S256`) + JWKS (`RS256`/`ES256`) login in the Go Console BFF (`internal/oidc`), `controlhub healthcheck` CLI for `FROM scratch` containers, and `docs/deployment-production.md`.

## [0.6.0] - 2026-12-09

### Added
- **Team User Management & Self-Service Security** (#303): Admin endpoints (`/admin/users`, `/admin/users/{id}`, `/admin/users/{id}/revoke-sessions`) with last-active-admin and self-action safeguards, plus fresh-session self-service endpoints (`/me/password`, `/me/sessions/revoke-all`).
- **Readiness Probe & Prometheus Metrics** (#303): `GET /readyz` verifying live MySQL connectivity and applied `goose_db_version` against the embedded migration head, and opt-in authenticated `GET /metrics` (`CONTROLHUB_METRICS_ENABLED=on`, `CONTROLHUB_METRICS_TOKEN`, `internal/metrics`).

## [0.5.0] - 2026-12-09

### Added
- **Embedded Operations CLI** (#301): Explicit operator subcommands (`controlhub migrate up|status|down-one`, `controlhub bootstrap-admin`, `controlhub version`) using embedded `migrations.FS` (`internal/opscli`) with zero auto-migration on server startup.
- **Self-Hosted Quickstart & Multi-Tool Release Pipeline** (#301, #302): `docker-compose.yml` + `.env.compose.example` quickstart and automated GitHub Releases / multi-arch GHCR builds bundling `controlhub`, `controlhub-mcp`, and `controlhub-agent-bridge`.

## [0.4.0] - 2026-12-09

### Added
- **Single-Binary Embedded Console BFF** (#297, #298): Go-native Console BFF (`internal/consolebff`) and `go:embed` static SPA asset hosting (`internal/consoleassets` via `-tags console_embed`), removing Node.js from production deployments.
- **Single-Binary `FROM scratch` Packaging** (#299, #300): Hardened non-root `FROM scratch` Dockerfile (`65532:65532`) and GitHub Actions release workflow.

### Changed
- **97% Idle RSS Reduction** (#299): Switched PostgreSQL parser WASM compilation to shared-memory `wazero` with lazy prewarm (prewarmed only when `CONTROLHUB_PG_HTTP_ENTRIES=on`).

## [0.3.0] - 2026-12-09

### Changed
- **Control-Plane Performance** (#283, #287): Added `/overview/summary`, batch credential status endpoint, concurrent schema catalog search, and HTTP gzip compression.
- **Data-Plane Performance** (#288): Added DDL-safe PostgreSQL plan cache, disclosure schema cache, PostgreSQL query pipelining, and Redis/MongoDB connection pool reuse.
- **Lock-Free RCU Read Model & Audit Group Commit** (#289, #290, #291): Added `control_plane_epoch` (migration `00045`), lock-free RCU control-plane read model with live durable user/credential verification, synchronous audit group committer, and bounded Argon2id verification concurrency semaphore.

## [0.2.0] - 2026-12-08

### Added
- **Service Investigations & Team Evidence Handoffs** (#240–#248): Pinned deployment receipt intake (`deployments:write`), bounded Prometheus latency and error-rate rollups, team-shared investigation runs, and governed query execution citations (migrations `00038`–`00042`).
- **Full-Stack MCP Server (`controlhub-mcp`)** (#255): Extracted hardened shared `internal/mcpserver` core, added full-stack 14-tool `controlhub-mcp` stdio server, expanded personal machine token scopes, and tightened Explain provenance verification.
- **Local BYOA Agent Bridge (`controlhub-agent-bridge`)** (#256, #257, #260, #261): Zero-trust loopback-only daemon connecting the Console to local Codex app-server and ACP v1 stdio agent runtimes without hosting LLMs on `cmd/server`.
- **Active Query Monitoring, Kill Query & Temporary Access Approvals** (#265, #266): `/query-executions/active`, `/query-executions/active/{activeId}/kill`, and `/query-access-requests` approval workflow (migration `00043`).

### Changed
- **Hardening & Pool Reuse** (#274, #275, #279, #280): Added bounded shared `TargetPoolCache`, schema singleflight, transactional governance audits, and backend package decomposition.

## [0.1.0] - 2026-12-03

### Added
- **Governed CMDB & Topology**: Typed CI inventory (8 resource types), directed relations (7 relation types) and bounded topology graphs, typed profile projections, operational health observations with manual overrides, named personal/shared inventory views, atomic CSV/JSON ingestion preview/confirm, and opaque `chmp_` Machine Credentials.
- **Read-Only Query Workbench**: Governed read-only SQL execution, Explain, schema inspection, column-level disclosure policies, saved statement templates, execution history/audit, and personal MCP (`controlhub-query-mcp`) across MySQL, TiDB, PostgreSQL (behind `CONTROLHUB_PG_HTTP_ENTRIES`), ClickHouse preview, Redis worksheet, and MongoDB worksheet.
- **Non-Production Operational Evidence**: Staging Git service catalog collector (`controlhub-catalog-sync`), non-production PostgreSQL lock-wait evidence sampling (migration `00037`), and deployment investigation (migrations `0001`–`00037`).

[1.0.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.9.0...v1.0.0
[0.9.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/Fanduzi/ControlHub-Backend/releases/tag/v0.1.0
