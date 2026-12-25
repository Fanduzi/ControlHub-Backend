# Day-1 Company Onboarding Playbook (`v1.23.0`)

This guide walks platform, SRE, and DBA teams through deploying ControlHub `v1.23.0` in production and onboarding an organization's real infrastructure, databases, alerts, and local AI assistants — step by step.

> Looking for a 5-minute local evaluation first? Use the **non-production 6-engine local playground** under [`deploy/demo/`](../deploy/demo/README.md) before touching production credentials.

---

## Onboarding Checklist at a Glance

Administrators can track live workspace progress at any time in the Console Onboarding Hub or via `GET /admin/onboarding/summary` (fresh admin operator session only, `Cache-Control: no-store`, zero secrets returned):

1. **Deploy Control Plane**: Production Compose, Kubernetes Helm (`1.23.0`), or Linux VM `systemd` + `controlhub doctor --json`.
2. **Lock Down Identity & Governance**: OIDC/SSO, Teams & Scoped RBAC, MFA policy, and Managed Vault / External Envelope KMS.
3. **Turn On Automated CMDB Discovery**: Kubernetes (`collect k8s`), Cloud (`collect cloud`), Linux Hosts (`collect host`), and Git Service Catalog (`controlhub-catalog-sync`).
4. **Connect Databases & Governance**: MySQL, TiDB, PostgreSQL, Redis, MongoDB, ClickHouse + Live Diagnostics + PII Auto-Discovery + Pull-Mode `controlhub-ddl-runner`.
5. **Wire Observability, Alerts & IM Approvals**: Prometheus `/metrics`, Alertmanager intake, Deployment Investigation, Feishu/DingTalk/WeCom/Slack interactive approvals, and Daily DB Health Digest.
6. **Roll Out Local BYOA AI**: One-click `controlhub-agent-bridge` + 38-tool `controlhub-mcp` (including `get_incident_forensics` and `get_db_workload_attribution`) with per-developer personal read-only/draft tokens.

---

## Phase 1: Production Deployment

ControlHub ships as a single static pure-Go binary (`CGO_ENABLED=0`) and non-root `FROM scratch` container image (`ghcr.io/fanduzi/controlhub:v1.23.0`) embedding the Console SPA, Go Console BFF, and Goose SQL migrations. **Migrations never run automatically on server startup.**

### Option A: Zero-K8s Production Docker Compose (`deploy/compose/`)

```bash
cd deploy/compose

# 1. Generate 0600 CSPRNG secrets & prometheus-metrics.token (never prints secrets)
docker run --rm -u "$(id -u):$(id -g)" -v "$(pwd):/out" \
  ghcr.io/fanduzi/controlhub:v1.23.0 \
  init --mode compose --out /out --console-origin https://controlhub.example.com

# 2. Boot MySQL 8.0 + one-shot migrate + ControlHub + Caddy HTTPS
#    (add `--profile observability` for Prometheus + Alertmanager + Grafana)
docker compose up -d

# 3. Bootstrap the first global admin explicitly (no default passwords exist)
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-unique-password>" \
  docker compose run --rm --no-deps \
    -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \
    controlhub bootstrap-admin

# 4. Run full production health & security self-check
docker compose exec controlhub /controlhub doctor --json
```

### Option B: Kubernetes OCI Helm Chart (`1.23.0`)

First create the `controlhub-secrets` Kubernetes Secret containing `DATABASE_DSN`, `JWT_SECRET`, `CONTROLHUB_BFF_SESSION_KEY`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, **required `CONTROLHUB_METRICS_TOKEN`** (when `metrics.enabled=true`, leaving `CONTROLHUB_METRICS_TOKEN` unset skips bearer authentication on `/metrics`), and optional `CONTROLHUB_OIDC_CLIENT_SECRET` (see [`charts/controlhub/README.md`](../charts/controlhub/README.md)), then install:

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.23.0 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_ENVIRONMENT=production \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com \
  --set env.CONTROLHUB_PG_HTTP_ENTRIES=on \
  --set metrics.enabled=true \
  --set metrics.serviceMonitor.bearerTokenSecret.name=controlhub-secrets
