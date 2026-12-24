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
	maxWorkloadChartSeriesPoints = 300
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
// time-series reads for db_table_workload_snapshots, per-generation status,
// and overlay markers.
type DBTableWorkloadRepository interface {
	GetLiveResourceInfoWithScope(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error)
	RecordTableWorkloadSnapshotBatch(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		engine string,
		capturedAt time.Time,
		samples []model.DBTableWorkloadSample,
	) (bool, error)
	UpsertTableWorkloadStatus(ctx context.Context, status model.DBTableWorkloadStatus) error
	GetTableWorkloadStatus(ctx context.Context, resourceID, targetGeneration uint64) (*model.DBTableWorkloadStatus, error)
	ListTableWorkloadSnapshots(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		from, to time.Time,
		tableFilter string,
	) ([]model.DBTableWorkloadSnapshotRow, bool, error)
	ListDiagnosticLagPoints(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		from, to time.Time,
	) ([]model.DBWorkloadReplicationLagPoint, bool, error)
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
// ratios, unfiltered lag-time-aligned replication lag culprits, scoped timeline
// markers, binlog integration hints (zero URL/token leakage), and whole-instance
// redaction for scoped non-admin readers.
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
	didLiveRefresh := false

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
					_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
						ResourceID:       state.Target.ResourceID,
						TargetGeneration: state.Target.TargetGeneration,
						Engine:           state.Target.Engine,
						CapabilityStatus: model.DBWorkloadCapUnsupported,
						CapabilityReason: "Database engine is unsupported for table workload attribution.",
						LastCollectedAt:  now,
					})
					return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBWorkloadCapUnsupported, "Database engine is unsupported for table workload attribution."), nil
				}
				if errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged) {
					_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
						ResourceID:       state.Target.ResourceID,
						TargetGeneration: state.Target.TargetGeneration,
						Engine:           state.Target.Engine,
						CapabilityStatus: model.DBWorkloadCapPermissionDenied,
						CapabilityReason: "Diagnostic credential rejected by least-privilege policy.",
						LastCollectedAt:  now,
					})
					return model.DBWorkloadAttributionResponse{}, ErrDBDiagCredentialOverprivileged
				}
				_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
					ResourceID:       state.Target.ResourceID,
					TargetGeneration: state.Target.TargetGeneration,
					Engine:           state.Target.Engine,
					CapabilityStatus: model.DBWorkloadCapUnavailable,
					CapabilityReason: "Target database was unreachable during table workload refresh.",
					LastCollectedAt:  now,
				})
				return model.DBWorkloadAttributionResponse{}, ErrDBDiagUnreachable
			}

			didLiveRefresh = true
			capStatus = liveRes.CapabilityStatus
			capReason = liveRes.CapabilityReason
			collectedAt := liveRes.CapturedAt
			if collectedAt.IsZero() {
				collectedAt = now
			}
			if len(liveRes.Samples) > 0 {
				persisted, writeErr := s.workloadRepo.RecordTableWorkloadSnapshotBatch(
					ctx,
					state.Target.ResourceID,
					state.Target.TargetGeneration,
					state.Target.Engine,
					collectedAt,
					liveRes.Samples,
				)
				if writeErr != nil {
					_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
						ResourceID:       state.Target.ResourceID,
						TargetGeneration: state.Target.TargetGeneration,
						Engine:           state.Target.Engine,
						CapabilityStatus: capStatus,
						CapabilityReason: capReason,
						LastCollectedAt:  collectedAt,
						LastWriteError:   "Failed to persist table workload snapshot batch.",
					})
					return model.DBWorkloadAttributionResponse{}, fmt.Errorf("persist refreshed table workload snapshots: %w", writeErr)
				}
				if !persisted {
					// Batch was skipped because target_generation advanced (rebind) or
					// a newer snapshot already committed. Never upsert status for a
					// stale generation and never report a skipped refresh as success.
					latestState, reErr := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
					if reErr != nil {
						return model.DBWorkloadAttributionResponse{}, reErr
					}
					if latestState == nil || latestState.OutOfScope || !latestState.Target.Enabled {
						return model.DBWorkloadAttributionResponse{}, ErrDBDiagTargetNotFound
					}
					if latestState.Target.TargetGeneration != state.Target.TargetGeneration {
						return model.DBWorkloadAttributionResponse{}, ErrDBDiagTargetDrift
					}
					return model.DBWorkloadAttributionResponse{}, errors.New("table workload snapshot batch was superseded by a newer capture")
				}
				if collectedAt.After(toUTC) && norm.Window != model.DBWorkloadWindowCustom {
					toUTC = collectedAt.UTC().Truncate(time.Microsecond)
				}
			}
			if stErr := s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
				ResourceID:       state.Target.ResourceID,
				TargetGeneration: state.Target.TargetGeneration,
				Engine:           state.Target.Engine,
				CapabilityStatus: capStatus,
				CapabilityReason: capReason,
				LastCollectedAt:  collectedAt,
			}); stErr != nil {
				return model.DBWorkloadAttributionResponse{}, fmt.Errorf("persist table workload capability status: %w", stErr)
			}
		}
	}

	if !didLiveRefresh {
		storedSt, stErr := s.workloadRepo.GetTableWorkloadStatus(ctx, state.Target.ResourceID, state.Target.TargetGeneration)
		if stErr != nil {
			return model.DBWorkloadAttributionResponse{}, fmt.Errorf("read table workload capability status: %w", stErr)
		}
		if storedSt != nil {
			capStatus = storedSt.CapabilityStatus
			capReason = storedSt.CapabilityReason
			if strings.TrimSpace(storedSt.LastWriteError) != "" {
				if capStatus == model.DBWorkloadCapAvailable {
					capStatus = model.DBWorkloadCapPartial
				}
				if strings.TrimSpace(capReason) == "" {
					capReason = "Latest table workload persistence failed: " + storedSt.LastWriteError
				}
			}
		}
	}

	span := toUTC.Sub(fromUTC)
	prevFrom := fromUTC.Add(-span)
	prevTo := fromUTC.Add(-time.Microsecond)

	// Read unfiltered rows so totalWriteRowsAllTables and replicationLagCulprits
	// are computed over true instance-wide write deltas before presentation filtering.
	curRows, curTrunc, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, state.Target.ResourceID, state.Target.TargetGeneration, fromUTC, toUTC, "")
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	prevRows, prevTrunc, err := s.workloadRepo.ListTableWorkloadSnapshots(ctx, state.Target.ResourceID, state.Target.TargetGeneration, prevFrom, prevTo, "")
	if err != nil {
		return model.DBWorkloadAttributionResponse{}, err
	}
	lagSeries, lagTrunc, err := s.workloadRepo.ListDiagnosticLagPoints(ctx, state.Target.ResourceID, state.Target.TargetGeneration, fromUTC, toUTC)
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
		curTrunc || prevTrunc || lagTrunc,
		curRows,
		prevRows,
		lagSeries,
		markers,
	)
	return resp, nil
}

