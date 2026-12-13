package sqlexec

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

// ExecutePGDDL executes compiled PostgreSQL 14–17 pg_safe_ddl step(s):
//   - CREATE/DROP INDEX CONCURRENTLY: runs outside any transaction block on a
//     single pinned *pgx.Conn sending SET lock_timeout and the CONCURRENTLY DDL
//     as separate autocommit protocol messages, with 55P03 exponential backoff
//     retry, strict 4-gate INVALID index verification/cleanup, and post-create
//     indisvalid=true verification.
//   - Two-phase ADD CONSTRAINT ... NOT VALID -> VALIDATE CONSTRAINT: executes
//     2 durable steps with definition-verified partial-state resume.
//   - Metadata-only / fast ALTER TABLE: short TX with SET LOCAL lock_timeout
//     and bounded 55P03 retry loop with exponential backoff + jitter.
func (e *Executor) ExecutePGDDL(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	steps []model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	cb BatchedExecCallbacks,
) ExecResult {
	if len(steps) == 0 {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled PostgreSQL DDL plan has zero steps",
		}
	}

	stmtTimeoutSec := bounds.StatementTimeoutSec
	if stmtTimeoutSec == 0 {
		stmtTimeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	if stmtTimeoutSec > model.MaxSQLExecStmtTimeoutSec {
		stmtTimeoutSec = model.MaxSQLExecStmtTimeoutSec
	}
	stmtTimeout := time.Duration(stmtTimeoutSec) * time.Second

	lockTimeoutSec := bounds.LockTimeoutSec
	if lockTimeoutSec == 0 {
		lockTimeoutSec = model.DefaultPGDDLLockTimeoutSec
	}
	if lockTimeoutSec > model.MaxPGDDLLockTimeoutSec {
		lockTimeoutSec = model.MaxPGDDLLockTimeoutSec
	}
	lockTimeoutMs := int64(lockTimeoutSec) * 1000

	maxRetries := int(bounds.MaxLockRetries)
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries > model.MaxPGDDLMaxLockRetries {
		maxRetries = model.MaxPGDDLMaxLockRetries
	}

	conn, err := openDedicatedPGConn(ctx, rawDSN, steps[0].DatabaseName, policy, &pin, stmtTimeout)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer conn.Close(context.Background())

	coords := capturePGPreExecCoords(ctx, conn)
	stepResults := make([]StepExecResult, 0, len(steps))

	for idx, step := range steps {
		if ctx.Err() != nil {
			return ExecResult{
				Outcome:        ExecOutcomeFailed,
				RecoveryCoords: enrichPGPostExecCoords(conn, coords),
				StepResults:    stepResults,
				ErrorCode:      model.SQLExecErrLeaseExpired,
				ErrorSummary:   "execution lease expired before PostgreSQL DDL step",
			}
		}
		if cb.PollControl != nil {
			snap, pErr := pollControlWithBoundedRetry(ctx, cb.PollControl)
			if pErr != nil {
				errCode := model.SQLExecErrTargetError
				summary := "control-plane freeze/signal verification failed before PostgreSQL DDL step"
				if ctx.Err() != nil {
					errCode = model.SQLExecErrLeaseExpired
					summary = "execution lease expired while verifying control state before PostgreSQL DDL step"
				}
				return ExecResult{
					Outcome:        ExecOutcomeFailed,
					RecoveryCoords: enrichPGPostExecCoords(conn, coords),
					StepResults:    stepResults,
					ErrorCode:      errCode,
					ErrorSummary:   summary,
				}
			}
			if snap.LeaseLost {
				return ExecResult{
					Outcome:        ExecOutcomeFailed,
					RecoveryCoords: enrichPGPostExecCoords(conn, coords),
					StepResults:    stepResults,
					ErrorCode:      model.SQLExecErrLeaseExpired,
					ErrorSummary:   "execution lease lost before PostgreSQL DDL step",
				}
			}
			if snap.ControlSignal == model.SQLExecSignalCancel {
				return ExecResult{
					Outcome:        ExecOutcomeCancelled,
					AckedSignalSeq: snap.SignalSeq,
					RecoveryCoords: enrichPGPostExecCoords(conn, coords),
					StepResults:    stepResults,
					ErrorSummary:   "cancelled by operator before PostgreSQL DDL step",
				}
			}
			if snap.FreezeActive {
				return ExecResult{
					Outcome:        ExecOutcomeFailed,
					RecoveryCoords: enrichPGPostExecCoords(conn, coords),
					StepResults:    stepResults,
					ErrorCode:      model.SQLExecErrFreezeActive,
					ErrorSummary:   "active change freeze prevented PostgreSQL DDL step",
				}
			}
		}

		notifyStep(ctx, cb, StepStatusUpdate{StepOrdinal: step.Ordinal, Status: model.SQLExecStepRunning})

		var sr StepExecResult
		var stepOutcome ExecOutcome
		switch step.DDLSubKind {
		case PGDDLSubCreateIndexConcurrent, PGDDLSubDropIndexConcurrent:
			stepOutcome, sr = e.executePGConcurrentIndexStep(ctx, conn, step, lockTimeoutMs, stmtTimeout, maxRetries, cb)
		case PGDDLSubAddConstraintNotValid:
			stepOutcome, sr = e.executePGAddConstraintNotValidStep(ctx, conn, step, lockTimeoutMs, stmtTimeout, maxRetries, cb)
		case PGDDLSubValidateConstraint, PGDDLSubFastAlter:
			stepOutcome, sr = e.executePGLockedTXDDLStep(ctx, conn, step, lockTimeoutMs, stmtTimeout, maxRetries, cb)
		default:
			stepOutcome = ExecOutcomeFailed
			sr = StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: fmt.Sprintf("unsupported pg_safe_ddl sub-kind %q", step.DDLSubKind),
			}
		}

		stepResults = append(stepResults, sr)
		notifyStep(ctx, cb, StepStatusUpdate{
			StepOrdinal:  sr.StepOrdinal,
			Status:       sr.Status,
			Telemetry:    sr.Telemetry,
			ErrorCode:    sr.ErrorCode,
			ErrorSummary: sr.ErrorSummary,
		})

		if stepOutcome != ExecOutcomeSucceeded {
			for _, rem := range steps[idx+1:] {
				remStatus := model.SQLExecStepSkipped
				if stepOutcome == ExecOutcomeCancelled {
					remStatus = model.SQLExecStepCancelled
				}
				notifyStep(ctx, cb, StepStatusUpdate{StepOrdinal: rem.Ordinal, Status: remStatus})
			}
			return ExecResult{
				Outcome:        stepOutcome,
				RecoveryCoords: enrichPGPostExecCoords(conn, coords),
				StepResults:    stepResults,
				Telemetry:      sr.Telemetry,
				ErrorCode:      sr.ErrorCode,
				ErrorSummary:   sr.ErrorSummary,
			}
		}
	}

	finalCoords := enrichPGPostExecCoords(conn, coords)
	var aggTel map[string]any
	if len(stepResults) > 0 {
		aggTel = stepResults[len(stepResults)-1].Telemetry
	}
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RecoveryCoords: finalCoords,
		StepResults:    stepResults,
		Telemetry:      aggTel,
	}
}

