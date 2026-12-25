package model

import (
	"fmt"
	"strings"
	"time"
)

// Closed approval workflow ticket kinds.
const (
	ApprovalTicketKindChangeRequest = "change_request"
	ApprovalTicketKindDataExport    = "data_export"
	ApprovalTicketKindQueryAccess   = "query_access"
)

// Closed approval workflow stage approver kinds.
const (
	ApprovalApproverKindTeamLead   = "team_lead"
	ApprovalApproverKindTeamMember = "team_member"
	ApprovalApproverKindAdmin      = "admin"
)

// Closed approval workflow step lifecycle states.
const (
	ApprovalStepStatusPending  = "pending"
	ApprovalStepStatusApproved = "approved"
	ApprovalStepStatusRejected = "rejected"
	ApprovalStepStatusSkipped  = "skipped"
)

const (
	ApprovalAutoApprovedDecisionNote = "auto_approved_by_policy"
	MaxApprovalWorkflowStages        = 3
	MaxApprovalWorkflowNameRunes     = 120
	MaxApprovalWorkflowDescRunes     = 500
	DefaultApprovalWorkflowPriority  = 100
	MaxApprovalWorkflowPriority      = 10000
)

// ValidateApprovalTicketKind validates the closed ticket_kind enum.
func ValidateApprovalTicketKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ApprovalTicketKindChangeRequest:
		return ApprovalTicketKindChangeRequest, nil
	case ApprovalTicketKindDataExport:
		return ApprovalTicketKindDataExport, nil
	case ApprovalTicketKindQueryAccess:
		return ApprovalTicketKindQueryAccess, nil
	default:
		return "", fmt.Errorf("ticketKind must be one of change_request, data_export, query_access")
	}
}

// ValidateApprovalApproverKind validates the closed approver_kind enum.
func ValidateApprovalApproverKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ApprovalApproverKindTeamLead:
		return ApprovalApproverKindTeamLead, nil
	case ApprovalApproverKindTeamMember:
		return ApprovalApproverKindTeamMember, nil
	case ApprovalApproverKindAdmin:
		return ApprovalApproverKindAdmin, nil
	default:
		return "", fmt.Errorf("approverKind must be one of team_lead, team_member, admin")
	}
}

// ValidateApprovalEnvironmentTier validates an optional policy environment tier.
func ValidateApprovalEnvironmentTier(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EnvironmentTierProduction:
		return EnvironmentTierProduction, nil
	case EnvironmentTierStaging:
		return EnvironmentTierStaging, nil
	case EnvironmentTierDevelopment:
		return EnvironmentTierDevelopment, nil
	case EnvironmentTierTest:
		return EnvironmentTierTest, nil
	default:
		return "", fmt.Errorf("environmentTier must be one of production, staging, development, test")
	}
}

// ChangeRiskRank returns an ascending severity rank for change risk matching.
func ChangeRiskRank(risk string) int {
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case ChangeRiskLow:
		return 1
	case ChangeRiskMedium:
		return 2
	case ChangeRiskHigh:
		return 3
	case ChangeRiskCritical:
		return 4
	default:
		return 0
	}
}

// ApprovalWorkflowStageConfig defines one serial stage inside an approval policy.
type ApprovalWorkflowStageConfig struct {
	StageOrder              int     `json:"stageOrder"`
	Label                   string  `json:"label"`
	ApproverKind            string  `json:"approverKind"`
	ApproverTeamID          *uint64 `json:"approverTeamId"`
	ApproverTeamName        *string `json:"approverTeamName,omitempty"`
	AllowAdminFallback      bool    `json:"allowAdminFallback"`
	RequireDistinctApprover bool    `json:"requireDistinctApprover"`
}

// ApprovalWorkflowPolicy is an admin-governed multi-stage approval rule.
type ApprovalWorkflowPolicy struct {
	ID                 uint64                        `json:"id"`
	Name               string                        `json:"name"`
	Description        string                        `json:"description"`
	TicketKind         string                        `json:"ticketKind"`
	Enabled            bool                          `json:"enabled"`
	Priority           uint32                        `json:"priority"`
	EnvironmentTier    *string                       `json:"environmentTier"`
	MinRiskLevel       *string                       `json:"minRiskLevel"`
	RequireCriticalSQL bool                          `json:"requireCriticalSql"`
	RequirePII         bool                          `json:"requirePii"`
	ChangeType         *string                       `json:"changeType"`
	AutoApprove        bool                          `json:"autoApprove"`
	Stages             []ApprovalWorkflowStageConfig `json:"stages"`
	Version            uint64                        `json:"version"`
	CreatedByUserID    *uint64                       `json:"createdByUserId"`
	UpdatedByUserID    *uint64                       `json:"updatedByUserId"`
	CreatedAt          time.Time                     `json:"createdAt"`
	UpdatedAt          time.Time                     `json:"updatedAt"`
}

// ApprovalWorkflowPolicyListResponse wraps GET /admin/approval-workflows.
type ApprovalWorkflowPolicyListResponse struct {
	Items []ApprovalWorkflowPolicy `json:"items"`
}

