# ControlHub Observability Pack

Ready-to-import Prometheus alerting rules and Grafana dashboard aligned directly with the zero-DB-scrape metrics exported by `GET /metrics` (`internal/metrics/metrics.go`, `internal/metrics/metrics_ops.go`, `internal/metrics/metrics_scheduler.go`, `internal/metrics/metrics_phase3.go`, `internal/metrics/metrics_dbdiag.go`, `internal/metrics/metrics_sqlexec.go`, and `internal/metrics/metrics_v110.go`).

## Files

- `prometheus-alerts.yaml`: Prometheus Operator `PrometheusRule` with **11 rule groups / 35 rules**:
  - `controlhub.availability`: instance down, HTTP 5xx error ratio, HTTP P95 latency.
  - `controlhub.database`: control-plane MySQL pool saturation & connection waits.
  - `controlhub.governance`: auth audit / query evidence persistence failures, webhook queue drops & delivery failure rate, compliance evidence pack export failures.
  - `controlhub.sre_pipeline`: durable outbox dead-letters & claim errors, escalation ticker errors, runbook unknown-lease stalls & high failure rate, CMDB discovery run failures.
  - `controlhub.integrations`: alert intake auth/rate-limit spikes, IM callback auth/replay/production-bypass spikes, CI/CD webhook auth/correlation/freeze-block spikes.
  - `controlhub.kms`: envelope KMS / credential vault operation errors (`critical`) and backend P95 latency > 500ms (`warning`, excluding in-memory unwrap cache hits).
  - `controlhub.scheduler`: built-in HA scheduler run failures, expired lease reclaims/reaps, and critical expiry radar alerts (`7d`/`1d`/`expired`).
  - `controlhub.sql_precheck`: live read-only SQL change precheck failure bursts and critical-risk SQL precheck spikes.
  - `controlhub.db_diagnostics`: database diagnostics poll failures, slow poll P95 latency, and unknown/unfinalized controlled remediation outcomes (`critical`).
  - `controlhub.sql_execution`: managed SQL change execution `unknown` outcomes (`critical`, lock held until admin reconciliation), rollback `unknown` outcomes (`critical`), execution/rollback high failure rate (`warning`), and pull-mode DDL runner heartbeat authentication/image-digest rejections (`warning`).
  - `controlhub.gitops_rollout`: GitOps SQL webhook signature/token auth failures (`warning`), progressive SQL rollout fail-stops (`critical`), and agent-governed MCP denied action bursts (`warning`).
- `prometheus-rules.yml`: Standalone Prometheus `rule_files` mirror of `prometheus-alerts.yaml` (`spec.groups`), mounted directly by `deploy/compose/` (`--profile observability`) and kept in exact structural parity by `internal/opscli/compose_systemd_artifacts_test.go`.
- `grafana-dashboard.json`: Grafana dashboard (`uid: controlhub-ops`, `version: 7`, 39 visualization panels across 10 collapsible rows) covering Core Availability/HTTP/MySQL, Durable Outbox/Webhooks/Audit, SRE Incident/Escalation/Change/Runbook pipelines, Zero-Trust Integrations & Discovery, External Envelope KMS & Compliance Exports, Built-in Scheduler/Active Probes/TLS Scans/Expiry Radar, SQL Change Prechecks & Team SQL Snippets, Database Diagnostics & Controlled Remediation, SQL Change Execution Engine (`v1.9.0`), and **Schema Diff, GitOps SQL, Progressive Rollouts & Governed MCP (`v1.10.0`)**.

## SQL Change Execution Engine (`v1.9.0`) Metrics & Alerts

