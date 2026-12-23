package model

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Escalation step target types (closed allowlist).
const (
	EscalationTargetOncallSchedule = "oncall_schedule"
	EscalationTargetUser           = "user"
	EscalationTargetTeamWebhook    = "team_webhook"
)

// On-call segment attribution sources.
const (
	OncallSourceRotation = "rotation"
	OncallSourceOverride = "override"
)

const (
	MaxOncallNameRunes        = 128
	MaxOncallReasonRunes      = 255
	MaxOncallMembers          = 50
	MaxOncallShiftLengthDays  = 365
	MaxOncallTimelineRange    = 90 * 24 * time.Hour
	MaxOncallOverrideDuration = 90 * 24 * time.Hour
	MaxEscalationRepeatCount  = 10
	MaxEscalationSteps        = 20
	MaxEscalationDelayMinutes = 1440
)

// ValidateIANAName validates a non-empty IANA timezone identifier (explicitly
// forbidding "Local" so all replicas resolve civil times identically).
func ValidateIANAName(raw string) (string, *time.Location, error) {
	tz := strings.TrimSpace(raw)
	if tz == "" || len(tz) > 64 {
		return "", nil, fmt.Errorf("timezone must be between 1 and 64 ASCII characters")
	}
	if strings.EqualFold(tz, "local") {
		return "", nil, fmt.Errorf("timezone must be an explicit IANA timezone name (Local is forbidden)")
	}
	for i := 0; i < len(tz); i++ {
		c := tz[i]
		if c < 0x21 || c > 0x7e {
			return "", nil, fmt.Errorf("timezone must contain printable ASCII characters only")
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, fmt.Errorf("unknown IANA timezone %q", tz)
	}
	return tz, loc, nil
}

// ValidateRotationStartDate validates a YYYY-MM-DD civil calendar date within 2000..2100.
func ValidateRotationStartDate(raw string) (string, int, time.Month, int, error) {
	s := strings.TrimSpace(raw)
	if len(s) != 10 {
		return "", 0, 0, 0, fmt.Errorf("rotationStartDate must be formatted as YYYY-MM-DD")
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("rotationStartDate must be a valid calendar date (YYYY-MM-DD)")
	}
	y, m, d := t.Date()
	if y < 2000 || y > 2100 {
		return "", 0, 0, 0, fmt.Errorf("rotationStartDate year must be between 2000 and 2100")
	}
	return t.Format("2006-01-02"), y, m, d, nil
}

// ValidateHandoffTime validates an exact HH:MM 24-hour local civil handoff time.
func ValidateHandoffTime(raw string) (string, int, int, error) {
	s := strings.TrimSpace(raw)
	if len(s) != 5 || s[2] != ':' {
		return "", 0, 0, fmt.Errorf("handoffTime must be formatted as HH:MM (00:00..23:59)")
	}
	h, err1 := strconv.Atoi(s[0:2])
	m, err2 := strconv.Atoi(s[3:5])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return "", 0, 0, fmt.Errorf("handoffTime must be formatted as HH:MM (00:00..23:59)")
	}
	return fmt.Sprintf("%02d:%02d", h, m), h, m, nil
}

// ValidateShiftLengthDays validates day-based shift lengths (1..365).
func ValidateShiftLengthDays(days uint32) error {
	if days < 1 || days > MaxOncallShiftLengthDays {
		return fmt.Errorf("shiftLengthDays must be between 1 and %d", MaxOncallShiftLengthDays)
	}
	return nil
}

// ValidateOncallText validates bounded UTF-8 text without control characters.
func ValidateOncallText(field, raw string, minRunes, maxRunes int) (string, error) {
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
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%s must not contain control characters", field)
		}
	}
	return trimmed, nil
}

// ValidateEscalationTargetType validates the closed escalation target type enum.
func ValidateEscalationTargetType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EscalationTargetOncallSchedule:
		return EscalationTargetOncallSchedule, nil
	case EscalationTargetUser:
		return EscalationTargetUser, nil
	case EscalationTargetTeamWebhook:
		return EscalationTargetTeamWebhook, nil
	default:
		return "", fmt.Errorf("targetType must be one of oncall_schedule, user, team_webhook")
	}
}

// OncallRotationMember represents one versioned slot in an on-call schedule.
type OncallRotationMember struct {
	ID            uint64     `json:"id"`
	ScheduleID    uint64     `json:"scheduleId"`
	Position      uint32     `json:"position"`
	UserID        uint64     `json:"userId"`
	DisplayName   string     `json:"displayName,omitempty"`
	EffectiveFrom time.Time  `json:"effectiveFrom"`
	EffectiveTo   *time.Time `json:"effectiveTo"`
}

