package model

import (
	"fmt"
	"strings"
	"time"
)

// Closed rollout stage progression modes.
const (
	SQLRolloutStageModeSequential     = "sequential"
	SQLRolloutStageModeCanaryThenRest = "canary_then_rest"
)

// Closed progressive rollout run lifecycle states.
const (
	SQLRolloutStatusDraft      = "draft"
	SQLRolloutStatusInProgress = "in_progress"
	SQLRolloutStatusPaused     = "paused"
	SQLRolloutStatusCompleted  = "completed"
	SQLRolloutStatusFailed     = "failed"
	SQLRolloutStatusCancelled  = "cancelled"
)

// Closed rollout origin kinds.
const (
	SQLRolloutSourceManual   = "manual"
	SQLRolloutSourceGitOpsPR = "gitops_pr"
)

// Bounded structural caps for progressive rollout pipelines.
const (
	MaxSQLRolloutStagesPerPipeline = 10
	MaxSQLRolloutTargetsPerStage   = 50
	MaxSQLRolloutTitleRunes        = 160
)

// IsValidSQLRolloutStageMode reports whether m is a valid stage progression mode.
func IsValidSQLRolloutStageMode(m string) bool {
	return m == SQLRolloutStageModeSequential || m == SQLRolloutStageModeCanaryThenRest
}

// SQLRolloutPipelineStageTarget is one normalized target slot inside a pipeline stage.
type SQLRolloutPipelineStageTarget struct {
	ID                uint64 `json:"id,omitempty"`
	TargetOrdinal     uint32 `json:"targetOrdinal"`
	TargetResourceID  uint64 `json:"targetResourceId"`
	TargetDisplayName string `json:"targetDisplayName,omitempty"`
	DatabaseName      string `json:"databaseName"`
	SchemaName        string `json:"schemaName,omitempty"`
	CanonicalDBKey    string `json:"canonicalDbKey,omitempty"`
	ExecCredentialID  uint64 `json:"execCredentialId"`
	ExecutionMode     string `json:"executionMode"`
}

// SQLRolloutPipelineStage is one ordered stage inside a rollout pipeline template.
type SQLRolloutPipelineStage struct {
	ID                   uint64                          `json:"id,omitempty"`
	StageOrdinal         uint32                          `json:"stageOrdinal"`
	Name                 string                          `json:"name"`
	StageMode            string                          `json:"stageMode"`
	RequireStageApproval bool                            `json:"requireStageApproval"`
	Targets              []SQLRolloutPipelineStageTarget `json:"targets"`
}

// SQLRolloutPipeline is a reusable team-owned multi-stage rollout template.
type SQLRolloutPipeline struct {
	ID              uint64                    `json:"id"`
	Name            string                    `json:"name"`
	Description     string                    `json:"description"`
	OwningTeamID    uint64                    `json:"owningTeamId"`
	Enabled         bool                      `json:"enabled"`
	Version         uint32                    `json:"version"`
	CreatedByUserID uint64                    `json:"createdByUserId"`
	UpdatedByUserID *uint64                   `json:"updatedByUserId,omitempty"`
	CreatedAt       time.Time                 `json:"createdAt"`
	UpdatedAt       time.Time                 `json:"updatedAt"`
	Stages          []SQLRolloutPipelineStage `json:"stages"`
}

// SQLRolloutPipelineListResponse wraps scoped rollout pipeline templates.
type SQLRolloutPipelineListResponse struct {
	Items []SQLRolloutPipeline `json:"items"`
}

// SQLRolloutPipelineCreateRequest creates a reusable multi-stage rollout pipeline template.
type SQLRolloutPipelineCreateRequest struct {
	Name         string                    `json:"name"`
	Description  string                    `json:"description,omitempty"`
	OwningTeamID uint64                    `json:"owningTeamId"`
	Enabled      *bool                     `json:"enabled,omitempty"`
	Stages       []SQLRolloutPipelineStage `json:"stages"`
}

// Validate checks shape, bounds, modes, and ordinals on a rollout pipeline definition.
func (r SQLRolloutPipelineCreateRequest) Validate() error {
	if _, err := ValidatePlainTextInput("name", r.Name, 1, 128, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 1, 500, true); err != nil {
			return err
		}
	}
	if r.OwningTeamID == 0 {
		return fmt.Errorf("owningTeamId must be positive")
	}
	return validateSQLRolloutStages(r.Stages)
}

