# ADR: v1.4.0 Wave 2 — Zero-Trust IM Interactive Approvals, CI/CD Automated Receipts & Pure-Go Cloud Discovery

- **Date**: 2026-12-11
- **Status**: Accepted
- **Issues**: `Fanduzi/ControlHub-Backend#365` (parent roadmap `#360`)
- **Migration**: `migrations/00058_im_callbacks_ci_receipts_and_cloud_discovery.sql`

---

## Context

ControlHub `v1.4.0` Wave 2 extends operational governance across three external integration planes:

1. Enterprise IM interactive approval callbacks (Slack, Feishu/Lark, WeCom, DingTalk) paired with outbound interactive cards.
2. Automated CI/CD deployment receipts and linked change lifecycle transitions (GitHub Actions, GitLab CI, ArgoCD, Generic CI).
3. Read-only multi-cloud CMDB asset discovery (`controlhub collect cloud`) for AWS, Aliyun, and TencentCloud without bloating the binary or supply chain with massive vendor SDK dependency trees.

Each surface crosses an external trust boundary and introduces high-severity attack vectors if naively implemented: actor/tenant spoofing, callback replay, production MFA bypass via chat buttons, CI pipeline self-approval or freeze bypass, vault key-rotation drift, and cloud SDK supply-chain or IMDS SSRF exposure.

---

## Decisions (ADR-6 through ADR-10)

### ADR-6: Zero-Trust IM Identity Binding & Cross-Tenant Isolation
- External IM callbacks **never** carry a ControlHub JWT and **never** allow user self-binding.
- Actors are resolved exclusively through administrator-verified rows in `user_im_identities` matching the exact 3-tuple `(provider, external_tenant_id, external_user_id)` where `external_tenant_id == im_callback_configs.expected_tenant_id` (Slack `team_id`, Feishu `tenant_key`, WeCom `CorpID`, DingTalk `corpId`).
- Inbound `POST /api/v1/im-callbacks/{callbackKey}` verifies provider cryptographic signatures on exact raw request bytes within a `±300s` replay window BEFORE trusting any payload field, rejects compressed request bodies (`415`), enforces a `256 KiB` body cap (`413`), applies shared MySQL IPv6 `/64` rate limiting (`429`), collapses all unknown/disabled/signature/tenant failures to uniform `401`, and atomically deduplicates replay nonces via `im_callback_nonces` (`409 callback_replayed`, pruned in `internal/outbox/pruner.go`).
- On every callback, ControlHub reloads live `users` state (`is_active = 1`, `role != viewer`, `!RequiresMFAEnrollment()`, live `AccessScope`) and enforces two-person separation (`approver.ID != requesterID`). Audit events record `channel: "im_callback"`, `im.provider`, `im.callbackConfigId`, and a truncated SHA-256 hash of the external user ID.

### ADR-7: Hard Non-Production IM Approval Boundary
- Interactive Approve/Reject callbacks are **strictly limited to `staging`, `development`, and `test`** environments:
  - `change_request`: requires non-NULL `scope_environment_id` in `('staging','development','test')` AND `risk_level IN ('low','medium')`.
  - `runbook_execution`: requires non-NULL `scope_environment_id` in `('staging','development','test')` AND (when `target_id IS NOT NULL`) non-NULL `runbook_targets.scope_environment_id` in `('staging','development','test')` with matching `target_version`.
  - `query_access_request`: requires admin approver, active non-archived target resource in `('staging','development','test')` within live `AccessScope`, and `kind == 'target_access'`.
- **Hard Refusal (`403 im_callback_production_forbidden`)**: ANY `production` environment, ANY global (`NULL`) environment, ANY `high`/`critical` change request, ANY `export_exception`, ANY freeze override, and ANY execution dispatch (`start`, `execute`, `promote`).
- Outbound `change.submitted` and `runbook.approval_requested` outbox events carry server-computed `environmentTier` and `imApprovalEligible`. `internal/webhook/format_interactive.go` renders interactive Approve/Reject buttons ONLY when `imApprovalEligible == true` (and re-verifies non-prod tier + low/medium risk); production, global, and high/critical items render Console deep-link-only informational cards requiring human + MFA review.

