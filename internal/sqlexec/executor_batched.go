package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type batchedRuntimeState struct {
	batchNo        uint32
	totalMatched   uint64
	totalAffected  uint64
	hasCursor      bool
	lastCursorPK   string
	curBatchSize   uint32
	curSleepMs     uint32
	curMaxLagMs    uint32
	ackedSignalSeq uint64
	observedLagMs  *int64
	coords         *model.SQLExecRecoveryCoords
}

func newBatchedRuntimeState(bounds model.SQLExecPlanBounds, resume BatchedExecResumeState) *batchedRuntimeState {
	st := &batchedRuntimeState{
		batchNo:       resume.StartBatch,
		totalMatched:  resume.RowsMatched,
		totalAffected: resume.RowsAffected,
		hasCursor:     resume.HasCursor,
		lastCursorPK:  strings.TrimSpace(resume.LastCursorPK),
		curBatchSize:  bounds.BatchSize,
		curSleepMs:    bounds.SleepMs,
		curMaxLagMs:   bounds.MaxLagMs,
		coords:        resume.RecoveryCoords,
	}
	if resume.BatchSize >= model.MinSQLExecBatchSize && resume.BatchSize <= model.MaxSQLExecBatchSize {
		st.curBatchSize = resume.BatchSize
	}
	if resume.HasThrottleState {
		if resume.SleepMs <= model.MaxSQLExecSleepMs {
			st.curSleepMs = resume.SleepMs
		}
		if resume.MaxLagMs <= model.MaxSQLExecMaxLagMs {
			if bounds.LagCheckMode != model.SQLExecLagCheckRequired || resume.MaxLagMs > 0 {
				st.curMaxLagMs = resume.MaxLagMs
			}
		}
	}
	if st.curBatchSize < model.MinSQLExecBatchSize {
		st.curBatchSize = model.DefaultSQLExecBatchSize
	}
	return st
}

func (st *batchedRuntimeState) throttleSnapshot(throttled bool, reason string) *model.SQLExecThrottleState {
	return &model.SQLExecThrottleState{
		BatchNo:        st.batchNo,
		RowsProcessed:  st.totalAffected,
		BatchSize:      st.curBatchSize,
		SleepMs:        st.curSleepMs,
		MaxLagMs:       st.curMaxLagMs,
		ObservedLagMs:  st.observedLagMs,
		Throttled:      throttled,
		ThrottleReason: reason,
		UpdatedAtUTC:   nowUTCISO(),
	}
}

func (st *batchedRuntimeState) progressPercent(maxRows uint32) float64 {
	if maxRows == 0 {
		return 0
	}
	pct := (float64(st.totalMatched) / float64(maxRows)) * 99.0
	if pct > 99.0 {
		pct = 99.0
	}
	if pct < 0 {
		pct = 0
	}
	return pct
}

// ExecuteDMLBatched executes a compiled single-integer-PK batched DML plan
// across MySQL/Percona/MariaDB, TiDB, or PostgreSQL with ascending PK cursor
// locking, strict row-cap budgeting, replica-lag throttling, control-signal &
// freeze checks between batches, optional target-local PG rollback capture,
// and fail-closed commit ambiguity detection.
func (e *Executor) ExecuteDMLBatched(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	resume BatchedExecResumeState,
	cb BatchedExecCallbacks,
) ExecResult {
	if step.Kind != model.SQLExecModeDMLBatched ||
		!strings.Contains(step.LockSelectSQL, cursorPredicatePlaceholder) ||
		!strings.Contains(step.LockSelectSQL, batchSizePlaceholder) ||
		!strings.Contains(step.ApplySQLTemplate, pkListPlaceholder) {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled batched DML execution step is malformed",
		}
	}
	if resume.HasCursor {
		if err := validateIntegerCursor(resume.LastCursorPK, step.PKType); err != nil {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "persisted batch PK cursor is invalid",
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
	st := newBatchedRuntimeState(bounds, resume)

	if e != nil {
		if cb.BeforeBatch == nil && e.BeforeBatch != nil {
			cb.BeforeBatch = e.BeforeBatch
		}
		if cb.LagProbeOverride == nil && e.LagProbeOverride != nil {
			cb.LagProbeOverride = e.LagProbeOverride
		}
	}

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return e.executeMySQLBatched(ctx, engine, rawDSN, policy, pin, step, bounds, st, perBatchTimeout, cb)
	case model.DBExecEnginePostgreSQL:
		return e.executePGBatched(ctx, rawDSN, policy, pin, step, bounds, resume.ExecutionKey, st, perBatchTimeout, cb)
	default:
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "unsupported execution engine",
		}
	}
}

