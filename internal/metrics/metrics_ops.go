package metrics

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultKMSDurationBuckets are standard KMS wrap/unwrap/health latency buckets in seconds.
var DefaultKMSDurationBuckets = []float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0,
}

// Closed low-cardinality label allowlists for v1.2–v1.5 operational metrics (ADR-7).
// Sorted lexicographically so Prometheus text exposition is 100% deterministic.
var (
	alertIntakeProviders    = []string{"alertmanager", "cloudmonitor", "generic", "grafana"}
	alertIntakeResults      = []string{"accepted", "deduplicated", "rate_limited", "rejected", "suppressed", "unauthorized"}
	incidentSeverities      = []string{"p1", "p2", "p3", "p4"}
	incidentActions         = []string{"acknowledged", "created", "mitigated", "reopened", "resolved"}
	escalationResults       = []string{"dispatched", "error", "exhausted"}
	outboxAggregateTypes    = []string{"change_request", "data_export_ticket", "db_health_digest", "db_remediation", "expiry_radar", "governance_window", "incident", "runbook_execution"}
	outboxResults           = []string{"claim_error", "dead_letter", "delivered", "retried", "superseded"}
	changeActions           = []string{"approved", "completed", "failed", "freeze_blocked", "freeze_overridden", "rejected", "rolled_back", "started", "submitted"}
	runbookStatuses         = []string{"cancelled", "failed", "freeze_blocked", "rejected", "succeeded", "unknown"}
	imCallbackProviders     = []string{"dingtalk", "feishu", "slack", "unknown", "wecom"}
	imCallbackResults       = []string{"production_forbidden", "rate_limited", "rejected", "replayed", "succeeded", "unauthorized"}
	ciWebhookProviders      = []string{"argocd", "generic", "github_actions", "gitlab_ci"}
	ciWebhookResults        = []string{"correlation_failed", "freeze_blocked", "rate_limited", "rejected", "succeeded", "unauthorized"}
	discoveryRunSources     = []string{"cloud", "collector", "host", "k8s", "manual"}
	discoveryRunStatuses    = []string{"completed", "failed", "partial"}
	kmsProviders            = []string{"aws_kms", "env", "http_kms", "vault_transit"}
	kmsOperations           = []string{"health", "unwrap", "wrap"}
	kmsResults              = []string{"cache_hit", "error", "ok"}
	complianceExportResults = []string{"failed", "succeeded", "truncated"}
)

type pairKey struct {
	a string
	b string
}

type tripleKey struct {
	a string
	b string
	c string
}

// opsMetrics holds pre-seeded, strictly closed-enum in-process operational
// telemetry so GET /metrics performs zero SQL queries and never suffers
// cold-start missing-series blind spots or high-cardinality label blowups.
type opsMetrics struct {
	alertIntake   map[pairKey]*atomic.Uint64
	incidents     map[pairKey]*atomic.Uint64
	escalations   map[string]*atomic.Uint64
	outboxEvents  map[pairKey]*atomic.Uint64
	changes       map[string]*atomic.Uint64
	runbookExecs  map[string]*atomic.Uint64
	imCallbacks   map[pairKey]*atomic.Uint64
	ciWebhooks    map[pairKey]*atomic.Uint64
	discoveryRuns map[pairKey]*atomic.Uint64
	kmsOps        map[tripleKey]*atomic.Uint64
	complianceExp map[string]*atomic.Uint64

	kmsBuckets []float64
	kmsHistMu  sync.RWMutex
	kmsHist    map[pairKey]*histogramValue
}

