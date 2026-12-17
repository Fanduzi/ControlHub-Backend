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

// DefaultSchedulerDurationBuckets are standard built-in HA scheduler run
// duration buckets in seconds.
var DefaultSchedulerDurationBuckets = []float64{
	0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0,
}

// Closed low-cardinality label allowlists for v1.6.0 built-in scheduler,
// active probe, TLS scan, and expiry radar telemetry (ADR-10 / W2-P0-6).
// Sorted lexicographically so Prometheus exposition stays 100% deterministic.
var (
	schedulerJobKinds    = []string{"active_health_probe", "db_diagnostics_sweep", "db_health_digest", "expiry_radar_sweep", "runbook_dry_run", "tls_cert_scan"}
	schedulerRunResults  = []string{"failed", "lease_expired", "succeeded"}
	activeProbeProtocols = []string{"dns", "http", "https", "tcp", "tls"}
	activeProbeResults   = []string{"degraded", "healthy", "skipped", "unhealthy"}
	tlsScanResults       = []string{"error", "expired", "unverified", "verified"}
	expiryAlertItemKinds = []string{"machine_credential", "query_access_grant", "tls_cert"}
	expiryAlertBuckets   = []string{"14d", "1d", "30d", "7d", "expired", "expiring_1h"}
)

// schedulerMetrics holds pre-seeded closed-enum counters and histograms for
// Phase 2 background subsystems with zero SQL queries during GET /metrics.
type schedulerMetrics struct {
	runs         map[pairKey]*atomic.Uint64
	activeProbes map[pairKey]*atomic.Uint64
	tlsScans     map[string]*atomic.Uint64
	expiryAlerts map[pairKey]*atomic.Uint64

	runBuckets []float64
	runHistMu  sync.RWMutex
	runHist    map[string]*histogramValue
}

func newSchedulerMetrics() *schedulerMetrics {
	s := &schedulerMetrics{
		runs:         make(map[pairKey]*atomic.Uint64, len(schedulerJobKinds)*len(schedulerRunResults)),
		activeProbes: make(map[pairKey]*atomic.Uint64, len(activeProbeProtocols)*len(activeProbeResults)),
		tlsScans:     make(map[string]*atomic.Uint64, len(tlsScanResults)),
		expiryAlerts: make(map[pairKey]*atomic.Uint64, len(expiryAlertItemKinds)*len(expiryAlertBuckets)),
		runBuckets:   slices.Clone(DefaultSchedulerDurationBuckets),
		runHist:      make(map[string]*histogramValue, len(schedulerJobKinds)),
	}

	for _, kind := range schedulerJobKinds {
		for _, res := range schedulerRunResults {
			s.runs[pairKey{kind, res}] = &atomic.Uint64{}
		}
		s.runHist[kind] = &histogramValue{
			buckets: make([]uint64, len(s.runBuckets)),
		}
	}
	for _, proto := range activeProbeProtocols {
		for _, res := range activeProbeResults {
			s.activeProbes[pairKey{proto, res}] = &atomic.Uint64{}
		}
	}
	for _, res := range tlsScanResults {
		s.tlsScans[res] = &atomic.Uint64{}
	}
	for _, kind := range expiryAlertItemKinds {
		for _, bucket := range expiryAlertBuckets {
			s.expiryAlerts[pairKey{kind, bucket}] = &atomic.Uint64{}
		}
	}
	return s
}

// RecordSchedulerRun increments controlhub_scheduler_runs_total{job_kind,result}
// and observes run duration in controlhub_scheduler_run_duration_seconds for
// completed runs (lease_expired reaps do not dilute run duration histograms).
func (r *Registry) RecordSchedulerRun(jobKind, result string, duration time.Duration) {
	if r == nil || r.scheduler == nil {
		return
	}
	kind := normalizeClosedEnum(jobKind, schedulerJobKinds, "")
	res := normalizeClosedEnum(result, schedulerRunResults, "")
	if kind == "" || res == "" {
		return
	}
	if c := r.scheduler.runs[pairKey{kind, res}]; c != nil {
		c.Add(1)
	}
	if res == "lease_expired" {
		return
	}
	sec := duration.Seconds()
	if sec < 0 {
		sec = 0
	}
	r.scheduler.runHistMu.Lock()
	if h := r.scheduler.runHist[kind]; h != nil {
		for i, bound := range r.scheduler.runBuckets {
			if sec <= bound {
				h.buckets[i]++
			}
		}
		h.count++
		h.sum += sec
	}
	r.scheduler.runHistMu.Unlock()
}

