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
	defaultDriverTimeout = 5 * time.Second
	maxExecSQLBytes      = 64 * 1024
	maxPKInClauseChunk   = 1000
	pkListPlaceholder    = "{{LOCKED_PK_LIST}}"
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
	ErrRowCapExceeded      = errors.New("matched rows exceeded execution plan maxAffectedRows")
	ErrCommitAmbiguous     = errors.New("database commit outcome is ambiguous")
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
	Name      string
	DataType  string
	Generated bool
}

// TableSafetyMetadata holds live read-only table metadata verified before
// emitting an immutable execution plan.
type TableSafetyMetadata struct {
	Engine              string
	ServerFlavor        string
	EngineVersion       string
	DatabaseName        string
	SchemaName          string
	TableName           string
	Exists              bool
	IsBaseTable         bool
	StorageEngine       string // e.g. "InnoDB" on MySQL/TiDB, "permanent" on PostgreSQL
	PrimaryKeyColumns   []string
	PrimaryKeyDataType  string // normalized: "int64" or "uint64"
	Columns             map[string]ColumnMeta
	TriggerCount        int
	CascadeChildFKCount int
	InheritanceCount    int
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

// CompileInput supplies all parameters for closed-grammar dml_single_tx compilation.
type CompileInput struct {
	Engine       string
	DatabaseName string
	SchemaName   string
	SQL          string
	Bounds       model.SQLExecPlanBounds
	TableMeta    TableSafetyMetadata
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
)

// ExecResult reports the structured outcome of ExecuteDMLSingleTX.
type ExecResult struct {
	Outcome        ExecOutcome
	RowsMatched    uint64
	RowsAffected   uint64
	BatchCount     uint32
	RecoveryCoords *model.SQLExecRecoveryCoords
	ErrorCode      string
	ErrorSummary   string
}

// BeforeCommitHook is an optional test-only seam invoked right before (or in
// place of) COMMIT to deterministically test lost commit replies -> unknown.
type BeforeCommitHook func(ctx context.Context, engine string, table string) error
