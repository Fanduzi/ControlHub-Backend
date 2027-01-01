package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

type archiveAIMDState struct {
	batchedRuntimeState
	minBatchSize       uint32
	maxBatchSize       uint32
	targetLatencyMs    uint32
	maxThreadsRunning  uint32
	baseSleepMs        uint32
	rowsArchived       uint64
	rowsDeleted        uint64
	estimatedTotalRows uint64
	lastBatchDurMs     *int64
	lastThreadsRunning *int64
	lastAIMDAction     string
	startedAt          time.Time
}

func newArchiveAIMDState(bounds model.SQLExecPlanBounds, step model.SQLExecPlanStep, resume BatchedExecResumeState) *archiveAIMDState {
	minB := uint32(model.DefaultArchiveMinBatchSize)
	maxB := uint32(model.DefaultArchiveMaxBatchSize)
	targetLat := uint32(model.DefaultArchiveTargetLatency)
	maxThreads := uint32(model.DefaultArchiveMaxThreads)
	estTotal := step.EstimatedRows
	if bounds.ArchiveOptions != nil {
		if bounds.ArchiveOptions.MinBatchSize >= model.MinArchiveMinBatchSize {
			minB = bounds.ArchiveOptions.MinBatchSize
		}
		if bounds.ArchiveOptions.MaxBatchSize >= minB {
			maxB = bounds.ArchiveOptions.MaxBatchSize
		}
		if bounds.ArchiveOptions.TargetBatchLatencyMs >= model.MinArchiveTargetLatencyMs {
			targetLat = bounds.ArchiveOptions.TargetBatchLatencyMs
		}
		if bounds.ArchiveOptions.MaxThreadsRunning >= model.MinArchiveMaxThreadsRunning {
			maxThreads = bounds.ArchiveOptions.MaxThreadsRunning
		}
		if bounds.ArchiveOptions.EstimatedRows > 0 {
			estTotal = bounds.ArchiveOptions.EstimatedRows
		}
	}

	curBatch := bounds.BatchSize
	if curBatch < minB || curBatch > maxB {
		curBatch = minB
		if 500 >= minB && 500 <= maxB {
			curBatch = 500
		}
	}
	if resume.HasThrottleState && resume.BatchSize >= minB && resume.BatchSize <= maxB {
		curBatch = resume.BatchSize
	}
	baseSleep := bounds.SleepMs
	if baseSleep == 0 {
		baseSleep = 50
	}
	curSleep := baseSleep
	if resume.HasThrottleState && resume.SleepMs <= model.MaxSQLExecSleepMs {
		curSleep = resume.SleepMs
	}
	curMaxLag := bounds.MaxLagMs
	if resume.HasThrottleState && resume.MaxLagMs <= model.MaxSQLExecMaxLagMs {
		if bounds.LagCheckMode != model.SQLExecLagCheckRequired || resume.MaxLagMs > 0 {
			curMaxLag = resume.MaxLagMs
		}
	}

	rowsDeleted := resume.RowsAffected
	var rowsArchived uint64
	if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
		rowsArchived = resume.RowsAffected
	}

	return &archiveAIMDState{
		batchedRuntimeState: batchedRuntimeState{
			batchNo:       resume.StartBatch,
			totalMatched:  resume.RowsMatched,
			totalAffected: resume.RowsAffected,
			hasCursor:     resume.HasCursor,
			lastCursorPK:  strings.TrimSpace(resume.LastCursorPK),
			curBatchSize:  curBatch,
			curSleepMs:    curSleep,
			curMaxLagMs:   curMaxLag,
			coords:        resume.RecoveryCoords,
		},
		minBatchSize:       minB,
		maxBatchSize:       maxB,
		targetLatencyMs:    targetLat,
		maxThreadsRunning:  maxThreads,
		baseSleepMs:        baseSleep,
		rowsArchived:       rowsArchived,
		rowsDeleted:        rowsDeleted,
		estimatedTotalRows: estTotal,
		lastAIMDAction:     model.AIMDActionHold,
		startedAt:          time.Now(),
	}
}

func (st *archiveAIMDState) throttleSnapshot(throttled bool, reason string) *model.SQLExecThrottleState {
	maxThreads := st.maxThreadsRunning
	archived := st.rowsArchived
	deleted := st.rowsDeleted
	est := st.estimatedTotalRows
	var eta *int64
	if est > deleted && deleted > 0 {
		elapsed := time.Since(st.startedAt).Seconds()
		if elapsed > 0.05 {
			rate := float64(deleted) / elapsed
			if rate > 0 {
				sec := int64(math.Round(float64(est-deleted) / rate))
				if sec < 0 {
					sec = 0
				}
				eta = &sec
			}
		}
	}
	return &model.SQLExecThrottleState{
		BatchNo:            st.batchNo,
		RowsProcessed:      st.totalAffected,
		BatchSize:          st.curBatchSize,
		SleepMs:            st.curSleepMs,
		MaxLagMs:           st.curMaxLagMs,
		ObservedLagMs:      st.observedLagMs,
		Throttled:          throttled,
		ThrottleReason:     reason,
		UpdatedAtUTC:       nowUTCISO(),
		BatchDurationMs:    st.lastBatchDurMs,
		ThreadsRunning:     st.lastThreadsRunning,
		MaxThreadsRunning:  &maxThreads,
		AIMDAction:         st.lastAIMDAction,
		RowsArchived:       &archived,
		RowsDeleted:        &deleted,
		EstimatedTotalRows: &est,
		ETASeconds:         eta,
	}
}