```

> **Ingress & `/metrics` exposure**: The chart's default `ingress` (disabled by default; `path: /`, `pathType: Prefix` when enabled) forwards `/metrics` to the ControlHub service unless you explicitly block `/metrics` at your Ingress controller or WAF. Always populate `CONTROLHUB_METRICS_TOKEN` in `controlhub-secrets` when `metrics.enabled=true` (never use `env.CONTROLHUB_METRICS_ENABLED`, which duplicates the chart's `metrics.enabled` env entry), or set `--set metrics.enabled=false` if you do not scrape `/metrics`.

Verify the Helm pre-upgrade migration hook succeeded and run `controlhub doctor`:

```bash
kubectl -n controlhub exec deploy/controlhub -- /controlhub doctor --json
```

### Option C: Hardened Linux VM (`deploy/systemd/`)

Follow the same user/database/env provisioning sequence as [`deploy/systemd/README.md`](../deploy/systemd/README.md):

```bash
VERSION="v1.23.0"
gh attestation verify "controlhub_${VERSION}_linux_amd64.tar.gz" --repo Fanduzi/ControlHub-Backend
tar -xzf "controlhub_${VERSION}_linux_amd64.tar.gz" controlhub
sudo install -o root -g root -m 0755 controlhub /usr/local/bin/controlhub

# 1. Create dedicated unprivileged system user and directories
sudo useradd --system --home-dir /var/lib/controlhub --shell /usr/sbin/nologin controlhub
sudo install -d -o controlhub -g controlhub -m 0750 /etc/controlhub /var/lib/controlhub

# 2. Provision MySQL 8.0+ database & user before generating the env file:
#    CREATE DATABASE controlhub CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
#    CREATE USER 'controlhub'@'127.0.0.1' IDENTIFIED BY '<strong-mysql-password>';
#    GRANT ALL PRIVILEGES ON controlhub.* TO 'controlhub'@'127.0.0.1';
#    FLUSH PRIVILEGES;

# 3. Generate 0600 secrets + systemd unit with the matching --dsn, then install with strict ownership
TMP_INIT="$(mktemp -d)"
/usr/local/bin/controlhub init --mode systemd --out "$TMP_INIT" \
  --console-origin https://controlhub.example.com \
  --dsn 'controlhub:<strong-mysql-password>@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4'
sudo install -o controlhub -g controlhub -m 0600 "$TMP_INIT/controlhub.env" /etc/controlhub/controlhub.env
sudo install -o root -g root -m 0644 "$TMP_INIT/controlhub.service" /etc/systemd/system/controlhub.service
rm -rf "$TMP_INIT"

# 4. Source /etc/controlhub/controlhub.env as user controlhub for migrate, bootstrap, and doctor
sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub migrate up'
sudo -u controlhub sh -c '
  set -a && . /etc/controlhub/controlhub.env && set +a
  BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
  BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  /usr/local/bin/controlhub bootstrap-admin
'
sudo -u controlhub sh -c 'set -a && . /etc/controlhub/controlhub.env && set +a && /usr/local/bin/controlhub doctor --json'
sudo systemctl daemon-reload && sudo systemctl enable --now controlhub.service
```

See [`deploy/systemd/README.md`](../deploy/systemd/README.md) for Caddy/Nginx reverse proxy setup and single-binary upgrades.

---

## Phase 2: Identity & Governance

### 1. OIDC / Enterprise SSO (Optional)

ControlHub supports Authorization Code + PKCE (`S256`) + JWKS (`RS256`/`ES256`) directly in the embedded Go Console BFF — compatible with Okta, Keycloak, Microsoft Entra ID, Google Workspace, and Dex:

```dotenv
CONTROLHUB_OIDC_ISSUER=https://idp.example.com/realms/company
CONTROLHUB_OIDC_CLIENT_ID=controlhub-web
CONTROLHUB_OIDC_CLIENT_SECRET=<client-secret>
CONTROLHUB_OIDC_DISPLAY_NAME="Company SSO"

