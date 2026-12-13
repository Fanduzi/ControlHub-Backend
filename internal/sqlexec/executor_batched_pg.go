package sqlexec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

func (e *Executor) executePGBatched(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	executionKey string,
	st *batchedRuntimeState,
	perBatchTimeout time.Duration,
	cb BatchedExecCallbacks,
) ExecResult {
	conn, err := openDedicatedPGConn(ctx, rawDSN, step.DatabaseName, policy, &pin, perBatchTimeout)
	if err != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
	}
	defer conn.Close(context.Background())

	// Pre-mutation live table drift check before starting OR resuming after pause.
	liveMeta, metaErr := inspectPGTableSafetyOn(ctx, conn, step.DatabaseName, step.SchemaName, step.TableName)
	if metaErr != nil {
		return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(metaErr))
	}
	if driftErr := verifyPreMutationTableDrift(model.DBExecEnginePostgreSQL, step, liveMeta); driftErr != nil {
		return batchedFailure(st, model.SQLExecErrPlanMismatch, "target table metadata drifted after plan compilation: "+sanitizeBoundedText(driftErr.Error(), 300))
	}

	if st.coords == nil {
		st.coords = capturePGPreExecCoords(ctx, conn)
	}

	var rollbackTable string
	var rollbackExpiresAt time.Time
	if bounds.EnableLocalRollback {
		ttlHours := bounds.RollbackTTLHours
		if ttlHours < 1 {
			ttlHours = model.DefaultSQLExecRollbackTTLHours
		}
		if st.coords.PGRollbackTable != "" && model.IsValidPGRollbackTableName(st.coords.PGRollbackTable) {
			rollbackTable = st.coords.PGRollbackTable
			if parsedExp, pErr := time.Parse(time.RFC3339Nano, st.coords.PGRollbackExpires); pErr == nil {
				rollbackExpiresAt = parsedExp
			}
			// On resume, verify rollback table still exists and has NOT expired past TTL;
			// extend expires_at cleanly before capturing resumed batches.
			extendedExp, expCode, expErr := verifyAndExtendPGRollbackTableOnResume(ctx, conn, rollbackTable, rollbackExpiresAt, ttlHours)
			if expErr != nil {
				return batchedFailure(st, expCode, expErr.Error())
			}
			rollbackExpiresAt = extendedExp
			st.coords.PGRollbackExpires = rollbackExpiresAt.Format(time.RFC3339Nano)
		}
		if rollbackTable == "" {
			rbTbl, rErr := BuildPGRollbackTableName(executionKey)
			if rErr != nil {
				return batchedFailure(st, model.SQLExecErrPlanMismatch, "cannot derive PostgreSQL rollback table name")
			}
			rollbackTable = rbTbl
			rollbackExpiresAt = time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour)
			// Best-effort opportunistic cleanup of expired rollback tables BEFORE creating ours.
			_, _ = cleanupExpiredPGRollbackTablesOnConn(ctx, conn, 10, rollbackTable)
			if err := ensurePGRollbackTable(ctx, conn, rollbackTable, rollbackExpiresAt); err != nil {
				return batchedFailure(st, model.SQLExecErrTargetError, "failed to prepare target PostgreSQL rollback table: "+sanitizeDriverError(err))
			}
			st.coords.PGRollbackSchema = model.PGRollbackSchemaName
			st.coords.PGRollbackTable = rollbackTable
			st.coords.PGRollbackExpires = rollbackExpiresAt.Format(time.RFC3339Nano)
			st.coords.PGRollbackOp = step.DMLKind
		}
	}
	reportBatchedProgress(ctx, cb, st, bounds, false, "")

	lagProbe := func(pCtx context.Context) (ReplicaLagProbe, error) {
		if cb.LagProbeOverride != nil {
			return cb.LagProbeOverride(pCtx)
		}
		return probePGReplicaLag(pCtx, conn)
	}

	qTarget := quotePGIdent(step.SchemaName) + "." + quotePGIdent(step.TableName)
	qPK := quotePGIdent(step.PKColumn)

	for {
		if stopRes, stop := checkControlAndFreeze(ctx, cb, st, bounds); stop {
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			stopRes.RecoveryCoords = st.coords
			return stopRes
		}

		if holdRes, stopped := waitBatchedLagGate(ctx, lagProbe, cb, st, bounds); stopped {
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			holdRes.RecoveryCoords = st.coords
			return holdRes
		}

		if cb.BeforeBatch != nil {
			if hookErr := cb.BeforeBatch(ctx, st.batchNo+1); hookErr != nil {
				st.coords = enrichPGPostExecCoords(conn, st.coords)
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

		lockSQL := renderBatchedLockSQL(step, quotePGIdent, st.hasCursor, st.lastCursorPK, fetchLimit)

		batchCtx, batchCancel := context.WithTimeout(ctx, perBatchTimeout)
		tx, err := conn.BeginTx(batchCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		stmtMs := max(perBatchTimeout.Milliseconds(), 1000)
		lockMs := min(stmtMs, 30000)
		if _, err := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", stmtMs)); err != nil {
			rollbackPGTx(tx)
			batchCancel()
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if _, err := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMs)); err != nil {
			rollbackPGTx(tx)
			batchCancel()
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}

		pks, err := scanLockedPGPKs(batchCtx, tx, lockSQL)
		if err != nil {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(err))
		}
		if len(pks) == 0 {
			rollbackPGTx(tx)
			batchCancel()
			break
		}
		if uint64(len(pks)) > remaining {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf(
				"matched rows exceeded plan maxAffectedRows (%d) after %d committed rows across %d batch(es); aborted before batch %d",
				bounds.MaxAffectedRows, st.totalAffected, st.batchNo, st.batchNo+1,
			))
		}

		nextBatchNo := st.batchNo + 1
		var batchAffected uint64
		var applyErr error
		for start := 0; start < len(pks); start += maxPKInClauseChunk {
			end := min(start+maxPKInClauseChunk, len(pks))
			pkList := strings.Join(pks[start:end], ", ")

			// Opt-in target-local PG rollback capture inside the SAME batch TX.
			// Zero row payload bytes leave target PostgreSQL.
			if rollbackTable != "" {
				qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(rollbackTable)
				capBeforeSQL := fmt.Sprintf(
					`INSERT INTO %s (batch_no, pk_val, op, before_row_jsonb, captured_at, expires_at) `+
						`SELECT $1, t.%s::bigint, $2, to_jsonb(t), NOW(), $3 FROM %s AS t WHERE t.%s IN (%s) ORDER BY t.%s ASC`,
					qRB, qPK, qTarget, qPK, pkList, qPK,
				)
				if _, cErr := tx.Exec(batchCtx, capBeforeSQL, int32(nextBatchNo), step.DMLKind, rollbackExpiresAt); cErr != nil {
					applyErr = cErr
					break
				}
			}

			chunkSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, pkList, 1)
			tag, aErr := tx.Exec(batchCtx, chunkSQL)
			if aErr != nil {
				applyErr = aErr
				break
			}
			if tag.RowsAffected() > 0 {
				batchAffected += uint64(tag.RowsAffected())
			}

			if rollbackTable != "" && step.DMLKind == "update" {
				qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(rollbackTable)
				capAfterSQL := fmt.Sprintf(
					`UPDATE %s AS rb SET after_row_jsonb = to_jsonb(t) FROM %s AS t `+
						`WHERE rb.batch_no = $1 AND rb.pk_val = t.%s::bigint AND t.%s IN (%s)`,
					qRB, qTarget, qPK, qPK, pkList,
				)
				if _, cErr := tx.Exec(batchCtx, capAfterSQL, int32(nextBatchNo)); cErr != nil {
					applyErr = cErr
					break
				}
			}
		}
		if applyErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(applyErr))
		}
		if batchAffected > uint64(len(pks)) {
			rollbackPGTx(tx)
			batchCancel()
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrRowCapExceeded, fmt.Sprintf("batch affected rows (%d) exceeded locked PK count (%d); rolled back", batchAffected, len(pks)))
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(batchCtx, model.DBExecEnginePostgreSQL, step.TableName); hookErr != nil {
				rollbackPGTx(tx)
				batchCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return batchedUnknown(st, batchAffected, fmt.Sprintf("commit reply lost or timed out on batch %d (%d rows attempted); manual reconciliation required", nextBatchNo, batchAffected))
				}
				return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(hookErr))
			}
		}

		if cErr := tx.Commit(batchCtx); cErr != nil {
			batchCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return batchedUnknown(st, batchAffected, fmt.Sprintf("commit outcome uncertain on batch %d (%s; %d rows attempted); manual reconciliation required", nextBatchNo, sanitizeDriverError(cErr), batchAffected))
			}
			st.coords = enrichPGPostExecCoords(conn, st.coords)
			return batchedFailure(st, model.SQLExecErrTargetError, sanitizeDriverError(cErr))
		}
		batchCancel()

		st.batchNo = nextBatchNo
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
				st.coords = enrichPGPostExecCoords(conn, st.coords)
				return batchedFailure(st, model.SQLExecErrLeaseExpired, "execution context cancelled during inter-batch sleep")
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
	}
}

