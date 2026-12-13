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

type tidbDDLSession interface {
	ExecDDL(ctx context.Context, markedSQL string) error
	QueryActiveJobs(ctx context.Context, databaseName, tableName string) ([]TiDBDDLJob, error)
	QueryJobByID(ctx context.Context, jobID int64) (*TiDBDDLJob, error)
	QueryGrants(ctx context.Context) ([]string, error)
	ExecAdmin(ctx context.Context, adminSQL string) error
	PollInterval() time.Duration
}

type realTiDBDDLSession struct {
	ddlConn *sql.Conn
	obsDB   *sql.DB
}

func (s *realTiDBDDLSession) ExecDDL(ctx context.Context, markedSQL string) error {
	_, err := s.ddlConn.ExecContext(ctx, markedSQL)
	return err
}

func (s *realTiDBDDLSession) QueryActiveJobs(ctx context.Context, databaseName, tableName string) ([]TiDBDDLJob, error) {
	if s.obsDB == nil {
		return nil, errors.New("observer connection unavailable")
	}
	return queryTiDBActiveDDLJobs(ctx, s.obsDB, databaseName, tableName)
}

func (s *realTiDBDDLSession) QueryJobByID(ctx context.Context, jobID int64) (*TiDBDDLJob, error) {
	if s.obsDB == nil {
		return nil, errors.New("observer connection unavailable")
	}
	return queryTiDBDDLJobByID(ctx, s.obsDB, jobID)
}

