package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Closed change_requests.change_type allowlist.
const (
	ChangeTypeDeployment     = "deployment"
	ChangeTypeConfig         = "config"
	ChangeTypeDatabaseDDL    = "database_ddl"
	ChangeTypeDatabaseDML    = "database_dml"
	ChangeTypeInfrastructure = "infrastructure"
	ChangeTypeRunbook        = "runbook"
	ChangeTypeOther          = "other"
)

// Closed change_requests.execution_kind allowlist.
const (
	ChangeExecutionKindManual     = "manual"
	ChangeExecutionKindManagedSQL = "managed_sql"
)

// Closed change_requests.risk_level allowlist.
const (
	ChangeRiskLow      = "low"
	ChangeRiskMedium   = "medium"
	ChangeRiskHigh     = "high"
	ChangeRiskCritical = "critical"
)

// Closed change_requests.status lifecycle states.
const (
	ChangeStatusDraft           = "draft"
	ChangeStatusPendingApproval = "pending_approval"
	ChangeStatusApproved        = "approved"
	ChangeStatusExecuting       = "executing"
	ChangeStatusCompleted       = "completed"
	ChangeStatusFailed          = "failed"
	ChangeStatusRolledBack      = "rolled_back"
	ChangeStatusRejected        = "rejected"
	ChangeStatusCancelled       = "cancelled"
)

// Closed change_requests.schedule_status values for scheduled maintenance execution.
const (
	ChangeScheduleStatusNone       = "none"
	ChangeScheduleStatusArmed      = "armed"
	ChangeScheduleStatusHeldFreeze = "held_freeze"
	ChangeScheduleStatusHeldLag    = "held_lag"
	ChangeScheduleStatusHeldBusy   = "held_busy"
	ChangeScheduleStatusDispatched = "dispatched"
	ChangeScheduleStatusCancelled  = "cancelled"
)

const (
	MaxChangeScheduleLeadTime = 30 * 24 * time.Hour
)

// ChangeScheduledExecutionSummary is the non-secret scheduled execution state
// embedded on ChangeRequest when a schedule has been configured.
type ChangeScheduledExecutionSummary struct {
	Status                 string     `json:"status"`
	ScheduledExecuteAt     *time.Time `json:"scheduledExecuteAt"`
	ScheduledWindowID      *uint64    `json:"scheduledWindowId"`
	ScheduledWindowName    *string    `json:"scheduledWindowName,omitempty"`
	StatusReason           *string    `json:"statusReason"`
	ScheduledByUserID      *uint64    `json:"scheduledByUserId"`
	ScheduledByDisplayName *string    `json:"scheduledByDisplayName,omitempty"`
	ExpectedPlanSHA256     *string    `json:"expectedPlanSha256,omitempty"`
}

// ChangeSQLExecutionScheduleRequest is the payload for POST /changes/{id}/execution/schedule.
type ChangeSQLExecutionScheduleRequest struct {
	ScheduledExecuteAt time.Time `json:"scheduledExecuteAt"`
	ScheduledWindowID  *uint64   `json:"scheduledWindowId,omitempty"`
	ExpectedPlanSHA256 string    `json:"expectedPlanSha256"`
	TOTPCode           string    `json:"totpCode,omitempty"`
}

// ChangeSQLExecutionScheduleCancelRequest is the optional payload for
// POST /changes/{id}/execution/schedule/cancel.
type ChangeSQLExecutionScheduleCancelRequest struct {
	Reason string `json:"reason,omitempty"`
}

const (
	DefaultChangeApprovalTTL     = 24 * time.Hour
	MaxChangeApprovalTTL         = 7 * 24 * time.Hour
	MaxChangeTitleRunes          = 240
	MaxChangeDescriptionRunes    = 8000
	MaxChangeRollbackPlanRunes   = 4000
	MaxChangeOutcomeSummaryRunes = 1000
	MaxChangeRejectionRunes      = 500
	MaxChangeSearchQueryLen      = 128
	MaxChangeListPageSize        = 100
)

// ValidateChangeType validates the closed change_type enum.
func ValidateChangeType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChangeTypeDeployment:
		return ChangeTypeDeployment, nil
	case ChangeTypeConfig:
		return ChangeTypeConfig, nil
	case ChangeTypeDatabaseDDL:
		return ChangeTypeDatabaseDDL, nil
	case ChangeTypeDatabaseDML:
		return ChangeTypeDatabaseDML, nil
	case ChangeTypeInfrastructure:
		return ChangeTypeInfrastructure, nil
	case ChangeTypeRunbook:
		return ChangeTypeRunbook, nil
	case ChangeTypeOther:
		return ChangeTypeOther, nil
	default:
		return "", fmt.Errorf("changeType must be one of deployment, config, database_ddl, database_dml, infrastructure, runbook, other")
	}
}

