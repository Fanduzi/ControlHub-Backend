package model

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Closed severity and recommended-action values for PostgreSQL table maintenance
// advisor rows.
const (
	PGAdvisorSeverityHealthy  = "healthy"
	PGAdvisorSeverityWarning  = "warning"
	PGAdvisorSeverityCritical = "critical"

	PGAdvisorActionNone          = ""
	PGAdvisorActionVacuumAnalyze = "vacuum_analyze"
	PGAdvisorActionReviewIndex   = "review_index"

	PGAdvisorMaxTables           = 30
	PGAdvisorMaxUnusedIndexes    = 30
	PGAdvisorMaxSeqScanHotspots  = 20
	PGAdvisorMaxFreezeAgeTables  = 10
	PGAdvisorMaxIdleInTxSessions = 15
	PGAdvisorRepackMinTableBytes = 64 * 1024 * 1024
)

// PGMaintenanceAdvisorSummary aggregates high-level counts and reclaimable
// index storage for GET /databases/{id}/pg-maintenance-advisor.
type PGMaintenanceAdvisorSummary struct {
	TablesAnalyzed              int    `json:"tablesAnalyzed"`
	BloatWarningCount           int    `json:"bloatWarningCount"`
	BloatCriticalCount          int    `json:"bloatCriticalCount"`
	UnusedIndexCount            int    `json:"unusedIndexCount"`
	UnusedIndexReclaimableBytes uint64 `json:"unusedIndexReclaimableBytes"`
	SeqScanHotspotCount         int    `json:"seqScanHotspotCount"`
}

// PGTableMaintenanceItem describes bloat, autovacuum, scan health, and
// pg_repack eligibility for one PostgreSQL user table from pg_stat_user_tables.
type PGTableMaintenanceItem struct {
	SchemaName            string     `json:"schemaName"`
	TableName             string     `json:"tableName"`
	LiveTuples            uint64     `json:"liveTuples"`
	DeadTuples            uint64     `json:"deadTuples"`
	DeadTupleRatioPct     float64    `json:"deadTupleRatioPct"`
	TableSizeBytes        uint64     `json:"tableSizeBytes"`
	SeqScan               uint64     `json:"seqScan"`
	IdxScan               uint64     `json:"idxScan"`
	LastVacuumAt          *time.Time `json:"lastVacuumAt"`
	LastAutovacuumAt      *time.Time `json:"lastAutovacuumAt"`
	LastAnalyzeAt         *time.Time `json:"lastAnalyzeAt"`
	Severity              string     `json:"severity"`
	RecommendedAction     string     `json:"recommendedAction"`
	SuggestedSQL          string     `json:"suggestedSql"`
	HasPrimaryOrUniqueKey bool       `json:"hasPrimaryOrUniqueKey"`
	RepackEligible        bool       `json:"repackEligible"`
	RepackTarget          string     `json:"repackTarget,omitempty"`
}

// PGXIDHealthSummary summarizes cluster-wide PostgreSQL XID & MultiXact
// wraparound headroom and top per-table freeze-age offenders.
type PGXIDHealthSummary struct {
	XIDAge             uint64                       `json:"xidAge"`
	XIDWraparoundPct   float64                      `json:"xidWraparoundPct"`
	XIDFreezeMaxAge    uint64                       `json:"xidFreezeMaxAge"`
	MXIDAge            uint64                       `json:"mxidAge"`
	MXIDWraparoundPct  float64                      `json:"mxidWraparoundPct"`
	MXIDFreezeMaxAge   uint64                       `json:"mxidFreezeMaxAge"`
	Status             string                       `json:"status"`
	TopFreezeAgeTables []DBDiagPGFreezeAgeTableItem `json:"topFreezeAgeTables"`
}

// PGIdleInTxSessionItem reports one sanitized PostgreSQL idle-in-transaction
// session with exact (pid, backendStart) identity for safe remediation handoff.
type PGIdleInTxSessionItem struct {
	PID                int32      `json:"pid"`
	BackendStart       string     `json:"backendStart"`
	DBName             string     `json:"dbName,omitempty"`
	Usename            string     `json:"usename"`
	ApplicationName    string     `json:"applicationName"`
	State              string     `json:"state"`
	XactDurationSec    uint64     `json:"xactDurationSec"`
	IdleDurationSec    uint64     `json:"idleDurationSec"`
	HoldingBackendXmin bool       `json:"holdingBackendXmin"`
	QueryPreview       string     `json:"queryPreview"`
	ObservationHandle  *string    `json:"observationHandle,omitempty"`
	DatID              *uint32    `json:"-"`
	UseSysID           *uint32    `json:"-"`
	BackendType        string     `json:"-"`
	BackendStartTime   *time.Time `json:"-"`
	XactStart          *time.Time `json:"-"`
	QueryStart         *time.Time `json:"-"`
}

