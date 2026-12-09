# Metrics Module

Lightweight, zero-external-dependency Prometheus text-exposition (`0.0.4`) registry for ControlHub operational observability.

## Files
| File | Responsibility |
|------|---------------|
| metrics.go | Bounded-cardinality HTTP request counter & latency histogram middleware (using chi `RoutePattern` only), Go runtime gauges, `sql.DBStats` pool gauges, audit/evidence failure counters, and optional constant-time Bearer-protected `/metrics` handler |
| metrics_test.go | Unit tests covering Prometheus exposition syntax, bounded label cardinality, histogram monotonicity, DB pool stats, and Bearer token enforcement |

## Design Invariants
- Fail-closed by default: `/metrics` is only mounted when `CONTROLHUB_METRICS_ENABLED=on`.
- Zero DB queries during scrapes: reads only in-memory atomics/maps, `runtime.ReadMemStats`, and `sql.DB.Stats()`.
- Never puts raw URLs, IDs, emails, SQL, or credentials into metric labels.
