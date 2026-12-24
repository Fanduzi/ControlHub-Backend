package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Closed window identifiers for GET /databases/{id}/workload.
const (
	DBWorkloadWindow15m    = "15m"
	DBWorkloadWindow1h     = "1h"
	DBWorkloadWindow6h     = "6h"
	DBWorkloadWindow24h    = "24h"
	DBWorkloadWindowCustom = "custom"
)

// Closed DML operation filter & dominant op values.
const (
	DBWorkloadOpAll    = "all"
	DBWorkloadOpWrite  = "write"
	DBWorkloadOpDelete = "delete"
	DBWorkloadOpUpdate = "update"
	DBWorkloadOpInsert = "insert"
	DBWorkloadOpSelect = "select"
)

// Closed metric identifiers for GET /databases/{id}/workload.
const (
	DBWorkloadMetricRowsAffected = "rows_affected"
	DBWorkloadMetricQPS          = "qps"
	DBWorkloadMetricLatencyMs    = "latency_ms"
	DBWorkloadMetricRowsExamined = "rows_examined"
)

// Closed capability status values for GET /databases/{id}/workload.
const (
	DBWorkloadCapAvailable        = "available"
	DBWorkloadCapPartial          = "partial"
	DBWorkloadCapUnavailable      = "unavailable"
	DBWorkloadCapPermissionDenied = "permission_denied"
	DBWorkloadCapUnconfigured     = "unconfigured"
	DBWorkloadCapDrift            = "drift"
	DBWorkloadCapUnsupported      = "unsupported"
)

// Closed attribution source values for table workload evidence.
const (
	DBWorkloadSourceTableIO   = "table_io"
	DBWorkloadSourceDigestAST = "digest_ast"
	DBWorkloadSourceHybrid    = "hybrid"
)

// Closed timeline marker kinds overlaid onto workload charts.
const (
	DBWorkloadMarkerAlert       = "alert"
	DBWorkloadMarkerIncident    = "incident"
	DBWorkloadMarkerChange      = "change"
	DBWorkloadMarkerRollout     = "rollout"
	DBWorkloadMarkerMaintenance = "maintenance"
)

const (
	DefaultDBWorkloadLimit    = 10
	MaxDBWorkloadLimit        = 50
	MaxDBWorkloadTableFilter  = 256
	MaxDBWorkloadCustomSpan   = 7 * 24 * time.Hour
	MaxDBWorkloadDigestText   = 512
	MaxDBWorkloadDigestsTable = 5
)

// DBWorkloadQuery holds validated query parameters for GET /databases/{id}/workload.
type DBWorkloadQuery struct {
	Window  string
	From    *time.Time
	To      *time.Time
	Op      string
	Metric  string
	Table   string
	Limit   int
	Refresh bool
}

