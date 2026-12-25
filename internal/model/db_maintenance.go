package model

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Closed cluster maintenance lock states and key resolution sources (v1.24.0).
const (
	ClusterLockStateUnlocked    = "unlocked"
	ClusterLockStateActive      = "active"
	ClusterLockStateUnknownHeld = "unknown_held"

	ClusterKeySourceDatabaseCluster     = "database_cluster"
	ClusterKeySourceReplicationTopology = "replication_topology"
	ClusterKeySourceStandaloneInstance  = "standalone_instance"
)

// Closed throttled data archive actions, AIMD bounds, rejection reasons, and warnings.
const (
	ArchiveActionPurge          = "purge"
	ArchiveActionCopyThenDelete = "copy_then_delete"

	MinArchiveMinBatchSize      = 10
	DefaultArchiveMinBatchSize  = 50
	MaxArchiveMinBatchSize      = 5000
	DefaultArchiveMaxBatchSize  = 2000
	MaxArchiveMaxBatchSize      = 10000
	MinArchiveTargetLatencyMs   = 50
	DefaultArchiveTargetLatency = 250
	MaxArchiveTargetLatencyMs   = 10000
	MinArchiveMaxThreadsRunning = 5
	DefaultArchiveMaxThreads    = 40
	MaxArchiveMaxThreadsRunning = 500
	ArchiveLargeVolumeWarnRows  = 100000
	MaxArchiveWherePredicateLen = 8192

	AIMDActionIncrease = "increase"
	AIMDActionDecrease = "decrease"
	AIMDActionHold     = "hold"

	ThrottleReasonReplicaLag      = "replica_lag"
	ThrottleReasonThreadsRunning  = "threads_running"
	ThrottleReasonBatchLatency    = "batch_latency"
	ThrottleReasonLagHold         = "lag_hold"
	ThrottleReasonManualOverride  = "manual_override"
	ThrottleReasonHealthyRecovery = "healthy_recovery"

	ArchiveRejectEmptyWhere                = "empty_where"
	ArchiveRejectTautologyWhere            = "tautology_where"
	ArchiveRejectUnsafeSQLSyntax           = "unsafe_sql_syntax"
	ArchiveRejectFullTableScan             = "full_table_scan"
	ArchiveRejectTableNotFound             = "table_not_found"
	ArchiveRejectMissingSinglePK           = "missing_single_pk"
	ArchiveRejectTargetRequired            = "archive_target_required"
	ArchiveRejectTargetSameAsSource        = "archive_target_same_as_source"
	ArchiveRejectTargetMissing             = "archive_target_missing"
	ArchiveRejectTargetSchemaMismatch      = "archive_target_schema_mismatch"
	ArchiveRejectForeignKeyChildrenPresent = "foreign_key_children_present"
	ArchiveRejectTriggersPresent           = "triggers_present"
	ArchiveRejectCredentialModeNotAllowed  = "credential_mode_not_allowed"
	ArchiveRejectDatabaseNotAllowed        = "database_not_allowed"

	ArchiveWarnLargeEstimatedVolume       = "large_estimated_volume"
	ArchiveWarnEstimatedRowsExceedsRunCap = "estimated_rows_exceeds_single_run_cap"
	ArchiveWarnReplicaLagNotConfigured    = "replica_lag_not_configured"
	ArchiveWarnPurgeIrreversible          = "purge_irreversible"
)

// Closed gh-ost orphan shadow table cleanup bounds and active/ineligible reason codes.
const (
	MinGhostOrphanCooldownHours     = 24
	DefaultGhostOrphanCooldownHours = 24
	MaxGhostOrphanCooldownHours     = 720
	MaxGhostOrphanCleanupTables     = 20
	GhostOrphanPreDrainSizeBytes    = 100 * 1024 * 1024 // 100 MiB
	GhostOrphanPreDrainRows         = 100000
	MinGhostDrainBatchSize          = 100
	DefaultGhostDrainBatchSize      = 2000
	MaxGhostDrainBatchSize          = 10000
	DefaultGhostDrainSleepMs        = 100
	MaxGhostDrainSleepMs            = 5000

	GhostOrphanSuffixGHO = "gho"
	GhostOrphanSuffixGHC = "ghc"
	GhostOrphanSuffixDEL = "del"

	GhostReasonActiveControlHubExec = "active_controlhub_execution"
	GhostReasonActiveDBSessionOrMDL = "active_db_session_or_mdl"
	GhostReasonRecentGHCHeartbeat   = "recent_ghc_heartbeat"
	GhostReasonCooldownNotElapsed   = "cooldown_not_elapsed"
	GhostReasonUnknownUpdateTime    = "unknown_update_time"
	GhostReasonPairedTableActive    = "paired_table_active"
	GhostReasonActivityProbeFailed  = "activity_probe_failed"
)

var ghostOrphanTableNameRE = regexp.MustCompile(`^_(.+)_(gho|ghc|del)$`)

