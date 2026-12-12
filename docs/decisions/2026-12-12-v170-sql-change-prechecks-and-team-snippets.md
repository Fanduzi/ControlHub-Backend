# ADR: `v1.7.0` SQL Change Lint, Zero-Write Read-Only Impact Precheck, and Governed Team SQL Snippet Library

- **Date**: 2026-12-12
- **Status**: Accepted
- **Issues / PRs**: `Fanduzi/ControlHub-Backend#377`, `#388` (Wave 1)

## Context

In `v1.6.0`, ControlHub governed change requests (`change_requests`) with two-person separation of duties, anti-TOCTOU `spec_sha256` verification, production MFA, and maintenance/freeze windows, while the Query Workbench provided target-scoped `query_saved_statements`. However, operators submitting `database_ddl` or data-fix changes had no automated SQL risk linting, no live table-cardinality/index-selectivity impact preview tied to approval evidence, and no cross-target governed team/global SQL snippet library (`#171` item #55).

Introducing SQL change prechecks and shared SQL snippets carries five security and reliability risks:
1. **Target DB write or DoS execution during live precheck** if raw user DDL/DML or `EXPLAIN ANALYZE` were sent to target databases, or if constant-folding functions (`SLEEP()`, `LOAD_FILE()`, `pg_sleep()`) bypassed read-only guards.
2. **Linter bypasses & false positives**: hiding `DROP TABLE` inside MySQL `/*!50000 ... */` executable comments, malformed syntax slipping through as `low` risk, or naive regexes false-positiving on safe `WHERE status = 'active' AND 1 = 1`.
3. **TOCTOU approval race**: approving a critical SQL change after a newer critical precheck was attached, or bypassing human admin review via one-click IM approval callbacks.
4. **MySQL `NULL != NULL` uniqueness bypass** allowing duplicate global snippet names when `owning_team_id IS NULL`, plus MySQL `utf8mb4_0900_ai_ci` treating C1/Cf/combining-mark-only text equal to `''` (`CHECK 3819` HTTP 500).
5. **Control-plane lock contention & credential leakage**: holding control-plane DB transactions open during target network round-trips or leaking raw DSNs/driver error text into persisted evidence.

## Decisions

### 1. Pure-Go Two-Pass SQL Change Linter (`internal/sqllint/`) — Zero New Go Modules
- Reused already-pinned `vitess.io/vitess/go/vt/sqlparser` (MySQL/TiDB) and WASM `github.com/wasilibs/go-pgquery` + `github.com/pganalyze/pg_query_go/v6` (PostgreSQL via exported `pgsql.EnsureInitialized()`) so `go.mod` and `go.sum` remain 100% untouched.
- Built a comment/quote/dollar-quote-aware lexer that unpacks MySQL `/*!...*/` executable comments (flagging `MYSQL_EXECUTABLE_COMMENT` and inspecting unpacked bodies), enforces bounds (`<= 64 KiB`, `<= 50` statements, no NUL bytes), runs engine-native AST analysis across a closed 17-rule catalog with three-valued Boolean tautology folding (`status='active' AND 1=1` does not false-positive; `1=1`, `status='x' OR 1=1`, `id=id` are flagged `DML_TAUTOLOGY_WHERE`), and falls back fail-closed to token scanning + `SQL_PARSE_ERROR` (`high`) on parse failures.

### 2. Zero-Write Two-Tier Read-Only Impact Inspector (`internal/service/sql_precheck_inspector*.go`)
- ControlHub **never** sends raw DDL/DML or `EXPLAIN ANALYZE` to target databases. Live impact inspection is opt-in (`targetResourceId != nil`), runs strictly outside the control-plane DB transaction, enforces `TargetAccessResolver`, live `AccessScope`, production MFA, `non_prod_only`, MySQL `MultiStatements == false`, `ActiveQueryRegistry`, per-actor (2) / global (16) concurrency caps (`429 query_rate_limited`), and bounded deadlines (`5s` prod / `10s` non-prod).
- **Tier A** executes strictly parameterized `information_schema.TABLES`/`STATISTICS` (MySQL/TiDB) or `pg_catalog.pg_class`/`pg_namespace`/`pg_index` (PostgreSQL) queries inside `ReadOnly: true` transactions that unconditionally `Rollback()` for up to 5 non-system referenced tables.
- **Tier B** synthesizes `SELECT 1 FROM <table> [AS <alias>] WHERE <pred>` solely for AST-verified single-table filtered `UPDATE`/`DELETE` (plus `INSERT ... SELECT` and bare `SELECT`), double-guards every synthesized query through `QueryGuard.GuardExplainSelect` / `pgsql.GuardPG`, and executes strictly through the sealed `MySQLExplainExecutor` / `PGExplainRunner` + normalizers (capped at 5 statements). Raw DSNs and driver errors are never returned or persisted.

### 3. Immutable Evidence Schema (`00061`) & Critical-Finding Approval Gate
- `migrations/00061_sql_change_prechecks_and_team_snippets.sql` creates append-only `change_sql_prechecks` (`ON DELETE RESTRICT` across `change_request_id`, `target_resource_id`, and `created_by_user_id`, indexed by `(change_request_id, id)`) and nullable `change_requests.approved_sql_precheck_id` (`ON DELETE RESTRICT`) without altering `change_requests.spec_sha256` calculation, preserving 100% `v1.3.0..v1.6.0` compatibility.
- `POST /changes/{id}/sql-prechecks` is allowed only in `draft` or `pending_approval`, locks `change_requests FOR UPDATE` after live inspection to re-verify status and live `AccessScope`, and writes the immutable evidence row + atomic `change.sql_precheck.attached` audit (omitting raw SQL).
- `ApproveChangeRequestWithAudit` reads the latest precheck under `FOR SHARE`: zero prechecks preserves identical `v1.3.0` approval behavior; non-critical prechecks bind `approved_sql_precheck_id`; critical prechecks require `actor.Role == "admin"`, `acknowledgeCriticalSql == true`, and exact `criticalPrecheckId == latest.ID` (else `409 change_sql_critical_ack_required`). Both `SubmitChangeRequestWithAudit` and `ProcessIMChangeDecision` block one-click IM approval on critical SQL changes.

### 4. Governed Team SQL Snippet Library (`team_sql_snippets`)
- Separated cross-target Workbench snippets (`team_sql_snippets`) from target-pinned parameterized templates (`query_saved_statements`).
- Used stored generated `scope_uniqueness_key = COALESCE(owning_team_id, 0)` in `UNIQUE KEY uk_team_snippets_scope_name (scope_uniqueness_key, engine_type, name)` to enforce global uniqueness in MySQL 8.0/8.4, enforced Unicode C0/C1/Cf/invisible-only plain-text validation, optimistic `expectedVersion` locking under `FOR UPDATE` (`409 team_snippet_conflict`), live `AccessScope` visibility, global-admin-only `isGlobal`, and mandatory read-only single-`SELECT` AST validation across `mysql`, `tidb`, `postgresql`, and `clickhouse` (rejecting DDL/DML/`INTO OUTFILE`/external table functions).
- Guarded downgrade with `guard_v170_phase3_down` refusing `00061 -> 00060` while any rows exist in `change_sql_prechecks` or `team_sql_snippets` or any `approved_sql_precheck_id IS NOT NULL`.

### 5. Zero-DB-Scrape Metrics, OpenAPI `1.7.0` & Controlled Error Codes (`153`)
- Added `internal/metrics/metrics_phase3.go` (`controlhub_sql_prechecks_total`, `controlhub_sql_precheck_duration_seconds`, `controlhub_team_snippets_total`), `controlhub.sql_precheck` alerts identically in `prometheus-alerts.yaml` and `prometheus-rules.yml` (`8 groups / 25 rules`), and Grafana dashboard `version: 4` (`7 rows / 29 panels`).
- Bumped OpenAPI to `1.7.0` with all 9 operator-session-only Phase 3 routes (`bearerAuth` only), OpenAPI 3.1 `oneOf` nullable branches, and 5 new controlled error codes (`153` total): `change_sql_critical_ack_required`, `sql_precheck_not_found`, `sql_precheck_target_unsupported`, `team_snippet_conflict`, and `team_snippet_not_found`.

## Consequences

- **Positive**: Developers and DBAs get deterministic pure-Go SQL risk analysis, zero-write live table/EXPLAIN blast-radius visibility, anti-TOCTOU critical approval gating, and a governed cross-target SQL snippet library with zero new Go dependencies (`go.mod` / `go.sum` untouched).
- **Operational Trade-Off**: Migration `00061` executes non-transactional MySQL DDL and is protected by `guard_v170_phase3_down`; operators must take a pre-upgrade DB backup before migrating and roll replicas back to `v1.6.0` before any schema downgrade.
