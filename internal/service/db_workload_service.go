package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	dbWorkloadRefreshMinInterval = 15 * time.Second
	dbWorkloadSweepSubTimeout    = 2500 * time.Millisecond
)

// DBTableWorkloadCollector collects cross-engine per-table workload counters
// and AST-attributed statement digests.
type DBTableWorkloadCollector interface {
	CollectTableWorkload(
		ctx context.Context,
		engine, rawDSN string,
		policy dbdiag.DSNPolicy,
		pin dbdiag.TargetPin,
	) (dbdiag.TableWorkloadCollectResult, error)
}

// DBTableWorkloadRepository defines generation-isolated persistence and scoped
// time-series reads for db_table_workload_snapshots and overlay markers.
type DBTableWorkloadRepository interface {
	GetLiveResourceInfoWithScope(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error)
	RecordTableWorkloadSnapshotBatch(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		engine string,
		capturedAt time.Time,
		samples []model.DBTableWorkloadSample,
	) (bool, error)
	ListTableWorkloadSnapshots(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		from, to time.Time,
		tableFilter string,
	) ([]model.DBTableWorkloadSnapshotRow, error)
	ListDiagnosticLagPoints(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		from, to time.Time,
	) ([]model.DBWorkloadReplicationLagPoint, error)
	ListScopedWorkloadTimelineMarkers(
		ctx context.Context,
		resourceID uint64,
		from, to time.Time,
		limit int,
	) ([]model.DBWorkloadTimelineMarker, error)
	PruneOldTableWorkloadSnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error)
}

// WithTableWorkloadRepo attaches generation-isolated table workload persistence.
func (s *DBDiagnosticsService) WithTableWorkloadRepo(r DBTableWorkloadRepository) *DBDiagnosticsService {
	if s != nil {
		s.workloadRepo = r
	}
	return s
}

// WithTableWorkloadCollector attaches an explicit table workload collector seam
// (production defaults to dbdiag.MultiEngineCollector via s.collector).
func (s *DBDiagnosticsService) WithTableWorkloadCollector(c DBTableWorkloadCollector) *DBDiagnosticsService {
	if s != nil {
		s.workloadCollector = c
	}
	return s
}

func (s *DBDiagnosticsService) resolveWorkloadCollector() DBTableWorkloadCollector {
	if s.workloadCollector != nil {
		return s.workloadCollector
	}
	if c, ok := s.collector.(DBTableWorkloadCollector); ok {
		return c
	}
	return nil
}

// canViewWholeInstanceDetailFromContext reports whether the current caller
// (either an operator session or a personally owned machine credential) holds
// whole-instance unrestricted visibility. Scoped non-admin operators and scoped
// personal tokens receive redacted whole-instance session/blocker/digest arrays.
func canViewWholeInstanceDetailFromContext(ctx context.Context, actor *AuthenticatedUser) bool {
	if actor != nil && actor.ID > 0 {
		return canViewWholeInstanceSessionDetail(*actor)
	}
	if IsPersonalMachineContext(ctx) {
		scope, ok := model.AccessScopeFromContext(ctx)
		return ok && scope.Unrestricted && !scope.IsRestricted()
	}
	return false
}

func (s *DBDiagnosticsService) reserveWorkloadRefreshSlot(resourceID uint64, now time.Time) (func(), error) {
	s.mu.Lock()
	if s.lastWorkloadRefresh == nil {
		s.lastWorkloadRefresh = make(map[uint64]time.Time)
	}
	if last, ok := s.lastWorkloadRefresh[resourceID]; ok && now.Sub(last) < dbWorkloadRefreshMinInterval {
		s.mu.Unlock()
		return nil, ErrQueryRateLimited
	}
	if s.totalInFlight >= dbDiagMaxGlobal || s.targetInFlight[resourceID] >= dbDiagMaxPerTarget {
		s.mu.Unlock()
		return nil, ErrQueryRateLimited
	}
	s.lastWorkloadRefresh[resourceID] = now
	s.totalInFlight++
	s.targetInFlight[resourceID]++
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		s.totalInFlight--
		if s.targetInFlight[resourceID] <= 1 {
			delete(s.targetInFlight, resourceID)
		} else {
			s.targetInFlight[resourceID]--
		}
		s.mu.Unlock()
	}, nil
}

