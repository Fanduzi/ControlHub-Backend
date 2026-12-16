# ADR 2026-12-16: ControlHub v1.11.0 — Top SQL Slow Query Optimization Loop & High-ROI Query Workbench Upgrades

- **Status**: Accepted
- **Date**: 2026-12-16

## Context

`v1.8.0`–`v1.10.2` delivered ControlHub's live database diagnostics (replication lag, InnoDB/PG/TiDB lock waits, deadlocks, controlled remediation), governed SQL execution (`dml_single_tx`, `dml_batched`, native online DDL, optional `gh-ost` + `binlogviz` flashback), GitHub-style schema diffing, and a sub-16 MiB `FROM scratch` single-binary container image. Two high-frequency operator workflows remained incomplete:

1. **Slow Query Diagnosis -> Governed Index Optimization Loop**: Operators could view only an instantaneous slow digest snapshot on `/databases/diagnostics` without persisted historical Δ trends, risk classification, digest drill-down, or a safe path to turn a slow query finding into an audited, prechecked index-creation change request.
2. **Query Workbench Productivity**: Developers analyzing queries lacked governed Markdown export for incident/PR writeups, Lezer scope-aware CTE/alias completion on TiDB, hierarchical visual EXPLAIN cost trees, interactive FK ER diagram drill-down, and side-by-side split-pane dual worksheets.

## Decisions

### 1. Generation-Isolated Slow Query Snapshots & Multi-Engine Collectors (Backend)
- Migration `00065_db_slow_query_snapshots.sql` adds `db_slow_query_snapshots` (primary key `id`, `utf8mb4_0900_bin` on `schema_name` preventing case-folding collisions across PostgreSQL/case-sensitive schemas, and lookup indexes starting with `(resource_id, target_generation)` for time-series and per-digest scans) with a guarded `Down` procedure `guard_v111_down()`.
- `internal/dbdiag/slow_queries.go` implements zero-PII slow-query collectors across all three engine families (PostgreSQL and TiDB share their collectors across `/diagnostics/overview`, scheduled `db_diagnostics_sweep`, and `/slow-queries/top`, while MySQL keeps a fixed overview/sweep query alongside `/top`'s sortable collector):
  - **MySQL 5.7/8.0/8.4, Percona Server, MariaDB**: `performance_schema.events_statements_summary_by_digest` normalized digests only (never raw SQL literals).
  - **PostgreSQL 14–17**: `pg_stat_statements` `queryid`-only digests (never `query` text) with `RowsSent` populated and `RowsExamined` honestly zeroed where PostgreSQL does not report scanned rows.
  - **TiDB v7.5+/v8.5+**: tries `INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY` and falls back to `STATEMENTS_SUMMARY`, aggregated by `GROUP BY (SCHEMA_NAME, DIGEST)` before `LIMIT` with `RowsExamined = SUM(AVG_PROCESSED_KEYS * EXEC_COUNT)`.
- Snapshot persistence locks the owning target row `FOR UPDATE` and skips writes whose `captured_at <= MAX(captured_at)` per `(resource_id, target_generation)` so concurrent live probes and background sweeps stay strictly monotonic without duplicate or out-of-order timestamps.
- `GET /databases/{id}/slow-queries/top` verifies live endpoint drift (`409 db_diag_target_drift`), and `GET /databases/{id}/slow-queries/trends` reads the current target generation, emitting strictly non-negative interval deltas (`deltaCountStar`, `deltaTotalLatencyMs`, `deltaRowsExamined`, `deltaFullScanCount` — nullable when no digest in a bucket has a comparable baseline), setting `counterResetDetected: true` on cumulative counter resets instead of reporting bogus negative spikes, supporting `(schema, digest)` drill-down, and enforcing whole-instance redaction for scoped non-admin operators before any live probe.

### 2. Strict Single-Statement Index-Creation Change Draft Gate (Backend)
- `POST /databases/{id}/slow-queries/draft-index-change` converts a slow-query investigation into a standard `draft` `managed_sql` `ChangeRequest` + attached `ChangeSQLPrecheck` without creating any approval bypass.
- Enforces non-viewer operator role (`403` for viewers), live `AccessScope` isolation, fail-closed production MFA, binding to the current diagnostic target, and strict single-statement index-creation DDL validation:
  - MySQL/Percona/MariaDB/TiDB: Vitess `sqlparser.ParseStrictDDL` accepting strictly `CREATE [UNIQUE|FULLTEXT|SPATIAL] INDEX` or `ALTER TABLE ... ADD [UNIQUE|FULLTEXT|SPATIAL] INDEX|KEY (...)`, explicitly rejecting `ADD PRIMARY KEY`, partition clauses, incomplete indexes, and non-index mutations.
  - PostgreSQL: `go-pgquery` AST requiring `CREATE [UNIQUE] INDEX CONCURRENTLY` only (rejecting blocking non-concurrent `CREATE INDEX`).

### 3. Zero-Dependency High-ROI Query Workbench Upgrades (Frontend)
- **Governed Markdown Export & TiDB Scoped Completion**: `serializeQueryResultMarkdown` reuses `assertQueryResultExportable` (identical fail-closed disclosure/truncation guard as CSV/JSON); `createSqlCompletionSource` enables Lezer `"mysql"` scope-aware CTE/alias/derived-table completion for `tidb` targets.
- **Visual EXPLAIN Tree**: Pure React hierarchical tree (`ExplainVisualTree`) with cycle-safe tree construction, proportional cost/rows heatbars, severity badges (`critical`/`warning`/`good`), collapsible branches, and click-to-inspect node details while keeping `"cards"` default for backward compatibility.
- **Interactive FK ER Diagram**: Lazy-loaded `@xyflow/react` ER graph (`RelationshipERDiagram`) inside `QueryRelationshipMap` with `FK`/`PK/REF` column badges, click-to-recenter table drill-down, and `"Back to root"` reset while keeping `@xyflow/react` out of the initial JS bundle (`INITIAL_JS_COUNT = 7`).
- **Split-Pane Dual Worksheet View**: Side-by-side secondary worksheet pane (`SplitWorksheetPane`) with Swap Left/Right, Promote to Primary, and governed 25-row previews respecting masked/blocked column disclosure and controlled error codes.

## Consequences
- Zero new Go dependencies (`go.mod` unchanged) and zero new npm dependencies (`package.json` runtime dependencies unchanged), preserving the `FROM scratch` single-binary container footprint and `INITIAL_JS_COUNT <= 7`.
- Zero new controlled error codes (`206` total), preserving full backward compatibility across OpenAPI `1.11.0`, Helm `1.11.0`, Compose, systemd, `opscli`, and `controlhub-ddl-runner`.
