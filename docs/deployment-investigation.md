# Deployment investigation

Enable `CONTROLHUB_DEPLOYMENT_INVESTIGATION=on` (graduated to production mode in `v1.1.0` per [ADR 2026-12-10](decisions/2026-12-10-company-ops-platform-architecture.md); leave `CONTROLHUB_ENVIRONMENT` unset or `production` on production instances, preserving strict Prometheus URL, HTTPS bearer-token, and metric-name validation), and apply migrations through `00042`. This enables deployment receipts, database and service investigation views, and team-shared investigation runs.

## Record a deployment receipt

After a staging or development service is ready, the release operator or CI pipeline submits its completed receipt to `POST /admin/service-deployments` using either a fresh administrator session or a service Machine Credential with the `deployments:write` scope (personal machine credentials are rejected). Use the service's existing CI ID and exact environment ID. Use a stable event ID from the release workflow and the UTC completion timestamp. The source link is the GitHub commit for the deployed revision.

```json
{
  "eventId": "staging-backend-release-1",
  "serviceId": 101,
  "environmentId": 2,
  "deployedAt": "2026-12-02T21:45:00Z",
  "sourceUrl": "https://github.com/Fanduzi/ControlHub-Backend/commit/46ac6c44a46e492f45964912fd5d3f16183f6092"
}
```

An identical replay returns the earlier receipt even after the service moves or is archived. A changed receipt with the same event ID returns `409`. New receipts validate the service and environment and write the receipt and audit in one transaction. Source links accept the GitHub commit form with a full 40-character lowercase hash and no extra URL components.

## Investigate a database symptom

Open the database resource detail. An observed PostgreSQL lock wait also links to that database with its sampled time. The view follows the current Inventory's incoming `depends_on` relationships for up to two hops in the same environment. The deployment window ends at the symptom time and spans the preceding 24 hours. Opening database details directly uses the current time as the window end.

Read the results as potential impact. The audit of a deployment receipt establishes its actor and completion evidence. The time window and topology establish relevance and leave causality unconfirmed. The view retains both the declared team and the curated Inventory owner.

Dependency freshness uses the relationship's recorded time or a matching Git declaration's last successful observation. For the queried symptom, recorded evidence older than the window and failed, incomplete or missing Git observations are stale. Evidence recorded later than the symptom has unknown freshness for that symptom. The view describes recorded coverage and flags a truncated graph or result. It shows up to 20 services and 50 matching receipts.

## Reproduce acceptance

From Backend with the paired Frontend dependencies installed, run:

```bash
CONTROLHUB_DEPLOYMENT_BROWSER_CHECKOUT=/path/to/frontend \
  go test -tags=integration -count=1 -v -run '^(TestServiceDeploymentHTTP|TestDeploymentInvestigationHTTP)$' ./internal/integration
```

The paired fixture starts a real Backend and Next Console. The catalog collector reads `.controlhub/service-catalog.json` from the pinned drill commit in the Backend repository. That declaration identifies `controlhub-staging/orders-postgresql`, the disposable PostgreSQL query target. The deployment receipts identify the revisions of the two running services. Use a Backend checkout with history so the collector can read the pinned object. [Drill declaration](https://github.com/Fanduzi/ControlHub-Backend/blob/43cfca755b4c540bd61fd0916d5a3345357a391e/.controlhub/service-catalog.json)

The browser starts at the service detail, checks the source revision and team, and follows the declared database dependency. It opens query history for that database and follows the observed lock time into the deployment investigation. The fixture then adds second-hop dependencies to exceed the service result limit. Chromium follows the same lock into the bounded result and verifies the coverage warning and both original deployment links. The test also checks role boundaries, replay, dependency direction, stale evidence, and exclusion of unrelated, cross-environment, and out-of-window receipts.
