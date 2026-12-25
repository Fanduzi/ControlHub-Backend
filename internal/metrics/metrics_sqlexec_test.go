package metrics

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type zeroQueryDBStatsStub struct {
	statsCalls atomic.Int64
}

func (s *zeroQueryDBStatsStub) Stats() sql.DBStats {
	s.statsCalls.Add(1)
	return sql.DBStats{OpenConnections: 4, InUse: 1, Idle: 3}
}

func TestSQLExecMetrics_PreSeeded_ZeroDBScrape_ClosedCardinality_And_Histogram(t *testing.T) {
	dbStats := &zeroQueryDBStatsStub{}
	reg := NewRegistry("1.9.0").WithDBStats(dbStats)

	// 1. Pre-seeded zero values before any SQL execution or DDL runner activity.
	recPre := httptest.NewRecorder()
	reqPre := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reg.Handler("")(recPre, reqPre)
	if recPre.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", recPre.Code)
	}
	if dbStats.statsCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 in-memory sql.DB.Stats() call, got %d", dbStats.statsCalls.Load())
	}
	pre := recPre.Body.String()
	for _, family := range []string{
		"controlhub_sql_exec_admitted_total",
		"controlhub_sql_exec_completed_total",
		"controlhub_sql_exec_duration_seconds_bucket",
		"controlhub_sql_exec_duration_seconds_sum",
		"controlhub_sql_exec_duration_seconds_count",
		"controlhub_sql_exec_cutover_total",
		"controlhub_sql_exec_rollback_total",
		"controlhub_sql_exec_reconcile_total",
		"controlhub_ddl_runner_heartbeats_total",
		"controlhub_ddl_runner_claims_total",
	} {
		if !strings.Contains(pre, family) {
			t.Fatalf("pre-seeded /metrics output missing family %q", family)
		}
	}

	// 2. Verify exact closed label sets and bounded series cardinality on every SQL execution family.
	expectedSeriesCounts := map[string]int{
		"controlhub_sql_exec_admitted_total":          64,  // 16 valid (engine,mode) * 4 tiers
		"controlhub_sql_exec_completed_total":         80,  // 16 valid (engine,mode) * 5 outcomes
		"controlhub_sql_exec_duration_seconds_bucket": 880, // 80 * (10 finite + 1 +Inf)
		"controlhub_sql_exec_duration_seconds_sum":    80,
		"controlhub_sql_exec_duration_seconds_count":  80,
		"controlhub_sql_exec_cutover_total":           2,
		"controlhub_sql_exec_rollback_total":          12, // 3 engines * 4 outcomes
		"controlhub_sql_exec_reconcile_total":         3,
		"controlhub_ddl_runner_heartbeats_total":      3,  // error, ok, rejected
		"controlhub_ddl_runner_claims_total":          15, // 5 job_kinds * 3 outcomes
	}
	lineRe := regexp.MustCompile(`^(controlhub_(?:sql_exec|ddl_runner)_[a-z0-9_]+)\{([^}]*)\}\s+`)
	labelKeyRe := regexp.MustCompile(`([a-z_]+)="`)
	gotSeriesCounts := make(map[string]int)
	gotLabelKeys := make(map[string]map[string]struct{})
	for _, line := range strings.Split(pre, "\n") {
		m := lineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := m[1]
		gotSeriesCounts[name]++
		if _, ok := gotLabelKeys[name]; !ok {
			gotLabelKeys[name] = make(map[string]struct{})
		}
		for _, lm := range labelKeyRe.FindAllStringSubmatch(m[2], -1) {
			gotLabelKeys[name][lm[1]] = struct{}{}
		}
	}
	for name, wantCount := range expectedSeriesCounts {
		if gotSeriesCounts[name] != wantCount {
			t.Fatalf("metric %q emitted %d series, want exact bounded count %d", name, gotSeriesCounts[name], wantCount)
		}
	}
	for name, keys := range gotLabelKeys {
		for _, forbidden := range []string{"resource_id", "database_name", "execution_key", "runner_key", "user_id"} {
			if _, found := keys[forbidden]; found {
				t.Fatalf("metric %q emitted forbidden high-cardinality label %q", name, forbidden)
			}
		}
	}

	// 3. Record valid closed-enum events alongside adversarial high-cardinality / cross-engine inputs.
	reg.RecordSQLExecAdmitted("mysql", "dml_single_tx", "production")
	reg.RecordSQLExecAdmitted("mysql", "throttled_archive", "staging")
	reg.RecordSQLExecAdmitted("mysql", "ghost_orphan_cleanup", "staging")
	reg.RecordSQLExecAdmitted("postgresql", "dml_batched", "")                 // empty tier fails closed -> production
	reg.RecordSQLExecAdmitted("postgresql", "ghost_orphan_cleanup", "staging") // invalid cross-engine pair ignored
	reg.RecordSQLExecAdmitted("postgresql", "mysql_ghost", "staging")
	reg.RecordSQLExecAdmitted("oracle_res_42", "evil_db_orders", "exec_key_99")

	reg.RecordSQLExecCompleted("mysql", "mysql_ghost", "succeeded", 12*time.Second)
	reg.RecordSQLExecCompleted("postgresql", "pg_safe_ddl", "failed", 450*time.Millisecond)
	reg.RecordSQLExecCompleted("tidb", "tidb_native_ddl", "unknown", -1) // expired lease reap: counter only, no histogram observation
	reg.RecordSQLExecCompleted("mysql", "dml_batched", "rolled_back", 0)
	reg.RecordSQLExecCompleted("mysql", "dml_single_tx", "cancelled", 2*time.Second)
	reg.RecordSQLExecCompleted("mysql", "pg_safe_ddl", "succeeded", time.Second)

	reg.RecordSQLExecCutover("approved")
	reg.RecordSQLExecCutover("rejected")
	reg.RecordSQLExecCutover("runner_key_evil")

	reg.RecordSQLExecRollback("postgresql", "succeeded")
	reg.RecordSQLExecRollback("mysql", "unknown")
	reg.RecordSQLExecRollback("mysql", "rejected")
	reg.RecordSQLExecRollback("tidb", "failed")
	reg.RecordSQLExecRollback("evil_engine", "evil_outcome")

	reg.RecordSQLExecReconcile("succeeded")
	reg.RecordSQLExecReconcile("failed")
	reg.RecordSQLExecReconcile("rolled_back")
	reg.RecordSQLExecReconcile("user_123")

	reg.RecordDDLRunnerHeartbeat("ok")
	reg.RecordDDLRunnerHeartbeat("rejected")
	reg.RecordDDLRunnerHeartbeat("error")
	reg.RecordDDLRunnerHeartbeat("runner_key_secret")

	reg.RecordDDLRunnerClaim("mysql_ghost", "claimed")
	reg.RecordDDLRunnerClaim("pg_repack", "claimed")
	reg.RecordDDLRunnerClaim("binlogviz_flashback_plan", "claimed")
	reg.RecordDDLRunnerClaim("binlogviz_flashback_apply", "claimed")
	reg.RecordDDLRunnerClaim("", "empty")
	reg.RecordDDLRunnerClaim("evil_job_id_9", "rejected")

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	body := buf.String()

	for _, want := range []string{
		`controlhub_sql_exec_admitted_total{engine="mysql",execution_mode="dml_single_tx",environment_tier="production"} 1`,
		`controlhub_sql_exec_admitted_total{engine="mysql",execution_mode="throttled_archive",environment_tier="staging"} 1`,
		`controlhub_sql_exec_admitted_total{engine="mysql",execution_mode="ghost_orphan_cleanup",environment_tier="staging"} 1`,
		`controlhub_sql_exec_admitted_total{engine="postgresql",execution_mode="dml_batched",environment_tier="production"} 1`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded"} 1`,
		`controlhub_sql_exec_duration_seconds_bucket{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded",le="15"} 1`,
		`controlhub_sql_exec_duration_seconds_bucket{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded",le="5"} 0`,
		`controlhub_sql_exec_completed_total{engine="postgresql",execution_mode="pg_safe_ddl",outcome="failed"} 1`,
		`controlhub_sql_exec_duration_seconds_bucket{engine="postgresql",execution_mode="pg_safe_ddl",outcome="failed",le="0.5"} 1`,
		`controlhub_sql_exec_duration_seconds_bucket{engine="postgresql",execution_mode="pg_safe_ddl",outcome="failed",le="0.1"} 0`,
		// Negative duration (expired lease sweep) increments counter without polluting duration histogram.
		`controlhub_sql_exec_completed_total{engine="tidb",execution_mode="tidb_native_ddl",outcome="unknown"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="tidb",execution_mode="tidb_native_ddl",outcome="unknown"} 0`,
		// Zero duration IS observed (e.g. frozen fake clock or instantaneous execution).
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_batched",outcome="rolled_back"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="dml_batched",outcome="rolled_back"} 1`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_single_tx",outcome="cancelled"} 1`,
		`controlhub_sql_exec_cutover_total{outcome="approved"} 1`,
		`controlhub_sql_exec_cutover_total{outcome="rejected"} 1`,
		`controlhub_sql_exec_rollback_total{engine="postgresql",outcome="succeeded"} 1`,
		`controlhub_sql_exec_rollback_total{engine="mysql",outcome="unknown"} 1`,
		`controlhub_sql_exec_rollback_total{engine="mysql",outcome="rejected"} 1`,
		`controlhub_sql_exec_rollback_total{engine="tidb",outcome="failed"} 1`,
		`controlhub_sql_exec_reconcile_total{final_outcome="succeeded"} 1`,
		`controlhub_sql_exec_reconcile_total{final_outcome="failed"} 1`,
		`controlhub_sql_exec_reconcile_total{final_outcome="rolled_back"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="ok"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="rejected"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="error"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="mysql_ghost",outcome="claimed"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="binlogviz_flashback_plan",outcome="claimed"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="binlogviz_flashback_apply",outcome="claimed"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="none",outcome="empty"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="none",outcome="rejected"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("WritePrometheus missing %q", want)
		}
	}

	for _, forbidden := range []string{
		"oracle_res_42",
		"evil_db_orders",
		"exec_key_99",
		"runner_key_evil",
		"evil_engine",
		"evil_outcome",
		"user_123",
		"runner_key_secret",
		"evil_job_id_9",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("WritePrometheus leaked unbounded label value %q", forbidden)
		}
	}
}

