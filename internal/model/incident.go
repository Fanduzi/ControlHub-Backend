package model

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Incident priority levels (closed allowlist).
const (
	IncidentSeverityP1 = "p1"
	IncidentSeverityP2 = "p2"
	IncidentSeverityP3 = "p3"
	IncidentSeverityP4 = "p4"
)

// Incident lifecycle states (closed allowlist).
const (
	IncidentStatusTriggered    = "triggered"
	IncidentStatusAcknowledged = "acknowledged"
	IncidentStatusMitigated    = "mitigated"
	IncidentStatusResolved     = "resolved"
)

// Incident creation sources (closed allowlist).
const (
	IncidentSourceAlert  = "alert"
	IncidentSourceManual = "manual"
)

// Incident timeline event types (application allowlist over VARCHAR(64)).
const (
	IncidentTimelineTriggered           = "triggered"
	IncidentTimelineAlertAttached       = "alert_attached"
	IncidentTimelineAlertResolved       = "alert_resolved"
	IncidentTimelineAcknowledged        = "acknowledged"
	IncidentTimelineMitigated           = "mitigated"
	IncidentTimelineResolved            = "resolved"
	IncidentTimelineReopened            = "reopened"
	IncidentTimelineNote                = "note"
	IncidentTimelinePostmortemUpdated   = "postmortem_updated"
	IncidentTimelineInvestigationLinked = "investigation_linked"
	IncidentTimelineEscalated           = "escalated"
	IncidentTimelineSeverityEscalated   = "severity_escalated"
	IncidentTimelineStormOverflow       = "storm_overflow"
	IncidentTimelineRunbookExecuted     = "runbook_executed"
	IncidentTimelineChangeLinked        = "change_linked"
	IncidentTimelineStatusUpdatePosted  = "status_update_posted"
	IncidentTimelineStatusUpdateUpdated = "status_update_updated"
	IncidentTimelineForensicsCaptured   = "forensics_captured"
)

// Generic incident link types (§3 v1.3.0 forward-compat).
const (
	IncidentLinkTypeInvestigation = "investigation"
	IncidentLinkTypeRunbook       = "runbook"
	IncidentLinkTypeChange        = "change"
	IncidentLinkTypeDeployment    = "deployment"
)

const (
	MaxIncidentTitleRunes           = 240
	MaxIncidentSummaryRunes         = 1000
	MaxIncidentNoteRunes            = 1000
	MaxIncidentPostmortemSummaryLen = 16000
	MaxIncidentPostmortemFieldLen   = 4000
	MaxIncidentSearchQueryLen       = 128
	MaxIncidentListPageSize         = 100
)

// ValidateIncidentSeverity validates p1..p4 incident priority.
func ValidateIncidentSeverity(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case IncidentSeverityP1:
		return IncidentSeverityP1, nil
	case IncidentSeverityP2:
		return IncidentSeverityP2, nil
	case IncidentSeverityP3:
		return IncidentSeverityP3, nil
	case IncidentSeverityP4:
		return IncidentSeverityP4, nil
	default:
		return "", fmt.Errorf("severity must be one of p1, p2, p3, p4")
	}
}

// IncidentSeverityRank returns a comparable rank where lower is higher priority
// (p1=1, p2=2, p3=3, p4=4, unknown=99).
func IncidentSeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case IncidentSeverityP1:
		return 1
	case IncidentSeverityP2:
		return 2
	case IncidentSeverityP3:
		return 3
	case IncidentSeverityP4:
		return 4
	default:
		return 99
	}
}

// ValidateIncidentStatus validates a lifecycle status filter value.
func ValidateIncidentStatus(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case IncidentStatusTriggered:
		return IncidentStatusTriggered, nil
	case IncidentStatusAcknowledged:
		return IncidentStatusAcknowledged, nil
	case IncidentStatusMitigated:
		return IncidentStatusMitigated, nil
	case IncidentStatusResolved:
		return IncidentStatusResolved, nil
	default:
		return "", fmt.Errorf("status must be one of triggered, acknowledged, mitigated, resolved")
	}
}

