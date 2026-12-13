package sqlexec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const (
	pgRollbackBatchSize        = 500
	pgRollbackCleanupScanLimit = 200
	pgRollbackCleanupMaxDrops  = 10
)

func ensurePGRollbackTable(ctx context.Context, conn *pgx.Conn, rollbackTable string, expiresAt time.Time) error {
	if !model.IsValidPGRollbackTableName(rollbackTable) {
		return fmt.Errorf("invalid PostgreSQL rollback table name %q", rollbackTable)
	}
	qSchema := quotePGIdent(model.PGRollbackSchemaName)
	qTable := qSchema + "." + quotePGIdent(rollbackTable)
	qIdx := quotePGIdent("idx_" + rollbackTable + "_pk")

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	defer rollbackPGTx(tx)

	if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s`, qSchema)); err != nil {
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
	if _, err := tx.Exec(ctx, createSQL); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (pk_val)`, qIdx, qTable)); err != nil {
		return err
	}
	commentSQL := fmt.Sprintf(
		`COMMENT ON TABLE %s IS %s`,
		qTable,
		quotePGStringLiteral(expiresAt.UTC().Format(time.RFC3339Nano)),
	)
	if _, err := tx.Exec(ctx, commentSQL); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func setPGRollbackTableTTLComment(ctx context.Context, conn *pgx.Conn, rollbackTable string, expiresAt time.Time) error {
	if !model.IsValidPGRollbackTableName(rollbackTable) {
		return fmt.Errorf("invalid PostgreSQL rollback table name %q", rollbackTable)
	}
	qTable := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(rollbackTable)
	commentSQL := fmt.Sprintf(
		`COMMENT ON TABLE %s IS %s`,
		qTable,
		quotePGStringLiteral(expiresAt.UTC().Format(time.RFC3339Nano)),
	)
	_, err := conn.Exec(ctx, commentSQL)
	return err
}

type pgTargetColumn struct {
	name      string
	pgType    string // exact formatted type from pg_catalog.format_type(atttypid, atttypmod)
	generated bool
	identity  string // 'a' = ALWAYS, 'd' = BY DEFAULT, '' = none
}

