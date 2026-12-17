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
  --version 1.13.1 \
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
gh attestation verify oci://ghcr.io/fanduzi/charts/controlhub:1.13.1 \
  --repo Fanduzi/ControlHub-Backend
```

## Key Values

| Value | Default | Description |
|-------|---------|-------------|
| `image.repository` | `ghcr.io/fanduzi/controlhub` | Container image repository |
| `image.tag` | `""` (`v<appVersion>`) | Container image tag override (defaults to `v1.13.1` matching GHCR release tags) |
| `replicaCount` | `2` | Static replica count when HPA is disabled |
| `existingSecret` | `""` | Kubernetes Secret loaded via `envFrom` |
| `extraVolumes` / `extraVolumeMounts` | `[]` | Optional custom volumes and container mounts (for example KMS CA bundles or mTLS client cert/key Secrets) |
| `migrationJob.enabled` | `true` | Run `pre-install,pre-upgrade` `/controlhub migrate up` hook Job |
| `podDisruptionBudget.enabled` | `true` | Create PDB (`minAvailable: 1`) |
| `autoscaling.enabled` | `false` | Create `HorizontalPodAutoscaler` (`autoscaling/v2`) |
| `metrics.enabled` | `true` | Sets `CONTROLHUB_METRICS_ENABLED=on` |
| `metrics.serviceMonitor.enabled` | `false` | Create Prometheus Operator `ServiceMonitor` |
| `oidc.enabled` | `false` | Enable OIDC/SSO login (`CONTROLHUB_OIDC_*`) |
| `oidc.groupsClaim` | `""` | Optional IdP groups claim for role sync (default disabled) |
| `oidc.adminGroups` / `editorGroups` / `viewerGroups` | `""` | Comma-separated IdP group names mapped to ControlHub roles (`admin` > `editor` > `viewer`) |
| `kms.provider` | `"env"` | Credential vault KMS provider (`env`, `vault_transit`, `aws_kms`, `http_kms`); all KMS credentials stay strictly in `existingSecret` |
| `kms.keyId` / `kms.legacyProvider` / `kms.legacyKeyId` | `""` | Optional logical key ID (`^[a-zA-Z0-9_-]{1,64}$`) and rollback legacy KMS provider for zero-downtime `ev1 -> cv1` rewrap |
| `kms.unwrapCacheTtl` | `"60s"` | Bounded in-memory DEK unwrap cache TTL (`0s..300s`; bare integer `0` disables caching) |
| `kms.caFile` / `kms.allowLoopback` | `""` / `false` | Optional custom CA bundle path (mount via `extraVolumes`/`extraVolumeMounts`) and loopback sidecar opt-in (e.g. Vault Agent Injector) |
| `kms.vault.*` / `kms.aws.*` / `kms.http.*` | `""` (`vault.mount: transit`) | Non-secret Vault Transit (`addr`, `mount`, `key`, `namespace`, `tokenFile`, `derived`), AWS KMS (`region`, `keyId`, `endpoint`), and HTTP KMS (`endpoint`, `keyId`) configuration |
| `healthCollector.enabled` | `false` | Deploy optional `batch/v1` `CronJob` running `/controlhub collect health` (read-only multi-protocol probes: TCP/HTTP/HTTPS/DNS/TLS) |
| `healthCollector.schedule` | `"*/5 * * * *"` | Cron schedule for health collection runs |
| `healthCollector.concurrencyPolicy` | `Forbid` | Prevent overlapping collector jobs |
| `healthCollector.timeout` | `"3s"` | Per-target read-only probe timeout |
| `healthCollector.concurrency` | `8` | Concurrent probe workers (`1..32`) |
| `healthCollector.environment` | `""` | Optional environment ID, slug, or name filter |
| `healthCollector.allowCidrs` | `""` | Optional comma-separated CIDR allowlist for probe targets (never overrides loopback/metadata denylist) |
| `healthCollector.tokenSecretName` | `""` (`existingSecret`) | Secret holding the collector Machine Credential bearer token |
| `healthCollector.tokenSecretKey` | `"CONTROLHUB_COLLECTOR_TOKEN"` | Secret key injected into `CONTROLHUB_COLLECTOR_TOKEN` |
| `k8sDiscoveryCollector.enabled` | `false` | Deploy optional `batch/v1` `CronJob` running `/controlhub collect k8s` (strict read-only discovery of nodes, deployments, statefulsets, services, and ingresses — never Secrets/ConfigMaps/Pods) |
| `k8sDiscoveryCollector.schedule` | `"*/15 * * * *"` | Cron schedule for Kubernetes CI auto-discovery |
| `k8sDiscoveryCollector.environment` | `""` | Target ControlHub environment ID, slug, or name (required when enabled) |
| `k8sDiscoveryCollector.clusterName` | `""` | Logical Kubernetes cluster identifier |
| `k8sDiscoveryCollector.namespaces` | `""` | Optional comma-separated DNS-1123 namespaces (empty discovers cluster-wide) |
| `k8sDiscoveryCollector.maxItems` | `500` | Maximum discovered CIs per run (`1..500`; truncation marks `collectorScanResult=incomplete`) |
| `k8sDiscoveryCollector.autoConfirm` | `true` | Automatically confirm previewed ingestion when conflict-free |
| `k8sDiscoveryCollector.createClusterRole` | `false` | Opt-in least-privilege read-only `ClusterRole`/`ClusterRoleBinding` (`get`/`list` on `nodes`, `services`, `deployments`, `statefulsets`, `ingresses` only) bound strictly to the dedicated discovery `ServiceAccount` |
| `k8sDiscoveryCollector.serviceAccount.create` | `true` | Provision a dedicated `ServiceAccount` (`<fullname>-k8s-discovery`) isolating K8s API read credentials from the main ControlHub API server `Deployment` |
| `k8sDiscoveryCollector.serviceAccount.automount` | `true` | Mount the dedicated discovery `ServiceAccount` token on the CronJob pod only (main API server `serviceAccount.automount` remains `false`) |
| `k8sDiscoveryCollector.tokenSecretName` | `""` (`existingSecret`) | Secret holding the `chmp_` `inventory:ingest` Machine Credential bearer token |
| `k8sDiscoveryCollector.tokenSecretKey` | `"CONTROLHUB_COLLECTOR_TOKEN"` | Secret key injected into `CONTROLHUB_COLLECTOR_TOKEN` |
| `sqlExecution.workerEnabled` | `true` | Enable the built-in HA managed SQL change execution worker (`CONTROLHUB_SQL_EXEC_WORKER`) |
| `sqlExecution.allowPrivate` / `allowCidrs` | `true` / `""` | SSRF policy for managed SQL target DBs and optional DeltaScope Server (`CONTROLHUB_SQL_EXEC_ALLOW_*`) |
| `sqlExecution.deltascope.enabled` | `false` | Opt-in SSRF-guarded HTTP audit integration with DeltaScope Server (`POST /v1/audit`) |
| `sqlExecution.deltascope.baseUrl` | `""` | DeltaScope Server base URL (`https://` required in production; injected as `CONTROLHUB_DELTASCOPE_BASE_URL`) |
| `sqlExecution.deltascope.preset` / `timeout` | `"safety"` / `"3s"` | DeltaScope audit preset (`safety`, `standard`, `strict`) and bounded HTTP timeout (`100ms..5s`) |
| `sqlExecution.deltascope.apiTokenSecretName` / `apiTokenSecretKey` | `"controlhub-deltascope-secret"` / `"CONTROLHUB_DELTASCOPE_API_TOKEN"` | Dedicated Secret and key injected into `CONTROLHUB_DELTASCOPE_API_TOKEN` when enabled (NEVER put in `existingSecret`) |
| `ddlRunner.enabled` | `false` | Deploy optional pull-mode `controlhub-ddl-runner` `Deployment` for MySQL `gh-ost v1.1.11` and `binlogviz flashback` jobs |
| `ddlRunner.replicas` | `1` | Replica count for the optional `controlhub-ddl-runner` `Deployment` (`0` cleanly scales to zero) |
| `ddlRunner.image.repository` / `tag` | `ghcr.io/fanduzi/controlhub-ddl-runner` / `""` (`v<appVersion>`) | Container image for `controlhub-ddl-runner` (non-root `65532:65532`, read-only rootfs + `emptyDir` `/tmp`) |
| `ddlRunner.tokenSecretName` / `tokenSecretKey` | `"controlhub-ddl-runner-secret"` / `"CONTROLHUB_DDL_RUNNER_TOKEN"` | Dedicated Secret and key holding the `chdr_<64-hex>` runner bearer token (NEVER put in `existingSecret`) |
| `ddlRunner.imageDigest` | `""` | Optional pinned digest presented via `X-ControlHub-Runner-Image-Digest` |
| `ddlRunner.allowInsecureLocalDev` | `false` | Allow plain `http://` ControlHub URLs for local dev / in-cluster non-TLS testing ONLY |

