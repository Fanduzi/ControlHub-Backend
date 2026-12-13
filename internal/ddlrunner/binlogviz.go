package ddlrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxBinlogServerDownloadFiles = 32
	maxBinlogServerDownloadBytes = 256 << 20 // 256 MiB total cap
	binlogServerHTTPTimeout      = 60 * time.Second
)

var (
	binlogvizCommitCleanRE = regexp.MustCompile(`(?m)^binlogviz:\s+undo committed,\s+(\d+)\s+statements$`)
	binlogvizCommitSkipRE  = regexp.MustCompile(`(?m)^binlogviz:\s+undo committed with skips,\s+(\d+)\s+applied,\s+(\d+)\s+skipped$`)
	binlogvizSkippedOnlyRE = regexp.MustCompile(`(?m)^binlogviz:\s+undo skipped,\s+(\d+)\s+rows$`)
	binlogvizRolledBackRE  = regexp.MustCompile(`(?m)^binlogviz:\s+undo rolled back,\s+no rows changed`)
)

// ErrFlashbackRollbackUnavailable indicates exact session GTIDs or verified
// coordinates required for safe flashback rollback are absent or incomplete.
var ErrFlashbackRollbackUnavailable = errors.New("exact session GTIDs unavailable for flashback rollback")

// rawBinlogvizPlan mirrors BinlogVisualizer v0.48.1+ flashback --plan JSON
// (plan_version: 2). Conflicts.Listed is intentionally NOT decoded so row
// primary-key PII is NEVER retained after parsing.
type rawBinlogvizPlan struct {
	PlanVersion       int                       `json:"plan_version"`
	Experimental      bool                      `json:"experimental"`
	Transactions      int                       `json:"transactions"`
	Rows              int                       `json:"rows"`
	Tables            []rawBinlogvizPlanTable   `json:"tables"`
	ConflictPolicy    string                    `json:"conflict_policy"`
	Conflicts         rawBinlogvizPlanConflicts `json:"conflicts"`
	GuardedStatements int                       `json:"guarded_statements"`
	WouldRefuse       bool                      `json:"would_refuse"`
	Refusal           *rawBinlogvizPlanRefusal  `json:"refusal"`
	Warnings          []rawBinlogvizPlanWarning `json:"warnings"`
}

type rawBinlogvizPlanTable struct {
	Table  string `json:"table"`
	Insert int    `json:"insert"`
	Update int    `json:"update"`
	Delete int    `json:"delete"`
}

type rawBinlogvizPlanConflicts struct {
	Count int `json:"count"`
}

type rawBinlogvizPlanRefusal struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Table  string `json:"table"`
}

type rawBinlogvizPlanWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type rawBinlogvizVerifyJSON struct {
	SchemaVersion int    `json:"schema_version"`
	Command       string `json:"command"`
	OK            bool   `json:"ok"`
	Statements    int    `json:"statements"`
	Digest        string `json:"digest"`
}

