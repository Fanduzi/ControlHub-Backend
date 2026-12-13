package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// Executor runs compiled immutable dml_single_tx execution plans over a
// dedicated, isolated write connection strictly outside control-plane DB
// transactions.
type Executor struct {
	BeforeCommit     BeforeCommitHook
	BeforeBatch      func(ctx context.Context, batchNo uint32) error
	LagProbeOverride func(ctx context.Context) (ReplicaLagProbe, error)
}

// NewExecutor constructs a bounded single-transaction DML executor.
func NewExecutor() *Executor {
	return &Executor{}
}

// ExecuteDMLSingleTX executes one compiled dml_single_tx plan step atomically:
//  1. Opens a dedicated write connection pinned to CMDB (host, port) + databaseName.
//  2. Locks matching PKs ascending with LIMIT (maxAffectedRows + 1) FOR UPDATE.
//  3. If matched count > maxAffectedRows -> ROLLBACK immediately (ZERO rows mutated!)
//     and return ExecOutcomeFailed with error_code=sql_exec_row_cap_exceeded.
//  4. Executes exact PK-pinned UPDATE/DELETE in bounded chunks within the SAME TX,
//     asserting rowsAffected <= len(pks).
//  5. Captures database recovery coordinates (MySQL GTID/binlog, TiDB start_tso, PG WAL LSN).
//  6. Commits once; any transport/EOF/timeout error during COMMIT returns
//     ExecOutcomeUnknown (NEVER replaying!).
func (e *Executor) ExecuteDMLSingleTX(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
) ExecResult {
	if step.Kind != model.SQLExecModeDMLSingleTX || step.LockSelectSQL == "" || !strings.Contains(step.ApplySQLTemplate, pkListPlaceholder) {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled execution step is malformed",
		}
	}
	timeoutSec := bounds.StatementTimeoutSec
	if timeoutSec == 0 {
		timeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	if timeoutSec > model.MaxSQLExecStmtTimeoutSec {
		timeoutSec = model.MaxSQLExecStmtTimeoutSec
	}
	execTimeout := time.Duration(timeoutSec) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return e.executeMySQLSingleTX(execCtx, engine, rawDSN, policy, pin, step, bounds, execTimeout)
	case model.DBExecEnginePostgreSQL:
		return e.executePGSingleTX(execCtx, rawDSN, policy, pin, step, bounds, execTimeout)
	default:
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "unsupported execution engine",
		}
	}
}

