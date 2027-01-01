# ADR: 3-Second Fail-Honest Pre-Flight, Multi-Stage Workflows, HA Scheduled Execution, Cluster Maintenance Mutex & AIMD Archiving (`v1.23.0`–`v1.24.0`)

- **Status:** Accepted
- **Date:** 2026-12-25
- **Scope:** ControlHub Backend (`v1.23.0`, `v1.24.0`)

## Context

Executing SQL changes and data-maintenance tasks safely across multi-replica clusters requires fast pre-change risk synthesis, flexible multi-stage approvals without eroding production separation-of-duties, unattended maintenance-window dispatch, cluster-wide mutual exclusion across primary and replica CIs, and self-throttling archiving / orphan shadow-table cleanup that never drops an active `gh-ost` migration.

## Decisions

1. **3-Second End-to-End Fail-Honest Concurrent Pre-Flight (`internal/service/change_preflight_service.go`, `migrations/00075`)**:
   - A single `3s` deadline starts **before** the initial context query and fans out 8 strictly read-only checks concurrently (`sql_static_audit`, `readonly_impact`, `governance_windows`, `active_incidents`, `runtime_health`, `cluster_conflicts`, `table_write_peak`, `blast_radius`).
   - Any check timeout, CMDB endpoint drift, unavailable telemetry, restricted rollout target, or recovered panic resolves honestly to `gray` (`unknown`)—never silently passing as `green`. Immutable persisted snapshots in `change_preflight_reports` are re-projected against each reader's live `AccessScope` (`FilterPreflightHistoryVisibility`) and scrubbed of email addresses, SQL string literals, and secret key-value strings.

2. **Non-Production-Only `autoApprove` Multi-Stage Workflows (`internal/service/approval_workflow_service.go`, `migrations/00075`)**:
   - One serial multi-stage workflow engine (`1..3` stages) governs Change Requests, Progressive Rollouts, Data Exports, Query Access Requests, and IM interactive cards (`expectedStageOrder`, `expectedWorkflowRound`, `stepOrder` anti-replay, precheck/plan author SoD on both approve and reject, and 100% legacy single-stage fallback when no policy matches).
   - Zero-stage `autoApprove` is enforced in both service validation and MySQL `CHECK` constraint `chk_awp_auto_approve_safe`: permitted **only** for explicit non-production tiers (`staging`, `development`, `test`), `require_critical_sql = 0`, `require_pii = 0`, and `min_risk_level IS NULL OR min_risk_level = 'low'`, with live bound/plan target tier re-checked at submission time.

3. **HA Scheduled Execution Fencing (`internal/service/scheduled_change_exec_worker.go`, `migrations/00075`)**:
   - `ScheduledChangeExecWorker` polls due armed changes across HA replicas via `FOR UPDATE SKIP LOCKED` with `UTC_TIMESTAMP(6)` `90s` fencing leases (`scheduled_lease_token`), locks the target and cluster peers in ascending `resources.id` order before final dispatch, and converts live freeze, replication lag, or cluster conflicts into non-destructive `held_freeze`/`held_lag`/`held_busy` states with `change.schedule_held` alerts. Production single-use Step-Up TOTP is verified and sealed at arming time; manual admission atomically supersedes an armed schedule.

4. **Cluster-Wide Maintenance Mutex & Fail-Safe `unknown_held` Retention (`internal/repository/mysql/db_cluster_lock_repository.go`, `migrations/00076`)**:
   - `ResolveClusterMaintenanceScopeTx` runs a deterministic bounded BFS (cap `256` nodes, fail-closed on overflow) over bidirectional `member_of`, `replicates_to`, and `monitored_replica_resource_ids_json` edges (`cluster:<minClusterID> -> topo:<minInstanceID> -> instance:<id>`), locks all discovered `resources` rows in ascending ID order, and re-resolves inside the same transaction (restarting on topology change) to eliminate lock-order deadlocks and membership drift.
   - `db_cluster_maintenance_locks` serializes manual admission, scheduled auto-execution, PG rollback, and MySQL flashback apply across the entire cluster component. Ambiguous commits or expired leases transition the lock to `unknown_held` and **never** auto-release it until administrator reconciliation. Only proven terminal holders (`succeeded`/`failed`/`cancelled`/`rolled_back`) orphaned during mixed-version `v1.23 -> v1.24` upgrades are safely auto-reconciled.

5. **AIMD Throttled Archiving & 3-Layer `gh-ost` Orphan Exclusion (`internal/sqlexec/executor_archive.go`, `ghost_orphan_scanner.go`, `migrations/00076`)**:
   - `throttled_archive` requires AST tautology rejection and live `EXPLAIN` non-full-scan proof, runs ascending-PK batched transactions across MySQL/TiDB/PostgreSQL using strict `INSERT INTO ... SELECT` (rejecting conflict-skipping inserts, verifying exact copied == deleted row counts, and rolling back before delete on `copy_then_delete`), and adapts `batchSize`/`sleepMs` via AIMD (multiplicative halving on `>= 80%` replica lag, `threadsRunning >= maxThreadsRunning`, or batch duration `> targetBatchLatencyMs`; additive increase on healthy recovery).
   - `ghost_orphan_cleanup` restricts cleanup strictly to `^_(.+)_(gho|ghc|del)$` on MySQL and enforces 3-layer active-migration exclusion (ControlHub `mysql_ghost` executions, live `PROCESSLIST` + `performance_schema.metadata_locks`, and `_<base>_ghc` heartbeats) plus mandatory `>= 24h` cooldown. Probe failures report `activity_probe_failed` on discovery and fail closed before `DROP TABLE`; explicit-transaction pre-drain settles ambiguous commits to `unknown` (retaining `unknown_held`), and all 3 exclusion layers + `CREATE_TIME` + freeze checks re-run immediately before `DROP TABLE`.

## Consequences

- Change approval, pre-flight, scheduled dispatch, cluster locking, archiving, and shadow-table cleanup fail closed on ambiguity and never sacrifice production SoD or data integrity for automation convenience.
- Migrations `00075` and `00076` seed zero rows and guard rollbacks via `guard_v123_down` and `guard_v124_down` with zero new `go.mod` dependencies.
