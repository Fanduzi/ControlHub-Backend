package ddlrunner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
	"github.com/fan/controlhub/internal/sqlexec"
)

const (
	defaultPGRepackSignalPollInterval = 500 * time.Millisecond
	maxPGRepackInspectLineBytes       = 16 * 1024
)

// PGTargetConfig holds parsed PostgreSQL connection parameters extracted from
// an ephemeral sealed DSN in memory. Passwords are NEVER placed on argv or logs.
type PGTargetConfig struct {
	Host        string
	Port        int
	Database    string
	User        string
	Password    string
	SSLMode     string
	SSLRootCert string
}

// ParsePGTargetDSN parses and validates a PostgreSQL execution DSN while
// enforcing CMDB endpoint pinning (anti-drift guarantee matching gh-ost).
func ParsePGTargetDSN(
	dsn, expectedHost string,
	expectedPort int,
	fallbackDB string,
	isProd bool,
	allowLoopback bool,
) (PGTargetConfig, error) {
	var pin *sqlexec.TargetPin
	if strings.TrimSpace(expectedHost) != "" && expectedPort > 0 {
		pin = &sqlexec.TargetPin{
			Host: strings.TrimSpace(expectedHost),
			Port: expectedPort,
		}
	}
	pgCfg, host, port, err := sqlexec.ParseAndHardenPGDSN(
		dsn,
		strings.TrimSpace(fallbackDB),
		sqlexec.DSNPolicy{
			IsProduction: isProd && !allowLoopback,
			SSRF: netprobe.SSRFPolicy{
				AllowPrivate:          true,
				AllowLoopbackForTests: allowLoopback,
			},
			ConnectTimeout: 10 * time.Second,
		},
		pin,
		0,
	)
	if err != nil {
		return PGTargetConfig{}, fmt.Errorf("parse postgresql target dsn: %w", err)
	}
	if strings.TrimSpace(host) == "" || port <= 0 || port > 65535 {
		return PGTargetConfig{}, fmt.Errorf("postgresql target requires explicit TCP host and port")
	}
	dbName := strings.TrimSpace(fallbackDB)
	if dbName == "" {
		dbName = strings.TrimSpace(pgCfg.Database)
	}
	if dbName == "" {
		return PGTargetConfig{}, fmt.Errorf("postgresql target database name is required")
	}
	sslMode, sslRootCert := extractPGSSLParams(dsn)
	if isProd && !allowLoopback && sslMode == "" {
		sslMode = "verify-full"
	}
	return PGTargetConfig{
		Host:        host,
		Port:        port,
		Database:    dbName,
		User:        strings.TrimSpace(pgCfg.User),
		Password:    pgCfg.Password,
		SSLMode:     sslMode,
		SSLRootCert: sslRootCert,
	}, nil
}

func extractPGSSLParams(rawDSN string) (sslMode, sslRootCert string) {
	trimmed := strings.TrimSpace(rawDSN)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		if u, err := url.Parse(trimmed); err == nil {
			q := u.Query()
			sslMode = strings.TrimSpace(q.Get("sslmode"))
			sslRootCert = strings.TrimSpace(q.Get("sslrootcert"))
		}
		return sslMode, sslRootCert
	}
	for _, field := range strings.Fields(trimmed) {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), "'")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "sslmode":
			sslMode = v
		case "sslrootcert":
			sslRootCert = v
		}
	}
	return sslMode, sslRootCert
}

// EscapePGPassField escapes `\` and `:` per libpq `.pgpass` format rules.
func EscapePGPassField(v string) string {
	escaped := strings.ReplaceAll(v, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `:`, `\:`)
	return escaped
}

