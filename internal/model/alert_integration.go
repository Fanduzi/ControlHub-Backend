package model

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Supported inbound alert integration providers (closed allowlist).
const (
	AlertProviderAlertmanager = "alertmanager"
	AlertProviderGrafana      = "grafana"
	AlertProviderCloudMonitor = "cloudmonitor"
	AlertProviderGeneric      = "generic"
)

// Supported normalized alert severities (closed allowlist).
const (
	AlertSeverityCritical = "critical"
	AlertSeverityHigh     = "high"
	AlertSeverityWarning  = "warning"
	AlertSeverityInfo     = "info"
)

// Supported normalized alert lifecycle statuses.
const (
	AlertStatusFiring     = "firing"
	AlertStatusResolved   = "resolved"
	AlertStatusSuppressed = "suppressed"
)

// Suppression provenance kinds (v1.2.0: silence; v1.3.0: maintenance_window, change_freeze).
const (
	SuppressionKindSilence           = "silence"
	SuppressionKindMaintenanceWindow = "maintenance_window"
	SuppressionKindChangeFreeze      = "change_freeze"
)

// Integration priority ceiling levels (stored as ENUM('P1','P2','P3','P4')).
const (
	AlertMaxPriorityP1 = "P1"
	AlertMaxPriorityP2 = "P2"
	AlertMaxPriorityP3 = "P3"
	AlertMaxPriorityP4 = "P4"
)

const (
	AlertIntegrationKeyLen              = 43
	MaxAlertIntegrationNameLen          = 120
	MaxAlertExternalSystemLen           = 64
	MaxAlertSilenceNameLen              = 120
	MaxAlertSilenceReasonLen            = 500
	MaxAlertSilenceMatchers             = 16
	MaxAlertSilenceDuration             = 7 * 24 * time.Hour // [W1-P0-13] <= 7 days
	MaxAlertLabelsCount                 = 64                 // [W1-P0-5]
	MaxAlertLabelKeyBytes               = 128                // [W1-P0-5]
	MaxAlertLabelValueBytes             = 1024               // [W1-P0-5]
	MaxAlertAnnotationsTotalBytes       = 4096               // [W1-P0-5]
	MaxAlertTitleRunes                  = 240
	MaxAlertSummaryRunes                = 1000
	MaxAlertURLBytes                    = 512
	MaxAlertsPerIngestBatch             = 100        // [W1-P0-5] return 413 above this
	MaxAlertIngestBodyBytes             = 256 * 1024 // [W1-P0-5] 256 KiB
	AlertIngestRateLimitPerMin          = 60         // per integration_id
	AlertIngestFailedAuthLimitPerMin    = 30         // per ip+integrationKey
	MaxNewIncidentsPerMinPerIntegration = 20         // [W1-P0-6] overflow -> storm incident
	AlertHMACReplayWindowSeconds        = 300        // [W1-P0-3] +/-300s
	AlertIntegrationSecretPrefix        = "chai_"    // [W1-P0-1] distinct from chmp_
)

var (
	alertIntegrationKeyRegexp = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	alertExternalSystemRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ValidateAlertIntegrationKey validates a case-sensitive 43-char base64url key.
func ValidateAlertIntegrationKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if !alertIntegrationKeyRegexp.MatchString(key) {
		return "", fmt.Errorf("integrationKey must be a 43-character base64url token")
	}
	return key, nil
}

// ValidateAlertExternalSystem validates an optional canonical external_system identifier.
func ValidateAlertExternalSystem(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if !alertExternalSystemRegexp.MatchString(s) {
		return "", fmt.Errorf("externalSystem must match ^[a-z0-9][a-z0-9._-]{0,63}$")
	}
	return s, nil
}

// ValidateAlertProvider validates one of the four supported inbound providers.
func ValidateAlertProvider(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AlertProviderAlertmanager:
		return AlertProviderAlertmanager, nil
	case AlertProviderGrafana:
		return AlertProviderGrafana, nil
	case AlertProviderCloudMonitor:
		return AlertProviderCloudMonitor, nil
	case AlertProviderGeneric:
		return AlertProviderGeneric, nil
	default:
		return "", fmt.Errorf("provider must be one of alertmanager, grafana, cloudmonitor, generic")
	}
}