// OncallScheduleSpecVersion represents one effective-dated civil-time spec
// snapshot [EffectiveFrom, EffectiveTo) for an on-call schedule so spec edits
// take effect at the next scheduled handoff without rewriting past timelines.
type OncallScheduleSpecVersion struct {
	ID                uint64     `json:"id"`
	ScheduleID        uint64     `json:"scheduleId"`
	Timezone          string     `json:"timezone"`
	RotationStartDate string     `json:"rotationStartDate"`
	HandoffTime       string     `json:"handoffTime"`
	ShiftLengthDays   uint32     `json:"shiftLengthDays"`
	EffectiveFrom     time.Time  `json:"effectiveFrom"`
	EffectiveTo       *time.Time `json:"effectiveTo"`
}

// OncallOverride represents one non-overlapping half-open UTC override window.
type OncallOverride struct {
	ID          uint64    `json:"id"`
	ScheduleID  uint64    `json:"scheduleId"`
	UserID      uint64    `json:"userId"`
	DisplayName string    `json:"displayName,omitempty"`
	StartsAt    time.Time `json:"startsAt"`
	EndsAt      time.Time `json:"endsAt"`
	Reason      string    `json:"reason"`
	CreatedBy   uint64    `json:"createdBy"`
	CreatedAt   time.Time `json:"createdAt"`
}

// OncallSchedule is the API representation of one team-owned civil-time rotation.
type OncallSchedule struct {
	ID                uint64                 `json:"id"`
	TeamID            uint64                 `json:"teamId"`
	TeamSlug          string                 `json:"teamSlug,omitempty"`
	TeamName          string                 `json:"teamName,omitempty"`
	Name              string                 `json:"name"`
	Timezone          string                 `json:"timezone"`
	RotationStartDate string                 `json:"rotationStartDate"`
	HandoffTime       string                 `json:"handoffTime"`
	ShiftLengthDays   uint32                 `json:"shiftLengthDays"`
	Active            bool                   `json:"active"`
	Members           []OncallRotationMember `json:"members"`
	PendingMembers    []OncallRotationMember `json:"pendingMembers,omitempty"`
	Overrides         []OncallOverride       `json:"overrides,omitempty"`
	CreatedBy         uint64                 `json:"createdBy"`
	CreatedAt         time.Time              `json:"createdAt"`
	UpdatedAt         time.Time              `json:"updatedAt"`
}

// OncallScheduleListResponse wraps GET /oncall/schedules.
type OncallScheduleListResponse struct {
	Items []OncallSchedule `json:"items"`
}

// OncallTimelineSegment represents one half-open UTC [startsAt, endsAt) coverage span.
type OncallTimelineSegment struct {
	UserID      uint64    `json:"userId"`
	DisplayName string    `json:"displayName,omitempty"`
	Source      string    `json:"source"`
	OverrideID  *uint64   `json:"overrideId"`
	StartsAt    time.Time `json:"startsAt"`
	EndsAt      time.Time `json:"endsAt"`
}

// OncallCurrentResponse wraps GET /oncall/schedules/{id}/current.
type OncallCurrentResponse struct {
	ScheduleID    uint64                 `json:"scheduleId"`
	Timezone      string                 `json:"timezone"`
	EvaluatedAt   time.Time              `json:"evaluatedAt"`
	NextHandoffAt *time.Time             `json:"nextHandoffAt"`
	OnCall        *OncallTimelineSegment `json:"onCall"`
}

// OncallTimelineResponse wraps GET /oncall/schedules/{id}/timeline.
type OncallTimelineResponse struct {
	ScheduleID uint64                  `json:"scheduleId"`
	Timezone   string                  `json:"timezone"`
	From       time.Time               `json:"from"`
	To         time.Time               `json:"to"`
	Segments   []OncallTimelineSegment `json:"segments"`
}

// OncallScheduleCreateRequest is the payload for POST /oncall/schedules.
type OncallScheduleCreateRequest struct {
	TeamID            uint64   `json:"teamId"`
	Name              string   `json:"name"`
	Timezone          string   `json:"timezone"`
	RotationStartDate string   `json:"rotationStartDate"`
	HandoffTime       string   `json:"handoffTime"`
	ShiftLengthDays   uint32   `json:"shiftLengthDays"`
	Active            *bool    `json:"active,omitempty"`
	MemberUserIDs     []uint64 `json:"memberUserIds"`
}