// WritePGPassFile writes a private 0600 ephemeral PGPASSFILE inside runDir
// (0700) with proper `:` and `\` escaping so PostgreSQL passwords are NEVER
// placed in command-line argv, env dumps, or logs.
func WritePGPassFile(runDir, host string, port int, database, user, password string) (string, error) {
	if strings.TrimSpace(runDir) == "" {
		return "", fmt.Errorf("runDir is required")
	}
	if strings.TrimSpace(host) == "" || port <= 0 || port > 65535 || strings.TrimSpace(database) == "" || strings.TrimSpace(user) == "" {
		return "", fmt.Errorf("pgpass requires host, port, database, and username")
	}
	for _, val := range []string{host, database, user, password} {
		if strings.ContainsAny(val, "\r\n\x00") {
			return "", fmt.Errorf("postgresql connection fields must not contain newlines or NUL bytes")
		}
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return "", fmt.Errorf("create private run dir: %w", err)
	}
	_ = os.Chmod(runDir, 0o700)

	pgpassPath := filepath.Join(runDir, ".pgpass")
	line := fmt.Sprintf(
		"%s:%d:%s:%s:%s\n",
		EscapePGPassField(strings.TrimSpace(host)),
		port,
		EscapePGPassField(strings.TrimSpace(database)),
		EscapePGPassField(strings.TrimSpace(user)),
		EscapePGPassField(password),
	)

	f, err := os.OpenFile(pgpassPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create .pgpass: %w", err)
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		_ = os.Remove(pgpassPath)
		return "", fmt.Errorf("write .pgpass: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(pgpassPath)
		return "", fmt.Errorf("chmod .pgpass: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(pgpassPath)
		return "", fmt.Errorf("close .pgpass: %w", err)
	}
	return pgpassPath, nil
}

// PGRepackArgvInput carries validated parameters for BuildPGRepackArgs.
type PGRepackArgvInput struct {
	Host           string
	Port           int
	Database       string
	Username       string
	SchemaName     string
	TableName      string
	WaitTimeoutSec int
	Jobs           int
	OnlyIndexes    bool
}

// BuildPGRepackArgs constructs a strictly closed argv slice for direct
// exec.CommandContext invocation of pg_repack (NO shell!). Credentials are
// NEVER placed on argv and --no-kill-backend is ALWAYS passed unconditionally.
func BuildPGRepackArgs(in PGRepackArgvInput) ([]string, error) {
	host := strings.TrimSpace(in.Host)
	if host == "" || strings.ContainsAny(host, "\r\n\x00 ") {
		return nil, fmt.Errorf("invalid pg_repack host")
	}
	if in.Port <= 0 || in.Port > 65535 {
		return nil, fmt.Errorf("invalid pg_repack port %d", in.Port)
	}
	dbName := strings.TrimSpace(in.Database)
	if dbName == "" || strings.ContainsAny(dbName, "\r\n\x00") {
		return nil, fmt.Errorf("invalid pg_repack database")
	}
	user := strings.TrimSpace(in.Username)
	if user == "" || strings.ContainsAny(user, "\r\n\x00") {
		return nil, fmt.Errorf("invalid pg_repack username")
	}
	schema := in.SchemaName
	if schema == "" {
		schema = "public"
	}
	if schema == "pg_catalog" || schema == "information_schema" || strings.HasPrefix(schema, "pg_toast") || strings.HasPrefix(schema, "pg_temp") {
		return nil, fmt.Errorf("system schema %q is forbidden for pg_repack", schema)
	}
	quotedTarget, ok := model.FormatPGRepackTarget(schema, in.TableName)
	if !ok {
		return nil, fmt.Errorf("invalid pg_repack target table")
	}
	waitTimeout := in.WaitTimeoutSec
	if waitTimeout == 0 {
		waitTimeout = model.DefaultPGRepackWaitTimeoutSec
	}
	if waitTimeout < model.MinPGRepackWaitTimeoutSec || waitTimeout > model.MaxPGRepackWaitTimeoutSec {
		return nil, fmt.Errorf("waitTimeoutSec must be between %d and %d", model.MinPGRepackWaitTimeoutSec, model.MaxPGRepackWaitTimeoutSec)
	}
	jobs := in.Jobs
	if jobs == 0 {
		jobs = model.DefaultPGRepackJobs
	}
	if jobs < model.MinPGRepackJobs || jobs > model.MaxPGRepackJobs {
		return nil, fmt.Errorf("jobs must be between %d and %d", model.MinPGRepackJobs, model.MaxPGRepackJobs)
	}

	args := []string{
		"--host", host,
		"--port", strconv.Itoa(in.Port),
		"--dbname", dbName,
		"--username", user,
		"--table", quotedTarget,
		"--wait-timeout", strconv.Itoa(waitTimeout),
		"--no-kill-backend",
		"--jobs", strconv.Itoa(jobs),
	}
	if in.OnlyIndexes {
		args = append(args, "--only-indexes")
	}
	return args, nil
}

// PGRepackPrecheckFunc performs live PostgreSQL endpoint/primary/extension/key
// verification before spawning pg_repack.
type PGRepackPrecheckFunc func(ctx context.Context, job model.DDLRunnerClaimedJob) error

// resolvePGRepackTarget extracts the exact PostgreSQL (database, schema, table)
// identity from a claimed pg_repack job without trimming quoted identifier bytes
// and verifies agreement with the approved compiled step.
func resolvePGRepackTarget(job model.DDLRunnerClaimedJob) (dbName, schemaName, tableName, quotedTarget string, err error) {
	if job.Step == nil {
		return "", "", "", "", fmt.Errorf("pg_repack job is missing compiled execution step")
	}
	dbName = strings.TrimSpace(job.DatabaseName)
	if dbName == "" {
		dbName = strings.TrimSpace(job.Step.DatabaseName)
	}
	schemaName = job.Step.SchemaName
	if schemaName == "" {
		schemaName = job.SchemaName
	}
	if schemaName == "" {
		schemaName = "public"
	}
	if job.Step.SchemaName != "" && job.SchemaName != "" && job.Step.SchemaName != job.SchemaName {
		return "", "", "", "", fmt.Errorf("pg_repack schema %q does not match approved step schema %q", job.SchemaName, job.Step.SchemaName)
	}
	tableName = job.Step.TableName
	if tableName == "" {
		tableName = job.TableName
	}
	if job.Step.TableName != "" && job.TableName != "" && job.Step.TableName != job.TableName {
		return "", "", "", "", fmt.Errorf("pg_repack table %q does not match approved step table %q", job.TableName, job.Step.TableName)
	}
	if dbName == "" || tableName == "" {
		return "", "", "", "", fmt.Errorf("pg_repack job is missing target database or table")
	}
	quotedTarget, ok := model.FormatPGRepackTarget(schemaName, tableName)
	if !ok {
		return "", "", "", "", fmt.Errorf("invalid pg_repack target relation identifier")
	}
	if job.Step.ObjectName != "" && job.Step.ObjectName != quotedTarget {
		return "", "", "", "", fmt.Errorf("pg_repack target %s does not match approved step object %s", quotedTarget, job.Step.ObjectName)
	}
	return dbName, schemaName, tableName, quotedTarget, nil
}

// DefaultPGRepackPrecheck verifies target PostgreSQL endpoint identity, primary
// status (NOT pg_is_in_recovery()), pg_repack extension presence, and target
// table PRIMARY KEY / NOT NULL UNIQUE index right before launching pg_repack.
func DefaultPGRepackPrecheck(ctx context.Context, job model.DDLRunnerClaimedJob, allowLoopback bool) error {
	dbName, schemaName, tableName, _, err := resolvePGRepackTarget(job)
	if err != nil {
		return err
	}
	bounds := model.SQLExecPlanBounds{}
	if job.Bounds != nil {
		bounds = *job.Bounds
	}
	isProd := strings.EqualFold(strings.TrimSpace(job.TargetEnvironmentTier), "production")

	pCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	meta, err := sqlexec.InspectPGRepackSafety(
		pCtx,
		job.TargetDSN,
		dbName,
		schemaName,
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
		return fmt.Errorf("live pg_repack precheck failed: %w", err)
	}
	if meta.SchemaName != schemaName || meta.TableName != tableName {
		return fmt.Errorf("inspected relation %q.%q does not match approved target %q.%q", meta.SchemaName, meta.TableName, schemaName, tableName)
	}
	return sqlexec.VerifyPGRepackLiveSafety(meta, bounds)
}

// PGRepackRunOptions controls how RunPGRepackJob executes and reports progress/signals.
type PGRepackRunOptions struct {
	PGRepackBinary        string
	WorkDir               string
	SSLCAFile             string
	SignalPollInterval    time.Duration
	KillGrace             time.Duration
	AllowInsecureLocalDev bool
	Precheck              PGRepackPrecheckFunc
	// PreLaunchRenew forces an immediate fenced lease renewal right after live
	// precheck and before starting the pg_repack subprocess so denied leases,
	// pending operator cancel signals, and active freezes prevent launch.
	PreLaunchRenew func(ctx context.Context) error
	LeaseState     *leaseCoordinator
}

// PGRepackRunResult captures the sanitized outcome of a single pg_repack run.
type PGRepackRunResult struct {
	Outcome         string
	ProgressPercent *float64
	ExternalJobRef  string
	AckedSignalSeq  uint64
	ErrorCode       string
	ErrorSummary    string
	LogTail         string
}

// RunPGRepackJob executes a single claimed pg_repack job using a private 0600
// ephemeral PGPASSFILE, direct closed-argv exec.CommandContext (no shell),
// live progress parsing, and SIGTERM -> SIGKILL process-group teardown on
// cancel, freezeActive, or leaseDeadlineWatchdog cancellation.
func RunPGRepackJob(ctx context.Context, job model.DDLRunnerClaimedJob, opts PGRepackRunOptions) PGRepackRunResult {
	res := PGRepackRunResult{Outcome: model.SQLExecStatusFailed}
	if job.Step == nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = "claimed pg_repack job missing execution step"
		return res
	}

	precheck := opts.Precheck
	if precheck == nil {
		precheck = func(c context.Context, j model.DDLRunnerClaimedJob) error {
			return DefaultPGRepackPrecheck(c, j, opts.AllowInsecureLocalDev)
		}
	}
	if err := precheck(ctx, job); err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = scrubPGRepackText(err.Error(), job.TargetDSN)
		return res
	}

	isProd := strings.EqualFold(strings.TrimSpace(job.TargetEnvironmentTier), "production")
	dbName, schemaName, tableName, _, err := resolvePGRepackTarget(job)
	if err != nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = scrubPGRepackText(err.Error(), job.TargetDSN)
		return res
	}
	targetCfg, err := ParsePGTargetDSN(job.TargetDSN, job.TargetHost, job.TargetPort, dbName, isProd, opts.AllowInsecureLocalDev)
	if err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = scrubPGRepackText(err.Error(), job.TargetDSN)
		return res
	}
	secrets := []string{
		targetCfg.Password,
		EscapePGPassField(targetCfg.Password),
		url.QueryEscape(targetCfg.Password),
		url.PathEscape(targetCfg.Password),
		job.TargetDSN,
	}

	repackBounds := model.SQLExecPGRepackBounds{
		WaitTimeoutSec: model.DefaultPGRepackWaitTimeoutSec,
		Jobs:           model.DefaultPGRepackJobs,
		NoKillBackend:  true,
	}
	if job.Bounds != nil && job.Bounds.PGRepackOptions != nil {
		repackBounds = *job.Bounds.PGRepackOptions
		repackBounds.NoKillBackend = true // always server-forced true
	}

	args, err := BuildPGRepackArgs(PGRepackArgvInput{
		Host:           targetCfg.Host,
		Port:           targetCfg.Port,
		Database:       targetCfg.Database,
		Username:       targetCfg.User,
		SchemaName:     schemaName,
		TableName:      tableName,
		WaitTimeoutSec: int(repackBounds.WaitTimeoutSec),
		Jobs:           int(repackBounds.Jobs),
		OnlyIndexes:    repackBounds.OnlyIndexes,
	})
	if err != nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = scrubPGRepackText(err.Error(), secrets...)
		return res
	}

	// Pre-launch fenced lease gate: force an immediate lease renewal and evaluate
	// cancellation, active freeze, and lease validity right after live precheck
	// and strictly BEFORE spawning pg_repack so zero target work starts if blocked.
	if ctx.Err() != nil {
		if opts.LeaseState != nil && opts.LeaseState.Snapshot().LeaseLost {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_lease_lost"
			res.ErrorSummary = "execution lease expired or lost before pg_repack launch"
			return res
		}
		res.Outcome = model.SQLExecStatusFailed
		res.ErrorCode = "sql_exec_lease_lost"
		res.ErrorSummary = "runner context cancelled before pg_repack launch"
		return res
	}
	if opts.PreLaunchRenew != nil {
		if rErr := opts.PreLaunchRenew(ctx); rErr != nil {
			if (opts.LeaseState != nil && opts.LeaseState.Snapshot().LeaseLost) || IsLeaseLost(rErr) {
				res.Outcome = model.SQLExecStatusUnknown
				res.ErrorCode = "sql_exec_lease_lost"
				res.ErrorSummary = "execution lease denied or lost before pg_repack launch"
				return res
			}
			res.Outcome = model.SQLExecStatusFailed
			res.ErrorCode = "sql_exec_lease_lost"
			res.ErrorSummary = "execution lease renewal failed before pg_repack launch"
			return res
		}
	}
	if opts.LeaseState != nil {
		snap := opts.LeaseState.Snapshot()
		if snap.LeaseLost || !snap.HasValidLease(time.Now().UTC()) {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_lease_lost"
			res.ErrorSummary = "execution lease expired or lost before pg_repack launch"
			return res
		}
		if strings.EqualFold(strings.TrimSpace(snap.ControlSignal), model.SQLExecSignalCancel) {
			opts.LeaseState.SetAckedSignalSeq(snap.SignalSeq)
			res.AckedSignalSeq = snap.SignalSeq
			res.Outcome = model.SQLExecStatusCancelled
			res.ErrorCode = "sql_exec_cancelled"
			res.ErrorSummary = "pg_repack execution cancelled before launch by operator signal"
			return res
		}
		if snap.FreezeActive {
			res.Outcome = model.SQLExecStatusFailed
			res.ErrorCode = model.SQLExecErrFreezeActive
			res.ErrorSummary = "pg_repack execution blocked before launch by an active change freeze window"
			return res
		}
	}

	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey)
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = scrubPGRepackText(err.Error(), secrets...)
		return res
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	pgpassPath, err := WritePGPassFile(runDir, targetCfg.Host, targetCfg.Port, targetCfg.Database, targetCfg.User, targetCfg.Password)
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = scrubPGRepackText(err.Error(), secrets...)
		return res
	}
	defer func() { _ = os.Remove(pgpassPath) }()

	binary := strings.TrimSpace(opts.PGRepackBinary)
	if binary == "" {
		binary = "pg_repack"
	}

	pollInterval := opts.SignalPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPGRepackSignalPollInterval
	}
	killGrace := opts.KillGrace
	if killGrace <= 0 {
		killGrace = defaultProcessKillGrace
	}

	procCtx, cancelProc := context.WithCancel(ctx)
	defer cancelProc()

	cmd := exec.CommandContext(procCtx, binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = buildPGRepackEnv(pgpassPath, targetCfg, opts.SSLCAFile)

	// Give a single coordinated process-group SIGTERM -> KillGrace -> SIGKILL
	// handler exclusive ownership of shutdown so Go's default Process.Kill never
	// races SIGTERM or strands descendant processes on context expiry.
	var stopGroupOnce sync.Once
	stopGroup := func() {
		stopGroupOnce.Do(func() {
			terminateProcessGroup(cmd, killGrace)
		})
	}
	cmd.Cancel = func() error {
		stopGroup()
		return nil
	}
	cmd.WaitDelay = killGrace + 2*time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = "failed to attach pg_repack stdout pipe"
		return res
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = "failed to attach pg_repack stderr pipe"
		return res
	}

	if err := cmd.Start(); err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = formatControlledExitError("pg_repack", "startup", err)
		return res
	}

	extRef := fmt.Sprintf("pg_repack:pid=%d", cmd.Process.Pid)
	res.ExternalJobRef = extRef
	if opts.LeaseState != nil {
		opts.LeaseState.SetExternalJobRef(extRef)
	}

	var (
		progMu        sync.Mutex
		lastPct       *float64
		tracker       pgRepackOutputTracker
		streamReadErr error
		tailBuf       = cappedTailBuffer{limit: maxProcessLogTailBytes}
		readerWG      sync.WaitGroup
	)
	recordLine := func(line string) {
		scrubbed := scrubPGRepackText(line, secrets...)
		if scrubbed != "" {
			_, _ = tailBuf.Write([]byte(scrubbed + "\n"))
		}
		progMu.Lock()
		tracker.Observe(line)
		if pct, ok := parsePGRepackProgressLine(line); ok {
			if lastPct == nil || pct > *lastPct {
				v := pct
				lastPct = &v
				if opts.LeaseState != nil {
					opts.LeaseState.SetTelemetry(&v, nil)
				}
			}
		}
		progMu.Unlock()
	}
	drainStream := func(r io.Reader) {
		defer readerWG.Done()
		br := bufio.NewReaderSize(r, 32*1024)
		var lineBuf []byte
		truncated := false
		flushLine := func() {
			if len(lineBuf) == 0 && !truncated {
				return
			}
			line := string(lineBuf)
			lineBuf = lineBuf[:0]
			truncated = false
			recordLine(line)
		}
		for {
			chunk, isPrefix, readErr := br.ReadLine()
			if len(chunk) > 0 {
				if len(lineBuf) < maxPGRepackInspectLineBytes {
					rem := maxPGRepackInspectLineBytes - len(lineBuf)
					if len(chunk) <= rem {
						lineBuf = append(lineBuf, chunk...)
					} else {
						lineBuf = append(lineBuf, chunk[:rem]...)
						truncated = true
					}
				} else {
					truncated = true
				}
			}
			if !isPrefix && (len(lineBuf) > 0 || truncated) {
				flushLine()
			}
			if readErr != nil {
				if len(lineBuf) > 0 || truncated {
					flushLine()
				}
				if !errors.Is(readErr, io.EOF) {
					progMu.Lock()
					if streamReadErr == nil {
						streamReadErr = readErr
					}
					progMu.Unlock()
					_, _ = io.Copy(io.Discard, br)
				}
				return
			}
		}
	}
	readerWG.Add(2)
	go drainStream(stdoutPipe)
	go drainStream(stderrPipe)

	waitCh := make(chan error, 1)
	go func() {
		readerWG.Wait()
		waitCh <- cmd.Wait()
	}()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var (
		waitErr             error
		reaped              bool
		lastHandledSeq      uint64
		cancelIssued        bool
		freezeAborted       bool
		terminatedByContext bool
	)

	stopSubprocess := func() {
		cancelProc()
		stopGroup()
		select {
		case waitErr = <-waitCh:
			reaped = true
		case <-time.After(killGrace + 2*time.Second):
		}
	}

	for {
		select {
		case waitErr = <-waitCh:
			reaped = true
			goto done
		case <-ctx.Done():
			terminatedByContext = true
			stopSubprocess()
			goto done
		case <-ticker.C:
			if opts.LeaseState == nil {
				continue
			}
			snap := opts.LeaseState.Snapshot()
			if snap.LeaseLost {
				terminatedByContext = true
				stopSubprocess()
				goto done
			}
			if snap.SignalSeq > lastHandledSeq && strings.EqualFold(strings.TrimSpace(snap.ControlSignal), model.SQLExecSignalCancel) {
				cancelIssued = true
				lastHandledSeq = snap.SignalSeq
				opts.LeaseState.SetAckedSignalSeq(lastHandledSeq)
				stopSubprocess()
				goto done
			}
			if snap.FreezeActive {
				freezeAborted = true
				stopSubprocess()
				goto done
			}
		}
	}