// SanitizeFlashbackPlanJSON parses binlogviz flashback --plan JSON (plan_version: 2)
// into a strictly zero-PII SQLExecFlashbackPlanSummary and computes PlanSHA256.
func SanitizeFlashbackPlanJSON(rawJSON []byte, sourceType string) (model.SQLExecFlashbackPlanSummary, error) {
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) == 0 {
		return model.SQLExecFlashbackPlanSummary{}, fmt.Errorf("empty binlogviz flashback plan output")
	}
	var parsed rawBinlogvizPlan
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return model.SQLExecFlashbackPlanSummary{}, fmt.Errorf("decode binlogviz flashback plan json: %w", err)
	}
	if parsed.PlanVersion != 2 {
		return model.SQLExecFlashbackPlanSummary{}, fmt.Errorf("unsupported binlogviz flashback plan_version %d (expected 2)", parsed.PlanVersion)
	}

	tables := make([]model.SQLExecFlashbackPlanTable, 0, len(parsed.Tables))
	var dmlCounts model.SQLExecFlashbackPlanDMLCounts
	for _, t := range parsed.Tables {
		tblName := sanitizeRunnerError(t.Table)
		if tblName == "" {
			continue
		}
		ins := max(t.Insert, 0)
		upd := max(t.Update, 0)
		del := max(t.Delete, 0)
		tables = append(tables, model.SQLExecFlashbackPlanTable{
			Table:  tblName,
			Insert: ins,
			Update: upd,
			Delete: del,
		})
		dmlCounts.Insert += ins
		dmlCounts.Update += upd
		dmlCounts.Delete += del
	}

	warnings := make([]model.SQLExecFlashbackPlanWarning, 0, len(parsed.Warnings))
	for _, w := range parsed.Warnings {
		code := sanitizeRunnerError(w.Code)
		msg := sanitizeRunnerError(w.Message)
		if code == "" && msg == "" {
			continue
		}
		warnings = append(warnings, model.SQLExecFlashbackPlanWarning{
			Code:    code,
			Message: msg,
		})
	}

	conflictMode := strings.ToLower(strings.TrimSpace(parsed.ConflictPolicy))
	if conflictMode == "" {
		conflictMode = "guard"
	}

	src := strings.ToLower(strings.TrimSpace(sourceType))
	if src != model.FlashbackSourceBinlogServer {
		src = model.FlashbackSourceLiveBinlog
	}

	refusalReason := ""
	if parsed.WouldRefuse && parsed.Refusal != nil {
		kind := sanitizeRunnerError(parsed.Refusal.Kind)
		reason := sanitizeRunnerError(parsed.Refusal.Reason)
		switch {
		case kind != "" && reason != "":
			refusalReason = kind + ":" + reason
		case reason != "":
			refusalReason = reason
		case kind != "":
			refusalReason = kind
		default:
			refusalReason = "refused"
		}
	}

	summary := model.SQLExecFlashbackPlanSummary{
		PlanVersion:       parsed.PlanVersion,
		Transactions:      max(parsed.Transactions, 0),
		EstimatedRows:     max(parsed.Rows, 0),
		Tables:            tables,
		DMLCounts:         dmlCounts,
		ConflictMode:      conflictMode,
		ConflictCount:     max(parsed.Conflicts.Count, 0),
		GuardedStatements: max(parsed.GuardedStatements, 0),
		WouldRefuse:       parsed.WouldRefuse,
		RefusalReason:     refusalReason,
		Warnings:          warnings,
		SourceType:        src,
		GeneratedAtUTC:    time.Now().UTC().Format(time.RFC3339),
	}
	summary.PlanSHA256 = model.ComputeFlashbackPlanSHA256(summary)
	return summary, nil
}

// FlashbackApplyParseResult represents the parsed outcome of executing a
// verified binlogviz flashback script via stock `mysql`.
type FlashbackApplyParseResult struct {
	Outcome            string // succeeded, failed, unknown
	RestoredRows       uint64
	SkippedDriftedRows uint64
	Verified           bool
	ErrorSummary       string
}

// ParseBinlogvizApplyOutput strictly parses the exact sentinel lines emitted by
// BinlogVisualizer's verified finish procedure via stock `mysql`.
func ParseBinlogvizApplyOutput(stdout string) FlashbackApplyParseResult {
	if binlogvizRolledBackRE.MatchString(stdout) {
		return FlashbackApplyParseResult{
			Outcome:      model.SQLExecStatusFailed,
			Verified:     false,
			ErrorSummary: "binlogviz flashback apply rolled back cleanly; no rows changed",
		}
	}
	if m := binlogvizCommitCleanRE.FindStringSubmatch(stdout); len(m) == 2 {
		n, _ := strconv.ParseUint(m[1], 10, 64)
		return FlashbackApplyParseResult{
			Outcome:            model.SQLExecStatusSucceeded,
			RestoredRows:       n,
			SkippedDriftedRows: 0,
			Verified:           true,
		}
	}
	if m := binlogvizCommitSkipRE.FindStringSubmatch(stdout); len(m) == 3 {
		applied, _ := strconv.ParseUint(m[1], 10, 64)
		skipped, _ := strconv.ParseUint(m[2], 10, 64)
		return FlashbackApplyParseResult{
			Outcome:            model.SQLExecStatusSucceeded,
			RestoredRows:       applied,
			SkippedDriftedRows: skipped,
			Verified:           true,
		}
	}
	if m := binlogvizSkippedOnlyRE.FindStringSubmatch(stdout); len(m) == 2 {
		skipped, _ := strconv.ParseUint(m[1], 10, 64)
		return FlashbackApplyParseResult{
			Outcome:            model.SQLExecStatusSucceeded,
			RestoredRows:       0,
			SkippedDriftedRows: skipped,
			Verified:           true,
		}
	}
	return FlashbackApplyParseResult{
		Outcome:      model.SQLExecStatusUnknown,
		Verified:     false,
		ErrorSummary: "binlogviz flashback apply exited without a verified commit sentinel",
	}
}

