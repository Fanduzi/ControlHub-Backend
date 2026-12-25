package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// CompileGhostOrphanCleanupPlan validates every selected orphan table strictly
// against ^_(.+)_(gho|ghc|del)$, credential allowedDatabases, and live 3-layer
// scan eligibility, returning immutable per-table cleanup steps and bounds.
func CompileGhostOrphanCleanupPlan(
	selected []model.SQLExecGhostOrphanTableRef,
	allowedDatabases []string,
	liveOrphans []model.DBGhostOrphanItem,
	minCooldownHours int,
	drainLargeTables bool,
	drainBatchSize uint32,
	drainSleepMs uint32,
) ([]model.SQLExecPlanStep, model.SQLExecGhostOrphanCleanupBounds, error) {
	if len(selected) == 0 || len(selected) > model.MaxGhostOrphanCleanupTables {
		return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: ghostOrphanCleanupOptions.tables must contain between 1 and %d tables", ErrPlanRejected, model.MaxGhostOrphanCleanupTables)
	}
	if minCooldownHours < model.MinGhostOrphanCooldownHours || minCooldownHours > model.MaxGhostOrphanCooldownHours {
		return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: minCooldownHours must be between %d and %d", ErrPlanRejected, model.MinGhostOrphanCooldownHours, model.MaxGhostOrphanCooldownHours)
	}

	allowedSet := make(map[string]string, len(allowedDatabases))
	for _, d := range allowedDatabases {
		allowedSet[strings.ToLower(strings.TrimSpace(d))] = strings.TrimSpace(d)
	}
	liveByKey := make(map[string]model.DBGhostOrphanItem, len(liveOrphans))
	for _, it := range liveOrphans {
		liveByKey[ghostTableMapKey(it.DatabaseName, it.TableName)] = it
	}

	seen := make(map[string]struct{}, len(selected))
	steps := make([]model.SQLExecPlanStep, 0, len(selected))
	boundTables := make([]model.SQLExecGhostOrphanBoundTable, 0, len(selected))
	var totalReclaimable uint64

	for i, ref := range selected {
		dbName := strings.TrimSpace(ref.DatabaseName)
		tblName := strings.TrimSpace(ref.TableName)
		if dbName == "" || tblName == "" {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: orphan table reference requires databaseName and tableName", ErrPlanRejected)
		}
		if _, ok := allowedSet[strings.ToLower(dbName)]; !ok {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: database %q is not in execution credential allowlist", ErrPlanRejected, dbName)
		}
		baseName, suffix, ok := model.ParseGhostOrphanTableName(tblName)
		if !ok {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: table %q is not a valid gh-ost shadow/changelog/old table matching ^_(.+)_(gho|ghc|del)$", ErrPlanRejected, tblName)
		}
		key := ghostTableMapKey(dbName, tblName)
		if _, dup := seen[key]; dup {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: duplicate orphan table %s.%s in plan", ErrPlanRejected, dbName, tblName)
		}
		seen[key] = struct{}{}

		live, found := liveByKey[key]
		if !found {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: orphan table %s.%s was not found on target MySQL instance", ErrPlanRejected, dbName, tblName)
		}
		if !live.EligibleForCleanup {
			reason := "ineligible"
			if live.IneligibleReason != nil {
				reason = *live.IneligibleReason
			}
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: orphan table %s.%s is ineligible for cleanup (%s)", ErrPlanRejected, live.DatabaseName, live.TableName, reason)
		}

		qTbl := quoteMySQLIdent(live.DatabaseName) + "." + quoteMySQLIdent(live.TableName)
		steps = append(steps, model.SQLExecPlanStep{
			Ordinal:          i + 1,
			Kind:             model.SQLExecModeGhostOrphanCleanup,
			DatabaseName:     live.DatabaseName,
			TableName:        live.TableName,
			BaseTableName:    baseName,
			OrphanSuffix:     suffix,
			EstimatedRows:    live.EstimatedRows,
			SizeBytes:        live.SizeBytes,
			RequiresPreDrain: live.RequiresPreDrain,
			RenderedSQL:      fmt.Sprintf("DROP TABLE IF EXISTS %s", qTbl),
		})
		boundTables = append(boundTables, model.SQLExecGhostOrphanBoundTable{
			DatabaseName:     live.DatabaseName,
			TableName:        live.TableName,
			BaseTableName:    baseName,
			Suffix:           suffix,
			SizeBytes:        live.SizeBytes,
			EstimatedRows:    live.EstimatedRows,
			RequiresPreDrain: live.RequiresPreDrain,
		})
		totalReclaimable += live.SizeBytes
	}

	bounds := model.SQLExecGhostOrphanCleanupBounds{
		Tables:                boundTables,
		MinCooldownHours:      minCooldownHours,
		DrainLargeTables:      drainLargeTables,
		DrainBatchSize:        drainBatchSize,
		DrainSleepMs:          drainSleepMs,
		TotalReclaimableBytes: totalReclaimable,
	}
	return steps, bounds, nil
}