// OncallScheduleUpdateRequest is the payload for PATCH /oncall/schedules/{id}.
type OncallScheduleUpdateRequest struct {
	Name              *string   `json:"name,omitempty"`
	Timezone          *string   `json:"timezone,omitempty"`
	RotationStartDate *string   `json:"rotationStartDate,omitempty"`
	HandoffTime       *string   `json:"handoffTime,omitempty"`
	ShiftLengthDays   *uint32   `json:"shiftLengthDays,omitempty"`
	Active            *bool     `json:"active,omitempty"`
	MemberUserIDs     *[]uint64 `json:"memberUserIds,omitempty"`
}

// OncallOverrideCreateRequest is the payload for POST /oncall/schedules/{id}/overrides.
type OncallOverrideCreateRequest struct {
	UserID   uint64    `json:"userId"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Reason   string    `json:"reason,omitempty"`
}

// EscalationStep is one ordered step in an EscalationPolicy.
type EscalationStep struct {
	ID                uint64  `json:"id"`
	PolicyID          uint64  `json:"policyId"`
	StepOrder         uint32  `json:"stepOrder"`
	DelayMinutes      uint32  `json:"delayMinutes"`
	TargetType        string  `json:"targetType"`
	TargetID          *uint64 `json:"targetId"`
	TargetDisplayName *string `json:"targetDisplayName,omitempty"`
}

// EscalationPolicy is the API representation of a team's multi-tier escalation policy.
type EscalationPolicy struct {
	ID                  uint64           `json:"id"`
	TeamID              uint64           `json:"teamId"`
	TeamSlug            string           `json:"teamSlug,omitempty"`
	TeamName            string           `json:"teamName,omitempty"`
	Name                string           `json:"name"`
	RepeatCount         uint32           `json:"repeatCount"`
	IsDefault           bool             `json:"isDefault"`
	Active              bool             `json:"active"`
	FallbackWebhookID   *uint64          `json:"fallbackWebhookId"`
	FallbackWebhookName *string          `json:"fallbackWebhookName,omitempty"`
	Steps               []EscalationStep `json:"steps"`
	CreatedBy           uint64           `json:"createdBy"`
	CreatedAt           time.Time        `json:"createdAt"`
	UpdatedAt           time.Time        `json:"updatedAt"`
}

// EscalationPolicyListResponse wraps GET /escalation-policies.
type EscalationPolicyListResponse struct {
	Items []EscalationPolicy `json:"items"`
}

// EscalationStepInput defines one step inside policy create/update payloads.
type EscalationStepInput struct {
	StepOrder    uint32  `json:"stepOrder"`
	DelayMinutes uint32  `json:"delayMinutes"`
	TargetType   string  `json:"targetType"`
	TargetID     *uint64 `json:"targetId,omitempty"`
}

// EscalationPolicyCreateRequest is the payload for POST /escalation-policies.
type EscalationPolicyCreateRequest struct {
	TeamID            uint64                `json:"teamId"`
	Name              string                `json:"name"`
	RepeatCount       uint32                `json:"repeatCount"`
	IsDefault         *bool                 `json:"isDefault,omitempty"`
	Active            *bool                 `json:"active,omitempty"`
	FallbackWebhookID *uint64               `json:"fallbackWebhookId,omitempty"`
	Steps             []EscalationStepInput `json:"steps"`
}

// EscalationPolicyUpdateRequest is the payload for PATCH /escalation-policies/{id}.
type EscalationPolicyUpdateRequest struct {
	Name                 *string                `json:"name,omitempty"`
	RepeatCount          *uint32                `json:"repeatCount,omitempty"`
	IsDefault            *bool                  `json:"isDefault,omitempty"`
	Active               *bool                  `json:"active,omitempty"`
	FallbackWebhookID    *uint64                `json:"fallbackWebhookId,omitempty"`
	FallbackWebhookIDSet bool                   `json:"-"`
	Steps                *[]EscalationStepInput `json:"steps,omitempty"`
}

// IncidentEscalationState represents the active or historical escalation cursor for an incident.
type IncidentEscalationState struct {
	IncidentID       uint64     `json:"incidentId"`
	PolicyID         uint64     `json:"policyId"`
	CurrentStepOrder uint32     `json:"currentStepOrder"`
	RepeatIteration  uint32     `json:"repeatIteration"`
	Active           bool       `json:"active"`
	NextEscalationAt *time.Time `json:"nextEscalationAt"`
	LastEscalatedAt  *time.Time `json:"lastEscalatedAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}