// PGIdleInTxSummary summarizes PostgreSQL idle-in-transaction sessions and
// vacuum-horizon blockers from pg_stat_activity.
type PGIdleInTxSummary struct {
	IdleInTxCount         uint64                  `json:"idleInTxCount"`
	MaxIdleInTxSec        uint64                  `json:"maxIdleInTxSec"`
	OldestXminAgeSec      uint64                  `json:"oldestXminAgeSec"`
	Status                string                  `json:"status"`
	Sessions              []PGIdleInTxSessionItem `json:"sessions"`
	HasHoldingBackendXmin bool                    `json:"-"`
	MaxIdleHoldingXminSec uint64                  `json:"-"`
}

// PGUnusedIndexItem describes a non-primary, non-unique, non-constraint
// PostgreSQL index with zero recorded index scans.
type PGUnusedIndexItem struct {
	SchemaName     string `json:"schemaName"`
	TableName      string `json:"tableName"`
	IndexName      string `json:"indexName"`
	IndexSizeBytes uint64 `json:"indexSizeBytes"`
	IdxScan        uint64 `json:"idxScan"`
	IsUnique       bool   `json:"isUnique"`
	IsPrimary      bool   `json:"isPrimary"`
	SuggestedSQL   string `json:"suggestedSql"`
}

// PGSeqScanHotspotItem describes a large PostgreSQL table dominated by
// sequential scans rather than index scans.
type PGSeqScanHotspotItem struct {
	SchemaName     string  `json:"schemaName"`
	TableName      string  `json:"tableName"`
	LiveTuples     uint64  `json:"liveTuples"`
	SeqScan        uint64  `json:"seqScan"`
	IdxScan        uint64  `json:"idxScan"`
	SeqScanPct     float64 `json:"seqScanPct"`
	TableSizeBytes uint64  `json:"tableSizeBytes"`
	Guidance       string  `json:"guidance"`
}

// PGMaintenanceAdvisorResponse is returned by
// GET /databases/{id}/pg-maintenance-advisor.
type PGMaintenanceAdvisorResponse struct {
	DatabaseID            uint64                      `json:"databaseId"`
	DatabaseName          string                      `json:"databaseName"`
	CatalogDatabase       string                      `json:"catalogDatabase,omitempty"`
	Engine                string                      `json:"engine"`
	CollectedAt           time.Time                   `json:"collectedAt"`
	DetailRedactedByScope bool                        `json:"detailRedactedByScope"`
	Summary               PGMaintenanceAdvisorSummary `json:"summary"`
	Tables                []PGTableMaintenanceItem    `json:"tables"`
	UnusedIndexes         []PGUnusedIndexItem         `json:"unusedIndexes"`
	SeqScanHotspots       []PGSeqScanHotspotItem      `json:"seqScanHotspots"`
	XIDHealth             *PGXIDHealthSummary         `json:"xidHealth,omitempty"`
	IdleInTxSummary       *PGIdleInTxSummary          `json:"idleInTxSummary,omitempty"`
}

