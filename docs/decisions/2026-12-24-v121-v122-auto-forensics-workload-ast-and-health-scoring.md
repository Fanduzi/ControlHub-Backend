# ADR: Alert Auto-Forensics Black Box, AST Write-Target Workload Attribution & Honest 5-Dimension Health Scoring (`v1.21.0`–`v1.22.1`)

- **Status:** Accepted
- **Date:** 2026-12-24
- **Scope:** ControlHub Backend (`v1.21.0`, `v1.22.0`, `v1.22.1`)

## Context

Operators investigating sudden database incidents face transient evidence loss (blocking trees, active sessions, and write bursts disappear before a human opens diagnostics), while regex-based SQL table matching misattributes write storms to read-only joined lookup tables. In parallel, fleet-wide health dashboards and single-table lifecycle views become actively misleading if permission-denied checks are silently scored as healthy or if routine `AUTO_INCREMENT` increments churn DDL version histories.

## Decisions

1. **5s-Bounded Auto-Forensics, Cross-Replica Claims & 90s Storm Cooldown (`internal/service/incident_forensics_service.go`, `incident_forensics_rca.go`, `migrations/00073`)**:
   - Automatic forensics capture is dispatched strictly post-transaction to a bounded non-blocking background pool (`4` workers, queue capacity `64`) with a hard `5s` capture timeout (`1s` persist timeout) so alert intake and auto-incident transactions never stall behind unhealthy target databases.
   - Cross-replica stampedes against the same struggling database are prevented by `8s` `incident_forensics_capture_claims` leases paired with a `90s` per-`(resource_id, target_generation)` storm cooldown. Reused snapshots are stored with `is_clone = 1` and preserve the original `source_captured_at` timestamp so clones **never** extend the cooldown window.
   - Root-cause analysis evaluates 9 strictly deterministic rules (`lock_blocking_chain`, `write_storm_replication_lag`, `table_write_storm`, `long_running_transaction`, `deadlock_burst`, `pg_xid_or_slot_pressure`, `correlated_recent_change`, `connection_saturation`, `telemetry_incomplete`) solely over zero-PII telemetry—zero LLM calls and zero raw SQL literals—always ranking concrete findings above `telemetry_incomplete`. Scoped reads enforce full redaction when `resourceRestricted == true` and whole-instance session/blocker redaction for scoped non-admins.

2. **Engine-Native AST Write-Target vs. Read-Only JOIN Attribution (`internal/dbdiag/workload_ast.go`)**:
   - `AnalyzeSQLWorkloadAST` normalizes engine digest ellipsis forms (`IN (...)`, `VALUES (?+)`) and parses statements with engine-native ASTs (`vitess/sqlparser` for MySQL/TiDB, WASM `wasilibs/go-pgquery` for PostgreSQL) to separate true `WriteTargets` / `ModifyingCTEWriteTargets` from `ReadOnlyJoinedTables` (preventing lookup tables in `UPDATE ... JOIN`, `DELETE ... USING`, or `INSERT ... SELECT` from being blamed for write storms).
   - Multi-table `UPDATE` statements with unqualified `SET` targets fail honest rather than guessing the leftmost table or mislabeling unresolved joined tables as read-only. System schemas are filtered strictly against AST-resolved schema qualifiers (preserving business aliases such as `systems AS sys`), and digest text strips comments and masks residual literals capped at `512` runes.

3. **Honest 5-Dimension Health Scoring, Availability Matrix & Noise-Filtered Canonical DDL Lifecycle (`internal/service/db_health_profile_scoring.go`, `internal/dbdiag/schema_normalize.go`, `migrations/00074`)**:
   - Admin-governed scoring policies resolve deterministically by `engine:<engine> -> tier:<tier> -> default -> built-in defaults` with non-negative integer weights summing to `100` across `schema_design`, `index_hygiene`, `storage_bloat`, `capacity_runway`, and `runtime_stability`.
   - Every check reports an explicit availability status (`available`, `partial`, `permission_denied`, `unavailable`, `unsupported`). Missing or permission-denied dimensions are excluded rather than scored as `100`: any denied/unavailable check downgrades `capabilityStatus` to `partial`, and zero measurable checks/dimensions produce `overallScore = null` and `grade = "unknown"`.
   - OLS linear-regression capacity forecasting returns `estimatedDailyGrowthBytes = null` whenever fewer than 2 samples exist or elapsed span is under `1h`, and `daysUntilThreshold = null` when growth is non-positive or storage already meets/exceeds the threshold.
   - Single-table DDL version tracking (`db_table_schema_snapshots`) normalizes `CREATE TABLE` text via `NormalizeCanonicalDDL`—stripping volatile MySQL/TiDB table-level `AUTO_INCREMENT=<n>` and `AVG_ROW_LENGTH=<n>` strictly outside quoted string literals, preserving quoted comments verbatim, and capping at `256 KiB` on UTF-8 rune boundaries—before SHA-256 deduplication so routine inserts never create spurious schema versions.

## Consequences

- Forensics capture, workload attribution, health scoring, and table lifecycle timelines stay deterministic, zero-PII, and honest under partial privileges, degraded networks, and alert storms.
- Migrations `00073` and `00074` add zero seed rows, isolate time-series data by `(resource_id, target_generation)`, and guard rollbacks via `guard_v121_down` and `guard_v122_down` with zero new `go.mod` dependencies.
