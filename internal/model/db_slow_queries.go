package model

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Closed sort keys for GET /databases/{id}/slow-queries/top.
const (
	DBSlowQuerySortTotalLatency = "total_latency"
	DBSlowQuerySortAvgLatency   = "avg_latency"
	DBSlowQuerySortCount        = "count"
	DBSlowQuerySortRowsExamined = "rows_examined"
	DBSlowQuerySortFullScan     = "full_scan"
)

// Closed heuristic risk tags attached to slow query digests.
const (
	DBSlowQueryRiskFullTableScan    = "full_table_scan"
	DBSlowQueryRiskTempDiskTable    = "temp_disk_table"
	DBSlowQueryRiskHighRowsExamined = "high_rows_examined"
	DBSlowQueryRiskHighAvgLatency   = "high_avg_latency"
	DBSlowQueryRiskHighCallVolume   = "high_call_volume"
	DBSlowQueryRiskLowCacheHitRatio = "low_cache_hit_ratio"
	DBSlowQueryRiskHighCopTasks     = "high_cop_tasks"
)

// NormalizeDBSlowQuerySortBy validates and normalizes the sort key.
func NormalizeDBSlowQuerySortBy(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return DBSlowQuerySortTotalLatency, nil
	}
	switch v {
	case DBSlowQuerySortTotalLatency,
		DBSlowQuerySortAvgLatency,
		DBSlowQuerySortCount,
		DBSlowQuerySortRowsExamined,
		DBSlowQuerySortFullScan:
		return v, nil
	default:
		return "", fmt.Errorf("unsupported sortBy %q (expected total_latency, avg_latency, count, rows_examined, or full_scan)", raw)
	}
}

var (
	reSlowDigestAdminCmd   = regexp.MustCompile(`(?i)^\s*(?:show|set|use|create|drop|alter|truncate|grant|revoke|flush)\s`)
	reSlowDigestTxCmd      = regexp.MustCompile(`(?i)^\s*(?:begin|commit|rollback)(?:\s|;|$)`)
	reSlowDigestStartTxCmd = regexp.MustCompile(`(?i)^\s*start\s+transaction(?:\s|;|$)`)
	reSlowDigestSelectSys  = regexp.MustCompile(`(?i)^\s*select\s+@@`)
	reSlowDigestSystemQual = regexp.MustCompile("(?i)(?:^|[^a-z0-9_$])(?:from|join|into|update|table)\\s+[\"`]?(?:performance_schema|information_schema|mysql|sys)[\"`]?\\s*[.]")
)

// IsSystemSlowQuerySchema reports whether schemaName is a MySQL/TiDB internal
// system schema whose digests are excluded by default and never flagged as
// application full-table-scan risks.
func IsSystemSlowQuerySchema(schemaName string) bool {
	switch strings.ToLower(strings.TrimSpace(schemaName)) {
	case "performance_schema", "information_schema", "mysql", "sys":
		return true
	default:
		return false
	}
}

// IsSystemOrNoiseSlowDigestText reports whether a slow-query digest statement
// is an administrative/DDL/transaction/system-variable command or references a
// qualified internal system schema (performance_schema, information_schema,
// mysql, sys) via exact schema-qualifier matching.
func IsSystemOrNoiseSlowDigestText(digestText string) bool {
	trimmed := strings.TrimSpace(digestText)
	if trimmed == "" {
		return false
	}
	return reSlowDigestAdminCmd.MatchString(trimmed) ||
		reSlowDigestTxCmd.MatchString(trimmed) ||
		reSlowDigestStartTxCmd.MatchString(trimmed) ||
		reSlowDigestSelectSys.MatchString(trimmed) ||
		reSlowDigestSystemQual.MatchString(trimmed)
}

// IsEligibleFullTableScanDigest reports whether a slow digest item should be
// flagged as a genuine full_table_scan risk. Zero-row-examined statements,
// system schemas (even when digest text is omitted or includeSystem=true),
// administrative/DDL/session commands, and qualified system-schema probes are
// never flagged as full table scans.
func IsEligibleFullTableScanDigest(item DBDiagSlowDigestItem) bool {
	if item.FullScanCount == 0 || item.RowsExamined == 0 {
		return false
	}
	if IsSystemSlowQuerySchema(item.SchemaName) {
		return false
	}
	if item.DigestText != nil && IsSystemOrNoiseSlowDigestText(*item.DigestText) {
		return false
	}
	return true
}