## Built-In Read-Only Health Collector CronJob

To schedule read-only TCP reachability probes for all active `database_instance` CIs without granting database credentials:

1. Create a ControlHub Machine Credential scoped strictly to `inventory:read` and `health:write`.
2. Store the token in `controlhub-secrets` (or a dedicated Secret referenced by `healthCollector.tokenSecretName`) under key `CONTROLHUB_COLLECTOR_TOKEN`.
3. Enable the CronJob:

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.13.1 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set healthCollector.enabled=true
```

## Built-In Read-Only Kubernetes Auto-Discovery CronJob

To continuously reconcile Kubernetes nodes (`host`), Deployments/StatefulSets (`service`), Services (`virtual_ip`), and Ingresses (`domain_name`) into ControlHub without ever reading Secrets, ConfigMaps, or Pods:

1. Create a ControlHub Machine Credential scoped to `inventory:ingest` (plus `inventory:read` if passing an environment slug instead of numeric ID).
2. Store the token in `controlhub-secrets` (or a dedicated Secret via `k8sDiscoveryCollector.tokenSecretName`) under key `CONTROLHUB_COLLECTOR_TOKEN`.
3. Enable the CronJob (optionally with `k8sDiscoveryCollector.createClusterRole=true` to provision the read-only ClusterRole):

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.13.1 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set k8sDiscoveryCollector.enabled=true \
  --set k8sDiscoveryCollector.environment=production \
  --set k8sDiscoveryCollector.clusterName=prod-us-east-1 \
  --set k8sDiscoveryCollector.createClusterRole=true
```

