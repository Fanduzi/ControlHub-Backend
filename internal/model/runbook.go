package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Closed runbook_targets.target_type allowlist (STRICT ZERO RAW SSH / SHELL).
const (
	RunbookTargetTypeWebhook    = "webhook"
	RunbookTargetTypeK8sAPI     = "k8s_api"
	RunbookTargetTypeCIPipeline = "ci_pipeline"
)

// Closed runbooks.action_kind allowlist.
const (
	RunbookActionSOPOnly            = "sop_only"
	RunbookActionWebhookCall        = "webhook_call"
	RunbookActionK8sRolloutRestart  = "k8s_rollout_restart"
	RunbookActionK8sScaleDeployment = "k8s_scale_deployment"
	RunbookActionK8sCordonNode      = "k8s_cordon_node"
	RunbookActionK8sUncordonNode    = "k8s_uncordon_node"
	RunbookActionCIDispatch         = "ci_dispatch"
)

// Closed runbooks.status lifecycle states.
const (
	RunbookStatusDraft     = "draft"
	RunbookStatusPublished = "published"
	RunbookStatusArchived  = "archived"
)

// Closed runbook_executions.status lifecycle states.
const (
	RunbookExecStatusPendingApproval = "pending_approval"
	RunbookExecStatusApproved        = "approved"
	RunbookExecStatusRunning         = "running"
	RunbookExecStatusSucceeded       = "succeeded"
	RunbookExecStatusFailed          = "failed"
	RunbookExecStatusRejected        = "rejected"
	RunbookExecStatusCancelled       = "cancelled"
	RunbookExecStatusUnknown         = "unknown"
)

// Closed parameter validator formats (ZERO user-supplied arbitrary regex!).
const (
	RunbookParamFormatPlainText       = "plain_text"
	RunbookParamFormatK8sDNSLabel     = "k8s_dns_label"
	RunbookParamFormatK8sDNSSubdomain = "k8s_dns_subdomain"
	RunbookParamFormatGitRef          = "git_ref"
	RunbookParamFormatAlnumSlug       = "alnum_slug"
	RunbookParamFormatIntRange        = "int_range"
	RunbookParamFormatEnum            = "enum"
	RunbookParamFormatBool            = "bool"
)

// Supported webhook auth modes and CI providers (closed allowlists).
const (
	RunbookWebhookAuthNone       = "none"
	RunbookWebhookAuthBearer     = "bearer"
	RunbookWebhookAuthHMACSHA256 = "hmac_sha256"

	RunbookCIProviderGitHubActions = "github_actions"
	RunbookCIProviderGitLabCI      = "gitlab_ci"
)

const (
	MaxRunbookTargetNameRunes        = 128
	MaxRunbookTargetDescRunes        = 500
	MaxRunbookTargetTimeoutSeconds   = 15
	DefaultRunbookTargetTimeoutSecs  = 10
	MaxRunbookAllowedNamespaces      = 64
	MaxRunbookAllowedWorkflows       = 64
	MaxRunbookAllowedRefs            = 64
	MaxRunbookNameRunes              = 128
	MaxRunbookDescRunes              = 500
	MaxRunbookSOPMarkdownBytes       = 64 * 1024
	MaxRunbookParametersCount        = 16
	MaxRunbookParamsJSONBytes        = 8 * 1024
	MaxRunbookParamStringBytes       = 256
	MaxRunbookK8sScaleReplicas       = 100
	MaxRunbookResponseReadBytes      = 16 * 1024
	MaxRunbookOutputSummaryBytes     = 4 * 1024
	DefaultRunbookApprovalTTL        = 24 * time.Hour
	MaxRunbookApprovalTTL            = 7 * 24 * time.Hour
	DefaultRunbookExecutionLeaseSecs = 60
	MaxRunbookListPageSize           = 100
)

var (
	runbookSlugRegexp      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,95}$`)
	runbookParamNameRegexp = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,63}$`)
	K8sDNSLabelRegexp      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	K8sDNSSubdomainRegexp  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	RunbookGitRefRegexp    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	RunbookAlnumSlugRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidateRunbookTargetType validates the closed safe target_type allowlist.