# Optional group-to-role & group-to-team sync
CONTROLHUB_OIDC_GROUPS_CLAIM=groups
CONTROLHUB_OIDC_ADMIN_GROUPS=platform-admins,sre-leads
CONTROLHUB_OIDC_EDITOR_GROUPS=backend-engineers,dba-team
CONTROLHUB_OIDC_VIEWER_GROUPS=engineering-readonly
CONTROLHUB_OIDC_TEAM_GROUPS_MAP=payments-eng=payments-team,data-eng=data-platform
```

> Verified OIDC emails bind strictly to pre-provisioned active ControlHub accounts (`POST /admin/users`); unknown external accounts are never auto-created with privileges.

### 2. Teams, Scoped RBAC & MFA Policy

- **Roles**: `admin` (global administration & approvals), `editor` (read + governed query + SQL change drafts + runbooks within assigned scope), `viewer` (read-only inventory, topology, dashboards, governed SELECT execution; cannot mutate or issue personal tokens).
- **Scoped Access**: Create teams under **Settings → Teams** (`POST /admin/teams`), assign `(environmentId, ownerId)` scope rules (`PUT /admin/teams/{id}/scopes`), and set non-platform operators to `accessMode: "scoped"`. Every inventory, incident, change, diagnostic, and query surface re-checks live `AccessScope` on every request.
- **MFA Policy**: Enroll your first admin's TOTP authenticator (`/me/mfa/totp/enroll` + save the 8 one-time recovery codes offline), then enable `requireMfaForAdmins` and `requireMfaForProductionAccess` under **Settings → Security Policy** (`PUT /admin/security-policy`). Break-glass recovery is available via `controlhub reset-mfa --email <user>`.

### 3. Managed Credential Vault & External Envelope KMS

ControlHub seals all 10 sensitive secret tables (Query Vault credentials, Diagnostics credentials, SQL Execution credentials, Webhooks, Alert Integrations, IM Callbacks, CI Integrations, GitOps Integrations, Runbook Targets, and User TOTP secrets) with AAD-bound AES-256-GCM.

- **Local Vault Key (`cv1.`)**: Back up `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` offline. Rotate zero-downtime with `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS` + `controlhub vault rewrap` (or `POST /admin/security/vault/rewrap`).
- **External Envelope KMS (`ev1.`)**: For HashiCorp Vault Transit, AWS KMS, or custom HTTP KMS, configure `CONTROLHUB_KMS_PROVIDER=vault_transit|aws_kms|http_kms`, verify with `POST /admin/security/kms-test` and `controlhub doctor --json`, then rewrap all 10 tables via `POST /admin/security/vault/rewrap`.

---

## Phase 3: Automated Asset Discovery (CMDB)

Create dedicated service Machine Principals (**Settings → Machine Principals**) with strictly scoped `chmp_` tokens (`inventory:ingest`, plus `inventory:read` if resolving `--environment` by slug). **Always pass tokens via `CONTROLHUB_COLLECTOR_TOKEN` environment variables — never CLI flags.**

### 1. Kubernetes Discovery (`controlhub collect k8s`)

Apply the minimal read-only RBAC and CronJob below (or enable `k8sDiscoveryCollector.enabled=true` in the Helm chart, which provisions a dedicated `ServiceAccount` isolated from the ControlHub API Deployment):

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: controlhub-k8s-discovery
  namespace: controlhub
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: controlhub-k8s-discovery-reader
rules:
  - apiGroups: [""]
    resources: ["nodes", "services"]
    verbs: ["get", "list"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: controlhub-k8s-discovery-reader
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: controlhub-k8s-discovery-reader
subjects:
  - kind: ServiceAccount
    name: controlhub-k8s-discovery
    namespace: controlhub
---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: controlhub-k8s-discovery
  namespace: controlhub
spec:
  schedule: "*/15 * * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      backoffLimit: 1
      template:
        spec:
          serviceAccountName: controlhub-k8s-discovery
          restartPolicy: Never
          containers:
            - name: collector
              image: ghcr.io/fanduzi/controlhub:v1.23.0
              args:
                - collect
                - k8s
                - --server-url=https://controlhub.example.com
                - --environment=prod
                - --cluster-name=prod-eks-us-east-1
                - --auto-confirm
              env:
                - name: CONTROLHUB_COLLECTOR_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: controlhub-k8s-collector-token
                      key: token
              securityContext:
                runAsNonRoot: true
                readOnlyRootFilesystem: true
                allowPrivilegeEscalation: false
                capabilities:
                  drop: ["ALL"]
```

