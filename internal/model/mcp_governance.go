package model

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	DisclosureExplainReasonExplicitPolicy    = "explicit_policy"
	DisclosureExplainReasonFailClosedDefault = "fail_closed_default"
	DisclosureExplainVisibilityFullAdmin     = "full_admin"
	DisclosureExplainVisibilityShareableOnly = "shareable_only"
	DisclosureExplainDefaultPolicyBlocked    = "fail_closed_blocked"
)

// MCPCapabilityItem describes one agent-governed action and whether the
// caller's credential carries the required scope (never implying resource access).
type MCPCapabilityItem struct {
	Action        string `json:"action"`
	ToolName      string `json:"toolName,omitempty"`
	RequiredScope string `json:"requiredScope,omitempty"`
	Enabled       bool   `json:"enabled"`
	Notes         string `json:"notes,omitempty"`
}

// MCPHardDeniedItem documents a permanently human-only control-plane boundary
// that no MCP credential or scope can ever perform.
type MCPHardDeniedItem struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// MCPCapabilitiesResponse is returned by GET /mcp/capabilities.
type MCPCapabilitiesResponse struct {
	PrincipalID       uint64              `json:"principalId"`
	PrincipalName     string              `json:"principalName,omitempty"`
	PersonalOwnerID   uint64              `json:"personalOwnerId"`
	GrantedScopes     []MachineScope      `json:"grantedScopes"`
	NonProdSQLOnly    bool                `json:"nonProdSqlOnly"`
	AllowedActions    []MCPCapabilityItem `json:"allowedActions"`
	HardDeniedActions []MCPHardDeniedItem `json:"hardDeniedActions"`
	Disclaimer        string              `json:"disclaimer"`
}