// RecordActiveProbe increments controlhub_active_probes_total{protocol,result}.
func (r *Registry) RecordActiveProbe(protocol, result string) {
	if r == nil || r.scheduler == nil {
		return
	}
	proto := normalizeClosedEnum(protocol, activeProbeProtocols, "")
	normRes := strings.ToLower(strings.TrimSpace(result))
	switch normRes {
	case "warning":
		normRes = "degraded"
	case "critical", "unknown":
		normRes = "unhealthy"
	}
	res := normalizeClosedEnum(normRes, activeProbeResults, "")
	if proto == "" || res == "" {
		return
	}
	if c := r.scheduler.activeProbes[pairKey{proto, res}]; c != nil {
		c.Add(1)
	}
}

// RecordTLSScan increments controlhub_tls_scans_total{result}.
func (r *Registry) RecordTLSScan(result string) {
	if r == nil || r.scheduler == nil {
		return
	}
	normRes := strings.ToLower(strings.TrimSpace(result))
	if normRes == "ok" {
		normRes = "verified"
	}
	res := normalizeClosedEnum(normRes, tlsScanResults, "")
	if res == "" {
		return
	}
	if c := r.scheduler.tlsScans[res]; c != nil {
		c.Add(1)
	}
}

// RecordExpiryAlert increments controlhub_expiry_alerts_total{item_kind,bucket}.
func (r *Registry) RecordExpiryAlert(itemKind, bucket string) {
	if r == nil || r.scheduler == nil {
		return
	}
	kind := normalizeClosedEnum(itemKind, expiryAlertItemKinds, "")
	b := normalizeClosedEnum(bucket, expiryAlertBuckets, "")
	if kind == "" || b == "" {
		return
	}
	if c := r.scheduler.expiryAlerts[pairKey{kind, b}]; c != nil {
		c.Add(1)
	}
}

func (s *schedulerMetrics) writePrometheus(b *strings.Builder) {
	if s == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_scheduler_runs_total Total built-in HA scheduler run outcomes by job kind and result.\n")
	fmt.Fprintf(b, "# TYPE controlhub_scheduler_runs_total counter\n")
	for _, kind := range schedulerJobKinds {
		for _, res := range schedulerRunResults {
			fmt.Fprintf(b, "controlhub_scheduler_runs_total{job_kind=%q,result=%q} %d\n", kind, res, s.runs[pairKey{kind, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_scheduler_run_duration_seconds Built-in HA scheduler run execution duration in seconds (excludes lease_expired reaps).\n")
	fmt.Fprintf(b, "# TYPE controlhub_scheduler_run_duration_seconds histogram\n")
	s.runHistMu.RLock()
	for _, kind := range schedulerJobKinds {
		h := s.runHist[kind]
		for i, bound := range s.runBuckets {
			fmt.Fprintf(b, "controlhub_scheduler_run_duration_seconds_bucket{job_kind=%q,le=%q} %d\n",
				kind, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
		}
		fmt.Fprintf(b, "controlhub_scheduler_run_duration_seconds_bucket{job_kind=%q,le=\"+Inf\"} %d\n", kind, h.count)
		fmt.Fprintf(b, "controlhub_scheduler_run_duration_seconds_sum{job_kind=%q} %.6f\n", kind, h.sum)
		fmt.Fprintf(b, "controlhub_scheduler_run_duration_seconds_count{job_kind=%q} %d\n", kind, h.count)
	}
	s.runHistMu.RUnlock()

	fmt.Fprintf(b, "# HELP controlhub_active_probes_total Total built-in active health probe executions by protocol and result.\n")
	fmt.Fprintf(b, "# TYPE controlhub_active_probes_total counter\n")
	for _, proto := range activeProbeProtocols {
		for _, res := range activeProbeResults {
			fmt.Fprintf(b, "controlhub_active_probes_total{protocol=%q,result=%q} %d\n", proto, res, s.activeProbes[pairKey{proto, res}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_tls_scans_total Total pure-Go TLS certificate scan outcomes.\n")
	fmt.Fprintf(b, "# TYPE controlhub_tls_scans_total counter\n")
	for _, res := range tlsScanResults {
		fmt.Fprintf(b, "controlhub_tls_scans_total{result=%q} %d\n", res, s.tlsScans[res].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_expiry_alerts_total Total deduplicated expiry radar alerts enqueued by item kind and threshold bucket.\n")
	fmt.Fprintf(b, "# TYPE controlhub_expiry_alerts_total counter\n")
	for _, kind := range expiryAlertItemKinds {
		for _, bucket := range expiryAlertBuckets {
			fmt.Fprintf(b, "controlhub_expiry_alerts_total{item_kind=%q,bucket=%q} %d\n", kind, bucket, s.expiryAlerts[pairKey{kind, bucket}].Load())
		}
	}
}
