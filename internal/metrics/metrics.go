// Package metrics provides a lightweight, zero-external-dependency Prometheus
// text-exposition registry for ControlHub operational observability.
package metrics

import (
	"bufio"
	"crypto/subtle"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
)

// DefaultDurationBuckets are standard HTTP request latency buckets in seconds.
var DefaultDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0,
}

type routeStatusKey struct {
	method      string
	route       string
	statusClass string
}

type routeKey struct {
	method string
	route  string
}

type histogramValue struct {
	buckets []uint64
	count   uint64
	sum     float64
}

// CounterReader returns an integer counter value from an in-process metric source.
type CounterReader func() int64

// DBStatsProvider returns current sql.DB connection pool metrics.
type DBStatsProvider interface {
	Stats() sql.DBStats
}

// Registry records bounded-cardinality HTTP metrics and renders Prometheus
// text exposition format (version 0.0.4) with zero DB queries during scrapes.
type Registry struct {
	buildVersion string
	startTime    time.Time
	buckets      []float64

	dbStats               DBStatsProvider
	authAuditFailures     CounterReader
	authAuditSuppressed   CounterReader
	queryEvidenceFailures CounterReader
	webhookDropped        CounterReader
	webhookDelivered      CounterReader
	webhookFailed         CounterReader

	mu            sync.RWMutex
	httpTotal     map[routeStatusKey]uint64
	httpDurations map[routeKey]*histogramValue
	ops           *opsMetrics
	scheduler     *schedulerMetrics
	phase3        *phase3Metrics
	dbdiag        *dbdiagMetrics
	sqlexec       *sqlExecMetrics
	v110          *v110Metrics
	dataExports   *dataExportMetrics
}

// NewRegistry creates a Registry initialized with the given build version.
func NewRegistry(buildVersion string) *Registry {
	v := strings.TrimSpace(buildVersion)
	if v == "" {
		v = "dev"
	}
	return &Registry{
		buildVersion:  v,
		startTime:     time.Now().UTC(),
		buckets:       slices.Clone(DefaultDurationBuckets),
		httpTotal:     make(map[routeStatusKey]uint64),
		httpDurations: make(map[routeKey]*histogramValue),
		ops:           newOpsMetrics(),
		scheduler:     newSchedulerMetrics(),
		phase3:        newPhase3Metrics(),
		dbdiag:        newDBDiagMetrics(),
		sqlexec:       newSQLExecMetrics(),
		v110:          newV110Metrics(),
		dataExports:   newDataExportMetrics(),
	}
}

// WithDBStats wires a sql.DB (or compatible provider) for pool gauges.
func (r *Registry) WithDBStats(provider DBStatsProvider) *Registry {
	r.dbStats = provider
	return r
}

// WithAuditCounters wires in-process audit/evidence failure counter readers.
func (r *Registry) WithAuditCounters(authFailures, authSuppressed, queryEvidenceFailures CounterReader) *Registry {
	r.authAuditFailures = authFailures
	r.authAuditSuppressed = authSuppressed
	r.queryEvidenceFailures = queryEvidenceFailures
	return r
}

// WithWebhookCounters wires bounded in-process outbound webhook telemetry counters.
func (r *Registry) WithWebhookCounters(dropped, delivered, failed CounterReader) *Registry {
	r.webhookDropped = dropped
	r.webhookDelivered = delivered
	r.webhookFailed = failed
	return r
}

// ObserveHTTP records one completed HTTP request using strictly bounded labels.
func (r *Registry) ObserveHTTP(method, routePattern string, statusCode int, duration time.Duration) {
	if r == nil {
		return
	}
	m := normalizeMethod(method)
	route := normalizeRoute(routePattern)
	sc := statusClass(statusCode)
	sec := duration.Seconds()
	if sec < 0 {
		sec = 0
	}

	r.mu.Lock()
	r.httpTotal[routeStatusKey{method: m, route: route, statusClass: sc}]++
	rk := routeKey{method: m, route: route}
	h := r.httpDurations[rk]
	if h == nil {
		h = &histogramValue{buckets: make([]uint64, len(r.buckets))}
		r.httpDurations[rk] = h
	}
	for i, bound := range r.buckets {
		if sec <= bound {
			h.buckets[i]++
		}
	}
	h.count++
	h.sum += sec
	r.mu.Unlock()
}

// Middleware instruments chi-routed HTTP requests using chi's RoutePattern so
// raw path parameters and user input never enter metric labels.
func (r *Registry) Middleware(next http.Handler) http.Handler {
	if r == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, req)
		pattern := ""
		if rctx := chi.RouteContext(req.Context()); rctx != nil {
			pattern = rctx.RoutePattern()
		}
		// Avoid self-referential noise from /metrics scrapes.
		if pattern == "/metrics" {
			return
		}
		r.ObserveHTTP(req.Method, pattern, sw.status, time.Since(start))
	})
}

