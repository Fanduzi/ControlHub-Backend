# ADR: v1.9.0 Controlled SQL Change Execution Engine, Drift-Safe Rollback & Pull-Mode `controlhub-ddl-runner`

- **Status**: Accepted
- **Date**: 2026-12-14
- **Issues**: `#397` (Wave 1), `#398` (Wave 2), `#399` (Wave 3), `#400` (Wave 4)

## Context

ControlHub already enforces read-only Query Workbench governance, CMDB inventory, change governance with freeze windows, SQL change lint/impact prechecks (`v1.7.0`), and multi-engine database diagnostics & controlled session remediation (`v1.8.0`). Teams additionally need a governed execution engine to compile, approve, run, throttle, pause/resume/cancel, cut over, and safely roll back production and staging SQL DML/DDL changes across MySQL/Percona/MariaDB, PostgreSQL 14–17, and TiDB v7.5+/v8.5+—without weakening read-only query credentials, introducing shell-injection surfaces, bloating the `< 16 MB` `FROM scratch` single binary, or silently replaying ambiguous target writes.

## Decisions

### 1. Immutable Compiled Plan Pinning & Anti-TOCTOU Approval Chain
- Every managed SQL change (`executionKind = "managed_sql"`) compiles an immutable row in `change_sql_execution_plans` via a closed-grammar AST compiler combined with live read-only target table inspection.
- Each plan pins a canonical `planSha256` covering `changeRequestId`, `precheckId`, `changeSpecSha256`, `originalSqlSha256`, physical engine/flavor/version, target resource & environment tier, database/schema, `execCredentialId`, `execCredentialPolicyVersion`, `executionMode`, rendered steps, and execution bounds.
- Approval (`POST /changes/{id}/approve`) enforces exact `(expectedPrecheckId, expectedPlanSha256)` matching, while admission (`POST /changes/{id}/execution`) takes `expectedPlanSha256` and verifies the stored approved precheck and plan digest internally (`409 sql_exec_plan_mismatch` on drift). Workers and runners re-verify live `change_spec_sha256`, `exec_credential_policy_version`, CMDB `(bound_host, bound_port)`, environment tier, and active change freezes immediately before opening any target write connection.

### 2. Unconditional IM One-Click Approval Block
- Interactive IM callbacks (Slack, Feishu, WeCom, DingTalk) unconditionally refuse one-click approval for `managed_sql` changes (just as critical SQL prechecks are blocked), forcing human operators to review the pinned compiled plan inside an authenticated ControlHub Console session.
- Production admissions, `gh-ost` cut-over approvals, rollbacks, and `unknown` reconciliations additionally require single-use RFC 6238 Step-Up TOTP (`VerifyStepUpTOTP`).

### 3. Database-Wide `active_lock_key` Mutual Exclusion Including `unknown`
- `change_sql_executions` enforces a generated `active_lock_key` unique index (`uk_cse_active_target_db`) over `(target_resource_id, canonical_db_key)` across all active states (`queued`, `running`, `paused`, `awaiting_cutover`) **and** `unknown`.
- Post-commit transport ambiguity or expired worker/runner leases transition strictly to `unknown`—never auto-replaying potentially committed writes—and keep `uk_cse_active_target_db` held until a fresh administrator inspects live database state and settles the run via audited `POST /changes/{id}/execution/reconcile`.