func verifyAndExtendPGRollbackTableOnResume(
	ctx context.Context,
	conn *pgx.Conn,
	rollbackTable string,
	recordedExpiresAt time.Time,
	ttlHours uint32,
) (time.Time, string, error) {
	var exists bool
	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_tables
			WHERE schemaname = $1 AND tablename = $2
		)
	`, model.PGRollbackSchemaName, rollbackTable).Scan(&exists); err != nil {
		return time.Time{}, model.SQLExecErrTargetError, fmt.Errorf("failed to inspect PostgreSQL rollback table on resume: %s", sanitizeDriverError(err))
	}
	if !exists {
		return time.Time{}, model.SQLExecErrRollbackUnavailable, fmt.Errorf("target PostgreSQL local rollback table %s no longer exists on resume", rollbackTable)
	}

	qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(rollbackTable)
	var totalRows, unexpiredRows int64
	if err := conn.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(*), COUNT(*) FILTER (WHERE expires_at > NOW())
		FROM %s
	`, qRB)).Scan(&totalRows, &unexpiredRows); err != nil {
		return time.Time{}, model.SQLExecErrTargetError, fmt.Errorf("failed to verify PostgreSQL rollback table expiry on resume: %s", sanitizeDriverError(err))
	}
	now := time.Now().UTC()
	if totalRows > 0 && unexpiredRows < totalRows {
		return time.Time{}, model.SQLExecErrRollbackUnavailable, fmt.Errorf("target PostgreSQL local rollback table %s has expired rows on resume", rollbackTable)
	}
	if totalRows == 0 && !recordedExpiresAt.IsZero() && !recordedExpiresAt.After(now) {
		return time.Time{}, model.SQLExecErrRollbackUnavailable, fmt.Errorf("target PostgreSQL local rollback table %s TTL expired before resume", rollbackTable)
	}

	extended := now.Add(time.Duration(ttlHours) * time.Hour)
	if recordedExpiresAt.After(extended) {
		extended = recordedExpiresAt
	}
	if totalRows > 0 {
		if _, err := conn.Exec(ctx, fmt.Sprintf(`UPDATE %s SET expires_at = $1 WHERE expires_at < $1`, qRB), extended); err != nil {
			return time.Time{}, model.SQLExecErrTargetError, fmt.Errorf("failed to extend PostgreSQL rollback table TTL on resume: %s", sanitizeDriverError(err))
		}
	}
	if err := setPGRollbackTableTTLComment(ctx, conn, rollbackTable, extended); err != nil {
		return time.Time{}, model.SQLExecErrTargetError, fmt.Errorf("failed to update PostgreSQL rollback table TTL comment on resume: %s", sanitizeDriverError(err))
	}
	return extended, "", nil
}

func rollbackPGTx(tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
