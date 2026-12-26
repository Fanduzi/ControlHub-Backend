# ControlHub

**English** | [简体中文](README.zh-CN.md)

**Single-binary zero-trust CMDB, 6-engine read-only query workbench, governed SQL change control plane, and BYOA (Bring Your Own Agent) database troubleshooting platform.**

ControlHub ships as a single static pure-Go binary (`CGO_ENABLED=0`) and non-root `FROM scratch` Docker image (`ghcr.io/fanduzi/controlhub`) that embeds the Vite 8 + React 19 Console SPA (`go:embed`), built-in Go Console BFF, and Goose SQL migrations — **zero Node.js runtime in production**.

## Closed-Loop Architecture

```mermaid
flowchart LR
    OP["Operators (Console / CLI / IM)"] --> BFF["Single-Binary Go Server + Embedded SPA & BFF"]
    AI["Local AI Assistants (BYOA Bridge / 42-Tool MCP)"] --> BFF
    BFF --> VAULT["10-Table AES-256-GCM Vault + External KMS"]
    BFF --> WB["6-Engine Governed Workbench (SQL / Charts / XLSX / Explorers)"]
    BFF --> CHG["SQL Lint + 3s Pre-Flight + Multi-Stage Approval + Cluster Lock"]
    BFF --> DIAG["Live DB Diagnostics + Auto-Forensics + Health Profile"]
    WB --> DB6["MySQL / TiDB / PostgreSQL / ClickHouse / Redis / MongoDB"]
    CHG --> RUNNER["Native Online DDL / AIMD Archive / Pull-Mode DDL Runner"]
    RUNNER --> DB6
    DIAG --> DB6
    DB6 --> OBS["Zero-DB-Scrape Metrics + Immutable Audit + Compliance Packs"]
    OBS --> OP
```

## Key Capabilities (`v1.25.0`)

| Area | What ships in `v1.25.0` |
| --- | --- |
| **Zero-Trust 6-Engine Query Workbench** | Governed read-only execution, Explain, schema autocomplete, **Pure-SVG Result Charts (`Table \| Transposed \| Chart`: Bar, Line, Area, Pie)** with masking/truncation guards, **Governed Zero-Dependency Streaming `.xlsx` (Excel) + CSV + NDJSON Data Exports** for **MySQL, TiDB, and PostgreSQL** (formula-neutralized, 64-bit integer lossless, 12 MiB deterministic Vault-sealed ZIPs, launchable in-place from the workbench), column-level disclosure masking with provenance & time-boxed **Temporary Plaintext Reveal Grants** (`15m–4h`), multi-replica active-query monitoring & cross-replica Kill Query, **Redis Prefix Tree Key Browser + Batch `TYPE`/`TTL`**, **MongoDB Governed Collection & Filtered Index Browser**, **ClickHouse Deep MergeTree Schema & Active Partition Explorer**, saved templates & team SQL snippets, and atomic history/audit across **MySQL, TiDB, PostgreSQL (14–17), ClickHouse, Redis, and MongoDB**. |
| **Data Dictionary, ER Diagram, Schema Diff & PII Discovery** | Global Data Dictionary search (`GET /schema-catalog/search`) with team business notes, tags, and personal favorite tables; live MySQL/TiDB & PostgreSQL database-wide ER diagrams with physical FK + inferred `*_id` edges and dialect-quoted JOIN snippets; cross-target **Schema Diff** with GitHub-style DDL snapshots & combined repair `ALTER` generation; and dictionary-enriched **PII Auto-Discovery** with one-click bulk `masked_no_copy` tightening. |
| **Governed SQL Changes, Pull-Runner DDL, Archiving & GitOps Rollouts** | Configurable per-environment **23-rule SQL Audit Engine** (`default`/`dev_relaxed`/`staging_standard`/`prod_strict`) + live two-tier read-only impact prechecks + 3-second concurrent Change Pre-Flight + multi-stage approval workflows + scheduled maintenance auto-execution; **Cluster-Wide Maintenance Mutex** (`db_cluster_maintenance_locks` with fail-safe `unknown_held` retention), managed SQL execution engine (bounded single-tx & batched throttled DML, **AIMD Throttled Data Archiving** `throttled_archive`, MySQL `INSTANT`/`INPLACE`, **`gh-ost` Orphan Shadow Table Discovery & Cleanup** `ghost_orphan_cleanup`, PG `CONCURRENTLY`/two-phase constraints, TiDB native DDL) + pull-mode `controlhub-ddl-runner` (**`gh-ost`**, **`binlogviz flashback`**, and **`pg_repack`**); GitOps SQL PR intake (`github_actions`/`gitlab_ci`/`generic`) and progressive multi-stage **SQL Rollout Pipelines** with canary gates & production Step-Up TOTP. |
| **Live DB Diagnostics, Alert Auto-Forensics & Write-Storm Attribution** | Isolated least-privilege live diagnostics across MySQL, TiDB, and PostgreSQL (sessions, locks, replication, optional BinlogServer & TiCDC feeds, controlled Step-Up kill remediation), **Alert Auto-Forensics Black Box** (`GET /incidents/{id}/forensics`, `POST /incidents/{id}/forensics/capture`) with deterministic 9-rule RCA & 90s storm cooldown, **Cross-Engine Table Workload & AST Write-Storm Attribution** (`GET /databases/{id}/workload` distinguishing write targets from read-only joined tables), **Cross-Engine Health Profile & Table Lifecycle Timeline**, **Top SQL Slow Query Digest** & index-change drafting, **PostgreSQL Maintenance Advisor** (table bloat, autovacuum, unused/missing indexes, **MultiXact wraparound**, per-table freeze age, and **`idle in transaction` depth**), and scheduled **Daily DB Health Digest** (`db_health_digest`). |
| **Enterprise Auth, Governance & SRE Operations** | Local Argon2id + RFC 6238 TOTP MFA (8 recovery codes, enforceable admin/prod MFA policy, `controlhub reset-mfa`), OIDC/SSO (PKCE `S256` + JWKS + group-to-role & group-to-team sync), `admin`/`editor`/`viewer` + Teams Scoped RBAC, **10-table AES-256-GCM Credential Vault & External Envelope KMS** (`vault_transit`/`aws_kms`/`http_kms`), SOC2/ISO27001 Compliance Posture & signed Evidence Pack ZIP exports, SSRF-protected outbound webhooks & signed **IM Interactive Approval Cards** (Feishu, DingTalk, WeCom, Slack), built-in HA Scheduler, pure-Go TLS Cert Scanner & **Expiry Radar**, authenticated Internal Status Page, On-Call rotations, Escalations, Incidents, Change Freeze/Maintenance Windows, and Governed Runbooks. |
| **CMDB, Auto-Discovery & Investigations** | Typed CI profiles (8 types), directed topology & blast-radius graph, bulk mutation preview/confirm, built-in read-only discovery collectors (`controlhub collect k8s`, `controlhub collect cloud` AWS/Aliyun/TencentCloud, `controlhub collect host`, `controlhub-catalog-sync`), deployment receipts, Prometheus latency/error-rate investigation runs, and admin Onboarding Hub readiness summary (`GET /admin/onboarding/summary`). |
| **BYOA Local Agent Bridge & 42-Tool MCP** | Full-stack **42-tool `controlhub-mcp`** governed read-only/draft MCP server (including `get_incident_forensics`, `get_db_workload_attribution`, `get_db_health_profile`, `get_table_lifecycle_timeline`, `run_change_preflight`, and `get_db_maintenance_status`) + loopback-only **`controlhub-agent-bridge` 2.1** connecting Console directly to local Codex, Pi Coding Agent, or ACP runtimes with one-click macOS/Linux/Windows installers and hot-reloadable MCP config — zero server-hosted LLMs and zero DB credentials exposed to models. |
| **Production Delivery & Observability** | Single binary + `FROM scratch` image (`controlhub init`, `controlhub doctor`, `controlhub healthcheck`, `/health`, `/readyz`, authenticated zero-DB-scrape Prometheus `/metrics`), 5-minute **6-Engine Local Playground** ([deploy/demo](deploy/demo/)), turnkey Zero-K8s Production Compose stack ([deploy/compose](deploy/compose/)) with Caddy TLS and `--profile observability`, hardened Linux VM `systemd` ([deploy/systemd](deploy/systemd/)), OCI Helm chart (`oci://ghcr.io/fanduzi/charts/controlhub:1.25.0`, [charts/controlhub](charts/controlhub/)), ready-to-import Prometheus alerts + Grafana dashboard ([deploy/observability](deploy/observability/)), and SLSA Build Provenance + SPDX SBOM + keyless Cosign attestations. |