All `v1.9.0` execution and pull-mode DDL runner metrics are pre-seeded in-process atomics/histograms with zero SQL queries during `/metrics` scrapes:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `controlhub_sql_exec_admitted_total` | Counter | `engine`, `execution_mode`, `environment_tier` | Managed SQL change executions admitted via `POST /changes/{id}/execution` |
| `controlhub_sql_exec_completed_total` | Counter | `engine`, `execution_mode`, `outcome` | Terminal execution outcomes (`succeeded`, `failed`, `cancelled`, `unknown`, `rolled_back`) |
| `controlhub_sql_exec_duration_seconds` | Histogram | `engine`, `execution_mode`, `outcome` | Managed SQL execution duration distribution (excludes expired-lease `unknown` reaps) |
| `controlhub_sql_exec_cutover_total` | Counter | `outcome` | `gh-ost` cut-over gate approvals (`approved`, `rejected`) |
| `controlhub_sql_exec_rollback_total` | Counter | `engine`, `outcome` | Governed PG CAS and MySQL `binlogviz flashback` rollback outcomes (`succeeded`, `failed`, `unknown`, `rejected`) |
| `controlhub_sql_exec_reconcile_total` | Counter | `final_outcome` | Audited admin reconciliations settling `unknown` runs (`succeeded`, `failed`, `rolled_back`) |
| `controlhub_ddl_runner_heartbeats_total` | Counter | `outcome` | Pull-mode `controlhub-ddl-runner` heartbeats (`ok`, `rejected`, `error`) |
| `controlhub_ddl_runner_claims_total` | Counter | `job_kind`, `outcome` | Pull-mode runner claim outcomes (`claimed`, `empty`, `rejected`) |

## Schema Diff, GitOps SQL, Progressive Rollouts & Governed MCP (`v1.10.0`) Metrics & Alerts

All `v1.10.0` governance metrics are pre-seeded in-process atomics with zero SQL queries during `/metrics` scrapes:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `controlhub_schema_diff_total` | Counter | `engine_family`, `outcome` | Read-only live schema diff and change-creation outcomes (`mysql`, `postgresql`, `unknown`; `succeeded`, `truncated`, `created_change`, `denied`, `error`) |
| `controlhub_disclosure_discovery_total` | Counter | `engine`, `action` | Tightening-only sensitive column auto-discovery scans and tightening applies (`mysql`, `postgresql`, `tidb`, `unknown`; `scanned`, `applied`, `error`) |
| `controlhub_gitops_webhooks_total` | Counter | `provider`, `outcome` | GitOps SQL webhook deliveries (`github_actions`, `gitlab_ci`, `generic`; `ingested`, `duplicate`, `conflict`, `unauthorized`, `rate_limited`, `rejected`) |
| `controlhub_rollout_runs_total` | Counter | `outcome` | Progressive multi-environment SQL rollout run lifecycle and terminal fail-stop/completion transitions (`created`, `stage_executed`, `paused`, `resumed`, `cancelled`, `completed`, `failed`) |
| `controlhub_mcp_governed_actions_total` | Counter | `action`, `outcome` | Machine-token (`Bearer chmp_`, personal tokens and rejected service/unverified machine credentials; browser human sessions excluded) calls on MCP-governed routes (`capabilities`, `schema_diff`, `disclosure_explain`, `sql_lint`, `sql_precheck`, `sql_draft`, `query_access_request`; `succeeded`, `denied`, `rate_limited`, `error`) |

## Cardinality & Scrape Safety

- `GET /metrics` executes **zero SQL queries**; all `v1.2–v1.10` operational metric families are pre-seeded in-process with strictly closed-enum labels (`provider`, `result`, `severity`, `action`, `status`, `aggregate_type`, `source`, `operation`, `job_kind`, `protocol`, `item_kind`, `bucket`, `engine`, `engine_family`, `risk_level`, `mode`, `action_kind`, `outcome`, `phase`, `execution_mode`, `environment_tier`, `final_outcome`) and never emit high-cardinality IDs (`resource_id`, `database_name`, `execution_key`, `runner_key`, `user_id`, `team_id`, `key_id`, `incident_key`, `rollout_key`, `commit_sha`, etc.).
- `internal/opscli/observability_artifacts_test.go` verifies metric-name parity, PromQL label-key parity, balanced syntax, rule metadata, Grafana panel uniqueness, and forbidden high-cardinality label guards on every CI run.

## Usage

1. Enable ControlHub's built-in `/metrics` endpoint with a Bearer scrape token:
   ```bash
   CONTROLHUB_METRICS_ENABLED=on
   CONTROLHUB_METRICS_TOKEN=$(openssl rand -hex 24)
   ```
2. Apply Prometheus rules (Kubernetes Prometheus Operator):
   ```bash
   kubectl apply -f deploy/observability/prometheus-alerts.yaml
   ```
   For standalone Prometheus (or `deploy/compose/` `--profile observability`), mount `deploy/observability/prometheus-rules.yml` directly into `rule_files`.
3. Import `deploy/observability/grafana-dashboard.json` in Grafana (**Dashboards → Import**) and select your Prometheus datasource.
