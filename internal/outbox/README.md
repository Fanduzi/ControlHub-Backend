# Outbox Module

Delivers durable operational events persisted in `ops_event_outbox` across multiple HA replicas with atomic `FOR UPDATE SKIP LOCKED` lease claims, exponential retry backoff, and dead-letter exhaustion.

## Files
| File | Responsibility |
|------|---------------|
| worker.go | Background polling loop, synchronous `ProcessOnce` batch runner, deterministic exponential backoff (`5s, 15s, 45s, ...` capped at 30m), and strictly sanitized incident payload serializer |
| worker_test.go | Unit tests for backoff schedule, payload sanitization, delivery success, retry scheduling, and dead-letter exhaustion |

## Contracts
- `ops_event_outbox.payload_json` carries strictly sanitized allowlisted fields (IDs, incidentKey, severity, status, resourceId, environmentId, environmentTier, teamId, teamSlug, bounded title) and never raw secrets, DSNs, emails, or arbitrary alert annotations.
- Every active replica claims at most `BatchSize` (default 20) due or lease-expired rows per tick under a 30-second lease so crashed replicas are taken over cleanly without duplicate simultaneous processing.