// ValidateChangeExecutionKind validates the closed execution_kind enum,
// defaulting an omitted/empty value to "manual".
func ValidateChangeExecutionKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ChangeExecutionKindManual:
		return ChangeExecutionKindManual, nil
	case ChangeExecutionKindManagedSQL:
		return ChangeExecutionKindManagedSQL, nil
	default:
		return "", fmt.Errorf("executionKind must be one of manual, managed_sql")
	}
}

// ValidateChangeRiskLevel validates the closed risk_level enum.
func ValidateChangeRiskLevel(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChangeRiskLow:
		return ChangeRiskLow, nil
	case ChangeRiskMedium:
		return ChangeRiskMedium, nil
	case ChangeRiskHigh:
		return ChangeRiskHigh, nil
	case ChangeRiskCritical:
		return ChangeRiskCritical, nil
	default:
		return "", fmt.Errorf("riskLevel must be one of low, medium, high, critical")
	}
}

// ValidateChangeStatus validates a change status filter value.
func ValidateChangeStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChangeStatusDraft:
		return ChangeStatusDraft, nil
	case ChangeStatusPendingApproval:
		return ChangeStatusPendingApproval, nil
	case ChangeStatusApproved:
		return ChangeStatusApproved, nil
	case ChangeStatusExecuting:
		return ChangeStatusExecuting, nil
	case ChangeStatusCompleted:
		return ChangeStatusCompleted, nil
	case ChangeStatusFailed:
		return ChangeStatusFailed, nil
	case ChangeStatusRolledBack:
		return ChangeStatusRolledBack, nil
	case ChangeStatusRejected:
		return ChangeStatusRejected, nil
	case ChangeStatusCancelled:
		return ChangeStatusCancelled, nil
	default:
		return "", fmt.Errorf("status must be a valid change request status")
	}
}

// ValidateChangeCompletionOutcome validates terminal completion outcomes.
func ValidateChangeCompletionOutcome(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChangeStatusCompleted:
		return ChangeStatusCompleted, nil
	case ChangeStatusFailed:
		return ChangeStatusFailed, nil
	case ChangeStatusRolledBack:
		return ChangeStatusRolledBack, nil
	default:
		return "", fmt.Errorf("outcome must be one of completed, failed, rolled_back")
	}
}

