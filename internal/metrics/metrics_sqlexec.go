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

// DefaultSQLExecDurationBuckets are standard managed SQL execution duration
// buckets in seconds (100ms up to 1h).
var DefaultSQLExecDurationBuckets = []float64{
	0.1, 0.5, 1.0, 5.0, 15.0, 30.0, 60.0, 300.0, 900.0, 3600.0,
}

// Closed low-cardinality label allowlists for v1.9.0 Managed SQL Change Execution
// and pull-mode DDL runner telemetry. Sorted lexicographically so Prometheus text
// exposition stays 100% deterministic with zero DB queries during scrapes.
var (
	sqlExecEngines       = []string{"mysql", "postgresql", "tidb"}
	sqlExecModesByEngine = map[string][]string{
		"mysql":      {"dml_batched", "dml_single_tx", "ghost_orphan_cleanup", "mysql_ghost", "mysql_inplace", "mysql_instant", "throttled_archive"},
		"postgresql": {"dml_batched", "dml_single_tx", "pg_repack", "pg_safe_ddl", "throttled_archive"},
		"tidb":       {"dml_batched", "dml_single_tx", "throttled_archive", "tidb_native_ddl"},
	}
	sqlExecEnvironmentTiers  = []string{"development", "production", "staging", "test"}
	sqlExecCompletedOutcomes = []string{"cancelled", "failed", "rolled_back", "succeeded", "unknown"}
	sqlExecCutoverOutcomes   = []string{"approved", "rejected"}
	sqlExecRollbackOutcomes  = []string{"failed", "rejected", "succeeded", "unknown"}
	sqlExecReconcileOutcomes = []string{"failed", "rolled_back", "succeeded"}
	ddlRunnerHeartbeatStates = []string{"error", "ok", "rejected"}
	ddlRunnerClaimJobKinds   = []string{"binlogviz_flashback_apply", "binlogviz_flashback_plan", "mysql_ghost", "none", "pg_repack"}
	ddlRunnerClaimOutcomes   = []string{"claimed", "empty", "rejected"}
)

type sqlExecMetrics struct {
	admitted   map[tripleKey]*atomic.Uint64
	completed  map[tripleKey]*atomic.Uint64
	cutover    map[string]*atomic.Uint64
	rollback   map[pairKey]*atomic.Uint64
	reconcile  map[string]*atomic.Uint64
	heartbeats map[string]*atomic.Uint64
	claims     map[pairKey]*atomic.Uint64

	durationBuckets []float64
	durationHistMu  sync.RWMutex
	durationHist    map[tripleKey]*histogramValue
}

func newSQLExecMetrics() *sqlExecMetrics {
	m := &sqlExecMetrics{
		admitted:        make(map[tripleKey]*atomic.Uint64, 44),
		completed:       make(map[tripleKey]*atomic.Uint64, 55),
		cutover:         make(map[string]*atomic.Uint64, len(sqlExecCutoverOutcomes)),
		rollback:        make(map[pairKey]*atomic.Uint64, len(sqlExecEngines)*len(sqlExecRollbackOutcomes)),
		reconcile:       make(map[string]*atomic.Uint64, len(sqlExecReconcileOutcomes)),
		heartbeats:      make(map[string]*atomic.Uint64, len(ddlRunnerHeartbeatStates)),
		claims:          make(map[pairKey]*atomic.Uint64, len(ddlRunnerClaimJobKinds)*len(ddlRunnerClaimOutcomes)),
		durationBuckets: slices.Clone(DefaultSQLExecDurationBuckets),
		durationHist:    make(map[tripleKey]*histogramValue, 55),
	}

	for _, eng := range sqlExecEngines {
		for _, mode := range sqlExecModesByEngine[eng] {
			for _, tier := range sqlExecEnvironmentTiers {
				m.admitted[tripleKey{eng, mode, tier}] = &atomic.Uint64{}
			}
			for _, out := range sqlExecCompletedOutcomes {
				key := tripleKey{eng, mode, out}
				m.completed[key] = &atomic.Uint64{}
				m.durationHist[key] = &histogramValue{
					buckets: make([]uint64, len(m.durationBuckets)),
				}
			}
		}
		for _, out := range sqlExecRollbackOutcomes {
			m.rollback[pairKey{eng, out}] = &atomic.Uint64{}
		}
	}
	for _, out := range sqlExecCutoverOutcomes {
		m.cutover[out] = &atomic.Uint64{}
	}
	for _, out := range sqlExecReconcileOutcomes {
		m.reconcile[out] = &atomic.Uint64{}
	}
	for _, out := range ddlRunnerHeartbeatStates {
		m.heartbeats[out] = &atomic.Uint64{}
	}
	for _, kind := range ddlRunnerClaimJobKinds {
		for _, out := range ddlRunnerClaimOutcomes {
			m.claims[pairKey{kind, out}] = &atomic.Uint64{}
		}
	}
	return m
}