func (st *archiveAIMDState) progressPercent(maxRows uint32) float64 {
	denom := st.estimatedTotalRows
	if denom == 0 && maxRows > 0 {
		denom = uint64(maxRows)
	}
	if denom == 0 {
		return 0
	}
	pct := (float64(st.totalAffected) / float64(denom)) * 99.0
	if pct > 99.0 {
		pct = 99.0
	}
	if pct < 0 {
		pct = 0
	}
	return pct
}

// adaptAIMD adjusts curBatchSize and curSleepMs using Additive Increase /
// Multiplicative Decrease based on observed replica lag, active thread count,
// and batch commit latency.
func (st *archiveAIMDState) adaptAIMD(batchDurMs int64, threadsRunning *int64) (throttled bool, reason string) {
	durCopy := batchDurMs
	st.lastBatchDurMs = &durCopy
	st.lastThreadsRunning = threadsRunning

	overloadReason := ""
	if st.observedLagMs != nil && st.curMaxLagMs > 0 && *st.observedLagMs >= (int64(st.curMaxLagMs)*80)/100 {
		overloadReason = model.ThrottleReasonReplicaLag
	} else if threadsRunning != nil && st.maxThreadsRunning > 0 && *threadsRunning >= int64(st.maxThreadsRunning) {
		overloadReason = model.ThrottleReasonThreadsRunning
	} else if st.targetLatencyMs > 0 && batchDurMs > int64(st.targetLatencyMs) {
		overloadReason = model.ThrottleReasonBatchLatency
	}

	if overloadReason != "" {
		nextBatch := st.curBatchSize / 2
		if nextBatch < st.minBatchSize {
			nextBatch = st.minBatchSize
		}
		st.curBatchSize = nextBatch
		nextSleep := st.curSleepMs * 2
		if nextSleep < 100 {
			nextSleep = 100
		}
		if nextSleep > model.MaxSQLExecSleepMs {
			nextSleep = model.MaxSQLExecSleepMs
		}
		st.curSleepMs = nextSleep
		st.lastAIMDAction = model.AIMDActionDecrease
		return true, overloadReason
	}

	// Healthy fast batch: additive increase toward maxBatchSize and decay sleep toward baseSleepMs.
	if st.curBatchSize < st.maxBatchSize {
		step := st.minBatchSize / 2
		if step < 25 {
			step = 25
		}
		nextBatch := st.curBatchSize + step
		if nextBatch > st.maxBatchSize {
			nextBatch = st.maxBatchSize
		}
		st.curBatchSize = nextBatch
		if st.curSleepMs > st.baseSleepMs {
			dec := st.curSleepMs / 2
			if dec < st.baseSleepMs {
				dec = st.baseSleepMs
			}
			st.curSleepMs = dec
		}
		st.lastAIMDAction = model.AIMDActionIncrease
		return false, model.ThrottleReasonHealthyRecovery
	}

	if st.curSleepMs > st.baseSleepMs {
		dec := st.curSleepMs / 2
		if dec < st.baseSleepMs {
			dec = st.baseSleepMs
		}
		st.curSleepMs = dec
	}
	st.lastAIMDAction = model.AIMDActionHold
	return false, ""
}

// ExecuteThrottledArchive runs a compiled throttled_archive plan across
// MySQL, TiDB, or PostgreSQL using an ascending PK cursor, atomic per-batch
// copy_then_delete or purge transactions, live replica-lag + Threads_running +
// latency AIMD throttling, and zero PII/row-value logging.
func (e *Executor) ExecuteThrottledArchive(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	resume BatchedExecResumeState,
	cb BatchedExecCallbacks,
) ExecResult {
	if step.Kind != model.SQLExecModeThrottledArchive ||
		!strings.Contains(step.LockSelectSQL, cursorPredicatePlaceholder) ||
		!strings.Contains(step.LockSelectSQL, batchSizePlaceholder) ||
		!strings.Contains(step.ApplySQLTemplate, pkListPlaceholder) {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled throttled_archive step is malformed",
		}
	}
	if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
		isPG := strings.EqualFold(engine, model.DBExecEnginePostgreSQL)
		if !strings.Contains(step.CopySQLTemplate, pkListPlaceholder) {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "compiled copy_then_delete archive step is missing copy template",
			}
		}
		if _, strictOK := extractArchiveCopyColumnsFromTemplate(step.CopySQLTemplate, isPG); !strictOK {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "compiled copy_then_delete archive template must use strict INSERT without conflict skipping",
			}
		}
	}
	if resume.HasCursor {
		if err := validateIntegerCursor(resume.LastCursorPK, step.PKType); err != nil {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "persisted archive PK cursor is invalid",
			}
		}
	}

	stmtTimeoutSec := bounds.StatementTimeoutSec
	if stmtTimeoutSec == 0 {
		stmtTimeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	if stmtTimeoutSec > model.MaxSQLExecStmtTimeoutSec {
		stmtTimeoutSec = model.MaxSQLExecStmtTimeoutSec
	}
	perBatchTimeout := time.Duration(stmtTimeoutSec) * time.Second
	st := newArchiveAIMDState(bounds, step, resume)

	if e != nil {
		if cb.BeforeBatch == nil && e.BeforeBatch != nil {
			cb.BeforeBatch = e.BeforeBatch
		}
		if cb.LagProbeOverride == nil && e.LagProbeOverride != nil {
			cb.LagProbeOverride = e.LagProbeOverride
		}
		if cb.ThreadsProbeOverride == nil && e.ThreadsProbeOverride != nil {
			cb.ThreadsProbeOverride = e.ThreadsProbeOverride
		}
	}

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return e.executeMySQLArchive(ctx, engine, rawDSN, policy, pin, step, bounds, st, perBatchTimeout, cb)
	case model.DBExecEnginePostgreSQL:
		return e.executePGArchive(ctx, rawDSN, policy, pin, step, bounds, st, perBatchTimeout, cb)
	default:
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "unsupported execution engine for throttled_archive",
		}
	}
}

