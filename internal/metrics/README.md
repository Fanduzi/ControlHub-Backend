# Metrics Module

Lightweight, zero-external-dependency Prometheus text-exposition (`0.0.4`) registry for ControlHub operational observability.

## Files
| File | Responsibility |
|------|---------------|
| metrics.go | Bounded-cardinality HTTP request counter & latency histogram middleware (using chi `RoutePattern` only), Go runtime gauges, `sql.DBStats` pool gauges, audit/evidence failure counters, and optional constant-time Bearer-protected `/metrics` handler |
| metrics_ops.go | Pre-seeded zero-DB-scrape closed-enum operational telemetry for `v1.2–v1.5` subsystems (alert intake, incidents, escalations, durable outbox, changes, runbook executions, IM callbacks, CI webhooks, discovery runs, KMS ops + backend duration histogram, and compliance exports) |
| metrics_test.go | Unit tests covering Prometheus exposition syntax, bounded label cardinality, histogram monotonicity, DB pool stats, and Bearer token enforcement |
| metrics_ops_test.go | Unit tests covering pre-seeded deterministic exposition, closed-enum normalization, high-cardinality rejection, and KMS histogram cache-hit exclusion |

## Design Invariants
- Fail-closed by default: `/metrics` is only mounted when `CONTROLHUB_METRICS_ENABLED=on`.
- Zero DB queries during scrapes: reads only in-memory atomics/maps, `runtime.ReadMemStats`, and `sql.DB.Stats()`.
- Never puts raw URLs, IDs, emails, SQL, or credentials into metric labels.