## External Envelope KMS (Vault Transit / AWS KMS / HTTP KMS)

ControlHub supports envelope-encrypted data keys (`ev1.`) backed by HashiCorp Vault Transit, AWS KMS, or a generic HTTP KMS without adding external vendor SDKs. Supply all KMS secrets strictly inside `existingSecret` (for example `CONTROLHUB_KMS_VAULT_TOKEN`, `CONTROLHUB_KMS_AWS_ACCESS_KEY_ID` + `CONTROLHUB_KMS_AWS_SECRET_ACCESS_KEY`, or `CONTROLHUB_KMS_HTTP_TOKEN`) and configure non-secret routing under `kms:`:

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.13.1 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set kms.provider=vault_transit \
  --set kms.vault.addr=https://vault.vault.svc.cluster.local:8200 \
  --set kms.vault.mount=transit \
  --set kms.vault.key=controlhub-master
```

For Kubernetes Vault Agent Injector sidecars, set `kms.vault.tokenFile=/vault/secrets/token` and (if talking to `127.0.0.1`) `kms.allowLoopback=true`.

## Optional SQL Execution Companions (DeltaScope Server & Pull-Mode `controlhub-ddl-runner`)

Base ControlHub deploys as a single binary (`dml_single_tx`, `dml_batched`, `mysql_instant`, `mysql_inplace`, `pg_safe_ddl`, and `tidb_native_ddl` all run in-process with zero companions required). Optionally enable DeltaScope Server SQL auditing and/or the pull-mode `controlhub-ddl-runner` Deployment (`gh-ost v1.1.11` + `binlogviz flashback`).

> **Isolate companion tokens in dedicated Secrets**: Do **not** place `CONTROLHUB_DELTASCOPE_API_TOKEN` or `CONTROLHUB_DDL_RUNNER_TOKEN` inside `existingSecret` (`envFrom` imports `existingSecret` into API server and migration Job pods). Create dedicated Secrets instead:

```bash
# Optional DeltaScope token Secret (only needed if DeltaScope requires API auth):
kubectl create secret generic controlhub-deltascope-secret \
  --namespace controlhub \
  --from-literal=CONTROLHUB_DELTASCOPE_API_TOKEN='<deltascope-token>'

# Dedicated DDL runner token Secret (issued once under Settings -> DB Execution -> DDL Runners):
kubectl create secret generic controlhub-ddl-runner-secret \
  --namespace controlhub \
  --from-literal=CONTROLHUB_DDL_RUNNER_TOKEN='chdr_<64-hex>'

helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.13.1 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set sqlExecution.deltascope.enabled=true \
  --set sqlExecution.deltascope.baseUrl=https://deltascope.internal:8090 \
  --set ddlRunner.enabled=true \
  --set ddlRunner.imageDigest=sha256:<64-hex-digest>
```

The `controlhub-ddl-runner` pod runs strictly non-root (`65532:65532`), `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, with distinct pod selector labels (isolated from the API `Service` and `PodDisruptionBudget`), an ephemeral `emptyDir` mounted at `/tmp` (`CONTROLHUB_DDL_RUNNER_WORK_DIR=/tmp/ddl-runner-work`), and `CONTROLHUB_DDL_RUNNER_TOKEN` injected strictly from `ddlRunner.tokenSecretName`.

## Observability Pack

Pair this chart with the Prometheus alerting rules (11 groups / 35 rules) and Grafana dashboard (`version: 7`, 39 panels across 10 collapsible rows) in `deploy/observability/`.