func (e *Executor) executeMySQLArchive(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	st *archiveAIMDState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	db, err := openDedicatedMySQLDB(ctx, rawDSN, step.DatabaseName, policy, &pin, perBatchTimeout)
	if err != nil {
		return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer conn.Close()

	return e.executeMySQLArchiveOnConn(ctx, conn, engine, step, bounds, st, perBatchTimeout, cb)
}

func (e *Executor) executeMySQLArchiveOnConn(
	ctx context.Context,
	conn *sql.Conn,
	engine string,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	st *archiveAIMDState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	lockWaitSec := clampLockWaitSec(perBatchTimeout, 30)
	if !strings.EqualFold(engine, model.DBExecEngineTiDB) {
		_, _ = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", lockWaitSec))
	}

	// Pre-mutation live drift check on source table (and archive target table).
	liveMeta, metaErr := inspectMySQLTableSafetyOn(ctx, conn, engine, step.DatabaseName, step.TableName)
	if metaErr != nil {
		return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(metaErr))
	}
	if driftErr := verifyPreMutationTableDrift(engine, step, liveMeta); driftErr != nil {
		return archiveFailure(st, model.SQLExecErrPlanMismatch, "archive source table metadata drifted after compilation: "+sanitizeBoundedText(driftErr.Error(), 300))
	}
	if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
		dstMeta, dErr := inspectMySQLTableSafetyOn(ctx, conn, engine, step.DatabaseName, step.ArchiveTargetTable)
		if dErr != nil {
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(dErr))
		}
		if !dstMeta.Exists || !dstMeta.IsBaseTable || !strings.EqualFold(dstMeta.StorageEngine, "InnoDB") {
			return archiveFailure(st, model.SQLExecErrPlanMismatch, "archive target table is missing or no longer InnoDB base table")
		}
		if err := verifyLiveArchiveCopyProjection(liveMeta, dstMeta, step.CopySQLTemplate, false); err != nil {
			return archiveFailure(st, model.SQLExecErrPlanMismatch, sanitizeBoundedText(err.Error(), 300))
		}
	}

	ident := ParseServerIdentity(engine, liveMeta.EngineVersion, liveMeta.VersionComment)
	if st.coords == nil {
		st.coords = captureMySQLPreExecCoords(ctx, conn, ident, step.DatabaseName, step.TableName)
		reportArchiveProgress(ctx, cb, st, bounds, false, "")
	}
	gtidTracker := newMySQLSessionGTIDTracker(ctx, conn, ident)

	lagProbe := func(pCtx context.Context) (ReplicaLagProbe, error) {
		if cb.LagProbeOverride != nil {
			return cb.LagProbeOverride(pCtx)
		}
		return probeMySQLReplicaLag(pCtx, conn, ident)
	}
	threadsProbe := func(pCtx context.Context) (*int64, error) {
		if cb.ThreadsProbeOverride != nil {
			v, ok, err := cb.ThreadsProbeOverride(pCtx)
			if err != nil || !ok {
				return nil, err
			}
			return &v, nil
		}
		return probeMySQLThreadsRunning(pCtx, conn)
	}

	for {
		if stopRes, stop := checkArchiveControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			stopRes.RecoveryCoords = st.coords
			return stopRes
		}

		if holdRes, stopped := waitArchiveLagGate(ctx, lagProbe, cb, st, bounds); stopped {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			holdRes.RecoveryCoords = st.coords
			return holdRes
		}

		if cb.BeforeBatch != nil {
			if hookErr := cb.BeforeBatch(ctx, st.batchNo+1); hookErr != nil {
				st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		remaining := uint64(0)
		if bounds.MaxAffectedRows > 0 {
			if uint64(bounds.MaxAffectedRows) > st.totalMatched {
				remaining = uint64(bounds.MaxAffectedRows) - st.totalMatched
			}
		}
		fetchLimit := uint64(st.curBatchSize)
		if bounds.MaxAffectedRows > 0 {
			if remaining == 0 {
				fetchLimit = 1
			} else if fetchLimit > remaining+1 {
				fetchLimit = remaining + 1
			}
		}

		lockSQL := renderBatchedLockSQL(step, quoteMySQLIdent, st.hasCursor, st.lastCursorPK, fetchLimit)
		gtidTracker.PrepareBeforeTx(ctx, conn)

		batchStart := time.Now()
		batchCtx, batchCancel := context.WithTimeout(ctx, perBatchTimeout)
		tx, err := conn.BeginTx(batchCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		pks, err := scanLockedMySQLPKs(batchCtx, tx, lockSQL, step.PKType)
		if err != nil {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if len(pks) == 0 {
			_ = tx.Rollback()
			batchCancel()
			break
		}
		if bounds.MaxAffectedRows > 0 && uint64(len(pks)) > remaining {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf(
				"archive matched rows exceeded plan maxAffectedRows (%d) after %d archived/deleted rows across %d batch(es)",
				bounds.MaxAffectedRows, st.rowsDeleted, st.batchNo,
			))
		}

		var batchArchived, batchDeleted uint64
		var applyErr error
		for start := 0; start < len(pks); start += maxPKInClauseChunk {
			end := min(start+maxPKInClauseChunk, len(pks))
			chunkPKs := pks[start:end]
			expectedChunk := int64(len(chunkPKs))
			pkList := strings.Join(chunkPKs, ", ")

			if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
				copySQL := strings.Replace(step.CopySQLTemplate, pkListPlaceholder, pkList, 1)
				cRes, cErr := tx.ExecContext(batchCtx, copySQL)
				if cErr != nil {
					applyErr = cErr
					break
				}
				aff, rErr := cRes.RowsAffected()
				if rErr != nil {
					applyErr = fmt.Errorf("indeterminate archive insert row count: %w", rErr)
					break
				}
				if aff != expectedChunk {
					applyErr = fmt.Errorf("archive copy row count mismatch: inserted %d rows, expected %d locked rows", aff, expectedChunk)
					break
				}
				batchArchived += uint64(aff)
			}

			delSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, pkList, 1)
			dRes, dErr := tx.ExecContext(batchCtx, delSQL)
			if dErr != nil {
				applyErr = dErr
				break
			}
			aff, rErr := dRes.RowsAffected()
			if rErr != nil {
				applyErr = fmt.Errorf("indeterminate archive delete row count: %w", rErr)
				break
			}
			if aff != expectedChunk {
				applyErr = fmt.Errorf("archive delete row count mismatch: deleted %d rows, expected %d locked rows", aff, expectedChunk)
				break
			}
			batchDeleted += uint64(aff)
		}
		if applyErr != nil {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(applyErr))
		}
		if step.ArchiveAction == model.ArchiveActionCopyThenDelete && batchArchived != uint64(len(pks)) {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, fmt.Sprintf("archive batch copied rows (%d) did not equal locked PK count (%d); rolled back", batchArchived, len(pks)))
		}
		if batchDeleted != uint64(len(pks)) {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, fmt.Sprintf("archive batch deleted rows (%d) did not equal locked PK count (%d); rolled back", batchDeleted, len(pks)))
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(batchCtx, engine, step.TableName); hookErr != nil {
				_ = tx.Rollback()
				batchCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return archiveUnknown(st, batchDeleted, fmt.Sprintf("archive commit reply lost or timed out on batch %d (%d rows attempted); manual reconciliation required", st.batchNo+1, batchDeleted))
				}
				return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		if cErr := tx.Commit(); cErr != nil {
			batchCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return archiveUnknown(st, batchDeleted, fmt.Sprintf("archive commit outcome uncertain on batch %d (%s; %d rows attempted); manual reconciliation required", st.batchNo+1, sanitizeDriverError(cErr), batchDeleted))
			}
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(cErr))
		}
		batchCancel()

		batchDurMs := time.Since(batchStart).Milliseconds()
		gtidTracker.RecordCommittedTx(conn, st.coords, batchDeleted)
		st.batchNo++
		st.totalMatched += uint64(len(pks))
		st.totalAffected += batchDeleted
		st.rowsArchived += batchArchived
		st.rowsDeleted += batchDeleted
		st.hasCursor = true
		st.lastCursorPK = pks[len(pks)-1]

		threadsVal, _ := threadsProbe(ctx)
		if probe, pErr := lagProbe(ctx); pErr == nil && probe.HasReplica && probe.Measured {
			v := probe.LagMs
			st.observedLagMs = &v
		}
		throttled, reason := st.adaptAIMD(batchDurMs, threadsVal)
		reportArchiveProgress(ctx, cb, st, bounds, throttled, reason)

		if uint64(len(pks)) < fetchLimit {
			break
		}
		if st.curSleepMs > 0 {
			if !sleepInterruptible(ctx, time.Duration(st.curSleepMs)*time.Millisecond) {
				st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled during archive inter-batch sleep")
			}
		}
	}

	st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		BatchCount:     st.batchNo,
		AckedSignalSeq: st.ackedSignalSeq,
		HasCursor:      st.hasCursor,
		LastCursorPK:   st.lastCursorPK,
		RecoveryCoords: st.coords,
		ThrottleState:  st.throttleSnapshot(false, ""),
		Telemetry: map[string]any{
			"archiveAction": st.archiveActionTelemetry(step),
			"rowsArchived":  st.rowsArchived,
			"rowsDeleted":   st.rowsDeleted,
		},
	}
}