// ResolveFlashbackTLSModes maps a MySQL DSN tls= setting to exact verified
// binlogviz (--ssl-mode) and stock mysql (--ssl-mode=) values without ever
// downgrading verified TLS or permitting unverified TLS on production (P1 #9).
func ResolveFlashbackTLSModes(dsnTLS string, isProduction bool) (binlogvizMode, mysqlMode string, err error) {
	switch strings.ToLower(strings.TrimSpace(dsnTLS)) {
	case "true", "verify_identity", "verify-identity":
		return "verify_identity", "VERIFY_IDENTITY", nil
	case "verify_ca", "verify-ca":
		return "verify_ca", "VERIFY_CA", nil
	case "skip-verify", "required":
		if isProduction {
			return "", "", fmt.Errorf("production flashback requires verified TLS (tls=true, verify_ca, or verify_identity)")
		}
		return "required", "REQUIRED", nil
	case "false", "disabled":
		if isProduction {
			return "", "", fmt.Errorf("production flashback forbids disabled TLS")
		}
		return "disabled", "DISABLED", nil
	case "", "preferred":
		if isProduction {
			return "", "", fmt.Errorf("production flashback requires explicit verified TLS (tls=true, verify_ca, or verify_identity)")
		}
		return "preferred", "PREFERRED", nil
	default:
		return "", "", fmt.Errorf("unsupported MySQL TLS mode %q for flashback", dsnTLS)
	}
}

// BinlogvizArgsInput describes a binlogviz flashback invocation (remote or local files).
type BinlogvizArgsInput struct {
	Plan           bool
	ConflictMode   string
	IncludeTable   string
	IncludeGTIDs   string
	SchemaFilePath string
	SchemaFileDB   string

	// Remote replication dump parameters (mutually exclusive with LocalFiles).
	Remote          bool
	DefaultsFile    string
	Host            string
	Port            int
	SSLMode         string
	SSLCAFile       string
	StartFile       string
	StartPos        uint64
	StartGTID       string
	LocalBinlogPath []string
}

// BuildBinlogvizFlashbackArgs builds a closed argv slice for binlogviz flashback
// matching BinlogVisualizer v0.48.1+ flag contracts (ZERO sh -c, ZERO password
// in argv, MANDATORY --include-gtids).
func BuildBinlogvizFlashbackArgs(in BinlogvizArgsInput) ([]string, error) {
	gtids := strings.TrimSpace(in.IncludeGTIDs)
	if gtids == "" {
		return nil, fmt.Errorf("%w: --include-gtids is required", ErrFlashbackRollbackUnavailable)
	}
	conflict := strings.ToLower(strings.TrimSpace(in.ConflictMode))
	if conflict == "" {
		conflict = "guard"
	}
	args := []string{"flashback", "--conflict", conflict}
	if in.Plan {
		args = append(args, "--plan")
	}
	if tbl := strings.TrimSpace(in.IncludeTable); tbl != "" {
		args = append(args, "--include-table", tbl)
	}
	args = append(args, "--include-gtids", gtids)
	if sf := strings.TrimSpace(in.SchemaFilePath); sf != "" {
		args = append(args, "--schema-file", sf)
		if db := strings.TrimSpace(in.SchemaFileDB); db != "" {
			args = append(args, "--schema-file-db", db)
		}
	}

	if in.Remote {
		if len(in.LocalBinlogPath) > 0 {
			return nil, fmt.Errorf("cannot combine remote flags with local binlog paths")
		}
		if strings.TrimSpace(in.DefaultsFile) == "" || strings.TrimSpace(in.Host) == "" || in.Port <= 0 {
			return nil, fmt.Errorf("remote binlogviz requires defaults-file, host, and port")
		}
		sslMode := strings.ToLower(strings.TrimSpace(in.SSLMode))
		if sslMode == "" {
			sslMode = "preferred"
		}
		args = append(args,
			"--defaults-file", in.DefaultsFile,
			"--host", strings.TrimSpace(in.Host),
			"--port", strconv.Itoa(in.Port),
			"--ssl-mode", sslMode,
		)
		if ca := strings.TrimSpace(in.SSLCAFile); ca != "" && sslMode != "disabled" {
			args = append(args, "--ssl-ca", ca)
		}
		// BinlogVisualizer forbids combining --start-gtid with --start-file/--start-pos.
		if strings.TrimSpace(in.StartFile) != "" {
			pos := in.StartPos
			if pos < 4 {
				pos = 4
			}
			args = append(args, "--start-file", strings.TrimSpace(in.StartFile), "--start-pos", strconv.FormatUint(pos, 10))
		} else if strings.TrimSpace(in.StartGTID) != "" {
			args = append(args, "--start-gtid", strings.TrimSpace(in.StartGTID))
		}
		return args, nil
	}

	if len(in.LocalBinlogPath) == 0 {
		return nil, fmt.Errorf("local binlogviz flashback requires at least one binlog file")
	}
	args = append(args, in.LocalBinlogPath...)
	return args, nil
}

