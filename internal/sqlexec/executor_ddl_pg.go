package sqlexec

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/model"
)

// ExecutePGDDL executes compiled PostgreSQL 14–17 pg_safe_ddl step(s):
//   - CREATE/DROP INDEX CONCURRENTLY: runs outside any transaction block on a
//     single pinned *pgx.Conn sending SET lock_timeout and the CONCURRENTLY DDL
//     as separate autocommit protocol messages, with 55P03 exponential backoff
//     retry and OID-verified INVALID index cleanup on failure.
//   - Two-phase ADD CONSTRAINT ... NOT VALID -> VALIDATE CONSTRAINT: executes
//     2 durable steps with partial-state resume (skips Step 1 if the NOT VALID
//     constraint already exists in pg_constraint with convalidated=false).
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
			if snap, pErr := cb.PollControl(ctx); pErr == nil {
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
			// Mark remaining unstarted steps as skipped/cancelled appropriately.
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
	// Snapshot pre-existing index OIDs matching (schema, objectName) BEFORE running
	// CREATE INDEX CONCURRENTLY so INVALID index cleanup NEVER touches pre-existing indexes!
	preExistingOIDs := make(map[uint32]struct{})
	if step.DDLSubKind == PGDDLSubCreateIndexConcurrent && step.ObjectName != "" {
		oids, err := listPGIndexOIDs(ctx, conn, step.SchemaName, step.ObjectName)
		if err != nil {
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to snapshot pre-existing PostgreSQL index OIDs: " + sanitizeDriverError(err),
			}
		}
		for _, oid := range oids {
			preExistingOIDs[oid] = struct{}{}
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
					ErrorSummary: "cancelled while waiting to retry PostgreSQL CONCURRENTLY DDL after lock_timeout",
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

		// Failure handling: check for newly created INVALID index on CREATE INDEX CONCURRENTLY!
		tel := map[string]any{
			"ddlSubKind":    step.DDLSubKind,
			"objectName":    step.ObjectName,
			"lockTimeoutMs": lockTimeoutMs,
			"lockRetries":   lockRetries,
			"durationMs":    time.Since(started).Milliseconds(),
		}

		if step.DDLSubKind == PGDDLSubCreateIndexConcurrent && step.ObjectName != "" {
			invalidOID, found := findNewPGInvalidIndexOID(conn, step.SchemaName, step.ObjectName, preExistingOIDs)
			if found {
				tel["invalidIndexOid"] = invalidOID
				tel["invalidIndexName"] = step.ObjectName
				cleaned := dropPGInvalidIndexByName(conn, step.SchemaName, step.ObjectName, lockTimeoutMs)
				tel["invalidIndexCleanedUp"] = cleaned
			}
		}

		var pgErr *pgconn.PgError
		if errors.As(execErr, &pgErr) {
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

		// Uncertain network/timeout error -> unknown!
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
	// Partial-state resume inspection: check pg_constraint.convalidated!
	exists, validated, err := inspectPGConstraintState(ctx, conn, step.SchemaName, step.TableName, step.ObjectName)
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
			// Step 1 already applied NOT VALID previously; skip cleanly so Step 2 validates!
			return ExecOutcomeSucceeded, StepExecResult{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepSkipped,
				Telemetry: map[string]any{
					"ddlSubKind":            step.DDLSubKind,
					"constraintName":        step.ObjectName,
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
					ErrorSummary: "cancelled while waiting to retry PostgreSQL DDL after lock_timeout",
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

func isPGLockTimeoutError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

func waitPGLockRetryBackoff(ctx context.Context, attempt int, cb BatchedExecCallbacks) bool {
	// Exponential backoff: 200ms, 400ms, 800ms, 1600ms, capped at 3000ms + jitter.
	baseMs := int64(200) << min(attempt-1, 4)
	if baseMs > 3000 {
		baseMs = 3000
	}
	var b [2]byte
	_, _ = rand.Read(b[:])
	jitterMs := int64(binary.LittleEndian.Uint16(b[:]) % 150)
	if !sleepInterruptible(ctx, time.Duration(baseMs+jitterMs)*time.Millisecond) {
		return false
	}
	if cb.PollControl != nil {
		if snap, err := cb.PollControl(ctx); err == nil {
			if snap.LeaseLost || snap.ControlSignal == model.SQLExecSignalCancel || snap.FreezeActive {
				return false
			}
		}
	}
	return true
}

func listPGIndexOIDs(ctx context.Context, conn *pgx.Conn, schemaName, indexName string) ([]uint32, error) {
	rows, err := conn.Query(ctx, `
		SELECT c.oid
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('i', 'I')
	`, schemaName, indexName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var oids []uint32
	for rows.Next() {
		var oid uint32
		if err := rows.Scan(&oid); err != nil {
			return nil, err
		}
		oids = append(oids, oid)
	}
	return oids, rows.Err()
}

func findNewPGInvalidIndexOID(conn *pgx.Conn, schemaName, indexName string, preExisting map[uint32]struct{}) (uint32, bool) {
	qCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := conn.Query(qCtx, `
		SELECT c.oid
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = $1 AND c.relname = $2 AND NOT i.indisvalid
	`, schemaName, indexName)
	if err != nil {
		return 0, false
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint32
		if err := rows.Scan(&oid); err == nil {
			if _, existed := preExisting[oid]; !existed {
				return oid, true
			}
		}
	}
	return 0, false
}

func dropPGInvalidIndexByName(conn *pgx.Conn, schemaName, indexName string, lockTimeoutMs int64) bool {
	dCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = conn.Exec(dCtx, fmt.Sprintf("SET lock_timeout = '%dms'", lockTimeoutMs))
	_, _ = conn.Exec(dCtx, `SET statement_timeout = '15000ms'`)
	dropSQL := fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s.%s", quotePGIdent(schemaName), quotePGIdent(indexName))
	_, err := conn.Exec(dCtx, dropSQL)
	return err == nil
}

func inspectPGConstraintState(ctx context.Context, conn *pgx.Conn, schemaName, tableName, constraintName string) (exists bool, validated bool, err error) {
	err = conn.QueryRow(ctx, `
		SELECT con.convalidated
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
		JOIN pg_catalog.pg_namespace nsp ON nsp.oid = rel.relnamespace
		WHERE nsp.nspname = $1 AND rel.relname = $2 AND con.conname = $3
		LIMIT 1
	`, schemaName, tableName, constraintName).Scan(&validated)
	if err != nil {
		if strings.Contains(err.Error(), "no rows in result set") {
			return false, false, nil
		}
		return false, false, err
	}
	return true, validated, nil
}

func sanitizePGDDLError(pgErr *pgconn.PgError) string {
	switch pgErr.Code {
	case "55P03":
		return "PostgreSQL lock_timeout exceeded (55P03)"
	case "23505":
		return "unique constraint or index violation (23505)"
	case "23514":
		return "check constraint violation (23514)"
	case "23503":
		return "foreign key constraint violation (23503)"
	case "42P07":
		return "relation or index already exists (42P07)"
	case "42701":
		return "duplicate column (42701)"
	case "42710":
		return "constraint or object already exists (42710)"
	case "57014":
		return "PostgreSQL DDL statement timed out (57014)"
	default:
		return fmt.Sprintf("PostgreSQL DDL error (%s)", pgErr.Code)
	}
}

func notifyStep(ctx context.Context, cb BatchedExecCallbacks, upd StepStatusUpdate) {
	if cb.UpdateStep == nil {
		return
	}
	_ = cb.UpdateStep(ctx, upd)
}