// RecordSQLExecAdmitted increments
// controlhub_sql_exec_admitted_total{engine,execution_mode,environment_tier}.
func (r *Registry) RecordSQLExecAdmitted(engine, executionMode, environmentTier string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	eng := normalizeClosedEnum(engine, sqlExecEngines, "")
	if eng == "" {
		return
	}
	mode := normalizeClosedEnum(executionMode, sqlExecModesByEngine[eng], "")
	if mode == "" {
		return
	}
	tier := normalizeClosedEnum(environmentTier, sqlExecEnvironmentTiers, "production")
	if c := r.sqlexec.admitted[tripleKey{eng, mode, tier}]; c != nil {
		c.Add(1)
	}
}

// RecordSQLExecCompleted increments
// controlhub_sql_exec_completed_total{engine,execution_mode,outcome} and, when
// duration >= 0, observes controlhub_sql_exec_duration_seconds{engine,execution_mode,outcome}.
// Pass duration < 0 when duration is unavailable (e.g., expired-lease unknown reaps)
// so reaps do not skew latency histograms.
func (r *Registry) RecordSQLExecCompleted(engine, executionMode, outcome string, duration time.Duration) {
	if r == nil || r.sqlexec == nil {
		return
	}
	eng := normalizeClosedEnum(engine, sqlExecEngines, "")
	if eng == "" {
		return
	}
	mode := normalizeClosedEnum(executionMode, sqlExecModesByEngine[eng], "")
	out := normalizeClosedEnum(outcome, sqlExecCompletedOutcomes, "")
	if mode == "" || out == "" {
		return
	}
	key := tripleKey{eng, mode, out}
	if c := r.sqlexec.completed[key]; c != nil {
		c.Add(1)
	}
	if duration < 0 {
		return
	}
	sec := duration.Seconds()
	r.sqlexec.durationHistMu.Lock()
	if h := r.sqlexec.durationHist[key]; h != nil {
		for i, bound := range r.sqlexec.durationBuckets {
			if sec <= bound {
				h.buckets[i]++
			}
		}
		h.count++
		h.sum += sec
	}
	r.sqlexec.durationHistMu.Unlock()
}

// RecordSQLExecCutover increments controlhub_sql_exec_cutover_total{outcome}.
func (r *Registry) RecordSQLExecCutover(outcome string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	out := normalizeClosedEnum(outcome, sqlExecCutoverOutcomes, "")
	if out == "" {
		return
	}
	if c := r.sqlexec.cutover[out]; c != nil {
		c.Add(1)
	}
}

// RecordSQLExecRollback increments controlhub_sql_exec_rollback_total{engine,outcome}.
func (r *Registry) RecordSQLExecRollback(engine, outcome string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	eng := normalizeClosedEnum(engine, sqlExecEngines, "")
	out := normalizeClosedEnum(outcome, sqlExecRollbackOutcomes, "")
	if eng == "" || out == "" {
		return
	}
	if c := r.sqlexec.rollback[pairKey{eng, out}]; c != nil {
		c.Add(1)
	}
}

// RecordSQLExecReconcile increments controlhub_sql_exec_reconcile_total{final_outcome}.
func (r *Registry) RecordSQLExecReconcile(finalOutcome string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	out := normalizeClosedEnum(finalOutcome, sqlExecReconcileOutcomes, "")
	if out == "" {
		return
	}
	if c := r.sqlexec.reconcile[out]; c != nil {
		c.Add(1)
	}
}

// RecordDDLRunnerHeartbeat increments controlhub_ddl_runner_heartbeats_total{outcome}.
func (r *Registry) RecordDDLRunnerHeartbeat(outcome string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	out := normalizeClosedEnum(outcome, ddlRunnerHeartbeatStates, "")
	if out == "" {
		return
	}
	if c := r.sqlexec.heartbeats[out]; c != nil {
		c.Add(1)
	}
}

// RecordDDLRunnerClaim increments controlhub_ddl_runner_claims_total{job_kind,outcome}.
func (r *Registry) RecordDDLRunnerClaim(jobKind, outcome string) {
	if r == nil || r.sqlexec == nil {
		return
	}
	out := normalizeClosedEnum(outcome, ddlRunnerClaimOutcomes, "")
	if out == "" {
		return
	}
	kind := normalizeClosedEnum(jobKind, ddlRunnerClaimJobKinds, "none")
	if c := r.sqlexec.claims[pairKey{kind, out}]; c != nil {
		c.Add(1)
	}
}