// ChangeSpecHashInput holds every approval-bound field hashed into
// change_requests.spec_sha256 to prevent post-approval TOCTOU mutation.
type ChangeSpecHashInput struct {
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	ChangeType         string     `json:"changeType"`
	RiskLevel          string     `json:"riskLevel"`
	ResourceID         *uint64    `json:"resourceId"`
	ScopeEnvironmentID *uint64    `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64    `json:"scopeOwnerId"`
	OwningTeamID       *uint64    `json:"owningTeamId"`
	PlannedStartAt     *time.Time `json:"plannedStartAt"`
	PlannedEndAt       *time.Time `json:"plannedEndAt"`
	RollbackPlan       *string    `json:"rollbackPlan"`
	LinkedIncidentID   *uint64    `json:"linkedIncidentId"`
}

// ComputeChangeSpecSHA256 deterministically hashes the canonical approval-bound
// change specification fields.
func ComputeChangeSpecSHA256(in ChangeSpecHashInput) [32]byte {
	norm := in
	if norm.PlannedStartAt != nil {
		ts := norm.PlannedStartAt.UTC().Truncate(time.Microsecond)
		norm.PlannedStartAt = &ts
	}
	if norm.PlannedEndAt != nil {
		ts := norm.PlannedEndAt.UTC().Truncate(time.Microsecond)
		norm.PlannedEndAt = &ts
	}
	raw, _ := json.Marshal(norm)
	return sha256.Sum256(raw)
}

// ChangeRequest is the API representation of one governed operational change.
type ChangeRequest struct {
	ID                         uint64                           `json:"id"`
	ChangeKey                  string                           `json:"changeKey"`
	Title                      string                           `json:"title"`
	Description                string                           `json:"description"`
	ChangeType                 string                           `json:"changeType"`
	ExecutionKind              string                           `json:"executionKind,omitempty"`
	RiskLevel                  string                           `json:"riskLevel"`
	Status                     string                           `json:"status"`
	ResourceID                 *uint64                          `json:"resourceId"`
	ScopeEnvironmentID         *uint64                          `json:"scopeEnvironmentId"`
	ScopeOwnerID               *uint64                          `json:"scopeOwnerId"`
	OwningTeamID               *uint64                          `json:"owningTeamId"`
	PlannedStartAt             *time.Time                       `json:"plannedStartAt"`
	PlannedEndAt               *time.Time                       `json:"plannedEndAt"`
	RollbackPlan               *string                          `json:"rollbackPlan"`
	SpecSHA256                 string                           `json:"specSha256"`
	ApprovedSQLPrecheckID      *uint64                          `json:"approvedSqlPrecheckId,omitempty"`
	ApprovedSQLExecutionPlanID *uint64                          `json:"approvedSqlExecutionPlanId,omitempty"`
	LatestSQLPrecheck          *ChangeSQLPrecheckSummary        `json:"latestSqlPrecheck,omitempty"`
	LatestSQLExecutionPlan     *ChangeSQLExecutionPlanSummary   `json:"latestSqlExecutionPlan,omitempty"`
	RequesterUserID            uint64                           `json:"requesterUserId"`
	ActorMachinePrincipalID    *uint64                          `json:"actorMachinePrincipalId,omitempty"`
	ApprovedByUserID           *uint64                          `json:"approvedByUserId"`
	ApprovedAt                 *time.Time                       `json:"approvedAt"`
	ApprovalExpiresAt          *time.Time                       `json:"approvalExpiresAt"`
	RejectedByUserID           *uint64                          `json:"rejectedByUserId"`
	RejectionReason            *string                          `json:"rejectionReason"`
	FreezeOverride             bool                             `json:"freezeOverride"`
	FreezeOverrideWindowID     *uint64                          `json:"freezeOverrideWindowId"`
	FreezeOverrideByUserID     *uint64                          `json:"freezeOverrideByUserId"`
	FreezeOverrideReason       *string                          `json:"freezeOverrideReason"`
	FreezeOverrideAt           *time.Time                       `json:"freezeOverrideAt"`
	LinkedIncidentID           *uint64                          `json:"linkedIncidentId"`
	StartedAt                  *time.Time                       `json:"startedAt"`
	CompletedAt                *time.Time                       `json:"completedAt"`
	OutcomeSummary             *string                          `json:"outcomeSummary"`
	Version                    uint64                           `json:"version"`
	CreatedAt                  time.Time                        `json:"createdAt"`
	UpdatedAt                  time.Time                        `json:"updatedAt"`
	EnvironmentName            *string                          `json:"environmentName,omitempty"`
	EnvironmentTier            *string                          `json:"environmentTier,omitempty"`
	OwningTeamSlug             *string                          `json:"owningTeamSlug,omitempty"`
	OwningTeamName             *string                          `json:"owningTeamName,omitempty"`
	RequesterEmail             *string                          `json:"requesterEmail,omitempty"`
	RequesterDisplayName       *string                          `json:"requesterDisplayName,omitempty"`
	ApproverEmail              *string                          `json:"approverEmail,omitempty"`
	ApproverDisplayName        *string                          `json:"approverDisplayName,omitempty"`
	RejectedByEmail            *string                          `json:"rejectedByEmail,omitempty"`
	RejectedByDisplayName      *string                          `json:"rejectedByDisplayName,omitempty"`
	ResourceName               *string                          `json:"resourceName,omitempty"`
	ResourceDisplayName        *string                          `json:"resourceDisplayName,omitempty"`
	RolloutRunID               *uint64                          `json:"rolloutRunId,omitempty"`
	ApprovalWorkflow           *ApprovalWorkflowProgress        `json:"approvalWorkflow,omitempty"`
	ScheduledExecution         *ChangeScheduledExecutionSummary `json:"scheduledExecution,omitempty"`
}

// Scope returns the change request's ScopeTuple for freeze matching.
func (c ChangeRequest) Scope() ScopeTuple {
	return ScopeTuple{
		EnvironmentID: c.ScopeEnvironmentID,
		OwnerID:       c.ScopeOwnerID,
		TeamID:        c.OwningTeamID,
		ResourceID:    c.ResourceID,
	}
}

// ChangeRequestListQuery carries validated filters and pagination for GET /changes.
type ChangeRequestListQuery struct {
	Statuses      []string
	RiskLevels    []string
	ChangeTypes   []string
	TeamID        *uint64
	EnvironmentID *uint64
	ResourceID    *uint64
	IncidentID    *uint64
	Query         string
	Page          int
	PageSize      int
}

// ChangeRequestListResponse wraps GET /changes.
type ChangeRequestListResponse struct {
	Items    []ChangeRequest `json:"items"`
	PageInfo PageInfo        `json:"pageInfo"`
}

// ChangeRequestCreateRequest is the payload for POST /changes.
type ChangeRequestCreateRequest struct {
	Title              string                          `json:"title"`
	Description        string                          `json:"description"`
	ChangeType         string                          `json:"changeType"`
	ExecutionKind      string                          `json:"executionKind,omitempty"`
	RiskLevel          string                          `json:"riskLevel"`
	ResourceID         *uint64                         `json:"resourceId,omitempty"`
	ScopeEnvironmentID *uint64                         `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64                         `json:"scopeOwnerId,omitempty"`
	OwningTeamID       *uint64                         `json:"owningTeamId,omitempty"`
	PlannedStartAt     *time.Time                      `json:"plannedStartAt,omitempty"`
	PlannedEndAt       *time.Time                      `json:"plannedEndAt,omitempty"`
	RollbackPlan       *string                         `json:"rollbackPlan,omitempty"`
	LinkedIncidentID   *uint64                         `json:"linkedIncidentId,omitempty"`
	SQLPrecheck        *ChangeSQLPrecheckCreateRequest `json:"sqlPrecheck,omitempty"`
}