// BinlogvizRunOptions configures binlogviz flashback plan and apply execution.
type BinlogvizRunOptions struct {
	BinlogvizBinary       string
	MySQLBinary           string
	WorkDir               string
	SSLCAFile             string
	AllowInsecureLocalDev bool
	// PreApplyCheck performs a fresh lease, freeze, and cancel-signal check
	// immediately before starting the mysql apply subprocess (P1 #6).
	PreApplyCheck func(ctx context.Context) error
}

// BinlogvizPlanResult wraps RunFlashbackPlan output.
type BinlogvizPlanResult struct {
	Outcome      string
	Plan         *model.SQLExecFlashbackPlanSummary
	ErrorCode    string
	ErrorSummary string
}

// BinlogvizApplyResult wraps RunFlashbackApply output.
type BinlogvizApplyResult struct {
	Outcome      string
	Telemetry    *model.SQLExecRollbackTelemetry
	ErrorCode    string
	ErrorSummary string
}

// RunFlashbackPlan generates a strictly zero-PII flashback --plan --conflict guard
// preview AND streams the deterministic undo script through SHA-256 in memory
// (zero SQL persisted) so artifactSha256 is pinned inside PlanSHA256 (P1 #3).
func RunFlashbackPlan(ctx context.Context, job model.DDLRunnerClaimedJob, opts BinlogvizRunOptions) BinlogvizPlanResult {
	res := BinlogvizPlanResult{Outcome: model.SQLExecStatusFailed}
	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey+"-fbplan")
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = "failed to prepare private runner workspace"
		return res
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	summary, src, err := executeFlashbackPlanInDir(ctx, job, runDir, opts)
	if err != nil {
		if errors.Is(err, ErrFlashbackRollbackUnavailable) {
			res.ErrorCode = model.SQLExecErrRollbackUnavailable
			res.ErrorSummary = err.Error()
			return res
		}
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	if !summary.WouldRefuse {
		undoArgs, aErr := BuildBinlogvizFlashbackArgs(src.argsInput(false))
		if aErr != nil {
			res.ErrorCode = "validation_failed"
			res.ErrorSummary = "failed to construct binlogviz flashback arguments"
			return res
		}
		artifactSHA, hErr := hashBinlogvizOutput(ctx, binlogvizBin(opts), undoArgs)
		if hErr != nil {
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = formatControlledExitError("binlogviz", "flashback artifact digest", hErr)
			return res
		}
		summary.ArtifactSHA256 = artifactSHA
	}
	summary.DatabaseName = src.databaseName
	summary.TableName = src.tableName
	summary.CommittedGTIDs = append([]string(nil), src.committedGTIDs...)
	summary.PlanSHA256 = model.ComputeFlashbackPlanSHA256(summary)

	res.Outcome = model.SQLExecStatusSucceeded
	res.Plan = &summary
	return res
}

