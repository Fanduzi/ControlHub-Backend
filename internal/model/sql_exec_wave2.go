package model

import (
	"fmt"
	"regexp"
	"strings"
)

// Wave 2 execution bounds constants.
const (
	MinSQLExecBatchSize             = 100
	DefaultSQLExecBatchSize         = 1000
	MaxSQLExecBatchSize             = 5000
	DefaultSQLExecBatchedMaxRows    = 10000
	DefaultSQLExecSleepMs           = 50
	MaxSQLExecSleepMs               = 10000
	DefaultSQLExecMaxLagMs          = 2000
	MaxSQLExecMaxLagMs              = 60000
	DefaultSQLExecLagHoldTimeoutSec = 120
	MaxSQLExecLagHoldTimeoutSec     = 3600
	DefaultSQLExecRollbackTTLHours  = 24
	MaxSQLExecRollbackTTLHours      = 168
	DefaultMySQLDDLLockTimeoutSec   = 5
	MaxMySQLDDLLockTimeoutSec       = 30
	DefaultPGDDLLockTimeoutSec      = 2
	MaxPGDDLLockTimeoutSec          = 10
	DefaultPGDDLMaxLockRetries      = 5
	MaxPGDDLMaxLockRetries          = 20

	SQLExecLagCheckAuto     = "auto"
	SQLExecLagCheckRequired = "required"
	SQLExecLagCheckOff      = "off"

	// Closed control, freeze, and lag-gate throttleReason values completing the
	// 13-value SQLExecThrottleReason enum alongside db_maintenance.go AIMD reasons.
	ThrottleReasonChangeFreezeActive     = "change_freeze_active"
	ThrottleReasonControlPlanePollFailed = "control_plane_poll_failed"
	ThrottleReasonPausedByOperator       = "paused_by_operator"
	ThrottleReasonCancelledByOperator    = "cancelled_by_operator"
	ThrottleReasonReplicaLagUnavailable  = "replica_lag_unavailable"
	ThrottleReasonReplicaLagUnmeasured   = "replica_lag_unmeasured"
	ThrottleReasonReplicaLagExceeded     = "replica_lag_exceeded"

	PGRollbackSchemaName         = "_controlhub_rollback"
	MinSQLExecRollbackReasonRune = 5
	MaxSQLExecRollbackReasonRune = 500
)

// ValidSQLExecThrottleReasons returns the exact closed 13-value throttleReason enum.
func ValidSQLExecThrottleReasons() []string {
	return []string{
		ThrottleReasonReplicaLag,
		ThrottleReasonThreadsRunning,
		ThrottleReasonBatchLatency,
		ThrottleReasonLagHold,
		ThrottleReasonManualOverride,
		ThrottleReasonHealthyRecovery,
		ThrottleReasonChangeFreezeActive,
		ThrottleReasonControlPlanePollFailed,
		ThrottleReasonPausedByOperator,
		ThrottleReasonCancelledByOperator,
		ThrottleReasonReplicaLagUnavailable,
		ThrottleReasonReplicaLagUnmeasured,
		ThrottleReasonReplicaLagExceeded,
	}
}

// IsValidSQLExecThrottleReason reports whether reason belongs to the closed
// 13-value SQLExecThrottleReason enum.
func IsValidSQLExecThrottleReason(reason string) bool {
	switch reason {
	case ThrottleReasonReplicaLag,
		ThrottleReasonThreadsRunning,
		ThrottleReasonBatchLatency,
		ThrottleReasonLagHold,
		ThrottleReasonManualOverride,
		ThrottleReasonHealthyRecovery,
		ThrottleReasonChangeFreezeActive,
		ThrottleReasonControlPlanePollFailed,
		ThrottleReasonPausedByOperator,
		ThrottleReasonCancelledByOperator,
		ThrottleReasonReplicaLagUnavailable,
		ThrottleReasonReplicaLagUnmeasured,
		ThrottleReasonReplicaLagExceeded:
		return true
	default:
		return false
	}
}

var pgRollbackTableNameRE = regexp.MustCompile(`^rb_[a-z0-9_]{1,60}$`)

// IsValidPGRollbackTableName strictly validates target-local PostgreSQL
// rollback table identifiers inside _controlhub_rollback.
func IsValidPGRollbackTableName(name string) bool {
	return pgRollbackTableNameRE.MatchString(name)
}

// IsSQLExecDMLMode reports whether mode is a managed DML execution mode.
func IsSQLExecDMLMode(mode string) bool {
	return mode == SQLExecModeDMLSingleTX || mode == SQLExecModeDMLBatched
}

// IsSQLExecDDLMode reports whether mode is an online DDL execution mode.
func IsSQLExecDDLMode(mode string) bool {
	switch mode {
	case SQLExecModeMySQLInstant, SQLExecModeMySQLInplace, SQLExecModeMySQLGhost, SQLExecModeTiDBNative, SQLExecModePGSafeDDL, SQLExecModePGRepack:
		return true
	default:
		return false
	}
}

// IsSQLExecMaintenanceMode reports whether mode is a governed database maintenance mode.
func IsSQLExecMaintenanceMode(mode string) bool {
	return mode == SQLExecModeThrottledArchive || mode == SQLExecModeGhostOrphanCleanup
}