func (e *Executor) executePGArchive(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	st *archiveAIMDState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	conn, err := openDedicatedPGConn(ctx, rawDSN, step.DatabaseName, policy, &pin, perBatchTimeout)
	if err != nil {
		return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer conn.Close(context.Background())

	liveMeta, metaErr := inspectPGTableSafetyOn(ctx, conn, step.DatabaseName, step.SchemaName, step.TableName)
	if metaErr != nil {
		return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(metaErr))
	}
	if driftErr := verifyPreMutationTableDrift(model.DBExecEnginePostgreSQL, step, liveMeta); driftErr != nil {
		return archiveFailure(st, model.SQLExecErrPlanMismatch, "archive source table metadata drifted after compilation: "+sanitizeBoundedText(driftErr.Error(), 300))
	}
	if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
		dstMeta, dErr := inspectPGTableSafetyOn(ctx, conn, step.DatabaseName, step.SchemaName, step.ArchiveTargetTable)
		if dErr != nil {
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(dErr))
		}
		if !dstMeta.Exists || !dstMeta.IsBaseTable || dstMeta.StorageEngine != "permanent" {
			return archiveFailure(st, model.SQLExecErrPlanMismatch, "archive target table is missing or no longer a permanent base table")
		}
		if err := verifyLiveArchiveCopyProjection(liveMeta, dstMeta, step.CopySQLTemplate, true); err != nil {
			return archiveFailure(st, model.SQLExecErrPlanMismatch, sanitizeBoundedText(err.Error(), 300))
		}
	}

	if st.coords == nil {
		st.coords = capturePGPreExecCoords(ctx, conn)
		reportArchiveProgress(ctx, cb, st, bounds, false, "")
	}

	lagProbe := func(pCtx context.Context) (ReplicaLagProbe, error) {
		if cb.LagProbeOverride != nil {
			return cb.LagProbeOverride(pCtx)
		}
		return probePGReplicaLag(pCtx, conn)
	}
	threadsProbe := func(pCtx context.Context) (*int64, error) {
		if cb.ThreadsProbeOverride != nil {
			v, ok, err := cb.ThreadsProbeOverride(pCtx)
			if err != nil || !ok {
				return nil, err
			}
			return &v, nil
		}
		return probePGActiveBackends(pCtx, conn)
	}

	for {
		if stopRes, stop := checkArchiveControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			stopRes.RecoveryCoords = st.coords
			return stopRes
		}

		if holdRes, stopped := waitArchiveLagGate(ctx, lagProbe, cb, st, bounds); stopped {
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			holdRes.RecoveryCoords = st.coords
			return holdRes
		}

		if cb.BeforeBatch != nil {
			if hookErr := cb.BeforeBatch(ctx, st.batchNo+1); hookErr != nil {
				st.coords = enrichPGPostExecCoords(conn, st.coords)
				return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		remaining := uint64(0)
		if bounds.MaxAffectedRows > 0 && uint64(bounds.MaxAffectedRows) > st.totalMatched {
			remaining = uint64(bounds.MaxAffectedRows) - st.totalMatched
		}
		fetchLimit := uint64(st.curBatchSize)
		if bounds.MaxAffectedRows > 0 {
			if remaining == 0 {
				fetchLimit = 1
			} else if fetchLimit > remaining+1 {
				fetchLimit = remaining + 1
			}
		}

		lockSQL := renderBatchedLockSQL(step, quotePGIdent, st.hasCursor, st.lastCursorPK, fetchLimit)

		batchStart := time.Now()
		batchCtx, batchCancel := context.WithTimeout(ctx, perBatchTimeout)
		tx, err := conn.BeginTx(batchCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		stmtMs := max(perBatchTimeout.Milliseconds(), 1000)
		lockMs := min(stmtMs, 30000)
		if _, err := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", stmtMs)); err != nil {
			rollbackPGTx(tx)
			batchCancel()
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if _, err := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMs)); err != nil {
			rollbackPGTx(tx)
			batchCancel()
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		pks, err := scanLockedPGPKs(batchCtx, tx, lockSQL)
		if err != nil {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if len(pks) == 0 {
			rollbackPGTx(tx)
			batchCancel()
			break
		}
		if bounds.MaxAffectedRows > 0 && uint64(len(pks)) > remaining {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf(
				"archive matched rows exceeded plan maxAffectedRows (%d) after %d archived/deleted rows across %d batch(es)",
				bounds.MaxAffectedRows, st.rowsDeleted, st.batchNo,
			))
		}

		var batchArchived, batchDeleted uint64
		var applyErr error
		for start := 0; start < len(pks); start += maxPKInClauseChunk {
			end := min(start+maxPKInClauseChunk, len(pks))
			chunkPKs := pks[start:end]
			expectedChunk := int64(len(chunkPKs))
			pkList := strings.Join(chunkPKs, ", ")

			if step.ArchiveAction == model.ArchiveActionCopyThenDelete {
				copySQL := strings.Replace(step.CopySQLTemplate, pkListPlaceholder, pkList, 1)
				cTag, cErr := tx.Exec(batchCtx, copySQL)
				if cErr != nil {
					applyErr = cErr
					break
				}
				aff := cTag.RowsAffected()
				if aff != expectedChunk {
					applyErr = fmt.Errorf("archive copy row count mismatch: inserted %d rows, expected %d locked rows", aff, expectedChunk)
					break
				}
				batchArchived += uint64(aff)
			}

			delSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, pkList, 1)
			dTag, dErr := tx.Exec(batchCtx, delSQL)
			if dErr != nil {
				applyErr = dErr
				break
			}
			aff := dTag.RowsAffected()
			if aff != expectedChunk {
				applyErr = fmt.Errorf("archive delete row count mismatch: deleted %d rows, expected %d locked rows", aff, expectedChunk)
				break
			}
			batchDeleted += uint64(aff)
		}
		if applyErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(applyErr))
		}
		if step.ArchiveAction == model.ArchiveActionCopyThenDelete && batchArchived != uint64(len(pks)) {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, fmt.Sprintf("archive batch copied rows (%d) did not equal locked PK count (%d); rolled back", batchArchived, len(pks)))
		}
		if batchDeleted != uint64(len(pks)) {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, fmt.Sprintf("archive batch deleted rows (%d) did not equal locked PK count (%d); rolled back", batchDeleted, len(pks)))
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(batchCtx, model.DBExecEnginePostgreSQL, step.TableName); hookErr != nil {
				rollbackPGTx(tx)
				batchCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return archiveUnknown(st, batchDeleted, fmt.Sprintf("archive commit reply lost or timed out on batch %d (%d rows attempted); manual reconciliation required", st.batchNo+1, batchDeleted))
				}
				return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		if cErr := tx.Commit(batchCtx); cErr != nil {
			batchCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return archiveUnknown(st, batchDeleted, fmt.Sprintf("archive commit outcome uncertain on batch %d (%s; %d rows attempted); manual reconciliation required", st.batchNo+1, sanitizeDriverError(cErr), batchDeleted))
			}
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return archiveFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(cErr))
		}
		batchCancel()

		batchDurMs := time.Since(batchStart).Milliseconds()
		st.batchNo++
		st.totalMatched += uint64(len(pks))
		st.totalAffected += batchDeleted
		st.rowsArchived += batchArchived
		st.rowsDeleted += batchDeleted
		st.hasCursor = true
		st.lastCursorPK = pks[len(pks)-1]

		threadsVal, _ := threadsProbe(ctx)
		if probe, pErr := lagProbe(ctx); pErr == nil && probe.HasReplica && probe.Measured {
			v := probe.LagMs
			st.observedLagMs = &v
		}
		throttled, reason := st.adaptAIMD(batchDurMs, threadsVal)
		reportArchiveProgress(ctx, cb, st, bounds, throttled, reason)

		if uint64(len(pks)) < fetchLimit {
			break
		}
		if st.curSleepMs > 0 {
			if !sleepInterruptible(ctx, time.Duration(st.curSleepMs)*time.Millisecond) {
				st.coords = enrichPGPostExecCoords(conn, st.coords)
				return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled during archive inter-batch sleep")
			}
		}
	}

	st.coords = enrichPGPostExecCoords(conn, st.coords)
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		BatchCount:     st.batchNo,
		AckedSignalSeq: st.ackedSignalSeq,
		HasCursor:      st.hasCursor,
		LastCursorPK:   st.lastCursorPK,
		RecoveryCoords: st.coords,
		ThrottleState:  st.throttleSnapshot(false, ""),
		Telemetry: map[string]any{
			"archiveAction": st.archiveActionTelemetry(step),
			"rowsArchived":  st.rowsArchived,
			"rowsDeleted":   st.rowsDeleted,
		},
	}
}