### 2. Cloud Discovery (`controlhub collect cloud`)

Pure-Go, zero-SDK discovery for **AWS** (EC2, RDS, ElastiCache, ALB/NLB), **Aliyun** (ECS, RDS, Redis, SLB), and **TencentCloud** (CVM, CDB, Redis, CLB). Supply read-only cloud IAM credentials strictly via environment variables:

```bash
# AWS example (preview first with --dry-run, then --auto-confirm)
export CONTROLHUB_COLLECTOR_TOKEN="chmp_..."
export AWS_ACCESS_KEY_ID="..."
export AWS_SECRET_ACCESS_KEY="..."
controlhub collect cloud \
  --provider=aws \
  --region=us-east-1 \
  --account-label=prod-main \
  --server-url=https://controlhub.example.com \
  --environment=prod \
  --auto-confirm

# Aliyun example (uses ALIBABA_CLOUD_ACCESS_KEY_ID / ALIBABA_CLOUD_ACCESS_KEY_SECRET)
controlhub collect cloud \
  --provider=aliyun \
  --region=cn-hangzhou \
  --server-url=https://controlhub.example.com \
  --environment=prod \
  --auto-confirm

# TencentCloud example (uses TENCENTCLOUD_SECRET_ID / TENCENTCLOUD_SECRET_KEY)
controlhub collect cloud \
  --provider=tencent \
  --region=ap-guangzhou \
  --server-url=https://controlhub.example.com \
  --environment=prod \
  --auto-confirm
```

### 3. Linux Host Discovery (`controlhub collect host`)

Run periodically on bare-metal or VM hosts (`--scan-result=incomplete` is the safe multi-host default so one host never marks peer hosts missing):

```bash
CONTROLHUB_COLLECTOR_TOKEN="chmp_..." \
controlhub collect host \
  --server-url=https://controlhub.example.com \
  --environment=prod \
  --scan-result=incomplete \
  --auto-confirm
```

### 4. Git Service Catalog (`controlhub-catalog-sync`)

For declarative Git-backed service ownership and database dependency sync, issue a dedicated `inventory:catalog-sync` machine principal, pin its numeric ID via `CONTROLHUB_CATALOG_COLLECTOR_ID=<id>`, and run `controlhub-catalog-sync --repo <path> --ref HEAD` from CI (see [`docs/git-service-catalog.md`](git-service-catalog.md)).

---

## Phase 4: Connecting Databases & Governance

### 1. Register Database Instances & Seal Least-Privilege Vault Credentials

