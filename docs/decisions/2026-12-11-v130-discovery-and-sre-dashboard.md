# ADR: ControlHub v1.3.0 Wave 2 — Read-Only Auto-Discovery Collectors & Scoped Company SRE Operations Dashboard

- **Status:** Accepted
- **Date:** 2026-12-11
- **Issues:** `Fanduzi/ControlHub-Backend#353` (v1.3.0 Wave 2)
- **Related:** `docs/decisions/2026-12-11-v130-change-governance-and-runbooks.md` (Wave 1)

## Context

ControlHub v1.3.0 Wave 1 introduced governed change requests, maintenance/freeze windows, and approval-pinned runbooks without exposing raw SSH or weakening alert paging. To close the operational loop across the entire fleet without creating a credential-harvesting collector or leaking cross-team operational KPIs, Wave 2 introduces:

1. Pure-Go read-only infrastructure auto-discovery collectors (`controlhub collect k8s`, `controlhub collect host`) targeting ControlHub's existing reviewed multipart ingestion workflow (`POST /admin/ingestions/preview` -> `POST /admin/ingestions/confirm`).
2. A durable, live-`AccessScope`-filtered discovery run audit projection (`GET /ops/discovery-runs`).
3. A company-level SRE Operations Dashboard API (`GET /ops/metrics/sre` & `GET /ops/metrics/sre/trends`) backed by time-leading composite indexes (`00056_sre_metrics_and_discovery_snapshots.sql`).
4. Closure of all Wave 1 audit Wave-2 follow-ups (`POST /admin/runbook-targets/rewrap`, DB-clock `approval_expires_at`, delegated cross-team resource scope derivation) and the final 4 backend `>=800L` hotspot decompositions (reaching `0` non-test `.go` files `>= 800` lines repo-wide).

## Decisions

### 1. Read-Only Collector Ingestion Boundaries (`controlhub collect k8s` & `controlhub collect host`)

- **Zero `client-go`, Zero `exec.Command`, Zero Secret Reads**:
  - `controlhub collect k8s` uses a small, auditable pure-Go stdlib HTTPS client strictly isolated from ControlHub's HTTP client so Kubernetes credentials and ControlHub `chmp_` bearer tokens never share transports or headers.
  - Kubeconfig loading strictly refuses `users[].user.exec`, `users[].user.auth-provider`, and `insecure-skip-tls-verify: true`. Arbitrary local binaries are never executed from kubeconfig files.
  - Transport enforces TLS 1.2+ with pinned CA certificates, `Proxy: nil`, `CheckRedirect: ErrUseLastResponse`, and dial-time `ProbeSSRFPolicy` blocking loopback, link-local, AWS/Alibaba metadata IPs, NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`), and zoned IPv6 addresses while allowing private RFC1918 cluster networks.
  - An explicit path allowlist restricts HTTP `GET` calls strictly to 5 non-secret Kubernetes APIs (`nodes`, `deployments`, `statefulsets`, `services`, `ingresses`), bounded at `limit=200`, max `20` pages per kind, and `8 MiB` per page. `Secrets`, `ConfigMaps`, `Pods`, `Events`, `ServiceAccounts`, and container `env`/`args` are never requested or decoded.
  - `controlhub collect host` inspects local facts purely via Go stdlib (`os.Hostname`, `net.Interfaces`, no-symlink `Lstat`-guarded `<= 16 KiB` `/etc/os-release`, SHA-256-hashed `/etc/machine-id`), with zero `os/exec`, zero `/etc/shadow`, and zero `os.Environ()` reads.
- **Exact Ingestion Schema Fidelity & 500-CI `incomplete` Safety**:
  - Collectors emit only allowlisted `profileFieldSchemas` keys (`host`: `hostname/ipAddress/osName`; `service`: `systemName/runtimeEnv`; `virtual_ip`: `ipAddress`; `domain_name`: `fqdn`) and allowlisted `effectiveValueFields` (`displayName`, `lifecycleStatus`, `healthStatus`) so manual overrides remain preserved on confirm.
  - ControlHub's `collector_ci_scan_states` hard-caps tracked CIs at `500` per principal and marks missing CIs omitted after 3 consecutive `complete` scans. Therefore:
    - `collect k8s` deterministically sorts and caps rows at `--max-items <= 500`, automatically setting `collectorScanResult = "incomplete"` whenever truncated or when any optional resource kind returns 403/404.
    - `collect host` defaults to `collectorScanResult = "incomplete"` so N hosts sharing one `inventory:ingest` machine principal never increment omission counters on peer hosts.

### 2. Discovery Runs Projection (`GET /ops/discovery-runs`)

- Migration `00056` adds `discovery_runs` and `discovery_run_resources` written atomically inside `confirmIngestion` alongside `collector_scan_ledger` and `audit_events`.
- `GET /ops/discovery-runs` is strictly operator-session-only (`requireUser`, rejecting `chmp_` tokens) and filters runs under live `AccessScope` (matching env-only rules or `EXISTS` over touched live `resources` satisfying `ResourceSQLPredicate`, and returning `404` on out-of-scope explicit `environmentId`).

### 3. Company-Level SRE Operations Dashboard (`GET /ops/metrics/sre` & `/ops/metrics/sre/trends`)

- **Strict Live `AccessScope` Isolation on Every Aggregate**:
  - Operator-session-only (`requireUser`, `Cache-Control: no-store`, zero unscoped cache sharing).
  - Explicit out-of-scope `teamId` or `environmentId` fails closed with `404` (`team_not_found` / `environment_not_found`) so no existence oracle leaks across teams.
  - Every aggregate query enforces live `AccessScope`: `DenormalizedScopeSQLPredicate` on `incidents`, `change_requests`, and `runbook_executions`; `JOIN resources r` + `ResourceSQLPredicate("r")` on `service_deployments`; `ResourceSQLPredicate("r")` + `LEFT JOIN owners` on `resources` (ensuring `owner_id = 0` discovered CIs remain visible to admins and env-scoped operators); and scoped + global active freeze visibility on `governance_windows` (strictly `1 = 0` for `DenyAll` callers).
- **Bounded Windows, Time-Leading Indexes & Zero-Denominator Semantics**:
  - `window` is strictly restricted to `{7d, 30d, 90d}` (default `30d`; arbitrary date ranges rejected with `400`).
  - Migration `00056` adds time-leading composite indexes on `incidents`, `service_deployments`, `change_requests`, and `runbook_executions` so dashboard queries never full-table scan.
  - Zero-denominator KPIs (`mttaMedianSeconds`, `mttaP95Seconds`, `mttrMedianSeconds`, `mttrP95Seconds`, `p1p2PostmortemCompletionRate`, `changeFailureRate`, `runbooks.successRate`, `fleet.ciCompletenessRate`, and per-day `mttrMedianSeconds`) serialize as JSON `null` (never `0`).
  - `changeFailureRate` deduplicates by `DISTINCT change_requests.id` across `status IN ('failed','rolled_back')`, `linked_incident_id IS NOT NULL`, and `incident_links(link_type='change')` so rates stay strictly in `[0.0, 1.0]`.
  - `/ops/metrics/sre/trends` groups strictly in UTC (`YYYY-MM-DD`) and zero-fills every calendar day across `[from, to]`.

## Consequences

- Operators gain safe, zero-agent-execution CMDB auto-discovery for Kubernetes and Linux/macOS hosts alongside executive SRE reliability visibility without widening RBAC or introducing external client SDK supply-chain risk.
- Rolling back `00056 -> 00054` is guarded against accidental loss of live `discovery_runs` evidence and drops cleanly when empty during cross-version upgrade verification.
