package mysql

import (
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestComputeWorkloadDelta_TiDBSummaryEpochBoundaries(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	t2 := t1.Add(5 * time.Minute)

	prev := &workloadPrevState{
		capturedAt:          t0,
		attributionSource:   model.DBWorkloadSourceDigestAST,
		sourceIntervalEpoch: "2026-12-24T01:00:00Z",
		upd:                 100,
		stmts:               10,
		latencyMs:           50.0,
		exam:                200,
	}

	// 1. Same TiDB SUMMARY_BEGIN_TIME epoch: normal subtraction works.
	_, _, dUpd, _, _, dStmt, _, _, _, _, _, reset := computeWorkloadDelta(
		model.DBDiagEngineTiDB,
		prev,
		model.DBTableWorkloadSample{
			AttributionSource:   model.DBWorkloadSourceDigestAST,
			SourceIntervalEpoch: "2026-12-24T01:00:00Z",
			CumUpdateRows:       180,
			CumStmtCount:        18,
			CumLatencyMs:        90.0,
			CumRowsExamined:     360,
		},
		t1,
	)
	if reset || dUpd == nil || *dUpd != 80 || dStmt == nil || *dStmt != 8 {
		t.Fatalf("same-epoch TiDB delta failed: reset=%v dUpd=%v dStmt=%v", reset, dUpd, dStmt)
	}

	// 2. Different TiDB SUMMARY_BEGIN_TIME epoch even with HIGHER counters MUST reset (never subtract across intervals!).
	intervalSec, _, dUpd2, _, _, dStmt2, _, _, _, deltaDigs, _, reset2 := computeWorkloadDelta(
		model.DBDiagEngineTiDB,
		prev,
		model.DBTableWorkloadSample{
			AttributionSource:   model.DBWorkloadSourceDigestAST,
			SourceIntervalEpoch: "2026-12-24T01:30:00Z",
			CumUpdateRows:       150,
			CumStmtCount:        15,
			CumLatencyMs:        75.0,
			CumRowsExamined:     300,
		},
		t2,
	)
	if !reset2 || intervalSec != nil || dUpd2 != nil || dStmt2 != nil || deltaDigs != nil {
		t.Fatalf("cross-epoch TiDB snapshot must reset without subtracting: reset=%v interval=%v dUpd=%v dStmt=%v", reset2, intervalSec, dUpd2, dStmt2)
	}

	// 3. Mixed cluster epochs MUST reset and never subtract.
	_, _, dUpd3, _, _, _, _, _, _, _, _, reset3 := computeWorkloadDelta(
		model.DBDiagEngineTiDB,
		prev,
		model.DBTableWorkloadSample{
			AttributionSource:   model.DBWorkloadSourceDigestAST,
			SourceIntervalEpoch: "mixed",
			CumUpdateRows:       200,
			CumStmtCount:        20,
			CumLatencyMs:        100.0,
			CumRowsExamined:     400,
		},
		t2,
	)
	if !reset3 || dUpd3 != nil {
		t.Fatalf("mixed-epoch TiDB snapshot must reset without subtracting: reset=%v dUpd=%v", reset3, dUpd3)
	}
}

func TestComputeWorkloadDelta_SourceTransitionAndPerDigestDeltas(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(60 * time.Second)
	t2 := t1.Add(60 * time.Second)

	// P1 #19: Transition from table_io (no digest coverage) -> hybrid (90,000 lifetime digest calls):
	// MUST keep valid Table I/O row deltas while establishing a new baseline (nil) for stmt/opBreakdown/digests!
	prevIO := &workloadPrevState{
		capturedAt:        t0,
		attributionSource: model.DBWorkloadSourceTableIO,
		upd:               1000,
		latencyMs:         500.0,
	}
	curHybrid := model.DBTableWorkloadSample{
		AttributionSource: model.DBWorkloadSourceHybrid,
		CumUpdateRows:     1500,
		CumStmtCount:      90000,
		CumLatencyMs:      700.0,
		CumRowsExamined:   500000,
		OpBreakdown: &model.DBWorkloadOpBreakdown{
			Update: model.DBWorkloadOpMetrics{StmtCount: 90000, RowsAffected: 150000, LatencyMs: 50000},
		},
		TopDigests: []model.DBWorkloadDigestItem{
			{Digest: "idle_1m", DigestText: "UPDATE t SET a = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 50000, RowsAffected: 1000000, RowsExamined: 490000},
			{Digest: "active_5k", DigestText: "UPDATE t SET b = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 100, RowsAffected: 1000, RowsExamined: 10000},
		},
	}

	intervalSec, _, dUpd, _, _, dStmt, dExam, dLat, deltaBD, deltaDigs, _, reset := computeWorkloadDelta(model.DBDiagEngineMySQL, prevIO, curHybrid, t1)
	if reset || intervalSec == nil || *intervalSec != 60 {
		t.Fatalf("expected valid 60s table_io interval across coverage transition, got reset=%v interval=%v", reset, intervalSec)
	}
	if dUpd == nil || *dUpd != 500 || dLat == nil || *dLat != 200.0 {
		t.Fatalf("expected preserved MySQL table_io deltas (upd=500, lat=200), got upd=%v lat=%v", dUpd, dLat)
	}
	if dStmt != nil || dExam != nil || deltaBD != nil || deltaDigs != nil {
		t.Fatalf("table_io -> hybrid transition must NOT turn 90k lifetime digest counts into interval delta: dStmt=%v dExam=%v deltaBD=%v deltaDigs=%v", dStmt, dExam, deltaBD, deltaDigs)
	}

	// P1 #17: Next hybrid -> hybrid interval computes exact per-digest deltas:
	// idle_1m stays at 1,000,000 -> delta=0; active_5k goes 1,000 -> 6,000 -> delta=5,000 (ranked #1)!
	prevHybrid := &workloadPrevState{
		capturedAt:        t1,
		attributionSource: model.DBWorkloadSourceHybrid,
		upd:               1500,
		stmts:             90000,
		latencyMs:         700.0,
		exam:              500000,
		breakdown:         curHybrid.OpBreakdown,
		topDigests:        curHybrid.TopDigests,
	}
	curHybrid2 := model.DBTableWorkloadSample{
		AttributionSource: model.DBWorkloadSourceHybrid,
		CumUpdateRows:     6500,
		CumStmtCount:      90500,
		CumLatencyMs:      1100.0,
		CumRowsExamined:   515000,
		OpBreakdown: &model.DBWorkloadOpBreakdown{
			Update: model.DBWorkloadOpMetrics{StmtCount: 90500, RowsAffected: 155000, LatencyMs: 50400},
		},
		TopDigests: []model.DBWorkloadDigestItem{
			{Digest: "idle_1m", DigestText: "UPDATE t SET a = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 50000, RowsAffected: 1000000, RowsExamined: 490000},
			{Digest: "active_5k", DigestText: "UPDATE t SET b = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 600, RowsAffected: 6000, RowsExamined: 25000},
		},
	}

	_, _, dUpd2, _, _, dStmt2, dExam2, _, deltaBD2, deltaDigs2, _, reset2 := computeWorkloadDelta(model.DBDiagEngineMySQL, prevHybrid, curHybrid2, t2)
	if reset2 || dUpd2 == nil || *dUpd2 != 5000 || dStmt2 == nil || *dStmt2 != 500 || dExam2 == nil || *dExam2 != 15000 {
		t.Fatalf("unexpected hybrid->hybrid deltas: reset=%v upd=%v stmt=%v exam=%v", reset2, dUpd2, dStmt2, dExam2)
	}
	if deltaBD2 == nil || deltaBD2.Update.StmtCount != 500 {
		t.Fatalf("unexpected delta op breakdown: %+v", deltaBD2)
	}
	if len(deltaDigs2) != 2 || deltaDigs2[0].Digest != "active_5k" || deltaDigs2[0].RowsAffected != 5000 || deltaDigs2[1].Digest != "idle_1m" || deltaDigs2[1].RowsAffected != 0 {
		t.Fatalf("expected active_5k (5000) ranked above idle_1m (0), got %+v", deltaDigs2)
	}
}

func TestComputeWorkloadDelta_DigestMembershipChurnDoesNotInjectLifetimeCounters(t *testing.T) {
	// P1 #19: Table A has digest d1 visible in both samples (100 -> 105 calls, 500 -> 525 rows,
	// 100 -> 105ms, 1000 -> 1050 examined). Between samples, digest d2 enters top-200 from rank 201
	// carrying 90,000 lifetime calls, 180,000 lifetime rows, 45,000ms latency, 900,000 examined.
	// Matched-digest differencing MUST derive digest-backed deltas strictly from d1 (5 calls),
	// NEVER injecting d2's 90,000 lifetime calls into delta_stmt_count / opBreakdown / latency / examined!
	t0 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	t1 := t0.Add(60 * time.Second)

	d1Prev := model.DBWorkloadDigestItem{
		Digest: "d1", DigestText: "UPDATE orders SET status = ?", OpType: model.DBWorkloadOpUpdate,
		StmtCount: 100, RowsAffected: 500, TotalLatencyMs: 100.0, RowsExamined: 1000,
	}
	d1Cur := model.DBWorkloadDigestItem{
		Digest: "d1", DigestText: "UPDATE orders SET status = ?", OpType: model.DBWorkloadOpUpdate,
		StmtCount: 105, RowsAffected: 525, TotalLatencyMs: 105.0, RowsExamined: 1050,
	}
	d2New := model.DBWorkloadDigestItem{
		Digest: "d2_rank201", DigestText: "UPDATE orders SET notes = ?", OpType: model.DBWorkloadOpUpdate,
		StmtCount: 90000, RowsAffected: 180000, TotalLatencyMs: 45000.0, RowsExamined: 900000,
	}

	t.Run("MySQL hybrid keeps table_io rows+latency and ignores newly-entered digest lifetime calls", func(t *testing.T) {
		prev := &workloadPrevState{
			capturedAt: t0, attributionSource: model.DBWorkloadSourceHybrid,
			upd: 500, stmts: 100, latencyMs: 120.0, exam: 1000,
			breakdown:  &model.DBWorkloadOpBreakdown{Update: model.DBWorkloadOpMetrics{StmtCount: 100, RowsAffected: 500, LatencyMs: 100.0, RowsExamined: 1000}},
			topDigests: []model.DBWorkloadDigestItem{d1Prev},
		}
		cur := model.DBTableWorkloadSample{
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumUpdateRows:     526, // 25 from d1 + 1 from d2 in physical table_io
			CumStmtCount:      90105,
			CumLatencyMs:      132.0, // table_io latency
			CumRowsExamined:   901050,
			OpBreakdown:       &model.DBWorkloadOpBreakdown{Update: model.DBWorkloadOpMetrics{StmtCount: 90105, RowsAffected: 180525, LatencyMs: 45105.0, RowsExamined: 901050}},
			TopDigests:        []model.DBWorkloadDigestItem{d2New, d1Cur},
		}

		_, _, dUpd, _, _, dStmt, dExam, dLat, deltaBD, deltaDigs, _, reset := computeWorkloadDelta(model.DBDiagEngineMySQL, prev, cur, t1)
		if reset {
			t.Fatalf("unexpected counter reset")
		}
		if dUpd == nil || *dUpd != 26 || dLat == nil || *dLat != 12.0 {
			t.Fatalf("expected MySQL table_io deltas (upd=26, lat=12.0), got upd=%v lat=%v", dUpd, dLat)
		}
		if dStmt == nil || *dStmt != 5 {
			t.Fatalf("delta_stmt_count = %v, want strictly 5 (must not inject 90,000 rank-201 calls)", dStmt)
		}
		if dExam == nil || *dExam != 50 {
			t.Fatalf("delta_rows_examined = %v, want strictly 50", dExam)
		}
		if deltaBD == nil || deltaBD.Update.StmtCount != 5 || deltaBD.Update.RowsAffected != 25 {
			t.Fatalf("unexpected matched delta opBreakdown: %+v", deltaBD)
		}
		if len(deltaDigs) != 2 || deltaDigs[0].Digest != "d1" || deltaDigs[0].StmtCount != 5 || deltaDigs[1].Digest != "d2_rank201" || deltaDigs[1].StmtCount != 0 {
			t.Fatalf("expected d1(5) and d2_rank201(0), got %+v", deltaDigs)
		}
	})

	t.Run("PostgreSQL hybrid ignores newly-entered digest lifetime latency and calls", func(t *testing.T) {
		prev := &workloadPrevState{
			capturedAt: t0, attributionSource: model.DBWorkloadSourceHybrid,
			upd: 500, stmts: 100, latencyMs: 100.0, exam: 2000,
			topDigests: []model.DBWorkloadDigestItem{d1Prev},
		}
		cur := model.DBTableWorkloadSample{
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumUpdateRows:     526,
			CumStmtCount:      90105,
			CumLatencyMs:      45105.0, // digest-backed latency on PG
			CumRowsExamined:   2040,    // table_io examined on PG
			TopDigests:        []model.DBWorkloadDigestItem{d2New, d1Cur},
		}

		_, _, dUpd, _, _, dStmt, dExam, dLat, _, _, _, reset := computeWorkloadDelta(model.DBDiagEnginePostgreSQL, prev, cur, t1)
		if reset || dUpd == nil || *dUpd != 26 || dExam == nil || *dExam != 40 {
			t.Fatalf("expected PG table_io deltas (upd=26, exam=40), got reset=%v upd=%v exam=%v", reset, dUpd, dExam)
		}
		if dStmt == nil || *dStmt != 5 || dLat == nil || *dLat != 5.0 {
			t.Fatalf("expected PG matched digest deltas (stmt=5, lat=5.0), got stmt=%v lat=%v", dStmt, dLat)
		}
	})

	t.Run("Digest-only eviction of unrelated digest does not falsely trigger reset", func(t *testing.T) {
		dEvicted := model.DBWorkloadDigestItem{
			Digest: "d_evicted", DigestText: "UPDATE orders SET flag = ?", OpType: model.DBWorkloadOpUpdate,
			StmtCount: 50000, RowsAffected: 50000, TotalLatencyMs: 20000.0, RowsExamined: 50000,
		}
		prev := &workloadPrevState{
			capturedAt: t0, attributionSource: model.DBWorkloadSourceDigestAST,
			upd: 50500, stmts: 50100, latencyMs: 20100.0, exam: 51000,
			topDigests: []model.DBWorkloadDigestItem{dEvicted, d1Prev},
		}
		cur := model.DBTableWorkloadSample{
			AttributionSource: model.DBWorkloadSourceDigestAST,
			CumUpdateRows:     525, CumStmtCount: 105, CumLatencyMs: 105.0, CumRowsExamined: 1050,
			TopDigests: []model.DBWorkloadDigestItem{d1Cur},
		}
		_, _, dUpd, _, _, dStmt, _, dLat, _, _, _, reset := computeWorkloadDelta(model.DBDiagEngineTiDB, prev, cur, t1)
		if reset || dUpd == nil || *dUpd != 25 || dStmt == nil || *dStmt != 5 || dLat == nil || *dLat != 5.0 {
			t.Fatalf("evicting unrelated digest must preserve matched d1 deltas without false reset: reset=%v upd=%v stmt=%v lat=%v", reset, dUpd, dStmt, dLat)
		}
	})
}

func TestDecodePersistedTopDigests_SuppressesLegacyBareArrayCounts(t *testing.T) {
	// P1 #17: Legacy non-envelope JSON arrays in top_digests_json stored cumulative
	// lifetime totals; reading them MUST suppress unproven counts to zero with hasDelta=false.
	legacyJSON := `[{"digest":"old_cum","digestText":"UPDATE orders SET status = ?","opType":"update","stmtCount":50000,"rowsAffected":1000000,"totalLatencyMs":99999.5,"rowsExamined":2000000,"writeTargetConfirmed":true}]`
	items, hasDelta := decodePersistedTopDigests(legacyJSON, false)
	if hasDelta {
		t.Fatal("legacy bare array must NOT set hasDelta=true")
	}
	if len(items) != 1 || items[0].StmtCount != 0 || items[0].RowsAffected != 0 || items[0].TotalLatencyMs != 0 || items[0].RowsExamined != 0 {
		t.Fatalf("legacy bare array must zero unproven cumulative counts, got %+v", items)
	}

	// Structured envelope with delta returns exact delta counts and hasDelta=true.
	envJSON := `{"cum":[{"digest":"d1","digestText":"UPDATE orders SET status = ?","opType":"update","stmtCount":105,"rowsAffected":525}],"delta":[{"digest":"d1","digestText":"UPDATE orders SET status = ?","opType":"update","stmtCount":5,"rowsAffected":25,"totalLatencyMs":12.5,"rowsExamined":50,"writeTargetConfirmed":true}]}`
	envItems, envHasDelta := decodePersistedTopDigests(envJSON, false)
	if !envHasDelta || len(envItems) != 1 || envItems[0].StmtCount != 5 || envItems[0].RowsAffected != 25 {
		t.Fatalf("expected envelope delta counts (5, 25), got hasDelta=%v items=%+v", envHasDelta, envItems)
	}
}
