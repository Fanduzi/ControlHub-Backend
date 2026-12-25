// Package sqlexec implements the closed-grammar SQL execution compiler,
// read-only live table safety inspector, optional DeltaScope Server HTTP audit
// client, and bounded single-transaction DML executor for ControlHub v1.9.0.
package sqlexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/netprobe"
)

const (
	defaultDriverTimeout       = 5 * time.Second
	maxExecSQLBytes            = 64 * 1024
	maxPKInClauseChunk         = 1000
	pkListPlaceholder          = "{{LOCKED_PK_LIST}}"
	cursorPredicatePlaceholder = "{{CURSOR_PREDICATE}}"
	batchSizePlaceholder       = "{{BATCH_SIZE}}"
	maxPreSchemaDDLBytes       = 16 * 1024
	maxMySQLGTIDBytes          = 16 * 1024
	maxInnoDBInstantRowVers    = 64
)

// Controlled error sentinels returned by internal/sqlexec.
var (
	ErrUnsupportedEngine   = errors.New("unsupported database engine")
	ErrDSNInvalid          = errors.New("invalid database execution DSN")
	ErrDSNTLSRequired      = errors.New("verified TLS is required for execution credentials in production")
	ErrDSNTargetBlocked    = errors.New("database execution target blocked by SSRF policy")
	ErrDSNHostPortMismatch = errors.New("database execution DSN host or port does not match pinned CMDB endpoint")
	ErrTargetUnreachable   = errors.New("database execution target is unreachable")
	ErrPlanRejected        = errors.New("SQL execution plan rejected by safety compiler")
	ErrDDLAlgoUnsupported  = errors.New("requested online DDL algorithm is not supported by target server")
	ErrRowCapExceeded      = errors.New("matched rows exceeded execution plan maxAffectedRows")
	ErrCommitAmbiguous     = errors.New("database commit outcome is ambiguous")
	ErrRollbackUnavailable = errors.New("PostgreSQL local rollback table is missing or expired")
)

// DSNPolicy governs network SSRF, TLS, unix socket, and timeout enforcement
// when opening dedicated write-capable execution connections.
type DSNPolicy struct {
	IsProduction    bool
	SSRF            netprobe.SSRFPolicy
	AllowUnixSocket bool
	ConnectTimeout  time.Duration
}

// TargetPin binds a write connection strictly to the live CMDB database_instance endpoint.
type TargetPin struct {
	Host string
	Port int
}

// ColumnMeta describes one base-table column observed read-only at compile time.
type ColumnMeta struct {
	Name              string
	DataType          string
	ColumnType        string
	GenerationExpr    string
	Generated         bool
	Nullable          bool
	HasDefault        bool
	CharMaxLength     *int64
	OctetMaxLength    *int64
	NumericPrecision  *int64
	NumericScale      *int64
	DatetimePrecision *int64
	Unsigned          bool
	CharacterSetName  string
}

// UniqueKeyMeta describes one PRIMARY or non-prefix UNIQUE index whose columns
// are all strictly NOT NULL (required as a shared key by gh-ost).
type UniqueKeyMeta struct {
	Name    string
	Columns []string
}

// TableSafetyMetadata holds live read-only table metadata verified before
// emitting an immutable execution plan.
type TableSafetyMetadata struct {
	Engine                  string
	ServerFlavor            string
	EngineVersion           string
	VersionComment          string
	DatabaseName            string
	SchemaName              string
	TableName               string
	Exists                  bool
	IsBaseTable             bool
	StorageEngine           string // e.g. "InnoDB" on MySQL/TiDB, "permanent" on PostgreSQL
	PrimaryKeyColumns       []string
	PrimaryKeyDataType      string // normalized: "int64" or "uint64"
	PrimaryKeySQLType       string // raw SQL type name, e.g. "bigint", "int", "int8"
	NonNullUniqueKeys       []UniqueKeyMeta
	Columns                 map[string]ColumnMeta
	ColumnOrder             []string
	TriggerCount            int
	CascadeChildFKCount     int
	InboundFKCount          int
	OutboundFKCount         int
	InheritanceCount        int
	InnoDBTotalRowVers      *int64 // MySQL/Percona 8.0.29+ / 8.4+ TOTAL_ROW_VERSIONS
	InnoDBTotalRowVersErr   string // Non-empty when TOTAL_ROW_VERSIONS could not be read on >= 8.0.29
	LogBin                  bool
	BinlogFormat            string
	BinlogRowImage          string
	WsrepOn                 string
	WsrepProbeError         string
	IsReplica               bool
	ReplicaStatusProbeError string
	ReadOnly                bool
	SuperReadOnly           bool
	ReadOnlyProbeError      string
	HasReplica              bool
	PGRepackExtVersion      string
	PGRecoveryProbeError    string
}