func (m *sqlExecMetrics) writePrometheus(b *strings.Builder) {
	if m == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_admitted_total Total managed SQL change executions admitted by engine, execution mode, and environment tier.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_admitted_total counter\n")
	for _, eng := range sqlExecEngines {
		for _, mode := range sqlExecModesByEngine[eng] {
			for _, tier := range sqlExecEnvironmentTiers {
				fmt.Fprintf(b, "controlhub_sql_exec_admitted_total{engine=%q,execution_mode=%q,environment_tier=%q} %d\n",
					eng, mode, tier, m.admitted[tripleKey{eng, mode, tier}].Load())
			}
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_completed_total Total managed SQL change executions completed by engine, execution mode, and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_completed_total counter\n")
	for _, eng := range sqlExecEngines {
		for _, mode := range sqlExecModesByEngine[eng] {
			for _, out := range sqlExecCompletedOutcomes {
				fmt.Fprintf(b, "controlhub_sql_exec_completed_total{engine=%q,execution_mode=%q,outcome=%q} %d\n",
					eng, mode, out, m.completed[tripleKey{eng, mode, out}].Load())
			}
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_duration_seconds Managed SQL change execution duration in seconds by engine, execution mode, and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_duration_seconds histogram\n")
	m.durationHistMu.RLock()
	for _, eng := range sqlExecEngines {
		for _, mode := range sqlExecModesByEngine[eng] {
			for _, out := range sqlExecCompletedOutcomes {
				h := m.durationHist[tripleKey{eng, mode, out}]
				for i, bound := range m.durationBuckets {
					fmt.Fprintf(b, "controlhub_sql_exec_duration_seconds_bucket{engine=%q,execution_mode=%q,outcome=%q,le=%q} %d\n",
						eng, mode, out, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
				}
				fmt.Fprintf(b, "controlhub_sql_exec_duration_seconds_bucket{engine=%q,execution_mode=%q,outcome=%q,le=\"+Inf\"} %d\n",
					eng, mode, out, h.count)
				fmt.Fprintf(b, "controlhub_sql_exec_duration_seconds_sum{engine=%q,execution_mode=%q,outcome=%q} %.6f\n",
					eng, mode, out, h.sum)
				fmt.Fprintf(b, "controlhub_sql_exec_duration_seconds_count{engine=%q,execution_mode=%q,outcome=%q} %d\n",
					eng, mode, out, h.count)
			}
		}
	}
	m.durationHistMu.RUnlock()

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_cutover_total Total managed gh-ost cut-over approval outcomes.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_cutover_total counter\n")
	for _, out := range sqlExecCutoverOutcomes {
		fmt.Fprintf(b, "controlhub_sql_exec_cutover_total{outcome=%q} %d\n", out, m.cutover[out].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_rollback_total Total governed SQL change rollback outcomes by engine.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_rollback_total counter\n")
	for _, eng := range sqlExecEngines {
		for _, out := range sqlExecRollbackOutcomes {
			fmt.Fprintf(b, "controlhub_sql_exec_rollback_total{engine=%q,outcome=%q} %d\n",
				eng, out, m.rollback[pairKey{eng, out}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_exec_reconcile_total Total admin reconciliations of unknown SQL executions by final outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_exec_reconcile_total counter\n")
	for _, out := range sqlExecReconcileOutcomes {
		fmt.Fprintf(b, "controlhub_sql_exec_reconcile_total{final_outcome=%q} %d\n", out, m.reconcile[out].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_ddl_runner_heartbeats_total Total pull-mode DDL runner heartbeats by outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_ddl_runner_heartbeats_total counter\n")
	for _, out := range ddlRunnerHeartbeatStates {
		fmt.Fprintf(b, "controlhub_ddl_runner_heartbeats_total{outcome=%q} %d\n", out, m.heartbeats[out].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_ddl_runner_claims_total Total pull-mode DDL runner job claim requests by job kind and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_ddl_runner_claims_total counter\n")
	for _, kind := range ddlRunnerClaimJobKinds {
		for _, out := range ddlRunnerClaimOutcomes {
			fmt.Fprintf(b, "controlhub_ddl_runner_claims_total{job_kind=%q,outcome=%q} %d\n",
				kind, out, m.claims[pairKey{kind, out}].Load())
		}
	}
}