## Feature Comparison

An objective comparison with widely used open-source database governance tools:

| Dimension | ControlHub (`v1.25.0`) | Bytebase | Archery | Yearning |
| --- | --- | --- | --- | --- |
| **License** | Apache-2.0 | MIT (OSS) / Enterprise (Commercial) | Apache-2.0 | AGPL-3.0 / Commercial |
| **Deployment & Runtime** | Single pure-Go static binary (`FROM scratch`, embedded SPA + BFF, MySQL 8 metadata only) | Go binary + Postgres metadata (OSS + paid Enterprise tiers) | Python/Django + Redis + Celery + MySQL + Inception/goInception | Go binary + MySQL (community & commercial editions) |
| **Read-Only Workbench & Engines** | 6 engines (**MySQL, TiDB, PostgreSQL, ClickHouse, Redis, MongoDB**) with AST/index/prefix guards, inline SVG charts, governed `.xlsx`/CSV/NDJSON export tickets (MySQL / TiDB / PostgreSQL), Redis tree + `TYPE`/`TTL`, Mongo index browser, CH partition explorer | Broad SQL engine catalog (MySQL, PG, Oracle, SQL Server, Snowflake, ClickHouse, etc.); SQL Editor with masking | Broad plugin catalog (MySQL, PG, Oracle, MSSQL, Redis, MongoDB, ClickHouse, etc.) | Primarily MySQL-focused SQL query & audit |
| **Column Masking & Reveal Governance** | Fail-closed default-blocked disclosure policies, column provenance, PII auto-discovery, time-boxed `15m–4h` temporary plaintext reveal grants | Data masking & access control (advanced governance in Enterprise tier) | Data masking plugins (Inception/dynamic masking) | Basic sensitive field masking |
| **DDL/DML Change Execution** | 23-rule SQL audit, 3s concurrent pre-flight, multi-stage workflows, cluster maintenance mutex, native `INSTANT`/`INPLACE`/PG `CONCURRENTLY`/TiDB DDL, AIMD throttled archiving, optional pull-mode `gh-ost` + `binlogviz flashback` + `pg_repack`, GitOps rollout pipelines | Mature GitOps CI/CD, 200+ SQL lint rules, batch rollouts, gh-ost/online DDL (many enterprise rules & SSO/KMS in paid tiers) | goInception/gh-ost/pt-osc execution + approval workflow | Built-in Go SQL audit & execution for MySQL |
| **Live Diagnostics & Incident Closed Loop** | Built-in CMDB topology, live MySQL/PG/TiDB diagnostics, Alert Auto-Forensics RCA, AST write-storm attribution, PG Maintenance Advisor, Health Profile, On-Call/Incidents/Runbooks/Status Page | Focuses on Database DevSecOps / schema CI/CD (external APM/incident stack needed) | Basic instance diagnostics/slow-log integration (no CMDB/incident/on-call loop) | Focuses on SQL audit & query (no diagnostics/incident loop) |
| **AI / MCP Security Model** | Zero server-hosted LLM keys; loopback **BYOA Agent Bridge** + **42-tool governed `controlhub-mcp`** with per-user scopes, budgets & zero DB credentials exposed | SQL Copilot / AI assistant integrations | Limited / community extensions | Limited / third-party LLM hooks |
| **Honest Trade-Offs** | No Oracle/SQL Server/Snowflake; newer ecosystem; non-SQL engines focus on governed read-only inspection rather than write migrations | Largest SQL engine matrix & GitOps maturity, but advanced enterprise governance/SSO/masking/KMS are commercial | Rich legacy engine coverage (Oracle/MSSQL), heavier Python/Celery ops footprint & weaker modern zero-trust/RBAC | Lightweight MySQL workflow, narrow engine breadth & limited SRE/diagnostic capabilities |

