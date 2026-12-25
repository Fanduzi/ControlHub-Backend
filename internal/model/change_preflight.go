package model

import "time"

// Canonical ordered check keys emitted by the 3-Second Change Pre-Flight Engine.
const (
	PreflightCheckSQLStaticAudit    = "sql_static_audit"
	PreflightCheckReadonlyImpact    = "readonly_impact"
	PreflightCheckGovernanceWindows = "governance_windows"
	PreflightCheckActiveIncidents   = "active_incidents"
	PreflightCheckRuntimeHealth     = "runtime_health"
	PreflightCheckClusterConflicts  = "cluster_conflicts"
	PreflightCheckTableWritePeak    = "table_write_peak"
	PreflightCheckBlastRadius       = "blast_radius"
)

// Closed fail-honest pre-flight status & verdict enum.
const (
	PreflightStatusGreen  = "green"
	PreflightStatusYellow = "yellow"
	PreflightStatusRed    = "red"
	PreflightStatusGray   = "gray"
)

// Closed pre-flight check severity enum.
const (
	PreflightSeverityHardBlock = "hard_block"
	PreflightSeverityWarning   = "warning"
	PreflightSeverityInfo      = "info"
	PreflightSeverityUnknown   = "unknown"
)

const (
	DefaultPreflightBudget        = 3 * time.Second
	DefaultPreflightHistoryLimit  = 10
	MaxPreflightHistoryLimit      = 20
	PreflightSnapshotMaxFreshness = 30 * time.Minute
)

// CanonicalPreflightCheckKeys returns the fixed 8-check order guaranteed on
// every change pre-flight report.
func CanonicalPreflightCheckKeys() []string {
	return []string{
		PreflightCheckSQLStaticAudit,
		PreflightCheckReadonlyImpact,
		PreflightCheckGovernanceWindows,
		PreflightCheckActiveIncidents,
		PreflightCheckRuntimeHealth,
		PreflightCheckClusterConflicts,
		PreflightCheckTableWritePeak,
		PreflightCheckBlastRadius,
	}
}

// ComputePreflightVerdict computes the strict fail-honest overall verdict:
//   - red    if any check is red
//   - yellow if any check is yellow
//   - gray   if any check is gray
//   - green  only when all checks are green
func ComputePreflightVerdict(checks []ChangePreflightCheckItem) (verdict string, hardBlocks, warnings, unknowns int) {
	for _, c := range checks {
		switch c.Status {
		case PreflightStatusRed:
			hardBlocks++
		case PreflightStatusYellow:
			warnings++
		case PreflightStatusGray:
			unknowns++
		}
	}
	switch {
	case hardBlocks > 0:
		return PreflightStatusRed, hardBlocks, warnings, unknowns
	case warnings > 0:
		return PreflightStatusYellow, hardBlocks, warnings, unknowns
	case unknowns > 0 || len(checks) == 0:
		return PreflightStatusGray, hardBlocks, warnings, unknowns
	default:
		return PreflightStatusGreen, hardBlocks, warnings, unknowns
	}
}

// ChangePreflightCheckItem is one deterministic pre-flight check outcome.
// Metrics strictly hold scalar or string-slice metadata (zero PII or raw SQL).
type ChangePreflightCheckItem struct {
	CheckKey   string         `json:"checkKey"`
	Status     string         `json:"status"`
	Severity   string         `json:"severity"`
	DurationMs int64          `json:"durationMs"`
	Summary    string         `json:"summary"`
	DetailCode string         `json:"detailCode"`
	Metrics    map[string]any `json:"metrics"`
	Href       *string        `json:"href"`
}

// ChangePreflightAffectedOwner summarizes one visible impacted team and its
// active lead display names (strictly zero email addresses).
type ChangePreflightAffectedOwner struct {
	TeamID       uint64   `json:"teamId"`
	TeamSlug     string   `json:"teamSlug"`
	TeamName     string   `json:"teamName"`
	LeadNames    []string `json:"leadNames"`
	ServiceNames []string `json:"serviceNames"`
}