1. Ensure each database instance exists as a `database_instance` CI with accurate `host`, `port`, `engine`, and `environment`.
2. Provision dedicated **least-privilege read-only** database accounts (never reuse root/DBA/application-write accounts):
   - **MySQL / TiDB**: `GRANT SELECT ON <db>.* TO 'ch_ro'@'%';`
   - **PostgreSQL 14–17**: `GRANT CONNECT ON DATABASE <db> TO ch_ro; GRANT USAGE ON SCHEMA <schema> TO ch_ro; GRANT SELECT ON ALL TABLES IN SCHEMA <schema> TO ch_ro;` (and set `CONTROLHUB_PG_HTTP_ENTRIES=on` on the ControlHub server; see [`docs/production-rollout-pg.md`](production-rollout-pg.md)).
   - **Redis 8**: TLS + dedicated ACL user with `-@all +multi +exec +discard +watch +unwatch +exists +getrange +hstrlen +hget +type +ttl +lrange +hscan +sscan +zrange +slowlog|get` and explicit `%R~<prefix>` patterns (see [`docs/redis-worksheet.md`](redis-worksheet.md)).
   - **MongoDB 8**: TLS + custom role with `find` only on approved collections (see [`docs/mongo-worksheet.md`](mongo-worksheet.md)).
   - **ClickHouse 26**: Native TLS (`9440`) + immutable budgeted read-only profile (`readonly=1`, `allow_ddl=0`, `max_execution_time<=5`, `max_rows_to_read<=100000`, `max_memory_usage<=128MiB`, `*_overflow_mode='throw'`; see [`docs/clickhouse-preview.md`](clickhouse-preview.md)).
3. Store encrypted DSNs in **Settings → Credential Vault** (`PUT /admin/query-credential-secrets/{credentialRef}`):
   - MySQL/TiDB: `ch_ro:<pass>@tcp(<host>:3306)/<db>?parseTime=true&charset=utf8mb4`
   - PostgreSQL: `postgres://ch_ro:<pass>@<host>:5432/<db>?sslmode=verify-full`
   - Redis: `rediss://ch_ro:<pass>@<host>:6379/0`
   - MongoDB: `mongodb://mongo_ro:<pass>@<host>:27017/<db>?authSource=<db>`
   - ClickHouse: `clickhouses://ch_ro:<pass>@<host>:9440/<db>`
4. Bind SQL targets via **Query Targets → Configure Credential** (`PUT /query-targets/{id}/credential`, with `?database=<db>` + `defaultSchema` for PostgreSQL) and Redis/MongoDB/ClickHouse targets via **Settings → Workbook Engines** (`PUT /admin/workbook-engines/{resourceId}`).

### 2. Run PII Auto-Discovery & Configure Disclosure Policies

ControlHub enforces **fail-closed column disclosure**: unconfigured columns are blocked from query output until explicitly classified as `raw_copy_allowed` or `masked_no_copy`.

1. Annotate cryptic business columns in **Data Dictionary** (`PUT /schema-catalog/notes`) with human descriptions or tags (e.g. `"PII"`).
2. Open **Settings → Disclosure Policies → Auto-Discover PII** (`POST /admin/query-disclosure-policies/discover`) to classify sensitive columns across schema metadata + dictionary notes with zero user-row reads.
3. Review findings and click **Apply Suggestions** (`POST /admin/query-disclosure-policies/apply-suggestions`) to bulk-mask sensitive columns (`masked_no_copy`). When engineers need time-boxed plaintext access, they submit an audited **Temporary Reveal Request** (`15m–4h`, human-only, MFA-gated in production).

### 3. Enable Live Database Diagnostics & SQL Audit Rules

- Provision isolated `diagnostic_ro` accounts (MySQL: `PROCESS, REPLICATION CLIENT, SELECT ON performance_schema.*`; PostgreSQL: `pg_monitor` + `pg_stat_statements`) under **Settings → DB Diagnostics** (`POST /admin/db-diagnostic-credentials` + `POST /admin/db-diagnostic-targets`).
- Tune per-environment SQL lint policies across the 23 built-in rules under **Settings → SQL Audit Rules** (`PUT /admin/sql-audit-rules` or apply `dev_relaxed` / `staging_standard` / `prod_strict` presets).

