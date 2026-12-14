package model

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/schemadiff"
)

// SchemaDiffRequest requests a live read-only schema comparison between two
// same-family query targets.
type SchemaDiffRequest struct {
	SourceTargetID     uint64   `json:"sourceTargetId"`
	SourceDatabase     string   `json:"sourceDatabase"`
	SourceSchema       string   `json:"sourceSchema,omitempty"`
	TargetTargetID     uint64   `json:"targetTargetId"`
	TargetDatabase     string   `json:"targetDatabase"`
	TargetSchema       string   `json:"targetSchema,omitempty"`
	IncludeDestructive bool     `json:"includeDestructive,omitempty"`
	TablePrefix        string   `json:"tablePrefix,omitempty"`
	TableNames         []string `json:"tableNames,omitempty"`
}

// NormalizeSchemaDiffTableNames validates, deduplicates, and canonically sorts
// an optional explicit list of table names for bounded Schema Diff comparison.
func NormalizeSchemaDiffTableNames(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if len(names) > schemadiff.MaxTablesPerSide {
		return nil, fmt.Errorf("tableNames must contain at most %d tables", schemadiff.MaxTablesPerSide)
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("tableNames must not contain empty entries")
		}
		if _, err := ValidatePlainTextInput("tableNames", trimmed, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return nil, err
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return out, nil
}

// Validate checks shape bounds for SchemaDiffRequest. Engine-conditional PG
// schema requiredness is enforced after resolving the authorized targets.
func (r SchemaDiffRequest) Validate() error {
	if r.SourceTargetID == 0 || r.TargetTargetID == 0 {
		return fmt.Errorf("sourceTargetId and targetTargetId must be positive")
	}
	srcDB := strings.TrimSpace(r.SourceDatabase)
	dstDB := strings.TrimSpace(r.TargetDatabase)
	if srcDB == "" || dstDB == "" {
		return fmt.Errorf("sourceDatabase and targetDatabase are required")
	}
	if _, err := ValidatePlainTextInput("sourceDatabase", srcDB, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
		return err
	}
	if _, err := ValidatePlainTextInput("targetDatabase", dstDB, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.SourceSchema) != "" {
		if _, err := ValidatePlainTextInput("sourceSchema", r.SourceSchema, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.TargetSchema) != "" {
		if _, err := ValidatePlainTextInput("targetSchema", r.TargetSchema, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.TablePrefix) != "" {
		if _, err := ValidatePlainTextInput("tablePrefix", r.TablePrefix, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return err
		}
	}
	if _, err := NormalizeSchemaDiffTableNames(r.TableNames); err != nil {
		return err
	}
	if r.SourceTargetID == r.TargetTargetID &&
		srcDB == dstDB &&
		strings.TrimSpace(r.SourceSchema) == strings.TrimSpace(r.TargetSchema) {
		return fmt.Errorf("source and target endpoint must refer to different databases, schemas, or targets")
	}
	return nil
}

// SchemaDiffEndpointSummary identifies one compared endpoint cleanly without
// ever exposing DSNs, credentials, or hosts.
type SchemaDiffEndpointSummary struct {
	TargetResourceID uint64  `json:"targetResourceId"`
	DisplayName      string  `json:"displayName,omitempty"`
	Engine           string  `json:"engine"`
	EnvironmentTier  *string `json:"environmentTier,omitempty"`
	Database         string  `json:"database"`
	Schema           string  `json:"schema,omitempty"`
	TableCount       int     `json:"tableCount"`
}

// SchemaDiffResponse is the HTTP projection of a completed Schema Diff run.
type SchemaDiffResponse struct {
	ContractVersion     string                            `json:"contractVersion"`
	EngineFamily        string                            `json:"engineFamily"`
	IncludeDestructive  bool                              `json:"includeDestructive"`
	VisibilityFiltered  bool                              `json:"visibilityFiltered,omitempty"`
	Source              SchemaDiffEndpointSummary         `json:"source"`
	Target              SchemaDiffEndpointSummary         `json:"target"`
	SourceTruncated     bool                              `json:"sourceTruncated"`
	TargetTruncated     bool                              `json:"targetTruncated"`
	Truncated           bool                              `json:"truncated"`
	TruncationReason    string                            `json:"truncationReason,omitempty"`
	TablesMissingTarget int                               `json:"tablesMissingInTarget"`
	TablesModified      int                               `json:"tablesModified"`
	TablesExtraTarget   int                               `json:"tablesExtraInTarget"`
	DiffSHA256          string                            `json:"diffSha256"`
	TableDiffs          []schemadiff.TableDiff            `json:"tableDiffs"`
	Statements          []schemadiff.SynthesizedStatement `json:"statements"`
}

// SchemaDiffCreateChangeRequest creates ONE governed managed_sql draft change
// request + pinned precheck from EITHER ONE compile-eligible synthesized DDL
// statement (selectedStatementOrdinal) OR ONE per-table combined repair ALTER
// TABLE statement (selectedCombinedTable).
type SchemaDiffCreateChangeRequest struct {
	SourceTargetID           uint64   `json:"sourceTargetId"`
	SourceDatabase           string   `json:"sourceDatabase"`
	SourceSchema             string   `json:"sourceSchema,omitempty"`
	TargetTargetID           uint64   `json:"targetTargetId"`
	TargetDatabase           string   `json:"targetDatabase"`
	TargetSchema             string   `json:"targetSchema,omitempty"`
	IncludeDestructive       bool     `json:"includeDestructive,omitempty"`
	TablePrefix              string   `json:"tablePrefix,omitempty"`
	TableNames               []string `json:"tableNames,omitempty"`
	ExpectedDiffSHA256       string   `json:"expectedDiffSha256"`
	SelectedStatementOrdinal int      `json:"selectedStatementOrdinal,omitempty"`
	SelectedCombinedTable    string   `json:"selectedCombinedTable,omitempty"`
	Title                    string   `json:"title,omitempty"`
	Description              string   `json:"description,omitempty"`
	RollbackPlan             *string  `json:"rollbackPlan,omitempty"`
	RiskLevel                string   `json:"riskLevel,omitempty"`
	OwningTeamID             *uint64  `json:"owningTeamId,omitempty"`
}

// Validate checks request bounds before re-running live two-sided Schema Diff.
func (r SchemaDiffCreateChangeRequest) Validate() error {
	base := SchemaDiffRequest{
		SourceTargetID:     r.SourceTargetID,
		SourceDatabase:     r.SourceDatabase,
		SourceSchema:       r.SourceSchema,
		TargetTargetID:     r.TargetTargetID,
		TargetDatabase:     r.TargetDatabase,
		TargetSchema:       r.TargetSchema,
		IncludeDestructive: r.IncludeDestructive,
		TablePrefix:        r.TablePrefix,
		TableNames:         r.TableNames,
	}
	if err := base.Validate(); err != nil {
		return err
	}
	if len(strings.TrimSpace(r.ExpectedDiffSHA256)) != 64 || !IsLowerHex(strings.TrimSpace(r.ExpectedDiffSHA256)) {
		return fmt.Errorf("expectedDiffSha256 must be a 64-character lowercase hex SHA-256 digest")
	}
	if r.SelectedStatementOrdinal < 0 {
		return fmt.Errorf("selectedStatementOrdinal must be a positive 1-based statement ordinal")
	}
	hasOrd := r.SelectedStatementOrdinal > 0
	combTbl := strings.TrimSpace(r.SelectedCombinedTable)
	hasComb := combTbl != ""
	if hasOrd == hasComb {
		return fmt.Errorf("exactly one of selectedStatementOrdinal or selectedCombinedTable must be provided")
	}
	if hasComb {
		if _, err := ValidatePlainTextInput("selectedCombinedTable", combTbl, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.Title) != "" {
		if _, err := ValidatePlainTextInput("title", r.Title, 1, MaxChangeTitleRunes, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 1, MaxChangeDescriptionRunes, true); err != nil {
			return err
		}
	}
	if r.RollbackPlan != nil && strings.TrimSpace(*r.RollbackPlan) != "" {
		if _, err := ValidatePlainTextInput("rollbackPlan", *r.RollbackPlan, 1, MaxChangeRollbackPlanRunes, true); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.RiskLevel) != "" {
		if _, err := ValidateChangeRiskLevel(r.RiskLevel); err != nil {
			return err
		}
	}
	if r.OwningTeamID != nil && *r.OwningTeamID == 0 {
		return fmt.Errorf("owningTeamId must be positive when provided")
	}
	return nil
}

// SchemaDiffCreateChangeResponse returns the created managed_sql ChangeRequest
// along with its pinned immutable precheck summary and suggested execution mode.
type SchemaDiffCreateChangeResponse struct {
	Change                 ChangeRequest     `json:"change"`
	Precheck               ChangeSQLPrecheck `json:"precheck"`
	SuggestedExecutionMode string            `json:"suggestedExecutionMode"`
	DiffSHA256             string            `json:"diffSha256"`
}

// IsLowerHex reports whether s is a non-empty lowercase hexadecimal string.
func IsLowerHex(s string) bool {
	if s == "" {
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