// BuildMCPCapabilities constructs the deterministic allowed vs hard-denied
// capability matrix for a personal credential (or preview for a human operator).
func BuildMCPCapabilities(principalID uint64, principalName string, ownerID uint64, granted []MachineScope) MCPCapabilitiesResponse {
	has := func(s MachineScope) bool {
		return slices.Contains(granted, s)
	}
	scopesCopy := make([]MachineScope, len(granted))
	copy(scopesCopy, granted)

	allowed := []MCPCapabilityItem{
		{
			Action:        "mcp.capabilities.read",
			ToolName:      "get_mcp_capabilities",
			RequiredScope: "any_personal_scope",
			Enabled:       len(granted) > 0,
			Notes:         "Introspects granted credential scopes and hard safety boundaries only.",
		},
		{
			Action:        "inventory.read",
			ToolName:      "list_resources",
			RequiredScope: string(MachineScopeInventoryRead),
			Enabled:       has(MachineScopeInventoryRead),
			Notes:         "Bounded CMDB resource and profile reads within live AccessScope.",
		},
		{
			Action:        "topology.read",
			ToolName:      "traverse_topology",
			RequiredScope: string(MachineScopeRelationsRead),
			Enabled:       has(MachineScopeRelationsRead),
			Notes:         "Directional topology and blast-radius reads within live AccessScope.",
		},
		{
			Action:        "query.read_nonprod",
			ToolName:      "run_readonly_query",
			RequiredScope: string(MachineScopeGovernedSelect),
			Enabled:       has(MachineScopeGovernedSelect),
			Notes:         "Read-only governed SELECT/EXPLAIN on non-production targets; fail-closed masking enforced.",
		},
		{
			Action:        "query.disclosure_explain",
			ToolName:      "explain_column_masking",
			RequiredScope: "governed-select|query_access:request",
			Enabled:       has(MachineScopeGovernedSelect) || has(MachineScopeQueryAccessRequest),
			Notes:         "Lists shareable raw_copy_allowed columns on non-production targets without exposing hidden columns.",
		},
		{
			Action:        "query.schema_diff",
			ToolName:      "diff_database_schema",
			RequiredScope: "sql_change:draft|(governed-select+ops:read)",
			Enabled:       has(MachineScopeSQLChangeDraft) || (has(MachineScopeGovernedSelect) && has(MachineScopeOpsRead)),
			Notes:         "Read-only non-production schema comparison filtered to personal disclosure visibility.",
		},
		{
			Action:        "sql_change.lint",
			ToolName:      "lint_sql_change",
			RequiredScope: string(MachineScopeSQLChangeDraft),
			Enabled:       has(MachineScopeSQLChangeDraft),
			Notes:         "Stateless pure-Go SQL AST safety lint (zero database connections).",
		},
		{
			Action:        "sql_change.draft",
			ToolName:      "create_sql_change_draft",
			RequiredScope: string(MachineScopeSQLChangeDraft),
			Enabled:       has(MachineScopeSQLChangeDraft),
			Notes:         "Creates a draft managed_sql change request on a non-production target for human review.",
		},
		{
			Action:        "sql_change.precheck",
			ToolName:      "run_sql_change_precheck",
			RequiredScope: string(MachineScopeSQLChangeDraft),
			Enabled:       has(MachineScopeSQLChangeDraft),
			Notes:         "Runs zero-write read-only precheck on your own agent-origin non-production draft.",
		},
		{
			Action:        "query_access.request",
			ToolName:      "request_query_access",
			RequiredScope: string(MachineScopeQueryAccessRequest),
			Enabled:       has(MachineScopeQueryAccessRequest),
			Notes:         "Lists own requests and submits pending target_access JIT requests for human admin approval.",
		},
		{
			Action:        "ops.read",
			ToolName:      "list_incidents",
			RequiredScope: string(MachineScopeOpsRead),
			Enabled:       has(MachineScopeOpsRead),
			Notes:         "Read-only incidents, changes, runbooks, dry-runs, SLOs, and SRE metrics.",
		},
		{
			Action:        "investigations.read",
			ToolName:      "list_investigations",
			RequiredScope: string(MachineScopeInvestigationsRead),
			Enabled:       has(MachineScopeInvestigationsRead),
			Notes:         "Read-only deployment/service investigations and saved investigation runs within live AccessScope.",
		},
		{
			Action:        "investigations.draft",
			ToolName:      "save_investigation_draft",
			RequiredScope: string(MachineScopeInvestigationsDraft),
			Enabled:       has(MachineScopeInvestigationsDraft),
			Notes:         "Writes private personal investigation drafts owned by the credential owner.",
		},
		{
			Action:        "postmortem.draft",
			ToolName:      "save_postmortem_draft",
			RequiredScope: string(MachineScopePostmortemDraft),
			Enabled:       has(MachineScopePostmortemDraft),
			Notes:         "Writes private personal postmortem drafts; human promotion required.",
		},
	}

	hardDenied := []MCPHardDeniedItem{
		{
			Action: "change.approve",
			Reason: "Two-person human approval and separation of duties are strictly enforced in ControlHub Console.",
		},
		{
			Action: "change.sql_execution.admit",
			Reason: "Managed SQL DML/DDL execution requires human approval and fresh Step-Up TOTP in ControlHub Console.",
		},
		{
			Action: "change.sql_execution.rollback",
			Reason: "SQL rollback and binlog flashback apply require explicit human authorization in ControlHub Console.",
		},
		{
			Action: "sql_rollout.execute",
			Reason: "Progressive multi-stage SQL rollouts and canary promotions are strictly human-controlled.",
		},
		{
			Action: "query_access_request.approve",
			Reason: "Temporary query access requests require human admin review in ControlHub Console (agent-origin requests cannot use IM one-click approval).",
		},
		{
			Action: "query_disclosure_policy.write",
			Reason: "Column masking and result disclosure policies can only be modified by human admins in ControlHub Console.",
		},
		{
			Action: "sql_change.production_draft",
			Reason: "Personal machine tokens are restricted to non-production SQL targets for drafts, prechecks, and schema diffs.",
		},
	}

	return MCPCapabilitiesResponse{
		PrincipalID:       principalID,
		PrincipalName:     principalName,
		PersonalOwnerID:   ownerID,
		GrantedScopes:     scopesCopy,
		NonProdSQLOnly:    true,
		AllowedActions:    allowed,
		HardDeniedActions: hardDenied,
		Disclaimer:        "Capabilities reflect granted credential scopes only and never imply access to specific CMDB resources, databases, or production targets.",
	}
}