// DeriveIncidentSeverity maps canonical environment tier + alert severity to p1..p4.
func DeriveIncidentSeverity(environmentTier, alertSeverity string) string {
	isProd := strings.EqualFold(strings.TrimSpace(environmentTier), EnvironmentTierProduction)
	switch strings.ToLower(strings.TrimSpace(alertSeverity)) {
	case AlertSeverityCritical:
		if isProd {
			return IncidentSeverityP1
		}
		return IncidentSeverityP2
	case AlertSeverityHigh:
		if isProd {
			return IncidentSeverityP2
		}
		return IncidentSeverityP3
	case AlertSeverityWarning:
		return IncidentSeverityP3
	case AlertSeverityInfo:
		return IncidentSeverityP4
	default:
		return IncidentSeverityP3
	}
}

// ValidateIncidentText validates a UTF-8 incident text field with rune bounds.
func ValidateIncidentText(field, raw string, minRunes, maxRunes int, allowNewlines bool) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%s must be valid UTF-8", field)
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n < minRunes || n > maxRunes {
		if minRunes == 0 {
			return "", fmt.Errorf("%s must be at most %d characters", field, maxRunes)
		}
		return "", fmt.Errorf("%s must be between %d and %d characters", field, minRunes, maxRunes)
	}
	for _, r := range trimmed {
		if r == 0x7f || (r < 0x20 && (!allowNewlines || (r != '\n' && r != '\t'))) {
			return "", fmt.Errorf("%s must not contain control characters", field)
		}
	}
	return trimmed, nil
}

// Incident is the operational incident summary and lifecycle representation.
// ScopeEnvironmentID and ScopeOwnerID are immutable audit scope snapshots.
type Incident struct {
	ID                         uint64     `json:"id"`
	IncidentKey                string     `json:"incidentKey"`
	IntegrationID              *uint64    `json:"integrationId"`
	Title                      string     `json:"title"`
	Summary                    string     `json:"summary"`
	Severity                   string     `json:"severity"`
	Status                     string     `json:"status"`
	Source                     string     `json:"source"`
	RuleKey                    *string    `json:"ruleKey,omitempty"`
	SuppressionKind            *string    `json:"suppressionKind,omitempty"`
	SuppressedByID             *uint64    `json:"suppressedById,omitempty"`
	ResourceID                 *uint64    `json:"resourceId"`
	ScopeEnvironmentID         *uint64    `json:"scopeEnvironmentId"`
	ScopeOwnerID               *uint64    `json:"scopeOwnerId"`
	OwningTeamID               *uint64    `json:"owningTeamId"`
	AssigneeUserID             *uint64    `json:"assigneeUserId"`
	CorrelationSnapshotVersion uint64     `json:"correlationSnapshotVersion"`
	PostmortemSummary          *string    `json:"postmortemSummary"`
	PostmortemRootCause        *string    `json:"postmortemRootCause"`
	PostmortemActionItems      *string    `json:"postmortemActionItems"`
	PostmortemUpdatedAt        *time.Time `json:"postmortemUpdatedAt"`
	TriggeredAt                time.Time  `json:"triggeredAt"`
	AcknowledgedAt             *time.Time `json:"acknowledgedAt"`
	MitigatedAt                *time.Time `json:"mitigatedAt"`
	ResolvedAt                 *time.Time `json:"resolvedAt"`
	CreatedByUserID            *uint64    `json:"createdByUserId"`
	AcknowledgedByUserID       *uint64    `json:"acknowledgedByUserId"`
	ResolvedByUserID           *uint64    `json:"resolvedByUserId"`
	Version                    uint64     `json:"version"`
	CreatedAt                  time.Time  `json:"createdAt"`
	UpdatedAt                  time.Time  `json:"updatedAt"`
	EnvironmentName            *string    `json:"environmentName,omitempty"`
	EnvironmentTier            *string    `json:"environmentTier,omitempty"`
	OwningTeamSlug             *string    `json:"owningTeamSlug,omitempty"`
	OwningTeamName             *string    `json:"owningTeamName,omitempty"`
	ResourceName               *string    `json:"resourceName,omitempty"`
	ResourceDisplayName        *string    `json:"resourceDisplayName,omitempty"`
	AssigneeDisplayName        *string    `json:"assigneeDisplayName,omitempty"`
	AssigneeEmail              *string    `json:"assigneeEmail,omitempty"`
	AlertCount                 int        `json:"alertCount"`
}