// collectSweepTableWorkload executes a bounded best-effort table workload
// collection inside sweepOneTarget and records the latest capability outcome
// per target generation so persisted reads stay honest on denied/disabled views.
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

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	res, err := wc.CollectTableWorkload(subCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin)
	if err != nil {
		capSt := model.DBWorkloadCapUnavailable
		reason := "Table workload collection failed during scheduled sweep."
		if errors.Is(err, dbdiag.ErrUnsupportedEngine) {
			capSt = model.DBWorkloadCapUnsupported
			reason = "Database engine is unsupported for table workload attribution."
		}
		_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
			ResourceID:       state.Target.ResourceID,
			TargetGeneration: state.Target.TargetGeneration,
			Engine:           state.Target.Engine,
			CapabilityStatus: capSt,
			CapabilityReason: reason,
			LastCollectedAt:  now,
		})
		return
	}
	collectedAt := res.CapturedAt
	if collectedAt.IsZero() {
		collectedAt = now
	}
	writeErrSummary := ""
	if len(res.Samples) > 0 {
		persisted, wErr := s.workloadRepo.RecordTableWorkloadSnapshotBatch(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			state.Target.Engine,
			collectedAt,
			res.Samples,
		)
		if wErr != nil {
			writeErrSummary = "Failed to persist table workload snapshot batch."
		} else if !persisted {
			// Target rebound or newer snapshot already committed: skip status upsert.
			return
		}
	}
	_ = s.workloadRepo.UpsertTableWorkloadStatus(ctx, model.DBTableWorkloadStatus{
		ResourceID:       state.Target.ResourceID,
		TargetGeneration: state.Target.TargetGeneration,
		Engine:           state.Target.Engine,
		CapabilityStatus: res.CapabilityStatus,
		CapabilityReason: res.CapabilityReason,
		LastCollectedAt:  collectedAt,
		LastWriteError:   writeErrSummary,
	})
}

