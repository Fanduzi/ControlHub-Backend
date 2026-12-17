package model

import "time"

// Integration status constants for optional read-only HTTP integrations
// (BinlogServer and TiCDC).
const (
	DBDiagExtStatusAvailable    = "available"
	DBDiagExtStatusUnconfigured = "unconfigured"
	DBDiagExtStatusNotFound     = "not_found"
	DBDiagExtStatusAmbiguous    = "ambiguous"
	DBDiagExtStatusDenied       = "denied"
	DBDiagExtStatusUnreachable  = "unreachable"

	DBDiagDeadlockModeCumulativeDelta = "cumulative_delta"
	DBDiagDeadlockModeBoundedEvents   = "bounded_events"
)

// DBDiagPGReplicaItem summarizes one streaming replica row from pg_stat_replication.
type DBDiagPGReplicaItem struct {
	ApplicationName string `json:"applicationName"`
	State           string `json:"state"`
	SyncState       string `json:"syncState"`
	SyncPriority    int    `json:"syncPriority"`
	ReplayLagBytes  *int64 `json:"replayLagBytes"`
	WriteLagMs      *int64 `json:"writeLagMs"`
	FlushLagMs      *int64 `json:"flushLagMs"`
	ReplayLagMs     *int64 `json:"replayLagMs"`
	CaughtUpIdle    bool   `json:"caughtUpIdle"`
}

// DBDiagPGWalReceiver summarizes standby WAL receiver state from pg_stat_wal_receiver
// and WAL receive/replay LSN diffs.
type DBDiagPGWalReceiver struct {
	Status           string     `json:"status"`
	SenderHost       string     `json:"senderHost"`
	SenderPort       *int       `json:"senderPort"`
	ReceiveLagBytes  *int64     `json:"receiveLagBytes"`
	ReplayLagBytes   *int64     `json:"replayLagBytes"`
	LastXactReplayAt *time.Time `json:"lastXactReplayAt"`
	ReplayAgeMs      *int64     `json:"replayAgeMs"`
	CaughtUpIdle     bool       `json:"caughtUpIdle"`
}

// DBDiagPGSlotItem summarizes one pg_replication_slots entry. Retained WAL bytes
// are measured per slot and NEVER summed across overlapping slots.
type DBDiagPGSlotItem struct {
	SlotName         string  `json:"slotName"`
	SlotType         string  `json:"slotType"`
	Active           bool    `json:"active"`
	WalStatus        string  `json:"walStatus"`
	RetainedWalBytes *uint64 `json:"retainedWalBytes"`
}

// DBDiagPGTableBloatItem reports estimated dead tuple counts from pg_stat_user_tables.
type DBDiagPGTableBloatItem struct {
	SchemaName     string     `json:"schemaName"`
	TableName      string     `json:"tableName"`
	DeadTuples     uint64     `json:"deadTuples"`
	LiveTuples     uint64     `json:"liveTuples"`
	DeadRatioPct   float64    `json:"deadRatioPct"`
	LastAutovacuum *time.Time `json:"lastAutovacuum"`
	LastVacuum     *time.Time `json:"lastVacuum"`
}

// DBDiagPGDatabaseXIDItem reports dual-denominator transaction ID and MultiXact
// age metrics against autovacuum freeze limits and the hard 2^31 wraparound ceiling.
type DBDiagPGDatabaseXIDItem struct {
	Datname                string  `json:"datname"`
	XIDAge                 uint64  `json:"xidAge"`
	AutovacuumFreezeMaxAge uint64  `json:"autovacuumFreezeMaxAge"`
	XIDFreezeRatioPct      float64 `json:"xidFreezeRatioPct"`
	XIDWraparoundPct       float64 `json:"xidWraparoundPct"`
	MXIDAge                uint64  `json:"mxidAge"`
	MXIDFreezeMaxAge       uint64  `json:"mxidFreezeMaxAge"`
	MXIDFreezeRatioPct     float64 `json:"mxidFreezeRatioPct"`
	MXIDWraparoundPct      float64 `json:"mxidWraparoundPct"`
}

// DBDiagPGFreezeAgeTableItem reports one PostgreSQL table/materialized view
// ranked by transaction ID / MultiXact freeze age with a quoted VACUUM FREEZE suggestion.
type DBDiagPGFreezeAgeTableItem struct {
	SchemaName     string `json:"schemaName"`
	TableName      string `json:"tableName"`
	XIDAge         uint64 `json:"xidAge"`
	MXIDAge        uint64 `json:"mxidAge"`
	TableSizeBytes uint64 `json:"tableSizeBytes"`
	SuggestedSQL   string `json:"suggestedSql"`
}

