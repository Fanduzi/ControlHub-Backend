package ddlrunner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/sqlexec"
)

const (
	defaultGhostSocketPollInterval = 2 * time.Second
	defaultProcessKillGrace        = 3 * time.Second
	maxProcessLogTailBytes         = 4096
)

// GhostArgvInput carries validated parameters for BuildGhostArgs.
type GhostArgvInput struct {
	Host             string
	Port             int
	Database         string
	Table            string
	AlterClause      string
	MyCNFPath        string
	SocketPath       string
	PostponeFlagPath string
	PanicFlagPath    string
	CutoverRequired  bool
	AllowOnMaster    bool
	ChunkSize        int
	MaxLagMillis     int
	CriticalLoad     string
	TLSConfig        string
	SSLCAFile        string
}

// BuildGhostArgs constructs a strictly closed argv slice for gh-ost v1.1.11.
// Passwords are NEVER placed on argv (always passed via --conf=<0600 .my.cnf>)
// and no shell invocation is ever constructed.
func BuildGhostArgs(in GhostArgvInput) ([]string, error) {
	if strings.TrimSpace(in.Host) == "" || strings.ContainsAny(in.Host, "\r\n\x00 ") {
		return nil, fmt.Errorf("invalid gh-ost host")
	}
	if in.Port <= 0 || in.Port > 65535 {
		return nil, fmt.Errorf("invalid gh-ost port %d", in.Port)
	}
	if strings.TrimSpace(in.Database) == "" || strings.ContainsAny(in.Database, "\r\n\x00`") {
		return nil, fmt.Errorf("invalid gh-ost database")
	}
	if strings.TrimSpace(in.Table) == "" || strings.ContainsAny(in.Table, "\r\n\x00`") {
		return nil, fmt.Errorf("invalid gh-ost table")
	}
	alter := strings.TrimSpace(in.AlterClause)
	if alter == "" || strings.ContainsAny(alter, "\r\n\x00") {
		return nil, fmt.Errorf("invalid gh-ost alter clause")
	}
	if strings.TrimSpace(in.MyCNFPath) == "" || strings.TrimSpace(in.SocketPath) == "" || strings.TrimSpace(in.PanicFlagPath) == "" {
		return nil, fmt.Errorf("gh-ost private file paths are required")
	}
	if in.CutoverRequired && strings.TrimSpace(in.PostponeFlagPath) == "" {
		return nil, fmt.Errorf("postpone-cut-over flag file path is required when cutoverRequired is true")
	}
	if strings.ContainsAny(in.SSLCAFile, "\r\n\x00") {
		return nil, fmt.Errorf("invalid gh-ost ssl-ca path")
	}
	chunkSize := in.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 1000
	}
	maxLag := in.MaxLagMillis
	if maxLag <= 0 {
		maxLag = 2000
	}
	critLoad, err := model.ValidateGhostCriticalLoad(in.CriticalLoad)
	if err != nil {
		return nil, err
	}

	hostTrim := strings.TrimSpace(in.Host)
	assumeMaster := net.JoinHostPort(hostTrim, strconv.Itoa(in.Port))
	args := []string{
		"--conf=" + in.MyCNFPath,
		"--host=" + hostTrim,
		"--port=" + strconv.Itoa(in.Port),
		// P0 #2: Pin gh-ost's write applier strictly to the approved target CI endpoint
		// so gh-ost can NEVER discover and mutate an unreviewed upstream primary.
		"--assume-master-host=" + assumeMaster,
		"--database=" + strings.TrimSpace(in.Database),
		"--table=" + strings.TrimSpace(in.Table),
		"--alter=" + alter,
		"--execute",
		"--serve-socket-file=" + in.SocketPath,
		"--panic-flag-file=" + in.PanicFlagPath,
		"--chunk-size=" + strconv.Itoa(chunkSize),
		"--max-lag-millis=" + strconv.Itoa(maxLag),
		"--critical-load=" + critLoad,
		"--initially-drop-old-table=false",
		"--initially-drop-ghost-table=false",
		"--initially-drop-socket-file",
	}
	if in.CutoverRequired {
		args = append(args, "--postpone-cut-over-flag-file="+in.PostponeFlagPath)
	}
	if in.AllowOnMaster {
		args = append(args, "--allow-on-master")
	}
	switch strings.ToLower(strings.TrimSpace(in.TLSConfig)) {
	case "true", "verify_identity", "verify-identity", "verify_ca", "verify-ca", "preferred":
		args = append(args, "--ssl")
		if ca := strings.TrimSpace(in.SSLCAFile); ca != "" {
			args = append(args, "--ssl-ca="+ca)
		}
	case "skip-verify":
		args = append(args, "--ssl", "--ssl-allow-insecure")
	}
	return args, nil
}

