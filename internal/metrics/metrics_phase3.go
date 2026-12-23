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

// DefaultSQLPrecheckDurationBuckets are standard SQL change precheck latency buckets in seconds (ADR-6).
var DefaultSQLPrecheckDurationBuckets = []float64{
	0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0,
}

// Closed low-cardinality label allowlists for v1.7.0 Phase 3 SQL change prechecks
// and Team SQL Snippets (ADR-6 / W1-P0-6). Sorted lexicographically for
// deterministic Prometheus exposition.
var (
	sqlPrecheckEngines    = []string{"mysql", "postgresql", "tidb"}
	sqlPrecheckRiskLevels = []string{"critical", "high", "low", "medium"}
	sqlPrecheckResults    = []string{"lint_only", "live_failed", "live_succeeded", "rejected"}
	sqlPrecheckModes      = []string{"lint_only", "live_impact"}
	teamSnippetActions    = []string{"created", "deleted", "updated"}
	teamSnippetEngines    = []string{"clickhouse", "mysql", "postgresql", "tidb"}
)

type phase3Metrics struct {
	prechecks    map[tripleKey]*atomic.Uint64
	teamSnippets map[pairKey]*atomic.Uint64

	precheckBuckets []float64
	precheckHistMu  sync.RWMutex
	precheckHist    map[pairKey]*histogramValue
}

func newPhase3Metrics() *phase3Metrics {
	p := &phase3Metrics{
		prechecks:       make(map[tripleKey]*atomic.Uint64, len(sqlPrecheckEngines)*len(sqlPrecheckRiskLevels)*len(sqlPrecheckResults)),
		teamSnippets:    make(map[pairKey]*atomic.Uint64, len(teamSnippetActions)*len(teamSnippetEngines)),
		precheckBuckets: slices.Clone(DefaultSQLPrecheckDurationBuckets),
		precheckHist:    make(map[pairKey]*histogramValue, len(sqlPrecheckEngines)*len(sqlPrecheckModes)),
	}
	for _, eng := range sqlPrecheckEngines {
		for _, risk := range sqlPrecheckRiskLevels {
			for _, res := range sqlPrecheckResults {
				p.prechecks[tripleKey{eng, risk, res}] = &atomic.Uint64{}
			}
		}
		for _, mode := range sqlPrecheckModes {
			p.precheckHist[pairKey{eng, mode}] = &histogramValue{
				buckets: make([]uint64, len(p.precheckBuckets)),
			}
		}
	}
	for _, action := range teamSnippetActions {
		for _, eng := range teamSnippetEngines {
			p.teamSnippets[pairKey{action, eng}] = &atomic.Uint64{}
		}
	}
	return p
}

// RecordSQLPrecheck increments controlhub_sql_prechecks_total{engine,risk_level,result}
// and observes duration in controlhub_sql_precheck_duration_seconds{engine,mode}.
func (r *Registry) RecordSQLPrecheck(engine, riskLevel, result, mode string, duration time.Duration) {
	if r == nil || r.phase3 == nil {
		return
	}
	eng := normalizeClosedEnum(engine, sqlPrecheckEngines, "")
	risk := normalizeClosedEnum(riskLevel, sqlPrecheckRiskLevels, "")
	res := normalizeClosedEnum(result, sqlPrecheckResults, "")
	m := normalizeClosedEnum(mode, sqlPrecheckModes, "")
	if eng == "" || risk == "" || res == "" {
		return
	}
	if c := r.phase3.prechecks[tripleKey{eng, risk, res}]; c != nil {
		c.Add(1)
	}
	if m == "" {
		return
	}
	sec := duration.Seconds()
	if sec < 0 {
		sec = 0
	}
	r.phase3.precheckHistMu.Lock()
	if h := r.phase3.precheckHist[pairKey{eng, m}]; h != nil {
		for i, bound := range r.phase3.precheckBuckets {
			if sec <= bound {
				h.buckets[i]++
			}
		}
		h.count++
		h.sum += sec
	}
	r.phase3.precheckHistMu.Unlock()
}

// RecordTeamSnippet increments controlhub_team_snippets_total{action,engine}.
func (r *Registry) RecordTeamSnippet(action, engine string) {
	if r == nil || r.phase3 == nil {
		return
	}
	act := normalizeClosedEnum(action, teamSnippetActions, "")
	eng := normalizeClosedEnum(engine, teamSnippetEngines, "")
	if act == "" || eng == "" {
		return
	}
	if c := r.phase3.teamSnippets[pairKey{act, eng}]; c != nil {
		c.Add(1)
	}
}

func (p *phase3Metrics) writePrometheus(b *strings.Builder) {
	if p == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_prechecks_total Total SQL change prechecks by engine, risk level, and result.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_prechecks_total counter\n")
	for _, eng := range sqlPrecheckEngines {
		for _, risk := range sqlPrecheckRiskLevels {
			for _, res := range sqlPrecheckResults {
				fmt.Fprintf(b, "controlhub_sql_prechecks_total{engine=%q,risk_level=%q,result=%q} %d\n",
					eng, risk, res, p.prechecks[tripleKey{eng, risk, res}].Load())
			}
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_sql_precheck_duration_seconds SQL change precheck latency in seconds by engine and mode.\n")
	fmt.Fprintf(b, "# TYPE controlhub_sql_precheck_duration_seconds histogram\n")
	p.precheckHistMu.RLock()
	for _, eng := range sqlPrecheckEngines {
		for _, mode := range sqlPrecheckModes {
			h := p.precheckHist[pairKey{eng, mode}]
			for i, bound := range p.precheckBuckets {
				fmt.Fprintf(b, "controlhub_sql_precheck_duration_seconds_bucket{engine=%q,mode=%q,le=%q} %d\n",
					eng, mode, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
			}
			fmt.Fprintf(b, "controlhub_sql_precheck_duration_seconds_bucket{engine=%q,mode=%q,le=\"+Inf\"} %d\n", eng, mode, h.count)
			fmt.Fprintf(b, "controlhub_sql_precheck_duration_seconds_sum{engine=%q,mode=%q} %.6f\n", eng, mode, h.sum)
			fmt.Fprintf(b, "controlhub_sql_precheck_duration_seconds_count{engine=%q,mode=%q} %d\n", eng, mode, h.count)
		}
	}
	p.precheckHistMu.RUnlock()

	fmt.Fprintf(b, "# HELP controlhub_team_snippets_total Total governed team SQL snippet mutations by action and engine.\n")
	fmt.Fprintf(b, "# TYPE controlhub_team_snippets_total counter\n")
	for _, act := range teamSnippetActions {
		for _, eng := range teamSnippetEngines {
			fmt.Fprintf(b, "controlhub_team_snippets_total{action=%q,engine=%q} %d\n",
				act, eng, p.teamSnippets[pairKey{act, eng}].Load())
		}
	}
}
