package model

import (
	"fmt"
	"strings"
	"time"
)

// Closed database execution engines.
const (
	DBExecEngineMySQL      = "mysql"
	DBExecEngineTiDB       = "tidb"
	DBExecEnginePostgreSQL = "postgresql"
)

// Closed SQL execution mode allowlist.
const (
	SQLExecModeDMLSingleTX        = "dml_single_tx"
	SQLExecModeDMLBatched         = "dml_batched"
	SQLExecModeMySQLInstant       = "mysql_instant"
	SQLExecModeMySQLInplace       = "mysql_inplace"
	SQLExecModeMySQLGhost         = "mysql_ghost"
	SQLExecModeTiDBNative         = "tidb_native_ddl"
	SQLExecModePGSafeDDL          = "pg_safe_ddl"
	SQLExecModePGRepack           = "pg_repack"
	SQLExecModeThrottledArchive   = "throttled_archive"
	SQLExecModeGhostOrphanCleanup = "ghost_orphan_cleanup"
)

// Closed change_sql_executions.status lifecycle states.
const (
	SQLExecStatusQueued          = "queued"
	SQLExecStatusRunning         = "running"
	SQLExecStatusPaused          = "paused"
	SQLExecStatusAwaitingCutover = "awaiting_cutover"
	SQLExecStatusSucceeded       = "succeeded"
	SQLExecStatusFailed          = "failed"
	SQLExecStatusCancelled       = "cancelled"
	SQLExecStatusUnknown         = "unknown"
	SQLExecStatusRolledBack      = "rolled_back"
)

// Closed change_sql_execution_steps.status states.
const (
	SQLExecStepPending   = "pending"
	SQLExecStepRunning   = "running"
	SQLExecStepSucceeded = "succeeded"
	SQLExecStepFailed    = "failed"
	SQLExecStepCancelled = "cancelled"
	SQLExecStepUnknown   = "unknown"
	SQLExecStepSkipped   = "skipped"
)

// Closed change_sql_executions.control_signal values.
const (
	SQLExecSignalNone           = "none"
	SQLExecSignalPause          = "pause"
	SQLExecSignalResume         = "resume"
	SQLExecSignalCancel         = "cancel"
	SQLExecSignalApproveCutover = "approve_cutover"
	SQLExecSignalThrottleUpdate = "throttle_update"
)

// Execution-level controlled failure/unknown error codes stored on executions.
const (
	SQLExecErrRowCapExceeded      = "sql_exec_row_cap_exceeded"
	SQLExecErrCommitAmbiguous     = "sql_exec_commit_ambiguous"
	SQLExecErrLeaseExpired        = "sql_exec_lease_expired"
	SQLExecErrPlanMismatch        = "sql_exec_plan_mismatch"
	SQLExecErrFreezeActive        = "change_freeze_active"
	SQLExecErrTargetError         = "sql_exec_target_error"
	SQLExecErrDDLAlgoUnsupported  = "sql_exec_ddl_algorithm_unsupported"
	SQLExecErrLagTimeout          = "sql_exec_lag_timeout"
	SQLExecErrRollbackUnavailable = "sql_exec_rollback_unavailable"
)

const (
	MaxDBExecCredentialNameLen     = 128
	MaxDBExecDSNLen                = 4096
	DefaultDBExecMaxDMLRows        = 50000
	MaxDBExecDMLRowsCeiling        = 500000
	DefaultSQLExecStmtTimeoutSec   = 30
	MaxSQLExecStmtTimeoutSec       = 300
	MaxDBExecAllowedDatabases      = 64
	MaxSQLExecDatabaseNameLen      = 128
	MinSQLExecReconcileNoteRunes   = 10
	MaxSQLExecReconcileNoteRunes   = 500
	MaxSQLExecPlanListPageSize     = 50
	MaxSQLExecExternalAuditFinding = 32
)

var forbiddenSystemDatabases = map[string]struct{}{
	"mysql":              {},
	"information_schema": {},
	"performance_schema": {},
	"sys":                {},
	"pg_catalog":         {},
	"template0":          {},
	"template1":          {},
}

// ValidateDBExecEngine validates the closed execution credential engine enum.
func ValidateDBExecEngine(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DBExecEngineMySQL:
		return DBExecEngineMySQL, nil
	case DBExecEngineTiDB:
		return DBExecEngineTiDB, nil
	case DBExecEnginePostgreSQL:
		return DBExecEnginePostgreSQL, nil
	default:
		return "", fmt.Errorf("engine must be one of mysql, tidb, postgresql")
	}
}

