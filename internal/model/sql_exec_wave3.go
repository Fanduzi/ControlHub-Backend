package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Wave 3 pull-based DDL runner and binlogviz flashback constants.
const (
	DDLRunnerStatusActive   = "active"
	DDLRunnerStatusDraining = "draining"
	DDLRunnerStatusRevoked  = "revoked"

	DDLRunnerModeMySQLGhost         = "mysql_ghost"
	DDLRunnerModeBinlogVizFlashback = "binlogviz_flashback"
	DDLRunnerModePGRepack           = "pg_repack"

	DDLRunnerJobKindMySQLGhost     = "mysql_ghost"
	DDLRunnerJobKindFlashbackPlan  = "binlogviz_flashback_plan"
	DDLRunnerJobKindFlashbackApply = "binlogviz_flashback_apply"
	DDLRunnerJobKindPGRepack       = "pg_repack"

	MinPGRepackWaitTimeoutSec     = 10
	DefaultPGRepackWaitTimeoutSec = 60
	MaxPGRepackWaitTimeoutSec     = 300
	MinPGRepackJobs               = 1
	DefaultPGRepackJobs           = 1
	MaxPGRepackJobs               = 4

	DDLRunnerTokenPrefix = "chdr_"
	DDLRunnerTokenHexLen = 64

	MaxDDLRunnerNameLen               = 128
	MaxDDLRunnerAllowedResources      = 128
	MaxDDLRunnerImageDigestLen        = 128
	MinDDLRunnerTokenGraceMinutes     = 1
	DefaultDDLRunnerTokenGraceMinutes = 15
	MaxDDLRunnerTokenGraceMinutes     = 60

	DefaultGhostCriticalLoad = "Threads_running=50"
	MaxGhostCriticalLoadLen  = 128

	FlashbackSourceLiveBinlog   = "live_binlog"
	FlashbackSourceBinlogServer = "binlog_server"

	GTIDScopeSessionExact = "session_exact"
	GTIDScopeServerGlobal = "server_global"

	DDLRunnerImageDigestHeader = "X-ControlHub-Runner-Image-Digest"
)

