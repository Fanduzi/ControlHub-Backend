package sqlexec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const pgRollbackBatchSize = 500

func ensurePGRollbackTable(ctx context.Context, conn *pgx.Conn, rollbackTable string) error {
	if !model.IsValidPGRollbackTableName(rollbackTable) {
		return fmt.Errorf("invalid PostgreSQL rollback table name %q", rollbackTable)
	}
	qSchema := quotePGIdent(model.PGRollbackSchemaName)
	qTable := qSchema + "." + quotePGIdent(rollbackTable)
	qIdx := quotePGIdent("idx_" + rollbackTable + "_pk")

	if _, err := conn.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, qSchema)); err != nil {
		return err
	}
	createSQL := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			batch_no INTEGER NOT NULL,
			pk_val BIGINT NOT NULL,
			op TEXT NOT NULL,
			before_row_jsonb JSONB NOT NULL,
			after_row_jsonb JSONB NULL,
			captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at TIMESTAMPTZ NOT NULL
		)
	`, qTable)
	if _, err := conn.Exec(ctx, createSQL); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (pk_val)`, qIdx, qTable)); err != nil {
		return err
	}
	return nil
}

type pgTargetColumn struct {
	name      string
	generated bool
	identity  string // 'a' = ALWAYS, 'd' = BY DEFAULT, '' = none
}

