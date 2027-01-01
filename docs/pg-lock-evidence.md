# Review PostgreSQL lock waits

Enable `CONTROLHUB_PG_LOCK_EVIDENCE=on` alongside `CONTROLHUB_PG_HTTP_ENTRIES=on` (graduated to production mode in `v1.1.0` per [ADR 2026-12-10](decisions/2026-12-10-company-ops-platform-architecture.md); leave `CONTROLHUB_ENVIRONMENT` unset or `production` on production instances). Apply migration 00037 before starting the instance. Runtime guards still restrict lock-wait sampling exclusively to eligible ControlHub executions against authorized development and staging (`non-production`) PostgreSQL connections.

Run a governed query and select its terminal row under **Query history**. **My AI queries** shows the same evidence for an exact execution ID from a personal query token. Supply that decimal ID to the personal stdio MCP tool `get_pg_lock_evidence` to review the persisted sample. A timed-out query is available in its existing history after it finalizes.

A lock sample carries the PostgreSQL observation time and the count of distinct blocking sessions PostgreSQL reported. If the count is zero, the sample establishes a lock wait and leaves the blocker count unconfirmed. A recorded attempt without a qualifying sample shows **No lock-wait evidence was captured**. Evidence is unavailable for older executions, inaccessible executions and executions outside the enabled collection path.

Fast executions finish before the observer starts. After 150 ms, an eligible attempt can make one bounded read using the same approved connection identity. Each process allows up to four concurrent observers, and each read has at most 750 ms within the original attempt deadline. The observer matches the execution's process ID, session start and database, and preserves only the time and the blocking session count. A sampling failure leaves the normal query and cancellation outcomes in place. Terminal evidence, audit and the sample commit together in the ControlHub inventory database.

Review uses the immutable execution owner. The workbench renders owner-visible evidence carried by its history response, including exact-ID personal history. A personal token must still authenticate, resolve the permitted non-production target and spend one owner metadata call. It delivers zero business rows and records a machine audit before returning the sample. Review reads the persisted evidence in ControlHub's inventory database.

Run the disposable PostgreSQL, MySQL and stdio acceptance from the Backend checkout. Supply the paired Frontend checkout to include real Chromium.

```bash
CONTROLHUB_PG_LOCK_BROWSER_CHECKOUT=/path/to/frontend \
  go test -tags=integration -count=1 -v -run '^TestPGLockEvidenceHTTP$' ./internal/integration
```