func (e *Executor) executeMySQLSingleTX(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	execTimeout time.Duration,
) ExecResult {
	db, err := openDedicatedMySQLDB(ctx, rawDSN, step.DatabaseName, policy, &pin, execTimeout)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer conn.Close()

	// Best-effort session lock-wait safety ceiling.
	lockWaitSec := int(execTimeout.Seconds())
	if lockWaitSec < 1 {
		lockWaitSec = 1
	}
	if lockWaitSec > 30 {
		lockWaitSec = 30
	}
	if !strings.EqualFold(engine, model.DBExecEngineTiDB) {
		_, _ = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", lockWaitSec))
	}

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Step 0: Re-verify live physical table metadata inside the transaction
	// right before locking or mutating any row (P0 #3 pre-mutation drift check).
	liveMeta, metaErr := inspectMySQLTableSafetyOn(ctx, tx, engine, step.DatabaseName, step.TableName)
	if metaErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(metaErr),
		}
	}
	if driftErr := verifyPreMutationTableDrift(engine, step, liveMeta); driftErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "target table metadata drifted after plan compilation: " + sanitizeBoundedText(driftErr.Error(), 300),
		}
	}

	// Step 1: Lock matching PKs ascending with LIMIT (maxAffectedRows + 1) FOR UPDATE.
	pks, err := scanLockedMySQLPKs(ctx, tx, step.LockSelectSQL, step.PKType)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	matched := uint64(len(pks))
	if matched > uint64(bounds.MaxAffectedRows) {
		_ = tx.Rollback()
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrRowCapExceeded,
			ErrorSummary: fmt.Sprintf("matched rows (%d+) exceeded plan maxAffectedRows (%d); rolled back with zero writes", matched, bounds.MaxAffectedRows),
		}
	}

	var totalAffected uint64
	var batches uint32
	for start := 0; start < len(pks); start += maxPKInClauseChunk {
		end := start + maxPKInClauseChunk
		if end > len(pks) {
			end = len(pks)
		}
		chunkSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, strings.Join(pks[start:end], ", "), 1)
		res, execErr := tx.ExecContext(ctx, chunkSQL)
		if execErr != nil {
			_ = tx.Rollback()
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				RowsMatched:  matched,
				RowsAffected: 0,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(execErr),
			}
		}
		aff, aErr := res.RowsAffected()
		if aErr != nil {
			_ = tx.Rollback()
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				RowsMatched:  matched,
				RowsAffected: 0,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: "failed to read affected row count",
			}
		}
		if aff > 0 {
			totalAffected += uint64(aff)
		}
		batches++
	}
	if totalAffected > matched {
		_ = tx.Rollback()
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrRowCapExceeded,
			ErrorSummary: fmt.Sprintf("affected rows (%d) exceeded locked PK count (%d); rolled back", totalAffected, matched),
		}
	}

	coords := captureMySQLRecoveryCoords(ctx, tx, engine)

	// Optional deterministic test seam right before COMMIT.
	if e != nil && e.BeforeCommit != nil {
		if hookErr := e.BeforeCommit(ctx, engine, step.TableName); hookErr != nil {
			_ = tx.Rollback()
			committed = true
			if classifyCommitError(hookErr) == ExecOutcomeUnknown {
				// Simulate lost commit reply after server commit or network drop:
				// do NOT auto-retry, surface ambiguous unknown state!
				return ExecResult{
					Outcome:        ExecOutcomeUnknown,
					RowsMatched:    matched,
					RowsAffected:   totalAffected,
					BatchCount:     batches,
					RecoveryCoords: coords,
					ErrorCode:      model.SQLExecErrCommitAmbiguous,
					ErrorSummary:   fmt.Sprintf("commit reply lost or timed out (%d rows attempted before commit); execution outcome is unknown and requires manual reconciliation", totalAffected),
				}
			}
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				RowsMatched:  matched,
				RowsAffected: 0,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(hookErr),
			}
		}
	}

	if err := tx.Commit(); err != nil {
		committed = true
		if classifyCommitError(err) == ExecOutcomeUnknown {
			return ExecResult{
				Outcome:        ExecOutcomeUnknown,
				RowsMatched:    matched,
				RowsAffected:   totalAffected,
				BatchCount:     batches,
				RecoveryCoords: coords,
				ErrorCode:      model.SQLExecErrCommitAmbiguous,
				ErrorSummary:   fmt.Sprintf("commit outcome uncertain (%s; %d rows attempted before commit); execution requires manual reconciliation", sanitizeDriverError(err), totalAffected),
			}
		}
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	committed = true

	// Best-effort post-commit GTID/binlog capture on the same connection.
	if postCoords := captureMySQLPostCommitCoords(conn, engine); postCoords != nil {
		coords = postCoords
	}
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RowsMatched:    matched,
		RowsAffected:   totalAffected,
		BatchCount:     batches,
		RecoveryCoords: coords,
	}
}

