# ADR 2026-12-14: ControlHub v1.10.0 — Schema Diff, Tightening-Only Disclosure Discovery, GitOps SQL PR Intake, Progressive Rollouts & Agent-Ready Governed MCP

- **Status**: Accepted
- **Date**: 2026-12-14
- **Tracking Issues**: `#409` (Master Roadmap), `#410` (Wave 1), `#411` (Wave 2), `#412` (Wave 3), `#413` (Wave 4)

## Context

`v1.9.0` delivered ControlHub's governed SQL execution engine (single-tx DML, batched DML, native online DDL, pull-mode `gh-ost` + `binlogviz` flashback rollback, and Step-Up TOTP). Four high-value operational workflows remained manual:

1. Comparing live schema structure across staging/production targets and synthesizing safe DDL drafts without reading business rows.
2. Discovering potentially sensitive unmasked columns without weakening ControlHub's fail-closed default-blocked disclosure model.
3. Ingesting SQL changes from GitOps pull requests and orchestrating multi-stage Dev -> Staging -> Canary -> Production rollouts without weakening per-target approval, Step-Up TOTP, or change freeze invariants.
4. Allowing AI coding agents (BYOA `controlhub-mcp`) to participate safely in schema inspection, SQL lint/draft/precheck preparation, and temporary query access requests while preserving strict human-only separation of duties on approvals, executions, and rollbacks.

## Decisions

### 1. Zero-Row-Read Schema Diff & Single-Statement Managed SQL Drafts (Wave 1, `#410`)
- `internal/schemadiff` compares `information_schema` (MySQL 5.7/8.0/8.4, Percona, MariaDB, TiDB) and `pg_catalog` (PostgreSQL 14-17) strictly inside `ReadOnly: true` transactions with zero business row reads.
- Two-sided live `AccessScope` and production MFA enforcement run before disclosing either endpoint's catalog metadata.
- `POST /query/schema-diff/create-change` re-reads fresh live metadata without caching, verifies `expectedDiffSha256` (`409 schema_diff_stale` on drift), requires `compileEligible: true` on the single selected statement, and atomically creates one `draft` `managed_sql` `ChangeRequest` + pinned lint-only `ChangeSQLPrecheck`.

### 2. Tightening-Only Sensitive Column Auto-Discovery (Wave 1, `#410`)
- `internal/dataclassification` classifies column metadata (names, data types, comments) across 8 closed rules without ever reading row values.
- `POST /admin/query-disclosure-policies/apply-suggestions` is **strictly tightening-only**: it only transitions currently `exposed_raw` (`raw_copy_allowed`) rows to `masked_no_copy` or deletes the policy back to fail-closed absent/blocked under `expectedScanSha256` CAS and deterministic `FOR UPDATE` locks. Absent/blocked columns are never materialized into weakening policies.

### 3. GitOps SQL PR Intake & Progressive Multi-Stage Rollout Coordinator (Wave 2, `#411`)
- Migration `00064_gitops_rollout_pipelines_and_mcp_governance.sql` adds 8 tables including Vault-sealed table #10 (`gitops_sql_integrations`, integrated into `controlhub doctor` Check #4 and `vault rewrap`), `gitops_sql_deliveries`, `gitops_sql_revisions`, `sql_rollout_pipelines`, `sql_rollout_pipeline_stages`, `sql_rollout_pipeline_stage_targets`, `sql_rollout_runs`, `sql_rollout_run_targets`, and nullable `actor_machine_principal_id` columns on `change_requests`, `change_sql_prechecks`, and `query_access_requests`, with a guarded Down procedure (`guard_v110_down`).
- `POST /api/v1/gitops-sql-webhooks/{integrationKey}` rejects `Content-Encoding: gzip` (`415`), enforces a 256 KiB cap (`413`), verifies constant-time provider signatures/tokens (`github_actions`, `gitlab_ci`, `generic`), deduplicates concurrent identical `(integration_id, delivery_id)` receipts while rejecting mismatched payload hashes (`409`), lints `.sql` payloads (plus optional DeltaScope audit), persists immutable `pending_adoption` revisions, and writes optional SSRF-guarded HTTPS commit status back to GitHub/GitLab.
- Progressive rollouts (`SQLRolloutService`) act strictly as a coordinator over first-class `v1.9.0` child `ChangeRequest` / `ChangeSQLExecution` rows:
  - Canonical acyclic InnoDB lock order (`sql_rollout_runs` -> `change_requests` -> `change_sql_executions`).
  - Whole-stage atomic approval (`expectedStagePlansDigestSha256`), single-target admission, explicit atomic canary confirmation inside the admission transaction, per-admission production Step-Up TOTP, standalone `/changes/{id}/execution` bypass prevention, and automatic parent fail-stop on child failure/unknown/cancel/rollback.

### 4. Agent-Ready Governed MCP & Non-Leaking Disclosure Explain (Wave 3, `#412`)
- Adds two personal-only machine scopes (`sql_change:draft`, `query_access:request`; 9 total personal scopes; excluded from `ServiceMachineScope` and `viewer` accounts).
- Adds `GET /mcp/capabilities` (explicit allowed vs permanently human-only hard-denied matrix), `POST /changes/sql-draft` (single-statement non-prod draft with `actor_machine_principal_id` + machine-attributed audit), and `GET /query/disclosure-explain` (`shareable_only` listing strictly `raw_copy_allowed` columns with zero hidden column/table leakage for personal tokens & non-admin humans; `full_admin` 3-mode inventory for authorized human admins).
- Personal tokens on `POST /query/schema-diff` are restricted to non-production targets, filtered strictly to `raw_copy_allowed` columns (`visibilityFiltered: true`), bounded below MCP's 1 MiB transport cap (`768 KiB` with `tablePrefix` narrowing), and blocked from `/query/schema-diff/create-change`.
- Personal tokens on `GET/POST /query-access-requests` are restricted to `target_access`, forced `scope=mine`, prod MFA fail-closed, and IM one-click approval is hard-blocked for all agent-origin changes and JIT query access requests.
- `controlhub-mcp` advances from 28 -> 36 tools (`controlhub-query-mcp` remains strictly 5 tools), with strict `201 Created` confirmation checks and zero retries on write routes.

### 5. Zero-DB-Scrape v1.10.0 Observability & Packaging (Wave 4, `#413`)
- Adds 5 closed-cardinality atomic Prometheus metric families (`controlhub_schema_diff_total`, `controlhub_disclosure_discovery_total`, `controlhub_gitops_webhooks_total`, `controlhub_rollout_runs_total`, `controlhub_mcp_governed_actions_total`), alert group `controlhub.gitops_rollout`, and Grafana dashboard `version: 7` (Row 10, 39 visualization panels).
- Registers pure Console SPA routes `/databases/schema-diff`, `/changes/rollouts`, and `/changes/rollouts/{id}` in `internal/consolebff/spa.go`.
- Advances OpenAPI `info.version` and Helm `Chart.yaml` to `1.10.0` with zero new Go dependencies (`CGO_ENABLED=0 FROM scratch` single-binary footprint preserved).

## Consequences
- Every `v1.10.0` workflow reuses `v1.9.0` execution safety, `v1.1.0` Vault KMS/AccessScope/MFA, and `v1.0.0` personal token isolation without adding runtime dependencies or relaxing separation of duties.
- Rollback `00064 -> 00063` is guarded (`guard_v110_down` raises `SQLSTATE '45000'`) whenever any v1.10.0 integration, revision, pipeline, rollout run, or agent-attributed row exists.