// DBDiagPGBloatXIDSummary aggregates estimated dead-tuple bloat, dual-denominator
// XID/MultiXact wraparound headroom, and top freeze-age tables for PostgreSQL targets.
type DBDiagPGBloatXIDSummary struct {
	Status               string                       `json:"status"`
	DeadTuplesEstimated  bool                         `json:"deadTuplesEstimated"`
	TopDeadTupleTables   []DBDiagPGTableBloatItem     `json:"topDeadTupleTables"`
	Databases            []DBDiagPGDatabaseXIDItem    `json:"databases"`
	MaxXIDFreezeRatioPct *float64                     `json:"maxXidFreezeRatioPct"`
	MaxXIDWraparoundPct  *float64                     `json:"maxXidWraparoundPct"`
	MXIDAge              *uint64                      `json:"mxidAge,omitempty"`
	MXIDWraparoundPct    *float64                     `json:"mxidWraparoundPct,omitempty"`
	MXIDFreezeMaxAge     *uint64                      `json:"mxidFreezeMaxAge,omitempty"`
	MXIDStatus           string                       `json:"mxidStatus,omitempty"`
	TopFreezeAgeTables   []DBDiagPGFreezeAgeTableItem `json:"topFreezeAgeTables,omitempty"`
}

// DBDiagDeadlockEvent captures one grouped bounded deadlock observation from
// TiDB INFORMATION_SCHEMA.CLUSTER_DEADLOCKS (never raw KEY_INFO or SQL).
// OccurTime is nil when the originating TiDB node's process timezone cannot be
// verified unambiguously.
type DBDiagDeadlockEvent struct {
	Instance         string     `json:"instance"`
	DeadlockID       uint64     `json:"deadlockId"`
	OccurTime        *time.Time `json:"occurTime"`
	TryLockTrxID     string     `json:"tryLockTrxId"`
	TrxHoldingLock   string     `json:"trxHoldingLock"`
	CurrentSQLDigest string     `json:"currentSqlDigest"`
	EdgeCount        int        `json:"edgeCount"`
}

// DBDiagTiDBDDLJobItem reports one non-sensitive DDL job from TiDB
// INFORMATION_SCHEMA.DDL_JOBS (strictly omitting raw QUERY text).
type DBDiagTiDBDDLJobItem struct {
	JobID       int64      `json:"jobId"`
	DBName      string     `json:"dbName"`
	TableName   string     `json:"tableName"`
	JobType     string     `json:"jobType"`
	SchemaState string     `json:"schemaState"`
	State       string     `json:"state"`
	RowCount    uint64     `json:"rowCount"`
	StartTime   *time.Time `json:"startTime"`
	EndTime     *time.Time `json:"endTime"`
}

// DBDiagTiDBDDLJobs aggregates bounded read-only TiDB DDL job progress.
type DBDiagTiDBDDLJobs struct {
	Status string                 `json:"status"`
	Items  []DBDiagTiDBDDLJobItem `json:"items"`
}

// DBDiagTiCDCChangefeed summarizes one sanitized TiCDC changefeed lag reading.
// Raw sink URIs and error messages are strictly omitted. LagMs is nil when the
// checkpoint is absent/zero or clock skew prevents a trustworthy measurement.
type DBDiagTiCDCChangefeed struct {
	ChangefeedID         string     `json:"changefeedId"`
	Namespace            string     `json:"namespace"`
	State                string     `json:"state"`
	CheckpointTSO        string     `json:"checkpointTso,omitempty"`
	CheckpointPhysicalAt *time.Time `json:"checkpointPhysicalAt"`
	LagMs                *int64     `json:"lagMs"`
	ClockSkewDetected    bool       `json:"clockSkewDetected"`
}

// DBDiagTiCDCSummary aggregates optional TiCDC HTTP API v2 lag readings across
// all returned changefeeds before capping the display list.
type DBDiagTiCDCSummary struct {
	Status               string                  `json:"status"`
	MaxLagMs             *int64                  `json:"maxLagMs"`
	TotalChangefeeds     int                     `json:"totalChangefeeds,omitempty"`
	FailedOrStoppedCount int                     `json:"failedOrStoppedCount,omitempty"`
	WarningCount         int                     `json:"warningCount,omitempty"`
	ClockSkewCount       int                     `json:"clockSkewCount,omitempty"`
	Truncated            bool                    `json:"truncated,omitempty"`
	Changefeeds          []DBDiagTiCDCChangefeed `json:"changefeeds"`
}

// DBDiagBinlogBackup summarizes optional read-only BinlogServer backup status
// for MySQL/Percona/MariaDB targets without exposing raw errors, paths, or tokens.
type DBDiagBinlogBackup struct {
	Status                string     `json:"status"`
	TaskID                string     `json:"taskId,omitempty"`
	TaskState             string     `json:"taskState,omitempty"`
	ReplicationStatus     string     `json:"replicationStatus,omitempty"`
	WorkerID              string     `json:"workerId,omitempty"`
	MatchedTaskCount      int        `json:"matchedTaskCount,omitempty"`
	LagSeconds            *int64     `json:"lagSeconds"`
	LastEventAt           *time.Time `json:"lastEventAt"`
	WindowStartAt         *time.Time `json:"windowStartAt"`
	WindowEndAt           *time.Time `json:"windowEndAt"`
	WindowContinuous      *bool      `json:"windowContinuous,omitempty"`
	WindowBreakCount      int        `json:"windowBreakCount,omitempty"`
	OpenFindingsCount     int        `json:"openFindingsCount"`
	CriticalFindingsCount int        `json:"criticalFindingsCount"`
	UploadFailureCount    int        `json:"uploadFailureCount"`
}
