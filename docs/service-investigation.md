# Service investigation in non-production

Enable `CONTROLHUB_DEPLOYMENT_INVESTIGATION=on` on a non-production instance with
migrations through 00042 applied. Optionally point the instance at one Prometheus
so a saved investigation can carry latency and optional 5xx error-rate evidence:

```bash
CONTROLHUB_INVESTIGATION_PROMETHEUS_URL=https://prometheus.invalid
CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC=prometheus_http_request_duration_seconds_bucket
CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC=prometheus_http_requests_total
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

Selecting a receipt also requests one bounded latency rollup and, when
`CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC` is set, one bounded 5xx error-rate rollup:

- Latency: `histogram_quantile(0.95, sum by (le) (rate(<metric>{controlhub_service_id="<id>",controlhub_environment_id="<id>"}[1m])))`
- Error rate (optional): `(sum(rate(<errorMetric>{controlhub_service_id="<id>",controlhub_environment_id="<id>",code=~"5.."}[1m])) or vector(0)) / (sum(rate(<errorMetric>{controlhub_service_id="<id>",controlhub_environment_id="<id>"}[1m])) > 0)`
- 15-second step, ±15 minutes around the deployment, at most 121 points
- 3-second client timeout, 64 KiB response cap, at most two concurrent reads
- the configured origin is the only destination; redirects are never followed
- the state is `available`, `no_data`, `source_unavailable` or `disabled`

The chart spans 15 minutes on either side of the deployment. For a recent deployment,
Prometheus is queried through the capture time. The gap flag compares valid samples to
the 15-second evaluation steps from the window start through that cutoff, inclusive.
For example, 23 seconds after deployment, all 62 elapsed steps can already be complete.
An empty result has its own `no_data` state. Prometheus series are scoped by the
`controlhub_service_id` and `controlhub_environment_id` on the selected receipt.

Read the result as observed association. The deployment marker, the window and
the samples establish relevance; they do not confirm that the deployment caused
the change.

## Save, reopen and re-run

| Operation | Route | Meaning |
|---|---|---|
| Save | `POST /resources/{id}/investigations` | Writes one immutable run (`visibility`: `personal` default or `shared`) with the current evidence and a conclusion |
| List (team-visible) | `GET /investigations?scope=all\|personal\|shared` | Up to 20 visible runs (caller-owned and shared), newest first |
| Read (team-visible) | `GET /investigations/{runId}` | One caller-owned or shared run; foreign private IDs resolve as 404; non-owners never see private `executionId` or `lockEvidence` |
| Re-run (team-visible) | `POST /investigations/{runId}/rerun` | Samples the same pinned deployment again as a new run owned by the caller citing its parent |
| List (owner-only) | `GET /me/investigations` | Up to 20 owner-scoped runs, newest first |
| Read (owner-only) | `GET /me/investigations/{runId}` | One owner-scoped run; a foreign ID resolves as 404 |
| Re-run (owner-only) | `POST /me/investigations/{runId}/rerun` | Samples the same pinned deployment again as a new run citing its parent |

A stored run keeps the service, deployment, dependencies, latency, and error-rate samples
from the signed review. The review token expires after 15 minutes. Saving and rerunning
omit it from the record. Migration 00040 removes tokens from earlier captures and
preserves the precision available in those records. It cannot recover digits that
MySQL had already rounded. A re-run keeps the same deployment even after the receipt ages out of the 24-hour picker. If the source has expired those samples, the new run records that there is no data. It leaves the previous run unchanged.

`executionId` optionally cites one governed execution you own (interactive or via a personal AI token) across any approved non-production workbook engine on a direct same-environment dependency of the selected service. For PostgreSQL executions, persisted lock evidence is attached alongside the non-sensitive execution summary (`targetId`, `engine`, `status`, `rowCount`, `recordedAt`). An unreadable, unrelated or foreign reference returns `400` and saves nothing. When a teammate reads a `shared` run, `executionId` and `lockEvidence` are redacted (`ownerOnlyRedacted: true`) while the non-sensitive summary stays visible, and a teammate rerun never inherits the original author's private `executionId`.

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

The Chromium drill sends HTTP traffic to Prometheus 3.5.0, stops that container, and
deploys 3.5.1 using the same disposable time-series volume and service labels. It checks
the running revisions and takes `deployedAt` from Docker's successful `/-/ready` probe on
the replacement, at the receipt's microsecond precision. The event ID includes the new
container ID and the source link identifies the new build's Git commit. The test log
records the stopped and started container IDs, revision links, shutdown, start and
readiness timestamps, and the posted receipt.

Chromium selects that receipt and checks the deployment marker. The saved series must
include samples before the old container stopped and samples whose entire one-minute
rate window follows readiness of the new version. The same investigation links the
operator's real PostgreSQL lock wait. The drill reopens the capture, appends a rerun,
checks the original evidence again, and verifies another operator receives a 404.