var (
	ddlRunnerImageDigestRE = regexp.MustCompile(`^(sha256:[a-f0-9]{64}|[A-Za-z0-9][A-Za-z0-9._:@/-]{0,127})$`)
	ghostCriticalLoadRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[1-9][0-9]*(,[A-Za-z_][A-Za-z0-9_]*=[1-9][0-9]*)*$`)
)

// ValidateDDLRunnerStatus validates the closed db_ddl_runners.status enum.
func ValidateDDLRunnerStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DDLRunnerStatusActive:
		return DDLRunnerStatusActive, nil
	case DDLRunnerStatusDraining:
		return DDLRunnerStatusDraining, nil
	case DDLRunnerStatusRevoked:
		return DDLRunnerStatusRevoked, nil
	default:
		return "", fmt.Errorf("status must be one of active, draining, revoked")
	}
}

// ValidateDDLRunnerAllowedModes validates and deduplicates runner execution modes.
func ValidateDDLRunnerAllowedModes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("allowedModes must contain at least one runner mode")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		mode := strings.ToLower(strings.TrimSpace(entry))
		switch mode {
		case DDLRunnerModeMySQLGhost, DDLRunnerModeBinlogVizFlashback, DDLRunnerModePGRepack:
		default:
			return nil, fmt.Errorf("allowedModes entry %q must be one of mysql_ghost, binlogviz_flashback, pg_repack", entry)
		}
		if _, dup := seen[mode]; dup {
			continue
		}
		seen[mode] = struct{}{}
		out = append(out, mode)
	}
	return out, nil
}

// ValidateDDLRunnerAllowedResourceIDs validates and deduplicates positive database_instance resource IDs.
func ValidateDDLRunnerAllowedResourceIDs(raw []uint64) ([]uint64, error) {
	if len(raw) == 0 || len(raw) > MaxDDLRunnerAllowedResources {
		return nil, fmt.Errorf("allowedResourceIds must contain between 1 and %d resource IDs", MaxDDLRunnerAllowedResources)
	}
	seen := make(map[uint64]struct{}, len(raw))
	out := make([]uint64, 0, len(raw))
	for _, id := range raw {
		if id == 0 {
			return nil, fmt.Errorf("allowedResourceIds entries must be positive")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// ValidateDDLRunnerImageDigest validates an optional pinned container image digest.
func ValidateDDLRunnerImageDigest(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > MaxDDLRunnerImageDigestLen || !ddlRunnerImageDigestRE.MatchString(trimmed) {
		return "", fmt.Errorf("pinnedImageDigest must be empty or a valid container digest (e.g. sha256:<64-hex>)")
	}
	return trimmed, nil
}

// ValidateGhostCriticalLoad validates a gh-ost --critical-load metric threshold list
// such as "Threads_running=50" or "Threads_running=50,Threads_connected=200".
func ValidateGhostCriticalLoad(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultGhostCriticalLoad, nil
	}
	if len(trimmed) > MaxGhostCriticalLoadLen || !ghostCriticalLoadRE.MatchString(trimmed) {
		return "", fmt.Errorf("criticalLoad must match Metric=PositiveInt (e.g. Threads_running=50)")
	}
	return trimmed, nil
}

// IsValidDDLRunnerToken reports whether raw is a syntactically valid chdr_<64-hex> token.
func IsValidDDLRunnerToken(raw string) bool {
	if !strings.HasPrefix(raw, DDLRunnerTokenPrefix) {
		return false
	}
	return IsValidLowerHex64(strings.TrimPrefix(raw, DDLRunnerTokenPrefix))
}

// SQLExecPGRepackOptions carries caller-supplied bounded parameters for a
// controlled pg_repack execution plan. NoKillBackend is ALWAYS server-forced true.
type SQLExecPGRepackOptions struct {
	TargetTable    string  `json:"targetTable,omitempty"`
	OnlyIndexes    bool    `json:"onlyIndexes,omitempty"`
	WaitTimeoutSec *uint32 `json:"waitTimeoutSec,omitempty"`
	Jobs           *uint32 `json:"jobs,omitempty"`
	NoKillBackend  *bool   `json:"noKillBackend,omitempty"`
}

// SQLExecPGRepackBounds stores immutable server-validated pg_repack bounds
// pinned into change_sql_execution_plans.bounds_json.
type SQLExecPGRepackBounds struct {
	OnlyIndexes    bool   `json:"onlyIndexes"`
	WaitTimeoutSec uint32 `json:"waitTimeoutSec"`
	Jobs           uint32 `json:"jobs"`
	NoKillBackend  bool   `json:"noKillBackend"`
}

// DBDDLRunnerToolVersions stores sanitized runner/tool version metadata reported via heartbeat.
type DBDDLRunnerToolVersions struct {
	RunnerVersion    string `json:"runnerVersion,omitempty"`
	GhOstVersion     string `json:"ghOstVersion,omitempty"`
	BinlogVizVersion string `json:"binlogvizVersion,omitempty"`
	PgRepackVersion  string `json:"pgRepackVersion,omitempty"`
	ImageDigest      string `json:"imageDigest,omitempty"`
}

// DBDDLRunner is the non-secret public metadata of a registered pull-mode DDL runner.
// It NEVER exposes token_hash, previous_token_hash, or plaintext bearer tokens.
type DBDDLRunner struct {
	ID                     uint64                   `json:"id"`
	Name                   string                   `json:"name"`
	RunnerKey              string                   `json:"runnerKey"`
	ScopeEnvironmentID     *uint64                  `json:"scopeEnvironmentId"`
	AllowedResourceIDs     []uint64                 `json:"allowedResourceIds"`
	AllowedModes           []string                 `json:"allowedModes"`
	PinnedImageDigest      string                   `json:"pinnedImageDigest"`
	ToolVersions           *DBDDLRunnerToolVersions `json:"toolVersions,omitempty"`
	LastHeartbeatAt        *time.Time               `json:"lastHeartbeatAt"`
	PreviousTokenExpiresAt *time.Time               `json:"previousTokenExpiresAt,omitempty"`
	Status                 string                   `json:"status"`
	Version                uint64                   `json:"version"`
	CreatedByUserID        uint64                   `json:"createdByUserId"`
	UpdatedByUserID        *uint64                  `json:"updatedByUserId"`
	CreatedAt              time.Time                `json:"createdAt"`
	UpdatedAt              time.Time                `json:"updatedAt"`
}

// DBDDLRunnerRecord is the internal persistence aggregate holding token hashes (never JSON-serialized).
type DBDDLRunnerRecord struct {
	DBDDLRunner
	TokenHash         string  `json:"-"`
	PreviousTokenHash *string `json:"-"`
}

// DBDDLRunnerListResponse wraps GET /admin/db-ddl-runners.
type DBDDLRunnerListResponse struct {
	Items []DBDDLRunner `json:"items"`
}

// DBDDLRunnerCreateRequest is the payload for POST /admin/db-ddl-runners.
type DBDDLRunnerCreateRequest struct {
	Name               string   `json:"name"`
	ScopeEnvironmentID *uint64  `json:"scopeEnvironmentId,omitempty"`
	AllowedResourceIDs []uint64 `json:"allowedResourceIds"`
	AllowedModes       []string `json:"allowedModes"`
	PinnedImageDigest  string   `json:"pinnedImageDigest,omitempty"`
}

// DBDDLRunnerUpdateRequest is the payload for PUT /admin/db-ddl-runners/{id}.
type DBDDLRunnerUpdateRequest struct {
	Status             *string   `json:"status,omitempty"`
	AllowedResourceIDs *[]uint64 `json:"allowedResourceIds,omitempty"`
	AllowedModes       *[]string `json:"allowedModes,omitempty"`
	PinnedImageDigest  *string   `json:"pinnedImageDigest,omitempty"`
	ExpectedVersion    *uint64   `json:"expectedVersion,omitempty"`
}

// DBDDLRunnerRotateTokenRequest is the payload for POST /admin/db-ddl-runners/{id}/rotate-token.
type DBDDLRunnerRotateTokenRequest struct {
	GraceMinutes *int `json:"graceMinutes,omitempty"`
}

// DBDDLRunnerIssueResponse is returned ONCE on create or token rotation (Cache-Control: no-store).
type DBDDLRunnerIssueResponse struct {
	Runner                 DBDDLRunner `json:"runner"`
	Token                  string      `json:"token"`
	PreviousTokenExpiresAt *time.Time  `json:"previousTokenExpiresAt,omitempty"`
}

// SQLExecFlashbackPlanTable records per-table DML counts reversed by binlogviz flashback.
type SQLExecFlashbackPlanTable struct {
	Table  string `json:"table"`
	Insert int    `json:"insert"`
	Update int    `json:"update"`
	Delete int    `json:"delete"`
}

// SQLExecFlashbackPlanDMLCounts aggregates total reversed DML operations across tables.
type SQLExecFlashbackPlanDMLCounts struct {
	Insert int `json:"insert"`
	Update int `json:"update"`
	Delete int `json:"delete"`
}

// SQLExecFlashbackPlanWarning records one sanitized non-PII binlogviz warning.
type SQLExecFlashbackPlanWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SQLExecFlashbackPlanSummary holds strictly sanitized zero-PII binlogviz
// flashback --plan (plan_version: 2) output pinned before rollback approval.
// Raw row values, PK conflict values, and SQL statements are NEVER stored here.
type SQLExecFlashbackPlanSummary struct {
	PlanVersion       int                           `json:"planVersion"`
	PlanSHA256        string                        `json:"planSha256"`
	ArtifactSHA256    string                        `json:"artifactSha256,omitempty"`
	DatabaseName      string                        `json:"databaseName,omitempty"`
	TableName         string                        `json:"tableName,omitempty"`
	CommittedGTIDs    []string                      `json:"committedGtids,omitempty"`
	Transactions      int                           `json:"transactions"`
	EstimatedRows     int                           `json:"estimatedRows"`
	Tables            []SQLExecFlashbackPlanTable   `json:"tables"`
	DMLCounts         SQLExecFlashbackPlanDMLCounts `json:"dmlCounts"`
	ConflictMode      string                        `json:"conflictMode"`
	ConflictCount     int                           `json:"conflictCount"`
	GuardedStatements int                           `json:"guardedStatements"`
	WouldRefuse       bool                          `json:"wouldRefuse"`
	RefusalReason     string                        `json:"refusalReason,omitempty"`
	Warnings          []SQLExecFlashbackPlanWarning `json:"warnings"`
	SourceType        string                        `json:"sourceType"`
	GeneratedAtUTC    string                        `json:"generatedAtUtc,omitempty"`
}

// ComputeFlashbackPlanSHA256 deterministically hashes the sanitized plan summary
// together with the exact undo script artifact SHA-256, target database/table,
// and exact committed GTIDs (excluding timestamps and self-digest) for strict
// anti-TOCTOU rollback verification.
func ComputeFlashbackPlanSHA256(s SQLExecFlashbackPlanSummary) string {
	type canonical struct {
		PlanVersion       int                           `json:"planVersion"`
		ArtifactSHA256    string                        `json:"artifactSha256,omitempty"`
		DatabaseName      string                        `json:"databaseName,omitempty"`
		TableName         string                        `json:"tableName,omitempty"`
		CommittedGTIDs    []string                      `json:"committedGtids,omitempty"`
		Transactions      int                           `json:"transactions"`
		EstimatedRows     int                           `json:"estimatedRows"`
		Tables            []SQLExecFlashbackPlanTable   `json:"tables"`
		DMLCounts         SQLExecFlashbackPlanDMLCounts `json:"dmlCounts"`
		ConflictMode      string                        `json:"conflictMode"`
		ConflictCount     int                           `json:"conflictCount"`
		GuardedStatements int                           `json:"guardedStatements"`
		WouldRefuse       bool                          `json:"wouldRefuse"`
		RefusalReason     string                        `json:"refusalReason,omitempty"`
		SourceType        string                        `json:"sourceType"`
	}
	tables := s.Tables
	if tables == nil {
		tables = []SQLExecFlashbackPlanTable{}
	}
	gtids := make([]string, 0, len(s.CommittedGTIDs))
	for _, g := range s.CommittedGTIDs {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			gtids = append(gtids, trimmed)
		}
	}
	raw, _ := json.Marshal(canonical{
		PlanVersion:       s.PlanVersion,
		ArtifactSHA256:    strings.ToLower(strings.TrimSpace(s.ArtifactSHA256)),
		DatabaseName:      strings.TrimSpace(s.DatabaseName),
		TableName:         strings.TrimSpace(s.TableName),
		CommittedGTIDs:    gtids,
		Transactions:      s.Transactions,
		EstimatedRows:     s.EstimatedRows,
		Tables:            tables,
		DMLCounts:         s.DMLCounts,
		ConflictMode:      s.ConflictMode,
		ConflictCount:     s.ConflictCount,
		GuardedStatements: s.GuardedStatements,
		WouldRefuse:       s.WouldRefuse,
		RefusalReason:     s.RefusalReason,
		SourceType:        s.SourceType,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SQLExecOrphanTableGuidance names sanitized gh-ost shadow/changelog/old tables
// to inspect after an uncertain or aborted gh-ost run (zero row data).
type SQLExecOrphanTableGuidance struct {
	GhostTable     string `json:"ghostTable"`
	ChangelogTable string `json:"changelogTable"`
	OldTable       string `json:"oldTable"`
	InspectionHint string `json:"inspectionHint"`
}

// SQLExecRunnerJobState tracks internal runner-dispatched flashback jobs inside
// change_sql_executions.control_params_json without exposing internal fields publicly.
type SQLExecRunnerJobState struct {
	JobKind                     string `json:"jobKind"`
	JobID                       string `json:"jobId"`
	Status                      string `json:"status"` // queued, running, ready, failed
	StepOrdinal                 int    `json:"stepOrdinal,omitempty"`
	PreviousStatus              string `json:"previousStatus,omitempty"`
	ExpectedFlashbackPlanSHA256 string `json:"expectedFlashbackPlanSha256,omitempty"`
	Reason                      string `json:"reason,omitempty"`
	RequestedByUserID           uint64 `json:"requestedByUserId,omitempty"`
	RequestedAtUTC              string `json:"requestedAtUtc,omitempty"`
	ErrorSummary                string `json:"errorSummary,omitempty"`
}

// ChangeSQLExecutionCutoverRequest is the payload for POST /changes/{id}/execution/cut-over.
type ChangeSQLExecutionCutoverRequest struct {
	TOTPCode string `json:"totpCode,omitempty"`
}

// ChangeSQLExecutionFlashbackPlanResponse wraps POST /changes/{id}/execution/flashback-plan.
type ChangeSQLExecutionFlashbackPlanResponse struct {
	ExecutionID   uint64                       `json:"executionId"`
	ExecutionKey  string                       `json:"executionKey"`
	Status        string                       `json:"status"`
	FlashbackPlan *SQLExecFlashbackPlanSummary `json:"flashbackPlan,omitempty"`
	ErrorSummary  *string                      `json:"errorSummary,omitempty"`
}

// DDLRunnerHeartbeatRequest is the payload for POST /ddl-runner/heartbeat.
type DDLRunnerHeartbeatRequest struct {
	RunnerVersion    string `json:"runnerVersion,omitempty"`
	GhOstVersion     string `json:"ghOstVersion,omitempty"`
	BinlogVizVersion string `json:"binlogvizVersion,omitempty"`
	PgRepackVersion  string `json:"pgRepackVersion,omitempty"`
	ImageDigest      string `json:"imageDigest,omitempty"`
}

// DDLRunnerHeartbeatResponse wraps POST /ddl-runner/heartbeat.
type DDLRunnerHeartbeatResponse struct {
	RunnerID        uint64    `json:"runnerId"`
	RunnerKey       string    `json:"runnerKey"`
	Status          string    `json:"status"`
	LastHeartbeatAt time.Time `json:"lastHeartbeatAt"`
}

// DDLRunnerBinlogServerBundle carries optional BinlogServer archive coordinates
// delivered ONLY in-memory to the claiming runner for purged-binlog fallback.
type DDLRunnerBinlogServerBundle struct {
	BaseURL    string `json:"baseUrl"`
	TaskID     string `json:"taskId,omitempty"`
	LookupHost string `json:"lookupHost,omitempty"`
	LookupPort int    `json:"lookupPort,omitempty"`
	AuthHeader string `json:"authHeader,omitempty"`
	AuthToken  string `json:"authToken,omitempty"`
}

// DDLRunnerClaimedJob is the ephemeral sealed job bundle returned by POST /ddl-runner/claim
// with Cache-Control: no-store. TargetDSN is unsealed in memory ONLY for the authorized runner.
type DDLRunnerClaimedJob struct {
	Claimed                     bool                         `json:"claimed"`
	JobKind                     string                       `json:"jobKind,omitempty"`
	ExecutionID                 uint64                       `json:"executionId,omitempty"`
	ExecutionKey                string                       `json:"executionKey,omitempty"`
	ChangeRequestID             uint64                       `json:"changeRequestId,omitempty"`
	LeaseToken                  string                       `json:"leaseToken,omitempty"`
	AttemptEpoch                uint64                       `json:"attemptEpoch,omitempty"`
	LeaseExpiresAt              *time.Time                   `json:"leaseExpiresAt,omitempty"`
	TargetResourceID            uint64                       `json:"targetResourceId,omitempty"`
	TargetEnvironmentTier       string                       `json:"targetEnvironmentTier,omitempty"`
	Engine                      string                       `json:"engine,omitempty"`
	ServerFlavor                string                       `json:"serverFlavor,omitempty"`
	DatabaseName                string                       `json:"databaseName,omitempty"`
	SchemaName                  string                       `json:"schemaName,omitempty"`
	TableName                   string                       `json:"tableName,omitempty"`
	TargetHost                  string                       `json:"targetHost,omitempty"`
	TargetPort                  int                          `json:"targetPort,omitempty"`
	TargetDSN                   string                       `json:"targetDsn,omitempty"`
	Step                        *SQLExecPlanStep             `json:"step,omitempty"`
	Bounds                      *SQLExecPlanBounds           `json:"bounds,omitempty"`
	RecoveryCoords              *SQLExecRecoveryCoords       `json:"recoveryCoords,omitempty"`
	ExpectedFlashbackPlanSHA256 string                       `json:"expectedFlashbackPlanSha256,omitempty"`
	BinlogServer                *DDLRunnerBinlogServerBundle `json:"binlogServer,omitempty"`
	SignalSeq                   uint64                       `json:"signalSeq,omitempty"`
	ControlSignal               string                       `json:"controlSignal,omitempty"`
}

// DDLRunnerLeaseRequest is the payload for POST /ddl-runner/executions/{id}/lease.
type DDLRunnerLeaseRequest struct {
	LeaseToken      string                `json:"leaseToken"`
	AttemptEpoch    uint64                `json:"attemptEpoch"`
	Status          string                `json:"status,omitempty"`
	ProgressPercent *float64              `json:"progressPercent,omitempty"`
	ExternalJobRef  string                `json:"externalJobRef,omitempty"`
	AckedSignalSeq  uint64                `json:"ackedSignalSeq,omitempty"`
	ThrottleState   *SQLExecThrottleState `json:"throttleState,omitempty"`
}

// DDLRunnerLeaseResponse wraps POST /ddl-runner/executions/{id}/lease.
type DDLRunnerLeaseResponse struct {
	Renewed        bool                  `json:"renewed"`
	LeaseExpiresAt time.Time             `json:"leaseExpiresAt"`
	SignalSeq      uint64                `json:"signalSeq"`
	ControlSignal  string                `json:"controlSignal"`
	ControlParams  *SQLExecControlParams `json:"controlParams,omitempty"`
	FreezeActive   bool                  `json:"freezeActive"`
}

// DDLRunnerCompleteRequest is the payload for POST /ddl-runner/executions/{id}/complete.
type DDLRunnerCompleteRequest struct {
	LeaseToken        string                       `json:"leaseToken"`
	AttemptEpoch      uint64                       `json:"attemptEpoch"`
	JobKind           string                       `json:"jobKind,omitempty"`
	Outcome           string                       `json:"outcome"`
	AckedSignalSeq    uint64                       `json:"ackedSignalSeq,omitempty"`
	ExternalJobRef    string                       `json:"externalJobRef,omitempty"`
	RowsMatched       uint64                       `json:"rowsMatched,omitempty"`
	RowsAffected      uint64                       `json:"rowsAffected,omitempty"`
	ProgressPercent   *float64                     `json:"progressPercent,omitempty"`
	ThrottleState     *SQLExecThrottleState        `json:"throttleState,omitempty"`
	RecoveryCoords    *SQLExecRecoveryCoords       `json:"recoveryCoords,omitempty"`
	FlashbackPlan     *SQLExecFlashbackPlanSummary `json:"flashbackPlan,omitempty"`
	RollbackTelemetry *SQLExecRollbackTelemetry    `json:"rollbackTelemetry,omitempty"`
	OrphanGuidance    *SQLExecOrphanTableGuidance  `json:"orphanGuidance,omitempty"`
	ErrorCode         string                       `json:"errorCode,omitempty"`
	ErrorSummary      string                       `json:"errorSummary,omitempty"`
}

// DDLRunnerCompleteResponse wraps POST /ddl-runner/executions/{id}/complete.
type DDLRunnerCompleteResponse struct {
	ExecutionID   uint64        `json:"executionId"`
	Status        string        `json:"status"`
	JobKind       string        `json:"-"`
	Engine        string        `json:"-"`
	ExecutionMode string        `json:"-"`
	Duration      time.Duration `json:"-"`
}
