# `internal/ddlrunner`

Pull-mode companion runner (`controlhub-ddl-runner`) for executing governed `mysql_ghost` (`gh-ost v1.1.11`) migrations and `binlogviz flashback` rollback preview/apply jobs.

## Responsibilities

- **Authenticated Pull Client (`client.go`)**: Talks to ControlHub `/ddl-runner/...` over HTTPS (`Proxy: nil`, zero redirects, TLS 1.2+) using `Authorization: Bearer chdr_<64-hex>` and optional `X-ControlHub-Runner-Image-Digest`.
- **Daemon & Lease Fencing (`runner.go`)**: Sends heartbeats with tool versions, claims one job at a time, renews leases in the background, and cancels job execution locally before lease expiry to prevent split-brain execution.
- **`gh-ost` Adapter (`ghost.go`, `ghost_socket.go`)**: Builds closed argv (zero `sh -c`, zero passwords on argv via `0600` `.my.cnf`), runs live pre-execution safety checks, talks to `gh-ost`'s Unix domain socket (`status`, `throttle`, `no-throttle`, `chunk-size`, `max-lag-millis`, `panic`), and enforces the cut-over postponement invariant (never deletes `--postpone-cut-over-flag-file` on error, timeout, cancel, SIGTERM, lease loss, or active freeze).
- **`binlogviz` Adapter (`binlogviz.go`)**: Runs `binlogviz flashback --plan --conflict guard` with strict zero-PII sanitization (strips `conflicts.listed` PK values), supports archived `BinlogServer` segment fallback, verifies the anti-TOCTOU plan digest, runs `binlogviz flashback verify`, and streams verified SQL directly into the stock `mysql` client via Go pipes.
- **`pg_repack` Adapter (`pgrepack.go`)**: Runs live PostgreSQL primary + `pg_repack` extension + PK/NOT NULL UNIQUE anti-drift prechecks, writes a private `0600` ephemeral `PGPASSFILE` (properly escaping `:` and `\`, removed on exit, zero credentials in argv/env dumps/logs), invokes `pg_repack` directly via `exec.CommandContext` (no shell, always passing `--no-kill-backend`), streams progress into fenced lease updates (`0..100`), and enforces `SIGTERM -> SIGKILL` process-group teardown on `cancel`, `freezeActive`, or lease deadline watchdog expiry.