// ParseGhostOrphanTableName strictly validates a gh-ost shadow/changelog/old
// table name matching ^_(.+)_(gho|ghc|del)$ and extracts its base table name
// and suffix. Normal business tables NEVER match.
func ParseGhostOrphanTableName(tableName string) (baseName string, suffix string, ok bool) {
	m := ghostOrphanTableNameRE.FindStringSubmatch(tableName)
	if len(m) != 3 || strings.TrimSpace(m[1]) == "" {
		return "", "", false
	}
	return m[1], m[2], true
}

// ValidateArchiveAction validates the closed archiveAction enum.
func ValidateArchiveAction(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ArchiveActionPurge:
		return ArchiveActionPurge, nil
	case ArchiveActionCopyThenDelete:
		return ArchiveActionCopyThenDelete, nil
	default:
		return "", fmt.Errorf("archiveAction must be one of purge, copy_then_delete")
	}
}

// DBClusterMaintenanceLockView is the public lock holder view inside
// GET /databases/{id}/maintenance-lock. When HolderRestricted is true, all
// holder identity fields serialize explicitly as JSON null.
type DBClusterMaintenanceLockView struct {
	ID                      uint64    `json:"id"`
	ClusterLockKey          string    `json:"clusterLockKey"`
	LockState               string    `json:"lockState"`
	ExecutionMode           string    `json:"executionMode"`
	HolderExecutionID       *uint64   `json:"holderExecutionId"`
	HolderExecutionKey      *string   `json:"holderExecutionKey"`
	HolderChangeRequestID   *uint64   `json:"holderChangeRequestId"`
	HolderChangeKey         *string   `json:"holderChangeKey"`
	HolderTargetResourceID  *uint64   `json:"holderTargetResourceId"`
	HolderTargetDisplayName *string   `json:"holderTargetDisplayName"`
	HolderRestricted        bool      `json:"holderRestricted"`
	AcquiredAt              time.Time `json:"acquiredAt"`
	UpdatedAt               time.Time `json:"updatedAt"`
}

// DBClusterMaintenanceLockResponse wraps GET /databases/{id}/maintenance-lock.
type DBClusterMaintenanceLockResponse struct {
	ResourceID        uint64                        `json:"resourceId"`
	ClusterLockKey    string                        `json:"clusterLockKey"`
	ClusterKeySource  string                        `json:"clusterKeySource"`
	MemberResourceIDs []uint64                      `json:"memberResourceIds"`
	Locked            bool                          `json:"locked"`
	Lock              *DBClusterMaintenanceLockView `json:"lock"`
}

// DBArchiveEstimateRequest is the payload for POST /databases/{id}/maintenance/archive-estimate.
type DBArchiveEstimateRequest struct {
	ExecCredentialID   uint64 `json:"execCredentialId"`
	DatabaseName       string `json:"databaseName"`
	SchemaName         string `json:"schemaName,omitempty"`
	TableName          string `json:"tableName"`
	WherePredicate     string `json:"wherePredicate"`
	ArchiveAction      string `json:"archiveAction"`
	ArchiveTargetTable string `json:"archiveTargetTable,omitempty"`
}

// DBArchiveEstimateResponse wraps POST /databases/{id}/maintenance/archive-estimate.
type DBArchiveEstimateResponse struct {
	ResourceID           uint64   `json:"resourceId"`
	Engine               string   `json:"engine"`
	DatabaseName         string   `json:"databaseName"`
	SchemaName           string   `json:"schemaName"`
	TableName            string   `json:"tableName"`
	PKColumn             string   `json:"pkColumn"`
	PKType               string   `json:"pkType"`
	ArchiveAction        string   `json:"archiveAction"`
	ArchiveTargetTable   string   `json:"archiveTargetTable"`
	Safe                 bool     `json:"safe"`
	RejectionReasons     []string `json:"rejectionReasons"`
	Warnings             []string `json:"warnings"`
	EstimatedRows        uint64   `json:"estimatedRows"`
	IndexUsed            string   `json:"indexUsed"`
	AccessType           string   `json:"accessType"`
	FullTableScan        bool     `json:"fullTableScan"`
	RecommendedBatchSize uint32   `json:"recommendedBatchSize"`
	RecommendedSleepMs   uint32   `json:"recommendedSleepMs"`
	SuggestedSQL         string   `json:"suggestedSql"`
}

// SQLExecArchiveOptions supplies caller-configured AIMD archiving parameters on
// POST /changes/{id}/execution-plans when executionMode is throttled_archive.
type SQLExecArchiveOptions struct {
	ArchiveAction        string  `json:"archiveAction"`
	ArchiveTargetTable   string  `json:"archiveTargetTable,omitempty"`
	TableName            string  `json:"tableName"`
	WherePredicate       string  `json:"wherePredicate"`
	MinBatchSize         *uint32 `json:"minBatchSize,omitempty"`
	MaxBatchSize         *uint32 `json:"maxBatchSize,omitempty"`
	TargetBatchLatencyMs *uint32 `json:"targetBatchLatencyMs,omitempty"`
	MaxThreadsRunning    *uint32 `json:"maxThreadsRunning,omitempty"`
}