### ADR-8: Zero-Self-Approval CI/CD Deployment & Change Receipts
- Public `POST /api/v1/ci-webhooks/{integrationKey}` enforces provider-specific constant-time authentication (`X-Hub-Signature-256` for `github_actions`, `X-Gitlab-Token` for `gitlab_ci`, `Authorization: Bearer chci_...` or `X-ControlHub-Timestamp`+`X-ControlHub-Signature-256` for `argocd`/`generic`), no-gzip (`415`), `256 KiB` cap (`413`), IPv6 `/64` shared rate limiting (`429`), and uniform `401`.
- Payloads correlate strictly to a unique active `resource_type = 'service'` CI within `ci_integrations.allowed_environment_id` (`422 ci_correlation_failed` on ambiguity or out-of-bounds).
- `service_deployments` supports a 3-way exclusive-or actor constraint (`actor_user_id`, `actor_machine_principal_id`, `actor_ci_integration_id`) and generalized HTTPS `source_url` up to `VARCHAR(512)` (no HTTP, credentials, query/fragment, path traversal, or IP literals, plus optional `allowed_source_url_prefix`).
- Linked `change_requests` transitions advance **strictly** along `approved -> executing` or `approved|executing -> completed|failed|rolled_back` after verifying under `FOR UPDATE`: exact `(resource_id, scope_environment_id)` match (`409 change_scope_mismatch`), intact `spec_sha256` (`409 change_spec_changed`), unexpired approval (`409 change_approval_expired`), and ZERO active blocking change freezes under `FOR SHARE` (`409 change_freeze_active`). CI/CD can **never** approve `draft`/`pending_approval` changes and can **never** override a change freeze.
- Optional failed production deploy auto-incidents (`auto_create_incident_on_failure = 1`) lock the service CI row, deduplicate open incidents by deterministic `group_key_sha256`, and emit strictly sanitized `incident.triggered` outbox payloads (zero raw CI logs).

### ADR-9: Vault Keyring Rewrap Completeness
- Both `im_callback_configs` (`signing_secret_key_id`, `verification_token_key_id`) and `ci_integrations` (`secret_key_id`) seal secrets with domain-separated GCM AADs (`im-callback-signing:<key>`, `im-callback-verification:<key>`, `ci-integration-secret:<key>`).
- Both tables expose fresh-admin HTTP rewrap endpoints (`POST /admin/im-callbacks/rewrap`, `POST /admin/ci-integrations/rewrap`) and are wired into `opscli.RunVaultRewrap` (`controlhub vault rewrap`) alongside `query_credential_secrets`, `runbook_targets`, and `governance_webhooks`, emitting counts-only audit events.

### ADR-10: Pure-Go Read-Only Cloud Discovery (Zero-SDK & `[W2-P0-2]` Parity)
- `controlhub collect cloud` adds **zero** external cloud SDK dependencies to `go.mod`. AWS SigV4, Aliyun ACS3-HMAC-SHA256, and TencentCloud TC3-HMAC-SHA256 signers are implemented purely using Go stdlib and verified against canonical test vectors.
- A hardcoded read-only action allowlist (`IsAllowedCloudAction`) executes before signing or sending any HTTP request, rejecting any mutating or unrecognized action.
- The isolated cloud HTTP client enforces HTTPS-only, TLS 1.2+, `NoProxy`, no-redirect (`http.ErrUseLastResponse`), `10 MiB` body cap, `20`-page cap, and dial-time SSRF protection blocking loopback, link-local IMDS (`169.254.169.254`, `fd00:ec2::254`, `100.100.100.200`), NAT64, and private/CGNAT networks. Cloud credentials are read strictly from environment variables and never logged or serialized into CMDB rows.
- Load balancers with concrete static VIPs map to `virtual_ip` (`ipAddress`); DNS-only LBs (such as AWS ALB/NLB) map to `domain_name` (`fqdn`), strictly complying with `validateProfileFields`.
- Any `--services` subset, partial warning, pagination truncation, or `>500`-CI batch cap marks `collectorScanResult = incomplete` so untouched peer CIs are never marked missing; `discovery_runs.source` classifies cloud ingestion batches as `'cloud'`.

---

## Consequences

- `go.mod` remains completely free of heavy cloud vendor SDKs, preserving fast builds, minimal binary size, and a narrow supply-chain surface.
- Production approvals and freeze overrides remain strictly bound to authenticated human ControlHub Console sessions with live MFA enforcement.
- Operators gain full zero-downtime key rotation across all five Vault-sealed secret tables via a single `controlhub vault rewrap` command.
