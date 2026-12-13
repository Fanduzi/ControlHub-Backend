# ADR: v1.8.0 Multi-Engine Database Diagnostics, Optional Read-Only Integrations & Controlled Session Remediation

- **Status**: Accepted
- **Date**: 2026-12-13
- **Issues**: `#393` (Wave 1), `#394` (Wave 2)

## Context

ControlHub already operates a governed read-only Query Workbench, CMDB inventory, incident command, change governance, and a multi-replica HA scheduler. Operations teams additionally need real-time database lock/blocking-tree visibility, replication & slot health, deadlock telemetry, bloat/XID headroom, optional backup/CDC lag context (`BinlogServer`, `TiCDC`), scheduled background fleet sweeps with deduplicated auto-incidents, and governed session cancellation/termination—without reusing query workbench credentials, exposing raw SQL literals/row data, or holding control-plane database transactions across remote network probes.

## Decisions

### 1. Strict Credential Isolation & Least-Privilege Verification
- Diagnostic (`diagnostic_ro`) and remediation (`remediation_kill`) credentials live exclusively in `db_diagnostic_credentials` (Vault-sealed secret table #8, AAD `db-diag-cred:<credential_kind>:<secret_ref>`), never sharing pools or resolvers with `QueryCredentialSecretRepository`.
- Every target (`db_diagnostic_targets`) pins exact `(bound_host, bound_port)` against the live CMDB `database_instance` typed profile and re-verifies host/port equality on every live overview, sweep, and remediation (`409 db_diag_target_drift` on mismatch).
- `TestCredential` probes MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB v7.5+/v8.5+ with SSRF-guarded dialers (`netprobe.SSRFPolicy`), mandatory verified TLS in production (`sslmode=verify-full` for PG, `tls=true`/custom verified TLS for MySQL/TiDB), and rejects overprivileged `diagnostic_ro` accounts in production (`422 db_diag_credential_overprivileged`) including PostgreSQL `rolsuper`, `rolbypassrls`, `pg_execute_server_program`, and explicit non-catalog write grants.

### 2. Safe-by-Construction Privacy Invariants
- Collectors **never** select, scan, return, or persist raw SQL (`pg_stat_activity.query`, `pg_stat_statements.query`, `PROCESSLIST.INFO`, `CLUSTER_PROCESSLIST.INFO`, `DATA_LOCK_WAITS.KEY`/`KEY_INFO`, `CLUSTER_DEADLOCKS.KEY_INFO`, `DDL_JOBS.QUERY`), InnoDB `LOCK_DATA`, or raw TiCDC/BinlogServer sink URIs or error strings.
- Scoped non-admin operators receive aggregate counts and health status with `detailRedactedByScope: true`, instance-wide session/wait/digest/DDL lists cleared, and zero remediation observation handles issued.
- Operator free-form remediation `reason` (`10..500` chars) is persisted exclusively in `db_remediation_actions.reason` and is **never** copied into `audit_events`, `ops_event_outbox`, or outbound `db.remediation.executed` webhook payloads.

### 3. Honest Multi-Engine Telemetry & Optional Read-Only HTTP Integrations
- **PostgreSQL 14–17**: Server-side duration calculations (`EXTRACT(EPOCH FROM (clock_timestamp() - ...))`), parallel leader deduplication, `actionable: false` for prepared transactions (PID 0) and non-`client backend` workers, `pg_is_in_recovery()` primary/standby detection distinguishing caught-up idle standbys (`replay_lag IS NULL && replayLagBytes == 0`), per-slot retained WAL bytes (never summed across overlapping slots), `stats_reset`-aware deadlock deltas, estimated `n_dead_tup`, and dual-denominator XID age (`autovacuum_freeze_max_age` + `2^31` ceiling).
- **TiDB v7.5+/v8.5+**: Never requires `SUPER` for `diagnostic_ro`; reads `CLUSTER_PROCESSLIST`, `DATA_LOCK_WAITS`, `CLUSTER_TIDB_TRX`, `CLUSTER_DEADLOCKS` (`TRY_LOCK_TRX_ID`, `TRX_HOLDING_LOCK`, reported as `bounded_events`), `CLUSTER_STATEMENTS_SUMMARY` (explicit single-node fallback), read-only `DDL_JOBS`, and optional SSRF-guarded TiCDC HTTP API v2 using lossless `uint64` `checkpoint_tso >> 18` physical millisecond decoding.
- **BinlogServer (MySQL/Percona/MariaDB)**: Optional non-secret `binlog_server_config_json` with server-side env auth (`CONTROLHUB_BINLOG_SERVER_AUTH_TOKEN`, `CONTROLHUB_BINLOG_SERVER_AUTH_HEADER`), SSRF/no-redirect/bounded-body HTTP reads projecting only sanitized backup state and finding counts.

### 4. HA `db_diagnostics_sweep`, Retention & Deduplicated Auto-Incidents
- Scheduled `db_diagnostics_sweep` jobs enforce a `>= 60s` cadence floor, execute inside the job's immutable `AccessScope`, select enabled targets fairly by never-captured / oldest latest snapshot first (preventing tail starvation), prune snapshots older than `retentionDays` (`1..365`, default `30`) in bounded indexed batches, and never hold DB transactions across target probes.
- Auto-incidents (`auto_incident_enabled = 1`) fire **only** on measured critical threshold crossings (`replication_lag`, `lock_wait_storm`, `deadlock_spike`, `pg_slot_inactive`, `pg_xid_wraparound`, `binlog_backup_failed`)—never on `unknown`, `denied`, `missing`, or `unreachable` samples. Deduplication hashes `dbdiag:<resource_id>:<category>` into `incidents.group_key_sha256` with `integration_id IS NULL`, enforced across competing HA replicas by `incidents.open_internal_group_key`.

### 5. Governed Two-Phase Controlled Remediation
- **Authorization**: Soft cancel (`mysql_kill_query`, `tidb_kill_query`, `pg_cancel_backend`) requires `admin` or global `editor`; scoped non-admin operators are refused `403`. Hard termination (`mysql_kill_connection`, `tidb_kill_connection`, `pg_terminate_backend`) is strictly `admin`-only and fail-closed behind `CONTROLHUB_DB_DIAG_ALLOW_HARD_TERMINATE=on` (`403 db_remediation_action_disabled`).
- **Single-Use Proof & Handle**: Production (and missing/unknown tier, fail-closed) remediations unconditionally require single-use RFC 6238 Step-Up TOTP (`VerifyStepUpTOTP`, atomic `last_used_step` advancement under `FOR UPDATE`). Every remediation requires a Vault-sealed stateless multi-replica `observationHandle` (120s TTL, AAD `db-diag-obs-handle:v1`) verified single-use via `observation_handle_sha256`.
- **Two-Phase Protocol**: Phase 1 commits `intent_committed` (`REM-000001`) before touching the target DB; Phase 2 opens a dedicated `remediation_kill` connection strictly outside control-plane transactions, verifies live session identity (including MySQL 8.x `performance_schema.events_statements_current`, PostgreSQL single-statement conditional `pg_stat_activity` + `pg_cancel_backend`/`pg_terminate_backend`, and TiDB `tidb_enable_global_kill` verification), classifies post-dispatch transport/timeout errors as `unknown` without auto-retry; Phase 3 durably finalizes the ledger and atomically emits `audit_events` + `ops_event_outbox` (`db.remediation.executed`).

## Consequences
- Zero new Go dependencies and zero new SQL migrations (`migrations/00062` already provisions the full v1.8.0 schema and rollback guards).
- Zero-DB-scrape Prometheus metrics (`controlhub_db_diagnostics_polls_total`, `controlhub_db_diagnostics_poll_duration_seconds`, `controlhub_db_remediations_total`), matching alert groups in both Kubernetes CRD and standalone Prometheus formats, and a dedicated Grafana dashboard row provide end-to-end operational observability.