// ApprovalWorkflowPolicyUpsertRequest is the payload for POST/PUT /admin/approval-workflows.
type ApprovalWorkflowPolicyUpsertRequest struct {
	Name               string                        `json:"name"`
	Description        string                        `json:"description,omitempty"`
	TicketKind         string                        `json:"ticketKind"`
	Enabled            *bool                         `json:"enabled,omitempty"`
	Priority           *uint32                       `json:"priority,omitempty"`
	EnvironmentTier    *string                       `json:"environmentTier"`
	MinRiskLevel       *string                       `json:"minRiskLevel"`
	RequireCriticalSQL bool                          `json:"requireCriticalSql,omitempty"`
	RequirePII         bool                          `json:"requirePii,omitempty"`
	ChangeType         *string                       `json:"changeType"`
	AutoApprove        bool                          `json:"autoApprove,omitempty"`
	Stages             []ApprovalWorkflowStageConfig `json:"stages"`
	ExpectedVersion    *uint64                       `json:"expectedVersion,omitempty"`
}

// ApprovalWorkflowStep is one materialized per-ticket stage progress record.
type ApprovalWorkflowStep struct {
	ID                      uint64     `json:"id"`
	WorkflowRound           uint32     `json:"workflowRound"`
	StageOrder              int        `json:"stageOrder"`
	StageLabel              string     `json:"stageLabel"`
	ApproverKind            string     `json:"approverKind"`
	ApproverTeamID          *uint64    `json:"approverTeamId"`
	ApproverTeamName        *string    `json:"approverTeamName,omitempty"`
	AllowAdminFallback      bool       `json:"allowAdminFallback"`
	RequireDistinctApprover bool       `json:"requireDistinctApprover"`
	Status                  string     `json:"status"`
	DecidedByUserID         *uint64    `json:"decidedByUserId"`
	DecidedByDisplayName    *string    `json:"decidedByDisplayName,omitempty"`
	DecidedAt               *time.Time `json:"decidedAt"`
	DecisionNote            string     `json:"decisionNote"`
}

// ApprovalWorkflowProgress is the optional workflow progress summary embedded
// on ChangeRequest, DataExportTicket, and QueryAccessRequest responses.
type ApprovalWorkflowProgress struct {
	PolicyID               *uint64                `json:"policyId"`
	PolicyName             string                 `json:"policyName"`
	WorkflowRound          uint32                 `json:"workflowRound"`
	TotalStages            int                    `json:"totalStages"`
	CurrentStageOrder      *int                   `json:"currentStageOrder"`
	AutoApproved           bool                   `json:"autoApproved"`
	CanApproveCurrentStage bool                   `json:"canApproveCurrentStage"`
	CannotApproveReason    string                 `json:"cannotApproveReason,omitempty"`
	Steps                  []ApprovalWorkflowStep `json:"steps"`
}

// ApprovalWorkflowMatchInput supplies live ticket attributes for deterministic
// policy matching and auto-approve safety enforcement.
type ApprovalWorkflowMatchInput struct {
	TicketKind            string
	EnvironmentTier       *string
	HasTargetResource     bool
	TargetEnvironmentTier *string
	RiskLevel             string
	HasCriticalSQL        bool
	HasPII                bool
	ChangeType            string
	ExecutionKind         string
	IsAgentOrigin         bool
}

// ComputeQueryAccessRevision encodes a deterministic positive revision token
// for a query access workflow round and stage order (used as entityVersion in
// interactive IM cards and anti-TOCTOU verification). Returns 1 for single-stage
// legacy requests without active workflow steps.
func ComputeQueryAccessRevision(workflowRound uint32, stageOrder int) uint64 {
	if workflowRound == 0 || stageOrder <= 0 {
		return 1
	}
	return uint64(workflowRound)*10 + uint64(stageOrder)
}

// MatchesPolicy evaluates whether policy matches the supplied ticket input.
func (p ApprovalWorkflowPolicy) Matches(in ApprovalWorkflowMatchInput) bool {
	if !p.Enabled || p.TicketKind != in.TicketKind {
		return false
	}
	if p.EnvironmentTier != nil && *p.EnvironmentTier != "" {
		if in.EnvironmentTier == nil || !strings.EqualFold(strings.TrimSpace(*in.EnvironmentTier), strings.TrimSpace(*p.EnvironmentTier)) {
			return false
		}
	}
	if p.MinRiskLevel != nil && *p.MinRiskLevel != "" {
		if ChangeRiskRank(in.RiskLevel) < ChangeRiskRank(*p.MinRiskLevel) {
			return false
		}
	}
	if p.RequireCriticalSQL && !in.HasCriticalSQL {
		return false
	}
	if p.RequirePII && !in.HasPII {
		return false
	}
	if p.ChangeType != nil && *p.ChangeType != "" {
		if !strings.EqualFold(strings.TrimSpace(in.ChangeType), strings.TrimSpace(*p.ChangeType)) {
			return false
		}
	}
	return true
}

// CanAutoApproveSafely enforces the fail-closed non-production low-risk-only
// auto-approval boundary regardless of policy configuration.
func (p ApprovalWorkflowPolicy) CanAutoApproveSafely(in ApprovalWorkflowMatchInput) bool {
	if !p.AutoApprove {
		return false
	}
	if p.EnvironmentTier == nil || !IsNonProductionEnvironmentTier(p.EnvironmentTier) {
		return false
	}
	if !IsNonProductionEnvironmentTier(in.EnvironmentTier) {
		return false
	}
	if in.HasTargetResource && !IsNonProductionEnvironmentTier(in.TargetEnvironmentTier) {
		return false
	}
	if in.TicketKind == ApprovalTicketKindChangeRequest && !strings.EqualFold(strings.TrimSpace(in.RiskLevel), ChangeRiskLow) {
		return false
	}
	if in.HasCriticalSQL {
		return false
	}
	if in.HasPII {
		return false
	}
	if in.IsAgentOrigin {
		return false
	}
	return true
}