// ValidateDBExecAllowedDatabases validates and deduplicates the non-empty
// database allowlist while rejecting system schemas.
func ValidateDBExecAllowedDatabases(raw []string) ([]string, error) {
	if len(raw) == 0 || len(raw) > MaxDBExecAllowedDatabases {
		return nil, fmt.Errorf("allowedDatabases must contain between 1 and %d entries", MaxDBExecAllowedDatabases)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		name, err := ValidatePlainTextInput("allowedDatabases[]", entry, 1, MaxSQLExecDatabaseNameLen, false)
		if err != nil {
			return nil, err
		}
		if strings.ContainsAny(name, " \t\r\n`\"';/\\.") {
			return nil, fmt.Errorf("allowedDatabases entry %q contains forbidden characters", name)
		}
		lower := strings.ToLower(name)
		if _, blocked := forbiddenSystemDatabases[lower]; blocked {
			return nil, fmt.Errorf("system database %q is forbidden in allowedDatabases", name)
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("allowedDatabases must not be empty")
	}
	return out, nil
}

// ValidateDBExecAllowedModes validates and deduplicates execution modes for engine.
func ValidateDBExecAllowedModes(engine string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("allowedModes must contain at least one execution mode")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		mode := strings.ToLower(strings.TrimSpace(entry))
		if !IsValidSQLExecMode(mode) {
			return nil, fmt.Errorf("unsupported execution mode %q", entry)
		}
		if !ModeCompatibleWithEngine(engine, mode) {
			return nil, fmt.Errorf("execution mode %q is incompatible with engine %q", mode, engine)
		}
		if _, dup := seen[mode]; dup {
			continue
		}
		seen[mode] = struct{}{}
		out = append(out, mode)
	}
	return out, nil
}

// IsValidSQLExecMode reports whether mode is in the closed SQL execution mode set.
func IsValidSQLExecMode(mode string) bool {
	switch mode {
	case SQLExecModeDMLSingleTX,
		SQLExecModeDMLBatched,
		SQLExecModeMySQLInstant,
		SQLExecModeMySQLInplace,
		SQLExecModeMySQLGhost,
		SQLExecModeTiDBNative,
		SQLExecModePGSafeDDL,
		SQLExecModePGRepack,
		SQLExecModeThrottledArchive,
		SQLExecModeGhostOrphanCleanup:
		return true
	default:
		return false
	}
}

// ModeCompatibleWithEngine reports whether mode is valid for engine.
func ModeCompatibleWithEngine(engine, mode string) bool {
	switch mode {
	case SQLExecModeDMLSingleTX, SQLExecModeDMLBatched, SQLExecModeThrottledArchive:
		return engine == DBExecEngineMySQL || engine == DBExecEngineTiDB || engine == DBExecEnginePostgreSQL
	case SQLExecModeMySQLInstant, SQLExecModeMySQLInplace, SQLExecModeMySQLGhost, SQLExecModeGhostOrphanCleanup:
		return engine == DBExecEngineMySQL
	case SQLExecModeTiDBNative:
		return engine == DBExecEngineTiDB
	case SQLExecModePGSafeDDL, SQLExecModePGRepack:
		return engine == DBExecEnginePostgreSQL
	default:
		return false
	}
}

// ValidateSQLExecReconcileOutcome validates the closed reconcile finalOutcome enum.
func ValidateSQLExecReconcileOutcome(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SQLExecStatusSucceeded:
		return SQLExecStatusSucceeded, nil
	case SQLExecStatusFailed:
		return SQLExecStatusFailed, nil
	case SQLExecStatusRolledBack:
		return SQLExecStatusRolledBack, nil
	default:
		return "", fmt.Errorf("finalOutcome must be one of succeeded, failed, rolled_back")
	}
}

// CanonicalDBLockKey returns the deterministic non-empty database-wide
// mutual-exclusion key stored on change_sql_executions.canonical_db_key.
// Keys strictly on target database across all engines (including PostgreSQL)
// so two schemas in the same database contend on uk_cse_active_target_db.
func CanonicalDBLockKey(_, databaseName, _ string) string {
	return strings.ToLower(strings.TrimSpace(databaseName))
}