// GetWorkloadAttribution serves GET /databases/{id}/workload with live
// AccessScope 404 isolation, fail-closed production MFA, optional operator-only
// throttled live refresh, multi-table time series, previous-equal-window surge
// ratios, replication lag overlay & culprits, scoped timeline markers, binlog
// integration hints (zero URL/token leakage), and whole-instance redaction for
// scoped non-admin readers.
func (s *DBDiagnosticsService) GetWorkloadAttribution(
	ctx context.Context,
	actor *AuthenticatedUser,
	resourceID uint64,
	query model.DBWorkloadQuery,
) (model.DBWorkloadAttributionResponse, error) {
	if resourceID == 0 {
		return model.DBWorkloadAttributionResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	norm, fromUTC, toUTC, err := query.ValidateAndNormalize(now)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.workloadRepo == nil {
		return model.DBWorkloadAttributionResponse{}, errors.New("table workload repository is not configured")
	}

	// Enforce live AccessScope 404 isolation on the target resource first.
	live, err := s.workloadRepo.GetLiveResourceInfoWithScope(ctx, resourceID)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	if live == nil || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.DBWorkloadAttributionResponse{}, ErrDBDiagTargetNotFound
	}

	// Fail-closed production MFA enforcement (applies to both human sessions and personal tokens).
	tier := strings.TrimSpace(live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}

	wholeInstanceRedacted := !canViewWholeInstanceDetailFromContext(ctx, actor)
	isPersonalToken := IsPersonalMachineContext(ctx)

	baseResp := func(engine string, gen uint64, capStatus, capReason string) model.DBWorkloadAttributionResponse {
		var reasonPtr *string
		if strings.TrimSpace(capReason) != "" {
			r := strings.TrimSpace(capReason)
			reasonPtr = &r
		}
		var focusTbl *string
		if norm.Table != "" {
			t := norm.Table
			focusTbl = &t
		}
		return model.DBWorkloadAttributionResponse{
			ResourceID:            live.ResourceID,
			ResourceName:          live.ResourceName,
			Engine:                engine,
			TargetGeneration:      gen,
			Window:                norm.Window,
			From:                  fromUTC,
			To:                    toUTC,
			Op:                    norm.Op,
			Metric:                norm.Metric,
			CapabilityStatus:      capStatus,
			CapabilityReason:      reasonPtr,
			WholeInstanceRedacted: wholeInstanceRedacted,
			BinlogIntegration: model.DBWorkloadBinlogIntegration{
				Configured:      false,
				RecommendedFrom: fromUTC,
				RecommendedTo:   toUTC,
				FocusTable:      focusTbl,
			},
			Series:                 []model.DBWorkloadTableSeries{},
			ReplicationLagSeries:   []model.DBWorkloadReplicationLagPoint{},
			TimelineMarkers:        []model.DBWorkloadTimelineMarker{},
			Tables:                 []model.DBWorkloadTableSummary{},
			ReplicationLagCulprits: []model.DBWorkloadLagCulprit{},
		}
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	if state == nil || state.OutOfScope {
		eng := strings.ToLower(strings.TrimSpace(live.ProfileEngine))
		if eng != "" && eng != model.DBDiagEngineMySQL && eng != model.DBDiagEngineTiDB && eng != model.DBDiagEnginePostgreSQL &&
			eng != "mariadb" && eng != "percona" {
			return baseResp(eng, 0, model.DBWorkloadCapUnsupported, "Table workload attribution supports MySQL, TiDB, and PostgreSQL targets."), nil
		}
		if eng == "" {
			eng = model.DBDiagEngineMySQL
		}
		return baseResp(eng, 0, model.DBWorkloadCapUnconfigured, "No database diagnostic target is bound to this database instance."), nil
	}

	if !state.Target.Enabled {
		return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBWorkloadCapUnconfigured, "Database diagnostic target is currently disabled."), nil
	}

	drifted := state.Live.Archived ||
		state.Live.ResourceType != string(model.ResourceTypeDatabaseInstance) ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort
	if drifted {
		if norm.Refresh && !isPersonalToken {
			return model.DBWorkloadAttributionResponse{}, ErrDBDiagTargetDrift
		}
		return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBWorkloadCapDrift, "Diagnostic target endpoint drifted from live CMDB host/port binding."), nil
	}

	capStatus := model.DBWorkloadCapAvailable
	capReason := ""

	// Personal ops:read tokens ALWAYS read persisted snapshots only (never live DB probes).
	// Fresh Operator Sessions may pass refresh=true under 15s per-target throttle + target slot.
	if norm.Refresh && !isPersonalToken && actor != nil && actor.ID > 0 {
		wc := s.resolveWorkloadCollector()
		if wc != nil && s.keyring != nil {
			release, slotErr := s.reserveWorkloadRefreshSlot(resourceID, now)
			if slotErr != nil {
				return model.DBWorkloadAttributionResponse{}, slotErr
			}
			defer release()

			dsn, decErr := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
			if decErr != nil {
				return model.DBWorkloadAttributionResponse{}, errors.New("failed to decrypt diagnostic credential")
			}
			timeout := dbDiagNonProdTimeout
			if tier == "" || tier == model.EnvironmentTierProduction {
				timeout = dbDiagProdTimeout
			}
			probeCtx, cancel := context.WithTimeout(ctx, timeout)
			pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
			liveRes, collectErr := wc.CollectTableWorkload(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin)
			cancel()
			if collectErr != nil {
				if errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch) {
					return model.DBWorkloadAttributionResponse{}, ErrDBDiagTargetDrift
				}
				if errors.Is(collectErr, dbdiag.ErrUnsupportedEngine) {
					return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBWorkloadCapUnsupported, "Database engine is unsupported for table workload attribution."), nil
				}
				if errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged) {
					return model.DBWorkloadAttributionResponse{}, ErrDBDiagCredentialOverprivileged
				}
				return model.DBWorkloadAttributionResponse{}, ErrDBDiagUnreachable
			}
			capStatus = liveRes.CapabilityStatus
			capReason = liveRes.CapabilityReason
			if len(liveRes.Samples) > 0 {
				_, _ = s.workloadRepo.RecordTableWorkloadSnapshotBatch(
					ctx,
					state.Target.ResourceID,
					state.Target.TargetGeneration,
					state.Target.Engine,
					liveRes.CapturedAt,
					liveRes.Samples,
				)
				if liveRes.CapturedAt.After(toUTC) && norm.Window != model.DBWorkloadWindowCustom {
					toUTC = liveRes.CapturedAt.UTC().Truncate(time.Microsecond)
				}
			}
		}
	}

	span := toUTC.Sub(fromUTC)
	prevFrom := fromUTC.Add(-span)
	prevTo := fromUTC.Add(-time.Microsecond)

	curRows, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, state.Target.ResourceID, state.Target.TargetGeneration, fromUTC, toUTC, norm.Table)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	prevRows, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, state.Target.ResourceID, state.Target.TargetGeneration, prevFrom, prevTo, norm.Table)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	lagSeries, err := s.workloadRepo.ListDiagnosticLagPoints(ctx, state.Target.ResourceID, state.Target.TargetGeneration, fromUTC, toUTC)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	if lagSeries == nil {
		lagSeries = []model.DBWorkloadReplicationLagPoint{}
	}
	markers, err := s.workloadRepo.ListScopedWorkloadTimelineMarkers(ctx, state.Target.ResourceID, fromUTC, toUTC, 50)
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	if markers == nil {
		markers = []model.DBWorkloadTimelineMarker{}
	}

	resp := aggregateTableWorkloadResponse(
		state,
		norm,
		fromUTC,
		toUTC,
		capStatus,
		capReason,
		wholeInstanceRedacted,
		curRows,
		prevRows,
		lagSeries,
		markers,
	)
	return resp, nil
}