// SQLExecArchiveBounds persists non-sensitive structural archive metadata inside
// change_sql_execution_plans.bounds_json (never leaking raw wherePredicate literals).
type SQLExecArchiveBounds struct {
	ArchiveAction        string `json:"archiveAction"`
	ArchiveTargetTable   string `json:"archiveTargetTable,omitempty"`
	TableName            string `json:"tableName"`
	PKColumn             string `json:"pkColumn"`
	EstimatedRows        uint64 `json:"estimatedRows"`
	IndexUsed            string `json:"indexUsed"`
	MinBatchSize         uint32 `json:"minBatchSize"`
	MaxBatchSize         uint32 `json:"maxBatchSize"`
	TargetBatchLatencyMs uint32 `json:"targetBatchLatencyMs"`
	MaxThreadsRunning    uint32 `json:"maxThreadsRunning"`
}

// DBGhostOrphanItem describes one discovered MySQL gh-ost shadow/changelog/old table.
type DBGhostOrphanItem struct {
	DatabaseName            string     `json:"databaseName"`
	TableName               string     `json:"tableName"`
	BaseTableName           string     `json:"baseTableName"`
	Suffix                  string     `json:"suffix"`
	EstimatedRows           uint64     `json:"estimatedRows"`
	SizeBytes               uint64     `json:"sizeBytes"`
	CreatedAt               *time.Time `json:"createdAt"`
	UpdatedAt               *time.Time `json:"updatedAt"`
	IdleHours               float64    `json:"idleHours"`
	ActiveMigrationDetected bool       `json:"activeMigrationDetected"`
	ActiveMigrationReason   *string    `json:"activeMigrationReason"`
	CooldownSatisfied       bool       `json:"cooldownSatisfied"`
	EligibleForCleanup      bool       `json:"eligibleForCleanup"`
	RequiresPreDrain        bool       `json:"requiresPreDrain"`
	IneligibleReason        *string    `json:"ineligibleReason"`
}

// DBGhostOrphanScanResponse wraps GET /databases/{id}/maintenance/ghost-orphans.
type DBGhostOrphanScanResponse struct {
	ResourceID            uint64              `json:"resourceId"`
	Engine                string              `json:"engine"`
	ClusterLockKey        string              `json:"clusterLockKey"`
	MinCooldownHours      int                 `json:"minCooldownHours"`
	ScannedAt             time.Time           `json:"scannedAt"`
	TotalOrphans          int                 `json:"totalOrphans"`
	EligibleCount         int                 `json:"eligibleCount"`
	TotalReclaimableBytes uint64              `json:"totalReclaimableBytes"`
	Items                 []DBGhostOrphanItem `json:"items"`
}

// SQLExecGhostOrphanTableRef identifies one orphan table selected for cleanup.
type SQLExecGhostOrphanTableRef struct {
	DatabaseName string `json:"databaseName"`
	TableName    string `json:"tableName"`
}

// SQLExecGhostOrphanCleanupOptions supplies caller parameters for
// POST /changes/{id}/execution-plans when executionMode is ghost_orphan_cleanup.
type SQLExecGhostOrphanCleanupOptions struct {
	Tables           []SQLExecGhostOrphanTableRef `json:"tables"`
	MinCooldownHours *int                         `json:"minCooldownHours,omitempty"`
	DrainLargeTables *bool                        `json:"drainLargeTables,omitempty"`
	DrainBatchSize   *uint32                      `json:"drainBatchSize,omitempty"`
	DrainSleepMs     *uint32                      `json:"drainSleepMs,omitempty"`
}

// SQLExecGhostOrphanBoundTable records one compiled orphan table inside plan bounds.
type SQLExecGhostOrphanBoundTable struct {
	DatabaseName     string `json:"databaseName"`
	TableName        string `json:"tableName"`
	BaseTableName    string `json:"baseTableName"`
	Suffix           string `json:"suffix"`
	SizeBytes        uint64 `json:"sizeBytes"`
	EstimatedRows    uint64 `json:"estimatedRows"`
	RequiresPreDrain bool   `json:"requiresPreDrain"`
}

// SQLExecGhostOrphanCleanupBounds stores immutable verified orphan cleanup bounds
// inside change_sql_execution_plans.bounds_json.
type SQLExecGhostOrphanCleanupBounds struct {
	Tables                []SQLExecGhostOrphanBoundTable `json:"tables"`
	MinCooldownHours      int                            `json:"minCooldownHours"`
	DrainLargeTables      bool                           `json:"drainLargeTables"`
	DrainBatchSize        uint32                         `json:"drainBatchSize"`
	DrainSleepMs          uint32                         `json:"drainSleepMs"`
	TotalReclaimableBytes uint64                         `json:"totalReclaimableBytes"`
}