func (e *Executor) executePGSingleTX(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	execTimeout time.Duration,
) ExecResult {
	conn, err := openDedicatedPGConn(ctx, rawDSN, step.DatabaseName, policy, &pin, execTimeout)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer conn.Close(context.Background())

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.ReadCommitted,
		AccessMode: pgx.ReadWrite,
	})
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	committed := false
	defer func() {
		if !committed {
			rbCtx, rbCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer rbCancel()
			_ = tx.Rollback(rbCtx)
		}
	}()

	stmtMs := execTimeout.Milliseconds()
	if stmtMs < 1000 {
		stmtMs = 1000
	}
	lockMs := stmtMs
	if lockMs > 30000 {
		lockMs = 30000
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", stmtMs)); err != nil {
		return ExecResult{Outcome: ExecOutcomeFailed, ErrorCode: model.SQLExecErrTargetError, ErrorSummary: sanitizeDriverError(err)}
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMs)); err != nil {
		return ExecResult{Outcome: ExecOutcomeFailed, ErrorCode: model.SQLExecErrTargetError, ErrorSummary: sanitizeDriverError(err)}
	}

	// Step 0: Re-verify live physical table metadata inside the transaction
	// right before locking or mutating any row (P0 #3 pre-mutation drift check).
	liveMeta, metaErr := inspectPGTableSafetyOn(ctx, tx, step.DatabaseName, step.SchemaName, step.TableName)
	if metaErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(metaErr),
		}
	}
	if driftErr := verifyPreMutationTableDrift(model.DBExecEnginePostgreSQL, step, liveMeta); driftErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "target table metadata drifted after plan compilation: " + sanitizeBoundedText(driftErr.Error(), 300),
		}
	}

	// Step 1: Lock matching PKs ascending with LIMIT (maxAffectedRows + 1) FOR UPDATE.
	pks, err := scanLockedPGPKs(ctx, tx, step.LockSelectSQL)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	matched := uint64(len(pks))
	if matched > uint64(bounds.MaxAffectedRows) {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = tx.Rollback(rbCtx)
		rbCancel()
		committed = true
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrRowCapExceeded,
			ErrorSummary: fmt.Sprintf("matched rows (%d+) exceeded plan maxAffectedRows (%d); rolled back with zero writes", matched, bounds.MaxAffectedRows),
		}
	}

	var totalAffected uint64
	var batches uint32
	for start := 0; start < len(pks); start += maxPKInClauseChunk {
		end := start + maxPKInClauseChunk
		if end > len(pks) {
			end = len(pks)
		}
		chunkSQL := strings.Replace(step.ApplySQLTemplate, pkListPlaceholder, strings.Join(pks[start:end], ", "), 1)
		tag, execErr := tx.Exec(ctx, chunkSQL)
		if execErr != nil {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				RowsMatched:  matched,
				RowsAffected: 0,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(execErr),
			}
		}
		if tag.RowsAffected() > 0 {
			totalAffected += uint64(tag.RowsAffected())
		}
		batches++
	}
	if totalAffected > matched {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrRowCapExceeded,
			ErrorSummary: fmt.Sprintf("affected rows (%d) exceeded locked PK count (%d); rolled back", totalAffected, matched),
		}
	}

	coords := capturePGRecoveryCoords(ctx, tx)

	if e != nil && e.BeforeCommit != nil {
		if hookErr := e.BeforeCommit(ctx, model.DBExecEnginePostgreSQL, step.TableName); hookErr != nil {
			_ = tx.Rollback(context.Background())
			committed = true
			if classifyCommitError(hookErr) == ExecOutcomeUnknown {
				return ExecResult{
					Outcome:        ExecOutcomeUnknown,
					RowsMatched:    matched,
					RowsAffected:   totalAffected,
					BatchCount:     batches,
					RecoveryCoords: coords,
					ErrorCode:      model.SQLExecErrCommitAmbiguous,
					ErrorSummary:   fmt.Sprintf("commit reply lost or timed out (%d rows attempted before commit); execution outcome is unknown and requires manual reconciliation", totalAffected),
				}
			}
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				RowsMatched:  matched,
				RowsAffected: 0,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(hookErr),
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		committed = true
		if classifyCommitError(err) == ExecOutcomeUnknown {
			return ExecResult{
				Outcome:        ExecOutcomeUnknown,
				RowsMatched:    matched,
				RowsAffected:   totalAffected,
				BatchCount:     batches,
				RecoveryCoords: coords,
				ErrorCode:      model.SQLExecErrCommitAmbiguous,
				ErrorSummary:   fmt.Sprintf("commit outcome uncertain (%s; %d rows attempted before commit); execution requires manual reconciliation", sanitizeDriverError(err), totalAffected),
			}
		}
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			RowsMatched:  matched,
			RowsAffected: 0,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	committed = true

	if post := capturePGPostCommitCoords(conn, coords); post != nil {
		coords = post
	}
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RowsMatched:    matched,
		RowsAffected:   totalAffected,
		BatchCount:     batches,
		RecoveryCoords: coords,
	}
}

func scanLockedMySQLPKs(ctx context.Context, tx *sql.Tx, query, pkType string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pks []string
	for rows.Next() {
		if pkType == "uint64" {
			var v uint64
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			pks = append(pks, strconv.FormatUint(v, 10))
		} else {
			var v int64
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			pks = append(pks, strconv.FormatInt(v, 10))
		}
	}
	return pks, rows.Err()
}

func scanLockedPGPKs(ctx context.Context, tx pgx.Tx, query string) ([]string, error) {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pks []string
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		pks = append(pks, strconv.FormatInt(v, 10))
	}
	return pks, rows.Err()
}

