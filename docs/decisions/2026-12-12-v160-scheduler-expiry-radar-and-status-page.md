# ADR: `v1.6.0` Built-In HA Scheduler, Pure-Go TLS Scanner, Unified Expiry Radar, and Authenticated Internal Status Page

- **Date**: 2026-12-12
- **Status**: Accepted
- **Issues / PRs**: `Fanduzi/ControlHub-Backend#377`, `#380` (Wave 1), `#381` (Wave 2)

## Context

In `v1.5.x`, ControlHub required external Kubernetes `CronJob` or cron infrastructure to run active health probes, had no native TLS certificate expiration scanning or unified expiration visibility across certificates/credentials/JIT grants, and lacked a stakeholder-safe company status page decoupled from internal incident alerts, postmortems, and scoped CMDB secrets.

Introducing background in-process probing, expiry alerting, and a company-wide status page inside the ControlHub API server introduces four primary risks:
1. **SSRF lateral movement** from the API server pod into cluster-internal services (MySQL, Vault/KMS, K8s API, IMDS).
2. **Multi-replica duplicate execution & split-brain** across horizontal API replicas without leader election.
3. **Alert storms & duplicate incidents** from short-lived JIT query grants (`<= 24h`) or concurrent expiry sweeps hitting MySQL's `NULL != NULL` unique-index gap.
4. **Confidentiality leakage** if an unauthenticated status page or raw incident/CI projection exposes confidential service names, internal IPs/hostnames, raw alert annotations, postmortem drafts, emails, or `change_freeze` windows to unauthorized or `scoped` users.

## Decisions

### 1. Pure-Go `internal/netprobe` Extraction & Fail-Closed In-Process SSRF Guard
- Extracted SSRF validation, dial-time socket guards (`net.Dialer.Control`), per-host concurrency limiting, multi-protocol active probes (`tcp`, `http`, `https`, `dns`, `tls`), and pure-Go TLS inspection into dependency-free `internal/netprobe` so both `internal/opscli` and `internal/service` share one implementation with zero import cycles.
- In-process server scheduler probes fail closed on RFC1918/ULA/CGNAT (`CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE=off` by default). Operators opt into internal VPC probing via `CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS` (a strict exclusive allowlist when non-empty) or `CONTROLHUB_SCHEDULER_PROBE_ALLOW_PRIVATE=on`. Loopback, link-local, AWS/Alibaba IMDS, NAT64, 6to4, Teredo, and zoned IPv6 remain unconditionally denied at both write time and dial time.
- Added nullable admin-governed `resource_probe_configs.target_host` strictly for CI types lacking a typed profile host column (`service`, `database_cluster`, `control_plane_component`), unlocking automated `active_health_probe` -> `resource_health_probe_buckets` -> `probe_availability` Service SLOs without ever probing `service.repository_url`.

### 2. Multi-Replica HA `SKIP LOCKED` Scheduler & Closed Job Allowlist
- Added `ops_scheduled_jobs` and `ops_scheduled_job_runs` in `migrations/00060_scheduler_expiry_radar_and_status_page.sql` with single indexed `claimable_at`, `FOR UPDATE SKIP LOCKED`, 32-hex fencing `lease_token`, strictly UTC `UTC_TIMESTAMP(6)` scheduling, and graceful shutdown strictly before `OutboxWorker`, `WebhookDispatcher`, `ControlPlaneStore`, and `DB`.
- Closed 4-kind job allowlist (`active_health_probe`, `tls_cert_scan`, `expiry_radar_sweep`, `runbook_dry_run`) with pure-Go DST-safe 5-field POSIX cron, explicit IANA timezone validation (forbidding `"Local"`), and cadence floors (`>= 60s` for `active_health_probe`; `>= 5m` for all others). `runbook_dry_run` executes strictly side-effect-free `RunbookService.DryRun` and never bypasses two-person approval, production MFA, or active change freezes.

