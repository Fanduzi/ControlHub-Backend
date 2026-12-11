# ControlHub Helm Chart

Production Helm chart (`apiVersion: v2`) for deploying the single-binary ControlHub control plane and embedded Console BFF (`ghcr.io/fanduzi/controlhub`) on Kubernetes.

## Security & Operational Defaults

- **Non-root, read-only container**: runs as UID/GID `65532` with `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `seccompProfile.type: RuntimeDefault`, and all Linux capabilities dropped.
- **Explicit migrations**: server pods never auto-migrate MySQL. A pre-install/pre-upgrade Helm hook Job (`templates/migration-job.yaml`) runs `/controlhub migrate up` before the Deployment rolls out.
- **Probes**: `livenessProbe` targets `GET /health` and `readinessProbe` targets `GET /readyz` (verifying MySQL connectivity and applied `goose_db_version`).
- **High availability**: `replicaCount: 2`, `PodDisruptionBudget` (`minAvailable: 1`), optional `HorizontalPodAutoscaler`, and `terminationGracePeriodSeconds: 35` for graceful in-flight query draining.
- **Secrets outside Helm values**: supply sensitive environment variables via a pre-created Kubernetes Secret (`existingSecret`).

## Quick Install

1. Create the runtime Secret:

```bash
kubectl create secret generic controlhub-secrets \
  --from-literal=DATABASE_DSN='controlhub:password@tcp(mysql.internal:3306)/controlhub?parseTime=true&charset=utf8mb4' \
  --from-literal=JWT_SECRET="$(openssl rand -hex 32)" \
  --from-literal=CONTROLHUB_BFF_SESSION_KEY="$(openssl rand -base64 32)" \
  --from-literal=CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY="$(openssl rand -base64 32)" \
  --from-literal=CONTROLHUB_METRICS_TOKEN="$(openssl rand -hex 24)"
```

2. Install or upgrade the chart from the published OCI registry on GHCR:

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.2.0 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com \
  --set ingress.enabled=true \
  --set 'ingress.hosts[0].host=controlhub.example.com' \
  --set 'ingress.hosts[0].paths[0].path=/' \
  --set 'ingress.hosts[0].paths[0].pathType=Prefix'
```

Or install directly from a local checkout (`./charts/controlhub`). Verify OCI chart SLSA provenance before deploying:

```bash
gh attestation verify oci://ghcr.io/fanduzi/charts/controlhub:1.2.0 \
  --repo Fanduzi/ControlHub-Backend
```

## Key Values

| Value | Default | Description |
|-------|---------|-------------|
| `image.repository` | `ghcr.io/fanduzi/controlhub` | Container image repository |
| `image.tag` | `""` (chart `appVersion`) | Container image tag override |
| `replicaCount` | `2` | Static replica count when HPA is disabled |
| `existingSecret` | `""` | Kubernetes Secret loaded via `envFrom` |
| `migrationJob.enabled` | `true` | Run `pre-install,pre-upgrade` `/controlhub migrate up` hook Job |
| `podDisruptionBudget.enabled` | `true` | Create PDB (`minAvailable: 1`) |
| `autoscaling.enabled` | `false` | Create `HorizontalPodAutoscaler` (`autoscaling/v2`) |
| `metrics.enabled` | `true` | Sets `CONTROLHUB_METRICS_ENABLED=on` |
| `metrics.serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor` |
| `oidc.enabled` | `false` | Enable OIDC/SSO login (`CONTROLHUB_OIDC_*`) |
| `oidc.groupsClaim` | `""` | Optional IdP groups claim for role sync (default disabled) |
| `oidc.adminGroups` / `editorGroups` / `viewerGroups` | `""` | Comma-separated IdP group names mapped to ControlHub roles (`admin` > `editor` > `viewer`) |
| `healthCollector.enabled` | `false` | Deploy optional `batch/v1` `CronJob` running `/controlhub collect health` (read-only multi-protocol probes: TCP/HTTP/HTTPS/DNS/TLS) |
| `healthCollector.schedule` | `"*/5 * * * *"` | Cron schedule for health collection runs |
| `healthCollector.concurrencyPolicy` | `Forbid` | Prevent overlapping collector jobs |
| `healthCollector.timeout` | `"3s"` | Per-target read-only probe timeout |
| `healthCollector.concurrency` | `8` | Concurrent probe workers (`1..32`) |
| `healthCollector.environment` | `""` | Optional environment ID, slug, or name filter |
| `healthCollector.allowCidrs` | `""` | Optional comma-separated CIDR allowlist for probe targets (never overrides loopback/metadata denylist) |
| `healthCollector.tokenSecretName` | `""` (`existingSecret`) | Secret holding the collector Machine Credential bearer token |
| `healthCollector.tokenSecretKey` | `"CONTROLHUB_COLLECTOR_TOKEN"` | Secret key injected into `CONTROLHUB_COLLECTOR_TOKEN` |

## Built-In Read-Only Health Collector CronJob

To schedule read-only TCP reachability probes for all active `database_instance` CIs without granting database credentials:

1. Create a ControlHub Machine Credential scoped strictly to `inventory:read` and `health:write`.
2. Store the token in `controlhub-secrets` (or a dedicated Secret referenced by `healthCollector.tokenSecretName`) under key `CONTROLHUB_COLLECTOR_TOKEN`.
3. Enable the CronJob:

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.2.0 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set healthCollector.enabled=true
```

## Observability Pack

Pair this chart with the Prometheus alerting rules and Grafana dashboard in `deploy/observability/`.
