# `internal/ddlrunner`

Pull-mode companion runner (`controlhub-ddl-runner`) for executing governed `mysql_ghost` (`gh-ost v1.1.11`), `binlogviz flashback` rollback preview/apply jobs, and `pg_repack` PostgreSQL online reorganization jobs.

## Responsibilities

- **Authenticated Pull Client (`client.go`)**: Talks to ControlHub `/ddl-runner/...` over HTTPS (`Proxy: nil`, zero redirects, TLS 1.2+) using `Authorization: Bearer chdr_<64-hex>` and optional `X-ControlHub-Runner-Image-Digest`.
- **Daemon & Lease Fencing (`runner.go`)**: Sends heartbeats with tool versions probed under a minimal sanitized environment (`PATH`, `HOME`, `TMPDIR`, `LANG` only — never inheriting `CONTROLHUB_DDL_RUNNER_TOKEN`, accepting version strings only on exit code 0), claims one eligible job at a time, renews leases in the background, and cancels job execution locally before lease expiry to prevent split-brain execution.
- **`gh-ost` Adapter (`ghost.go`, `ghost_socket.go`)**: Builds closed argv (zero `sh -c`, zero passwords on argv via `0600` `.my.cnf`), runs live pre-execution safety checks, talks to `gh-ost`'s Unix domain socket (`status`, `throttle`, `no-throttle`, `chunk-size`, `max-lag-millis`, `panic`), and enforces the cut-over postponement invariant (never deletes `--postpone-cut-over-flag-file` on error, timeout, cancel, SIGTERM, lease loss, or active freeze).
- **`binlogviz` Adapter (`binlogviz.go`)**: Runs `binlogviz flashback --plan --conflict guard` with strict zero-PII sanitization (strips `conflicts.listed` PK values), supports archived `BinlogServer` segment fallback, verifies the anti-TOCTOU plan digest, runs `binlogviz flashback verify`, and streams verified SQL directly into the stock `mysql` client via Go pipes.
- **`pg_repack` Adapter (`pgrepack.go`)**: Preserves exact quoted PostgreSQL relation identifiers end-to-end, runs live primary + `pg_repack` extension + PK/NOT NULL UNIQUE anti-drift prechecks, forces an immediate fenced lease renewal right after precheck and before launch (refusing launch without spawning the binary on denied/indeterminate renewal, pending `cancel`, or active `freezeActive`), writes a private `0600` ephemeral `PGPASSFILE` (escaping `:` and `\`, removed on exit), invokes `pg_repack` directly via `exec.CommandContext` with a single coordinated process-group `SIGTERM -> KillGrace -> SIGKILL` `Cmd.Cancel` handler (no shell, always `--no-kill-backend`), drains stdout/stderr completely to EOF via `bufio.Reader` while detecting lock-timeout skips / index failures that exit 0, and maps in-flight interruptions or post-swap failures to `unknown` so database locks are never released prematurely without operator reconciliation.

## `pg_repack` Runner Capability & Deployment

The default `Dockerfile.ddl-runner` image ships `gh-ost`, `binlogviz`, and `default-mysql-client` for MySQL/TiDB workloads; it does **not** bundle a single fixed PostgreSQL major-version `pg_repack` client binary because `pg_repack` must match the target PostgreSQL cluster's major version and extension release (e.g., Debian/PGDG `postgresql-16-repack` or `postgresql-17-repack`).

To run `pg_repack` jobs:
1. Build a PostgreSQL-capable runner image derived from `controlhub-ddl-runner` (or run the binary on a dedicated host) with the matching `postgresql-<major>-repack` package installed and `CONTROLHUB_PG_REPACK_BINARY` pointing to `pg_repack` (verified via `pg_repack --version` exiting 0).
2. Register the runner with `allowedModes` including `"pg_repack"` and let it heartbeat its probed `pgRepackVersion`.
3. ControlHub enforces server-side tool capability gating during job claim: runners that have not reported a confirmed non-empty `toolVersions.pgRepackVersion` never claim `pg_repack` jobs.