func ValidateRunbookTargetType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RunbookTargetTypeWebhook:
		return RunbookTargetTypeWebhook, nil
	case RunbookTargetTypeK8sAPI:
		return RunbookTargetTypeK8sAPI, nil
	case RunbookTargetTypeCIPipeline:
		return RunbookTargetTypeCIPipeline, nil
	default:
		return "", fmt.Errorf("targetType must be one of webhook, k8s_api, ci_pipeline")
	}
}

// ValidateRunbookActionKind validates the closed runbook action_kind allowlist.
func ValidateRunbookActionKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RunbookActionSOPOnly:
		return RunbookActionSOPOnly, nil
	case RunbookActionWebhookCall:
		return RunbookActionWebhookCall, nil
	case RunbookActionK8sRolloutRestart:
		return RunbookActionK8sRolloutRestart, nil
	case RunbookActionK8sScaleDeployment:
		return RunbookActionK8sScaleDeployment, nil
	case RunbookActionK8sCordonNode:
		return RunbookActionK8sCordonNode, nil
	case RunbookActionK8sUncordonNode:
		return RunbookActionK8sUncordonNode, nil
	case RunbookActionCIDispatch:
		return RunbookActionCIDispatch, nil
	default:
		return "", fmt.Errorf("actionKind must be one of sop_only, webhook_call, k8s_rollout_restart, k8s_scale_deployment, k8s_cordon_node, k8s_uncordon_node, ci_dispatch")
	}
}

// RequiredTargetTypeForAction returns the required runbook_targets.target_type
// for actionKind, or "" for sop_only.
func RequiredTargetTypeForAction(actionKind string) string {
	switch actionKind {
	case RunbookActionWebhookCall:
		return RunbookTargetTypeWebhook
	case RunbookActionK8sRolloutRestart, RunbookActionK8sScaleDeployment, RunbookActionK8sCordonNode, RunbookActionK8sUncordonNode:
		return RunbookTargetTypeK8sAPI
	case RunbookActionCIDispatch:
		return RunbookTargetTypeCIPipeline
	default:
		return ""
	}
}

// ValidateRunbookSlug validates a stable ASCII runbook slug.
func ValidateRunbookSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !runbookSlugRegexp.MatchString(s) {
		return "", fmt.Errorf("slug must match ^[a-z0-9][a-z0-9_-]{1,95}$")
	}
	return s, nil
}

// ValidateRunbookParamName validates a parameter schema identifier.
func ValidateRunbookParamName(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !runbookParamNameRegexp.MatchString(s) {
		return "", fmt.Errorf("parameter name %q must match ^[a-zA-Z][a-zA-Z0-9_]{0,63}$", raw)
	}
	return s, nil
}

// ValidateRunbookParamFormat validates the closed parameter format enum.
func ValidateRunbookParamFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RunbookParamFormatPlainText:
		return RunbookParamFormatPlainText, nil
	case RunbookParamFormatK8sDNSLabel:
		return RunbookParamFormatK8sDNSLabel, nil
	case RunbookParamFormatK8sDNSSubdomain:
		return RunbookParamFormatK8sDNSSubdomain, nil
	case RunbookParamFormatGitRef:
		return RunbookParamFormatGitRef, nil
	case RunbookParamFormatAlnumSlug:
		return RunbookParamFormatAlnumSlug, nil
	case RunbookParamFormatIntRange:
		return RunbookParamFormatIntRange, nil
	case RunbookParamFormatEnum:
		return RunbookParamFormatEnum, nil
	case RunbookParamFormatBool:
		return RunbookParamFormatBool, nil
	default:
		return "", fmt.Errorf("parameter format %q is not supported", raw)
	}
}

// ValidateRunbookStatus validates a runbook status filter value.
func ValidateRunbookStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RunbookStatusDraft:
		return RunbookStatusDraft, nil
	case RunbookStatusPublished:
		return RunbookStatusPublished, nil
	case RunbookStatusArchived:
		return RunbookStatusArchived, nil
	default:
		return "", fmt.Errorf("status must be one of draft, published, archived")
	}
}