// ChangeSQLDraftCreateRequest creates a draft managed_sql ChangeRequest + pinned
// immutable lint-only precheck via POST /changes/sql-draft.
type ChangeSQLDraftCreateRequest struct {
	TargetResourceID uint64  `json:"targetResourceId"`
	DatabaseName     string  `json:"databaseName"`
	SchemaName       string  `json:"schemaName,omitempty"`
	Engine           string  `json:"engine"`
	Title            string  `json:"title"`
	Description      string  `json:"description,omitempty"`
	ChangeType       string  `json:"changeType"`
	RiskLevel        string  `json:"riskLevel,omitempty"`
	RollbackPlan     *string `json:"rollbackPlan,omitempty"`
	OwningTeamID     *uint64 `json:"owningTeamId,omitempty"`
	SQL              string  `json:"sql"`
}

// Validate checks bounds and enum constraints on ChangeSQLDraftCreateRequest.
func (r ChangeSQLDraftCreateRequest) Validate() error {
	if r.TargetResourceID == 0 {
		return fmt.Errorf("targetResourceId must be positive")
	}
	if _, err := ValidatePlainTextInput("databaseName", r.DatabaseName, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.SchemaName) != "" {
		if _, err := ValidatePlainTextInput("schemaName", r.SchemaName, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
			return err
		}
	}
	eng := strings.ToLower(strings.TrimSpace(r.Engine))
	if eng != DBExecEngineMySQL && eng != DBExecEngineTiDB && eng != DBExecEnginePostgreSQL {
		return fmt.Errorf("engine must be one of mysql, tidb, postgresql")
	}
	if _, err := ValidatePlainTextInput("title", r.Title, 1, MaxChangeTitleRunes, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 0, MaxChangeDescriptionRunes, true); err != nil {
			return err
		}
	}
	ct := strings.ToLower(strings.TrimSpace(r.ChangeType))
	if ct != ChangeTypeDatabaseDDL && ct != ChangeTypeDatabaseDML {
		return fmt.Errorf("changeType must be database_ddl or database_dml")
	}
	if strings.TrimSpace(r.RiskLevel) != "" {
		if _, err := ValidateChangeRiskLevel(r.RiskLevel); err != nil {
			return err
		}
	}
	if r.RollbackPlan != nil && strings.TrimSpace(*r.RollbackPlan) != "" {
		if _, err := ValidatePlainTextInput("rollbackPlan", *r.RollbackPlan, 0, MaxChangeRollbackPlanRunes, true); err != nil {
			return err
		}
	}
	if r.OwningTeamID != nil && *r.OwningTeamID == 0 {
		return fmt.Errorf("owningTeamId must be positive when provided")
	}
	if !utf8.ValidString(r.SQL) || strings.TrimSpace(r.SQL) == "" || len(r.SQL) > 64*1024 {
		return fmt.Errorf("sql must be valid non-empty UTF-8 within 64 KiB")
	}
	return nil
}

// ChangeSQLDraftCreateResponse is returned by POST /changes/sql-draft.
type ChangeSQLDraftCreateResponse struct {
	Change     ChangeRequest     `json:"change"`
	Precheck   ChangeSQLPrecheck `json:"precheck"`
	ReviewPath string            `json:"reviewPath"`
}

// DisclosureExplainColumn describes the effective disclosure policy on one visible column.
type DisclosureExplainColumn struct {
	ColumnName  string `json:"columnName"`
	Mode        string `json:"mode"`
	CopyAllowed bool   `json:"copyAllowed"`
	Reason      string `json:"reason"`
}

// DisclosureExplainResponse is returned by GET /query/disclosure-explain.
type DisclosureExplainResponse struct {
	TargetResourceID    uint64                    `json:"targetResourceId"`
	Engine              string                    `json:"engine"`
	DatabaseName        string                    `json:"databaseName"`
	SchemaName          string                    `json:"schemaName,omitempty"`
	TableName           string                    `json:"tableName"`
	VisibilityScope     string                    `json:"visibilityScope"`
	DefaultPolicy       string                    `json:"defaultPolicy"`
	HiddenColumnsNotice string                    `json:"hiddenColumnsNotice,omitempty"`
	Columns             []DisclosureExplainColumn `json:"columns"`
}
