package sqlexec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// TiDBDDLJob represents one row read from information_schema.DDL_JOBS.
type TiDBDDLJob struct {
	JobID     int64
	DBName    string
	TableName string
	JobType   string
	State     string
	RowCount  int64
	StartTime time.Time
	Query     string
}

// TiDBJobCorrelation holds the strict correlation result for matching a live
// TiDB DDL job to the current execution.
type TiDBJobCorrelation struct {
	Unambiguous bool
	Ambiguous   bool
	JobID       int64
	State       string
	RowCount    int64
	MatchCount  int
	Reason      string
}

// CorrelateTiDBDDLJob strictly correlates a single information_schema.DDL_JOBS
// row to the current execution by (DBName, TableName, normalized Query, and
// start_time window). Zero or >1 matching rows fail closed as non-unambiguous
// so ADMIN PAUSE/RESUME/CANCEL/ALTER DDL JOBS is NEVER issued against the wrong job.
func CorrelateTiDBDDLJob(
	jobs []TiDBDDLJob,
	databaseName, tableName, renderedSQL string,
	windowStart, windowEnd time.Time,
) TiDBJobCorrelation {
	wantSQL := normalizeSQLForCorrelation(renderedSQL)
	var matches []TiDBDDLJob
	for _, j := range jobs {
		if j.JobID <= 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(j.DBName), strings.TrimSpace(databaseName)) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(j.TableName), strings.TrimSpace(tableName)) {
			continue
		}
		if !j.StartTime.IsZero() {
			if j.StartTime.Before(windowStart.Add(-5*time.Second)) || j.StartTime.After(windowEnd.Add(5*time.Second)) {
				continue
			}
		}
		jobSQL := normalizeSQLForCorrelation(j.Query)
		if wantSQL != "" && jobSQL != "" && !strings.Contains(jobSQL, wantSQL) && !strings.Contains(wantSQL, jobSQL) {
			continue
		}
		matches = append(matches, j)
	}
	if len(matches) == 0 {
		return TiDBJobCorrelation{MatchCount: 0, Reason: "no matching TiDB DDL job found in information_schema.DDL_JOBS"}
	}
	if len(matches) > 1 {
		return TiDBJobCorrelation{
			Ambiguous:  true,
			MatchCount: len(matches),
			Reason:     fmt.Sprintf("ambiguous TiDB DDL_JOBS correlation (%d concurrent matches on %s.%s)", len(matches), databaseName, tableName),
		}
	}
	m := matches[0]
	return TiDBJobCorrelation{
		Unambiguous: true,
		JobID:       m.JobID,
		State:       m.State,
		RowCount:    m.RowCount,
		MatchCount:  1,
	}
}

// CheckTiDBAdminDDLGate enforces ALL 3 mandatory gates before issuing any
// TiDB ADMIN PAUSE/RESUME/CANCEL/ALTER DDL JOBS statement:
//
//	(a) Live TiDB version gate:
//	    - pause / resume / cancel: TiDB >= 7.5.0
//	    - throttle_update (ADMIN ALTER DDL JOBS): TiDB >= 8.5.0 (or >= 8.5.5 for DXF ADD INDEX)
//	(b) Verified credential privilege (SUPER / DDL_ADMIN / RESTRICTED_DDL_ADMIN / ALL PRIVILEGES)
//	(c) Exact unambiguous JOB_ID correlation from information_schema.DDL_JOBS.
func CheckTiDBAdminDDLGate(
	ident ServerIdentity,
	action string,
	isDXFAddIndex bool,
	hasAdminPrivilege bool,
	corr TiDBJobCorrelation,
) (allowed bool, refusalReason string) {
	if !ident.IsTiDB {
		return false, "target server is not TiDB"
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case model.SQLExecSignalPause, model.SQLExecSignalResume, model.SQLExecSignalCancel:
		if !ident.AtLeast(7, 5, 0) {
			return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN %s DDL JOBS (requires >= 7.5.0)", ident.Major, ident.Minor, ident.Patch, strings.ToUpper(action))
		}
	case model.SQLExecSignalThrottleUpdate:
		if isDXFAddIndex {
			if !ident.AtLeast(8, 5, 5) {
				return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN ALTER DDL JOBS on DXF ADD INDEX (requires >= 8.5.5)", ident.Major, ident.Minor, ident.Patch)
			}
		} else if !ident.AtLeast(8, 5, 0) {
			return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN ALTER DDL JOBS (requires >= 8.5.0)", ident.Major, ident.Minor, ident.Patch)
		}
	default:
		return false, fmt.Sprintf("unsupported TiDB ADMIN DDL action %q", action)
	}

	if !hasAdminPrivilege {
		return false, "execution credential lacks verified TiDB DDL admin privilege"
	}
	if !corr.Unambiguous || corr.Ambiguous || corr.JobID <= 0 {
		if corr.Reason != "" {
			return false, corr.Reason
		}
		return false, "TiDB DDL JOB_ID correlation is not unambiguous"
	}
	return true, ""
}