// BuildGhostOrphanGuidance returns sanitized gh-ost shadow/changelog/old table
// inspection instructions for uncertain or aborted runs (zero row data).
func BuildGhostOrphanGuidance(tableName string) *model.SQLExecOrphanTableGuidance {
	tbl := strings.TrimSpace(tableName)
	if tbl == "" {
		tbl = "target"
	}
	ghostTbl := fmt.Sprintf("_%s_gho", tbl)
	changelogTbl := fmt.Sprintf("_%s_ghc", tbl)
	oldTbl := fmt.Sprintf("_%s_del", tbl)
	return &model.SQLExecOrphanTableGuidance{
		GhostTable:     ghostTbl,
		ChangelogTable: changelogTbl,
		OldTable:       oldTbl,
		InspectionHint: fmt.Sprintf("Inspect SHOW TABLES LIKE '_%s_%%' and SHOW CREATE TABLE `%s`; drop leftover %s / %s tables only after verifying cut-over state.", tbl, tbl, ghostTbl, changelogTbl),
	}
}

// GhostPrecheckFunc performs live pre-execution safety verification on the
// target MySQL instance before spawning gh-ost.
type GhostPrecheckFunc func(ctx context.Context, job model.DDLRunnerClaimedJob) error

// DefaultGhostPrecheck runs live target safety checks mirroring all 7
// compile-time mysql_ghost gates before invoking gh-ost.
func DefaultGhostPrecheck(ctx context.Context, job model.DDLRunnerClaimedJob, allowLoopback bool) error {
	if job.Step == nil || strings.TrimSpace(job.Step.RenderedSQL) == "" {
		return fmt.Errorf("mysql_ghost job is missing compiled ALTER statement")
	}
	bounds := model.SQLExecPlanBounds{}
	if job.Bounds != nil {
		bounds = *job.Bounds
	}
	isProd := strings.EqualFold(strings.TrimSpace(job.TargetEnvironmentTier), "production")
	if isProd && !bounds.CutoverRequired {
		return fmt.Errorf("production mysql_ghost execution requires cutoverRequired=true")
	}
	dbName := strings.TrimSpace(job.DatabaseName)
	if dbName == "" {
		dbName = strings.TrimSpace(job.Step.DatabaseName)
	}
	alter, err := sqlexec.ParseMySQLGhostAlter(dbName, job.Step.RenderedSQL)
	if err != nil {
		return err
	}
	tableName := strings.TrimSpace(job.TableName)
	if tableName == "" {
		tableName = alter.Table.Name.String()
	}

	pCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	meta, err := sqlexec.InspectMySQLGhostSafety(
		pCtx,
		job.TargetDSN,
		dbName,
		tableName,
		sqlexec.DSNPolicy{
			IsProduction: isProd && !allowLoopback,
			SSRF: netprobe.SSRFPolicy{
				AllowPrivate:          true,
				AllowLoopbackForTests: allowLoopback,
			},
			ConnectTimeout: 10 * time.Second,
		},
		sqlexec.TargetPin{
			Host: job.TargetHost,
			Port: job.TargetPort,
		},
	)
	if err != nil {
		return fmt.Errorf("live gh-ost precheck failed: %w", err)
	}
	return sqlexec.VerifyMySQLGhostLiveSafety(dbName, alter, meta, bounds, isProd)
}

