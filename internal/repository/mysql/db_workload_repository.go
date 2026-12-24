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
	maxWorkloadSnapshotsPerRead = 5000
	maxWorkloadLagPoints        = 500
	maxWorkloadMarkersPerKind   = 25
)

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
	capturedAt  time.Time
	ins, upd    uint64
	del, sel    uint64
	stmts, exam uint64
	latencyMs   float64
	breakdown   *model.DBWorkloadOpBreakdown
}

func computeWorkloadDelta(prev *workloadPrevState, cur model.DBTableWorkloadSample, capturedAt time.Time) (
	intervalSec *uint32,
	dIns, dUpd, dDel, dSel, dStmt, dExam *uint64,
	dLat *float64,
	deltaBreakdown *model.DBWorkloadOpBreakdown,
	dominantOp string,
	reset bool,
) {
	if prev == nil {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, false
	}

	// Detect counter reset if any cumulative monotonic counter decreased.
	if cur.CumInsertRows < prev.ins ||
		cur.CumUpdateRows < prev.upd ||
		cur.CumDeleteRows < prev.del ||
		cur.CumSelectRows < prev.sel ||
		cur.CumStmtCount < prev.stmts ||
		cur.CumRowsExamined < prev.exam ||
		cur.CumLatencyMs+0.01 < prev.latencyMs {
		dominantOp = deriveDominantWorkloadOp(cur.CumInsertRows, cur.CumUpdateRows, cur.CumDeleteRows, cur.CumSelectRows)
		return nil, nil, nil, nil, nil, nil, nil, nil, nil, dominantOp, true
	}

	elapsed := capturedAt.Sub(prev.capturedAt)
	sec := uint32(math.Round(elapsed.Seconds()))
	if sec == 0 {
		sec = 1
	}
	intervalSec = &sec

	vi := cur.CumInsertRows - prev.ins
	vu := cur.CumUpdateRows - prev.upd
	vd := cur.CumDeleteRows - prev.del
	vs := cur.CumSelectRows - prev.sel
	vst := cur.CumStmtCount - prev.stmts
	vex := cur.CumRowsExamined - prev.exam
	vl := model.RoundTwoDecimals(math.Max(0, cur.CumLatencyMs-prev.latencyMs))

	dIns, dUpd, dDel, dSel, dStmt, dExam, dLat = &vi, &vu, &vd, &vs, &vst, &vex, &vl
	if cur.OpBreakdown != nil {
		var bd model.DBWorkloadOpBreakdown
		if prev.breakdown != nil {
			bd = diffOpBreakdown(*prev.breakdown, *cur.OpBreakdown)
		} else {
			bd = *cur.OpBreakdown
		}
		deltaBreakdown = &bd
	}
	dominantOp = deriveDominantWorkloadOp(vi, vu, vd, vs)
	return intervalSec, dIns, dUpd, dDel, dSel, dStmt, dExam, dLat, deltaBreakdown, dominantOp, false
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
			pIns, pUpd, pDel, pSel, pSt, pEx uint64
			pLat                             float64
			pBreakdownRaw                    sql.NullString
		)
		prevErr := tx.QueryRowContext(ctx, `
			select captured_at, cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
			       cum_stmt_count, cum_latency_ms, cum_rows_examined, op_breakdown_json
			from db_table_workload_snapshots
			where resource_id = ?
			  and target_generation = ?
			  and database_name = ?
			  and table_name = ?
			order by captured_at desc, id desc
			limit 1
		`, resourceID, expectedGeneration, dbName, tblName).Scan(
			&pCap, &pIns, &pUpd, &pDel, &pSel, &pSt, &pLat, &pEx, &pBreakdownRaw,
		)
		if prevErr == nil {
			prev = &workloadPrevState{
				capturedAt: pCap.UTC(),
				ins:        pIns,
				upd:        pUpd,
				del:        pDel,
				sel:        pSel,
				stmts:      pSt,
				latencyMs:  pLat,
				exam:       pEx,
			}
			if pBreakdownRaw.Valid && strings.TrimSpace(pBreakdownRaw.String) != "" {
				var wrapped struct {
					Cum *model.DBWorkloadOpBreakdown `json:"cum,omitempty"`
				}
				if json.Unmarshal([]byte(pBreakdownRaw.String), &wrapped) == nil && wrapped.Cum != nil {
					prev.breakdown = wrapped.Cum
				}
			}
		} else if !errors.Is(prevErr, sql.ErrNoRows) {
			return false, fmt.Errorf("load previous table workload snapshot: %w", prevErr)
		}

		intervalSec, dIns, dUpd, dDel, dSel, dStmt, dExam, dLat, deltaBD, domOp, reset := computeWorkloadDelta(prev, s, capturedUTC)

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
		if len(s.TopDigests) > 0 {
			capDigests := s.TopDigests
			if len(capDigests) > model.MaxDBWorkloadDigestsTable {
				capDigests = capDigests[:model.MaxDBWorkloadDigestsTable]
			}
			if raw, mErr := json.Marshal(capDigests); mErr == nil {
				digestsArg = string(raw)
			}
		}
		var intervalArg any
		if intervalSec != nil {
			intervalArg = *intervalSec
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
				database_name, table_name, attribution_source,
				cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
				cum_stmt_count, cum_latency_ms, cum_rows_examined,
				delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
				delta_stmt_count, delta_latency_ms, delta_rows_examined,
				op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
			) values (
				?, ?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?
			)
		`,
			resourceID, expectedGeneration, engine, capturedUTC, intervalArg,
			dbName, tblName, src,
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

// ListTableWorkloadSnapshots reads persisted table workload snapshots strictly
// scoped to (resourceID, targetGeneration) within [from, to], optionally
// filtered by exact database.table or table name.
func (r *DBDiagnosticsRepository) ListTableWorkloadSnapshots(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	from, to time.Time,
	tableFilter string,
) ([]model.DBTableWorkloadSnapshotRow, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return []model.DBTableWorkloadSnapshotRow{}, nil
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
	args = append(args, maxWorkloadSnapshotsPerRead)

	query := fmt.Sprintf(`
		select id, resource_id, target_generation, engine, captured_at, interval_sec,
		       database_name, table_name, attribution_source,
		       cum_insert_rows, cum_update_rows, cum_delete_rows, cum_select_rows,
		       cum_stmt_count, cum_latency_ms, cum_rows_examined,
		       delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
		       delta_stmt_count, delta_latency_ms, delta_rows_examined,
		       op_breakdown_json, top_digests_json, dominant_op, counter_reset_detected
		from db_table_workload_snapshots
		where %s
		order by captured_at asc, id asc
		limit ?
	`, strings.Join(where, " and "))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list table workload snapshots: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableWorkloadSnapshotRow, 0, 64)
	for rows.Next() {
		var (
			rec                                  model.DBTableWorkloadSnapshotRow
			intervalNull                         sql.Null[uint32]
			dIns, dUpd, dDel, dSel, dStmt, dExam sql.Null[uint64]
			dLat                                 sql.NullFloat64
			bdRaw, digestsRaw                    sql.NullString
			resetInt                             int
		)
		if scanErr := rows.Scan(
			&rec.ID, &rec.ResourceID, &rec.TargetGeneration, &rec.Engine, &rec.CapturedAt, &intervalNull,
			&rec.DatabaseName, &rec.TableName, &rec.AttributionSource,
			&rec.CumInsertRows, &rec.CumUpdateRows, &rec.CumDeleteRows, &rec.CumSelectRows,
			&rec.CumStmtCount, &rec.CumLatencyMs, &rec.CumRowsExamined,
			&dIns, &dUpd, &dDel, &dSel, &dStmt, &dLat, &dExam,
			&bdRaw, &digestsRaw, &rec.DominantOp, &resetInt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan table workload snapshot: %w", scanErr)
		}
		rec.CapturedAt = rec.CapturedAt.UTC()
		if intervalNull.Valid {
			v := intervalNull.V
			rec.IntervalSec = &v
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
		if bdRaw.Valid && strings.TrimSpace(bdRaw.String) != "" {
			var wrapped struct {
				Delta *model.DBWorkloadOpBreakdown `json:"delta,omitempty"`
			}
			if json.Unmarshal([]byte(bdRaw.String), &wrapped) == nil && wrapped.Delta != nil {
				rec.OpBreakdown = wrapped.Delta
			}
		}
		if digestsRaw.Valid && strings.TrimSpace(digestsRaw.String) != "" {
			var digests []model.DBWorkloadDigestItem
			if json.Unmarshal([]byte(digestsRaw.String), &digests) == nil {
				for i := range digests {
					if digests[i].ReadOnlyJoinedTables == nil {
						digests[i].ReadOnlyJoinedTables = []string{}
					}
				}
				rec.TopDigests = digests
			}
		}
		if rec.TopDigests == nil {
			rec.TopDigests = []model.DBWorkloadDigestItem{}
		}
		rec.CounterResetDetected = resetInt != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListDiagnosticLagPoints returns time-aligned replication lag readings from
// db_diagnostic_snapshots strictly scoped to (resourceID, targetGeneration).
func (r *DBDiagnosticsRepository) ListDiagnosticLagPoints(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	from, to time.Time,
) ([]model.DBWorkloadReplicationLagPoint, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return []model.DBWorkloadReplicationLagPoint{}, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		select captured_at, replication_lag_ms, status
		from db_diagnostic_snapshots
		where resource_id = ?
		  and target_generation = ?
		  and captured_at >= ?
		  and captured_at <= ?
		order by captured_at asc, id asc
		limit ?
	`, resourceID, targetGeneration, from.UTC().Truncate(time.Microsecond), to.UTC().Truncate(time.Microsecond), maxWorkloadLagPoints)
	if err != nil {
		return nil, fmt.Errorf("list diagnostic replication lag points: %w", err)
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
			return nil, fmt.Errorf("scan diagnostic lag point: %w", scanErr)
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
	return out, rows.Err()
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
						Href:       "/governance-windows",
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