// RunFlashbackApply verifies the pinned flashback plan & undo artifact digest
// against live state, writes the verified SQL to a private 0600 file, performs
// a fresh pre-apply lease/freeze/cancel check, and feeds that exact verified
// file directly to the stock `mysql` client (zero pipe deadlock, zero double
// binlog read, zero TOCTOU).
func RunFlashbackApply(ctx context.Context, job model.DDLRunnerClaimedJob, opts BinlogvizRunOptions) BinlogvizApplyResult {
	res := BinlogvizApplyResult{Outcome: model.SQLExecStatusFailed}
	expectedSHA := strings.ToLower(strings.TrimSpace(job.ExpectedFlashbackPlanSHA256))
	if !model.IsValidLowerHex64(expectedSHA) {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = "expectedFlashbackPlanSha256 is required for MySQL flashback rollback"
		return res
	}

	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey+"-fbapply")
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = "failed to prepare private runner workspace"
		return res
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	// Step 1: Re-run --plan --conflict guard and resolve exact source.
	plan, src, err := executeFlashbackPlanInDir(ctx, job, runDir, opts)
	if err != nil {
		if errors.Is(err, ErrFlashbackRollbackUnavailable) {
			res.ErrorCode = model.SQLExecErrRollbackUnavailable
			res.ErrorSummary = err.Error()
			return res
		}
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	if plan.WouldRefuse {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = "binlogviz refused flashback plan: " + plan.RefusalReason
		return res
	}

	// Step 2 (P1 #3): Generate guarded undo SQL ONCE to a private 0600 file while
	// computing its streaming SHA-256 and verifying exact digest match BEFORE apply.
	undoArgs, err := BuildBinlogvizFlashbackArgs(src.argsInput(false))
	if err != nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = "failed to construct binlogviz flashback arguments"
		return res
	}
	undoPath := filepath.Join(runDir, "undo.sql")
	artifactSHA, err := runBinlogvizToFileAndHash(ctx, binlogvizBin(opts), undoArgs, undoPath)
	if err != nil {
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = formatControlledExitError("binlogviz", "undo script generation", err)
		return res
	}
	plan.ArtifactSHA256 = artifactSHA
	plan.DatabaseName = src.databaseName
	plan.TableName = src.tableName
	plan.CommittedGTIDs = append([]string(nil), src.committedGTIDs...)
	plan.PlanSHA256 = model.ComputeFlashbackPlanSHA256(plan)

	if !strings.EqualFold(plan.PlanSHA256, expectedSHA) {
		res.ErrorCode = model.SQLExecErrPlanMismatch
		res.ErrorSummary = "flashback plan or undo artifact digest changed since preview; regenerate flashback plan before rollback"
		return res
	}

	// Step 3: Verify script integrity via `binlogviz flashback verify <undo.sql> --format json`.
	if err := verifyFlashbackScriptJSON(ctx, binlogvizBin(opts), undoPath); err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = formatControlledExitError("binlogviz", "flashback verify", err)
		return res
	}

	// Step 4 (P1 #8): Materialize the verified apply script to a private 0600 file
	// so mysql reads directly from disk with zero producer/consumer pipe deadlock.
	verifiedPath := filepath.Join(runDir, "verified.sql")
	if err := runBinlogvizToFile(ctx, binlogvizBin(opts), []string{"flashback", "verify", undoPath}, verifiedPath); err != nil {
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = formatControlledExitError("binlogviz", "flashback verify render", err)
		return res
	}

	// Step 5 (P1 #6): Fresh pre-apply lease, cancel-signal, and freeze gate RIGHT
	// BEFORE launching mysql so zero rows are touched if cancelled/frozen/expired.
	if ctx.Err() != nil {
		res.ErrorCode = model.SQLExecErrLeaseExpired
		res.ErrorSummary = "runner context cancelled before flashback apply started"
		return res
	}
	if opts.PreApplyCheck != nil {
		if checkErr := opts.PreApplyCheck(ctx); checkErr != nil {
			res.ErrorCode = model.SQLExecErrFreezeActive
			if errors.Is(checkErr, context.Canceled) || IsLeaseLost(checkErr) {
				res.ErrorCode = model.SQLExecErrLeaseExpired
			}
			res.ErrorSummary = sanitizeRunnerError(checkErr.Error())
			return res
		}
	}

	// Step 6 (P1 #8 & #9): Execute verified 0600 file directly via stock mysql with
	// exact verified TLS settings. Once mysql starts, interruption fails closed to unknown!
	applyStdout, mysqlStarted, applyErr := applyVerifiedFileWithMySQL(ctx, mysqlBin(opts), verifiedPath, src.myCNFPath, src.target, src.mysqlSSLMode, src.sslCAFile)
	parsed := ParseBinlogvizApplyOutput(applyStdout)
	if applyErr != nil {
		if parsed.Outcome == model.SQLExecStatusFailed {
			res.Outcome = model.SQLExecStatusFailed
			res.ErrorCode = "sql_exec_failed"
			res.ErrorSummary = parsed.ErrorSummary
			return res
		}
		if mysqlStarted {
			res.Outcome = model.SQLExecStatusUnknown
			res.ErrorCode = model.SQLExecErrCommitAmbiguous
			res.ErrorSummary = formatControlledExitError("mysql", "flashback apply", applyErr)
			return res
		}
		res.Outcome = model.SQLExecStatusFailed
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = formatControlledExitError("mysql", "flashback startup", applyErr)
		return res
	}

	res.Outcome = parsed.Outcome
	if parsed.Outcome == model.SQLExecStatusSucceeded {
		res.Telemetry = &model.SQLExecRollbackTelemetry{
			RestoredRows:        parsed.RestoredRows,
			SkippedDriftedRows:  parsed.SkippedDriftedRows,
			FailedRows:          0,
			Verified:            parsed.Verified,
			SourceType:          plan.SourceType,
			FlashbackPlanSHA256: plan.PlanSHA256,
			RolledBackAtUTC:     time.Now().UTC().Format(time.RFC3339),
		}
		return res
	}
	res.ErrorCode = "sql_exec_failed"
	if parsed.Outcome == model.SQLExecStatusUnknown {
		res.ErrorCode = model.SQLExecErrCommitAmbiguous
	}
	res.ErrorSummary = parsed.ErrorSummary
	return res
}