// SQLRolloutPipelineUpdateRequest replaces mutable pipeline metadata and stages under CAS.
type SQLRolloutPipelineUpdateRequest struct {
	ExpectedVersion uint32                    `json:"expectedVersion"`
	Name            string                    `json:"name"`
	Description     string                    `json:"description,omitempty"`
	Enabled         bool                      `json:"enabled"`
	Stages          []SQLRolloutPipelineStage `json:"stages"`
}

// Validate checks bounds and stages for pipeline update.
func (r SQLRolloutPipelineUpdateRequest) Validate() error {
	if r.ExpectedVersion == 0 {
		return fmt.Errorf("expectedVersion must be positive")
	}
	if _, err := ValidatePlainTextInput("name", r.Name, 1, 128, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 1, 500, true); err != nil {
			return err
		}
	}
	return validateSQLRolloutStages(r.Stages)
}

func validateSQLRolloutStages(stages []SQLRolloutPipelineStage) error {
	if len(stages) == 0 || len(stages) > MaxSQLRolloutStagesPerPipeline {
		return fmt.Errorf("stages must contain between 1 and %d entries", MaxSQLRolloutStagesPerPipeline)
	}
	for sIdx, st := range stages {
		if st.StageOrdinal != 0 && st.StageOrdinal != uint32(sIdx+1) {
			return fmt.Errorf("stage %d: stageOrdinal must match sequential 1-based position (%d)", sIdx+1, sIdx+1)
		}
		if _, err := ValidatePlainTextInput("stage.name", st.Name, 1, 64, false); err != nil {
			return fmt.Errorf("stage %d: %w", sIdx+1, err)
		}
		if !IsValidSQLRolloutStageMode(st.StageMode) {
			return fmt.Errorf("stage %d: stageMode must be sequential or canary_then_rest", sIdx+1)
		}
		if len(st.Targets) == 0 || len(st.Targets) > MaxSQLRolloutTargetsPerStage {
			return fmt.Errorf("stage %d: targets must contain between 1 and %d entries", sIdx+1, MaxSQLRolloutTargetsPerStage)
		}
		for tIdx, tgt := range st.Targets {
			if tgt.TargetOrdinal != 0 && tgt.TargetOrdinal != uint32(tIdx+1) {
				return fmt.Errorf("stage %d target %d: targetOrdinal must match sequential 1-based position (%d)", sIdx+1, tIdx+1, tIdx+1)
			}
			if tgt.TargetResourceID == 0 {
				return fmt.Errorf("stage %d target %d: targetResourceId must be positive", sIdx+1, tIdx+1)
			}
			if tgt.ExecCredentialID == 0 {
				return fmt.Errorf("stage %d target %d: execCredentialId must be positive", sIdx+1, tIdx+1)
			}
			if _, err := ValidatePlainTextInput("databaseName", tgt.DatabaseName, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
				return fmt.Errorf("stage %d target %d: %w", sIdx+1, tIdx+1, err)
			}
			if strings.TrimSpace(tgt.SchemaName) != "" {
				if _, err := ValidatePlainTextInput("schemaName", tgt.SchemaName, 1, MaxSQLExecDatabaseNameLen, false); err != nil {
					return fmt.Errorf("stage %d target %d: %w", sIdx+1, tIdx+1, err)
				}
			}
			if !IsValidSQLExecMode(tgt.ExecutionMode) {
				return fmt.Errorf("stage %d target %d: unsupported executionMode %q", sIdx+1, tIdx+1, tgt.ExecutionMode)
			}
		}
	}
	return nil
}

// SQLRolloutCreateRequest creates a manual progressive rollout run + 1:1 child draft changes.
type SQLRolloutCreateRequest struct {
	PipelineID   uint64  `json:"pipelineId"`
	Title        string  `json:"title"`
	Description  string  `json:"description,omitempty"`
	ChangeType   string  `json:"changeType"` // database_ddl | database_dml
	RiskLevel    string  `json:"riskLevel,omitempty"`
	RollbackPlan *string `json:"rollbackPlan,omitempty"`
	SQL          string  `json:"sql"`
}