done:
	progMu.Lock()
	res.ProgressPercent = lastPct
	snapTracker := tracker
	readErr := streamReadErr
	progMu.Unlock()
	res.AckedSignalSeq = lastHandledSeq
	res.LogTail = scrubPGRepackLogTail(tailBuf.String(), secrets...)

	// Once pg_repack has launched, upstream pg_repack commits the table swap
	// before cleanup and ANALYZE (often silently at default INFO verbosity).
	// Any in-flight interruption (cancel, freeze, lease loss, context expiry) or
	// unreaped shutdown therefore settles to unknown so the DB lock is NOT
	// prematurely released without operator reconciliation.
	if cancelIssued {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_cancelled"
		res.ErrorSummary = "pg_repack execution interrupted in flight by operator cancel signal; inspect table and repack schema state before reconciling"
		return res
	}
	if freezeAborted {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = model.SQLExecErrFreezeActive
		res.ErrorSummary = "pg_repack execution interrupted in flight by active change freeze window; inspect table and repack schema state before reconciling"
		return res
	}

	leaseLost := opts.LeaseState != nil && opts.LeaseState.Snapshot().LeaseLost
	if leaseLost || terminatedByContext {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_lease_lost"
		if leaseLost {
			res.ErrorSummary = "runner lost lease during pg_repack execution; inspect repack schema and table state before retrying"
		} else {
			res.ErrorSummary = "runner interrupted during pg_repack execution; inspect repack schema and table state before retrying"
		}
		return res
	}

	if !reaped {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = "pg_repack subprocess did not exit cleanly before shutdown timeout; inspect table and repack schema state before reconciling"
		return res
	}

	if waitErr == nil {
		if snapTracker.failureAfterSwap {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = snapTracker.diagnosticSummary
			return res
		}
		if snapTracker.skipDetected || snapTracker.failureDetected {
			res.Outcome = model.SQLExecStatusFailed
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = snapTracker.diagnosticSummary
			return res
		}
		if readErr != nil {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = "pg_repack exited 0 but output stream read failed; inspect table and repack schema state before reconciling"
			return res
		}
		if !snapTracker.sawWorkStart {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = "pg_repack exited 0 without confirming table or index repack execution; inspect table state before reconciling"
			return res
		}
		pct100 := 100.0
		res.Outcome = model.SQLExecStatusSucceeded
		res.ProgressPercent = &pct100
		return res
	}

	if snapTracker.enteredSwapOrCleanup {
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = "pg_repack exited with error after entering swap or cleanup phase; inspect table and repack schema state before reconciling"
		return res
	}

	res.Outcome = model.SQLExecStatusFailed
	res.ErrorCode = "sql_exec_failed"
	res.ErrorSummary = formatControlledExitError("pg_repack", "online table reorganization", waitErr)
	return res
}