func TestSQLExecMetrics_ConcurrentRecordAndScrape(t *testing.T) {
	reg := NewRegistry("1.9.0")
	const (
		writers    = 6
		iterations = 150
		readers    = 3
	)

	var done atomic.Bool
	var readerWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			var buf bytes.Buffer
			for !done.Load() {
				buf.Reset()
				reg.WritePrometheus(&buf)
				if !strings.Contains(buf.String(), "controlhub_sql_exec_admitted_total") {
					t.Errorf("scrape missing controlhub_sql_exec_admitted_total")
					return
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := 0; i < iterations; i++ {
				reg.RecordSQLExecAdmitted("mysql", "dml_single_tx", "production")
				reg.RecordSQLExecCompleted("mysql", "dml_single_tx", "succeeded", time.Duration(id+1)*100*time.Millisecond)
				reg.RecordSQLExecCutover("approved")
				reg.RecordSQLExecRollback("postgresql", "succeeded")
				reg.RecordSQLExecReconcile("succeeded")
				reg.RecordDDLRunnerHeartbeat("ok")
				reg.RecordDDLRunnerClaim("mysql_ghost", "claimed")
			}
		}(w)
	}

	writerWG.Wait()
	done.Store(true)
	readerWG.Wait()

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	body := buf.String()
	total := writers * iterations
	for _, want := range []string{
		fmt.Sprintf(`controlhub_sql_exec_admitted_total{engine="mysql",execution_mode="dml_single_tx",environment_tier="production"} %d`, total),
		fmt.Sprintf(`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_single_tx",outcome="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="dml_single_tx",outcome="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_sql_exec_cutover_total{outcome="approved"} %d`, total),
		fmt.Sprintf(`controlhub_sql_exec_rollback_total{engine="postgresql",outcome="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_sql_exec_reconcile_total{final_outcome="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_ddl_runner_heartbeats_total{outcome="ok"} %d`, total),
		fmt.Sprintf(`controlhub_ddl_runner_claims_total{job_kind="mysql_ghost",outcome="claimed"} %d`, total),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("concurrent final WritePrometheus missing %q", want)
		}
	}
}

