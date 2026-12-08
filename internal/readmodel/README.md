# Read Model Module

Lock-free RCU in-process read model (`Store`) for hot ControlHub control-plane state: active user authorization records, machine/personal credentials, dictionaries (environments, owners, roles), per-column result disclosure policies, query target credential metadata, and the pre-lowercased 10-table CMDB search corpus.

## Files

| File | Responsibility |
|------|---------------|
| store.go | `Store` owning `atomic.Pointer[Snapshot]`, lazy first-read load, synchronous write-through `BumpAndRefresh` (advancing `control_plane_epoch` and swapping the snapshot before writes return), background multi-replica epoch polling with `Close()`, `MarkUsed` write debouncing, and lock-free defensive getters |
| snapshot_load.go | MySQL snapshot loader reading users, machine credentials, dictionaries, disclosure policies, query credentials (preserving fail-closed invalid markers), and the 10-table CMDB search corpus in one `UNION ALL` pass |
| store_test.go | Concurrency (`-race`), linearizability, owner-version invalidation, MarkUsed debouncing, CMDB search corpus matching, and lock-free read benchmarks |

## Invariants

- **Zero local staleness**: Every control-plane mutator calls `BumpAndRefresh(ctx)` synchronously after committing to MySQL so the next read observes the updated role, deactivation, token revocation, disclosure policy, or inventory change immediately.
- **Multi-replica linearizability**: `BumpAndRefresh` increments `control_plane_epoch` (`00045_control_plane_epoch.sql`); peer replicas detect epoch advances via `SyncEpoch` / background polling.
- **Immutable snapshots & defensive copies**: Once stored in `atomic.Pointer[Snapshot]`, a `Snapshot` is never mutated; getters return value copies or freshly allocated slices so callers cannot corrupt shared state.
- **Dependency boundary**: Imports only `internal/model` and Go stdlib (`database/sql`, `sync`, `sync/atomic`).
