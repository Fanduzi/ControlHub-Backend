// Package schemadiff compares relational table/column/index metadata snapshots
// across same-family database targets and synthesizes bounded, safely quoted
// DDL statements with explicit compile-eligibility classification.
package schemadiff

import "time"

const (
	// ContractVersion pins the canonical digest schema for Schema Diff v1.
	ContractVersion = "v1"

	// Bounded catalog limits (zero row reads).
	MaxTablesPerSide      = 200
	MaxColumnsPerTable    = 256
	MaxIndexesPerTable    = 64
	MaxSQLBytesPerStmt    = 64 * 1024
	MaxColumnCommentRunes = 1024
)

// EngineFamily represents the normalized relational family for comparison.
const (
	FamilyMySQL      = "mysql"
	FamilyPostgreSQL = "postgresql"
)

// DefaultKind classifies column default semantics cleanly across engines.
const (
	DefaultNone       = "none"
	DefaultNull       = "null"
	DefaultLiteral    = "literal"
	DefaultExpression = "expression"
)

// TableDiffStatus classifies table differences.
const (
	TableStatusMissingInTarget = "missing_in_target"
	TableStatusModified        = "modified"
	TableStatusExtraInTarget   = "extra_in_target"
)

// MemberDiffStatus classifies column and index differences inside a modified table.
const (
	DiffStatusAdded    = "added"
	DiffStatusModified = "modified"
	DiffStatusDropped  = "dropped"
)

// PreviewOnlyReason explains why a synthesized statement cannot auto-compile under v1.9.0.
const (
	PreviewSnapshotTruncated  = "snapshot_truncated"
	PreviewCreateTable        = "create_table_not_managed_ddl"
	PreviewDropTable          = "drop_table_destructive"
	PreviewUnsupportedAlter   = "unsupported_alter_rewrite"
	PreviewExceedsSQLSize     = "exceeds_sql_size_limit"
	PreviewUnrepresentableDef = "unrepresentable_column_or_index_definition"
)

// Endpoint describes one side of a schema diff comparison.
type Endpoint struct {
	TargetResourceID uint64
	Engine           string // physical engine: mysql, tidb, postgresql
	Database         string
	Schema           string // required for PG, empty for MySQL/TiDB
}

// ColumnMeta captures high-fidelity read-only column metadata.
type ColumnMeta struct {
	Name            string `json:"name"`
	OrdinalPosition int    `json:"ordinalPosition"`
	DataType        string `json:"dataType"`
	ColumnType      string `json:"columnType"`
	Nullable        bool   `json:"nullable"`
	Charset         string `json:"charset,omitempty"`
	Collation       string `json:"collation,omitempty"`
	DefaultKind     string `json:"defaultKind"`
	DefaultValue    string `json:"defaultValue,omitempty"`
	AutoIncrement   bool   `json:"autoIncrement,omitempty"`
	GeneratedExpr   string `json:"generatedExpr,omitempty"`
	Extra           string `json:"extra,omitempty"`
	Identity        string `json:"identity,omitempty"`
	Comment         string `json:"comment,omitempty"`
}

// IndexColumnMeta captures ordered key-part fidelity.
type IndexColumnMeta struct {
	ColumnName   string `json:"columnName,omitempty"`
	Expression   string `json:"expression,omitempty"`
	SubPart      *int   `json:"subPart,omitempty"`
	Direction    string `json:"direction,omitempty"`
	OrdinalInKey int    `json:"ordinalInKey"`
}

// IndexMeta captures high-fidelity index structure.
type IndexMeta struct {
	Name            string            `json:"name"`
	Primary         bool              `json:"primary"`
	Unique          bool              `json:"unique"`
	IndexMethod     string            `json:"indexMethod,omitempty"`
	Columns         []IndexColumnMeta `json:"columns"`
	IncludedColumns []string          `json:"includedColumns,omitempty"`
	Predicate       string            `json:"predicate,omitempty"`
	Valid           bool              `json:"valid"`
}

// TableMeta captures one base table's schema snapshot (zero row reads).
type TableMeta struct {
	Name          string       `json:"name"`
	StorageEngine string       `json:"storageEngine,omitempty"`
	TableCharset  string       `json:"tableCharset,omitempty"`
	TableCollate  string       `json:"tableCollation,omitempty"`
	TableComment  string       `json:"tableComment,omitempty"`
	Columns       []ColumnMeta `json:"columns"`
	Indexes       []IndexMeta  `json:"indexes"`
	TruncatedCols bool         `json:"truncatedColumns,omitempty"`
	TruncatedIdxs bool         `json:"truncatedIndexes,omitempty"`
}

