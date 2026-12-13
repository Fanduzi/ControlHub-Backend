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

// DefaultDBDiagPollDurationBuckets are standard database diagnostic poll
// duration buckets in seconds.
var DefaultDBDiagPollDurationBuckets = []float64{
	0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0,
}

// Closed low-cardinality label allowlists for v1.8.0 Database Diagnostics and
// Controlled Remediation telemetry. Sorted lexicographically so Prometheus text
// exposition stays 100% deterministic with zero DB queries during scrapes.
var (
	dbDiagEngines           = []string{"mysql", "postgresql", "tidb"}
	dbDiagPollOutcomes      = []string{"critical", "drift", "error", "healthy", "rejected", "unreachable", "unsupported", "warning"}
	dbRemActionKinds        = []string{"mysql_kill_connection", "mysql_kill_query", "pg_cancel_backend", "pg_terminate_backend", "tidb_kill_connection", "tidb_kill_query"}
	dbRemOutcomes           = []string{"delivered", "failed", "not_found", "observed_ended", "rejected_stale", "unknown"}
	dbRemFinalizationPhases = []string{"post_dispatch", "pre_dispatch"}
)

type dbdiagMetrics struct {
	polls                map[pairKey]*atomic.Uint64
	remediations         map[tripleKey]*atomic.Uint64
	finalizationFailures map[pairKey]*atomic.Uint64

	pollBuckets []float64
	pollHistMu  sync.RWMutex
	pollHist    map[string]*histogramValue
}

func newDBDiagMetrics() *dbdiagMetrics {
	d := &dbdiagMetrics{
		polls:                make(map[pairKey]*atomic.Uint64, len(dbDiagEngines)*len(dbDiagPollOutcomes)),
		remediations:         make(map[tripleKey]*atomic.Uint64, len(dbDiagEngines)*len(dbRemActionKinds)*len(dbRemOutcomes)),
		finalizationFailures: make(map[pairKey]*atomic.Uint64, len(dbDiagEngines)*len(dbRemFinalizationPhases)),
		pollBuckets:          slices.Clone(DefaultDBDiagPollDurationBuckets),
		pollHist:             make(map[string]*histogramValue, len(dbDiagEngines)),
	}
	for _, eng := range dbDiagEngines {
		for _, out := range dbDiagPollOutcomes {
			d.polls[pairKey{eng, out}] = &atomic.Uint64{}
		}
		d.pollHist[eng] = &histogramValue{
			buckets: make([]uint64, len(d.pollBuckets)),
		}
		for _, kind := range dbRemActionKinds {
			for _, out := range dbRemOutcomes {
				d.remediations[tripleKey{eng, kind, out}] = &atomic.Uint64{}
			}
		}
		for _, phase := range dbRemFinalizationPhases {
			d.finalizationFailures[pairKey{eng, phase}] = &atomic.Uint64{}
		}
	}
	return d
}

// RecordDBDiagPoll increments controlhub_db_diagnostics_polls_total{engine,outcome}
// and observes poll duration in controlhub_db_diagnostics_poll_duration_seconds{engine}.
func (r *Registry) RecordDBDiagPoll(engine, outcome string, duration time.Duration) {
	if r == nil || r.dbdiag == nil {
		return
	}
	eng := normalizeClosedEnum(engine, dbDiagEngines, "")
	out := normalizeClosedEnum(outcome, dbDiagPollOutcomes, "error")
	if eng == "" || out == "" {
		return
	}
	if c := r.dbdiag.polls[pairKey{eng, out}]; c != nil {
		c.Add(1)
	}
	sec := duration.Seconds()
	if sec < 0 {
		sec = 0
	}
	r.dbdiag.pollHistMu.Lock()
	if h := r.dbdiag.pollHist[eng]; h != nil {
		for i, bound := range r.dbdiag.pollBuckets {
			if sec <= bound {
				h.buckets[i]++
			}
		}
		h.count++
		h.sum += sec
	}
	r.dbdiag.pollHistMu.Unlock()
}

