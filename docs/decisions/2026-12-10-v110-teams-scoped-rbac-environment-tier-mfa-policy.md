# ADR: ControlHub v1.1.0 — Canonical Environment Tier, Multi-Team Scoped RBAC, Admin-Enforced MFA Policy, and Hardened WeCom Webhooks

- **Date**: 2026-12-10
- **Status**: Accepted
- **Issue**: `Fanduzi/ControlHub-Backend#339`

## Context

Prior to `v1.1.0`:
1. Production vs. non-production classification was inferred ad-hoc from environment slugs/names across multiple services (query target access, personal tokens, workbook engine policies), creating drift risk if an operator renamed or created custom production environments.
2. Every non-admin operator (`editor` or `viewer`) had workspace-wide read visibility across all environments and owners, with no team structure or fail-closed resource scoping.
3. TOTP MFA was strictly self-service opt-in; administrators had no workspace-wide policy to require MFA for admins, production query execution, or all users without risking self-lockout.
4. Outbound governance webhooks supported `controlhub`, `slack`, `feishu`, and `dingtalk`, but lacked Enterprise WeCom (`wecom`), stored full webhook URLs (including embedded secret tokens such as `?key=...` / `?access_token=...`) in plaintext, and treated HTTP 200 responses with nonzero IM API `errcode`/`code` payloads as successful deliveries.

## Decisions

### 1. Canonical `environments.tier` Single Source of Truth
- Migration `00052_teams_scoped_rbac_and_mfa_policy.sql` adds `environments.tier ENUM('production','staging','development','test') NOT NULL DEFAULT 'production'`.
- Existing rows are backfilled conservatively: only explicit staging/dev/test slugs or names map to non-production tiers; all unknown or custom environments default to `'production'` (fail-closed).
- `model.Environment.EffectiveTier()` and `model.Environment.IsProduction()` serve as the single canonical predicate across SQL target approval checks, workbook engine environment policies, personal token restrictions, and MFA production-access enforcement.

### 2. Unified Ownership Spine (`teams` <-> `owners`) & Fail-Closed Scoped RBAC
- `teams` carries an immutable lowercase `slug` (`^[a-z0-9][a-z0-9-]{0,63}$`), optional 1:1 `owner_id` (`UNIQUE`, `ON DELETE RESTRICT`), `archived_at DATETIME(6)` soft-delete (preserving referential integrity for future v1.2 incidents and schedules), and `version`.
- `team_members` records `(team_id, user_id)` with `role ENUM('lead','member')` and `source ENUM('manual','oidc')`.
  - **`lead` is explicitly non-privileged metadata** in v1.1 (an organizational / future v1.2 escalation marker); it grants no additional authorization beyond the team's `team_scopes` and the user's workspace role.
  - Optional OIDC group-to-team sync (`CONTROLHUB_OIDC_TEAM_GROUPS_MAP`) mutates and deletes **only** `source='oidc'` rows, leaving `source='manual'` assignments untouched.
- `team_scopes` stores `(team_id, environment_id, owner_id)` with generated deduplication keys (`env_key`, `owner_key`) and `CHECK (environment_id IS NOT NULL OR owner_id IS NOT NULL)`.
  - **Evaluation semantics**: within one row `(environment AND owner)`; across rows and across a user's active (non-archived) teams, `OR`.
- `users.access_mode ENUM('global','scoped') NOT NULL DEFAULT 'global'` preserves 100% backward compatibility for existing accounts while enforcing a **strict fail-closed invariant**:
  - A non-admin user with `access_mode='scoped'` and zero active `team_scopes` sees **zero resources** — it never widens back to global visibility.
  - Administrators are always unrestricted (`accessMode='scoped'` is rejected for admin accounts).
- **Live `AccessScope` seam (zero revocation lag)**:
  - `AccessScope` is resolved live from MySQL in all four authentication entry points (`requireAuthenticatedActor`, `requireFreshQueryActor`, `requireUserOrMachineCredential`, `requireUserOrPersonalCredential`), never from the RCU read-model snapshot.
  - Personal machine tokens inherit their owner's live `AccessScope`; service machine principals remain unrestricted.
  - Team/scope edits do not bump `authorization_version`, avoiding unnecessary invalidation of active sessions and personal tokens while taking effect immediately on the next request.
  - Out-of-scope list queries apply the scope predicate in SQL before `COUNT(*)` and `LIMIT` (bypassing RCU/list/overview caches), direct ID reads return `404` without disclosing existence, `TopologyService` replaces out-of-scope neighbors with redacted stubs (`{id, resourceType, restricted: true}`) and halts BFS expansion, and all five query engines plus explain/schema/saved-statements/active-query-kill and shared investigations re-verify viewer `AccessScope`.