func (st *archiveAIMDState) archiveActionTelemetry(step model.SQLExecPlanStep) string {
	if step.ArchiveAction != "" {
		return step.ArchiveAction
	}
	return model.ArchiveActionPurge
}

func checkArchiveControlAndFreeze(
	ctx context.Context,
	cb BatchedExecCallbacks,
	st *archiveAIMDState,
	bounds model.SQLExecPlanBounds,
) (ExecResult, bool) {
	if ctx.Err() != nil {
		return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution lease expired or worker stopped between archive batches"), true
	}
	if cb.PollControl == nil {
		return ExecResult{}, false
	}
	snap, err := pollControlWithBoundedRetry(ctx, cb.PollControl)
	if err != nil {
		if ctx.Err() != nil {
			return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution lease lost while polling control signals"), true
		}
		return ExecResult{
			Outcome:        ExecOutcomePaused,
			RowsMatched:    st.totalMatched,
			RowsAffected:   st.totalAffected,
			BatchCount:     st.batchNo,
			AckedSignalSeq: st.ackedSignalSeq,
			HasCursor:      st.hasCursor,
			LastCursorPK:   st.lastCursorPK,
			RecoveryCoords: st.coords,
			ThrottleState:  st.throttleSnapshot(true, "control_plane_poll_failed"),
			ErrorCode:      model.SQLExecErrTargetError,
			ErrorSummary:   fmt.Sprintf("paused before archive batch %d because control-plane freeze/signal verification failed", st.batchNo+1),
		}, true
	}
	if snap.LeaseLost {
		return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution lease lost between archive batches"), true
	}
	if snap.SignalSeq > st.ackedSignalSeq {
		switch snap.ControlSignal {
		case model.SQLExecSignalThrottleUpdate:
			if snap.BatchSize != nil {
				b := *snap.BatchSize
				if b < st.minBatchSize {
					b = st.minBatchSize
				}
				if b > st.maxBatchSize {
					b = st.maxBatchSize
				}
				st.curBatchSize = b
			}
			if snap.SleepMs != nil && *snap.SleepMs <= model.MaxSQLExecSleepMs {
				st.curSleepMs = *snap.SleepMs
			}
			if snap.MaxLagMs != nil && *snap.MaxLagMs <= model.MaxSQLExecMaxLagMs {
				if bounds.LagCheckMode != model.SQLExecLagCheckRequired || *snap.MaxLagMs > 0 {
					st.curMaxLagMs = *snap.MaxLagMs
				}
			}
			st.ackedSignalSeq = snap.SignalSeq
			st.lastAIMDAction = model.AIMDActionHold
			reportArchiveProgress(ctx, cb, st, bounds, false, model.ThrottleReasonManualOverride)
		case model.SQLExecSignalCancel:
			st.ackedSignalSeq = snap.SignalSeq
			return ExecResult{
				Outcome:        ExecOutcomeCancelled,
				RowsMatched:    st.totalMatched,
				RowsAffected:   st.totalAffected,
				BatchCount:     st.batchNo,
				AckedSignalSeq: st.ackedSignalSeq,
				HasCursor:      st.hasCursor,
				LastCursorPK:   st.lastCursorPK,
				RecoveryCoords: st.coords,
				ThrottleState:  st.throttleSnapshot(false, "cancelled_by_operator"),
				ErrorSummary:   fmt.Sprintf("cancelled by operator after %d archived/deleted rows across %d batch(es)", st.rowsDeleted, st.batchNo),
			}, true
		case model.SQLExecSignalPause:
			st.ackedSignalSeq = snap.SignalSeq
			return ExecResult{
				Outcome:        ExecOutcomePaused,
				RowsMatched:    st.totalMatched,
				RowsAffected:   st.totalAffected,
				BatchCount:     st.batchNo,
				AckedSignalSeq: st.ackedSignalSeq,
				HasCursor:      st.hasCursor,
				LastCursorPK:   st.lastCursorPK,
				RecoveryCoords: st.coords,
				ThrottleState:  st.throttleSnapshot(false, "paused_by_operator"),
			}, true
		default:
			st.ackedSignalSeq = snap.SignalSeq
		}
	}
	if snap.FreezeActive {
		return ExecResult{
			Outcome:        ExecOutcomePaused,
			RowsMatched:    st.totalMatched,
			RowsAffected:   st.totalAffected,
			BatchCount:     st.batchNo,
			AckedSignalSeq: st.ackedSignalSeq,
			HasCursor:      st.hasCursor,
			LastCursorPK:   st.lastCursorPK,
			RecoveryCoords: st.coords,
			ThrottleState:  st.throttleSnapshot(true, model.SQLExecErrFreezeActive),
			ErrorCode:      model.SQLExecErrFreezeActive,
			ErrorSummary:   fmt.Sprintf("paused due to active change freeze window after %d archived/deleted rows across %d batch(es)", st.rowsDeleted, st.batchNo),
		}, true
	}
	return ExecResult{}, false
}