// EvaluateSlowDigestRiskTags deterministically derives closed heuristic risk
// tags from numeric digest counters (strictly zero SQL parsing of literals).
func EvaluateSlowDigestRiskTags(item DBDiagSlowDigestItem) []string {
	tags := make([]string, 0, 4)
	if IsEligibleFullTableScanDigest(item) {
		tags = append(tags, DBSlowQueryRiskFullTableScan)
	}
	if item.CreatedTmpDiskTables > 0 {
		tags = append(tags, DBSlowQueryRiskTempDiskTable)
	}
	if item.RowsExamined >= 10000 && (item.RowsSent == 0 || item.RowsExamined/item.RowsSent >= 10) {
		tags = append(tags, DBSlowQueryRiskHighRowsExamined)
	}
	if item.AvgLatencyMs >= 100.0 {
		tags = append(tags, DBSlowQueryRiskHighAvgLatency)
	}
	if item.CountStar >= 10000 {
		tags = append(tags, DBSlowQueryRiskHighCallVolume)
	}
	if item.SharedBlksRead != nil && item.SharedBlksHit != nil {
		totalBlks := *item.SharedBlksRead + *item.SharedBlksHit
		if totalBlks >= 1000 {
			hitPct := (float64(*item.SharedBlksHit) / float64(totalBlks)) * 100.0
			if hitPct < 90.0 {
				tags = append(tags, DBSlowQueryRiskLowCacheHitRatio)
			}
		}
	}
	if item.CopTaskCount != nil && *item.CopTaskCount >= 1000 {
		tags = append(tags, DBSlowQueryRiskHighCopTasks)
	}
	return tags
}

