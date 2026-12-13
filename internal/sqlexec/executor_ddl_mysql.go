package sqlexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// ExecuteMySQLDDL executes one compiled mysql_instant or mysql_inplace step on
// a dedicated pinned MySQL/Percona/MariaDB connection:
//  1. Re-verifies table existence, InnoDB engine, flavor compatibility, and
//     MySQL 8.0/8.4 TOTAL_ROW_VERSIONS < 64 immediately before DDL execution.
//  2. Sets bounded SET SESSION lock_wait_timeout (1..30s, default 5s).
//  3. Captures pre-DDL recovery coords (SHOW CREATE TABLE, GTID, binlog pos).
//  4. Runs rendered SQL verbatim; Error 1845/1846 returns controlled failure
//     sql_exec_ddl_algorithm_unsupported (NEVER falling back to COPY!).
//  5. Uncertain transport/disconnect errors return ExecOutcomeUnknown.
func (e *Executor) ExecuteMySQLDDL(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
) ExecResult {
	if (step.Kind != model.SQLExecModeMySQLInstant && step.Kind != model.SQLExecModeMySQLInplace) || strings.TrimSpace(step.RenderedSQL) == "" {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled MySQL DDL execution step is malformed",
		}
	}

	stmtTimeoutSec := bounds.StatementTimeoutSec
	if stmtTimeoutSec == 0 {
		stmtTimeoutSec = model.DefaultSQLExecStmtTimeoutSec
	}
	if stmtTimeoutSec > model.MaxSQLExecStmtTimeoutSec {
		stmtTimeoutSec = model.MaxSQLExecStmtTimeoutSec
	}
	execTimeout := time.Duration(stmtTimeoutSec) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	db, err := openDedicatedMySQLDB(execCtx, rawDSN, step.DatabaseName, policy, &pin, execTimeout)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer db.Close()

	conn, err := db.Conn(execCtx)
	if err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(err),
		}
	}
	defer conn.Close()

	// Pre-dispatch live table & flavor re-verification.
	liveMeta, metaErr := inspectMySQLTableSafetyOn(execCtx, conn, engine, step.DatabaseName, step.TableName)
	if metaErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(metaErr),
		}
	}
	if !liveMeta.Exists || !liveMeta.IsBaseTable || !strings.EqualFold(liveMeta.StorageEngine, "InnoDB") {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "target table no longer exists as an InnoDB base table",
		}
	}

	ident := ParseServerIdentity(engine, liveMeta.EngineVersion, liveMeta.VersionComment)
	if step.Kind == model.SQLExecModeMySQLInstant {
		if !ident.SupportsMySQLInstantDDL() {
			return ExecResult{
				Outcome:      ExecOutcomeFailed,
				ErrorCode:    model.SQLExecErrDDLAlgoUnsupported,
				ErrorSummary: fmt.Sprintf("mysql_instant is unsupported on %s (%s)", ident.Flavor, ident.RawVersion),
			}
		}
		if ident.SupportsInnoDBRowVersionCounter() {
			if liveMeta.InnoDBTotalRowVers == nil {
				detail := ""
				if liveMeta.InnoDBTotalRowVersErr != "" {
					detail = " (" + liveMeta.InnoDBTotalRowVersErr + ")"
				}
				return ExecResult{
					Outcome:      ExecOutcomeFailed,
					ErrorCode:    model.SQLExecErrDDLAlgoUnsupported,
					ErrorSummary: fmt.Sprintf("unable to verify InnoDB TOTAL_ROW_VERSIONS on %s (%s) before dispatch%s; failing closed for INSTANT DDL", ident.Flavor, ident.RawVersion, detail),
				}
			}
			if *liveMeta.InnoDBTotalRowVers >= maxInnoDBInstantRowVers {
				return ExecResult{
					Outcome:      ExecOutcomeFailed,
					ErrorCode:    model.SQLExecErrDDLAlgoUnsupported,
					ErrorSummary: fmt.Sprintf("InnoDB TOTAL_ROW_VERSIONS (%d) reached ceiling (%d) before dispatch; refusing INSTANT DDL", *liveMeta.InnoDBTotalRowVers, maxInnoDBInstantRowVers),
				}
			}
		}
	}

	lockWaitSec := bounds.LockTimeoutSec
	if lockWaitSec == 0 {
		lockWaitSec = model.DefaultMySQLDDLLockTimeoutSec
	}
	if lockWaitSec > model.MaxMySQLDDLLockTimeoutSec {
		lockWaitSec = model.MaxMySQLDDLLockTimeoutSec
	}
	if _, err := conn.ExecContext(execCtx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", lockWaitSec)); err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: "failed to configure session lock_wait_timeout: " + sanitizeDriverError(err),
		}
	}

	coords := captureMySQLPreExecCoords(execCtx, conn, ident, step.DatabaseName, step.TableName)

	if e != nil && e.BeforeCommit != nil {
		if hookErr := e.BeforeCommit(execCtx, engine, step.TableName); hookErr != nil {
			if classifyCommitError(hookErr) == ExecOutcomeUnknown {
				return ExecResult{
					Outcome:        ExecOutcomeUnknown,
					RecoveryCoords: coords,
					ErrorCode:      model.SQLExecErrCommitAmbiguous,
					ErrorSummary:   "DDL outcome is ambiguous after transport failure; manual reconciliation required",
				}
			}
			return ExecResult{
				Outcome:        ExecOutcomeFailed,
				RecoveryCoords: coords,
				ErrorCode:      model.SQLExecErrTargetError,
				ErrorSummary:   sanitizeDriverError(hookErr),
			}
		}
	}

	started := time.Now()
	_, execErr := conn.ExecContext(execCtx, step.RenderedSQL)
	elapsedMs := time.Since(started).Milliseconds()

	if execErr != nil {
		return classifyMySQLDDLError(execErr, coords, step, ident, elapsedMs)
	}

	coords = enrichMySQLPostExecCoords(conn, ident, coords)
	tel := map[string]any{
		"serverFlavor":    ident.Flavor,
		"algorithmClause": step.AlgorithmClause,
		"lockClause":      step.LockClause,
		"lockTimeoutSec":  lockWaitSec,
		"durationMs":      elapsedMs,
	}
	if liveMeta.InnoDBTotalRowVers != nil {
		tel["preTotalRowVersions"] = *liveMeta.InnoDBTotalRowVers
	}
	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		RecoveryCoords: coords,
		Telemetry:      tel,
		StepResults: []StepExecResult{{
			StepOrdinal: step.Ordinal,
			Status:      model.SQLExecStepSucceeded,
			Telemetry:   tel,
		}},
	}
}

