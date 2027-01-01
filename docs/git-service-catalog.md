# Synchronize the staging service catalog

ControlHub Backend's committed [service declaration](../.controlhub/service-catalog.json) describes its Staging service and one or more Staging dependencies (either the single `database` field or a `dependencies` list of 1–16 unique external CI identifiers pointing to Staging databases, clusters, proxies, or services). The declaration contains a responsibility-team label and exact external CI identifiers. Keep all values suitable for inventory readers.

## Configure the instance

1. Apply migrations through `00041` with `make migrate-up`. Register each declared dependency in Staging with its matching external identifier (for example `controlhub-staging` / `metadata-mysql`).
2. As an administrator, create a dedicated Machine Principal with `POST /admin/machine-principals` and `{"name":"controlhub-staging-catalog","scopes":["inventory:catalog-sync"]}`. Save the one-time secret in the scheduler's credential store. Keep this principal dedicated to the Git source. Rotate its credential under the same principal ID.
3. Start the service with `CONTROLHUB_CATALOG_COLLECTOR_ID` set to that positive principal ID (graduated to production mode in `v1.1.0` per [ADR 2026-12-10](decisions/2026-12-10-company-ops-platform-architecture.md); leave `CONTROLHUB_ENVIRONMENT` unset or `production` on production instances). The scan route is disabled when the ID is unset, and exclusive `inventory:catalog-sync` scope checks remain enforced. Configure the collector process with `CONTROLHUB_CATALOG_URL` set to the instance's HTTPS origin and `CONTROLHUB_CATALOG_TOKEN` set from the credential store.

An existing staging `service` with external identifier `controlhub-git` / `fanduzi/controlhub-backend/staging` is reused. The first successful scan creates the service if that identity is unregistered. The source declaration never assigns the effective inventory owner. A pre-existing manual edge to the declared database keeps its ID. Only the edge created by the collector can be retracted when the declaration points to a different database.

## Run and schedule the collector

Build the binary in the Backend checkout.

```bash
go build -o /path/to/bin/controlhub-catalog-sync ./cmd/controlhub-catalog-sync
/path/to/bin/controlhub-catalog-sync --repo /path/to/dedicated-checkout --fetch-main
```

Schedule that one-shot command on one non-overlapping timer, for example every five minutes. `--fetch-main` fetches the confirmed Backend `main` branch into `FETCH_HEAD` in the dedicated checkout. It reads one committed object and leaves the worktree contents alone. Use `--ref <commit>` to scan a pinned local revision. Use `--scan-id <id>` with the same revision and payload to retry an uncertain delivery. New scheduled attempts use new IDs, even when `main` is unchanged. The command prints only the scan ID and terminal status or a controlled error.

An explicit `{"service":null}` in a valid manifest is a complete omission. Three qualifying omissions mark the service missing while retaining the last applied declaration. A missing or invalid manifest, or a dependency that cannot be resolved in Staging, records an incomplete attempt. A Git fetch or read error records a failed attempt. A complete scan that sees the service clears the omission counter. It also restores the declared edge if the edge was removed and the declaration still points to that database.

Open the service's **Git service catalog** panel to check the version, last declared responsibility team and database, latest attempt and last successful sync. The panel shows the last applied declaration even when the resource is missing. Use the service audit to see an applied declaration change and its machine actor.

Run the collector Git tests and the disposable MySQL lifecycle test from the Backend checkout.

```bash
go test ./cmd/controlhub-catalog-sync
go test -tags=integration -count=1 -v -run '^TestGitServiceCatalogSync$' ./internal/integration
```