## Visual Showcase

Live `v1.25.0` Console captures from the 6-engine local playground (`1440×900`):

| Dual Workspaces & Database Fleet | Query Workbench Pure-SVG Chart & Footer-Aware AI Trigger |
| --- | --- |
| ![Dual Workspaces & Database Fleet](docs/screenshots/workspace-studio.png) | ![Query Workbench Pure-SVG Chart](docs/screenshots/workbench-chart-xlsx.png) |
| Dedicated `Database` and `SRE & Ops` workspace switcher with health score pills across MySQL, PG, TiDB, Redis, MongoDB, and ClickHouse. | Zero-dependency inline SVG Bar/Line/Area/Pie chart with governed column filtering, aggregation, and footer-aware floating AI trigger. |

| In-Workbench Governed `.xlsx` Export Dialog | Cross-Target Schema Diff Workbench |
| --- | --- |
| ![In-Workbench Governed XLSX Export Dialog](docs/screenshots/workbench-export-xlsx.png) | ![Cross-Target Schema Diff](docs/screenshots/schema-diff.png) |
| Submit governed Excel (`.xlsx` with frozen header, AutoFilter, formula neutralization) / CSV / NDJSON export tickets in-place without losing SQL context. | Live zero-row-read MySQL/TiDB/PostgreSQL schema drift comparison with side-by-side DDL synthesis and SHA-256 fingerprint. |

| SQL Change 3-Second Pre-Flight & Impact Precheck | Database Health Profile & Capacity Forecast |
| --- | --- |
| ![SQL Change 3-Second Pre-Flight](docs/screenshots/change-preflight.png) | ![Database Health Profile](docs/screenshots/db-diagnostics-health.png) |
| Concurrent 6-check pre-flight (SQL lint, maintenance windows, incidents, runtime health, cluster lock, blast radius) alongside immutable precheck evidence. | 5-dimension 0–100 health scoring, check availability matrix, linear capacity runway forecast, and 24h diurnal workload heat strip. |

> **Rolling out ControlHub across your company?** Follow the **[Day-1 Company Onboarding Playbook](docs/company-onboarding.md)** for production deployment, OIDC/KMS hardening, Kubernetes/Cloud/Host CMDB discovery, 6-engine DB onboarding, IM interactive approvals, and BYOA AI rollout.

## Quickstart

### Try Locally in 5 Minutes: 6-Engine Local Playground (`deploy/demo/`)

Want to explore all 6 real database engines (MySQL 8.0 + drifted staging for live Schema Diff, PostgreSQL 16 with ~48% bloat & unused index, TiDB 8.5, Redis 8 TLS, MongoDB 8 TLS, ClickHouse 26 TLS), PII Auto-Discovery, Diagnostics, and Governance locally? (**LOCAL PLAYGROUND ONLY — NOT FOR PRODUCTION**):

```bash
cd deploy/demo
./seed.sh
# Open http://localhost:18780
# Admin: admin@company.local / DemoAdmin!2026
# Dev:   dev@company.local   / DemoDev!2026
```

See [deploy/demo/README.md](deploy/demo/README.md) for the guided 5-minute tour and teardown command.

### Option 1: Zero-K8s Production Docker Compose Stack (Recommended)

Use the turnkey hardened Compose kit under [deploy/compose](deploy/compose/) (`mysql:8.0` internal-only, one-shot `migrate`, read-only non-root `controlhub`, Caddy automatic HTTPS, and optional `--profile observability` for Prometheus + Alertmanager + auto-provisioned 39-panel Grafana):

```bash
cd deploy/compose
# Generate 0600 CSPRNG secrets & prometheus-metrics.token (never prints secrets)
docker run --rm -u "$(id -u):$(id -g)" -v "$(pwd):/out" \
  ghcr.io/fanduzi/controlhub:v1.25.0 \
  init --mode compose --out /out --console-origin https://controlhub.example.com

# Core stack (or add `--profile observability` for Prometheus + Alertmanager + Grafana;
# on Linux hosts, grant Prometheus UID 65534 read-only access to the token file first:
#   sudo chown 65534:65534 prometheus-metrics.token && sudo chmod 0400 prometheus-metrics.token)
docker compose up -d

# Create the initial admin operator explicitly (no default passwords ship with ControlHub)
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  docker compose run --rm --no-deps \
    -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \
    controlhub bootstrap-admin

docker compose exec controlhub /controlhub doctor --json
```

See [deploy/compose/README.md](deploy/compose/README.md) for local `localhost` evaluation, Alertmanager self-routing, Vault Transit KMS evaluation, backups, and upgrades. (A minimal local dev compose file also remains at repo root `docker-compose.yml`.)

### Option 2: Kubernetes OCI Helm Chart

```bash
helm upgrade --install controlhub oci://ghcr.io/fanduzi/charts/controlhub \
  --version 1.25.0 \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com
```

See [docs/company-onboarding.md](docs/company-onboarding.md), [charts/controlhub/README.md](charts/controlhub/README.md), [deploy/compose/README.md](deploy/compose/README.md), [deploy/systemd/README.md](deploy/systemd/README.md), [deploy/observability/README.md](deploy/observability/README.md), the [Production Deployment Guide](docs/deployment-production.md), and the [Upgrading & Operations Recovery Guide](docs/upgrading.md) for TLS reverse proxies, OIDC/SSO, external KMS, `controlhub init`, `controlhub doctor`, `controlhub reset-mfa`, and Prometheus/Grafana setup.

### Option 3: Single Binary & Hardened Linux VM `systemd` (`controlhub`, `controlhub-mcp`, `controlhub-agent-bridge`)

