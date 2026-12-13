package ddlrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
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

// rawBinlogvizPlan mirrors BinlogVisualizer v0.48.1+ flashback --plan JSON
// (plan_version: 2). Note: Conflicts.Listed intentionally omits key strings so
// row primary-key PII is NEVER retained after parsing.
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
	// Listed is intentionally NOT decoded so row PK values never enter memory structures.
}

type rawBinlogvizPlanRefusal struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Table  string `json:"table"`
	// Message is intentionally NOT copied verbatim because conflict messages may include PK values.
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

// FlashbackApplyParseResult represents the parsed outcome of piping
// `binlogviz flashback verify` into the stock `mysql` client.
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
	StartFile       string
	StartPos        uint64
	StartGTID       string
	LocalBinlogPath []string
}

// BuildBinlogvizFlashbackArgs builds a closed argv slice for binlogviz flashback
// matching BinlogVisualizer v0.48.1+ flag contracts (ZERO sh -c, ZERO password in argv).
func BuildBinlogvizFlashbackArgs(in BinlogvizArgsInput) ([]string, error) {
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
	if gtids := strings.TrimSpace(in.IncludeGTIDs); gtids != "" {
		args = append(args, "--include-gtids", gtids)
	}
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
	AllowInsecureLocalDev bool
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
// preview from live target binlogs (or archived BinlogServer segments on fallback).
func RunFlashbackPlan(ctx context.Context, job model.DDLRunnerClaimedJob, opts BinlogvizRunOptions) BinlogvizPlanResult {
	res := BinlogvizPlanResult{Outcome: model.SQLExecStatusFailed}
	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey+"-fbplan")
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	summary, _, err := executeFlashbackPlanInDir(ctx, job, runDir, opts)
	if err != nil {
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	res.Outcome = model.SQLExecStatusSucceeded
	res.Plan = &summary
	return res
}

// RunFlashbackApply verifies the pinned flashback plan digest against live state,
// generates the guarded undo SQL, runs `binlogviz flashback verify`, and streams
// the verified script into the stock `mysql` client.
func RunFlashbackApply(ctx context.Context, job model.DDLRunnerClaimedJob, opts BinlogvizRunOptions) BinlogvizApplyResult {
	res := BinlogvizApplyResult{Outcome: model.SQLExecStatusFailed}
	expectedSHA := strings.ToLower(strings.TrimSpace(job.ExpectedFlashbackPlanSHA256))
	if expectedSHA == "" {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = "expectedFlashbackPlanSha256 is required for MySQL flashback rollback"
		return res
	}

	runDir, err := createJobRunDir(opts.WorkDir, job.ExecutionKey+"-fbapply")
	if err != nil {
		res.ErrorCode = "internal_error"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	defer func() { _ = os.RemoveAll(runDir) }()

	plan, sourceCtx, err := executeFlashbackPlanInDir(ctx, job, runDir, opts)
	if err != nil {
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	if plan.WouldRefuse {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = sanitizeRunnerError("binlogviz refused flashback plan: " + plan.RefusalReason)
		return res
	}
	if !strings.EqualFold(plan.PlanSHA256, expectedSHA) {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = "flashback plan digest changed since preview; regenerate flashback plan before rollback"
		return res
	}

	// Step 2: Generate guarded undo SQL to private 0600 file.
	undoArgs, err := BuildBinlogvizFlashbackArgs(sourceCtx.argsInput(false))
	if err != nil {
		res.ErrorCode = "validation_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}
	undoPath := filepath.Join(runDir, "undo.sql")
	if err := runBinlogvizToFile(ctx, binlogvizBin(opts), undoArgs, undoPath); err != nil {
		res.ErrorCode = "sql_exec_failed"
		res.ErrorSummary = sanitizeRunnerError(fmt.Sprintf("generate flashback undo script: %v", err))
		return res
	}

	// Step 3: Verify script integrity via `binlogviz flashback verify <undo.sql> --format json`.
	if err := verifyFlashbackScriptJSON(ctx, binlogvizBin(opts), undoPath); err != nil {
		res.ErrorCode = "sql_exec_precheck_failed"
		res.ErrorSummary = sanitizeRunnerError(err.Error())
		return res
	}

	// Step 4: Pipe `binlogviz flashback verify <undo.sql>` directly into stock `mysql` (ZERO sh -c).
	applyStdout, applyErr := applyVerifiedFlashbackScript(ctx, binlogvizBin(opts), mysqlBin(opts), undoPath, sourceCtx.myCNFPath, sourceCtx.target)
	parsed := ParseBinlogvizApplyOutput(applyStdout)
	if applyErr != nil && parsed.Outcome != model.SQLExecStatusFailed {
		// Ambiguous disconnect or subprocess failure during SQL execution -> fail closed to unknown.
		res.Outcome = model.SQLExecStatusUnknown
		res.ErrorCode = "sql_exec_uncertain"
		res.ErrorSummary = sanitizeRunnerError(fmt.Sprintf("flashback apply terminated uncertainly: %v", applyErr))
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
		res.ErrorCode = "sql_exec_uncertain"
	}
	res.ErrorSummary = parsed.ErrorSummary
	return res
}

type flashbackResolvedSource struct {
	target         MySQLTargetConfig
	myCNFPath      string
	schemaFilePath string
	includeTable   string
	includeGTIDs   string
	sslMode        string
	startFile      string
	startPos       uint64
	startGTID      string
	localFiles     []string
	sourceType     string
}

func (s flashbackResolvedSource) argsInput(plan bool) BinlogvizArgsInput {
	return BinlogvizArgsInput{
		Plan:            plan,
		ConflictMode:    "guard",
		IncludeTable:    s.includeTable,
		IncludeGTIDs:    s.includeGTIDs,
		SchemaFilePath:  s.schemaFilePath,
		SchemaFileDB:    s.target.Database,
		Remote:          len(s.localFiles) == 0,
		DefaultsFile:    s.myCNFPath,
		Host:            s.target.Host,
		Port:            s.target.Port,
		SSLMode:         s.sslMode,
		StartFile:       s.startFile,
		StartPos:        s.startPos,
		StartGTID:       s.startGTID,
		LocalBinlogPath: s.localFiles,
	}
}

func executeFlashbackPlanInDir(ctx context.Context, job model.DDLRunnerClaimedJob, runDir string, opts BinlogvizRunOptions) (model.SQLExecFlashbackPlanSummary, flashbackResolvedSource, error) {
	targetCfg, err := ParseMySQLTargetDSN(job.TargetDSN, job.TargetHost, job.TargetPort, job.DatabaseName)
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, err
	}
	myCNFPath, err := WriteMyCNF(runDir, targetCfg.User, targetCfg.Password)
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, err
	}

	coords := job.RecoveryCoords
	if coords == nil {
		return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, fmt.Errorf("execution is missing MySQL recovery coordinates")
	}

	schemaFilePath := ""
	if strings.TrimSpace(coords.PreSchemaDDL) != "" {
		schemaFilePath = filepath.Join(runDir, "schema.sql")
		schemaBody := strings.TrimSpace(coords.PreSchemaDDL)
		if !strings.HasSuffix(schemaBody, ";") {
			schemaBody += ";"
		}
		if err := os.WriteFile(schemaFilePath, []byte(schemaBody+"\n"), 0o600); err != nil {
			return model.SQLExecFlashbackPlanSummary{}, flashbackResolvedSource{}, fmt.Errorf("write schema file: %w", err)
		}
	}

	includeGTIDs := ""
	if strings.TrimSpace(coords.PreMySQLGTID) != "" && strings.TrimSpace(coords.MySQLGTID) != "" {
		if diff, diffErr := sqlexec.ComputeExecutedGTIDDiff(job.ServerFlavor, coords.PreMySQLGTID, coords.MySQLGTID); diffErr == nil && len(diff) > 0 {
			includeGTIDs = strings.Join(diff, ",")
		}
	}

	includeTable := ""
	if strings.TrimSpace(job.DatabaseName) != "" && strings.TrimSpace(job.TableName) != "" {
		includeTable = strings.TrimSpace(job.DatabaseName) + "." + strings.TrimSpace(job.TableName)
	}

	src := flashbackResolvedSource{
		target:         targetCfg,
		myCNFPath:      myCNFPath,
		schemaFilePath: schemaFilePath,
		includeTable:   includeTable,
		includeGTIDs:   includeGTIDs,
		sslMode:        mapDSNTLSToBinlogvizSSLMode(targetCfg.TLSConfig),
		startFile:      strings.TrimSpace(coords.PreBinlogFile),
		startPos:       coords.PreBinlogPos,
		startGTID:      strings.TrimSpace(coords.PreMySQLGTID),
		sourceType:     model.FlashbackSourceLiveBinlog,
	}

	// Primary path: live remote COM_BINLOG_DUMP from target MySQL.
	remoteArgs, err := BuildBinlogvizFlashbackArgs(src.argsInput(true))
	if err != nil {
		return model.SQLExecFlashbackPlanSummary{}, src, err
	}
	stdout, stderr, runErr := runCommandCapture(ctx, binlogvizBin(opts), remoteArgs)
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
			lOut, lErrOut, lRunErr := runCommandCapture(ctx, binlogvizBin(opts), localArgs)
			if len(bytes.TrimSpace(lOut)) > 0 && bytes.TrimSpace(lOut)[0] == '{' {
				summary, parseErr := SanitizeFlashbackPlanJSON(lOut, model.FlashbackSourceBinlogServer)
				if parseErr == nil {
					return summary, src, nil
				}
			}
			return model.SQLExecFlashbackPlanSummary{}, src, fmt.Errorf("binlogviz local flashback plan failed: %v (%s)", lRunErr, sanitizeRunnerError(string(lErrOut)))
		}
	}

	return model.SQLExecFlashbackPlanSummary{}, src, fmt.Errorf("binlogviz flashback plan failed: %v (%s)", runErr, sanitizeRunnerError(string(stderr)))
}

func mapDSNTLSToBinlogvizSSLMode(tlsCfg string) string {
	switch strings.ToLower(strings.TrimSpace(tlsCfg)) {
	case "false":
		return "disabled"
	case "true", "skip-verify":
		return "required"
	default:
		return "preferred"
	}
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
