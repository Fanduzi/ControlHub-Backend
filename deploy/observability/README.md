# ControlHub Observability Pack

Ready-to-import Prometheus alerting rules and Grafana dashboard aligned directly with the zero-DB-scrape metrics exported by `GET /metrics` (`internal/metrics/metrics.go`, `internal/metrics/metrics_ops.go`, `internal/metrics/metrics_scheduler.go`, and `internal/metrics/metrics_phase3.go`).

## Files

- `prometheus-alerts.yaml`: Prometheus Operator `PrometheusRule` with **8 rule groups / 25 rules**:
  - `controlhub.availability`: instance down, HTTP 5xx error ratio, HTTP P95 latency.
  - `controlhub.database`: control-plane MySQL pool saturation & connection waits.
  - `controlhub.governance`: auth audit / query evidence persistence failures, webhook queue drops & delivery failure rate, compliance evidence pack export failures.
  - `controlhub.sre_pipeline`: durable outbox dead-letters & claim errors, escalation ticker errors, runbook unknown-lease stalls & high failure rate, CMDB discovery run failures.
  - `controlhub.integrations`: alert intake auth/rate-limit spikes, IM callback auth/replay/production-bypass spikes, CI/CD webhook auth/correlation/freeze-block spikes.
  - `controlhub.kms`: envelope KMS / credential vault operation errors (`critical`) and backend P95 latency > 500ms (`warning`, excluding in-memory unwrap cache hits).
  - `controlhub.scheduler`: built-in HA scheduler run failures, expired lease reclaims/reaps, and critical expiry radar alerts (`7d`/`1d`/`expired`).
  - `controlhub.sql_precheck`: live read-only SQL change precheck failure bursts and critical-risk SQL precheck spikes.
- `prometheus-rules.yml`: Standalone Prometheus `rule_files` mirror of `prometheus-alerts.yaml` (`spec.groups`), mounted directly by `deploy/compose/` (`--profile observability`) and kept in exact structural parity by `internal/opscli/compose_systemd_artifacts_test.go`.
- `grafana-dashboard.json`: Grafana dashboard (`uid: controlhub-ops`, `version: 4`, 29 visualization panels across 7 collapsible rows) covering Core Availability/HTTP/MySQL, Durable Outbox/Webhooks/Audit, SRE Incident/Escalation/Change/Runbook pipelines, Zero-Trust Integrations & Discovery, External Envelope KMS & Compliance Exports, Built-in Scheduler/Active Probes/TLS Scans/Expiry Radar, and SQL Change Prechecks & Team SQL Snippets.

## Cardinality & Scrape Safety

- `GET /metrics` executes **zero SQL queries**; all 20 `v1.2–v1.7` operational metric families are pre-seeded in-process with strictly closed-enum labels (`provider`, `result`, `severity`, `action`, `status`, `aggregate_type`, `source`, `operation`, `job_kind`, `protocol`, `item_kind`, `bucket`, `engine`, `risk_level`, `mode`) and never emit high-cardinality IDs (`resource_id`, `user_id`, `team_id`, `key_id`, `incident_key`, etc.).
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