type rowOpExtraction struct {
	rowsAffected    uint64
	writeRows       uint64
	stmtCount       uint64
	hasStmtMeasured bool
	intervalSec     uint64
	qps             float64
	latencyMs       float64
	rowsExamined    uint64
}

func extractRowOpMetrics(row model.DBTableWorkloadSnapshotRow, op string) rowOpExtraction {
	if row.CounterResetDetected {
		return rowOpExtraction{}
	}
	hasAnyDelta := row.DeltaInsertRows != nil || row.DeltaUpdateRows != nil || row.DeltaDeleteRows != nil ||
		row.DeltaSelectRows != nil || row.DeltaStmtCount != nil || row.DeltaLatencyMs != nil || row.DeltaRowsExamined != nil
	if !hasAnyDelta {
		return rowOpExtraction{}
	}

	var dIns, dUpd, dDel, dSel, dStmt, dExam uint64
	var dLat float64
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

	writeRows := dIns + dUpd + dDel
	allRows := writeRows + dSel

	var intervalSec uint64
	if row.IntervalSec != nil && *row.IntervalSec > 0 {
		intervalSec = uint64(*row.IntervalSec)
	}

	var (
		rowsAffected uint64
		opStmts      uint64
		latencyMs    float64
		rowsExamined uint64
		hasStmt      bool
	)
	hasRawStmt := row.DeltaStmtCount != nil && row.AttributionSource != model.DBWorkloadSourceTableIO

	switch op {
	case model.DBWorkloadOpInsert:
		rowsAffected = dIns
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Insert.StmtCount
			latencyMs = row.OpBreakdown.Insert.LatencyMs
			rowsExamined = row.OpBreakdown.Insert.RowsExamined
			hasStmt = true
		}
	case model.DBWorkloadOpUpdate:
		rowsAffected = dUpd
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Update.StmtCount
			latencyMs = row.OpBreakdown.Update.LatencyMs
			rowsExamined = row.OpBreakdown.Update.RowsExamined
			hasStmt = true
		}
	case model.DBWorkloadOpDelete:
		rowsAffected = dDel
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Delete.StmtCount
			latencyMs = row.OpBreakdown.Delete.LatencyMs
			rowsExamined = row.OpBreakdown.Delete.RowsExamined
			hasStmt = true
		}
	case model.DBWorkloadOpSelect:
		rowsAffected = dSel
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Select.StmtCount
			latencyMs = row.OpBreakdown.Select.LatencyMs
			rowsExamined = row.OpBreakdown.Select.RowsExamined
			hasStmt = true
		}
	case model.DBWorkloadOpWrite:
		rowsAffected = writeRows
		if row.OpBreakdown != nil {
			opStmts = row.OpBreakdown.Insert.StmtCount + row.OpBreakdown.Update.StmtCount + row.OpBreakdown.Delete.StmtCount
			latencyMs = row.OpBreakdown.Insert.LatencyMs + row.OpBreakdown.Update.LatencyMs + row.OpBreakdown.Delete.LatencyMs
			rowsExamined = row.OpBreakdown.Insert.RowsExamined + row.OpBreakdown.Update.RowsExamined + row.OpBreakdown.Delete.RowsExamined
			hasStmt = true
		}
	default: // all
		rowsAffected = allRows
		opStmts = dStmt
		latencyMs = dLat
		rowsExamined = dExam
		hasStmt = hasRawStmt
	}

	// Proportional scaling ONLY when OpBreakdown is absent and metric telemetry
	// actually exists for the row (never fabricating QPS from affected rows!).
	if row.OpBreakdown == nil && op != model.DBWorkloadOpAll && allRows > 0 && rowsAffected > 0 {
		ratio := float64(rowsAffected) / float64(allRows)
		if hasRawStmt {
			opStmts = uint64(math.Round(float64(dStmt) * ratio))
			hasStmt = true
		}
		latencyMs = model.RoundTwoDecimals(dLat * ratio)
		rowsExamined = uint64(math.Round(float64(dExam) * ratio))
	}

	var qps float64
	hasStmtMeasured := hasStmt && intervalSec > 0
	if hasStmtMeasured {
		qps = model.RoundTwoDecimals(float64(opStmts) / float64(intervalSec))
	}

	return rowOpExtraction{
		rowsAffected:    rowsAffected,
		writeRows:       writeRows,
		stmtCount:       opStmts,
		hasStmtMeasured: hasStmtMeasured,
		intervalSec:     intervalSec,
		qps:             qps,
		latencyMs:       model.RoundTwoDecimals(latencyMs),
		rowsExamined:    rowsExamined,
	}
}

