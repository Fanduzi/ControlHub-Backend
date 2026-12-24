package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	maxWorkloadBatchRows        = 50
	maxWorkloadSnapshotsPerRead = 25000
	maxWorkloadLagPoints        = 5000
	maxWorkloadMarkersPerKind   = 25
	maxStoredCumDigests         = 50
)

type persistedTopDigestsEnvelope struct {
	Cum   []model.DBWorkloadDigestItem `json:"cum,omitempty"`
	Delta []model.DBWorkloadDigestItem `json:"delta,omitempty"`
}

// GetLiveResourceInfoWithScope returns live CMDB database resource info ONLY
// when the caller's live AccessScope allows access to resources.id = resourceID.
func (r *DBDiagnosticsRepository) GetLiveResourceInfoWithScope(ctx context.Context, resourceID uint64) (*service.DBDiagLiveResourceInfo, error) {
	whereClause := "where r.id = ?"
	args := []any{resourceID}
	if scopeSQL, scopeArgs, applied := accessScopePredicate(ctx, "r"); applied {
		whereClause += " and (" + scopeSQL + ")"
		args = append(args, scopeArgs...)
	}

	var info service.DBDiagLiveResourceInfo
	var archivedAt sql.NullTime
	var ownerID, teamID sql.Null[uint64]
	var profEngine, profHost sql.NullString
	var profPort sql.NullInt64
	err := r.db.QueryRowContext(ctx, `
		select r.id, r.name, r.resource_type, r.archived_at,
		       r.environment_id, e.name, e.slug, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1),
		       p.engine, p.host, p.port
		from resources r
		join environments e on e.id = r.environment_id
		left join resource_profiles_database_instance p on p.resource_id = r.id
		`+whereClause, args...).Scan(
		&info.ResourceID, &info.ResourceName, &info.ResourceType, &archivedAt,
		&info.EnvironmentID, &info.EnvironmentName, &info.EnvironmentSlug, &info.EnvironmentTier, &ownerID, &teamID,
		&profEngine, &profHost, &profPort,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get scoped live database resource info: %w", err)
	}
	info.Archived = archivedAt.Valid
	info.OwnerID = nullUint64ToPtr(ownerID)
	info.OwningTeamID = nullUint64ToPtr(teamID)
	if profEngine.Valid {
		info.ProfileEngine = profEngine.String
	}
	if profHost.Valid {
		info.ProfileHost = profHost.String
	}
	if profPort.Valid {
		info.ProfilePort = int(profPort.Int64)
	}
	return &info, nil
}

type workloadPrevState struct {
	capturedAt          time.Time
	attributionSource   string
	sourceIntervalEpoch string
	ins, upd            uint64
	del, sel            uint64
	stmts, exam         uint64
	latencyMs           float64
	breakdown           *model.DBWorkloadOpBreakdown
	topDigests          []model.DBWorkloadDigestItem
}