// QuotePGIdentifier safely double-quotes a PostgreSQL identifier, escaping
// embedded double quotes as "" and rejecting empty strings or identifiers
// containing NUL bytes or control characters (CR/LF).
func QuotePGIdentifier(ident string) (string, bool) {
	if ident == "" {
		return "", false
	}
	for _, r := range ident {
		if r == 0 || r == '\r' || r == '\n' {
			return "", false
		}
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`, true
}

// FormatPGVacuumAnalyzeSQL builds a quoted VACUUM (ANALYZE) statement for
// schema.table, returning empty string if either identifier is unsafe.
func FormatPGVacuumAnalyzeSQL(schemaName, tableName string) string {
	qSchema, ok1 := QuotePGIdentifier(schemaName)
	qTable, ok2 := QuotePGIdentifier(tableName)
	if !ok1 || !ok2 {
		return ""
	}
	return fmt.Sprintf("VACUUM (ANALYZE) %s.%s;", qSchema, qTable)
}

// FormatPGVacuumFreezeAnalyzeSQL builds a quoted VACUUM (FREEZE, ANALYZE)
// statement for schema.table, returning empty string if either identifier is unsafe.
func FormatPGVacuumFreezeAnalyzeSQL(schemaName, tableName string) string {
	qSchema, ok1 := QuotePGIdentifier(schemaName)
	qTable, ok2 := QuotePGIdentifier(tableName)
	if !ok1 || !ok2 {
		return ""
	}
	return fmt.Sprintf("VACUUM (FREEZE, ANALYZE) %s.%s;", qSchema, qTable)
}

// FormatPGRepackTarget builds a strictly double-quoted "schema"."table" target
// string for controlled pg_repack execution.
func FormatPGRepackTarget(schemaName, tableName string) (string, bool) {
	qSchema, ok1 := QuotePGIdentifier(schemaName)
	qTable, ok2 := QuotePGIdentifier(tableName)
	if !ok1 || !ok2 {
		return "", false
	}
	return fmt.Sprintf("%s.%s", qSchema, qTable), true
}

// IsPGRepackEligible reports whether a bloated PostgreSQL table qualifies for
// controlled online pg_repack reorganization.
func IsPGRepackEligible(hasPrimaryOrUniqueKey bool, deadTuples uint64, deadTupleRatioPct float64, tableSizeBytes uint64) bool {
	if !hasPrimaryOrUniqueKey {
		return false
	}
	return (deadTupleRatioPct >= 30.0 && tableSizeBytes >= PGAdvisorRepackMinTableBytes) ||
		(deadTuples >= 100000 && deadTupleRatioPct >= 25.0)
}

// FormatPGDropIndexConcurrentlySQL builds a quoted DROP INDEX CONCURRENTLY IF
// EXISTS statement for schema.index, returning empty string if either
// identifier is unsafe.
func FormatPGDropIndexConcurrentlySQL(schemaName, indexName string) string {
	qSchema, ok1 := QuotePGIdentifier(schemaName)
	qIndex, ok2 := QuotePGIdentifier(indexName)
	if !ok1 || !ok2 {
		return ""
	}
	return fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s.%s;", qSchema, qIndex)
}

// IsPGSeqScanHotspot reports whether a PostgreSQL table satisfies the
// sequential-scan hotspot thresholds (seq_scan > 100, live_tuples >= 10000,
// and seq_scan > idx_scan * 3) without uint64 multiplication overflow.
func IsPGSeqScanHotspot(liveTuples, seqScan, idxScan uint64) bool {
	if seqScan <= 100 || liveTuples < 10000 {
		return false
	}
	if idxScan > math.MaxUint64/3 {
		return false
	}
	return seqScan > idxScan*3
}

// ComputePGDeadTupleRatioPct returns rounded dead / (live + dead) * 100, or 0
// when total tuples is zero.
func ComputePGDeadTupleRatioPct(liveTuples, deadTuples uint64) float64 {
	if deadTuples == 0 {
		return 0
	}
	total := float64(liveTuples) + float64(deadTuples)
	if total <= 0 {
		return 0
	}
	return RoundTwoDecimals((float64(deadTuples) / total) * 100.0)
}

// ComputePGSeqScanPct returns rounded seq / (seq + idx) * 100, or 0 when total
// scans is zero.
func ComputePGSeqScanPct(seqScan, idxScan uint64) float64 {
	if seqScan == 0 {
		return 0
	}
	total := float64(seqScan) + float64(idxScan)
	if total <= 0 {
		return 0
	}
	return RoundTwoDecimals((float64(seqScan) / total) * 100.0)
}

// ClassifyPGTableMaintenance deterministically assigns severity,
// recommendedAction, and suggestedSql for one PostgreSQL user table.
func ClassifyPGTableMaintenance(
	schemaName, tableName string,
	liveTuples, deadTuples, seqScan, idxScan uint64,
	lastVacuumAt, lastAutovacuumAt, lastAnalyzeAt *time.Time,
) (deadRatioPct float64, severity, recommendedAction, suggestedSQL string) {
	deadRatioPct = ComputePGDeadTupleRatioPct(liveTuples, deadTuples)

	isCritical := (deadTuples >= 10000 && deadRatioPct >= 20.0) ||
		(deadTuples >= 100000 && deadRatioPct >= 10.0)
	if isCritical {
		return deadRatioPct, PGAdvisorSeverityCritical, PGAdvisorActionVacuumAnalyze, FormatPGVacuumAnalyzeSQL(schemaName, tableName)
	}

	neverMaintainedLarge := lastAnalyzeAt == nil && lastVacuumAt == nil && lastAutovacuumAt == nil && liveTuples >= 10000
	isWarningBloat := (deadTuples >= 1000 && deadRatioPct >= 10.0) ||
		(deadTuples >= 10000 && deadRatioPct >= 5.0) ||
		neverMaintainedLarge
	if isWarningBloat {
		return deadRatioPct, PGAdvisorSeverityWarning, PGAdvisorActionVacuumAnalyze, FormatPGVacuumAnalyzeSQL(schemaName, tableName)
	}

	if IsPGSeqScanHotspot(liveTuples, seqScan, idxScan) {
		return deadRatioPct, PGAdvisorSeverityWarning, PGAdvisorActionReviewIndex, PGAdvisorActionNone
	}

	return deadRatioPct, PGAdvisorSeverityHealthy, PGAdvisorActionNone, ""
}

// BuildPGSeqScanGuidance returns a concise, actionable recommendation for a
// PostgreSQL sequential-scan hotspot.
func BuildPGSeqScanGuidance(idxScan uint64) string {
	if idxScan == 0 {
		return "No index scans recorded on this large table; inspect frequent WHERE/JOIN filters with EXPLAIN and evaluate adding a selective index via a governed CREATE INDEX CONCURRENTLY change."
	}
	return "Sequential scans outnumber index scans by more than 3x on a large table; review unindexed WHERE/JOIN predicates with EXPLAIN and evaluate adding a selective index via a governed DDL change."
}