// RecordDBRemediation increments controlhub_db_remediations_total{engine,action_kind,outcome}.
func (r *Registry) RecordDBRemediation(engine, actionKind, outcome string) {
	if r == nil || r.dbdiag == nil {
		return
	}
	eng := normalizeClosedEnum(engine, dbDiagEngines, "")
	kind := normalizeClosedEnum(actionKind, dbRemActionKinds, "")
	out := normalizeClosedEnum(outcome, dbRemOutcomes, "failed")
	if eng == "" || kind == "" || out == "" {
		return
	}
	if c := r.dbdiag.remediations[tripleKey{eng, kind, out}]; c != nil {
		c.Add(1)
	}
}

// RecordDBRemediationFinalizationFailure increments
// controlhub_db_remediation_finalization_failures_total{engine,phase} when a
// committed remediation intent fails to transition durably out of intent_committed.
func (r *Registry) RecordDBRemediationFinalizationFailure(engine, phase string) {
	if r == nil || r.dbdiag == nil {
		return
	}
	eng := normalizeClosedEnum(engine, dbDiagEngines, "")
	ph := normalizeClosedEnum(phase, dbRemFinalizationPhases, "post_dispatch")
	if eng == "" || ph == "" {
		return
	}
	if c := r.dbdiag.finalizationFailures[pairKey{eng, ph}]; c != nil {
		c.Add(1)
	}
}

func (d *dbdiagMetrics) writePrometheus(b *strings.Builder) {
	if d == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_db_diagnostics_polls_total Total database diagnostic overview polls by engine and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_db_diagnostics_polls_total counter\n")
	for _, eng := range dbDiagEngines {
		for _, out := range dbDiagPollOutcomes {
			fmt.Fprintf(b, "controlhub_db_diagnostics_polls_total{engine=%q,outcome=%q} %d\n",
				eng, out, d.polls[pairKey{eng, out}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_db_diagnostics_poll_duration_seconds Database diagnostic poll duration in seconds by engine.\n")
	fmt.Fprintf(b, "# TYPE controlhub_db_diagnostics_poll_duration_seconds histogram\n")
	d.pollHistMu.RLock()
	for _, eng := range dbDiagEngines {
		h := d.pollHist[eng]
		for i, bound := range d.pollBuckets {
			fmt.Fprintf(b, "controlhub_db_diagnostics_poll_duration_seconds_bucket{engine=%q,le=%q} %d\n",
				eng, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
		}
		fmt.Fprintf(b, "controlhub_db_diagnostics_poll_duration_seconds_bucket{engine=%q,le=\"+Inf\"} %d\n", eng, h.count)
		fmt.Fprintf(b, "controlhub_db_diagnostics_poll_duration_seconds_sum{engine=%q} %.6f\n", eng, h.sum)
		fmt.Fprintf(b, "controlhub_db_diagnostics_poll_duration_seconds_count{engine=%q} %d\n", eng, h.count)
	}
	d.pollHistMu.RUnlock()

	fmt.Fprintf(b, "# HELP controlhub_db_remediations_total Total governed database session remediation actions by engine, action kind, and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_db_remediations_total counter\n")
	for _, eng := range dbDiagEngines {
		for _, kind := range dbRemActionKinds {
			for _, out := range dbRemOutcomes {
				fmt.Fprintf(b, "controlhub_db_remediations_total{engine=%q,action_kind=%q,outcome=%q} %d\n",
					eng, kind, out, d.remediations[tripleKey{eng, kind, out}].Load())
			}
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_db_remediation_finalization_failures_total Total database remediation ledger finalization failures leaving an intent unresolved.\n")
	fmt.Fprintf(b, "# TYPE controlhub_db_remediation_finalization_failures_total counter\n")
	for _, eng := range dbDiagEngines {
		for _, phase := range dbRemFinalizationPhases {
			fmt.Fprintf(b, "controlhub_db_remediation_finalization_failures_total{engine=%q,phase=%q} %d\n",
				eng, phase, d.finalizationFailures[pairKey{eng, phase}].Load())
		}
	}
}
