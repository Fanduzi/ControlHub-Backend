# Database Diagnostics Collector Module

Pure-Go, safe-by-construction database diagnostics collectors, DSN SSRF/TLS/host-pinning guards, flavor/version detection, and least-privilege capability probes for MySQL/Percona `5.7 / 8.0 / 8.4` and MariaDB `10.6–11.8`.

## Files
| File | Responsibility |
|------|---------------|
| types.go | Shared policy, pin, server info, probe, overview result types, and fixed safe sentinel errors |
| dsn.go | Strict DSN parsing/hardening (`MultiStatements=false`, `AllowAllFiles=false`, `InterpolateParams=false`), dial-time `netprobe.SSRFPolicy` `DialFunc`, production verified-TLS enforcement, timeout clamping (`<= 5s`), and exact CMDB `(host, port)` pinning |
| flavor.go | Read-only `@@version` / `@@version_comment` / `wsrep_on` flavor classification (`mysql_57`, `mysql_80`, `mysql_84`, `percona_57`, `percona_80`, `percona_84`, `mariadb`, `tidb`) |
| mysql_capabilities.go | Read-only `SHOW GRANTS` least-privilege analysis and per-panel capability probing (`sessions`, `locks`, `replication`, `deadlocks`, `slowDigests`, `galera`) |
| mysql_locks.go | Orchestrates instance-visibility-verified lock collection and pure deterministic cycle-safe root-blocker tree construction |
| mysql_locks_queries.go | Safe-by-construction read-only SQL queries for processlist, server-clock `INNODB_TRX` ages, `data_lock_waits` / `INNODB_LOCK_WAITS`, metadata locks, and independent full-table aggregate counts without selecting `PROCESSLIST.INFO`, `INNODB_TRX.trx_query`, or `LOCK_DATA` |
| mysql_replication.go | Version-gated `SHOW REPLICA STATUS` / `SHOW SLAVE STATUS` / `SHOW ALL REPLICAS STATUS` dynamic column mapping (never retrying auth error `1227`), Group Replication member stats, and Galera `wsrep_%` metrics preserving `NULL` lag |
| mysql_slow_deadlocks.go | Read-only `INNODB_METRICS` (`lock_deadlocks`) honest enabled/disabled reporting and top-20 `events_statements_summary_by_digest` collection omitting `QUERY_SAMPLE_TEXT` and withholding unsafe/commented digest texts |
| mysql_collector.go | Orchestrates credential probe, live overview collection, threshold-based status evaluation, and sanitized driver error classification |
| pg_maintenance_advisor.go | Strictly read-only PostgreSQL system-catalog advisor (`pg_stat_user_tables`, `pg_stat_user_indexes`, `pg_index`, `pg_class`, `pg_constraint`, `pg_database`, `pg_stat_activity`) collecting top-30 bloat/autovacuum & `pg_repack` eligibility, top-30 unused non-constraint indexes, top-20 sequential-scan hotspots, XID/MultiXact wraparound & top-10 freeze-age tables, and top-15 literal-redacted `idle in transaction` vacuum-blocker sessions |

## Privacy Invariant

This package NEVER selects, logs, returns, or persists `PROCESSLIST.INFO`, `INNODB_TRX.trx_query`, `events_statements_current.SQL_TEXT`, `events_statements_summary_by_digest.QUERY_SAMPLE_TEXT`, `data_locks.LOCK_DATA`, `INNODB_LOCKS.lock_data`, or raw `SHOW ENGINE INNODB STATUS` output.