// Snapshot holds one endpoint's complete bounded base-table inventory.
type Snapshot struct {
	Endpoint         Endpoint
	Tables           []TableMeta
	Truncated        bool
	TruncationReason string
	CollectedAt      time.Time
}

// ColumnDiff describes a single column difference between source and target.
type ColumnDiff struct {
	ColumnName  string      `json:"columnName"`
	Status      string      `json:"status"` // added, modified, dropped
	Source      *ColumnMeta `json:"source,omitempty"`
	Target      *ColumnMeta `json:"target,omitempty"`
	Changes     []string    `json:"changes,omitempty"`
	Destructive bool        `json:"destructive"`
	Risky       bool        `json:"risky"`
}

// IndexDiff describes a single index difference between source and target.
type IndexDiff struct {
	IndexName   string     `json:"indexName"`
	Status      string     `json:"status"` // added, modified, dropped
	Source      *IndexMeta `json:"source,omitempty"`
	Target      *IndexMeta `json:"target,omitempty"`
	Changes     []string   `json:"changes,omitempty"`
	Destructive bool       `json:"destructive"`
	Risky       bool       `json:"risky"`
}

// CombinedAlterStatement captures one per-table multi-clause ALTER TABLE
// repair statement so operators can inspect, copy, or submit a single combined
// migration instead of rebuilding large tables once per column/index clause.
type CombinedAlterStatement struct {
	SQL                    string `json:"sql"`
	ClauseCount            int    `json:"clauseCount"`
	Destructive            bool   `json:"destructive"`
	Risky                  bool   `json:"risky"`
	CompileEligible        bool   `json:"compileEligible"`
	SuggestedExecutionMode string `json:"suggestedExecutionMode,omitempty"`
	PreviewOnlyReason      string `json:"previewOnlyReason,omitempty"`
}

// ComputeOptions carries optional deterministic scope filters and validator
// hooks for ComputeWithOptions.
type ComputeOptions struct {
	IncludeDestructive bool
	Validator          CompileEligibilityValidator
	TablePrefix        string
	TableNames         []string
}

// TableDiff summarizes differences for one table.
type TableDiff struct {
	TableName       string                  `json:"tableName"`
	Status          string                  `json:"status"` // missing_in_target, modified, extra_in_target
	Destructive     bool                    `json:"destructive"`
	ColumnDiffs     []ColumnDiff            `json:"columnDiffs,omitempty"`
	IndexDiffs      []IndexDiff             `json:"indexDiffs,omitempty"`
	Truncated       bool                    `json:"truncated,omitempty"`
	SummaryMessages []string                `json:"summaryMessages,omitempty"`
	SourceCreateSQL string                  `json:"sourceCreateSql,omitempty"`
	TargetCreateSQL string                  `json:"targetCreateSql,omitempty"`
	CombinedAlter   *CombinedAlterStatement `json:"combinedAlter,omitempty"`
}

// SynthesizedStatement is one ordered DDL statement produced from a SchemaDiff.
type SynthesizedStatement struct {
	Ordinal                int    `json:"ordinal"`
	TableName              string `json:"tableName"`
	OperationKind          string `json:"operationKind"`
	SQL                    string `json:"sql"`
	Destructive            bool   `json:"destructive"`
	Risky                  bool   `json:"risky"`
	CompileEligible        bool   `json:"compileEligible"`
	SuggestedExecutionMode string `json:"suggestedExecutionMode,omitempty"`
	PreviewOnlyReason      string `json:"previewOnlyReason,omitempty"`
}

// Result is the canonical comparison output before HTTP projection.
type Result struct {
	ContractVersion     string                 `json:"contractVersion"`
	EngineFamily        string                 `json:"engineFamily"`
	IncludeDestructive  bool                   `json:"includeDestructive"`
	SourceTruncated     bool                   `json:"sourceTruncated"`
	TargetTruncated     bool                   `json:"targetTruncated"`
	Truncated           bool                   `json:"truncated"`
	TruncationReason    string                 `json:"truncationReason,omitempty"`
	TablesMissingTarget int                    `json:"tablesMissingInTarget"`
	TablesModified      int                    `json:"tablesModified"`
	TablesExtraTarget   int                    `json:"tablesExtraInTarget"`
	TableDiffs          []TableDiff            `json:"tableDiffs"`
	Statements          []SynthesizedStatement `json:"statements"`
	DiffSHA256          string                 `json:"diffSha256"`
}