// IsValidLowerHex64 reports whether s is exactly 64 lowercase hexadecimal chars.
func IsValidLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// DBExecCredential is the non-secret public metadata for a Vault-sealed
// write-capable SQL change execution credential. It NEVER exposes DSN bytes,
// ciphertext, or secretRef.
type DBExecCredential struct {
	ID                  uint64    `json:"id"`
	Name                string    `json:"name"`
	ResourceID          uint64    `json:"resourceId"`
	ResourceName        string    `json:"resourceName,omitempty"`
	Engine              string    `json:"engine"`
	BoundHost           string    `json:"boundHost"`
	BoundPort           int       `json:"boundPort"`
	AllowedDatabases    []string  `json:"allowedDatabases"`
	AllowedModes        []string  `json:"allowedModes"`
	MaxDMLRowsPerChange uint32    `json:"maxDmlRowsPerChange"`
	KeyID               string    `json:"keyId"`
	Enabled             bool      `json:"enabled"`
	Version             uint64    `json:"version"`
	PolicyVersion       uint64    `json:"policyVersion"`
	CreatedByUserID     uint64    `json:"createdByUserId"`
	UpdatedByUserID     *uint64   `json:"updatedByUserId"`
	RotatedAt           time.Time `json:"rotatedAt"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// DBExecCredentialRecord is the internal persistence aggregate including
// Vault-sealed ciphertext and AAD secret reference (never serialized to JSON).
type DBExecCredentialRecord struct {
	DBExecCredential
	SecretRef     string `json:"-"`
	DSNCiphertext string `json:"-"`
}

// DBExecCredentialListResponse wraps GET /admin/db-execution-credentials.
type DBExecCredentialListResponse struct {
	Items []DBExecCredential `json:"items"`
}

// DBExecCredentialSummary is the strictly non-secret, scope-filtered execution
// credential projection returned by GET /db-execution-credentials for
// non-viewer operators (editors and admins). It omits boundHost, boundPort,
// keyId, secretRef, and dsn.
type DBExecCredentialSummary struct {
	ID                  uint64   `json:"id"`
	Name                string   `json:"name"`
	ResourceID          uint64   `json:"resourceId"`
	ResourceName        string   `json:"resourceName,omitempty"`
	Engine              string   `json:"engine"`
	AllowedDatabases    []string `json:"allowedDatabases"`
	AllowedModes        []string `json:"allowedModes"`
	MaxDMLRowsPerChange uint32   `json:"maxDmlRowsPerChange"`
	Enabled             bool     `json:"enabled"`
}

// DBExecCredentialSummaryListResponse wraps GET /db-execution-credentials.
type DBExecCredentialSummaryListResponse struct {
	Items []DBExecCredentialSummary `json:"items"`
}

// DBExecCredentialCreateRequest creates one Vault-sealed execution credential.
type DBExecCredentialCreateRequest struct {
	Name                string   `json:"name"`
	ResourceID          uint64   `json:"resourceId"`
	Engine              string   `json:"engine"`
	AllowedDatabases    []string `json:"allowedDatabases"`
	AllowedModes        []string `json:"allowedModes"`
	MaxDMLRowsPerChange *uint32  `json:"maxDmlRowsPerChange,omitempty"`
	DSN                 string   `json:"dsn"`
	Enabled             *bool    `json:"enabled,omitempty"`
}

// DBExecCredentialUpdateRequest updates an existing execution credential.
type DBExecCredentialUpdateRequest struct {
	Name                *string   `json:"name,omitempty"`
	AllowedDatabases    *[]string `json:"allowedDatabases,omitempty"`
	AllowedModes        *[]string `json:"allowedModes,omitempty"`
	MaxDMLRowsPerChange *uint32   `json:"maxDmlRowsPerChange,omitempty"`
	DSN                 *string   `json:"dsn,omitempty"`
	Enabled             *bool     `json:"enabled,omitempty"`
	RebindEndpoint      bool      `json:"rebindEndpoint,omitempty"`
	ExpectedVersion     *uint64   `json:"expectedVersion,omitempty"`
}

// DBExecCredentialTestResult reports the sanitized live connectivity check for
// POST /admin/db-execution-credentials/{id}/test.
type DBExecCredentialTestResult struct {
	CredentialID  uint64    `json:"credentialId"`
	Reachable     bool      `json:"reachable"`
	Engine        string    `json:"engine"`
	ServerFlavor  string    `json:"serverFlavor"`
	EngineVersion string    `json:"engineVersion"`
	BoundHost     string    `json:"boundHost"`
	BoundPort     int       `json:"boundPort"`
	TestedAt      time.Time `json:"testedAt"`
}

// SQLExecPlanBounds carries immutable safety limits pinned on an execution plan.
type SQLExecPlanBounds struct {
	MaxAffectedRows           uint32                           `json:"maxAffectedRows"`
	StatementTimeoutSec       uint32                           `json:"statementTimeoutSec"`
	BatchSize                 uint32                           `json:"batchSize"`
	MaxLagMs                  uint32                           `json:"maxLagMs"`
	CutoverRequired           bool                             `json:"cutoverRequired"`
	AllowOnMaster             bool                             `json:"allowOnMaster,omitempty"`
	CriticalLoad              string                           `json:"criticalLoad,omitempty"`
	SleepMs                   uint32                           `json:"sleepMs,omitempty"`
	LagCheckMode              string                           `json:"lagCheckMode,omitempty"`
	LagHoldTimeoutSec         uint32                           `json:"lagHoldTimeoutSec,omitempty"`
	LockTimeoutSec            uint32                           `json:"lockTimeoutSec,omitempty"`
	MaxLockRetries            uint32                           `json:"maxLockRetries,omitempty"`
	EnableLocalRollback       bool                             `json:"enableLocalRollback,omitempty"`
	RollbackTTLHours          uint32                           `json:"rollbackTtlHours,omitempty"`
	PGRepackOptions           *SQLExecPGRepackBounds           `json:"pgRepackOptions,omitempty"`
	ArchiveOptions            *SQLExecArchiveBounds            `json:"archiveOptions,omitempty"`
	GhostOrphanCleanupOptions *SQLExecGhostOrphanCleanupBounds `json:"ghostOrphanCleanupOptions,omitempty"`
}

// SQLExecPlanStep carries one immutable compiled execution step shown to the
// reviewer and executed verbatim by the worker without re-parsing user SQL.
type SQLExecPlanStep struct {
	Ordinal             int               `json:"ordinal"`
	Kind                string            `json:"kind"`
	DMLKind             string            `json:"dmlKind,omitempty"`
	DDLSubKind          string            `json:"ddlSubKind,omitempty"`
	DatabaseName        string            `json:"databaseName"`
	SchemaName          string            `json:"schemaName,omitempty"`
	TableName           string            `json:"tableName"`
	ObjectName          string            `json:"objectName,omitempty"`
	StorageEngine       string            `json:"storageEngine,omitempty"`
	PKColumn            string            `json:"pkColumn,omitempty"`
	PKType              string            `json:"pkType,omitempty"`
	ModifiedColumns     []string          `json:"modifiedColumns,omitempty"`
	ModifiedColumnTypes map[string]string `json:"modifiedColumnTypes,omitempty"`
	WherePredicate      string            `json:"wherePredicate,omitempty"`
	SetClause           string            `json:"setClause,omitempty"`
	AlgorithmClause     string            `json:"algorithmClause,omitempty"`
	LockClause          string            `json:"lockClause,omitempty"`
	GhostAlterClause    string            `json:"ghostAlterClause,omitempty"`
	LockSelectSQL       string            `json:"lockSelectSql,omitempty"`
	CopySQLTemplate     string            `json:"copySqlTemplate,omitempty"`
	ApplySQLTemplate    string            `json:"applySqlTemplate,omitempty"`
	ArchiveAction       string            `json:"archiveAction,omitempty"`
	ArchiveTargetTable  string            `json:"archiveTargetTable,omitempty"`
	BaseTableName       string            `json:"baseTableName,omitempty"`
	OrphanSuffix        string            `json:"orphanSuffix,omitempty"`
	EstimatedRows       uint64            `json:"estimatedRows,omitempty"`
	SizeBytes           uint64            `json:"sizeBytes,omitempty"`
	RequiresPreDrain    bool              `json:"requiresPreDrain,omitempty"`
	RenderedSQL         string            `json:"renderedSql"`
}

// SQLExecExternalAuditSummary holds high-level DeltaScope Server counts.
type SQLExecExternalAuditSummary struct {
	Statements int `json:"statements"`
	Blockers   int `json:"blockers"`
	Warnings   int `json:"warnings"`
	Notices    int `json:"notices"`
	Suppressed int `json:"suppressed,omitempty"`
}

// SQLExecExternalAuditFinding holds one sanitized external DeltaScope finding.
type SQLExecExternalAuditFinding struct {
	RuleID         string `json:"ruleId"`
	Level          string `json:"level"`
	StatementIndex int    `json:"statementIndex,omitempty"`
	Message        string `json:"message"`
	Suggestion     string `json:"suggestion,omitempty"`
}

// SQLExecExternalAudit holds optional sanitized DeltaScope Server audit output.
type SQLExecExternalAudit struct {
	Provider       string                        `json:"provider"`
	Status         string                        `json:"status"`
	Preset         string                        `json:"preset,omitempty"`
	Verdict        string                        `json:"verdict,omitempty"`
	CoverageStatus string                        `json:"coverageStatus,omitempty"`
	Summary        *SQLExecExternalAuditSummary  `json:"summary,omitempty"`
	Findings       []SQLExecExternalAuditFinding `json:"findings,omitempty"`
	Truncated      bool                          `json:"truncated,omitempty"`
}

// ChangeSQLExecutionPlan is one immutable compiled SQL execution plan attached
// to a governed change request.
type ChangeSQLExecutionPlan struct {
	ID                          uint64                `json:"id"`
	ChangeRequestID             uint64                `json:"changeRequestId"`
	PrecheckID                  uint64                `json:"precheckId"`
	ChangeSpecSHA256            string                `json:"changeSpecSha256"`
	OriginalSQLSHA256           string                `json:"originalSqlSha256"`
	PlanSHA256                  string                `json:"planSha256"`
	PhysicalEngine              string                `json:"physicalEngine"`
	ServerFlavor                string                `json:"serverFlavor"`
	EngineVersion               string                `json:"engineVersion"`
	TargetResourceID            uint64                `json:"targetResourceId"`
	TargetEnvironmentTier       string                `json:"targetEnvironmentTier"`
	DatabaseName                string                `json:"databaseName"`
	SchemaName                  string                `json:"schemaName"`
	ExecCredentialID            uint64                `json:"execCredentialId"`
	ExecCredentialPolicyVersion uint64                `json:"execCredentialPolicyVersion"`
	ExecutionMode               string                `json:"executionMode"`
	RenderedSteps               []SQLExecPlanStep     `json:"renderedSteps"`
	Bounds                      SQLExecPlanBounds     `json:"bounds"`
	ExternalAudit               *SQLExecExternalAudit `json:"externalAudit,omitempty"`
	CreatedByUserID             uint64                `json:"createdByUserId"`
	CreatedAt                   time.Time             `json:"createdAt"`
}

// ChangeSQLExecutionPlanSummary is the compact latest compiled SQL execution plan
// projection embedded on GET /changes/{id} so approvers can review rendered SQL
// and obtain planSha256 without extra round-trips.
type ChangeSQLExecutionPlanSummary struct {
	ID                    uint64    `json:"id"`
	PrecheckID            uint64    `json:"precheckId,omitempty"`
	PlanSHA256            string    `json:"planSha256"`
	ExecutionMode         string    `json:"executionMode"`
	DatabaseName          string    `json:"databaseName"`
	SchemaName            string    `json:"schemaName,omitempty"`
	RenderedSteps         []string  `json:"renderedSteps,omitempty"`
	ExternalAuditVerdict  string    `json:"externalAuditVerdict,omitempty"`
	TargetEnvironmentTier string    `json:"-"`
	CreatedByUserID       uint64    `json:"-"`
	CreatedAt             time.Time `json:"createdAt"`
}

// ChangeSQLExecutionPlanCreateRequest is the payload for POST /changes/{id}/execution-plans.
type ChangeSQLExecutionPlanCreateRequest struct {
	PrecheckID                *uint64                           `json:"precheckId,omitempty"`
	SQL                       string                            `json:"sql,omitempty"`
	ExecCredentialID          uint64                            `json:"execCredentialId"`
	DatabaseName              string                            `json:"databaseName"`
	SchemaName                string                            `json:"schemaName,omitempty"`
	ExecutionMode             string                            `json:"executionMode,omitempty"`
	MaxAffectedRows           *uint32                           `json:"maxAffectedRows,omitempty"`
	StatementTimeoutSec       *uint32                           `json:"statementTimeoutSec,omitempty"`
	BatchSize                 *uint32                           `json:"batchSize,omitempty"`
	SleepMs                   *uint32                           `json:"sleepMs,omitempty"`
	MaxLagMs                  *uint32                           `json:"maxLagMs,omitempty"`
	LagCheckMode              string                            `json:"lagCheckMode,omitempty"`
	LagHoldTimeoutSec         *uint32                           `json:"lagHoldTimeoutSec,omitempty"`
	LockTimeoutSec            *uint32                           `json:"lockTimeoutSec,omitempty"`
	MaxLockRetries            *uint32                           `json:"maxLockRetries,omitempty"`
	EnableLocalRollback       *bool                             `json:"enableLocalRollback,omitempty"`
	RollbackTTLHours          *uint32                           `json:"rollbackTtlHours,omitempty"`
	CutoverRequired           *bool                             `json:"cutoverRequired,omitempty"`
	AllowOnMaster             *bool                             `json:"allowOnMaster,omitempty"`
	CriticalLoad              string                            `json:"criticalLoad,omitempty"`
	PGRepackOptions           *SQLExecPGRepackOptions           `json:"pgRepackOptions,omitempty"`
	ArchiveOptions            *SQLExecArchiveOptions            `json:"archiveOptions,omitempty"`
	GhostOrphanCleanupOptions *SQLExecGhostOrphanCleanupOptions `json:"ghostOrphanCleanupOptions,omitempty"`
}

// ChangeSQLExecutionPlanListResponse wraps GET /changes/{id}/execution-plans.
type ChangeSQLExecutionPlanListResponse struct {
	Items    []ChangeSQLExecutionPlan `json:"items"`
	PageInfo PageInfo                 `json:"pageInfo"`
}

// SQLExecRecoveryCoords holds captured database recovery coordinates for audit/rollback.
// Zero target row values or PII are ever stored here.
type SQLExecRecoveryCoords struct {
	Engine                string                       `json:"engine"`
	ServerFlavor          string                       `json:"serverFlavor,omitempty"`
	PreMySQLGTID          string                       `json:"preMysqlGtidExecuted,omitempty"`
	MySQLGTID             string                       `json:"mysqlGtidExecuted,omitempty"`
	CommittedGTIDs        []string                     `json:"committedGtids,omitempty"`
	GTIDScope             string                       `json:"gtidScope,omitempty"`
	GTIDTruncated         bool                         `json:"gtidTruncated,omitempty"`
	PreBinlogFile         string                       `json:"preBinlogFile,omitempty"`
	PreBinlogPos          uint64                       `json:"preBinlogPosition,omitempty"`
	BinlogFile            string                       `json:"binlogFile,omitempty"`
	BinlogPos             uint64                       `json:"binlogPosition,omitempty"`
	BinlogFormat          string                       `json:"binlogFormat,omitempty"`
	BinlogRowImage        string                       `json:"binlogRowImage,omitempty"`
	PreSchemaDDL          string                       `json:"preSchemaDdl,omitempty"`
	TiDBStartTSO          string                       `json:"tidbStartTso,omitempty"`
	TiDBStartTimeUTC      string                       `json:"tidbStartTimeUtc,omitempty"`
	TiDBGCLifeTime        string                       `json:"tidbGcLifeTime,omitempty"`
	TiDBRecoveryHint      string                       `json:"tidbRecoveryHint,omitempty"`
	CoordinatesIncomplete bool                         `json:"coordinatesIncomplete,omitempty"`
	PrePGWALLSN           string                       `json:"prePgWalLsn,omitempty"`
	PGWALLSN              string                       `json:"pgWalLsn,omitempty"`
	PGTxID                string                       `json:"pgTxId,omitempty"`
	PGRollbackSchema      string                       `json:"pgRollbackSchema,omitempty"`
	PGRollbackTable       string                       `json:"pgRollbackTable,omitempty"`
	PGRollbackExpires     string                       `json:"pgRollbackExpiresAt,omitempty"`
	PGRollbackOp          string                       `json:"pgRollbackOp,omitempty"`
	FlashbackPlan         *SQLExecFlashbackPlanSummary `json:"flashbackPlan,omitempty"`
	FlashbackPlanSHA256   string                       `json:"flashbackPlanSha256,omitempty"`
	OrphanGuidance        *SQLExecOrphanTableGuidance  `json:"orphanGuidance,omitempty"`
	CapturedAtUTC         string                       `json:"capturedAtUtc,omitempty"`
}

// ChangeSQLExecutionStep represents one persisted step row of a managed execution.
type ChangeSQLExecutionStep struct {
	ID            uint64         `json:"id"`
	ExecutionID   uint64         `json:"executionId"`
	StepOrdinal   int            `json:"stepOrdinal"`
	AttemptNumber int            `json:"attemptNumber"`
	StepKind      string         `json:"stepKind"`
	Status        string         `json:"status"`
	RowsMatched   uint64         `json:"rowsMatched"`
	RowsAffected  uint64         `json:"rowsAffected"`
	Telemetry     map[string]any `json:"telemetry,omitempty"`
	ErrorCode     *string        `json:"errorCode,omitempty"`
	ErrorSummary  *string        `json:"errorSummary,omitempty"`
	StartedAt     *time.Time     `json:"startedAt"`
	FinishedAt    *time.Time     `json:"finishedAt"`
	CreatedAt     time.Time      `json:"createdAt"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

// ChangeSQLExecution is the API representation of the 1:1 managed SQL execution
// owned by a change request.
type ChangeSQLExecution struct {
	ID                          uint64                   `json:"id"`
	ExecutionKey                string                   `json:"executionKey"`
	ChangeRequestID             uint64                   `json:"changeRequestId"`
	PlanID                      uint64                   `json:"planId"`
	PrecheckID                  uint64                   `json:"precheckId"`
	TargetResourceID            uint64                   `json:"targetResourceId"`
	CanonicalDBKey              string                   `json:"canonicalDbKey"`
	Status                      string                   `json:"status"`
	ExecCredentialID            uint64                   `json:"execCredentialId"`
	ExecCredentialPolicyVersion uint64                   `json:"execCredentialPolicyVersion"`
	Engine                      string                   `json:"engine"`
	ExecutionMode               string                   `json:"executionMode"`
	InitiatedByUserID           uint64                   `json:"initiatedByUserId"`
	WorkerID                    *string                  `json:"workerId,omitempty"`
	RunnerID                    *uint64                  `json:"runnerId,omitempty"`
	RunnerToolVersion           string                   `json:"runnerToolVersion,omitempty"`
	AttemptEpoch                uint64                   `json:"attemptEpoch"`
	ProgressPercent             float64                  `json:"progressPercent"`
	RowsMatched                 uint64                   `json:"rowsMatched"`
	RowsAffected                uint64                   `json:"rowsAffected"`
	CurrentBatch                uint32                   `json:"currentBatch"`
	ExternalJobRef              *string                  `json:"externalJobRef,omitempty"`
	RecoveryCoords              *SQLExecRecoveryCoords   `json:"recoveryCoords,omitempty"`
	ThrottleState               *SQLExecThrottleState    `json:"throttleState,omitempty"`
	ControlSignal               string                   `json:"controlSignal"`
	SignalSeq                   uint64                   `json:"signalSeq"`
	AckedSignalSeq              uint64                   `json:"ackedSignalSeq"`
	ReconciledByUserID          *uint64                  `json:"reconciledByUserId,omitempty"`
	ReconciledAt                *time.Time               `json:"reconciledAt,omitempty"`
	ReconciliationNote          *string                  `json:"reconciliationNote,omitempty"`
	ErrorCode                   *string                  `json:"errorCode,omitempty"`
	ErrorSummary                *string                  `json:"errorSummary,omitempty"`
	StartedAt                   *time.Time               `json:"startedAt"`
	FinishedAt                  *time.Time               `json:"finishedAt"`
	Version                     uint64                   `json:"version"`
	CreatedAt                   time.Time                `json:"createdAt"`
	UpdatedAt                   time.Time                `json:"updatedAt"`
	Steps                       []ChangeSQLExecutionStep `json:"steps"`
}

// ChangeSQLExecutionAdmitRequest is the payload for POST /changes/{id}/execution.
type ChangeSQLExecutionAdmitRequest struct {
	ExpectedPlanSHA256   string `json:"expectedPlanSha256"`
	TOTPCode             string `json:"totpCode,omitempty"`
	FreezeOverride       bool   `json:"freezeOverride,omitempty"`
	FreezeOverrideReason string `json:"freezeOverrideReason,omitempty"`
}

// ChangeSQLExecutionReconcileRequest is the payload for POST /changes/{id}/execution/reconcile.
type ChangeSQLExecutionReconcileRequest struct {
	FinalOutcome string `json:"finalOutcome"`
	Note         string `json:"note"`
	TOTPCode     string `json:"totpCode,omitempty"`
}