func (e *Executor) executeMySQLBatched(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	st *batchedRuntimeState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	db, err := openDedicatedMySQLDB(ctx, rawDSN, step.DatabaseName, policy, &pin, perBatchTimeout)
	if err != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer conn.Close()

	return e.executeMySQLBatchedOnConn(ctx, conn, engine, step, bounds, st, perBatchTimeout, cb)
}

func (e *Executor) executeMySQLBatchedOnConn(
	ctx context.Context,
	conn *sql.Conn,
	engine string,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	st *batchedRuntimeState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	lockWaitSec := clampLockWaitSec(perBatchTimeout, 30)
	if !strings.EqualFold(engine, model.DBExecEngineTiDB) {
		_, _ = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", lockWaitSec))
	}

	// Pre-mutation live table drift check before starting OR resuming after pause.
	liveMeta, metaErr := inspectMySQLTableSafetyOn(ctx, conn, engine, step.DatabaseName, step.TableName)
	if metaErr != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(metaErr))
	}
	if driftErr := verifyPreMutationTableDrift(engine, step, liveMeta); driftErr != nil {
		return batchedFailure(st, model.SQLExecErrPlanMismatch, "target table metadata drifted after plan compilation: "+sanitizeBoundedText(driftErr.Error(), 300))
	}

	ident := ParseServerIdentity(engine, liveMeta.EngineVersion, liveMeta.VersionComment)
	if st.coords == nil {
		st.coords = captureMySQLPreExecCoords(ctx, conn, ident, step.DatabaseName, step.TableName)
		reportBatchedProgress(ctx, cb, st, bounds, false, "")
	}
	gtidTracker := newMySQLSessionGTIDTracker(ctx, conn, ident)

	lagProbe := func(pCtx context.Context) (ReplicaLagProbe, error) {
		if cb.LagProbeOverride != nil {
			return cb.LagProbeOverride(pCtx)
		}
		return probeMySQLReplicaLag(pCtx, conn, ident)
	}

	for {
		if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			stopRes.RecoveryCoords = st.coords
			return stopRes
		}

		if holdRes, stopped := waitBatchedLagGate(ctx, lagProbe, cb, st, bounds); stopped {
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			holdRes.RecoveryCoords = st.coords
			return holdRes
		}

		if cb.BeforeBatch != nil {
			if hookErr := cb.BeforeBatch(ctx, st.batchNo+1); hookErr != nil {
				st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		remaining := uint64(0)
		if uint64(bounds.MaxAffectedRows) > st.totalMatched {
			remaining = uint64(bounds.MaxAffectedRows) - st.totalMatched
		}
		fetchLimit := uint64(st.curBatchSize)
		if remaining == 0 {
			fetchLimit = 1
		} else if fetchLimit > remaining+1 {
			fetchLimit = remaining + 1
		}

		lockSQL := renderBatchedLockSQL(step, quoteMySQLIdent, st.hasCursor, st.lastCursorPK, fetchLimit)
		gtidTracker.PrepareBeforeTx(ctx, conn)

		batchCtx, batchCancel := context.WithTimeout(ctx, perBatchTimeout)
		tx, err := conn.BeginTx(batchCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		pks, err := scanLockedMySQLPKs(batchCtx, tx, lockSQL, step.PKType)
		if err != nil {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if len(pks) == 0 {
			_ = tx.Rollback()
			batchCancel()
			break
		}
		if uint64(len(pks)) > remaining {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf(
				"matched rows exceeded plan maxAffectedRows (%d) after %d committed rows across %d batch(es); aborted before batch %d",
				bounds.MaxAffectedRows, st.totalAffected, st.batchNo, st.batchNo+1,
			))
		}

		var batchAffected uint64
		var applyErr error
		for start := 0; start < len(pks); start += maxPKInClauseChunk {
			end := min(start+maxPKInClauseChunk, len(pks))
			chunkSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, strings.Join(pks[start:end], ", "), 1)
			res, aErr := tx.ExecContext(batchCtx, chunkSQL)
			if aErr != nil {
				applyErr = aErr
				break
			}
			aff, rErr := res.RowsAffected()
			if rErr != nil {
				applyErr = rErr
				break
			}
			if aff > 0 {
				batchAffected += uint64(aff)
			}
		}
		if applyErr != nil {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(applyErr))
		}
		if batchAffected > uint64(len(pks)) {
			_ = tx.Rollback()
			batchCancel()
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf("batch affected rows (%d) exceeded locked PK count (%d); rolled back", batchAffected, len(pks)))
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(batchCtx, engine, step.TableName); hookErr != nil {
				_ = tx.Rollback()
				batchCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return batchedUnknown(st, batchAffected, fmt.Sprintf("commit reply lost or timed out on batch %d (%d rows attempted); manual reconciliation required", st.batchNo+1, batchAffected))
				}
				return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		if cErr := tx.Commit(); cErr != nil {
			batchCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return batchedUnknown(st, batchAffected, fmt.Sprintf("commit outcome uncertain on batch %d (%s; %d rows attempted); manual reconciliation required", st.batchNo+1, sanitizeDriverError(cErr), batchAffected))
			}
			st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(cErr))
		}
		batchCancel()

		gtidTracker.RecordCommittedTx(conn, st.coords, batchAffected)
		st.batchNo++
		st.totalMatched += uint64(len(pks))
		st.totalAffected += batchAffected
		st.hasCursor = true
		st.lastCursorPK = pks[len(pks)-1]

		reportBatchedProgress(ctx, cb, st, bounds, false, "")

		if uint64(len(pks)) < fetchLimit {
			break
		}
		if st.curSleepMs > 0 {
			if !sleepInterruptible(ctx, time.Duration(st.curSleepMs)*time.Millisecond) {
				st.coords = enrichMySQLPostExecCoords(conn, ident, st.coords)
				return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled during inter-batch sleep")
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
	}
}