// ExecutePGLocalRollback executes a governed CAS drift-safe batched rollback
// against target PostgreSQL using the target-local table
// _controlhub_rollback.<rollbackTable>:
//   - For UPDATE: atomically compares live to_jsonb(t) = after_row_jsonb and
//     restores non-PK non-generated columns from before_row_jsonb via
//     jsonb_populate_record; any row mutated externally since execution is
//     skipped (SkippedDriftedRows++) without clobbering newer writes!
//   - For DELETE: re-inserts from before_row_jsonb with ON CONFLICT (pk) DO
//     NOTHING so any re-inserted PK is skipped cleanly!
//   - Zero row values ever leave PostgreSQL to ControlHub logs or DB.
func (e *Executor) ExecutePGLocalRollback(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	coords model.SQLExecRecoveryCoords,
	bounds model.SQLExecPlanBounds,
) PGRollbackResult {
	if coords.PGRollbackSchema != model.PGRollbackSchemaName || !model.IsValidPGRollbackTableName(coords.PGRollbackTable) {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrRollbackUnavailable,
			ErrorSummary: "PostgreSQL local rollback metadata is absent or invalid",
		}
	}

	stmtTimeoutSec := bounds.StatementTimeoutSec
	if stmtTimeoutSec == 0 {
		stmtTimeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	perBatchTimeout := time.Duration(stmtTimeoutSec) * time.Second

	conn, err := openDedicatedPGConn(ctx, rawDSN, step.DatabaseName, policy, &pin, perBatchTimeout)
	if err != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer conn.Close(context.Background())

	// Verify rollback table exists inside _controlhub_rollback and has unexpired rows.
	var rbExists bool
	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_tables
			WHERE schemaname = $1 AND tablename = $2
		)
	`, model.PGRollbackSchemaName, coords.PGRollbackTable).Scan(&rbExists); err != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	if !rbExists {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrRollbackUnavailable,
			ErrorSummary: "target PostgreSQL local rollback table no longer exists",
		}
	}

	qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(coords.PGRollbackTable)
	var totalRows, unexpiredRows int64
	if err := conn.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(*), COUNT(*) FILTER (WHERE expires_at > NOW())
		FROM %s
	`, qRB)).Scan(&totalRows, &unexpiredRows); err != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	if totalRows > 0 && unexpiredRows == 0 {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrRollbackUnavailable,
			ErrorSummary: "target PostgreSQL local rollback table has expired past its TTL",
		}
	}

	// Re-verify live target table columns & PK before applying CAS rollback.
	cols, err := loadPGTargetColumns(ctx, conn, step.SchemaName, step.TableName)
	if err != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	if len(cols) == 0 {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrRollbackUnavailable,
			ErrorSummary: "target PostgreSQL table does not exist",
		}
	}

	qTarget := quotePGIdent(step.SchemaName) + "." + quotePGIdent(step.TableName)
	qPK := quotePGIdent(step.PKColumn)

	// Build safe UPDATE SET clause (non-PK, non-generated columns) and INSERT column list.
	var setParts []string
	var insertCols []string
	var selectCols []string
	pkGeneratedAlways := false
	for _, c := range cols {
		if c.generated {
			continue
		}
		qc := quotePGIdent(c.name)
		insertCols = append(insertCols, qc)
		selectCols = append(selectCols, "src."+qc)
		if c.name == step.PKColumn {
			if c.identity == "a" {
				pkGeneratedAlways = true
			}
			continue
		}
		setParts = append(setParts, fmt.Sprintf("%s = src.%s", qc, qc))
	}

	updateCASSQL := ""
	if len(setParts) > 0 {
		updateCASSQL = fmt.Sprintf(
			`UPDATE %s AS t SET %s FROM jsonb_populate_record(NULL::%s, $2::jsonb) AS src WHERE t.%s = $1 AND to_jsonb(t) = $3::jsonb`,
			qTarget, strings.Join(setParts, ", "), qTarget, qPK,
		)
	}
	overrideClause := ""
	if pkGeneratedAlways {
		overrideClause = "OVERRIDING SYSTEM VALUE "
	}
	insertCASSQL := fmt.Sprintf(
		`INSERT INTO %s (%s) %sSELECT %s FROM jsonb_populate_record(NULL::%s, $1::jsonb) AS src ON CONFLICT (%s) DO NOTHING`,
		qTarget, strings.Join(insertCols, ", "), overrideClause, strings.Join(selectCols, ", "), qTarget, qPK,
	)

	tel := model.SQLExecRollbackTelemetry{
		RollbackTable: coords.PGRollbackTable,
	}

	type rbEntry struct {
		id     int64
		pkVal  int64
		op     string
		before []byte
		after  []byte
	}

	// Process rollback log entries in descending ID order in bounded batches.
	hasLastID := false
	var lastID int64
	for {
		var query string
		var args []any
		if !hasLastID {
			query = fmt.Sprintf(`SELECT id, pk_val, op, before_row_jsonb, after_row_jsonb FROM %s ORDER BY id DESC LIMIT $1`, qRB)
			args = []any{pgRollbackBatchSize}
		} else {
			query = fmt.Sprintf(`SELECT id, pk_val, op, before_row_jsonb, after_row_jsonb FROM %s WHERE id < $1 ORDER BY id DESC LIMIT $2`, qRB)
			args = []any{lastID, pgRollbackBatchSize}
		}

		rows, qErr := conn.Query(ctx, query, args...)
		if qErr != nil {
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(qErr),
			}
		}
		var batch []rbEntry
		for rows.Next() {
			var item rbEntry
			if sErr := rows.Scan(&item.id, &item.pkVal, &item.op, &item.before, &item.after); sErr != nil {
				rows.Close()
				return PGRollbackResult{
					Outcome:      ExecOutcomeFailed,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrTargetError,
					ErrorSummary: sanitizeDriverError(sErr),
				}
			}
			batch = append(batch, item)
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(rErr),
			}
		}
		if len(batch) == 0 {
			break
		}

		batchCtx, batchCancel := context.WithTimeout(ctx, perBatchTimeout)
		tx, tErr := conn.BeginTx(batchCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if tErr != nil {
			batchCancel()
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(tErr),
			}
		}

		stmtMs := max(perBatchTimeout.Milliseconds(), 1000)
		lockMs := min(stmtMs, 30000)
		_, _ = tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", stmtMs))
		_, _ = tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMs))

		var batchRestored, batchSkipped uint64
		var batchErr error
		for _, item := range batch {
			switch item.op {
			case "update":
				if updateCASSQL == "" || len(item.after) == 0 {
					batchSkipped++
					continue
				}
				tag, uErr := tx.Exec(batchCtx, updateCASSQL, item.pkVal, string(item.before), string(item.after))
				if uErr != nil {
					batchErr = uErr
					break
				}
				if tag.RowsAffected() == 1 {
					batchRestored++
				} else {
					batchSkipped++
				}
			case "delete":
				tag, iErr := tx.Exec(batchCtx, insertCASSQL, string(item.before))
				if iErr != nil {
					batchErr = iErr
					break
				}
				if tag.RowsAffected() == 1 {
					batchRestored++
				} else {
					batchSkipped++
				}
			default:
				batchSkipped++
			}
			if batchErr != nil {
				break
			}
		}
		if batchErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			tel.FailedRows += uint64(len(batch)) - batchRestored - batchSkipped
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(batchErr),
			}
		}

		if e != nil && e.BeforeCommit != nil {
			if hookErr := e.BeforeCommit(batchCtx, model.DBExecEnginePostgreSQL, step.TableName); hookErr != nil {
				rollbackPGTx(tx)
				batchCancel()
				if classifyCommitError(hookErr) == ExecOutcomeUnknown {
					return PGRollbackResult{
						Outcome:      ExecOutcomeUnknown,
						Telemetry:    tel,
						ErrorCode:    model.SQLExecErrCommitAmbiguous,
						ErrorSummary: "PostgreSQL rollback commit outcome is ambiguous; manual reconciliation required",
					}
				}
				return PGRollbackResult{
					Outcome:      ExecOutcomeFailed,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrTargetError,
					ErrorSummary: sanitizeDriverError(hookErr),
				}
			}
		}

		if cErr := tx.Commit(batchCtx); cErr != nil {
			batchCancel()
			if classifyCommitError(cErr) == ExecOutcomeUnknown {
				return PGRollbackResult{
					Outcome:      ExecOutcomeUnknown,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrCommitAmbiguous,
					ErrorSummary: fmt.Sprintf("PostgreSQL rollback commit outcome uncertain (%s); manual reconciliation required", sanitizeDriverError(cErr)),
				}
			}
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(cErr),
			}
		}
		batchCancel()

		tel.RestoredRows += batchRestored
		tel.SkippedDriftedRows += batchSkipped
		lastID = batch[len(batch)-1].id
		hasLastID = true
		if len(batch) < pgRollbackBatchSize {
			break
		}
	}

	tel.RolledBackAtUTC = nowUTCISO()
	return PGRollbackResult{
		Outcome:   ExecOutcomeSucceeded,
		Telemetry: tel,
	}
}

