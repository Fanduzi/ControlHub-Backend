package model

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Governance window kinds (strictly separated from alert_silences).
const (
	GovernanceWindowKindMaintenance  = "maintenance_window"
	GovernanceWindowKindChangeFreeze = "change_freeze"
)

const (
	MaxMaintenanceWindowDuration   = 30 * 24 * time.Hour
	MaxChangeFreezeDuration        = 90 * 24 * time.Hour
	MaxGovernanceWindowNameRunes   = 128
	MaxGovernanceWindowReasonRunes = 500
	MinFreezeOverrideReasonRunes   = 10
	MaxFreezeOverrideReasonRunes   = 500
	MaxGovernanceWindowPageSize    = 100
)

// ScopeTuple represents the four optional operational scope dimensions used to
// match governance windows against changes, runbooks, and alerts.
type ScopeTuple struct {
	EnvironmentID *uint64
	OwnerID       *uint64
	TeamID        *uint64
	ResourceID    *uint64
}

// FreezeBlocksScope implements fail-closed change-freeze matching ([W1-P0-4]):
// a change_freeze window blocks a target scope unless a non-nil dimension on
// BOTH sides explicitly disagrees. Consequently:
//   - A global freeze (all-nil) blocks every change and mutating runbook.
//   - A scoped freeze (e.g. environment=prod) ALSO blocks a global/unscoped
//     change (environment=nil) so callers cannot bypass a prod freeze by
//     omitting scope fields.
//   - A staging freeze (environment=staging) does NOT block a prod change
//     (environment=prod).
func FreezeBlocksScope(window, target ScopeTuple) bool {
	if window.EnvironmentID != nil && target.EnvironmentID != nil && *window.EnvironmentID != *target.EnvironmentID {
		return false
	}
	if window.OwnerID != nil && target.OwnerID != nil && *window.OwnerID != *target.OwnerID {
		return false
	}
	if window.TeamID != nil && target.TeamID != nil && *window.TeamID != *target.TeamID {
		return false
	}
	if window.ResourceID != nil && target.ResourceID != nil && *window.ResourceID != *target.ResourceID {
		return false
	}
	return true
}

// ValidateGovernanceWindowKind validates the closed governance_windows.window_kind enum.
func ValidateGovernanceWindowKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case GovernanceWindowKindMaintenance:
		return GovernanceWindowKindMaintenance, nil
	case GovernanceWindowKindChangeFreeze:
		return GovernanceWindowKindChangeFreeze, nil
	default:
		return "", fmt.Errorf("windowKind must be one of maintenance_window, change_freeze")
	}
}

// ValidateGovernanceText validates bounded UTF-8 text without control characters.
func ValidateGovernanceText(field, raw string, minRunes, maxRunes int, allowNewlines bool) (string, error) {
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

// GovernanceWindow is the API representation of a scoped maintenance window or
// change freeze policy.
type GovernanceWindow struct {
	ID                     uint64     `json:"id"`
	WindowKind             string     `json:"windowKind"`
	Name                   string     `json:"name"`
	Reason                 string     `json:"reason"`
	SuppressAlerts         bool       `json:"suppressAlerts"`
	BlockChanges           bool       `json:"blockChanges"`
	AllowEmergencyOverride bool       `json:"allowEmergencyOverride"`
	ScopeEnvironmentID     *uint64    `json:"scopeEnvironmentId"`
	ScopeOwnerID           *uint64    `json:"scopeOwnerId"`
	TeamID                 *uint64    `json:"teamId"`
	ResourceID             *uint64    `json:"resourceId"`
	StartsAt               time.Time  `json:"startsAt"`
	EndsAt                 time.Time  `json:"endsAt"`
	CreatedByUserID        uint64     `json:"createdByUserId"`
	CancelledByUserID      *uint64    `json:"cancelledByUserId"`
	CancelledAt            *time.Time `json:"cancelledAt"`
	CreatedAt              time.Time  `json:"createdAt"`
	UpdatedAt              time.Time  `json:"updatedAt"`
	EnvironmentName        *string    `json:"environmentName,omitempty"`
	EnvironmentTier        *string    `json:"environmentTier,omitempty"`
	TeamName               *string    `json:"teamName,omitempty"`
}

// Scope returns the window's ScopeTuple for freeze matching.
func (w GovernanceWindow) Scope() ScopeTuple {
	return ScopeTuple{
		EnvironmentID: w.ScopeEnvironmentID,
		OwnerID:       w.ScopeOwnerID,
		TeamID:        w.TeamID,
		ResourceID:    w.ResourceID,
	}
}

// IsGlobal reports whether the window applies globally across all scopes.
func (w GovernanceWindow) IsGlobal() bool {
	return w.ScopeEnvironmentID == nil && w.ScopeOwnerID == nil && w.TeamID == nil && w.ResourceID == nil
}

// GovernanceWindowSummary is the compact blocking-freeze projection returned in
// dry-run previews and conflict metadata.
type GovernanceWindowSummary struct {
	ID                     uint64    `json:"id"`
	WindowKind             string    `json:"windowKind"`
	Name                   string    `json:"name"`
	Reason                 string    `json:"reason"`
	AllowEmergencyOverride bool      `json:"allowEmergencyOverride"`
	StartsAt               time.Time `json:"startsAt"`
	EndsAt                 time.Time `json:"endsAt"`
}

// GovernanceWindowListQuery holds validated filters for GET /governance-windows.
type GovernanceWindowListQuery struct {
	WindowKind    string
	ActiveOnly    bool
	EnvironmentID *uint64
	TeamID        *uint64
	ResourceID    *uint64
}

// GovernanceWindowListResponse wraps GET /governance-windows.
type GovernanceWindowListResponse struct {
	Items []GovernanceWindow `json:"items"`
}

// GovernanceWindowCreateRequest is the payload for POST /governance-windows.
type GovernanceWindowCreateRequest struct {
	WindowKind             string    `json:"windowKind"`
	Name                   string    `json:"name"`
	Reason                 string    `json:"reason,omitempty"`
	SuppressAlerts         *bool     `json:"suppressAlerts,omitempty"`
	BlockChanges           *bool     `json:"blockChanges,omitempty"`
	AllowEmergencyOverride *bool     `json:"allowEmergencyOverride,omitempty"`
	ScopeEnvironmentID     *uint64   `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID           *uint64   `json:"scopeOwnerId,omitempty"`
	TeamID                 *uint64   `json:"teamId,omitempty"`
	ResourceID             *uint64   `json:"resourceId,omitempty"`
	StartsAt               time.Time `json:"startsAt"`
	EndsAt                 time.Time `json:"endsAt"`
}

// GovernanceWindowCancelRequest is the optional payload for POST /governance-windows/{id}/cancel.
type GovernanceWindowCancelRequest struct {
	Reason string `json:"reason,omitempty"`
}