### 3. Pure-Go Handshake-Only TLS Scanner & Scope-Isolated Unified Expiry Radar
- `netprobe.InspectTLS` performs a TLS 1.2+ handshake only (zero HTTP bytes/tokens/redirects) with explicit `x509.Verify` inside `VerifyConnection` so expired and self-signed certificates still record `not_after`, `subject_cn`, `issuer_cn`, `fingerprint_sha256`, `chain_verified`, and controlled `verificationError` codes.
- `GET /ops/expiry-radar` stays strictly Operator Session only (`403 machine_scope_denied` for `chmp_*`), filters TLS certs by live `AccessScope`, restricts non-admin machine credentials strictly to the caller's own active personal tokens, and restricts non-admin query grants to the caller's own in-scope grants — never returning `lookup_id`, `secret_hash`, tokens, or PEM keys.
- `expiry_alert_dispatches` deduplicates outbox alerts (`expiry.warning` / `expiry.critical`) once per `(item_kind, item_id, single_most_urgent_bucket, target_expires_at)` with a tailored `query_access_grant` threshold (`expiring_1h` for `>= 4h` grants, preventing `30d/14d/7d/1d` alert spam), re-arming automatically on renewal.
- Production TLS auto-incidents lock `resource_tls_certificates FOR UPDATE` and rely on generated partial-unique `incidents.open_internal_group_key` to guarantee zero duplicate open incidents.

### 4. Authenticated Zero-Trust Company Service Status Page & Curated Stakeholder Updates
- `GET /status/overview` requires an active authenticated operator session (`requireUser`; accessible to all active roles `admin`, `editor`, `viewer`, `global`, and `scoped`; `401` anonymous; `403 machine_scope_denied` for `chmp_*`), preserving `CONTEXT.md`'s zero-trust session boundary and `consolebff` fail-closed route gating (`"/status"`, `"/schedules"`, `"/expiry-radar"` in `isPureConsoleRoute`).
- Components are strictly opt-in via global-admin `/admin/status-page/components*` (`RouterAdmin`, active `service` CIs only, plain-text validation rejecting control chars and HTML angle brackets, atomic `status_component.{created,updated,deleted}` audits).
- Stakeholder communications are decoupled from internal alerts via scoped `/incidents/{id}/status-updates*` (atomic `audit_events` + `incident_timeline_events`, instant retraction via `isPublished: false`).
- `GET /status/overview` projects ONLY published components (with derived operational status and optional 30d availability SLO summary using honest nullable `actualPercent`), active & recent (7d) incidents carrying published stakeholder updates (linked to a published component or admin-authored for workspace-wide visibility), and active/upcoming (14d) `maintenance_window` rows (stripping internal `reason` and excluding `change_freeze`). Raw incident titles/summaries, postmortems, private drafts, alerts, internal timeline notes, user emails/IDs, hostnames/IPs, `repository_url`, and unpublished services are never selected or serialized.

### 5. Zero-DB-Scrape Telemetry, Observability Parity, Helm & Doctor Check #11
- Added `internal/metrics/metrics_scheduler.go` pre-seeding 5 strictly closed-enum metric families (`controlhub_scheduler_runs_total`, `controlhub_scheduler_run_duration_seconds`, `controlhub_active_probes_total`, `controlhub_tls_scans_total`, `controlhub_expiry_alerts_total`) with zero SQL queries during `GET /metrics`.
- Added `controlhub.scheduler` rule group identically to `deploy/observability/prometheus-alerts.yaml` and `deploy/observability/prometheus-rules.yml`, expanded `deploy/observability/grafana-dashboard.json` (`version: 3`, 27 panels / 6 rows), added non-secret `builtinScheduler:` Helm values, and added `controlhub doctor` Check #11 (`builtin_scheduler`).

## Consequences

- **Positive**: ControlHub delivers end-to-end automated probing, TLS monitoring, unified expiry radar, and an enterprise-safe internal status page in a single zero-K8s or Kubernetes binary with zero new Go module dependencies (`go.mod` / `go.sum` unchanged).
- **Operational Trade-Off**: Because MySQL DDL in `migrations/00060` is non-transactional and guarded by `guard_v160_phase2_down`, operators must take a consistent pre-upgrade DB backup before migrating and roll replicas back to `v1.5.1` before any schema downgrade.
