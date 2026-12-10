# Upgrading & Operations Recovery Guide

This document defines ControlHub's `v1.x` General Availability (GA) compatibility policy, zero-downtime rolling upgrade procedure (`v0.8.0 -> v0.9.0 -> v1.0.0 -> v1.1.0`), and break-glass operator recovery runbooks.

## 1. GA Compatibility Policy (`v1.x`)

Starting with `v1.0.0`, ControlHub adheres strictly to [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html):

- **Patch releases (`1.x.Z`)**: Bug fixes, security hardening, and dependency updates with zero breaking API, CLI, Helm value, or schema changes.
- **Minor releases (`1.Y.0`)**: Backward-compatible API endpoints, optional request/response fields, additive CLI flags/subcommands, and strictly additive MySQL schema migrations.
- **Major releases (`2.0.0`)**: Reserved for breaking OpenAPI contract removals, incompatible configuration changes, or non-additive schema transitions.

### OpenAPI & Console BFF Backward Compatibility

- Existing HTTP routes, required request fields, response fields, and closed `ErrorResponse.error` codes in `internal/openapi/openapi.yaml` remain backward-compatible across the `1.x` series.
- New features ship via additive endpoints, optional fields (nullable or omitted when unset), or opt-in environment gates (`CONTROLHUB_*`).
- Production single binaries embed the matching Vite + React 19 Console SPA (`-tags console_embed`) verified against the pinned backend tree SHA at release time, eliminating frontend/backend skew.

### Additive SQL Migrations & Safe `migrate down-one` Bounds

- **Explicit migrations only**: ControlHub **never** runs schema migrations automatically on server startup. Operators apply migrations explicitly with `controlhub migrate up` (or the pre-upgrade Helm hook Job in `charts/controlhub`).
- **Additive forward evolution**: Minor `1.x` migrations add new tables, nullable/defaulted columns, or non-blocking indexes so running `N-1` replicas continue serving traffic cleanly while the schema advances to `N` during a rolling upgrade.
- **Safe `migrate down-one` bounds**:
  - Purely additive migrations (such as `00049_ha_active_queries_and_user_mfa.sql`, `00050_mfa_recovery_codes_and_login_rate_limits.sql`, `00051_workbook_engine_configs.sql`, and `00052_teams_scoped_rbac_and_mfa_policy.sql`) drop only their newly introduced tables/columns and leave all earlier tables (`users`, `query_credential_secrets`, `audit_events`, `governance_webhooks`, `user_mfa_totp`, `active_query_leases`) untouched.
  - Rollback drops data written exclusively to the rolled-back release's new tables/columns (for example, rolling back `00052 -> 00050` drops `teams`, `team_members`, `team_scopes`, `security_policies`, `environments.tier`, `users.access_mode`, `governance_webhooks.url_ciphertext`, and `workbook_engine_configs`). Always roll application pods back to `N-1` **before** running `controlhub migrate down-one`.
  - Migrations carrying destructive-rollback safety guards (SQLSTATE `45000` procedures on earlier historical migrations) intentionally refuse rollback while newer-format records exist; reconcile or restore from a pre-upgrade snapshot instead of forcing schema changes.

---

## 2. Zero-Downtime Rolling Upgrade Runbook (`v1.0.0 -> v1.1.0`)

ControlHub supports direct sequential schema upgrades across versions (`v0.8.0` `00048` -> `v0.9.0` `00049` -> `v1.0.0` `00050` -> `v1.1.0` `00051` + `00052`), verified against real MySQL 8.0 in `TestCrossVersionUpgrade_V080_To_V090_To_V100_AndRollback` (extended through `00052` upgrade, `doctor --json`, `52 -> 50` rollback, and `50 -> 52` re-upgrade).

### What Changes in `v1.1.0` (`00051` & `00052`)

- **Managed Workbook Engine Configs (`00051`)**:
  - Adds `workbook_engine_configs` for DB-managed ClickHouse, Redis, and MongoDB workbook targets.
  - **Delete vs. Disable Trust Semantics**: Setting `enabled: false` on a DB-managed row **overrides and blocks** any matching legacy file-based approval (`CONTROLHUB_*_WORKSHEET_FILE` / `CONTROLHUB_CLICKHOUSE_PREVIEW_FILE`), and any database lookup error fails closed. Deleting a DB-managed row (`DELETE /admin/workbook-engines/{resourceId}`) removes the DB override and falls back to file-based configuration if one is mounted; to permanently disable a target while keeping a legacy file mounted, keep the row with `enabled: false`.
- **Canonical `environments.tier` (`00052`)**:
  - Adds `environments.tier ENUM('production','staging','development','test') NOT NULL DEFAULT 'production'`.
  - Existing rows with explicit `staging`/`stage`, `dev`/`development`, or `test`/`testing`/`qa` slugs or names are backfilled to `staging`/`development`/`test`; all other rows — including custom non-production environments such as `uat`, `sandbox`, or `preprod` — default fail-closed to `tier='production'`. After upgrading, verify `GET /environments` and explicitly update `environments.tier` for any custom non-production slugs that should remain non-production.