// ChangePreflightResult is returned by GET/POST /changes/{id}/preflight and
// each item in GET /changes/{id}/preflight/history.
type ChangePreflightResult struct {
	ReportID                *uint64                        `json:"reportId"`
	ChangeRequestID         uint64                         `json:"changeRequestId"`
	ChangeKey               string                         `json:"changeKey"`
	ChangeSpecSHA256        string                         `json:"changeSpecSha256"`
	PrecheckID              *uint64                        `json:"precheckId"`
	PlanID                  *uint64                        `json:"planId"`
	TargetResourceID        *uint64                        `json:"targetResourceId"`
	TargetDisplayName       *string                        `json:"targetDisplayName,omitempty"`
	Verdict                 string                         `json:"verdict"`
	HardBlockCount          int                            `json:"hardBlockCount"`
	WarningCount            int                            `json:"warningCount"`
	UnknownCount            int                            `json:"unknownCount"`
	DurationMs              int64                          `json:"durationMs"`
	TimedOut                bool                           `json:"timedOut"`
	EvaluatedAt             time.Time                      `json:"evaluatedAt"`
	Checks                  []ChangePreflightCheckItem     `json:"checks"`
	AffectedOwners          []ChangePreflightAffectedOwner `json:"affectedOwners"`
	RestrictedImpactedCount int                            `json:"restrictedImpactedCount"`
	NotificationDraft       string                         `json:"notificationDraft"`
	LatestSavedReportID     *uint64                        `json:"latestSavedReportId"`
	LatestSavedAt           *time.Time                     `json:"latestSavedAt"`
	TriggeredByUserID       *uint64                        `json:"triggeredByUserId,omitempty"`
	CreatedAt               *time.Time                     `json:"createdAt,omitempty"`
}

// ChangePreflightHistoryResponse wraps GET /changes/{id}/preflight/history.
type ChangePreflightHistoryResponse struct {
	Items []ChangePreflightResult `json:"items"`
}

// SQLRolloutStagePreflightTargetItem summarizes one stage child change's
// bounded 3s Pre-Flight result inside a progressive SQL rollout stage rollup.
type SQLRolloutStagePreflightTargetItem struct {
	TargetOrdinal     uint32   `json:"targetOrdinal"`
	TargetResourceID  uint64   `json:"targetResourceId"`
	TargetDisplayName string   `json:"targetDisplayName"`
	DatabaseName      string   `json:"databaseName"`
	ChangeRequestID   uint64   `json:"changeRequestId"`
	ChangeKey         string   `json:"changeKey"`
	Verdict           string   `json:"verdict"`
	HardBlockCount    int      `json:"hardBlockCount"`
	WarningCount      int      `json:"warningCount"`
	UnknownCount      int      `json:"unknownCount"`
	TimedOut          bool     `json:"timedOut"`
	TopDetailCodes    []string `json:"topDetailCodes"`
}

// SQLRolloutStagePreflightResponse wraps GET /sql-rollouts/{id}/stages/{stageOrdinal}/preflight.
type SQLRolloutStagePreflightResponse struct {
	RolloutRunID   uint64                               `json:"rolloutRunId"`
	StageOrdinal   uint32                               `json:"stageOrdinal"`
	Verdict        string                               `json:"verdict"`
	HardBlockCount int                                  `json:"hardBlockCount"`
	WarningCount   int                                  `json:"warningCount"`
	UnknownCount   int                                  `json:"unknownCount"`
	DurationMs     int64                                `json:"durationMs"`
	TimedOut       bool                                 `json:"timedOut"`
	EvaluatedAt    time.Time                            `json:"evaluatedAt"`
	Targets        []SQLRolloutStagePreflightTargetItem `json:"targets"`
}
