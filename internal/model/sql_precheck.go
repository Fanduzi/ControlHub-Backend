package model

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// SQLPrecheckFinding is one structured static or live-impact finding from the
// closed SQL change lint rule catalog (ADR-1).
type SQLPrecheckFinding struct {
	RuleCode       string `json:"ruleCode"`
	Severity       string `json:"severity"`
	Category       string `json:"category"`
	StatementIndex int    `json:"statementIndex"`
	Message        string `json:"message"`
	Suggestion     string `json:"suggestion,omitempty"`
}

// Closed live impact inspection statuses stored on change_sql_prechecks.live_check_status.
const (
	LiveCheckStatusNotRequested       = "not_requested"
	LiveCheckStatusSucceeded          = "succeeded"
	LiveCheckStatusSkippedUnsupported = "skipped_unsupported"
	LiveCheckStatusFailedTarget       = "failed_target"
)

// Closed per-statement Tier B EXPLAIN status values.
const (
	ExplainImpactStatusSucceeded    = "succeeded"
	ExplainImpactStatusFailedTarget = "failed_target"
)

// Controlled failure classifications for live target prechecks (never raw driver text).
const (
	LiveCheckFailureTimeout      = "timeout"
	LiveCheckFailureConnectError = "connect_error"
	LiveCheckFailureQueryError   = "query_error"
)

const (
	MaxSQLPrecheckListPageSize = 50
	MaxLiveImpactTables        = 5
	MaxLiveExplainStatements   = 5
	MaxLiveTableIndexes        = 64
	MaxSQLPrecheckIdentifier   = 128
	MaxSQLPrecheckPreviewChars = 240
)

// BuildSQLPreview collapses runs of whitespace/newlines into a single line
// bounded to at most maxRunes runes (appending "..." when truncated).
func BuildSQLPreview(sqlText string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = MaxSQLPrecheckPreviewChars
	}
	collapsed := strings.Join(strings.Fields(sqlText), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// ValidatePlainTextInput validates UTF-8 plain text rejecting C0/C1 control
// characters, invisible Unicode Cf format characters, and combining-mark-only
// strings that MySQL utf8mb4_0900_ai_ci compares equal to ” (CHECK 3819).
func ValidatePlainTextInput(field, raw string, minRunes, maxRunes int, allowNewlines bool) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%s must be valid UTF-8", field)
	}
	normalized := raw
	if allowNewlines {
		normalized = strings.ReplaceAll(normalized, "\r\n", "\n")
	}
	trimmed := strings.TrimSpace(normalized)
	n := utf8.RuneCountInString(trimmed)
	if n < minRunes || n > maxRunes {
		if minRunes == 0 {
			return "", fmt.Errorf("%s must be at most %d characters", field, maxRunes)
		}
		return "", fmt.Errorf("%s must be between %d and %d characters", field, minRunes, maxRunes)
	}
	hasVisible := false
	for _, r := range trimmed {
		if unicode.IsControl(r) && (!allowNewlines || (r != '\n' && r != '\t')) {
			return "", fmt.Errorf("%s must not contain control characters", field)
		}
		if unicode.Is(unicode.Cf, r) {
			return "", fmt.Errorf("%s must not contain invisible format characters", field)
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			hasVisible = true
		}
	}
	if minRunes > 0 && !hasVisible {
		return "", fmt.Errorf("%s must contain at least one visible character", field)
	}
	return trimmed, nil
}

// SQLLintRequest is the payload for stateless POST /changes/sql-lint.
type SQLLintRequest struct {
	Engine        string  `json:"engine"`
	SQL           string  `json:"sql"`
	EnvironmentID *uint64 `json:"environmentId,omitempty"`
}

// SQLLintResponse is the stateless static lint preview response.
type SQLLintResponse struct {
	Engine              string               `json:"engine"`
	SQLSHA256           string               `json:"sqlSha256"`
	StatementCount      int                  `json:"statementCount"`
	RiskLevel           string               `json:"riskLevel"`
	HasCriticalFindings bool                 `json:"hasCriticalFindings"`
	FindingsTruncated   bool                 `json:"findingsTruncated"`
	Findings            []SQLPrecheckFinding `json:"findings"`
}

// TableIndexSummary describes one non-secret index returned by Tier A catalog inspection.
type TableIndexSummary struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Primary bool     `json:"primary"`
	Columns []string `json:"columns,omitempty"`
}

// TableImpactSummary describes one referenced base table's live cardinality & size.
type TableImpactSummary struct {
	Schema        string              `json:"schema,omitempty"`
	TableName     string              `json:"tableName"`
	Exists        bool                `json:"exists"`
	Engine        string              `json:"engine,omitempty"`
	EstimatedRows int64               `json:"estimatedRows"`
	DataBytes     int64               `json:"dataBytes"`
	IndexBytes    int64               `json:"indexBytes"`
	IndexCount    int                 `json:"indexCount"`
	Indexes       []TableIndexSummary `json:"indexes,omitempty"`
}