type flashbackResolvedSource struct {
	target          MySQLTargetConfig
	myCNFPath       string
	schemaFilePath  string
	databaseName    string
	tableName       string
	includeTable    string
	committedGTIDs  []string
	includeGTIDs    string
	binlogvizSSLMod string
	mysqlSSLMode    string
	sslCAFile       string
	startFile       string
	startPos        uint64
	startGTID       string
	localFiles      []string
	sourceType      string
}

func (s flashbackResolvedSource) argsInput(plan bool) BinlogvizArgsInput {
	return BinlogvizArgsInput{
		Plan:            plan,
		ConflictMode:    "guard",
		IncludeTable:    s.includeTable,
		IncludeGTIDs:    s.includeGTIDs,
		SchemaFilePath:  s.schemaFilePath,
		SchemaFileDB:    s.databaseName,
		Remote:          len(s.localFiles) == 0,
		DefaultsFile:    s.myCNFPath,
		Host:            s.target.Host,
		Port:            s.target.Port,
		SSLMode:         s.binlogvizSSLMod,
		SSLCAFile:       s.sslCAFile,
		StartFile:       s.startFile,
		StartPos:        s.startPos,
		StartGTID:       s.startGTID,
		LocalBinlogPath: s.localFiles,
	}
}

func executeFlashbackPlanInDir(ctx context.Context, job model.DDLRunnerClaimedJob, runDir string, opts BinlogvizRunOptions) (model.SQLExecFlashbackPlanSummary, flashbackResolvedSource, error) {
	// P0 #1: STRICTLY require verified per-transaction exact GTIDs captured on
	// the executing connection; NEVER omit --include-gtids or diff global GTID sets.
	coords := job.RecoveryCoords
	if coords == nil || coords.CoordinatesIncomplete || coords.GTIDScope != model.GTIDScopeSessionExact || len(coords.CommittedGTIDs) == 0 {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, ErrFlashbackRollbackUnavailable
	}
	cleanGTIDs := make([]string, 0, len(coords.CommittedGTIDs))
	for _, g := range coords.CommittedGTIDs {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n,;") {
			return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, ErrFlashbackRollbackUnavailable
		}
		cleanGTIDs = append(cleanGTIDs, trimmed)
	}

	targetCfg, err := ParseMySQLTargetDSN(job.TargetDSN, job.TargetHost, job.TargetPort, job.DatabaseName)
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, fmt.Errorf("invalid target MySQL connection configuration")
	}

	isProd := strings.EqualFold(strings.TrimSpace(job.TargetEnvironmentTier), "production") && !opts.AllowInsecureLocalDev
	bvSSL, mySSL, err := ResolveFlashbackTLSModes(targetCfg.TLSConfig, isProd)
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, err
	}

	myCNFPath, err := WriteMyCNF(runDir, targetCfg.User, targetCfg.Password)
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, fmt.Errorf("failed to write private mysql option file")
	}

	schemaFilePath := ""
	if strings.TrimSpace(coords.PreSchemaDDL) != "" {
		schemaFilePath = filepath.Join(runDir, "schema.sql")
		schemaBody := strings.TrimSpace(coords.PreSchemaDDL)
		if !strings.HasSuffix(schemaBody, ";") {
			schemaBody += ";"
		}
		if err := os.WriteFile(schemaFilePath, []byte(schemaBody+"\n"), 0o600); err != nil {
			return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, fmt.Errorf("failed to write schema snapshot file")
		}
	}

	dbName := strings.TrimSpace(job.DatabaseName)
	if dbName == "" {
		dbName = strings.TrimSpace(targetCfg.Database)
	}
	tblName := strings.TrimSpace(job.TableName)
	includeTable := ""
	if dbName != "" && tblName != "" {
		includeTable = dbName + "." + tblName
	}

	src := flashbackResolvedSource{
		target:          targetCfg,
		myCNFPath:       myCNFPath,
		schemaFilePath:  schemaFilePath,
		databaseName:    dbName,
		tableName:       tblName,
		includeTable:    includeTable,
		committedGTIDs:  cleanGTIDs,
		includeGTIDs:    strings.Join(cleanGTIDs, ","),
		binlogvizSSLMod: bvSSL,
		mysqlSSLMode:    mySSL,
		sslCAFile:       strings.TrimSpace(opts.SSLCAFile),
		startFile:       strings.TrimSpace(coords.PreBinlogFile),
		startPos:        coords.PreBinlogPos,
		startGTID:       strings.TrimSpace(coords.PreMySQLGTID),
		sourceType:      model.FlashbackSourceLiveBinlog,
	}

	// Primary path: live remote COM_BINLOG_DUMP from target MySQL.
	remoteArgs, err := BuildBinlogvizFlashbackArgs(src.argsInput(true))
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, src, err
	}
	stdout, runErr := runCommandCaptureStdout(ctx, binlogvizBin(opts), remoteArgs)
	if len(bytes.TrimSpace(stdout)) > 0 && bytes.TrimSpace(stdout)[0] == '{' {
		summary, parseErr := SanitizeFlashbackPlanJSON(stdout, model.FlashbackSourceLiveBinlog)
		if parseErr == nil {
			return summary, src, nil
		}
	}

	// Fallback path: archived segments from BinlogServer when configured.
	if runErr != nil && job.BinlogServer != nil && strings.TrimSpace(job.BinlogServer.BaseURL) != "" {
		localFiles, fbErr := FetchBinlogServerSegments(ctx, *job.BinlogServer, coords.PreBinlogFile, filepath.Join(runDir, "binlogs"), opts.AllowInsecureLocalDev)
		if fbErr == nil && len(localFiles) > 0 {
			src.localFiles = localFiles
			src.sourceType = model.FlashbackSourceBinlogServer
			localArgs, aErr := BuildBinlogvizFlashbackArgs(src.argsInput(true))
			if aErr != nil {
				return model.SQLExecFlashbackPlanSummary{}, src, aErr
			}
			lOut, lRunErr := runCommandCaptureStdout(ctx, binlogvizBin(opts), localArgs)
			if len(bytes.TrimSpace(lOut)) > 0 && bytes.TrimSpace(lOut)[0] == '{' {
				summary, parseErr := SanitizeFlashbackPlanJSON(lOut, model.FlashbackSourceBinlogServer)
				if parseErr == nil {
					return summary, src, nil
				}
			}
			return model.SQLExecFlashbackPlanSummary{}, src, errors.New(formatControlledExitError("binlogviz", "archived flashback plan", lRunErr))
		}
	}

	return model.SQLExecFlashbackPlanSummary{}, src, errors.New(formatControlledExitError("binlogviz", "flashback plan", runErr))
}

func binlogvizBin(opts BinlogvizRunOptions) string {
	if b := strings.TrimSpace(opts.BinlogvizBinary); b != "" {
		return b
	}
	return "binlogviz"
}

func mysqlBin(opts BinlogvizRunOptions) string {
	if b := strings.TrimSpace(opts.MySQLBinary); b != "" {
		return b
	}
	return "mysql"
}
