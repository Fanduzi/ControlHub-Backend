# ADR: Governed Asynchronous Data Export Tickets (`v1.12.0`)

- **Status:** Accepted
- **Date:** 2026-12-16
- **Scope:** ControlHub Backend & Frontend (`v1.12.0`)

## Context

Read-only Query Workbench execution caps interactive results at 100–500 rows / 1 MiB. Operators routinely need bounded, audited, larger CSV or NDJSON extracts (up to 10,000 rows in production and 50,000 rows in non-production) across MySQL/Percona/MariaDB, TiDB, and PostgreSQL without bypassing column disclosure policies, writing raw business rows into audit logs, or requiring Kubernetes or external object storage.

## Decisions

1. **Container-Safe HA Encrypted Ephemeral Storage (`data_export_artifacts`)**:
   - ControlHub runs `read_only: true` across multi-replica deployments sharing MySQL 8.0 and `credvault.Keyring`.
   - Finished export ZIP archives (deterministic `export.csv` or `export.ndjson` + `manifest.json`) are streamed through inline deflate compression under a hard `12 MiB` archive ceiling and a `4 MiB` per-cell ceiling (oversized outputs fail closed asynchronously on the ticket as `status=failed`, `errorCode=data_export_too_large` with zero artifact persisted — values are never silently truncated), sealed without base64 inflation via `credvault.Keyring.EncryptBytesContext` (`CHB1` local AES-256-GCM or `CHBE` external KMS DEK wrapping) with AAD bound to `data_export_artifact:<exportId>:<artifactSha256>`, and stored in `data_export_artifacts` (`MEDIUMBLOB`).
   - Ciphertext rows are hard-deleted immediately in the same transaction when `download_count >= max_downloads` (`consumed`), upon `revoke`, or during periodic `expires_at <= now` expiry sweeps. Ephemeral export rows are intentionally excluded from persistent credential `vault rewrap` / `kms-status` sweeps because legacy keys remain decryptable across the <= 72h TTL window.

2. **Two-Person Governance, Anti-TOCTOU Pinning & Production Step-Up TOTP**:
   - Submission (`POST /data-exports`) requires a fresh non-viewer human operator session (machine credentials are rejected) and synchronously runs SQL guard + live disclosure preflight so blocked columns fail fast (`403 query_result_disclosure_blocked`).
   - Approval (`POST /data-exports/{id}/approve`) requires a fresh `admin` distinct from the requester (`403 data_export_self_approval_forbidden`), exact `expectedSpecSha256` match (`409 data_export_conflict`), and single-use Step-Up TOTP on production targets (`403 data_export_step_up_required` / `401 invalid_mfa_code`) checked only after non-locking preflight passes.
   - Download (`GET /data-exports/{id}/download`) is strictly requester-only (admins cannot download another requester's business data) and verifies decryption + SHA-256 integrity before consuming download quota.

3. **Multi-Engine Read-Only Execution & Live Disclosure Re-Verification**:
   - Built-in HA `DataExportWorker` claims approved tickets via `FOR UPDATE SKIP LOCKED` with per-target serialization (`max 1` running export per `target_resource_id`), re-runs live credential binding, SQL guard (`QueryGuard.GuardExportSelect` for MySQL/TiDB; `pgsql.GuardPG` + `PGBind` + `pgsql.RewriteFromGuardCapped` + `verifyPGPositions` for PostgreSQL), and live fail-closed disclosure policy resolution before emitting row 0.
   - `raw_copy_allowed` columns export verbatim (CSV cells pass through `NeutralizeCSVFormula`); `masked_no_copy` non-NULL cells export as `"[MASKED]"` (preserving SQL `NULL`); any unconfigured or `blocked` column fails closed.

## Consequences

- Zero new Go or npm dependencies, zero extra infrastructure beyond ControlHub's existing MySQL control plane, and deterministic byte-bounded memory usage on multi-replica containers.
- Schema advances cleanly from `65` to `66` with zero seed rows and guarded downgrade `guard_v112_down()`.