func pollControlWithBoundedRetry(ctx context.Context, pollFn func(context.Context) (BatchedControlSnapshot, error)) (BatchedControlSnapshot, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return BatchedControlSnapshot{}, ctx.Err()
		}
		snap, err := pollFn(ctx)
		if err == nil {
			return snap, nil
		}
		lastErr = err
		if attempt < 2 && !sleepInterruptible(ctx, 200*time.Millisecond) {
			return BatchedControlSnapshot{}, ctx.Err()
		}
	}
	return BatchedControlSnapshot{}, lastErr
}

func checkControlAndFreeze(
	ctx context.Context,
	cb BatchedExecCallbacks,
	st *batchedRuntimeState,
	bounds model.SQLExecPlanBounds,
) (ExecResult, bool) {
	if ctx.Err() != nil {
		return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution lease expired or worker stopped between batches"), true
	}
	if cb.PollControl == nil {
		return ExecResult{}, false
	}
	snap, err := pollControlWithBoundedRetry(ctx, cb.PollControl)
	if err != nil {
		if ctx.Err() != nil {
			return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution lease lost while polling control signals"), true
		}
		// Fail closed: NEVER execute an unverified batch when control-plane freeze/signal state cannot be verified.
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
			ErrorSummary:   fmt.Sprintf("paused before batch %d because control-plane freeze/signal verification failed after %d committed rows", st.batchNo+1, st.totalAffected),
		}, true
	}
	if snap.LeaseLost {
		return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution lease lost between batches"), true
	}
	if snap.SignalSeq > st.ackedSignalSeq {
		switch snap.ControlSignal {
		case model.SQLExecSignalThrottleUpdate:
			if snap.BatchSize != nil && *snap.BatchSize >= model.MinSQLExecBatchSize && *snap.BatchSize <= model.MaxSQLExecBatchSize {
				st.curBatchSize = *snap.BatchSize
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
			reportBatchedProgress(ctx, cb, st, bounds, false, "")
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
				ErrorSummary:   fmt.Sprintf("cancelled by operator after %d committed rows across %d batch(es)", st.totalAffected, st.batchNo),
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
			ErrorSummary:   fmt.Sprintf("paused due to active change freeze window after %d committed rows across %d batch(es)", st.totalAffected, st.batchNo),
		}, true
	}
	return ExecResult{}, false
}