- **Backward-Compatible `users.access_mode` (`00052`)**:
  - Adds `users.access_mode ENUM('global','scoped') NOT NULL DEFAULT 'global'`. Existing users default to `global`, preserving pre-upgrade visibility. Switching a non-admin user to `scoped` is fail-closed: until assigned to an active team with at least one `team_scopes` row, that user sees zero resources.
- **Admin-Enforced MFA Policy (`00052`)**:
  - Adds singleton `security_policies` seeded `(1, 0, 0, 0)` (all enforcement flags off by default). Flags apply to local password logins and operator TOTP enrollment compliance (`appliesToLocalPasswordLogins: true`; OIDC `amr`/`acr` enforcement is tracked separately).
  - `controlhub doctor` now runs 9 read-only checks including `security_policy` (warns if `require_mfa_for_admins=true` with `0` enrolled active admins).
- **Encrypted Webhook URLs (`00052`)**:
  - Adds `governance_webhooks.url_ciphertext`. Newly created/updated webhooks store encrypted URLs in `url_ciphertext` and query/path-redacted URLs in `url`. Pre-`00052` rows with `url_ciphertext IS NULL` continue delivering via backward-compatible fallback until updated.
  - **Downgrade note (`00052 -> 00050`)**: Rolling back migration `00052` drops `governance_webhooks.url_ciphertext`, leaving only the redacted `url` column for webhooks created or updated after `00052`. Back up your webhook destinations or re-register those webhooks after downgrading.

### Step 1: Verify Release Artifacts Before Rollout

```bash
# Verify GHCR container image SLSA provenance, SPDX SBOM, and keyless Cosign signature
gh attestation verify oci://ghcr.io/fanduzi/controlhub:v1.1.0 --repo Fanduzi/ControlHub-Backend
gh attestation verify oci://ghcr.io/fanduzi/controlhub:v1.1.0 \
  --repo Fanduzi/ControlHub-Backend \
  --predicate-type https://spdx.dev/Document/v2.3
cosign verify ghcr.io/fanduzi/controlhub:v1.1.0 \
  --certificate-identity-regexp='^https://github\.com/Fanduzi/ControlHub-Backend/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer='https://token.actions.githubusercontent.com'

# Verify OCI Helm chart SLSA provenance
gh attestation verify oci://ghcr.io/fanduzi/charts/controlhub:1.1.0 --repo Fanduzi/ControlHub-Backend
```

### Step 2: Back Up the ControlHub Metadata MySQL Database

Take a consistent snapshot or logical backup (`mysqldump --single-transaction --routines --triggers`) of the ControlHub metadata database before applying migrations.

### Step 3: Run Read-Only Preflight Diagnostics (`controlhub doctor`)

Run the new binary's strictly read-only `doctor` command against the live environment before touching the database. It checks `jwt_secret`, `database`, `schema`, `credential_vault`, `console_bff`, `ha_readiness`, and `workbook_engines` without mutating any state or printing secret values:

```bash
# Human-readable report (or --json for CI/automation)
controlhub doctor
controlhub doctor --json
```

Before migrating from `v1.0.0`, `doctor` will report `schema` as `FAIL` (`applied=50 expected=52`) until `00051` and `00052` are applied. Fix any non-schema configuration errors (e.g., `jwt_secret`, `credential_vault`, `console_bff`) before proceeding.

> **Multi-replica HA note:** Set a unique `CONTROLHUB_REPLICA_ID` per pod/instance (the Helm chart injects the pod name automatically when configured, or falls back to an ephemeral replica ID with a `WARN` in `doctor`).

### Step 4: Apply Explicit Schema Migrations

Inspect pending migrations and apply them while existing `v0.8.0` / `v0.9.0` replicas remain online:

```bash
controlhub migrate status
controlhub migrate up
```

- `00049` adds `active_query_leases` and `user_mfa_totp` (used for HA cross-replica active query visibility/kill and optional TOTP MFA).
- `00050` adds `user_mfa_recovery_codes` and `auth_login_rate_limits` (used for one-time MFA recovery codes and multi-replica shared login rate limiting).
- `00051` adds `workbook_engine_configs` (DB-managed ClickHouse, Redis, and MongoDB workbook configurations).
- `00052` adds `environments.tier`, `teams`, `team_members`, `team_scopes`, `users.access_mode`, `security_policies`, and `governance_webhooks.url_ciphertext`.

All prior tables and encrypted ciphertexts (`users`, `query_credential_secrets`, `audit_events`, `governance_webhooks`, `user_mfa_totp`, `user_mfa_recovery_codes`, `active_query_leases`) remain untouched.

### Step 5: Roll Out `v1.1.0` Application Replicas

#### Kubernetes (OCI Helm Chart — Recommended)

