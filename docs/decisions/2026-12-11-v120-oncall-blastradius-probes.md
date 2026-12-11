# ADR: ControlHub v1.2.0 Wave 2 — Civil-Time On-Call Rotations, Per-Relation Blast Radius, and Dial-Time Collector SSRF Boundary

- **Status:** Accepted
- **Date:** 2026-12-11
- **Issues:** `Fanduzi/ControlHub-Backend#346` (v1.2.0 Wave 2)
- **Builds on:** `docs/decisions/2026-12-11-v120-alerts-incidents-outbox-architecture.md`

## Context

Wave 2 completes ControlHub v1.2.0 by connecting governed CMDB topology and health telemetry to on-call ownership and multi-tier incident escalation:

1. **On-Call & HA Escalations:** Naive `time.Duration / 24h` math drifts by ±1 hour across DST transitions, unversioned member lists silently rewrite historical shifts and mid-shift ownership, and concurrent Ack vs. Escalation Ticker updates can deadlock if lock ordering diverges.
2. **Topology Blast Radius:** The existing `BuildTopologyContext` applies a single traversal direction (`upstream`/`downstream`/`both`) uniformly to every edge type, which reverses impact flow for `depends_on`, `runs_on`, `points_to`, and `fronts` relative to `member_of`, `replicates_to`, and `manages`. Scoped readers must also never learn restricted resource names, tiers, or teams from summary aggregates.
3. **Multi-Protocol Read-Only Health Probing:** Expanding `controlhub collect health` beyond database TCP dials introduces SSRF, credential-leakage, redirect-following, and port-scan oracle risks if probe targets or HTTP clients share configuration with ControlHub API calls or free-form profile fields.

## Decisions

### 1. Civil-Time On-Call Math, Versioned Members, and Strict Lock Order

- **Embedded tzdata:** `cmd/server/main.go` imports `_ "time/tzdata"` so every server replica and CLI invocation evaluates identical IANA timezone rules regardless of base image zoneinfo. `"Local"` is rejected at validation time.
- **Civil-day shift math:** Only day-based shifts (`shift_length_days` in `1..365`) are permitted (month-based shifts are forbidden to prevent 31-Jan -> March normalization surprises). Handoff boundaries are computed in civil calendar space (`AddDate(0, 0, n)` + `time.Date(y, m, d, hh, mm, 0, 0, loc)`), never by dividing `time.Duration` by `24h`:
  - **Spring-forward gap** (e.g., `America/New_York` 2026-03-08 `02:30`): normalizes forward to `03:30 EDT`.
  - **Fall-back ambiguity** (e.g., `America/New_York` 2026-11-01 `01:30`): resolves deterministically via `ZoneBounds()` to the **earlier** UTC instant (`01:30 EDT` = `05:30Z`).
- **Versioned rotation members:** `oncall_rotation_members` carries `(effective_from, effective_to)` with `user_id` `ON DELETE RESTRICT`. Updating a schedule's member list closes the active version at `nextHandoffUTC` and inserts the new version starting at `nextHandoffUTC`, preserving active shifts and historical timeline queries.
- **Non-overlapping half-open UTC overrides:** `oncall_overrides` stores `[starts_at, ends_at)` UTC windows with `CHECK (ends_at > starts_at)`. Writes lock the parent `oncall_schedules` row `FOR UPDATE` and reject any overlap with `409 oncall_override_conflict`.
- **Page-time eligibility & lock order:**
  - At escalation time, resolved user targets are filtered live against `users.is_active = 1`, active `team_members`, and live `AccessScope.AllowsOperationalEntity`. Empty steps fall through immediately to the next step or `fallback_webhook_id` / team webhook so pages are never silently dropped.
  - Both incident lifecycle transitions (Ack/Mitigate/Resolve/Reopen) and `EscalationTicker` (`FOR UPDATE OF i, s SKIP LOCKED`) acquire locks strictly in order **`incidents` FIRST, then `incident_escalation_state`**, using DB `NOW(6)` for all scheduling and enqueueing allowlist-only `incident.escalated` outbox events in the same transaction.
  - `serverboot.Parts.Close()` stops `EscalationTicker` strictly before `OutboxWorker`, `WebhookDispatcher`, and DB.

### 2. Dedicated Per-Relation Topology Blast Radius & Scope Boundary Redaction