### 4. Deploy Pull-Mode `controlhub-ddl-runner` (Online DDL / Flashback / `pg_repack`)

For large-table MySQL `gh-ost` online schema migrations, `binlogviz` flashback rollbacks, and PostgreSQL `pg_repack` bloat reclamation:

1. Register a runner under **Settings → DB Execution → DDL Runners** (`POST /admin/db-ddl-runners`) scoped to explicit target `allowedResourceIds` and `allowedModes` (`mysql_ghost`, `binlogviz_flashback`, `pg_repack`), and copy its one-time `chdr_` token.
2. For MySQL `gh-ost` and `binlogviz_flashback`, deploy the stock `ghcr.io/fanduzi/controlhub-ddl-runner:v1.23.0` image via `deploy/compose --profile ddl-runner` or Helm with a dedicated runner token Secret (never inside `existingSecret`):

```bash
kubectl create secret generic controlhub-ddl-runner-secret \
  --namespace controlhub \
  --from-literal=CONTROLHUB_DDL_RUNNER_TOKEN='chdr_<64-hex>'

helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.23.0 \
  --namespace controlhub \
  --set existingSecret=controlhub-secrets \
  --set ddlRunner.enabled=true \
  --set ddlRunner.tokenSecretName=controlhub-ddl-runner-secret
```

3. **PostgreSQL `pg_repack` binary requirement**: The stock `Dockerfile.ddl-runner` image bundles `gh-ost` and `binlogviz` only and intentionally omits `pg_repack` because the `pg_repack` client binary must match the target PostgreSQL server major version (PG 14–17). To run `pg_repack` jobs, build a custom runner image containing the version-matched `pg_repack` client or run `controlhub-ddl-runner` directly on a Linux host with `pg_repack` installed, and verify the runner heartbeat reports a non-empty `pg_repack` version before assigning `pg_repack` jobs:

```bash
CONTROLHUB_URL="https://controlhub.example.com" \
CONTROLHUB_DDL_RUNNER_TOKEN="chdr_..." \
  controlhub-ddl-runner \
    --gh-ost-binary=/usr/local/bin/gh-ost \
    --binlogviz-binary=/usr/local/bin/binlogviz \
    --pg-repack-binary=/usr/bin/pg_repack
```

---

## Phase 5: Observability, Alerting & IM Closed-Loop Approvals

### 1. Prometheus `/metrics` & Pre-Built Grafana Dashboard

- Enable `CONTROLHUB_METRICS_ENABLED=on` + a non-empty `CONTROLHUB_METRICS_TOKEN=<secret>` for zero-DB-scrape exposition at `GET /metrics` (an empty `CONTROLHUB_METRICS_TOKEN` skips bearer authentication). Never expose `/metrics` publicly: `deploy/compose/Caddyfile` explicitly blocks external `/metrics` requests with `403`, whereas the Helm chart's default `Ingress` (`/` `Prefix`) routes `/metrics` to the ControlHub API unless explicitly denied at your Ingress controller or WAF.
- Import `deploy/observability/prometheus-rules.yml` (or `prometheus-alerts.yaml` for PrometheusRule CRD) and `deploy/observability/grafana-dashboard.json` (`deploy/compose --profile observability` auto-provisions both).

### 2. Alertmanager Inbound Webhooks & Incidents

1. Create an inbound alert channel under **Settings → Alert Integrations** (`POST /admin/alert-integrations`) and save the generated `integrationKey` and one-time `chai_` secret.
2. Add a webhook receiver in Alertmanager pointing to `https://controlhub.example.com/api/v1/alert-webhooks/<integrationKey>` with `Authorization: Bearer <chai_secret>` (see `deploy/compose/alertmanager.yml`).
3. Configure On-Call Schedules (`/oncall/schedules`) and Escalation Policies (`/escalation-policies`) so P1/P2 incidents page the active responder automatically.

### 3. Deployment Investigation & Prometheus Rollups