// Validate checks bounds on SQLRolloutCreateRequest.
func (r SQLRolloutCreateRequest) Validate() error {
	if r.PipelineID == 0 {
		return fmt.Errorf("pipelineId must be positive")
	}
	if _, err := ValidatePlainTextInput("title", r.Title, 1, MaxSQLRolloutTitleRunes, false); err != nil {
		return err
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 1, MaxChangeDescriptionRunes, true); err != nil {
			return err
		}
	}
	if r.ChangeType != "database_ddl" && r.ChangeType != "database_dml" {
		return fmt.Errorf("changeType must be database_ddl or database_dml")
	}
	if strings.TrimSpace(r.RiskLevel) != "" {
		if _, err := ValidateChangeRiskLevel(r.RiskLevel); err != nil {
			return err
		}
	}
	if r.RollbackPlan != nil && strings.TrimSpace(*r.RollbackPlan) != "" {
		if _, err := ValidatePlainTextInput("rollbackPlan", *r.RollbackPlan, 1, MaxChangeRollbackPlanRunes, true); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.SQL) == "" {
		return fmt.Errorf("sql must not be empty")
	}
	if len(r.SQL) > MaxGitOpsSQLBytes {
		return fmt.Errorf("sql exceeds maximum size of %d bytes", MaxGitOpsSQLBytes)
	}
	return nil
}

// SQLRolloutRunTargetView is the enriched live status of one child target in a rollout stage.
type SQLRolloutRunTargetView struct {
	ID                  uint64     `json:"id"`
	StageOrdinal        uint32     `json:"stageOrdinal"`
	TargetOrdinal       uint32     `json:"targetOrdinal"`
	TargetResourceID    uint64     `json:"targetResourceId"`
	TargetDisplayName   string     `json:"targetDisplayName,omitempty"`
	EnvironmentTier     *string    `json:"environmentTier,omitempty"`
	DatabaseName        string     `json:"databaseName"`
	SchemaName          string     `json:"schemaName,omitempty"`
	CanonicalDBKey      string     `json:"canonicalDbKey"`
	ExecCredentialID    uint64     `json:"execCredentialId"`
	ExecutionMode       string     `json:"executionMode"`
	ChangeRequestID     uint64     `json:"changeRequestId"`
	ChangeKey           string     `json:"changeKey"`
	ChangeStatus        string     `json:"changeStatus"`
	LatestPrecheckID    *uint64    `json:"latestPrecheckId,omitempty"`
	LatestPlanID        *uint64    `json:"latestPlanId,omitempty"`
	LatestPlanSHA256    string     `json:"latestPlanSha256,omitempty"`
	ApprovedPlanID      *uint64    `json:"approvedPlanId,omitempty"`
	ExecutionID         *uint64    `json:"executionId,omitempty"`
	ExecutionKey        string     `json:"executionKey,omitempty"`
	ExecutionStatus     string     `json:"executionStatus,omitempty"`
	CanaryConfirmedByID *uint64    `json:"canaryConfirmedByUserId,omitempty"`
	CanaryConfirmedAt   *time.Time `json:"canaryConfirmedAt,omitempty"`
}

// SQLRolloutStageView aggregates all child targets of one rollout stage with a deterministic digest.
type SQLRolloutStageView struct {
	StageOrdinal           uint32                    `json:"stageOrdinal"`
	StageName              string                    `json:"stageName"`
	StageMode              string                    `json:"stageMode"`
	TouchesProduction      bool                      `json:"touchesProduction"`
	AllCompiled            bool                      `json:"allCompiled"`
	AllApproved            bool                      `json:"allApproved"`
	AllSucceeded           bool                      `json:"allSucceeded"`
	AwaitingCanaryConfirm  bool                      `json:"awaitingCanaryConfirm"`
	StagePlansDigestSHA256 string                    `json:"stagePlansDigestSha256,omitempty"`
	Targets                []SQLRolloutRunTargetView `json:"targets"`
}

// SQLRolloutRun is the full progressive rollout run projection.
type SQLRolloutRun struct {
	ID                   uint64                `json:"id"`
	RunKey               string                `json:"runKey"`
	PipelineID           uint64                `json:"pipelineId"`
	PipelineName         string                `json:"pipelineName,omitempty"`
	OwningTeamID         uint64                `json:"owningTeamId"`
	OwningTeamName       string                `json:"owningTeamName,omitempty"`
	Title                string                `json:"title"`
	Description          string                `json:"description"`
	RollbackPlan         *string               `json:"rollbackPlan,omitempty"`
	ChangeType           string                `json:"changeType"`
	RiskLevel            string                `json:"riskLevel"`
	SQLText              string                `json:"sqlText,omitempty"`
	SQLSHA256            string                `json:"sqlSha256"`
	SourceKind           string                `json:"sourceKind"`
	GitOpsRevisionID     *uint64               `json:"gitopsRevisionId,omitempty"`
	GitRepo              *string               `json:"gitRepo,omitempty"`
	GitBranch            *string               `json:"gitBranch,omitempty"`
	GitCommitSHA         *string               `json:"gitCommitSha,omitempty"`
	GitPRNumber          *uint32               `json:"gitPrNumber,omitempty"`
	GitPRURL             *string               `json:"gitPrUrl,omitempty"`
	GitFilePath          *string               `json:"gitFilePath,omitempty"`
	Status               string                `json:"status"`
	CurrentStageOrdinal  uint32                `json:"currentStageOrdinal"`
	StageCount           uint32                `json:"stageCount"`
	PausedReason         *string               `json:"pausedReason,omitempty"`
	CreatedByUserID      uint64                `json:"createdByUserId"`
	CreatedByDisplayName string                `json:"createdByDisplayName,omitempty"`
	Version              uint32                `json:"version"`
	CreatedAt            time.Time             `json:"createdAt"`
	UpdatedAt            time.Time             `json:"updatedAt"`
	Stages               []SQLRolloutStageView `json:"stages,omitempty"`
}