The default `migrationJob.enabled=true` runs `/controlhub migrate up` as a `pre-upgrade` hook Job automatically before the `Deployment` performs a rolling update (`PodDisruptionBudget` keeps `minAvailable: 1`, `terminationGracePeriodSeconds: 35` drains in-flight governed queries):

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.1.0 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com
```

#### Docker Compose / Single Binary

Update the image tag to `ghcr.io/fanduzi/controlhub:v1.1.0` (or replace the `controlhub` binary), restart replicas one by one, and wait for readiness on each node.

### Step 6: Verify Post-Upgrade Health

1. Confirm `GET /readyz` returns `200 OK` with `"status": "ready"` and matching `schemaVersion: 52` / `expectedSchemaVersion: 52`.
2. Re-run `controlhub doctor` (or `controlhub doctor --json`) and verify exit code `0` with `schema`, `ha_readiness`, and `security_policy` reporting `OK`.
3. If `credential_vault` reports a `WARN` for secrets sealed under legacy encryption keys, schedule a zero-downtime `controlhub vault rewrap` (see Section 3).

### Application Rollback Procedure

1. Roll the `Deployment` / binary back to `v1.0.0` (`helm rollback controlhub <revision>`).
2. Because `00051` and `00052` are strictly additive, `v1.0.0` operates safely against schema version `52` without needing an immediate schema downgrade (`GET /readyz` on `v1.0.0` checks schema head explicitly—verify via `controlhub doctor` on the target binary).
3. Only if you must strictly revert schema `52 -> 50` after all `v1.1.0` pods have stopped, run `controlhub migrate down-one` twice (verified to drop only `00052` and `00051` objects while keeping all `v1.0.0` data intact).

---

## 3. Emergency Recovery Runbook

All recovery subcommands operate directly against `DATABASE_DSN` using the single `controlhub` binary, run in explicit bounded transactions, and never print secrets or DSNs.

### Break-Glass Operator MFA Reset (`controlhub reset-mfa`)

Use when an operator (including the last active administrator) loses both their TOTP authenticator device and all one-time recovery codes:

```bash
DATABASE_DSN="controlhub:...@tcp(mysql.internal:3306)/controlhub?parseTime=true&charset=utf8mb4" \
  controlhub reset-mfa --email=admin@example.com
```

You may also supply the target address via `RESET_MFA_EMAIL` instead of `--email`.

What `reset-mfa` does atomically in one transaction:
1. Deletes the operator's `user_mfa_totp` enrollment row.
2. Deletes all remaining `user_mfa_recovery_codes` rows for that operator.
3. Increments `users.authorization_version` to immediately revoke all active Bearer tokens and BFF sessions.
4. Inserts a non-secret CLI-attributed `user.mfa_reset` audit event (`actor_user_id = NULL`, `source = "cli"`).

After reset, the operator signs in with email + password (or OIDC SSO) and re-enrolls TOTP MFA under **Settings → Security**.

> For non-break-glass resets of another user, an authenticated administrator can use `POST /admin/users/{id}/reset-mfa` in the Console UI (self-reset via API is intentionally blocked with `403 self_action_forbidden`).

### Break-Glass Security Policy Reset (`controlhub security-policy reset`)

Use when workspace-wide MFA enforcement (`require_mfa_for_admins` or `require_mfa_for_all_users`) prevents administrators from reaching `/admin/security-policy` (for example, after an out-of-band MFA reset left zero enrolled active admins):

```bash
DATABASE_DSN="controlhub:...@tcp(mysql.internal:3306)/controlhub?parseTime=true&charset=utf8mb4" \
  controlhub security-policy reset
```

What `security-policy reset` does atomically in one transaction:
1. Resets `require_mfa_for_admins`, `require_mfa_for_production_access`, and `require_mfa_for_all_users` in `security_policies` (`id = 1`) to `0` (`false`).
2. Clears `updated_by_user_id` to `NULL` and updates `updated_at`.
3. Inserts a non-secret CLI-attributed `security_policy.updated` audit event (`actor_user_id = NULL`, `source = "cli"`).

After resetting, administrators can immediately access the Console, re-enroll TOTP MFA, and re-enable enforcement flags safely.

### Managed Credential Vault Key Rotation (`controlhub vault rewrap`)

When rotating `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`:

1. Set the new key as `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, assign a new `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID` (e.g., `k2`), and keep the old key in `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS` (e.g., `k1=<old-base64-key>`).
2. Roll ControlHub replicas with the updated keyring so both new and legacy ciphertexts decrypt seamlessly.
3. Run `controlhub vault rewrap` (or trigger `POST /admin/query-credential-secrets/rewrap` as an admin):
   ```bash
   controlhub vault rewrap
   ```
   All legacy-keyed rows in `query_credential_secrets` are re-encrypted under the primary key ID in one transaction and audited via a counts-only `query.credential.vault_rewrapped` event.
4. Run `controlhub doctor` to confirm `legacySealedSecretCount: 0` before retiring the legacy key from `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS`.

### Audit Retention Pruning (`controlhub audit prune`)

ControlHub never deletes `audit_events` rows automatically. To enforce an explicit retention window without long table locks:

```bash
# 1. Dry-run first to inspect eligible row count (default 90 days)
controlhub audit prune --before-days=90 --dry-run

# 2. Delete in bounded primary-key chunks (batch-size 1..10000, hard safety floor --before-days >= 7)
controlhub audit prune --before-days=90 --batch-size=1000
```

Export archival copies via `GET /audit-events/export?format=json|csv` before pruning if required by your compliance policy.