type pgRepackOutputTracker struct {
	sawWorkStart         bool
	enteredSwapOrCleanup bool
	skipDetected         bool
	failureDetected      bool
	failureAfterSwap     bool
	diagnosticSummary    string
}

func (t *pgRepackOutputTracker) Observe(line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	lower := strings.ToLower(trimmed)

	// 1. Timeout / lock-contention skip diagnostics (real pg_repack 1.5.x with
	// --no-kill-backend exits 0 after skipping a locked relation).
	if strings.Contains(lower, "timed out, do not cancel conflicting backends") ||
		(strings.Contains(lower, "skipping repack") && strings.Contains(lower, "timeout")) ||
		strings.Contains(lower, "canceling statement due to lock timeout") {
		t.skipDetected = true
		if t.diagnosticSummary == "" {
			t.diagnosticSummary = "pg_repack skipped target due to lock wait timeout (--no-kill-backend)"
		}
		return
	}
	if strings.Contains(lower, "skipping repack") ||
		strings.Contains(lower, "skipping index") ||
		(strings.HasPrefix(lower, "warning:") && strings.Contains(lower, "skipping")) {
		t.skipDetected = true
		if t.diagnosticSummary == "" {
			t.diagnosticSummary = "pg_repack skipped requested table or index repack"
		}
		return
	}

	// 2. Failure diagnostics that pg_repack can emit while still exiting 0 (e.g.
	// index creation failures in --only-indexes mode, missing key warnings, or
	// post-swap cleanup errors).
	if strings.Contains(lower, "error with create index") ||
		strings.Contains(lower, "cannot repack") ||
		strings.Contains(lower, "can not repack") ||
		strings.Contains(lower, "must have a primary key") ||
		strings.Contains(lower, "no indexes to repack") ||
		strings.Contains(lower, "repack failed") ||
		strings.Contains(lower, "failed to repack") ||
		strings.HasPrefix(lower, "error:") ||
		strings.HasPrefix(lower, "fatal:") ||
		strings.HasPrefix(lower, "panic:") ||
		strings.Contains(lower, "pg_repack: error:") ||
		(strings.HasPrefix(lower, "warning:") && (strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "unable to") || strings.Contains(lower, "cannot ") || strings.Contains(lower, "timed out"))) {
		t.failureDetected = true
		if t.enteredSwapOrCleanup {
			t.failureAfterSwap = true
		}
		if t.diagnosticSummary == "" {
			if t.enteredSwapOrCleanup {
				t.diagnosticSummary = "pg_repack reported an error after swap or cleanup phase; inspect table and repack schema state before reconciling"
			} else if strings.Contains(lower, "index") {
				t.diagnosticSummary = "pg_repack reported an index repack failure"
			} else {
				t.diagnosticSummary = "pg_repack reported an error during execution"
			}
		}
		return
	}

	// 3. Positive execution / swap-phase tracking.
	if strings.Contains(lower, "swapping") ||
		strings.Contains(lower, "repack_swap") ||
		strings.Contains(lower, "repack_drop") ||
		strings.Contains(lower, "dropping") ||
		strings.Contains(lower, "cleaning up") ||
		strings.Contains(lower, "cleanup") ||
		strings.Contains(lower, "analyzing") ||
		strings.Contains(lower, "analyze ") {
		t.enteredSwapOrCleanup = true
		t.sawWorkStart = true
		return
	}
	if strings.Contains(lower, "repacking table") ||
		strings.Contains(lower, "repacking index") ||
		strings.Contains(lower, "repacking indexes") ||
		strings.Contains(lower, "copying data") ||
		strings.Contains(lower, "initial copy") ||
		strings.Contains(lower, "copying table") ||
		strings.Contains(lower, "creating log table") ||
		strings.Contains(lower, "creating index") ||
		strings.Contains(lower, "rebuilding index") ||
		strings.Contains(lower, "building index") ||
		strings.Contains(lower, "applying log") ||
		strings.Contains(lower, "replaying log") {
		t.sawWorkStart = true
	}
}

