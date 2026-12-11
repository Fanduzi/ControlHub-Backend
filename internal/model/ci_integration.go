package model

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	CIProviderGitHubActions = "github_actions"
	CIProviderGitLabCI      = "gitlab_ci"
	CIProviderArgoCD        = "argocd"
	CIProviderGeneric       = "generic"

	CIIntegrationSecretPrefix = "chci_"

	MaxCIWebhookBodyBytes          = 256 << 10 // 256 KiB
	CIWebhookHMACReplayWindowSecs  = 300       // +/- 300s
	CIWebhookFailedAuthLimitPerMin = 30
	CIWebhookRateLimitPerMin       = 120

	CIStatusStarted    = "started"
	CIStatusInProgress = "in_progress"
	CIStatusCompleted  = "completed"
	CIStatusSucceeded  = "succeeded"
	CIStatusFailed     = "failed"
	CIStatusRolledBack = "rolled_back"
)

var ciIntegrationKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// CIIntegration is the non-secret API representation of a configured CI/CD
// webhook channel. Secret digests and ciphertexts are never returned.
type CIIntegration struct {
	ID                          uint64     `json:"id"`
	IntegrationKey              string     `json:"integrationKey"`
	Name                        string     `json:"name"`
	Provider                    string     `json:"provider"`
	AllowedEnvironmentID        *uint64    `json:"allowedEnvironmentId"`
	DefaultEnvironmentID        *uint64    `json:"defaultEnvironmentId"`
	DefaultTeamID               *uint64    `json:"defaultTeamId"`
	AllowedSourceURLPrefix      *string    `json:"allowedSourceUrlPrefix"`
	AutoCreateIncidentOnFailure bool       `json:"autoCreateIncidentOnFailure"`
	IsActive                    bool       `json:"isActive"`
	Version                     uint64     `json:"version"`
	CreatedByUserID             uint64     `json:"createdByUserId"`
	UpdatedByUserID             *uint64    `json:"updatedByUserId"`
	LastIngestedAt              *time.Time `json:"lastIngestedAt"`
	CreatedAt                   time.Time  `json:"createdAt"`
	UpdatedAt                   time.Time  `json:"updatedAt"`
}

// CIIntegrationRecord is the internal storage model including secret hash and
// Vault-sealed ciphertext. Never serialize this type into API responses.
type CIIntegrationRecord struct {
	CIIntegration
	SecretSHA256     [32]byte `json:"-"`
	SecretCiphertext string   `json:"-"`
	SecretKeyID      string   `json:"-"`
}

// CIIntegrationWithSecret is returned ONLY on POST /admin/ci-integrations so
// administrators receive the one-time chci_ secret.
type CIIntegrationWithSecret struct {
	Integration CIIntegration `json:"integration"`
	Secret      string        `json:"secret"`
}

// CIIntegrationListResponse wraps GET /admin/ci-integrations.
type CIIntegrationListResponse struct {
	Items []CIIntegration `json:"items"`
}

// CIIntegrationCreateRequest carries fields for POST /admin/ci-integrations.
type CIIntegrationCreateRequest struct {
	Name                        string  `json:"name"`
	Provider                    string  `json:"provider"`
	AllowedEnvironmentID        *uint64 `json:"allowedEnvironmentId,omitempty"`
	DefaultEnvironmentID        *uint64 `json:"defaultEnvironmentId,omitempty"`
	DefaultTeamID               *uint64 `json:"defaultTeamId,omitempty"`
	AllowedSourceURLPrefix      *string `json:"allowedSourceUrlPrefix,omitempty"`
	AutoCreateIncidentOnFailure bool    `json:"autoCreateIncidentOnFailure,omitempty"`
	IsActive                    *bool   `json:"isActive,omitempty"`
}

// CIIntegrationUpdateRequest carries fields for PATCH /admin/ci-integrations/{id}.
type CIIntegrationUpdateRequest struct {
	Name                        *string `json:"name,omitempty"`
	AllowedEnvironmentID        *uint64 `json:"allowedEnvironmentId,omitempty"`
	AllowedEnvironmentIDSet     bool    `json:"-"`
	DefaultEnvironmentID        *uint64 `json:"defaultEnvironmentId,omitempty"`
	DefaultEnvironmentIDSet     bool    `json:"-"`
	DefaultTeamID               *uint64 `json:"defaultTeamId,omitempty"`
	DefaultTeamIDSet            bool    `json:"-"`
	AllowedSourceURLPrefix      *string `json:"allowedSourceUrlPrefix,omitempty"`
	AllowedSourceURLPrefixSet   bool    `json:"-"`
	AutoCreateIncidentOnFailure *bool   `json:"autoCreateIncidentOnFailure,omitempty"`
	IsActive                    *bool   `json:"isActive,omitempty"`
	ExpectedVersion             *uint64 `json:"version,omitempty"`
}

// CIWebhookReceiptResult is returned by POST /api/v1/ci-webhooks/{integrationKey}.
type CIWebhookReceiptResult struct {
	EventID                       string  `json:"eventId"`
	Provider                      string  `json:"provider"`
	Status                        string  `json:"status"`
	ServiceID                     uint64  `json:"serviceId"`
	ServiceName                   string  `json:"serviceName"`
	EnvironmentID                 uint64  `json:"environmentId"`
	EnvironmentTier               string  `json:"environmentTier"`
	DeploymentRecorded            bool    `json:"deploymentRecorded"`
	DeploymentReplayed            bool    `json:"deploymentReplayed"`
	ChangeID                      *uint64 `json:"changeId,omitempty"`
	ChangeKey                     string  `json:"changeKey,omitempty"`
	ChangeTransitioned            bool    `json:"changeTransitioned"`
	ChangeStatus                  string  `json:"changeStatus,omitempty"`
	ChangeTransitionSkippedReason string  `json:"changeTransitionSkippedReason,omitempty"`
	IncidentCreated               bool    `json:"incidentCreated"`
	IncidentKey                   string  `json:"incidentKey,omitempty"`
}

// ValidateCIProvider validates the closed CI/CD provider allowlist.
func ValidateCIProvider(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case CIProviderGitHubActions, CIProviderGitLabCI, CIProviderArgoCD, CIProviderGeneric:
		return p, nil
	default:
		return "", errors.New("provider must be one of github_actions, gitlab_ci, argocd, or generic")
	}
}

// ValidateCIIntegrationKey validates a server-generated CI webhook URL key.
func ValidateCIIntegrationKey(raw string) (string, error) {
	k := strings.TrimSpace(raw)
	if !ciIntegrationKeyPattern.MatchString(k) {
		return "", errors.New("invalid CI integration key")
	}
	return k, nil
}

// ValidateCIIntegrationName validates a human-readable CI integration name.
func ValidateCIIntegrationName(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", errors.New("name must be valid UTF-8")
	}
	v := strings.TrimSpace(raw)
	if v == "" || utf8.RuneCountInString(v) > 128 {
		return "", errors.New("name must be 1..128 characters")
	}
	return v, nil
}

// NormalizeCIStatus canonicalizes inbound CI/CD workflow or deployment states.
func NormalizeCIStatus(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "started", "running", "in_progress", "pending", "queued", "syncing":
		return CIStatusInProgress, nil
	case "completed", "succeeded", "success", "synced":
		return CIStatusCompleted, nil
	case "failed", "failure", "error", "errored":
		return CIStatusFailed, nil
	case "rolled_back", "rollback", "reverted":
		return CIStatusRolledBack, nil
	default:
		return "", errors.New("status must be one of started, in_progress, completed, succeeded, failed, or rolled_back")
	}
}