// ParsedDDLTarget identifies the single target table (and optional object name)
// extracted from a native DDL statement prior to live metadata inspection.
type ParsedDDLTarget struct {
	DatabaseName string
	SchemaName   string
	TableName    string
	ObjectName   string
	DDLSubKind   string
}

// ParsedDMLTarget identifies the single base table extracted from the AST
// prior to live metadata inspection.
type ParsedDMLTarget struct {
	DMLKind         string // "update" or "delete"
	DatabaseName    string // optional explicit DB qualifier from SQL
	SchemaName      string // optional explicit PG schema qualifier from SQL
	TableName       string
	ModifiedColumns []string
	ReferencedCols  []string
}

// CompileInput supplies all parameters for closed-grammar SQL plan compilation.
type CompileInput struct {
	Engine       string
	DatabaseName string
	SchemaName   string
	SQL          string
	Bounds       model.SQLExecPlanBounds
	TableMeta    TableSafetyMetadata
	IsProduction bool
}

// PlanHashInput carries every canonical field hashed into plan_sha256.
type PlanHashInput struct {
	ChangeRequestID             uint64                  `json:"changeRequestId"`
	PrecheckID                  uint64                  `json:"precheckId"`
	ChangeSpecSHA256            string                  `json:"changeSpecSha256"`
	OriginalSQLSHA256           string                  `json:"originalSqlSha256"`
	PhysicalEngine              string                  `json:"physicalEngine"`
	ServerFlavor                string                  `json:"serverFlavor,omitempty"`
	EngineVersionMajorMinor     string                  `json:"engineVersionMajorMinor,omitempty"`
	TargetResourceID            uint64                  `json:"targetResourceId"`
	TargetEnvironmentTier       string                  `json:"targetEnvironmentTier"`
	DatabaseName                string                  `json:"databaseName"`
	SchemaName                  string                  `json:"schemaName"`
	ExecCredentialID            uint64                  `json:"execCredentialId"`
	ExecCredentialPolicyVersion uint64                  `json:"execCredentialPolicyVersion"`
	ExecutionMode               string                  `json:"executionMode"`
	RenderedSteps               []model.SQLExecPlanStep `json:"renderedSteps"`
	Bounds                      model.SQLExecPlanBounds `json:"bounds"`
}

