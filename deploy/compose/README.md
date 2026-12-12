# ControlHub Zero-K8s Production Stack (Docker Compose)

Turnkey, hardened single-host production deployment kit for ControlHub (`v1.5.1`) with **zero Kubernetes required**:

- **`mysql`** (`mysql:8.0`): `utf8mb4` + named volume, bound strictly to the internal Docker network (`controlhub_internal`, zero host ports exposed).
- **`migrate`**: one-shot init service running `/controlhub migrate up` (`restart: "no"`). The API server never auto-migrates on startup.
- **`controlhub`** (`ghcr.io/fanduzi/controlhub:v1.5.1`): non-root (`65532:65532`), `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, built-in `/controlhub healthcheck` probing `/readyz`, 35s graceful query drain, and authenticated zero-DB-scrape `/metrics`.
- **`caddy`** (`caddy:2.9-alpine`): automatic HTTPS reverse proxy (`Caddyfile`) with security headers and external `/metrics` denial.
- **Optional `--profile observability`**: `prometheus:v3.2.1` (mounting all 20 ControlHub alert rules via `deploy/observability/prometheus-rules.yml`), `alertmanager:v0.28.1` (ready to route back to `/api/v1/alert-webhooks/{integrationKey}`), and `grafana:11.6.0` (auto-provisioning the Prometheus datasource and all 23 panels from `deploy/observability/grafana-dashboard.json` — zero manual JSON import).
- **Optional `--profile vault`**: non-production HashiCorp Vault dev server demonstrating how to wire external Vault Transit envelope KMS (`ev1.`) without Kubernetes.

---

## 1. Generate Production Secrets (`controlhub init`)

Run `controlhub init` (either with a local `controlhub` binary or via Docker) to generate `0600` CSPRNG secrets (`JWT_SECRET`, `CONTROLHUB_BFF_SESSION_KEY`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, `MYSQL_PASSWORD`, `MYSQL_ROOT_PASSWORD`, `CONTROLHUB_METRICS_TOKEN`, `GRAFANA_ADMIN_PASSWORD`, and `prometheus-metrics.token`). Secrets are **never** printed to stdout or stderr:

```bash
cd deploy/compose

# Using the controlhub binary:
controlhub init --mode compose --out . --console-origin https://controlhub.example.com

# Or via Docker (no local Go toolchain required):
docker run --rm -u "$(id -u):$(id -g)" -v "$(pwd):/out" \
  ghcr.io/fanduzi/controlhub:v1.5.1 \
  init --mode compose --out /out --console-origin https://controlhub.example.com
```

> **Back up `.env` securely offline.** Losing `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` makes Vault-sealed target credentials, webhook URLs, and TOTP secrets unrecoverable. `controlhub init` refuses to overwrite an existing `.env` unless `--force` is passed explicitly.

For local evaluation without a public DNS name, use `--environment nonproduction --console-origin https://localhost` (Caddy generates a local internal TLS certificate).

---

## 2. Boot the Stack

### Core Stack (MySQL + Migrate + ControlHub + Caddy TLS)

```bash
docker compose up -d
```

### Full Stack with Prometheus + Alertmanager + Pre-Provisioned Grafana

Ensure `./prometheus-metrics.token` exists (created by `controlhub init`; do **not** start `--profile observability` before running `controlhub init` or Docker will create an empty directory at that path). On Linux Docker hosts, grant Prometheus (`uid 65534`) read-only access to the `0600` token file before starting:

```bash
sudo chown 65534:65534 prometheus-metrics.token && sudo chmod 0400 prometheus-metrics.token
docker compose --profile observability up -d
```

Observability UIs bind strictly to host loopback (`127.0.0.1`):
- Grafana: `http://127.0.0.1:3000` (auto-provisioned **ControlHub → ControlHub Operations, SRE & Compliance** dashboard)
- Prometheus: `http://127.0.0.1:9090` (scraping `controlhub:8080/metrics` with 20 alert rules loaded)
- Alertmanager: `http://127.0.0.1:9093`

---

## 3. Bootstrap the Initial Admin Operator

ControlHub ships with **zero default passwords**. Create the first administrator explicitly:

```bash
BOOTSTRAP_ADMIN_EMAIL="admin@example.com" \
BOOTSTRAP_ADMIN_PASSWORD="<strong-password>" \
  docker compose run --rm --no-deps \
    -e BOOTSTRAP_ADMIN_EMAIL -e BOOTSTRAP_ADMIN_PASSWORD \
    controlhub bootstrap-admin
```

