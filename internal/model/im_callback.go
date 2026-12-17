package model

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	IMProviderSlack    = "slack"
	IMProviderFeishu   = "feishu"
	IMProviderWeCom    = "wecom"
	IMProviderDingTalk = "dingtalk"

	IMCallbackEntityChangeRequest      = "change_request"
	IMCallbackEntityRunbookExecution   = "runbook_execution"
	IMCallbackEntityQueryAccessRequest = "query_access_request"
	IMCallbackEntityDataExportTicket   = "data_export_ticket"

	IMCallbackActionApprove = "approve"
	IMCallbackActionReject  = "reject"

	MaxIMCallbackBodyBytes         = 256 << 10 // 256 KiB
	IMCallbackReplayWindowSeconds  = 300       // +/- 300s
	IMCallbackNonceTTL             = 15 * time.Minute
	IMCallbackFailedAuthLimitPerMn = 30
	IMCallbackRateLimitPerMin      = 120
	MaxIMCallbackSecretRunes       = 512
	MaxIMRejectionReasonRunes      = 500
)

var (
	imCallbackKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	imExternalIDPattern  = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{1,191}$`)
	imTenantIDPattern    = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{1,128}$`)
)

// IMCallbackConfig is the non-secret API representation of an inbound IM
// interactive approval callback channel. Ciphertexts are never returned.
type IMCallbackConfig struct {
	ID                   uint64     `json:"id"`
	CallbackKey          string     `json:"callbackKey"`
	Name                 string     `json:"name"`
	Provider             string     `json:"provider"`
	ExpectedTenantID     string     `json:"expectedTenantId"`
	HasSigningSecret     bool       `json:"hasSigningSecret"`
	HasVerificationToken bool       `json:"hasVerificationToken"`
	IsActive             bool       `json:"isActive"`
	Version              uint64     `json:"version"`
	CreatedByUserID      uint64     `json:"createdByUserId"`
	UpdatedByUserID      *uint64    `json:"updatedByUserId"`
	LastReceivedAt       *time.Time `json:"lastReceivedAt"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

// IMCallbackConfigRecord is the internal storage model including Vault-sealed
// ciphertexts and key IDs. Never serialize this type into API responses.
type IMCallbackConfigRecord struct {
	IMCallbackConfig
	SigningSecretCiphertext     string `json:"-"`
	SigningSecretKeyID          string `json:"-"`
	VerificationTokenCiphertext string `json:"-"`
	VerificationTokenKeyID      string `json:"-"`
}

// IMCallbackConfigListResponse wraps GET /admin/im-callbacks.
type IMCallbackConfigListResponse struct {
	Items []IMCallbackConfig `json:"items"`
}

// IMCallbackConfigCreateRequest carries fields for POST /admin/im-callbacks.
type IMCallbackConfigCreateRequest struct {
	Name              string  `json:"name"`
	Provider          string  `json:"provider"`
	ExpectedTenantID  string  `json:"expectedTenantId"`
	SigningSecret     string  `json:"signingSecret"`
	VerificationToken *string `json:"verificationToken,omitempty"`
	IsActive          *bool   `json:"isActive,omitempty"`
}

// IMCallbackConfigUpdateRequest carries fields for PATCH /admin/im-callbacks/{id}.
type IMCallbackConfigUpdateRequest struct {
	Name                 *string `json:"name,omitempty"`
	ExpectedTenantID     *string `json:"expectedTenantId,omitempty"`
	SigningSecret        *string `json:"signingSecret,omitempty"`
	VerificationToken    *string `json:"verificationToken,omitempty"`
	VerificationTokenSet bool    `json:"-"`
	IsActive             *bool   `json:"isActive,omitempty"`
	ExpectedVersion      *uint64 `json:"version,omitempty"`
}

// UserIMIdentity is an admin-verified binding between a ControlHub operator and
// an external enterprise IM user within an explicit provider tenant/workspace.
type UserIMIdentity struct {
	ID               uint64    `json:"id"`
	UserID           uint64    `json:"userId"`
	UserEmail        string    `json:"userEmail,omitempty"`
	UserDisplayName  string    `json:"userDisplayName,omitempty"`
	Provider         string    `json:"provider"`
	ExternalTenantID string    `json:"externalTenantId"`
	ExternalUserID   string    `json:"externalUserId"`
	DisplayHandle    string    `json:"displayHandle"`
	VerifiedByUserID uint64    `json:"verifiedByUserId"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// UserIMIdentityListResponse wraps GET /admin/im-identities.
type UserIMIdentityListResponse struct {
	Items []UserIMIdentity `json:"items"`
}

// UserIMIdentityCreateRequest carries fields for POST /admin/im-identities.
type UserIMIdentityCreateRequest struct {
	UserID           uint64 `json:"userId"`
	Provider         string `json:"provider"`
	ExternalTenantID string `json:"externalTenantId"`
	ExternalUserID   string `json:"externalUserId"`
	DisplayHandle    string `json:"displayHandle,omitempty"`
}

// IMCallbackActionResult is returned by POST /api/v1/im-callbacks/{callbackKey}.
type IMCallbackActionResult struct {
	Status     string `json:"status"`
	Provider   string `json:"provider,omitempty"`
	EntityType string `json:"entityType,omitempty"`
	EntityID   uint64 `json:"entityId,omitempty"`
	Action     string `json:"action,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Challenge  string `json:"challenge,omitempty"`
	Message    string `json:"message,omitempty"`
}

// ValidateIMProvider validates the closed IM provider allowlist.
func ValidateIMProvider(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case IMProviderSlack, IMProviderFeishu, IMProviderWeCom, IMProviderDingTalk:
		return p, nil
	default:
		return "", errors.New("provider must be one of slack, feishu, wecom, or dingtalk")
	}
}

// ValidateIMCallbackKey validates a server-generated URL callback key.
func ValidateIMCallbackKey(raw string) (string, error) {
	k := strings.TrimSpace(raw)
	if !imCallbackKeyPattern.MatchString(k) {
		return "", errors.New("invalid IM callback key")
	}
	return k, nil
}

// ValidateIMTenantID validates a non-empty ASCII external tenant/workspace/corp ID.
func ValidateIMTenantID(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if !imTenantIDPattern.MatchString(v) {
		return "", errors.New("expectedTenantId/externalTenantId must be 1..128 ASCII identifier characters")
	}
	return v, nil
}

// ValidateIMExternalUserID validates a non-empty ASCII external IM user identifier.
func ValidateIMExternalUserID(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if !imExternalIDPattern.MatchString(v) {
		return "", errors.New("externalUserId must be 1..191 ASCII identifier characters")
	}
	return v, nil
}

// ValidateIMDisplayHandle validates an optional display handle string.
func ValidateIMDisplayHandle(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", errors.New("displayHandle must be valid UTF-8")
	}
	v := strings.TrimSpace(raw)
	if utf8.RuneCountInString(v) > 128 {
		return "", errors.New("displayHandle must not exceed 128 characters")
	}
	return v, nil
}

// ValidateIMCallbackName validates a human-readable callback config name.
func ValidateIMCallbackName(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", errors.New("name must be valid UTF-8")
	}
	v := strings.TrimSpace(raw)
	if v == "" || utf8.RuneCountInString(v) > 128 {
		return "", errors.New("name must be 1..128 characters")
	}
	return v, nil
}

// ValidateIMSecret validates a signing secret or optional verification token.
func ValidateIMSecret(field, raw string, required bool) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%s must be valid UTF-8", field)
	}
	v := strings.TrimSpace(raw)
	if required && v == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if utf8.RuneCountInString(v) > MaxIMCallbackSecretRunes {
		return "", fmt.Errorf("%s must not exceed %d characters", field, MaxIMCallbackSecretRunes)
	}
	return v, nil
}

// IsNonProductionEnvironmentTier reports whether tier is explicitly eligible
// for non-production interactive IM approvals (ADR-7).
func IsNonProductionEnvironmentTier(tier *string) bool {
	if tier == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*tier)) {
	case EnvironmentTierStaging, EnvironmentTierDevelopment, EnvironmentTierTest:
		return true
	default:
		return false
	}
}