### 4. Strict Execution Credential Isolation (Vault Secret Table #9)
- Managed write credentials live exclusively in `db_execution_credentials` (Vault-sealed secret table #9, AAD `db-exec-cred:<secret_ref>`), never sharing pools, resolvers, or AAD bindings with Query Workbench (`query_credential_secrets`) or DB Diagnostics (`db_diagnostic_credentials`).
- Each credential pins `(bound_host, bound_port)`, `allowedDatabases` (rejecting system schemas), `allowedModes`, and `maxDMLRowsPerChange`. Policy-sensitive edits increment `policyVersion` to invalidate stale pre-approved plans, while pure `vault rewrap` key rotations preserve `policyVersion`.

### 5. Optional SSRF-Guarded DeltaScope Server HTTP Client
- Plan compilation optionally calls a running DeltaScope Server (`POST /v1/audit`) via a lightweight pure-Go HTTP adapter (`CONTROLHUB_DELTASCOPE_BASE_URL`, `CONTROLHUB_DELTASCOPE_PRESET`, `CONTROLHUB_DELTASCOPE_TIMEOUT`, `CONTROLHUB_DELTASCOPE_API_TOKEN`) with **zero Go module dependency** on DeltaScope.
- Production enforces `https://`, dial-time `netprobe.SSRFPolicy`, zero redirects, bounded 512 KiB response reads, and capped 5s timeouts.

### 6. Batched Throttled DML & Multi-Engine Native Online DDL
- **Bounded & Batched DML**: `dml_single_tx` enforces `cap + 1` zero-write rollback inside one explicit transaction; `dml_batched` walks single-integer primary keys in ascending batches with Vault-sealed opaque cursors (`sqlexec-cursor:<execution_key>`), replica-lag hold gates, and live operator `pause`/`resume`/`cancel`/`throttle_update` control signals.
- **Native Online DDL**: `mysql_instant` rejects MySQL 5.7, enforces MySQL 8 `TOTAL_ROW_VERSIONS < 64`, and omits `LOCK=`; `mysql_inplace` pins `ALGORITHM=INPLACE/NOCOPY, LOCK=NONE` with zero silent `COPY` fallback; `pg_safe_ddl` runs autocommit `CREATE/DROP INDEX CONCURRENTLY` with OID-verified `INVALID` cleanup, two-phase `ADD CONSTRAINT ... NOT VALID -> VALIDATE CONSTRAINT`, and `55P03` lock-timeout retry backoff; `tidb_native_ddl` observes `DDL_JOBS` and applies 3-gate `ADMIN DDL JOBS` control.

### 7. Drift-Safe Rollback (`_controlhub_rollback` CTE & Exact Session-GTID `binlogviz flashback`)
- **PostgreSQL (`dml_batched`)**: Opt-in target-local before-image capture inside `_controlhub_rollback.rb_<key>` executes drift-safe Compare-And-Swap (CAS) CTE rollbacks directly inside PostgreSQL with zero raw row PII persisted in ControlHub.
- **MySQL / Percona / MariaDB (`dml_single_tx` & `dml_batched`)**: Workers capture exact session-scoped committed GTIDs (`gtid_scope = "session_exact"`, never server-wide global GTID sets) plus `SHOW CREATE TABLE` snapshots. `POST /changes/{id}/execution/flashback-plan` (`202`) runs `binlogviz flashback --plan --conflict guard` on an authorized runner, returning a sanitized `SQLExecFlashbackPlanSummary` (zero row values, PK conflict keys, or raw SQL) pinned by `planSha256`. `POST /changes/{id}/execution/rollback` (`202`) verifies anti-TOCTOU `expectedFlashbackPlanSha256`, Step-Up TOTP, and active freezes before running guarded apply + `verify`, optionally pulling purged binlogs from configured `BinlogServer` archives.

### 8. Writable-Primary `--assume-master-host` `gh-ost` & Zero-Shell Companion `controlhub-ddl-runner`
- Heavy MySQL table rebuilds (`mysql_ghost`) execute via pinned `gh-ost v1.1.11` bound explicitly to the verified writable primary (`--assume-master-host`) with explicit operator cut-over gating (`awaiting_cutover` -> `POST /changes/{id}/execution/cut-over` with Step-Up TOTP + live freeze checks) and sanitized orphan table guidance on failure.
- Both `gh-ost` and `binlogviz` run exclusively inside the optional pull-mode companion `controlhub-ddl-runner` (`Dockerfile.ddl-runner`), keeping the main ControlHub `FROM scratch` image `< 16 MB` and shell-free. Runners authenticate over HTTPS using isolated `chdr_<64-hex>` tokens (never Operator JWTs or `chmp_*`) with bounded rotation grace windows and optional `X-ControlHub-Runner-Image-Digest` pinning, spawn tools strictly via `exec.CommandContext` with zero shell interpolation inside `0700` per-job workdirs, and receive target DSNs strictly in-memory (`Cache-Control: no-store`).

## Consequences
- Zero new Go dependencies (`go.mod`/`go.sum` untouched), zero changes to the main `< 16 MB` `FROM scratch` `Dockerfile`, and zero DB queries during `/metrics` scrapes.
- Eight closed-cardinality Prometheus metrics (`controlhub_sql_exec_*`, `controlhub_ddl_runner_*`), alert group `controlhub.sql_execution` (in both Kubernetes CRD and standalone Prometheus formats), Grafana row 9 (`version: 6`), Helm chart `1.9.0` (`sqlExecution.deltascope.*`, optional non-root read-only `ddlRunner` Deployment), and Zero-K8s Compose companion profiles (`--profile deltascope`, `--profile binlog-server`, `--profile ddl-runner`) provide turnkey optional opt-in without altering single-binary defaults.