// ValidateAlertMaxPriority validates a P1..P4 priority ceiling.
func ValidateAlertMaxPriority(raw string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case AlertMaxPriorityP1:
		return AlertMaxPriorityP1, nil
	case AlertMaxPriorityP2:
		return AlertMaxPriorityP2, nil
	case AlertMaxPriorityP3:
		return AlertMaxPriorityP3, nil
	case AlertMaxPriorityP4:
		return AlertMaxPriorityP4, nil
	default:
		return "", fmt.Errorf("maxPriority must be one of P1, P2, P3, P4")
	}
}

// CapIncidentSeverity clamps a derived incident severity (p1..p4) so it never
// exceeds an integration's configured maxPriority ceiling (P1..P4).
func CapIncidentSeverity(derived, maxPriority string) string {
	rank := func(s string) int {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "p1":
			return 1
		case "p2":
			return 2
		case "p3":
			return 3
		case "p4":
			return 4
		default:
			return 3
		}
	}
	dRank := rank(derived)
	mRank := rank(maxPriority)
	if mRank == 0 {
		mRank = 1
	}
	if dRank < mRank {
		dRank = mRank
	}
	switch dRank {
	case 1:
		return IncidentSeverityP1
	case 2:
		return IncidentSeverityP2
	case 3:
		return IncidentSeverityP3
	default:
		return IncidentSeverityP4
	}
}

// ValidateAlertSeverity validates one of the four canonical alert severities.
func ValidateAlertSeverity(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AlertSeverityCritical:
		return AlertSeverityCritical, nil
	case AlertSeverityHigh:
		return AlertSeverityHigh, nil
	case AlertSeverityWarning:
		return AlertSeverityWarning, nil
	case AlertSeverityInfo:
		return AlertSeverityInfo, nil
	default:
		return "", fmt.Errorf("severity must be one of critical, high, warning, info")
	}
}

// ValidateAlertDisplayName validates an integration or silence display name.
func ValidateAlertDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("name must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 || n > MaxAlertIntegrationNameLen {
		return "", fmt.Errorf("name must be between 1 and %d characters", MaxAlertIntegrationNameLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("name must not contain control characters")
		}
	}
	return trimmed, nil
}

// ValidateAlertSilenceReason validates an optional silence justification string.
func ValidateAlertSilenceReason(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("reason must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > MaxAlertSilenceReasonLen {
		return "", fmt.Errorf("reason must be at most %d characters", MaxAlertSilenceReasonLen)
	}
	for _, r := range trimmed {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return "", fmt.Errorf("reason must not contain control characters")
		}
	}
	return trimmed, nil
}

// ValidateAlertSilenceMatchers validates bounded exact label matchers (max 16 pairs).
func ValidateAlertSilenceMatchers(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return map[string]string{}, nil
	}
	if len(raw) > MaxAlertSilenceMatchers {
		return nil, fmt.Errorf("matchers must contain at most %d pairs", MaxAlertSilenceMatchers)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			return nil, fmt.Errorf("matchers must be valid UTF-8")
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if len(key) == 0 || len(key) > MaxAlertLabelKeyBytes {
			return nil, fmt.Errorf("matcher key length must be between 1 and %d bytes", MaxAlertLabelKeyBytes)
		}
		if len(val) == 0 || len(val) > MaxAlertLabelValueBytes {
			return nil, fmt.Errorf("matcher value length must be between 1 and %d bytes", MaxAlertLabelValueBytes)
		}
		for _, r := range key {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("matcher key must not contain control characters")
			}
		}
		for _, r := range val {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("matcher value must not contain control characters")
			}
		}
		out[key] = val
	}
	return out, nil
}

// ValidateSafeAlertURL validates an optional generatorURL or runbook_url
// strictly to http:// or https:// with a non-empty host and no control chars,
// blocking stored javascript: / data: XSS schemes ([W1-P0-5]).
func ValidateSafeAlertURL(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxAlertURLBytes || !utf8.ValidString(trimmed) {
		return nil
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return nil
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil
	}
	s := parsed.String()
	if len(s) > MaxAlertURLBytes {
		return nil
	}
	return &s
}