Enable service deployment receipts and automated latency/error-rate rollups:

```dotenv
CONTROLHUB_DEPLOYMENT_INVESTIGATION=on
CONTROLHUB_INVESTIGATION_PROMETHEUS_URL=https://prometheus.internal:9090
CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN=<readonly-bearer-token>
CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC=http_request_duration_seconds_bucket
CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC=http_requests_total
```

Create a CI/CD webhook channel (`POST /admin/ci-integrations`) for GitHub Actions, GitLab CI, or ArgoCD so every deployment records an immutable receipt automatically.

### 4. Feishu / DingTalk / WeCom / Slack Webhooks, Interactive Approvals & Daily Digest

- **Outbound Governance Webhooks**: Add Slack, Feishu, DingTalk, or WeCom channels under **Settings → Webhooks** (`POST /admin/webhooks`) subscribing to `incident.triggered`, `change.submitted`, `query_access_request.submitted`, `data_export.submitted`, and `db.health_digest`.
- **Interactive Approval Cards (Non-Prod Closed Loop)**: Register a signed inbound callback channel (`POST /admin/im-callbacks` with mandatory `expectedTenantId`) and map verified operators (`POST /admin/im-identities`). Non-production low/medium approvals can be approved directly from Feishu/DingTalk/WeCom/Slack cards; production, global, and high/critical requests remain strictly Console + MFA only.
- **Daily DB Health Digest**: Create a built-in HA schedule (`POST /ops/schedules` with `jobKind: "db_health_digest"`, e.g. `0 9 * * *` in your team's IANA timezone) to push daily DB health, top slow SQL, open incidents, and pending approvals to your DBA channel.

---

## Phase 6: Local BYOA AI Rollout (`agent-bridge` + 38-Tool `controlhub-mcp`)

ControlHub **never hosts LLMs on the server** and **never exposes database credentials to AI models**. Developers pair the Console with their own local **Codex**, **Pi Coding Agent**, or **ACP** runtime via loopback-only `controlhub-agent-bridge` + `controlhub-mcp`:

1. **Enable Personal Tokens** (for non-production AI query & SRE workflows): Set `CONTROLHUB_PERSONAL_QUERY_TOKENS=on` on the ControlHub server (administrators can also self-host bridge/MCP binaries from `CONTROLHUB_AGENT_BRIDGE_BIN_DIR` for air-gapped environments).
2. **Developer One-Click Install**: Each developer opens **AI Assistant → Connect Local Bridge** in the Console and runs the generated installer (`GET /agent-bridge/install.sh` on macOS/Linux or `GET /agent-bridge/install.ps1` on Windows), which co-installs `controlhub-agent-bridge` and `controlhub-mcp` as a loopback-only (`127.0.0.1:4318`) user daemon.
3. **Scoped Personal Token**: Developers mint a short-lived personal `chmp_` token under **Profile → Personal Tokens** (`POST /me/machine-principals`, max 90 days) with only the scopes they need (`inventory:read`, `relations:read`, `governed-select`, `investigations:read`, `investigations:draft`, `ops:read`, `postmortem:draft`, `sql_change:draft`, `query_access:request`) and configure MCP live via the Console pairing dialog (`POST /v1/mcp/configure`).
4. **Enforced Guardrails**: Every MCP tool call is authenticated as the developer's personal principal, bounded by per-owner call/row budgets, blocked on production SQL execution, and strictly redacted on masked/unconfigured columns. Terminal personal SQL/workbook query executions appear in `GET /me/ai-query-executions`, while non-query governance operations (such as change drafts, access requests, or postmortem drafts) are recorded in operation-specific audit events (`/audits`); read-only inventory reads such as `list_resources` do not create query execution records.

See [`docs/byoa-agent-bridge.md`](byoa-agent-bridge.md) and [`docs/personal-query-mcp.md`](personal-query-mcp.md) for detailed configuration and troubleshooting.