Download the release tarball for `linux`/`darwin` (`amd64`/`arm64`) from [GitHub Releases](https://github.com/Fanduzi/ControlHub-Backend/releases), verify `SHA256SUMS.txt` and attestations, and run directly or install the hardened systemd unit ([deploy/systemd](deploy/systemd/)):

```bash
# Verify SLSA provenance & SPDX SBOM attestation (binary archive, OCI Helm chart, or GHCR image)
gh attestation verify controlhub_v1.25.0_linux_amd64.tar.gz --repo Fanduzi/ControlHub-Backend
gh attestation verify oci://ghcr.io/fanduzi/charts/controlhub:1.25.0 --repo Fanduzi/ControlHub-Backend
gh attestation verify oci://ghcr.io/fanduzi/controlhub:v1.25.0 --repo Fanduzi/ControlHub-Backend
cosign verify ghcr.io/fanduzi/controlhub:v1.25.0 \
  --certificate-identity-regexp='^https://github\.com/Fanduzi/ControlHub-Backend/\.github/workflows/release\.yml@' \
  --certificate-oidc-issuer='https://token.actions.githubusercontent.com'

# Provision the MySQL 8.0+ database & user first (see deploy/systemd/README.md), then pass the matching --dsn:
./controlhub init --mode systemd --out ./controlhub-deploy \
  --console-origin https://controlhub.example.com \
  --dsn 'controlhub:<strong-mysql-password>@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4'

# Load the generated 0600 env file before running migrations, doctor, bootstrap-admin, and serve:
set -a && . ./controlhub-deploy/controlhub.env && set +a
./controlhub migrate up
./controlhub doctor
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" ./controlhub bootstrap-admin
./controlhub serve
```

For production Linux hosts, install `/etc/controlhub/controlhub.env` (`0600`, `controlhub:controlhub`) and `/etc/systemd/system/controlhub.service` following [deploy/systemd/README.md](deploy/systemd/README.md).

See [CHANGELOG.md](CHANGELOG.md) for release history, [docs/upgrading.md](docs/upgrading.md) for the GA compatibility policy, zero-downtime rolling upgrades, and emergency recovery (`controlhub doctor`, `controlhub reset-mfa`, `controlhub vault rewrap`, `controlhub audit prune`), [docs/deployment-production.md](docs/deployment-production.md) for full supply-chain verification and read-only health collector usage (`controlhub collect health`), and [docs/production-rollout-pg.md](docs/production-rollout-pg.md) for the human-gated PostgreSQL production rollout runbook.

---

## Development Setup

### Prerequisites

- Go `1.26.x`
- This workspace is aligned to local `asdf` default `Go 1.26.1`
- MySQL 8.0+
- **Docker** (required for integration tests and OpenAPI fuzz tests only)
- **Schemathesis** (required for OpenAPI fuzz tests only: `pip install schemathesis`)

## Setup

```bash
# 1. Create the database
mysql -u root -e "CREATE DATABASE controlhub CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;"

# 2. Create a dedicated user (recommended over using root)
mysql -u root -e "CREATE USER IF NOT EXISTS 'controlhub'@'%' IDENTIFIED BY 'controlhub_dev';"
mysql -u root -e "GRANT ALL PRIVILEGES ON controlhub.* TO 'controlhub'@'%'; FLUSH PRIVILEGES;"

# 3. Apply migrations via goose
make migrate-up

# 4. Copy .env and adjust DSN if needed
cp .env.example .env

# 5. Generate a real JWT_SECRET and record it in .env (startup rejects blank or placeholder values)
openssl rand -hex 32

# 6. Bootstrap the operator admin with deployment-supplied credentials.
#    No seeded login ships with the app; migration 00016 retired the old example.com accounts.
#    Requires DATABASE_DSN (from .env), BOOTSTRAP_ADMIN_EMAIL, and BOOTSTRAP_ADMIN_PASSWORD.
BOOTSTRAP_ADMIN_EMAIL="<operator-email>" \
BOOTSTRAP_ADMIN_PASSWORD="<operator-password>" \
go run ./cmd/bootstrap-admin
```

### Local Bigint Cutover With Historical Import

If your daily local `controlhub` database still contains the older UUID-backed schema and demo/mock/history data you want to preserve, use the repo-local preserve-then-import cutover flow instead of `migrate-reset-dev`.

What this does:

- Preserves the current runtime database as `controlhub_v1`
- Recreates a fresh bigint-backed `controlhub`
- Runs the current goose migration chain on the rebuilt target
- Imports historical UUID-backed data from `controlhub_v1` into the new bigint schema

Preconditions:

- Stop anything actively using `controlhub`
- Keep `DATABASE_DSN` pointed at `controlhub`
- Ensure the DSN includes `parseTime=true`
- Ensure `controlhub_v1` does not already contain tables you need to keep

Run the cutover:

```bash
cp .env.example .env
CONFIRM=yes make cutover-local
```

If the first run already preserved `controlhub_v1` and rebuilt `controlhub` but stopped before import finished, resume explicitly:

```bash
go run ./cmd/cutover-local --target-db controlhub --preserve-db controlhub_v1 --resume
```

Notes:

- `make cutover-local` is the safe historical-import path for this bigint redesign.
- `--resume` is intentionally explicit; it is only for continuing an interrupted preserve-then-import cutover.
- `CONFIRM=yes make migrate-reset-dev` is destructive and rebuilds from migrations only; it does not preserve your current local historical/mock data.
- Keep `controlhub_v1` after a successful cutover so you can compare or roll back later.

### Migration Commands

| Command | Description |
|---------|-------------|
| `make migrate-up` | Apply all pending migrations |
| `make migrate-status` | Show current migration state |
| `make migrate-down-one` | Roll back one migration |
| `make migrate-audit` | Audit changed Goose `Up` migrations via DeltaScope `v1.2.0+` with numeric ordered predecessor replay (`GIT_DIFF=origin/main...HEAD` by default; use `GIT_DIFF=HEAD` for staged/working-tree edits) |
| `make migrate-audit-all` | Audit the full ordered Goose `Up` migration chain under `migrations/` (exits 1 when historical unsupported statements or threshold findings exist) |
| `CONFIRM=yes make cutover-local` | Preserve old `controlhub` as `controlhub_v1`, rebuild bigint `controlhub`, import historical data |
| `CONFIRM=yes make migrate-reset-dev` | Drop + recreate DB + apply all (destructive, no historical import) |

Migrations are **not** run automatically on server startup.

`make run` now attempts to load `.env` automatically during startup. If a variable is already exported in your shell, that exported value takes precedence over `.env`.

## Run

```bash
make run
```

The server starts on `http://localhost:8080` by default.

You can still override local defaults inline for a single run:

```bash
DATABASE_DSN="controlhub:controlhub_dev@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4" \
JWT_SECRET="$(openssl rand -hex 32)" \
make run
```

### Single-binary & Docker deployment (no Node.js runtime)

ControlHub embeds the built static Console SPA (`ControlHub-Frontend/dist`) via `-tags console_embed` (`internal/consoleassets` + `internal/consolebff`) and all goose SQL migrations (`migrations/embed.go`), so one pure-Go binary handles explicit schema migration, admin bootstrapping, API, and Console hosting on one port (`APP_PORT`, default `8080`) with **zero Node.js, Go, or external `goose` runtime dependencies**:

```bash
# 1. Explicit schema migrations (never run automatically on server startup)
DATABASE_DSN="controlhub:controlhub_dev@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4" \
  ./controlhub migrate up

# 2. Bootstrap the initial admin operator
DATABASE_DSN="controlhub:controlhub_dev@tcp(127.0.0.1:3306)/controlhub?parseTime=true&charset=utf8mb4" \
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  ./controlhub bootstrap-admin

# 3. Start ControlHub (API + embedded Console BFF)
./controlhub
```

#### 5-minute self-hosted quickstart with Docker Compose

```bash
cp .env.compose.example .env.compose
# Fill in MYSQL_PASSWORD, MYSQL_ROOT_PASSWORD, JWT_SECRET, CONTROLHUB_BFF_SESSION_KEY
docker compose --env-file .env.compose up -d

# Create the initial admin operator explicitly
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  docker compose --env-file .env.compose run --rm --no-deps \
    -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \
    controlhub bootstrap-admin
```

Note: When running `controlhub migrate up` against an external MySQL 8.x instance with binary logging enabled and a non-`SUPER` user, ensure `log_bin_trust_function_creators=1` (already configured in `docker-compose.yml`) so stored-procedure migrations (`00021`+) apply cleanly.

#### Building locally from source

```bash
# 1. Build static SPA in ControlHub-Frontend (requires Node only at build time)
(cd ../ControlHub-Frontend && npm ci && npm run build)

# 2. Build pure-Go single binary (CGO_ENABLED=0, stripped)
make build-single-binary CONSOLE_DIST=/abs/path/to/ControlHub-Frontend/dist

# 3. Or build the hardened non-root scratch Docker image (UID 65532)
make docker-build-single-binary CONSOLE_DIST=/abs/path/to/ControlHub-Frontend/dist IMAGE=controlhub:local

# API-only Docker image (no Console SPA embedded)
docker build -t controlhub:api .
```

Tagged releases (`v*`) automatically run `.github/workflows/release.yml` to verify the paired `ControlHub-Frontend` pin, build static SPA assets, run `-race -tags console_embed` tests, cross-compile `CGO_ENABLED=0` archives containing `controlhub` + `controlhub-mcp` + `controlhub-agent-bridge` (`linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64`), lint and package the OCI Helm chart (`controlhub-<version>.tgz`), generate an SPDX JSON SBOM (`controlhub_<tag>.spdx.json`) and `SHA256SUMS.txt`, publish GitHub Release assets, push multi-arch (`linux/amd64`, `linux/arm64`) images to `ghcr.io/fanduzi/controlhub` and the OCI Helm chart to `oci://ghcr.io/fanduzi/charts/controlhub`, attach SLSA Build Provenance + SPDX SBOM attestations (`actions/attest@v4`), and sign the GHCR image digest with keyless Sigstore Cosign.

### Personal query access with MCP

The query workbench can review personally owned AI executions by ID. SQL results from the MCP client include the submitted statement for explicit worksheet import.

To connect a local MCP client using a personal read-only query credential, see [installation, schema discovery and a reproducible query](docs/personal-query-mcp.md). Operators can find the non-production enablement and accounting rules in [personal query access](docs/personal-query-access.md).

### Local BYOA agent bridge

Developers can pair the ControlHub Console directly with local Codex (`codex app-server --stdio`) or ACP v1 (`opencode acp`, `gemini --acp`, `claude-code-acp`) runtimes via the loopback-only `controlhub-agent-bridge` daemon without hosting LLMs on `cmd/server`. See the [BYOA agent bridge guide](docs/byoa-agent-bridge.md) for security boundaries, MCP env wiring, and the browser mixed-content compatibility matrix.

### Local Query Workbench acceptance (cross-repo)

Start the backend ready for local Query Workbench acceptance — Query E2E fixture
ensured, Local MySQL Query Dev target metadata seeded (idempotent), server on
`APP_PORT` (default 8080) with a fresh ephemeral `JWT_SECRET` (overrides any
placeholder in `.env`):

```bash
make run-query-dev
```

No DSN, password, or token is printed; the quoted credential DSN from the
per-user state file under `${XDG_STATE_HOME:-$HOME/.local/state}/controlhub/`
(isolated per fixture identity: container/port/database/read-only user) is
sourced, never parsed. The first run migrates a legacy
`.query-e2e-mysql.env` when present and matching the current identity. Requires Docker (fixture), `DATABASE_DSN`
(from `.env` or the shell), and `openssl`.

Manual acceptance sequence with the frontend (see the frontend README):

1. Backend: `make run-query-dev`
2. Frontend: `npm run dev:local` (Vite dev server on `http://localhost:3000`, or embedded via `CONTROLHUB_CONSOLE_DIR` / `-tags console_embed`)
3. Log in and run a governed query against the **Local MySQL Query Dev** target.

Restarting either service invalidates the local session: the backend signs
tokens with a fresh ephemeral `JWT_SECRET` each start, and the frontend seals
sessions with a fresh ephemeral BFF key each start — log in again after any
restart.

To confirm the local toolchain before running, use `go version`.

## Local Verification

Health check:

```bash
curl http://localhost:8080/health
```

Bootstrap an admin account before logging in (no seeded login ships with the
app; the old example.com accounts were retired by migration 00016):

```bash
BOOTSTRAP_ADMIN_EMAIL="<operator-email>" \
BOOTSTRAP_ADMIN_PASSWORD="<operator-password>" \
go run ./cmd/bootstrap-admin
```

Login smoke test with the bootstrapped credentials:

```bash
curl -X POST http://localhost:8080/auth/login \
  -H "Content-Type: application/json" \
  -d '{"email":"<operator-email>","password":"<operator-password>"}'
```

Additional API smoke test (authenticated — every operational endpoint requires
a Backend Bearer Credential):

```bash
# 1. Run the login curl above and copy the "token" value from its JSON response.
TOKEN="<paste-token-here>"

# 2. Smoke requests with the bearer token:
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/resources
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/resources/1/profile
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/environments
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/owners
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/roles
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/resource-types
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/relation-types
```

API documentation:

- **Docs UI**: http://localhost:8080/docs (Scalar API Reference)
- **Raw spec**: http://localhost:8080/openapi.yaml

## Deployment investigation

Review potentially affected services and recent same-environment deployments
from an existing database CI or a sampled PostgreSQL lock wait.
[Deployment investigation](docs/deployment-investigation.md)

## Service investigation

A service detail lists its completed deployment receipts. Selecting one opens an
investigation with the pinned deployment, its recorded dependencies and one
bounded latency rollup from the instance's Prometheus source. The operator can
save the run with a conclusion, reopen it later, and re-run the same pinned
deployment as a new run.

[Service investigation](docs/service-investigation.md)


## PostgreSQL lock waits

Review sampled lock evidence for governed non-production PostgreSQL executions
in query history and personal MCP. [Setup and verification](docs/pg-lock-evidence.md)

## Staging service catalog

Synchronize ControlHub Backend's committed service declaration with a dedicated
non-production collector and inspect the result in resource detail.
[Setup and verification](docs/git-service-catalog.md)

## Test

Unit tests (no Docker required):

```bash
go test ./internal/api -v
go test ./internal/model -v
go test ./internal/service -v
make test
go vet ./...
go build ./...
```

OpenAPI contract validation:

```bash
make openapi-validate
```

### Integration Tests

Integration tests exercise real MySQL behavior using disposable Testcontainers containers.

- **Requires Docker** running locally.
- Tests start a fresh MySQL 8.0 container, run all goose migrations, and terminate it after.
- Does **not** touch your daily `controlhub` database.

```bash
make test-integration
```

Run a specific integration test:

```bash
go test -tags=integration -count=1 -v -run TestResourceRepository ./internal/integration
```

Run the issue #83 ingestion confirmation suite:

```bash
make test-ingestion-integration
```

When to run which:

| Command | When | Docker? | Extra deps |
|---------|------|---------|------------|
| `make test` | Every commit — fast unit tests | No | — |
| `make test-integration` | Before merge — real MySQL validation | Yes | — |
| `make test-ingestion-integration` | Issue #83 atomic confirmation validation | Yes | — |
| `make test-openapi-fuzz` | Before merge — contract fuzzing | Yes | schemathesis |

### OpenAPI Fuzz Testing

Schemathesis-based fuzz testing exercises API endpoints against a real server backed by disposable Testcontainers MySQL.

- **Requires Docker** and the **Schemathesis CLI** (`pip install schemathesis` or `pipx install schemathesis`).
- Starts a disposable MySQL 8.0 container, runs goose migrations, starts the ControlHub HTTP server on a random port, and runs Schemathesis against `/openapi.yaml`.
- Does **not** touch your daily `controlhub` database.
- Writes are exercised freely (the database is disposable).
- `executeSavedStatement` is excluded from fuzzing: the disposable fuzz DB has no stable saved-statement fixture data to execute against. Dedicated handler and template-execution tests cover that operation instead.

```bash
make test-openapi-fuzz
```

The run uses bounded settings suitable for AI agents and local development:
- `--max-examples 50` — 50 generated test cases per operation
- `--seed 42` — reproducible runs
- `--checks not_a_server_error,status_code_conformance,content_type_conformance,response_schema_conformance`
- `--mode all` — both positive and negative data generation
- `--phases examples,fuzzing`

If Schemathesis finds contract violations, the test fails with a summary. Reports are saved to `.schemathesis-reports/`.

## Architecture

ControlHub is a read-heavy resource management backend exposing dictionary-driven APIs and an optional Go-embedded Console BFF (`internal/consolebff`, `internal/consoleassets`) for hosting the static Console SPA on a single HTTP listener (see [ADR 2026-12-09](docs/decisions/2026-12-09-go-embedded-console-bff.md)). Resources are typed entities (8 types) linked by directed relations (7 types), with immutable origin, environment-scoped aliases, globally unique external identifiers, per-type profile projections, named personal/shared Inventory views, and a taxonomy system of static dictionaries. Manual registration of host, database instance, database cluster, and service requires that type's typed-profile minimum identity; service taxonomy includes worker. Domain Name uses subtype `dns` and a required normalized FQDN; Virtual IP uses subtype `floating` and a required single IP address.

### Modules

| Module | Description | Doc |
|--------|-------------|-----|
| cmd/server | Application entry point, dependency wiring, graceful shutdown drain (Issue #37) | [README](cmd/server/README.md) |
| cmd/controlhub-agent-bridge | Loopback-only BYOA agent bridge CLI connecting the Console to local Codex/ACP runtimes | [README](cmd/controlhub-agent-bridge/README.md) |
| cmd/controlhub-mcp | Full-stack 42-tool ControlHub MCP stdio server (`controlhub`, including `get_incident_forensics`, `get_db_workload_attribution`, `get_db_health_profile`, `get_table_lifecycle_timeline`, `run_change_preflight` & `get_db_maintenance_status`) | [README](cmd/controlhub-mcp/README.md) |
| cmd/controlhub-query-mcp | Backward-compatible 5-tool personal query MCP stdio server (`controlhub-query`) | [README](cmd/controlhub-query-mcp/README.md) |
| cmd/controlhub-catalog-sync | One-shot committed Git declaration collector for the Staging service | [README](cmd/controlhub-catalog-sync/README.md) |
| cmd/e2e-fixture-bootstrap | TEST/CI-ONLY admin+editor fixture provisioning for isolated E2E runs; refuses the retired 0002 seed identities | [README](cmd/e2e-fixture-bootstrap/README.md) |
| cmd/e2e-pg-server | TEST/CI-ONLY long-lived E2E listener: the shared production assembly plus the explicit PostgreSQL HTTP + connections[] gates; refuses non-disposable metadata DSNs | [README](cmd/e2e-pg-server/README.md) |
| internal/agentbridge | Zero-trust loopback BYOA bridge core, SSE event hub, and Codex/ACP stdio JSON-RPC 2.0 adapters | [README](internal/agentbridge/README.md) |
| internal/api | HTTP handlers, routing, user management, readiness/metrics, test server | [README](internal/api/README.md) |
| internal/metrics | Pure-Go zero-dependency Prometheus text 0.0.4 registry and bounded-label HTTP middleware | [README](internal/metrics/README.md) |
| internal/oidc | Pure-Go OIDC Authorization Code + PKCE (S256) + JWKS (`RS256`/`ES256`) client for optional Console BFF SSO | [README](internal/oidc/README.md) |
| internal/webhook | Pure-Go governed outbound webhook cipher (AES-256-GCM), dial-time SSRF guard, HMAC-SHA256 signer, and bounded async dispatcher | [README](internal/webhook/README.md) |
| internal/mcpserver | Hardened shared MCP stdio client/server core and tool handlers | [README](internal/mcpserver/README.md) |
| internal/service | Business logic, repository interfaces | [README](internal/service/README.md) |
| internal/serverboot | Shared production dependency assembly (`serverboot.Build`) consumed by cmd/server and the E2E fixture listener | [README](internal/serverboot/README.md) |
| internal/repository/mysql | MySQL data access, SQL queries | [README](internal/repository/mysql/README.md) |
| internal/model | Domain structs, taxonomy constants, validation | [README](internal/model/README.md) |
| internal/config | Environment and .env configuration loading | [README](internal/config/README.md) |
| internal/openapi | Embedded OpenAPI contract and validation | [README](internal/openapi/README.md) |
| internal/integration | MySQL- and PostgreSQL-backed Testcontainers coverage | [README](internal/integration/README.md) |
| internal/pgsql | PostgreSQL governed read-only query front half: guarded parse-tree transforms, witness injection, G6 pagination window, T7 verification records | [README](internal/pgsql/README.md) |
| internal/testsupport | Test-only shared authorization metadata and fixtures | [README](internal/testsupport/README.md) |
| internal/cutover | One-shot legacy UUID→bigint data preservation and import | [README](internal/cutover/README.md) |

Dependency flow (strict, one-directional): `cmd/server` → `api` → `service` → `repository/mysql` → `model`. The `model` package has no upstream dependencies.

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| POST | /auth/login | Login with local credentials |
| GET | /health | Liveness health check |
| GET | /readyz | Readiness probe verifying live MySQL connectivity and applied `goose_db_version` against embedded migration head (200/503) |
| GET | /metrics | Opt-in (`CONTROLHUB_METRICS_ENABLED=on`) Prometheus text 0.0.4 metrics with optional Bearer token (`CONTROLHUB_METRICS_TOKEN`) |
| GET | /admin/onboarding/summary | Fresh admin operator-session-only workspace onboarding readiness summary (`Cache-Control: no-store`; version, env mode, runtime capability flags, and integer asset/integration counts — zero secrets/hostnames) |
| GET | /admin/users | Admin-only operator-session list of managed accounts with optional `q`, `role`, and `status` filters |
| POST | /admin/users | Admin-only operator-session account creation (Argon2id hash + atomic non-secret audit) |
| PATCH | /admin/users/{id} | Admin-only operator-session partial user update with self-action and last-active-admin safeguards |
| POST | /admin/users/{id}/revoke-sessions | Admin-only operator-session revocation of all active sessions for a target user |
| POST | /me/password | Fresh operator-session self-service password change (verifies current password, rotates `authorization_version`) |
| POST | /me/sessions/revoke-all | Fresh operator-session self-service sign-out across all devices (verifies current password) |
| GET | /resources | List resources |
| GET | /resources/{id} | Get resource detail |
| POST | /resources/{id}/health-observations | Admin User or `health:write` Machine Credential route for latest health evidence without inventory audit |
| GET | /resources/{id}/profile | Get resource typed profile projection |
| GET | /resources/{id}/relations | List relations for a resource |
| GET | /resources/{id}/topology | Get a rooted topology graph |
| GET | /environments/{id}/topology | Get an environment-scoped topology workspace |
| GET | /resources/{id}/audit-events | List audit events for a resource |
| GET | /audit-events | List audit events; optional server-side `environmentId` filter by target resource environment |
| GET | /inventory/views | List owned personal and shared Inventory views |
| POST | /inventory/views | Create a personal or admin-shared Inventory view |
| PUT | /inventory/views/{viewId} | Update an owned personal or admin-managed shared view |
| DELETE | /inventory/views/{viewId} | Delete an owned personal or admin-managed shared view |
| POST | /admin/ingestions/preview | Admin User or `inventory:ingest` Machine Credential route for bounded exact-match CSV/JSON preview |
| POST | /admin/ingestions/confirm | Admin User or `inventory:ingest` Machine Credential route for reviewed atomic confirmation |
| GET | /environments | List environments |
| GET | /owners | List owners |
| GET | /roles | List roles |
| GET | /resource-types | List resource type dictionary items |
| GET | /relation-types | List relation type dictionary items |
| GET | /lifecycle-statuses | List lifecycle status dictionary items |
| GET | /health-statuses | List health status dictionary items |
| GET | /query-workspace | Read the authenticated User's worksheet aggregate; missing state returns version 0 and an empty list |
| PUT | /query-workspace | Replace the authenticated User's worksheet aggregate with optimistic concurrency control |
| GET | /query-targets/{id}/schema/table-definition | Get MySQL table definition (base tables only) |
| POST | /query-targets/{id}/execute | Execute a governed read-only statement, with optional result paging for SELECT |
| GET | /query-targets/{id}/executions/{executionId}/statement | Read a successful execution's full statement as its owning fresh authenticated User |
| POST | /query-targets/{id}/saved-statements/{statementId}/execute | Execute a saved statement (governed template execution) through the existing governed chain |
| GET | /ops/query-evidence-metrics | Admin-only query-evidence persistence-failure counter for atomic Execution Evidence Pair writes (Issue #34) |
| GET | /databases/{id}/slow-queries/top | Fresh operator-session-only live zero-PII Top SQL digest ranking with heuristic risk tags and reset-safe deltas |
| GET | /databases/{id}/slow-queries/trends | Fresh operator-session-only generation-isolated slow query delta trend buckets (1..168h) |
| POST | /databases/{id}/slow-queries/draft-index-change | Fresh non-viewer operator-session-only single-statement index DDL draft + pinned lint precheck creation (never auto-executes) |
| GET | /openapi.yaml | Raw OpenAPI 3.1.0 spec |
| GET | /docs | Scalar API Reference docs UI |

### Operator Access Boundary

`/health`, `/readyz`, `/auth/login`, `/openapi.yaml`, and `/docs` are public (and `/metrics` is disabled by default unless `CONTROLHUB_METRICS_ENABLED=on`, optionally guarded by `CONTROLHUB_METRICS_TOKEN`). All
operational APIs require a Backend Bearer Credential. Authenticated editors can
read Inventory, dictionaries, query-target lists, saved-statement lists, and
fresh governed query/schema surfaces. Router-admin operations cover Inventory
mutations, audit reads, and operational metrics reads (auth-audit and
query-evidence metrics). Handler-admin operations cover credential writes and
all disclosure-policy operations, including GET. Saved-statement mutations are
not a router-wide admin gate: Phase 38R authorizes personal statements by owner
and shared templates by admin role. Named Inventory views follow the same
owner/admin split while remaining readable as shared views by every user.

Admin CI ingestion uses one strict multipart upload shape: `format=csv|json` and
one `file`; confirmation resubmits the same reviewed data with its fingerprint.
Preview is read-only. Confirmation rechecks the exact parsed input and inventory
inside the existing single MySQL transaction, so conflicts, drift, or any write
failure leave no partial batch committed.

Opaque `chmp_` Machine Credentials use a separate, closed scope matrix for
Inventory, relation and topology reads, query discovery and governed execution,
audit, shared Named Views, and collector writes. A verified collector's
principal supplies the actor for `inventory:ingest` and the observer identity
for `health:write`. The dedicated `inventory:catalog-sync` scope serves one
configured [non-production Git collector](docs/git-service-catalog.md).
The per-principal scan ledger counts only complete omissions toward Missing,
which begins at the third omission and clears on rediscovery. Machine query
evidence records the principal identity. See the [personal MCP access guide](docs/personal-query-access.md)
for governed query and discovery scope.

Resource list and detail responses include effective `healthStatus`,
`healthFreshness` (`fresh`, `stale`, or `never`), `healthObservedAt`,
`healthObserver`, and the nullable `manualHealthOverride`. Effective health is
the worst fresh observation; stale or never-observed evidence fails closed and
never appears healthy. A per-resource-type threshold can be supplied to the
repository, with a 24-hour fallback. Observation upserts keep one latest row per
observer and never create inventory audit events. Setting or clearing the
manual override through resource PATCH commits with the existing #72 audit
evidence in the same MySQL transaction.

The API, OpenAPI, and MySQL integration authorization tests consume the same
test-only operation table at `internal/testsupport/operatoraccess/policy.go`.

### Governed query result paging

`POST /query-targets/{id}/execute` accepts optional page-number pagination for
bare `SELECT` statements. Send `pagination.page` as a 1-based page number and
`pagination.pageSize` as one of 10, 25, 50, or 100. The response reports the
requested page, page size, and whether adjacent pages exist. It does not expose
totals or snapshot identifiers.

The server owns page-window and row-cap enforcement. Each page is a fresh
governed execution with access, credential, statement, disclosure, timeout,
cap, history, and audit checks. The browser does not rewrite SQL. Result rows
are not persisted, and no result snapshot is retained between pages.

`SHOW`, `DESCRIBE`, and typed `EXPLAIN` remain single-response metadata
statements. Supplying pagination does not split those responses or create page
navigation metadata.

## Audit Storage Strategy

Phase-1 keeps a minimal `audit_events` table in MySQL for local
development and demo purposes only.  The table has no foreign-key
constraints on the resource or user tables, so resource write paths
never depend on it transactionally.

The long-term backing store for audit events is **ClickHouse**, which
is better suited for append-only, high-write, time-range queries.  The
current HTTP contract (`GET /audit-events`,
`GET /resources/{id}/audit-events`) will remain unchanged when the
migration to ClickHouse happens — only the repository implementation
will be swapped.

Health observations are operational evidence, not inventory mutations, and are
therefore intentionally absent from this audit stream. Manual override changes
remain governed inventory mutations and are audited atomically.

## Demo Data

Migration `0004_seed_demo_data.sql` provides scenario-based demo data
for frontend integration testing:

- **~64 resources** across 3 environments (production, staging, development)
- **8 resource types**: host, database_instance, database_cluster, service,
  domain_name, virtual_ip, database_proxy, control_plane_component
- **5 business domains**: Order, Payment, User, Analytics, Config
- **~60 relations** covering member_of, runs_on, depends_on, fronts,
  points_to, manages
- **25 audit events** with varied event types and results
- **Status variety**: running/healthy (majority), warning, critical,
  degraded, stopped/unknown, provisioning

The data is structured to exercise frontend edge cases: empty profiles,
sparse labels, long display names, mixed health/lifecycle states, and
cross-type relation chains.