func TestSQLExecHighFailureRate_DisjointRatioVerification(t *testing.T) {
	computeHighFailureRate := func(reg *Registry) float64 {
		var forwardFail, forwardTotal, rbFail, rbTotal uint64
		for _, eng := range sqlExecEngines {
			for _, mode := range sqlExecModesByEngine[eng] {
				for _, out := range []string{"succeeded", "failed", "cancelled", "unknown"} {
					v := reg.sqlexec.completed[tripleKey{eng, mode, out}].Load()
					forwardTotal += v
					if out == "failed" || out == "unknown" {
						forwardFail += v
					}
				}
			}
			for _, out := range []string{"succeeded", "failed", "unknown"} {
				v := reg.sqlexec.rollback[pairKey{eng, out}].Load()
				rbTotal += v
				if out == "failed" || out == "unknown" {
					rbFail += v
				}
			}
		}
		denom := forwardTotal + rbTotal
		if denom == 0 {
			return 0
		}
		return float64(forwardFail+rbFail) / float64(denom)
	}

	// Scenario A: 3 forward successes + 1 unknown rollback = 1/4 (25.0%) -> MUST NOT exceed 0.25 threshold.
	regA := NewRegistry("1.9.0")
	for i := 0; i < 3; i++ {
		regA.RecordSQLExecCompleted("mysql", "dml_single_tx", "succeeded", time.Second)
	}
	regA.RecordSQLExecRollback("mysql", "unknown")
	if ratio := computeHighFailureRate(regA); ratio != 0.25 || ratio > 0.25 {
		t.Fatalf("Scenario A ratio = %.4f, want exact 0.2500 (not > 0.25)", ratio)
	}

	// Scenario B: 3 forward successes + 2 forward failures + 2 successful rollbacks = 2/7 (~28.57%) -> MUST fire (> 0.25).
	regB := NewRegistry("1.9.0")
	for i := 0; i < 3; i++ {
		regB.RecordSQLExecCompleted("postgresql", "dml_batched", "succeeded", time.Second)
	}
	for i := 0; i < 2; i++ {
		regB.RecordSQLExecCompleted("postgresql", "dml_batched", "failed", time.Second)
		regB.RecordSQLExecRollback("postgresql", "succeeded")
	}
	ratioB := computeHighFailureRate(regB)
	if ratioB <= 0.25 || ratioB < 0.285 || ratioB > 0.286 {
		t.Fatalf("Scenario B ratio = %.4f, want ~0.2857 (> 0.25)", ratioB)
	}
}
