package model

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Closed status page operational states (ADR-8 / W2-P0-3).
const (
	StatusPageStatusOperational   = "operational"
	StatusPageStatusDegraded      = "degraded"
	StatusPageStatusPartialOutage = "partial_outage"
	StatusPageStatusMajorOutage   = "major_outage"
	StatusPageStatusMaintenance   = "maintenance"
)

// Closed curated stakeholder update lifecycle phases (migrations/00060).
const (
	StatusUpdatePhaseInvestigating = "investigating"
	StatusUpdatePhaseIdentified    = "identified"
	StatusUpdatePhaseMonitoring    = "monitoring"
	StatusUpdatePhaseResolved      = "resolved"
)

// Closed curated stakeholder impact levels (migrations/00060).
const (
	StatusUpdateImpactNone     = "none"
	StatusUpdateImpactMinor    = "minor"
	StatusUpdateImpactMajor    = "major"
	StatusUpdateImpactCritical = "critical"
)

// Closed maintenance window projection states on GET /status/overview.
const (
	StatusMaintenanceInProgress = "in_progress"
	StatusMaintenanceScheduled  = "scheduled"
)

const (
	DefaultStatusComponentGroup        = "Core Services"
	MaxStatusComponentDisplayNameRunes = 120
	MaxStatusComponentGroupRunes       = 80
	MaxStatusComponentDescriptionRunes = 500
	MinStatusComponentDisplayOrder     = -100000
	MaxStatusComponentDisplayOrder     = 100000
	MaxStatusPageComponents            = 200

	MaxStatusUpdateHeadlineRunes = 160
	MaxStatusUpdateMessageRunes  = 2000
	MaxIncidentStatusUpdates     = 200

	StatusOverviewRecentIncidentDays      = 7
	StatusOverviewUpcomingMaintenanceDays = 14
	StatusOverviewSLOWindowDays           = 30
)