func waitBatchedLagGate(
	ctx context.Context,
	probeFn func(context.Context) (ReplicaLagProbe, error),
	cb BatchedExecCallbacks,
	st *batchedRuntimeState,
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
			reason = "replica_lag_unavailable"
		} else if !probe.HasReplica {
			st.observedLagMs = nil
			if mode == model.SQLExecLagCheckAuto {
				return ExecResult{}, false
			}
			reason = "replica_lag_unavailable"
		} else if !probe.Measured {
			st.observedLagMs = nil
			if mode == model.SQLExecLagCheckAuto {
				return ExecResult{}, false
			}
			reason = "replica_lag_unmeasured"
		} else {
			v := probe.LagMs
			st.observedLagMs = &v
			if st.curMaxLagMs > 0 && probe.LagMs <= int64(st.curMaxLagMs) {
				return ExecResult{}, false
			}
			if mode == model.SQLExecLagCheckAuto && st.curMaxLagMs == 0 {
				return ExecResult{}, false
			}
			reason = "replica_lag_exceeded"
		}

		reportBatchedProgress(ctx, cb, st, bounds, true, reason)

		if !time.Now().Before(holdDeadline) {
			return batchedFailure(st, model.SQLExecErrLagTimeout, fmt.Sprintf(
				"replica lag hold timeout (%ds) exceeded (%s; maxLagMs=%d) after %d committed rows across %d batch(es)",
				holdSec, reason, st.curMaxLagMs, st.totalAffected, st.batchNo,
			)), true
		}

		waitDur := 250 * time.Millisecond
		if rem := time.Until(holdDeadline); rem < waitDur {
			waitDur = rem
		}
		if !sleepInterruptible(ctx, waitDur) {
			return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled while waiting for replica lag"), true
		}

		if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
			return stopRes, true
		}
	}
}

func reportBatchedProgress(
	ctx context.Context,
	cb BatchedExecCallbacks,
	st *batchedRuntimeState,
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

func renderBatchedLockSQL(
	step model.SQLExecPlanStep,
	quoteIdent func(string) string,
	hasCursor bool,
	lastCursorPK string,
	fetchLimit uint64,
) string {
	cursorPred := ""
	if hasCursor {
		cursorPred = fmt.Sprintf("(%s > %s) AND ", quoteIdent(step.PKColumn), lastCursorPK)
	}
	q := strings.Replace(step.LockSelectSQL, cursorPredicatePlaceholder, cursorPred, 1)
	return strings.Replace(q, batchSizePlaceholder, strconv.FormatUint(fetchLimit, 10), 1)
}

func validateIntegerCursor(raw, pkType string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("empty cursor")
	}
	if pkType == "uint64" {
		_, err := strconv.ParseUint(s, 10, 64)
		return err
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err
}

func clampLockWaitSec(d time.Duration, maxSec int) int {
	sec := int(d.Seconds())
	if sec < 1 {
		sec = 1
	}
	if sec > maxSec {
		sec = maxSec
	}
	return sec
}

func sleepInterruptible(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func batchedFailure(st *batchedRuntimeState, errCode, summary string) ExecResult {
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

func batchedUnknown(st *batchedRuntimeState, attempted uint64, summary string) ExecResult {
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