// StatementExplainImpact holds one sanitized Tier B read-only EXPLAIN summary.
type StatementExplainImpact struct {
	StatementIndex int           `json:"statementIndex"`
	Kind           string        `json:"kind"`
	Status         string        `json:"status"`
	EstimatedRows  *uint64       `json:"estimatedRows,omitempty"`
	FullTableScan  bool          `json:"fullTableScan"`
	Nodes          []ExplainNode `json:"nodes,omitempty"`
	Risks          []ExplainRisk `json:"risks,omitempty"`
	Truncated      bool          `json:"truncated"`
}

// SQLPrecheckImpact holds Tier A catalog metadata and Tier B read-only EXPLAIN summaries.
type SQLPrecheckImpact struct {
	TargetResourceID      uint64                   `json:"targetResourceId"`
	TargetEngine          string                   `json:"targetEngine"`
	TargetEnvironmentTier string                   `json:"targetEnvironmentTier"`
	DatabaseName          string                   `json:"databaseName,omitempty"`
	SchemaName            string                   `json:"schemaName,omitempty"`
	FailureCode           string                   `json:"failureCode,omitempty"`
	FailureSummary        string                   `json:"failureSummary,omitempty"`
	Tables                []TableImpactSummary     `json:"tables"`
	Explains              []StatementExplainImpact `json:"explains"`
}

// ChangeSQLPrecheck is one append-only immutable SQL precheck evidence record.
type ChangeSQLPrecheck struct {
	ID                      uint64               `json:"id"`
	ChangeRequestID         uint64               `json:"changeRequestId"`
	ChangeSpecSHA256        string               `json:"changeSpecSha256"`
	Engine                  string               `json:"engine"`
	TargetResourceID        *uint64              `json:"targetResourceId"`
	TargetEnvironmentTier   *string              `json:"targetEnvironmentTier"`
	DatabaseName            string               `json:"databaseName"`
	SchemaName              string               `json:"schemaName"`
	SQLText                 string               `json:"sqlText"`
	SQLSHA256               string               `json:"sqlSha256"`
	StatementCount          int                  `json:"statementCount"`
	RiskLevel               string               `json:"riskLevel"`
	HasCriticalFindings     bool                 `json:"hasCriticalFindings"`
	FindingsTruncated       bool                 `json:"findingsTruncated"`
	Findings                []SQLPrecheckFinding `json:"findings"`
	LiveCheckStatus         string               `json:"liveCheckStatus"`
	Impact                  *SQLPrecheckImpact   `json:"impact"`
	CreatedByUserID         uint64               `json:"createdByUserId"`
	ActorMachinePrincipalID *uint64              `json:"actorMachinePrincipalId,omitempty"`
	CreatedAt               time.Time            `json:"createdAt"`
}

// ChangeSQLPrecheckSummary is the compact latest precheck projection embedded on
// GET /changes (sqlPreview only) and GET /changes/{id} (sqlPreview + full sqlText).
type ChangeSQLPrecheckSummary struct {
	ID                    uint64    `json:"id"`
	Engine                string    `json:"engine"`
	SQLSHA256             string    `json:"sqlSha256"`
	StatementCount        int       `json:"statementCount"`
	RiskLevel             string    `json:"riskLevel"`
	HasCriticalFindings   bool      `json:"hasCriticalFindings"`
	FindingCount          int       `json:"findingCount"`
	LiveCheckStatus       string    `json:"liveCheckStatus"`
	TargetResourceID      *uint64   `json:"targetResourceId"`
	TargetEnvironmentTier *string   `json:"-"`
	DatabaseName          string    `json:"databaseName,omitempty"`
	SchemaName            string    `json:"schemaName,omitempty"`
	SQLPreview            string    `json:"sqlPreview,omitempty"`
	SQLText               string    `json:"sqlText,omitempty"`
	ChangeSpecSHA256      string    `json:"changeSpecSha256,omitempty"`
	CreatedByUserID       uint64    `json:"createdByUserId"`
	CreatedByDisplayName  *string   `json:"createdByDisplayName,omitempty"`
	CreatedAt             time.Time `json:"createdAt"`
}

// ChangeSQLPrecheckCreateRequest is the payload for POST /changes/{id}/sql-prechecks.
type ChangeSQLPrecheckCreateRequest struct {
	Engine           string  `json:"engine"`
	SQL              string  `json:"sql"`
	TargetResourceID *uint64 `json:"targetResourceId,omitempty"`
	Database         *string `json:"database,omitempty"`
	Schema           *string `json:"schema,omitempty"`
}

// ChangeSQLPrecheckListResponse wraps GET /changes/{id}/sql-prechecks.
type ChangeSQLPrecheckListResponse struct {
	Items    []ChangeSQLPrecheck `json:"items"`
	PageInfo PageInfo            `json:"pageInfo"`
}