func selectWorkloadMetricValue(metric string, ext rowOpExtraction) float64 {
	switch metric {
	case model.DBWorkloadMetricQPS:
		return model.RoundTwoDecimals(ext.qps)
	case model.DBWorkloadMetricLatencyMs:
		return model.RoundTwoDecimals(ext.latencyMs)
	case model.DBWorkloadMetricRowsExamined:
		return float64(ext.rowsExamined)
	default:
		return float64(ext.rowsAffected)
	}
}

func matchesWorkloadTableFilter(dbName, tblName, filter string) bool {
	tf := strings.TrimSpace(filter)
	if tf == "" {
		return true
	}
	if dot := strings.IndexByte(tf, '.'); dot > 0 && dot < len(tf)-1 {
		return dbName == tf[:dot] && tblName == tf[dot+1:]
	}
	return tblName == tf
}

func aggregateTableWorkloadResponse(
	state *DBDiagTargetWithLiveState,
	norm model.DBWorkloadQuery,
	fromUTC, toUTC time.Time,
	capStatus, capReason string,
	wholeInstanceRedacted bool,
	truncated bool,
	curRows, prevRows []model.DBTableWorkloadSnapshotRow,
	lagSeries []model.DBWorkloadReplicationLagPoint,
	markers []model.DBWorkloadTimelineMarker,
) model.DBWorkloadAttributionResponse {
	type prevMetricAgg struct {
		totalValue      float64
		stmtTotal       uint64
		stmtDurationSec uint64
		hasMeasuredVal  bool
	}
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
		stmtTotal         uint64
		stmtDurationSec   uint64
		totalValue        float64
		points            []model.DBWorkloadSeriesPoint
		pointDurations    []uint64
		pointStmts        []uint64
		pointHasStmt      []bool
		digestsByKey      map[string]*model.DBWorkloadDigestItem
		hasAnyDeltaDigest bool
	}

	// 1. Compute unfiltered instance-wide write total & lag-time-aligned write culprits FIRST.
	culprits := deriveReplicationLagCulpritsFromRows(curRows, prevRows, lagSeries)

	var totalWriteRowsAllTables uint64
	for _, row := range curRows {
		ext := extractRowOpMetrics(row, model.DBWorkloadOpWrite)
		totalWriteRowsAllTables += ext.writeRows
	}

	// 2. Build previous-window baseline metric totals per exact case-preserved tableKey.
	prevByTable := make(map[string]*prevMetricAgg)
	for _, row := range prevRows {
		if !matchesWorkloadTableFilter(row.DatabaseName, row.TableName, norm.Table) {
			continue
		}
		k := model.FormatTableKey(row.DatabaseName, row.TableName)
		p, ok := prevByTable[k]
		if !ok {
			p = &prevMetricAgg{}
			prevByTable[k] = p
		}
		ext := extractRowOpMetrics(row, norm.Op)
		if ext.hasStmtMeasured {
			p.stmtTotal += ext.stmtCount
			p.stmtDurationSec += ext.intervalSec
		}
		if !row.CounterResetDetected && (row.DeltaInsertRows != nil || row.DeltaUpdateRows != nil || row.DeltaDeleteRows != nil || row.DeltaSelectRows != nil || row.DeltaStmtCount != nil || row.DeltaLatencyMs != nil || row.DeltaRowsExamined != nil) {
			p.totalValue += selectWorkloadMetricValue(norm.Metric, ext)
			p.hasMeasuredVal = true
		}
	}

	// 3. Aggregate filtered current-window rows per exact physical tableKey.
	byTable := make(map[string]*tblAgg)
	sampleTimes := make(map[time.Time]struct{})
	var latestCaptured *time.Time
	counterResetAny := false
	onlyTableIO := false
	matchedRowCount := 0

	for _, row := range curRows {
		if !matchesWorkloadTableFilter(row.DatabaseName, row.TableName, norm.Table) {
			continue
		}
		matchedRowCount++
		if matchedRowCount == 1 {
			onlyTableIO = true
		}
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
		agg, ok := byTable[tableKey]
		if !ok {
			agg = &tblAgg{
				tableKey:          tableKey,
				databaseName:      row.DatabaseName,
				tableName:         row.TableName,
				attributionSource: row.AttributionSource,
				points:            make([]model.DBWorkloadSeriesPoint, 0, 16),
				pointDurations:    make([]uint64, 0, 16),
				pointStmts:        make([]uint64, 0, 16),
				pointHasStmt:      make([]bool, 0, 16),
				digestsByKey:      make(map[string]*model.DBWorkloadDigestItem),
			}
			byTable[tableKey] = agg
		} else if row.AttributionSource == model.DBWorkloadSourceHybrid {
			agg.attributionSource = model.DBWorkloadSourceHybrid
		}

		ext := extractRowOpMetrics(row, norm.Op)
		val := selectWorkloadMetricValue(norm.Metric, ext)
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
		agg.rowsAffected += ext.rowsAffected
		agg.writeRows += ext.writeRows
		agg.totalLatencyMs = model.RoundTwoDecimals(agg.totalLatencyMs + ext.latencyMs)
		agg.rowsExamined += ext.rowsExamined
		if ext.hasStmtMeasured {
			agg.stmtTotal += ext.stmtCount
			agg.stmtDurationSec += ext.intervalSec
		}
		if norm.Metric != model.DBWorkloadMetricQPS {
			agg.totalValue = model.RoundTwoDecimals(agg.totalValue + val)
		}
		agg.points = append(agg.points, model.DBWorkloadSeriesPoint{
			CapturedAt:   row.CapturedAt,
			Value:        val,
			RowsAffected: ext.rowsAffected,
			QPS:          ext.qps,
			LatencyMs:    ext.latencyMs,
			RowsExamined: ext.rowsExamined,
			CounterReset: row.CounterResetDetected,
		})
		agg.pointDurations = append(agg.pointDurations, ext.intervalSec)
		agg.pointStmts = append(agg.pointStmts, ext.stmtCount)
		agg.pointHasStmt = append(agg.pointHasStmt, ext.hasStmtMeasured)

		if !row.CounterResetDetected {
			if row.TopDigestsHasDelta {
				agg.hasAnyDeltaDigest = true
			}
			for _, dig := range row.TopDigests {
				if !digestMatchesOpFilter(dig.OpType, norm.Op) {
					continue
				}
				dk := dig.Digest + ":" + dig.OpType
				if curDig, exists := agg.digestsByKey[dk]; exists {
					curDig.RowsAffected += dig.RowsAffected
					curDig.StmtCount += dig.StmtCount
					curDig.TotalLatencyMs = model.RoundTwoDecimals(curDig.TotalLatencyMs + dig.TotalLatencyMs)
					curDig.RowsExamined += dig.RowsExamined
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
	}

	if capStatus == model.DBWorkloadCapAvailable && onlyTableIO {
		capStatus = model.DBWorkloadCapPartial
		if capReason == "" {
			if state.Target.Engine == model.DBDiagEnginePostgreSQL {
				capReason = "Table I/O counters are persisted from pg_stat_user_tables without pg_stat_statements digest attribution; statement QPS is unmeasured."
			} else {
				capReason = "Table I/O counters are persisted without statement digest attribution; statement QPS is unmeasured."
			}
		}
	}

	// Finalize duration-weighted QPS as TotalValue when metric=qps so ranking
	// depends strictly on true statement rate rather than sample frequency.
	ranked := make([]*tblAgg, 0, len(byTable))
	for _, agg := range byTable {
		if norm.Metric == model.DBWorkloadMetricQPS {
			if agg.stmtDurationSec > 0 {
				agg.totalValue = model.RoundTwoDecimals(float64(agg.stmtTotal) / float64(agg.stmtDurationSec))
			} else {
				agg.totalValue = 0
			}
		}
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
		var avgQPS float64
		if agg.stmtDurationSec > 0 {
			avgQPS = model.RoundTwoDecimals(float64(agg.stmtTotal) / float64(agg.stmtDurationSec))
		}

		var surgeRatio *float64
		curCompare := agg.totalValue
		prevCompare := 0.0
		if pm, ok := prevByTable[agg.tableKey]; ok {
			if norm.Metric == model.DBWorkloadMetricQPS {
				if pm.stmtDurationSec > 0 {
					prevCompare = float64(pm.stmtTotal) / float64(pm.stmtDurationSec)
				}
			} else if pm.hasMeasuredVal {
				prevCompare = pm.totalValue
			}
		}
		if prevCompare > 0 {
			v := math.Round((curCompare/prevCompare)*10) / 10
			surgeRatio = &v
		}

		domOp := deriveDominantOp(agg.insRows, agg.updRows, agg.delRows, agg.selRows)
		var writeSharePct float64
		if totalWriteRowsAllTables > 0 && agg.writeRows > 0 {
			writeSharePct = math.Round((float64(agg.writeRows)/float64(totalWriteRowsAllTables))*1000) / 10
		}

		digests := make([]model.DBWorkloadDigestItem, 0, len(agg.digestsByKey))
		if !wholeInstanceRedacted {
			for _, d := range agg.digestsByKey {
				if agg.hasAnyDeltaDigest && d.RowsAffected == 0 && d.StmtCount == 0 && d.TotalLatencyMs == 0 && d.RowsExamined == 0 {
					continue
				}
				digests = append(digests, *d)
			}
			sort.Slice(digests, func(i, j int) bool {
				if digests[i].RowsAffected != digests[j].RowsAffected {
					return digests[i].RowsAffected > digests[j].RowsAffected
				}
				if digests[i].TotalLatencyMs != digests[j].TotalLatencyMs {
					return digests[i].TotalLatencyMs > digests[j].TotalLatencyMs
				}
				if digests[i].StmtCount != digests[j].StmtCount {
					return digests[i].StmtCount > digests[j].StmtCount
				}
				return digests[i].Digest < digests[j].Digest
			})
			if len(digests) > model.MaxDBWorkloadDigestsTable {
				digests = digests[:model.MaxDBWorkloadDigestsTable]
			}
		}

		chartPoints := downsampleWorkloadPoints(agg.points, agg.pointStmts, agg.pointDurations, agg.pointHasStmt, norm.Metric, maxWorkloadChartSeriesPoints)
		series = append(series, model.DBWorkloadTableSeries{
			TableKey:     agg.tableKey,
			DatabaseName: agg.databaseName,
			TableName:    agg.tableName,
			DominantOp:   domOp,
			TotalValue:   agg.totalValue,
			SurgeRatio:   surgeRatio,
			Points:       chartPoints,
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
		Truncated:              truncated,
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

func downsampleWorkloadPoints(
	points []model.DBWorkloadSeriesPoint,
	stmts, durations []uint64,
	hasStmt []bool,
	metric string,
	maxPoints int,
) []model.DBWorkloadSeriesPoint {
	if maxPoints <= 0 || len(points) <= maxPoints {
		return points
	}
	n := len(points)
	out := make([]model.DBWorkloadSeriesPoint, 0, maxPoints)
	for b := range maxPoints {
		start := b * n / maxPoints
		end := (b + 1) * n / maxPoints
		if start >= end {
			continue
		}
		var (
			rowsAff, rowsExam, sumStmts, sumDur uint64
			sumLat                              float64
			anyReset                            bool
		)
		for i := start; i < end; i++ {
			rowsAff += points[i].RowsAffected
			rowsExam += points[i].RowsExamined
			sumLat = model.RoundTwoDecimals(sumLat + points[i].LatencyMs)
			if hasStmt[i] && durations[i] > 0 {
				sumStmts += stmts[i]
				sumDur += durations[i]
			}
			if points[i].CounterReset {
				anyReset = true
			}
		}
		var qps float64
		if sumDur > 0 {
			qps = model.RoundTwoDecimals(float64(sumStmts) / float64(sumDur))
		}
		ext := rowOpExtraction{
			rowsAffected: rowsAff,
			qps:          qps,
			latencyMs:    sumLat,
			rowsExamined: rowsExam,
		}
		out = append(out, model.DBWorkloadSeriesPoint{
			CapturedAt:   points[end-1].CapturedAt,
			Value:        selectWorkloadMetricValue(metric, ext),
			RowsAffected: rowsAff,
			QPS:          qps,
			LatencyMs:    sumLat,
			RowsExamined: rowsExam,
			CounterReset: anyReset,
		})
	}
	return out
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

func workloadRowCoincidesWithLag(row model.DBTableWorkloadSnapshotRow, elevatedLagTimes []time.Time) bool {
	interval := 5 * time.Minute
	if row.IntervalSec != nil && *row.IntervalSec > 0 {
		d := time.Duration(*row.IntervalSec) * time.Second
		if d < time.Minute {
			d = time.Minute
		}
		if d > time.Hour {
			d = time.Hour
		}
		interval = d
	}
	afterSlack := interval
	if afterSlack < 5*time.Minute {
		afterSlack = 5 * time.Minute
	}
	winStart := row.CapturedAt.Add(-interval - time.Minute)
	winEnd := row.CapturedAt.Add(afterSlack)
	for _, lagTs := range elevatedLagTimes {
		if !lagTs.Before(winStart) && !lagTs.After(winEnd) {
			return true
		}
	}
	return false
}

// deriveReplicationLagCulpritsFromRows computes replication lag culprits strictly
// from UNFILTERED, write-only (INSERT/UPDATE/DELETE) deltas aligned to the
// timestamps where elevated replication lag (>= 1000ms) actually occurred.
// Presentation filters (?table=, ?op=, ?metric=) and read-only spikes NEVER
// distort lag attribution.
func deriveReplicationLagCulpritsFromRows(
	curRows, prevRows []model.DBTableWorkloadSnapshotRow,
	lagSeries []model.DBWorkloadReplicationLagPoint,
) []model.DBWorkloadLagCulprit {
	var (
		maxLagMs         int64
		elevatedLagTimes []time.Time
	)
	for _, pt := range lagSeries {
		if pt.MaxLagMs != nil && *pt.MaxLagMs >= 1000 {
			elevatedLagTimes = append(elevatedLagTimes, pt.CapturedAt)
			if *pt.MaxLagMs > maxLagMs {
				maxLagMs = *pt.MaxLagMs
			}
		}
	}
	if len(elevatedLagTimes) == 0 || maxLagMs < 1000 || len(curRows) == 0 {
		return []model.DBWorkloadLagCulprit{}
	}

	type prevRateAgg struct {
		writes uint64
		sec    uint64
	}
	prevByTable := make(map[string]*prevRateAgg)
	for _, row := range prevRows {
		ext := extractRowOpMetrics(row, model.DBWorkloadOpWrite)
		if ext.writeRows == 0 {
			continue
		}
		k := model.FormatTableKey(row.DatabaseName, row.TableName)
		p, ok := prevByTable[k]
		if !ok {
			p = &prevRateAgg{}
			prevByTable[k] = p
		}
		p.writes += ext.writeRows
		dur := ext.intervalSec
		if dur == 0 {
			dur = 300
		}
		p.sec += dur
	}

	type culpritAgg struct {
		tableKey, dbName, tblName string
		ins, upd, del             uint64
		lagCoincidentWrites       uint64
		lagCoincidentSec          uint64
		nonLagWrites              uint64
		nonLagSec                 uint64
	}
	byTable := make(map[string]*culpritAgg)
	var totalLagCoincidentWrites uint64

	for _, row := range curRows {
		ext := extractRowOpMetrics(row, model.DBWorkloadOpWrite)
		if ext.writeRows == 0 {
			continue
		}
		tk := model.FormatTableKey(row.DatabaseName, row.TableName)
		a, ok := byTable[tk]
		if !ok {
			a = &culpritAgg{
				tableKey: tk,
				dbName:   row.DatabaseName,
				tblName:  row.TableName,
			}
			byTable[tk] = a
		}
		dur := ext.intervalSec
		if dur == 0 {
			dur = 300
		}
		if workloadRowCoincidesWithLag(row, elevatedLagTimes) {
			a.lagCoincidentWrites += ext.writeRows
			a.lagCoincidentSec += dur
			totalLagCoincidentWrites += ext.writeRows
			if row.DeltaInsertRows != nil {
				a.ins += *row.DeltaInsertRows
			}
			if row.DeltaUpdateRows != nil {
				a.upd += *row.DeltaUpdateRows
			}
			if row.DeltaDeleteRows != nil {
				a.del += *row.DeltaDeleteRows
			}
		} else {
			a.nonLagWrites += ext.writeRows
			a.nonLagSec += dur
		}
	}

	if totalLagCoincidentWrites == 0 {
		return []model.DBWorkloadLagCulprit{}
	}

	candidates := make([]*culpritAgg, 0, len(byTable))
	for _, a := range byTable {
		if a.lagCoincidentWrites > 0 {
			candidates = append(candidates, a)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].lagCoincidentWrites != candidates[j].lagCoincidentWrites {
			return candidates[i].lagCoincidentWrites > candidates[j].lagCoincidentWrites
		}
		return candidates[i].tableKey < candidates[j].tableKey
	})

	culprits := make([]model.DBWorkloadLagCulprit, 0, 5)
	for _, a := range candidates {
		share := math.Round((float64(a.lagCoincidentWrites)/float64(totalLagCoincidentWrites))*1000) / 10
		var surgePtr *float64
		if a.lagCoincidentSec > 0 {
			lagRate := float64(a.lagCoincidentWrites) / float64(a.lagCoincidentSec)
			var baseRate float64
			if a.nonLagSec > 0 && a.nonLagWrites > 0 {
				baseRate = float64(a.nonLagWrites) / float64(a.nonLagSec)
			} else if prev, ok := prevByTable[a.tableKey]; ok && prev.sec > 0 && prev.writes > 0 {
				baseRate = float64(prev.writes) / float64(prev.sec)
			}
			if baseRate > 0 {
				v := math.Round((lagRate/baseRate)*10) / 10
				surgePtr = &v
			}
		}
		// Qualify ONLY when coincident write activity during elevated-lag buckets
		// is material (>= 20% share, OR coincident-window rate surged >= 2.0x
		// over baseline while contributing >= 10% of lag-window writes). An
		// off-peak spike hours before lag can never qualify a negligible writer.
		isCoincidentSurge := surgePtr != nil && *surgePtr >= 2.0 && share >= 10.0
		if share < 20.0 && !isCoincidentSurge {
			continue
		}
		domWriteOp := deriveDominantOp(a.ins, a.upd, a.del, 0)
		var reason string
		if isCoincidentSurge {
			reason = fmt.Sprintf("Write surge (%.1fx baseline, %.1f%% of lag-window writes) coincides with replication lag (%dms peak).", *surgePtr, share, maxLagMs)
		} else {
			reason = fmt.Sprintf("Heavy sustained %s volume (%.1f%% of lag-window writes, %d rows) coincides with replication lag (%dms peak).", domWriteOp, share, a.lagCoincidentWrites, maxLagMs)
		}
		culprits = append(culprits, model.DBWorkloadLagCulprit{
			TableKey:      a.tableKey,
			DatabaseName:  a.dbName,
			TableName:     a.tblName,
			DominantOp:    domWriteOp,
			RowsAffected:  a.lagCoincidentWrites,
			WriteSharePct: share,
			SurgeRatio:    surgePtr,
			Reason:        reason,
		})
		if len(culprits) >= 5 {
			break
		}
	}
	return culprits
}