// SQLRolloutRunListResponse wraps scoped rollout runs.
type SQLRolloutRunListResponse struct {
	Items []SQLRolloutRun `json:"items"`
}

// SQLRolloutStageCompileRequest optionally supplies shared DML/DDL bounds for compiling stage targets.
type SQLRolloutStageCompileRequest struct {
	MaxAffectedRows     *uint32 `json:"maxAffectedRows,omitempty"`
	BatchSize           *uint32 `json:"batchSize,omitempty"`
	EnableLocalRollback *bool   `json:"enableLocalRollback,omitempty"`
	RollbackTTLHours    *uint32 `json:"rollbackTtlHours,omitempty"`
}

// SQLRolloutStageApproveRequest atomically approves all pending child changes in one stage.
type SQLRolloutStageApproveRequest struct {
	ExpectedStagePlansDigestSHA256 string `json:"expectedStagePlansDigestSha256"`
	AcknowledgeCriticalRisk        bool   `json:"acknowledgeCriticalRisk,omitempty"`
	Comment                        string `json:"comment,omitempty"`
}

// Validate checks required digest & comment bounds.
func (r SQLRolloutStageApproveRequest) Validate() error {
	if len(r.ExpectedStagePlansDigestSHA256) != 64 || !IsLowerHex(strings.ToLower(r.ExpectedStagePlansDigestSHA256)) {
		return fmt.Errorf("expectedStagePlansDigestSha256 must be a 64-character hex SHA-256 digest")
	}
	if strings.TrimSpace(r.Comment) != "" {
		if _, err := ValidatePlainTextInput("comment", r.Comment, 1, 500, true); err != nil {
			return err
		}
	}
	return nil
}

// SQLRolloutStageExecuteRequest admits the single next eligible target in a stage.
type SQLRolloutStageExecuteRequest struct {
	ExpectedStagePlansDigestSHA256 string `json:"expectedStagePlansDigestSha256"`
	TOTPCode                       string `json:"totpCode,omitempty"`
	ConfirmCanary                  bool   `json:"confirmCanary,omitempty"`
	FreezeOverride                 bool   `json:"freezeOverride,omitempty"`
	FreezeOverrideReason           string `json:"freezeOverrideReason,omitempty"`
}

// Validate checks required digest & optional override reason.
func (r SQLRolloutStageExecuteRequest) Validate() error {
	if len(r.ExpectedStagePlansDigestSHA256) != 64 || !IsLowerHex(strings.ToLower(r.ExpectedStagePlansDigestSHA256)) {
		return fmt.Errorf("expectedStagePlansDigestSha256 must be a 64-character hex SHA-256 digest")
	}
	if r.FreezeOverride {
		if _, err := ValidatePlainTextInput("freezeOverrideReason", r.FreezeOverrideReason, 1, 500, true); err != nil {
			return err
		}
	}
	return nil
}

// SQLRolloutStageExecuteResponse identifies the single child execution admitted by execute/advance.
type SQLRolloutStageExecuteResponse struct {
	RolloutRun      SQLRolloutRun      `json:"rolloutRun"`
	StageOrdinal    uint32             `json:"stageOrdinal"`
	TargetOrdinal   uint32             `json:"targetOrdinal"`
	ChangeRequestID uint64             `json:"changeRequestId"`
	Execution       ChangeSQLExecution `json:"execution"`
}

// SQLRolloutPauseRequest pauses an active rollout run with an optional sanitized reason.
type SQLRolloutPauseRequest struct {
	Reason string `json:"reason,omitempty"`
}

// Validate checks pause reason length.
func (r SQLRolloutPauseRequest) Validate() error {
	if strings.TrimSpace(r.Reason) != "" {
		if _, err := ValidatePlainTextInput("reason", r.Reason, 1, 500, true); err != nil {
			return err
		}
	}
	return nil
}