### 3. Admin-Enforced MFA Policy (`security_policies`) & Local-Password Scope (M5)
- Singleton table `security_policies` (`id = 1`, seeded `(1, 0, 0, 0)`) stores `require_mfa_for_admins`, `require_mfa_for_production_access`, and `require_mfa_for_all_users`.
- **Anti-lockout (M1)**:
  - `PUT /admin/security-policy` rejects enabling `requireMfaForAdmins` or `requireMfaForAllUsers` with `409 actor_mfa_enrollment_required` if the calling admin is not enrolled in TOTP.
  - Break-glass CLI `controlhub security-policy reset` resets all three flags to `false` with an atomic CLI-attributed audit event.
  - `controlhub doctor` includes check #9 (`security_policy`) warning when `require_mfa_for_admins` is enabled with `0` enrolled active administrators.
- **Per-request enforcement without breaking login**:
  - `/auth/login` is never blocked by policy so operators can authenticate and complete TOTP enrollment.
  - Non-compliant authenticated operators receive `403 mfa_enrollment_required` on protected routes except explicit `allowMFAPending` endpoints (`/security-policy/me`, `/me/mfa/totp`, `/me/mfa/totp/enroll`, `/me/mfa/totp/verify`, `/me/password`, `/me/sessions/revoke-all`).
  - `/me/mfa/totp/disable` returns `409 mfa_required_by_policy` while policy requires MFA for the caller.
  - Personal machine token creation (`403 mfa_enrollment_required`) and personal machine token authentication (`401 machine_credential_revoked`) fail closed while the token owner is non-compliant.
  - `requireMfaForProductionAccess` enforces `403 mfa_enrollment_required` at the governed query and explain chokepoints whenever the target's canonical `Environment.IsProduction()` is true.
- **Explicit OIDC Scope Limitation (M5)**:
  - `require_mfa_*` policy flags apply to local password logins and operator TOTP enrollment compliance (`appliesToLocalPasswordLogins: true` is published on both `GET /security-policy/me` and `GET /admin/security-policy`).
  - Verifying upstream OIDC IdP `amr`/`acr` authentication context claims is intentionally deferred to a dedicated follow-up issue so deployments do not falsely assume IdP-side MFA enforcement.

### 4. Hardened WeCom Webhooks, Secret URL Encryption, and Event Allowlist
- Added `payloadFormat: "wecom"` using WeCom `markdown.content`, escaping markdown metacharacters (`` ` [ ] < > ``), truncating summary lines by UTF-8 rune, capping `markdown.content` at 4,096 UTF-8 bytes, enforcing a per-target 20 msg/min token bucket, and pinning host/path to `https://qyapi.weixin.qq.com/cgi-bin/webhook/send` (unless `CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on` in non-production).
- Webhook URLs are encrypted at rest into `governance_webhooks.url_ciphertext` (using the webhook AES-256-GCM cipher); `governance_webhooks.url`, API responses, audit events, and logs retain only query-redacted URLs (e.g. `?key=****abcd`). Legacy rows with `url_ciphertext IS NULL` fall back cleanly to `url`.
- HTTP 2xx responses for `wecom`, `dingtalk`, and `feishu` parse up to 4 KiB of response JSON; nonzero `errcode`/`code` values mark deliveries `failed` with `wecom_errcode_<n>` / `dingtalk_errcode_<n>` / `feishu_errcode_<n>`.
- `POST /admin/webhooks/{id}/deliveries/{deliveryId}/replay` rejects with `409 webhook_format_changed` if the webhook's current `payloadFormat` differs from the recorded delivery's `payload_format`.
- Added `security_policy.updated`, `team.membership_changed`, and `workbook_engine.updated` to the closed non-secret governance webhook allowlist (emitting IDs and enums only — never emails, `config_json`, or `credential_ref`).

## Consequences
- Existing `v1.0.0` deployments upgrade seamlessly: existing users default to `access_mode='global'`, MFA policy flags default to `false`, and existing webhooks with `url_ciphertext IS NULL` continue delivering without re-entry.
- Scoped operators bypass RCU list/overview caches so scope changes take effect immediately at the cost of a live indexed SQL predicate for scoped requests; global operators retain full RCU performance.
