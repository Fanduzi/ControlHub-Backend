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
			{Digest: "idle_1m", DigestText: "UPDATE t SET a = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 50000, RowsAffected: 1000000},
			{Digest: "active_5k", DigestText: "UPDATE t SET b = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 100, RowsAffected: 1000},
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
			{Digest: "idle_1m", DigestText: "UPDATE t SET a = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 50000, RowsAffected: 1000000},
			{Digest: "active_5k", DigestText: "UPDATE t SET b = ?", OpType: model.DBWorkloadOpUpdate, StmtCount: 600, RowsAffected: 6000},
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