func (e *Executor) executePGConcurrentIndexStep(
	ctx context.Context,
	conn *pgx.Conn,
	step model.SQLExecPlanStep,
	lockTimeoutMs int64,
	stmtTimeout time.Duration,
	maxRetries int,
	cb BatchedExecCallbacks,
) (ExecOutcome, StepExecResult) {
	isCreate := step.DDLSubKind == PGDDLSubCreateIndexConcurrent
	var targetTableOID uint32
	preExistingOIDs := make(map[uint32]struct{})

	if isCreate {
		if step.ObjectName == "" || step.TableName == "" {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: "CREATE INDEX CONCURRENTLY step missing target table or index name",
			}
		}
		tblOID, err := lookupPGTableOID(ctx, conn, step.SchemaName, step.TableName)
		if err != nil {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to resolve target PostgreSQL table OID: " + sanitizeDriverError(err),
			}
		}
		if tblOID == 0 {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrPlanMismatch,
				ErrorSummary: fmt.Sprintf("target table %s.%s no longer exists", step.SchemaName, step.TableName),
			}
		}
		targetTableOID = tblOID

		existing, err := inspectPGIndexesByName(ctx, conn, step.SchemaName, step.ObjectName)
		if err != nil {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to snapshot pre-existing PostgreSQL indexes: " + sanitizeDriverError(err),
			}
		}
		for _, idx := range existing {
			preExistingOIDs[idx.oid] = struct{}{}
		}
		if len(existing) > 0 {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				Telemetry:    map[string]any{"preExistingIndexOid": existing[0].oid, "preExistingIndexValid": existing[0].indisvalid},
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: fmt.Sprintf("index %q already exists in schema %q (oid=%d, valid=%t); refusing to overwrite or drop pre-existing index", step.ObjectName, step.SchemaName, existing[0].oid, existing[0].indisvalid),
			}
		}
	}

	started := time.Now()
	lockRetries := 0
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if !waitPGLockRetryBackoff(ctx, attempt, cb) {
				return ExecOutcomeFailed, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					Telemetry:    map[string]any{"lockRetries": lockRetries},
					ErrorCode:    model.SQLExecErrLeaseExpired,
					ErrorSummary: "cancelled or control poll failed while waiting to retry PostgreSQL CONCURRENTLY DDL after lock_timeout",
				}
			}
			// Before every 55P03 retry on CREATE INDEX CONCURRENTLY, inspect pg_index
			// so an INVALID remnant left by the failed phase is verified (all 4 gates)
			// and dropped before retrying, or escalated to unknown if ownership is uncertain.
			if isCreate {
				if outcome, sr, stop := reconcilePGIndexRemnantBeforeRetry(ctx, conn, step, targetTableOID, preExistingOIDs, lockTimeoutMs, lockRetries, started); stop {
					return outcome, sr
				}
			}
		}

		// Strictly separate autocommit protocol messages (NEVER inside BEGIN/COMMIT!).
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = '%dms'", lockTimeoutMs)); err != nil {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to set PostgreSQL session lock_timeout: " + sanitizeDriverError(err),
			}
		}
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET statement_timeout = '%dms'", max(stmtTimeout.Milliseconds(), 1000))); err != nil {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to set PostgreSQL session statement_timeout: " + sanitizeDriverError(err),
			}
		}

		ddlCtx, ddlCancel := context.WithTimeout(ctx, stmtTimeout)
		_, execErr := conn.Exec(ddlCtx, step.RenderedSQL)
		ddlCancel()

		if execErr == nil {
			tel := map[string]any{
				"ddlSubKind":    step.DDLSubKind,
				"objectName":    step.ObjectName,
				"lockTimeoutMs": lockTimeoutMs,
				"lockRetries":   lockRetries,
				"durationMs":    time.Since(started).Milliseconds(),
			}
			if isCreate {
				return verifyPGCreatedIndexSuccess(ctx, conn, step, targetTableOID, preExistingOIDs, lockTimeoutMs, tel)
			}
			return ExecOutcomeSucceeded, StepExecResult{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepSucceeded,
				Telemetry:   tel,
			}
		}

		// Retry on SQLSTATE 55P03 (lock_not_available).
		if isPGLockTimeoutError(execErr) && attempt < maxRetries {
			lockRetries++
			continue
		}

		tel := map[string]any{
			"ddlSubKind":    step.DDLSubKind,
			"objectName":    step.ObjectName,
			"lockTimeoutMs": lockTimeoutMs,
			"lockRetries":   lockRetries,
			"durationMs":    time.Since(started).Milliseconds(),
		}

		var pgErr *pgconn.PgError
		isPgErr := errors.As(execErr, &pgErr)

		if isCreate {
			if !isPgErr {
				// Transport disconnect / client timeout: do NOT drop an uncertain index; fail closed to unknown.
				return ExecOutcomeUnknown, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepUnknown,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrCommitAmbiguous,
					ErrorSummary: fmt.Sprintf("PostgreSQL CONCURRENTLY DDL outcome ambiguous (%s); manual reconciliation required", sanitizeDriverError(execErr)),
				}
			}
			qCtx, qCancel := context.WithTimeout(context.Background(), 3*time.Second)
			foundIdxs, qErr := inspectPGIndexesByName(qCtx, conn, step.SchemaName, step.ObjectName)
			qCancel()
			if qErr != nil {
				return ExecOutcomeUnknown, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepUnknown,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrCommitAmbiguous,
					ErrorSummary: "failed to verify PostgreSQL index state after CONCURRENTLY DDL failure; manual reconciliation required",
				}
			}
			if len(foundIdxs) > 0 {
				if len(foundIdxs) != 1 || !pgIndexEligibleForInvalidCleanup(foundIdxs[0], targetTableOID, step.ObjectName, preExistingOIDs) {
					tel["uncertainIndexOid"] = foundIdxs[0].oid
					tel["uncertainIndexValid"] = foundIdxs[0].indisvalid
					return ExecOutcomeUnknown, StepExecResult{
						StepOrdinal:  step.Ordinal,
						Status:       model.SQLExecStepUnknown,
						Telemetry:    tel,
						ErrorCode:    model.SQLExecErrCommitAmbiguous,
						ErrorSummary: fmt.Sprintf("index %q (oid=%d, valid=%t) failed ownership/invalid verification after failure; refused automatic drop and escalated to unknown", step.ObjectName, foundIdxs[0].oid, foundIdxs[0].indisvalid),
					}
				}
				rem := foundIdxs[0]
				tel["invalidIndexOid"] = rem.oid
				tel["invalidIndexName"] = rem.relname
				cleaned := dropPGInvalidIndexByName(conn, step.SchemaName, rem.relname, lockTimeoutMs)
				tel["invalidIndexCleanedUp"] = cleaned
			}
		}

		if isPgErr {
			tel["pgSqlState"] = pgErr.Code
			summary := sanitizePGDDLError(pgErr)
			if oid, ok := tel["invalidIndexOid"]; ok {
				if cleaned, _ := tel["invalidIndexCleanedUp"].(bool); cleaned {
					summary = fmt.Sprintf("%s; cleaned up newly created INVALID index %s (oid=%v)", summary, step.ObjectName, oid)
				} else {
					summary = fmt.Sprintf("%s; newly created INVALID index %s (oid=%v) cleanup failed and requires manual DROP INDEX CONCURRENTLY", summary, step.ObjectName, oid)
				}
			}
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: summary,
			}
		}

		return ExecOutcomeUnknown, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepUnknown,
			Telemetry:    tel,
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: fmt.Sprintf("PostgreSQL CONCURRENTLY DDL outcome ambiguous (%s); manual reconciliation required", sanitizeDriverError(execErr)),
		}
	}

	return ExecOutcomeFailed, StepExecResult{
		StepOrdinal:  step.Ordinal,
		Status:       model.SQLExecStepFailed,
		Telemetry:    map[string]any{"lockRetries": lockRetries},
		ErrorCode:    model.SQLExecErrTargetError,
		ErrorSummary: "PostgreSQL CONCURRENTLY DDL exhausted lock_timeout retries",
	}
}