func waitArchiveLagGate(
	ctx context.Context,
	probeFn func(context.Context) (ReplicaLagProbe, error),
	cb BatchedExecCallbacks,
	st *archiveAIMDState,
	bounds model.SQLExecPlanBounds,
) (ExecResult, bool) {
	mode := bounds.LagCheckMode
	if mode == "" {
		mode = model.SQLExecLagCheckAuto
	}
	if mode == model.SQLExecLagCheckOff || (mode == model.SQLExecLagCheckAuto && st.curMaxLagMs == 0) {
		return ExecResult{}, false
	}
	holdSec := bounds.LagHoldTimeoutSec
	if holdSec == 0 {
		holdSec = model.DefaultSQLExecLagHoldTimeoutSec
	}
	holdDeadline := time.Now().Add(time.Duration(holdSec) * time.Second)

	for {
		probe, probeErr := probeFn(ctx)
		reason := ""
		if probeErr != nil {
			st.observedLagMs = nil
			if mode == model.SQLExecLagCheckAuto {
				return ExecResult{}, false
			}
			reason = model.ThrottleReasonLagHold
		} else if !probe.HasReplica || !probe.Measured {
			st.observedLagMs = nil
			if mode == model.SQLExecLagCheckAuto {
				return ExecResult{}, false
			}
			reason = model.ThrottleReasonLagHold
		} else {
			v := probe.LagMs
			st.observedLagMs = &v
			if st.curMaxLagMs > 0 && probe.LagMs <= int64(st.curMaxLagMs) {
				return ExecResult{}, false
			}
			if mode == model.SQLExecLagCheckAuto && st.curMaxLagMs == 0 {
				return ExecResult{}, false
			}
			st.lastAIMDAction = model.AIMDActionDecrease
			nextB := st.curBatchSize / 2
			if nextB < st.minBatchSize {
				nextB = st.minBatchSize
			}
			st.curBatchSize = nextB
			reason = model.ThrottleReasonLagHold
		}

		reportArchiveProgress(ctx, cb, st, bounds, true, reason)

		if !time.Now().Before(holdDeadline) {
			return archiveFailure(st, model.SQLExecErrLagTimeout, fmt.Sprintf(
				"replica lag hold timeout (%ds) exceeded during throttled_archive (maxLagMs=%d) after %d rows across %d batch(es)",
				holdSec, st.curMaxLagMs, st.rowsDeleted, st.batchNo,
			)), true
		}

		waitDur := 250 * time.Millisecond
		if rem := time.Until(holdDeadline); rem < waitDur {
			waitDur = rem
		}
		if !sleepInterruptible(ctx, waitDur) {
			return archiveFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled while waiting for replica lag"), true
		}
		if stopRes, stop := checkArchiveControlAndFreeze(ctx, cb, st, bounds); stop {
			return stopRes, true
		}
	}
}