func newOpsMetrics() *opsMetrics {
	o := &opsMetrics{
		alertIntake:   make(map[pairKey]*atomic.Uint64, len(alertIntakeProviders)*len(alertIntakeResults)),
		incidents:     make(map[pairKey]*atomic.Uint64, len(incidentSeverities)*len(incidentActions)),
		escalations:   make(map[string]*atomic.Uint64, len(escalationResults)),
		outboxEvents:  make(map[pairKey]*atomic.Uint64, len(outboxAggregateTypes)*len(outboxResults)),
		changes:       make(map[string]*atomic.Uint64, len(changeActions)),
		runbookExecs:  make(map[string]*atomic.Uint64, len(runbookStatuses)),
		imCallbacks:   make(map[pairKey]*atomic.Uint64, len(imCallbackProviders)*len(imCallbackResults)),
		ciWebhooks:    make(map[pairKey]*atomic.Uint64, len(ciWebhookProviders)*len(ciWebhookResults)),
		discoveryRuns: make(map[pairKey]*atomic.Uint64, len(discoveryRunSources)*len(discoveryRunStatuses)),
		kmsOps:        make(map[tripleKey]*atomic.Uint64, len(kmsProviders)*len(kmsOperations)*len(kmsResults)),
		complianceExp: make(map[string]*atomic.Uint64, len(complianceExportResults)),
		kmsBuckets:    slices.Clone(DefaultKMSDurationBuckets),
		kmsHist:       make(map[pairKey]*histogramValue, len(kmsProviders)*len(kmsOperations)),
	}

	for _, p := range alertIntakeProviders {
		for _, res := range alertIntakeResults {
			o.alertIntake[pairKey{p, res}] = &atomic.Uint64{}
		}
	}
	for _, sev := range incidentSeverities {
		for _, act := range incidentActions {
			o.incidents[pairKey{sev, act}] = &atomic.Uint64{}
		}
	}
	for _, res := range escalationResults {
		o.escalations[res] = &atomic.Uint64{}
	}
	for _, agg := range outboxAggregateTypes {
		for _, res := range outboxResults {
			o.outboxEvents[pairKey{agg, res}] = &atomic.Uint64{}
		}
	}
	for _, act := range changeActions {
		o.changes[act] = &atomic.Uint64{}
	}
	for _, st := range runbookStatuses {
		o.runbookExecs[st] = &atomic.Uint64{}
	}
	for _, p := range imCallbackProviders {
		for _, res := range imCallbackResults {
			o.imCallbacks[pairKey{p, res}] = &atomic.Uint64{}
		}
	}
	for _, p := range ciWebhookProviders {
		for _, res := range ciWebhookResults {
			o.ciWebhooks[pairKey{p, res}] = &atomic.Uint64{}
		}
	}
	for _, src := range discoveryRunSources {
		for _, st := range discoveryRunStatuses {
			o.discoveryRuns[pairKey{src, st}] = &atomic.Uint64{}
		}
	}
	for _, p := range kmsProviders {
		for _, op := range kmsOperations {
			for _, res := range kmsResults {
				o.kmsOps[tripleKey{p, op, res}] = &atomic.Uint64{}
			}
			o.kmsHist[pairKey{p, op}] = &histogramValue{
				buckets: make([]uint64, len(o.kmsBuckets)),
			}
		}
	}
	for _, res := range complianceExportResults {
		o.complianceExp[res] = &atomic.Uint64{}
	}
	return o
}

// RecordAlertIntake increments controlhub_alert_intake_total{provider,result}.
func (r *Registry) RecordAlertIntake(provider, result string) {
	if r == nil || r.ops == nil {
		return
	}
	p := normalizeClosedEnum(provider, alertIntakeProviders, "generic")
	res := normalizeClosedEnum(result, alertIntakeResults, "rejected")
	if c := r.ops.alertIntake[pairKey{p, res}]; c != nil {
		c.Add(1)
	}
}

// RecordIncident increments controlhub_incidents_total{severity,action}.
func (r *Registry) RecordIncident(severity, action string) {
	if r == nil || r.ops == nil {
		return
	}
	sev := normalizeClosedEnum(severity, incidentSeverities, "")
	act := normalizeClosedEnum(action, incidentActions, "")
	if sev == "" || act == "" {
		return
	}
	if c := r.ops.incidents[pairKey{sev, act}]; c != nil {
		c.Add(1)
	}
}

// RecordEscalation increments controlhub_escalations_total{result}.
func (r *Registry) RecordEscalation(result string) {
	if r == nil || r.ops == nil {
		return
	}
	res := normalizeClosedEnum(result, escalationResults, "")
	if res == "" {
		return
	}
	if c := r.ops.escalations[res]; c != nil {
		c.Add(1)
	}
}

// RecordOutboxEvent increments controlhub_outbox_events_total{aggregate_type,result}.
func (r *Registry) RecordOutboxEvent(aggregateType, result string) {
	if r == nil || r.ops == nil {
		return
	}
	agg := strings.ToLower(strings.TrimSpace(aggregateType))
	if agg == "" {
		agg = "incident"
	}
	agg = normalizeClosedEnum(agg, outboxAggregateTypes, "")
	res := normalizeClosedEnum(result, outboxResults, "")
	if agg == "" || res == "" {
		return
	}
	if c := r.ops.outboxEvents[pairKey{agg, res}]; c != nil {
		c.Add(1)
	}
}

// RecordChange increments controlhub_changes_total{action}.
func (r *Registry) RecordChange(action string) {
	if r == nil || r.ops == nil {
		return
	}
	act := normalizeClosedEnum(action, changeActions, "")
	if act == "" {
		return
	}
	if c := r.ops.changes[act]; c != nil {
		c.Add(1)
	}
}

