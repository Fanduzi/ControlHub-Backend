package model

import "time"

const (
	SQLAuditRuleSourceBuiltin             = "builtin"
	SQLAuditRuleSourceGlobalOverride      = "global_override"
	SQLAuditRuleSourceEnvironmentOverride = "environment_override"

	SQLAuditRulePresetDefault         = "default"
	SQLAuditRulePresetDevRelaxed      = "dev_relaxed"
	SQLAuditRulePresetStagingStandard = "staging_standard"
	SQLAuditRulePresetProdStrict      = "prod_strict"
)

// SQLAuditRulePolicyRecord is one persisted row in sql_audit_rule_policies.
type SQLAuditRulePolicyRecord struct {
	EnvironmentID   uint64
	RuleCode        string
	Enabled         bool
	Severity        string
	ThresholdInt    *int
	UpdatedByUserID *uint64
	UpdatedAt       time.Time
}

// SQLAuditRulePolicyItem is one resolved rule entry in SQLAuditRulePolicyResponse.
type SQLAuditRulePolicyItem struct {
	RuleCode            string     `json:"ruleCode"`
	Category            string     `json:"category"`
	Locked              bool       `json:"locked"`
	DefaultEnabled      bool       `json:"defaultEnabled"`
	DefaultSeverity     string     `json:"defaultSeverity"`
	DefaultThresholdInt *int       `json:"defaultThresholdInt"`
	MinThresholdInt     *int       `json:"minThresholdInt"`
	MaxThresholdInt     *int       `json:"maxThresholdInt"`
	Enabled             bool       `json:"enabled"`
	Severity            string     `json:"severity"`
	ThresholdInt        *int       `json:"thresholdInt"`
	Source              string     `json:"source"`
	UpdatedAt           *time.Time `json:"updatedAt"`
}

// SQLAuditRulePolicyResponse is returned by GET /sql-audit-rules, PUT /admin/sql-audit-rules,
// and POST /admin/sql-audit-rules/reset.
type SQLAuditRulePolicyResponse struct {
	EnvironmentID   uint64                   `json:"environmentId"`
	EnvironmentName string                   `json:"environmentName"`
	IsGlobalDefault bool                     `json:"isGlobalDefault"`
	Rules           []SQLAuditRulePolicyItem `json:"rules"`
}

// SQLAuditRuleOverrideInput is one rule override inside PUT /admin/sql-audit-rules.
type SQLAuditRuleOverrideInput struct {
	RuleCode     string `json:"ruleCode"`
	Enabled      *bool  `json:"enabled"`
	Severity     string `json:"severity"`
	ThresholdInt *int   `json:"thresholdInt,omitempty"`
}

// SQLAuditRulePolicyUpdateRequest is the payload for PUT /admin/sql-audit-rules.
// EnvironmentID is required and non-null; explicit 0 targets Global Default.
type SQLAuditRulePolicyUpdateRequest struct {
	EnvironmentID *uint64                     `json:"environmentId"`
	Rules         []SQLAuditRuleOverrideInput `json:"rules"`
}

// SQLAuditRulePolicyResetRequest is the payload for POST /admin/sql-audit-rules/reset.
// EnvironmentID is required and non-null; explicit 0 targets Global Default.
type SQLAuditRulePolicyResetRequest struct {
	EnvironmentID *uint64 `json:"environmentId"`
	Preset        string  `json:"preset"`
}