// ValidateAndNormalize validates query parameters and resolves [from, to] in UTC.
func (q DBWorkloadQuery) ValidateAndNormalize(now time.Time) (DBWorkloadQuery, time.Time, time.Time, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	win := strings.ToLower(strings.TrimSpace(q.Window))
	if win == "" {
		win = DBWorkloadWindow1h
	}
	var fromUTC, toUTC time.Time
	switch win {
	case DBWorkloadWindow15m:
		if q.From != nil || q.To != nil {
			return q, time.Time{}, time.Time{}, errors.New("from and to are only permitted when window=custom")
		}
		toUTC = nowUTC
		fromUTC = nowUTC.Add(-15 * time.Minute)
	case DBWorkloadWindow1h:
		if q.From != nil || q.To != nil {
			return q, time.Time{}, time.Time{}, errors.New("from and to are only permitted when window=custom")
		}
		toUTC = nowUTC
		fromUTC = nowUTC.Add(-1 * time.Hour)
	case DBWorkloadWindow6h:
		if q.From != nil || q.To != nil {
			return q, time.Time{}, time.Time{}, errors.New("from and to are only permitted when window=custom")
		}
		toUTC = nowUTC
		fromUTC = nowUTC.Add(-6 * time.Hour)
	case DBWorkloadWindow24h:
		if q.From != nil || q.To != nil {
			return q, time.Time{}, time.Time{}, errors.New("from and to are only permitted when window=custom")
		}
		toUTC = nowUTC
		fromUTC = nowUTC.Add(-24 * time.Hour)
	case DBWorkloadWindowCustom:
		if q.From == nil || q.To == nil || q.From.IsZero() || q.To.IsZero() {
			return q, time.Time{}, time.Time{}, errors.New("from and to are required when window=custom")
		}
		fromUTC = q.From.UTC().Truncate(time.Microsecond)
		toUTC = q.To.UTC().Truncate(time.Microsecond)
		if !fromUTC.Before(toUTC) {
			return q, time.Time{}, time.Time{}, errors.New("from must be strictly before to")
		}
		if toUTC.Sub(fromUTC) > MaxDBWorkloadCustomSpan {
			return q, time.Time{}, time.Time{}, errors.New("custom window span must not exceed 7 days")
		}
	default:
		return q, time.Time{}, time.Time{}, fmt.Errorf("unsupported window %q (expected 15m, 1h, 6h, 24h, or custom)", q.Window)
	}

	op, err := ValidateDBWorkloadOp(q.Op)
	if err != nil {
		return q, time.Time{}, time.Time{}, err
	}
	metric, err := ValidateDBWorkloadMetric(q.Metric)
	if err != nil {
		return q, time.Time{}, time.Time{}, err
	}
	table := strings.TrimSpace(q.Table)
	if table != "" {
		if !utf8.ValidString(table) || utf8.RuneCountInString(table) > MaxDBWorkloadTableFilter {
			return q, time.Time{}, time.Time{}, fmt.Errorf("table filter must be valid UTF-8 up to %d characters", MaxDBWorkloadTableFilter)
		}
		for _, r := range table {
			if r < 0x20 || r == 0x7f {
				return q, time.Time{}, time.Time{}, errors.New("table filter must not contain control characters")
			}
		}
	}
	limit := q.Limit
	if limit == 0 {
		limit = DefaultDBWorkloadLimit
	}
	if limit < 1 || limit > MaxDBWorkloadLimit {
		return q, time.Time{}, time.Time{}, fmt.Errorf("limit must be between 1 and %d", MaxDBWorkloadLimit)
	}

	norm := DBWorkloadQuery{
		Window:  win,
		From:    &fromUTC,
		To:      &toUTC,
		Op:      op,
		Metric:  metric,
		Table:   table,
		Limit:   limit,
		Refresh: q.Refresh,
	}
	return norm, fromUTC, toUTC, nil
}

// ValidateDBWorkloadOp validates and normalizes the op filter.
func ValidateDBWorkloadOp(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return DBWorkloadOpAll, nil
	}
	switch v {
	case DBWorkloadOpAll, DBWorkloadOpWrite, DBWorkloadOpDelete, DBWorkloadOpUpdate, DBWorkloadOpInsert, DBWorkloadOpSelect:
		return v, nil
	default:
		return "", fmt.Errorf("unsupported op %q (expected all, write, delete, update, insert, or select)", raw)
	}
}

// ValidateDBWorkloadMetric validates and normalizes the metric selector.
func ValidateDBWorkloadMetric(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return DBWorkloadMetricRowsAffected, nil
	}
	switch v {
	case DBWorkloadMetricRowsAffected, DBWorkloadMetricQPS, DBWorkloadMetricLatencyMs, DBWorkloadMetricRowsExamined:
		return v, nil
	default:
		return "", fmt.Errorf("unsupported metric %q (expected rows_affected, qps, latency_ms, or rows_examined)", raw)
	}
}

// FormatTableKey builds the canonical "<db>.<table>" or "<table>" table key.
func FormatTableKey(databaseName, tableName string) string {
	db := strings.TrimSpace(databaseName)
	tbl := strings.TrimSpace(tableName)
	if db == "" {
		return tbl
	}
	return db + "." + tbl
}

// DBWorkloadOpMetrics captures per-operation counters or non-negative deltas.
type DBWorkloadOpMetrics struct {
	StmtCount    uint64  `json:"stmtCount"`
	RowsAffected uint64  `json:"rowsAffected"`
	LatencyMs    float64 `json:"latencyMs"`
	RowsExamined uint64  `json:"rowsExamined"`
}

