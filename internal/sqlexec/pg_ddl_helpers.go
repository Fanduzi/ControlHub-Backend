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

type pgIndexInfo struct {
	oid        uint32
	indrelid   uint32
	relname    string
	indisvalid bool
	indexDef   string
}

// pgIndexEligibleForInvalidCleanup enforces ALL 4 mandatory ownership gates
// before any automatic DROP INDEX CONCURRENTLY may run:
//
//	(a) OID was absent from the pre-execution snapshot
//	(b) indrelid == targetTableOID
//	(c) relname == plannedIndexName
//	(d) indisvalid == false
func pgIndexEligibleForInvalidCleanup(info pgIndexInfo, targetTableOID uint32, plannedIndexName string, preExisting map[uint32]struct{}) bool {
	if _, existed := preExisting[info.oid]; existed {
		return false
	}
	if targetTableOID == 0 || info.indrelid != targetTableOID {
		return false
	}
	if info.relname != plannedIndexName {
		return false
	}
	return !info.indisvalid
}

func reconcilePGIndexRemnantBeforeRetry(
	ctx context.Context,
	conn *pgx.Conn,
	step model.SQLExecPlanStep,
	targetTableOID uint32,
	preExisting map[uint32]struct{},
	lockTimeoutMs int64,
	lockRetries int,
	started time.Time,
) (ExecOutcome, StepExecResult, bool) {
	found, err := inspectPGIndexesByName(ctx, conn, step.SchemaName, step.ObjectName)
	if err != nil {
		return ExecOutcomeUnknown, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepUnknown,
			Telemetry:    map[string]any{"lockRetries": lockRetries, "durationMs": time.Since(started).Milliseconds()},
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: "failed to inspect pg_index before 55P03 retry; escalated to unknown",
		}, true
	}
	if len(found) == 0 {
		return "", StepExecResult{}, false
	}
	if len(found) != 1 || !pgIndexEligibleForInvalidCleanup(found[0], targetTableOID, step.ObjectName, preExisting) {
		return ExecOutcomeUnknown, StepExecResult{
			StepOrdinal: step.Ordinal,
			Status:      model.SQLExecStepUnknown,
			Telemetry: map[string]any{
				"lockRetries":         lockRetries,
				"uncertainIndexOid":   found[0].oid,
				"uncertainIndexValid": found[0].indisvalid,
				"durationMs":          time.Since(started).Milliseconds(),
			},
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: fmt.Sprintf("unexpected index %q (oid=%d, valid=%t) present before 55P03 retry; refused drop and escalated to unknown", step.ObjectName, found[0].oid, found[0].indisvalid),
		}, true
	}
	if !dropPGInvalidIndexByName(conn, step.SchemaName, found[0].relname, lockTimeoutMs) {
		return ExecOutcomeFailed, StepExecResult{
			StepOrdinal: step.Ordinal,
			Status:      model.SQLExecStepFailed,
			Telemetry: map[string]any{
				"lockRetries":           lockRetries,
				"invalidIndexOid":       found[0].oid,
				"invalidIndexCleanedUp": false,
				"durationMs":            time.Since(started).Milliseconds(),
			},
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: fmt.Sprintf("failed to clean up newly created INVALID index %q (oid=%d) before 55P03 retry", found[0].relname, found[0].oid),
		}, true
	}
	return "", StepExecResult{}, false
}