// ExecutePGLocalRollback executes a governed CAS drift-safe batched rollback
// 100% INSIDE target PostgreSQL using per-batch SQL CTEs joining
// _controlhub_rollback.<rollbackTable> directly with the target table:
//   - Runs live pre-restore drift verification (table, PK, triggers/FKs, column types)
//     before modifying a single row.
//   - For UPDATE: compares ONLY step.ModifiedColumns against after_row_jsonb
//     (column-by-column IS NOT DISTINCT FROM typed via jsonb_to_record + exact
//     pg_attribute types) and SETs ONLY step.ModifiedColumns from before_row_jsonb;
//     unmodified columns are NEVER read, compared, or overwritten.
//   - For DELETE: re-inserts from before_row_jsonb via jsonb_to_record with
//     ON CONFLICT (pk) DO NOTHING so re-inserted PKs are skipped cleanly.
//   - ZERO bytes of before_row_jsonb or after_row_jsonb ever leave PostgreSQL
//     into Go memory, logs, or ControlHub DB — Go scans ONLY integer batch counts!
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
	op := strings.ToLower(strings.TrimSpace(step.DMLKind))
	if op == "" {
		op = strings.ToLower(strings.TrimSpace(coords.PGRollbackOp))
	}
	if op != "update" && op != "delete" {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled step DML operation is invalid for PostgreSQL local rollback",
		}
	}
	if op == "update" && len(step.ModifiedColumns) == 0 {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled UPDATE step has no modifiedColumns for drift-safe PostgreSQL rollback",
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

	// Pre-restore live target table safety & drift check (table, PK, triggers/FKs, modified columns & types).
	liveMeta, metaErr := inspectPGTableSafetyOn(ctx, conn, step.DatabaseName, step.SchemaName, step.TableName)
	if metaErr != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(metaErr),
		}
	}
	if driftErr := verifyPreMutationTableDrift(model.DBExecEnginePostgreSQL, step, liveMeta); driftErr != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "target table metadata drifted before rollback: " + sanitizeBoundedText(driftErr.Error(), 300),
		}
	}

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

	firstBatchSQL, nextBatchSQL, buildErr := buildPGInDBRollbackCTEs(step, coords.PGRollbackTable, op, cols)
	if buildErr != nil {
		return PGRollbackResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: buildErr.Error(),
		}
	}

	tel := model.SQLExecRollbackTelemetry{
		RollbackTable: coords.PGRollbackTable,
	}

	// Process rollback log entries in descending synthetic log ID order in bounded
	// batches strictly inside PostgreSQL; Go only reads (batchCount, restoredCount, minID).
	hasLastID := false
	var lastID int64
	for {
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
		if _, sErr := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", stmtMs)); sErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(sErr),
			}
		}
		if _, lErr := tx.Exec(batchCtx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMs)); lErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(lErr),
			}
		}

		var batchCount, restoredCount, minRBID int64
		var qErr error
		if !hasLastID {
			qErr = tx.QueryRow(batchCtx, firstBatchSQL, pgRollbackBatchSize).Scan(&batchCount, &restoredCount, &minRBID)
		} else {
			qErr = tx.QueryRow(batchCtx, nextBatchSQL, lastID, pgRollbackBatchSize).Scan(&batchCount, &restoredCount, &minRBID)
		}
		if qErr != nil {
			rollbackPGTx(tx)
			batchCancel()
			return PGRollbackResult{
				Outcome:      ExecOutcomeFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: sanitizeDriverError(qErr),
			}
		}
		if batchCount == 0 {
			rollbackPGTx(tx)
			batchCancel()
			break
		}
		if restoredCount < 0 {
			restoredCount = 0
		}
		skippedCount := batchCount - restoredCount
		if skippedCount < 0 {
			skippedCount = 0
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
						ErrorSummary: fmt.Sprintf("PostgreSQL rollback commit outcome is ambiguous (%d rows attempted in uncertain batch); manual reconciliation required", restoredCount),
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
					ErrorSummary: fmt.Sprintf("PostgreSQL rollback commit outcome uncertain (%s; %d rows attempted); manual reconciliation required", sanitizeDriverError(cErr), restoredCount),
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

		tel.RestoredRows += uint64(restoredCount)
		tel.SkippedDriftedRows += uint64(skippedCount)
		lastID = minRBID
		hasLastID = true
		if batchCount < pgRollbackBatchSize {
			break
		}
	}

	tel.RolledBackAtUTC = nowUTCISO()
	return PGRollbackResult{
		Outcome:   ExecOutcomeSucceeded,
		Telemetry: tel,
	}
}