func reportArchiveProgress(
	ctx context.Context,
	cb BatchedExecCallbacks,
	st *archiveAIMDState,
	bounds model.SQLExecPlanBounds,
	throttled bool,
	reason string,
) {
	if cb.ReportProgress == nil {
		return
	}
	_ = cb.ReportProgress(ctx, BatchedProgressUpdate{
		CurrentBatch:   st.batchNo,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		ProgressPct:    st.progressPercent(bounds.MaxAffectedRows),
		AckedSignalSeq: st.ackedSignalSeq,
		HasCursor:      st.hasCursor,
		LastCursorPK:   st.lastCursorPK,
		ThrottleState:  st.throttleSnapshot(throttled, reason),
		RecoveryCoords: st.coords,
	})
}

func probeMySQLThreadsRunning(ctx context.Context, conn *sql.Conn) (*int64, error) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var varName, valStr string
	if err := conn.QueryRowContext(pCtx, `SHOW GLOBAL STATUS LIKE 'Threads_running'`).Scan(&varName, &valStr); err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(valStr), 10, 64)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func probePGActiveBackends(ctx context.Context, conn *pgx.Conn) (*int64, error) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var n int64
	if err := conn.QueryRow(pCtx, `SELECT COUNT(*) FROM pg_catalog.pg_stat_activity WHERE state = 'active' AND pid <> pg_backend_pid()`).Scan(&n); err != nil {
		return nil, err
	}
	return &n, nil
}