func verifyPGCreatedIndexSuccess(
	ctx context.Context,
	conn *pgx.Conn,
	step model.SQLExecPlanStep,
	targetTableOID uint32,
	preExisting map[uint32]struct{},
	lockTimeoutMs int64,
	tel map[string]any,
) (ExecOutcome, StepExecResult) {
	found, err := inspectPGIndexesByName(ctx, conn, step.SchemaName, step.ObjectName)
	if err != nil {
		return ExecOutcomeUnknown, StepExecResult{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepUnknown,
			Telemetry:    tel,
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: "CREATE INDEX CONCURRENTLY returned without error, but pg_index verification failed; manual reconciliation required",
		}
	}
	if len(found) == 1 {
		idx := found[0]
		_, existed := preExisting[idx.oid]
		if !existed && idx.indrelid == targetTableOID && idx.relname == step.ObjectName && idx.indisvalid {
			tel["indexOid"] = idx.oid
			tel["indexValid"] = true
			tel["indexDef"] = sanitizeBoundedText(idx.indexDef, 512)
			return ExecOutcomeSucceeded, StepExecResult{
				StepOrdinal: step.Ordinal,
				Status:      model.SQLExecStepSucceeded,
				Telemetry:   tel,
			}
		}
		if pgIndexEligibleForInvalidCleanup(idx, targetTableOID, step.ObjectName, preExisting) {
			tel["invalidIndexOid"] = idx.oid
			tel["invalidIndexName"] = idx.relname
			tel["invalidIndexCleanedUp"] = dropPGInvalidIndexByName(conn, step.SchemaName, idx.relname, lockTimeoutMs)
			return ExecOutcomeFailed, StepExecResult{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: fmt.Sprintf("created index %q (oid=%d) is INVALID; refused to report success", idx.relname, idx.oid),
			}
		}
	}
	return ExecOutcomeUnknown, StepExecResult{
		StepOrdinal:  step.Ordinal,
		Status:       model.SQLExecStepUnknown,
		Telemetry:    tel,
		ErrorCode:    model.SQLExecErrCommitAmbiguous,
		ErrorSummary: fmt.Sprintf("post-create pg_index verification did not find a valid newly created index %q on target table; escalated to unknown", step.ObjectName),
	}
}

func isPGLockTimeoutError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

func waitPGLockRetryBackoff(ctx context.Context, attempt int, cb BatchedExecCallbacks) bool {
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
		snap, err := pollControlWithBoundedRetry(ctx, cb.PollControl)
		if err != nil {
			// Fail closed on control-plane poll errors.
			return false
		}
		if snap.LeaseLost || snap.ControlSignal == model.SQLExecSignalCancel || snap.FreezeActive {
			return false
		}
	}
	return true
}

func lookupPGTableOID(ctx context.Context, conn *pgx.Conn, schemaName, tableName string) (uint32, error) {
	var oid uint32
	err := conn.QueryRow(ctx, `
		SELECT c.oid
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind = 'r'
	`, schemaName, tableName).Scan(&oid)
	if err != nil {
		if strings.Contains(err.Error(), "no rows in result set") {
			return 0, nil
		}
		return 0, err
	}
	return oid, nil
}

func inspectPGIndexesByName(ctx context.Context, conn *pgx.Conn, schemaName, indexName string) ([]pgIndexInfo, error) {
	rows, err := conn.Query(ctx, `
		SELECT c.oid, i.indrelid, c.relname, i.indisvalid, pg_catalog.pg_get_indexdef(c.oid)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('i', 'I')
	`, schemaName, indexName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pgIndexInfo
	for rows.Next() {
		var info pgIndexInfo
		if err := rows.Scan(&info.oid, &info.indrelid, &info.relname, &info.indisvalid, &info.indexDef); err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, rows.Err()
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

func inspectPGConstraintState(ctx context.Context, conn *pgx.Conn, schemaName, tableName, constraintName string) (exists bool, validated bool, contype string, conDef string, err error) {
	err = conn.QueryRow(ctx, `
		SELECT con.convalidated, con.contype::text, pg_catalog.pg_get_constraintdef(con.oid)
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
		JOIN pg_catalog.pg_namespace nsp ON nsp.oid = rel.relnamespace
		WHERE nsp.nspname = $1 AND rel.relname = $2 AND con.conname = $3
		LIMIT 1
	`, schemaName, tableName, constraintName).Scan(&validated, &contype, &conDef)
	if err != nil {
		if strings.Contains(err.Error(), "no rows in result set") {
			return false, false, "", "", nil
		}
		return false, false, "", "", err
	}
	return true, validated, contype, conDef, nil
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