// buildPGInDBRollbackCTEs constructs the two parameterized in-DB CTE queries
// (first batch and subsequent cursor batches) so ZERO before/after JSONB row
// images ever leave PostgreSQL.
func buildPGInDBRollbackCTEs(
	step model.SQLExecPlanStep,
	rollbackTable, op string,
	cols []pgTargetColumn,
) (firstBatchSQL, nextBatchSQL string, err error) {
	qTarget := quotePGIdent(step.SchemaName) + "." + quotePGIdent(step.TableName)
	qPK := quotePGIdent(step.PKColumn)
	qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(rollbackTable)

	colByName := make(map[string]pgTargetColumn, len(cols))
	for _, c := range cols {
		if !isSafePGFormattedType(c.pgType) {
			return "", "", fmt.Errorf("unsafe PostgreSQL column type %q on column %q", c.pgType, c.name)
		}
		colByName[c.name] = c
	}

	renderBatchCTE := func(whereClause, limitParam string) string {
		if op == "update" {
			return fmt.Sprintf(
				`WITH batch AS (SELECT id, pk_val, op, before_row_jsonb, after_row_jsonb FROM %s %sORDER BY id DESC LIMIT %s)`,
				qRB, whereClause, limitParam,
			)
		}
		return fmt.Sprintf(
			`WITH batch AS (SELECT id, pk_val, op, before_row_jsonb FROM %s %sORDER BY id DESC LIMIT %s)`,
			qRB, whereClause, limitParam,
		)
	}

	if op == "update" {
		var (
			recDefs    []string
			setParts   []string
			casPreds   []string
			seenModCol = make(map[string]struct{}, len(step.ModifiedColumns))
		)
		for _, modCol := range step.ModifiedColumns {
			if _, dup := seenModCol[modCol]; dup {
				continue
			}
			seenModCol[modCol] = struct{}{}
			c, ok := colByName[modCol]
			if !ok {
				return "", "", fmt.Errorf("modified column %q not found on target table %s.%s", modCol, step.SchemaName, step.TableName)
			}
			if c.generated {
				return "", "", fmt.Errorf("modified column %q is generated and cannot be restored", modCol)
			}
			if c.name == step.PKColumn {
				return "", "", fmt.Errorf("primary key column %q cannot be modified during rollback", modCol)
			}
			qc := quotePGIdent(c.name)
			recDefs = append(recDefs, fmt.Sprintf("%s %s", qc, c.pgType))
			setParts = append(setParts, fmt.Sprintf("%s = before_rec.%s", qc, qc))
			casPreds = append(casPreds, fmt.Sprintf("t.%s IS NOT DISTINCT FROM after_rec.%s", qc, qc))
		}
		if len(setParts) == 0 {
			return "", "", fmt.Errorf("no restorable modified columns found for UPDATE rollback")
		}
		recDefList := strings.Join(recDefs, ", ")
		tail := fmt.Sprintf(`,
eligible AS (
	SELECT b.id, b.pk_val, b.before_row_jsonb, b.after_row_jsonb
	FROM batch b
	WHERE b.op = 'update' AND b.after_row_jsonb IS NOT NULL
),
restored AS (
	UPDATE %s AS t
	SET %s
	FROM eligible e
	CROSS JOIN LATERAL jsonb_to_record(e.before_row_jsonb) AS before_rec(%s)
	CROSS JOIN LATERAL jsonb_to_record(e.after_row_jsonb) AS after_rec(%s)
	WHERE t.%s = e.pk_val AND %s
	RETURNING e.id
)
SELECT
	(SELECT COUNT(*) FROM batch)::bigint,
	(SELECT COUNT(*) FROM restored)::bigint,
	COALESCE((SELECT MIN(id) FROM batch), 0)::bigint`,
			qTarget,
			strings.Join(setParts, ", "),
			recDefList,
			recDefList,
			qPK,
			strings.Join(casPreds, " AND "),
		)
		return renderBatchCTE("", "$1") + tail, renderBatchCTE("WHERE id < $1 ", "$2") + tail, nil
	}

	// DELETE rollback: re-insert all non-generated columns from before_row_jsonb with ON CONFLICT (pk) DO NOTHING.
	var (
		insertCols        []string
		selectCols        []string
		recDefs           []string
		pkGeneratedAlways bool
	)
	for _, c := range cols {
		if c.generated {
			continue
		}
		qc := quotePGIdent(c.name)
		insertCols = append(insertCols, qc)
		selectCols = append(selectCols, "src."+qc)
		recDefs = append(recDefs, fmt.Sprintf("%s %s", qc, c.pgType))
		if c.name == step.PKColumn && c.identity == "a" {
			pkGeneratedAlways = true
		}
	}
	if len(insertCols) == 0 {
		return "", "", fmt.Errorf("no insertable columns found on target table %s.%s", step.SchemaName, step.TableName)
	}
	overrideClause := ""
	if pkGeneratedAlways {
		overrideClause = "OVERRIDING SYSTEM VALUE "
	}
	tail := fmt.Sprintf(`,
eligible AS (
	SELECT b.id, b.before_row_jsonb
	FROM batch b
	WHERE b.op = 'delete'
),
restored AS (
	INSERT INTO %s (%s) %sSELECT %s
	FROM eligible e
	CROSS JOIN LATERAL jsonb_to_record(e.before_row_jsonb) AS src(%s)
	ON CONFLICT (%s) DO NOTHING
	RETURNING 1
)
SELECT
	(SELECT COUNT(*) FROM batch)::bigint,
	(SELECT COUNT(*) FROM restored)::bigint,
	COALESCE((SELECT MIN(id) FROM batch), 0)::bigint`,
		qTarget,
		strings.Join(insertCols, ", "),
		overrideClause,
		strings.Join(selectCols, ", "),
		strings.Join(recDefs, ", "),
		qPK,
	)
	return renderBatchCTE("", "$1") + tail, renderBatchCTE("WHERE id < $1 ", "$2") + tail, nil
}