func classifyMySQLDDLError(
	err error,
	coords *model.SQLExecRecoveryCoords,
	step model.SQLExecPlanStep,
	ident ServerIdentity,
	elapsedMs int64,
) ExecResult {
	tel := map[string]any{
		"serverFlavor":    ident.Flavor,
		"algorithmClause": step.AlgorithmClause,
		"lockClause":      step.LockClause,
		"durationMs":      elapsedMs,
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		tel["mysqlErrorCode"] = me.Number
		// Error 1845 (ER_ALTER_OPERATION_NOT_SUPPORTED) and
		// Error 1846 (ER_ALTER_OPERATION_NOT_SUPPORTED_REASON):
		// NEVER silently fall back to COPY!
		if me.Number == 1845 || me.Number == 1846 {
			summary := fmt.Sprintf("target server refused online DDL (%s): ALGORITHM=%s is not supported for this alteration (no silent COPY fallback)", ident.Flavor, step.AlgorithmClause)
			return ExecResult{
				Outcome:        ExecOutcomeFailed,
				RecoveryCoords: coords,
				Telemetry:      tel,
				StepResults: []StepExecResult{{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepFailed,
					Telemetry:    tel,
					ErrorCode:    model.SQLExecErrDDLAlgoUnsupported,
					ErrorSummary: summary,
				}},
				ErrorCode:    model.SQLExecErrDDLAlgoUnsupported,
				ErrorSummary: summary,
			}
		}
		// Any explicit server-returned MySQL DDL rejection proves DDL did not succeed.
		summary := sanitizeMySQLDDLError(me)
		return ExecResult{
			Outcome:        ExecOutcomeFailed,
			RecoveryCoords: coords,
			Telemetry:      tel,
			StepResults: []StepExecResult{{
				StepOrdinal:  step.Ordinal,
				Status:       model.SQLExecStepFailed,
				Telemetry:    tel,
				ErrorCode:    model.SQLExecErrTargetError,
				ErrorSummary: summary,
			}},
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: summary,
		}
	}

	// Non-MySQL-error (network EOF, reset, client timeout) during DDL means the
	// server may still be executing or have committed the DDL -> fail closed as unknown!
	summary := fmt.Sprintf("MySQL DDL outcome is ambiguous after connection/timeout failure (%s); manual reconciliation required", sanitizeDriverError(err))
	return ExecResult{
		Outcome:        ExecOutcomeUnknown,
		RecoveryCoords: coords,
		Telemetry:      tel,
		StepResults: []StepExecResult{{
			StepOrdinal:  step.Ordinal,
			Status:       model.SQLExecStepUnknown,
			Telemetry:    tel,
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: summary,
		}},
		ErrorCode:    model.SQLExecErrCommitAmbiguous,
		ErrorSummary: summary,
	}
}

func sanitizeMySQLDDLError(me *mysqldriver.MySQLError) string {
	switch me.Number {
	case 1205:
		return "metadata or InnoDB lock wait timeout exceeded"
	case 1060:
		return "duplicate column name"
	case 1061:
		return "duplicate index/key name"
	case 1062:
		return "duplicate key prevented unique index creation"
	case 1091:
		return "cannot drop non-existent column or key"
	case 1044, 1045, 1142:
		return "privilege denied for DDL operation"
	default:
		return fmt.Sprintf("mysql DDL execution error (%d)", me.Number)
	}
}