// SanitizeAlertLabels bounds an incoming alert label map to at most 64 keys,
// 128-byte keys, and 1024-byte values, drops control characters, and strips
// keys that may contain secret/credential material ([W1-P0-5]).
func SanitizeAlertLabels(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return map[string]string{}
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make(map[string]string, min(len(keys), MaxAlertLabelsCount))
	for _, rawK := range keys {
		if len(out) >= MaxAlertLabelsCount {
			break
		}
		k := truncateUTF8BytesClean(rawK, MaxAlertLabelKeyBytes)
		if k == "" || isSensitiveAlertLabelKey(k) {
			continue
		}
		v := truncateUTF8BytesClean(raw[rawK], MaxAlertLabelValueBytes)
		if v == "" {
			continue
		}
		out[k] = v
	}
	return out
}

func truncateUTF8BytesClean(raw string, maxBytes int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r == utf8.RuneError {
			continue
		}
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		rl := utf8.RuneLen(r)
		if rl < 0 || b.Len()+rl > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func isSensitiveAlertLabelKey(key string) bool {
	lower := strings.ToLower(key)
	for _, token := range []string{"password", "passwd", "secret", "token", "dsn", "authorization", "apikey", "api_key", "private_key", "privatekey", "credential"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// CleanAlertText trims, strips disallowed control characters, and truncates to maxRunes.
func CleanAlertText(raw string, maxRunes int, allowNewlines bool) string {
	if maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r == utf8.RuneError {
			continue
		}
		if r == 0x7f || (r < 0x20 && (!allowNewlines || (r != '\n' && r != '\t'))) {
			r = ' '
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

// AlertIntegration is the non-secret administrative view of an inbound alert channel.
// Secret digests and ciphertexts are never serialized into API responses.
type AlertIntegration struct {
	ID                   uint64     `json:"id"`
	IntegrationKey       string     `json:"integrationKey"`
	Name                 string     `json:"name"`
	Provider             string     `json:"provider"`
	HMACEnabled          bool       `json:"hmacEnabled"`
	ExternalSystem       *string    `json:"externalSystem"`
	AllowedEnvironmentID *uint64    `json:"allowedEnvironmentId"`
	AllowedOwnerID       *uint64    `json:"allowedOwnerId"`
	DefaultEnvironmentID *uint64    `json:"defaultEnvironmentId"`
	DefaultTeamID        *uint64    `json:"defaultTeamId"`
	MaxPriority          string     `json:"maxPriority"`
	IsActive             bool       `json:"isActive"`
	IntakePath           string     `json:"intakePath"`
	CreatedByUserID      uint64     `json:"createdByUserId"`
	UpdatedByUserID      *uint64    `json:"updatedByUserId"`
	LastIngestedAt       *time.Time `json:"lastIngestedAt"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

// AlertIntegrationRecord is the internal storage model including binary SHA-256
// digest and encrypted ciphertext for inbound authentication. Never serialize.
type AlertIntegrationRecord struct {
	AlertIntegration
	SecretSHA256     [32]byte `json:"-"`
	SecretCiphertext string   `json:"-"`
}

// AlertIntegrationWithSecret wraps the one-time plaintext secret returned ONLY
// on create and rotate-secret responses with Cache-Control: no-store.
type AlertIntegrationWithSecret struct {
	Integration AlertIntegration `json:"integration"`
	Secret      string           `json:"secret"`
}

// AlertIntegrationListResponse wraps GET /admin/alert-integrations.
type AlertIntegrationListResponse struct {
	Items []AlertIntegration `json:"items"`
}

// AlertIntegrationCreateRequest is the payload for POST /admin/alert-integrations.
// IntegrationKey is server-generated as a 43-char 256-bit base64url key.
type AlertIntegrationCreateRequest struct {
	Name                 string  `json:"name"`
	Provider             string  `json:"provider"`
	HMACEnabled          *bool   `json:"hmacEnabled,omitempty"`
	ExternalSystem       *string `json:"externalSystem,omitempty"`
	AllowedEnvironmentID *uint64 `json:"allowedEnvironmentId,omitempty"`
	AllowedOwnerID       *uint64 `json:"allowedOwnerId,omitempty"`
	DefaultEnvironmentID *uint64 `json:"defaultEnvironmentId,omitempty"`
	DefaultTeamID        *uint64 `json:"defaultTeamId,omitempty"`
	MaxPriority          *string `json:"maxPriority,omitempty"`
	IsActive             *bool   `json:"isActive,omitempty"`
}

// AlertIntegrationUpdateRequest is the partial update payload for PATCH /admin/alert-integrations/{id}.
type AlertIntegrationUpdateRequest struct {
	Name                    *string `json:"name,omitempty"`
	HMACEnabled             *bool   `json:"hmacEnabled,omitempty"`
	ExternalSystem          *string `json:"externalSystem,omitempty"`
	ExternalSystemSet       bool    `json:"-"`
	AllowedEnvironmentID    *uint64 `json:"allowedEnvironmentId,omitempty"`
	AllowedEnvironmentIDSet bool    `json:"-"`
	AllowedOwnerID          *uint64 `json:"allowedOwnerId,omitempty"`
	AllowedOwnerIDSet       bool    `json:"-"`
	DefaultEnvironmentID    *uint64 `json:"defaultEnvironmentId,omitempty"`
	DefaultEnvironmentIDSet bool    `json:"-"`
	DefaultTeamID           *uint64 `json:"defaultTeamId,omitempty"`
	DefaultTeamIDSet        bool    `json:"-"`
	MaxPriority             *string `json:"maxPriority,omitempty"`
	IsActive                *bool   `json:"isActive,omitempty"`
}

// AlertSilence represents one scoped, time-bounded alert suppression window.
type AlertSilence struct {
	ID                 uint64            `json:"id"`
	Kind               string            `json:"kind"`
	Name               string            `json:"name"`
	Reason             string            `json:"reason"`
	ScopeEnvironmentID *uint64           `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64           `json:"scopeOwnerId"`
	TeamID             *uint64           `json:"teamId"`
	ResourceID         *uint64           `json:"resourceId"`
	Severity           *string           `json:"severity"`
	Matchers           map[string]string `json:"matchers"`
	StartsAt           time.Time         `json:"startsAt"`
	EndsAt             time.Time         `json:"endsAt"`
	CreatedByUserID    uint64            `json:"createdByUserId"`
	ApprovedByUserID   *uint64           `json:"approvedByUserId"`
	ExpiredByUserID    *uint64           `json:"expiredByUserId"`
	ExpiredAt          *time.Time        `json:"expiredAt"`
	Active             bool              `json:"active"`
	CreatedAt          time.Time         `json:"createdAt"`
}

// AlertSilenceCreateRequest is the payload for POST /alert-silences.
type AlertSilenceCreateRequest struct {
	Name               string            `json:"name"`
	Reason             string            `json:"reason"`
	ScopeEnvironmentID *uint64           `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64           `json:"scopeOwnerId,omitempty"`
	TeamID             *uint64           `json:"teamId,omitempty"`
	ResourceID         *uint64           `json:"resourceId,omitempty"`
	Severity           *string           `json:"severity,omitempty"`
	Matchers           map[string]string `json:"matchers,omitempty"`
	StartsAt           *time.Time        `json:"startsAt,omitempty"`
	EndsAt             time.Time         `json:"endsAt"`
}

// AlertSilenceListResponse wraps GET /alert-silences.
type AlertSilenceListResponse struct {
	Items []AlertSilence `json:"items"`
}

// AlertIngestResult is the deterministic summary returned by
// POST /api/v1/alert-webhooks/{integrationKey}.
type AlertIngestResult struct {
	Provider         string   `json:"provider"`
	Received         int      `json:"received"`
	Processed        int      `json:"processed"`
	Suppressed       int      `json:"suppressed"`
	Resolved         int      `json:"resolved"`
	IncidentsCreated int      `json:"incidentsCreated"`
	IncidentsUpdated int      `json:"incidentsUpdated"`
	StormCapped      int      `json:"stormCapped"`
	IncidentKeys     []string `json:"incidentKeys"`
}

// AlertIntakePath returns the canonical public webhook intake path.
func AlertIntakePath(integrationKey string) string {
	return "/api/v1/alert-webhooks/" + integrationKey
}