- `GET /resources/{id}/blast-radius` uses a dedicated per-relation SQL frontier predicate:
  - **Reverse (`to -> from`):** `depends_on`, `runs_on`, `points_to`, `fronts` -> `hard` (`failover` for standby proxies).
  - **Forward (`from -> to`):** `member_of`, `replicates_to` -> `degraded`; `manages` -> `risk`.
- **Monotonic non-escalation:** `risk` edges are terminal and never re-propagate downstream; `degraded` edges never re-escalate downstream dependents to `hard` (an orchestrator or replica degradation never claims a hard outage across cluster dependents).
- **Bounded & provenance-aware:** Default depth `4` (max `32`), cycle-safe visited tracking, archived resources skipped, hard caps at 200 nodes / 400 edges (`truncated`), and per-edge `provenance` (`manual` vs `git_catalog_sync`), `recordedAt`, and `dependencyAgeSeconds`.
- **Scope boundary isolation:** Out-of-scope roots return `404`. BFS stops at restricted boundaries, emitting minimal `{id, resourceType, hop, impactKind, restricted: true}` stubs with zero name, tier, team, or environment fields. `impactedServices`, `impactedTeams`, and `highestTier` are computed strictly from visible nodes; `restrictedImpactedCount` is documented as a lower bound alongside `scopeTruncated: true`.

### 3. Typed Admin-Governed Probe Configs & Dial-Time Collector SSRF Boundary

- **Typed probe config table:** `resource_probe_configs` stores `(protocol ENUM('tcp','http','https','dns','tls'), port, path, expected_status, tls_server_name, enabled, updated_by)`. Writes are strictly admin-only and atomically audited to close the internal port-scan oracle.
- **Profile-only target host:** Target host/IP/FQDN is extracted strictly from each CI's own CMDB profile (`host`/`ipAddress`/`hostname`/`fqdn`). Arbitrary URLs and `service.repositoryUrl` are NEVER probed. `path` must start with `/` (never `//`) and contain no `@`, `#`, `\`, whitespace, or control characters.
- **Separate hardened probe HTTP client:** Target HTTP/HTTPS probes use a dedicated `http.Client` and `http.Transport` with `Proxy: nil`, `CheckRedirect` returning `http.ErrUseLastResponse`, GET-only requests, ZERO ControlHub bearer token, and a response body capped at `<= 4 KiB` and discarded. Only canonical `{status, observedAt, observer}` health observations are submitted back to ControlHub.
- **Dial-time SSRF enforcement:** `ProbeSSRFPolicy` wires `net.Dialer.Control` to validate resolved IPs at socket connect time (defeating DNS rebinding). RFC1918 private networks are allowed by default (and optionally restricted via `--allow-cidrs` / Helm `healthCollector.allowCidrs`), while the following are **always denied** regardless of `--allow-cidrs`:
  - Loopback (`127.0.0.0/8`, `::1`)
  - Link-local (`169.254.0.0/16`, `fe80::/10`)
  - AWS IPv6 IMDS (`fd00:ec2::254`)
  - Alibaba Cloud metadata (`100.100.100.200`)
  - Unspecified (`0.0.0.0`, `::`), multicast, broadcast, and cloud metadata hostnames (`metadata.google.internal`, `metadata.goog`, `metadata.tencentyun.com`, `instance-data.ec2.internal`, `localhost`).
- **DNS & TLS semantics:** DNS probes use a timeout-bounded `net.Resolver` (NXDOMAIN/SERVFAIL -> `critical`) and never follow CNAMEs into HTTP/TCP probing. TLS and HTTPS probes enforce full certificate verification (`InsecureSkipVerify: false`) and inspect `PeerCertificates[0].NotAfter` in `VerifyConnection` (`<= 3d` or invalid/expired -> `critical`, `<= 14d` -> `warning`, `> 14d` -> `healthy`).

## Consequences

- Multi-replica deployments evaluate on-call schedules, run escalations, and deliver notifications without leader election, clock-drift bugs, or Ack/Escalation lock inversions.
- Scoped teams can inspect blast radius and on-call timelines safely without leaking out-of-scope topology metadata or paging ineligible responders.
- Operators gain typed TCP/HTTP/HTTPS/DNS/TLS health telemetry from the single binary and Helm CronJob without exposing collector credentials or metadata endpoints to SSRF.