// GhostRunOptions controls how RunGhostJob executes and reports lease/signal state.
type GhostRunOptions struct {
	GhOstBinary           string
	WorkDir               string
	SSLCAFile             string
	SocketPollInterval    time.Duration
	KillGrace             time.Duration
	AllowInsecureLocalDev bool
	Precheck              GhostPrecheckFunc
	LeaseState            *leaseCoordinator
}

// GhostRunResult captures the sanitized outcome of a single gh-ost run.
type GhostRunResult struct {
	Outcome          string
	ProgressPercent  *float64
	ThrottleState    *model.SQLExecThrottleState
	ExternalJobRef   string
	AckedSignalSeq   uint64
	OrphanGuidance   *model.SQLExecOrphanTableGuidance
	ErrorCode        string
	ErrorSummary     string
	PostponeFlagPath string
	CutoverApproved  bool
}

// RunGhostJob runs a single claimed mysql_ghost job via closed-argv gh-ost
// subprocess execution with isolated process group and strict cut-over gating.
//
// CRITICAL INVARIANT: when cutoverRequired is true, the postpone-cut-over flag
// file is NEVER deleted on error, timeout, SIGTERM, cancel, lease loss, or
// active freeze. It is removed ONLY after receiving a confirmed approve_cutover
// control signal while holding a valid non-expired lease and freezeActive==false.
func RunGhostJob(ctx context.Context, job model.DDLRunnerClaimedJob, opts GhostRunOptions) GhostRunResult {
	res := GhostRunResult{Outcome: model.SQLExecStatusFailed}
	if job.Step == nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = "claimed mysql_ghost job missing execution step"
		return res
	}
	precheck := opts.Precheck
	if precheck == nil {
		precheck = func(c context.Context, j model.DDLRunnerClaimedJob) error {
			return DefaultGhostPrecheck(c, j, opts.AllowInsecureLocalDev)
		}
	}
	if err := precheck(ctx, job); err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	targetCfg, err := ParseMySQLTargetDSN(job.TargetDSN, job.TargetHost, job.TargetPort, job.DatabaseName)
	if err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	bounds := model.SQLExecPlanBounds{
		BatchSize:       1000,
		MaxLagMs:        2000,
		CutoverRequired: true,
		CriticalLoad:    model.DefaultGhostCriticalLoad,
	}
	if job.Bounds != nil {
		bounds = *job.Bounds
	}
	// Defense in depth: production tier ALWAYS enforces manual cut-over postponement.
	if strings.EqualFold(strings.TrimSpace(job.TargetEnvironmentTier), "production") {
		bounds.CutoverRequired = true
	}

	alterClause := strings.TrimSpace(job.Step.GhostAlterClause)
	if alterClause == "" {
		return GhostRunResult{
			Outcome:      model.SQLExecStatusFailed,
			ErrorCode:    "sql_exec_precheck_failed",
			ErrorSummary: "compiled mysql_ghost step is missing ghostAlterClause",
		}
	}

	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey)
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	myCnfPath, err := WriteMyCNF(runDir, targetCfg.User, targetCfg.Password)
	if err != nil {
		_ = os.RemoveAll(runDir)
		res.ErrorCode = "internal_error"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	// Always shred credentials immediately when leaving RunGhostJob.
	defer func() { _ = os.Remove(myCnfPath) }()

	socketPath := filepath.Join(runDir, "gh-ost.sock")
	var shortSockDir string
	if len(socketPath) > 96 {
		if d, dErr := os.MkdirTemp("/tmp", "chdr-s-"); dErr == nil {
			_ = os.Chmod(d, 0o700)
			shortSockDir = d
			socketPath = filepath.Join(d, "g.sock")
		}
	}
	panicFlagPath := filepath.Join(runDir, "panic.flag")
	postponeFlagPath := ""
	preservePostponeFlag := false
	if bounds.CutoverRequired {
		postponeFlagPath = filepath.Join(runDir, "postpone-cutover.flag")
		if err := os.WriteFile(postponeFlagPath, []byte("hold\n"), 0o600); err != nil {
			if shortSockDir != "" {
				_ = os.RemoveAll(shortSockDir)
			}
			_ = os.RemoveAll(runDir)
			res.ErrorCode = "internal_error"
			res.ErrorSummary = sanitizeRunnerError(err.Error())
			return res
		}
		res.PostponeFlagPath = postponeFlagPath
		preservePostponeFlag = true
	}
	defer func() {
		_ = os.Remove(myCnfPath)
		_ = os.Remove(socketPath)
		if shortSockDir != "" {
			_ = os.RemoveAll(shortSockDir)
		}
		_ = os.Remove(panicFlagPath)
		// NEVER delete postponeFlagPath unless cut-over was explicitly approved!
		if !preservePostponeFlag {
			_ = os.RemoveAll(runDir)
		}
	}()

	tableName := strings.TrimSpace(job.TableName)
	if tableName == "" {
		tableName = strings.TrimSpace(job.Step.TableName)
	}
	dbName := strings.TrimSpace(targetCfg.Database)
	if dbName == "" {
		dbName = strings.TrimSpace(job.Step.DatabaseName)
	}

	args, err := BuildGhostArgs(GhostArgvInput{
		Host:             targetCfg.Host,
		Port:             targetCfg.Port,
		Database:         dbName,
		Table:            tableName,
		AlterClause:      alterClause,
		MyCNFPath:        myCnfPath,
		SocketPath:       socketPath,
		PostponeFlagPath: postponeFlagPath,
		PanicFlagPath:    panicFlagPath,
		CutoverRequired:  bounds.CutoverRequired,
		AllowOnMaster:    bounds.AllowOnMaster,
		ChunkSize:        int(bounds.BatchSize),
		MaxLagMillis:     int(bounds.MaxLagMs),
		CriticalLoad:     bounds.CriticalLoad,
		TLSConfig:        targetCfg.TLSConfig,
		SSLCAFile:        opts.SSLCAFile,
	})
	if err != nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	binary := strings.TrimSpace(opts.GhOstBinary)
	if binary == "" {
		binary = "gh-ost"
	}

	cmd := exec.Command(binary, args...)
	cmd.Env = buildSanitizedSubprocessEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var tailBuf cappedTailBuffer
	tailBuf.limit = maxProcessLogTailBytes
	cmd.Stdout = &tailBuf
	cmd.Stderr = &tailBuf

	if err := cmd.Start(); err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = formatControlledExitError("gh-ost", "startup", err)
		return res
	}

	extRef := fmt.Sprintf("gh-ost:pid=%d", cmd.Process.Pid)
	res.ExternalJobRef = extRef
	if opts.LeaseState != nil {
		opts.LeaseState.SetExternalJobRef(extRef)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	sockClient := NewGhostSocketClient(socketPath)
	pollInterval := opts.SocketPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultGhostSocketPollInterval
	}
	killGrace := opts.KillGrace
	if killGrace <= 0 {
		killGrace = defaultProcessKillGrace
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var (
		lastPct        *float64
		lastThrottle   *model.SQLExecThrottleState
		lastHandledSeq uint64
		cancelIssued   bool
		cutoverRemoved bool
		awaitingCut    bool
		pausedState    bool
	)

	handleSignals := func() {
		if opts.LeaseState == nil {
			return
		}
		snap := opts.LeaseState.Snapshot()
		if snap.SignalSeq == 0 || snap.SignalSeq <= lastHandledSeq {
			return
		}
		sig := strings.ToLower(strings.TrimSpace(snap.ControlSignal))
		switch sig {
		case model.SQLExecSignalPause:
			if err := sockClient.Throttle(ctx); err == nil {
				lastHandledSeq = snap.SignalSeq
				pausedState = true
				opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
				opts.LeaseState.SetReportedStatus(model.SQLExecStatusPaused)
			}
		case model.SQLExecSignalResume:
			if err := sockClient.NoThrottle(ctx); err == nil {
				lastHandledSeq = snap.SignalSeq
				pausedState = false
				opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
				if awaitingCut {
					opts.LeaseState.SetReportedStatus(model.SQLExecStatusAwaitingCutover)
				} else {
					opts.LeaseState.SetReportedStatus(model.SQLExecStatusRunning)
				}
			}
		case model.SQLExecSignalThrottleUpdate:
			okAll := true
			if snap.ControlParams != nil && snap.ControlParams.BatchSize != nil && *snap.ControlParams.BatchSize > 0 {
				if err := sockClient.SetChunkSize(ctx, int(*snap.ControlParams.BatchSize)); err != nil {
					okAll = false
				}
			}
			if snap.ControlParams != nil && snap.ControlParams.MaxLagMs != nil && *snap.ControlParams.MaxLagMs > 0 {
				if err := sockClient.SetMaxLagMillis(ctx, int(*snap.ControlParams.MaxLagMs)); err != nil {
					okAll = false
				}
			}
			if okAll {
				lastHandledSeq = snap.SignalSeq
				opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
			}
		case model.SQLExecSignalCancel:
			// NEVER remove postponeFlagPath on cancel! Touch panic flag and issue socket panic.
			cancelIssued = true
			_ = os.WriteFile(panicFlagPath, []byte("cancel\n"), 0o600)
			_ = sockClient.Panic(ctx)
			lastHandledSeq = snap.SignalSeq
			opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
		case model.SQLExecSignalApproveCutover:
			// CRITICAL INVARIANT: ONLY remove postponeFlagPath when ALL hold:
			// 1) ctx is live (no SIGTERM/cancel),
			// 2) no local cancel/pause is active,
			// 3) lease is valid and not expired/lost,
			// 4) live change freeze is NOT active.
			if ctx.Err() != nil || cancelIssued || pausedState || snap.LeaseLost || snap.FreezeActive || !snap.HasValidLease(time.Now().UTC()) {
				return
			}
			if bounds.CutoverRequired && postponeFlagPath != "" && !cutoverRemoved {
				if err := os.Remove(postponeFlagPath); err == nil || errors.Is(err, os.ErrNotExist) {
					cutoverRemoved = true
					preservePostponeFlag = false
					res.CutoverApproved = true
					awaitingCut = false
					lastHandledSeq = snap.SignalSeq
					opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
					opts.LeaseState.SetReportedStatus(model.SQLExecStatusRunning)
				}
			} else {
				lastHandledSeq = snap.SignalSeq
				opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
			}
		}
	}

	pollSocket := func() {
		st, err := sockClient.Status(ctx)
		if err != nil {
			return
		}
		if st.HasPercent {
			pct := st.PercentDone
			lastPct = &pct
		}
		lagMs := st.LagMillis
		batchSz := bounds.BatchSize
		if st.ChunkSize > 0 {
			batchSz = uint32(st.ChunkSize)
		}
		maxLag := bounds.MaxLagMs
		if st.MaxLagMillis > 0 {
			maxLag = uint32(st.MaxLagMillis)
		}
		th := &model.SQLExecThrottleState{
			BatchSize:     batchSz,
			MaxLagMs:      maxLag,
			ObservedLagMs: &lagMs,
			Throttled:     st.Throttled,
			UpdatedAtUTC:  time.Now().UTC().Format(time.RFC3339),
		}
		if st.Throttled {
			th.ThrottleReason = mapGhostThrottleReason(st.State)
		}
		lastThrottle = th
		if opts.LeaseState != nil {
			opts.LeaseState.SetTelemetry(lastPct, lastThrottle)
		}
		if bounds.CutoverRequired && !cutoverRemoved && st.PostponingCutOver {
			awaitingCut = true
			if opts.LeaseState != nil && !pausedState {
				opts.LeaseState.SetReportedStatus(model.SQLExecStatusAwaitingCutover)
			}
		}
	}

	var waitErr error
	var terminatedByContext bool
	for {
		select {
		case waitErr = <-waitCh:
			goto done
		case <-ctx.Done():
			// NEVER delete postponeFlagPath on SIGTERM/cancel/lease-loss!
			terminatedByContext = true
			terminateProcessGroup(cmd, killGrace)
			select {
			case waitErr = <-waitCh:
			case <-time.After(killGrace + time.Second):
			}
			goto done
		case <-ticker.C:
			pollSocket()
			handleSignals()
		}
	}

done:
	res.ProgressPercent = lastPct
	res.ThrottleState = lastThrottle
	res.AckedSignalSeq = lastHandledSeq

	leaseLost := opts.LeaseState != nil && opts.LeaseState.Snapshot().LeaseLost
	if leaseLost || terminatedByContext {
		if cancelIssued && !cutoverRemoved {
			res.Outcome = model.SQLExecStatusCancelled
			res.ErrorCode = "sql_exec_cancelled"
			res.ErrorSummary = "mysql_ghost execution cancelled before cut-over"
			res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
			return res
		}
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_lease_lost"
		if leaseLost {
			res.ErrorSummary = "runner lost lease during mysql_ghost execution; cut-over flag preserved if unapproved; inspect orphan shadow tables"
		} else {
			res.ErrorSummary = "runner interrupted during mysql_ghost execution; cut-over flag preserved if unapproved; inspect orphan shadow tables"
		}
		res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
		return res
	}

	if waitErr == nil {
		if bounds.CutoverRequired && !cutoverRemoved {
			// Process exited 0 even though cut-over was NOT approved — treat conservatively as unknown!
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_uncertain"
			res.ErrorSummary = "gh-ost exited before cut-over approval was granted; inspect table and orphan shadow tables"
			res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
			return res
		}
		pct100 := 100.0
		res.Outcome = model.SQLExecStatusSucceeded
		res.ProgressPercent = &pct100
		return res
	}

	if cancelIssued && !cutoverRemoved {
		res.Outcome = model.SQLExecStatusCancelled
		res.ErrorCode = "sql_exec_cancelled"
		res.ErrorSummary = "mysql_ghost execution cancelled via panic before cut-over"
		res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
		return res
	}

	// If cut-over was already released (or not postponed) and gh-ost failed, the
	// table swap state is uncertain -> fail closed to unknown with orphan guidance.
	// P1 #11: NEVER include raw subprocess stderr/stdout tail in error_summary!
	if cutoverRemoved || !bounds.CutoverRequired {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_uncertain"
		res.ErrorSummary = formatControlledExitError("gh-ost", "cut-over phase", waitErr)
		res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
		return res
	}

	res.Outcome = model.SQLExecStatusFailed
	res.ErrorCode = "sql_exec_failed"
	res.ErrorSummary = formatControlledExitError("gh-ost", "copy phase before cut-over", waitErr)
	res.OrphanGuidance = BuildGhostOrphanGuidance(tableName)
	return res
}

func mapGhostThrottleReason(rawState string) string {
	s := strings.ToLower(strings.TrimSpace(rawState))
	switch {
	case strings.Contains(s, "lag"):
		return model.ThrottleReasonReplicaLag
	case strings.Contains(s, "thread") || strings.Contains(s, "load"):
		return model.ThrottleReasonThreadsRunning
	case strings.Contains(s, "pause") || strings.Contains(s, "flag") || strings.Contains(s, "command") || strings.Contains(s, "operator"):
		return model.ThrottleReasonPausedByOperator
	default:
		return model.ThrottleReasonLagHold
	}
}