// collectSweepTableWorkload executes a bounded best-effort table workload
// collection inside sweepOneTarget so it never slows or breaks the overview sweep.
func (s *DBDiagnosticsService) collectSweepTableWorkload(
	ctx context.Context,
	state *DBDiagTargetWithLiveState,
	dsn string,
	pin dbdiag.TargetPin,
	probeDeadline time.Time,
) {
	if s.workloadRepo == nil || state == nil {
		return
	}
	wc := s.resolveWorkloadCollector()
	if wc == nil {
		return
	}
	timeout := dbWorkloadSweepSubTimeout
	if !probeDeadline.IsZero() {
		rem := time.Until(probeDeadline)
		if rem < 500*time.Millisecond {
			return
		}
		if rem < timeout {
			timeout = rem
		}
	}
	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := wc.CollectTableWorkload(subCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin)
	if err != nil || len(res.Samples) == 0 {
		return
	}
	_, _ = s.workloadRepo.RecordTableWorkloadSnapshotBatch(
		ctx,
		state.Target.ResourceID,
		state.Target.TargetGeneration,
		state.Target.Engine,
		res.CapturedAt,
		res.Samples,
	)
}

func extractRowOpMetrics(row model.DBTableWorkloadSnapshotRow, op string) (rowsAffected uint64, qps float64, latencyMs float64, rowsExamined uint64, writeRows uint64) {
	if row.CounterResetDetected {
		return 0, 0, 0, 0, 0
	}
	var dIns, dUpd, dDel, dSel, dStmt, dExam uint64
	var dLat float64
	hasAnyDelta := row.DeltaInsertRows != nil || row.DeltaUpdateRows != nil || row.DeltaDeleteRows != nil ||
		row.DeltaSelectRows != nil || row.DeltaStmtCount != nil || row.DeltaLatencyMs != nil || row.DeltaRowsExamined != nil
	if !hasAnyDelta {
		return 0, 0, 0, 0, 0
	}
	if row.DeltaInsertRows != nil {
		dIns = *row.DeltaInsertRows
	}
	if row.DeltaUpdateRows != nil {
		dUpd = *row.DeltaUpdateRows
	}
	if row.DeltaDeleteRows != nil {
		dDel = *row.DeltaDeleteRows
	}
	if row.DeltaSelectRows != nil {
		dSel = *row.DeltaSelectRows
	}
	if row.DeltaStmtCount != nil {
		dStmt = *row.DeltaStmtCount
	}
	if row.DeltaLatencyMs != nil {
		dLat = *row.DeltaLatencyMs
	}
	if row.DeltaRowsExamined != nil {
		dExam = *row.DeltaRowsExamined
	}

	writeRows = dIns + dUpd + dDel
	allRows := writeRows + dSel

	intervalSec := float64(60)
	if row.IntervalSec != nil && *row.IntervalSec > 0 {
		intervalSec = float64(*row.IntervalSec)
	}

	var opStmts uint64
	switch op {
	case model.DBWorkloadOpInsert:
		rowsAffected = dIns
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Insert.StmtCount
			latencyMs = row.OpBreakdown.Insert.LatencyMs
			rowsExamined = row.OpBreakdown.Insert.RowsExamined
		}
	case model.DBWorkloadOpUpdate:
		rowsAffected = dUpd
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Update.StmtCount
			latencyMs = row.OpBreakdown.Update.LatencyMs
			rowsExamined = row.OpBreakdown.Update.RowsExamined
		}
	case model.DBWorkloadOpDelete:
		rowsAffected = dDel
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Delete.StmtCount
			latencyMs = row.OpBreakdown.Delete.LatencyMs
			rowsExamined = row.OpBreakdown.Delete.RowsExamined
		}
	case model.DBWorkloadOpSelect:
		rowsAffected = dSel
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Select.StmtCount
			latencyMs = row.OpBreakdown.Select.LatencyMs
			rowsExamined = row.OpBreakdown.Select.RowsExamined
		}
	case model.DBWorkloadOpWrite:
		rowsAffected = writeRows
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Insert.StmtCount + row.OpBreakdown.Update.StmtCount + row.OpBreakdown.Delete.StmtCount
			latencyMs = row.OpBreakdown.Insert.LatencyMs + row.OpBreakdown.Update.LatencyMs + row.OpBreakdown.Delete.LatencyMs
			rowsExamined = row.OpBreakdown.Insert.RowsExamined + row.OpBreakdown.Update.RowsExamined + row.OpBreakdown.Delete.RowsExamined
		}
	default: // all
		rowsAffected = allRows
		opStmts = dStmt
		latencyMs = dLat
		rowsExamined = dExam
	}

	// Fallback scaling when per-op breakdown wasn't present (table_io-only rows).
	if row.OpBreakdown == nil && op != model.DBWorkloadOpAll && allRows > 0 && rowsAffected > 0 {
		ratio := float64(rowsAffected) / float64(allRows)
		opStmts = uint64(math.Round(float64(dStmt) * ratio))
		latencyMs = model.RoundTwoDecimals(dLat * ratio)
		rowsExamined = uint64(math.Round(float64(dExam) * ratio))
	}
	if opStmts == 0 && rowsAffected > 0 && dStmt == 0 {
		// Table I/O without digest stmt_count: report row ops/sec conservatively.
		qps = model.RoundTwoDecimals(float64(rowsAffected) / intervalSec)
	} else {
		qps = model.RoundTwoDecimals(float64(opStmts) / intervalSec)
	}
	latencyMs = model.RoundTwoDecimals(latencyMs)
	return rowsAffected, qps, latencyMs, rowsExamined, writeRows
}

