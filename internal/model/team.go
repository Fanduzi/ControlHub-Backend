package model

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Team member roles (non-privileged metadata in v1.1; escalation target in v1.2).
const (
	TeamRoleLead   = "lead"
	TeamRoleMember = "member"
)

// Team membership provenance sources. OIDC sync mutates only TeamMemberSourceOIDC rows.
const (
	TeamMemberSourceManual = "manual"
	TeamMemberSourceOIDC   = "oidc"
)

const (
	MaxTeamSlugLen        = 64
	MaxTeamNameLen        = 120
	MaxTeamDescriptionLen = 500
	MaxTeamScopesPerTeam  = 128
)

var teamSlugRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ValidateTeamSlug validates an immutable lowercase team slug.
func ValidateTeamSlug(raw string) (string, error) {
	slug := strings.TrimSpace(raw)
	if !teamSlugRegexp.MatchString(slug) {
		return "", fmt.Errorf("slug must match ^[a-z0-9][a-z0-9-]{0,63}$")
	}
	return slug, nil
}

// ValidateTeamRole validates a team membership role (lead or member).
func ValidateTeamRole(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case TeamRoleLead:
		return TeamRoleLead, nil
	case TeamRoleMember:
		return TeamRoleMember, nil
	default:
		return "", fmt.Errorf("role must be lead or member")
	}
}

// ValidateTeamName validates a human-readable team display name.
func ValidateTeamName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("name must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 || n > MaxTeamNameLen {
		return "", fmt.Errorf("name must be between 1 and %d characters", MaxTeamNameLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("name must not contain control characters")
		}
	}
	return trimmed, nil
}

// ValidateTeamDescription validates an optional team description.
func ValidateTeamDescription(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("description must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > MaxTeamDescriptionLen {
		return "", fmt.Errorf("description must be at most %d characters", MaxTeamDescriptionLen)
	}
	for _, r := range trimmed {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return "", fmt.Errorf("description must not contain control characters")
		}
	}
	return trimmed, nil
}

// TeamSummary is the non-sensitive team directory entry returned by GET /teams.
// It intentionally excludes member lists and emails.
type TeamSummary struct {
	ID          uint64  `json:"id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	OwnerID     *uint64 `json:"ownerId"`
	Version     uint64  `json:"version"`
}

// TeamListResponse wraps GET /teams.
type TeamListResponse struct {
	Items []TeamSummary `json:"items"`
}

// TeamScope is one (environmentId, ownerId) binding row owned by a team.
// At least one of EnvironmentID or OwnerID must be non-nil.
type TeamScope struct {
	ID            uint64  `json:"id,omitempty"`
	EnvironmentID *uint64 `json:"environmentId"`
	OwnerID       *uint64 `json:"ownerId"`
}

// AdminTeam is the administrative representation of one team including member
// count, scope bindings, and soft-archive metadata.
type AdminTeam struct {
	ID          uint64      `json:"id"`
	Slug        string      `json:"slug"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	OwnerID     *uint64     `json:"ownerId"`
	MemberCount int         `json:"memberCount"`
	Scopes      []TeamScope `json:"scopes"`
	ArchivedAt  *time.Time  `json:"archivedAt"`
	Version     uint64      `json:"version"`
	CreatedAt   time.Time   `json:"createdAt"`
	UpdatedAt   time.Time   `json:"updatedAt"`
}

// AdminTeamListResponse wraps GET /admin/teams.
type AdminTeamListResponse struct {
	Items []AdminTeam `json:"items"`
}

// TeamMember is one member row returned by GET /admin/teams/{id}/members.
type TeamMember struct {
	TeamID      uint64    `json:"teamId"`
	UserID      uint64    `json:"userId"`
	Email       string    `json:"email"`
	DisplayName string    `json:"displayName"`
	UserRole    string    `json:"userRole"`
	Role        string    `json:"role"`
	Source      string    `json:"source"`
	CreatedAt   time.Time `json:"createdAt"`
}

// TeamMemberListResponse wraps GET /admin/teams/{id}/members.
type TeamMemberListResponse struct {
	Items []TeamMember `json:"items"`
}

// TeamScopeListResponse wraps PUT /admin/teams/{id}/scopes.
type TeamScopeListResponse struct {
	TeamID uint64      `json:"teamId"`
	Scopes []TeamScope `json:"scopes"`
}

// CreateTeamRequest is the payload for POST /admin/teams.
type CreateTeamRequest struct {
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	OwnerID     *uint64 `json:"ownerId,omitempty"`
}

// UpdateTeamRequest is the partial update payload for PATCH /admin/teams/{id}.
type UpdateTeamRequest struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	OwnerID     *uint64 `json:"ownerId,omitempty"`
	OwnerIDSet  bool    `json:"-"`
}

// UpsertTeamMemberRequest is the payload for PUT /admin/teams/{id}/members/{userId}.
type UpsertTeamMemberRequest struct {
	Role string `json:"role"`
}

// ReplaceTeamScopesRequest is the payload for PUT /admin/teams/{id}/scopes.
type ReplaceTeamScopesRequest struct {
	Scopes []TeamScope `json:"scopes"`
}

// SecurityPolicy is the singleton workspace MFA enforcement policy persisted in
// security_policies (id = 1).
type SecurityPolicy struct {
	RequireMFAForAdmins           bool       `json:"requireMfaForAdmins"`
	RequireMFAForProductionAccess bool       `json:"requireMfaForProductionAccess"`
	RequireMFAForAllUsers         bool       `json:"requireMfaForAllUsers"`
	AppliesToLocalPasswordLogins  bool       `json:"appliesToLocalPasswordLogins"`
	UpdatedByUserID               *uint64    `json:"updatedByUserId,omitempty"`
	UpdatedAt                     *time.Time `json:"updatedAt,omitempty"`
}

// RequiresMFAForRole reports whether the policy mandates TOTP MFA enrollment
// for an active operator with roleName on general authenticated routes.
func (p SecurityPolicy) RequiresMFAForRole(roleName string) bool {
	if p.RequireMFAForAllUsers {
		return true
	}
	return p.RequireMFAForAdmins && strings.EqualFold(strings.TrimSpace(roleName), "admin")
}

// SecurityPolicyMeResponse is the operator-facing security policy and MFA
// compliance summary served by GET /security-policy/me (allowMFAPending).
type SecurityPolicyMeResponse struct {
	RequireMFAForAdmins           bool `json:"requireMfaForAdmins"`
	RequireMFAForProductionAccess bool `json:"requireMfaForProductionAccess"`
	RequireMFAForAllUsers         bool `json:"requireMfaForAllUsers"`
	AppliesToLocalPasswordLogins  bool `json:"appliesToLocalPasswordLogins"`
	MFAEnrolled                   bool `json:"mfaEnrolled"`
	MFARequiredForActor           bool `json:"mfaRequiredForActor"`
	ProductionAccessRequiresMFA   bool `json:"productionAccessRequiresMfa"`
}

// UpdateSecurityPolicyRequest is the payload for PUT /admin/security-policy.
type UpdateSecurityPolicyRequest struct {
	RequireMFAForAdmins           bool `json:"requireMfaForAdmins"`
	RequireMFAForProductionAccess bool `json:"requireMfaForProductionAccess"`
	RequireMFAForAllUsers         bool `json:"requireMfaForAllUsers"`
}
