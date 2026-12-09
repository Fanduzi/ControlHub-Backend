# Production Deployment Guide

This guide covers deploying the single-binary ControlHub container (`ghcr.io/fanduzi/controlhub`) behind a TLS-terminating reverse proxy with explicit database migrations, optional OIDC/SSO login, readiness probes, and Prometheus metrics.

## 1. Security Baseline

When `CONTROLHUB_ENVIRONMENT` is unset (production default):
- `CONTROLHUB_BFF_CONSOLE_ORIGIN` **must** use `https://` and match the exact external browser origin (no trailing slash or path).
- `CONTROLHUB_BFF_SECURE_COOKIES` **must** be `true` (unset defaults to `true`; `false` is rejected at startup).
- `JWT_SECRET` must be at least 32 UTF-8 bytes of non-placeholder random material (`openssl rand -hex 32`).
- `CONTROLHUB_BFF_SESSION_KEY` must be a 32-byte base64 key (`openssl rand -base64 32`).
- Server startup **never** runs schema migrations automatically. Apply migrations explicitly with `controlhub migrate up` before booting a new release.

## 2. Reverse Proxy TLS Templates

### Caddy (Automatic HTTPS)

```caddyfile
controlhub.example.com {
    reverse_proxy 127.0.0.1:8080 {
        header_up Host {host}
        header_up X-Real-IP {remote_host}
    }
}
```

### Nginx

```nginx
server {
    listen 443 ssl http2;
    server_name controlhub.example.com;

    ssl_certificate     /etc/ssl/certs/controlhub.crt;
    ssl_certificate_key /etc/ssl/private/controlhub.key;

    client_max_body_size 11m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 60s;
    }
}
```

## 3. Readiness Probes & Container Healthchecks

- **Kubernetes**: point `readinessProbe` at `GET /readyz` (returns `200 ready` only when MySQL responds and `goose_db_version` matches the binary's migration head; returns `503 not_ready` otherwise) and `livenessProbe` at `GET /health`.
- **Docker Compose (`FROM scratch`)**: use the built-in CLI probe without `curl`:
  ```yaml
  healthcheck:
    test: ["CMD", "/controlhub", "healthcheck"]
    interval: 10s
    timeout: 3s
    retries: 10
  ```

## 4. Optional OIDC / SSO Login

Configure your IdP (Okta, Keycloak, Authentik, Google Workspace, Entra ID, Dex) with:
- **Grant type**: Authorization Code with PKCE (`S256`)
- **Redirect URI**: `https://controlhub.example.com/api/operator-session/oidc/callback`
- **Scopes**: `openid email profile`

Set on ControlHub:
```bash
CONTROLHUB_OIDC_ISSUER=https://idp.example.com/realms/main
CONTROLHUB_OIDC_CLIENT_ID=controlhub-web
CONTROLHUB_OIDC_CLIENT_SECRET=<client-secret-if-confidential>
CONTROLHUB_OIDC_DISPLAY_NAME="Okta SSO"
```

Operators must be pre-provisioned in ControlHub (`/settings/users` or `controlhub bootstrap-admin`) with `is_active = 1` and a verified email (`email_verified: true`) matching their IdP claim. Local email/password sign-in remains available as break-glass fallback.

### Optional OIDC Group-to-Role Sync (Default OFF)

To synchronize pre-provisioned operator roles (`admin`, `editor`, `viewer`) from verified IdP group claims on sign-in, configure the claim name and at least one comma-separated group list:

```bash
CONTROLHUB_OIDC_GROUPS_CLAIM=groups
CONTROLHUB_OIDC_ADMIN_GROUPS=controlhub-admins,sre-leads
CONTROLHUB_OIDC_EDITOR_GROUPS=platform-engineers
CONTROLHUB_OIDC_VIEWER_GROUPS=auditors,read-only
```

- **Default OFF**: leaving `CONTROLHUB_OIDC_GROUPS_CLAIM` unset keeps v0.7.0 behavior unchanged.
- **Precedence**: highest-privilege matching role wins (`admin` > `editor` > `viewer`).
- **Fail-safe**: unknown emails are never auto-provisioned; if no configured group matches, the user keeps their existing role; the last active administrator is never demoted (`auth.oidc.role_synced` audit records both applied updates and blocked last-admin demotions).

## 5. Optional Prometheus Metrics

Enable `/metrics` explicitly and guard it with a static scrape Bearer token:
```bash
CONTROLHUB_METRICS_ENABLED=on
CONTROLHUB_METRICS_TOKEN=$(openssl rand -hex 24)
```

```yaml
scrape_configs:
  - job_name: controlhub
    scheme: https
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/controlhub_metrics_token
    static_configs:
      - targets: ["controlhub.example.com"]
```

Pre-built Prometheus alerting rules and a Grafana dashboard targeting ControlHub's exported metrics are provided in `deploy/observability/`:
- `deploy/observability/prometheus-alerts.yaml` (`PrometheusRule` for availability, 5xx ratio, P95 latency, DB pool saturation, audit/evidence persistence failures, and webhook queue drops/failures)
- `deploy/observability/grafana-dashboard.json` (Grafana dashboard `controlhub-ops`)

## 6. Kubernetes Helm Chart

Deploy ControlHub on Kubernetes using the chart in `charts/controlhub/` (non-root read-only container, `/health` and `/readyz` probes, `PodDisruptionBudget`, optional `HorizontalPodAutoscaler` and `ServiceMonitor`, and a `pre-install,pre-upgrade` Helm hook Job running `/controlhub migrate up`):

```bash
helm upgrade --install controlhub ./charts/controlhub \
  --namespace controlhub --create-namespace \
  --set existingSecret=controlhub-secrets \
  --set env.CONTROLHUB_BFF_CONSOLE_ORIGIN=https://controlhub.example.com
```

See `charts/controlhub/README.md` for the full values reference and Secret keys.

## 7. Explicit Upgrade & Backup Procedure

1. Take a consistent logical/snapshot backup of the ControlHub metadata MySQL database.
2. Check pending migrations: `controlhub migrate status`.
3. Apply migrations explicitly: `controlhub migrate up`.
4. Roll the `controlhub` container to the new release tag and verify `GET /readyz` reports `status: "ready"` with matching `schemaVersion` and `expectedSchemaVersion`.
5. Keep the prior release tag available for application rollback; schema downgrades (`controlhub migrate down-one`) are explicit operator actions and require separate review.