func verifyLiveArchiveCopyProjection(srcMeta, dstMeta TableSafetyMetadata, copySQLTemplate string, isPG bool) error {
	liveCopyCols, compatible := checkArchiveTargetSchemaCompatible(srcMeta, dstMeta, !isPG)
	if !compatible {
		return fmt.Errorf("archive target table schema drifted or is no longer losslessly compatible with source table")
	}
	compiledCols, ok := extractArchiveCopyColumnsFromTemplate(copySQLTemplate, isPG)
	if !ok {
		return fmt.Errorf("compiled archive copy template is invalid or non-strict")
	}
	if len(liveCopyCols) != len(compiledCols) {
		return fmt.Errorf("archive copied column set drifted since compilation (compiled %d columns, live %d columns)", len(compiledCols), len(liveCopyCols))
	}
	for i := range liveCopyCols {
		if (!isPG && !strings.EqualFold(liveCopyCols[i], compiledCols[i])) || (isPG && liveCopyCols[i] != compiledCols[i]) {
			return fmt.Errorf("archive copied column %q drifted since compilation (live %q)", compiledCols[i], liveCopyCols[i])
		}
	}
	return nil
}

func archiveFailure(st *archiveAIMDState, errCode, summary string) ExecResult {
	return ExecResult{
		Outcome:        ExecOutcomeFailed,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		BatchCount:     st.batchNo,
		AckedSignalSeq: st.ackedSignalSeq,
		HasCursor:      st.hasCursor,
		LastCursorPK:   st.lastCursorPK,
		RecoveryCoords: st.coords,
		ThrottleState:  st.throttleSnapshot(false, ""),
		ErrorCode:      errCode,
		ErrorSummary:   summary,
	}
}

func archiveUnknown(st *archiveAIMDState, attempted uint64, summary string) ExecResult {
	return ExecResult{
		Outcome:        ExecOutcomeUnknown,
		RowsMatched:    st.totalMatched,
		RowsAffected:   st.totalAffected,
		BatchCount:     st.batchNo,
		AckedSignalSeq: st.ackedSignalSeq,
		HasCursor:      st.hasCursor,
		LastCursorPK:   st.lastCursorPK,
		RecoveryCoords: st.coords,
		ThrottleState:  st.throttleSnapshot(false, ""),
		Telemetry: map[string]any{
			"uncertainBatch":              st.batchNo + 1,
			"uncertainBatchAttemptedRows": attempted,
		},
		ErrorCode:    model.SQLExecErrCommitAmbiguous,
		ErrorSummary: summary,
	}
}
