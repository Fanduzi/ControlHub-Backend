# Metrics Module

Lightweight, zero-external-dependency Prometheus text-exposition (`0.0.4`) registry for ControlHub operational observability.

## Files
| File | Responsibility |
|------|---------------|
| metrics.go | Bounded-cardinality HTTP request counter & latency histogram middleware (using chi `RoutePattern` only), Go runtime gauges, `sql.DBStats` pool gauges, audit/evidence failure counters, and optional constant-time Bearer-protected `/metrics` handler |
| metrics_ops.go | Pre-seeded zero-DB-scrape closed-enum operational telemetry for `v1.2–v1.5` subsystems (alert intake, incidents, escalations, durable outbox, changes, runbook executions, IM callbacks, CI webhooks, discovery runs, KMS ops + backend duration histogram, and compliance exports) |
| metrics_scheduler.go | Pre-seeded zero-DB-scrape closed-enum telemetry for `v1.6` built-in HA scheduler, active health probes, TLS scans, and expiry radar |
| metrics_phase3.go | Pre-seeded zero-DB-scrape closed-enum telemetry for `v1.7` SQL change prechecks and team SQL snippets |
| metrics_dbdiag.go | Pre-seeded zero-DB-scrape closed-enum telemetry for `v1.8` database diagnostics polls and controlled session remediations |
| metrics_sqlexec.go | Pre-seeded zero-DB-scrape closed-enum telemetry for `v1.9` managed SQL change executions, cut-overs, rollbacks, unknown reconciliations, and pull-mode DDL runner heartbeats & job claims |
| metrics_v110.go | Pre-seeded zero-DB-scrape closed-enum telemetry for `v1.10` cross-target schema diff, tightening-only disclosure discovery, GitOps SQL webhooks, progressive SQL rollouts, and governed MCP actions |
| metrics_test.go | Unit tests covering Prometheus exposition syntax, bounded label cardinality, histogram monotonicity, DB pool stats, and Bearer token enforcement |
| metrics_ops_test.go | Unit tests covering pre-seeded deterministic exposition, closed-enum normalization, high-cardinality rejection, and KMS histogram cache-hit exclusion |
| metrics_sqlexec_test.go | Unit tests covering v1.9.0 SQL execution & DDL runner metric exposition, zero-DB scrape invariant, exact label cardinality, and concurrent race safety |
| metrics_v110_test.go | Unit tests covering v1.10.0 schema diff, disclosure discovery, GitOps webhook, progressive rollout, and governed MCP metric exposition and bounded labels |

## Design Invariants
- Fail-closed by default: `/metrics` is only mounted when `CONTROLHUB_METRICS_ENABLED=on`.
- Zero DB queries during scrapes: reads only in-memory atomics/maps, `runtime.ReadMemStats`, and `sql.DB.Stats()`.
- Never puts raw URLs, IDs, emails, SQL, or credentials into metric labels.