// StatusPageComponent is an admin-curated opt-in service CI displayed on the
// authenticated company status page (returned ONLY on /admin/status-page/components*).
type StatusPageComponent struct {
	ID              uint64    `json:"id"`
	ResourceID      uint64    `json:"resourceId"`
	ResourceName    string    `json:"resourceName"`
	EnvironmentSlug string    `json:"environmentSlug"`
	EnvironmentTier string    `json:"environmentTier"`
	DisplayName     string    `json:"displayName"`
	ComponentGroup  string    `json:"componentGroup"`
	Description     string    `json:"description"`
	DisplayOrder    int       `json:"displayOrder"`
	IsPublished     bool      `json:"isPublished"`
	CreatedByUserID uint64    `json:"createdByUserId"`
	UpdatedByUserID *uint64   `json:"updatedByUserId"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// StatusPageComponentListResponse is the response for GET /admin/status-page/components.
type StatusPageComponentListResponse struct {
	Items []StatusPageComponent `json:"items"`
}

// StatusPageComponentCreateRequest is the body for POST /admin/status-page/components.
type StatusPageComponentCreateRequest struct {
	ResourceID     uint64  `json:"resourceId"`
	DisplayName    string  `json:"displayName"`
	ComponentGroup *string `json:"componentGroup,omitempty"`
	Description    *string `json:"description,omitempty"`
	DisplayOrder   *int    `json:"displayOrder,omitempty"`
	IsPublished    *bool   `json:"isPublished,omitempty"`
}

// StatusPageComponentPatchRequest is the body for PATCH /admin/status-page/components/{id}.
type StatusPageComponentPatchRequest struct {
	DisplayName    *string `json:"displayName,omitempty"`
	ComponentGroup *string `json:"componentGroup,omitempty"`
	Description    *string `json:"description,omitempty"`
	DisplayOrder   *int    `json:"displayOrder,omitempty"`
	IsPublished    *bool   `json:"isPublished,omitempty"`
}

// IncidentStatusUpdate is a human-curated stakeholder update attached to an
// incident (returned on /incidents/{id}/status-updates*; never exposes author email).
type IncidentStatusUpdate struct {
	ID                uint64    `json:"id"`
	IncidentID        uint64    `json:"incidentId"`
	StatusPhase       string    `json:"statusPhase"`
	ImpactLevel       string    `json:"impactLevel"`
	Headline          string    `json:"headline"`
	Message           string    `json:"message"`
	IsPublished       bool      `json:"isPublished"`
	AuthorUserID      uint64    `json:"authorUserId"`
	AuthorDisplayName *string   `json:"authorDisplayName"`
	UpdatedByUserID   *uint64   `json:"updatedByUserId"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

// IncidentStatusUpdateListResponse is the response for GET /incidents/{id}/status-updates.
type IncidentStatusUpdateListResponse struct {
	Items []IncidentStatusUpdate `json:"items"`
}

// IncidentStatusUpdateCreateRequest is the body for POST /incidents/{id}/status-updates.
type IncidentStatusUpdateCreateRequest struct {
	StatusPhase string `json:"statusPhase"`
	ImpactLevel string `json:"impactLevel"`
	Headline    string `json:"headline"`
	Message     string `json:"message"`
	IsPublished *bool  `json:"isPublished,omitempty"`
}

// IncidentStatusUpdatePatchRequest is the body for PATCH /incidents/{id}/status-updates/{updateId}.
type IncidentStatusUpdatePatchRequest struct {
	StatusPhase *string `json:"statusPhase,omitempty"`
	ImpactLevel *string `json:"impactLevel,omitempty"`
	Headline    *string `json:"headline,omitempty"`
	Message     *string `json:"message,omitempty"`
	IsPublished *bool   `json:"isPublished,omitempty"`
}

// StatusOverviewSLOSummary is the strictly redacted 30d availability SLO summary
// projected for a published component on GET /status/overview.
type StatusOverviewSLOSummary struct {
	SLIKind       string   `json:"sliKind"`
	TargetPercent float64  `json:"targetPercent"`
	ActualPercent *float64 `json:"actualPercent"`
	BudgetStatus  string   `json:"budgetStatus"`
	DataStatus    string   `json:"dataStatus"`
}

// StatusOverviewComponent is one published component projected on GET /status/overview.
// Deliberately omits resourceId, internal resourceName, hostnames, IPs, and repositoryUrl.
type StatusOverviewComponent struct {
	ID             uint64                    `json:"id"`
	DisplayName    string                    `json:"displayName"`
	ComponentGroup string                    `json:"componentGroup"`
	Description    string                    `json:"description"`
	DisplayOrder   int                       `json:"displayOrder"`
	Status         string                    `json:"status"`
	SLO30d         *StatusOverviewSLOSummary `json:"slo30d"`
}

// StatusOverviewComponentGroup groups published components by componentGroup.
type StatusOverviewComponentGroup struct {
	Name       string                    `json:"name"`
	Status     string                    `json:"status"`
	Components []StatusOverviewComponent `json:"components"`
}

// StatusOverviewIncidentUpdate is one published stakeholder update projected on
// GET /status/overview (strictly omits author user IDs and emails).
type StatusOverviewIncidentUpdate struct {
	ID          uint64    `json:"id"`
	StatusPhase string    `json:"statusPhase"`
	ImpactLevel string    `json:"impactLevel"`
	Headline    string    `json:"headline"`
	Message     string    `json:"message"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// StatusOverviewIncident is a strictly redacted curated incident projection on
// GET /status/overview (zero raw titles, summaries, postmortems, alerts, or notes).
type StatusOverviewIncident struct {
	IncidentID           uint64                         `json:"incidentId"`
	IncidentKey          string                         `json:"incidentKey"`
	Status               string                         `json:"status"`
	Severity             string                         `json:"severity"`
	CurrentPhase         string                         `json:"currentPhase"`
	CurrentImpact        string                         `json:"currentImpact"`
	Headline             string                         `json:"headline"`
	LatestUpdateAt       time.Time                      `json:"latestUpdateAt"`
	AffectedComponentIDs []uint64                       `json:"affectedComponentIds"`
	Updates              []StatusOverviewIncidentUpdate `json:"updates"`
}

// StatusOverviewMaintenanceWindow is an active or upcoming (<= 14d) redacted
// maintenance window projected on GET /status/overview (reason stripped, change_freeze excluded).
type StatusOverviewMaintenanceWindow struct {
	ID                   uint64    `json:"id"`
	Name                 string    `json:"name"`
	Status               string    `json:"status"`
	StartsAt             time.Time `json:"startsAt"`
	EndsAt               time.Time `json:"endsAt"`
	AffectedComponentIDs []uint64  `json:"affectedComponentIds"`
}

// StatusOverviewResponse is the response for authenticated GET /status/overview.
type StatusOverviewResponse struct {
	OverallStatus      string                            `json:"overallStatus"`
	GeneratedAt        time.Time                         `json:"generatedAt"`
	Groups             []StatusOverviewComponentGroup    `json:"groups"`
	ActiveIncidents    []StatusOverviewIncident          `json:"activeIncidents"`
	RecentIncidents    []StatusOverviewIncident          `json:"recentIncidents"`
	MaintenanceWindows []StatusOverviewMaintenanceWindow `json:"maintenanceWindows"`
}

// ValidateStatusUpdatePhase validates closed curated stakeholder update phases.
func ValidateStatusUpdatePhase(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case StatusUpdatePhaseInvestigating:
		return StatusUpdatePhaseInvestigating, nil
	case StatusUpdatePhaseIdentified:
		return StatusUpdatePhaseIdentified, nil
	case StatusUpdatePhaseMonitoring:
		return StatusUpdatePhaseMonitoring, nil
	case StatusUpdatePhaseResolved:
		return StatusUpdatePhaseResolved, nil
	default:
		return "", fmt.Errorf("statusPhase must be one of investigating, identified, monitoring, resolved")
	}
}

// ValidateStatusUpdateImpact validates closed curated stakeholder impact levels.
func ValidateStatusUpdateImpact(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case StatusUpdateImpactNone:
		return StatusUpdateImpactNone, nil
	case StatusUpdateImpactMinor:
		return StatusUpdateImpactMinor, nil
	case StatusUpdateImpactMajor:
		return StatusUpdateImpactMajor, nil
	case StatusUpdateImpactCritical:
		return StatusUpdateImpactCritical, nil
	default:
		return "", fmt.Errorf("impactLevel must be one of none, minor, major, critical")
	}
}

// ValidateStatusPlainText validates bounded UTF-8 plain text for stakeholder-facing
// status page fields, rejecting control characters and HTML angle brackets.
func ValidateStatusPlainText(field, raw string, minRunes, maxRunes int, allowNewlines bool) (string, error) {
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
		if r == '<' || r == '>' {
			return "", fmt.Errorf("%s must be plain text without HTML angle brackets", field)
		}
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

// StatusPageSeverityRank ranks status page operational states from best (0) to worst (4).
func StatusPageSeverityRank(status string) int {
	switch status {
	case StatusPageStatusMaintenance:
		return 1
	case StatusPageStatusDegraded:
		return 2
	case StatusPageStatusPartialOutage:
		return 3
	case StatusPageStatusMajorOutage:
		return 4
	default:
		return 0
	}
}

// WorstStatusPageStatus returns the more severe of two status page states.
func WorstStatusPageStatus(a, b string) string {
	if StatusPageSeverityRank(b) > StatusPageSeverityRank(a) {
		return b
	}
	if a == "" {
		return StatusPageStatusOperational
	}
	return a
}

// StatusFromImpactLevel maps a curated stakeholder impactLevel to a status page state.
func StatusFromImpactLevel(impact string) string {
	switch impact {
	case StatusUpdateImpactCritical:
		return StatusPageStatusMajorOutage
	case StatusUpdateImpactMajor:
		return StatusPageStatusPartialOutage
	case StatusUpdateImpactMinor:
		return StatusPageStatusDegraded
	default:
		return StatusPageStatusOperational
	}
}

// StatusFromHealthObservation maps a resolved CMDB service HealthStatus to a status page state.
func StatusFromHealthObservation(health HealthStatus) string {
	switch health {
	case HealthStatusCritical:
		return StatusPageStatusPartialOutage
	case HealthStatusWarning:
		return StatusPageStatusDegraded
	default:
		return StatusPageStatusOperational
	}
}

// ImpactLevelRank orders impact levels from most severe (0) to least severe (3).
func ImpactLevelRank(impact string) int {
	switch impact {
	case StatusUpdateImpactCritical:
		return 0
	case StatusUpdateImpactMajor:
		return 1
	case StatusUpdateImpactMinor:
		return 2
	default:
		return 3
	}
}