// Handler returns an HTTP handler serving Prometheus text format 0.0.4.
// When bearerToken is non-empty, callers must present an exact matching
// Authorization: Bearer <token> header (compared in constant time).
func (r *Registry) Handler(bearerToken string) http.HandlerFunc {
	expected := strings.TrimSpace(bearerToken)
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if expected != "" && !bearerMatches(req.Header.Get("Authorization"), expected) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="controlhub-metrics"`)
			http.Error(w, "unauthorized\n", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		r.WritePrometheus(w)
	}
}

// WritePrometheus writes all registered metrics in Prometheus text exposition format.
func (r *Registry) WritePrometheus(w io.Writer) {
	if r == nil {
		return
	}
	var b strings.Builder

	fmt.Fprintf(&b, "# HELP controlhub_build_info ControlHub server build metadata.\n")
	fmt.Fprintf(&b, "# TYPE controlhub_build_info gauge\n")
	fmt.Fprintf(&b, "controlhub_build_info{version=%q} 1\n", r.buildVersion)

	fmt.Fprintf(&b, "# HELP process_start_time_seconds Start time of the process since unix epoch in seconds.\n")
	fmt.Fprintf(&b, "# TYPE process_start_time_seconds gauge\n")
	fmt.Fprintf(&b, "process_start_time_seconds %.3f\n", float64(r.startTime.UnixMilli())/1000.0)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(&b, "# HELP go_goroutines Number of goroutines that currently exist.\n")
	fmt.Fprintf(&b, "# TYPE go_goroutines gauge\n")
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(&b, "# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use.\n")
	fmt.Fprintf(&b, "# TYPE go_memstats_alloc_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_alloc_bytes %d\n", ms.Alloc)
	fmt.Fprintf(&b, "# HELP go_memstats_heap_inuse_bytes Number of heap bytes that are in use.\n")
	fmt.Fprintf(&b, "# TYPE go_memstats_heap_inuse_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_heap_inuse_bytes %d\n", ms.HeapInuse)
	fmt.Fprintf(&b, "# HELP go_memstats_sys_bytes Number of bytes obtained from system.\n")
	fmt.Fprintf(&b, "# TYPE go_memstats_sys_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_sys_bytes %d\n", ms.Sys)
	fmt.Fprintf(&b, "# HELP go_gc_completed_cycles_total Total number of completed GC cycles.\n")
	fmt.Fprintf(&b, "# TYPE go_gc_completed_cycles_total counter\n")
	fmt.Fprintf(&b, "go_gc_completed_cycles_total %d\n", ms.NumGC)

	if r.dbStats != nil {
		st := r.dbStats.Stats()
		fmt.Fprintf(&b, "# HELP controlhub_db_open_connections Current open control-plane database connections.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_db_open_connections gauge\n")
		fmt.Fprintf(&b, "controlhub_db_open_connections %d\n", st.OpenConnections)
		fmt.Fprintf(&b, "# HELP controlhub_db_in_use_connections Control-plane database connections currently in use.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_db_in_use_connections gauge\n")
		fmt.Fprintf(&b, "controlhub_db_in_use_connections %d\n", st.InUse)
		fmt.Fprintf(&b, "# HELP controlhub_db_idle_connections Idle control-plane database connections.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_db_idle_connections gauge\n")
		fmt.Fprintf(&b, "controlhub_db_idle_connections %d\n", st.Idle)
		fmt.Fprintf(&b, "# HELP controlhub_db_wait_count_total Total number of connections waited for.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_db_wait_count_total counter\n")
		fmt.Fprintf(&b, "controlhub_db_wait_count_total %d\n", st.WaitCount)
		fmt.Fprintf(&b, "# HELP controlhub_db_wait_duration_seconds_total Total time blocked waiting for a new connection.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_db_wait_duration_seconds_total counter\n")
		fmt.Fprintf(&b, "controlhub_db_wait_duration_seconds_total %.6f\n", st.WaitDuration.Seconds())
	}

	if r.authAuditFailures != nil {
		fmt.Fprintf(&b, "# HELP controlhub_auth_audit_persistence_failures_total Total auth audit persistence failures.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_auth_audit_persistence_failures_total counter\n")
		fmt.Fprintf(&b, "controlhub_auth_audit_persistence_failures_total %d\n", r.authAuditFailures())
	}
	if r.authAuditSuppressed != nil {
		fmt.Fprintf(&b, "# HELP controlhub_auth_audit_suppressed_rejections_total Total suppressed untrusted bearer rejection audit writes.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_auth_audit_suppressed_rejections_total counter\n")
		fmt.Fprintf(&b, "controlhub_auth_audit_suppressed_rejections_total %d\n", r.authAuditSuppressed())
	}
	if r.queryEvidenceFailures != nil {
		fmt.Fprintf(&b, "# HELP controlhub_query_evidence_persistence_failures_total Total query evidence persistence failures.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_query_evidence_persistence_failures_total counter\n")
		fmt.Fprintf(&b, "controlhub_query_evidence_persistence_failures_total %d\n", r.queryEvidenceFailures())
	}
	if r.webhookDropped != nil {
		fmt.Fprintf(&b, "# HELP controlhub_webhook_dropped_total Total governance webhook events dropped due to bounded queue saturation.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_webhook_dropped_total counter\n")
		fmt.Fprintf(&b, "controlhub_webhook_dropped_total %d\n", r.webhookDropped())
	}
	if r.webhookDelivered != nil && r.webhookFailed != nil {
		fmt.Fprintf(&b, "# HELP controlhub_webhook_deliveries_total Total outbound governance webhook delivery outcomes.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_webhook_deliveries_total counter\n")
		fmt.Fprintf(&b, "controlhub_webhook_deliveries_total{result=\"succeeded\"} %d\n", r.webhookDelivered())
		fmt.Fprintf(&b, "controlhub_webhook_deliveries_total{result=\"failed\"} %d\n", r.webhookFailed())
	}

	r.mu.RLock()
	totalKeys := make([]routeStatusKey, 0, len(r.httpTotal))
	for k := range r.httpTotal {
		totalKeys = append(totalKeys, k)
	}
	slices.SortFunc(totalKeys, func(a, c routeStatusKey) int {
		if cmp := strings.Compare(a.route, c.route); cmp != 0 {
			return cmp
		}
		if cmp := strings.Compare(a.method, c.method); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.statusClass, c.statusClass)
	})
	if len(totalKeys) > 0 {
		fmt.Fprintf(&b, "# HELP controlhub_http_requests_total Total HTTP requests handled by route pattern and status class.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_http_requests_total counter\n")
		for _, k := range totalKeys {
			fmt.Fprintf(&b, "controlhub_http_requests_total{method=%q,route=%q,status_class=%q} %d\n",
				k.method, k.route, k.statusClass, r.httpTotal[k])
		}
	}

	durKeys := make([]routeKey, 0, len(r.httpDurations))
	for k := range r.httpDurations {
		durKeys = append(durKeys, k)
	}
	slices.SortFunc(durKeys, func(a, c routeKey) int {
		if cmp := strings.Compare(a.route, c.route); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.method, c.method)
	})
	if len(durKeys) > 0 {
		fmt.Fprintf(&b, "# HELP controlhub_http_request_duration_seconds HTTP request latency distribution in seconds.\n")
		fmt.Fprintf(&b, "# TYPE controlhub_http_request_duration_seconds histogram\n")
		for _, k := range durKeys {
			h := r.httpDurations[k]
			for i, bound := range r.buckets {
				fmt.Fprintf(&b, "controlhub_http_request_duration_seconds_bucket{method=%q,route=%q,le=%q} %d\n",
					k.method, k.route, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
			}
			fmt.Fprintf(&b, "controlhub_http_request_duration_seconds_bucket{method=%q,route=%q,le=\"+Inf\"} %d\n",
				k.method, k.route, h.count)
			fmt.Fprintf(&b, "controlhub_http_request_duration_seconds_sum{method=%q,route=%q} %.6f\n",
				k.method, k.route, h.sum)
			fmt.Fprintf(&b, "controlhub_http_request_duration_seconds_count{method=%q,route=%q} %d\n",
				k.method, k.route, h.count)
		}
	}
	r.mu.RUnlock()

	r.ops.writePrometheus(&b)
	r.scheduler.writePrometheus(&b)
	r.phase3.writePrometheus(&b)
	r.dbdiag.writePrometheus(&b)
	r.sqlexec.writePrometheus(&b)
	r.v110.writePrometheus(&b)
	r.dataExports.writePrometheus(&b)

	_, _ = io.WriteString(w, b.String())
}

func bearerMatches(authHeader, expected string) bool {
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if len(got) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func normalizeMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return m
	default:
		return "OTHER"
	}
}

func normalizeRoute(pattern string) string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "unmatched"
	}
	return pattern
}

func statusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sw *statusWriter) WriteHeader(code int) {
	if !sw.wroteHeader {
		sw.status = code
		sw.wroteHeader = true
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(p []byte) (int, error) {
	if !sw.wroteHeader {
		sw.wroteHeader = true
	}
	return sw.ResponseWriter.Write(p)
}

func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := sw.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (sw *statusWriter) Unwrap() http.ResponseWriter {
	return sw.ResponseWriter
}
