package dbdiag

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ErrAmbiguousTableDatabase indicates an unqualified table lookup matched more
// than one database or schema on the target instance.
var ErrAmbiguousTableDatabase = errors.New("table exists in multiple databases; specify database explicitly")

const (
	healthMaxMissingPKTables = 200
	healthMaxTableSizes      = 200
	healthMaxUnusedIndexes   = 100
	healthMaxStatisticsRows  = 3000
	healthMaxAutoIncTables   = 100
	healthMaxSchemaCaptures  = 15
	healthMaxTiDBStaleStats  = 50
	healthMaxTiDBRegionSkews = 50
)

// RawMissingPKTable represents a user base table lacking a PRIMARY KEY.
type RawMissingPKTable struct {
	DatabaseName  string
	TableName     string
	EstimatedRows uint64
	TotalBytes    uint64
}

// RawTableSizeSample represents a single user table's storage and bloat metrics.
type RawTableSizeSample struct {
	DatabaseName    string
	TableName       string
	DataBytes       uint64
	IndexBytes      uint64
	FreeOrDeadBytes *uint64
	EstimatedRows   uint64
	BloatRatioPct   *float64
}

// RawUnusedIndex represents a non-PRIMARY, non-UNIQUE secondary index with zero observed usage.
type RawUnusedIndex struct {
	DatabaseName   string
	TableName      string
	IndexName      string
	IndexSizeBytes *uint64
}

// RawTargetStorageTotal captures the full-instance/database user-table storage
// total independently of any per-table top-N sample cap.
type RawTargetStorageTotal struct {
	DataBytes  uint64
	IndexBytes uint64
	TotalBytes uint64
}

// RawIndexColumn holds one column key-part row from information_schema.STATISTICS or pg_index.
type RawIndexColumn struct {
	DatabaseName string
	TableName    string
	IndexName    string
	IsPrimary    bool
	NonUnique    bool
	SeqInIndex   int
	ColumnName   string
	SubPart      *int
	IndexType    string
}

// RawRedundantIndex represents a redundant or prefix-covered secondary index.
type RawRedundantIndex struct {
	DatabaseName     string
	TableName        string
	IndexName        string
	CoveredByIndex   string
	IndexColumns     []string
	CoveredByColumns []string
	IsUnique         bool
}

// RawAutoIncRisk holds auto-increment or sequence headroom telemetry for one table column.
type RawAutoIncRisk struct {
	DatabaseName  string
	TableName     string
	ColumnName    string
	DataType      string
	ColumnType    string
	CurrentValue  uint64
	MaxValue      uint64
	SaturationPct float64
}

// RawTiDBStaleStats holds one TiDB table with high modify_count / count staleness.
type RawTiDBStaleStats struct {
	DatabaseName string
	TableName    string
	RowCount     uint64
	ModifyCount  uint64
	StalePct     float64
}

// RawTiDBRegionSkew holds one TiDB table showing elevated TiKV region count or empty-region skew.
type RawTiDBRegionSkew struct {
	DatabaseName     string
	TableName        string
	RegionCount      uint64
	EmptyRegionCount uint64
	ApproxTotalBytes uint64
}

// RawTableSchemaCapture carries one bounded CREATE TABLE DDL captured for canonical hashing.
type RawTableSchemaCapture struct {
	DatabaseName string
	TableName    string
	RawDDL       string
}

// RawHealthProfileCollectResult holds all engine-specific read-only metadata
// collected for health scoring, table size history, and canonical DDL capture.
type RawHealthProfileCollectResult struct {
	Server                  ServerInfo
	CapturedAt              time.Time
	Checks                  []model.DBHealthCheckStatus
	MissingPrimaryKeyTables []RawMissingPKTable
	TableSizes              []RawTableSizeSample
	TotalUserStorage        *RawTargetStorageTotal
	UnusedIndexes           []RawUnusedIndex
	RedundantIndexes        []RawRedundantIndex
	AutoIncRisks            []RawAutoIncRisk
	PGXIDHealth             *RawPGXIDHealth
	PGIdleInTx              *model.PGIdleInTxSummary
	TiDBStaleStats          []RawTiDBStaleStats
	TiDBRegionSkews         []RawTiDBRegionSkew
	SchemaCaptures          []RawTableSchemaCapture
}

// SingleTableCaptureResult carries one single-table bounded size + DDL sample
// for GET /databases/{id}/tables/lifecycle?refresh=true.
type SingleTableCaptureResult struct {
	CapturedAt           time.Time
	DatabaseName         string
	TableName            string
	SizeSample           *RawTableSizeSample
	RawDDL               string
	DDLUnavailableReason string
}

// CollectHealthProfile dispatches cross-engine read-only health profile metadata
// collection across MySQL/Percona/MariaDB, TiDB, and PostgreSQL.
func (m *MultiEngineCollector) CollectHealthProfile(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (RawHealthProfileCollectResult, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		return m.mysql.CollectHealthProfile(ctx, rawDSN, policy, pin)
	case model.DBDiagEngineTiDB:
		return m.tidb.CollectHealthProfile(ctx, rawDSN, policy, pin)
	case model.DBDiagEnginePostgreSQL:
		return m.pg.CollectHealthProfile(ctx, rawDSN, policy, pin)
	default:
		return RawHealthProfileCollectResult{
			CapturedAt: time.Now().UTC(),
		}, ErrUnsupportedEngine
	}
}

// CollectSingleTableSnapshot dispatches single-table size + DDL capture for
// lifecycle refresh across MySQL/Percona/MariaDB, TiDB, and PostgreSQL.
func (m *MultiEngineCollector) CollectSingleTableSnapshot(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	databaseName, tableName string,
) (SingleTableCaptureResult, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		return m.mysql.CollectSingleTableSnapshot(ctx, rawDSN, policy, pin, databaseName, tableName)
	case model.DBDiagEngineTiDB:
		return m.tidb.CollectSingleTableSnapshot(ctx, rawDSN, policy, pin, databaseName, tableName)
	case model.DBDiagEnginePostgreSQL:
		return m.pg.CollectSingleTableSnapshot(ctx, rawDSN, policy, pin, databaseName, tableName)
	default:
		return SingleTableCaptureResult{}, ErrUnsupportedEngine
	}
}

func makeCheckStatus(key, status, reason string) model.DBHealthCheckStatus {
	var rPtr *string
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		r := sanitizeBoundedText(trimmed, 240)
		rPtr = &r
	}
	return model.DBHealthCheckStatus{
		CheckKey: key,
		Status:   status,
		Reason:   rPtr,
	}
}
