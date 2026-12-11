# ADR: v1.5.0 — Enterprise Compliance Audit Center, External Envelope KMS Provider & Full `v1.2–v1.5` Observability Pack

- **Date**: 2026-12-12
- **Status**: Accepted
- **Issues**: `Fanduzi/ControlHub-Backend#371` (Wave 1), `Fanduzi/ControlHub-Backend#372` (Wave 2), parent roadmap `#360`
- **Migration**: `migrations/00059_compliance_evidence_exports.sql`

---

## Context

ControlHub `v1.5.0` completes Phase C of the enterprise readiness roadmap across three interconnected pillars:

1. **SOC2 / ISO27001 Compliance Audit Center**: Real-SQL technical posture evaluation and deterministic, cryptographically verifiable Evidence Pack `.zip` export for external audits.
2. **External Envelope KMS Provider & 7-Table Vault Rewrap**: Enterprise key-management delegation (HashiCorp Vault Transit, AWS KMS, generic HTTP KMS) with zero vendor SDK bloat, zero schema `ALTER` on existing `VARCHAR(64)` key-ID columns, lock-free rewrap across all 7 Vault-sealed secret tables, and seamless zero-downtime `env <-> external KMS` migration/rollback.
3. **Full `v1.2–v1.5` Observability Pack & Helm KMS Packaging**: Closing telemetry blind spots introduced across `v1.2–v1.5` (alert intake, incidents, escalations, durable outbox, change governance, runbook executions, IM callbacks, CI webhooks, CMDB discovery, KMS operations/latency, and compliance exports) while strictly preserving the zero-DB-scrape `/metrics` invariant and secret-free Helm values.

---

## Decisions (`ADR-1` through `ADR-11`)

### ADR-1: Honest Fact-Based SOC2 / ISO27001 Posture Engine (Zero Fabricated Scores)
- `GET /admin/compliance/posture` (`?window=7d|30d|90d`, default `30d`) evaluates **10 deterministic technical controls** mapped to SOC2 Trust Services Criteria (`CC6.1`, `CC6.2`, `CC6.3`, `CC6.6`, `CC6.7`, `CC7.2`, `CC7.3`, `CC7.4`, `CC8.1`) and ISO/IEC 27001:2022 Annex A (`A.5.15`, `A.5.17`, `A.5.24`, `A.8.5`, `A.8.12`, `A.8.15`, `A.8.16`, `A.8.20`, `A.8.24`, `A.8.32`).
- Every control status belongs strictly to the closed enum `pass | warn | fail | insufficient_data`. Zero-denominator controls (e.g., 0 production changes in window or 0 production services) honestly report `insufficient_data` — never `pass` or `100%`.
- Summary returns integer counts `{passed, warned, failed, insufficientData, total}` plus an explicit `attestationNote` stating the report reflects point-in-time technical evidence from ControlHub state rather than an external auditor attestation.

### ADR-2: Bounded, Deterministic, SHA-256 Verifiable Evidence Pack Export (`migrations/00059`)
- Root-mounted fresh global admin routes (`requireFreshQueryActor` + `requireAdminActor` + service-level `Unrestricted` guard, `Cache-Control: no-store`, `403 machine_scope_denied` for `chmp_*`):
  - `GET /admin/compliance/posture`
  - `GET /admin/compliance/evidence-packs` (immutable ledger pagination)
  - `POST /admin/compliance/evidence-packs` (`application/zip` attachment with `X-ControlHub-Evidence-Export-Key`, `X-ControlHub-Evidence-Archive-SHA256`, `X-ControlHub-Evidence-Manifest-SHA256`)