func computeWorkloadDelta(
	engine string,
	prev *workloadPrevState,
	cur model.DBTableWorkloadSample,
	capturedAt time.Time,
) (
	intervalSec *uint32,
	dIns, dUpd, dDel, dSel, dStmt, dExam *uint64,
	dLat *float64,
	deltaBreakdown *model.DBWorkloadOpBreakdown,
	deltaDigests []model.DBWorkloadDigestItem,
	dominantOp string,
	reset bool,
) {
	if prev == nil {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, false
	}

	// Reject incomparable source interval epochs (e.g. TiDB SUMMARY_BEGIN_TIME
	// rollovers or mixed cluster epochs) even when all counters increased.
	curEpoch := strings.TrimSpace(cur.SourceIntervalEpoch)
	prevEpoch := strings.TrimSpace(prev.sourceIntervalEpoch)
	if curEpoch != "" || prevEpoch != "" {
		if strings.HasPrefix(curEpoch, "mixed") || strings.HasPrefix(prevEpoch, "mixed") || curEpoch != prevEpoch {
			dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
		}
	}

	prevHasIO := prev.attributionSource == model.DBWorkloadSourceTableIO || prev.attributionSource == model.DBWorkloadSourceHybrid
	curHasIO := cur.AttributionSource == model.DBWorkloadSourceTableIO || cur.AttributionSource == model.DBWorkloadSourceHybrid
	prevHasDigest := prev.attributionSource == model.DBWorkloadSourceDigestAST || prev.attributionSource == model.DBWorkloadSourceHybrid
	curHasDigest := cur.AttributionSource == model.DBWorkloadSourceDigestAST || cur.AttributionSource == model.DBWorkloadSourceHybrid

	// Compare each metric family strictly across compatible telemetry sources.
	rowsCompatible := (prevHasIO && curHasIO) || (!prevHasIO && !curHasIO)
	digestCompatible := prevHasDigest && curHasDigest

	eng := strings.ToLower(strings.TrimSpace(engine))
	latCompatible := digestCompatible
	if eng == model.DBDiagEngineMySQL {
		latCompatible = rowsCompatible
	}
	examCompatible := digestCompatible
	if eng == model.DBDiagEnginePostgreSQL {
		examCompatible = rowsCompatible
	}

	if !rowsCompatible && !digestCompatible {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, false
	}

	useMatchedDigests := digestCompatible && len(prev.topDigests) > 0 && len(cur.TopDigests) > 0
	var matched matchedDigestDiff
	if useMatchedDigests {
		matched = diffMatchedDigests(prev.topDigests, cur.TopDigests)
	}

	// Check counter resets strictly within compatible metric groups so a
	// table_io <-> hybrid transition establishes a clean baseline for digest
	// counters while keeping valid Table I/O row deltas intact.
	if rowsCompatible && (prevHasIO && curHasIO || !useMatchedDigests) {
		if cur.CumInsertRows < prev.ins ||
			cur.CumUpdateRows < prev.upd ||
			cur.CumDeleteRows < prev.del ||
			cur.CumSelectRows < prev.sel {
			dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
			return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
		}
	}
	if latCompatible && eng == model.DBDiagEngineMySQL && prevHasIO && curHasIO && cur.CumLatencyMs+0.01 < prev.latencyMs {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
	}
	if examCompatible && eng == model.DBDiagEnginePostgreSQL && prevHasIO && curHasIO && cur.CumRowsExamined < prev.exam {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
	}

	digestReset := false
	if useMatchedDigests {
		// Derive digest-backed reset detection per matched digest so membership
		// churn in the bounded top-N digest query never looks like a reset OR
		// injects lifetime counters from newly-entered digests.
		if matched.resetCount > 0 {
			digestReset = true
		}
	} else if digestCompatible {
		if cur.CumStmtCount < prev.stmts {
			digestReset = true
		}
		if latCompatible && eng != model.DBDiagEngineMySQL && cur.CumLatencyMs+0.01 < prev.latencyMs {
			digestReset = true
		}
		if examCompatible && eng != model.DBDiagEnginePostgreSQL && cur.CumRowsExamined < prev.exam {
			digestReset = true
		}
	}
	if digestReset && !prevHasIO {
		// Digest-only source (e.g. TiDB or MySQL digest_ast): counter decrease is a full reset.
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
	}

	elapsed := capturedAt.Sub(prev.capturedAt)
	sec := uint32(math.Round(elapsed.Seconds()))
	if sec == 0 {
		sec = 1
	}
	intervalSec = &sec

	if rowsCompatible {
		if prevHasIO && curHasIO {
			vi := cur.CumInsertRows - prev.ins
			vu := cur.CumUpdateRows - prev.upd
			vd := cur.CumDeleteRows - prev.del
			vs := cur.CumSelectRows - prev.sel
			dIns, dUpd, dDel, dSel = &vi, &vu, &vd, &vs
			dominantOp = deriveDominantWorkloadOp(vi, vu, vd, vs)
		} else if useMatchedDigests {
			if !digestReset && matched.matchedCount > 0 {
				vi, vu, vd, vs := matched.ins, matched.upd, matched.del, matched.sel
				dIns, dUpd, dDel, dSel = &vi, &vu, &vd, &vs
				dominantOp = deriveDominantWorkloadOp(vi, vu, vd, vs)
			} else {
				dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
			}
		} else {
			vi := cur.CumInsertRows - prev.ins
			vu := cur.CumUpdateRows - prev.upd
			vd := cur.CumDeleteRows - prev.del
			vs := cur.CumSelectRows - prev.sel
			dIns, dUpd, dDel, dSel = &vi, &vu, &vd, &vs
			dominantOp = deriveDominantWorkloadOp(vi, vu, vd, vs)
		}
	} else {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
	}

	if latCompatible {
		if eng == model.DBDiagEngineMySQL && prevHasIO && curHasIO {
			vl := model.RoundTwoDecimals(math.Max(0, cur.CumLatencyMs-prev.latencyMs))
			dLat = &vl
		} else if useMatchedDigests {
			if !digestReset && matched.matchedCount > 0 {
				vl := matched.lat
				dLat = &vl
			}
		} else if !digestReset {
			vl := model.RoundTwoDecimals(math.Max(0, cur.CumLatencyMs-prev.latencyMs))
			dLat = &vl
		}
	}

	if examCompatible {
		if eng == model.DBDiagEnginePostgreSQL && prevHasIO && curHasIO {
			vex := cur.CumRowsExamined - prev.exam
			dExam = &vex
		} else if useMatchedDigests {
			if !digestReset && matched.matchedCount > 0 {
				vex := matched.exam
				dExam = &vex
			}
		} else if !digestReset {
			vex := cur.CumRowsExamined - prev.exam
			dExam = &vex
		}
	}

	if digestCompatible && !digestReset {
		if useMatchedDigests {
			if matched.matchedCount > 0 {
				vst := matched.stmt
				dStmt = &vst
				bd := matched.breakdown
				deltaBreakdown = &bd
				deltaDigests = matched.digests
			}
		} else {
			vst := cur.CumStmtCount - prev.stmts
			dStmt = &vst
			if cur.OpBreakdown != nil && prev.breakdown != nil {
				bd := diffOpBreakdown(*prev.breakdown, *cur.OpBreakdown)
				deltaBreakdown = &bd
			}
			deltaDigests = diffMatchedDigests(prev.topDigests, cur.TopDigests).digests
		}
	}

	return intervalSec, dIns, dUpd, dDel, dSel, dStmt, dExam, dLat, deltaBreakdown, deltaDigests, dominantOp, false
}

type matchedDigestDiff struct {
	digests      []model.DBWorkloadDigestItem
	breakdown    model.DBWorkloadOpBreakdown
	matchedCount int
	resetCount   int
	ins          uint64
	upd          uint64
	del          uint64
	sel          uint64
	stmt         uint64
	lat          float64
	exam         uint64
}