// ValidateRunbookExecutionStatus validates a runbook execution status filter value.
func ValidateRunbookExecutionStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RunbookExecStatusPendingApproval:
		return RunbookExecStatusPendingApproval, nil
	case RunbookExecStatusApproved:
		return RunbookExecStatusApproved, nil
	case RunbookExecStatusRunning:
		return RunbookExecStatusRunning, nil
	case RunbookExecStatusSucceeded:
		return RunbookExecStatusSucceeded, nil
	case RunbookExecStatusFailed:
		return RunbookExecStatusFailed, nil
	case RunbookExecStatusRejected:
		return RunbookExecStatusRejected, nil
	case RunbookExecStatusCancelled:
		return RunbookExecStatusCancelled, nil
	case RunbookExecStatusUnknown:
		return RunbookExecStatusUnknown, nil
	default:
		return "", fmt.Errorf("status must be a valid runbook execution status")
	}
}

// WebhookTargetConfig holds validated non-secret webhook target configuration.
type WebhookTargetConfig struct {
	URL            string `json:"url"`
	Method         string `json:"method"`
	AuthMode       string `json:"authMode"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
}

// K8sAPITargetConfig holds validated non-secret Kubernetes API target config.
type K8sAPITargetConfig struct {
	ServerURL         string   `json:"serverUrl"`
	CACertPEM         string   `json:"caCertPem"`
	AllowedNamespaces []string `json:"allowedNamespaces"`
	TimeoutSeconds    int      `json:"timeoutSeconds"`
}

// CIPipelineTargetConfig holds validated non-secret CI dispatch target config.
type CIPipelineTargetConfig struct {
	Provider         string   `json:"provider"`
	BaseURL          string   `json:"baseUrl"`
	Owner            string   `json:"owner,omitempty"`
	Repo             string   `json:"repo,omitempty"`
	ProjectID        string   `json:"projectId,omitempty"`
	AllowedWorkflows []string `json:"allowedWorkflows,omitempty"`
	AllowedRefs      []string `json:"allowedRefs,omitempty"`
	CACertPEM        string   `json:"caCertPem,omitempty"`
	TimeoutSeconds   int      `json:"timeoutSeconds"`
}

// RunbookTargetConfig is the typed union serialized to runbook_targets.config_json.
type RunbookTargetConfig struct {
	Webhook    *WebhookTargetConfig    `json:"webhook,omitempty"`
	K8sAPI     *K8sAPITargetConfig     `json:"k8sApi,omitempty"`
	CIPipeline *CIPipelineTargetConfig `json:"ciPipeline,omitempty"`
}

// RunbookTarget is the non-secret API representation of an admin-governed target.
// Secrets are NEVER serialized into API responses.
type RunbookTarget struct {
	ID                 uint64              `json:"id"`
	Name               string              `json:"name"`
	TargetType         string              `json:"targetType"`
	Description        string              `json:"description"`
	ScopeEnvironmentID *uint64             `json:"scopeEnvironmentId"`
	EnvironmentName    *string             `json:"environmentName,omitempty"`
	EnvironmentTier    *string             `json:"environmentTier,omitempty"`
	Config             RunbookTargetConfig `json:"config"`
	HasSecret          bool                `json:"hasSecret"`
	Enabled            bool                `json:"enabled"`
	Version            uint64              `json:"version"`
	CreatedByUserID    uint64              `json:"createdByUserId"`
	UpdatedByUserID    *uint64             `json:"updatedByUserId"`
	CreatedAt          time.Time           `json:"createdAt"`
	UpdatedAt          time.Time           `json:"updatedAt"`
}

// RunbookTargetRecord is the internal persistence representation containing
// Vault-sealed secret columns. Never serialize this type into HTTP responses.
type RunbookTargetRecord struct {
	RunbookTarget
	SecretRef        string `json:"-"`
	SecretCiphertext string `json:"-"`
	SecretKeyID      string `json:"-"`
}

// RunbookTargetListResponse wraps GET /admin/runbook-targets.
type RunbookTargetListResponse struct {
	Items []RunbookTarget `json:"items"`
}

// RunbookTargetCreateRequest is the payload for POST /admin/runbook-targets.
type RunbookTargetCreateRequest struct {
	Name               string              `json:"name"`
	TargetType         string              `json:"targetType"`
	Description        string              `json:"description,omitempty"`
	ScopeEnvironmentID *uint64             `json:"scopeEnvironmentId,omitempty"`
	Config             RunbookTargetConfig `json:"config"`
	AuthSecret         string              `json:"authSecret,omitempty"`
	Enabled            *bool               `json:"enabled,omitempty"`
}

// RunbookTargetUpdateRequest is the payload for PATCH /admin/runbook-targets/{id}.
type RunbookTargetUpdateRequest struct {
	Name                  *string              `json:"name,omitempty"`
	Description           *string              `json:"description,omitempty"`
	ScopeEnvironmentID    *uint64              `json:"scopeEnvironmentId,omitempty"`
	ClearScopeEnvironment bool                 `json:"clearScopeEnvironment,omitempty"`
	Config                *RunbookTargetConfig `json:"config,omitempty"`
	AuthSecret            *string              `json:"authSecret,omitempty"`
	ClearSecret           bool                 `json:"clearSecret,omitempty"`
	Enabled               *bool                `json:"enabled,omitempty"`
}

// RunbookParamSchema defines one strictly typed runbook parameter.
type RunbookParamSchema struct {
	Name        string   `json:"name"`
	Format      string   `json:"format"`
	Required    bool     `json:"required"`
	Description string   `json:"description,omitempty"`
	Default     any      `json:"default,omitempty"`
	MinInt      *int     `json:"minInt,omitempty"`
	MaxInt      *int     `json:"maxInt,omitempty"`
	EnumValues  []string `json:"enumValues,omitempty"`
}

// RunbookActionConfig defines non-secret action parameters bound to a runbook version.
type RunbookActionConfig struct {
	DefaultNamespace  string            `json:"defaultNamespace,omitempty"`
	DefaultDeployment string            `json:"defaultDeployment,omitempty"`
	DefaultNodeName   string            `json:"defaultNodeName,omitempty"`
	DefaultWorkflowID string            `json:"defaultWorkflowId,omitempty"`
	DefaultRef        string            `json:"defaultRef,omitempty"`
	StaticPayload     map[string]string `json:"staticPayload,omitempty"`
}

// RunbookVersion is one immutable snapshot of a runbook's SOP, parameter schema,
// and bound action configuration.
type RunbookVersion struct {
	ID               uint64               `json:"id"`
	RunbookID        uint64               `json:"runbookId"`
	Version          uint32               `json:"version"`
	TargetID         *uint64              `json:"targetId"`
	ActionKind       string               `json:"actionKind"`
	SOPMarkdown      string               `json:"sopMarkdown"`
	ParametersSchema []RunbookParamSchema `json:"parametersSchema"`
	ActionConfig     RunbookActionConfig  `json:"actionConfig"`
	SpecSHA256       string               `json:"specSha256"`
	CreatedByUserID  uint64               `json:"createdByUserId"`
	CreatedAt        time.Time            `json:"createdAt"`
}

// ComputeRunbookVersionSpecSHA256 deterministically hashes an immutable version spec.
func ComputeRunbookVersionSpecSHA256(targetID *uint64, actionKind, sopMarkdown string, schema []RunbookParamSchema, cfg RunbookActionConfig) [32]byte {
	payload := struct {
		TargetID         *uint64              `json:"targetId"`
		ActionKind       string               `json:"actionKind"`
		SOPMarkdown      string               `json:"sopMarkdown"`
		ParametersSchema []RunbookParamSchema `json:"parametersSchema"`
		ActionConfig     RunbookActionConfig  `json:"actionConfig"`
	}{
		TargetID:         targetID,
		ActionKind:       actionKind,
		SOPMarkdown:      sopMarkdown,
		ParametersSchema: schema,
		ActionConfig:     cfg,
	}
	raw, _ := json.Marshal(payload)
	return sha256.Sum256(raw)
}

// CanonicalizeParamsJSON deterministically marshals a validated params map and
// returns its canonical JSON bytes and SHA-256 digest.
func CanonicalizeParamsJSON(params map[string]any) ([]byte, [32]byte, error) {
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return raw, sha256.Sum256(raw), nil
}

// Runbook is the catalog header for a governed operational runbook/SOP.
type Runbook struct {
	ID                 uint64    `json:"id"`
	Slug               string    `json:"slug"`
	Name               string    `json:"name"`
	Description        string    `json:"description"`
	OwningTeamID       *uint64   `json:"owningTeamId"`
	ScopeEnvironmentID *uint64   `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64   `json:"scopeOwnerId"`
	IsGlobal           bool      `json:"isGlobal"`
	TargetID           *uint64   `json:"targetId"`
	ActionKind         string    `json:"actionKind"`
	RequiresApproval   bool      `json:"requiresApproval"`
	RuleKey            *string   `json:"ruleKey,omitempty"`
	ResourceType       *string   `json:"resourceType,omitempty"`
	LatestVersion      uint32    `json:"latestVersion"`
	PublishedVersion   *uint32   `json:"publishedVersion"`
	Status             string    `json:"status"`
	CreatedByUserID    uint64    `json:"createdByUserId"`
	UpdatedByUserID    *uint64   `json:"updatedByUserId"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
	TargetName         *string   `json:"targetName,omitempty"`
	TargetType         *string   `json:"targetType,omitempty"`
	EnvironmentName    *string   `json:"environmentName,omitempty"`
	EnvironmentTier    *string   `json:"environmentTier,omitempty"`
	OwningTeamName     *string   `json:"owningTeamName,omitempty"`
}

// RunbookDetail wraps GET /runbooks/{id} with its immutable versions.
type RunbookDetail struct {
	Runbook  Runbook          `json:"runbook"`
	Versions []RunbookVersion `json:"versions"`
}

// SuggestedRunbookSummary is attached to GET /incidents/{id} after strict live
// AccessScope / is_global filtering ([W1-P0-10]).
type SuggestedRunbookSummary struct {
	ID               uint64  `json:"id"`
	Slug             string  `json:"slug"`
	Name             string  `json:"name"`
	ActionKind       string  `json:"actionKind"`
	RequiresApproval bool    `json:"requiresApproval"`
	PublishedVersion uint32  `json:"publishedVersion"`
	MatchReason      string  `json:"matchReason"`
	RuleKey          *string `json:"ruleKey,omitempty"`
	ResourceType     *string `json:"resourceType,omitempty"`
}

// RunbookListQuery holds validated filters for GET /runbooks.
type RunbookListQuery struct {
	Status        string
	ActionKind    string
	RuleKey       string
	ResourceType  string
	TeamID        *uint64
	EnvironmentID *uint64
	Query         string
	Page          int
	PageSize      int
}

// RunbookListResponse wraps GET /runbooks.
type RunbookListResponse struct {
	Items    []Runbook `json:"items"`
	PageInfo PageInfo  `json:"pageInfo"`
}

// RunbookCreateRequest is the payload for POST /runbooks (creates header + version 1).
type RunbookCreateRequest struct {
	Slug               string               `json:"slug"`
	Name               string               `json:"name"`
	Description        string               `json:"description,omitempty"`
	OwningTeamID       *uint64              `json:"owningTeamId,omitempty"`
	ScopeEnvironmentID *uint64              `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64              `json:"scopeOwnerId,omitempty"`
	IsGlobal           bool                 `json:"isGlobal,omitempty"`
	TargetID           *uint64              `json:"targetId,omitempty"`
	ActionKind         string               `json:"actionKind"`
	RequiresApproval   *bool                `json:"requiresApproval,omitempty"`
	RuleKey            *string              `json:"ruleKey,omitempty"`
	ResourceType       *string              `json:"resourceType,omitempty"`
	SOPMarkdown        string               `json:"sopMarkdown"`
	ParametersSchema   []RunbookParamSchema `json:"parametersSchema,omitempty"`
	ActionConfig       RunbookActionConfig  `json:"actionConfig,omitempty"`
}