- Hard OOM & Console BFF safety bounds: `from < to`, `to <= now + 5m`, `to - from <= 90 days`, closed 11-artifact allowlist, `maxRowsPerArtifact in [1, 10000]` (default `5000`), and inline-enforced **`12 MiB`** archive ceiling (`boundedArchiveWriter` aborts immediately with `413 compliance_export_too_large` before reaching Console BFF's `16 MiB` response proxy limit).
- Determinism & Integrity: canonical lexicographical entry paths (`artifacts/01_posture_summary.json`..`artifacts/11_integration_inventory.csv`, `manifest.json` last), fixed UTC `Modified` timestamp (`generatedAt.Truncate(2*time.Second)`), mode `0644`, `zip.Deflate`, `service.NeutralizeCSVFormula` on every CSV cell, `manifest.json` per-file SHA-256 + `rootHash`, and fail-closed atomic persistence of `compliance_evidence_exports` + `compliance.evidence_pack_exported` BEFORE streaming ZIP bytes.
- Strict Redaction: never selects or emits ciphertexts, password hashes, MFA/recovery secrets, machine/CI tokens, raw webhook URLs, `query_executions.full_statement`, `query_executions.statement_preview`, or private `incident_postmortem_drafts`; `scrubComplianceString` additionally scrubs both trimmed and embedded occurrences of `cv1.`/`ev1.`/`wh1.`/`$argon2`/`$2*$`/`chmp_`/`chci_`/database DSN URIs/URI userinfo inside `audit_events.changes`.
- Migration `00059_compliance_evidence_exports.sql` adds `compliance_evidence_exports` (with `ON DELETE RESTRICT` and guarded `Down` procedure `guard_v150_compliance_down`) plus time-leading export indexes `query_executions.idx_query_executions_created` and `query_access_requests.idx_qar_created`.

### ADR-3: Unified `credvault.EnvelopeKeyProvider` & `ev1.` Envelope Format (Zero Schema `ALTER`)
- Extends `internal/credvault/` while preserving `*credvault.Keyring` as the single vault facade across all services.
- Local `env` continues producing `cv1.<keyId>.<b64url(nonce12||gcmCT)>`; external KMS providers produce `ev1.<logicalKeyId>.<b64url(wrappedDEK)>.<b64url(nonce12||aes256gcm(plaintext, DEK, ev1AAD))>` with injective local AAD `"ev1:" + logicalKeyID + ":" + credentialRef`.
- Plaintext secrets never cross the KMS wire: each encryption requests/generates a fresh 32-byte random DEK (`defer clear(plainDEK)` immediately after `Seal`/`Open`).
- External key identifiers (AWS KMS ARNs, Vault paths, HTTP key IDs) map deterministically via `DeriveLogicalKeyID` (or explicit `CONTROLHUB_KMS_KEY_ID`) into `ValidateKeyID` (`^[a-zA-Z0-9_-]{1,64}$`), fitting every existing `VARCHAR(64)` `*_key_id` column with zero `ALTER TABLE`.
- Local `cv1.` keys remain loaded during external KMS operation for zero-downtime `cv1 -> ev1` cutover, and `CONTROLHUB_KMS_LEGACY_PROVIDER` enables zero-downtime `ev1 -> cv1` rollback. `internal/webhook/crypto.go` uses `credvault.IsEnvelope` + `NeedsRewrap` so `wh1.`, `cv1.`, and `ev1.` interoperate seamlessly.

### ADR-4: Pure-Go KMS Provider Contracts (Zero External SDKs in `go.mod`)
- `env` (default): local AES-256-GCM keyring (`CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` or `JWT_SECRET` `derived-v1` fallback).
- `vault_transit`: pure-Go HashiCorp Vault Transit (`/v1/<mount>/datakey/plaintext/<key>`, `/v1/<mount>/decrypt/<key>`, non-mutating `GET /v1/<mount>/keys/<key>`). Omits `context` unless `CONTROLHUB_KMS_VAULT_DERIVED=on`; `CheckHealth` enforces bidirectional `derived` mismatch rejection; `TokenFile` reads are capped at `<= 8 KiB` with immediate `clear(raw)`.
- `aws_kms`: standalone pure-Go SigV4 signer (`internal/credvault/aws_sigv4.go`) signing `content-type`, lowercase `host`, `x-amz-content-sha256`, `x-amz-date`, `x-amz-target`, and optional `x-amz-security-token` for `TrentService.{GenerateDataKey,Decrypt,DescribeKey}` with bound `EncryptionContext` and commercial + `cn-*` partition support.
- `http_kms`: enterprise generic HTTP KMS contract (`POST /v1/wrap`, `POST /v1/unwrap`, `GET /v1/health`) requiring Bearer token or mTLS in production.

### ADR-5: KMS Network Security, SSRF Policy, Unwrap Cache & Secret Zeroing
- Dedicated KMS HTTP client enforces `Proxy: nil`, disabled redirects (`http.ErrUseLastResponse`), TLS 1.2+, HTTPS-only in production (`CONTROLHUB_KMS_ALLOW_INSECURE_HTTP=on` rejected outside `nonproduction`), optional custom CA/mTLS, dial-time `net.Dialer.Control` unconditionally blocking link-local/IMDS (`169.254.0.0/16`, `fe80::/10`, `fd00:ec2::254`, `100.100.100.200`), NAT64/6to4/Teredo/zoned-IPv6/multicast/unspecified/broadcast and cloud metadata hostnames while permitting RFC1918/ULA (Vault ClusterIP / AWS PrivateLink) and gating loopback strictly on `CONTROLHUB_KMS_ALLOW_LOOPBACK=on`.
- Enforces `5s` per-RPC timeout, `64 KiB` response cap, sanitized errors (zero echoed tokens or raw HTTP bodies), and a bounded LRU/TTL unwrap cache (`maxEntries = 256`, default `60s`, range `0s..300s`, singleflight deduplication with per-waiter copies, and `clear(dek)` on eviction/expiry/`Close`). `GenerateDataKey`/`Wrap` is never cached.

### ADR-6: 7-Table Vault Rewrap Completeness & Lock-Free External KMS Rewrap
- Closes the `user_mfa_totp` and `alert_integrations` rewrap gap so all **7 Vault-sealed secret tables** (`query_credential_secrets`, `governance_webhooks`, `user_mfa_totp`, `alert_integrations`, `runbook_targets`, `im_callback_configs`, `ci_integrations`) are covered by both `controlhub vault rewrap` and fresh global admin `POST /admin/security/vault/rewrap`.
- All 7 rewrap repositories read candidates without `FOR UPDATE`, compute new envelopes outside any database transaction, and commit via optimistic Compare-And-Swap (`WHERE id = ? AND <ct> = ?`), preventing InnoDB row-lock contention during external KMS RPCs.
- Exposes `GET /admin/security/kms-status`, `POST /admin/security/kms-test` (ephemeral self-test with `security.kms.self_test` audit), upgrades `doctor` Check #4 across all 7 tables, and adds Check #10 (`kms_provider` in `internal/opscli/doctor_kms.go`).

### ADR-7: Full `v1.2–v1.5` Zero-DB-Scrape Prometheus Metrics & Cardinality Contract
- `GET /metrics` executes **zero SQL queries**. `internal/metrics/metrics_ops.go` pre-seeds **12 closed-enum operational metric families** (`controlhub_alert_intake_total`, `controlhub_incidents_total`, `controlhub_escalations_total`, `controlhub_outbox_events_total`, `controlhub_changes_total`, `controlhub_runbook_executions_total`, `controlhub_im_callbacks_total`, `controlhub_ci_webhooks_total`, `controlhub_discovery_runs_total`, `controlhub_kms_operations_total`, `controlhub_kms_operation_duration_seconds`, and `controlhub_compliance_exports_total`) wired through `internal/serverboot/serverboot_metrics.go`.
- Unbounded identifier labels (`resource_id`, `user_id`, `team_id`, `environment_id`, `key_id`, `incident_key`, `change_key`, `integration_key`, `callback_key`, `error_message`) are strictly forbidden and enforced by CI tests. In-memory KMS unwrap cache hits increment `controlhub_kms_operations_total{...,result="cache_hit"}` without diluting `controlhub_kms_operation_duration_seconds` backend P95 latency.

### ADR-8: Expanded `deploy/observability/` Alerts, Grafana Dashboard & Parity Gates
- Expands `deploy/observability/prometheus-alerts.yaml` to **6 rule groups / 20 alert rules** (`controlhub.availability`, `controlhub.database`, `controlhub.governance` including `ControlHubComplianceExportFailures`, `controlhub.sre_pipeline`, `controlhub.integrations`, `controlhub.kms`).
- Upgrades `deploy/observability/grafana-dashboard.json` (`uid: controlhub-ops`, `version: 2`) to **23 visualization panels across 5 collapsible rows**.
- `internal/opscli/observability_artifacts_test.go` validates YAML/JSON syntax, live `metrics.Registry.WritePrometheus()` metric-name parity, PromQL selector + `by (...)` label-key parity, balanced delimiters, valid severities/durations/annotations, unique Grafana panel IDs, valid grid coordinates, and forbidden high-cardinality label guards.

### ADR-9: Helm Chart `v1.5.0` External KMS Support (Zero Secret Leakage in Values)
- Exposes non-secret `kms:` configuration in `charts/controlhub/values.yaml` & `templates/deployment.yaml` (`provider: env`, `legacyProvider`, `keyId`, `legacyKeyId`, `unwrapCacheTtl`, `caFile`, `clientCertFile`, `clientKeyFile`, `allowLoopback: false`, `vault`, `aws`, `http`) and bumps `Chart.yaml` to `1.5.0`.
- All KMS credentials (`CONTROLHUB_KMS_VAULT_TOKEN`, `CONTROLHUB_KMS_AWS_*`, `CONTROLHUB_KMS_HTTP_TOKEN`) and insecure-HTTP flags are strictly prohibited from Helm values/templates and enforced in `TestHelmChartArtifactsValidAndSecure`.

### ADR-10: OpenAPI 3.1 Contract & Controlled Error Code Hygiene
- Bumps `internal/openapi/openapi.yaml` `info.version` to `1.5.0` (aligned atomically with Helm `Chart.yaml`, `agentbridge.BridgeVersion`, webhook user-agent, and collector user-agents) and documents only minimal closed error codes (`compliance_export_too_large` `413`, `kms_unavailable` `503`) alongside full `operatoraccess.RouterAdmin` and `TestMachineRouteScopeMatrix` coverage.

### ADR-11: Frontend Console Alignment (`/settings/compliance` & `/settings/security`)
- Reserves admin-only `/settings/compliance` (SOC2/ISO27001 posture control matrix with honest `pass|warn|fail|insufficient_data` badges, Evidence Pack generator with 90d/artifact bounds, binary `.zip` download with SHA-256 verification display, and export ledger history) and the KMS Status & 7-Table Vault Rewrap panel inside `/settings/security` for the Frontend Console wave (`C-W3`).

---

## Consequences

- `go.mod` / `go.sum` add **zero** external KMS, cloud, or Prometheus SDK modules, keeping single-binary size, build speed, and supply-chain exposure minimal.
- Every secret across all 7 Vault-sealed tables supports zero-downtime key rotation and bidirectional `env <-> external KMS` migration without InnoDB lock-wait storms or schema changes.
- Operators gain full end-to-end observability across all `v1.2–v1.5` subsystems and cryptographic compliance evidence packs with automated CI parity checks preventing metric or alert drift.