// ExecuteGhostOrphanCleanup safely drains (when large and enabled) and drops
// verified MySQL gh-ost orphan shadow tables, re-running all 3 active-migration
// exclusion layers and cooldown verification immediately before dropping EACH
// table and refusing any table that does not match ^_(.+)_(gho|ghc|del)$.
func (e *Executor) ExecuteGhostOrphanCleanup(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	steps []model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	activeGhostExecs []ActiveGhostExecution,
	now time.Time,
	cb BatchedExecCallbacks,
) ExecResult {
	if len(steps) == 0 || bounds.GhostOrphanCleanupOptions == nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled ghost_orphan_cleanup plan has no verified orphan table steps",
		}
	}
	opts := bounds.GhostOrphanCleanupOptions
	minCooldown := opts.MinCooldownHours
	if minCooldown < model.MinGhostOrphanCooldownHours {
		minCooldown = model.MinGhostOrphanCooldownHours
	}
	drainBatch := opts.DrainBatchSize
	if drainBatch < model.MinGhostDrainBatchSize {
		drainBatch = model.DefaultGhostDrainBatchSize
	}
	drainSleep := opts.DrainSleepMs

	stmtTimeoutSec := bounds.StatementTimeoutSec
	if stmtTimeoutSec == 0 {
		stmtTimeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	if stmtTimeoutSec > model.MaxSQLExecStmtTimeoutSec {
		stmtTimeoutSec = model.MaxSQLExecStmtTimeoutSec
	}
	opTimeout := time.Duration(stmtTimeoutSec) * time.Second

	if e != nil {
		if cb.BeforeBatch == nil && e.BeforeBatch != nil {
			cb.BeforeBatch = e.BeforeBatch
		}
		if cb.LagProbeOverride == nil && e.LagProbeOverride != nil {
			cb.LagProbeOverride = e.LagProbeOverride
		}
	}

	st := &batchedRuntimeState{
		curBatchSize: drainBatch,
		curSleepMs:   drainSleep,
		curMaxLagMs:  bounds.MaxLagMs,
	}

	db, err := openDedicatedMySQLDB(ctx, rawDSN, "", policy, &pin, opTimeout)
	if err != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer conn.Close()

	var ver string
	var verComment sql.NullString
	_ = conn.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&ver)
	_ = conn.QueryRowContext(ctx, `SELECT @@version_comment`).Scan(&verComment)
	ident := ParseServerIdentity(model.DBExecEngineMySQL, ver, verComment.String)
	st.coords = captureMySQLPreExecCoords(ctx, conn, ident, steps[0].DatabaseName, steps[0].TableName)

	lagProbe := func(pCtx context.Context) (ReplicaLagProbe, error) {
		if cb.LagProbeOverride != nil {
			return cb.LagProbeOverride(pCtx)
		}
		return probeMySQLReplicaLag(pCtx, conn, ident)
	}

	stepResults := make([]StepExecResult, 0, len(steps))
	droppedCount := 0

	for idx, step := range steps {
		if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			stopRes.RecoveryCoords = st.coords
			stopRes.StepResults = stepResults
			return stopRes
		}

		// Defense-in-depth: strictly enforce gh-ost shadow table regex before ANY SQL.
		if _, _, ok := model.ParseGhostOrphanTableName(step.TableName); !ok {
			stepResults = append(stepResults, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "table name failed gh-ost shadow regex guard",
			})
			res := batchedFailure(st, model.SQLExecErrPlanMismatch, fmt.Sprintf("refused to drop non-orphan table %s.%s", step.DatabaseName, step.TableName))
			res.StepResults = stepResults
			res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return res
		}

		if cb.UpdateStep != nil {
			_ = cb.UpdateStep(ctx, StepStatusUpdate{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepRunning,
			})
		}

		// Re-run all 3 active-migration exclusion layers + cooldown check immediately before draining/dropping!
		scanItems, scanErr := ScanMySQLGhostOrphansOnConn(ctx, conn, GhostOrphanScanOptions{
			MinCooldownHours:      minCooldown,
			Now:                   now,
			ActiveGhostExecutions: activeGhostExecs,
			DatabaseFilter:        []string{step.DatabaseName},
		})
		if scanErr != nil {
			errMsg := "pre-drop safety re-scan failed: " + sanitizeDriverError(scanErr)
			stepResults = append(stepResults, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: errMsg,
			})
			res := batchedFailure(st, model.SQLExecErrTargetError, errMsg)
			res.StepResults = stepResults
			res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return res
		}

		var liveItem *model.DBGhostOrphanItem
		for j := range scanItems {
			if strings.EqualFold(scanItems[j].DatabaseName, step.DatabaseName) && strings.EqualFold(scanItems[j].TableName, step.TableName) {
				liveItem = &scanItems[j]
				break
			}
		}
		if liveItem == nil {
			// Table already removed externally: succeed idempotently.
			sr := StepExecResult{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepSucceeded,
				Telemetry:   map[string]any{"alreadyDropped": true},
			}
			stepResults = append(stepResults, sr)
			if cb.UpdateStep != nil {
				_ = cb.UpdateStep(ctx, StepStatusUpdate{
					StepOrdinal: step.Ordinal,
					Status:      model.SQLExecStepSucceeded,
					Telemetry:   sr.Telemetry,
				})
			}
			continue
		}
		if !liveItem.EligibleForCleanup {
			reason := "ineligible"
			if liveItem.IneligibleReason != nil {
				reason = *liveItem.IneligibleReason
			}
			errMsg := fmt.Sprintf("pre-drop safety check refused %s.%s (%s)", liveItem.DatabaseName, liveItem.TableName, reason)
			stepResults = append(stepResults, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: errMsg,
			})
			res := batchedFailure(st, model.SQLExecErrPlanMismatch, errMsg)
			res.StepResults = stepResults
			res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return res
		}

		qTbl := quoteMySQLIdent(liveItem.DatabaseName) + "." + quoteMySQLIdent(liveItem.TableName)
		var drainedRows uint64
		var drainBatches uint32

		// Gentle pre-drain for large orphan tables when enabled.
		if (step.RequiresPreDrain || liveItem.RequiresPreDrain) && opts.DrainLargeTables {
			drainSQL := fmt.Sprintf("DELETE FROM %s LIMIT %d", qTbl, drainBatch)
			for {
				if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
					st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
					stopRes.RecoveryCoords = st.coords
					stopRes.StepResults = stepResults
					return stopRes
				}
				if holdRes, stopped := waitBatchedLagGate(ctx, lagProbe, cb, st, bounds); stopped {
					st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
					holdRes.RecoveryCoords = st.coords
					holdRes.StepResults = stepResults
					return holdRes
				}
				if cb.BeforeBatch != nil {
					if hookErr := cb.BeforeBatch(ctx, st.batchNo+1); hookErr != nil {
						res := batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
						res.StepResults = stepResults
						res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
						return res
					}
				}
				bCtx, bCancel := context.WithTimeout(ctx, opTimeout)
				dRes, dErr := conn.ExecContext(bCtx, drainSQL)
				bCancel()
				if dErr != nil {
					errMsg := "pre-drain failed: " + sanitizeDriverError(dErr)
					stepResults = append(stepResults, StepExecResult{
						StepOrdinal:  step.Ordinal,
						Status:       model.SQLExecStepFailed,
						RowsAffected: drainedRows,
						ErrorCode:    model.SQLExecErrTargetError,
						ErrorSummary: errMsg,
					})
					res := batchedFailure(st, model.SQLExecErrTargetError, errMsg)
					res.StepResults = stepResults
					res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
					return res
				}
				aff, _ := dRes.RowsAffected()
				if aff <= 0 {
					break
				}
				drainedRows += uint64(aff)
				drainBatches++
				st.batchNo++
				st.totalMatched += uint64(aff)
				st.totalAffected += uint64(aff)
				reportBatchedProgress(ctx, cb, st, bounds, false, "")
				if uint32(aff) < drainBatch {
					break
				}
				if drainSleep > 0 {
					if !sleepInterruptible(ctx, time.Duration(drainSleep)*time.Millisecond) {
						res := batchedFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled during orphan pre-drain sleep")
						res.StepResults = stepResults
						res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
						return res
					}
				}
			}
		}

		// Short lock_wait_timeout = 10s strictly before DROP TABLE IF EXISTS.
		dropCtx, dropCancel := context.WithTimeout(ctx, opTimeout)
		if _, err := conn.ExecContext(dropCtx, `SET SESSION lock_wait_timeout = 10`); err != nil {
			dropCancel()
			errMsg := "failed to set lock_wait_timeout before drop: " + sanitizeDriverError(err)
			stepResults = append(stepResults, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				RowsAffected: drainedRows,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: errMsg,
			})
			res := batchedFailure(st, model.SQLExecErrTargetError, errMsg)
			res.StepResults = stepResults
			res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return res
		}
		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(dropCtx, model.DBExecEngineMySQL, liveItem.TableName); hookErr != nil {
				dropCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					res := batchedUnknown(st, drainedRows, fmt.Sprintf("drop table outcome uncertain for %s.%s; manual reconciliation required", liveItem.DatabaseName, liveItem.TableName))
					res.StepResults = stepResults
					return res
				}
				res := batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
				res.StepResults = stepResults
				return res
			}
		}
		if _, err := conn.ExecContext(dropCtx, fmt.Sprintf("DROP TABLE IF EXISTS %s", qTbl)); err != nil {
			dropCancel()
			if classifyCommitError(err) == ExecOutcomeUnknown {
				res := batchedUnknown(st, drainedRows, fmt.Sprintf("drop table outcome uncertain for %s.%s (%s); manual reconciliation required", liveItem.DatabaseName, liveItem.TableName, sanitizeDriverError(err)))
				res.StepResults = stepResults
				return res
			}
			errMsg := "drop orphan table failed: " + sanitizeDriverError(err)
			stepResults = append(stepResults, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				RowsAffected: drainedRows,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: errMsg,
			})
			res := batchedFailure(st, model.SQLExecErrTargetError, errMsg)
			res.StepResults = stepResults
			res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return res
		}
		dropCancel()

		droppedCount++
		tel := map[string]any{
			"dropped":      true,
			"drainedRows":  drainedRows,
			"drainBatches": drainBatches,
			"sizeBytes":    liveItem.SizeBytes,
		}
		stepResults = append(stepResults, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepSucceeded,
			RowsMatched:  drainedRows,
			RowsAffected: drainedRows,
			Telemetry:    tel,
		})
		if cb.UpdateStep != nil {
			_ = cb.UpdateStep(ctx, StepStatusUpdate{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepSucceeded,
				RowsMatched:  drainedRows,
				RowsAffected: drainedRows,
				Telemetry:    tel,
			})
		}
		if cb.ReportProgress != nil {
			pct := (float64(idx+1) / float64(len(steps))) * 99.0
			_ = cb.ReportProgress(ctx, BatchedProgressUpdate{
				CurrentBatch:   st.batchNo,
				RowsMatched:    st.totalMatched,
				RowsAffected:   st.totalAffected,
				ProgressPct:    pct,
				AckedSignalSeq: st.ackedSignalSeq,
				ThrottleState:  st.throttleSnapshot(false, ""),
				RecoveryCoords: st.coords,
			})
		}
	}

	st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		BatchCount:     st.batchNo,
		AckedSignalSeq: st.ackedSignalSeq,
		RecoveryCoords: st.coords,
		ThrottleState:  st.throttleSnapshot(false, ""),
		StepResults:    stepResults,
		Telemetry: map[string]any{
			"tablesDropped": droppedCount,
		},
	}
}