// DBWorkloadOpBreakdown records per-DML-operation metrics for accurate op filtering.
type DBWorkloadOpBreakdown struct {
	Insert DBWorkloadOpMetrics `json:"insert"`
	Update DBWorkloadOpMetrics `json:"update"`
	Delete DBWorkloadOpMetrics `json:"delete"`
	Select DBWorkloadOpMetrics `json:"select"`
}

// DBWorkloadBinlogIntegration carries non-secret handoff hints for BinlogServer / binlogviz.
type DBWorkloadBinlogIntegration struct {
	Configured      bool      `json:"configured"`
	Provider        *string   `json:"provider"`
	RecommendedFrom time.Time `json:"recommendedFrom"`
	RecommendedTo   time.Time `json:"recommendedTo"`
	FocusTable      *string   `json:"focusTable"`
}

// DBWorkloadSeriesPoint is one chronological bucket on a table workload series.
type DBWorkloadSeriesPoint struct {
	CapturedAt   time.Time `json:"capturedAt"`
	Value        float64   `json:"value"`
	RowsAffected uint64    `json:"rowsAffected"`
	QPS          float64   `json:"qps"`
	LatencyMs    float64   `json:"latencyMs"`
	RowsExamined uint64    `json:"rowsExamined"`
	CounterReset bool      `json:"counterReset"`
}

// DBWorkloadTableSeries is one table's time-series in GET /databases/{id}/workload.
type DBWorkloadTableSeries struct {
	TableKey     string                  `json:"tableKey"`
	DatabaseName string                  `json:"databaseName"`
	TableName    string                  `json:"tableName"`
	DominantOp   string                  `json:"dominantOp"`
	TotalValue   float64                 `json:"totalValue"`
	SurgeRatio   *float64                `json:"surgeRatio"`
	Points       []DBWorkloadSeriesPoint `json:"points"`
}

// DBWorkloadReplicationLagPoint is one time-aligned lag reading from db_diagnostic_snapshots.
type DBWorkloadReplicationLagPoint struct {
	CapturedAt time.Time `json:"capturedAt"`
	MaxLagMs   *int64    `json:"maxLagMs"`
	Status     string    `json:"status"`
}

// DBWorkloadTimelineMarker overlays scoped alerts, incidents, changes, rollouts, or maintenance windows.
type DBWorkloadTimelineMarker struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	OccurredAt time.Time `json:"occurredAt"`
	Title      string    `json:"title"`
	Severity   string    `json:"severity"`
	Status     string    `json:"status"`
	Href       string    `json:"href"`
}

// DBWorkloadDigestItem is one sanitized zero-PII normalized statement digest attributed to a table.
type DBWorkloadDigestItem struct {
	Digest               string   `json:"digest"`
	DigestText           string   `json:"digestText"`
	OpType               string   `json:"opType"`
	StmtCount            uint64   `json:"stmtCount"`
	RowsAffected         uint64   `json:"rowsAffected"`
	TotalLatencyMs       float64  `json:"totalLatencyMs"`
	RowsExamined         uint64   `json:"rowsExamined"`
	WriteTargetConfirmed bool     `json:"writeTargetConfirmed"`
	ReadOnlyJoinedTables []string `json:"readOnlyJoinedTables"`
}

// DBWorkloadTableSummary aggregates one table's workload over the requested window.
type DBWorkloadTableSummary struct {
	TableKey          string                 `json:"tableKey"`
	DatabaseName      string                 `json:"databaseName"`
	TableName         string                 `json:"tableName"`
	DominantOp        string                 `json:"dominantOp"`
	RowsAffected      uint64                 `json:"rowsAffected"`
	QPS               float64                `json:"qps"`
	TotalLatencyMs    float64                `json:"totalLatencyMs"`
	RowsExamined      uint64                 `json:"rowsExamined"`
	WriteSharePct     float64                `json:"writeSharePct"`
	SurgeRatio        *float64               `json:"surgeRatio"`
	AttributionSource string                 `json:"attributionSource"`
	TopDigests        []DBWorkloadDigestItem `json:"topDigests"`
}