// RunbookVersionCreateRequest is the payload for POST /runbooks/{id}/versions.
type RunbookVersionCreateRequest struct {
	TargetID         *uint64              `json:"targetId,omitempty"`
	ActionKind       *string              `json:"actionKind,omitempty"`
	SOPMarkdown      string               `json:"sopMarkdown"`
	ParametersSchema []RunbookParamSchema `json:"parametersSchema,omitempty"`
	ActionConfig     RunbookActionConfig  `json:"actionConfig,omitempty"`
}

// RunbookPublishRequest is the optional payload for POST /runbooks/{id}/publish.
type RunbookPublishRequest struct {
	Version *uint32 `json:"version,omitempty"`
}

// RunbookDryRunRequest is the payload for POST /runbooks/{id}/dry-run.
type RunbookDryRunRequest struct {
	Version            *uint32        `json:"version,omitempty"`
	ResourceID         *uint64        `json:"resourceId,omitempty"`
	ScopeEnvironmentID *uint64        `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64        `json:"scopeOwnerId,omitempty"`
	OwningTeamID       *uint64        `json:"owningTeamId,omitempty"`
	Params             map[string]any `json:"params,omitempty"`
}

// RunbookDryRunBlastRadiusSummary summarizes CMDB impact around the target CI.
type RunbookDryRunBlastRadiusSummary struct {
	RootResourceID         uint64 `json:"rootResourceId"`
	HardImpactCount        int    `json:"hardImpactCount"`
	DegradedImpactCount    int    `json:"degradedImpactCount"`
	RiskImpactCount        int    `json:"riskImpactCount"`
	AffectedEnvironments   int    `json:"affectedEnvironments"`
	AffectedTeams          int    `json:"affectedTeams"`
	RestrictedCount        int    `json:"restrictedCount"`
	HasProductionResources bool   `json:"hasProductionResources"`
}

// RunbookDryRunResponse is returned by POST /runbooks/{id}/dry-run with ZERO
// database writes or external side effects.
type RunbookDryRunResponse struct {
	RunbookID                 uint64                           `json:"runbookId"`
	RunbookSlug               string                           `json:"runbookSlug"`
	RunbookVersion            uint32                           `json:"runbookVersion"`
	ActionKind                string                           `json:"actionKind"`
	TargetID                  *uint64                          `json:"targetId"`
	TargetName                *string                          `json:"targetName,omitempty"`
	TargetType                *string                          `json:"targetType,omitempty"`
	TargetVersion             *uint64                          `json:"targetVersion,omitempty"`
	ValidatedParams           map[string]any                   `json:"validatedParams"`
	ParamsSHA256              string                           `json:"paramsSha256"`
	ResolvedResource          *IncidentResourceSummary         `json:"resolvedResource"`
	BlastRadius               *RunbookDryRunBlastRadiusSummary `json:"blastRadius"`
	ActiveBlockingFreezes     []GovernanceWindowSummary        `json:"activeBlockingFreezes"`
	HiddenBlockingFreezeCount int                              `json:"hiddenBlockingFreezeCount"`
	BlockedByFreeze           bool                             `json:"blockedByFreeze"`
	RequiresApproval          bool                             `json:"requiresApproval"`
	ApprovalPolicy            string                           `json:"approvalPolicy"`
	RequiresProductionMFA     bool                             `json:"requiresProductionMfa"`
	ActionPreview             map[string]any                   `json:"actionPreview"`
}

// RunbookExecution is the API representation of one approval-pinned execution.
type RunbookExecution struct {
	ID                     uint64         `json:"id"`
	ExecutionKey           string         `json:"executionKey"`
	RunbookID              uint64         `json:"runbookId"`
	RunbookSlug            string         `json:"runbookSlug,omitempty"`
	RunbookName            string         `json:"runbookName,omitempty"`
	ActionKind             string         `json:"actionKind,omitempty"`
	RunbookVersion         uint32         `json:"runbookVersion"`
	TargetID               *uint64        `json:"targetId"`
	TargetVersion          *uint64        `json:"targetVersion"`
	ResourceID             *uint64        `json:"resourceId"`
	ScopeEnvironmentID     *uint64        `json:"scopeEnvironmentId"`
	ScopeOwnerID           *uint64        `json:"scopeOwnerId"`
	OwningTeamID           *uint64        `json:"owningTeamId"`
	LinkedIncidentID       *uint64        `json:"linkedIncidentId"`
	LinkedChangeID         *uint64        `json:"linkedChangeId"`
	DryRun                 bool           `json:"dryRun"`
	Params                 map[string]any `json:"params"`
	ParamsSHA256           string         `json:"paramsSha256"`
	Status                 string         `json:"status"`
	RequestedByUserID      uint64         `json:"requestedByUserId"`
	ApprovedByUserID       *uint64        `json:"approvedByUserId"`
	ApprovedAt             *time.Time     `json:"approvedAt"`
	ApprovalExpiresAt      *time.Time     `json:"approvalExpiresAt"`
	RejectedByUserID       *uint64        `json:"rejectedByUserId"`
	RejectionReason        *string        `json:"rejectionReason"`
	ExecutedByUserID       *uint64        `json:"executedByUserId"`
	FreezeOverride         bool           `json:"freezeOverride"`
	FreezeOverrideWindowID *uint64        `json:"freezeOverrideWindowId"`
	FreezeOverrideByUserID *uint64        `json:"freezeOverrideByUserId"`
	FreezeOverrideReason   *string        `json:"freezeOverrideReason"`
	FreezeOverrideAt       *time.Time     `json:"freezeOverrideAt"`
	LeaseExpiresAt         *time.Time     `json:"leaseExpiresAt"`
	HTTPStatus             *int           `json:"httpStatus"`
	OutputSummary          *string        `json:"outputSummary"`
	ErrorCode              *string        `json:"errorCode"`
	StartedAt              *time.Time     `json:"startedAt"`
	CompletedAt            *time.Time     `json:"completedAt"`
	CreatedAt              time.Time      `json:"createdAt"`
	UpdatedAt              time.Time      `json:"updatedAt"`
	RequestedByDisplayName *string        `json:"requestedByDisplayName,omitempty"`
	RequestedByEmail       *string        `json:"requestedByEmail,omitempty"`
	ApprovedByDisplayName  *string        `json:"approvedByDisplayName,omitempty"`
	RejectedByDisplayName  *string        `json:"rejectedByDisplayName,omitempty"`
	ExecutedByDisplayName  *string        `json:"executedByDisplayName,omitempty"`
	TargetName             *string        `json:"targetName,omitempty"`
	TargetType             *string        `json:"targetType,omitempty"`
	ResourceName           *string        `json:"resourceName,omitempty"`
	ResourceDisplayName    *string        `json:"resourceDisplayName,omitempty"`
	EnvironmentName        *string        `json:"environmentName,omitempty"`
	EnvironmentTier        *string        `json:"environmentTier,omitempty"`
	OwningTeamName         *string        `json:"owningTeamName,omitempty"`
}

// Scope returns the execution's ScopeTuple for freeze matching.
func (e RunbookExecution) Scope() ScopeTuple {
	return ScopeTuple{
		EnvironmentID: e.ScopeEnvironmentID,
		OwnerID:       e.ScopeOwnerID,
		TeamID:        e.OwningTeamID,
		ResourceID:    e.ResourceID,
	}
}

// RunbookExecutionCreateRequest is the payload for POST /runbooks/{id}/executions.
type RunbookExecutionCreateRequest struct {
	ResourceID         *uint64        `json:"resourceId,omitempty"`
	ScopeEnvironmentID *uint64        `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64        `json:"scopeOwnerId,omitempty"`
	OwningTeamID       *uint64        `json:"owningTeamId,omitempty"`
	LinkedIncidentID   *uint64        `json:"linkedIncidentId,omitempty"`
	LinkedChangeID     *uint64        `json:"linkedChangeId,omitempty"`
	Params             map[string]any `json:"params,omitempty"`
}

// RunbookExecutionApproveRequest is the optional payload for POST /runbook-executions/{id}/approve.
type RunbookExecutionApproveRequest struct {
	ApprovalTTLHours *int `json:"approvalTtlHours,omitempty"`
}

// RunbookExecutionRejectRequest is the payload for POST /runbook-executions/{id}/reject.
type RunbookExecutionRejectRequest struct {
	Reason string `json:"reason,omitempty"`
}

// RunbookExecutionExecuteRequest is the optional payload for POST /runbook-executions/{id}/execute.
type RunbookExecutionExecuteRequest struct {
	FreezeOverride       bool   `json:"freezeOverride,omitempty"`
	FreezeOverrideReason string `json:"freezeOverrideReason,omitempty"`
}

// RunbookExecutionListQuery holds validated filters for GET /runbook-executions.
type RunbookExecutionListQuery struct {
	RunbookID  *uint64
	IncidentID *uint64
	ChangeID   *uint64
	Statuses   []string
	Page       int
	PageSize   int
}

// RunbookExecutionListResponse wraps GET /runbook-executions.
type RunbookExecutionListResponse struct {
	Items    []RunbookExecution `json:"items"`
	PageInfo PageInfo           `json:"pageInfo"`
}