// IncidentAlert represents one server-fingerprinted alert linked to an incident.
type IncidentAlert struct {
	ID                 uint64            `json:"id"`
	IntegrationID      uint64            `json:"integrationId"`
	Fingerprint        string            `json:"fingerprint"`
	RuleKey            *string           `json:"ruleKey,omitempty"`
	Provider           string            `json:"provider"`
	Status             string            `json:"status"`
	Severity           string            `json:"severity"`
	Title              string            `json:"title"`
	Summary            string            `json:"summary"`
	Labels             map[string]string `json:"labels"`
	GeneratorURL       *string           `json:"generatorUrl"`
	RunbookURL         *string           `json:"runbookUrl"`
	ResourceID         *uint64           `json:"resourceId"`
	ScopeEnvironmentID *uint64           `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64           `json:"scopeOwnerId"`
	OwningTeamID       *uint64           `json:"owningTeamId"`
	IncidentID         *uint64           `json:"incidentId"`
	SuppressionKind    *string           `json:"suppressionKind,omitempty"`
	SuppressedByID     *uint64           `json:"suppressedById,omitempty"`
	FiredCount         uint32            `json:"firedCount"`
	FirstSeenAt        time.Time         `json:"firstSeenAt"`
	LastSeenAt         time.Time         `json:"lastSeenAt"`
	ResolvedAt         *time.Time        `json:"resolvedAt"`
}

// IncidentTimelineEvent is one chronological entry on an incident timeline.
type IncidentTimelineEvent struct {
	ID          uint64         `json:"id"`
	IncidentID  uint64         `json:"incidentId"`
	EventType   string         `json:"eventType"`
	ActorUserID *uint64        `json:"actorUserId"`
	ActorLabel  *string        `json:"actorLabel"`
	Message     string         `json:"message"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	CreatedAt   time.Time      `json:"createdAt"`
}

// IncidentResourceSummary is the correlated CI summary attached to GET /incidents/{id}
// after live AccessScope re-verification. Out-of-scope resources render ONLY
// {id, restricted: true} without disclosing names, owners, or environments.
type IncidentResourceSummary struct {
	ID              uint64 `json:"id"`
	Restricted      bool   `json:"restricted"`
	Name            string `json:"name,omitempty"`
	DisplayName     string `json:"displayName,omitempty"`
	ResourceType    string `json:"resourceType,omitempty"`
	ResourceSubtype string `json:"resourceSubtype,omitempty"`
	EnvironmentID   uint64 `json:"environmentId,omitempty"`
	EnvironmentName string `json:"environmentName,omitempty"`
	EnvironmentTier string `json:"environmentTier,omitempty"`
	OwnerID         uint64 `json:"ownerId,omitempty"`
	OwnerName       string `json:"ownerName,omitempty"`
	HealthStatus    string `json:"healthStatus,omitempty"`
	LifecycleStatus string `json:"lifecycleStatus,omitempty"`
}

// IncidentTopologySummary carries the bounded 1-hop AccessScope-filtered
// topology neighborhood around an incident's correlated resource.
type IncidentTopologySummary struct {
	RootResourceID uint64         `json:"rootResourceId"`
	Nodes          []TopologyNode `json:"nodes"`
	Edges          []TopologyEdge `json:"edges"`
	Truncated      bool           `json:"truncated"`
}

