# Service investigation in non-production

Enable `CONTROLHUB_DEPLOYMENT_INVESTIGATION=on` on a non-production instance with
migrations through 00040 applied. Optionally point the instance at one Prometheus
so a saved investigation can carry latency evidence:

```bash
CONTROLHUB_INVESTIGATION_PROMETHEUS_URL=https://prometheus.invalid
CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC=prometheus_http_request_duration_seconds_bucket
CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN=<bearer token, HTTPS only>
```

The URL must be an absolute `http`/`https` base URL without credentials, query or
fragment. The token is optional; when present the URL must use HTTPS.

## Open the investigation

A service detail lists its completed deployment receipts from the preceding 24
hours. Selecting one loads `GET /resources/{id}/service-investigation?deployment=<eventID>`,
which pins the service, environment, declared team, inventory owner, deployment
time and source link, and lists the service's direct same-environment
`depends_on` targets with recorded-evidence freshness.

Selecting a receipt also requests one bounded latency rollup:

- `histogram_quantile(0.95, sum by (le) (rate(<metric>{controlhub_service_id="<id>",controlhub_environment_id="<id>"}[1m])))`
- 15-second step, ±15 minutes around the deployment, at most 121 points
- 3-second client timeout, 64 KiB response cap, at most two concurrent reads
- the configured origin is the only destination; redirects are never followed
- the state is `available`, `no_data`, `source_unavailable` or `disabled`

The response reports the source, the metric, the sampled window, the capture
time, whether steps are missing, and the samples. Prometheus must label the
series with `controlhub_service_id` and `controlhub_environment_id`; the identity
comes from the deployment receipt, never from a request parameter.

Read the result as observed association. The deployment marker, the window and
the samples establish relevance; they do not confirm that the deployment caused
the change.

## Save, reopen and re-run

| Operation | Route | Meaning |
|---|---|---|
| Save | `POST /resources/{id}/investigations` | Writes one immutable run with the current evidence and a conclusion |
| List | `GET /me/investigations` | Up to 20 owner-scoped runs, newest first |
| Read | `GET /me/investigations/{runId}` | One owner-scoped run; a foreign ID resolves as 404 |
| Re-run | `POST /me/investigations/{runId}/rerun` | Samples the same pinned deployment again as a new run citing its parent |

A stored run keeps the service, deployment, dependencies and exact latency samples
from the signed review. The review token expires after 15 minutes. Saving and rerunning
omit it from the record. Migration 00040 removes tokens from earlier captures and
preserves the precision available in those records. It cannot recover digits that
MySQL had already rounded. A re-run keeps the same deployment even after the receipt ages out of the 24-hour picker. If the source has expired those samples, the new run records that there is no data. It leaves the previous run unchanged.

`executionId` optionally cites one PostgreSQL execution whose persisted lock
evidence you can already read. The execution target must be a recorded dependency
of the selected service in the same environment. An unreadable, unrelated or
foreign reference returns `400` and saves nothing. Reopening returns the captured
lock evidence only while you can still read that execution's evidence.

The conclusion (1–2000 UTF-8 bytes) is stored with the run but never copied into
the audit trail; the audit records the run ID, service, deployment event,
execution ID and parent run ID.

## Reproduce acceptance

```bash
# Unit and contract
make release-local-gates

# Real MySQL, real Prometheus sampling, real Chromium (paired Frontend checkout)
CONTROLHUB_SERVICE_INVESTIGATION_BROWSER_CHECKOUT=/path/to/frontend \
  go test -tags=integration -count=1 -v -run '^(TestServiceInvestigationHTTP|TestInvestigationLatencyFromLivePrometheus|TestServiceInvestigationRunsHTTP|TestServiceInvestigationBrowser)$' ./internal/integration
```

The Chromium drill selects the `release-1.2.3` receipt. Its source revision comes from
the live `prom/prometheus:v3.5.0` build. The fixture labels the service's HTTP latency
samples with its inventory IDs and records the operator's real PostgreSQL lock wait on
a declared staging dependency. The drill compares the plotted points, sample time,
execution and conclusion after saving, reopening and returning to the original run
from a rerun. A second operator receives a 404 for the first operator's run.