// RecordRunbookExecution increments controlhub_runbook_executions_total{status}.
func (r *Registry) RecordRunbookExecution(status string) {
	if r == nil || r.ops == nil {
		return
	}
	st := normalizeClosedEnum(status, runbookStatuses, "")
	if st == "" {
		return
	}
	if c := r.ops.runbookExecs[st]; c != nil {
		c.Add(1)
	}
}

// RecordIMCallback increments controlhub_im_callbacks_total{provider,result}.
func (r *Registry) RecordIMCallback(provider, result string) {
	if r == nil || r.ops == nil {
		return
	}
	p := normalizeClosedEnum(provider, imCallbackProviders, "unknown")
	res := normalizeClosedEnum(result, imCallbackResults, "rejected")
	if c := r.ops.imCallbacks[pairKey{p, res}]; c != nil {
		c.Add(1)
	}
}

// RecordCIWebhook increments controlhub_ci_webhooks_total{provider,result}.
func (r *Registry) RecordCIWebhook(provider, result string) {
	if r == nil || r.ops == nil {
		return
	}
	p := normalizeClosedEnum(provider, ciWebhookProviders, "generic")
	res := normalizeClosedEnum(result, ciWebhookResults, "rejected")
	if c := r.ops.ciWebhooks[pairKey{p, res}]; c != nil {
		c.Add(1)
	}
}

// RecordDiscoveryRun increments controlhub_discovery_runs_total{source,status}.
func (r *Registry) RecordDiscoveryRun(source, status string) {
	if r == nil || r.ops == nil {
		return
	}
	src := normalizeClosedEnum(source, discoveryRunSources, "collector")
	st := normalizeClosedEnum(status, discoveryRunStatuses, "failed")
	if c := r.ops.discoveryRuns[pairKey{src, st}]; c != nil {
		c.Add(1)
	}
}

// RecordKMSOperation increments controlhub_kms_operations_total{provider,operation,result}
// and observes non-cache-hit backend duration in controlhub_kms_operation_duration_seconds.
// Signature matches credvault.OperationObserver directly.
func (r *Registry) RecordKMSOperation(provider, operation, result string, duration time.Duration) {
	if r == nil || r.ops == nil {
		return
	}
	p := normalizeClosedEnum(provider, kmsProviders, "")
	op := normalizeClosedEnum(operation, kmsOperations, "")
	res := normalizeClosedEnum(result, kmsResults, "")
	if p == "" || op == "" || res == "" {
		return
	}
	if c := r.ops.kmsOps[tripleKey{p, op, res}]; c != nil {
		c.Add(1)
	}
	// Cache hits complete in memory and must not dilute real KMS RPC P95 latency.
	if res == "cache_hit" {
		return
	}
	sec := duration.Seconds()
	if sec < 0 {
		sec = 0
	}
	r.ops.kmsHistMu.Lock()
	if h := r.ops.kmsHist[pairKey{p, op}]; h != nil {
		for i, bound := range r.ops.kmsBuckets {
			if sec <= bound {
				h.buckets[i]++
			}
		}
		h.count++
		h.sum += sec
	}
	r.ops.kmsHistMu.Unlock()
}

// RecordComplianceExport increments controlhub_compliance_exports_total{result}.
func (r *Registry) RecordComplianceExport(result string) {
	if r == nil || r.ops == nil {
		return
	}
	res := normalizeClosedEnum(result, complianceExportResults, "failed")
	if c := r.ops.complianceExp[res]; c != nil {
		c.Add(1)
	}
}

