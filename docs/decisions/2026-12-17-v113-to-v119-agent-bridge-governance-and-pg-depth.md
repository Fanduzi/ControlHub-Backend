# ADR: Agent Bridge 2.1 Ephemeral Isolation, Locked SQL Audit Policies, Temporary Reveal Boundary & Controlled `pg_repack` (`v1.13.0`–`v1.19.0`)

- **Status:** Accepted
- **Date:** 2026-12-17
- **Scope:** ControlHub Backend, `controlhub-agent-bridge` & `controlhub-ddl-runner` (`v1.13.0`–`v1.19.0`)

## Context

Across `v1.13.0`–`v1.19.0`, ControlHub expanded local BYOA AI integration (Pi Coding Agent + MCP + optional browser AI CORS relay), configurable per-environment SQL linting, temporary plaintext column disclosure overrides, non-production IM approval cards, and online PostgreSQL table reorganization (`pg_repack`). Each capability touched a high-consequence trust boundary—local developer profiles, server-side SSRF/credential surfaces, fail-closed SQL safety/PII controls, and destructive database maintenance—requiring explicit, non-negotiable invariants.

## Decisions

1. **Pi Ephemeral `--agent-dir` Isolation & Stateless SSRF-Guarded AI Proxy (`internal/agentbridge/pi_adapter.go`, `internal/service/ai_proxy_service.go`)**:
   - Every MCP-enabled `PiRPCAdapter` session runs inside a fresh `0700` `controlhub-pi-agent-*` `--agent-dir` deleted on session exit. `auth.json` prefers a symlink (falling back to a `0600` copy), while `settings.json`, `models.json`, and `keybindings.json` are always materialized as private `0600` copies—never symlinked—so Pi startup migrations cannot mutate the operator's real profile.
   - `stagePiSanitizedSettingsFile` strips top-level `packages`, `extensions`, `skills`, `prompts`, and `themes` from the staged `settings.json`, and `buildSpawnArgs` passes `--mode rpc --no-session --agent-dir <tmp> --no-extensions --extension builtin:mcp --no-skills --no-prompt-templates --no-themes` (plus `--no-builtin-tools` on ephemeral workspaces) so Pi never runs startup `npm install`/`git clone` or pollutes JSON-RPC stdout while retaining built-in `mcp.json` support. `mcp.json` (`0600`) writes only `${CONTROLHUB_BRIDGE_TOKEN_<rand>}` / `${CONTROLHUB_BRIDGE_SECRET_URL_<rand>}` env placeholders so zero raw tokens touch disk.
   - Optional browser CORS relay `POST /ai-assistant/proxy/chat` (`openai`, `anthropic`) is strictly stateless (never logs or persists keys, prompts, or replies), caps timeout at `60s` and responses at `2 MiB`, enforces dial-time SSRF protection that unconditionally denies cloud metadata hosts and link-local/IMDS/NAT64/Teredo/6to4/reserved IPs even when `CONTROLHUB_AI_PROXY_ALLOWLIST` is configured, and maps upstream `401`/`403` to `502 ai_proxy_auth_failed` so the Console BFF never invalidates the operator session.

2. **Three-Tier SQL Audit Rule Engine with Fail-Closed Locked Rules (`internal/sqllint/catalog.go`, `migrations/00068`)**:
   - `sqllint` maintains a closed 23-rule catalog resolved deterministically as `builtin -> global_override (environment_id = 0) -> environment_override`, consumed uniformly across all SQL authoring and ingest paths.
   - Three locked rules (`RCE_FILE_EXFIL` critical, `PRIVILEGE_ESCALATION` critical, `SQL_PARSE_ERROR` high) cannot be disabled or downgraded below their default severity at any layer. The 6 DBA schema rules (`DDL_REQUIRE_PRIMARY_KEY`, `DDL_REQUIRE_TABLE_COMMENT`, `DDL_REQUIRE_COLUMN_COMMENT`, `DDL_REQUIRE_UTF8MB4`, `DDL_MAX_INDEXES_PER_TABLE`, `DDL_DISALLOW_FOREIGN_KEY`) default disabled in built-in defaults so unconfigured workspaces stay backward-compatible with `v1.13.1`.

3. **Human-Interactive-Only Temporary Plaintext Reveal Boundary (`internal/service/query_access_request_service.go`, `query_disclosure_service.go`, `pg_disclosure.go`, `migrations/00070`)**:
   - Column-scoped `kind = "disclosure_reveal"` grants (`15 | 30 | 60 | 240` min) are strictly human-operator-session-only (machine credentials denied), require an existing `masked_no_copy` disclosure policy (never opening unconfigured/blocked columns), and require non-self admin approval with production MFA.
   - At query runtime across MySQL/TiDB and PostgreSQL, `ActiveRevealGrantReader` elevates a `masked_no_copy` column to `raw_copy_allowed` **only** for the granting human operator when every source column holds an active unexpired non-revoked grant, recording `revealGrantIds` in `query.executed` audits. Reveal grants are **never** applied to machine credentials or asynchronous Data Export tickets.

4. **IM Interactive Approval Non-Production Closure (`internal/service/im_callback_service.go`, `migrations/00071`)**:
   - Extending Slack/Feishu/WeCom/DingTalk interactive approval cards and signed `/api/v1/im-callbacks/{callbackKey}` handlers to `data_export_ticket` and `query_access_request` preserves the ADR-7 non-production low/medium risk boundary (`403 im_callback_production_forbidden` on production/global/high/critical items), admin-verified tenant-bound actor resolution, nonce replay rejection, and real `CONTROLHUB_BFF_CONSOLE_ORIGIN` deep-links. Scheduled `db_health_digest` reads strictly persisted ControlHub tables with zero live DB probes.

5. **Controlled `pg_repack` Pull-Runner Boundary (`internal/ddlrunner/pgrepack.go`, `migrations/00072`)**:
   - Mirrors `mysql_ghost` by running `pg_repack` strictly inside pull-mode `controlhub-ddl-runner` so the `FROM scratch` API container stays shell-free and minimal. `BuildPGRepackArgs` constructs a closed argv slice for direct `exec.CommandContext` (no shell), unconditionally forces `--no-kill-backend` (`NoKillBackend: true`), bounds `--wait-timeout` (`10..300`s) and `--jobs` (`1..4`), and supplies passwords exclusively via a `defer`-removed `0600` ephemeral `.pgpass` file (libpq-escaped `\` and `:`) inside a `0700` per-job directory.
   - A fenced pre-launch lease renewal runs after live primary/`pg_repack`-extension/PK-or-unique-key verification before spawning. Because upstream `pg_repack` commits its table swap before cleanup, any in-flight interruption (cancel, freeze, lease loss, context expiry, or post-swap failure) tears down the process group (`Setpgid: true`, `SIGTERM -> SIGKILL`) and settles strictly to `unknown`, keeping `uk_cse_active_target_db` held until operator reconciliation.

## Consequences

- Local Pi sessions boot deterministically with MCP enabled without touching developer dotfiles or leaking tokens to disk, and browser AI relay failures cannot pivot into SSRF or BFF logout loops.
- SQL safety rules, masked PII reveal grants, IM callbacks, and PostgreSQL online table reorgs remain strictly fail-closed across migrations `00067`–`00072` (guarded by `guard_v113_down` through `guard_v119_down`) with zero new `go.mod` dependencies.