// CleanupExpiredPGRollbackTables opens a bounded connection to target
// PostgreSQL and drops up to maxTables expired tables matching
// ^rb_[a-z0-9_]{1,60}$ strictly inside schema _controlhub_rollback.
func CleanupExpiredPGRollbackTables(
	ctx context.Context,
	rawDSN, databaseName string,
	policy DSNPolicy,
	pin TargetPin,
	maxTables int,
) (dropped int, err error) {
	if maxTables <= 0 || maxTables > 100 {
		maxTables = 50
	}
	cCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := openDedicatedPGConn(cCtx, rawDSN, databaseName, policy, &pin, 10*time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close(context.Background())
	return cleanupExpiredPGRollbackTablesOnConn(cCtx, conn, maxTables, "")
}

func cleanupExpiredPGRollbackTablesOnConn(ctx context.Context, conn *pgx.Conn, maxTables int, excludeTable string) (int, error) {
	rows, err := conn.Query(ctx, `
		SELECT tablename
		FROM pg_catalog.pg_tables
		WHERE schemaname = $1
		ORDER BY tablename ASC
		LIMIT $2
	`, model.PGRollbackSchemaName, maxTables)
	if err != nil {
		return 0, err
	}
	var candidates []string
	for rows.Next() {
		var tbl string
		if sErr := rows.Scan(&tbl); sErr == nil && model.IsValidPGRollbackTableName(tbl) && tbl != excludeTable {
			candidates = append(candidates, tbl)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	dropped := 0
	for _, tbl := range candidates {
		// Re-check strict regex before touching any identifier.
		if !model.IsValidPGRollbackTableName(tbl) || tbl == excludeTable {
			continue
		}
		qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(tbl)
		var totalRows, unexpiredRows int64
		if err := conn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*), COUNT(*) FILTER (WHERE expires_at > NOW()) FROM %s`, qRB)).Scan(&totalRows, &unexpiredRows); err != nil {
			continue
		}
		if totalRows == 0 || unexpiredRows > 0 {
			continue
		}
		if _, err := conn.Exec(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, qRB)); err == nil {
			dropped++
		}
	}
	return dropped, nil
}

func loadPGTargetColumns(ctx context.Context, conn *pgx.Conn, schemaName, tableName string) ([]pgTargetColumn, error) {
	rows, err := conn.Query(ctx, `
		SELECT a.attname, a.attgenerated::text, a.attidentity::text
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum ASC
	`, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []pgTargetColumn
	for rows.Next() {
		var name, gen, ident string
		if err := rows.Scan(&name, &gen, &ident); err != nil {
			return nil, err
		}
		cols = append(cols, pgTargetColumn{
			name:      name,
			generated: strings.TrimSpace(gen) != "",
			identity:  strings.TrimSpace(ident),
		})
	}
	return cols, rows.Err()
}