func selectWorkloadMetricValue(metric string, rowsAffected uint64, qps, latencyMs float64, rowsExamined uint64) float64 {
	switch metric {
	case model.DBWorkloadMetricQPS:
		return model.RoundTwoDecimals(qps)
	case model.DBWorkloadMetricLatencyMs:
		return model.RoundTwoDecimals(latencyMs)
	case model.DBWorkloadMetricRowsExamined:
		return float64(rowsExamined)
	default:
		return float64(rowsAffected)
	}
}

func aggregateTableWorkloadResponse(
	state *DBDiagTargetWithLiveState,
	norm model.DBWorkloadQuery,
	fromUTC, toUTC time.Time,
	capStatus, capReason string,
	wholeInstanceRedacted bool,
	curRows, prevRows []model.DBTableWorkloadSnapshotRow,
	lagSeries []model.DBWorkloadReplicationLagPoint,
	markers []model.DBWorkloadTimelineMarker,
) model.DBWorkloadAttributionResponse {
	type tblAgg struct {
		tableKey          string
		databaseName      string
		tableName         string
		attributionSource string
		insRows           uint64
		updRows           uint64
		delRows           uint64
		selRows           uint64
		rowsAffected      uint64
		writeRows         uint64
		totalLatencyMs    float64
		rowsExamined      uint64
		qpsSum            float64
		qpsPoints         int
		totalValue        float64
		points            []model.DBWorkloadSeriesPoint
		digestsByKey      map[string]*model.DBWorkloadDigestItem
	}

	// Build previous-window baseline metric totals per table for surgeRatio.
	prevTotals := make(map[string]float64)
	prevCounts := make(map[string]int)
	for _, row := range prevRows {
		k := strings.ToLower(model.FormatTableKey(row.DatabaseName, row.TableName))
		ra, qps, lat, ex, _ := extractRowOpMetrics(row, norm.Op)
		val := selectWorkloadMetricValue(norm.Metric, ra, qps, lat, ex)
		prevTotals[k] += val
		prevCounts[k]++
	}

	byTable := make(map[string]*tblAgg)
	sampleTimes := make(map[time.Time]struct{})
	var latestCaptured *time.Time
	counterResetAny := false
	var totalWriteRowsAllTables uint64
	onlyTableIO := len(curRows) > 0

	for _, row := range curRows {
		sampleTimes[row.CapturedAt] = struct{}{}
		if latestCaptured == nil || row.CapturedAt.After(*latestCaptured) {
			ts := row.CapturedAt
			latestCaptured = &ts
		}
		if row.CounterResetDetected {
			counterResetAny = true
		}
		if row.AttributionSource != model.DBWorkloadSourceTableIO {
			onlyTableIO = false
		}

		tableKey := model.FormatTableKey(row.DatabaseName, row.TableName)
		k := strings.ToLower(tableKey)
		agg, ok := byTable[k]
		if !ok {
			agg = &tblAgg{
				tableKey:          tableKey,
				databaseName:      row.DatabaseName,
				tableName:         row.TableName,
				attributionSource: row.AttributionSource,
				points:            make([]model.DBWorkloadSeriesPoint, 0, 16),
				digestsByKey:      make(map[string]*model.DBWorkloadDigestItem),
			}
			byTable[k] = agg
		} else if row.AttributionSource == model.DBWorkloadSourceHybrid {
			agg.attributionSource = model.DBWorkloadSourceHybrid
		}

		ra, qps, lat, ex, wRows := extractRowOpMetrics(row, norm.Op)
		val := selectWorkloadMetricValue(norm.Metric, ra, qps, lat, ex)
		if !row.CounterResetDetected {
			if row.DeltaInsertRows != nil {
				agg.insRows += *row.DeltaInsertRows
			}
			if row.DeltaUpdateRows != nil {
				agg.updRows += *row.DeltaUpdateRows
			}
			if row.DeltaDeleteRows != nil {
				agg.delRows += *row.DeltaDeleteRows
			}
			if row.DeltaSelectRows != nil {
				agg.selRows += *row.DeltaSelectRows
			}
		}
		agg.rowsAffected += ra
		agg.writeRows += wRows
		totalWriteRowsAllTables += wRows
		agg.totalLatencyMs = model.RoundTwoDecimals(agg.totalLatencyMs + lat)
		agg.rowsExamined += ex
		if qps > 0 || !row.CounterResetDetected {
			agg.qpsSum += qps
			agg.qpsPoints++
		}
		agg.totalValue = model.RoundTwoDecimals(agg.totalValue + val)
		agg.points = append(agg.points, model.DBWorkloadSeriesPoint{
			CapturedAt:   row.CapturedAt,
			Value:        val,
			RowsAffected: ra,
			QPS:          qps,
			LatencyMs:    lat,
			RowsExamined: ex,
			CounterReset: row.CounterResetDetected,
		})

		for _, dig := range row.TopDigests {
			if !digestMatchesOpFilter(dig.OpType, norm.Op) {
				continue
			}
			dk := dig.Digest + ":" + dig.OpType
			if curDig, exists := agg.digestsByKey[dk]; exists {
				if dig.RowsAffected > curDig.RowsAffected {
					curDig.RowsAffected = dig.RowsAffected
				}
				if dig.StmtCount > curDig.StmtCount {
					curDig.StmtCount = dig.StmtCount
				}
				if dig.TotalLatencyMs > curDig.TotalLatencyMs {
					curDig.TotalLatencyMs = dig.TotalLatencyMs
				}
				if dig.RowsExamined > curDig.RowsExamined {
					curDig.RowsExamined = dig.RowsExamined
				}
				if dig.WriteTargetConfirmed {
					curDig.WriteTargetConfirmed = true
				}
			} else {
				cp := dig
				if cp.ReadOnlyJoinedTables == nil {
					cp.ReadOnlyJoinedTables = []string{}
				}
				agg.digestsByKey[dk] = &cp
			}
		}
	}

	if capStatus == model.DBWorkloadCapAvailable && onlyTableIO && state.Target.Engine == model.DBDiagEnginePostgreSQL {
		capStatus = model.DBWorkloadCapPartial
		if capReason == "" {
			capReason = "Table I/O counters are persisted from pg_stat_user_tables without pg_stat_statements digest attribution."
		}
	}

	ranked := make([]*tblAgg, 0, len(byTable))
	for _, agg := range byTable {
		ranked = append(ranked, agg)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].totalValue != ranked[j].totalValue {
			return ranked[i].totalValue > ranked[j].totalValue
		}
		if ranked[i].writeRows != ranked[j].writeRows {
			return ranked[i].writeRows > ranked[j].writeRows
		}
		return ranked[i].tableKey < ranked[j].tableKey
	})
	if len(ranked) > norm.Limit {
		ranked = ranked[:norm.Limit]
	}

	series := make([]model.DBWorkloadTableSeries, 0, len(ranked))
	tables := make([]model.DBWorkloadTableSummary, 0, len(ranked))
	for _, agg := range ranked {
		k := strings.ToLower(agg.tableKey)
		var surgeRatio float64
		curCompare := agg.totalValue
		prevCompare := prevTotals[k]
		if norm.Metric == model.DBWorkloadMetricQPS {
			if agg.qpsPoints > 0 {
				curCompare = agg.qpsSum / float64(agg.qpsPoints)
			}
			if prevCounts[k] > 0 {
				prevCompare = prevTotals[k] / float64(prevCounts[k])
			}
		}
		if prevCompare > 0 {
			surgeRatio = math.Round((curCompare/prevCompare)*10) / 10
		} else if curCompare > 0 {
			surgeRatio = 1.0
		}

		domOp := deriveDominantOp(agg.insRows, agg.updRows, agg.delRows, agg.selRows)
		var avgQPS float64
		if agg.qpsPoints > 0 {
			avgQPS = model.RoundTwoDecimals(agg.qpsSum / float64(agg.qpsPoints))
		}
		var writeSharePct float64
		if totalWriteRowsAllTables > 0 && agg.writeRows > 0 {
			writeSharePct = math.Round((float64(agg.writeRows)/float64(totalWriteRowsAllTables))*1000) / 10
		}

		digests := make([]model.DBWorkloadDigestItem, 0, len(agg.digestsByKey))
		if !wholeInstanceRedacted {
			for _, d := range agg.digestsByKey {
				digests = append(digests, *d)
			}
			sort.Slice(digests, func(i, j int) bool {
				if digests[i].RowsAffected != digests[j].RowsAffected {
					return digests[i].RowsAffected > digests[j].RowsAffected
				}
				if digests[i].TotalLatencyMs != digests[j].TotalLatencyMs {
					return digests[i].TotalLatencyMs > digests[j].TotalLatencyMs
				}
				return digests[i].Digest < digests[j].Digest
			})
			if len(digests) > model.MaxDBWorkloadDigestsTable {
				digests = digests[:model.MaxDBWorkloadDigestsTable]
			}
		}

		series = append(series, model.DBWorkloadTableSeries{
			TableKey:     agg.tableKey,
			DatabaseName: agg.databaseName,
			TableName:    agg.tableName,
			DominantOp:   domOp,
			TotalValue:   agg.totalValue,
			SurgeRatio:   surgeRatio,
			Points:       agg.points,
		})
		tables = append(tables, model.DBWorkloadTableSummary{
			TableKey:          agg.tableKey,
			DatabaseName:      agg.databaseName,
			TableName:         agg.tableName,
			DominantOp:        domOp,
			RowsAffected:      agg.rowsAffected,
			QPS:               avgQPS,
			TotalLatencyMs:    agg.totalLatencyMs,
			RowsExamined:      agg.rowsExamined,
			WriteSharePct:     writeSharePct,
			SurgeRatio:        surgeRatio,
			AttributionSource: agg.attributionSource,
			TopDigests:        digests,
		})
	}

	culprits := deriveReplicationLagCulprits(tables, lagSeries)

	var reasonPtr *string
	if strings.TrimSpace(capReason) != "" {
		r := strings.TrimSpace(capReason)
		reasonPtr = &r
	}

	binlogHint := model.DBWorkloadBinlogIntegration{
		Configured:      false,
		RecommendedFrom: fromUTC,
		RecommendedTo:   toUTC,
	}
	if len(state.Target.BinlogServerConfig) > 0 {
		trimmed := strings.TrimSpace(string(state.Target.BinlogServerConfig))
		if trimmed != "" && trimmed != "null" && trimmed != "{}" {
			prov := "binlogserver"
			binlogHint.Configured = true
			binlogHint.Provider = &prov
		}
	}
	if norm.Table != "" {
		t := norm.Table
		binlogHint.FocusTable = &t
	} else if len(tables) > 0 {
		t := tables[0].TableKey
		binlogHint.FocusTable = &t
	}

	return model.DBWorkloadAttributionResponse{
		ResourceID:             state.Target.ResourceID,
		ResourceName:           state.Live.ResourceName,
		Engine:                 state.Target.Engine,
		TargetGeneration:       state.Target.TargetGeneration,
		Window:                 norm.Window,
		From:                   fromUTC,
		To:                     toUTC,
		Op:                     norm.Op,
		Metric:                 norm.Metric,
		CapabilityStatus:       capStatus,
		CapabilityReason:       reasonPtr,
		WholeInstanceRedacted:  wholeInstanceRedacted,
		CounterResetDetected:   counterResetAny,
		SampleCount:            len(sampleTimes),
		LatestCapturedAt:       latestCaptured,
		BinlogIntegration:      binlogHint,
		Series:                 series,
		ReplicationLagSeries:   lagSeries,
		TimelineMarkers:        markers,
		Tables:                 tables,
		ReplicationLagCulprits: culprits,
	}
}