// DBWorkloadLagCulprit highlights a table whose write surge coincides with replication lag.
type DBWorkloadLagCulprit struct {
	TableKey      string   `json:"tableKey"`
	DatabaseName  string   `json:"databaseName"`
	TableName     string   `json:"tableName"`
	DominantOp    string   `json:"dominantOp"`
	RowsAffected  uint64   `json:"rowsAffected"`
	WriteSharePct float64  `json:"writeSharePct"`
	SurgeRatio    *float64 `json:"surgeRatio"`
	Reason        string   `json:"reason"`
}

// DBWorkloadAttributionResponse is returned by GET /databases/{id}/workload.
type DBWorkloadAttributionResponse struct {
	ResourceID             uint64                          `json:"resourceId"`
	ResourceName           string                          `json:"resourceName"`
	Engine                 string                          `json:"engine"`
	TargetGeneration       uint64                          `json:"targetGeneration"`
	Window                 string                          `json:"window"`
	From                   time.Time                       `json:"from"`
	To                     time.Time                       `json:"to"`
	Op                     string                          `json:"op"`
	Metric                 string                          `json:"metric"`
	CapabilityStatus       string                          `json:"capabilityStatus"`
	CapabilityReason       *string                         `json:"capabilityReason"`
	WholeInstanceRedacted  bool                            `json:"wholeInstanceRedacted"`
	CounterResetDetected   bool                            `json:"counterResetDetected"`
	Truncated              bool                            `json:"truncated,omitempty"`
	SampleCount            int                             `json:"sampleCount"`
	LatestCapturedAt       *time.Time                      `json:"latestCapturedAt"`
	BinlogIntegration      DBWorkloadBinlogIntegration     `json:"binlogIntegration"`
	Series                 []DBWorkloadTableSeries         `json:"series"`
	ReplicationLagSeries   []DBWorkloadReplicationLagPoint `json:"replicationLagSeries"`
	TimelineMarkers        []DBWorkloadTimelineMarker      `json:"timelineMarkers"`
	Tables                 []DBWorkloadTableSummary        `json:"tables"`
	ReplicationLagCulprits []DBWorkloadLagCulprit          `json:"replicationLagCulprits"`
}

// DBTableWorkloadStatus records the latest collection outcome per target generation.
type DBTableWorkloadStatus struct {
	ResourceID       uint64
	TargetGeneration uint64
	Engine           string
	CapabilityStatus string
	CapabilityReason string
	LastCollectedAt  time.Time
	LastWriteError   string
}

// DBTableWorkloadSample is one collected cumulative table workload observation
// produced by dbdiag collectors prior to reset-safe delta persistence.
type DBTableWorkloadSample struct {
	DatabaseName        string
	TableName           string
	AttributionSource   string
	SourceIntervalEpoch string
	CumInsertRows       uint64
	CumUpdateRows       uint64
	CumDeleteRows       uint64
	CumSelectRows       uint64
	CumStmtCount        uint64
	CumLatencyMs        float64
	CumRowsExamined     uint64
	OpBreakdown         *DBWorkloadOpBreakdown
	TopDigests          []DBWorkloadDigestItem
}

// DBTableWorkloadSnapshotRow is one persisted row from db_table_workload_snapshots.
type DBTableWorkloadSnapshotRow struct {
	ID                   uint64
	ResourceID           uint64
	TargetGeneration     uint64
	Engine               string
	CapturedAt           time.Time
	IntervalSec          *uint32
	DatabaseName         string
	TableName            string
	AttributionSource    string
	SourceIntervalEpoch  string
	CumInsertRows        uint64
	CumUpdateRows        uint64
	CumDeleteRows        uint64
	CumSelectRows        uint64
	CumStmtCount         uint64
	CumLatencyMs         float64
	CumRowsExamined      uint64
	DeltaInsertRows      *uint64
	DeltaUpdateRows      *uint64
	DeltaDeleteRows      *uint64
	DeltaSelectRows      *uint64
	DeltaStmtCount       *uint64
	DeltaLatencyMs       *float64
	DeltaRowsExamined    *uint64
	OpBreakdown          *DBWorkloadOpBreakdown
	TopDigests           []DBWorkloadDigestItem
	TopDigestsHasDelta   bool
	DominantOp           string
	CounterResetDetected bool
}