// ExecuteTiDBDDL submits a compiled tidb_native_ddl statement on a dedicated
// pinned connection, observes progress read-only via information_schema.DDL_JOBS
// when privileges permit (gracefully degrading when absent), applies strictly
// 3-gate-protected ADMIN PAUSE/RESUME/CANCEL/ALTER DDL JOBS when signaled, and
// fails closed to ExecOutcomeUnknown on mid-DDL transport disconnect.
func (e *Executor) ExecuteTiDBDDL(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	cb BatchedExecCallbacks,
) ExecResult {
	if step.Kind != model.SQLExecModeTiDBNative || strings.TrimSpace(step.RenderedSQL) == "" {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled TiDB DDL execution step is malformed",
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

	liveMeta, metaErr := inspectMySQLTableSafetyOn(execCtx, conn, model.DBExecEngineTiDB, step.DatabaseName, step.TableName)
	if metaErr != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrTargetError,
			ErrorSummary: sanitizeDriverError(metaErr),
		}
	}
	if !liveMeta.Exists || !liveMeta.IsBaseTable {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "target TiDB table no longer exists as a base table",
		}
	}

	ident := ParseServerIdentity(model.DBExecEngineTiDB, liveMeta.EngineVersion, liveMeta.VersionComment)
	coords := captureMySQLPreExecCoords(execCtx, conn, ident, step.DatabaseName, step.TableName)
	_, _ = conn.ExecContext(execCtx, fmt.Sprintf("SET SESSION max_execution_time = %d", execTimeout.Milliseconds()))

	if e != nil && e.BeforeCommit != nil {
		if hookErr := e.BeforeCommit(execCtx, model.DBExecEngineTiDB, step.TableName); hookErr != nil {
			if classifyCommitError(hookErr) == ExecOutcomeUnknown {
				return ExecResult{
					Outcome:        ExecOutcomeUnknown,
					RecoveryCoords: coords,
					ErrorCode:      model.SQLExecErrCommitAmbiguous,
					ErrorSummary:   "TiDB DDL connection dropped mid-execution; manual reconciliation required",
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

	// Best-effort secondary observer loop for information_schema.DDL_JOBS and
	// 3-gate-protected ADMIN DDL control signals (gracefully degrades if privileges absent).
	obsCtx, obsCancel := context.WithCancel(execCtx)
	ddlStartUTC := time.Now().UTC()
	var (
		obsMu           sync.Mutex
		observedJobRef  string
		ddlJobsReadable = false
		adminRefusals   []string
		ackedSeq        uint64
		obsWg           sync.WaitGroup
	)
	obsWg.Add(1)
	go func() {
		defer obsWg.Done()
		obsDB, oErr := openDedicatedMySQLDB(obsCtx, rawDSN, step.DatabaseName, policy, &pin, 5*time.Second)
		if oErr != nil {
			return
		}
		defer obsDB.Close()

		hasAdminPriv := checkTiDBAdminDDLPrivilege(obsCtx, obsDB)
		isDXFAddIdx := step.DDLSubKind == TiDBDDLSubAddIndex
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-obsCtx.Done():
				return
			case <-ticker.C:
				jobs, qErr := queryTiDBDDLJobs(obsCtx, obsDB, step.DatabaseName, step.TableName)
				var corr TiDBJobCorrelation
				if qErr == nil {
					obsMu.Lock()
					ddlJobsReadable = true
					obsMu.Unlock()
					corr = CorrelateTiDBDDLJob(jobs, step.DatabaseName, step.TableName, step.RenderedSQL, ddlStartUTC, time.Now().UTC())
					if corr.Unambiguous {
						ref := fmt.Sprintf("tidb:ddl_job:%d", corr.JobID)
						obsMu.Lock()
						observedJobRef = ref
						obsMu.Unlock()
						if cb.ReportProgress != nil {
							_ = cb.ReportProgress(obsCtx, BatchedProgressUpdate{
								ExternalJobRef: ref,
								RecoveryCoords: coords,
							})
						}
					}
				}

				if cb.PollControl != nil {
					snap, pErr := cb.PollControl(obsCtx)
					if pErr == nil && snap.SignalSeq > ackedSeq && snap.ControlSignal != model.SQLExecSignalNone {
						allowed, reason := CheckTiDBAdminDDLGate(ident, snap.ControlSignal, isDXFAddIdx, hasAdminPriv, corr)
						if allowed {
							if stmt := buildTiDBAdminDDLCommand(snap.ControlSignal, corr.JobID, snap.BatchSize); stmt != "" {
								_, _ = obsDB.ExecContext(obsCtx, stmt)
							}
						} else {
							obsMu.Lock()
							if len(adminRefusals) < 8 {
								adminRefusals = append(adminRefusals, reason)
							}
							obsMu.Unlock()
						}
						ackedSeq = snap.SignalSeq
					}
				}
			}
		}
	}()

	started := time.Now()
	_, execErr := conn.ExecContext(execCtx, step.RenderedSQL)
	elapsedMs := time.Since(started).Milliseconds()
	obsCancel()
	obsWg.Wait()

	obsMu.Lock()
	jobRef := observedJobRef
	readable := ddlJobsReadable
	refusals := append([]string(nil), adminRefusals...)
	finalAck := ackedSeq
	obsMu.Unlock()

	tel := map[string]any{
		"serverFlavor":      ident.Flavor,
		"tidbVersion":       fmt.Sprintf("%d.%d.%d", ident.Major, ident.Minor, ident.Patch),
		"ddlJobsObservable": readable,
		"durationMs":        elapsedMs,
	}
	if jobRef != "" {
		tel["externalJobRef"] = jobRef
	}
	if len(refusals) > 0 {
		tel["adminGateRefusals"] = refusals
	}

	if execErr != nil {
		return classifyTiDBDDLError(execErr, coords, step, jobRef, finalAck, tel)
	}

	return ExecResult{
		Outcome:        ExecOutcomeSucceeded,
		AckedSignalSeq: finalAck,
		ExternalJobRef: jobRef,
		RecoveryCoords: coords,
		Telemetry:      tel,
		StepResults: []StepExecResult{{
			StepOrdinal: step.Ordinal,
			Status:      model.SQLExecStepSucceeded,
			Telemetry:   tel,
		}},
	}
}

func classifyTiDBDDLError(
	err error,
	coords *model.SQLExecRecoveryCoords,
	step model.SQLExecPlanStep,
	jobRef string,
	ackedSeq uint64,
	tel map[string]any,
) ExecResult {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		tel["mysqlErrorCode"] = me.Number
		// TiDB error 8214 = Cancelled DDL job!
		if me.Number == 8214 {
			summary := "TiDB DDL job was cancelled"
			return ExecResult{
				Outcome:        ExecOutcomeCancelled,
				AckedSignalSeq: ackedSeq,
				ExternalJobRef: jobRef,
				RecoveryCoords: coords,
				Telemetry:      tel,
				StepResults: []StepExecResult{{
					StepOrdinal:  step.Ordinal,
					Status:       model.SQLExecStepCancelled,
					Telemetry:    tel,
					ErrorSummary: summary,
				}},
				ErrorSummary: summary,
			}
		}
		summary := sanitizeMySQLDDLError(me)
		return ExecResult{
			Outcome:        ExecOutcomeFailed,
			AckedSignalSeq: ackedSeq,
			ExternalJobRef: jobRef,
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

	// Disconnect / timeout mid-DDL on TiDB -> server continues running DDL asynchronously;
	// MUST fail closed to unknown requiring admin reconcile!
	summary := fmt.Sprintf("TiDB DDL connection interrupted mid-execution (%s); DDL may still be running on TiDB and requires manual reconciliation", sanitizeDriverError(err))
	return ExecResult{
		Outcome:        ExecOutcomeUnknown,
		AckedSignalSeq: ackedSeq,
		ExternalJobRef: jobRef,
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

func checkTiDBAdminDDLPrivilege(ctx context.Context, db *sql.DB) bool {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qCtx, `SHOW GRANTS FOR CURRENT_USER()`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			continue
		}
		upper := strings.ToUpper(grant)
		if strings.Contains(upper, "ALL PRIVILEGES ON *.*") ||
			strings.Contains(upper, "SUPER") ||
			strings.Contains(upper, "RESTRICTED_DDL_ADMIN") ||
			strings.Contains(upper, "DDL_ADMIN") {
			return true
		}
	}
	return false
}

func queryTiDBDDLJobs(ctx context.Context, db *sql.DB, databaseName, tableName string) ([]TiDBDDLJob, error) {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qCtx, `
		SELECT JOB_ID, DB_NAME, TABLE_NAME, JOB_TYPE, STATE, ROW_COUNT, START_TIME, QUERY
		FROM information_schema.DDL_JOBS
		WHERE LOWER(DB_NAME) = LOWER(?) AND LOWER(TABLE_NAME) = LOWER(?)
		  AND STATE IN ('queueing','running','synced','done','paused','pausing','cancelling')
		ORDER BY JOB_ID DESC
		LIMIT 10
	`, databaseName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TiDBDDLJob
	for rows.Next() {
		var (
			j         TiDBDDLJob
			startTime sql.NullTime
			queryStr  sql.NullString
		)
		if err := rows.Scan(&j.JobID, &j.DBName, &j.TableName, &j.JobType, &j.State, &j.RowCount, &startTime, &queryStr); err != nil {
			return nil, err
		}
		if startTime.Valid {
			j.StartTime = startTime.Time.UTC()
		}
		j.Query = queryStr.String
		out = append(out, j)
	}
	return out, rows.Err()
}

func buildTiDBAdminDDLCommand(action string, jobID int64, batchSize *uint32) string {
	if jobID <= 0 {
		return ""
	}
	switch action {
	case model.SQLExecSignalPause:
		return fmt.Sprintf("ADMIN PAUSE DDL JOBS %d", jobID)
	case model.SQLExecSignalResume:
		return fmt.Sprintf("ADMIN RESUME DDL JOBS %d", jobID)
	case model.SQLExecSignalCancel:
		return fmt.Sprintf("ADMIN CANCEL DDL JOBS %d", jobID)
	case model.SQLExecSignalThrottleUpdate:
		if batchSize != nil && *batchSize >= model.MinSQLExecBatchSize && *batchSize <= model.MaxSQLExecBatchSize {
			return fmt.Sprintf("ADMIN ALTER DDL JOBS %d BATCH_SIZE = %d", jobID, *batchSize)
		}
		return ""
	default:
		return ""
	}
}

func normalizeSQLForCorrelation(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "`", "")
	return strings.Join(strings.Fields(s), " ")
}