func digestMatchesOpFilter(opType, filter string) bool {
	switch filter {
	case "", model.DBWorkloadOpAll:
		return true
	case model.DBWorkloadOpWrite:
		return opType == model.DBWorkloadOpInsert || opType == model.DBWorkloadOpUpdate || opType == model.DBWorkloadOpDelete
	default:
		return strings.EqualFold(opType, filter)
	}
}

func deriveDominantOp(ins, upd, del, sel uint64) string {
	maxV := sel
	op := model.DBWorkloadOpSelect
	if ins > maxV {
		maxV = ins
		op = model.DBWorkloadOpInsert
	}
	if upd > maxV {
		maxV = upd
		op = model.DBWorkloadOpUpdate
	}
	if del > maxV {
		op = model.DBWorkloadOpDelete
	}
	return op
}

func deriveReplicationLagCulprits(tables []model.DBWorkloadTableSummary, lagSeries []model.DBWorkloadReplicationLagPoint) []model.DBWorkloadLagCulprit {
	var maxLagMs int64
	hasLag := false
	for _, pt := range lagSeries {
		if pt.MaxLagMs != nil && *pt.MaxLagMs > maxLagMs {
			maxLagMs = *pt.MaxLagMs
			hasLag = true
		}
	}
	if !hasLag || maxLagMs < 1000 || len(tables) == 0 {
		return []model.DBWorkloadLagCulprit{}
	}

	culprits := make([]model.DBWorkloadLagCulprit, 0, 5)
	for _, t := range tables {
		if t.WriteSharePct < 15.0 && t.SurgeRatio < 2.0 {
			continue
		}
		if t.DominantOp == model.DBWorkloadOpSelect && t.WriteSharePct < 20.0 {
			continue
		}
		var reason string
		if t.SurgeRatio >= 2.0 {
			reason = fmt.Sprintf("Write surge (%.1fx baseline, %.1f%% of total writes) coincides with replication lag (%dms peak).", t.SurgeRatio, t.WriteSharePct, maxLagMs)
		} else {
			reason = fmt.Sprintf("Heavy sustained %s volume (%.1f%% of total writes, %d rows) coincides with replication lag (%dms peak).", t.DominantOp, t.WriteSharePct, t.RowsAffected, maxLagMs)
		}
		culprits = append(culprits, model.DBWorkloadLagCulprit{
			TableKey:      t.TableKey,
			DatabaseName:  t.DatabaseName,
			TableName:     t.TableName,
			DominantOp:    t.DominantOp,
			RowsAffected:  t.RowsAffected,
			WriteSharePct: t.WriteSharePct,
			SurgeRatio:    t.SurgeRatio,
			Reason:        reason,
		})
		if len(culprits) >= 5 {
			break
		}
	}
	return culprits
}