---

## 4. Verify Readiness (`doctor --json`)

```bash
docker compose exec controlhub /controlhub doctor --json
```

All 10 read-only checks (`jwt_secret`, `database`, `schema`, `credential_vault`, `console_bff`, `ha_readiness`, `workbook_engines`, `runtime_capabilities`, `security_policy`, `kms_provider`) should report `ok`.

---

## 5. Optional: Route Alertmanager Alerts Back to ControlHub

1. Sign in to ControlHub and create an **`alertmanager`** integration (Bearer auth mode, HMAC disabled) under **Settings → Alert Integrations**.
2. Save the one-time `chai_` secret into `./alertmanager-controlhub.token` (`chmod 0600`). On Linux Docker hosts, grant Alertmanager (`uid 65534`) read-only ownership before starting:
   ```bash
   sudo chown 65534:65534 alertmanager-controlhub.token && sudo chmod 0400 alertmanager-controlhub.token
   ```
   Mount `./alertmanager-controlhub.token:/etc/alertmanager/secrets/controlhub_alertmanager_token:ro` under `services.alertmanager.volumes` in `deploy/compose/docker-compose.yml`.
3. Uncomment the `controlhub-incidents` receiver in `deploy/compose/alertmanager.yml`, replace `<REPLACE_WITH_INTEGRATION_KEY>` literally with your `integrationKey` (Alertmanager does not expand `${ENV_VAR}` in YAML), and switch `route.receiver` from `default-noop` to `controlhub-incidents`.
4. Reload Alertmanager: `docker compose --profile observability restart alertmanager`.

---

## 6. Optional: External Vault Transit KMS Evaluation (`--profile vault`)

For local **non-production** testing of `ev1.` external envelope KMS without Kubernetes:

1. Set `CONTROLHUB_ENVIRONMENT=nonproduction`, `CONTROLHUB_KMS_ALLOW_INSECURE_HTTP=on`, and `VAULT_DEV_ROOT_TOKEN_ID=<random-dev-token>` in `.env`.
2. Start Vault alongside the core stack, source `.env` (safe because `DATABASE_DSN='...'` is single-quoted), and initialize the Transit key:
   ```bash
   docker compose --profile vault up -d
   set -a && . ./.env && set +a
   docker compose exec -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN="$VAULT_DEV_ROOT_TOKEN_ID" \
     vault vault secrets enable transit
   docker compose exec -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN="$VAULT_DEV_ROOT_TOKEN_ID" \
     vault vault write -f transit/keys/controlhub-master
   ```
3. Set `CONTROLHUB_KMS_PROVIDER=vault_transit`, `CONTROLHUB_KMS_VAULT_ADDR=http://vault:8200`, `CONTROLHUB_KMS_VAULT_MOUNT=transit`, `CONTROLHUB_KMS_VAULT_KEY=controlhub-master`, and `CONTROLHUB_KMS_VAULT_TOKEN=<token>` in `.env`, then restart `controlhub` and run `docker compose exec controlhub /controlhub vault rewrap`.

> **Production Vault KMS:** Never use `vault server -dev` in production. Point `CONTROLHUB_KMS_VAULT_ADDR` at an `https://` HA Vault cluster and leave `CONTROLHUB_KMS_ALLOW_INSECURE_HTTP=off`.

---

## 7. Upgrades & Backups

### Consistent MySQL Backup

Because `controlhub init` single-quotes `DATABASE_DSN='...'`, `. ./.env` sources safely in POSIX `sh` / `bash`:

```bash
set -a && . ./.env && set +a
docker compose exec -T mysql \
  mysqldump --single-transaction --routines --triggers \
  -u root -p"$MYSQL_ROOT_PASSWORD" "$MYSQL_DATABASE" \
  | gzip > "controlhub-backup-$(date -u +%Y%m%dT%H%M%SZ).sql.gz"
```

### Safe Zero-Guessing Upgrade

1. Take a MySQL backup above.
2. Update `CONTROLHUB_IMAGE=ghcr.io/fanduzi/controlhub:v<new>` in `.env`.
3. Pull images, run `migrate`, and restart `controlhub`:
   ```bash
   docker compose pull
   docker compose up -d
   docker compose exec controlhub /controlhub doctor --json
   ```

See [docs/upgrading.md](../../docs/upgrading.md) for cross-version migration notes, vault key rotation (`vault rewrap`), and break-glass MFA recovery (`reset-mfa`).