func diffMatchedDigests(prev, cur []model.DBWorkloadDigestItem) matchedDigestDiff {
	if len(cur) == 0 {
		return matchedDigestDiff{}
	}
	prevByKey := make(map[string]model.DBWorkloadDigestItem, len(prev))
	for _, pd := range prev {
		prevByKey[pd.Digest+":"+pd.OpType] = pd
	}
	var res matchedDigestDiff
	out := make([]model.DBWorkloadDigestItem, 0, len(cur))
	for _, cd := range cur {
		ro := cd.ReadOnlyJoinedTables
		if ro == nil {
			ro = []string{}
		}
		item := model.DBWorkloadDigestItem{
			Digest:               cd.Digest,
			DigestText:           cd.DigestText,
			OpType:               cd.OpType,
			WriteTargetConfirmed: cd.WriteTargetConfirmed,
			ReadOnlyJoinedTables: ro,
		}
		pd, ok := prevByKey[cd.Digest+":"+cd.OpType]
		if ok {
			if cd.StmtCount >= pd.StmtCount &&
				cd.RowsAffected >= pd.RowsAffected &&
				cd.TotalLatencyMs+0.01 >= pd.TotalLatencyMs &&
				cd.RowsExamined >= pd.RowsExamined {
				ds := cd.StmtCount - pd.StmtCount
				dr := cd.RowsAffected - pd.RowsAffected
				dl := model.RoundTwoDecimals(math.Max(0, cd.TotalLatencyMs-pd.TotalLatencyMs))
				de := cd.RowsExamined - pd.RowsExamined
				item.StmtCount = ds
				item.RowsAffected = dr
				item.TotalLatencyMs = dl
				item.RowsExamined = de

				res.matchedCount++
				res.stmt += ds
				res.lat = model.RoundTwoDecimals(res.lat + dl)
				res.exam += de
				switch cd.OpType {
				case model.DBWorkloadOpInsert:
					res.ins += dr
					res.breakdown.Insert.StmtCount += ds
					res.breakdown.Insert.RowsAffected += dr
					res.breakdown.Insert.LatencyMs = model.RoundTwoDecimals(res.breakdown.Insert.LatencyMs + dl)
					res.breakdown.Insert.RowsExamined += de
				case model.DBWorkloadOpUpdate:
					res.upd += dr
					res.breakdown.Update.StmtCount += ds
					res.breakdown.Update.RowsAffected += dr
					res.breakdown.Update.LatencyMs = model.RoundTwoDecimals(res.breakdown.Update.LatencyMs + dl)
					res.breakdown.Update.RowsExamined += de
				case model.DBWorkloadOpDelete:
					res.del += dr
					res.breakdown.Delete.StmtCount += ds
					res.breakdown.Delete.RowsAffected += dr
					res.breakdown.Delete.LatencyMs = model.RoundTwoDecimals(res.breakdown.Delete.LatencyMs + dl)
					res.breakdown.Delete.RowsExamined += de
				default:
					res.sel += dr
					res.breakdown.Select.StmtCount += ds
					res.breakdown.Select.RowsAffected += dr
					res.breakdown.Select.LatencyMs = model.RoundTwoDecimals(res.breakdown.Select.LatencyMs + dl)
					res.breakdown.Select.RowsExamined += de
				}
			} else {
				res.resetCount++
			}
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RowsAffected != out[j].RowsAffected {
			return out[i].RowsAffected > out[j].RowsAffected
		}
		if out[i].TotalLatencyMs != out[j].TotalLatencyMs {
			return out[i].TotalLatencyMs > out[j].TotalLatencyMs
		}
		if out[i].StmtCount != out[j].StmtCount {
			return out[i].StmtCount > out[j].StmtCount
		}
		return out[i].Digest < out[j].Digest
	})
	if len(out) > maxStoredCumDigests {
		out = out[:maxStoredCumDigests]
	}
	res.digests = out
	return res
}

func diffOpBreakdown(prev, cur model.DBWorkloadOpBreakdown) model.DBWorkloadOpBreakdown {
	diffOne := func(p, c model.DBWorkloadOpMetrics) model.DBWorkloadOpMetrics {
		out := model.DBWorkloadOpMetrics{}
		if c.StmtCount >= p.StmtCount {
			out.StmtCount = c.StmtCount - p.StmtCount
		}
		if c.RowsAffected >= p.RowsAffected {
			out.RowsAffected = c.RowsAffected - p.RowsAffected
		}
		if c.LatencyMs+0.01 >= p.LatencyMs {
			out.LatencyMs = model.RoundTwoDecimals(math.Max(0, c.LatencyMs-p.LatencyMs))
		}
		if c.RowsExamined >= p.RowsExamined {
			out.RowsExamined = c.RowsExamined - p.RowsExamined
		}
		return out
	}
	return model.DBWorkloadOpBreakdown{
		Insert: diffOne(prev.Insert, cur.Insert),
		Update: diffOne(prev.Update, cur.Update),
		Delete: diffOne(prev.Delete, cur.Delete),
		Select: diffOne(prev.Select, cur.Select),
	}
}

func deriveDominantWorkloadOp(ins, upd, del, sel uint64) string {
	maxVal := sel
	op := model.DBWorkloadOpSelect
	if ins > maxVal {
		maxVal = ins
		op = model.DBWorkloadOpInsert
	}
	if upd > maxVal {
		maxVal = upd
		op = model.DBWorkloadOpUpdate
	}
	if del > maxVal {
		op = model.DBWorkloadOpDelete
	}
	return op
}