func buildPGRepackEnv(pgpassPath string, cfg PGTargetConfig, sslCAFile string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Dir(pgpassPath),
		"TMPDIR=" + filepath.Dir(pgpassPath),
		"PGPASSFILE=" + pgpassPath,
		"PGAPPNAME=controlhub-ddl-runner",
	}
	if strings.TrimSpace(cfg.SSLMode) != "" {
		env = append(env, "PGSSLMODE="+strings.TrimSpace(cfg.SSLMode))
	}
	rootCert := strings.TrimSpace(cfg.SSLRootCert)
	if rootCert == "" {
		rootCert = strings.TrimSpace(sslCAFile)
	}
	if rootCert != "" {
		env = append(env, "PGSSLROOTCERT="+rootCert)
	}
	return env
}

var (
	pgRepackPctRE      = regexp.MustCompile(`(?i)(\d{1,3}(?:\.\d+)?)\s*%`)
	pgRepackRatioRE    = regexp.MustCompile(`\((\d+)\s*/\s*(\d+)\)`)
	pgURIAuthRE        = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s'"]+`)
	pgPasswordKVRE     = regexp.MustCompile(`(?i)\bpassword\s*=\s*(?:'[^']*'|\S+)`)
	pgPassFileLineMask = regexp.MustCompile(`[^\s:]+:\d+:[^\s:]+:[^\s:]+:\S+`)
)