// IncidentInvestigationSummary is the viewer-scoped projection of a linked
// shared investigation run. Out-of-scope runs render ONLY {id, restricted: true}.
type IncidentInvestigationSummary struct {
	ID            uint64     `json:"id"`
	Restricted    bool       `json:"restricted"`
	ServiceID     uint64     `json:"serviceId,omitempty"`
	EnvironmentID uint64     `json:"environmentId,omitempty"`
	Visibility    string     `json:"visibility,omitempty"`
	AuthorLabel   string     `json:"authorLabel,omitempty"`
	Conclusion    string     `json:"conclusion,omitempty"`
	CapturedAt    *time.Time `json:"capturedAt,omitempty"`
}

// IncidentLink represents one row from the generic incident_links table.
type IncidentLink struct {
	ID              uint64    `json:"id"`
	LinkType        string    `json:"linkType"`
	TargetID        uint64    `json:"targetId"`
	TargetVersion   *uint32   `json:"targetVersion"`
	CreatedByUserID uint64    `json:"createdByUserId"`
	CreatedAt       time.Time `json:"createdAt"`
}

// IncidentDetail is the full live-scope-filtered view returned by GET /incidents/{id}.
type IncidentDetail struct {
	Incident            Incident                       `json:"incident"`
	Alerts              []IncidentAlert                `json:"alerts"`
	Timeline            []IncidentTimelineEvent        `json:"timeline"`
	Resource            *IncidentResourceSummary       `json:"resource"`
	OwningTeam          *TeamSummary                   `json:"owningTeam"`
	TopologySummary     *IncidentTopologySummary       `json:"topologySummary"`
	DeploymentReceipts  []DeploymentReceipt            `json:"deploymentReceipts"`
	LinkedInvestigation *IncidentInvestigationSummary  `json:"linkedInvestigation"`
	LinkedResources     []IncidentInvestigationSummary `json:"linkedInvestigations"`
	Links               []IncidentLink                 `json:"links"`
	SuggestedRunbooks   []SuggestedRunbookSummary      `json:"suggestedRunbooks"`
}

// IncidentListQuery carries validated filters and pagination for GET /incidents.
type IncidentListQuery struct {
	Statuses      []string
	Severities    []string
	TeamID        *uint64
	EnvironmentID *uint64
	ResourceID    *uint64
	Query         string
	Page          int
	PageSize      int
}

// IncidentListResponse wraps GET /incidents.
type IncidentListResponse struct {
	Items    []Incident `json:"items"`
	PageInfo PageInfo   `json:"pageInfo"`
}

// CreateIncidentRequest is the payload for manual POST /incidents creation.
type CreateIncidentRequest struct {
	Title          string  `json:"title"`
	Summary        string  `json:"summary"`
	Severity       string  `json:"severity"`
	ResourceID     *uint64 `json:"resourceId,omitempty"`
	EnvironmentID  *uint64 `json:"environmentId,omitempty"`
	OwningTeamID   *uint64 `json:"owningTeamId,omitempty"`
	AssigneeUserID *uint64 `json:"assigneeUserId,omitempty"`
}

// IncidentTransitionRequest is the optional payload for acknowledge/mitigate/resolve/reopen.
type IncidentTransitionRequest struct {
	Note string `json:"note,omitempty"`
}

// IncidentNoteRequest is the payload for POST /incidents/{id}/notes.
type IncidentNoteRequest struct {
	Message string `json:"message"`
}

// IncidentPostmortemRequest is the payload for PUT /incidents/{id}/postmortem.
type IncidentPostmortemRequest struct {
	Summary     *string `json:"summary,omitempty"`
	RootCause   *string `json:"rootCause,omitempty"`
	ActionItems *string `json:"actionItems,omitempty"`
}

// IncidentLinkInvestigationRequest is the payload for POST /incidents/{id}/link-investigation.
type IncidentLinkInvestigationRequest struct {
	InvestigationRunID uint64 `json:"investigationRunId"`
}