// RecordTableWorkloadSnapshotBatch atomically locks db_diagnostic_targets for
// resourceID, verifies expectedGeneration, resolves previous cumulative table
// counters strictly within the same generation, computes reset-safe non-negative
// deltas, and persists up to 50 table rows.
func (r *DBDiagnosticsRepository) RecordTableWorkloadSnapshotBatch(
	ctx context.Context,
	resourceID, expectedGeneration uint64,
	engine string,
	capturedAt time.Time,
	samples []model.DBTableWorkloadSample,
) (bool, error) {
	if resourceID == 0 || expectedGeneration == 0 || len(samples) == 0 {
		return false, nil
	}
	if len(samples) > maxWorkloadBatchRows {
		samples = samples[:maxWorkloadBatchRows]
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin table workload snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var liveGen uint64
	if err := tx.QueryRowContext(ctx, `
		select target_generation
		from db_diagnostic_targets
		where resource_id = ?
		for update
	`, resourceID).Scan(&liveGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock diagnostic target for table workload snapshot: %w", err)
	}
	if liveGen != expectedGeneration {
		return false, nil
	}

	capturedUTC := capturedAt.UTC().Truncate(time.Microsecond)
	var latestCaptured sql.NullTime
	if err := tx.QueryRowContext(ctx, `
		select max(captured_at)
		from db_table_workload_snapshots
		where resource_id = ?
		  and target_generation = ?
	`, resourceID, expectedGeneration).Scan(&latestCaptured); err != nil {
		return false, fmt.Errorf("read latest table workload snapshot timestamp: %w", err)
	}
	if latestCaptured.Valid && !capturedUTC.After(latestCaptured.Time.UTC().Truncate(time.Microsecond)) {
		return false, nil
	}

	for _, s := range samples {
		tblName := strings.TrimSpace(s.TableName)
		if tblName == "" {
			continue
		}
		dbName := strings.TrimSpace(s.DatabaseName)

		var prev *workloadPrevState
		var (
			pCap                             time.Time
			pSrc                             string
			pEpoch                           sql.NullString
			pIns, pUpd, pDel, pSel, pSt, pEx uint64
			pLat                             float64
			pBreakdownRaw, pDigestsRaw       sql.NullString
		)
		prevErr := tx.QueryRowContext(ctx, `
			select captured_at, attribution_source, source_interval_epoch,
			       cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
			       cum_stmt_count, cum_latency_ms, cum_rows_examined,
			       op_breakdown_json, top_digests_json
			from db_table_workload_snapshots
			where resource_id = ?
			  and target_generation = ?
			  and database_name = ?
			  and table_name = ?
			order by captured_at desc, id desc
			limit 1
		`, resourceID, expectedGeneration, dbName, tblName).Scan(
			&pCap, &pSrc, &pEpoch, &pIns, &pUpd, &pDel, &pSel, &pSt, &pLat, &pEx, &pBreakdownRaw, &pDigestsRaw,
		)
		if prevErr == nil {
			prev = &workloadPrevState{
				capturedAt:          pCap.UTC(),
				attributionSource:   pSrc,
				sourceIntervalEpoch: pEpoch.String,
				ins:                 pIns,
				upd:                 pUpd,
				del:                 pDel,
				sel:                 pSel,
				stmts:               pSt,
				latencyMs:           pLat,
				exam:                pEx,
			}
			if pBreakdownRaw.Valid && strings.TrimSpace(pBreakdownRaw.String) != "" {
				var wrapped struct {
					Cum *model.DBWorkloadOpBreakdown `json:"cum,omitempty"`
				}
				if json.Unmarshal([]byte(pBreakdownRaw.String), &wrapped) == nil && wrapped.Cum != nil {
					prev.breakdown = wrapped.Cum
				}
			}
			if pDigestsRaw.Valid && strings.TrimSpace(pDigestsRaw.String) != "" {
				raw := strings.TrimSpace(pDigestsRaw.String)
				if strings.HasPrefix(raw, "{") {
					var env persistedTopDigestsEnvelope
					if json.Unmarshal([]byte(raw), &env) == nil && len(env.Cum) > 0 {
						prev.topDigests = env.Cum
					}
				}
			}
		} else if !errors.Is(prevErr, sql.ErrNoRows) {
			return false, fmt.Errorf("load previous table workload snapshot: %w", prevErr)
		}

		intervalSec, dIns, dUpd, dDel, dSel, dStmt, dExam, dLat, deltaBD, deltaDigests, domOp, reset := computeWorkloadDelta(engine, prev, s, capturedUTC)

		var bdArg any
		if s.OpBreakdown != nil || deltaBD != nil {
			raw, mErr := json.Marshal(struct {
				Cum   *model.DBWorkloadOpBreakdown `json:"cum,omitempty"`
				Delta *model.DBWorkloadOpBreakdown `json:"delta,omitempty"`
			}{
				Cum:   s.OpBreakdown,
				Delta: deltaBD,
			})
			if mErr == nil {
				bdArg = string(raw)
			}
		}
		var digestsArg any
		if len(s.TopDigests) > 0 || len(deltaDigests) > 0 {
			cumDigests := s.TopDigests
			if len(cumDigests) > maxStoredCumDigests {
				cumDigests = cumDigests[:maxStoredCumDigests]
			}
			if raw, mErr := json.Marshal(persistedTopDigestsEnvelope{
				Cum:   cumDigests,
				Delta: deltaDigests,
			}); mErr == nil {
				digestsArg = string(raw)
			}
		}
		var intervalArg any
		if intervalSec != nil {
			intervalArg = *intervalSec
		}
		var epochArg any
		if ep := strings.TrimSpace(s.SourceIntervalEpoch); ep != "" {
			epochArg = model.CleanAlertText(ep, 64, false)
		}
		resetFlag := 0
		if reset {
			resetFlag = 1
		}
		src := s.AttributionSource
		if src != model.DBWorkloadSourceTableIO && src != model.DBWorkloadSourceDigestAST && src != model.DBWorkloadSourceHybrid {
			src = model.DBWorkloadSourceTableIO
		}

		if _, err := tx.ExecContext(ctx, `
			insert into db_table_workload_snapshots (
				resource_id, target_generation, engine, captured_at, interval_sec,
				database_name, table_name, attribution_source, source_interval_epoch,
				cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
				cum_stmt_count, cum_latency_ms, cum_rows_examined,
				delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
				delta_stmt_count, delta_latency_ms, delta_rows_examined,
				op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
			) values (
				?, ?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?
			)
		`,
			resourceID, expectedGeneration, engine, capturedUTC, intervalArg,
			dbName, tblName, src, epochArg,
			s.CumInsertRows, s.CumUpdateRows, s.CumDeleteRows, s.CumSelectRows,
			s.CumStmtCount, model.RoundTwoDecimals(s.CumLatencyMs), s.CumRowsExamined,
			nullableUint64MetricPtr(dIns), nullableUint64MetricPtr(dUpd), nullableUint64MetricPtr(dDel), nullableUint64MetricPtr(dSel),
			nullableUint64MetricPtr(dStmt), nullableFloat64Ptr(dLat), nullableUint64MetricPtr(dExam),
			bdArg, digestsArg, domOp, resetFlag,
		); err != nil {
			return false, fmt.Errorf("insert db_table_workload_snapshots: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit table workload snapshot tx: %w", err)
	}
	return true, nil
}

// UpsertTableWorkloadStatus persists the latest collection outcome and any
// write error for (resource_id, target_generation) so subsequent persisted
// reads reflect permission_denied, unavailable, partial, or write failures
// instead of falsely defaulting to available.
func (r *DBDiagnosticsRepository) UpsertTableWorkloadStatus(
	ctx context.Context,
	st model.DBTableWorkloadStatus,
) error {
	if st.ResourceID == 0 || st.TargetGeneration == 0 {
		return nil
	}
	eng := strings.ToLower(strings.TrimSpace(st.Engine))
	if eng != model.DBDiagEngineMySQL && eng != model.DBDiagEngineTiDB && eng != model.DBDiagEnginePostgreSQL {
		return nil
	}
	capSt := strings.ToLower(strings.TrimSpace(st.CapabilityStatus))
	switch capSt {
	case model.DBWorkloadCapAvailable, model.DBWorkloadCapPartial, model.DBWorkloadCapUnavailable,
		model.DBWorkloadCapPermissionDenied, model.DBWorkloadCapUnsupported:
	default:
		capSt = model.DBWorkloadCapUnavailable
	}
	collectedUTC := st.LastCollectedAt.UTC().Truncate(time.Microsecond)
	if collectedUTC.IsZero() {
		collectedUTC = time.Now().UTC().Truncate(time.Microsecond)
	}
	var reasonArg, writeErrArg any
	if s := strings.TrimSpace(st.CapabilityReason); s != "" {
		reasonArg = model.CleanAlertText(s, 256, false)
	}
	if s := strings.TrimSpace(st.LastWriteError); s != "" {
		writeErrArg = model.CleanAlertText(s, 256, false)
	}

	// Guard ON DUPLICATE KEY UPDATE monotonically on last_collected_at (kept LAST
	// in the assignment list because MySQL evaluates UPDATE assignments left-to-right)
	// so an older slow collection finishing late can never overwrite a newer outcome.
	if _, err := r.db.ExecContext(ctx, `
		insert into db_table_workload_status (
			resource_id, target_generation, engine, capability_status,
			capability_reason, last_collected_at, last_write_error, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?)
		on duplicate key update
			engine = if(values(last_collected_at) >= last_collected_at, values(engine), engine),
			capability_status = if(values(last_collected_at) >= last_collected_at, values(capability_status), capability_status),
			capability_reason = if(values(last_collected_at) >= last_collected_at, values(capability_reason), capability_reason),
			last_write_error = if(values(last_collected_at) >= last_collected_at, values(last_write_error), last_write_error),
			updated_at = if(values(last_collected_at) >= last_collected_at, values(updated_at), updated_at),
			last_collected_at = if(values(last_collected_at) >= last_collected_at, values(last_collected_at), last_collected_at)
	`, st.ResourceID, st.TargetGeneration, eng, capSt, reasonArg, collectedUTC, writeErrArg, collectedUTC); err != nil {
		return fmt.Errorf("upsert db_table_workload_status: %w", err)
	}
	return nil
}

// GetTableWorkloadStatus returns the latest persisted workload collection
// outcome for (resourceID, targetGeneration), or nil when none has been stored.
func (r *DBDiagnosticsRepository) GetTableWorkloadStatus(
	ctx context.Context,
	resourceID, targetGeneration uint64,
) (*model.DBTableWorkloadStatus, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return nil, nil
	}
	var (
		st          model.DBTableWorkloadStatus
		reason, wEr sql.NullString
	)
	err := r.db.QueryRowContext(ctx, `
		select resource_id, target_generation, engine, capability_status,
		       capability_reason, last_collected_at, last_write_error
		from db_table_workload_status
		where resource_id = ? and target_generation = ?
	`, resourceID, targetGeneration).Scan(
		&st.ResourceID, &st.TargetGeneration, &st.Engine, &st.CapabilityStatus,
		&reason, &st.LastCollectedAt, &wEr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get db_table_workload_status: %w", err)
	}
	st.LastCollectedAt = st.LastCollectedAt.UTC()
	if reason.Valid {
		st.CapabilityReason = reason.String
	}
	if wEr.Valid {
		st.LastWriteError = wEr.String
	}
	return &st, nil
}

// ListTableWorkloadSnapshots reads persisted table workload snapshots strictly
// scoped to (resourceID, targetGeneration) within [from, to], optionally
// filtered by exact database.table or table name. It queries newest-first up to
// maxWorkloadSnapshotsPerRead+1 and reverses back to chronological order so the
// newest captures (including a recent refresh) are never silently dropped.
func (r *DBDiagnosticsRepository) ListTableWorkloadSnapshots(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	from, to time.Time,
	tableFilter string,
) ([]model.DBTableWorkloadSnapshotRow, bool, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return []model.DBTableWorkloadSnapshotRow{}, false, nil
	}
	where := []string{
		"resource_id = ?",
		"target_generation = ?",
		"captured_at >= ?",
		"captured_at <= ?",
	}
	args := []any{
		resourceID,
		targetGeneration,
		from.UTC().Truncate(time.Microsecond),
		to.UTC().Truncate(time.Microsecond),
	}
	if tf := strings.TrimSpace(tableFilter); tf != "" {
		if dot := strings.IndexByte(tf, '.'); dot > 0 && dot < len(tf)-1 {
			where = append(where, "database_name = ? and table_name = ?")
			args = append(args, tf[:dot], tf[dot+1:])
		} else {
			where = append(where, "table_name = ?")
			args = append(args, tf)
		}
	}
	args = append(args, maxWorkloadSnapshotsPerRead+1)

	query := fmt.Sprintf(`
		select id, resource_id, target_generation, engine, captured_at, interval_sec,
		       database_name, table_name, attribution_source, source_interval_epoch,
		       cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
		       cum_stmt_count, cum_latency_ms, cum_rows_examined,
		       delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
		       delta_stmt_count, delta_latency_ms, delta_rows_examined,
		       op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
		from db_table_workload_snapshots
		where %s
		order by captured_at desc, id desc
		limit ?
	`, strings.Join(where, " and "))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("list table workload snapshots: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableWorkloadSnapshotRow, 0, 64)
	for rows.Next() {
		var (
			rec                                  model.DBTableWorkloadSnapshotRow
			intervalNull                         sql.Null[uint32]
			epochNull                            sql.NullString
			dIns, dUpd, dDel, dSel, dStmt, dExam sql.Null[uint64]
			dLat                                 sql.NullFloat64
			bdRaw, digestsRaw                    sql.NullString
			resetInt                             int
		)
		if scanErr := rows.Scan(
			&rec.ID, &rec.ResourceID, &rec.TargetGeneration, &rec.Engine, &rec.CapturedAt, &intervalNull,
			&rec.DatabaseName, &rec.TableName, &rec.AttributionSource, &epochNull,
			&rec.CumInsertRows, &rec.CumUpdateRows, &rec.CumDeleteRows, &rec.CumSelectRows,
			&rec.CumStmtCount, &rec.CumLatencyMs, &rec.CumRowsExamined,
			&dIns, &dUpd, &dDel, &dSel, &dStmt, &dLat, &dExam,
			&bdRaw, &digestsRaw, &rec.DominantOp, &resetInt,
		); scanErr != nil {
			return nil, false, fmt.Errorf("scan table workload snapshot: %w", scanErr)
		}
		rec.CapturedAt = rec.CapturedAt.UTC()
		if intervalNull.Valid {
			v := intervalNull.V
			rec.IntervalSec = &v
		}
		if epochNull.Valid {
			rec.SourceIntervalEpoch = epochNull.String
		}
		rec.DeltaInsertRows = nullUint64ToPtr(dIns)
		rec.DeltaUpdateRows = nullUint64ToPtr(dUpd)
		rec.DeltaDeleteRows = nullUint64ToPtr(dDel)
		rec.DeltaSelectRows = nullUint64ToPtr(dSel)
		rec.DeltaStmtCount = nullUint64ToPtr(dStmt)
		rec.DeltaRowsExamined = nullUint64ToPtr(dExam)
		if dLat.Valid {
			v := dLat.Float64
			rec.DeltaLatencyMs = &v
		}
		rec.CounterResetDetected = resetInt != 0
		if bdRaw.Valid && strings.TrimSpace(bdRaw.String) != "" {
			var wrapped struct {
				Delta *model.DBWorkloadOpBreakdown `json:"delta,omitempty"`
			}
			if json.Unmarshal([]byte(bdRaw.String), &wrapped) == nil && wrapped.Delta != nil {
				rec.OpBreakdown = wrapped.Delta
			}
		}
		if digestsRaw.Valid && strings.TrimSpace(digestsRaw.String) != "" {
			rec.TopDigests, rec.TopDigestsHasDelta = decodePersistedTopDigests(digestsRaw.String, rec.CounterResetDetected)
		}
		if rec.TopDigests == nil {
			rec.TopDigests = []model.DBWorkloadDigestItem{}
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := false
	if len(out) > maxWorkloadSnapshotsPerRead {
		truncated = true
		out = out[:maxWorkloadSnapshotsPerRead]
	}
	// Reverse newest-first rows back into chronological ASC order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, truncated, nil
}

// decodePersistedTopDigests parses top_digests_json into in-window digest items.
// Structured {cum, delta} envelopes expose delta counts when non-reset. Legacy
// bare JSON arrays cannot prove their counts are interval deltas rather than
// lifetime cumulatives, so unproven counts are strictly suppressed to zero.
func decodePersistedTopDigests(rawJSON string, counterReset bool) ([]model.DBWorkloadDigestItem, bool) {
	raw := strings.TrimSpace(rawJSON)
	if raw == "" {
		return []model.DBWorkloadDigestItem{}, false
	}
	if strings.HasPrefix(raw, "{") {
		var env persistedTopDigestsEnvelope
		if json.Unmarshal([]byte(raw), &env) != nil {
			return []model.DBWorkloadDigestItem{}, false
		}
		if env.Delta != nil && !counterReset {
			for i := range env.Delta {
				if env.Delta[i].ReadOnlyJoinedTables == nil {
					env.Delta[i].ReadOnlyJoinedTables = []string{}
				}
			}
			return env.Delta, true
		}
		if len(env.Cum) > 0 {
			metaOnly := make([]model.DBWorkloadDigestItem, 0, len(env.Cum))
			for _, d := range env.Cum {
				ro := d.ReadOnlyJoinedTables
				if ro == nil {
					ro = []string{}
				}
				metaOnly = append(metaOnly, model.DBWorkloadDigestItem{
					Digest:               d.Digest,
					DigestText:           d.DigestText,
					OpType:               d.OpType,
					WriteTargetConfirmed: d.WriteTargetConfirmed,
					ReadOnlyJoinedTables: ro,
				})
			}
			return metaOnly, false
		}
		return []model.DBWorkloadDigestItem{}, false
	}
	if strings.HasPrefix(raw, "[") {
		// Legacy non-envelope array: suppress unproven cumulative counts so they
		// can never be treated as interval deltas.
		var digests []model.DBWorkloadDigestItem
		if json.Unmarshal([]byte(raw), &digests) != nil {
			return []model.DBWorkloadDigestItem{}, false
		}
		for i := range digests {
			if digests[i].ReadOnlyJoinedTables == nil {
				digests[i].ReadOnlyJoinedTables = []string{}
			}
			digests[i].StmtCount = 0
			digests[i].RowsAffected = 0
			digests[i].TotalLatencyMs = 0
			digests[i].RowsExamined = 0
		}
		return digests, false
	}
	return []model.DBWorkloadDigestItem{}, false
}

// ListDiagnosticLagPoints returns time-aligned replication lag readings from
// db_diagnostic_snapshots strictly scoped to (resourceID, targetGeneration),
// reading newest-first up to maxWorkloadLagPoints+1 and reversing to
// chronological order so recent lag points are never silently dropped.
func (r *DBDiagnosticsRepository) ListDiagnosticLagPoints(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	from, to time.Time,
) ([]model.DBWorkloadReplicationLagPoint, bool, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return []model.DBWorkloadReplicationLagPoint{}, false, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		select captured_at, replication_lag_ms, status
		from db_diagnostic_snapshots
		where resource_id = ?
		  and target_generation = ?
		  and captured_at >= ?
		  and captured_at <= ?
		order by captured_at desc, id desc
		limit ?
	`, resourceID, targetGeneration, from.UTC().Truncate(time.Microsecond), to.UTC().Truncate(time.Microsecond), maxWorkloadLagPoints+1)
	if err != nil {
		return nil, false, fmt.Errorf("list diagnostic replication lag points: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBWorkloadReplicationLagPoint, 0, 32)
	for rows.Next() {
		var (
			ts     time.Time
			lagMs  sql.NullInt64
			status string
		)
		if scanErr := rows.Scan(&ts, &lagMs, &status); scanErr != nil {
			return nil, false, fmt.Errorf("scan diagnostic lag point: %w", scanErr)
		}
		pt := model.DBWorkloadReplicationLagPoint{
			CapturedAt: ts.UTC(),
			Status:     status,
		}
		if lagMs.Valid {
			v := lagMs.Int64
			pt.MaxLagMs = &v
		}
		out = append(out, pt)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := false
	if len(out) > maxWorkloadLagPoints {
		truncated = true
		out = out[:maxWorkloadLagPoints]
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, truncated, nil
}

// ListScopedWorkloadTimelineMarkers overlays live-AccessScope-filtered alerts,
// incidents, change requests, progressive SQL rollouts, and maintenance windows
// occurring on resourceID within [from, to].
func (r *DBDiagnosticsRepository) ListScopedWorkloadTimelineMarkers(
	ctx context.Context,
	resourceID uint64,
	from, to time.Time,
	limit int,
) ([]model.DBWorkloadTimelineMarker, error) {
	if resourceID == 0 {
		return []model.DBWorkloadTimelineMarker{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	fromUTC := from.UTC().Truncate(time.Microsecond)
	toUTC := to.UTC().Truncate(time.Microsecond)
	markers := make([]model.DBWorkloadTimelineMarker, 0, 16)

	// 1. Incidents on resourceID (denormalized AccessScope enforced).
	{
		q := `
			select i.id, i.incident_key, i.title, i.severity, i.status, i.triggered_at
			from incidents i
			where i.resource_id = ?
			  and i.triggered_at >= ? and i.triggered_at <= ?
		`
		args := []any{resourceID, fromUTC, toUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by i.triggered_at desc limit ?"
		args = append(args, maxWorkloadMarkersPerKind)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id                         uint64
					key, title, severity, stat string
					ts                         time.Time
				)
				if rows.Scan(&id, &key, &title, &severity, &stat, &ts) == nil {
					markers = append(markers, model.DBWorkloadTimelineMarker{
						ID:         fmt.Sprintf("incident:%d", id),
						Kind:       model.DBWorkloadMarkerIncident,
						OccurredAt: ts.UTC(),
						Title:      model.CleanAlertText(key+" "+title, 120, false),
						Severity:   severity,
						Status:     stat,
						Href:       fmt.Sprintf("/incidents/%d", id),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Alerts on resourceID (denormalized AccessScope enforced).
	{
		q := `
			select a.id, a.title, a.severity, a.status, a.first_seen_at, a.incident_id
			from alerts a
			where a.resource_id = ?
			  and a.first_seen_at >= ? and a.first_seen_at <= ?
		`
		args := []any{resourceID, fromUTC, toUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "a.scope_environment_id", "a.scope_owner_id", "a.owning_team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by a.first_seen_at desc limit ?"
		args = append(args, maxWorkloadMarkersPerKind)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id                    uint64
					title, severity, stat string
					ts                    time.Time
					incID                 sql.Null[uint64]
				)
				if rows.Scan(&id, &title, &severity, &stat, &ts, &incID) == nil {
					href := "/incidents"
					if incID.Valid && incID.V > 0 {
						href = fmt.Sprintf("/incidents/%d", incID.V)
					}
					markers = append(markers, model.DBWorkloadTimelineMarker{
						ID:         fmt.Sprintf("alert:%d", id),
						Kind:       model.DBWorkloadMarkerAlert,
						OccurredAt: ts.UTC(),
						Title:      model.CleanAlertText(title, 120, false),
						Severity:   severity,
						Status:     stat,
						Href:       href,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 3. Change requests targeting resourceID (denormalized AccessScope enforced).
	{
		q := `
			select c.id, c.change_key, c.title, c.risk_level, c.status,
			       coalesce(c.started_at, c.planned_start_at, c.created_at) as occurred_at
			from change_requests c
			where c.resource_id = ?
			  and coalesce(c.started_at, c.planned_start_at, c.created_at) >= ?
			  and coalesce(c.started_at, c.planned_start_at, c.created_at) <= ?
		`
		args := []any{resourceID, fromUTC, toUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by occurred_at desc limit ?"
		args = append(args, maxWorkloadMarkersPerKind)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id                       uint64
					key, title, risk, status string
					ts                       time.Time
				)
				if rows.Scan(&id, &key, &title, &risk, &status, &ts) == nil {
					markers = append(markers, model.DBWorkloadTimelineMarker{
						ID:         fmt.Sprintf("change:%d", id),
						Kind:       model.DBWorkloadMarkerChange,
						OccurredAt: ts.UTC(),
						Title:      model.CleanAlertText(key+" "+title, 120, false),
						Severity:   risk,
						Status:     status,
						Href:       fmt.Sprintf("/changes/%d", id),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 4. Progressive SQL rollouts touching resourceID (team scope enforced).
	{
		q := `
			select distinct sr.id, sr.run_key, sr.title, sr.risk_level, sr.status, sr.updated_at
			from sql_rollout_runs sr
			join sql_rollout_run_targets srt on srt.rollout_run_id = sr.id
			where srt.target_resource_id = ?
			  and sr.updated_at >= ? and sr.updated_at <= ?
		`
		args := []any{resourceID, fromUTC, toUTC}
		if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
			if len(scope.TeamIDs) == 0 {
				q += " and 1 = 0"
			} else {
				q += " and sr.owning_team_id in (" + buildInClause(len(scope.TeamIDs)) + ")"
				for _, tid := range scope.TeamIDs {
					args = append(args, tid)
				}
			}
		}
		q += " order by sr.updated_at desc limit ?"
		args = append(args, maxWorkloadMarkersPerKind)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id                       uint64
					key, title, risk, status string
					ts                       time.Time
				)
				if rows.Scan(&id, &key, &title, &risk, &status, &ts) == nil {
					markers = append(markers, model.DBWorkloadTimelineMarker{
						ID:         fmt.Sprintf("rollout:%d", id),
						Kind:       model.DBWorkloadMarkerRollout,
						OccurredAt: ts.UTC(),
						Title:      model.CleanAlertText(key+" "+title, 120, false),
						Severity:   risk,
						Status:     status,
						Href:       fmt.Sprintf("/changes/rollouts/%d", id),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 5. Maintenance windows scoped to resourceID (or overlapping window within scope).
	{
		q := `
			select w.id, w.name, w.window_kind, w.starts_at, w.cancelled_at
			from governance_windows w
			where w.resource_id = ?
			  and w.starts_at <= ? and w.ends_at >= ?
		`
		args := []any{resourceID, toUTC, fromUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "w.scope_environment_id", "w.scope_owner_id", "w.team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by w.starts_at desc limit ?"
		args = append(args, maxWorkloadMarkersPerKind)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id          uint64
					name, wKind string
					startsAt    time.Time
					cancelledAt sql.NullTime
				)
				if rows.Scan(&id, &name, &wKind, &startsAt, &cancelledAt) == nil {
					status := "active"
					if cancelledAt.Valid {
						status = "cancelled"
					}
					markers = append(markers, model.DBWorkloadTimelineMarker{
						ID:         fmt.Sprintf("maintenance:%d", id),
						Kind:       model.DBWorkloadMarkerMaintenance,
						OccurredAt: startsAt.UTC(),
						Title:      model.CleanAlertText(name, 120, false),
						Severity:   "info",
						Status:     status,
						Href:       "/changes?tab=windows",
					})
				}
			}
			_ = rows.Close()
		}
	}

	sort.Slice(markers, func(i, j int) bool {
		if !markers[i].OccurredAt.Equal(markers[j].OccurredAt) {
			return markers[i].OccurredAt.Before(markers[j].OccurredAt)
		}
		return markers[i].ID < markers[j].ID
	})
	if len(markers) > limit {
		markers = markers[len(markers)-limit:]
	}
	return markers, nil
}

// PruneOldTableWorkloadSnapshots deletes expired db_table_workload_snapshots
// strictly within the caller's AccessScope in bounded batches.
func (r *DBDiagnosticsRepository) PruneOldTableWorkloadSnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	if batchLimit <= 0 || batchLimit > 2000 {
		batchLimit = 500
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	const maxBatches = 20
	scopeSQL, scopeArgs, scoped := accessScopePredicate(ctx, "r")
	var totalDeleted int64

	for range maxBatches {
		if ctx.Err() != nil {
			break
		}
		if !scoped {
			res, err := r.db.ExecContext(ctx, `
				delete from db_table_workload_snapshots
				where captured_at < ?
				order by captured_at asc, id asc
				limit ?
			`, cutoffUTC, batchLimit)
			if err != nil {
				return totalDeleted, fmt.Errorf("prune old db table workload snapshots: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return totalDeleted, err
			}
			totalDeleted += n
			if n < int64(batchLimit) {
				break
			}
			continue
		}

		selArgs := make([]any, 0, 2+len(scopeArgs))
		selArgs = append(selArgs, cutoffUTC)
		selArgs = append(selArgs, scopeArgs...)
		selArgs = append(selArgs, batchLimit)
		rows, err := r.db.QueryContext(ctx, `
			select s.id
			from db_table_workload_snapshots s
			join resources r on r.id = s.resource_id
			where s.captured_at < ? and (`+scopeSQL+`)
			order by s.captured_at asc, s.id asc
			limit ?
		`, selArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("select scoped db table workload snapshots to prune: %w", err)
		}
		ids := make([]any, 0, batchLimit)
		placeholders := make([]string, 0, batchLimit)
		for rows.Next() {
			var id uint64
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return totalDeleted, fmt.Errorf("scan scoped db table workload snapshot id: %w", scanErr)
			}
			ids = append(ids, id)
			placeholders = append(placeholders, "?")
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return totalDeleted, rErr
		}
		_ = rows.Close()
		if len(ids) == 0 {
			break
		}

		delArgs := make([]any, 0, len(ids)+1+len(scopeArgs))
		delArgs = append(delArgs, ids...)
		delArgs = append(delArgs, cutoffUTC)
		delArgs = append(delArgs, scopeArgs...)
		res, err := r.db.ExecContext(ctx, `
			delete s
			from db_table_workload_snapshots s
			inner join resources r on r.id = s.resource_id
			where s.id in (`+strings.Join(placeholders, ",")+`)
			  and s.captured_at < ?
			  and (`+scopeSQL+`)
		`, delArgs...)
		if err != nil {
			return totalDeleted, fmt.Errorf("delete scoped old db table workload snapshots: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return totalDeleted, err
		}
		totalDeleted += n
		if len(ids) < batchLimit {
			break
		}
	}
	return totalDeleted, nil
}

var _ service.DBTableWorkloadRepository = (*DBDiagnosticsRepository)(nil)