// ChangeRequestPatchRequest is the payload for PATCH /changes/{id} (draft only!).
type ChangeRequestPatchRequest struct {
	Title           *string    `json:"title,omitempty"`
	Description     *string    `json:"description,omitempty"`
	ChangeType      *string    `json:"changeType,omitempty"`
	ExecutionKind   *string    `json:"executionKind,omitempty"`
	RiskLevel       *string    `json:"riskLevel,omitempty"`
	ResourceID      *uint64    `json:"resourceId,omitempty"`
	ClearResourceID bool       `json:"clearResourceId,omitempty"`
	PlannedStartAt  *time.Time `json:"plannedStartAt,omitempty"`
	PlannedEndAt    *time.Time `json:"plannedEndAt,omitempty"`
	RollbackPlan    *string    `json:"rollbackPlan,omitempty"`
}

// ChangeRequestApproveRequest is the optional payload for POST /changes/{id}/approve.
type ChangeRequestApproveRequest struct {
	ApprovalTTLHours       *int    `json:"approvalTtlHours,omitempty"`
	AcknowledgeCriticalSQL bool    `json:"acknowledgeCriticalSql,omitempty"`
	CriticalPrecheckID     *uint64 `json:"criticalPrecheckId,omitempty"`
	ExpectedPrecheckID     *uint64 `json:"expectedPrecheckId,omitempty"`
	ExpectedPlanSHA256     string  `json:"expectedPlanSha256,omitempty"`
	ExpectedStageOrder     *int    `json:"expectedStageOrder,omitempty"`
	ExpectedWorkflowRound  *int    `json:"expectedWorkflowRound,omitempty"`
}

// ChangeRequestRejectRequest is the payload for POST /changes/{id}/reject.
type ChangeRequestRejectRequest struct {
	Reason                string `json:"reason,omitempty"`
	ExpectedStageOrder    *int   `json:"expectedStageOrder,omitempty"`
	ExpectedWorkflowRound *int   `json:"expectedWorkflowRound,omitempty"`
}

// ChangeRequestStartRequest is the optional payload for POST /changes/{id}/start.
type ChangeRequestStartRequest struct {
	FreezeOverride       bool   `json:"freezeOverride,omitempty"`
	FreezeOverrideReason string `json:"freezeOverrideReason,omitempty"`
}

// ChangeRequestCompleteRequest is the payload for POST /changes/{id}/complete.
type ChangeRequestCompleteRequest struct {
	Outcome        string `json:"outcome"`
	OutcomeSummary string `json:"outcomeSummary,omitempty"`
}

// ChangeRequestCancelRequest is the optional payload for POST /changes/{id}/cancel.
type ChangeRequestCancelRequest struct {
	Reason string `json:"reason,omitempty"`
}