func captureMySQLRecoveryCoords(ctx context.Context, tx *sql.Tx, engine string) *model.SQLExecRecoveryCoords {
	coords := &model.SQLExecRecoveryCoords{
		Engine:        strings.ToLower(strings.TrimSpace(engine)),
		CapturedAtUTC: nowUTCISO(),
	}
	if strings.EqualFold(engine, model.DBExecEngineTiDB) {
		var tso sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT @@tidb_current_ts`).Scan(&tso); err == nil && tso.Valid {
			if v, ok := parsePositiveTiDBTSO(tso.String); ok {
				coords.TiDBStartTSO = strconv.FormatUint(v, 10)
			} else {
				coords.CoordinatesIncomplete = true
			}
		} else {
			coords.CoordinatesIncomplete = true
		}
		return coords
	}
	var gtid sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT @@gtid_executed`).Scan(&gtid); err == nil && gtid.Valid && strings.TrimSpace(gtid.String) != "" {
		val, trunc := sanitizeBoundedASCIIWithFlag(gtid.String, maxMySQLGTIDBytes)
		coords.MySQLGTID = val
		coords.GTIDScope = "server_global"
		coords.GTIDTruncated = trunc
	}
	return coords
}

func captureMySQLPostCommitCoords(conn *sql.Conn, engine string) *model.SQLExecRecoveryCoords {
	if strings.EqualFold(engine, model.DBExecEngineTiDB) {
		return nil
	}
	cCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	coords := &model.SQLExecRecoveryCoords{
		Engine:        strings.ToLower(strings.TrimSpace(engine)),
		CapturedAtUTC: nowUTCISO(),
	}
	var gtid sql.NullString
	if err := conn.QueryRowContext(cCtx, `SELECT @@gtid_executed`).Scan(&gtid); err == nil && gtid.Valid && strings.TrimSpace(gtid.String) != "" {
		val, trunc := sanitizeBoundedASCIIWithFlag(gtid.String, maxMySQLGTIDBytes)
		coords.MySQLGTID = val
		coords.GTIDScope = "server_global"
		coords.GTIDTruncated = trunc
	}
	// Try SHOW MASTER STATUS / SHOW BINARY LOG STATUS best-effort for binlog file+pos.
	for _, stmt := range []string{`SHOW MASTER STATUS`, `SHOW BINARY LOG STATUS`} {
		rows, err := conn.QueryContext(cCtx, stmt)
		if err != nil {
			continue
		}
		cols, cErr := rows.Columns()
		if cErr == nil && len(cols) >= 2 && rows.Next() {
			rawVals := make([]sql.RawBytes, len(cols))
			scanArgs := make([]any, len(cols))
			for i := range rawVals {
				scanArgs[i] = &rawVals[i]
			}
			if rows.Scan(scanArgs...) == nil {
				coords.BinlogFile = sanitizeBoundedASCII(string(rawVals[0]), 128)
				if pos, pErr := strconv.ParseUint(strings.TrimSpace(string(rawVals[1])), 10, 64); pErr == nil {
					coords.BinlogPos = pos
				}
			}
		}
		_ = rows.Close()
		if coords.BinlogFile != "" {
			break
		}
	}
	if coords.MySQLGTID == "" && coords.BinlogFile == "" {
		return nil
	}
	return coords
}

func capturePGRecoveryCoords(ctx context.Context, tx pgx.Tx) *model.SQLExecRecoveryCoords {
	coords := &model.SQLExecRecoveryCoords{
		Engine:        model.DBExecEnginePostgreSQL,
		CapturedAtUTC: nowUTCISO(),
	}
	var lsn, txid string
	if err := tx.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text, pg_current_xact_id()::text`).Scan(&lsn, &txid); err == nil {
		coords.PGWALLSN = sanitizeBoundedASCII(lsn, 64)
		coords.PGTxID = sanitizeBoundedASCII(txid, 64)
	}
	return coords
}

func capturePGPostCommitCoords(conn *pgx.Conn, prev *model.SQLExecRecoveryCoords) *model.SQLExecRecoveryCoords {
	cCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var lsn string
	if err := conn.QueryRow(cCtx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn); err != nil {
		return prev
	}
	coords := &model.SQLExecRecoveryCoords{
		Engine:        model.DBExecEnginePostgreSQL,
		PGWALLSN:      sanitizeBoundedASCII(lsn, 64),
		CapturedAtUTC: nowUTCISO(),
	}
	if prev != nil {
		coords.PGTxID = prev.PGTxID
	}
	return coords
}