// CleanupExpiredPGRollbackTables opens a bounded connection to target
// PostgreSQL, scans up to 200 rb_* tables strictly inside _controlhub_rollback,
// and drops up to maxDrops expired populated tables and expired/stale empty
// tables so unexpired empty tables never starve expired ones.
func CleanupExpiredPGRollbackTables(
	ctx context.Context,
	rawDSN, databaseName string,
	policy DSNPolicy,
	pin TargetPin,
	maxDrops int,
) (dropped int, err error) {
	if maxDrops <= 0 || maxDrops > 50 {
		maxDrops = pgRollbackCleanupMaxDrops
	}
	cCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := openDedicatedPGConn(cCtx, rawDSN, databaseName, policy, &pin, 10*time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close(context.Background())
	return cleanupExpiredPGRollbackTablesOnConn(cCtx, conn, maxDrops, "")
}

type pgRollbackTableCandidate struct {
	name    string
	comment string
}

func cleanupExpiredPGRollbackTablesOnConn(ctx context.Context, conn *pgx.Conn, maxDrops int, excludeTable string) (int, error) {
	if maxDrops <= 0 {
		maxDrops = pgRollbackCleanupMaxDrops
	}
	rows, err := conn.Query(ctx, `
		SELECT c.relname, COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), '')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relkind = 'r'
		  AND c.relname LIKE 'rb\_%' ESCAPE '\'
		ORDER BY c.relname ASC
		LIMIT $2
	`, model.PGRollbackSchemaName, pgRollbackCleanupScanLimit)
	if err != nil {
		return 0, err
	}
	var candidates []pgRollbackTableCandidate
	for rows.Next() {
		var cand pgRollbackTableCandidate
		if sErr := rows.Scan(&cand.name, &cand.comment); sErr == nil && model.IsValidPGRollbackTableName(cand.name) && cand.name != excludeTable {
			candidates = append(candidates, cand)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	now := time.Now().UTC()
	var expiredPopulated []string
	var staleEmpty []string
	for _, cand := range candidates {
		if !model.IsValidPGRollbackTableName(cand.name) || cand.name == excludeTable {
			continue
		}
		qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(cand.name)
		var totalRows, unexpiredRows int64
		if err := conn.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*), COUNT(*) FILTER (WHERE expires_at > NOW()) FROM %s`, qRB)).Scan(&totalRows, &unexpiredRows); err != nil {
			continue
		}
		if totalRows > 0 {
			if unexpiredRows == 0 {
				expiredPopulated = append(expiredPopulated, cand.name)
			}
			continue
		}
		// Empty table: preserve if its TTL comment is still in the future; otherwise mark stale/expired!
		if cand.comment != "" {
			if exp, pErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(cand.comment)); pErr == nil && exp.After(now) {
				continue
			}
		}
		staleEmpty = append(staleEmpty, cand.name)
	}

	// Drop expired populated tables first, then expired/stale empty tables, up to maxDrops total.
	toDrop := append(expiredPopulated, staleEmpty...)
	dropped := 0
	for _, tbl := range toDrop {
		if dropped >= maxDrops {
			break
		}
		if !model.IsValidPGRollbackTableName(tbl) || tbl == excludeTable {
			continue
		}
		qRB := quotePGIdent(model.PGRollbackSchemaName) + "." + quotePGIdent(tbl)
		if _, err := conn.Exec(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, qRB)); err == nil {
			dropped++
		}
	}
	return dropped, nil
}

func loadPGTargetColumns(ctx context.Context, conn *pgx.Conn, schemaName, tableName string) ([]pgTargetColumn, error) {
	rows, err := conn.Query(ctx, `
		SELECT a.attname,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attgenerated::text,
		       a.attidentity::text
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
		var name, pgType, gen, ident string
		if err := rows.Scan(&name, &pgType, &gen, &ident); err != nil {
			return nil, err
		}
		cols = append(cols, pgTargetColumn{
			name:      name,
			pgType:    strings.TrimSpace(pgType),
			generated: strings.TrimSpace(gen) != "",
			identity:  strings.TrimSpace(ident),
		})
	}
	return cols, rows.Err()
}

func isSafePGFormattedType(pgType string) bool {
	if pgType == "" || len(pgType) > 256 {
		return false
	}
	if strings.Contains(pgType, ";") || strings.Contains(pgType, "--") || strings.Contains(pgType, "/*") || strings.Contains(pgType, "*/") {
		return false
	}
	return true
}