func parsePGRepackProgressLine(line string) (float64, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return 0, false
	}
	if m := pgRepackPctRE.FindStringSubmatch(trimmed); len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			if v < 0 {
				v = 0
			}
			if v > 100 {
				v = 100
			}
			return v, true
		}
	}
	if m := pgRepackRatioRE.FindStringSubmatch(trimmed); len(m) == 3 {
		num, err1 := strconv.ParseFloat(m[1], 64)
		den, err2 := strconv.ParseFloat(m[2], 64)
		if err1 == nil && err2 == nil && den > 0 && num >= 0 && num <= den {
			return (num / den) * 100.0, true
		}
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.Contains(lower, "dropping") || strings.Contains(lower, "cleanup") || strings.Contains(lower, "cleaning up"):
		return 98.0, true
	case strings.Contains(lower, "swapping") || strings.Contains(lower, "swap"):
		return 95.0, true
	case strings.Contains(lower, "applying log") || strings.Contains(lower, "replaying log") || strings.Contains(lower, "replay"):
		return 85.0, true
	case strings.Contains(lower, "creating index") || strings.Contains(lower, "rebuilding index") || strings.Contains(lower, "repacking index") || strings.Contains(lower, "building index"):
		return 65.0, true
	case strings.Contains(lower, "copying data") || strings.Contains(lower, "initial copy") || strings.Contains(lower, "copying table"):
		return 40.0, true
	case strings.Contains(lower, "creating log table") || strings.Contains(lower, "trigger"):
		return 20.0, true
	case strings.Contains(lower, "repacking table"):
		return 10.0, true
	default:
		return 0, false
	}
}

func scrubPGRepackText(raw string, secrets ...string) string {
	s := redactPGRepackSecrets(raw, secrets...)
	return sanitizeRunnerError(s)
}

func scrubPGRepackLogTail(raw string, secrets ...string) string {
	s := redactPGRepackSecrets(raw, secrets...)
	clean := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\t' {
			return ' '
		}
		if r == '\n' {
			return '\n'
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if len(clean) > maxProcessLogTailBytes {
		clean = clean[len(clean)-maxProcessLogTailBytes:]
	}
	return strings.TrimSpace(clean)
}

func redactPGRepackSecrets(raw string, secrets ...string) string {
	s := raw
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	s = pgURIAuthRE.ReplaceAllString(s, "postgresql://[REDACTED]")
	s = pgPasswordKVRE.ReplaceAllString(s, "password=[REDACTED]")
	s = pgPassFileLineMask.ReplaceAllString(s, "[REDACTED_PGPASS]")
	return s
}
