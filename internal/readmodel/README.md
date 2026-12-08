# Read Model Module

Lock-free RCU in-process read model (`Store`) for hot ControlHub control-plane state: dictionaries & role ID lookup (`environments`, `owners`, `roles`), query target credential metadata batches, the pre-lowercased 10-table CMDB search corpus, and process-local `MarkUsed` write debouncing.

Security-critical authorization checks — durable user status/version (`users.is_active`, `users.authorization_version`), machine/personal credential authentication (`FindCredential`), per-column result disclosure policies (`query_result_disclosure_policies`), and single-target execution credential fetches (`GetCredential`) — intentionally remain on live PK/unique-index SQL so external CLI operations (`cmd/bootstrap-admin`), emergency SQL updates, and cross-replica revocations take effect on the very next protected request with 0 ms staleness.

## Files

| File | Responsibility |
|------|---------------|
| store.go | `Store` owning `atomic.Pointer[Snapshot]`, lazy first-read load, synchronous write-through `BumpAndRefresh`, DB-keyed `NotifyDB` for repositories created without `WithReadModel`, background multi-replica epoch polling with `Close()`, `MarkUsed` write debouncing, and lock-free defensive getters |
| snapshot_load.go | MySQL snapshot loader reading dictionaries (`environments`, `owners`, `roles` + `RolesByID`), query credentials (preserving fail-closed invalid markers), and the 10-table CMDB search corpus in one `UNION ALL` pass |
| store_test.go | Concurrency (`-race`), RCU swap visibility, MarkUsed debouncing, CMDB search corpus matching, and lock-free read benchmarks |

## Invariants

- **Zero local staleness**: Every control-plane mutator calls `BumpAndRefresh(ctx)` (or `NotifyDB(ctx, db)` when constructed without `WithReadModel`) synchronously after committing to MySQL so the next read observes the updated inventory or credential metadata immediately.
- **Zero-lag security enforcement**: Human JWT verification reads live durable `users` by primary key (resolving `role_id` via `RolesByID` without JOINing `roles` or transferring `password_hash`), and machine/personal credential verification reads live unique-index SQL while debouncing `last_used_at` writes.
- **Multi-replica linearizability**: `BumpAndRefresh` increments `control_plane_epoch` (`00045_control_plane_epoch.sql`); peer replicas detect epoch advances via `SyncEpoch` / background polling.
- **Immutable snapshots & defensive copies**: Once stored in `atomic.Pointer[Snapshot]`, a `Snapshot` is never mutated; getters return value copies or freshly allocated slices so callers cannot corrupt shared state.
- **Dependency boundary**: Imports only `internal/model` and Go stdlib (`database/sql`, `sync`, `sync/atomic`, `weak`).
