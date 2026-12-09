# ControlHub Observability Pack

Ready-to-import Prometheus alerting rules and Grafana dashboard aligned directly with the metrics exported by `GET /metrics` (`internal/metrics/metrics.go`).

## Files

- `prometheus-alerts.yaml`: Prometheus Operator `PrometheusRule` covering availability (`up`), HTTP 5xx error ratio, P95 latency, control-plane MySQL pool saturation, auth audit / query evidence persistence failures, and outbound governance webhook drops & failure rates.
- `grafana-dashboard.json`: Grafana dashboard (`uid: controlhub-ops`) visualizing build info, RPS & 5xx rate, P50/P95/P99 latency, DB pool saturation and waits, governance webhook delivery outcomes, and audit/evidence failure counters.

## Usage

1. Enable ControlHub's built-in `/metrics` endpoint with a Bearer scrape token:
   ```bash
   CONTROLHUB_METRICS_ENABLED=on
   CONTROLHUB_METRICS_TOKEN=$(openssl rand -hex 24)
   ```
2. Apply Prometheus rules (Kubernetes Prometheus Operator):
   ```bash
   kubectl apply -f deploy/observability/prometheus-alerts.yaml
   ```
   For standalone Prometheus, extract `spec.groups` into your Prometheus `rule_files`.
3. Import `deploy/observability/grafana-dashboard.json` in Grafana (**Dashboards → Import**) and select your Prometheus datasource.