// ComputePlanSHA256 deterministically hashes the canonical execution plan fields.
func ComputePlanSHA256(in PlanHashInput) string {
	raw, _ := json.Marshal(in)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var majorMinorRE = regexp.MustCompile(`(\d+\.\d+|\d+)`)

// ExtractEngineVersionMajorMinor extracts the canonical major.minor (or major)
// version prefix from a live server version string for deterministic plan pinning.
func ExtractEngineVersionMajorMinor(raw string) string {
	m := majorMinorRE.FindString(strings.TrimSpace(raw))
	return m
}

// CredentialProbeResult reports sanitized server identity from TestCredential.
type CredentialProbeResult struct {
	Engine        string
	ServerFlavor  string
	EngineVersion string
}

// ExecOutcome classifies the terminal or ambiguous result of a target DB execution.
type ExecOutcome string

const (
	ExecOutcomeSucceeded ExecOutcome = "succeeded"
	ExecOutcomeFailed    ExecOutcome = "failed"
	ExecOutcomeUnknown   ExecOutcome = "unknown"
	ExecOutcomePaused    ExecOutcome = "paused"
	ExecOutcomeCancelled ExecOutcome = "cancelled"
)

// StepExecResult records per-step outcome and sanitized telemetry for multi-step plans.
type StepExecResult struct {
	StepOrdinal  int
	Status       string
	RowsMatched  uint64
	RowsAffected uint64
	Telemetry    map[string]any
	ErrorCode    string
	ErrorSummary string
}

// ReplicaLagProbe reports live replication lag observation semantics.
// Measured=false with HasReplica=true indicates replicas exist but exact lag
// could not be measured (e.g. NULL Seconds_Behind_Source, NULL PG replay_lag,
// or MGR without direct ms measurement) so lagCheckMode=required holds cleanly.
type ReplicaLagProbe struct {
	HasReplica bool
	Measured   bool
	LagMs      int64
}

// ExecResult reports the structured outcome of a target DB execution.
type ExecResult struct {
	Outcome        ExecOutcome
	RowsMatched    uint64
	RowsAffected   uint64
	BatchCount     uint32
	AckedSignalSeq uint64
	ExternalJobRef string
	HasCursor      bool
	LastCursorPK   string
	RecoveryCoords *model.SQLExecRecoveryCoords
	ThrottleState  *model.SQLExecThrottleState
	Telemetry      map[string]any
	StepResults    []StepExecResult
	ErrorCode      string
	ErrorSummary   string
}

// BatchedControlSnapshot carries live control signals, freeze posture, and lease
// status polled from ControlHub between batches or DDL retries.
type BatchedControlSnapshot struct {
	SignalSeq     uint64
	ControlSignal string
	BatchSize     *uint32
	SleepMs       *uint32
	MaxLagMs      *uint32
	FreezeActive  bool
	LeaseLost     bool
}

// BatchedProgressUpdate reports live batch/DDL progress back to ControlHub.
// HasCursor and LastCursorPK are strictly internal to the worker (encrypted
// before control-plane persistence) and never serialized into throttle_state_json.
type BatchedProgressUpdate struct {
	CurrentBatch   uint32
	RowsMatched    uint64
	RowsAffected   uint64
	ProgressPct    float64
	AckedSignalSeq uint64
	ExternalJobRef string
	HasCursor      bool
	LastCursorPK   string
	ThrottleState  *model.SQLExecThrottleState
	RecoveryCoords *model.SQLExecRecoveryCoords
}

// StepStatusUpdate reports a single step transition during multi-step execution.
type StepStatusUpdate struct {
	StepOrdinal  int
	Status       string
	RowsMatched  uint64
	RowsAffected uint64
	Telemetry    map[string]any
	ErrorCode    string
	ErrorSummary string
}

// BatchedExecCallbacks decouples internal/sqlexec from control-plane persistence.
type BatchedExecCallbacks struct {
	PollControl               func(ctx context.Context) (BatchedControlSnapshot, error)
	ReportProgress            func(ctx context.Context, upd BatchedProgressUpdate) error
	UpdateStep                func(ctx context.Context, upd StepStatusUpdate) error
	BeforeBatch               func(ctx context.Context, batchNo uint32) error
	LagProbeOverride          func(ctx context.Context) (ReplicaLagProbe, error)
	ThreadsProbeOverride      func(ctx context.Context) (int64, bool, error)
	LoadActiveGhostExecutions func(ctx context.Context) ([]ActiveGhostExecution, error)
	Now                       func() time.Time
}

// TiDBDDLResumeState restores correlation and paused external job identity when
// launching or resuming a tidb_native_ddl execution.
type TiDBDDLResumeState struct {
	ExecutionKey   string
	ExternalJobRef string
	AckedSignalSeq uint64
}

// BatchedExecResumeState restores persisted progress when resuming a paused run.
type BatchedExecResumeState struct {
	ExecutionKey     string
	HasCursor        bool
	LastCursorPK     string
	HasThrottleState bool
	StartBatch       uint32
	RowsMatched      uint64
	RowsAffected     uint64
	BatchSize        uint32
	SleepMs          uint32
	MaxLagMs         uint32
	RecoveryCoords   *model.SQLExecRecoveryCoords
}

// PGRollbackResult reports the outcome of CAS drift-safe PostgreSQL rollback.
type PGRollbackResult struct {
	Outcome      ExecOutcome
	Telemetry    model.SQLExecRollbackTelemetry
	ErrorCode    string
	ErrorSummary string
}

// BeforeCommitHook is an optional test-only seam invoked right before (or in
// place of) COMMIT to deterministically test lost commit replies -> unknown.
type BeforeCommitHook func(ctx context.Context, engine string, table string) error