// ValidateSQLExecLagCheckMode validates the closed lagCheckMode enum.
func ValidateSQLExecLagCheckMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", SQLExecLagCheckAuto:
		return SQLExecLagCheckAuto, nil
	case SQLExecLagCheckRequired:
		return SQLExecLagCheckRequired, nil
	case SQLExecLagCheckOff:
		return SQLExecLagCheckOff, nil
	default:
		return "", fmt.Errorf("lagCheckMode must be one of auto, required, off")
	}
}

// ValidateSQLExecControlAction validates the closed POST /changes/{id}/execution/control action enum.
func ValidateSQLExecControlAction(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SQLExecSignalPause:
		return SQLExecSignalPause, nil
	case SQLExecSignalResume:
		return SQLExecSignalResume, nil
	case SQLExecSignalCancel:
		return SQLExecSignalCancel, nil
	case SQLExecSignalThrottleUpdate:
		return SQLExecSignalThrottleUpdate, nil
	default:
		return "", fmt.Errorf("action must be one of pause, resume, cancel, throttle_update")
	}
}

// SQLExecControlParams stores bounded dynamic throttle parameters and internal
// Vault-sealed batch cursor persisted on change_sql_executions.control_params_json
// (never serialized to public API responses).
type SQLExecControlParams struct {
	BatchSize    *uint32                `json:"batchSize,omitempty"`
	SleepMs      *uint32                `json:"sleepMs,omitempty"`
	MaxLagMs     *uint32                `json:"maxLagMs,omitempty"`
	OpaqueCursor string                 `json:"opaqueCursor,omitempty"`
	RunnerJob    *SQLExecRunnerJobState `json:"runnerJob,omitempty"`
}

// SQLExecThrottleState holds sanitized batch/lag throttling telemetry stored in
// change_sql_executions.throttle_state_json. Zero raw business PK values are
// ever stored or returned here.
type SQLExecThrottleState struct {
	BatchNo            uint32  `json:"batchNo"`
	RowsProcessed      uint64  `json:"rowsProcessed"`
	BatchSize          uint32  `json:"batchSize"`
	SleepMs            uint32  `json:"sleepMs"`
	MaxLagMs           uint32  `json:"maxLagMs"`
	ObservedLagMs      *int64  `json:"observedLagMs,omitempty"`
	Throttled          bool    `json:"throttled"`
	ThrottleReason     string  `json:"throttleReason,omitempty"`
	UpdatedAtUTC       string  `json:"updatedAtUtc,omitempty"`
	BatchDurationMs    *int64  `json:"batchDurationMs,omitempty"`
	ThreadsRunning     *int64  `json:"threadsRunning,omitempty"`
	MaxThreadsRunning  *uint32 `json:"maxThreadsRunning,omitempty"`
	AIMDAction         string  `json:"aimdAction,omitempty"`
	RowsArchived       *uint64 `json:"rowsArchived,omitempty"`
	RowsDeleted        *uint64 `json:"rowsDeleted,omitempty"`
	EstimatedTotalRows *uint64 `json:"estimatedTotalRows,omitempty"`
	ETASeconds         *int64  `json:"etaSeconds,omitempty"`
}

// ChangeSQLExecutionControlRequest is the payload for POST /changes/{id}/execution/control.
type ChangeSQLExecutionControlRequest struct {
	Action    string  `json:"action"`
	BatchSize *uint32 `json:"batchSize,omitempty"`
	SleepMs   *uint32 `json:"sleepMs,omitempty"`
	MaxLagMs  *uint32 `json:"maxLagMs,omitempty"`
}

// ChangeSQLExecutionRollbackRequest is the payload for POST /changes/{id}/execution/rollback.
type ChangeSQLExecutionRollbackRequest struct {
	Reason                      string `json:"reason"`
	TOTPCode                    string `json:"totpCode,omitempty"`
	ExpectedFlashbackPlanSHA256 string `json:"expectedFlashbackPlanSha256,omitempty"`
}

// SQLExecRollbackTelemetry captures exact drift-safe rollback counts across
// PostgreSQL target-local CAS rollback and MySQL binlogviz flashback rollback.
type SQLExecRollbackTelemetry struct {
	RestoredRows        uint64 `json:"restoredRows"`
	SkippedDriftedRows  uint64 `json:"skippedDriftedRows"`
	FailedRows          uint64 `json:"failedRows"`
	RollbackTable       string `json:"rollbackTable"`
	Verified            bool   `json:"verified,omitempty"`
	SourceType          string `json:"sourceType,omitempty"`
	FlashbackPlanSHA256 string `json:"flashbackPlanSha256,omitempty"`
	RolledBackAtUTC     string `json:"rolledBackAtUtc"`
}

// ChangeSQLExecutionRollbackResponse wraps POST /changes/{id}/execution/rollback.
type ChangeSQLExecutionRollbackResponse struct {
	Execution ChangeSQLExecution       `json:"execution"`
	Rollback  SQLExecRollbackTelemetry `json:"rollback"`
}