// RoundTwoDecimals rounds a float64 to 2 decimal places without NaN/Inf.
func RoundTwoDecimals(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

// DBSlowQueryTopItem enriches one DBDiagSlowDigestItem with share-of-latency,
// heuristic risk tags, and optional non-negative deltas from the latest stored
// snapshot for the same (resource_id, target_generation, schema_name, digest).
type DBSlowQueryTopItem struct {
	DBDiagSlowDigestItem
	LatencySharePct      float64  `json:"latencySharePct"`
	RiskTags             []string `json:"riskTags"`
	DeltaCountStar       *uint64  `json:"deltaCountStar,omitempty"`
	DeltaTotalLatencyMs  *float64 `json:"deltaTotalLatencyMs,omitempty"`
	DeltaRowsExamined    *uint64  `json:"deltaRowsExamined,omitempty"`
	DeltaFullScanCount   *uint64  `json:"deltaFullScanCount,omitempty"`
	CounterResetDetected bool     `json:"counterResetDetected"`
}

// DBSlowQueryTopResponse is returned by GET /databases/{id}/slow-queries/top.
type DBSlowQueryTopResponse struct {
	ResourceID            uint64               `json:"resourceId"`
	ResourceName          string               `json:"resourceName"`
	TargetGeneration      uint64               `json:"targetGeneration"`
	Engine                string               `json:"engine"`
	ServerFlavor          string               `json:"serverFlavor"`
	ServerVersion         string               `json:"serverVersion"`
	CapturedAt            time.Time            `json:"capturedAt"`
	DetailRedactedByScope bool                 `json:"detailRedactedByScope"`
	CapabilityStatus      string               `json:"capabilityStatus"`
	SortBy                string               `json:"sortBy"`
	SchemaFilter          string               `json:"schemaFilter"`
	Limit                 int                  `json:"limit"`
	TotalLatencyMs        float64              `json:"totalLatencyMs"`
	TotalExecutions       uint64               `json:"totalExecutions"`
	FullScanDigests       int                  `json:"fullScanDigests"`
	Items                 []DBSlowQueryTopItem `json:"items"`
	SnapshotPersisted     bool                 `json:"snapshotPersisted"`
}

// DBSlowQueryTrendPoint represents one timestamped bucket across stored
// db_slow_query_snapshots rows for (resource_id, target_generation).
type DBSlowQueryTrendPoint struct {
	CapturedAt               time.Time `json:"capturedAt"`
	DigestCount              int       `json:"digestCount"`
	DeltaCountStar           *uint64   `json:"deltaCountStar"`
	DeltaTotalLatencyMs      *float64  `json:"deltaTotalLatencyMs"`
	DeltaRowsExamined        *uint64   `json:"deltaRowsExamined"`
	DeltaFullScanCount       *uint64   `json:"deltaFullScanCount"`
	CumulativeTotalLatencyMs float64   `json:"cumulativeTotalLatencyMs"`
	CumulativeCountStar      uint64    `json:"cumulativeCountStar"`
	CounterResetDetected     bool      `json:"counterResetDetected"`
}

// DBSlowQueryTrendsResponse is returned by GET /databases/{id}/slow-queries/trends.
type DBSlowQueryTrendsResponse struct {
	ResourceID            uint64                  `json:"resourceId"`
	TargetGeneration      uint64                  `json:"targetGeneration"`
	Engine                string                  `json:"engine"`
	Hours                 int                     `json:"hours"`
	DigestFilter          string                  `json:"digestFilter"`
	SchemaFilter          string                  `json:"schemaFilter"`
	DetailRedactedByScope bool                    `json:"detailRedactedByScope"`
	Points                []DBSlowQueryTrendPoint `json:"points"`
}

// DBSlowQueryDraftIndexRequest creates a governed draft managed_sql database_ddl
// ChangeRequest + pinned SQL precheck for an operator-supplied single-statement
// index DDL linked to a slow query digest.
type DBSlowQueryDraftIndexRequest struct {
	Digest       string  `json:"digest,omitempty"`
	DatabaseName string  `json:"databaseName"`
	SchemaName   string  `json:"schemaName,omitempty"`
	SQL          string  `json:"sql"`
	Title        string  `json:"title,omitempty"`
	Description  string  `json:"description,omitempty"`
	RollbackPlan string  `json:"rollbackPlan,omitempty"`
	RiskLevel    string  `json:"riskLevel,omitempty"`
	OwningTeamID *uint64 `json:"owningTeamId,omitempty"`
}

// Validate enforces bounded request fields before AST/engine validation.
func (r DBSlowQueryDraftIndexRequest) Validate() error {
	if utf8.RuneCountInString(strings.TrimSpace(r.Digest)) > 64 {
		return errors.New("digest must be at most 64 characters")
	}
	db := strings.TrimSpace(r.DatabaseName)
	if db == "" || utf8.RuneCountInString(db) > 128 {
		return errors.New("databaseName is required and must be at most 128 characters")
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.SchemaName)) > 128 {
		return errors.New("schemaName must be at most 128 characters")
	}
	sqlText := strings.TrimSpace(r.SQL)
	if sqlText == "" {
		return errors.New("sql is required")
	}
	if len(sqlText) > 16384 {
		return errors.New("sql must be at most 16384 bytes")
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.Title)) > 240 {
		return errors.New("title must be at most 240 characters")
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.Description)) > 4000 {
		return errors.New("description must be at most 4000 characters")
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.RollbackPlan)) > 4000 {
		return errors.New("rollbackPlan must be at most 4000 characters")
	}
	if risk := strings.ToLower(strings.TrimSpace(r.RiskLevel)); risk != "" {
		switch risk {
		case ChangeRiskLow, ChangeRiskMedium, ChangeRiskHigh, ChangeRiskCritical:
		default:
			return fmt.Errorf("invalid riskLevel %q", r.RiskLevel)
		}
	}
	if r.OwningTeamID != nil && *r.OwningTeamID == 0 {
		return errors.New("owningTeamId must be positive")
	}
	return nil
}

// DBSlowQueryDraftIndexResponse is returned by POST /databases/{id}/slow-queries/draft-index-change.
type DBSlowQueryDraftIndexResponse struct {
	Change                 ChangeRequest     `json:"change"`
	Precheck               ChangeSQLPrecheck `json:"precheck"`
	ReviewPath             string            `json:"reviewPath"`
	SuggestedExecutionMode string            `json:"suggestedExecutionMode"`
}