func (o *opsMetrics) writePrometheus(b *strings.Builder) {
	if o == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_alert_intake_total Total inbound alert intake events by provider and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_alert_intake_total counter\n")
	for _, p := range alertIntakeProviders {
		for _, res := range alertIntakeResults {
			fmt.Fprintf(b, "controlhub_alert_intake_total{provider=%q,result=%q} %d\n", p, res, o.alertIntake[pairKey{p, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_incidents_total Total incident lifecycle events by severity and action.\n")
	fmt.Fprintf(b, "# TYPE controlhub_incidents_total counter\n")
	for _, sev := range incidentSeverities {
		for _, act := range incidentActions {
			fmt.Fprintf(b, "controlhub_incidents_total{severity=%q,action=%q} %d\n", sev, act, o.incidents[pairKey{sev, act}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_escalations_total Total incident escalation ticker outcomes.\n")
	fmt.Fprintf(b, "# TYPE controlhub_escalations_total counter\n")
	for _, res := range escalationResults {
		fmt.Fprintf(b, "controlhub_escalations_total{result=%q} %d\n", res, o.escalations[res].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_outbox_events_total Total durable ops event outbox worker outcomes by aggregate type.\n")
	fmt.Fprintf(b, "# TYPE controlhub_outbox_events_total counter\n")
	for _, agg := range outboxAggregateTypes {
		for _, res := range outboxResults {
			fmt.Fprintf(b, "controlhub_outbox_events_total{aggregate_type=%q,result=%q} %d\n", agg, res, o.outboxEvents[pairKey{agg, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_changes_total Total governed change request lifecycle actions.\n")
	fmt.Fprintf(b, "# TYPE controlhub_changes_total counter\n")
	for _, act := range changeActions {
		fmt.Fprintf(b, "controlhub_changes_total{action=%q} %d\n", act, o.changes[act].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_runbook_executions_total Total runbook execution terminal and governance outcomes.\n")
	fmt.Fprintf(b, "# TYPE controlhub_runbook_executions_total counter\n")
	for _, st := range runbookStatuses {
		fmt.Fprintf(b, "controlhub_runbook_executions_total{status=%q} %d\n", st, o.runbookExecs[st].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_im_callbacks_total Total inbound IM interactive callback outcomes by provider.\n")
	fmt.Fprintf(b, "# TYPE controlhub_im_callbacks_total counter\n")
	for _, p := range imCallbackProviders {
		for _, res := range imCallbackResults {
			fmt.Fprintf(b, "controlhub_im_callbacks_total{provider=%q,result=%q} %d\n", p, res, o.imCallbacks[pairKey{p, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_ci_webhooks_total Total inbound CI/CD deployment receipt webhook outcomes by provider.\n")
	fmt.Fprintf(b, "# TYPE controlhub_ci_webhooks_total counter\n")
	for _, p := range ciWebhookProviders {
		for _, res := range ciWebhookResults {
			fmt.Fprintf(b, "controlhub_ci_webhooks_total{provider=%q,result=%q} %d\n", p, res, o.ciWebhooks[pairKey{p, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_discovery_runs_total Total recorded CMDB discovery runs by source and status.\n")
	fmt.Fprintf(b, "# TYPE controlhub_discovery_runs_total counter\n")
	for _, src := range discoveryRunSources {
		for _, st := range discoveryRunStatuses {
			fmt.Fprintf(b, "controlhub_discovery_runs_total{source=%q,status=%q} %d\n", src, st, o.discoveryRuns[pairKey{src, st}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_kms_operations_total Total credential vault and external KMS envelope operations.\n")
	fmt.Fprintf(b, "# TYPE controlhub_kms_operations_total counter\n")
	for _, p := range kmsProviders {
		for _, op := range kmsOperations {
			for _, res := range kmsResults {
				fmt.Fprintf(b, "controlhub_kms_operations_total{provider=%q,operation=%q,result=%q} %d\n", p, op, res, o.kmsOps[tripleKey{p, op, res}].Load())
			}
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_kms_operation_duration_seconds Credential vault and external KMS backend operation latency in seconds (excludes in-memory unwrap cache hits).\n")
	fmt.Fprintf(b, "# TYPE controlhub_kms_operation_duration_seconds histogram\n")
	o.kmsHistMu.RLock()
	for _, p := range kmsProviders {
		for _, op := range kmsOperations {
			h := o.kmsHist[pairKey{p, op}]
			for i, bound := range o.kmsBuckets {
				fmt.Fprintf(b, "controlhub_kms_operation_duration_seconds_bucket{provider=%q,operation=%q,le=%q} %d\n",
					p, op, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
			}
			fmt.Fprintf(b, "controlhub_kms_operation_duration_seconds_bucket{provider=%q,operation=%q,le=\"+Inf\"} %d\n",
				p, op, h.count)
			fmt.Fprintf(b, "controlhub_kms_operation_duration_seconds_sum{provider=%q,operation=%q} %.6f\n",
				p, op, h.sum)
			fmt.Fprintf(b, "controlhub_kms_operation_duration_seconds_count{provider=%q,operation=%q} %d\n",
				p, op, h.count)
		}
	}
	o.kmsHistMu.RUnlock()

	fmt.Fprintf(b, "# HELP controlhub_compliance_exports_total Total compliance evidence pack export outcomes.\n")
	fmt.Fprintf(b, "# TYPE controlhub_compliance_exports_total counter\n")
	for _, res := range complianceExportResults {
		fmt.Fprintf(b, "controlhub_compliance_exports_total{result=%q} %d\n", res, o.complianceExp[res].Load())
	}
}

func normalizeClosedEnum(raw string, allowed []string, fallback string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if slices.Contains(allowed, v) {
		return v
	}
	return fallback
}
