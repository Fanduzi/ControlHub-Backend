package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
)

// CompileGhostOrphanCleanupPlan validates every selected orphan table strictly
// against ^_(.+)_(gho|ghc|del)$, credential allowedDatabases, and live 3-layer
// scan eligibility, preserving exact case-sensitive (databaseName, tableName)
// identity and rejecting ambiguous case-variant matches.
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
	liveByExact := make(map[string]model.DBGhostOrphanItem, len(liveOrphans))
	liveByFolded := make(map[string][]model.DBGhostOrphanItem, len(liveOrphans))
	for _, it := range liveOrphans {
		exactKey := ghostExactTableKey(it.DatabaseName, it.TableName)
		liveByExact[exactKey] = it
		foldedKey := ghostFoldedTableKey(it.DatabaseName, it.TableName)
		liveByFolded[foldedKey] = append(liveByFolded[foldedKey], it)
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
		exactKey := ghostExactTableKey(dbName, tblName)
		if _, dup := seen[exactKey]; dup {
			return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: duplicate orphan table %s.%s in plan", ErrPlanRejected, dbName, tblName)
		}
		seen[exactKey] = struct{}{}

		live, found := liveByExact[exactKey]
		if !found {
			foldedMatches := liveByFolded[ghostFoldedTableKey(dbName, tblName)]
			if len(foldedMatches) > 1 {
				return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: ambiguous case-variant match for orphan table %s.%s", ErrPlanRejected, dbName, tblName)
			}
			if len(foldedMatches) == 1 {
				return nil, model.SQLExecGhostOrphanCleanupBounds{}, fmt.Errorf("%w: orphan table %s.%s does not match exact live table identity %s.%s", ErrPlanRejected, dbName, tblName, foldedMatches[0].DatabaseName, foldedMatches[0].TableName)
			}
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

// VerifyGhostCleanupPrecheckSQLMatches parses candidateSQL using the MySQL AST
// parser and verifies that it consists strictly of DROP TABLE statements whose
// exact (databaseName, tableName) set matches the compiled cleanup steps.
func VerifyGhostCleanupPrecheckSQLMatches(steps []model.SQLExecPlanStep, defaultDB, candidateSQL string) error {
	trimmed := strings.TrimSpace(candidateSQL)
	if trimmed == "" {
		return fmt.Errorf("%w: precheck SQL is empty", ErrPlanRejected)
	}
	if len(trimmed) > maxExecSQLBytes || strings.ContainsRune(trimmed, 0) {
		return fmt.Errorf("%w: precheck SQL failed size or NUL validation", ErrPlanRejected)
	}
	parser, err := getMySQLParser()
	if err != nil {
		return fmt.Errorf("%w: mysql parser unavailable", ErrPlanRejected)
	}
	pieces, err := parser.SplitStatementToPieces(trimmed)
	if err != nil {
		return fmt.Errorf("%w: failed to split ghost cleanup precheck SQL: %v", ErrPlanRejected, err)
	}

	wantSet := make(map[string]struct{}, len(steps))
	for _, st := range steps {
		wantSet[ghostExactTableKey(st.DatabaseName, st.TableName)] = struct{}{}
	}
	gotSet := make(map[string]struct{}, len(steps))
	for _, piece := range pieces {
		p := strings.TrimSpace(piece)
		if p == "" {
			continue
		}
		cleanedPiece, vErr := preValidateSQLText(model.DBExecEngineMySQL, p)
		if vErr != nil {
			return fmt.Errorf("%w: precheck SQL statement failed validation: %v", ErrPlanRejected, vErr)
		}
		stmt, pErr := parser.Parse(cleanedPiece)
		if pErr != nil || stmt == nil {
			return fmt.Errorf("%w: precheck SQL contains invalid statement", ErrPlanRejected)
		}
		dt, ok := stmt.(*sqlparser.DropTable)
		if !ok || dt == nil || dt.Temp || len(dt.FromTables) == 0 {
			return fmt.Errorf("%w: ghost_orphan_cleanup precheck SQL must contain only DROP TABLE statements", ErrPlanRejected)
		}
		for _, tbl := range dt.FromTables {
			tName := tbl.Name.String()
			if _, _, valid := model.ParseGhostOrphanTableName(tName); !valid {
				return fmt.Errorf("%w: precheck SQL references non-orphan table %q", ErrPlanRejected, tName)
			}
			dName := tbl.Qualifier.String()
			if dName == "" {
				dName = defaultDB
			}
			key := ghostExactTableKey(dName, tName)
			if _, dup := gotSet[key]; dup {
				return fmt.Errorf("%w: duplicate orphan table %s.%s in precheck SQL", ErrPlanRejected, dName, tName)
			}
			gotSet[key] = struct{}{}
		}
	}
	if len(gotSet) != len(wantSet) {
		return fmt.Errorf("%w: precheck SQL orphan table set (%d) does not match ghostOrphanCleanupOptions.tables (%d)", ErrPlanRejected, len(gotSet), len(wantSet))
	}
	for k := range wantSet {
		if _, ok := gotSet[k]; !ok {
			return fmt.Errorf("%w: precheck SQL orphan table set does not match ghostOrphanCleanupOptions.tables", ErrPlanRejected)
		}
	}
	return nil
}

// resolveLiveGhostOrphanExact locates the exact case-sensitive approved orphan
// table in a live scan and refuses any case-only identity drift.
func resolveLiveGhostOrphanExact(scanItems []model.DBGhostOrphanItem, dbName, tblName string) (*model.DBGhostOrphanItem, error) {
	var caseVariant *model.DBGhostOrphanItem
	for j := range scanItems {
		if scanItems[j].DatabaseName == dbName && scanItems[j].TableName == tblName {
			return &scanItems[j], nil
		}
		if strings.EqualFold(scanItems[j].DatabaseName, dbName) && strings.EqualFold(scanItems[j].TableName, tblName) && caseVariant == nil {
			caseVariant = &scanItems[j]
		}
	}
	if caseVariant != nil {
		return nil, fmt.Errorf("live orphan table identity changed from %s.%s to %s.%s", dbName, tblName, caseVariant.DatabaseName, caseVariant.TableName)
	}
	return nil, nil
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

	var preDrainThreshold uint64
	if e != nil {
		if cb.BeforeBatch == nil && e.BeforeBatch != nil {
			cb.BeforeBatch = e.BeforeBatch
		}
		if cb.LagProbeOverride == nil && e.LagProbeOverride != nil {
			cb.LagProbeOverride = e.LagProbeOverride
		}
		preDrainThreshold = e.GhostPreDrainRowThreshold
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

	return e.executeGhostOrphanCleanupOnConn(ctx, conn, steps, bounds, activeGhostExecs, now, cb, st, minCooldown, drainBatch, drainSleep, opTimeout, preDrainThreshold)
}

func (e *Executor) executeGhostOrphanCleanupOnConn(
	ctx context.Context,
	conn *sql.Conn,
	steps []model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	activeGhostExecs []ActiveGhostExecution,
	now time.Time,
	cb BatchedExecCallbacks,
	st *batchedRuntimeState,
	minCooldown int,
	drainBatch uint32,
	drainSleep uint32,
	opTimeout time.Duration,
	preDrainThreshold uint64,
) ExecResult {
	opts := bounds.GhostOrphanCleanupOptions
	currentNow := func() time.Time {
		if cb.Now != nil {
			return cb.Now().UTC()
		}
		return now
	}
	loadActiveGhost := func(lCtx context.Context) ([]ActiveGhostExecution, error) {
		if cb.LoadActiveGhostExecutions != nil {
			return cb.LoadActiveGhostExecutions(lCtx)
		}
		return activeGhostExecs, nil
	}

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
		liveActiveGhost, aErr := loadActiveGhost(ctx)
		if aErr != nil {
			errMsg := "pre-drop active migration check failed: " + sanitizeDriverError(aErr)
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
		scanItems, probeSummary, scanErr := ScanMySQLGhostOrphansDetailedOnConn(ctx, conn, GhostOrphanScanOptions{
			MinCooldownHours:      minCooldown,
			Now:                   currentNow(),
			ActiveGhostExecutions: liveActiveGhost,
			DatabaseFilter:        []string{step.DatabaseName},
			PreDrainRowThreshold:  preDrainThreshold,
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
		if probeSummary.SessionProbeErr != nil || probeSummary.MDLProbeErr != nil {
			errMsg := "pre-drop activity probe failed (session/metadata_locks unavailable); refusing cleanup"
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

		liveItem, idErr := resolveLiveGhostOrphanExact(scanItems, step.DatabaseName, step.TableName)
		if idErr != nil {
			errMsg := "pre-drop safety check refused: " + idErr.Error()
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

		exactTableKey := ghostExactTableKey(liveItem.DatabaseName, liveItem.TableName)
		preDrainCreatedAt := liveItem.CreatedAt
		var preDrainGHCFloor *time.Time
		if hb, ok := probeSummary.GHCHeartbeats[exactTableKey]; ok {
			hbCopy := hb
			preDrainGHCFloor = &hbCopy
		}

		qTbl := quoteMySQLIdent(liveItem.DatabaseName) + "." + quoteMySQLIdent(liveItem.TableName)
		var drainedRows uint64
		var drainBatches uint32

		// Gentle pre-drain for large orphan tables when enabled.
		// Each batch runs inside an explicit transaction so proven pre-commit
		// rollbacks fail cleanly (releasing lock), while ambiguous commit
		// acknowledgements classify as ExecOutcomeUnknown (preserving unknown_held).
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
				tx, txErr := conn.BeginTx(bCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
				if txErr != nil {
					bCancel()
					errMsg := "pre-drain begin tx failed: " + sanitizeDriverError(txErr)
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
				dRes, dErr := tx.ExecContext(bCtx, drainSQL)
				if dErr != nil {
					_ = tx.Rollback()
					bCancel()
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
				aff, affErr := dRes.RowsAffected()
				if affErr != nil {
					_ = tx.Rollback()
					bCancel()
					errMsg := "pre-drain row count read failed: " + sanitizeDriverError(affErr)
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
				if aff <= 0 {
					_ = tx.Rollback()
					bCancel()
					break
				}
				if e != nil && e.BeforeDrainCommit != nil {
					if hookErr := e.BeforeDrainCommit(bCtx, model.DBExecEngineMySQL, liveItem.TableName); hookErr != nil {
						_ = tx.Rollback()
						bCancel()
						if classifyCommitError(hookErr) == ExecOutcomeUnknown {
							errMsg := fmt.Sprintf("pre-drain commit outcome uncertain on %s.%s batch %d (%d rows attempted); manual reconciliation required", liveItem.DatabaseName, liveItem.TableName, drainBatches+1, aff)
							stepResults = append(stepResults, StepExecResult{
								StepOrdinal:  step.Ordinal,
								Status:       model.SQLExecStepUnknown,
								RowsAffected: drainedRows,
								ErrorCode:    model.SQLExecErrCommitAmbiguous,
								ErrorSummary: errMsg,
							})
							res := batchedUnknown(st, uint64(aff), errMsg)
							res.StepResults = stepResults
							res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
							return res
						}
						errMsg := "pre-drain commit failed: " + sanitizeDriverError(hookErr)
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
				}
				if cErr := tx.Commit(); cErr != nil {
					bCancel()
					if classifyCommitError(cErr) == ExecOutcomeUnknown {
						errMsg := fmt.Sprintf("pre-drain commit outcome uncertain on %s.%s batch %d (%s; %d rows attempted); manual reconciliation required", liveItem.DatabaseName, liveItem.TableName, drainBatches+1, sanitizeDriverError(cErr), aff)
						stepResults = append(stepResults, StepExecResult{
							StepOrdinal:  step.Ordinal,
							Status:       model.SQLExecStepUnknown,
							RowsAffected: drainedRows,
							ErrorCode:    model.SQLExecErrCommitAmbiguous,
							ErrorSummary: errMsg,
						})
						res := batchedUnknown(st, uint64(aff), errMsg)
						res.StepResults = stepResults
						res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
						return res
					}
					errMsg := "pre-drain commit failed: " + sanitizeDriverError(cErr)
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
				bCancel()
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

		// P1-05: Immediately BEFORE DROP TABLE, re-check controls/freeze/lease,
		// fresh ControlHub active mysql_ghost executions, live session/MDL/_ghc
		// heartbeats, and unchanged object identity (ignoring only our own
		// pre-drain UPDATE_TIME bump on the drained table).
		if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			stopRes.RecoveryCoords = st.coords
			stopRes.StepResults = stepResults
			return stopRes
		}
		if drainBatches > 0 {
			postActiveGhost, paErr := loadActiveGhost(ctx)
			if paErr != nil {
				errMsg := "post-drain pre-drop active migration check failed: " + sanitizeDriverError(paErr)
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
			postItems, postProbes, postErr := ScanMySQLGhostOrphansDetailedOnConn(ctx, conn, GhostOrphanScanOptions{
				MinCooldownHours:          minCooldown,
				Now:                       currentNow(),
				ActiveGhostExecutions:     postActiveGhost,
				DatabaseFilter:            []string{step.DatabaseName},
				PreDrainRowThreshold:      preDrainThreshold,
				IgnoreOwnCooldownForTable: exactTableKey,
				PreDrainGHCHeartbeatFloor: preDrainGHCFloor,
			})
			if postErr != nil || postProbes.SessionProbeErr != nil || postProbes.MDLProbeErr != nil {
				errMsg := "post-drain pre-drop activity probe failed; refusing DROP TABLE"
				if postErr != nil {
					errMsg = "post-drain pre-drop safety re-scan failed: " + sanitizeDriverError(postErr)
				}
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
			postItem, postIDErr := resolveLiveGhostOrphanExact(postItems, step.DatabaseName, step.TableName)
			if postIDErr != nil {
				errMsg := "post-drain pre-drop safety check refused: " + postIDErr.Error()
				stepResults = append(stepResults, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					RowsAffected: drainedRows,
					ErrorCode:    model.SQLExecErrPlanMismatch,
					ErrorSummary: errMsg,
				})
				res := batchedFailure(st, model.SQLExecErrPlanMismatch, errMsg)
				res.StepResults = stepResults
				res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return res
			}
			if postItem == nil {
				sr := StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepSucceeded,
					RowsMatched:  drainedRows,
					RowsAffected: drainedRows,
					Telemetry: map[string]any{
						"alreadyDropped": true,
						"drainedRows":    drainedRows,
						"drainBatches":   drainBatches,
					},
				}
				stepResults = append(stepResults, sr)
				if cb.UpdateStep != nil {
					_ = cb.UpdateStep(ctx, StepStatusUpdate{
						StepOrdinal:  step.Ordinal,
						Status:       model.SQLExecStepSucceeded,
						RowsMatched:  drainedRows,
						RowsAffected: drainedRows,
						Telemetry:    sr.Telemetry,
					})
				}
				continue
			}
			if !sameGhostTimestamp(preDrainCreatedAt, postItem.CreatedAt) {
				errMsg := fmt.Sprintf("post-drain pre-drop safety check refused %s.%s (table CREATE_TIME changed during drain)", postItem.DatabaseName, postItem.TableName)
				stepResults = append(stepResults, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					RowsAffected: drainedRows,
					ErrorCode:    model.SQLExecErrPlanMismatch,
					ErrorSummary: errMsg,
				})
				res := batchedFailure(st, model.SQLExecErrPlanMismatch, errMsg)
				res.StepResults = stepResults
				res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return res
			}
			if !postItem.EligibleForCleanup {
				reason := "ineligible"
				if postItem.IneligibleReason != nil {
					reason = *postItem.IneligibleReason
				}
				errMsg := fmt.Sprintf("post-drain pre-drop safety check refused %s.%s (%s)", postItem.DatabaseName, postItem.TableName, reason)
				stepResults = append(stepResults, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					RowsAffected: drainedRows,
					ErrorCode:    model.SQLExecErrPlanMismatch,
					ErrorSummary: errMsg,
				})
				res := batchedFailure(st, model.SQLExecErrPlanMismatch, errMsg)
				res.StepResults = stepResults
				res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return res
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
					errMsg := fmt.Sprintf("drop table outcome uncertain for %s.%s; manual reconciliation required", liveItem.DatabaseName, liveItem.TableName)
					stepResults = append(stepResults, StepExecResult{
						StepOrdinal:  step.Ordinal,
						Status:       model.SQLExecStepUnknown,
						RowsAffected: drainedRows,
						ErrorCode:    model.SQLExecErrCommitAmbiguous,
						ErrorSummary: errMsg,
					})
					res := batchedUnknown(st, drainedRows, errMsg)
					res.StepResults = stepResults
					res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
					return res
				}
				errMsg := sanitizeDriverError(hookErr)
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
		}
		if _, err := conn.ExecContext(dropCtx, fmt.Sprintf("DROP TABLE IF EXISTS %s", qTbl)); err != nil {
			dropCancel()
			if classifyCommitError(err) == ExecOutcomeUnknown {
				errMsg := fmt.Sprintf("drop table outcome uncertain for %s.%s (%s); manual reconciliation required", liveItem.DatabaseName, liveItem.TableName, sanitizeDriverError(err))
				stepResults = append(stepResults, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepUnknown,
					RowsAffected: drainedRows,
					ErrorCode:    model.SQLExecErrCommitAmbiguous,
					ErrorSummary: errMsg,
				})
				res := batchedUnknown(st, drainedRows, errMsg)
				res.StepResults = stepResults
				res.RecoveryCoords = enrichMySQLPostExecCoords(conn, ident, st.coords)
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

func sameGhostTimestamp(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UTC().Equal(b.UTC())
}
