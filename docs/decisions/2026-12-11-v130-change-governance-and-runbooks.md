# ADR: v1.3.0 Wave 1 — Change Governance, Maintenance & Freeze Windows, Governed Runbooks/SOPs, and Hardening

- **Date:** 2026-12-11
- **Status:** Accepted
- **Issue:** `Fanduzi/ControlHub-Backend#352`
- **Migration:** `00055_change_governance_and_runbooks.sql`

## Context

ControlHub v1.2.0 delivered unified alert intake, scoped incident command, civil-time on-call schedules, multi-tier escalations, blast radius analysis, and active health probes. To complete the operational governance loop without creating a remote-code-execution backdoor or breaking incident paging safety, v1.3.0 Wave 1 adds:

1. Scoped **Maintenance Windows** (`maintenance_window`) and **Change Freezes** (`change_freeze`) strictly separated from ad-hoc `alert_silences`.
2. **Change Requests** with two-person separation of duties, anti-TOCTOU specification digests, approval TTLs, and freeze enforcement.
3. **Governed Runbooks & SOPs** backed by an admin-only safe execution target registry (`webhook`, `k8s_api`, `ci_pipeline` — strictly zero raw SSH / arbitrary shell), immutable version snapshots, blast-radius dry-run previews, and approval-pinned two-phase execution.
4. Security and concurrency hardening carried forward from the v1.2.0 Wave 2 audit (NAT64/zoned-IPv6 SSRF blocking, per-incident escalation ticker isolation with `incidents`-first lock ordering, versioned on-call schedule spec edits, cross-aggregate outbox FIFO isolation, and alert silence scope-injection closure).

## Key Architectural Decisions

### 1. Strict Separation of `governance_windows` from `alert_silences` and Non-Suppression of `change_freeze`
- `governance_windows` stores `window_kind ENUM('maintenance_window', 'change_freeze')` separately from `alert_silences`.
- Database `CHECK` constraints enforce `ends_at > starts_at`, `window_kind <> 'change_freeze' OR suppress_alerts = 0`, and `window_kind <> 'change_freeze' OR block_changes = 1`.
- `DefaultPagingGate.Decide` evaluates active `alert_silences` and active `maintenance_window` rows with `suppress_alerts = 1`, while explicitly skipping any `change_freeze` record.
- `alerts.suppressed_key` is widened to `VARBINARY(41)` with a leading 1-byte discriminant (`0x01` for `silence`, `0x02` for `maintenance_window`) so `alert_silences.id = N` and `governance_windows.id = N` never collide in `uk_alerts_integration_suppressed`.

### 2. Fail-Closed Scope Matching & Per-Operation Admin Emergency Freeze Overrides
- `model.FreezeBlocksScope(window, target)` fails closed: a `change_freeze` blocks a change or mutating runbook unless a non-nil scope dimension on both sides explicitly disagrees. Consequently, a production freeze blocks global (nil-environment) changes, while a staging freeze does not block a production change.
- Freeze evaluation runs inside the `READ COMMITTED` start/claim transaction with `SELECT ... FROM governance_windows ... FOR SHARE` against DB `NOW(6)`.
- Emergency freeze overrides apply strictly to a single change request or single runbook execution (never disabling the freeze globally), require a fresh `admin` distinct from the requester (`CHECK` constraint + application check), enforce live production MFA policy fail-closed, require a 10–500 character justification, and emit atomic audit + `change.freeze_override` outbox records.
- Every scope-bearing write (`alert_silences`, `governance_windows`, `change_requests`, `runbooks`, `runbook_executions`) validates all supplied scope dimensions and resource/team consistency against live `AccessScope`, closing the `teamId` scope-injection loophole.

### 3. Governed Runbooks: Strict Zero Raw SSH, Anti-TOCTOU Pinning, and Two-Phase Execution
- `runbook_targets.target_type` is a closed `ENUM('webhook', 'k8s_api', 'ci_pipeline')`. No SSH, PTY, shell, or arbitrary command runner exists in ControlHub.
- Target auth secrets are encrypted with Vault AES-256-GCM using AAD `"runbook-target-auth:" + secret_ref` (32-hex, dot-free), never serialized in API responses, and wired into `controlhub vault rewrap`.
- Every target mutation increments `runbook_targets.version`. Executions pin `(runbook_id, runbook_version, target_id, target_version, params_sha256)` at creation time; Phase 1 dispatch re-verifies `target.version == pinned target_version` under `FOR SHARE` and fails closed with `409 target_version_changed` if the target changed after approval.
- Phase 1 commits `status = 'running'` with a 60s `lease_expires_at` **before** any outbound HTTP call so MySQL locks are never held across network I/O. Outbound calls enforce `<= 15s` timeout, zero redirects, zero retries, `Proxy: nil`, TLS 1.2+ CA pinning for `k8s_api` (and optional self-hosted CI), strict DNS-1123/segment validation with `url.PathEscape`, closed 4 K8s actions (`k8s_rollout_restart`, `k8s_scale_deployment` bounded `0..100`, `k8s_cordon_node`, `k8s_uncordon_node`), header-only CI auth, and `<= 16 KiB` body read scrubbed to `<= 4 KiB` UTF-8 with all headers dropped.
- Abandoned `running` executions past `lease_expires_at` transition to `unknown` and are never auto-retried.
- `GET /incidents/{id}` surfaces `suggestedRunbooks` strictly filtered by `status = 'published'` AND `(is_global = 1 OR live AccessScope)`.

### 4. Wave 2 Hardening & Outbox Cross-Aggregate Isolation
- `ops_event_outbox.aggregate_type` (`VARCHAR(32) ascii_bin NOT NULL DEFAULT 'incident'`) scopes `ClaimDue`'s FIFO subquery to `(aggregate_type, aggregate_id)` and restricts `GetIncidentState` staleness checks strictly to `incident` aggregates.
- Both `internal/webhook/ssrf.go` and `internal/opscli/collect_health_ssrf.go` unconditionally reject zoned IPv6 addresses, NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48` including embedded IPv4 inspection), `0.0.0.0/8`, `240.0.0.0/4`, `100::/64`, `2002::/16` (6to4), and `2001::/32` (Teredo).
- `EscalationRepository.ProcessDueEscalations` scans candidate IDs unlocked and processes each incident in its own isolated `READ COMMITTED` transaction locking `incidents` first and `incident_escalation_state` second (`FOR UPDATE OF ... SKIP LOCKED`).
- `oncall_schedule_spec_versions` versions civil-time schedule spec edits at the current pre-edit spec's `NextHandoffAfter(now)` without rewriting historical shifts.

## Consequences

- Operators gain audited change governance, freeze windows, and safe self-service remediation without exposing raw host credentials or breaking incident paging guarantees.
- `info.version` in `internal/openapi/openapi.yaml` remains `1.2.0` during Wave 1 and advances to `1.3.0` alongside Wave 2 (Console & Executive Metrics).
- Migration `00055` includes a guarded `Down` stored procedure refusing rollback with SQLSTATE `'45000'` when live governance, change, runbook, maintenance-suppression, historical spec-version, or non-incident outbox rows exist.