func (e *Executor) executePGAddConstraintNotValidStep(
	ctx context.Context,
	conn *pgx.Conn,
	step model.SQLExecPlanStep,
	lockTimeoutMs int64,
	stmtTimeout time.Duration,
	maxRetries int,
	cb BatchedExecCallbacks,
) (ExecOutcome, StepExecResult) {
	// Partial-state resume inspection: check pg_constraint.convalidated, contype, and definition!
	exists, validated, contype, conDef, err := inspectPGConstraintState(ctx, conn, step.SchemaName, step.TableName, step.ObjectName)
	if err != nil {
		return ExecOutcomeFailed, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "failed to inspect existing PostgreSQL constraint state: " + sanitizeDriverError(err),
		}
	}
	if exists {
		if !validated {
			if matchErr := VerifyPGConstraintResumeMatch(step.RenderedSQL, step.ObjectName, contype, conDef); matchErr != nil {
				return ExecOutcomeFailed, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					ErrorCode:    model.SQLExecErrPlanMismatch,
					ErrorSummary: sanitizeBoundedText(matchErr.Error(), 300),
				}
			}
			// Step 1 already applied the exact matching NOT VALID constraint previously; skip cleanly so Step 2 validates!
			return ExecOutcomeSucceeded, StepExecResult{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepSkipped,
				Telemetry: map[string]any{
					"ddlSubKind":            step.DDLSubKind,
					"constraintName":        step.ObjectName,
					"constraintType":        contype,
					"alreadyExistsNotValid": true,
				},
			}
		}
		return ExecOutcomeFailed, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: fmt.Sprintf("constraint %q already exists and is already validated on %s.%s", step.ObjectName, step.SchemaName, step.TableName),
		}
	}

	return e.executePGLockedTXDDLStep(ctx, conn, step, lockTimeoutMs, stmtTimeout, maxRetries, cb)
}