func (s *realTiDBDDLSession) QueryGrants(ctx context.Context) ([]string, error) {
	if s.obsDB == nil {
		return nil, errors.New("observer connection unavailable")
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := s.obsDB.QueryContext(qCtx, `SHOW GRANTS FOR CURRENT_USER()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var g string
		if sErr := rows.Scan(&g); sErr == nil {
			grants = append(grants, g)
		}
	}
	return grants, rows.Err()
}

func (s *realTiDBDDLSession) ExecAdmin(ctx context.Context, adminSQL string) error {
	if s.obsDB == nil {
		return errors.New("observer connection unavailable")
	}
	aCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := s.obsDB.ExecContext(aCtx, adminSQL)
	return err
}

func (s *realTiDBDDLSession) PollInterval() time.Duration {
	return time.Second
}

// ExecuteTiDBDDL submits a marker-tagged compiled tidb_native_ddl statement on
// a dedicated pinned connection (or resumes an already-paused pinned JOB_ID via
// ADMIN RESUME DDL JOBS without resubmitting the original ALTER TABLE), observes
// active jobs read-only via information_schema.DDL_JOBS, enforces strict 3-gate
// ADMIN DDL controls with full error checking, and fails closed to unknown on
// mid-DDL disconnect.
func (e *Executor) ExecuteTiDBDDL(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	step model.SQLExecPlanStep,
	bounds model.SQLExecPlanBounds,
	resume TiDBDDLResumeState,
	cb BatchedExecCallbacks,
) ExecResult {
	if step.Kind != model.SQLExecModeTiDBNative || strings.TrimSpace(step.RenderedSQL) == "" {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: "compiled TiDB DDL execution step is malformed",
		}
	}
	if _, _, err := BuildTiDBMarkedDDL(step.RenderedSQL, resume.ExecutionKey); err != nil {
		return ExecResult{
			Outcome:      ExecOutcomeFailed,
			ErrorCode:    model.SQLExecErrPlanMismatch,
			ErrorSummary: err.Error(),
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

	obsDB, _ := openDedicatedMySQLDB(execCtx, rawDSN, step.DatabaseName, policy, &pin, 5*time.Second)
	if obsDB != nil {
		defer obsDB.Close()
	}

	sess := &realTiDBDDLSession{ddlConn: conn, obsDB: obsDB}
	return runTiDBDDLOnSession(execCtx, sess, ident, step, coords, resume, cb)
}

func runTiDBDDLOnSession(
	execCtx context.Context,
	sess tidbDDLSession,
	ident ServerIdentity,
	step model.SQLExecPlanStep,
	coords *model.SQLExecRecoveryCoords,
	resume TiDBDDLResumeState,
	cb BatchedExecCallbacks,
) ExecResult {
	// If resuming a previously paused TiDB DDL job with a pinned JOB_ID in
	// external_job_ref, NEVER resubmit the original ALTER TABLE — issue
	// ADMIN RESUME DDL JOBS <jobID> and observe to completion!
	if pinnedJobID, ok := ParseTiDBExternalJobRef(resume.ExternalJobRef); ok {
		return resumePinnedTiDBDDLJob(execCtx, sess, ident, step, coords, resume, pinnedJobID, cb)
	}

	markedSQL, _, err := BuildTiDBMarkedDDL(step.RenderedSQL, resume.ExecutionKey)
	if err != nil {
		return ExecResult{
			Outcome:        ExecOutcomeFailed,
			RecoveryCoords: coords,
			ErrorCode:      model.SQLExecErrPlanMismatch,
			ErrorSummary:   err.Error(),
		}
	}

	ddlCtx, ddlCancel := context.WithCancel(execCtx)
	defer ddlCancel()
	obsCtx, obsCancel := context.WithCancel(execCtx)
	defer obsCancel()

	var (
		obsMu           sync.Mutex
		observedJobRef  string
		ddlJobsReadable = false
		adminRefusals   []string
		ackedSeq        = resume.AckedSignalSeq
		lastRefusedSeq  uint64
		pausedByAdmin   bool
		obsWg           sync.WaitGroup
	)
	obsWg.Add(1)
	go func() {
		defer obsWg.Done()
		grants, gErr := sess.QueryGrants(obsCtx)
		hasAdminPriv := gErr == nil && HasTiDBAdminDDLPrivilege(grants)
		isDXFAddIdx := step.DDLSubKind == TiDBDDLSubAddIndex
		interval := sess.PollInterval()
		if interval <= 0 {
			interval = time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-obsCtx.Done():
				return
			case <-ticker.C:
				jobs, qErr := sess.QueryActiveJobs(obsCtx, step.DatabaseName, step.TableName)
				var corr TiDBJobCorrelation
				if qErr == nil {
					obsMu.Lock()
					ddlJobsReadable = true
					obsMu.Unlock()
					corr = CorrelateTiDBDDLJob(jobs, step.DatabaseName, step.TableName, resume.ExecutionKey)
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

				if cb.PollControl == nil {
					continue
				}
				snap, pErr := cb.PollControl(obsCtx)
				if pErr != nil || snap.SignalSeq <= ackedSeq || snap.ControlSignal == model.SQLExecSignalNone {
					continue
				}
				allowed, reason := CheckTiDBAdminDDLGate(ident, snap.ControlSignal, isDXFAddIdx, hasAdminPriv, corr)
				if !allowed {
					obsMu.Lock()
					if snap.SignalSeq != lastRefusedSeq && len(adminRefusals) < 8 {
						adminRefusals = append(adminRefusals, reason)
						lastRefusedSeq = snap.SignalSeq
					}
					obsMu.Unlock()
					continue
				}
				stmt := buildTiDBAdminDDLCommand(snap.ControlSignal, corr.JobID, snap.BatchSize)
				if stmt == "" {
					continue
				}
				if aErr := sess.ExecAdmin(obsCtx, stmt); aErr != nil {
					obsMu.Lock()
					if snap.SignalSeq != lastRefusedSeq && len(adminRefusals) < 8 {
						adminRefusals = append(adminRefusals, fmt.Sprintf("ADMIN %s DDL JOBS failed: %s", strings.ToUpper(snap.ControlSignal), sanitizeDriverError(aErr)))
						lastRefusedSeq = snap.SignalSeq
					}
					obsMu.Unlock()
					// NEVER ack a failed ADMIN signal!
					continue
				}
				obsMu.Lock()
				ackedSeq = snap.SignalSeq
				if snap.ControlSignal == model.SQLExecSignalPause {
					observedJobRef = fmt.Sprintf("tidb:ddl_job:%d", corr.JobID)
					pausedByAdmin = true
				}
				obsMu.Unlock()
				if snap.ControlSignal == model.SQLExecSignalPause {
					if cb.ReportProgress != nil {
						_ = cb.ReportProgress(obsCtx, BatchedProgressUpdate{
							AckedSignalSeq: snap.SignalSeq,
							ExternalJobRef: fmt.Sprintf("tidb:ddl_job:%d", corr.JobID),
							RecoveryCoords: coords,
						})
					}
					// Cancel local session wait cleanly; TiDB keeps the paused DDL job intact.
					ddlCancel()
					return
				}
			}
		}
	}()

	started := time.Now()
	execErr := sess.ExecDDL(ddlCtx, markedSQL)
	elapsedMs := time.Since(started).Milliseconds()
	obsCancel()
	obsWg.Wait()

	obsMu.Lock()
	jobRef := observedJobRef
	readable := ddlJobsReadable
	refusals := append([]string(nil), adminRefusals...)
	finalAck := ackedSeq
	wasPaused := pausedByAdmin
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

	if wasPaused && jobRef != "" {
		return ExecResult{
			Outcome:        ExecOutcomePaused,
			AckedSignalSeq: finalAck,
			ExternalJobRef: jobRef,
			RecoveryCoords: coords,
			Telemetry:      tel,
		}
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

func resumePinnedTiDBDDLJob(
	execCtx context.Context,
	sess tidbDDLSession,
	ident ServerIdentity,
	step model.SQLExecPlanStep,
	coords *model.SQLExecRecoveryCoords,
	resume TiDBDDLResumeState,
	jobID int64,
	cb BatchedExecCallbacks,
) ExecResult {
	jobRef := fmt.Sprintf("tidb:ddl_job:%d", jobID)
	started := time.Now()
	ackedSeq := resume.AckedSignalSeq
	marker := "ch_exec:" + strings.TrimSpace(resume.ExecutionKey)
	isDXFAddIdx := step.DDLSubKind == TiDBDDLSubAddIndex

	tel := map[string]any{
		"serverFlavor":      ident.Flavor,
		"tidbVersion":       fmt.Sprintf("%d.%d.%d", ident.Major, ident.Minor, ident.Patch),
		"externalJobRef":    jobRef,
		"resumedPinnedJob":  true,
		"ddlJobsObservable": true,
	}

	job, qErr := sess.QueryJobByID(execCtx, jobID)
	if qErr != nil || job == nil {
		return ExecResult{
			Outcome:        ExecOutcomeUnknown,
			AckedSignalSeq: ackedSeq,
			ExternalJobRef: jobRef,
			RecoveryCoords: coords,
			Telemetry:      tel,
			ErrorCode:      model.SQLExecErrCommitAmbiguous,
			ErrorSummary:   fmt.Sprintf("unable to inspect pinned TiDB DDL job %d on resume; manual reconciliation required", jobID),
		}
	}
	if !strings.EqualFold(strings.TrimSpace(job.DBName), strings.TrimSpace(step.DatabaseName)) ||
		!strings.EqualFold(strings.TrimSpace(job.TableName), strings.TrimSpace(step.TableName)) ||
		!strings.Contains(job.Query, marker) {
		return ExecResult{
			Outcome:        ExecOutcomeFailed,
			AckedSignalSeq: ackedSeq,
			ExternalJobRef: jobRef,
			RecoveryCoords: coords,
			Telemetry:      tel,
			ErrorCode:      model.SQLExecErrPlanMismatch,
			ErrorSummary:   fmt.Sprintf("pinned TiDB DDL job %d does not match execution marker or target table", jobID),
		}
	}

	grants, gErr := sess.QueryGrants(execCtx)
	hasAdminPriv := gErr == nil && HasTiDBAdminDDLPrivilege(grants)
	pinnedCorr := TiDBJobCorrelation{
		Unambiguous: true,
		JobID:       jobID,
		State:       job.State,
		RowCount:    job.RowCount,
		MatchCount:  1,
	}

	if isTiDBTerminalDoneState(job.State) {
		tel["durationMs"] = time.Since(started).Milliseconds()
		return ExecResult{
			Outcome:        ExecOutcomeSucceeded,
			AckedSignalSeq: ackedSeq,
			ExternalJobRef: jobRef,
			RecoveryCoords: coords,
			Telemetry:      tel,
			StepResults:    []StepExecResult{{StepOrdinal: step.Ordinal, Status: model.SQLExecStepSucceeded, Telemetry: tel}},
		}
	}
	if isTiDBTerminalCancelledState(job.State) {
		tel["durationMs"] = time.Since(started).Milliseconds()
		return ExecResult{
			Outcome:        ExecOutcomeCancelled,
			AckedSignalSeq: ackedSeq,
			ExternalJobRef: jobRef,
			RecoveryCoords: coords,
			Telemetry:      tel,
			StepResults:    []StepExecResult{{StepOrdinal: step.Ordinal, Status: model.SQLExecStepCancelled, Telemetry: tel}},
			ErrorSummary:   "pinned TiDB DDL job was cancelled",
		}
	}

	// Issue ADMIN RESUME DDL JOBS <jobID> if the pinned job is currently paused.
	if strings.EqualFold(strings.TrimSpace(job.State), "paused") || strings.EqualFold(strings.TrimSpace(job.State), "pausing") {
		allowed, reason := CheckTiDBAdminDDLGate(ident, model.SQLExecSignalResume, isDXFAddIdx, hasAdminPriv, pinnedCorr)
		if !allowed {
			return ExecResult{
				Outcome:        ExecOutcomePaused,
				AckedSignalSeq: ackedSeq,
				ExternalJobRef: jobRef,
				RecoveryCoords: coords,
				Telemetry:      tel,
				ErrorCode:      model.SQLExecErrTargetError,
				ErrorSummary:   reason,
			}
		}
		if rErr := sess.ExecAdmin(execCtx, buildTiDBAdminDDLCommand(model.SQLExecSignalResume, jobID, nil)); rErr != nil {
			return ExecResult{
				Outcome:        ExecOutcomePaused,
				AckedSignalSeq: ackedSeq,
				ExternalJobRef: jobRef,
				RecoveryCoords: coords,
				Telemetry:      tel,
				ErrorCode:      model.SQLExecErrTargetError,
				ErrorSummary:   "ADMIN RESUME DDL JOBS failed: " + sanitizeDriverError(rErr),
			}
		}
		// Ack the pending resume signal now that ADMIN RESUME succeeded.
		if cb.PollControl != nil {
			if snap, pErr := cb.PollControl(execCtx); pErr == nil && snap.ControlSignal == model.SQLExecSignalResume && snap.SignalSeq > ackedSeq {
				ackedSeq = snap.SignalSeq
			}
		}
	}

	// Observe the resumed pinned DDL job until terminal state, re-pause, or disconnect.
	interval := sess.PollInterval()
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var adminRefusals []string
	var lastRefusedSeq uint64
	for {
		select {
		case <-execCtx.Done():
			tel["durationMs"] = time.Since(started).Milliseconds()
			return ExecResult{
				Outcome:        ExecOutcomeUnknown,
				AckedSignalSeq: ackedSeq,
				ExternalJobRef: jobRef,
				RecoveryCoords: coords,
				Telemetry:      tel,
				ErrorCode:      model.SQLExecErrCommitAmbiguous,
				ErrorSummary:   fmt.Sprintf("observation of resumed TiDB DDL job %d interrupted; manual reconciliation required", jobID),
			}
		case <-ticker.C:
			cur, err := sess.QueryJobByID(execCtx, jobID)
			if err != nil || cur == nil {
				tel["durationMs"] = time.Since(started).Milliseconds()
				return ExecResult{
					Outcome:        ExecOutcomeUnknown,
					AckedSignalSeq: ackedSeq,
					ExternalJobRef: jobRef,
					RecoveryCoords: coords,
					Telemetry:      tel,
					ErrorCode:      model.SQLExecErrCommitAmbiguous,
					ErrorSummary:   fmt.Sprintf("lost visibility of resumed TiDB DDL job %d; manual reconciliation required", jobID),
				}
			}
			pinnedCorr.State = cur.State
			pinnedCorr.RowCount = cur.RowCount

			if isTiDBTerminalDoneState(cur.State) {
				tel["durationMs"] = time.Since(started).Milliseconds()
				if len(adminRefusals) > 0 {
					tel["adminGateRefusals"] = adminRefusals
				}
				return ExecResult{
					Outcome:        ExecOutcomeSucceeded,
					AckedSignalSeq: ackedSeq,
					ExternalJobRef: jobRef,
					RecoveryCoords: coords,
					Telemetry:      tel,
					StepResults:    []StepExecResult{{StepOrdinal: step.Ordinal, Status: model.SQLExecStepSucceeded, Telemetry: tel}},
				}
			}
			if isTiDBTerminalCancelledState(cur.State) {
				tel["durationMs"] = time.Since(started).Milliseconds()
				return ExecResult{
					Outcome:        ExecOutcomeCancelled,
					AckedSignalSeq: ackedSeq,
					ExternalJobRef: jobRef,
					RecoveryCoords: coords,
					Telemetry:      tel,
					StepResults:    []StepExecResult{{StepOrdinal: step.Ordinal, Status: model.SQLExecStepCancelled, Telemetry: tel}},
					ErrorSummary:   "resumed TiDB DDL job was cancelled",
				}
			}
			if cb.PollControl == nil {
				continue
			}
			snap, pErr := cb.PollControl(execCtx)
			if pErr != nil || snap.SignalSeq <= ackedSeq || snap.ControlSignal == model.SQLExecSignalNone {
				continue
			}
			if snap.ControlSignal == model.SQLExecSignalResume {
				ackedSeq = snap.SignalSeq
				continue
			}
			allowed, reason := CheckTiDBAdminDDLGate(ident, snap.ControlSignal, isDXFAddIdx, hasAdminPriv, pinnedCorr)
			if !allowed {
				if snap.SignalSeq != lastRefusedSeq && len(adminRefusals) < 8 {
					adminRefusals = append(adminRefusals, reason)
					lastRefusedSeq = snap.SignalSeq
				}
				continue
			}
			stmt := buildTiDBAdminDDLCommand(snap.ControlSignal, jobID, snap.BatchSize)
			if stmt == "" {
				continue
			}
			if aErr := sess.ExecAdmin(execCtx, stmt); aErr != nil {
				if snap.SignalSeq != lastRefusedSeq && len(adminRefusals) < 8 {
					adminRefusals = append(adminRefusals, fmt.Sprintf("ADMIN %s DDL JOBS failed: %s", strings.ToUpper(snap.ControlSignal), sanitizeDriverError(aErr)))
					lastRefusedSeq = snap.SignalSeq
				}
				continue
			}
			ackedSeq = snap.SignalSeq
			if snap.ControlSignal == model.SQLExecSignalPause {
				tel["durationMs"] = time.Since(started).Milliseconds()
				return ExecResult{
					Outcome:        ExecOutcomePaused,
					AckedSignalSeq: ackedSeq,
					ExternalJobRef: jobRef,
					RecoveryCoords: coords,
					Telemetry:      tel,
				}
			}
		}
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