func (e *Executor) executePGLockedTXDDLStep(
	ctx context.Context,
	conn *pgx.Conn,
	step model.SQLExecPlanStep,
	lockTimeoutMs int64,
	stmtTimeout time.Duration,
	maxRetries int,
	cb BatchedExecCallbacks,
) (ExecOutcome, StepExecResult) {
	started := time.Now()
	lockRetries := 0
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if !waitPGLockRetryBackoff(ctx, attempt, cb) {
				return ExecOutcomeFailed, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					Telemetry:    map[string]any{"lockRetries": lockRetries},
					ErrorCode:    model.SQLExecErrLeaseExpired,
					ErrorSummary: "cancelled or control poll failed while waiting to retry PostgreSQL DDL after lock_timeout",
				}
			}
		}

		attemptCtx, attemptCancel := context.WithTimeout(ctx, stmtTimeout)
		tx, err := conn.BeginTx(attemptCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			attemptCancel()
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(err),
			}
		}

		if _, err := tx.Exec(attemptCtx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockTimeoutMs)); err != nil {
			rollbackPGTx(tx)
			attemptCancel()
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(err),
			}
		}
		if _, err := tx.Exec(attemptCtx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", max(stmtTimeout.Milliseconds(), 1000))); err != nil {
			rollbackPGTx(tx)
			attemptCancel()
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(err),
			}
		}

		_, execErr := tx.Exec(attemptCtx, step.RenderedSQL)
		if execErr != nil {
			rollbackPGTx(tx)
			attemptCancel()
			if isPGLockTimeoutError(execErr) && attempt < maxRetries {
				lockRetries++
				continue
			}
			tel := map[string]any{
				"ddlSubKind":    step.DDLSubKind,
				"objectName":    step.ObjectName,
				"lockTimeoutMs": lockTimeoutMs,
				"lockRetries":   lockRetries,
				"durationMs":    time.Since(started).Milliseconds(),
			}
			var pgErr *pgconn.PgError
			if errors.As(execErr, &pgErr) {
				tel["pgSqlState"] = pgErr.Code
				return ExecOutcomeFailed, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrTargetError,
					ErrorSummary: sanitizePGDDLError(pgErr),
				}
			}
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(execErr),
			}
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(attemptCtx, model.DBExecEnginePostgreSQL, step.TableName); hookErr != nil {
				rollbackPGTx(tx)
				attemptCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return ExecOutcomeUnknown, StepExecResult{
						StepOrdinal:  step.Ordinal,
						Status:       model.SQLExecStepUnknown,
						Telemetry:    map[string]any{"lockRetries": lockRetries},
						ErrorCode:    model.SQLExecErrCommitAmbiguous,
						ErrorSummary: "PostgreSQL DDL commit outcome ambiguous; manual reconciliation required",
					}
				}
				return ExecOutcomeFailed, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					ErrorCode:    model.SQLExecErrTargetError,
					ErrorSummary: sanitizeDriverError(hookErr),
				}
			}
		}

		if cErr := tx.Commit(attemptCtx); cErr != nil {
			attemptCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return ExecOutcomeUnknown, StepExecResult{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepUnknown,
					Telemetry:    map[string]any{"lockRetries": lockRetries},
					ErrorCode:    model.SQLExecErrCommitAmbiguous,
					ErrorSummary: fmt.Sprintf("PostgreSQL DDL commit outcome uncertain (%s); manual reconciliation required", sanitizeDriverError(cErr)),
				}
			}
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(cErr),
			}
		}
		attemptCancel()

		return ExecOutcomeSucceeded, StepExecResult{
			StepOrdinal: step.Ordinal,
			Status:      model.SQLExecStepSucceeded,
			Telemetry: map[string]any{
				"ddlSubKind":    step.DDLSubKind,
				"objectName":    step.ObjectName,
				"lockTimeoutMs": lockTimeoutMs,
				"lockRetries":   lockRetries,
				"durationMs":    time.Since(started).Milliseconds(),
			},
		}
	}

	return ExecOutcomeFailed, StepExecResult{
		StepOrdinal:  step.Ordinal,
		Status:       model.SQLExecStepFailed,
		Telemetry:    map[string]any{"lockRetries": lockRetries},
		ErrorCode:    model.SQLExecErrTargetError,
		ErrorSummary: "PostgreSQL DDL exhausted lock_timeout retries",
	}
}
